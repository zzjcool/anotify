#!/usr/bin/env node

import { spawn, spawnSync } from "node:child_process";
import { createHash, randomUUID } from "node:crypto";
import {
	chmodSync,
	closeSync,
	copyFileSync,
	existsSync,
	mkdirSync,
	openSync,
	readFileSync,
	statSync,
	writeFileSync,
} from "node:fs";
import path from "node:path";

import * as H from "../lib/harness.mjs";
import * as V from "../lib/v4.mjs";

const SUITE = "node_cli_sa";
const NS = V.DEFAULT_NS;
const OTHER_NS = "other";
const PORT = 7650;
const SUITE_BUDGET_MS = 280_000;
const NODE_NAME = "node-cli-sa-real";
const CLI_PATH = `/v1/nodes/${encodeURIComponent(NODE_NAME)}/cli-access`;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const shq = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";
const sha256Hex = (s) => createHash("sha256").update(s).digest("hex");

let server = null;
let session = "";
let anode = null;

function safeJson(text) {
	const raw = String(text || "").trim();
	if (!raw) return null;
	try {
		return JSON.parse(raw);
	} catch {
		return null;
	}
}

async function waitFor(what, fn, { timeoutMs = 15000, intervalMs = 100 } = {}) {
	const deadline = Date.now() + timeoutMs;
	let last = null;
	for (;;) {
		last = await fn();
		if (last) return last;
		if (Date.now() >= deadline) {
			const seen = typeof last === "string" ? last : JSON.stringify(last);
			throw new Error(`等待超时（${timeoutMs}ms）：${what}；最后观察=${seen}`);
		}
		await sleep(intervalMs);
	}
}

function cleanCliEnv(extra = {}) {
	const env = { ...process.env, ...extra };
	for (const k of [
		"ANOTIFY_SERVER",
		"ANOTIFY_LOCAL_SOCKET",
		"ANOTIFY_NAMESPACE",
		"ANOTIFY_CLI_URL",
		"ANOTIFY_CLI_CREDENTIAL_FILE",
		"ANOTIFY_TASK_TOKEN",
		"ANOTIFY_EMIT_ENDPOINT",
		"ANOTIFY_DECISION_TOKEN",
		"ANOTIFY_DECISION_URL",
	]) {
		if (!(k in extra)) delete env[k];
	}
	return env;
}

function runCtl(ctl, args, extraEnv = {}) {
	const r = spawnSync(ctl, args, {
		encoding: "utf8",
		env: cleanCliEnv(extraEnv),
		timeout: 20000,
	});
	return { status: r.status, stdout: r.stdout || "", stderr: r.stderr || "" };
}

function ensureAnotifyctl(binDir) {
	const given = process.env.ANOTIFYCTL_BIN;
	if (given) {
		H.check("ANOTIFYCTL_BIN 指向真实文件", existsSync(given), given);
		if (!existsSync(given)) throw new Error(`ANOTIFYCTL_BIN 不存在：${given}`);
		return given;
	}
	const out = path.join(binDir, "anotifyctl");
	const r = spawnSync("go", ["build", "-o", out, "./cmd/anotifyctl"], {
		cwd: H.ROOT_DIR,
		encoding: "utf8",
		timeout: 120000,
		env: {
			...process.env,
			GOPROXY: "direct",
			GOSUMDB: "sum.golang.org",
			GOTOOLCHAIN: "auto",
		},
	});
	H.eq("构建 anotifyctl 退出码", r.status, 0);
	if (r.status !== 0) throw new Error(`构建 anotifyctl 失败：${(r.stderr || r.stdout || "").slice(-2000)}`);
	H.check("anotifyctl 构建产物存在", existsSync(out), out);
	return out;
}

function makeAnode({ bin, token, dataDir, name }) {
	mkdirSync(dataDir, { recursive: true });
	const configPath = path.join(dataDir, "anode.yaml");
	writeFileSync(
		configPath,
		[
			`name: ${name}`,
			`server: ws://127.0.0.1:${server.port}`,
			`token: ${token}`,
			"namespaces:",
			`  - ${NS}`,
			`listen: unix://${path.join(dataDir, "emit.sock")}`,
			"",
		].join("\n"),
		{ mode: 0o600 },
	);
	const logPath = path.join(dataDir, "anode.log");
	const logFd = openSync(logPath, "a");
	const proc = spawn(bin, ["serve", "--config", configPath, "--data", dataDir], {
		cwd: dataDir,
		env: { ...process.env, PATH: "/usr/local/bin:/usr/bin:/bin", HOME: dataDir },
		stdio: ["ignore", logFd, logFd],
	});
	let exited = null;
	proc.on("exit", (code, sig) => {
		exited = { code, sig };
	});
	return {
		proc,
		bin,
		configPath,
		logPath,
		dataDir,
		exited: () => exited,
		stop: async () => {
			if (exited) {
				try {
					closeSync(logFd);
				} catch (e) {
					if (!e || e.code !== "EBADF") throw e;
				}
				return exited;
			}
			proc.kill("SIGTERM");
			const deadline = Date.now() + 8000;
			while (!exited && Date.now() < deadline) await sleep(50);
			if (!exited) {
				proc.kill("SIGKILL");
				await sleep(200);
			}
			try {
				closeSync(logFd);
			} catch (e) {
				if (!e || e.code !== "EBADF") throw e;
			}
			return exited;
		},
	};
}

