#!/usr/bin/env node
import http from "node:http";
import path from "node:path";
import { existsSync } from "node:fs";
import { DatabaseSync } from "node:sqlite";

import * as H from "../lib/harness.mjs";
import * as V from "../lib/v4.mjs";
import * as N from "../lib/nodes.mjs";
import { wsConnect } from "../lib/wsclient.mjs";

const SUITE = "node_cli_permissions";
const NS_ALPHA = "perm-alpha";
const NS_BETA = "perm-beta";
const NS_VICTIM = "perm-victim";
const NODE_RW = "perm-node-rw";
const NODE_RO = "perm-node-ro";
const NODE_NONE = "perm-node-none";
const NODE_CTRL = "perm-node-ctrl";
const SCOPE_READ = "console:read";
const SCOPE_WRITE = "console:write";
const seg = (v) => encodeURIComponent(String(v));
const nodePath = (name) => V.P.node(name);
const cliAccessPath = (name) => `${nodePath(name)}/cli-access`;
const secretPath = (ns, name) => `/v1/namespaces/${seg(ns)}/secrets/${seg(name)}`;
const secretsPath = (ns) => `/v1/namespaces/${seg(ns)}/secrets`;
const nsYamlPath = (ns) => `/v1/namespaces/${seg(ns)}/yaml`;
const nodeYamlPath = (name) => `${nodePath(name)}/yaml`;
const nodeConfigPath = (name) => `${nodePath(name)}/config`;
const nodeTokensPath = (name) => `${nodePath(name)}/tokens`;
const nodeDrainPath = (name) => `${nodePath(name)}/drain`;
const nodeUndrainPath = (name) => `${nodePath(name)}/undrain`;
const nodeReclaimPath = (name, slot) => `${nodePath(name)}/slots/${slot}/reclaim`;
const nodeUpgradePath = (name) => `${nodePath(name)}/upgrade`;
const nodeCliRotatePath = (name) => `${nodePath(name)}/cli-access/rotate`;

let localSocket = "";
let serverBase = "";
let db = null;

function localReq(method, p, body) {
	return new Promise((resolve, reject) => {
		const headers = { Host: "localhost" };
		let payload;
		if (body !== undefined) {
			payload = JSON.stringify(body);
			headers["Content-Type"] = "application/json";
			headers["Content-Length"] = Buffer.byteLength(payload);
		}
		const req = http.request({ socketPath: localSocket, method, path: p, headers }, (res) => {
			let text = "";
			res.setEncoding("utf8");
			res.on("data", (chunk) => {
				text += chunk;
			});
			res.on("end", () => {
				let json = null;
				try {
					json = JSON.parse(text);
				} catch {
					json = null;
				}
				resolve({ status: res.statusCode, json, text, headers: res.headers });
			});
		});
		req.on("error", reject);
		if (payload !== undefined) req.write(payload);
		req.end();
	});
}

function saReq(token, method, p, body) {
	return H.req(serverBase, p, {
		key: token,
		method,
		...(body === undefined ? {} : { body }),
	});
}

function cliAccessWrite(name, rv, enabled, scopes, namespaces) {
	return {
		apiVersion: V.API_VERSION,
		kind: "NodeCLIAccess",
		metadata: { name, resourceVersion: rv },
		spec: { enabled, scopes, namespaces },
	};
}

function snapshot() {
	const all = (sql) => db.prepare(sql).all();
	return {
		namespaces: all(`SELECT id, slug, name, resource_version, created_at FROM namespaces ORDER BY id`),
		namespace_configs: all(`SELECT namespace_id, vars, revision, resource_version, updated_at FROM namespace_configs ORDER BY namespace_id`),
		system_config: all(`SELECT * FROM system_config ORDER BY id`),
		nodes: all(
			`SELECT id, name, tags, status, token_hash, max_instances, max_concurrency, agent_version, agent_commit, agent_upgrade, facts, declared_capabilities, declared_namespaces, resource_version, draining, drained_at, drained_by, supervisor FROM nodes ORDER BY id`,
		),
		node_configs: all(
			`SELECT node_id, namespaces, vars, limits, local_vars, local_limits, revision, resource_version, applied_revision, applied_hash, applied_at, updated_at FROM node_configs ORDER BY node_id`,
		),
		node_cli_service_accounts: all(
			`SELECT id, node_id, name, enabled, scopes, namespaces, credential_hash, credential_version, credential_issued_at, credential_rotated_at, credential_acked_version, previous_credential_hash, previous_credential_expires_at, resource_version, updated_at, updated_by FROM node_cli_service_accounts ORDER BY id`,
		),
		node_instances: all(`SELECT * FROM node_instances ORDER BY id`),
		users: all(`SELECT * FROM users ORDER BY id`),
		api_keys: all(`SELECT id, user_id, name, key_hash, prefix, scopes, enabled, created_at FROM api_keys ORDER BY id`),
		sessions: all(`SELECT id, user_id, device_name, created_at, expires_at FROM sessions ORDER BY id`),
		cli_auth_sessions: all(`SELECT * FROM cli_auth_sessions ORDER BY id`),
		passkeys: all(`SELECT * FROM passkeys ORDER BY id`),
		namespace_secrets: all(`SELECT * FROM namespace_secrets ORDER BY namespace_id, name`),
		namespace_secret_audit: all(`SELECT * FROM namespace_secret_audit ORDER BY id`),
		capability_audit: all(`SELECT * FROM capability_audit ORDER BY id`),
		source_audit: all(`SELECT * FROM source_audit ORDER BY id`),
		capabilities: all(
			`SELECT id, namespace_id, name, display_name, version, spec, digest, fold_key, resource_version, deleted_at FROM capability_versions ORDER BY id`,
		),
		sources: all(`SELECT * FROM sources ORDER BY id`),
		deployments: all(`SELECT * FROM deployments ORDER BY id`),
		capability_placements: all(`SELECT * FROM capability_placements ORDER BY id`),
		events: all(`SELECT * FROM events ORDER BY id`),
		tasks: all(`SELECT * FROM tasks ORDER BY id`),
	};
}

function changedTables(before, after) {
	return Object.keys(before).filter((k) => JSON.stringify(before[k]) !== JSON.stringify(after[k]));
}

function expectDenied(label, res, expected) {
	H.eq(`${label} → HTTP 403`, res.status, 403);
	if (expected === "legacy") {
		H.eq(`${label} → 拒绝体 {error:"auth: 权限不足"}`, res.json?.error, "auth: 权限不足");
	} else {
		H.eq(`${label} → Status.kind`, res.json?.kind, "Status");
		H.eq(`${label} → Status.reason=${expected}`, res.json?.reason, expected);
	}
	H.check(
		`${label} → 拒绝响应不泄露 Bearer 凭据`,
		!String(res.text || "").includes("ant_sa_"),
		String(res.text || "").slice(0, 200),
	);
}

async function expectDeniedNoSideEffect(label, token, tc) {
	const before = snapshot();
	const res = await saReq(token, tc.method, tc.path, tc.body);
	expectDenied(label, res, tc.expect || "legacy");
	if (typeof tc.body?.value === "string" && tc.body.value.length >= 4) {
		H.check(`${label} → 拒绝响应不回显请求凭据值`, !String(res.text || "").includes(tc.body.value), String(res.text || "").slice(0, 200));
	}
	const after = snapshot();
	const changed = changedTables(before, after);
	H.check(
		`${label} → 拒绝后无副作用（DB 快照不变）`,
		changed.length === 0,
		changed.length ? `变化表：${changed.join(",")}` : "",
	);
	return res;
}

