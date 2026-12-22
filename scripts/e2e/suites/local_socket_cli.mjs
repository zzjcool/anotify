#!/usr/bin/env node
import { spawnSync } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, statSync, writeFileSync } from "node:fs";
import path from "node:path";
import * as H from "../lib/harness.mjs";

const SUITE = "local_socket_cli";
const PORT = 7700;
const NS = "default";

function buildCLI() {
	const dir = H.mkdtempTmp("anotifyctl-bin-");
	const bin = path.join(dir, "anotifyctl");
	const res = spawnSync("go", ["build", "-o", bin, "./cmd/anotifyctl"], {
		cwd: H.ROOT_DIR,
		encoding: "utf8",
		env: {
			...process.env,
			GOPROXY: "direct",
			GOSUMDB: "sum.golang.org",
			GOTOOLCHAIN: "auto",
		},
		timeout: 90000,
	});
	if (res.status !== 0 || !existsSync(bin)) {
		H.removeTmpDir(dir);
		throw new Error(
			`构建 anotifyctl 失败: status=${res.status} signal=${res.signal} error=${res.error} ${String(res.stderr || "").slice(0, 300)}`,
		);
	}
	return { bin, dir };
}

function runCLI(ctx, args, extraEnv = {}) {
	const res = spawnSync(ctx.bin, args, {
		cwd: H.ROOT_DIR,
		env: { ...ctx.env, ...extraEnv },
		encoding: "utf8",
		input: "",
		timeout: 20000,
	});
	return {
		status: res.status,
		stdout: res.stdout || "",
		stderr: res.stderr || "",
		signal: res.signal,
		error: res.error,
	};
}

function expectStatus(label, res, want) {
	H.check(
		`${label} → 退出码 ${want}`,
		res.status === want,
		`实际=${res.status} signal=${res.signal} error=${res.error} stdout=${res.stdout.slice(0, 200)} stderr=${res.stderr.slice(0, 200)}`,
	);
}

function parseJSON(label, res) {
	try {
		return JSON.parse(res.stdout);
	} catch {
		H.bad(
			`${label} stdout 是合法 JSON`,
			`stdout=${res.stdout.slice(0, 200)} stderr=${res.stderr.slice(0, 200)}`,
		);
		return null;
	}
}

function runJSON(label, ctx, args, extraEnv = {}) {
	const res = runCLI(ctx, args, extraEnv);
	expectStatus(label, res, 0);
	const doc = parseJSON(label, res);
	return { res, doc };
}

function expectLocalPrincipalNoHints(label, res) {
	const combined = `${res.stdout}\n${res.stderr}`;
	H.check(
		`${label} 无登录/浏览器提示`,
		!/登录|login|浏览器|browser/i.test(combined),
		combined.slice(0, 240),
	);
	H.check(
		`${label} 不含 http(s) URL`,
		!/https?:\/\//i.test(combined),
		combined.slice(0, 240),
	);
}

function makeStaleSocket(socketPath) {
	mkdirSync(path.dirname(socketPath), { recursive: true });
	const script =
		"const net=require('node:net');" +
		"const s=net.createServer();" +
		"s.listen(process.argv[1],()=>process.kill(process.pid,'SIGKILL'));";
	const res = spawnSync(process.execPath, ["-e", script, socketPath], {
		encoding: "utf8",
		timeout: 10000,
	});
	if (existsSync(socketPath)) chmodSync(socketPath, 0o777);
	return res;
}