async function reqJ(what, p, opts, want) {
	const r = await H.req(server.base, p, opts);
	H.eq(`${what} → HTTP ${want}`, r.status, want);
	if (r.status !== want) {
		throw new Error(`${what}: HTTP ${r.status} ${String(r.text || "").slice(0, 500)}`);
	}
	return r;
}

async function waitNodeOnline(what) {
	return waitFor(
		what,
		async () => {
			const r = await H.req(server.base, `/v1/nodes/${encodeURIComponent(NODE_NAME)}`, { session });
			if (r.status !== 200) return null;
			const st = r.json?.status || {};
			const ok =
				st.online === true &&
				!!st.agentVersion &&
				!!st.appliedRevision &&
				st.appliedRevision === st.configRevision &&
				Array.isArray(st.instances) &&
				st.instances.length >= 1;
			return ok ? r.json : null;
		},
		{ timeoutMs: 30000, intervalMs: 100 },
	);
}

function anodeLogTail(tail = 4000) {
	if (!anode) return "（anode 未启动）";
	try {
		const raw = readFileSync(anode.logPath, "utf8");
		return raw.length > tail ? "…" + raw.slice(-tail) : raw;
	} catch (e) {
		return `（读不到 ${anode.logPath}: ${e && e.message ? e.message : e}）`;
	}
}

async function mkCapability({ name, script, timeoutSec = 30 }) {
	const body = {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name },
		spec: {
			params: {},
			next: [],
			run: { entrypoint: "run.sh", files: { "run.sh": script } },
			requires: { commands: [], values: [] },
			lifecycle: { idempotent: false, timeoutSec },
			concurrency: { maxPerNode: 1 },
		},
	};
	const r = await reqJ(`建能力 ${name}`, `/v1/namespaces/${NS}/capabilities`, { session, body }, 201);
	const doc = r.json || {};
	const digest = doc.status?.digest || "";
	const version = doc.metadata?.version;
	H.check(`能力 ${name} 带 digest`, /^sha256:[0-9a-f]{64}$/.test(digest), String(digest));
	H.check(`能力 ${name} 版本为正整数`, Number.isInteger(version) && version >= 1, String(version));
	return { name, version, digest, uid: doc.metadata?.uid || "" };
}

async function deployCapability(cap, nodeId) {
	const dep = await reqJ(
		`部署能力 ${cap.name}`,
		`/v1/namespaces/${NS}/capabilities/${encodeURIComponent(cap.name)}/deploy`,
		{ session, method: "POST", body: { nodes: [NODE_NAME] } },
		200,
	);
	const outcome = (dep.json?.deployed || [])[0] || {};
	H.check(`部署 ${cap.name} 真实下发（sent=true）`, outcome.sent === true, JSON.stringify(outcome));
	await waitFor(
		`部署 ${cap.name} 行 applied`,
		async () => {
			const r = await H.req(server.base, `/v1/namespaces/${NS}/deployments`, { session });
			if (r.status !== 200) return null;
			const rows = r.json?.deployments || [];
			const hit = rows.find(
				(d) =>
					d.nodeId === nodeId &&
					d.capability === cap.name &&
					d.version === cap.version &&
					d.state === "applied",
			);
			return hit || null;
		},
		{ timeoutMs: 30000, intervalMs: 100 },
	);
}

async function runTask(capName, what, wantPhase = "succeeded") {
	const created = await reqJ(
		`${what} 建任务`,
		`/v1/namespaces/${NS}/capabilities/${encodeURIComponent(capName)}/test`,
		{ session, method: "POST", body: {} },
		200,
	);
	const taskId = created.json?.tasks?.[0]?.taskId || "";
	H.check(`${what} 回执带 taskId`, !!taskId, String(created.text || "").slice(0, 300));
	if (!taskId) throw new Error(`${what}: 没有 taskId`);
	const done = await waitFor(
		`${what} 到终态`,
		async () => {
			const r = await H.req(
				server.base,
				`/v1/namespaces/${NS}/tasks/${encodeURIComponent(taskId)}`,
				{ session },
			);
			if (r.status !== 200) return null;
			const phase = r.json?.status?.phase;
			return ["succeeded", "failed", "cancelled", "abandoned"].includes(phase) ? r.json : null;
		},
		{ timeoutMs: 30000, intervalMs: 100 },
	);
	const logsR = await reqJ(
		`${what} 读日志`,
		`/v1/namespaces/${NS}/tasks/${encodeURIComponent(taskId)}/logs`,
		{ session },
		200,
	);
	const logs = (logsR.json?.lines || []).map((l) => l.text).join("\n");
	H.eq(`${what} phase`, done.status?.phase, wantPhase);
	if (done.status?.phase !== wantPhase) {
		throw new Error(`${what}: phase=${done.status?.phase}\n${logs.slice(-1500)}\n${anodeLogTail(2000)}`);
	}
	return { taskId, done, logs };
}

function extractJson(text, begin, end) {
	const s = text.indexOf(begin);
	if (s < 0) throw new Error(`日志缺少标记 ${begin}: ${text.slice(0, 500)}`);
	const from = s + begin.length;
	const e = end ? text.indexOf(end, from) : text.length;
	if (e < 0) throw new Error(`日志缺少标记 ${end}: ${text.slice(from, from + 500)}`);
	const raw = text.slice(from, e).trim();
	try {
		return JSON.parse(raw);
	} catch (e) {
		throw new Error(`标记 ${begin} 后不是合法 JSON：${raw.slice(0, 400)}（${e && e.message ? e.message : e}）`);
	}
}

function assertNoSecrets(what, text, secrets) {
	for (const [label, value] of secrets) {
		if (!value) continue;
		H.check(`${what} 不泄露${label}`, !String(text || "").includes(value), `${what} 出现了 ${label}`);
	}
}