function expectCliAccessDoc(label, doc, want) {
	H.eq(`${label} apiVersion`, doc?.apiVersion, V.API_VERSION);
	H.eq(`${label} kind`, doc?.kind, "NodeCLIAccess");
	H.eq(`${label} spec.enabled`, doc?.spec?.enabled, want.enabled);
	H.eq(`${label} spec.scopes`, JSON.stringify(doc?.spec?.scopes), JSON.stringify(want.scopes));
	H.eq(`${label} spec.namespaces`, JSON.stringify(doc?.spec?.namespaces), JSON.stringify(want.namespaces));
	H.check(`${label} 不含凭据材料`, !String(doc && JSON.stringify(doc)).includes("ant_sa_") && doc?.status?.credentialHash === undefined, JSON.stringify(doc));
}

async function provisionNode(name, scopes, namespaces) {
	const created = await localReq("POST", V.P.nodes(), V.envelope("Node", { name }, { namespaces: [NS_ALPHA] }));
	V.expectStatus(`本地管理员(对照) 登记节点 ${name} → 201`, created, 201);
	const nodeId = created.json?.metadata?.uid || "";
	H.check(`节点 ${name} 拿到 uid`, nodeId.length > 0, V.brief(created));

	const tok = await localReq("POST", nodeTokensPath(name), {});
	V.expectStatus(`本地管理员(对照) 签发节点令牌 ${name} → 200`, tok, 200);
	const nodeToken = tok.json?.token || "";
	H.check(`节点 ${name} 令牌明文仅在签发响应出现`, nodeToken.length >= 20, `len=${nodeToken.length}`);
	if (!nodeToken) throw new Error(`节点 ${name} 没有拿到令牌`);

	const initial = await localReq("GET", cliAccessPath(name));
	V.expectStatus(`本地管理员(对照) 读取 ${name} cli-access → 200`, initial, 200);
	H.eq(`节点 ${name} cli-access 初始为停用`, initial.json?.spec?.enabled, false);
	const initialRv = initial.json?.metadata?.resourceVersion || "";
	H.check(`节点 ${name} cli-access 有 CAS 令牌`, typeof initialRv === "string" && initialRv.length > 0, V.brief(initial));

	const put = await localReq("PUT", cliAccessPath(name), cliAccessWrite(name, initialRv, true, scopes, namespaces));
	V.expectStatus(`本地管理员(对照) 开启 ${name} cli-access → 200`, put, 200);
	expectCliAccessDoc(`${name} cli-access 响应`, put.json, { enabled: true, scopes, namespaces });
	H.eq(`节点 ${name} credentialIssued`, put.json?.status?.credentialIssued, true);
	H.eq(`节点 ${name} credentialVersion`, put.json?.status?.credentialVersion, 1);
	H.check(`节点 ${name} cli-access 响应不回显凭据`, !put.text.includes("ant_sa_") && !put.text.includes("credentialHash"), put.text.slice(0, 240));

	const conn = await wsConnect(serverBase, nodeToken);
	const frames = [];
	let closed = null;
	conn.onFrame((f) => frames.push(f));
	conn.onClose((info) => {
		closed = info;
	});
	conn.send(
		N.nodeHello({
			name,
			token: nodeToken,
			namespaces: [NS_ALPHA],
			slots: 1,
			protocolFeatures: [N.FEATURE_LEASE_REJECT, "cli.credential"],
		}),
	);
	const welcome = await N.waitForFrame(frames, (f) => f.type === "welcome", 5000);
	H.check(`节点 ${name} hello 收到 welcome`, !!welcome, closed ? JSON.stringify(closed) : "5s 内未收到 welcome");
	const credFrame = await N.waitForFrame(frames, (f) => f.type === "cli.credential" && f.state === "active", 5000);
	H.check(`节点 ${name} 收到 active cli.credential 帧`, !!credFrame, closed ? JSON.stringify(closed) : JSON.stringify(frames));
	if (!credFrame) throw new Error(`节点 ${name} 没有拿到 cli.credential 帧`);
	const credential = credFrame.credential || "";
	H.check(`节点 ${name} 凭据前缀 ant_sa_`, credential.startsWith("ant_sa_") && credential.length > 20, `len=${credential.length}`);
	H.eq(`节点 ${name} 帧版本`, credFrame.version, 1);
	H.eq(`节点 ${name} 账户名`, credFrame.account?.name, "default");
	H.eq(`节点 ${name} 账户节点名`, credFrame.account?.nodeName, name);
	H.check(`节点 ${name} 帧带 apiBaseUrl`, typeof credFrame.apiBaseUrl === "string" && credFrame.apiBaseUrl.length > 0, JSON.stringify(credFrame));
	conn.send({ type: "cli.credential.ack", version: credFrame.version, state: credFrame.state, accepted: true });

	const afterPut = await localReq("GET", cliAccessPath(name));
	V.expectStatus(`节点 ${name} 读回 cli-access → 200`, afterPut, 200);
	H.check(`节点 ${name} 读回 cli-access 不含凭据`, !afterPut.text.includes(credential) && !afterPut.text.includes("ant_sa_"), afterPut.text.slice(0, 240));
	const nodeRead = await localReq("GET", nodePath(name));
	V.expectStatus(`节点 ${name} 读回 Node → 200`, nodeRead, 200);
	H.check(`节点 ${name} Node 读面不含凭据`, !nodeRead.text.includes(credential) && !nodeRead.text.includes("ant_sa_"), nodeRead.text.slice(0, 240));

	return {
		name,
		nodeId,
		token: nodeToken,
		credential,
		conn,
		frames,
		closed: () => closed,
		cliAccess: put.json,
		cliAccessRv: put.json?.metadata?.resourceVersion || "",
	};
}

