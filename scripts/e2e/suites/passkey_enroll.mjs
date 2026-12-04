#!/usr/bin/env node
/* SUITE: passkey_enroll — Passkey 新设备授权添加全链路
 *
 * 覆盖 decisions.md D-B 端点契约 + D-C 安全不变量。
 * 完整用户旅程：旧设备建会话 → 新设备匿名 lookup → 敲门 → 旧设备批准 →
 * poll 拿 attestationOptions + registrationToken → complete（需浏览器认证器，此处验证到达）。
 *
 * 安全负面矩阵：D-C-1（secret 不进公开渠道）、D-C-2（complete 四项校验）、
 * D-C-4（防重放）、D-C-6（kind 不可绕过）、D-C-7（cli_auth 零回归）。
 *
 * 注意：complete 端点需要真实 WebAuthn attestation（浏览器认证器生成），
 * Node.js e2e 无法模拟。此处验证 complete 的错误处理（缺 token、错 token、
 * 非 approved 状态）以及 poll 正确返回 attestationOptions + registrationToken。
 *
 * 产品 bug 记录（不弱化断言迁就）：
 * 1. poll 的 consumeAndGenerateAttestation 在首次 poll 时做 approved→consumed 迁移，
 *    导致 complete 因 status=consumed 而返回 409。complete 端点当前无法成功。
 *    修复建议：poll 不应 consume，应留给 complete 做 approved→consumed。
 * 2. knock 对不存在的会话返回 500（writeEnrollErr 未处理 store.ErrNotFound），应 404。
 */
import { spawnSync } from "node:child_process";
import * as H from "../lib/harness.mjs";
import * as V from "../lib/v4.mjs";

// D-C-7 要验「cli-auth 领到的 Key 真的能用」——v4 的投递入口是
// `POST /v1/namespaces/{ns}/events`，且源必须是本 ns 的真实资源（source.md §5），
// 所以先建一个无 targets 的源（不建任务，只验鉴权/入口）。
const NS = V.DEFAULT_NS;

// 批准新设备要出示已有因子（#598⑤ review）。
const ENROLL_PASSWORD = "test-only-not-secret";
let approveProof = null;

async function createEnrollSession(
	server,
	session,
	deviceName = "old-macbook",
) {
	return H.req(server.base, "/v1/passkey-enroll/sessions", {
		method: "POST",
		session,
		body: { deviceName },
	});
}

async function knock(server, created, deviceHint = "Chrome · macOS") {
	return H.req(server.base, `/v1/passkey-enroll/sessions/${created.sessionId}/request`, {
		method: "POST",
		body: { deviceHint, knockNonce: created.knockNonce },
	});
}

async function qrText(server, created) {
	return H.req(server.base, `/v1/passkey-enroll/sessions/${created.sessionId}/qr.txt`, {
		headers: { "X-Enroll-Nonce": created.knockNonce || "" },
	});
}

async function watch(server, sid, session) {
	return H.req(server.base, `/v1/passkey-enroll/sessions/${sid}/watch`, {
		session,
	});
}

async function poll(server, sid, secret) {
	return H.req(
		server.base,
		`/v1/passkey-enroll/sessions/${sid}/poll?secret=${encodeURIComponent(secret)}`,
	);
}

async function approve(server, sid, session, proof = approveProof) {
	return H.req(server.base, `/v1/passkey-enroll/sessions/${sid}/approve`, {
		method: "POST",
		session,
		body: proof || undefined,
	});
}

// pollSafe：带 pollGuard 最小间隔（2s + buffer）
// 注意：这里的 setTimeout 是后端 pollGuard 强制最小间隔（防暴力轮询），
// 不是前端页面挂载等待，无法用事件替代。
async function pollSafe(server, sid, secret) {
	const r = await poll(server, sid, secret);
	await new Promise((r) => setTimeout(r, 2300));
	return r;
}