async function waitCredentialFile(file, version, timeoutMs = 10000) {
	const deadline = Date.now() + timeoutMs;
	let last = "missing";
	for (;;) {
		if (existsSync(file)) {
			try {
				const st = statSync(file);
				const doc = JSON.parse(readFileSync(file, "utf8"));
				if (doc && doc.version === version && typeof doc.credential === "string" && doc.credential) {
					return { doc, mode: st.mode & 0o777 };
				}
				last = `version=${doc && doc.version}`;
			} catch (e) {
				last = String(e && e.message ? e.message : e);
			}
		} else {
			last = "missing";
		}
		if (Date.now() >= deadline) {
			throw new Error(`等待凭据文件 ${file} version=${version} 超时：${last}`);
		}
		await sleep(50);
	}
}

async function getCliAccess() {
	return reqJ("读 cli-access", CLI_PATH, { session }, 200);
}

function cliAccessPutBody(rv, enabled, scopes = ["console:read", "console:write"], namespaces = [NS]) {
	const metadata = { name: NODE_NAME };
	if (rv) metadata.resourceVersion = rv;
	return {
		apiVersion: "anotify/v1",
		kind: "NodeCLIAccess",
		metadata,
		spec: { enabled, scopes, namespaces },
	};
}

function copyCredential(src, dst) {
	copyFileSync(src, dst);
	chmodSync(dst, 0o600);
}

