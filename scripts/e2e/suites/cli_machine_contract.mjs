#!/usr/bin/env node
import { spawn, spawnSync } from "node:child_process";
import { closeSync, existsSync, mkdirSync, openSync, readFileSync, readdirSync, statSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import net from "node:net";
import path from "node:path";
import { randomUUID } from "node:crypto";

import * as H from "../lib/harness.mjs";
import * as V from "../lib/v4.mjs";

const SUITE = "cli_machine_contract";
const NS = V.DEFAULT_NS;
const SHELL_BODY = [
	"---",
	"name: %s",
	"description: Anotify operations via anotifyctl",
	"---",
	"<!-- anotifyctl-skill-shell -->",
	"Run `anotifyctl skill show` to load the version-matched guide before acting.",
	"Do not cache the guide across binary upgrades.",
	"",
].join("\n");

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

let suiteStart = Date.now();
let server = null;
let anode = null;
let fixture = null;
let session = "";
let baseEnv = {};
let workDir = "";
let homeDir = "";
let projectDir = "";
let anodeDataDir = "";
let nodeName = "cli-machine-node";
let nodeId = "";
let anodeCredPath = "";
let socketPathGlobal = "";
let ignoredErrors = 0;

function shellFor(name) {
	return SHELL_BODY.replace("%s", name);
}

function expectExit(label, res, want) {
	H.check(
		`${label} 退出码=${want}`,
		!res.timedOut && res.code === want,
		`code=${res.code} timedOut=${res.timedOut} elapsed=${res.elapsedMs}ms stderr=${res.stderr.slice(0, 400)}`,
	);
}

function jsonResult(label, res) {
	const text = res.stdout.trim();
	if (!text || text.includes("\n")) {
		H.bad(`${label} stdout 为单行 JSON`, `stdout=${JSON.stringify(res.stdout.slice(0, 300))} stderr=${res.stderr.slice(0, 200)}`);
		return null;
	}
	let value = null;
	try {
		value = JSON.parse(text);
	} catch (err) {
		H.bad(`${label} stdout 是合法 JSON`, `${err.message}; stdout=${text.slice(0, 300)}`);
		return null;
	}
	H.check(
		`${label} stdout 是单个 JSON 对象`,
		value !== null && typeof value === "object" && !Array.isArray(value),
		text.slice(0, 200),
	);
	return value;
}

function sseEvents(res) {
	const events = [];
	const lines = res.stdout.split("\n").map((line) => line.trim()).filter(Boolean);
	for (const line of lines) {
		try {
			events.push(JSON.parse(line));
		} catch (err) {
			events.push({ event: "__unparsed__", raw: line, parseError: String(err && err.message) });
		}
	}
	return events;
}

function runCtl(args, opts = {}) {
	const env = { ...process.env, ...baseEnv, ...(opts.env || {}) };
	return new Promise((resolve, reject) => {
		const started = Date.now();
		const proc = spawn(ctlBin(), args, {
			cwd: opts.cwd || workDir,
			env,
			stdio: [opts.stdin || "ignore", "pipe", "pipe"],
		});
		let stdout = "";
		let stderr = "";
		let timedOut = false;
		const timer = setTimeout(() => {
			timedOut = true;
			try {
				proc.kill("SIGKILL");
			} catch {
				ignoredErrors += 1;
			}
		}, opts.timeoutMs || 30000);
		proc.stdout.on("data", (chunk) => {
			stdout += chunk;
		});
		proc.stderr.on("data", (chunk) => {
			stderr += chunk;
		});
		proc.on("error", (err) => {
			clearTimeout(timer);
			reject(err);
		});
		proc.on("close", (code, signal) => {
			clearTimeout(timer);
			resolve({ args, code, signal, stdout, stderr, timedOut, elapsedMs: Date.now() - started });
		});
	});
}

let ctlBinPath = "";
function ctlBin() {
	return ctlBinPath;
}

async function poll(what, fn, { timeoutMs = 15000, intervalMs = 50 } = {}) {
	const deadline = Date.now() + timeoutMs;
	let last = null;
	for (;;) {
		last = await fn();
		if (last) return last;
		if (Date.now() > deadline) {
			throw new Error(`等待超时（${timeoutMs}ms）：${what}；最后观察=${JSON.stringify(last)}`);
		}
		await sleep(intervalMs);
	}
}

function anodeLog(tail = 3000) {
	try {
		const raw = readFileSync(path.join(anodeDataDir, "anode.log"), "utf8");
		return raw.length > tail ? raw.slice(-tail) : raw;
	} catch (err) {
		return String(err && err.message);
	}
}

async function startAnode(token) {
	const configPath = path.join(anodeDataDir, "anode.yaml");
	const yaml = [
		`name: ${nodeName}`,
		`server: ws://127.0.0.1:${server.port}`,
		`token: ${token}`,
		"namespaces:",
		`  - ${NS}`,
		`listen: unix://${path.join(anodeDataDir, "emit.sock")}`,
		"",
	].join("\n");
	writeFileSync(configPath, yaml, { mode: 0o600 });
	const logFd = openSync(path.join(anodeDataDir, "anode.log"), "w");
	const proc = spawn(H.ANODE_BIN, ["serve", "--config", configPath, "--data", anodeDataDir], {
		cwd: anodeDataDir,
		env: { ...process.env, PATH: "/usr/local/bin:/usr/bin:/bin", HOME: anodeDataDir },
		stdio: ["ignore", logFd, logFd],
	});
	let exited = null;
	proc.on("exit", (code, sig) => {
		exited = { code, sig };
	});
	return {
		proc,
		exited: () => exited,
		stop: async () => {
			if (exited) return exited;
			try {
				proc.kill("SIGTERM");
			} catch {
				ignoredErrors += 1;
			}
			const deadline = Date.now() + 8000;
			while (!exited && Date.now() < deadline) await sleep(50);
			if (!exited) {
				try {
					proc.kill("SIGKILL");
				} catch {
					ignoredErrors += 1;
				}
				await sleep(200);
			}
			try {
				closeSync(logFd);
			} catch {
				ignoredErrors += 1;
			}
			return exited;
		},
	};
}

async function api(method, p, body) {
	return H.req(server.base, p, { method, session, body });
}

async function mkCapability(name, script, timeoutSec = 30) {
	const body = V.capabilityBody({
		name,
		params: {},
		run: { entrypoint: "run.sh", files: { "run.sh": script } },
		requires: { commands: [], values: [] },
		lifecycle: { idempotent: false, timeoutSec },
		concurrency: { maxPerNode: 1 },
	});
	const res = await api("POST", `/v1/namespaces/${NS}/capabilities`, body);
	if (res.status !== 201) throw new Error(`建能力 ${name} 失败：${res.status} ${String(res.text).slice(0, 400)}`);
	return res.json;
}

async function mkSource(name, capability) {
	const body = V.sourceBody({
		name,
		kind: "webhook",
		enabled: true,
		config: {},
		targets: [{ capability }],
	});
	const res = await api("POST", `/v1/namespaces/${NS}/sources`, body);
	if (res.status !== 201) throw new Error(`建源 ${name} 失败：${res.status} ${String(res.text).slice(0, 400)}`);
	return res.json;
}

async function deployCapability(name) {
	const res = await api("POST", `/v1/namespaces/${NS}/capabilities/${encodeURIComponent(name)}/deploy`, { nodes: [nodeName] });
	if (res.status !== 200) throw new Error(`部署 ${name} 失败：${res.status} ${String(res.text).slice(0, 400)}`);
	return res.json;
}

async function getNode() {
	const res = await api("GET", `/v1/nodes/${encodeURIComponent(nodeName)}`);
	return res.json || {};
}

async function waitAnodeOnline() {
	return poll(
		"anode 上线并完成配置对齐",
		async () => {
			const doc = await getNode();
			const st = doc.status || {};
			const ready =
				!!st.agentVersion &&
				!!st.appliedRevision &&
				st.appliedRevision === st.configRevision &&
				Array.isArray(st.instances) &&
				st.instances.length >= 1;
			return ready ? doc : null;
		},
		{ timeoutMs: 15000 },
	).catch((err) => {
		throw new Error(`${err.message}\nanode 日志:\n${anodeLog()}`);
	});
}

async function waitDeploymentsApplied(names) {
	return poll(
		"部署行 applied",
		async () => {
			const res = await api("GET", `/v1/namespaces/${NS}/deployments`);
			const rows = res.json?.deployments || [];
			const ready = names.every((name) =>
				rows.some((row) => row.nodeId === nodeId && row.capability === name && row.state === "applied"),
			);
			return ready ? rows : null;
		},
		{ timeoutMs: 20000 },
	).catch((err) => {
		throw new Error(`${err.message}\nanode 日志:\n${anodeLog()}`);
	});
}

function writeEventFile(name, payload) {
	const file = path.join(workDir, `${name}.json`);
	writeFileSync(file, JSON.stringify({ payload }));
	return file;
}

function writeJSONFile(name, value) {
	const file = path.join(workDir, name);
	writeFileSync(file, JSON.stringify(value, null, 2));
	return file;
}

function countRows(table) {
	return V.countRows(server.dbPath, table);
}

function countTaskLogTails(taskId, attempt) {
	return V.withDB(server.dbPath, (db) => {
		const row = db.prepare("SELECT lines FROM task_log_tails WHERE task_id = ? AND attempt = ?").get(taskId, attempt);
		if (!row) return 0;
		const lines = JSON.parse(row.lines);
		return Array.isArray(lines) ? lines.length : 0;
	});
}

function homeFiles() {
	const out = [];
	const walk = (dir, prefix) => {
		for (const name of readdirSync(dir).sort()) {
			const full = path.join(dir, name);
			const rel = prefix ? `${prefix}/${name}` : name;
			if (statSync(full).isDirectory()) walk(full, rel);
			else out.push(rel);
		}
	};
	if (existsSync(homeDir)) walk(homeDir, "");
	return out.sort();
}

async function startFixtureServer(versionText, apiRevision, counter) {
	fixture = createServer((req, res) => {
		const urlPath = String(req.url || "").split("?")[0];
		if (urlPath === "/v1/meta") {
			res.writeHead(200, { "content-type": "application/json" });
			res.end(JSON.stringify({ service: "anotify", version: versionText, commit: "fixture", builtAt: "", apiRevision }));
			return;
		}
		if (urlPath.endsWith("/cancel")) {
			counter.writes += 1;
			res.writeHead(500, { "content-type": "application/json" });
			res.end(JSON.stringify({ apiVersion: "anotify/v1", kind: "Status", status: "Failure", code: 500, reason: "internal", message: "fixture failure" }));
			return;
		}
		res.writeHead(404, { "content-type": "application/json" });
		res.end(JSON.stringify({ reason: "NotFound", message: "not found" }));
	});
	await new Promise((resolve, reject) => {
		fixture.once("error", reject);
		fixture.listen(0, "127.0.0.1", resolve);
	});
	return fixture.address().port;
}

async function main() {
	H.startTimer();
	ctlBinPath = H.ANOTIFYCTL_BIN;
	H.check("anotifyctl 二进制存在", existsSync(ctlBinPath), ctlBinPath);
	if (!existsSync(ctlBinPath)) throw new Error(`缺少 anotifyctl 二进制 ${ctlBinPath}`);
	H.check("anode 二进制存在", existsSync(H.ANODE_BIN), H.ANODE_BIN);
	if (!existsSync(H.ANODE_BIN)) throw new Error(`缺少 anode 二进制 ${H.ANODE_BIN}`);

	workDir = H.mkdtempTmp("anotify-cli-machine-");
	homeDir = H.mkdtempTmp("anotify-cli-home-");
	projectDir = path.join(workDir, "project");
	mkdirSync(projectDir, { recursive: true });
	baseEnv = {
		HOME: homeDir,
		ANOTIFY_SERVER: "",
		ANOTIFY_LOCAL_SOCKET: "",
		ANOTIFY_CLI_URL: "",
		ANOTIFY_CLI_CREDENTIAL_FILE: "",
		ANOTIFY_NAMESPACE: "",
	};

	const configDir = path.join(homeDir, ".config", "anotify");
	mkdirSync(configDir, { recursive: true });
	writeFileSync(
		path.join(configDir, "credentials.json"),
		JSON.stringify({
			server: "http://127.0.0.1:1",
			apiKey: "ant_send_should_never_be_read",
			"notify:send": "ant_send_should_never_be_read",
			deviceName: "cli-machine-contract",
			createdAt: 1700000000,
		}),
		{ mode: 0o600 },
	);

	const socketPath = path.join(workDir, "anotify.sock");
	socketPathGlobal = socketPath;
	const stale = spawnSync(process.execPath, [
		"-e",
		`const net=require("net");const s=net.createServer();s.listen(${JSON.stringify(socketPath)},()=>{process.kill(process.pid,"SIGKILL")})`,
	]);
	H.check("预置陈旧 socket 文件", existsSync(socketPath), String(stale.stderr || ""));

	server = await H.startServer({ suiteName: SUITE, rpId: "localhost", extraEnv: { ANOTIFY_LOCAL_SOCKET: socketPath } });
	H.check("陈旧 socket 被替换为可用 socket", existsSync(socketPath), socketPath);
	const sockMode = statSync(socketPath).mode & 0o777;
	H.eq("本地 socket 权限", sockMode.toString(8), "660");

	const seeded = H.seed(server.dbPath, "cliuser", { admin: true });
	session = seeded.session;
	const sendKey = seeded.sendKey;
	const anon = await H.req(server.base, "/v1/auth/me");
	H.eq("公开 TCP 无凭证访问 /v1/auth/me", anon.status, 401);

	const localArgs = ["--server", `unix://${socketPath}`];
	const local = (extra = []) => [...extra, ...localArgs];

	const whoRes = await runCtl(local(["whoami", "--json"]));
	expectExit("本地 whoami", whoRes, 0);
	const who = jsonResult("本地 whoami", whoRes);
	H.eq("本地 whoami principalKind", who?.principalKind, "local");
	H.eq("本地 whoami credentialSource", who?.credentialSource, "local_socket");
	H.eq("本地 whoami server", who?.server, `unix://${socketPath}`);
	H.check("本地 whoami user 形如 local:<uid>", /^local:\d+$/.test(String(who?.user || "")), String(who?.user));
	H.check("本地 whoami scopes 含 admin", Array.isArray(who?.scopes) && who.scopes.includes("admin"), JSON.stringify(who?.scopes));
	H.check("本地 whoami namespaces 含 default", Array.isArray(who?.namespaces) && who.namespaces.includes(NS), JSON.stringify(who?.namespaces));
	H.check(
		"本地 whoami 不泄露凭据",
		!whoRes.stdout.includes(session) && !whoRes.stdout.includes(sendKey) && !whoRes.stdout.includes("ant_send_"),
		whoRes.stdout.slice(0, 300),
	);

	const ctxRes = await runCtl(["context", "-n", NS, "--json"], { env: { ANOTIFY_LOCAL_SOCKET: socketPath } });
	expectExit("本地 context", ctxRes, 0);
	const ctx = jsonResult("本地 context", ctxRes);
	H.eq("context serverKind", ctx?.serverKind, "unix");
	H.eq("context credentialSource", ctx?.credentialSource, "local_socket");
	H.eq("context principalKind", ctx?.principalKind, "local");
	H.eq("context namespace", ctx?.namespace, NS);
	H.eq("context namespaceSource", ctx?.namespaceSource, "flag");
	H.eq("context 不读 notify:send 凭据文件", ctx?.credentialFile, undefined);

	const missingCtx = await runCtl(["context", "--json"]);
	expectExit("缺上下文 context", missingCtx, 2);
	const missingJson = jsonResult("缺上下文 context", missingCtx);
	H.eq("缺上下文 reason", missingJson?.reason, "missing_context");

	const badCombo = await runCtl(["whoami", ...localArgs, "--credential-file", "/tmp/does-not-exist.json", "--json"]);
	expectExit("unix socket 配 --credential-file", badCombo, 2);
	const badComboJson = jsonResult("unix socket 配 --credential-file", badCombo);
	H.eq("unix socket 配 --credential-file reason", badComboJson?.reason, "invalid_context");

	const verRes = await runCtl(["version", "--json"]);
	expectExit("version --json", verRes, 0);
	const ver = jsonResult("version --json", verRes);
	const expectedExitCodes = {
		0: "success",
		1: "command_failed",
		2: "usage",
		3: "not_found",
		4: "server_unreachable",
		5: "task_failed",
		124: "wait_timeout",
		130: "interrupted",
	};
	for (const [code, name] of Object.entries(expectedExitCodes)) {
		H.eq(`version exitCodes[${code}]`, ver?.exitCodes?.[code], name);
	}
	H.eq("version exitCodes 条目数", Object.keys(ver?.exitCodes || {}).length, Object.keys(expectedExitCodes).length);
	H.eq("version apiRevision", ver?.apiRevision, "v4-g3c");
	H.check("version version/commit 非空", typeof ver?.version === "string" && !!ver.version && !!ver.commit, `${ver?.version}+${ver?.commit}`);

	const checkRes = await runCtl(["version", "--check", ...localArgs, "--json"]);
	expectExit("version --check", checkRes, 0);
	const checkJson = jsonResult("version --check", checkRes);
	H.eq("version --check server.service", checkJson?.server?.service, "anotify");
	H.eq("version --check server.apiRevision", checkJson?.server?.apiRevision, ver?.apiRevision);
	H.eq("version --check compatible", checkJson?.server?.compatible, true);

	const unreachableCheck = await runCtl(["version", "--check", "--server", "unix:///nonexistent/cli-machine.sock", "--json"]);
	expectExit("version --check 不可达", unreachableCheck, 4);
	const unreachableJson = jsonResult("version --check 不可达", unreachableCheck);
	H.eq("version --check 不可达 reason", unreachableJson?.reason, "server_unreachable");

	const emptyTasks = await runCtl(local(["tasks", "ls", "--namespace", NS, "--json"]));
	expectExit("初始 tasks ls", emptyTasks, 0);
	const emptyTasksJson = jsonResult("初始 tasks ls", emptyTasks);
	H.check("空任务列表是 [] 不是 null", Array.isArray(emptyTasksJson?.items) && emptyTasksJson.items.length === 0, JSON.stringify(emptyTasksJson));

	const initialStatus = await runCtl(local(["status", "--namespace", NS, "--json"]));
	expectExit("初始 status", initialStatus, 0);
	const initialStatusJson = jsonResult("初始 status", initialStatus);
	H.eq("初始 status namespace", initialStatusJson?.namespace, NS);
	H.eq("初始 status failed", initialStatusJson?.counts?.failed, 0);
	H.check("初始 status attention 是空数组", Array.isArray(initialStatusJson?.attention) && initialStatusJson.attention.length === 0, JSON.stringify(initialStatusJson?.attention));

	const apiList = await runCtl(["api", "list", "--json"]);
	expectExit("api list", apiList, 0);
	const apiListJson = jsonResult("api list", apiList);
	H.check("api list total 与 operations 一致", apiListJson?.total === apiListJson?.operations?.length && apiListJson?.total > 0, String(apiListJson?.total));
	H.eq("api list 覆盖五份 spec", apiListJson?.specFiles?.length, 5);

	const apiListFiltered = await runCtl(["api", "list", "--filter", "tasks", "--json"]);
	expectExit("api list --filter tasks", apiListFiltered, 0);
	const apiListFilteredJson = jsonResult("api list --filter tasks", apiListFiltered);
	H.check(
		"api list --filter tasks 收敛到任务操作",
		Array.isArray(apiListFilteredJson?.operations) &&
			apiListFilteredJson.operations.some((op) => op.operationId === "listTasks") &&
			apiListFilteredJson.total === apiListFilteredJson.operations.length &&
			apiListFilteredJson.total > 0 &&
			apiListFilteredJson.total < apiListJson.total,
		JSON.stringify(apiListFilteredJson).slice(0, 300),
	);

	const apiListNone = await runCtl(["api", "list", "--filter", "zzz-no-such-op", "--json"]);
	expectExit("api list 无匹配", apiListNone, 0);
	const apiListNoneJson = jsonResult("api list 无匹配", apiListNone);
	H.eq("api list 无匹配 total", apiListNoneJson?.total, 0);
	H.check("api list 空 operations 是 []", Array.isArray(apiListNoneJson?.operations) && apiListNoneJson.operations.length === 0, JSON.stringify(apiListNoneJson?.operations));

	const describeMe = await runCtl(["api", "describe", "--operation", "getMe", "--json"]);
	expectExit("api describe getMe", describeMe, 0);
	const meDoc = jsonResult("api describe getMe", describeMe);
	H.eq("describe getMe operationId", meDoc?.operationId, "getMe");
	H.eq("describe getMe method", meDoc?.method, "GET");
	H.eq("describe getMe path", meDoc?.path, "/v1/auth/me");
	H.eq("describe getMe specFile", meDoc?.specFile, "auth.yaml");
	H.check("describe getMe 有 outputSchema", !!meDoc?.outputSchema, JSON.stringify(meDoc?.outputSchema));
	H.check("describe getMe 有 responseExamples", Array.isArray(meDoc?.responseExamples) && meDoc.responseExamples.length > 0, JSON.stringify(meDoc?.responseExamples));
	H.check("describe getMe validationNotes 是数组", Array.isArray(meDoc?.validationNotes), JSON.stringify(meDoc?.validationNotes));

	const describeMeta = await runCtl(["api", "describe", "--operation", "GET /v1/meta", "--json"]);
	expectExit("api describe GET /v1/meta", describeMeta, 0);
	const metaDoc = jsonResult("api describe GET /v1/meta", describeMeta);
	H.eq("describe getServerMeta operationId", metaDoc?.operationId, "getServerMeta");
	H.check("describe 有 validationNotes（version_source）", Array.isArray(metaDoc?.validationNotes) && metaDoc.validationNotes.some((note) => note.code === "version_source" && String(note.rule || "").length > 10), JSON.stringify(metaDoc?.validationNotes));

	const apiCallMe = await runCtl(local(["api", "call", "--method", "GET", "--path", "/v1/auth/me", "--json"]));
	expectExit("api call GET /v1/auth/me", apiCallMe, 0);
	const apiCallMeJson = jsonResult("api call GET /v1/auth/me", apiCallMe);
	H.check("api call me 返回本地身份", /^local:\d+$/.test(String(apiCallMeJson?.username || "")), JSON.stringify(apiCallMeJson));

	const apiCallOp = await runCtl(local(["api", "call", "--operation", "GET /v1/namespaces/{namespace}/tasks", "--path", `/v1/namespaces/${NS}/tasks`, "--json"]));
	expectExit("api call --operation + --path", apiCallOp, 0);
	const apiCallOpJson = jsonResult("api call --operation + --path", apiCallOp);
	H.check("api call 返回任务列表", Array.isArray(apiCallOpJson?.items), JSON.stringify(apiCallOpJson).slice(0, 200));

	const apiCallPlaceholder = await runCtl(local(["api", "call", "--operation", "GET /v1/namespaces/{namespace}/tasks", "--json"]));
	expectExit("api call 模板占位符未替换", apiCallPlaceholder, 2);
	const placeholderJson = jsonResult("api call 模板占位符未替换", apiCallPlaceholder);
	H.eq("api call 占位符 reason", placeholderJson?.reason, "usage");

	const apiCall404 = await runCtl(local(["api", "call", "--method", "GET", "--path", `/v1/namespaces/${NS}/tasks/tsk_missing000000000000`, "--json"]));
	expectExit("api call 404", apiCall404, 3);
	const apiCall404Json = jsonResult("api call 404", apiCall404);
	H.eq("api call 404 reason", apiCall404Json?.reason, "NotFound");
	H.eq("api call 404 code", apiCall404Json?.code, 404);
	H.check("api call 404 stderr 带 HTTP 状态", apiCall404.stderr.includes("HTTP 404"), apiCall404.stderr.slice(0, 200));

	const adminConfig = await runCtl(local(["api", "call", "--method", "GET", "--path", "/v1/system/config", "--json"]));
	expectExit("本地 api call 管理员端点", adminConfig, 0);
	const adminConfigJson = jsonResult("本地 api call 管理员端点", adminConfig);
	H.check("本地 admin 读系统配置成功", adminConfigJson && typeof adminConfigJson === "object", JSON.stringify(adminConfigJson).slice(0, 200));

	const logsShort = await runCtl(local(["logs", "tsk_", "--namespace", NS, "--json"]));
	expectExit("logs 短 ID", logsShort, 2);
	const logsShortJson = jsonResult("logs 短 ID", logsShort);
	H.check("logs 短 ID 报 usage", logsShortJson?.reason === "usage" && String(logsShortJson?.message || "").includes("full tsk_ ID"), JSON.stringify(logsShortJson));

	const tasksGetShort = await runCtl(local(["tasks", "get", "tsk_", "--namespace", NS, "--json"]));
	expectExit("tasks get 短 ID", tasksGetShort, 2);
	const tasksGetShortJson = jsonResult("tasks get 短 ID", tasksGetShort);
	H.check("tasks get 短 ID 报 usage", tasksGetShortJson?.reason === "usage" && String(tasksGetShortJson?.message || "").includes("full tsk_ ID"), JSON.stringify(tasksGetShortJson));

	const capOkScript = [
		"#!/bin/sh",
		"set -eu",
		'echo "cli-ok stdout line"',
		'echo "cli-ok stderr line" >&2',
		'mkdir -p "$ANOTIFY_ARTIFACT_DIR"',
		"printf 'cli-artifact payload\\n' > \"$ANOTIFY_ARTIFACT_DIR/report.txt\"",
		"exit 0",
		"",
	].join("\n");
	const capFailScript = ["#!/bin/sh", "set -eu", 'echo "cli-fail stdout line"', "exit 2", ""].join("\n");
	const capPendingScript = ["#!/bin/sh", "set -eu", 'echo "never runs"', "exit 0", ""].join("\n");
	await mkCapability("cli-cap-ok", capOkScript);
	await mkCapability("cli-cap-fail", capFailScript);
	await mkCapability("cli-cap-pending", capPendingScript);
	await mkSource("cli-src-ok", "cli-cap-ok");
	await mkSource("cli-src-fail", "cli-cap-fail");
	await mkSource("cli-src-pending", "cli-cap-pending");

	const createNode = await api("POST", "/v1/nodes", V.envelope("Node", { name: nodeName }, { namespaces: [NS] }));
	H.eq("登记节点", createNode.status, 201);
	nodeId = createNode.json?.metadata?.uid || "";
	H.check("节点 uid 非空", !!nodeId, String(nodeId));
	const tokenRes = await api("POST", `/v1/nodes/${encodeURIComponent(nodeName)}/tokens`, {});
	H.eq("签发节点令牌", tokenRes.status, 200);
	const nodeToken = tokenRes.json?.token || "";
	H.check("节点令牌非空", nodeToken.length >= 20, String(nodeToken.length));

	anodeDataDir = H.mkdtempTmp("anotify-cli-anode-");
	anode = await startAnode(nodeToken);
	await waitAnodeOnline();
	await deployCapability("cli-cap-ok");
	await deployCapability("cli-cap-fail");
	await waitDeploymentsApplied(["cli-cap-ok", "cli-cap-fail"]);

	const applyCapPath = writeJSONFile(
		"cap-apply.json",
		V.capabilityBody({
			name: "cli-cap-apply",
			params: {},
			run: { entrypoint: "run.sh", files: { "run.sh": "#!/bin/sh\nexit 0\n" } },
			requires: { commands: [], values: [] },
			lifecycle: { idempotent: false, timeoutSec: 10 },
			concurrency: { maxPerNode: 1 },
		}),
	);

	const dryApply = await runCtl(local(["apply", "--file", applyCapPath, "--namespace", NS, "--dry-run", "--json"]));
	expectExit("apply --dry-run", dryApply, 0);
	const dryApplyJson = jsonResult("apply --dry-run", dryApply);
	H.eq("apply dry-run 标记", dryApplyJson?.dryRun, true);
	H.eq("apply dry-run 方法", dryApplyJson?.method, "POST");
	H.eq("apply dry-run 路径", dryApplyJson?.path, `/v1/namespaces/${NS}/capabilities`);
	const afterDryGet = await runCtl(local(["get", "capability/cli-cap-apply", "--namespace", NS, "--json"]));
	expectExit("dry-run 后读取未创建的能力", afterDryGet, 3);
	const afterDryGetJson = jsonResult("dry-run 后读取未创建的能力", afterDryGet);
	H.eq("dry-run 零写入 reason", afterDryGetJson?.reason, "NotFound");

	const applyCap = await runCtl(local(["apply", "--file", applyCapPath, "--namespace", NS, "--json"]), { stdin: "ignore", timeoutMs: 10000 });
	H.check("非 TTY 写命令不阻塞", !applyCap.timedOut, `timedOut=${applyCap.timedOut} elapsed=${applyCap.elapsedMs}ms`);
	expectExit("非 TTY apply 无 --yes", applyCap, 0);
	const applyCapJson = jsonResult("非 TTY apply 无 --yes", applyCap);
	H.eq("apply 创建的能力名", applyCapJson?.metadata?.name, "cli-cap-apply");
	const capGet = await runCtl(local(["get", "capability/cli-cap-apply", "--namespace", NS, "--json"]));
	expectExit("get capability --json", capGet, 0);
	const capGetJson = jsonResult("get capability --json", capGet);
	H.eq("get capability 名字", capGetJson?.metadata?.name, "cli-cap-apply");
	const capGetYaml = await runCtl(local(["get", "capability/cli-cap-apply", "--namespace", NS]));
	expectExit("get capability 默认 YAML", capGetYaml, 0);
	H.check("get 默认输出 YAML", capGetYaml.stdout.includes("kind: Capability") && capGetYaml.stdout.includes("name: cli-cap-apply"), capGetYaml.stdout.slice(0, 200));

	const casSourceBody = V.sourceBody({
		name: "cli-src-cas",
		kind: "webhook",
		enabled: true,
		config: {},
		targets: [{ capability: "cli-cap-ok" }],
	});
	const casSourcePath = writeJSONFile("src-cas.json", casSourceBody);
	const applySrc = await runCtl(local(["apply", "--file", casSourcePath, "--namespace", NS, "--json"]), { stdin: "ignore", timeoutMs: 10000 });
	expectExit("apply 源", applySrc, 0);
	const applySrcJson = jsonResult("apply 源", applySrc);
	const rv1 = applySrcJson?.metadata?.resourceVersion || "";
	H.check("新源带 resourceVersion", typeof rv1 === "string" && rv1.length > 0, String(rv1));
	const bump = await api("PATCH", `/v1/namespaces/${NS}/sources/cli-src-cas`, {
		apiVersion: "anotify/v1",
		kind: "Source",
		metadata: { name: "cli-src-cas", resourceVersion: rv1 },
		spec: { enabled: false },
	});
	H.eq("API PATCH 源推进 resourceVersion", bump.status, 200);
	const rv2 = bump.json?.metadata?.resourceVersion || "";
	H.check("resourceVersion 已变化", !!rv2 && rv2 !== rv1, `${rv1} -> ${rv2}`);

	const stalePatchDoc = {
		apiVersion: "anotify/v1",
		kind: "Source",
		metadata: { name: "cli-src-cas", resourceVersion: rv1 },
		spec: { enabled: true },
	};
	const stalePatchPath = writeJSONFile("src-cas-stale-patch.json", stalePatchDoc);
	const stalePatchRaw = readFileSync(stalePatchPath, "utf8");
	const stalePatch = await runCtl(local(["patch", "--file", stalePatchPath, "--namespace", NS, "--json"]));
	expectExit("CAS 冲突 patch", stalePatch, 3);
	const stalePatchJson = jsonResult("CAS 冲突 patch", stalePatch);
	H.eq("CAS 409 reason", stalePatchJson?.reason, "resource_version_conflict");
	H.eq("CAS 409 code", stalePatchJson?.code, 409);
	H.eq("CAS 409 details.current.resourceVersion", stalePatchJson?.details?.current?.resourceVersion, rv2);
	H.check("CAS 409 stderr 保留服务端摘要", stalePatch.stderr.includes("HTTP 409") && stalePatch.stderr.includes("reason=resource_version_conflict"), stalePatch.stderr.slice(0, 300));
	H.eq("CAS 409 不改写草稿文件", readFileSync(stalePatchPath, "utf8"), stalePatchRaw);

	const deleteDry = await runCtl(local(["delete", "source/cli-src-cas", "--namespace", NS, "--resource-version", rv2, "--dry-run", "--json"]));
	expectExit("delete --dry-run", deleteDry, 0);
	const deleteDryJson = jsonResult("delete --dry-run", deleteDry);
	H.eq("delete dry-run 标记", deleteDryJson?.dryRun, true);
	const srcStill = await runCtl(local(["get", "source/cli-src-cas", "--namespace", NS, "--json"]));
	expectExit("delete dry-run 后源仍存在", srcStill, 0);
	const srcStillJson = jsonResult("delete dry-run 后源仍存在", srcStill);
	H.eq("delete dry-run 后 resourceVersion 未变", srcStillJson?.metadata?.resourceVersion, rv2);

	const deployDry = await runCtl(local(["capabilities", "deploy", "--namespace", NS, "--capability", "cli-cap-apply", "--dry-run", "--yes", "--json"]));
	expectExit("capabilities deploy --dry-run 不支持", deployDry, 2);
	H.check("不支持的 dry-run fail closed", deployDry.stderr.includes("--dry-run is not supported"), deployDry.stderr.slice(0, 300));
	H.eq("不支持的 dry-run stdout 为空", deployDry.stdout.trim(), "");

	const srcDryTaskCountBefore = countRows("tasks");
	const evtDry = writeEventFile("evt-dry", { marker: "dry" });
	const srcDry = await runCtl(local(["sources", "dry-run", "--namespace", NS, "--source", "cli-src-ok", "--event-file", evtDry, "--json"]));
	expectExit("sources dry-run", srcDry, 0);
	const srcDryJson = jsonResult("sources dry-run", srcDry);
	H.check("sources dry-run 只回预览", Array.isArray(srcDryJson?.targets) && srcDryJson.targets.length === 1 && srcDryJson.targets[0].capability === "cli-cap-ok", JSON.stringify(srcDryJson));
	H.check("sources dry-run 不含 taskId/eventId", !("taskId" in (srcDryJson || {})) && !("eventId" in (srcDryJson || {})) && !JSON.stringify(srcDryJson).includes("tsk_"), JSON.stringify(srcDryJson).slice(0, 200));
	const srcFireDry = await runCtl(local(["sources", "fire", "--namespace", NS, "--source", "cli-src-ok", "--event-file", evtDry, "--dry-run", "--json"]));
	expectExit("sources fire --dry-run", srcFireDry, 0);
	H.eq("sources dry-run 零写入", countRows("tasks"), srcDryTaskCountBefore);

	const evtOk = writeEventFile("evt-ok", { marker: `ok-${randomUUID()}` });
	const fireOk = await runCtl(local(["sources", "fire", "--namespace", NS, "--source", "cli-src-ok", "--event-file", evtOk, "--wait", "--timeout", "30s", "--json"]), { timeoutMs: 40000 });
	expectExit("sources fire --wait 成功", fireOk, 0);
	const fireOkJson = jsonResult("sources fire --wait 成功", fireOk);
	const okTaskId = fireOkJson?.tasks?.[0]?.taskId || "";
	const okTraceId = fireOkJson?.traceId || "";
	H.check("fire 回执 taskId 是完整 tsk_ ID", /^tsk_[A-Za-z0-9]+$/.test(okTaskId) && okTaskId.length > 12, okTaskId);
	H.check("fire 回执 traceId 是完整 trc_ ID", /^trc_[A-Za-z0-9]+$/.test(okTraceId) && okTraceId.length > 12, okTraceId);
	H.eq("fire --wait 未超时", fireOkJson?.wait?.timedOut, false);
	H.eq("fire --wait 任务成功", fireOkJson?.wait?.tasks?.[0]?.phase, "succeeded");
	H.eq("fire --wait 状态是终态", fireOkJson?.wait?.tasks?.[0]?.terminal, true);
	H.eq("fire --wait 引用同一任务 ID", fireOkJson?.wait?.tasks?.[0]?.taskId, okTaskId);

	const okGet = await runCtl(local(["tasks", "get", okTaskId, "--namespace", NS, "--json"]));
	expectExit("tasks get 成功任务", okGet, 0);
	const okTaskDoc = jsonResult("tasks get 成功任务", okGet);
	H.eq("tasks get 名字是完整任务 ID", okTaskDoc?.metadata?.name, okTaskId);
	H.eq("tasks get 相位", okTaskDoc?.status?.phase, "succeeded");
	H.eq("任务落真节点", okTaskDoc?.status?.nodeName, nodeName);
	const artifacts = okTaskDoc?.status?.result?.artifacts || [];
	H.eq("任务产物条目数", artifacts.length, 1);
	H.eq("任务产物路径", artifacts[0]?.path, "artifacts/report.txt");
	H.check("任务产物 sha256 形如 64 位 hex", /^[0-9a-f]{64}$/.test(String(artifacts[0]?.sha256 || "")), String(artifacts[0]?.sha256));

	const traceRes = await runCtl(local(["trace", okTraceId, "--namespace", NS, "--json"]));
	expectExit("trace 成功 trace", traceRes, 0);
	const traceJson = jsonResult("trace 成功 trace", traceRes);
	const traceNames = (traceJson?.tasks || []).map((task) => task?.metadata?.name);
	H.check("trace.tasks 含完整任务 ID", traceNames.includes(okTaskId), JSON.stringify(traceNames));

	const artifactsRes = await runCtl(local(["artifacts", "--namespace", NS, "--task", okTaskId, "--json"]));
	expectExit("artifacts", artifactsRes, 0);
	const artifactsJson = jsonResult("artifacts", artifactsRes);
	H.check("artifacts 同源任务产物", Array.isArray(artifactsJson?.artifacts) && artifactsJson.artifacts[0]?.path === "artifacts/report.txt", JSON.stringify(artifactsJson));

	const logsGet = await runCtl(local(["logs", okTaskId, "--namespace", NS, "--json"]));
	expectExit("logs 同步读取", logsGet, 0);
	const logsGetJson = jsonResult("logs 同步读取", logsGet);
	const logLines = logsGetJson?.lines || [];
	H.check("同步日志含 stdout 原文", logLines.some((line) => line.text === "cli-ok stdout line" && line.stream === "stdout"), JSON.stringify(logLines.map((line) => line.stream)));
	H.check("同步日志含 stderr 原文", logLines.some((line) => line.text === "cli-ok stderr line" && line.stream === "stderr"), JSON.stringify(logLines.map((line) => line.stream)));
	H.check("每行日志带序号", logLines.every((line) => Number.isInteger(line.sequence)), JSON.stringify(logLines.map((line) => line.sequence)));
	const attempt = logsGetJson?.attempt || 1;

	const logsFollow = await runCtl(local(["logs", okTaskId, "--namespace", NS, "--follow", "--json"]));
	expectExit("logs --follow", logsFollow, 0);
	const followEvents = sseEvents(logsFollow);
	const logsEvents = followEvents.filter((ev) => ev.event === "logs");
	const endEvents = followEvents.filter((ev) => ev.event === "end");
	H.check("SSE 产出 logs 帧", logsEvents.length >= 1, JSON.stringify(followEvents).slice(0, 300));
	H.check("SSE logs 帧带完整 taskId 与真实日志行", logsEvents.some((ev) => ev.data?.taskId === okTaskId && (ev.data?.lines || []).some((line) => line.text === "cli-ok stdout line")), JSON.stringify(logsEvents).slice(0, 400));
	H.eq("SSE 以 end 帧收尾", endEvents.length >= 1 ? endEvents[endEvents.length - 1]?.data?.phase : "", "succeeded");
	H.eq("SSE end 帧带完整 taskId", endEvents[endEvents.length - 1]?.data?.taskId, okTaskId);
	const maxSeq = logsEvents.flatMap((ev) => ev.data?.lines || []).reduce((acc, line) => Math.max(acc, Number(line.sequence) || 0), 0);
	H.check("SSE logs 帧带递增序号", maxSeq > 0, String(maxSeq));

	const logsResume = await runCtl(local(["logs", okTaskId, "--namespace", NS, "--follow", "--after-sequence", String(maxSeq), "--json"]));
	expectExit("logs --follow --after-sequence 续传", logsResume, 0);
	const resumeEvents = sseEvents(logsResume);
	H.check("续传不再重推已见序号", resumeEvents.filter((ev) => ev.event === "logs").every((ev) => (ev.data?.lines || []).every((line) => Number(line.sequence) > maxSeq)), JSON.stringify(resumeEvents).slice(0, 300));
	H.check("续传仍以 end 帧结束", resumeEvents.some((ev) => ev.event === "end" && ev.data?.taskId === okTaskId), JSON.stringify(resumeEvents).slice(0, 300));

	const logsBadAfter = await runCtl(local(["logs", okTaskId, "--namespace", NS, "--after-sequence", "1", "--json"]));
	expectExit("--after-sequence 不带 --follow", logsBadAfter, 2);
	const logsBadAfterJson = jsonResult("--after-sequence 不带 --follow", logsBadAfter);
	H.check("--after-sequence 依赖 --follow", logsBadAfterJson?.reason === "usage" && String(logsBadAfterJson?.message || "").includes("--follow"), JSON.stringify(logsBadAfterJson));

	const fireFail = await runCtl(local(["sources", "fire", "--namespace", NS, "--source", "cli-src-fail", "--event-file", writeEventFile("evt-fail", { marker: `fail-${randomUUID()}` }), "--json"]));
	expectExit("sources fire 失败任务", fireFail, 0);
	const fireFailJson = jsonResult("sources fire 失败任务", fireFail);
	const failTaskId = fireFailJson?.tasks?.[0]?.taskId || "";
	H.check("失败源任务 ID 完整", /^tsk_[A-Za-z0-9]+$/.test(failTaskId), failTaskId);
	await poll(
		"失败任务到终态 failed",
		async () => {
			const res = await api("GET", `/v1/namespaces/${NS}/tasks/${encodeURIComponent(failTaskId)}`);
			return res.json?.status?.phase === "failed" ? res.json : null;
		},
		{ timeoutMs: 20000 },
	);
	const waitFailDefault = await runCtl(local(["wait", "task", failTaskId, "--namespace", NS, "--json"]));
	expectExit("wait task 失败任务默认 completed", waitFailDefault, 5);
	const waitFailDefaultJson = jsonResult("wait task 失败任务默认 completed", waitFailDefault);
	H.eq("wait task 失败输出完整任务 ID", waitFailDefaultJson?.tasks?.[0]?.taskId, failTaskId);
	H.eq("wait task 失败输出相位", waitFailDefaultJson?.tasks?.[0]?.phase, "failed");
	H.eq("wait task 失败未超时", waitFailDefaultJson?.timedOut, false);

	const waitFailFor = await runCtl(local(["wait", "task", failTaskId, "--namespace", NS, "--for", "failed", "--json"]));
	expectExit("wait task --for failed", waitFailFor, 0);
	const waitFailForJson = jsonResult("wait task --for failed", waitFailFor);
	H.eq("wait --for failed 匹配失败相位", waitFailForJson?.tasks?.[0]?.phase, "failed");
	H.eq("wait --for failed 回显 for", waitFailForJson?.for, "failed");

	const testFailed = await runCtl(local(["capabilities", "test", "--namespace", NS, "--capability", "cli-cap-fail", "--wait", "--timeout", "30s", "--json"]), { timeoutMs: 40000 });
	expectExit("capabilities test --wait 失败", testFailed, 5);
	const testFailedJson = jsonResult("capabilities test --wait 失败", testFailed);
	const failTestTaskId = testFailedJson?.tasks?.[0]?.taskId || "";
	const failTraceId = testFailedJson?.traceId || "";
	H.check("test 回执任务 ID 完整", /^tsk_[A-Za-z0-9]+$/.test(failTestTaskId), failTestTaskId);
	H.eq("test --wait 输出失败相位", testFailedJson?.wait?.tasks?.[0]?.phase, "failed");
	H.eq("test --wait 未超时", testFailedJson?.wait?.timedOut, false);

	const waitTraceFail = await runCtl(local(["wait", "trace", failTraceId, "--namespace", NS, "--timeout", "30s", "--json"]));
	expectExit("wait trace 失败 trace", waitTraceFail, 5);
	const waitTraceFailJson = jsonResult("wait trace 失败 trace", waitTraceFail);
	H.eq("wait trace 回显 traceId", waitTraceFailJson?.traceId, failTraceId);
	H.eq("wait trace 返回失败任务相位", waitTraceFailJson?.tasks?.[0]?.phase, "failed");

	const waitTraceOk = await runCtl(local(["wait", "trace", okTraceId, "--namespace", NS, "--timeout", "30s", "--json"]));
	expectExit("wait trace 成功 trace", waitTraceOk, 0);
	const waitTraceOkJson = jsonResult("wait trace 成功 trace", waitTraceOk);
	H.eq("wait trace 成功相位", waitTraceOkJson?.tasks?.[0]?.phase, "succeeded");
	H.eq("wait trace 成功未超时", waitTraceOkJson?.timedOut, false);

	const pendingFire = await runCtl(local(["sources", "fire", "--namespace", NS, "--source", "cli-src-pending", "--event-file", writeEventFile("evt-pending-1", { marker: `p1-${randomUUID()}` }), "--json"]));
	expectExit("sources fire pending", pendingFire, 0);
	const pendingFireJson = jsonResult("sources fire pending", pendingFire);
	const pendingTaskId = pendingFireJson?.tasks?.[0]?.taskId || "";
	const pendingTraceId = pendingFireJson?.traceId || "";
	H.check("pending 任务 ID 完整", /^tsk_[A-Za-z0-9]+$/.test(pendingTaskId), pendingTaskId);
	const pendingDoc = await poll(
		"pending 任务写出 waitingReason",
		async () => {
			const res = await api("GET", `/v1/namespaces/${NS}/tasks/${encodeURIComponent(pendingTaskId)}`);
			const st = res.json?.status || {};
			return st.phase === "pending" && st.waitingReason === "not_deployed" ? st : null;
		},
		{ timeoutMs: 5000 },
	);
	H.eq("pending 任务相位", pendingDoc.phase, "pending");
	H.eq("pending 任务 waitingReason", pendingDoc.waitingReason, "not_deployed");

	const fireTimeout = await runCtl(local(["sources", "fire", "--namespace", NS, "--source", "cli-src-pending", "--event-file", writeEventFile("evt-pending-2", { marker: `p2-${randomUUID()}` }), "--wait", "--timeout", "300ms", "--json"]), { timeoutMs: 15000 });
	expectExit("sources fire --wait 超时", fireTimeout, 124);
	const fireTimeoutJson = jsonResult("sources fire --wait 超时", fireTimeout);
	H.eq("fire --wait 超时标记", fireTimeoutJson?.wait?.timedOut, true);
	const fireTimeoutTask = fireTimeoutJson?.wait?.tasks?.[0] || {};
	H.check("fire --wait 超时输出完整任务 ID", /^tsk_[A-Za-z0-9]+$/.test(String(fireTimeoutTask.taskId || "")), JSON.stringify(fireTimeoutJson?.wait));
	H.eq("fire --wait 超时保留未终态相位", fireTimeoutTask.phase, "pending");
	H.check("fire --wait 超时输出 waitingReason 字段", Object.prototype.hasOwnProperty.call(fireTimeoutTask, "waitingReason") && typeof fireTimeoutTask.waitingReason === "string", JSON.stringify(fireTimeoutTask));

	const testTimeout = await runCtl(local(["capabilities", "test", "--namespace", NS, "--capability", "cli-cap-pending", "--wait", "--timeout", "300ms", "--json"]), { timeoutMs: 15000 });
	expectExit("capabilities test --wait 超时", testTimeout, 124);
	const testTimeoutJson = jsonResult("capabilities test --wait 超时", testTimeout);
	H.eq("test --wait 超时标记", testTimeoutJson?.wait?.timedOut, true);
	const testTimeoutTask = testTimeoutJson?.wait?.tasks?.[0] || {};
	H.eq("test --wait 超时相位", testTimeoutTask.phase, "pending");
	H.check("test --wait 超时输出 waitingReason 字段", Object.prototype.hasOwnProperty.call(testTimeoutTask, "waitingReason") && typeof testTimeoutTask.waitingReason === "string", JSON.stringify(testTimeoutTask));
	const pendingTestTaskId = testTimeoutJson?.tasks?.[0]?.taskId || "";
	H.check("test --wait 超时回执任务 ID 完整", /^tsk_[A-Za-z0-9]+$/.test(pendingTestTaskId), pendingTestTaskId);

	const waitTimeout = await runCtl(local(["wait", "task", pendingTaskId, "--namespace", NS, "--timeout", "300ms", "--json"]), { timeoutMs: 15000 });
	expectExit("wait task 超时", waitTimeout, 124);
	const waitTimeoutJson = jsonResult("wait task 超时", waitTimeout);
	H.eq("wait task 超时标记", waitTimeoutJson?.timedOut, true);
	H.eq("wait task 超时输出完整任务 ID", waitTimeoutJson?.tasks?.[0]?.taskId, pendingTaskId);
	H.eq("wait task 超时相位", waitTimeoutJson?.tasks?.[0]?.phase, "pending");
	H.eq("wait task 超时 waitingReason", waitTimeoutJson?.tasks?.[0]?.waitingReason, "not_deployed");
	H.eq("wait task 超时 terminal", waitTimeoutJson?.tasks?.[0]?.terminal, false);

	const waitTraceTimeout = await runCtl(local(["wait", "trace", pendingTraceId, "--namespace", NS, "--timeout", "300ms", "--json"]), { timeoutMs: 15000 });
	expectExit("wait trace 超时", waitTraceTimeout, 124);
	const waitTraceTimeoutJson = jsonResult("wait trace 超时", waitTraceTimeout);
	H.eq("wait trace 超时标记", waitTraceTimeoutJson?.timedOut, true);
	H.eq("wait trace 超时回显 traceId", waitTraceTimeoutJson?.traceId, pendingTraceId);
	H.eq("wait trace 超时任务相位", waitTraceTimeoutJson?.tasks?.[0]?.phase, "pending");

	const waitBadFor = await runCtl(local(["wait", "task", pendingTaskId, "--namespace", NS, "--for", "bogus", "--json"]));
	expectExit("wait task 非法 --for", waitBadFor, 2);
	H.check("非法 --for 提示", waitBadFor.stderr.includes("invalid --for phase"), waitBadFor.stderr.slice(0, 200));

	const waitMissing = await runCtl(local(["wait", "task", "tsk_missing000000000000", "--namespace", NS, "--timeout", "1s", "--json"]));
	expectExit("wait task 不存在", waitMissing, 3);
	const waitMissingJson = jsonResult("wait task 不存在", waitMissing);
	H.eq("wait task 不存在透传服务端 reason", waitMissingJson?.reason, "NotFound");

	const statusRes = await runCtl(local(["status", "--namespace", NS, "--json"]));
	expectExit("status 汇总", statusRes, 0);
	const statusJson = jsonResult("status 汇总", statusRes);
	H.check("status 统计失败任务", Number(statusJson?.counts?.failed) >= 1, JSON.stringify(statusJson?.counts));
	H.check("status 统计卡住任务", Number(statusJson?.counts?.stuck) >= 1, JSON.stringify(statusJson?.counts));
	H.check("status waitingReasons 含 not_deployed", Number(statusJson?.waitingReasons?.not_deployed) >= 1, JSON.stringify(statusJson?.waitingReasons));
	const attentionIds = (statusJson?.attention || []).map((item) => item.taskId);
	H.check("status attention 含失败任务完整 ID", attentionIds.includes(failTaskId), JSON.stringify(attentionIds));
	H.check("status attention 含 pending 任务完整 ID", attentionIds.includes(pendingTaskId), JSON.stringify(attentionIds));
	H.check("status attention 带下一步指引", (statusJson?.attention || []).every((item) => typeof item.nextStep === "string" && item.nextStep.length > 5), JSON.stringify(statusJson?.attention?.slice(0, 2)));

	const failedList = await runCtl(local(["tasks", "ls", "--namespace", NS, "--phase", "failed", "--json"]));
	expectExit("tasks ls --phase failed", failedList, 0);
	const failedListJson = jsonResult("tasks ls --phase failed", failedList);
	const failedItems = failedListJson?.items || [];
	H.check("tasks ls 过滤只返回 failed", failedItems.length >= 1 && failedItems.every((item) => item?.status?.phase === "failed"), JSON.stringify(failedItems.map((item) => item?.status?.phase)));
	H.check("tasks ls 含失败任务完整 ID", failedItems.some((item) => item?.metadata?.name === failTaskId), JSON.stringify(failedItems.map((item) => item?.metadata?.name)));

	const eventsList = await runCtl(local(["events", "ls", "--namespace", NS, "--limit", "5", "--json"]));
	expectExit("events ls", eventsList, 0);
	const eventsListJson = jsonResult("events ls", eventsList);
	H.check("events ls 返回事件列表且遵守 limit", Array.isArray(eventsListJson?.items) && eventsListJson.items.length > 0 && eventsListJson.items.length <= 5, String(eventsListJson?.items?.length));

	const cancelPending = await runCtl(local(["tasks", "cancel", pendingTaskId, "--namespace", NS, "--json"]), { stdin: "ignore", timeoutMs: 10000 });
	H.check("非 TTY 取消不阻塞", !cancelPending.timedOut, `timedOut=${cancelPending.timedOut} elapsed=${cancelPending.elapsedMs}ms`);
	expectExit("tasks cancel pending", cancelPending, 0);
	const cancelPendingJson = jsonResult("tasks cancel pending", cancelPending);
	H.eq("取消后相位 cancelled", cancelPendingJson?.status?.phase, "cancelled");

	const cliAccessGet = await api("GET", `/v1/nodes/${encodeURIComponent(nodeName)}/cli-access`);
	H.eq("读取 Node CLI 权限", cliAccessGet.status, 200);
	H.eq("初始 CLI 权限未启用", cliAccessGet.json?.spec?.enabled, false);
	const cliAccessRV = cliAccessGet.json?.metadata?.resourceVersion || "";
	H.check("CLI 权限带 resourceVersion", !!cliAccessRV, String(cliAccessRV));
	const cliAccessPut = await api("PUT", `/v1/nodes/${encodeURIComponent(nodeName)}/cli-access`, {
		apiVersion: "anotify/v1",
		kind: "NodeCLIAccess",
		metadata: { resourceVersion: cliAccessRV },
		spec: { enabled: true, scopes: ["console:read", "console:write"], namespaces: [NS] },
	});
	H.eq("启用 Node CLI 权限", cliAccessPut.status, 200);
	H.eq("CLI 权限已启用", cliAccessPut.json?.spec?.enabled, true);

	anodeCredPath = path.join(anodeDataDir, "cli-credential.json");
	await poll(
		"Node SA 凭据文件落盘",
		async () => (existsSync(anodeCredPath) ? true : null),
		{ timeoutMs: 10000 },
	).catch((err) => {
		throw new Error(`${err.message}\nanode 日志:\n${anodeLog()}`);
	});
	const credMode = statSync(anodeCredPath).mode & 0o777;
	H.eq("Node SA 凭据文件权限 0600", credMode.toString(8), "600");
	const cred = JSON.parse(readFileSync(anodeCredPath, "utf8"));
	H.eq("Node SA 凭据 apiBaseUrl 指向本 server", cred.apiBaseUrl, server.base);
	H.eq("Node SA 凭据节点名", cred.account?.nodeName, nodeName);
	H.eq("Node SA 凭据 account", cred.account?.name, "default");
	H.check("Node SA 凭据 token 非空", typeof cred.credential === "string" && cred.credential.length >= 20, String(cred.credential?.length));

	const nodeSrvArgs = ["--server", server.base, "--credential-file", anodeCredPath];
	const nodeLocal = (extra = []) => [...extra, ...nodeSrvArgs];

	const saWho = await runCtl(nodeLocal(["whoami", "--json"]));
	expectExit("Node SA whoami", saWho, 0);
	const saWhoJson = jsonResult("Node SA whoami", saWho);
	H.eq("Node SA whoami principalKind", saWhoJson?.principalKind, "node_service_account");
	H.eq("Node SA whoami credentialSource", saWhoJson?.credentialSource, "node_service_account");
	H.eq("Node SA whoami node", saWhoJson?.node, nodeName);
	H.eq("Node SA whoami account", saWhoJson?.account, "default");
	H.eq("Node SA whoami credentialFile", saWhoJson?.credentialFile, anodeCredPath);
	H.check("Node SA whoami scopes 含读写且无 admin", Array.isArray(saWhoJson?.scopes) && saWhoJson.scopes.includes("console:read") && saWhoJson.scopes.includes("console:write") && !saWhoJson.scopes.includes("admin"), JSON.stringify(saWhoJson?.scopes));
	H.check("Node SA whoami namespaces 限定 default", Array.isArray(saWhoJson?.namespaces) && saWhoJson.namespaces.length === 1 && saWhoJson.namespaces[0] === NS, JSON.stringify(saWhoJson?.namespaces));
	H.check("Node SA whoami 输出不含凭据原文", !saWho.stdout.includes(cred.credential) && !saWho.stderr.includes(cred.credential), saWho.stdout.slice(0, 200));

	const saCtx = await runCtl(["context", "-n", NS, "--json"], {
		env: { ANOTIFY_CLI_URL: server.base, ANOTIFY_CLI_CREDENTIAL_FILE: anodeCredPath },
	});
	expectExit("Node SA context 环境变量", saCtx, 0);
	const saCtxJson = jsonResult("Node SA context 环境变量", saCtx);
	H.eq("Node SA context serverKind", saCtxJson?.serverKind, "http");
	H.eq("Node SA context credentialSource", saCtxJson?.credentialSource, "node_service_account");
	H.eq("Node SA context principalKind", saCtxJson?.principalKind, "node_service_account");
	H.eq("Node SA context node", saCtxJson?.node, nodeName);
	H.eq("Node SA context namespace", saCtxJson?.namespace, NS);
	H.eq("Node SA context namespaceSource", saCtxJson?.namespaceSource, "flag");

	const saTasks = await runCtl(nodeLocal(["tasks", "ls", "--namespace", NS, "--json"]));
	expectExit("Node SA tasks ls", saTasks, 0);
	const saTasksJson = jsonResult("Node SA tasks ls", saTasks);
	H.check("Node SA tasks ls 读到任务", Array.isArray(saTasksJson?.items) && saTasksJson.items.some((item) => item?.metadata?.name === okTaskId), String(saTasksJson?.items?.length));

	const saStatus = await runCtl(nodeLocal(["status", "--namespace", NS, "--json"]));
	expectExit("Node SA status", saStatus, 0);
	const saStatusJson = jsonResult("Node SA status", saStatus);
	H.eq("Node SA status namespace", saStatusJson?.namespace, NS);

	const saTaskGet = await runCtl(nodeLocal(["tasks", "get", failTaskId, "--namespace", NS, "--json"]));
	expectExit("Node SA tasks get", saTaskGet, 0);
	const saTaskGetJson = jsonResult("Node SA tasks get", saTaskGet);
	H.eq("Node SA tasks get 完整 ID", saTaskGetJson?.metadata?.name, failTaskId);
	H.eq("Node SA tasks get 相位", saTaskGetJson?.status?.phase, "failed");

	const saLogs = await runCtl(nodeLocal(["logs", okTaskId, "--namespace", NS, "--follow", "--json"]));
	expectExit("Node SA logs --follow", saLogs, 0);
	const saLogEvents = sseEvents(saLogs);
	H.check("Node SA SSE 含 logs 与 end", saLogEvents.some((ev) => ev.event === "logs" && ev.data?.taskId === okTaskId) && saLogEvents.some((ev) => ev.event === "end" && ev.data?.phase === "succeeded"), JSON.stringify(saLogEvents).slice(0, 300));

	const saDescribe = await runCtl(nodeLocal(["api", "describe", "--operation", "getMe", "--json"]));
	expectExit("Node SA api describe", saDescribe, 0);
	const saDescribeJson = jsonResult("Node SA api describe", saDescribe);
	H.eq("Node SA api describe 不依赖连服务端", saDescribeJson?.operationId, "getMe");

	const saApiCall = await runCtl(nodeLocal(["api", "call", "--method", "GET", "--path", `/v1/namespaces/${NS}/tasks`, "--json"]));
	expectExit("Node SA api call tasks", saApiCall, 0);
	const saApiCallJson = jsonResult("Node SA api call tasks", saApiCall);
	H.check("Node SA api call 读到任务", Array.isArray(saApiCallJson?.items) && saApiCallJson.items.length > 0, String(saApiCallJson?.items?.length));

	const saAdmin = await runCtl(nodeLocal(["api", "call", "--method", "GET", "--path", "/v1/system/config", "--json"]));
	expectExit("Node SA 调管理员端点被拒", saAdmin, 1);
	const saAdminJson = jsonResult("Node SA 调管理员端点被拒", saAdmin);
	H.eq("Node SA 403 reason", saAdminJson?.reason, "Forbidden");
	H.eq("Node SA 403 code", saAdminJson?.code, 403);
	H.check("Node SA 403 stderr 保留 HTTP 状态", saAdmin.stderr.includes("HTTP 403"), saAdmin.stderr.slice(0, 300));

	const saDrain = await runCtl(nodeLocal(["nodes", "drain", "--node", nodeName, "--yes", "--json"]));
	expectExit("Node SA drain 被拒", saDrain, 1);
	const saDrainJson = jsonResult("Node SA drain 被拒", saDrain);
	H.check("Node SA drain 403 透传服务端错误正文", typeof saDrainJson?.error === "string" && saDrainJson.error.length > 0, JSON.stringify(saDrainJson));
	H.check("Node SA drain 403 stderr 保留 HTTP 状态", saDrain.stderr.includes("HTTP 403"), saDrain.stderr.slice(0, 300));
	const nodeAfterDrain = await getNode();
	H.eq("Node SA drain 被拒后无副作用", nodeAfterDrain?.status?.draining, false);

	const saFire = await runCtl(nodeLocal(["sources", "fire", "--namespace", NS, "--source", "cli-src-pending", "--event-file", writeEventFile("evt-sa", { marker: `sa-${randomUUID()}` }), "--json"]));
	expectExit("Node SA sources fire", saFire, 0);
	const saFireJson = jsonResult("Node SA sources fire", saFire);
	const saTaskId = saFireJson?.tasks?.[0]?.taskId || "";
	H.check("Node SA fire 回执任务 ID 完整", /^tsk_[A-Za-z0-9]+$/.test(saTaskId), saTaskId);
	const saCancel = await runCtl(nodeLocal(["tasks", "cancel", saTaskId, "--namespace", NS, "--yes", "--json"]));
	expectExit("Node SA tasks cancel", saCancel, 0);
	const saCancelJson = jsonResult("Node SA tasks cancel", saCancel);
	H.eq("Node SA 取消后相位", saCancelJson?.status?.phase, "cancelled");

	const tailCount = await poll(
		"尾段日志快照落库",
		async () => (countTaskLogTails(okTaskId, attempt) > 0 ? true : null),
		{ timeoutMs: 5000 },
	);
	H.check("task_log_tails 已记录尾段", tailCount === true, String(tailCount));

	await anode.stop();
	anode = null;
	await poll(
		"节点离线",
		async () => {
			const doc = await getNode();
			return doc.status?.online === false ? true : null;
		},
		{ timeoutMs: 10000 },
	);

	const snapshotLogs = await runCtl(local(["logs", okTaskId, "--namespace", NS, "--follow", "--json"]));
	expectExit("离线 logs --follow 走 snapshot", snapshotLogs, 0);
	const snapshotEvents = sseEvents(snapshotLogs);
	const snapshotFrames = snapshotEvents.filter((ev) => ev.event === "snapshot");
	H.check("SSE 产出 snapshot 帧", snapshotFrames.length === 1, JSON.stringify(snapshotEvents).slice(0, 400));
	H.check("snapshot 帧带快照标记与真实日志行", snapshotFrames[0]?.data?.snapshot === true && snapshotFrames[0]?.data?.taskId === okTaskId && (snapshotFrames[0]?.data?.lines || []).some((line) => line.text === "cli-ok stdout line"), JSON.stringify(snapshotFrames[0]?.data).slice(0, 400));
	H.check("snapshot 后以 end 帧收尾", snapshotEvents.some((ev) => ev.event === "end" && ev.data?.phase === "succeeded"), JSON.stringify(snapshotEvents).slice(0, 300));

	const snapshotResume = await runCtl(local(["logs", okTaskId, "--namespace", NS, "--follow", "--after-sequence", String(maxSeq), "--json"]));
	expectExit("离线 snapshot 遵守 afterSequence", snapshotResume, 0);
	const snapshotResumeEvents = sseEvents(snapshotResume);
	const snapshotResumeFrames = snapshotResumeEvents.filter((ev) => ev.event === "snapshot");
	H.check("snapshot 续传过滤已见序号", snapshotResumeFrames.length === 1 && (snapshotResumeFrames[0]?.data?.lines || []).length === 0, JSON.stringify(snapshotResumeFrames[0]?.data).slice(0, 300));
	H.check("snapshot 续传仍以 end 帧收尾", snapshotResumeEvents.some((ev) => ev.event === "end" && ev.data?.taskId === okTaskId), JSON.stringify(snapshotResumeEvents).slice(0, 300));

	const skillShow = await runCtl(["skill", "show", "--json"]);
	expectExit("skill show --json", skillShow, 0);
	const skillShowJson = jsonResult("skill show --json", skillShow);
	H.eq("skill show version 与二进制一致", skillShowJson?.version, ver?.version);
	H.eq("skill show commit 与二进制一致", skillShowJson?.commit, ver?.commit);
	H.check("skill show guide 是动态操作指南", typeof skillShowJson?.guide === "string" && skillShowJson.guide.includes("Anotify Agent") && skillShowJson.guide.includes("anotifyctl"), String(skillShowJson?.guide).slice(0, 120));

	const skillHuman = await runCtl(["skill", "show"]);
	expectExit("skill show 文本", skillHuman, 0);
	H.check("skill show 文本带头部版本", skillHuman.stdout.startsWith("# anotifyctl Agent Skill Guide\n") && skillHuman.stdout.includes(`- version: ${ver?.version}`) && skillHuman.stdout.includes(`- commit: ${ver?.commit}`), skillHuman.stdout.slice(0, 200));

	const skillDry = await runCtl(["skill", "setup", "--dry-run", "--json"]);
	expectExit("skill setup --dry-run", skillDry, 0);
	const skillDryJson = jsonResult("skill setup --dry-run", skillDry);
	const expectedAgentsPath = path.join(homeDir, ".agents", "skills", "anotify", "SKILL.md");
	const expectedClaudePath = path.join(homeDir, ".claude", "skills", "anotify", "SKILL.md");
	H.eq("skill dry-run 标记", skillDryJson?.dryRun, true);
	H.eq("skill dry-run 目标数", skillDryJson?.targets?.length, 2);
	H.check("skill dry-run 逐项 skipped", (skillDryJson?.targets || []).every((t) => t.status === "skipped"), JSON.stringify(skillDryJson?.targets));
	H.check("skill dry-run 目标路径正确", skillDryJson?.targets?.[0]?.path === expectedAgentsPath && skillDryJson?.targets?.[1]?.path === expectedClaudePath, JSON.stringify(skillDryJson?.targets));
	H.check("skill dry-run 零写入", !existsSync(expectedAgentsPath) && !existsSync(expectedClaudePath), homeFiles().join(","));

	const skillCreate = await runCtl(["skill", "setup", "--json"]);
	expectExit("skill setup 首次安装", skillCreate, 0);
	const skillCreateJson = jsonResult("skill setup 首次安装", skillCreate);
	H.check("skill setup 首次 created", (skillCreateJson?.targets || []).every((t) => t.status === "created"), JSON.stringify(skillCreateJson?.targets));
	H.eq("skill 安装在隔离 HOME 内", homeFiles().join(","), ".agents/skills/anotify/SKILL.md,.claude/skills/anotify/SKILL.md,.config/anotify/credentials.json");
	H.eq("skill 薄壳内容一致（.agents）", readFileSync(expectedAgentsPath, "utf8"), shellFor("anotify"));
	H.eq("skill 薄壳内容一致（.claude）", readFileSync(expectedClaudePath, "utf8"), shellFor("anotify"));
	const skillMode = statSync(expectedAgentsPath).mode & 0o777;
	H.eq("skill 文件权限 0644", skillMode.toString(8), "644");
	H.check("skill 薄壳不含 hooks 配置", !/hooks/i.test(readFileSync(expectedAgentsPath, "utf8")), readFileSync(expectedAgentsPath, "utf8"));

	const skillAgain = await runCtl(["skill", "setup", "--json"]);
	expectExit("skill setup 幂等", skillAgain, 0);
	const skillAgainJson = jsonResult("skill setup 幂等", skillAgain);
	H.check("skill setup 幂等 unchanged", (skillAgainJson?.targets || []).every((t) => t.status === "unchanged"), JSON.stringify(skillAgainJson?.targets));

	const statusUnchanged = await runCtl(["skill", "status", "--json"]);
	expectExit("skill status unchanged", statusUnchanged, 0);
	const statusUnchangedJson = jsonResult("skill status unchanged", statusUnchanged);
	H.check("skill status 报 unchanged", (statusUnchangedJson?.targets || []).every((t) => t.status === "unchanged"), JSON.stringify(statusUnchangedJson?.targets));

	writeFileSync(expectedAgentsPath, "<!-- anotifyctl-skill-shell -->\nold shell\n");
	const statusStale = await runCtl(["skill", "status", "--json"]);
	expectExit("skill status stale", statusStale, 0);
	const statusStaleJson = jsonResult("skill status stale", statusStale);
	H.eq("skill status 识别 stale", statusStaleJson?.targets?.[0]?.status, "stale");
	const setupUpdate = await runCtl(["skill", "setup", "--json"]);
	expectExit("skill setup 更新 stale", setupUpdate, 0);
	const setupUpdateJson = jsonResult("skill setup 更新 stale", setupUpdate);
	H.eq("skill setup 更新 stale 状态", setupUpdateJson?.targets?.[0]?.status, "updated");
	H.eq("skill setup 更新后内容恢复", readFileSync(expectedAgentsPath, "utf8"), shellFor("anotify"));

	writeFileSync(expectedClaudePath, "custom user skill\n");
	const setupConflict = await runCtl(["skill", "setup", "--json"]);
	expectExit("skill setup 冲突", setupConflict, 3);
	const setupConflictJson = jsonResult("skill setup 冲突", setupConflict);
	H.eq("skill setup 冲突状态", setupConflictJson?.targets?.[1]?.status, "conflict");
	H.eq("skill setup 冲突不覆盖", readFileSync(expectedClaudePath, "utf8"), "custom user skill\n");
	const setupForce = await runCtl(["skill", "setup", "--force", "--json"]);
	expectExit("skill setup --force", setupForce, 0);
	const setupForceJson = jsonResult("skill setup --force", setupForce);
	H.eq("skill setup --force 覆盖", setupForceJson?.targets?.[1]?.status, "updated");
	H.eq("skill setup --force 内容恢复", readFileSync(expectedClaudePath, "utf8"), shellFor("anotify"));

	const projectSetup = await runCtl(["skill", "setup", "--project", "--agent", "machine-test", "--json"], { cwd: projectDir });
	expectExit("skill setup --project", projectSetup, 0);
	const projectSetupJson = jsonResult("skill setup --project", projectSetup);
	const projectAgents = path.join(projectDir, ".agents", "skills", "machine-test", "SKILL.md");
	const projectClaude = path.join(projectDir, ".claude", "skills", "machine-test", "SKILL.md");
	H.check("skill --project 落到项目目录", projectSetupJson?.targets?.[0]?.path === projectAgents && projectSetupJson?.targets?.[1]?.path === projectClaude, JSON.stringify(projectSetupJson?.targets));
	H.eq("skill --agent 定制名称", readFileSync(projectAgents, "utf8"), shellFor("machine-test"));
	H.eq("skill --project 不改 HOME 结果", homeFiles().join(","), ".agents/skills/anotify/SKILL.md,.claude/skills/anotify/SKILL.md,.config/anotify/credentials.json");

	const counter = { writes: 0 };
	const fixturePort = await startFixtureServer(ver?.version || "0.0.0", ver?.apiRevision || "", counter);
	const fixtureCred = path.join(workDir, "fixture-credential.json");
	writeFileSync(
		fixtureCred,
		JSON.stringify({
			version: 1,
			apiBaseUrl: `http://127.0.0.1:${fixturePort}`,
			credential: "fixture-token-value",
			account: { id: "nsa_fixture", name: "default", nodeId: "node_fixture", nodeName: "fixture-node" },
		}),
		{ mode: 0o600 },
	);
	const noRetry = await runCtl(["tasks", "cancel", "tsk_fixture0000000001", "--namespace", NS, "--yes", "--server", `http://127.0.0.1:${fixturePort}`, "--credential-file", fixtureCred, "--json"]);
	expectExit("写操作遇 500", noRetry, 1);
	const noRetryJson = jsonResult("写操作遇 500", noRetry);
	H.eq("写操作 500 reason 透传", noRetryJson?.reason, "internal");
	H.eq("写操作 500 message 透传", noRetryJson?.message, "fixture failure");
	H.eq("写操作 500 code 透传", noRetryJson?.code, 500);
	H.eq("写操作不自动重试", counter.writes, 1);
	H.check("写操作 500 stderr 摘要", noRetry.stderr.includes("HTTP 500") && noRetry.stderr.includes("reason=internal"), noRetry.stderr.slice(0, 200));

	const unreachableList = await runCtl(["tasks", "ls", "--namespace", NS, "--server", "http://127.0.0.1:1", "--credential-file", fixtureCred, "--json"]);
	expectExit("服务端不可达", unreachableList, 4);
	const unreachableListJson = jsonResult("服务端不可达", unreachableList);
	H.eq("服务端不可达 reason", unreachableListJson?.reason, "server_unreachable");

	await new Promise((resolve) => fixture.close(resolve));
	fixture = null;

	server.stop();
	server = null;
	H.check("server 退出后清理本地 socket", !existsSync(socketPathGlobal), socketPathGlobal);

	const elapsed = Date.now() - suiteStart;
	H.check(`套件整体有界（${(elapsed / 1000).toFixed(1)}s < 120s）`, elapsed < 120000, `${elapsed}ms`);
}

async function cleanup() {
	if (anode) {
		await anode.stop();
		anode = null;
	}
	if (fixture) {
		try {
			await new Promise((resolve) => fixture.close(resolve));
		} catch {
			ignoredErrors += 1;
		}
		fixture = null;
	}
	if (server) {
		server.stop();
		server = null;
	}
	for (const dir of [workDir, homeDir, anodeDataDir]) {
		if (dir) H.removeTmpDir(dir);
	}
}

main()
	.then(async () => {
		await cleanup();
		H.eq("清理/杀进程无静默错误", ignoredErrors, 0);
		const allPassed = H.summary(SUITE);
		process.exitCode = allPassed ? 0 : 1;
		setTimeout(() => process.exit(process.exitCode), 3000).unref();
	})
	.catch(async (err) => {
		console.error(`\n[${SUITE}] 套件异常终止: ${err && err.stack ? err.stack : err}`);
		if (anode) console.error(`--- anode 日志 ---\n${anodeLog(6000)}`);
		if (server) {
			console.error("--- server 日志 ---");
			console.error(String(server.log() || "").slice(-4000));
		}
		await cleanup();
		H.eq("清理/杀进程无静默错误", ignoredErrors, 0);
		H.bad("套件异常终止", String(err && err.message ? err.message : err).slice(0, 800));
		H.summary(SUITE);
		process.exit(1);
	});