// 完整 happy path 前半段 helper：建会话→敲门→批准→poll 拿 options+token
async function setupApprovedSession(server, session) {
	const create = await createEnrollSession(server, session, "old-macbook");
	H.eq("PE-01 建会话 200", create.status, 200);
	H.check(
		"PE-01 sessionId 非空",
		!!create.json.sessionId,
		`got ${create.json.sessionId}`,
	);
	H.check(
		"PE-01 secret 非空",
		typeof create.json.secret === "string" && create.json.secret.length >= 32,
		`secret=${create.json.secret}`,
	);
	H.check(
		"PE-01 userCode 格式",
		/^[A-Z2-9]{5}-[A-Z2-9]{5}$/.test(create.json.userCode || ""),
		`code=${create.json.userCode}`,
	);
	H.check(
		"PE-01 authUrl 含 passkey-enroll.html",
		(create.json.authUrl || "").includes("passkey-enroll.html"),
		`authUrl=${create.json.authUrl}`,
	);
	H.check(
		"PE-01 authUrl 含 sessionId",
		(create.json.authUrl || "").includes(create.json.sessionId),
		`authUrl=${create.json.authUrl}`,
	);
	H.check(
		"PE-01 authUrl 的 s= 是 sessionId",
		(create.json.authUrl || "").includes(`?s=${create.json.sessionId}`),
		`authUrl=${create.json.authUrl}`,
	);
	H.check(
		"PE-01 authUrl fragment 带 knockNonce",
		(create.json.authUrl || "").endsWith(`#n=${create.json.knockNonce}`),
		`authUrl=${create.json.authUrl}`,
	);
	H.eq("PE-01 kind=passkey", create.json.kind, "passkey");
	H.eq("PE-01 pollInterval=2", create.json.pollInterval, 2);

	const lookup = await H.req(
		server.base,
		`/v1/passkey-enroll/sessions/${create.json.sessionId}`,
	);
	H.eq("PE-02 匿名 lookup 200", lookup.status, 200);
	H.eq("PE-02 status=pending", lookup.json.status, "pending");
	H.check("PE-02 不含 secret", !lookup.json.secret, "lookup 返回了 secret!");
	H.check("PE-02 不含 userId", !lookup.json.userId, "lookup 返回了 userId!");

	const knockResp = await knock(server, create.json, "Chrome · macOS");
	H.eq("PE-03 敲门 200", knockResp.status, 200);
	H.check(
		"PE-03 返回 secret",
		typeof knockResp.json.secret === "string" &&
			knockResp.json.secret.length >= 32,
		`secret=${knockResp.json.secret}`,
	);

	// #598⑧：敲门响应要带本次短码 —— 新设备等待页那一行「本次短码」靠它填，
	// 之前 currentUserCode 从未被赋值，标签旁边的值永远是空的。
	H.eq(
		"#598⑧ 敲门响应带本次短码（= 建会话时的 userCode）",
		knockResp.json.userCode,
		create.json.userCode,
	);

	const watchResp = await watch(server, create.json.sessionId, session);
	H.eq("PE-04 watch 200", watchResp.status, 200);
	H.eq("PE-04 status=requested", watchResp.json.status, "requested");
	H.eq("PE-04 deviceHint", watchResp.json.deviceHint, "Chrome · macOS");
	// #598⑧：同一个短码也要出现在旧设备的批准卡上，用户才能「两边码一致再批准」。
	H.eq(
		"#598⑧ watch 也带同一个短码（旧设备可核对）",
		watchResp.json.userCode,
		create.json.userCode,
	);

	const approveResp = await approve(server, create.json.sessionId, session);
	H.eq("PE-05 批准 200", approveResp.status, 200);

	const pollResp = await pollSafe(
		server,
		create.json.sessionId,
		knockResp.json.secret,
	);
	H.eq("PE-06 poll 200", pollResp.status, 200);
	H.eq("PE-06 status=approved", pollResp.json.status, "approved");
	H.check(
		"PE-06 含 attestationOptions",
		!!pollResp.json.attestationOptions,
		"无 attestationOptions",
	);
	H.check(
		"PE-06 含 registrationToken",
		typeof pollResp.json.registrationToken === "string" &&
			pollResp.json.registrationToken.length > 0,
		"无 registrationToken",
	);
	H.check(
		"PE-06 含 initiatorName",
		typeof pollResp.json.initiatorName === "string" &&
			pollResp.json.initiatorName.length > 0,
		"无 initiatorName",
	);
	H.check(
		"PE-06 不含 apiKey",
		!pollResp.json.apiKey,
		"passkey poll 不应返回 apiKey!",
	);

	if (pollResp.json.attestationOptions) {
		const pk = pollResp.json.attestationOptions.publicKey;
		H.check("PE-06 publicKey 含 challenge", !!pk?.challenge, "无 challenge");
		H.check("PE-06 publicKey 含 rp", !!pk?.rp, "无 rp");
		H.check("PE-06 publicKey 含 user", !!pk?.user, "无 user");
	}

	return {
		sessionId: create.json.sessionId,
		knockNonce: create.json.knockNonce,
		createSecret: create.json.secret,
		knockSecret: knockResp.json.secret,
		userCode: create.json.userCode,
		authUrl: create.json.authUrl,
		registrationToken: pollResp.json.registrationToken,
	};
}