async function main() {
	H.startTimer();
	console.log("=== SUITE: local_socket_cli（本地 Unix socket + anotifyctl）===");
	const cli = buildCLI();
	const sockRoot = H.mkdtempTmp("anotify-local-socket-");
	const home = H.mkdtempTmp("anotify-local-home-");
	const socketPath = path.join(sockRoot, "run", "anotify.sock");
	const sockArg = `unix://${socketPath}`;
	const localUid = typeof process.getuid === "function" ? process.getuid() : 0;
	const localGid = typeof process.getgid === "function" ? process.getgid() : 0;
	const localActor = `local:${localUid}`;
	const browserMarker = path.join(home, "browser-launched");
	const browserStub = path.join(home, "browser-stub.sh");
	writeFileSync(
		browserStub,
		`#!/bin/sh\nprintf launched > '${browserMarker}'\nexit 1\n`,
		{ mode: 0o755 },
	);
	const cliEnv = {
		...process.env,
		HOME: home,
		XDG_CONFIG_HOME: path.join(home, ".config"),
		BROWSER: browserStub,
		DISPLAY: "",
		WAYLAND_DISPLAY: "",
	};
	for (const key of [
		"ANOTIFY_SERVER",
		"ANOTIFY_NAMESPACE",
		"ANOTIFY_CLI_URL",
		"ANOTIFY_CLI_CREDENTIAL_FILE",
		"ANOTIFY_LOCAL_SOCKET",
	]) {
		delete cliEnv[key];
	}
	const ctx = { bin: cli.bin, env: cliEnv };

	makeStaleSocket(socketPath);
	const staleReady = existsSync(socketPath) && statSync(socketPath).isSocket();
	const staleMode = staleReady ? (statSync(socketPath).mode & 0o777).toString(8) : "";
	H.check(
		"前置：陈旧 socket 文件已就位（777）",
		staleReady && staleMode === "777",
		`exists=${existsSync(socketPath)} mode=${staleMode}`,
	);

	let server = null;
	try {
		server = await H.startServer({
			port: PORT,
			suiteName: SUITE,
			rpId: "localhost",
			extraEnv: { ANOTIFY_LOCAL_SOCKET: socketPath },
		});

		const socketStat = statSync(socketPath);
		H.check("启动后 socket 路径是 Unix socket", socketStat.isSocket(), `mode=${socketStat.mode.toString(8)}`);
		H.eq("socket 权限为 0660", (socketStat.mode & 0o777).toString(8), "660");

		const seeded = H.seed(server.dbPath, "socket-local", { admin: true });

		console.log("-- 1. context / whoami（local principal、无须登录、无浏览器）--");
		{
			const { res, doc } = runJSON("context --server unix://", ctx, [
				"context",
				"--server",
				sockArg,
				"--json",
			]);
			expectLocalPrincipalNoHints("context --server unix://", res);
			H.eq("context.server 是 unix socket 地址", doc?.server, sockArg);
			H.eq("context.serverKind=unix", doc?.serverKind, "unix");
			H.eq("context.credentialSource=local_socket", doc?.credentialSource, "local_socket");
			H.eq("context.principalKind=local", doc?.principalKind, "local");
			H.check(
				"context 不含 credentialFile/node/account/namespace 字段",
				doc &&
					!("credentialFile" in doc) &&
					!("node" in doc) &&
					!("account" in doc) &&
					!("namespace" in doc),
				JSON.stringify(doc),
			);
		}
		{
			const { doc } = runJSON("context -n default", ctx, [
				"context",
				"--server",
				sockArg,
				"-n",
				NS,
				"--json",
			]);
			H.eq("context(-n) namespace=default", doc?.namespace, NS);
			H.eq("context(-n) namespaceSource=flag", doc?.namespaceSource, "flag");
		}
		{
			const { res, doc } = runJSON("context via ANOTIFY_LOCAL_SOCKET", ctx, ["context", "--json"], {
				ANOTIFY_LOCAL_SOCKET: socketPath,
			});
			expectLocalPrincipalNoHints("context via ANOTIFY_LOCAL_SOCKET", res);
			H.eq("环境变量裸路径归一为 unix:// 地址", doc?.server, sockArg);
			H.eq("环境变量 context.principalKind=local", doc?.principalKind, "local");
			H.eq("环境变量 context.credentialSource=local_socket", doc?.credentialSource, "local_socket");
		}
		{
			const { res, doc } = runJSON("whoami --server unix://", ctx, [
				"whoami",
				"--server",
				sockArg,
				"--json",
			]);
			expectLocalPrincipalNoHints("whoami --server unix://", res);
			H.eq("whoami.server 是 unix socket 地址", doc?.server, sockArg);
			H.eq("whoami.credentialSource=local_socket", doc?.credentialSource, "local_socket");
			H.eq("whoami.principalKind=local", doc?.principalKind, "local");
			H.eq("whoami.user=local:<uid>", doc?.user, localActor);
			H.eq(
				"whoami.scopes 含管理员三 scope",
				JSON.stringify(doc?.scopes),
				JSON.stringify(["console:read", "console:write", "admin"]),
			);
			H.eq(
				"whoami.availableScopes=本地三 scope",
				JSON.stringify(doc?.availableScopes),
				JSON.stringify(["console:read", "console:write", "admin"]),
			);
			H.check(
				"whoami.namespaces 含默认命名空间",
				Array.isArray(doc?.namespaces) && doc.namespaces.includes(NS),
				JSON.stringify(doc?.namespaces),
			);
			H.check(
				"whoami 不含 credentialFile/node/account",
				doc && !("credentialFile" in doc) && !("node" in doc) && !("account" in doc),
				JSON.stringify(doc),
			);
		}
		{
			const { doc } = runJSON("whoami via ANOTIFY_LOCAL_SOCKET", ctx, ["whoami", "--json"], {
				ANOTIFY_LOCAL_SOCKET: socketPath,
			});
			H.eq("环境变量 whoami.principalKind=local", doc?.principalKind, "local");
			H.eq("环境变量 whoami.user=local:<uid>", doc?.user, localActor);
		}
		H.check("本地 CLI 未启动浏览器", !existsSync(browserMarker), `marker=${browserMarker}`);
		H.check(
			"隔离 HOME 下未生成凭据文件",
			!existsSync(path.join(home, ".config/anotify/credentials.json")),
			"unexpected credentials.json",
		);

		console.log("-- 2. CLI 读写 + 管理员端点 + 审计 actor --");
		{
			const { doc } = runJSON("get namespace/default", ctx, [
				"get",
				"namespace/default",
				"--server",
				sockArg,
				"--json",
			]);
			H.eq("get namespace kind=Namespace", doc?.kind, "Namespace");
			H.eq("get namespace metadata.name=default", doc?.metadata?.name, NS);
		}
		{
			const { doc } = runJSON("status -n default", ctx, [
				"status",
				"--namespace",
				NS,
				"--server",
				sockArg,
				"--json",
			]);
			H.eq("status.namespace=default", doc?.namespace, NS);
			H.check(
				"status.counts 是对象且 attention 是数组",
				doc && typeof doc.counts === "object" && Array.isArray(doc.attention),
				JSON.stringify(doc).slice(0, 200),
			);
		}
		let createdSourceUid = "";
		{
			const sourceFile = path.join(home, "source.json");
			writeFileSync(
				sourceFile,
				JSON.stringify({
					apiVersion: "anotify/v1",
					kind: "Source",
					metadata: { name: "socket-src" },
					spec: { kind: "manual", config: {}, targets: [], enabled: true },
				}),
			);
			const { doc } = runJSON("apply source", ctx, [
				"apply",
				"--file",
				sourceFile,
				"--namespace",
				NS,
				"--server",
				sockArg,
				"--yes",
				"--json",
			]);
			createdSourceUid = doc?.metadata?.uid || "";
			H.eq("apply 返回 kind=Source", doc?.kind, "Source");
			H.eq("apply 返回 metadata.name=socket-src", doc?.metadata?.name, "socket-src");
			H.eq("apply 返回 metadata.namespace=default", doc?.metadata?.namespace, NS);
			H.check("apply 返回 uid", createdSourceUid.length > 0, createdSourceUid);
		}
		{
			const { doc } = runJSON("get source/socket-src", ctx, [
				"get",
				"source/socket-src",
				"-n",
				NS,
				"--server",
				sockArg,
				"--json",
			]);
			H.eq("读回 source 名称一致", doc?.metadata?.name, "socket-src");
			H.eq("读回 source uid 与写响应一致", doc?.metadata?.uid, createdSourceUid);
		}
		{
			const { doc } = runJSON("admin users via api call", ctx, [
				"api",
				"call",
				"--method",
				"GET",
				"--path",
				"/v1/admin/users",
				"--server",
				sockArg,
				"--json",
			]);
			const users = Array.isArray(doc?.users) ? doc.users : [];
			const found = users.find((u) => u.username === "socket-local");
			H.check(
				"管理员端点 /v1/admin/users 含播种用户且 role=admin",
				!!found && found.role === "admin",
				JSON.stringify(users).slice(0, 240),
			);
		}
		{
			const { doc } = runJSON("admin stats via api call", ctx, [
				"api",
				"call",
				"--method",
				"GET",
				"--path",
				"/v1/admin/stats",
				"--server",
				sockArg,
				"--json",
			]);
			H.check(
				"管理员端点 /v1/admin/stats 返回统计字段",
				doc && typeof doc.userCount === "number" && doc.userCount >= 1,
				JSON.stringify(doc).slice(0, 200),
			);
		}
		{
			const got = runJSON("admin GET system config", ctx, [
				"api",
				"call",
				"--method",
				"GET",
				"--path",
				"/v1/system/config",
				"--server",
				sockArg,
				"--json",
			]);
			const rv = got.doc?.metadata?.resourceVersion || "";
			H.check("system config 返回 resourceVersion", typeof rv === "string" && rv.length > 0, rv);
			const putBody = JSON.stringify({
				metadata: { resourceVersion: rv },
				retention: { eventTtlSec: 17, taskTtlSec: 29, resultTtlSec: 43 },
			});
			const put = runJSON("admin PUT system config", ctx, [
				"api",
				"call",
				"--method",
				"PUT",
				"--path",
				"/v1/system/config",
				"--input",
				putBody,
				"--server",
				sockArg,
				"--json",
			]);
			H.eq(
				"PUT system config 回显 retention",
				JSON.stringify(put.doc?.retention),
				JSON.stringify({ eventTtlSec: 17, taskTtlSec: 29, resultTtlSec: 43 }),
			);
			const reread = runJSON("admin reread system config", ctx, [
				"api",
				"call",
				"--method",
				"GET",
				"--path",
				"/v1/system/config",
				"--server",
				sockArg,
				"--json",
			]);
			H.eq(
				"再读 system config retention 已持久化",
				JSON.stringify(reread.doc?.retention),
				JSON.stringify({ eventTtlSec: 17, taskTtlSec: 29, resultTtlSec: 43 }),
			);
		}
		{
			const secretValue = "s3cr3t-local-socket";
			const put = runJSON("write namespace secret", ctx, [
				"api",
				"call",
				"--method",
				"PUT",
				"--path",
				"/v1/namespaces/default/secrets/socket-secret",
				"--input",
				JSON.stringify({ value: secretValue }),
				"--server",
				sockArg,
				"--json",
			]);
			H.eq("secret PUT 返回 name=socket-secret", put.doc?.name, "socket-secret");
			H.check("secret PUT 响应不回显明文值", !put.res.stdout.includes(secretValue), put.res.stdout.slice(0, 200));
			const audit = runJSON("read secret audit", ctx, [
				"api",
				"call",
				"--method",
				"GET",
				"--path",
				"/v1/namespaces/default/secrets/socket-secret/audit",
				"--server",
				sockArg,
				"--json",
			]);
			const items = Array.isArray(audit.doc?.items) ? audit.doc.items : [];
			H.check(
				"secret 审计条目存在且 action=created",
				items.some((it) => it.action === "created"),
				JSON.stringify(items).slice(0, 240),
			);
			H.check(
				"secret 审计 actor 全为 local:<uid>",
				items.length > 0 && items.every((it) => it.actor === localActor),
				JSON.stringify(items).slice(0, 240),
			);
		}
		{
			const created = await H.req(server.base, "/v1/nodes", {
				session: seeded.session,
				body: {
					apiVersion: "anotify/v1",
					kind: "Node",
					metadata: { name: "local-socket-node" },
					spec: { namespaces: [NS] },
				},
			});
			H.eq("准备节点 POST /v1/nodes → 201", created.status, 201);
			const { doc } = runJSON("nodes drain via CLI", ctx, [
				"nodes",
				"drain",
				"--node",
				"local-socket-node",
				"--yes",
				"--server",
				sockArg,
				"--json",
			]);
			H.eq("nodes drain 返回 kind=Node", doc?.kind, "Node");
			H.eq("nodes drain 返回节点名", doc?.metadata?.name, "local-socket-node");
			H.eq("nodes drain 后 status.draining=true", doc?.status?.draining, true);
		}

		console.log("-- 3. 公开 TCP 无凭证 401（且无副作用）--");
		{
			const tcpCases = [
				["GET /v1/auth/me", "GET", "/v1/auth/me"],
				["GET /v1/namespaces", "GET", "/v1/namespaces"],
				["GET /v1/admin/users", "GET", "/v1/admin/users"],
				["GET /v1/system/config", "GET", "/v1/system/config"],
				[
					"PUT secret",
					"PUT",
					"/v1/namespaces/default/secrets/tcp-secret",
					{ value: "tcp-denied" },
				],
				[
					"POST source",
					"POST",
					"/v1/namespaces/default/sources",
					{
						apiVersion: "anotify/v1",
						kind: "Source",
						metadata: { name: "tcp-src" },
						spec: { kind: "manual", config: {}, targets: [], enabled: true },
					},
				],
			];
			for (const [label, method, p, body] of tcpCases) {
				const r = await H.req(server.base, p, {
					method,
					...(body === undefined ? {} : { body }),
				});
				H.eq(`公开 TCP 无凭证 ${label} → 401`, r.status, 401);
			}
			const control = await H.req(server.base, "/v1/auth/me", { session: seeded.session });
			H.eq("公开 TCP 携带有效会话 GET /v1/auth/me → 200", control.status, 200);
			const tcpSecret = runCLI(ctx, [
				"api",
				"call",
				"--method",
				"GET",
				"--path",
				"/v1/namespaces/default/secrets/tcp-secret",
				"--server",
				sockArg,
				"--json",
			]);
			expectStatus("TCP 匿名写 secret 未产生实体（404 → 退出码 3）", tcpSecret, 3);
			const tcpSecretDoc = parseJSON("TCP 匿名写 secret 后本地读回响应", tcpSecret);
			H.eq(
				"TCP 匿名写 secret 后实体仍不存在（reason=secret_not_found）",
				tcpSecretDoc?.reason,
				"secret_not_found",
			);
			const tcpSource = runCLI(ctx, [
				"get",
				"source/tcp-src",
				"-n",
				NS,
				"--server",
				sockArg,
				"--json",
			]);
			expectStatus("TCP 匿名建 source 未产生实体（404 → 退出码 3）", tcpSource, 3);
			H.check(
				"TCP 匿名建 source 后本地读回 NotFound",
				/NotFound/.test(tcpSource.stdout),
				tcpSource.stdout.slice(0, 200),
			);
		}

		console.log("-- 4. 日志 actor 带 local:<uid> --");
		{
			const log = server.log();
			H.check(
				"访问日志记录 local_uid/local_gid",
				log.includes(`"local_uid":${localUid}`) && log.includes(`"local_gid":${localGid}`),
				"日志缺少 local_uid/local_gid",
			);
			H.check(
				"节点动作日志的 actor 是 local:<uid>",
				log.includes('"event":"api.nodes.drain"') && log.includes(`"actor":"${localActor}"`),
				"日志缺少 actor local:<uid>",
			);
			H.check("日志记录匿名 TCP 401", /"status":401/.test(log), "日志缺少 status 401");
		}

		server.stop();
		server = null;

		console.log("-- 5. 退出清理 --");
		H.check(
			"停机后 socket 文件已删除",
			!existsSync(socketPath),
			`socket still exists: ${socketPath}`,
		);
		H.check(
			"停机只删 socket，父目录仍在",
			existsSync(path.dirname(socketPath)),
			"parent dir unexpectedly removed",
		);
		const afterStop = runCLI(ctx, ["whoami", "--server", sockArg, "--json"]);
		expectStatus("停机后 CLI 连接 socket → 退出码 4", afterStop, 4);
		H.check(
			"停机后 CLI 报 server_unreachable",
			/server_unreachable/.test(afterStop.stdout + afterStop.stderr),
			`stdout=${afterStop.stdout.slice(0, 200)} stderr=${afterStop.stderr.slice(0, 200)}`,
		);
		H.check("全程未启动浏览器", !existsSync(browserMarker), `marker=${browserMarker}`);
	} finally {
		if (server) server.stop();
		H.removeTmpDir(sockRoot);
		H.removeTmpDir(home);
		H.removeTmpDir(cli.dir);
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