async function main() {
	H.startTimer();
	console.log("=== SUITE: node_cli_permissions（V4-D9 Node SA 权限隔离矩阵）===");
	const server = await H.startServer({ suiteName: SUITE, rpId: "localhost" });
	serverBase = server.base;
	localSocket = path.join(server.tmp, "anotify.sock");
	db = new DatabaseSync(server.dbPath);
	db.exec("PRAGMA busy_timeout = 10000");
	const connections = [];

	const adminSeed = H.seed(server.dbPath, "perm-admin", { admin: true });
	const memberSeed = H.seed(server.dbPath, "perm-member");
	H.check("播种 admin/member 会话", !!adminSeed.session && !!memberSeed.session, JSON.stringify({ admin: adminSeed.session, member: memberSeed.session }));

	try {
		H.check("本地 Unix socket 存在", existsSync(localSocket), localSocket);
		const localMe = await localReq("GET", "/v1/auth/me");
		V.expectStatus("本地管理员(对照) GET /v1/auth/me → 200", localMe, 200);
		H.eq("本地管理员(对照) role=admin", localMe.json?.role, "admin");
		H.check("本地管理员(对照) id=local:<uid>", String(localMe.json?.id || "").startsWith("local:"), JSON.stringify(localMe.json));

		const memberMe = await H.req(serverBase, "/v1/auth/me", { session: memberSeed.session });
		V.expectStatus("成员会话 GET /v1/auth/me → 200", memberMe, 200);
		H.eq("成员会话 role=member", memberMe.json?.role, "member");
		const memberId = memberMe.json?.id || memberSeed.uid;
		H.check("成员用户 id 非空", typeof memberId === "string" && memberId.length > 0, String(memberId));
		const adminMe = await H.req(serverBase, "/v1/auth/me", { session: adminSeed.session });
		V.expectStatus("管理员会话 GET /v1/auth/me → 200", adminMe, 200);
		H.eq("管理员会话 role=admin", adminMe.json?.role, "admin");

		for (const p of ["/v1/admin/stats", "/v1/admin/users", "/v1/admin/sessions"]) {
			const r = await localReq("GET", p);
			V.expectStatus(`本地管理员(对照) GET ${p} → 200`, r, 200);
		}
		const localSystemYaml = await localReq("GET", "/v1/system/yaml");
		V.expectStatus("本地管理员(对照) GET /v1/system/yaml → 200", localSystemYaml, 200);

		const nsDocs = {};
		for (const [slug, displayName] of [
			[NS_ALPHA, "Perm Alpha"],
			[NS_BETA, "Perm Beta"],
			[NS_VICTIM, "Perm Victim"],
		]) {
			const r = await localReq("POST", V.P.namespaces(), V.namespaceBody(slug, displayName));
			V.expectStatus(`本地管理员(对照) 创建命名空间 ${slug} → 201`, r, 201);
			H.eq(`命名空间 ${slug} metadata.name`, r.json?.metadata?.name, slug);
			H.check(`命名空间 ${slug} 有 uid/rv`, !!r.json?.metadata?.uid && !!r.json?.metadata?.resourceVersion, V.brief(r));
			nsDocs[slug] = r.json;
		}
		const alphaId = nsDocs[NS_ALPHA]?.metadata?.uid || "";
		const betaId = nsDocs[NS_BETA]?.metadata?.uid || "";
		const victimRv = nsDocs[NS_VICTIM]?.metadata?.resourceVersion || "";
		const alphaNsRv = nsDocs[NS_ALPHA]?.metadata?.resourceVersion || "";
		H.check("alpha/beta 命名空间 id 非空", alphaId.length > 0 && betaId.length > 0, JSON.stringify({ alphaId, betaId }));

		const baseCapCreate = await localReq("POST", V.P.capabilities(NS_ALPHA), V.capabilityBody({ name: "perm-base", namespace: NS_ALPHA }));
		V.expectStatus("本地管理员(对照) 在 alpha 建能力 perm-base → 201", baseCapCreate, 201);
		const baseCap = await localReq("GET", V.P.capability(NS_ALPHA, "perm-base"));
		V.expectStatus("本地管理员(对照) 读 perm-base → 200", baseCap, 200);
		const baseCapRv = baseCap.json?.metadata?.resourceVersion || "";
		V.assertEnvelope("本地管理员(对照) perm-base", baseCap.json, "Capability");

		const betaCapCreate = await localReq("POST", V.P.capabilities(NS_BETA), V.capabilityBody({ name: "perm-beta-base", namespace: NS_BETA }));
		V.expectStatus("本地管理员(对照) 在 beta 建能力 → 201", betaCapCreate, 201);

		const secretValue = "local-secret-v1";
		const secretPut = await localReq("PUT", secretPath(NS_ALPHA, "perm-secret"), { value: secretValue, allowedHosts: [] });
		V.expectStatus("本地管理员(对照) 写命名空间凭据 → 200", secretPut, 200);
		H.eq("凭据读投影 name", secretPut.json?.name, "perm-secret");
		H.check("凭据写响应不回显值", !secretPut.text.includes(secretValue), secretPut.text.slice(0, 200));

		const keyCreate = await localReq("POST", "/v1/keys", { name: "perm-ctrl-key", scopes: ["notify:send"] });
		V.expectStatus("本地管理员(对照) 创建 API Key → 200", keyCreate, 200);
		const keyId = keyCreate.json?.record?.id || "";
		H.check("本地管理员(对照) 拿到 API Key id", keyId.length > 0, V.brief(keyCreate));

		const ctrlNodeCreate = await localReq("POST", V.P.nodes(), V.envelope("Node", { name: NODE_CTRL }, { namespaces: [NS_ALPHA] }));
		V.expectStatus("本地管理员(对照) 登记控制节点 → 201", ctrlNodeCreate, 201);
		const ctrlToken = await localReq("POST", nodeTokensPath(NODE_CTRL), {});
		V.expectStatus("本地管理员(对照) 签发控制节点令牌 → 200", ctrlToken, 200);
		const ctrlDrain = await localReq("POST", nodeDrainPath(NODE_CTRL));
		V.expectStatus("本地管理员(对照) drain 控制节点 → 200", ctrlDrain, 200);
		H.eq("本地管理员(对照) drain 后 draining=true", ctrlDrain.json?.status?.draining, true);

		const rw = await provisionNode(NODE_RW, [SCOPE_READ, SCOPE_WRITE], [NS_ALPHA]);
		const ro = await provisionNode(NODE_RO, [SCOPE_READ], [NS_ALPHA]);
		const none = await provisionNode(NODE_NONE, [SCOPE_READ, SCOPE_WRITE], []);
		for (const n of [rw, ro, none]) connections.push(n.conn);

		const alphaConfig = await localReq("GET", V.P.namespaceConfig(NS_ALPHA));
		V.expectStatus("本地管理员(对照) GET alpha config → 200", alphaConfig, 200);
		const alphaCfgRv = alphaConfig.json?.metadata?.resourceVersion || "";
		const alphaVars = alphaConfig.json?.vars || {};
		const alphaYaml = await localReq("GET", nsYamlPath(NS_ALPHA));
		V.expectStatus("本地管理员(对照) GET alpha yaml → 200", alphaYaml, 200);
		const alphaYamlText = alphaYaml.json?.yaml || "";
		H.check("alpha yaml 是 Namespace 文档", alphaYamlText.includes("kind: Namespace"), alphaYamlText.slice(0, 160));

		const sysConfig = await localReq("GET", V.P.systemConfig());
		V.expectStatus("本地管理员(对照) GET /v1/system/config → 200", sysConfig, 200);
		const sysRv = sysConfig.json?.metadata?.resourceVersion || "";
		const sysRetention = sysConfig.json?.retention || {};
		const systemCfgDenyBody = {
			metadata: { resourceVersion: sysRv },
			retention: {
				eventTtlSec: (sysRetention.eventTtlSec ?? 0) + 1,
				taskTtlSec: (sysRetention.taskTtlSec ?? 0) + 1,
				resultTtlSec: (sysRetention.resultTtlSec ?? 0) + 1,
			},
		};

		const rwNode = await localReq("GET", nodePath(NODE_RW));
		V.expectStatus("本地管理员(对照) GET 节点 rw → 200", rwNode, 200);
		const rwNodeRv = rwNode.json?.metadata?.resourceVersion || "";
		const rwNodeCfg = await localReq("GET", nodeConfigPath(NODE_RW));
		V.expectStatus("本地管理员(对照) GET 节点 rw config → 200", rwNodeCfg, 200);
		const rwCfgRv = rwNodeCfg.json?.metadata?.resourceVersion || "";
		const rwNodeYaml = await localReq("GET", nodeYamlPath(NODE_RW));
		V.expectStatus("本地管理员(对照) GET 节点 rw yaml → 200", rwNodeYaml, 200);
		const rwNodeYamlText = rwNodeYaml.json?.yaml || "";
		H.check("rw 节点 yaml 是 Node 文档", rwNodeYamlText.includes("kind: Node"), rwNodeYamlText.slice(0, 160));

		const rwAccess = await localReq("GET", cliAccessPath(NODE_RW));
		V.expectStatus("本地管理员(对照) GET rw cli-access → 200", rwAccess, 200);
		const rwCliRv = rwAccess.json?.metadata?.resourceVersion || "";

		const memberSessionRow = db.prepare(`SELECT id FROM sessions WHERE user_id = ? ORDER BY created_at LIMIT 1`).get(memberId);
		const memberSessionId = memberSessionRow?.id || "";
		H.check("成员会话 id 存在", memberSessionId.length > 0, JSON.stringify(memberSessionRow));

		const accessBaseline = await localReq("GET", cliAccessPath(NODE_RW));
		const accessBaselineJson = accessBaseline.json;
		const invalidAccessSpecs = [
			{ label: "admin scope", enabled: true, scopes: ["admin"], namespaces: [NS_ALPHA], field: "spec.scopes[0]" },
			{ label: "enabled without scopes", enabled: true, scopes: [], namespaces: [NS_ALPHA], field: "spec.scopes" },
			{ label: "wildcard namespace", enabled: true, scopes: [SCOPE_READ], namespaces: ["*"], field: "spec.namespaces[0]" },
			{ label: "missing namespace", enabled: true, scopes: [SCOPE_READ], namespaces: ["perm-ghost"], field: "spec.namespaces[0]" },
		];
		for (const bad of invalidAccessSpecs) {
			const rv = accessBaselineJson?.metadata?.resourceVersion || "";
			const r = await localReq("PUT", cliAccessPath(NODE_RW), cliAccessWrite(NODE_RW, rv, bad.enabled, bad.scopes, bad.namespaces));
			V.expectReason(`V4-D9 配置拒收 ${bad.label} → 400 value_invalid`, r, 400, "value_invalid");
			H.eq(`V4-D9 配置拒收 ${bad.label} → causes[0].field`, r.json?.details?.causes?.[0]?.field, bad.field);
		}
		const accessAfterInvalid = await localReq("GET", cliAccessPath(NODE_RW));
		V.expectStatus("非法配置后读回 rw cli-access → 200", accessAfterInvalid, 200);
		H.eq(
			"V4-D9 非法配置不改变任何字段/令牌",
			JSON.stringify(accessAfterInvalid.json),
			JSON.stringify(accessBaselineJson),
		);
		const rwStillWorks = await saReq(rw.credential, "GET", V.P.capabilities(NS_ALPHA));
		V.expectStatus("V4-D9 非法配置后 rw 凭据仍可用", rwStillWorks, 200);

		const rwAllowedReads = [
			["alpha capabilities", V.P.capabilities(NS_ALPHA), 200],
			["alpha capability by id path", V.P.capabilities(alphaId), 200],
			["alpha capability detail", V.P.capability(NS_ALPHA, "perm-base"), 200],
			["alpha stats", V.P.namespaceStats(NS_ALPHA), 200],
			["alpha deployments", V.P.deployments(NS_ALPHA), 200],
			["alpha config", V.P.namespaceConfig(NS_ALPHA), 200],
			["alpha yaml", nsYamlPath(NS_ALPHA), 200],
			["alpha namespace object", V.P.namespace(NS_ALPHA), 200],
			["cluster stats by ns", V.P.stats(NS_ALPHA), 200],
			["cluster orphans by ns", V.P.orphans(NS_ALPHA), 200],
			["capability templates", V.P.capabilityTemplates(), 200],
			["nodes list", V.P.nodes(), 200],
			["node detail", nodePath(NODE_RW), 200],
			["node config", nodeConfigPath(NODE_RW), 200],
			["node yaml", nodeYamlPath(NODE_RW), 200],
			["node cli-access self read", cliAccessPath(NODE_RW), 200],
		];
		for (const [label, p, want] of rwAllowedReads) {
			const r = await saReq(rw.credential, "GET", p);
			V.expectStatus(`V4-D9 rw 允许读 ${label} → ${want}`, r, want);
			H.check(`V4-D9 rw 读 ${label} 不含 SA 凭据`, !String(r.text || "").includes("ant_sa_"), String(r.text || "").slice(0, 160));
		}
		const rwCapList = await saReq(rw.credential, "GET", V.P.capabilities(NS_ALPHA));
		H.check("rw 列表包含基线能力 perm-base", (V.itemNames(rwCapList) || []).includes("perm-base"), JSON.stringify(V.itemNames(rwCapList)));
		const rwNodesList = await saReq(rw.credential, "GET", V.P.nodes());
		H.check("rw 可读节点列表且包含 rw 节点", (V.itemNames(rwNodesList) || []).includes(NODE_RW), JSON.stringify(V.itemNames(rwNodesList)));

		const rwCapCreate = await saReq(rw.credential, "POST", V.P.capabilities(NS_ALPHA), V.capabilityBody({ name: "perm-sa-cap", namespace: NS_ALPHA }));
		V.expectStatus("V4-D9 rw 在白名单 ns 建能力 → 201", rwCapCreate, 201);
		V.assertEnvelope("V4-D9 建出的能力 perm-sa-cap", rwCapCreate.json, "Capability");
		const saCapRv = rwCapCreate.json?.metadata?.resourceVersion || "";
		const rwSourceCreate = await saReq(
			rw.credential,
			"POST",
			V.P.sources(NS_ALPHA),
			V.sourceBody({ name: "perm-sa-src", namespace: NS_ALPHA, kind: "manual", enabled: true }),
		);
		V.expectStatus("V4-D9 rw 在白名单 ns 建源 → 201", rwSourceCreate, 201);
		V.assertEnvelope("V4-D9 建出的源 perm-sa-src", rwSourceCreate.json, "Source");
		const saSrcRv = rwSourceCreate.json?.metadata?.resourceVersion || "";
		const rwCapRead = await saReq(rw.credential, "GET", V.P.capability(NS_ALPHA, "perm-sa-cap"));
		V.expectStatus("V4-D9 rw 读回新能力 → 200", rwCapRead, 200);
		const rwSrcRead = await saReq(rw.credential, "GET", V.P.source(NS_ALPHA, "perm-sa-src"));
		V.expectStatus("V4-D9 rw 读回新源 → 200", rwSrcRead, 200);

		const rwForbiddenMatrix = [
			{
				group: "节点写动作",
				id: "node-create",
				method: "POST",
				path: V.P.nodes(),
				body: V.envelope("Node", { name: "perm-sa-evil" }, { namespaces: [NS_ALPHA] }),
				expect: "legacy",
			},
			{
				group: "节点写动作",
				id: "node-patch",
				method: "PATCH",
				path: nodePath(NODE_RW),
				body: V.envelope("Node", { name: NODE_RW, resourceVersion: rwNodeRv }, { tags: ["sa-evil"] }),
				expect: "legacy",
			},
			{
				group: "节点写动作",
				id: "node-delete",
				method: "DELETE",
				path: `${nodePath(NODE_RW)}?resourceVersion=${seg(rwNodeRv)}`,
				expect: "legacy",
			},
			{
				group: "节点写动作",
				id: "node-config-put",
				method: "PUT",
				path: nodeConfigPath(NODE_RW),
				body: { metadata: { resourceVersion: rwCfgRv }, namespaces: [NS_ALPHA], vars: { SA_EVIL: "1" }, limits: rwNodeCfg.json?.limits || {} },
				expect: "legacy",
			},
			{
				group: "节点写动作",
				id: "node-config-batch",
				method: "POST",
				path: "/v1/nodes/config/batch",
				body: { updates: [{ name: NODE_RW, metadata: { resourceVersion: rwCfgRv }, vars: { SA_BATCH: "1" } }] },
				expect: "legacy",
			},
			{
				group: "节点写动作",
				id: "node-yaml-put",
				method: "PUT",
				path: nodeYamlPath(NODE_RW),
				body: { yaml: rwNodeYamlText },
				expect: "legacy",
			},
			{ group: "节点写动作", id: "node-token-issue", method: "POST", path: nodeTokensPath(NODE_RW), body: {}, expect: "legacy" },
			{ group: "节点写动作", id: "node-drain", method: "POST", path: nodeDrainPath(NODE_RW), expect: "legacy" },
			{ group: "节点写动作", id: "node-undrain", method: "POST", path: nodeUndrainPath(NODE_CTRL), expect: "legacy" },
			{
				group: "节点写动作",
				id: "node-reclaim",
				method: "POST",
				path: nodeReclaimPath(NODE_RW, 0),
				body: { confirm: true, reason: "sa-denied-reclaim" },
				expect: "legacy",
			},
			{
				group: "节点写动作",
				id: "node-upgrade",
				method: "POST",
				path: nodeUpgradePath(NODE_RW),
				body: { version: "v-perm-sa-denied", force: true },
				expect: "legacy",
			},
			{
				group: "节点写动作",
				id: "node-cli-access-disable",
				method: "PUT",
				path: cliAccessPath(NODE_RW),
				body: cliAccessWrite(NODE_RW, rwCliRv, false, [], []),
				expect: "legacy",
			},
			{ group: "节点写动作", id: "node-cli-access-rotate", method: "POST", path: nodeCliRotatePath(NODE_RW), body: {}, expect: "legacy" },
			{ group: "系统配置", id: "system-config-get", method: "GET", path: V.P.systemConfig(), expect: "Forbidden" },
			{ group: "系统配置", id: "system-config-put", method: "PUT", path: V.P.systemConfig(), body: systemCfgDenyBody, expect: "Forbidden" },
			{ group: "系统配置", id: "system-yaml-get", method: "GET", path: "/v1/system/yaml", expect: "Forbidden" },
			{ group: "管理后台", id: "admin-stats", method: "GET", path: "/v1/admin/stats", expect: "legacy" },
			{ group: "管理后台", id: "admin-users", method: "GET", path: "/v1/admin/users", expect: "legacy" },
			{ group: "管理后台", id: "admin-sessions", method: "GET", path: "/v1/admin/sessions", expect: "legacy" },
			{
				group: "管理后台",
				id: "admin-user-role",
				method: "PATCH",
				path: `/v1/admin/users/${seg(memberId)}/role`,
				body: { role: "admin" },
				expect: "legacy",
			},
			{
				group: "管理后台",
				id: "admin-user-disable",
				method: "POST",
				path: `/v1/admin/users/${seg(memberId)}/disable`,
				body: {},
				expect: "legacy",
			},
			{ group: "API Key 与会话", id: "keys-list", method: "GET", path: "/v1/keys", expect: "legacy" },
			{ group: "API Key 与会话", id: "keys-create", method: "POST", path: "/v1/keys", body: { name: "sa-evil-key", scopes: ["notify:send"] }, expect: "legacy" },
			{ group: "API Key 与会话", id: "keys-revoke", method: "POST", path: `/v1/keys/${seg(keyId)}/revoke`, expect: "legacy" },
			{ group: "API Key 与会话", id: "auth-me", method: "GET", path: "/v1/auth/me", expect: "legacy" },
			{ group: "API Key 与会话", id: "auth-sessions-list", method: "GET", path: "/v1/auth/sessions", expect: "legacy" },
			{ group: "API Key 与会话", id: "auth-session-delete", method: "DELETE", path: `/v1/auth/sessions/${seg(memberSessionId)}`, expect: "legacy" },
			{
				group: "API Key 与会话",
				id: "cli-auth-session-get",
				method: "GET",
				path: "/v1/cli-auth/sessions/cliauth_missing",
				expect: "legacy",
			},
			{ group: "命名空间管理", id: "namespace-list", method: "GET", path: V.P.namespaces(), expect: "legacy" },
			{
				group: "命名空间管理",
				id: "namespace-create",
				method: "POST",
				path: V.P.namespaces(),
				body: V.namespaceBody("perm-sa-evil-ns", "SA Evil"),
				expect: "legacy",
			},
			{
				group: "命名空间管理",
				id: "namespace-patch",
				method: "PATCH",
				path: V.P.namespace(NS_ALPHA),
				body: V.envelope("Namespace", { name: NS_ALPHA, resourceVersion: alphaNsRv, displayName: "SA Renamed" }, {}),
				expect: "legacy",
			},
			{
				group: "命名空间管理",
				id: "namespace-config-put",
				method: "PUT",
				path: V.P.namespaceConfig(NS_ALPHA),
				body: { metadata: { resourceVersion: alphaCfgRv }, vars: { ...alphaVars, SA_EVIL: "1" } },
				expect: "legacy",
			},
			{
				group: "命名空间管理",
				id: "namespace-yaml-put",
				method: "PUT",
				path: nsYamlPath(NS_ALPHA),
				body: { yaml: alphaYamlText },
				expect: "legacy",
			},
			{
				group: "命名空间管理",
				id: "namespace-delete",
				method: "DELETE",
				path: `${V.P.namespace(NS_VICTIM)}?resourceVersion=${seg(victimRv)}`,
				expect: "legacy",
			},
			{
				group: "命名空间凭据",
				id: "secret-put",
				method: "PUT",
				path: secretPath(NS_ALPHA, "perm-secret"),
				body: { value: "sa-rotated-value", allowedHosts: [] },
				expect: "credential_write_requires_admin",
			},
			{
				group: "命名空间凭据",
				id: "secret-delete",
				method: "DELETE",
				path: secretPath(NS_ALPHA, "perm-secret"),
				expect: "credential_delete_requires_admin",
			},
			{
				group: "命名空间凭据",
				id: "secret-put-new",
				method: "PUT",
				path: secretPath(NS_ALPHA, "sa-new-secret"),
				body: { value: "sa-new-secret-value", allowedHosts: [] },
				expect: "credential_write_requires_admin",
			},
			{ group: "命名空间白名单", id: "other-ns-cap-list", method: "GET", path: V.P.capabilities(NS_BETA), expect: "legacy" },
			{ group: "命名空间白名单", id: "other-ns-cap-list-by-id", method: "GET", path: V.P.capabilities(betaId), expect: "legacy" },
			{ group: "命名空间白名单", id: "other-ns-config", method: "GET", path: V.P.namespaceConfig(NS_BETA), expect: "legacy" },
			{ group: "命名空间白名单", id: "other-ns-secret-list", method: "GET", path: secretsPath(NS_BETA), expect: "legacy" },
			{
				group: "命名空间白名单",
				id: "other-ns-cap-create",
				method: "POST",
				path: V.P.capabilities(NS_BETA),
				body: V.capabilityBody({ name: "perm-beta-evil", namespace: NS_BETA }),
				expect: "legacy",
			},
			{ group: "命名空间白名单", id: "other-ns-stats", method: "GET", path: V.P.stats(NS_BETA), expect: "Forbidden" },
			{ group: "命名空间白名单", id: "other-ns-orphans", method: "GET", path: V.P.orphans(NS_BETA), expect: "Forbidden" },
			{ group: "命名空间白名单", id: "wildcard-stats", method: "GET", path: V.P.stats("*"), expect: "Forbidden" },
			{ group: "命名空间白名单", id: "wildcard-orphans", method: "GET", path: V.P.orphans("*"), expect: "Forbidden" },
		];
		for (const tc of rwForbiddenMatrix) {
			await expectDeniedNoSideEffect(`V4-D9[${tc.group}/${tc.id}]`, rw.credential, tc);
		}
		H.check(
			"V4-D9 被拒 upgrade 未下发 upgrade 帧",
			!rw.frames.some((f) => f.type === "upgrade" && f.targetVersion === "v-perm-sa-denied"),
			JSON.stringify(rw.frames.filter((f) => f.type === "upgrade")),
		);
		H.check(
			"V4-D9 被拒节点写动作后 rw 连接仍在线",
			rw.closed() === null,
			JSON.stringify(rw.closed()),
		);

		const roAllowed = [
			["alpha capabilities", V.P.capabilities(NS_ALPHA)],
			["alpha capability detail", V.P.capability(NS_ALPHA, "perm-base")],
			["alpha stats", V.P.namespaceStats(NS_ALPHA)],
			["alpha config", V.P.namespaceConfig(NS_ALPHA)],
			["alpha yaml", nsYamlPath(NS_ALPHA)],
			["nodes list", V.P.nodes()],
			["node detail", nodePath(NODE_RW)],
			["node cli-access self read", cliAccessPath(NODE_RW)],
			["cluster stats", V.P.stats(NS_ALPHA)],
			["cluster orphans", V.P.orphans(NS_ALPHA)],
			["capability templates", V.P.capabilityTemplates()],
		];
		for (const [label, p] of roAllowed) {
			const r = await saReq(ro.credential, "GET", p);
			V.expectStatus(`V4-D9 ro 允许读 ${label} → 200`, r, 200);
		}

		const roForbiddenMatrix = [
			{
				group: "只读账号写拒绝",
				id: "cap-create",
				method: "POST",
				path: V.P.capabilities(NS_ALPHA),
				body: V.capabilityBody({ name: "perm-ro-cap", namespace: NS_ALPHA }),
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "cap-delete",
				method: "DELETE",
				path: `${V.P.capability(NS_ALPHA, "perm-sa-cap")}?resourceVersion=${seg(saCapRv)}`,
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "cap-deploy",
				method: "POST",
				path: V.P.capabilityDeploy(NS_ALPHA, "perm-base"),
				body: {},
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "source-create",
				method: "POST",
				path: V.P.sources(NS_ALPHA),
				body: V.sourceBody({ name: "perm-ro-src", namespace: NS_ALPHA, kind: "manual", enabled: true }),
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "source-delete",
				method: "DELETE",
				path: `${V.P.source(NS_ALPHA, "perm-sa-src")}?resourceVersion=${seg(saSrcRv)}`,
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "source-fire",
				method: "POST",
				path: V.P.sourceFire(NS_ALPHA, "perm-sa-src"),
				body: { payload: { probe: "ro-denied" } },
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "task-cancel",
				method: "POST",
				path: V.P.taskCancel(NS_ALPHA, "tsk_perm_ro_missing"),
				body: {},
				expect: "legacy",
			},
			{ group: "只读账号写拒绝", id: "node-drain", method: "POST", path: nodeDrainPath(NODE_RO), expect: "legacy" },
			{
				group: "只读账号写拒绝",
				id: "node-upgrade",
				method: "POST",
				path: nodeUpgradePath(NODE_RW),
				body: { version: "v-perm-ro-denied", force: true },
				expect: "legacy",
			},
			{ group: "只读账号写拒绝", id: "node-token-issue", method: "POST", path: nodeTokensPath(NODE_RW), body: {}, expect: "legacy" },
			{
				group: "只读账号写拒绝",
				id: "node-reclaim",
				method: "POST",
				path: nodeReclaimPath(NODE_RW, 0),
				body: { confirm: true, reason: "ro-denied-reclaim" },
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "node-cli-access-disable",
				method: "PUT",
				path: cliAccessPath(NODE_RW),
				body: cliAccessWrite(NODE_RW, rwCliRv, false, [], []),
				expect: "legacy",
			},
			{ group: "只读账号写拒绝", id: "node-cli-access-rotate", method: "POST", path: nodeCliRotatePath(NODE_RW), body: {}, expect: "legacy" },
			{ group: "只读账号写拒绝", id: "system-config-put", method: "PUT", path: V.P.systemConfig(), body: systemCfgDenyBody, expect: "Forbidden" },
			{ group: "只读账号写拒绝", id: "namespace-create", method: "POST", path: V.P.namespaces(), body: V.namespaceBody("perm-ro-ns", "RO NS"), expect: "legacy" },
			{
				group: "只读账号写拒绝",
				id: "namespace-patch",
				method: "PATCH",
				path: V.P.namespace(NS_ALPHA),
				body: V.envelope("Namespace", { name: NS_ALPHA, resourceVersion: alphaNsRv, displayName: "RO Renamed" }, {}),
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "namespace-config-put",
				method: "PUT",
				path: V.P.namespaceConfig(NS_ALPHA),
				body: { metadata: { resourceVersion: alphaCfgRv }, vars: { ...alphaVars, RO_EVIL: "1" } },
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "namespace-yaml-put",
				method: "PUT",
				path: nsYamlPath(NS_ALPHA),
				body: { yaml: alphaYamlText },
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "namespace-delete",
				method: "DELETE",
				path: `${V.P.namespace(NS_VICTIM)}?resourceVersion=${seg(victimRv)}`,
				expect: "legacy",
			},
			{
				group: "只读账号写拒绝",
				id: "secret-put",
				method: "PUT",
				path: secretPath(NS_ALPHA, "perm-secret"),
				body: { value: "ro-secret-value", allowedHosts: [] },
				expect: "credential_write_requires_admin",
			},
			{
				group: "只读账号写拒绝",
				id: "secret-delete",
				method: "DELETE",
				path: secretPath(NS_ALPHA, "perm-secret"),
				expect: "credential_delete_requires_admin",
			},
			{ group: "只读账号写拒绝", id: "key-create", method: "POST", path: "/v1/keys", body: { name: "ro-key", scopes: ["notify:send"] }, expect: "legacy" },
			{ group: "只读账号写拒绝", id: "key-revoke", method: "POST", path: `/v1/keys/${seg(keyId)}/revoke`, expect: "legacy" },
			{
				group: "只读账号写拒绝",
				id: "auth-session-delete",
				method: "DELETE",
				path: `/v1/auth/sessions/${seg(memberSessionId)}`,
				expect: "legacy",
			},
			{ group: "只读账号写拒绝", id: "admin-stats", method: "GET", path: "/v1/admin/stats", expect: "legacy" },
		];
		for (const tc of roForbiddenMatrix) {
			await expectDeniedNoSideEffect(`V4-D9-ro[${tc.group}/${tc.id}]`, ro.credential, tc);
		}

		const emptyAllowed = await saReq(none.credential, "GET", V.P.nodes());
		V.expectStatus("V4-D9 空 namespaces 账号仍可通过认证读节点列表 → 200", emptyAllowed, 200);
		const emptyForbiddenMatrix = [
			{ group: "空白名单 fail-closed", id: "cap-list", method: "GET", path: V.P.capabilities(NS_ALPHA), expect: "legacy" },
			{ group: "空白名单 fail-closed", id: "cap-list-by-id", method: "GET", path: V.P.capabilities(alphaId), expect: "legacy" },
			{ group: "空白名单 fail-closed", id: "cap-create", method: "POST", path: V.P.capabilities(NS_ALPHA), body: V.capabilityBody({ name: "perm-none-cap", namespace: NS_ALPHA }), expect: "legacy" },
			{ group: "空白名单 fail-closed", id: "ns-stats", method: "GET", path: V.P.namespaceStats(NS_ALPHA), expect: "legacy" },
			{ group: "空白名单 fail-closed", id: "ns-config", method: "GET", path: V.P.namespaceConfig(NS_ALPHA), expect: "legacy" },
			{ group: "空白名单 fail-closed", id: "ns-yaml", method: "GET", path: nsYamlPath(NS_ALPHA), expect: "legacy" },
			{ group: "空白名单 fail-closed", id: "cluster-stats", method: "GET", path: V.P.stats(NS_ALPHA), expect: "Forbidden" },
			{ group: "空白名单 fail-closed", id: "cluster-orphans", method: "GET", path: V.P.orphans(NS_ALPHA), expect: "Forbidden" },
			{ group: "空白名单 fail-closed", id: "secret-put", method: "PUT", path: secretPath(NS_ALPHA, "perm-secret"), body: { value: "none-secret-value", allowedHosts: [] }, expect: "Forbidden" },
		];
		for (const tc of emptyForbiddenMatrix) {
			await expectDeniedNoSideEffect(`V4-D9-failclosed[${tc.group}/${tc.id}]`, none.credential, tc);
		}

		const localPatchNs = await localReq(
			"PATCH",
			V.P.namespace(NS_ALPHA),
			V.envelope("Namespace", { name: NS_ALPHA, resourceVersion: alphaNsRv, displayName: "Alpha Local Control" }, {}),
		);
		V.expectStatus("本地管理员(对照) PATCH 命名空间 alpha → 200", localPatchNs, 200);
		H.eq("本地管理员(对照) 改名落库", localPatchNs.json?.metadata?.displayName, "Alpha Local Control");

		const alphaCfgFresh = await localReq("GET", V.P.namespaceConfig(NS_ALPHA));
		V.expectStatus("本地管理员(对照) 读取 alpha config 新令牌 → 200", alphaCfgFresh, 200);
		const localCfgPut = await localReq("PUT", V.P.namespaceConfig(NS_ALPHA), {
			metadata: { resourceVersion: alphaCfgFresh.json?.metadata?.resourceVersion || "" },
			vars: { ...alphaVars, PERM_CONTROL: "local" },
		});
		V.expectStatus("本地管理员(对照) PUT alpha config → 200", localCfgPut, 200);
		H.eq("本地管理员(对照) 写入的 alpha var 读回", localCfgPut.json?.vars?.PERM_CONTROL, "local");

		const victimFresh = await localReq("GET", V.P.namespace(NS_VICTIM));
		V.expectStatus("本地管理员(对照) 读取待删命名空间 → 200", victimFresh, 200);
		const victimDelete = await localReq(
			"DELETE",
			`${V.P.namespace(NS_VICTIM)}?resourceVersion=${seg(victimFresh.json?.metadata?.resourceVersion || "")}`,
		);
		V.expectStatus("本地管理员(对照) 删除空命名空间 → 204", victimDelete, 204);
		V.expectReason("本地管理员(对照) 删除后 GET 命名空间 → 404", await localReq("GET", V.P.namespace(NS_VICTIM)), 404, "NotFound");

		const sysCfgFresh = await localReq("GET", V.P.systemConfig());
		V.expectStatus("本地管理员(对照) 读取 system config 新令牌 → 200", sysCfgFresh, 200);
		const sysRetentionFresh = sysCfgFresh.json?.retention || {};
		const localSysPut = await localReq("PUT", V.P.systemConfig(), {
			metadata: { resourceVersion: sysCfgFresh.json?.metadata?.resourceVersion || "" },
			retention: {
				eventTtlSec: (sysRetentionFresh.eventTtlSec ?? 0) + 2,
				taskTtlSec: (sysRetentionFresh.taskTtlSec ?? 0) + 2,
				resultTtlSec: (sysRetentionFresh.resultTtlSec ?? 0) + 2,
			},
		});
		V.expectStatus("本地管理员(对照) PUT system config → 200", localSysPut, 200);
		const sysCfgAfter = await localReq("GET", V.P.systemConfig());
		V.expectStatus("本地管理员(对照) 读回 system config → 200", sysCfgAfter, 200);
		H.eq("本地管理员(对照) 保留期修改读回", sysCfgAfter.json?.retention?.eventTtlSec, localSysPut.json?.retention?.eventTtlSec);

		const promote = await localReq("PATCH", `/v1/admin/users/${seg(memberId)}/role`, { role: "admin" });
		V.expectStatus("本地管理员(对照) 提权成员 → 200", promote, 200);
		const memberAfterPromote = await H.req(serverBase, "/v1/auth/me", { session: memberSeed.session });
		V.expectStatus("提权后成员 GET /v1/auth/me → 200", memberAfterPromote, 200);
		H.eq("本地管理员(对照) 提权后 member role=admin", memberAfterPromote.json?.role, "admin");
		const demote = await localReq("PATCH", `/v1/admin/users/${seg(memberId)}/role`, { role: "member" });
		V.expectStatus("本地管理员(对照) 降权成员 → 200", demote, 200);
		const memberAfterDemote = await H.req(serverBase, "/v1/auth/me", { session: memberSeed.session });
		V.expectStatus("降权后成员 GET /v1/auth/me → 200", memberAfterDemote, 200);
		H.eq("本地管理员(对照) 降权后 member role=member", memberAfterDemote.json?.role, "member");

		const keyFresh = await localReq("GET", "/v1/keys");
		V.expectStatus("本地管理员(对照) 读取 API Key 列表 → 200", keyFresh, 200);
		const keyBeforeRevoke = (keyFresh.json?.keys || []).find((k) => k.id === keyId);
		H.eq("V4-D9 被拒撤销后控制 Key 仍可用", keyBeforeRevoke?.enabled, true);
		const keyRevoke = await localReq("POST", `/v1/keys/${seg(keyId)}/revoke`);
		V.expectStatus("本地管理员(对照) 撤销 API Key → 200", keyRevoke, 200);
		const keyAfterRevoke = await localReq("GET", "/v1/keys");
		const keyRevokedRow = (keyAfterRevoke.json?.keys || []).find((k) => k.id === keyId);
		H.eq("本地管理员(对照) 撤销后 Key enabled=false", keyRevokedRow?.enabled, false);

		const secretDelete = await localReq("DELETE", secretPath(NS_ALPHA, "perm-secret"));
		V.expectStatus("本地管理员(对照) 删除命名空间凭据 → 204", secretDelete, 204);
		V.expectReason("本地管理员(对照) 删除后凭据读 → 404", await localReq("GET", secretPath(NS_ALPHA, "perm-secret")), 404, "secret_not_found");

		const ctrlBefore = await localReq("GET", nodePath(NODE_CTRL));
		V.expectStatus("本地管理员(对照) 读取控制节点 → 200", ctrlBefore, 200);
		H.eq("V4-D9 被拒 undrain 后控制节点仍 draining", ctrlBefore.json?.status?.draining, true);
		const undrain = await localReq("POST", nodeUndrainPath(NODE_CTRL));
		V.expectStatus("本地管理员(对照) undrain 控制节点 → 200", undrain, 200);
		H.eq("本地管理员(对照) undrain 后 draining=false", undrain.json?.status?.draining, false);

		const ctrlTokens = await localReq("POST", nodeTokensPath(NODE_CTRL), {});
		V.expectStatus("本地管理员(对照) 重新签发控制节点令牌 → 200", ctrlTokens, 200);
		H.check("本地管理员(对照) 新节点令牌非空", String(ctrlTokens.json?.token || "").length >= 20, V.brief(ctrlTokens));

		const ctrlAccess = await localReq("GET", cliAccessPath(NODE_CTRL));
		V.expectStatus("本地管理员(对照) 读取控制节点 cli-access → 200", ctrlAccess, 200);
		const ctrlEnable = await localReq(
			"PUT",
			cliAccessPath(NODE_CTRL),
			cliAccessWrite(NODE_CTRL, ctrlAccess.json?.metadata?.resourceVersion || "", true, [SCOPE_READ], [NS_ALPHA]),
		);
		V.expectStatus("本地管理员(对照) 开启控制节点 cli-access → 200", ctrlEnable, 200);
		expectCliAccessDoc("控制节点 cli-access", ctrlEnable.json, { enabled: true, scopes: [SCOPE_READ], namespaces: [NS_ALPHA] });
		const ctrlRotate = await localReq("POST", nodeCliRotatePath(NODE_CTRL), {});
		V.expectStatus("本地管理员(对照) 轮换控制节点 cli-access 凭据 → 200", ctrlRotate, 200);
		H.eq("本地管理员(对照) 轮换后 credentialVersion=2", ctrlRotate.json?.status?.credentialVersion, 2);
		H.check("本地管理员(对照) 轮换响应不含凭据", !ctrlRotate.text.includes("ant_sa_"), ctrlRotate.text.slice(0, 160));

		const ctrlCfgGet = await localReq("GET", nodeConfigPath(NODE_CTRL));
		V.expectStatus("本地管理员(对照) 读取控制节点 config → 200", ctrlCfgGet, 200);
		const ctrlCfgPut = await localReq("PUT", nodeConfigPath(NODE_CTRL), {
			metadata: { resourceVersion: ctrlCfgGet.json?.metadata?.resourceVersion || "" },
			namespaces: [NS_ALPHA],
			vars: { PERM_CONTROL: "1" },
			limits: {},
		});
		V.expectStatus("本地管理员(对照) PUT 控制节点 config → 200", ctrlCfgPut, 200);
		H.eq("本地管理员(对照) 写入节点 vars 读回", ctrlCfgPut.json?.vars?.PERM_CONTROL, "1");
		H.check("本地管理员(对照) 节点配置不含凭据", !ctrlCfgPut.text.includes("ant_sa_"), ctrlCfgPut.text.slice(0, 160));

		const reclaim = await localReq("POST", nodeReclaimPath(NODE_RW, 0), { confirm: true, reason: "local-control-reclaim" });
		V.expectStatus("本地管理员(对照) 回收空闲槽位 → 200", reclaim, 200);
		H.eq("本地管理员(对照) 空闲槽位回收状态", reclaim.json?.status, "already_idle");

		const upgrade = await localReq("POST", nodeUpgradePath(NODE_RW), { version: "v-perm-control", force: true });
		V.expectStatus("本地管理员(对照) 下发节点升级 → 200", upgrade, 200);
		H.eq("本地管理员(对照) 升级动作状态 sent", upgrade.json?.status, "sent");
		const upgradeFrame = await N.waitForFrame(
			rw.frames,
			(f) => f.type === "upgrade" && f.targetVersion === "v-perm-control",
			3000,
		);
		H.check("本地管理员(对照) 节点收到 upgrade 帧", !!upgradeFrame, JSON.stringify(rw.frames.filter((f) => f.type === "upgrade")));

		const ctrlFresh = await localReq("GET", nodePath(NODE_CTRL));
		V.expectStatus("本地管理员(对照) 删除前读取控制节点 → 200", ctrlFresh, 200);
		const ctrlDelete = await localReq(
			"DELETE",
			`${nodePath(NODE_CTRL)}?resourceVersion=${seg(ctrlFresh.json?.metadata?.resourceVersion || "")}`,
		);
		V.expectStatus("本地管理员(对照) 删除控制节点 → 204", ctrlDelete, 204);
		V.expectReason("本地管理员(对照) 删除后节点读 → 404", await localReq("GET", nodePath(NODE_CTRL)), 404, "NotFound");

		const noCred = await H.req(serverBase, V.P.capabilities(NS_ALPHA));
		V.expectStatus("V4-D9 无凭据访问资源域 → 401", noCred, 401);
		H.check("V4-D9 无凭据拒绝体有 error", typeof noCred.json?.error === "string" && noCred.json.error.length > 0, noCred.text.slice(0, 160));
		const badCred = await H.req(serverBase, V.P.capabilities(NS_ALPHA), { key: "ant_sa_not_a_real_credential" });
		V.expectStatus("V4-D9 无效 Node SA 凭据 → 401", badCred, 401);
		H.check("V4-D9 无效凭据拒绝体有 error", typeof badCred.json?.error === "string" && badCred.json.error.length > 0, badCred.text.slice(0, 160));
		H.check("V4-D9 无效凭据拒绝体不回显呈上的凭据", !badCred.text.includes("ant_sa_not_a_real_credential"), badCred.text.slice(0, 160));
	} finally {
		for (const c of connections) {
			c.close();
		}
		if (db) db.close();
		server.stop();
	}

	const passed = H.summary(SUITE);
	process.exitCode = passed ? 0 : 1;
	setTimeout(() => process.exit(process.exitCode), 3000).unref();
}

main().catch((e) => {
	console.error(e);
	H.bad("套件异常终止", String(e && e.stack ? e.stack : e).slice(0, 800));
	H.summary(SUITE);
	process.exit(1);
});