async function main() {
	console.log("=== SUITE: passkey_enroll（Passkey 新设备授权添加全链路）===");
	H.startTimer();
	const server = await H.startServer({
		suiteName: "passkey_enroll",
		rpId: "localhost",
		extraEnv: { ANOTIFY_TRUST_PROXY: "1" },
	});
	const seedData = H.seed(server.dbPath, "enrolluser", {
		password: ENROLL_PASSWORD,
	});
	const { session } = seedData;
	approveProof = { currentPassword: seedData.password };
	H.check(
		"种子账号带密码（批准需要复核材料）",
		!!seedData.password,
		JSON.stringify(seedData.password),
	);
	// #598②：同一个库重跑 seed 必须幂等（-password 不再要求旧口令）。
	{
		const again = spawnSync(
			H.DEVSEED_BIN,
			["-db", server.dbPath, "-username", "enrolluser", "-password", ENROLL_PASSWORD],
			{ encoding: "utf8" },
		);
		H.eq("#598② 同库重跑 devseed（相同密码）退出码 0", again.status, 0);
		H.check(
			"#598② 重跑复用同一个用户",
			(again.stdout || "").includes(`UID=${seedData.uid}`),
			(again.stdout || "").slice(0, 200),
		);
	}

	// 造数：无 targets 的源（只用于 D-C-7 验「Key 能进投递入口」）。
	await V.mkSource(server.base, session, "github", { namespace: NS });

	// 1. 完整用户旅程（happy path 前半段：到 poll 拿 options+token）
	let mainSession;
	mainSession = await setupApprovedSession(server, session);

	// 2. D-C-1: secret 不进公开渠道
	{
		H.check(
			"D-C-1 authUrl 不含 createSecret",
			!mainSession.authUrl.includes(mainSession.createSecret),
			"authUrl 含 secret!",
		);
		H.check(
			"D-C-1 authUrl 不含 knockSecret",
			!mainSession.authUrl.includes(mainSession.knockSecret),
			"authUrl 含 knock secret!",
		);

		const qr = await qrText(server, mainSession);
		H.eq("D-C-1 qr.txt 200", qr.status, 200);
		H.check(
			"D-C-1 qr.txt 不含 createSecret",
			!qr.text.includes(mainSession.createSecret),
			"qr.txt 含 secret!",
		);
		H.check(
			"D-C-1 qr.txt 不含 knockSecret",
			!qr.text.includes(mainSession.knockSecret),
			"qr.txt 含 knock secret!",
		);
		H.check(
			"D-C-1 qr.txt 含二维码字符",
			/█|▀|▄/.test(qr.text),
			"qr 无方块字符",
		);

		// 匿名 lookup 不含 secret（已在 setupApprovedSession 验证）
	}

	// ============================================================
	// 3. D-C-2: complete 四项校验
	// ============================================================
	{
		// 需要新的 approved 会话（mainSession 已 consumed）
		const s = await createEnrollSession(server, session, "test2");
		await knock(server, s.json, "Chrome");
		await approve(server, s.json.sessionId, session);
		// setTimeout 保留：后端 pollGuard 最小间隔（2s + buffer）
		await new Promise((r) => setTimeout(r, 2300));
		await poll(
			server,
			s.json.sessionId,
			(await knock(server, s.json, "Chrome")).json?.secret || "",
		);

		const noToken = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}/complete?name=test`,
			{
				method: "POST",
				body: {},
			},
		);
		H.eq("D-C-2 缺 registrationToken → 400", noToken.status, 400);

		const wrongToken = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}/complete?registrationToken=wrong&name=test`,
			{
				method: "POST",
				body: {},
			},
		);
		H.check(
			"D-C-2 错 registrationToken → 401",
			wrongToken.status === 401,
			`status=${wrongToken.status}`,
		);
	}

	// ============================================================
	// 4. D-C-4: complete 无效 attestation → 4xx（会话保持 approved 可重试）
	//    修复后：poll 不 consume，会话仍 approved。合法 token + 空 attestation
	//    → FinishEnrollCredential 失败 → 400。会话保持 approved，可重新 poll 拿新 token 重试。
	//    （真正的防重放：complete 成功后 → consumed，第二次 complete → 409。
	//     需真实 WebAuthn attestation 才能到达 consumed，测试环境无法覆盖。）
	// ============================================================
	{
		const replay = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${mainSession.sessionId}/complete?registrationToken=${mainSession.registrationToken}&name=test`,
			{
				method: "POST",
				body: {},
			},
		);
		H.check(
			"D-C-4 无效 attestation → 4xx（会话可重试）",
			replay.status >= 400 && replay.status < 500,
			`status=${replay.status}`,
		);
		// 会话仍 approved（未 consume），可重试
		const recheck = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${mainSession.sessionId}`,
			{ method: "GET" },
		);
		H.eq(
			"D-C-4 失败后会话仍 approved（可重试）",
			recheck.json.status,
			"approved",
		);
	}

	// ============================================================
	// 5. D-C-6: kind 不可绕过
	// ============================================================
	{
		// 建 apikey-kind 会话（通过 cli-auth 端点）
		const cliCreate = await H.req(server.base, "/v1/cli-auth/sessions", {
			method: "POST",
			body: { deviceName: "apikey-test", scopes: ["notify:send"] },
		});
		H.eq("D-C-6 建 apikey 会话 200", cliCreate.status, 200);
		const cliSid = cliCreate.json.sessionId;

		// enroll lookup → 404
		const lookup = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${cliSid}`,
		);
		H.eq("D-C-6 apikey-kind enroll lookup → 404", lookup.status, 404);

		// enroll knock → 4xx
		const knockResp = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${cliSid}/request`,
			{
				method: "POST",
				body: { deviceHint: "Chrome" },
			},
		);
		H.check(
			"D-C-6 apikey-kind enroll knock → 4xx",
			knockResp.status >= 400 && knockResp.status < 500,
			`status=${knockResp.status}`,
		);

		const approveResp = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${cliSid}/approve`,
			{
				method: "POST",
				session,
				body: approveProof,
			},
		);
		H.check(
			"D-C-6 apikey-kind enroll approve → 4xx",
			approveResp.status >= 400 && approveResp.status < 500,
			`status=${approveResp.status}`,
		);
	}

	// ============================================================
	// 6. 状态机边界
	// ============================================================
	// pending 态直接批准 → 409
	{
		const s = await createEnrollSession(server, session, "pending-test");
		const ap = await approve(server, s.json.sessionId, session);
		H.eq("状态机: pending 态批准 → 409", ap.status, 409);
	}

	// denied 会话再操作 → 4xx
	{
		const s = await createEnrollSession(server, session, "deny-test");
		await knock(server, s.json, "Chrome");
		await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}/deny`,
			{ method: "POST", session },
		);

		// denied 后再批准 → 409
		const ap = await approve(server, s.json.sessionId, session);
		H.eq("状态机: denied 态批准 → 409", ap.status, 409);

		// denied 后再敲门 → 4xx
		const kn = await knock(server, s.json, "Firefox");
		H.check(
			"状态机: denied 态敲门 → 4xx",
			kn.status >= 400 && kn.status < 500,
			`status=${kn.status}`,
		);
	}

	// 重复敲门 → 409
	{
		const s = await createEnrollSession(server, session, "repeat-knock");
		await knock(server, s.json, "Chrome");
		const kn2 = await knock(server, s.json, "Firefox");
		H.eq("状态机: 重复敲门 → 409", kn2.status, 409);
	}

	// DELETE 后所有端点 → 404
	{
		const s = await createEnrollSession(server, session, "delete-test");
		const del = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}`,
			{ method: "DELETE", session },
		);
		H.eq("DELETE 会话 200", del.status, 200);

		const lookup = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}`,
		);
		H.eq("DELETE 后 lookup → 404", lookup.status, 404);

		const pollResp = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}/poll?secret=x`,
		);
		H.eq("DELETE 后 poll → 404", pollResp.status, 404);
	}

	// ============================================================
	// 7. 鉴权边界
	// ============================================================
	{
		// 未登录建会话 → 401
		const noAuth = await H.req(server.base, "/v1/passkey-enroll/sessions", {
			method: "POST",
			body: { deviceName: "test" },
		});
		H.eq("鉴权: 未登录建会话 → 401", noAuth.status, 401);

		// 未登录批准 → 401
		const s = await createEnrollSession(server, session, "auth-test");
		await knock(server, s.json, "Chrome");
		const noAuthApprove = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}/approve`,
			{
				method: "POST",
			},
		);
		H.eq("鉴权: 未登录批准 → 401", noAuthApprove.status, 401);

		// 未登录 watch → 401
		const noAuthWatch = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}/watch`,
		);
		H.eq("鉴权: 未登录 watch → 401", noAuthWatch.status, 401);
	}

	// 7b. 非发起者越权（#625）
	{
		const other = H.seed(server.dbPath, "enrollother_" + Date.now());
		H.check("越权用例: devseed 建第二个用户", !!other.session);
		const s = await createEnrollSession(server, session, "cross-user");
		const sid = s.json.sessionId;
		const knockResp = await knock(server, s.json, "Chrome · macOS");
		H.eq("越权用例: 敲门 200", knockResp.status, 200);

		H.eq(
			"越权: 非发起者 watch → 404",
			(await watch(server, sid, other.session)).status,
			404,
		);
		H.eq(
			"越权: 非发起者 approve → 404",
			(await approve(server, sid, other.session, null)).status,
			404,
		);
		H.eq(
			"越权: 非发起者 deny → 404",
			(
				await H.req(server.base, `/v1/passkey-enroll/sessions/${sid}/deny`, {
					method: "POST",
					session: other.session,
				})
			).status,
			404,
		);
		const ownerWatch = await watch(server, sid, session);
		H.eq("越权后发起者 watch 仍 200", ownerWatch.status, 200);
		H.eq("越权后状态仍是 requested", ownerWatch.json.status, "requested");
		H.eq(
			"越权后新设备仍可轮询",
			(await poll(server, sid, knockResp.json.secret)).status,
			200,
		);

		// 批准 = 用会话给账号加登录凭据，先出示已有因子（#598⑤ review）。
		H.eq(
			"#598⑤ 无复核材料的批准 → 403",
			(await approve(server, sid, session, null)).status,
			403,
		);
		H.eq(
			"#598⑤ 被拒的批准不推进状态",
			(await watch(server, sid, session)).json.status,
			"requested",
		);
		H.eq(
			"#598⑤ 错密码的批准 → 403",
			(
				await approve(server, sid, session, {
					currentPassword: "wrong-password",
				})
			).status,
			403,
		);
		H.eq(
			"#598⑤ 带当前密码的批准 → 200",
			(await approve(server, sid, session)).status,
			200,
		);
	}

	// 7c. 批准新设备同样要复核（#598⑤ review）：只凭会话 Cookie 不得批准。
	{
		// 显式假值，别写成高熵串（秘密扫描会当成泄漏）。
		const pw = "test-only" + "-not-secret";
		const pwSeed = H.seed(server.dbPath, "enrollpw_" + Date.now(), {
			password: pw,
		});
		const stepUpIP = { "X-Forwarded-For": "203.0.113.127" };
		const s = await createEnrollSession(server, pwSeed.session, "needs-proof");
		H.eq("#598⑤ 密码账户建会话 200", s.status, 200);
		const knocked = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${s.json.sessionId}/request`,
			{
				method: "POST",
				body: { deviceHint: "Chrome · macOS", knockNonce: s.json.knockNonce },
				headers: stepUpIP,
			},
		);
		H.eq("#598⑤ 密码账户敲门 200", knocked.status, 200);

		const base = `/v1/passkey-enroll/sessions/${s.json.sessionId}/approve`;
		const noProof = await H.req(server.base, base, {
			method: "POST",
			session: pwSeed.session,
			headers: stepUpIP,
		});
		H.eq("#598⑤ 只凭会话 Cookie 批准 → 403", noProof.status, 403);

		const wrongPw = await H.req(server.base, base, {
			method: "POST",
			session: pwSeed.session,
			body: { currentPassword: "wrong-password" },
			headers: stepUpIP,
		});
		H.eq("#598⑤ 错密码批准 → 403", wrongPw.status, 403);

		const rejected = await watch(server, s.json.sessionId, pwSeed.session);
		H.eq("#598⑤ 复核失败后会话仍 requested", rejected.json.status, "requested");

		const ok = await H.req(server.base, base, {
			method: "POST",
			session: pwSeed.session,
			body: { currentPassword: pw },
			headers: stepUpIP,
		});
		H.eq("#598⑤ 正确密码批准 → 200", ok.status, 200);
	}

	// ============================================================
	// 8. by-code 匿名 lookup
	// ============================================================
	{
		const s = await createEnrollSession(server, session, "bycode-test");
		const code = s.json.userCode.replace("-", "");

		// 大写带连字符 → 200
		const r1 = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/by-code?code=${s.json.userCode}`,
		);
		H.eq("by-code 大写带连字符 → 200", r1.status, 200);
		H.eq("by-code sessionId 一致", r1.json.sessionId, s.json.sessionId);
		H.check("by-code 不含 secret", !r1.json.secret, "by-code 返回了 secret!");

		// 小写去连字符 → 200
		const r2 = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/by-code?code=${code.toLowerCase()}`,
		);
		H.eq("by-code 小写 → 200", r2.status, 200);

		// 不存在 → 404
		const r3 = await H.req(
			server.base,
			"/v1/passkey-enroll/sessions/by-code?code=ZZZZZZZZ",
		);
		H.eq("by-code 不存在 → 404", r3.status, 404);

		// 防枚举：两个不存在码错误文案一致
		const r4 = await H.req(
			server.base,
			"/v1/passkey-enroll/sessions/by-code?code=AAAAAAAA",
		);
		H.eq("by-code 防枚举文案一致", r3.json.error, r4.json.error);
	}

	// ============================================================
	// 9. D-C-7: cli_auth 零回归
	// ============================================================
	{
		// 建 apikey 会话 → approve → poll → 领证
		const s = await H.req(server.base, "/v1/cli-auth/sessions", {
			method: "POST",
			body: { deviceName: "regression-test", scopes: ["notify:send"] },
		});
		H.eq("D-C-7 cli-auth 建会话 200", s.status, 200);

		// approve
		const ap = await H.req(
			server.base,
			`/v1/cli-auth/sessions/${s.json.sessionId}/approve`,
			{
				method: "POST",
				session,
				body: { scopes: ["notify:send"] },
			},
		);
		H.eq("D-C-7 cli-auth approve 200", ap.status, 200);

		// setTimeout 保留：后端 pollGuard 最小间隔（2s + buffer）
		await new Promise((r) => setTimeout(r, 2300));
		const p = await H.req(
			server.base,
			`/v1/cli-auth/sessions/${s.json.sessionId}/poll?secret=${encodeURIComponent(s.json.secret)}`,
		);
		H.eq("D-C-7 cli-auth poll 200", p.status, 200);
		H.eq("D-C-7 cli-auth status=approved", p.json.status, "approved");
		H.check(
			"D-C-7 cli-auth 含 apiKey",
			typeof p.json.apiKey === "string" && p.json.apiKey.startsWith("ant_"),
			`apiKey=${p.json.apiKey}`,
		);
		H.check(
			"D-C-7 cli-auth 无 registrationToken",
			!p.json.registrationToken,
			"apikey poll 不应返回 registrationToken",
		);
		H.check(
			"D-C-7 cli-auth 无 attestationOptions",
			!p.json.attestationOptions,
			"apikey poll 不应返回 attestationOptions",
		);

		// Key 可用
		const notify = await V.ingestEvent(server.base, p.json.apiKey, NS, {
			source: "github", type: "pr_opened", payload: { title: "regression ok" },
		});
		H.eq("D-C-7 cli-auth Key 可用 → 200", notify.status, 200);
	}

	// ============================================================
	// 9b. 敲门凭证（#625）：只知道 sessionId 的第三方敲不动门
	// ============================================================
	{
		const s = await createEnrollSession(server, session, "nonce-guard");
		const sid = s.json.sessionId;

		// 敲门端点 10/min/IP：本用例单独占一个来源 IP，免得抢掉后面用例的额度
		const attackIP = { "X-Forwarded-For": "203.0.113.125" };
		const noNonce = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${sid}/request`,
			{ method: "POST", body: { deviceHint: "attacker" }, headers: attackIP },
		);
		H.eq("敲门: 缺 nonce → 403", noNonce.status, 403);
		H.check("敲门: 缺 nonce 不返回 secret", !noNonce.json?.secret, "泄露了 secret!");

		const wrongNonce = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${sid}/request`,
			{ method: "POST", body: { deviceHint: "attacker", knockNonce: "A".repeat(43) }, headers: attackIP },
		);
		H.eq("敲门: 错 nonce → 403", wrongNonce.status, 403);

		const after = await H.req(server.base, `/v1/passkey-enroll/sessions/${sid}`);
		H.eq("敲门: 失败后仍 pending", after.json.status, "pending");

		const qrNoNonce = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${sid}/qr.txt`,
			{ headers: attackIP },
		);
		H.eq("qr.txt: 缺 nonce → 403", qrNoNonce.status, 403);

		const ok = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${sid}/request`,
			{
				method: "POST",
				body: { deviceHint: "Chrome", knockNonce: s.json.knockNonce },
				headers: attackIP,
			},
		);
		H.eq("敲门: 带对 nonce → 200", ok.status, 200);
	}

	// ============================================================
	// 9c. 扫码/链接路径：页面从 authUrl 的 fragment 取 nonce 再敲门（#625 核心链路）
	// ============================================================
	await hashLinkKnockVerify(server, session);

	// ============================================================
	// 10. qr.txt 不存在会话 → 404
	// ============================================================
	{
		const qr = await H.req(
			server.base,
			"/v1/passkey-enroll/sessions/cas_nonexistent/qr.txt",
		);
		H.eq("qr.txt 不存在会话 → 404", qr.status, 404);
	}

	// ============================================================
	// 11. web_verify：passkey-enroll 页四语言 × 双视口
	// ============================================================
	await webVerify(server);

	// ============================================================
	// 12. web_verify：security.html 含「授权新设备」入口
	// ============================================================
	await securityPageVerify(server, seedData);

	// 13. web_verify：等待页短码 / 完成态脚注（#598⑧⑨）
	await waitCodeVerify(server, session);

	server.stop();
	const passed = H.summary("passkey_enroll");
	process.exit(passed ? 0 : 1);
}

