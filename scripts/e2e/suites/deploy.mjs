#!/usr/bin/env node
/* SUITE: deploy — v4 部署模型（能力产物 / 人工部署动作 / 内容通道 / 部署事实读模型）
 *
 * 这一层验的是**中枢自己的承诺**：
 *   能力定义（+ run 块）→ 编译成内容寻址的产物（digest）→「人工部署」把部署意图
 *   写成事实并把 refs 推给在线节点 → 节点用自己的节点令牌来取**这份 digest 的正文**
 *   → 回执后才算 applied。
 *
 * v4 与 v3 的三处根本差别（本套件的断言都按 v4 口径）：
 *   1. **部署是动作不是资源**：`POST /v1/namespaces/{ns}/capabilities/{name}/deploy`
 *      （v3 的 `POST /v1/deployments` 已退役 → 现在只有 GET，写方法 405）。
 *   2. **目标节点写名字**：`{nodes: ["node-a"]}` 是 `metadata.name`（契约
 *      CapabilityDeployRequest 的口径；#348 修好了旧实现只认 id 的分叉），id 也兼容。
 *   3. **内容通道是节点令牌**：`GET /v1/node/capabilities/{digest}`（不是会话），
 *      只有「已部署到这台节点」的内容可读：未部署 → 403，不存在 → 404。
 *
 * 覆盖：
 *   1. 内置模板 10 个（id 冻结、每个都带 fields/script/requires、script 带 shebang）
 *   2. 建能力带 run → 201 + digest；默认读面**不含**脚本正文，?includeBody=true 才有
 *   3. 内容寻址：同内容省略版本 → 复用同一行/同一 digest；显式版本 → 新行、新 digest
 *   4. 非法 run（入口无 shebang）→ 400 invalid_artifact，且能力**没有被建出来**
 *   5. 缺实现（spec 里没有 run）→ 400 impl_missing
 *   6. 部署到离线节点（**按名字**）→ 200、sent=false、行仍是 pending；按 **id** 也认
 *   7. 未知节点名 / 未知能力 / 未登录 / body 未知字段 → 404 / 404 / 401 / 400
 *   8. 在线节点：sent=true 且节点真收到 capability.deploy 帧；回执 applied 后行变 applied
 *   9. 幂等：同一 (节点, 能力) 重复部署不建第二行
 *  10. 内容通道：本节点已部署 → 200 + canonical JSON；**别的**在线节点 → 403；
 *      未知 digest → 404；会话 Cookie → 401；非 GET → 405
 *  11. 部署事实读模型：GET 只有读；POST/DELETE 显式 405（写入口已随 v3 退役）
 *
 * 纪律：不睡固定时长，异步结论一律「轮询 + 上限」；负向用例断言具体状态码 + reason。
 */
import { createHash } from "node:crypto";

import * as H from "../lib/harness.mjs";
import * as N from "../lib/nodes.mjs";
import * as V from "../lib/v4.mjs";

const SUITE = "deploy";
const NS = V.DEFAULT_NS;

// 契约 CONTRACT-artifact §8 冻结的 10 个模板 id：写死是有意的 —— 少一个/多一个都
// 意味着控制台表单与后端脱节。
const TEMPLATE_IDS = [
	"script.blank",
	"script.http",
	"script.git",
	"script.test",
	"script.notify",
	"agent.tui",
	"agent.claude",
	"agent.codex",
	"agent.pi",
	"agent.custom",
];

// 一份合法产物：执行方式是**直接 exec**（不经 shell），所以入口首行必须是 shebang。
const OK_SCRIPT = "#!/bin/bash\nset -euo pipefail\necho hello\n";