async function main() {
	const suiteStart = Date.now();
	H.startTimer();
	const secrets = [];
	const tmpRoot = H.mkdtempTmp("anotify-node-cli-sa-");
	const binDir = path.join(tmpRoot, "bin");
	const dataDir = path.join(tmpRoot, "data");
	const credPath = path.join(dataDir, "cli-credential.json");
	const oldCredCopy = path.join(tmpRoot, "old-credential.json");
	const newCredCopy = path.join(tmpRoot, "new-credential.json");
	const taskTokenPath = path.join(tmpRoot, "task-token.txt");
	const sourceFile = path.join(tmpRoot, "source.json");
	let ctlBin = "";
	let nodeId = "";
	let nodeToken = "";
	let sendKey = "";

	try {
		H.check("ANODE_BIN 存在", existsSync(H.ANODE_BIN), H.ANODE_BIN);
		if (!existsSync(H.ANODE_BIN)) throw new Error(`缺少 anode 二进制 ${H.ANODE_BIN}`);
		mkdirSync(binDir, { recursive: true });
		mkdirSync(dataDir, { recursive: true });
		const nodeBin = path.join(binDir, "anode");
		copyFileSync(H.ANODE_BIN, nodeBin);
		chmodSync(nodeBin, 0o755);
		ctlBin = ensureAnotifyctl(binDir);

		server = await H.startServer({
			suiteName: SUITE,
			port: PORT,
			rpId: "localhost",
			extraEnv: { ANOTIFY_AGENT_BIN: H.ANODE_BIN },
		});
		console.log(`--- 0. 真实 hub ${server.base} + 真实 anode + anotifyctl ---`);

		const seeded = H.seed(server.dbPath, "node_cli_sa", { admin: true });
		session = seeded.session;
		sendKey = seeded.sendKey;
		const defNs = await H.defaultNamespace(server.base, session);
		H.eq("默认命名空间 slug", defNs?.slug, NS);
		const otherNs = await V.createNamespace(server.base, session, OTHER_NS, "Other");
		V.expectStatus("创建第二命名空间", otherNs, 201);

		const nodeCreate = await reqJ(
			"登记节点",
			"/v1/nodes",
			{
				session,
				method: "POST",
				body: {
					apiVersion: "anotify/v1",
					kind: "Node",
					metadata: { name: NODE_NAME },
					spec: { namespaces: [NS] },
				},
			},
			201,
		);
		nodeId = nodeCreate.json?.metadata?.uid || "";
		H.check("节点登记返回 uid", !!nodeId, String(nodeCreate.text || "").slice(0, 300));
		const tok = await reqJ(
			"签发节点令牌",
			`/v1/nodes/${encodeURIComponent(NODE_NAME)}/tokens`,
			{ session, method: "POST", body: {} },
			200,
		);
		nodeToken = tok.json?.token || "";
		H.check("节点令牌非空", nodeToken.length >= 20, `len=${nodeToken.length}`);

		anode = makeAnode({ bin: nodeBin, token: nodeToken, dataDir, name: NODE_NAME });
		await waitNodeOnline("anode 首次上线并配置对齐");
		H.check("启用前凭据文件不存在", !existsSync(credPath), credPath);

		const envScript = [
			"#!/bin/sh",
			"set -eu",
			"printf 'CLI_ENV|%s|%s\\n' \"${ANOTIFY_CLI_URL-__unset__}\" \"${ANOTIFY_CLI_CREDENTIAL_FILE-__unset__}\"",
			`if [ -n "\${ANOTIFY_TASK_TOKEN-}" ]; then printf '%s' "$ANOTIFY_TASK_TOKEN" > ${shq(taskTokenPath)}; chmod 600 ${shq(taskTokenPath)}; fi`,
			"",
		].join("\n");
		const readScript = [
			"#!/bin/sh",
			"set -eu",
			`CTL=${shq(ctlBin)}`,
			`NS=${shq(NS)}`,
			"printf 'WHOAMI_BEGIN\\n'",
			'"$CTL" whoami --json',
			"printf '\\nCONTEXT_BEGIN\\n'",
			'"$CTL" context --json -n "$NS"',
			"printf '\\nTASKS_BEGIN\\n'",
			'"$CTL" tasks ls -n "$NS" --json',
			"printf '\\n'",
			"",
		].join("\n");
		const writeScript = [
			"#!/bin/sh",
			"set -eu",
			`CTL=${shq(ctlBin)}`,
			`NS=${shq(NS)}`,
			"printf 'WHOAMI_BEGIN\\n'",
			'"$CTL" whoami --json',
			"printf '\\nCONTEXT_BEGIN\\n'",
			'"$CTL" context --json -n "$NS"',
			"printf '\\nTASKS_BEGIN\\n'",
			'"$CTL" tasks ls -n "$NS" --json',
			"printf '\\nWRITE_BEGIN\\n'",
			`cat > ${shq(sourceFile)} <<'JSON'`,
			'{"apiVersion":"anotify/v1","kind":"Source","metadata":{"name":"node-cli-sa-source"},"spec":{"kind":"manual","enabled":true,"config":{},"targets":[]}}',
			"JSON",
			`"$CTL" apply --file ${shq(sourceFile)} -n "$NS" --yes --json`,
			"printf '\\n'",
			"",
		].join("\n");

		const envCap = await mkCapability({ name: "node-cli-sa-env", script: envScript });
		const readCap = await mkCapability({ name: "node-cli-sa-read", script: readScript });
		const writeCap = await mkCapability({ name: "node-cli-sa-write", script: writeScript });
		await deployCapability(envCap, nodeId);
		await deployCapability(readCap, nodeId);
		await deployCapability(writeCap, nodeId);
		const notifySource = await V.mkSource(server.base, session, "node-cli-sa-notify", { namespace: NS });
		H.eq("notify:send 测试源启用", notifySource?.spec?.enabled, true);

		console.log("--- 1. 启用前不注入 CLI 环境，未签出凭证 ---");
		const preTask = await runTask(envCap.name, "启用前 env 任务");
		H.check("启用前任务输出 __unset__|__unset__", preTask.logs.includes("CLI_ENV|__unset__|__unset__"), preTask.logs.slice(0, 300));
		const beforeEnable = await getCliAccess();
		H.eq("启用前 cli-access kind", beforeEnable.json?.kind, "NodeCLIAccess");
		H.eq("启用前 enabled=false", beforeEnable.json?.spec?.enabled, false);
		H.eq("启用前 credentialIssued=false", beforeEnable.json?.status?.credentialIssued, false);
		H.eq("启用前 credentialVersion=0", beforeEnable.json?.status?.credentialVersion, 0);

		console.log("--- 2. PUT 开启 → 节点自动落盘 0600 凭据（无人工复制）---");
		const rv0 = beforeEnable.json?.metadata?.resourceVersion;
		const enabled = await reqJ(
			"开启 cli-access",
			CLI_PATH,
			{ session, method: "PUT", body: cliAccessPutBody(rv0, true) },
			200,
		);
		H.eq("开启响应 spec.enabled=true", enabled.json?.spec?.enabled, true);
		H.eq("开启响应 scopes 往返", enabled.json?.spec?.scopes, ["console:read", "console:write"]);
		H.eq("开启响应 namespaces 往返", enabled.json?.spec?.namespaces, [NS]);
		H.eq("开启后 credentialIssued=true", enabled.json?.status?.credentialIssued, true);
		H.eq("开启后 credentialVersion=1", enabled.json?.status?.credentialVersion, 1);
		H.check("开启响应不含 credentialHash", !("credentialHash" in (enabled.json?.status || {})), JSON.stringify(enabled.json?.status));
		H.check("开启响应不含 credential 值", !enabled.text.includes("ant_sa_"), String(enabled.text).slice(0, 300));

		const cred1 = await waitCredentialFile(credPath, 1);
		const secret1 = cred1.doc.credential;
		const hash1 = sha256Hex(secret1);
		secrets.push(["凭据1", secret1], ["凭据1哈希", hash1]);
		H.eq("自动下发凭据文件权限 0600", cred1.mode, 0o600);
		H.check("凭据前缀 ant_sa_ 且长度 50", /^ant_sa_[A-Za-z0-9_-]{43}$/.test(secret1), `len=${secret1.length}`);
		H.eq("凭据 apiBaseUrl = hub origin", cred1.doc.apiBaseUrl, server.base);
		H.eq("凭据 account.name", cred1.doc.account?.name, "default");
		H.eq("凭据 account.nodeName", cred1.doc.account?.nodeName, NODE_NAME);
		H.eq("凭据 account.nodeId", cred1.doc.account?.nodeId, nodeId);
		H.eq("凭据 account.id = cli-access uid", cred1.doc.account?.id, enabled.json?.metadata?.uid);
		assertNoSecrets("开启响应", enabled.text, [["凭据1", secret1], ["凭据1哈希", hash1]]);

		const accessRead = await getCliAccess();
		assertNoSecrets("GET cli-access", accessRead.text, [["凭据1", secret1], ["凭据1哈希", hash1]]);
		const nodeDoc = await reqJ("读节点文档", `/v1/nodes/${encodeURIComponent(NODE_NAME)}`, { session }, 200);
		assertNoSecrets("Node JSON", nodeDoc.text, [["凭据1", secret1], ["凭据1哈希", hash1]]);
		const nodeYaml = await reqJ("读节点 YAML", `/v1/nodes/${encodeURIComponent(NODE_NAME)}/yaml`, { session }, 200);
		assertNoSecrets("Node YAML", nodeYaml.text, [["凭据1", secret1], ["凭据1哈希", hash1]]);
		assertNoSecrets("anode.yaml", readFileSync(anode.configPath, "utf8"), [["凭据1", secret1], ["凭据1哈希", hash1]]);
		assertNoSecrets("anode 日志（下发后）", readFileSync(anode.logPath, "utf8"), [["凭据1", secret1], ["凭据1哈希", hash1]]);

		console.log("--- 3. 任务内注入 ANOTIFY_CLI_* + anotifyctl whoami/context/读写 ---");
		const enabledEnvTask = await runTask(envCap.name, "启用后 env 任务");
		H.check(
			"启用后任务注入 CLI URL 与凭证路径",
			enabledEnvTask.logs.includes(`CLI_ENV|${server.base}|${credPath}`),
			enabledEnvTask.logs.slice(0, 400),
		);
		assertNoSecrets("启用后任务日志", enabledEnvTask.logs, [["凭据1", secret1], ["凭据1哈希", hash1]]);

		const writeTask = await runTask(writeCap.name, "任务内 anotifyctl whoami/写资源");
		const whoami = extractJson(writeTask.logs, "WHOAMI_BEGIN", "CONTEXT_BEGIN");
		const context = extractJson(writeTask.logs, "CONTEXT_BEGIN", "TASKS_BEGIN");
		const taskList = extractJson(writeTask.logs, "TASKS_BEGIN", "WRITE_BEGIN");
		const writeResult = extractJson(writeTask.logs, "WRITE_BEGIN", null);
		H.eq("whoami.server", whoami.server, server.base);
		H.eq("whoami.credentialSource", whoami.credentialSource, "node_service_account");
		H.eq("whoami.credentialFile", whoami.credentialFile, credPath);
		H.eq("whoami.principalKind", whoami.principalKind, "node_service_account");
		H.eq("whoami.node", whoami.node, NODE_NAME);
		H.eq("whoami.account", whoami.account, "default");
		H.eq("whoami.scopes 往返", whoami.scopes, ["console:read", "console:write"]);
		H.eq("whoami.availableScopes", whoami.availableScopes, ["console:read", "console:write"]);
		H.eq("whoami.namespaces 往返", whoami.namespaces, [NS]);
		H.eq("context.serverKind=http", context.serverKind, "http");
		H.eq("context.principalKind=node_service_account", context.principalKind, "node_service_account");
		H.eq("context.namespace", context.namespace, NS);
		H.eq("context.namespaceSource=flag", context.namespaceSource, "flag");
		H.check("tasks ls 返回列表 items", Array.isArray(taskList.items), JSON.stringify(taskList).slice(0, 300));
		H.eq("anotifyctl apply 写入 Source 成功", writeResult?.kind, "Source");
		H.eq("anotifyctl apply 资源名", writeResult?.metadata?.name, "node-cli-sa-source");
		assertNoSecrets("任务内 CLI 输出与日志", writeTask.logs, [["凭据1", secret1], ["凭据1哈希", hash1]]);
		const createdSource = await reqJ(
			"读任务内 CLI 创建的 Source",
			`/v1/namespaces/${NS}/sources/node-cli-sa-source`,
			{ session },
			200,
		);
		H.eq("CLI 创建的 Source 名称往返", createdSource.json?.metadata?.name, "node-cli-sa-source");
		const usedAccess = await getCliAccess();
		H.check("使用后 status.lastUsedAt 有值", typeof usedAccess.json?.status?.lastUsedAt === "string" && usedAccess.json.status.lastUsedAt.length > 0, JSON.stringify(usedAccess.json?.status));

		const crossNs = runCtl(ctlBin, [
			"tasks",
			"ls",
			"-n",
			OTHER_NS,
			"--server",
			server.base,
			"--credential-file",
			credPath,
			"--json",
		]);
		H.eq("Node SA 跨 namespace 读 → 退出码 1", crossNs.status, 1);
		H.eq("跨 namespace 读 → 403", safeJson(crossNs.stdout)?.code, 403);
		assertNoSecrets("跨 ns CLI 输出", crossNs.stdout + crossNs.stderr, [["凭据1", secret1]]);

		console.log("--- 4. 凭证隔离：Node token / task token / emit / decision / notify:send ---");
		const nodeTokOnControl = await H.req(server.base, CLI_PATH, { key: nodeToken });
		H.eq("节点令牌不能当 Node CLI 凭证（401）", nodeTokOnControl.status, 401);
		const sendKeyOnControl = await H.req(server.base, CLI_PATH, { key: sendKey });
		H.eq("notify:send Key 不能当 Node CLI 凭证（403）", sendKeyOnControl.status, 403);
		const saOnBinary = await H.req(server.base, "/v1/node/binary", { key: secret1 });
		H.eq("Node CLI 凭证不能当节点令牌下载 binary（401）", saOnBinary.status, 401);
		H.eq("binary 拒绝原因 invalid_node_token", saOnBinary.json?.message, "invalid_node_token");
		await V.expectNotNodeToken("Node CLI 凭证不能冒充节点 WS 身份", server.base, secret1, { namespace: NS });
		const saOnEvents = await H.req(server.base, `/v1/namespaces/${NS}/events`, {
			key: secret1,
			method: "POST",
			body: { source: "node-cli-sa-notify", type: "cli.sa.denied", id: randomUUID(), payload: {} },
		});
		H.eq("Node CLI 凭证不能当事件 API Key（401）", saOnEvents.status, 401);
		const saOnDecision = await H.req(server.base, "/v1/tasks/tsk_e2e_decision/decision", {
			key: secret1,
			method: "POST",
			body: { outcome: "x", params: {} },
		});
		H.eq("Node CLI 凭证不能当 decision 凭证（401）", saOnDecision.status, 401);
		H.eq("decision 拒绝原因 token_invalid", saOnDecision.json?.reason, "token_invalid");

		const emitEnv = {
			PATH: "/usr/local/bin:/usr/bin:/bin",
			HOME: dataDir,
			ANOTIFY_EMIT_ENDPOINT: "unix://" + path.join(dataDir, "emit.sock"),
			ANOTIFY_TASK_TOKEN: secret1,
		};
		const emit = spawnSync(H.ANODE_BIN, ["emit", "some.target", "--data", "{}"], {
			encoding: "utf8",
			env: emitEnv,
			timeout: 15000,
		});
		H.eq("Node CLI 凭证不能当 emit task token（退出码 3）", emit.status, 3);
		H.eq("emit 拒绝原因 token_invalid", safeJson(emit.stdout)?.error, "token_invalid");

		H.check("任务内写出真实 task token 文件", existsSync(taskTokenPath), taskTokenPath);
		if (!existsSync(taskTokenPath)) throw new Error("任务内没有写出 ANOTIFY_TASK_TOKEN");
		const taskToken = readFileSync(taskTokenPath, "utf8").trim();
		H.check("任务内拿到真实 task token", taskToken.length >= 10, `len=${taskToken.length}`);
		const taskTokControl = await H.req(server.base, `/v1/nodes/${encodeURIComponent(NODE_NAME)}/cli-access`, { key: taskToken });
		H.eq("task token 不能当 Node CLI 凭证（401）", taskTokControl.status, 401);
		const taskTokEvents = await H.req(server.base, `/v1/namespaces/${NS}/events`, {
			key: taskToken,
			method: "POST",
			body: { source: "node-cli-sa-notify", type: "task.token.denied", id: randomUUID(), payload: {} },
		});
		H.eq("task token 不能当 notify:send Key（401）", taskTokEvents.status, 401);
		const taskTokDecision = await H.req(server.base, "/v1/tasks/tsk_e2e_decision/decision", {
			key: taskToken,
			method: "POST",
			body: { outcome: "x", params: {} },
		});
		H.eq("task token 不是 decision token（401）", taskTokDecision.status, 401);

		const notify = await V.ingestEvent(server.base, sendKey, NS, {
			source: "node-cli-sa-notify",
			type: "legacy.notify",
			payload: { ok: true },
		});
		V.expectStatus("旧 notify:send 事件投递 → 200", notify, 200);
		H.check("notify:send 回执含 eventId", typeof notify.json?.eventId === "string" && notify.json.eventId.length > 0, V.brief(notify));
		H.eq("notify:send 回执 tasks 为空数组", notify.json?.tasks, []);
		H.eq("notify:send 无目标源回执 pruned reason", notify.json?.pruned?.[0]?.reason, "no_target");

		console.log("--- 5. 节点离线重连：凭证文件持久、任务仍可用 ---");
		await anode.stop();
		await waitFor(
			"节点停止后 status.online=false",
			async () => {
				const r = await H.req(server.base, `/v1/nodes/${encodeURIComponent(NODE_NAME)}`, { session });
				return r.status === 200 && r.json?.status?.online === false ? r.json : null;
			},
			{ timeoutMs: 10000, intervalMs: 100 },
		);
		H.check("离线期间凭据文件仍在", existsSync(credPath), credPath);
		const offlineCred = await waitCredentialFile(credPath, 1);
		H.eq("离线期间凭据权限仍 0600", offlineCred.mode, 0o600);
		H.eq("离线期间凭据内容未变", offlineCred.doc.credential, secret1);
		anode = makeAnode({ bin: nodeBin, token: nodeToken, dataDir, name: NODE_NAME });
		await waitNodeOnline("anode 同 dataDir 重连上线");
		H.eq("重连后凭据仍同一份", (await waitCredentialFile(credPath, 1)).doc.credential, secret1);
		const reconnectRead = await runTask(readCap.name, "重连后任务内 CLI 读取");
		const reconnectWhoami = extractJson(reconnectRead.logs, "WHOAMI_BEGIN", "CONTEXT_BEGIN");
		H.eq("重连后 whoami.node", reconnectWhoami.node, NODE_NAME);
		H.eq("重连后 whoami.credentialFile", reconnectWhoami.credentialFile, credPath);
		assertNoSecrets("重连后任务日志", reconnectRead.logs, [["凭据1", secret1]]);

		console.log("--- 6. 真实 upgrade 帧替换二进制并重启：凭证仍可用 ---");
		const upgrade = await reqJ(
			"触发节点升级（force 同版本重装）",
			`/v1/nodes/${encodeURIComponent(NODE_NAME)}/upgrade`,
			{ session, method: "POST", body: { force: true } },
			200,
		);
		H.eq("升级响应 status=sent", upgrade.json?.status, "sent");
		const upgraded = await waitFor(
			"升级完成（status.upgrade.status=ok 且 phase=reconnected）",
			async () => {
				const r = await H.req(server.base, `/v1/nodes/${encodeURIComponent(NODE_NAME)}`, { session });
				const up = r.json?.status?.upgrade;
				return r.status === 200 && up && up.status === "ok" && up.phase === "reconnected" ? up : null;
			},
			{ timeoutMs: 45000, intervalMs: 200 },
		);
		const phases = (upgraded.phases || []).map((p) => p.phase);
		H.check("升级时间线包含 replaced", phases.includes("replaced"), JSON.stringify(phases));
		H.check("升级日志记录触发重启", readFileSync(anode.logPath, "utf8").includes("触发重启"), anodeLogTail(2000));
		await waitNodeOnline("升级重启后节点重新上线");
		const postUpgradeCred = await waitCredentialFile(credPath, 1);
		H.eq("升级后凭据文件仍 0600", postUpgradeCred.mode, 0o600);
		H.eq("升级后凭据仍是同一份", postUpgradeCred.doc.credential, secret1);
		const upgradeRead = await runTask(readCap.name, "升级后任务内 CLI 读取");
		const upgradeWhoami = extractJson(upgradeRead.logs, "WHOAMI_BEGIN", "CONTEXT_BEGIN");
		H.eq("升级后 whoami.node", upgradeWhoami.node, NODE_NAME);
		assertNoSecrets("升级后任务日志", upgradeRead.logs, [["凭据1", secret1]]);

		console.log("--- 7. 轮换：新凭证立即生效，旧凭证失效 ---");
		copyCredential(credPath, oldCredCopy);
		const rotate = await reqJ(
			"轮换 cli-access 凭证",
			`${CLI_PATH}/rotate`,
			{ session, method: "POST" },
			200,
		);
		H.eq("轮换后 credentialVersion=2", rotate.json?.status?.credentialVersion, 2);
		H.eq("轮换后 credentialIssued=true", rotate.json?.status?.credentialIssued, true);
		const cred2 = await waitCredentialFile(credPath, 2);
		const secret2 = cred2.doc.credential;
		const hash2 = sha256Hex(secret2);
		secrets.push(["凭据2", secret2], ["凭据2哈希", hash2]);
		H.eq("轮换后凭据权限 0600", cred2.mode, 0o600);
		H.check("轮换后凭据确实变化", secret2 !== secret1, "新旧凭据相同");
		assertNoSecrets("轮换响应", rotate.text, [["凭据1", secret1], ["凭据2", secret2], ["哈希2", hash2]]);

		const rotatedRead = await runTask(readCap.name, "轮换后任务内 CLI 读取");
		const rotatedWhoami = extractJson(rotatedRead.logs, "WHOAMI_BEGIN", "CONTEXT_BEGIN");
		H.eq("轮换后 whoami.node", rotatedWhoami.node, NODE_NAME);
		H.eq("轮换后 apiBaseUrl 仍匹配", rotatedWhoami.server, server.base);
		assertNoSecrets("轮换后任务日志", rotatedRead.logs, [["凭据1", secret1], ["凭据2", secret2]]);

		const oldAfter = await waitFor(
			"轮换后旧凭证失效 401（允许协议重叠窗口）",
			async () => {
				const r = await H.req(server.base, CLI_PATH, { key: secret1 });
				if (r.status === 401) return r;
				if (r.status !== 200) throw new Error(`旧凭证轮换等待期间出现意外状态 ${r.status}: ${String(r.text).slice(0, 200)}`);
				return null;
			},
			{ timeoutMs: 75000, intervalMs: 1000 },
		);
		H.eq("旧凭证最终被拒 401", oldAfter.status, 401);
		const newAfter = await H.req(server.base, CLI_PATH, { key: secret2 });
		H.eq("新凭证在旧凭证失效后继续可用", newAfter.status, 200);
		const oldCliAfter = runCtl(ctlBin, [
			"whoami",
			"--server",
			server.base,
			"--credential-file",
			oldCredCopy,
			"--json",
		]);
		H.eq("旧凭证 CLI 调用失败退出码 1", oldCliAfter.status, 1);
		H.eq("旧凭证 CLI 错误含 401", safeJson(oldCliAfter.stdout)?.code, 401);

		console.log("--- 8. 停用 SA：立即删除节点凭据并吊销已缓存凭证（含并发竞态）---");
		copyCredential(credPath, newCredCopy);
		const beforeDisable = await getCliAccess();
		const disabled = await reqJ(
			"停用 cli-access",
			CLI_PATH,
			{
				session,
				method: "PUT",
				body: cliAccessPutBody(beforeDisable.json?.metadata?.resourceVersion, false),
			},
			200,
		);
		H.eq("停用后 enabled=false", disabled.json?.spec?.enabled, false);
		H.eq("停用后 credentialIssued=false", disabled.json?.status?.credentialIssued, false);
		H.eq("停用后 credentialVersion 不回退", disabled.json?.status?.credentialVersion, 2);
		assertNoSecrets("停用响应", disabled.text, [["凭据1", secret1], ["凭据2", secret2], ["哈希2", hash2]]);
		await waitFor(
			"停用后节点删除凭据文件",
			async () => (!existsSync(credPath) ? true : null),
			{ timeoutMs: 10000, intervalMs: 50 },
		);
		const disabledNow = await H.req(server.base, CLI_PATH, { key: secret2 });
		H.eq("停用后当前凭证立即 401", disabledNow.status, 401);
		const burst = await Promise.all(Array.from({ length: 8 }, () => H.req(server.base, CLI_PATH, { key: secret2 })));
		H.check("停用后并发使用旧缓存凭证全部 401", burst.every((r) => r.status === 401), JSON.stringify(burst.map((r) => r.status)));
		const oldStill = await H.req(server.base, CLI_PATH, { key: secret1 });
		H.eq("停用后轮换前的旧凭证也 401", oldStill.status, 401);
		const disabledCli = runCtl(ctlBin, [
			"whoami",
			"--server",
			server.base,
			"--credential-file",
			newCredCopy,
			"--json",
		]);
		H.eq("停用后 CLI 持旧文件失败退出码 1", disabledCli.status, 1);
		H.eq("停用后 CLI 错误含 401", safeJson(disabledCli.stdout)?.code, 401);
		const disabledEnvTask = await runTask(envCap.name, "停用后 env 任务");
		H.check("停用后新任务不再注入 CLI 环境", disabledEnvTask.logs.includes("CLI_ENV|__unset__|__unset__"), disabledEnvTask.logs.slice(0, 300));
		assertNoSecrets("停用后任务日志", disabledEnvTask.logs, [["凭据1", secret1], ["凭据2", secret2]]);

		console.log("--- 9. 重新启用（版本继续递增）+ 删除 Node 后立即 401 ---");
		const beforeReenable = await getCliAccess();
		const reenabled = await reqJ(
			"重新启用 cli-access",
			CLI_PATH,
			{
				session,
				method: "PUT",
				body: cliAccessPutBody(beforeReenable.json?.metadata?.resourceVersion, true),
			},
			200,
		);
		H.eq("重新启用后 credentialIssued=true", reenabled.json?.status?.credentialIssued, true);
		H.eq("重新启用后 credentialVersion=3", reenabled.json?.status?.credentialVersion, 3);
		const cred3 = await waitCredentialFile(credPath, 3);
		const secret3 = cred3.doc.credential;
		const hash3 = sha256Hex(secret3);
		secrets.push(["凭据3", secret3], ["凭据3哈希", hash3]);
		H.eq("重新启用后凭据权限 0600", cred3.mode, 0o600);
		H.check("重新启用后凭据为新值", secret3 !== secret1 && secret3 !== secret2, "凭据未变化");
		const reenableRead = await runTask(readCap.name, "重新启用后任务内 CLI 读取");
		const reenableWhoami = extractJson(reenableRead.logs, "WHOAMI_BEGIN", "CONTEXT_BEGIN");
		H.eq("重新启用后 whoami.node", reenableWhoami.node, NODE_NAME);
		assertNoSecrets("重新启用后任务日志", reenableRead.logs, [["凭据3", secret3]]);
		const cachedWarm = await H.req(server.base, CLI_PATH, { key: secret3 });
		H.eq("删除前预热凭证缓存成功", cachedWarm.status, 200);

		const nodeBeforeDelete = await reqJ(
			"删除前读节点文档",
			`/v1/nodes/${encodeURIComponent(NODE_NAME)}`,
			{ session },
			200,
		);
		const nodeRv = nodeBeforeDelete.json?.metadata?.resourceVersion;
		const deleted = await H.req(
			server.base,
			`/v1/nodes/${encodeURIComponent(NODE_NAME)}?resourceVersion=${encodeURIComponent(nodeRv)}`,
			{ session, method: "DELETE" },
		);
		H.eq("DELETE Node → 204", deleted.status, 204);
		const afterDelete = await H.req(server.base, CLI_PATH, { key: secret3 });
		H.eq("删除 Node 后已缓存凭证立即 401", afterDelete.status, 401);
		const deleteBurst = await Promise.all(Array.from({ length: 8 }, () => H.req(server.base, CLI_PATH, { key: secret3 })));
		H.check("删除 Node 后并发请求全部 401", deleteBurst.every((r) => r.status === 401), JSON.stringify(deleteBurst.map((r) => r.status)));
		const accessAfterDelete = await H.req(server.base, CLI_PATH, { session });
		H.eq("删除 Node 后 cli-access 读 404", accessAfterDelete.status, 404);
		const binaryAfterDelete = await H.req(server.base, "/v1/node/binary", { key: nodeToken });
		H.eq("删除 Node 后节点令牌也 401", binaryAfterDelete.status, 401);
		await waitFor(
			"删除 Node 后节点清理本地凭据文件",
			async () => (!existsSync(credPath) ? true : null),
			{ timeoutMs: 10000, intervalMs: 100 },
		);

		assertNoSecrets("服务端日志（全程）", String(server.log() || ""), secrets);
		assertNoSecrets("anode 日志（全程）", existsSync(anode.logPath) ? readFileSync(anode.logPath, "utf8") : "", secrets);

		const elapsed = Date.now() - suiteStart;
		H.check(`套件整体有界（${(elapsed / 1000).toFixed(1)}s < ${SUITE_BUDGET_MS / 1000}s）`, elapsed < SUITE_BUDGET_MS, `${elapsed}ms`);
		await anode.stop();
		anode = null;
		server.stop();
		server = null;
		H.removeTmpDir(tmpRoot);
	} finally {
		if (anode) await anode.stop();
		if (server) server.stop();
	}
}

main()
	.then(() => {
		const allPassed = H.summary(SUITE);
		process.exitCode = allPassed ? 0 : 1;
		setTimeout(() => process.exit(process.exitCode), 3000).unref();
	})
	.catch((e) => {
		console.error(`\n[node_cli_sa] 套件异常终止: ${e && e.stack ? e.stack : e}`);
		if (anode) {
			console.error("--- anode 输出（尾部） ---");
			console.error(anodeLogTail(8000));
		}
		if (server) {
			console.error("--- server 输出（尾部） ---");
			console.error(String(server.log() || "").slice(-4000));
		}
		H.bad("套件异常终止", String(e && e.message ? e.message : e).slice(0, 600));
		H.summary(SUITE);
		process.exit(1);
	});