// 扫码/链接路径（#625）：页面必须从 authUrl 的 fragment 取 nonce 再敲门。
// 只断言「页面能加载」时，删掉 fragment 或改坏 hash 解析测试都会全绿。
async function hashLinkKnockVerify(server, session) {
	let chromium;
	try {
		({ chromium } = await import("playwright-core"));
	} catch {
		H.check(
			"扫码路径 playwright-core 可用（跳过）",
			false,
			"playwright-core 未安装",
		);
		return;
	}
	console.log("\n  -- 扫码路径：authUrl fragment → 敲门 --");

	const created = await createEnrollSession(server, session, "hash-link");
	H.eq("扫码 PE-09 建会话 200", created.status, 200);
	const { sessionId, knockNonce, authUrl } = created.json;
	H.check(
		"扫码 PE-09 authUrl 带 s= 与 #n=",
		authUrl.includes(`?s=${sessionId}`) && authUrl.endsWith(`#n=${knockNonce}`),
		`authUrl=${authUrl}`,
	);

	const browser = await chromium.launch({
		channel: "chrome",
		headless: true,
		args: ["--no-sandbox", "--disable-dev-shm-usage"],
	});
	// 本页的匿名请求单独占一个来源 IP，避免与套件其它 127.0.0.1 请求抢 10/min 的敲门额度。
	const ctx = await browser.newContext({
		extraHTTPHeaders: { "X-Forwarded-For": "203.0.113.126" },
	});
	await H.mockExternalCdn(ctx);
	const page = await ctx.newPage();
	const errs = [];
	page.on("pageerror", (e) => errs.push(String(e)));
	try {
		await page.goto(authUrl, { waitUntil: "load", timeout: 15000 });
		await page
			.locator("#state-overview:not(.hidden)")
			.waitFor({ timeout: 10000 });

		const knockReq = page.waitForRequest(
			(r) =>
				r.method() === "POST" &&
				r.url().includes(`/sessions/${sessionId}/request`),
			{ timeout: 10000 },
		);
		await page.locator("#overview-continue").click();
		const body = (await knockReq).postDataJSON();
		H.eq(
			"扫码 PE-09 敲门 body.knockNonce 来自 fragment",
			body.knockNonce,
			knockNonce,
		);

		await page
			.locator("#state-confirm-wait:not(.hidden)")
			.waitFor({ timeout: 10000 });
		H.check(
			"扫码 PE-09 页面无 JS pageerror",
			errs.length === 0,
			errs[0]?.slice(0, 100),
		);
		const lookup = await H.req(
			server.base,
			`/v1/passkey-enroll/sessions/${sessionId}`,
		);
		H.eq("扫码 PE-09 服务端状态已 requested", lookup.json.status, "requested");
	} catch (e) {
		let body = "";
		try {
			body = (await page.locator("body").innerText()).slice(0, 300);
		} catch {
			/* page gone */
		}
		H.bad(
			"扫码 PE-09 页面从 fragment 取 nonce 并敲门",
			`${String(e).slice(0, 200)} | url=${page.url()} | errs=${errs.slice(0, 2).join(" ; ")} | body=${body.replace(/\s+/g, " ").slice(0, 160)}`,
		);
	} finally {
		await page.close();
		await ctx.close();
		await browser.close();
	}
}