// machineConfigHash 复算中枢的机器配置内容哈希（protocol.MachineConfigHash 的同一份算法）。
// 空 vars + 缺省 limits（total=1, perCapability={}）→ 归一成同一串 canonical JSON。
// 本套件用它让 mock 节点回一个**正确**的 config.applied（错误 hash 会被 grant 以
// config_not_applied 拒绝，那条边界在 ws_protocol 里钉）。
function machineConfigHash(vars = {}, total = 1, perCapability = {}) {
	const canonical = JSON.stringify({ vars, limits: { total, perCapability } });
	return "sha256:" + createHash("sha256").update(canonical).digest("hex");
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// pollUntil 是「等异步结论」的统一入口；超时抛错（返回 null 会让调用方漏断言）。
async function pollUntil(what, fn, { timeoutMs = 8000, intervalMs = 75 } = {}) {
	const deadline = Date.now() + timeoutMs;
	let last = null;
	for (;;) {
		last = await fn();
		if (last) return last;
		if (Date.now() > deadline) {
			throw new Error(`等待超时（${timeoutMs}ms）：${what}\n最后一次观察: ${JSON.stringify(last)}`);
		}
		await sleep(intervalMs);
	}
}

async function waitNodeConfigured(base, session, name) {
	return pollUntil(
		`节点 ${name} 在线且配置已对齐`,
		async () => {
			const r = await H.req(base, V.P.node(name), { session });
			const st = r.json?.status || {};
			return r.status === 200 && st.online === true && !!st.appliedRevision && st.appliedRevision === st.configRevision
				? r.json
				: null;
		},
		{ timeoutMs: 5000 },
	);
}

async function registerNode(base, session, name, { tags, namespaces = [NS] } = {}) {
	const spec = { namespaces };
	if (tags !== undefined) spec.tags = tags;
	const created = await H.req(base, "/v1/nodes", {
		session,
		body: V.envelope("Node", { name }, spec),
	});
	V.expectStatus(`登记节点 ${name}`, created, 201);
	const id = created.json?.metadata?.uid;
	H.check(`节点 ${name} 有 uid`, !!id, String(id));
	const tok = await H.req(base, `/v1/nodes/${encodeURIComponent(name)}/tokens`, { session, body: {} });
	V.expectStatus(`签发 ${name} 的令牌`, tok, 200);
	return { name, id, token: tok.json?.token || "", created: created.json };
}

async function connectMockNode(base, session, node, { helloNamespaces = [NS], slots = 1, ackDeploy = false, applyConfig = false } = {}) {
	const conn = await N.wsConnect(base, node.token);
	const frames = [];
	conn.onFrame((f) => {
		frames.push(f);
		if (ackDeploy && f.type === "capability.deploy") {
			conn.send({
				type: "capability.deployed",
				requestId: f.requestId,
				namespace: f.namespace,
				name: f.name,
				version: f.version,
				digest: f.digest,
				status: "applied",
			});
		}
	});
	conn.send(N.nodeHello({ name: node.name, token: node.token, namespaces: helloNamespaces, slots }));
	const welcome = await pollUntil(
		`节点 ${node.name} 收到 welcome`,
		async () => frames.find((f) => f.type === "welcome"),
		{ timeoutMs: 5000 },
	);
	const handle = { ...node, conn, frames, welcome, slots };
	if (applyConfig) {
		conn.send({ type: "config.applied", revision: welcome.configRevision, hash: machineConfigHash() });
		await waitNodeConfigured(base, session, node.name);
	}
	return handle;
}

// mkMockNode 走真实产品路径登记节点 + 签令牌，再起一条真 WS 会话（v4 hello）。
// 返回 { name, id, token, conn, frames, welcome }。
async function mkMockNode(base, session, name, opts = {}) {
	const node = await registerNode(base, session, name, opts);
	return connectMockNode(base, session, node, opts);
}

function sendDeployAck(node, frame, status, error) {
	const body = {
		type: "capability.deployed",
		requestId: frame.requestId,
		namespace: frame.namespace,
		name: frame.name,
		version: frame.version,
		digest: frame.digest,
		status,
	};
	if (error) body.error = error;
	node.conn.send(body);
}

// deployTo 触发部署动作（nodes 是**节点名**数组，除非显式传 id）。
function deployTo(base, session, capName, nodes, extra = {}) {
	return H.req(base, V.P.capabilityDeploy(NS, capName), {
		session,
		method: "POST",
		body: { nodes, ...extra },
	});
}

// listDeployments 读部署事实读模型（v4：ns 路径 + 裸 {deployments:[…]}，不套信封）。
async function listDeployments(base, session, filter = {}) {
	const q = Object.entries(filter)
		.map(([k, v]) => `${k}=${encodeURIComponent(v)}`)
		.join("&");
	const r = await H.req(base, V.P.deployments(NS) + (q ? `?${q}` : ""), { session });
	if (r.status !== 200) throw new Error(`GET deployments: ${r.status} ${String(r.text).slice(0, 300)}`);
	return r.json?.deployments || [];
}

function placementPath(capName, suffix = "") {
	return `${V.P.capability(NS, capName)}/placement${suffix}`;
}

async function getPlacement(base, session, capName) {
	const r = await H.req(base, placementPath(capName), { session });
	V.expectStatus(`GET placement ${capName} → 200`, r, 200);
	return r;
}

async function putPlacement(base, session, capName, mode, tags = [], rv) {
	const meta = { name: capName };
	if (rv) meta.resourceVersion = rv;
	return H.req(base, placementPath(capName), {
		session,
		method: "PUT",
		body: V.envelope("CapabilityPlacement", meta, { mode, matchTags: tags }),
	});
}

async function syncPlacement(base, session, capName) {
	return H.req(base, placementPath(capName, "/sync"), { session, method: "POST", body: {} });
}

async function getNodeDoc(base, session, name) {
	const r = await H.req(base, V.P.node(name), { session });
	V.expectStatus(`GET 节点 ${name} → 200`, r, 200);
	return r.json || {};
}

async function patchNodeSpec(base, session, name, spec) {
	const node = await getNodeDoc(base, session, name);
	const rv = node.metadata?.resourceVersion;
	return H.req(base, V.P.node(name), {
		session,
		method: "PATCH",
		body: V.envelope("Node", { name, resourceVersion: rv }, spec),
	});
}

async function patchNodeTags(base, session, name, tags) {
	const r = await patchNodeSpec(base, session, name, { tags });
	V.expectStatus(`PATCH 节点 ${name} 标签`, r, 200);
	return r.json || {};
}

function nodeYAMLText(name, rv, tags) {
	const lines = ["apiVersion: anotify/v1", "kind: Node", "metadata:", `  name: ${name}`];
	if (rv) lines.push(`  resourceVersion: ${rv}`);
	lines.push("spec:", "  tags:");
	for (const tag of tags) lines.push(`    - ${tag}`);
	return lines.join("\n") + "\n";
}

async function changeRows(base, session, capName, nodeId) {
	const rows = nodeId ? await listDeployments(base, session, { nodeId }) : await listDeployments(base, session);
	return rows.filter((d) => d.capability === capName);
}

async function waitDeployment(base, session, what, pred, timeoutMs = 8000) {
	return pollUntil(what, async () => (await listDeployments(base, session)).find(pred) || null, { timeoutMs });
}

async function getTaskDoc(base, session, taskId) {
	const r = await H.req(base, V.P.task(NS, taskId), { session });
	if (r.status !== 200) throw new Error(`GET task ${taskId}: ${r.status} ${String(r.text).slice(0, 300)}`);
	return r.json || {};
}

async function createTestTask(base, session, capName, body = {}) {
	const r = await H.req(base, V.P.capabilityTest(NS, capName), { session, method: "POST", body });
	V.expectStatus(`试跑 ${capName} 建出任务 → 200`, r, 200);
	const taskId = r.json?.tasks?.[0]?.taskId || "";
	H.check(`试跑 ${capName} 回执带 taskId`, !!taskId, String(r.text).slice(0, 300));
	return taskId;
}

async function acceptAndGrant(node, taskId) {
	const dispatch = await pollUntil(
		`节点 ${node.name} 收到任务 ${taskId} 的 task.dispatch`,
		async () => node.frames.find((f) => f.type === "task.dispatch" && f.taskId === taskId) || null,
		{ timeoutMs: 5000 },
	);
	node.conn.send({
		type: "task.accept",
		taskId: dispatch.taskId,
		assignmentId: dispatch.assignmentId,
		proposedAttempt: dispatch.proposedAttempt,
		node: node.name,
		slot: 0,
	});
	const grant = await pollUntil(
		`任务 ${taskId} 收到 lease.grant`,
		async () => node.frames.find((f) => f.type === "lease.grant" && f.taskId === taskId) || null,
		{ timeoutMs: 5000 },
	);
	return { dispatch, grant };
}

async function finishMockTask(base, session, node, taskId, { summary = "e2e mock task ok" } = {}) {
	const { dispatch, grant } = await acceptAndGrant(node, taskId);
	const now = new Date().toISOString();
	node.conn.send({
		type: "task.result",
		taskId: grant.taskId,
		attempt: grant.attempt,
		node: node.name,
		leaseId: grant.leaseId,
		phase: "succeeded",
		result: { summary, artifacts: [] },
		startedAt: now,
		finishedAt: now,
	});
	const doc = await pollUntil(
		`任务 ${taskId} 到终态 succeeded`,
		async () => {
			const d = await getTaskDoc(base, session, taskId);
			return d.status?.phase === "succeeded" ? d : null;
		},
		{ timeoutMs: 5000 },
	);
	return { dispatch, grant, doc };
}

async function cancelMockRunningTask(base, session, node, taskId) {
	const requested = await H.req(base, `${V.P.task(NS, taskId)}/cancel`, { session, method: "POST", body: {} });
	V.expectStatus(`取消任务 ${taskId} → 200`, requested, 200);
	const cancel = await pollUntil(
		`任务 ${taskId} 收到 task.cancel`,
		async () => node.frames.find((f) => f.type === "task.cancel" && f.taskId === taskId) || null,
		{ timeoutMs: 5000 },
	);
	node.conn.send({
		type: "cancel.ack",
		taskId: cancel.taskId,
		attempt: cancel.attempt,
		leaseId: cancel.leaseId,
		slot: cancel.slot,
		processGroupReaped: true,
	});
	return pollUntil(
		`任务 ${taskId} 取消后进入 cancelled`,
		async () => {
			const d = await getTaskDoc(base, session, taskId);
			return d.status?.phase === "cancelled" ? d : null;
		},
		{ timeoutMs: 5000 },
	);
}

// ---------- 1. 内置模板 ----------
async function partTemplates(base, session) {
	console.log("--- 1. GET /v1/capability-templates ---");
	const tpl = await H.req(base, V.P.capabilityTemplates(), { session });
	V.expectStatus("GET /v1/capability-templates → 200", tpl, 200);
	const templates = tpl.json?.templates || [];
	H.eq("内置模板正好 10 个（契约 §8 冻结）", templates.length, 10);
	H.eq("模板 id 集合与契约一致", templates.map((t) => t.id).sort(), [...TEMPLATE_IDS].sort());

	const missing = templates.filter(
		(t) =>
			!Object.prototype.hasOwnProperty.call(t, "fields") ||
			!Object.prototype.hasOwnProperty.call(t, "script") ||
			!Object.prototype.hasOwnProperty.call(t, "requires"),
	);
	H.eq("每个模板都有 fields / script / requires 三个键", missing.map((t) => t.id), []);
	const badScript = templates.filter((t) => typeof t.script !== "string" || !t.script.trim().startsWith("#!"));
	H.eq("每个模板的 script 都是带 shebang 的脚本文本", badScript.map((t) => t.id), []);
	const badFields = templates.filter((t) => t.fields !== null && !Array.isArray(t.fields));
	H.eq("fields 要么是数组、要么是 null", badFields.map((t) => t.id), []);
	const agentNoReq = templates.filter((t) => t.category === "agent" && t.id !== "agent.custom" && !(t.requires || []).length);
	H.eq("agent 类模板都声明了 requires（部署期预检）", agentNoReq.map((t) => t.id), []);
}

// ---------- 2/3. 建能力 + 内容寻址 ----------
async function partCreateAndAddressing(base, session) {
	console.log("--- 2/3. 建能力 → 产物 digest / 内容寻址 ---");
	const created = await V.createCapability(
		base,
		session,
		NS,
		V.capabilityBody({
			name: "dep.hello",
			displayName: "部署样例",
			run: { entrypoint: "run.sh", files: { "run.sh": OK_SCRIPT } },
		}),
	);
	V.expectStatus("POST …/capabilities 带 run → 201", created, 201);
	V.assertEnvelope("能力", created.json, "Capability");
	const cap = created.json || {};
	const digest = cap.status?.digest;
	const version = cap.metadata?.version;
	H.check("响应带内容寻址 digest（sha256:<64 hex>）", /^sha256:[0-9a-f]{64}$/.test(String(digest)), String(digest));
	H.check("metadata.version 是正整数", Number.isInteger(version) && version >= 1, String(version));
	H.eq("displayName 落库", cap.metadata?.displayName, "部署样例");
	H.check(
		"status.conditions 四类齐全（Implemented/NodesAvailable/DownstreamResolved/Deployed）",
		["Implemented", "NodesAvailable", "DownstreamResolved", "Deployed"].every((t) =>
			(cap.status?.conditions || []).some((c) => c.type === t),
		),
		JSON.stringify((cap.status?.conditions || []).map((c) => c.type)),
	);

	// 默认读面**不含**脚本正文：一次列表几十条会把页面拖成几百 KB。
	H.check(
		"默认读面剥离脚本正文（spec.run.files 是空对象，不是缺键）",
		cap.spec?.run?.files !== null &&
			typeof cap.spec?.run?.files === "object" &&
			Object.keys(cap.spec.run.files).length === 0,
		JSON.stringify(cap.spec?.run || {}).slice(0, 200),
	);
	const withBody = await H.req(base, `${V.P.capability(NS, "dep.hello")}?includeBody=true`, { session });
	V.expectStatus("?includeBody=true → 200", withBody, 200);
	H.eq(
		"?includeBody=true 时带回脚本正文（自包含产物）",
		withBody.json?.spec?.run?.files?.["run.sh"],
		OK_SCRIPT,
	);

	// 内容寻址：省略版本重复建 = 复用同一行（重试/双击不该在 append-only 表里长出一串行）
	const reup = await V.createCapability(
		base,
		session,
		NS,
		V.capabilityBody({
			name: "dep.hello",
			displayName: "部署样例",
			run: { entrypoint: "run.sh", files: { "run.sh": OK_SCRIPT } },
		}),
	);
	V.expectStatus("同内容省略版本重复建 → 201", reup, 201);
	H.eq("→ 复用同一行（uid 相同）", reup.json?.metadata?.uid, cap.metadata?.uid);
	H.eq("→ digest 相同（内容寻址）", reup.json?.status?.digest, digest);

	// 显式版本永不折叠，且 version 进 digest：同一份正文给 v2 是**新行 + 新 digest**。
	const nextVersion = version + 1;
	const reupV2 = await V.createCapability(
		base,
		session,
		NS,
		V.capabilityBody({
			name: "dep.hello",
			version: nextVersion,
			displayName: "部署样例",
			run: { entrypoint: "run.sh", files: { "run.sh": OK_SCRIPT } },
		}),
	);
	V.expectStatus(`同内容显式 v${nextVersion} → 201`, reupV2, 201);
	H.eq(`→ 新行是 v${nextVersion}`, reupV2.json?.metadata?.version, nextVersion);
	H.check(
		`→ version 进 digest：v${nextVersion} 与 v${version} 的 digest 不同`,
		typeof reupV2.json?.status?.digest === "string" && reupV2.json.status.digest !== digest,
		`${reupV2.json?.status?.digest} vs ${digest}`,
	);

	// 版本族：新版在前（降序），两条都在。
	const versions = await H.req(base, V.P.capabilityVersions(NS, "dep.hello"), { session });
	V.expectStatus("GET …/capabilities/{name}/versions → 200", versions, 200);
	const vs = (V.items(versions) || []).map((it) => it.metadata?.version);
	H.eq("版本族按整数降序", vs, [nextVersion, version]);
	const one = await H.req(base, V.P.capabilityVersion(NS, "dep.hello", version), { session });
	V.expectStatus("按版本取到那一行 → 200", one, 200);
	H.eq("按版本取到的 digest 就是 v1 的", one.json?.status?.digest, digest);

	// 部署走**裸名字**（= 该 name 的最新版）：这里把最新版的 version/digest 一起带出去，
	// 免得部署断言拿 v1 的 digest 去配 v2 的帧（那会看起来像「帧没发」）。
	const latestDigest = reupV2.json?.status?.digest || digest;
	H.check("最新版的 digest 也是 sha256 形状", /^sha256:[0-9a-f]{64}$/.test(String(latestDigest)), String(latestDigest));
	return { name: "dep.hello", version: nextVersion, digest: latestDigest, v1: { version, digest }, uid: cap.metadata?.uid };
}

// ---------- 4/5. 非法 / 缺实现 ----------
async function partRejectedCreates(base, session) {
	console.log("--- 4/5. 非法产物 / 缺实现 ---");
	{
		const bad = await V.createCapability(base, session, NS, {
			apiVersion: V.API_VERSION,
			kind: "Capability",
			metadata: { name: "dep.badshebang" },
			spec: { params: { type: "object" }, next: [], run: { entrypoint: "run.sh", files: { "run.sh": "echo no-shebang\n" } } },
		});
		// v4 的写期拒绝用的是 artifact 的封闭短码（capability.md §6.1），reason 直接是它。
		V.expectReason("入口无 shebang → 400 entrypoint_no_shebang", bad, 400, "entrypoint_no_shebang");
		H.check(
			"文案点名入口文件（运维能直接定位是哪份脚本）",
			/run\.sh/.test(String(bad.json?.message || "")) && /#!/.test(String(bad.json?.message || "")),
			String(bad.json?.message).slice(0, 200),
		);
		const list = await H.req(base, V.P.capabilities(NS), { session });
		const names = V.itemNames(list) || [];
		H.check("非法产物的能力**没有被建出来**（append-only 里不留半成品）", !names.includes("dep.badshebang"), JSON.stringify(names));
	}
	{
		const plain = await V.createCapability(base, session, NS, {
			apiVersion: V.API_VERSION,
			kind: "Capability",
			metadata: { name: "dep.noimpl" },
			spec: { params: { type: "object" }, next: [] },
		});
		// 注意：这里是**实现与契约措辞的分叉**。capability.md §6.1 的表把「没有 run」
		// 记成 impl_missing，但写路径先走 artifact.Normalize（run.files 至少一个文件），
		// 所以线上答案是 files_invalid。产品代码不在本卡范围内（只改 scripts/e2e/**），
		// 断言按**真实行为**钉死 400 + files_invalid，并已作为契约差异上报。
		V.expectReason("缺 run（没有实现）→ 400 files_invalid（契约写 impl_missing，实现没有该分支）", plain, 400, "files_invalid");
		H.check(
			"缺实现错误指向 run.files（可定位）",
			/run\.files/.test(String(plain.json?.message || "")),
			String(plain.json?.message).slice(0, 200),
		);
	}
}

// ---------- 6/7. 部署动作：授权面 / 按名字 / 按 id / 负例 ----------
//
// v4 的部署目标是「**生效命名空间**里有这台节点」才允许写部署意图：生效 =
// hello 申报 ∩ node_configs 授权。一台**从没连过**的节点两半都是空 → 403
// namespace_unauthorized。这不是权限 bug，而是「给一台还没见过面的机器推能力」
// 本来就不该成功（否则部署行会指向一台根本不存在的执行面）。
async function partDeployAuthorization(base, session, cap, neverSeenNode) {
	console.log("--- 6. 部署授权面：从没上线的节点 → 403 ---");
	const r = await deployTo(base, session, cap.name, [neverSeenNode.name]);
	V.expectReason("部署到从未上线的节点 → 403（生效 ns 为空）", r, 403, "Forbidden");
	H.check(
		"403 文案点名 namespace_unauthorized（可定位到「去授权/去上线」）",
		/namespace_unauthorized/.test(String(r.json?.message || "")),
		String(r.json?.message).slice(0, 240),
	);
	H.eq(
		"被拒的部署一行都没建（不留下一条永远推不出去的意图）",
		(await listDeployments(base, session)).length,
		0,
	);
}

// ---------- 7/8/9/10. 在线节点：真发帧 / 回执 / 内容通道 / 幂等 / 离线 ----------
async function partOnlineNodes(base, session, cap, onlineNode, otherNode) {
	console.log("--- 7. 在线节点：sent=true 且节点真收到帧 ---");
	// 节点先对齐机器配置：这是「能不能执行」的前置事实（ws_protocol 里钉错误 hash 的边界）。
	for (const n of [onlineNode, otherNode]) {
		n.conn.send({ type: "config.applied", revision: n.welcome?.configRevision, hash: machineConfigHash() });
	}
	await sleep(150);

	const dep = await deployTo(base, session, cap.name, [onlineNode.name]);
	V.expectStatus("部署到在线节点（按名字）→ 200", dep, 200);
	const outcome = (dep.json?.deployed || [])[0] || {};
	H.eq("部署响应回带解析出的节点 id", outcome.node, onlineNode.id);
	H.check("在线节点：sent=true（中枢真的把帧发出去了）", outcome.sent === true, JSON.stringify(outcome));
	H.eq("响应里的版本就是钉住的那一版", dep.json?.version, cap.version);

	// 节点侧证据：帧里的 refs 与部署响应/读模型是同一组事实。
	const frame = await pollUntil("节点收到 capability.deploy 帧", async () =>
		onlineNode.frames.find((f) => f.type === "capability.deploy" && f.digest === cap.digest),
	);
	H.eq("帧里的 ns 是 slug（不是 ns_ id）", frame.namespace, NS);
	H.eq("帧里的能力名", frame.name, cap.name);
	H.eq("帧里的版本", frame.version, cap.version);
	H.eq("帧里的 digest", frame.digest, cap.digest);
	H.check("帧带 requestId（回执按它配对，同一次重放保持同一个）", typeof frame.requestId === "string" && frame.requestId.length > 0, JSON.stringify(frame));

	const row = await pollUntil("部署行出现在读模型里", async () =>
		(await listDeployments(base, session, { nodeId: onlineNode.id })).find((d) => d.capability === cap.name) || null,
	);
	H.eq("刚推出去的部署行 state=pending（回执未到）", row.state, "pending");
	H.eq("行钉住的 digest 就是产物 digest", row.digest, cap.digest);
	H.check("行 id 与 requestId 是同一份事实", String(outcome.requestId || "").includes(row.id), `${outcome.requestId} vs ${row.id}`);

	console.log("--- 8. 内容通道（节点令牌）：200 / 403 / 404 / 405 ---");
	const content = await H.req(base, `/v1/node/capabilities/${cap.digest}`, { key: onlineNode.token });
	V.expectStatus("已部署节点取产物 → 200", content, 200);
	H.check(
		"产物是 canonical JSON（含 metadata.name/version）",
		content.json?.metadata?.name === cap.name && content.json?.metadata?.version === cap.version,
		JSON.stringify(content.json?.metadata),
	);
	H.eq("产物内联脚本正文（自包含，节点重算 digest 用同一份字节）", content.json?.spec?.run?.files?.["run.sh"], OK_SCRIPT);
	H.eq("产物禁止被缓存（no-store）", content.headers["cache-control"], "no-store");
	H.eq("产物禁止嗅探（nosniff）", content.headers["x-content-type-options"], "nosniff");

	// 另一台在线节点：内容在它的生效 ns 里可见，但**没有**部署给它 → 403。
	// 为什么不是 404：内容确实存在，缺的是给这台机器的部署意图（运维据此去点部署）。
	const other = await H.req(base, `/v1/node/capabilities/${cap.digest}`, { key: otherNode.token });
	V.expectReason("内容可见但未部署到这台节点 → 403", other, 403, "Forbidden");
	H.eq("403 文案指向「未部署」而不是「不存在」", other.json?.message, "capability is not deployed to this node");

	V.expectReason(
		"未知 digest → 404",
		await H.req(base, `/v1/node/capabilities/sha256:${"0".repeat(64)}`, { key: onlineNode.token }),
		404,
		"NotFound",
	);
	{
		const r = await H.req(base, `/v1/node/capabilities/${cap.digest}`, { key: onlineNode.token, method: "POST", body: {} });
		V.expectReason("内容通道非 GET → 405（不是 404：路径存在、方法不对）", r, 405, "MethodNotAllowed");
	}
	V.expectReason(
		"会话 Cookie 取产物 → 401（只认节点令牌）",
		await H.req(base, `/v1/node/capabilities/${cap.digest}`, { session }),
		401,
		"Unauthorized",
	);

	console.log("--- 9. 回执 applied → 行收敛 / status 派生一致 ---");
	onlineNode.conn.send({
		type: "capability.deployed",
		requestId: frame.requestId,
		namespace: NS,
		name: cap.name,
		version: cap.version,
		digest: cap.digest,
		status: "applied",
	});
	const applied = await pollUntil("部署行变成 applied（节点回报 capability.deployed）", async () => {
		const rows = await listDeployments(base, session, { nodeId: onlineNode.id });
		const hit = rows.find((d) => d.capability === cap.name);
		return hit && hit.state === "applied" ? hit : null;
	});
	H.eq("applied 行的 digest 就是产物 digest", applied.digest, cap.digest);

	const capDoc = await H.req(base, V.P.capability(NS, cap.name), { session });
	const deployedCond = (capDoc.json?.status?.conditions || []).find((c) => c.type === "Deployed");
	H.eq("能力 status.Deployed = True（同一份部署事实的另一个投影）", deployedCond?.status, "True");
	H.eq("Deployed 的 reason 是 Valid", deployedCond?.reason, "Valid");
	H.check(
		"能力 status.nodes[] 列出这台节点（deployed）",
		(capDoc.json?.status?.nodes || []).some((n) => n.name === onlineNode.name && n.state === "deployed"),
		JSON.stringify(capDoc.json?.status?.nodes),
	);

	console.log("--- 10. 幂等 / 失败回执 / 离线不再伪造发送 ---");
	// 按 **id** 再部署一次：同一 (节点, 能力) 只有一条期望，且会重推帧（#348 支持 id）。
	const byId = await deployTo(base, session, cap.name, [onlineNode.id]);
	V.expectStatus("对同一 (节点, 能力) 按 id 重复部署 → 200（幂等）", byId, 200);
	H.eq("按 id 解析出的还是这台节点", (byId.json?.deployed || [])[0]?.node, onlineNode.id);
	H.eq(
		"重复部署没有建出第二行（一个能力对一台节点只有一条期望）",
		(await listDeployments(base, session, { nodeId: onlineNode.id })).filter((d) => d.capability === cap.name).length,
		1,
	);

	// 失败回执必须让行**离开** applied：把「取不到产物」伪装成成功是这一层最坏的错。
	const otherDep = await deployTo(base, session, cap.name, [otherNode.name]);
	V.expectStatus("部署到第二台节点 → 200", otherDep, 200);
	const otherFrame = await pollUntil("第二台节点收到帧", async () =>
		otherNode.frames.find((f) => f.type === "capability.deploy" && f.digest === cap.digest),
	);
	otherNode.conn.send({
		type: "capability.deployed",
		requestId: otherFrame.requestId,
		namespace: NS,
		name: cap.name,
		version: cap.version,
		digest: cap.digest,
		status: "failed",
		error: "e2e: simulated fetch failure",
	});
	const failed = await pollUntil("失败回执让行落到 failed", async () => {
		const rows = await listDeployments(base, session, { nodeId: otherNode.id });
		const hit = rows.find((d) => d.capability === cap.name);
		return hit && hit.state === "failed" ? hit : null;
	});
	H.eq("失败回执 → 行 state=failed（不伪装成 applied）", failed.state, "failed");

	// 节点断连 = 会话消失。中枢必须承认「发不出去」：sent=false，且**不改写**最后一次
	// 可信回报（离线不等于「它没持有过这份产物」）。
	onlineNode.conn.close();
	await pollUntil(
		"中枢观察到节点离线（session 表里没了）",
		async () => {
			const r = await deployTo(base, session, cap.name, [onlineNode.name]);
			const o = (r.json?.deployed || [])[0];
			return o && o.sent === false ? o : null;
		},
		{ timeoutMs: 8000 },
	).then(
		(o) => H.check("节点离线后部署结论 sent=false（离线排队，不是失败）", o?.sent === false, JSON.stringify(o)),
		() => H.bad("节点离线后部署结论 sent=false（离线排队，不是失败）", "8s 内没有变成 sent=false"),
	);
	const rowAfterOffline = (await listDeployments(base, session, { nodeId: onlineNode.id })).find((d) => d.capability === cap.name);
	H.eq("离线不抹掉最后一次可信回报（state 仍是 applied）", rowAfterOffline?.state, "applied");

	console.log("--- 11. 部署事实读模型：只有读 ---");
	for (const method of ["POST", "DELETE", "PUT"]) {
		const r = await H.req(base, V.P.deployments(NS), { session, method, body: method === "DELETE" ? undefined : {} });
		V.expectReason(`${method} …/deployments → 405（写入口随 v3 退役）`, r, 405, "MethodNotAllowed");
	}
}

async function partNodeTags(base, session, dbPath) {
	console.log("--- 12. 节点标签三入口校验与往返 ---");
	const badCases = [
		["empty", [""]],
		["spaces", ["   "]],
		["uppercase", ["GPU"]],
		["leading-dash", ["-gpu"]],
		["space", ["bad tag"]],
		["long", ["a".repeat(33)]],
		["duplicate", ["gpu", "gpu"]],
		["toomany", Array.from({ length: 17 }, (_, i) => `tag${i}`)],
	];
	for (const [label, tags] of badCases) {
		const name = `dep-bad-tags-${label}`;
		const r = await H.req(base, "/v1/nodes", {
			session,
			body: V.envelope("Node", { name }, { namespaces: [NS], tags }),
		});
		V.expectReason(`POST 节点非法标签 ${label} → 400`, r, 400, "value_invalid");
		H.eq(`POST 非法标签 ${label} 指向 spec.tags`, r.json?.details?.causes?.[0]?.field, "spec.tags");
	}
	const listAfterBad = await H.req(base, V.P.nodes(), { session });
	H.check(
		"非法标签的节点一个都没建出来",
		!((V.itemNames(listAfterBad) || []).some((n) => String(n).startsWith("dep-bad-tags-"))),
		JSON.stringify(V.itemNames(listAfterBad)),
	);

	const created = await H.req(base, "/v1/nodes", {
		session,
		body: V.envelope("Node", { name: "dep-tag-roundtrip" }, { namespaces: [NS], tags: ["gpu", "zone-1"] }),
	});
	V.expectStatus("POST 合法标签节点 → 201", created, 201);
	H.eq("POST 响应带回 spec.tags", created.json?.spec?.tags, ["gpu", "zone-1"]);
	let doc = await getNodeDoc(base, session, "dep-tag-roundtrip");
	H.eq("GET 节点 spec.tags 往返一致", doc.spec?.tags, ["gpu", "zone-1"]);
	const yamlRead = await H.req(base, `${V.P.node("dep-tag-roundtrip")}/yaml`, { session });
	V.expectStatus("GET 节点 YAML → 200", yamlRead, 200);
	H.check(
		"YAML 读面带 tags",
		/- gpu/.test(String(yamlRead.json?.yaml || "")) && /- zone-1/.test(String(yamlRead.json?.yaml || "")),
		String(yamlRead.json?.yaml),
	);

	const badPatch = await patchNodeSpec(base, session, "dep-tag-roundtrip", { tags: ["GPU"] });
	V.expectReason("PATCH 非法标签 → 400", badPatch, 400, "value_invalid");
	H.eq("PATCH 非法标签指向 spec.tags", badPatch.json?.details?.causes?.[0]?.field, "spec.tags");
	doc = await getNodeDoc(base, session, "dep-tag-roundtrip");
	H.eq("被拒 PATCH 没有改动标签", doc.spec?.tags, ["gpu", "zone-1"]);

	const goodPatch = await patchNodeSpec(base, session, "dep-tag-roundtrip", { tags: ["cpu", "zone-2"] });
	V.expectStatus("PATCH 合法标签 → 200", goodPatch, 200);
	H.eq("PATCH 后响应标签更新", goodPatch.json?.spec?.tags, ["cpu", "zone-2"]);

	const rv = goodPatch.json?.metadata?.resourceVersion;
	const badYaml = await H.req(base, `${V.P.node("dep-tag-roundtrip")}/yaml`, {
		session,
		method: "PUT",
		body: { yaml: nodeYAMLText("dep-tag-roundtrip", rv, ["BAD"]) },
	});
	V.expectReason("PUT YAML 非法标签 → 400", badYaml, 400, "value_invalid");
	H.eq("PUT YAML 非法标签指向 spec.tags", badYaml.json?.details?.causes?.[0]?.field, "spec.tags");
	doc = await getNodeDoc(base, session, "dep-tag-roundtrip");
	H.eq("被拒 YAML 没有改动标签", doc.spec?.tags, ["cpu", "zone-2"]);

	const goodYaml = await H.req(base, `${V.P.node("dep-tag-roundtrip")}/yaml`, {
		session,
		method: "PUT",
		body: { yaml: nodeYAMLText("dep-tag-roundtrip", rv, ["gpu", "zone-1"]) },
	});
	V.expectStatus("PUT YAML 合法标签 → 200", goodYaml, 200);
	doc = await getNodeDoc(base, session, "dep-tag-roundtrip");
	H.eq("YAML 写入后的标签往返一致", doc.spec?.tags, ["gpu", "zone-1"]);
	const keepOut = await patchNodeTags(base, session, "dep-tag-roundtrip", ["tag-check-only"]);
	H.eq("收尾标签避开后续自动放置规则", keepOut.spec?.tags, ["tag-check-only"]);

	const legacyCreate = await H.req(base, "/v1/nodes", {
		session,
		body: V.envelope("Node", { name: "dep-legacy-tags" }, { namespaces: [NS], tags: ["gpu"] }),
	});
	V.expectStatus("登记旧标签测试节点 → 201", legacyCreate, 201);
	V.withDB(dbPath, (db) => {
		db.prepare("UPDATE nodes SET tags = ? WHERE name = ?").run('["BAD","bad","bad",""]', "dep-legacy-tags");
	});
	const legacyDoc = await getNodeDoc(base, session, "dep-legacy-tags");
	H.eq("旧库非法 tags 仍可读（GET 节点不炸）", legacyDoc.spec?.tags, ["BAD", "bad", "bad", ""]);
	const legacyList = await H.req(base, V.P.nodes(), { session });
	V.expectStatus("旧库非法 tags 的节点列表仍可读 → 200", legacyList, 200);
	const legacyYaml = await H.req(base, `${V.P.node("dep-legacy-tags")}/yaml`, { session });
	V.expectStatus("旧库非法 tags 的 YAML 读面仍可读 → 200", legacyYaml, 200);
	const legacyPatch = await patchNodeSpec(base, session, "dep-legacy-tags", { tags: ["fixed"] });
	V.expectStatus("PATCH 修复旧非法标签 → 200", legacyPatch, 200);
	H.eq("修复后的标签往返一致", legacyPatch.json?.spec?.tags, ["fixed"]);
}

async function partManualDefaults(base, session) {
	console.log("--- 13. manual 默认回归 ---");
	const created = await V.createCapability(
		base,
		session,
		NS,
		V.capabilityBody({
			name: "auto.manual",
			run: { entrypoint: "run.sh", files: { "run.sh": OK_SCRIPT } },
		}),
	);
	V.expectStatus("建 manual 默认能力 → 201", created, 201);
	const cap = { name: "auto.manual", version: created.json?.metadata?.version, digest: created.json?.status?.digest };
	const got = await getPlacement(base, session, cap.name);
	V.assertEnvelope("默认 placement", got.json, "CapabilityPlacement");
	H.eq("默认 placement.mode=manual", got.json?.spec?.mode, "manual");
	H.eq("默认 placement.matchTags=[]", got.json?.spec?.matchTags, []);
	H.eq("manual 的 matchedNodes=[]", got.json?.status?.matchedNodes, []);
	H.eq("manual 的 excludedNodes=[]", got.json?.status?.excludedNodes, []);
	H.check("默认 placement 无 resourceVersion", !got.json?.metadata?.resourceVersion, String(got.json?.metadata?.resourceVersion));
	H.eq("manual 能力不会被自动写部署行", (await changeRows(base, session, cap.name)).length, 0);
	const bad = await putPlacement(base, session, cap.name, "manual", ["gpu"]);
	V.expectReason("manual 带 matchTags → 400 value_invalid", bad, 400, "value_invalid");
	const manual = await putPlacement(base, session, cap.name, "manual", []);
	V.expectStatus("PUT manual placement → 200", manual, 200);
	H.eq("PUT manual 后仍无自动部署行", (await changeRows(base, session, cap.name)).length, 0);
}

async function partAutoPlacement(base, session) {
	console.log("--- 14. 自动放置主链：匹配/排除/派发/新版本/新节点/离线重连 ---");
	const localNodes = [];
	const keep = (n) => {
		localNodes.push(n);
		return n;
	};
	try {
		const match = keep(
			await mkMockNode(base, session, "auto-match", {
				tags: ["gpu", "zone-1"],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const mismatch = keep(
			await mkMockNode(base, session, "auto-mismatch", {
				tags: [],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const drain = keep(
			await mkMockNode(base, session, "auto-drain", {
				tags: ["gpu", "zone-1"],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const drainRes = await H.req(base, `${V.P.node("auto-drain")}/drain`, { session, method: "POST", body: {} });
		V.expectStatus("drain 自动放置对照节点 → 200", drainRes, 200);
		const unauth = keep(
			await mkMockNode(base, session, "auto-unauth", {
				tags: ["gpu", "zone-1"],
				namespaces: ["other"],
				helloNamespaces: [NS],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const undeclared = keep(
			await mkMockNode(base, session, "auto-undeclared", {
				tags: ["gpu", "zone-1"],
				namespaces: [NS],
				helloNamespaces: ["other"],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const allReasonDrain = keep(
			await mkMockNode(base, session, "auto-priority-drain", {
				tags: [],
				namespaces: ["other"],
				helloNamespaces: ["other"],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const allReasonDrainRes = await H.req(base, `${V.P.node("auto-priority-drain")}/drain`, {
			session,
			method: "POST",
			body: {},
		});
		V.expectStatus("drain 多原因对照节点 → 200", allReasonDrainRes, 200);
		const notDeclaredWins = keep(
			await mkMockNode(base, session, "auto-priority-notdeclared", {
				tags: [],
				namespaces: ["other"],
				helloNamespaces: ["other"],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const unauthWins = keep(
			await mkMockNode(base, session, "auto-priority-unauth", {
				tags: [],
				namespaces: ["other"],
				helloNamespaces: [NS],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const offline = keep(
			await mkMockNode(base, session, "auto-offline", {
				tags: ["gpu", "zone-1"],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		offline.conn.close();
		await pollUntil(
			"离线对照节点断连落库",
			async () => {
				const d = await getNodeDoc(base, session, offline.name);
				return d.status?.online === false ? d : null;
			},
			{ timeoutMs: 5000 },
		);

		const capV1r = await V.createCapability(
			base,
			session,
			NS,
			V.capabilityBody({
				name: "auto.main",
				run: { entrypoint: "run.sh", files: { "run.sh": "#!/bin/bash\necho auto-main-v1\n" } },
			}),
		);
		V.expectStatus("建 auto.main 能力 → 201", capV1r, 201);
		const capV1 = { name: "auto.main", version: capV1r.json?.metadata?.version, digest: capV1r.json?.status?.digest };
		H.eq("自动放置目标能力建出前没有部署行", (await changeRows(base, session, capV1.name)).length, 0);

		const put = await putPlacement(base, session, capV1.name, "auto", ["zone-1", "gpu"]);
		V.expectStatus("PUT auto placement → 200", put, 200);
		V.assertEnvelope("auto placement 响应", put.json, "CapabilityPlacement");
		H.eq("placement.mode=auto", put.json?.spec?.mode, "auto");
		H.eq("placement.matchTags 往返", put.json?.spec?.matchTags, ["zone-1", "gpu"]);
		H.check("创建返回 resourceVersion 令牌", V.isResourceVersion(put.json?.metadata?.resourceVersion), String(put.json?.metadata?.resourceVersion));

		const matchFrame = await pollUntil(
			"匹配节点收到 capability.deploy",
			async () =>
				match.frames.find((f) => f.type === "capability.deploy" && f.name === capV1.name && f.digest === capV1.digest) || null,
		);
		H.eq("自动部署帧 ns", matchFrame.namespace, NS);
		H.eq("自动部署帧能力名", matchFrame.name, capV1.name);
		H.eq("自动部署帧版本", matchFrame.version, capV1.version);
		H.eq("自动部署帧 digest", matchFrame.digest, capV1.digest);
		H.check("自动部署帧带 requestId", typeof matchFrame.requestId === "string" && matchFrame.requestId.length > 0, JSON.stringify(matchFrame));

		const matchRow = await waitDeployment(
			base,
			session,
			"匹配节点部署行 applied",
			(d) => d.nodeId === match.id && d.capability === capV1.name && d.digest === capV1.digest && d.state === "applied",
		);
		H.eq("匹配节点部署行版本", matchRow.version, capV1.version);
		H.check("部署帧 requestId 对应部署行 id", matchFrame.requestId === `dep_${matchRow.id}`, `${matchFrame.requestId} vs ${matchRow.id}`);
		const content = await H.req(base, `/v1/node/capabilities/${capV1.digest}`, { key: match.token });
		V.expectStatus("自动部署后节点可取产物正文 → 200", content, 200);

		const offlineRow = await waitDeployment(
			base,
			session,
			"离线匹配节点部署行 pending",
			(d) => d.nodeId === offline.id && d.capability === capV1.name && d.digest === capV1.digest,
		);
		H.eq("离线匹配节点部署行 pending", offlineRow.state, "pending");
		for (const [label, node] of [
			["标签不匹配", mismatch],
			["draining", drain],
			["未授权", unauth],
			["未声明", undeclared],
			["多原因 draining", allReasonDrain],
			["多原因未声明", notDeclaredWins],
			["多原因未授权", unauthWins],
		]) {
			H.eq(`${label} 节点不产生部署行`, (await changeRows(base, session, capV1.name, node.id)).length, 0);
		}

		const placement = await getPlacement(base, session, capV1.name);
		const matched = placement.json?.status?.matchedNodes || [];
		const excluded = placement.json?.status?.excludedNodes || [];
		const byName = (arr, name) => arr.find((x) => x.name === name);
		const mMatch = byName(matched, match.name);
		H.check("matchedNodes 含在线匹配节点", !!mMatch, JSON.stringify(matched));
		H.eq("匹配节点 state=deployed", mMatch?.state, "deployed");
		H.eq("匹配节点 online=true", mMatch?.online, true);
		H.eq("匹配节点 tags 回显", mMatch?.tags, ["gpu", "zone-1"]);
		const mOff = byName(matched, offline.name);
		H.check("matchedNodes 含离线匹配节点", !!mOff, JSON.stringify(matched));
		H.eq("离线匹配节点 state=missing（pending 投影）", mOff?.state, "missing");
		H.eq("离线匹配节点 online=false", mOff?.online, false);
		const eMismatch = byName(excluded, mismatch.name);
		H.eq("标签不匹配 excluded reason", eMismatch?.reason, "tag_mismatch");
		H.eq("tag_mismatch missingTags 字典序升序", eMismatch?.missingTags, ["gpu", "zone-1"]);
		H.eq("draining excluded reason", byName(excluded, drain.name)?.reason, "draining");
		H.eq("未授权 excluded reason", byName(excluded, unauth.name)?.reason, "namespace_unauthorized");
		H.eq("未声明 excluded reason", byName(excluded, undeclared.name)?.reason, "namespace_not_declared");
		const eAllDrain = byName(excluded, allReasonDrain.name);
		H.eq("排除原因优先级 draining 最先", eAllDrain?.reason, "draining");
		H.eq("draining 不报 missingTags", eAllDrain?.missingTags, []);
		const eNotDeclaredWins = byName(excluded, notDeclaredWins.name);
		H.eq("排除原因优先级 namespace_not_declared 次之", eNotDeclaredWins?.reason, "namespace_not_declared");
		H.eq("namespace_not_declared 不报 missingTags", eNotDeclaredWins?.missingTags, []);
		const eUnauthWins = byName(excluded, unauthWins.name);
		H.eq("排除原因优先级 namespace_unauthorized 再次之", eUnauthWins?.reason, "namespace_unauthorized");
		H.eq("namespace_unauthorized 不报 missingTags", eUnauthWins?.missingTags, []);

		const badAutoDeploy = await deployTo(base, session, capV1.name, [match.name]);
		V.expectReason("auto 模式人工定向部署 → 409 placement_auto", badAutoDeploy, 409, "placement_auto");
		const badAutoDeployAll = await deployTo(base, session, capV1.name, []);
		V.expectReason("auto 模式人工省略目标部署 → 409 placement_auto", badAutoDeployAll, 409, "placement_auto");
		H.check("409 文案说明自动放置", /自动放置/.test(String(badAutoDeploy.json?.message || "")), String(badAutoDeploy.json?.message));
		H.eq("409 不写额外部署行", (await changeRows(base, session, capV1.name, match.id)).length, 1);

		const task1 = await createTestTask(base, session, capV1.name);
		const done1 = await finishMockTask(base, session, match, task1);
		H.eq("自动部署后任务派发到匹配节点", done1.doc.status?.nodeName, match.name);
		H.eq("自动部署后任务执行成功", done1.doc.status?.phase, "succeeded");
		H.eq("任务绑定最新版本", done1.dispatch.capability?.version, capV1.version);

		const capV2r = await V.createCapability(
			base,
			session,
			NS,
			V.capabilityBody({
				name: capV1.name,
				version: capV1.version + 1,
				run: { entrypoint: "run.sh", files: { "run.sh": "#!/bin/bash\necho auto-main-v2\n" } },
			}),
		);
		V.expectStatus("给 auto.main 发布 v2 → 201", capV2r, 201);
		const capV2 = { name: capV1.name, version: capV2r.json?.metadata?.version, digest: capV2r.json?.status?.digest };
		H.check("v2 digest 与 v1 不同", capV2.digest !== capV1.digest, `${capV2.digest} vs ${capV1.digest}`);
		const matchV2Frame = await pollUntil(
			"匹配节点收到 v2 部署帧",
			async () =>
				match.frames.find((f) => f.type === "capability.deploy" && f.name === capV1.name && f.digest === capV2.digest) || null,
		);
		H.eq("新版本部署帧版本", matchV2Frame.version, capV2.version);
		const matchV2Row = await waitDeployment(
			base,
			session,
			"v2 部署行 applied",
			(d) => d.nodeId === match.id && d.capability === capV1.name && d.digest === capV2.digest && d.state === "applied",
		);
		H.eq("v2 部署行版本", matchV2Row.version, capV2.version);
		const matchRows = await changeRows(base, session, capV1.name, match.id);
		H.check(
			"旧版本部署行保留",
			matchRows.some((d) => d.digest === capV1.digest && d.version === capV1.version && d.state === "applied"),
			JSON.stringify(matchRows),
		);
		H.check("新旧两版行并存", matchRows.some((d) => d.digest === capV2.digest && d.version === capV2.version), JSON.stringify(matchRows));

		const oldTask = await createTestTask(base, session, capV1.name, { version: capV1.version });
		const oldDone = await finishMockTask(base, session, match, oldTask);
		H.eq("旧版任务派发钉住旧 digest", oldDone.dispatch.capability?.digest, capV1.digest);
		H.eq("旧版任务成功", oldDone.doc.status?.phase, "succeeded");
		const latestTask = await createTestTask(base, session, capV1.name);
		const latestDone = await finishMockTask(base, session, match, latestTask);
		H.eq("最新任务派发钉住新 digest", latestDone.dispatch.capability?.digest, capV2.digest);
		H.eq("最新任务成功", latestDone.doc.status?.phase, "succeeded");

		const newNode = keep(
			await mkMockNode(base, session, "auto-new", {
				tags: ["gpu", "zone-1"],
				applyConfig: true,
				ackDeploy: true,
			}),
		);
		const newFrame = await pollUntil(
			"新节点 hello 自动收到匹配能力的部署帧",
			async () =>
				newNode.frames.find((f) => f.type === "capability.deploy" && f.name === capV1.name && f.digest === capV2.digest) || null,
		);
		H.check("新节点部署帧 requestId 非空", typeof newFrame.requestId === "string" && newFrame.requestId.length > 0, JSON.stringify(newFrame));
		const newRow = await waitDeployment(
			base,
			session,
			"新节点部署行 applied",
			(d) => d.nodeId === newNode.id && d.capability === capV1.name && d.digest === capV2.digest && d.state === "applied",
		);
		H.eq("新节点自动部署当前版", newRow.version, capV2.version);

		const offlineConn = keep(await connectMockNode(base, session, offline, { applyConfig: true, ackDeploy: true }));
		const replayFrame = await pollUntil(
			"离线匹配节点重连 hello 后收到部署帧",
			async () =>
				offlineConn.frames.find((f) => f.type === "capability.deploy" && f.name === capV1.name && f.digest === capV1.digest) ||
				offlineConn.frames.find((f) => f.type === "capability.deploy" && f.name === capV1.name && f.digest === capV2.digest) ||
				null,
		);
		const offlineV1Frame = offlineConn.frames.find(
			(f) => f.type === "capability.deploy" && f.name === capV1.name && f.digest === capV1.digest,
		);
		if (offlineV1Frame) {
			H.eq("重放旧 pending 行沿用同一 requestId", offlineV1Frame.requestId, `dep_${offlineRow.id}`);
		}
		H.check("离线节点重连收到部署帧", !!replayFrame, JSON.stringify(offlineConn.frames.map((f) => f.type)));
		const offlineApplied = await waitDeployment(
			base,
			session,
			"离线节点重连后既有行变 applied",
			(d) => d.nodeId === offline.id && d.capability === capV1.name && d.digest === capV2.digest && d.state === "applied",
		);
		H.eq("离线节点重连应用当前版", offlineApplied.version, capV2.version);
	} finally {
		for (const n of localNodes) n.conn?.close?.();
	}
}

async function partPlacementRules(base, session) {
	console.log("--- 15. 标签/规则变化：auto↔manual / 去标签不取消 / 加回重部署 / rehello 不复活 ---");
	const localNodes = [];
	const keep = (n) => {
		localNodes.push(n);
		return n;
	};
	try {
		const flow = keep(
			await mkMockNode(base, session, "flow-match", { tags: ["zone-1", "flow"], applyConfig: true, ackDeploy: true }),
		);
		const non = keep(
			await mkMockNode(base, session, "flow-nonmatch", { tags: ["cpu"], applyConfig: true, ackDeploy: true }),
		);
		const capR = await V.createCapability(
			base,
			session,
			NS,
			V.capabilityBody({
				name: "auto.flow",
				run: { entrypoint: "run.sh", files: { "run.sh": "#!/bin/bash\necho auto-flow\n" } },
			}),
		);
		V.expectStatus("建 auto.flow 能力 → 201", capR, 201);
		const cap = { name: "auto.flow", version: capR.json?.metadata?.version, digest: capR.json?.status?.digest };

		const manualDep = await deployTo(base, session, cap.name, [non.name]);
		V.expectStatus("manual 显式部署到非匹配节点 → 200", manualDep, 200);
		const nonFrame = await pollUntil(
			"非匹配节点收到 manual 部署帧",
			async () => non.frames.find((f) => f.type === "capability.deploy" && f.name === cap.name && f.digest === cap.digest) || null,
		);
		H.eq("manual 部署帧 digest", nonFrame.digest, cap.digest);
		await waitDeployment(
			base,
			session,
			"非匹配节点 manual 部署行 applied",
			(d) => d.nodeId === non.id && d.capability === cap.name && d.digest === cap.digest && d.state === "applied",
		);

		const putAuto = await putPlacement(base, session, cap.name, "auto", ["zone-1", "flow"]);
		V.expectStatus("PUT auto placement flow → 200", putAuto, 200);
		const rvAuto = putAuto.json?.metadata?.resourceVersion;
		await pollUntil(
			"匹配节点收到自动部署帧",
			async () => flow.frames.find((f) => f.type === "capability.deploy" && f.name === cap.name && f.digest === cap.digest) || null,
		);
		await waitDeployment(
			base,
			session,
			"匹配节点自动部署行 applied",
			(d) => d.nodeId === flow.id && d.capability === cap.name && d.digest === cap.digest && d.state === "applied",
		);
		H.eq("manual→auto 移除不匹配节点的部署行", (await changeRows(base, session, cap.name, non.id)).length, 0);
		H.eq("匹配节点自动部署行保留", (await changeRows(base, session, cap.name, flow.id)).length, 1);

		const toManual = await putPlacement(base, session, cap.name, "manual", [], rvAuto);
		V.expectStatus("auto→manual → 200", toManual, 200);
		const rvManual = toManual.json?.metadata?.resourceVersion;
		H.check("auto→manual resourceVersion 前进", rvManual !== rvAuto && V.isResourceVersion(rvManual), `${rvAuto} -> ${rvManual}`);
		H.eq("auto→manual 保留匹配节点部署行", (await changeRows(base, session, cap.name, flow.id)).length, 1);
		const manualAgain = await deployTo(base, session, cap.name, [flow.name]);
		V.expectStatus("切回 manual 后可人工部署 → 200", manualAgain, 200);
		H.eq("人工部署响应仍给 sent=true", (manualAgain.json?.deployed || [])[0]?.sent, true);
		const manualNon = await deployTo(base, session, cap.name, [non.name]);
		V.expectStatus("manual 人工部署到非匹配节点 → 200", manualNon, 200);
		await waitDeployment(
			base,
			session,
			"manual 人工部署非匹配节点行 applied",
			(d) => d.nodeId === non.id && d.capability === cap.name && d.state === "applied",
		);
		H.eq("manual 人工部署到非匹配节点产生行", (await changeRows(base, session, cap.name, non.id)).length, 1);

		const toAuto = await putPlacement(base, session, cap.name, "auto", ["zone-1", "flow"], rvManual);
		V.expectStatus("manual→auto → 200", toAuto, 200);
		H.eq("manual→auto 移除非匹配节点人工部署行", (await changeRows(base, session, cap.name, non.id)).length, 0);
		H.check("manual→auto 保留匹配节点行", (await changeRows(base, session, cap.name, flow.id)).length >= 1, "匹配节点行消失");

		const runningTask = await createTestTask(base, session, cap.name);
		const { grant: runGrant } = await acceptAndGrant(flow, runningTask);
		H.check("运行中任务拿到 lease.grant", !!runGrant.leaseId, JSON.stringify(runGrant));
		const runningDoc = await pollUntil(
			"自动放置任务进入 running",
			async () => {
				const d = await getTaskDoc(base, session, runningTask);
				return d.status?.phase === "running" && d.status?.attempt >= 1 ? d : null;
			},
		);
		H.eq("运行中任务绑定 flow 节点", runningDoc.status?.nodeName, flow.name);

		await patchNodeTags(base, session, flow.name, ["cpu-removed"]);
		await pollUntil(
			"去掉标签后部署行被移除",
			async () => ((await changeRows(base, session, cap.name, flow.id)).length === 0 ? true : null),
		);
		H.eq("去掉标签 → 该节点部署行移除", (await changeRows(base, session, cap.name, flow.id)).length, 0);
		H.eq("去标签不取消运行中任务", (await getTaskDoc(base, session, runningTask)).status?.phase, "running");

		const statusDrop = await getPlacement(base, session, cap.name);
		const excludedFlow = (statusDrop.json?.status?.excludedNodes || []).find((x) => x.name === flow.name);
		H.eq("去标签后 placement 列出 tag_mismatch", excludedFlow?.reason, "tag_mismatch");
		H.eq("tag_mismatch missingTags 字典序升序点名 flow", excludedFlow?.missingTags, ["flow", "zone-1"]);
		H.check(
			"去标签后 matchedNodes 不再含该节点",
			!(statusDrop.json?.status?.matchedNodes || []).some((x) => x.name === flow.name),
			JSON.stringify(statusDrop.json?.status?.matchedNodes),
		);

		const cancelled = await cancelMockRunningTask(base, session, flow, runningTask);
		H.eq("清理运行中任务", cancelled.status?.phase, "cancelled");

		const pendingTask = await createTestTask(base, session, cap.name);
		const gotDispatch = await V.tryPoll(
			async () => flow.frames.some((f) => f.type === "task.dispatch" && f.taskId === pendingTask),
			{ timeoutMs: 600 },
		);
		H.check("去标签后新任务不被派给该节点", !gotDispatch, "仍收到 task.dispatch 帧");
		const pendingDoc = await getTaskDoc(base, session, pendingTask);
		H.eq("去标签后新任务停在 pending", pendingDoc.status?.phase, "pending");
		H.eq("去标签后新任务未授权", pendingDoc.status?.attempt, 0);
		H.check("去标签后新任务未绑定节点", !pendingDoc.status?.nodeName, String(pendingDoc.status?.nodeName));

		const deployFramesBefore = flow.frames.filter((f) => f.type === "capability.deploy" && f.name === cap.name).length;
		flow.conn.send(N.nodeHello({ name: flow.name, token: flow.token, namespaces: [NS], slots: 1 }));
		await pollUntil(
			"rehello 后收到第二个 welcome",
			async () => (flow.frames.filter((f) => f.type === "welcome").length >= 2 ? true : null),
		);
		const revived = await V.tryPoll(
			async () => (await changeRows(base, session, cap.name, flow.id)).length > 0,
			{ timeoutMs: 400 },
		);
		H.check("去标签后 rehello 不复活部署行", !revived, "部署行被复活");
		H.eq(
			"rehello 后不再推已移除部署的帧",
			flow.frames.filter((f) => f.type === "capability.deploy" && f.name === cap.name).length,
			deployFramesBefore,
		);

		await patchNodeTags(base, session, flow.name, ["zone-1", "flow"]);
		const restored = await waitDeployment(
			base,
			session,
			"加回标签后自动部署行恢复",
			(d) => d.nodeId === flow.id && d.capability === cap.name && d.digest === cap.digest && d.state === "applied",
		);
		H.eq("加回标签重推到当前版本", restored.version, cap.version);
		const resumedTask = await createTestTask(base, session, cap.name);
		const resumedDone = await finishMockTask(base, session, flow, resumedTask);
		H.eq("加回标签后新任务成功派发执行", resumedDone.doc.status?.phase, "succeeded");
		H.eq("加回标签后派发到原节点", resumedDone.doc.status?.nodeName, flow.name);
	} finally {
		for (const n of localNodes) n.conn?.close?.();
	}
}

async function partPlacementFailure(base, session) {
	console.log("--- 16. 自动部署失败 / 同步重试 / 周期同步不重复 ---");
	const localNodes = [];
	try {
		const failNode = await mkMockNode(base, session, "auto-fail", {
			tags: ["fail"],
			applyConfig: true,
			ackDeploy: false,
		});
		localNodes.push(failNode);
		const capR = await V.createCapability(
			base,
			session,
			NS,
			V.capabilityBody({
				name: "auto.fail",
				run: { entrypoint: "run.sh", files: { "run.sh": "#!/bin/bash\necho auto-fail\n" } },
			}),
		);
		V.expectStatus("建 auto.fail 能力 → 201", capR, 201);
		const cap = { name: "auto.fail", version: capR.json?.metadata?.version, digest: capR.json?.status?.digest };
		const put = await putPlacement(base, session, cap.name, "auto", ["fail"]);
		V.expectStatus("PUT auto placement fail → 200", put, 200);
		const placementRV = put.json?.metadata?.resourceVersion;
		const firstFrame = await pollUntil(
			"失败对照节点收到部署帧",
			async () => failNode.frames.find((f) => f.type === "capability.deploy" && f.name === cap.name && f.digest === cap.digest) || null,
		);
		const pendingRow = await waitDeployment(
			base,
			session,
			"失败对照节点部署行 pending",
			(d) => d.nodeId === failNode.id && d.capability === cap.name && d.digest === cap.digest,
		);
		H.eq("回执前部署行 pending", pendingRow.state, "pending");
		sendDeployAck(failNode, firstFrame, "failed", "e2e simulated failure");
		const failedRow = await waitDeployment(
			base,
			session,
			"失败回执让部署行落到 failed",
			(d) => d.id === pendingRow.id && d.state === "failed",
		);
		H.check("failed 行保留失败原因", String(failedRow.reason || "").includes("e2e simulated failure"), String(failedRow.reason));
		const framesBeforePeriodic = failNode.frames.filter((f) => f.type === "capability.deploy" && f.name === cap.name).length;
		const rowsBeforePeriodic = await changeRows(base, session, cap.name, failNode.id);
		await sleep(6500);
		H.eq(
			"周期同步不重推 failed 行",
			failNode.frames.filter((f) => f.type === "capability.deploy" && f.name === cap.name).length,
			framesBeforePeriodic,
		);
		H.eq(
			"周期同步不改写/重建 failed 行",
			(await changeRows(base, session, cap.name, failNode.id)).map((d) => `${d.id}:${d.state}:${d.reason}`),
			rowsBeforePeriodic.map((d) => `${d.id}:${d.state}:${d.reason}`),
		);

		const sync = await syncPlacement(base, session, cap.name);
		V.expectStatus("POST placement/sync → 200", sync, 200);
		V.assertEnvelope("placement sync 响应", sync.json, "CapabilityPlacement");
		H.eq("sync 不改 placement resourceVersion", sync.json?.metadata?.resourceVersion, placementRV);
		const retriedRow = await waitDeployment(
			base,
			session,
			"显式 sync 重置 failed 行为 pending",
			(d) => d.id === failedRow.id && d.state === "pending",
		);
		H.eq("重置后 reason 清空", retriedRow.reason, "");
		const retryFrame = await pollUntil(
			"显式 sync 重推 capability.deploy",
			async () => {
				const frames = failNode.frames.filter((f) => f.type === "capability.deploy" && f.name === cap.name);
				return frames.length > framesBeforePeriodic ? frames[frames.length - 1] : null;
			},
		);
		H.eq("重推帧沿用同一 requestId", retryFrame.requestId, firstFrame.requestId);
		H.eq("重推行 id 未变", retriedRow.id, failedRow.id);
		const framesAfterRetry = failNode.frames.filter((f) => f.type === "capability.deploy" && f.name === cap.name).length;
		const secondSync = await syncPlacement(base, session, cap.name);
		V.expectStatus("重复 POST placement/sync → 200", secondSync, 200);
		const pushedAgain = await V.tryPoll(
			async () => failNode.frames.filter((f) => f.type === "capability.deploy" && f.name === cap.name).length > framesAfterRetry,
			{ timeoutMs: 400 },
		);
		H.check("重复 sync 不再重推 pending 行", !pushedAgain, "收到额外 capability.deploy 帧");
		H.eq("重复 sync 不重建行", (await changeRows(base, session, cap.name, failNode.id)).map((d) => d.id), [failedRow.id]);
		sendDeployAck(failNode, retryFrame, "applied");
		const appliedRow = await waitDeployment(
			base,
			session,
			"重推后回执 applied 收敛",
			(d) => d.id === failedRow.id && d.state === "applied",
		);
		H.eq("重推后行收敛 applied", appliedRow.state, "applied");
	} finally {
		for (const n of localNodes) n.conn?.close?.();
	}
}

// ---------- 主流程 ----------
async function main() {
	H.startTimer();
	console.log("=== SUITE: deploy（v4 部署模型）===");
	const server = await H.startServer({ suiteName: SUITE, rpId: "localhost" });
	let nodes = [];
	try {
		const seeded = H.seed(server.dbPath, "deploy");
		const session = seeded.session;
		const nsId = await H.defaultNamespaceId(server.base, session);
		H.check("拿到默认命名空间 id", !!nsId, String(nsId));
		if (!nsId) throw new Error("解析不到默认命名空间 id（GET /v1/namespaces）");


		await partTemplates(server.base, session);
		const cap = await partCreateAndAddressing(server.base, session);
		await partRejectedCreates(server.base, session);

		// 从没上线的节点（只登记）：部署到它必须被授权面拒掉。
		const neverSeen = await H.req(server.base, "/v1/nodes", {
			session,
			body: V.envelope("Node", { name: "dep-never-seen" }, { namespaces: [NS] }),
		});
		V.expectStatus("登记（但从不连接的）节点", neverSeen, 201);
		await partDeployAuthorization(server.base, session, cap, {
			name: "dep-never-seen",
			id: neverSeen.json?.metadata?.uid,
		});

		// 两台在线节点：一台收部署（200 + 回执），一台做「内容可见但未部署」（403）
		// 与「失败回执」的对照组。
		const online = await mkMockNode(server.base, session, "dep-online-node");
		const other = await mkMockNode(server.base, session, "dep-other-node");
		nodes = [online, other];
		await partOnlineNodes(server.base, session, cap, online, other);
		await partNodeTags(server.base, session, server.dbPath);
		await partManualDefaults(server.base, session);
		await partAutoPlacement(server.base, session);
		await partPlacementRules(server.base, session);
		await partPlacementFailure(server.base, session);
	} finally {
		for (const n of nodes) n.conn.close();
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