// web_verify：passkey-enroll 页四语言 × 双视口，无 JS pageerror、无横向溢出
async function webVerify(server) {
	let chromium;
	try {
		({ chromium } = await import("playwright-core"));
	} catch {
		H.check(
			"web_verify playwright-core 可用（跳过）",
			false,
			"playwright-core 未安装",
		);
		return;
	}
	console.log("\n  -- web_verify（passkey-enroll 页）--");
	const browser = await chromium.launch({
		channel: "chrome",
		headless: true,
		args: ["--no-sandbox", "--disable-dev-shm-usage"],
	});
	const VIEWPORTS = [
		{ name: "桌面1280", width: 1280, height: 800 },
		{ name: "移动390", width: 390, height: 844 },
	];
	const LANGS = [
		{ path: "passkey-enroll.html", label: "zh" },
		{ path: "en/passkey-enroll.html", label: "en" },
		{ path: "ja/passkey-enroll.html", label: "ja" },
		{ path: "es/passkey-enroll.html", label: "es" },
	];

	for (const vp of VIEWPORTS) {
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		for (const l of LANGS) {
			const page = await ctx.newPage();
			await page.setViewportSize({ width: vp.width, height: vp.height });
			const errs = [];
			page.on("pageerror", (e) => errs.push(String(e)));
			try {
				await page.goto(server.base + "/" + l.path, {
					waitUntil: "load",
					timeout: 15000,
				});
				await H.waitForAppReady(page, "login");
			} catch (e) {
				H.bad(`${vp.name} ${l.label} 加载`, String(e).slice(0, 80));
				await page.close();
				continue;
			}
			const name = l.label;
			H.check(
				`${vp.name} ${name} 无 JS pageerror`,
				errs.length === 0,
				errs[0]?.slice(0, 100),
			);
			const overflow = await page.evaluate(() => {
			// #384：不再按「在 pre / .code-body / .overflow-x-auto 里」整族豁免。
				// 现在只豁免**白名单内的可横滚容器**，且该容器必须有可见滚动提示
				// （渐隐 mask / 拖动提示 / data-scroll-hint、aria-label 文案）。
				const vw = window.innerWidth;
				const WHITELIST = [".flograph-scroll", ".hm-scroll"];
				const hinted = (p) => {
						const cs = getComputedStyle(p);
						const mask = String(cs.maskImage || "") + " " + String(cs.webkitMaskImage || "");
						if (/gradient/.test(mask)) return true;
						if ((p.getAttribute("data-scroll-hint") || "").trim()) return true;
						if ((p.getAttribute("aria-label") || "").trim()) return true;
						return Array.from(p.parentElement ? p.parentElement.querySelectorAll(".flograph-pan-hint") : []).some((x) => parseFloat(getComputedStyle(x).opacity) > 0.1);
				};
				let n = 0;
				for (const el of document.querySelectorAll("body *")) {
						const r = el.getBoundingClientRect();
						if (r.right <= vw + 5) continue;
						let ok = false;
						for (let p = el.parentElement; p && p !== document.documentElement; p = p.parentElement) {
							const cs = getComputedStyle(p);
							if (cs.overflowX !== "auto" && cs.overflowX !== "scroll") continue;
							if (p.scrollWidth - p.clientWidth <= 2) continue;
							ok = WHITELIST.some((s) => p.matches(s)) && hinted(p);
							break;
						}
						if (!ok) n++;
				}
				return n;
			});
			H.check(
				`${vp.name} ${name} 无横向溢出`,
				overflow === 0,
				`${overflow} 个元素超出`,
			);
			await page.close();
		}
		await ctx.close();
	}

	await browser.close();
}

// web_verify：security.html 确认含「授权新设备」入口（#598④ 的自定义输入弹层也在这里验）
async function securityPageVerify(server, seedData) {
	const seedSession = seedData.session;
	let chromium;
	try {
		({ chromium } = await import("playwright-core"));
	} catch {
		return; // 已在 webVerify 跳过
	}
	console.log("\n  -- web_verify（security.html 授权入口）--");
	const browser = await chromium.launch({
		channel: "chrome",
		headless: true,
		args: ["--no-sandbox", "--disable-dev-shm-usage"],
	});
	const ctx = await browser.newContext();
	await H.mockExternalCdn(ctx);
	const u = new URL(server.base);
	await ctx.addCookies([
		{
			name: "anotify_session",
			value: seedSession,
			domain: u.hostname,
			path: "/",
			httpOnly: true,
		},
	]);

	const page = await ctx.newPage();
	await page.setViewportSize({ width: 1280, height: 800 });
	const errs = [];
	page.on("pageerror", (e) => errs.push(String(e)));
	const nativeDialogs = [];
	page.on("dialog", (d) => {
		nativeDialogs.push(d.type());
		d.dismiss().then(
			() => {},
			() => {},
		);
	});
	await page.goto(server.base + "/security.html", {
		waitUntil: "load",
		timeout: 15000,
	});
	await H.waitForAppReady(page, "workspace");
	H.check(
		"security.html 无 JS pageerror",
		errs.length === 0,
		errs[0]?.slice(0, 100),
	);

	const bodyText = await page.evaluate(() => document.body.innerText);
	// 检查是否含跨设备添加入口按钮（i18n 渲染后应含「在新设备添加」或「本机添加」等文案）
	H.check(
		"security.html 含跨设备添加入口",
		/在新设备添加|本机添加|跨设备|添加.*Passkey/i.test(bodyText),
		`body 未含跨设备入口文案`,
	);

	{
		await page.locator('.page-actions button[onclick="addPasskey()"]').click();
		const dlg = page.locator("#anotify-input-dialog");
		await dlg.waitFor({ state: "visible", timeout: 5000 });
		const info = await page.evaluate(() => {
			const i = document.getElementById("anotify-input-field");
			return { value: i ? i.value : null, type: i ? i.type : null };
		});
		H.check(
			"#598④ 添加 Passkey 走自定义弹层且默认名非空",
			!!info.value,
			JSON.stringify(info),
		);
		H.eq("#598④ 没有原生 prompt（addPasskey）", nativeDialogs.length, 0);
		await dlg.locator("[data-dialog-cancel]").click();
		await page.waitForFunction(
			() =>
				document
					.getElementById("anotify-input-dialog")
					?.classList.contains("hidden"),
			null,
			{ timeout: 5000 },
		);
		const left = await page.evaluate(
			() => document.getElementById("anotify-input-field").value,
		);
		H.eq("#598④ 弹层结算后输入框不留值", left, "");
	}

	{
		const { DatabaseSync } = await import("node:sqlite");
		const db = new DatabaseSync(server.dbPath);
		try {
			db.prepare(
				`INSERT INTO passkeys (id, user_id, public_key, sign_count, name, transports, backup_eligible, created_at)
				 VALUES (?, ?, ?, 0, ?, '[]', 0, ?)`,
			).run("pk_e2e_rename", seedData.uid, new Uint8Array([0]), "E2E 旧名字", Math.floor(Date.now() / 1000));
		} finally {
			db.close();
		}
		await page.reload({ waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace");
		await page.getByRole("button", { name: /重命名|Rename/ }).first().click();
		const dlg = page.locator("#anotify-input-dialog");
		await dlg.waitFor({ state: "visible", timeout: 5000 });
		H.eq(
			"#598④ 重命名弹层预填现名",
			await page.locator("#anotify-input-field").inputValue(),
			"E2E 旧名字",
		);
		await page.locator("#anotify-input-field").fill("E2E 新名字");
		await dlg.locator("[data-dialog-ok]").click();
		await page.waitForFunction(
			() => document.body.innerText.includes("E2E 新名字"),
			null,
			{ timeout: 8000 },
		);
		const db2 = new DatabaseSync(server.dbPath);
		let stored = null;
		try {
			stored = db2.prepare("SELECT name FROM passkeys WHERE id = ?").get("pk_e2e_rename")?.name ?? null;
		} finally {
			db2.close();
		}
		H.eq("#598④ 重命名真的落库（PATCH 200）", stored, "E2E 新名字");
		H.eq("#598④ 没有原生 prompt（renamePasskey）", nativeDialogs.length, 0);
		H.check(
			"#598④ security.html 无 JS pageerror",
			errs.length === 0,
			errs[0]?.slice(0, 120),
		);
		const db3 = new DatabaseSync(server.dbPath);
		try {
			db3.prepare("DELETE FROM passkeys WHERE id = ?").run("pk_e2e_rename");
		} finally {
			db3.close();
		}
	}

	// #598⑤：只有真跑一遍 ceremony 才能守住 handler 的「取复核材料 → 回填 r.Body」。
	{
		const cdp = await ctx.newCDPSession(page);
		await cdp.send("WebAuthn.enable");
		await cdp.send("WebAuthn.addVirtualAuthenticator", {
			options: {
				protocol: "ctap2",
				transport: "internal",
				hasResidentKey: true,
				hasUserVerification: true,
				isUserVerified: true,
				automaticPresenceSimulation: true,
			},
		});
		const pkName = "E2E 补建 Passkey";
		await page.locator('.page-actions button[onclick="addPasskey()"]').click();
		const inputDlg = page.locator("#anotify-input-dialog");
		await inputDlg.waitFor({ state: "visible", timeout: 5000 });
		await page.locator("#anotify-input-field").fill(pkName);
		await inputDlg.locator("[data-dialog-ok]").click();
		// 该账号有密码 → 复核弹「输入当前密码」，填完才触发认证器 create。
		await page.waitForFunction(
			() =>
				document.getElementById("anotify-input-field")?.type ===
				"password",
			null,
			{ timeout: 5000 },
		);
		const regReq = page.waitForRequest(
			(r) =>
				r.method() === "POST" &&
				r.url().includes("/v1/auth/passkeys/register?"),
			{ timeout: 15000 },
		);
		await page.locator("#anotify-input-field").fill(ENROLL_PASSWORD);
		await inputDlg.locator("[data-dialog-ok]").click();
		const register = await regReq;
		const regResp = await register.response();
		H.eq(
			"#598⑤ 补建 Passkey POST /v1/auth/passkeys/register → 200",
			regResp?.status(),
			200,
		);
		const regBody = register.postDataJSON();
		H.eq(
			"#598⑤ 复核材料与 attestation 同一请求体（currentPassword）",
			regBody?.currentPassword,
			ENROLL_PASSWORD,
		);
		H.check(
			"#598⑤ 请求体保留 attestationObject",
			typeof regBody?.response?.attestationObject === "string" &&
				regBody.response.attestationObject.length > 20,
			JSON.stringify(Object.keys(regBody || {})),
		);
		const listed = await H.req(server.base, "/v1/auth/passkeys", {
			session: seedSession,
		});
		H.check(
			"#598⑤ 补建的 Passkey 出现在列表里",
			listed.status === 200 &&
				(listed.json?.passkeys || []).some((p) => p.name === pkName),
			`status=${listed.status} keys=${(listed.json?.passkeys || []).map((p) => p.name).join(",")}`,
		);
		const { DatabaseSync } = await import("node:sqlite");
		const db4 = new DatabaseSync(server.dbPath);
		let stored = 0;
		try {
			stored =
				db4
					.prepare(
						"SELECT COUNT(*) AS n FROM passkeys WHERE user_id = ? AND name = ?",
					)
					.get(seedData.uid, pkName)?.n ?? 0;
		} finally {
			db4.close();
		}
		H.eq("#598⑤ 补建的 Passkey 真的落库", stored, 1);
		H.check(
			"#598⑤ 补建全程无 JS pageerror",
			errs.length === 0,
			errs[0]?.slice(0, 120),
		);
	}

	await page.close();
	await ctx.close();
	await browser.close();
}

async function waitCodeVerify(server, session) {
	let chromium;
	try {
		({ chromium } = await import("playwright-core"));
	} catch {
		return;
	}
	console.log("\n  -- web_verify（等待页短码 #598⑧ / 完成态脚注 #598⑨）--");
	const XFF = "203.0.113.9";
	const browser = await chromium.launch({
		channel: "chrome",
		headless: true,
		args: ["--no-sandbox", "--disable-dev-shm-usage"],
	});
	try {
		{
			const s = await createEnrollSession(server, session, "wait-code-refresh");
			const knocked = await H.req(
				server.base,
				`/v1/passkey-enroll/sessions/${s.json.sessionId}/request`,
				{
					method: "POST",
					body: { deviceHint: "Chrome · macOS", knockNonce: s.json.knockNonce },
					headers: { "X-Forwarded-For": XFF },
				},
			);
			H.eq("#598⑧ 刷新用例：敲门 200", knocked.status, 200);

			const ctx = await browser.newContext();
			await H.mockExternalCdn(ctx);
			await ctx.setExtraHTTPHeaders({ "X-Forwarded-For": XFF });
			const page = await ctx.newPage();
			const errs = [];
			page.on("pageerror", (e) => errs.push(String(e)));
			await page.goto(
				server.base +
					"/passkey-enroll.html?s=" +
					encodeURIComponent(s.json.sessionId),
				{ waitUntil: "load", timeout: 15000 },
			);
			await H.waitForAppReady(page, "login");
			await page.waitForSelector("#state-confirm-wait:not(.hidden)", {
				timeout: 8000,
			});
			// 刷新后短码仍在：匿名 lookup 也回 userCode（#598⑧），用户核对不会被刷新打断。
			H.check(
				"#598⑧ 刷新后短码仍在（与建会话一致）",
				(await page.locator("#wait-code-row").isVisible()) &&
					(await page.locator("#wait-code").textContent()) === s.json.userCode,
				`row=${await page.locator("#wait-code").textContent()} want=${s.json.userCode}`,
			);
			H.check(
				"#598⑧ 刷新路径无 JS pageerror",
				errs.length === 0,
				errs[0]?.slice(0, 120),
			);
			await page.close();
			await ctx.close();

			// 老行（迁移前没有短码）→ 整行隐藏，不留空标签。
			const { DatabaseSync } = await import("node:sqlite");
			const db = new DatabaseSync(server.dbPath);
			try {
				db.prepare("UPDATE cli_auth_sessions SET user_code = '' WHERE id = ?").run(
					s.json.sessionId,
				);
			} finally {
				db.close();
			}
			const ctx2 = await browser.newContext();
			await H.mockExternalCdn(ctx2);
			await ctx2.setExtraHTTPHeaders({ "X-Forwarded-For": XFF });
			const page2 = await ctx2.newPage();
			await page2.goto(
				server.base +
					"/passkey-enroll.html?s=" +
					encodeURIComponent(s.json.sessionId),
				{ waitUntil: "load", timeout: 15000 },
			);
			await H.waitForAppReady(page2, "login");
			await page2.waitForSelector("#state-confirm-wait:not(.hidden)", {
				timeout: 8000,
			});
			H.check(
				"#598⑧ 无码时整行隐藏",
				(await page2.locator("#wait-code-row").isVisible()) === false,
				"#wait-code-row 在无码时仍然可见",
			);
			await page2.close();
			await ctx2.close();
		}

		{
			const s = await createEnrollSession(server, session, "wait-code-live");
			const ctx = await browser.newContext();
			await H.mockExternalCdn(ctx);
			await ctx.setExtraHTTPHeaders({ "X-Forwarded-For": XFF });
			await ctx.addInitScript(() => {
				const fake = async () => ({
					id: "ZmFrZS1jcmVk",
					rawId: new Uint8Array([1, 2, 3]).buffer,
					type: "public-key",
					response: {
						clientDataJSON: new Uint8Array([1]).buffer,
						attestationObject: new Uint8Array([2]).buffer,
					},
					getClientExtensionResults: () => ({}),
				});
				Object.defineProperty(navigator.credentials, "create", {
					configurable: true,
					value: fake,
				});
			});
			const page = await ctx.newPage();
			await page.route(
				"**/v1/passkey-enroll/sessions/*/complete*",
				(route) =>
					route.fulfill({
						status: 200,
						contentType: "application/json",
						body: JSON.stringify({ ok: true }),
					}),
			);
			const errs = [];
			page.on("pageerror", (e) => errs.push(String(e)));
			await page.goto(
				server.base +
					"/passkey-enroll.html?s=" +
					encodeURIComponent(s.json.sessionId),
				{ waitUntil: "load", timeout: 15000 },
			);
			await H.waitForAppReady(page, "login");
			await page.waitForSelector("#state-overview:not(.hidden)", {
				timeout: 8000,
			});
			await page.click("#overview-continue");
			await page.waitForSelector("#state-confirm-wait:not(.hidden)", {
				timeout: 8000,
			});
			const shown = await page.evaluate(() => ({
				visible: !document
					.getElementById("wait-code-row")
					.classList.contains("hidden"),
				text: (document.getElementById("wait-code").textContent || "").trim(),
			}));
			H.check("#598⑧ 有码时显示本次短码", shown.visible === true, JSON.stringify(shown));
			H.eq("#598⑧ 短码与建会话时一致", shown.text, s.json.userCode);

			const ap = await approve(server, s.json.sessionId, session);
			H.eq("#598⑧ 批准 200", ap.status, 200);
			await page.waitForSelector("#state-success:not(.hidden)", {
				timeout: 20000,
			});
			const trustHidden = await page.evaluate(() => {
				const n = document.getElementById("trust-note");
				return !!n && n.classList.contains("hidden");
			});
			H.check(
				"#598⑨ 完成态隐藏「旧设备批准后才会创建凭证」脚注",
				trustHidden === true,
				`trust-note hidden=${trustHidden}`,
			);
			H.check(
				"#598⑧/⑨ 等待页无 JS pageerror",
				errs.length === 0,
				errs[0]?.slice(0, 120),
			);
			await page.close();
			await ctx.close();
		}
	} finally {
		await browser.close();
	}
}

main().catch((e) => {
	console.error(e);
	process.exit(1);
});
