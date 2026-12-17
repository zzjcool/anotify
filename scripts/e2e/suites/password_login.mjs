#!/usr/bin/env node
/* SUITE: password_login —— 密码登录（Passkey 之外的第二套登录模型）全流程
 *
 * 契约：docs/contracts/password-login-contract.md（§2 HTTP / §6 DOM / §7 e2e 锚点）
 *
 * 覆盖：
 *  注册（Passkey）→ 密码状态初始 hasPassword=false → 安全页设置密码 → hasPassword=true
 *  /v1/auth/me 不泄露 passwordHash / argon2id（密码哈希永不外泄）
 *  登录页密码登录：错密码留在登录页 + 有错误提示；正确密码进入工作台
 *  两套模型并存：登出后 Passkey 登录仍然 200（Passkey 未被密码功能破坏）
 *  安全页改密码（修改态必须填当前密码）→ 旧密码失效 / 新密码生效
 *  已设置密码 → 允许删除最后一个 Passkey（不是无条件 409）
 *  无 Passkey → 移除密码 409（至少保留一种登录方式），密码没有被清掉
 *
 * 全部走真后端 + 真 Chrome（CDP 虚拟认证器），没有 mock。
 * 密码登录尝试合计 6 次（服务端限速 10/min/IP + 10/min/username，留足余量）。
 */
import * as H from "../lib/harness.mjs";
import * as V from "../lib/v4.mjs";

// v4 把命名空间放进了路径：任务列表是 `/v1/namespaces/{ns}/tasks`。
// 会话鉴权边界不变（未登出 200 / 登出 401），只是路径要带 ns。
const NS = V.DEFAULT_NS;

const RP = "localhost";
const SUITE = "password_login";

// 两个密码都由本套件自己设置（不是别人写死的口令），P1 设置 → P2 修改。
const P1 = "Passw0rd!123";
const P2 = "N3wPass!456";

let server, browser, ctx, page, cdp;
const username = "pwd_" + Date.now();
const pageErrors = [];

/* ---------- WebAuthn helpers（与 auth_flow 同一套虚拟认证器写法） ---------- */

async function webauthnRegister(name) {
	return page.evaluate(
		async ({ base, name }) => {
			const b64 = (s) => {
				s = s.replace(/-/g, "+").replace(/_/g, "/");
				const b = atob(s + "=".repeat((4 - (s.length % 4)) % 4));
				return Uint8Array.from(b, (c) => c.charCodeAt(0)).buffer;
			};
			const b64u = (buf) => {
				const a = new Uint8Array(buf);
				let s = "";
				for (const c of a) s += String.fromCharCode(c);
				return btoa(s)
					.replace(/\+/g, "-")
					.replace(/\//g, "_")
					.replace(/=+$/, "");
			};
			const o = await (
				await fetch(base + "/v1/auth/register/options", {
					method: "POST",
					headers: { "Content-Type": "application/json" },
					body: JSON.stringify({ username: name, displayName: name }),
				})
			).json();
			const pk = o.publicKey || o;
			pk.challenge = b64(pk.challenge);
			if (pk.user?.id) pk.user.id = b64(pk.user.id);
			if (pk.excludeCredentials)
				pk.excludeCredentials = pk.excludeCredentials.map((c) => ({
					...c,
					id: b64(c.id),
				}));
			const cred = await navigator.credentials.create({ publicKey: pk });
			const payload = {
				id: cred.id,
				rawId: b64u(cred.rawId),
				type: cred.type,
				response: {
					clientDataJSON: b64u(cred.response.clientDataJSON),
					attestationObject: b64u(cred.response.attestationObject),
				},
			};
			const r = await fetch(
				base + "/v1/auth/register?username=" + encodeURIComponent(name),
				{
					method: "POST",
					headers: { "Content-Type": "application/json" },
					body: JSON.stringify(payload),
				},
			);
			return r.status;
		},
		{ base: server.base, name },
	);
}

async function webauthnLogin(name) {
	return page.evaluate(
		async ({ base, name }) => {
			const b64 = (s) => {
				s = s.replace(/-/g, "+").replace(/_/g, "/");
				const b = atob(s + "=".repeat((4 - (s.length % 4)) % 4));
				return Uint8Array.from(b, (c) => c.charCodeAt(0)).buffer;
			};
			const b64u = (buf) => {
				const a = new Uint8Array(buf);
				let s = "";
				for (const c of a) s += String.fromCharCode(c);
				return btoa(s)
					.replace(/\+/g, "-")
					.replace(/\//g, "_")
					.replace(/=+$/, "");
			};
			const o = await (
				await fetch(base + "/v1/auth/login/options", {
					method: "POST",
					headers: { "Content-Type": "application/json" },
					body: JSON.stringify({ username: name }),
				})
			).json();
			const pk = o.publicKey || o;
			pk.challenge = b64(pk.challenge);
			if (pk.allowCredentials)
				pk.allowCredentials = pk.allowCredentials.map((c) => ({
					...c,
					id: b64(c.id),
				}));
			const as = await navigator.credentials.get({ publicKey: pk });
			const payload = {
				id: as.id,
				rawId: b64u(as.rawId),
				type: as.type,
				response: {
					clientDataJSON: b64u(as.response.clientDataJSON),
					authenticatorData: b64u(as.response.authenticatorData),
					signature: b64u(as.response.signature),
					userHandle: as.response.userHandle
						? b64u(as.response.userHandle)
						: null,
				},
			};
			const r = await fetch(
				base + "/v1/auth/login?username=" + encodeURIComponent(name),
				{
					method: "POST",
					headers: { "Content-Type": "application/json" },
					body: JSON.stringify(payload),
				},
			);
			return r.status;
		},
		{ base: server.base, name },
	);
}

async function cookieVal() {
	const cs = await ctx.cookies(server.base);
	const s = cs.find((c) => c.name === "anotify_session");
	return s ? s.value : null;
}

/* ---------- 小工具 ---------- */

// set-cookie → session（API 直接登录时拿会话，不走浏览器）
function sessionFromSetCookie(raw) {
	const m = /anotify_session=([^;,\s]+)/.exec(String(raw || ""));
	return m ? m[1] : null;
}

// fillStable 稳定地填密码弹层：Chrome 的密码管理器会与 fill 抢同一个字段
// （实测：current-password 被自动填充/改写、new-password 被异步清空），
// 单次 fill 之后回读可能拿到的不是我们写的值。这里「填 → 回读 → 不一致再填」，
// 最多 4 轮；最终值仍不一致就返回 false，由断言把它曝光成失败。
//
// 顺序有意义：先 new/confirm、最后 current —— Chrome 在「当前密码」变化时会
// 清空 new-password 类字段，把 current 放最后就不会把刚填的新密码抹掉。
async function fillStable(fields) {
	for (let attempt = 0; attempt < 4; attempt++) {
		for (const [sel, val] of fields) await page.fill(sel, val);
		await page.waitForTimeout(120);
		const got = await page.evaluate(
			(sels) => sels.map((s) => document.querySelector(s)?.value ?? null),
			fields.map((f) => f[0]),
		);
		if (got.every((v, i) => v === fields[i][1])) return true;
	}
	return false;
}

// 轮询元素文本，直到包含 needle（超时返回最后一次读到的文本，交给断言判）
async function waitForText(selector, needle, timeout = 8000) {
	const deadline = Date.now() + timeout;
	let text = "";
	while (Date.now() < deadline) {
		text = await page
			.evaluate(
				(sel) => document.querySelector(sel)?.textContent ?? "",
				selector,
			)
			.catch(() => "");
		if (text.includes(needle)) return text;
		await page.waitForTimeout(80);
	}
	return text;
}

// 轮询元素文本，直到非空（用于「有错误提示」这类断言）
async function waitForNonEmptyText(selector, timeout = 8000) {
	const deadline = Date.now() + timeout;
	let text = "";
	while (Date.now() < deadline) {
		text = await page
			.evaluate(
				(sel) => document.querySelector(sel)?.textContent ?? "",
				selector,
			)
			.catch(() => "");
		if (text.trim()) return text;
		await page.waitForTimeout(80);
	}
	return text;
}

// 导航到工作台：登录成功后的目标是 index.html，但服务端会把
// `/index.html` 规范化成 `/`（internal/server/static.go:277，保留查询串），
// 所以两形都算“进工作台”——断言不该反过来逼产品不重定向。
async function waitForWorkspaceNav(timeout = 15000) {
	const deadline = Date.now() + timeout;
	let url = page.url();
	while (Date.now() < deadline) {
		url = page.url();
		let pathname = "";
		try {
			pathname = new URL(url).pathname;
		} catch {
			/* 过渡态先跳过 */
		}
		if (pathname === "/" || pathname.endsWith("/index.html")) return url;
		await page.waitForTimeout(80);
	}
	return url;
}

// 等元素隐藏（含关闭动画：closeModal 有 --dur-modal-out 的退场时长）
async function waitForHidden(selector, timeout = 8000) {
	const deadline = Date.now() + timeout;
	while (Date.now() < deadline) {
		if (!(await page.isVisible(selector).catch(() => false))) return true;
		await page.waitForTimeout(80);
	}
	return false;
}

async function main() {
	H.startTimer();
	console.log(
		"=== SUITE: password_login（密码登录 · 真后端 + 真 Chrome · 虚拟认证器）===",
	);
	server = await H.startServer({ suiteName: SUITE, rpId: RP, extraEnv: { ANOTIFY_REGISTRATION: "open" } });
	browser = await H.launchBrowser({
		args: ["--no-sandbox", "--disable-dev-shm-usage"],
	});
	// 根路径页面是 zh-CN（<html lang="zh-CN"> + /i18n.zh-CN.js），
	// locale 只是把 navigator.language 也对齐，避免语言提示条干扰交互。
	ctx = await browser.newContext({ locale: "zh-CN" });
	await H.mockExternalCdn(ctx);
	page = await ctx.newPage();
	page.on("pageerror", (e) => {
		// 被下一次导航打断的跨文档 View Transition 会被 Chrome 报成 AbortError；这是浏览器
		// 的记账，不是前端未捕获异常。只滤这一条（H.gotoStable 会等 load，慢机上仍可能撞帧）。
		if (/AbortError: Transition was skipped/.test(String(e))) return;
		pageErrors.push(`${String(e)} @ ${page.url()}`);
	});
	await H.gotoStable(page, server.base + "/login.html");
	cdp = await ctx.newCDPSession(page);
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

	// ---------- 1/2. 注册新用户（注册仍是 Passkey ceremony） ----------
	const regStatus = await webauthnRegister(username);
	H.eq("注册新用户（Passkey）→ 200", regStatus, 200);
	let sess = await cookieVal();
	H.check("注册后会话 Cookie 已建立", !!sess);

	// ---------- 3. 新账号还没有密码，且 me 不泄露哈希 ----------
	const st0 = await H.req(server.base, "/v1/auth/password", {
		session: sess,
	});
	H.eq("GET 密码状态 → 200", st0.status, 200);
	H.eq("新账号 hasPassword === false", st0.json?.hasPassword, false);
	const me0 = await H.req(server.base, "/v1/auth/me", { session: sess });
	H.eq("GET /v1/auth/me → 200", me0.status, 200);
	const meText = JSON.stringify(me0.json || {});
	H.check(
		"me 不泄露 passwordHash",
		!/password[\s_-]*hash/i.test(meText),
		meText.slice(0, 200),
	);
	H.check(
		"me 不泄露 argon2id 哈希",
		!/argon2id/i.test(meText),
		meText.slice(0, 200),
	);

	// ---------- 4. UI：安全页设置密码 ----------
	await H.gotoStable(page, server.base + "/security.html");
	await H.waitForAppReady(page, "workspace", { dataAnchor: "#password-status" });
	let statusText = await waitForText("#password-status", "未设置");
	H.check(
		"安全页未设置密码时显示「未设置」",
		statusText.includes("未设置"),
		statusText,
	);
	H.check(
		"未设置密码时 #password-remove-btn 隐藏",
		!(await page.isVisible("#password-remove-btn")),
	);
	const setLabel = (await page.textContent("#password-edit-btn")) || "";
	H.check(
		"未设置时 #password-edit-btn 文案为「设置密码」",
		setLabel.includes("设置密码"),
		setLabel,
	);

	await page.click("#password-edit-btn");
	await page.waitForSelector("#password-modal:not(.hidden)", { timeout: 5000 });
	H.check(
		"点「设置密码」后 #password-modal 可见",
		await page.isVisible("#password-modal"),
	);
	const setTitle = (await page.textContent("#password-modal-title")) || "";
	H.check(
		"设置态弹层标题为「设置密码」",
		setTitle.includes("设置密码"),
		setTitle,
	);
	const filledSet = await fillStable([
		["#pwd-new", P1],
		["#pwd-confirm", P1],
	]);
	H.check("设置密码表单字段值已就位（未被密码管理器改写）", filledSet);
	await page.click("#password-modal-submit");

	const toastText = await waitForText("#anotify-toast-host", "密码已保存", 12000);
	const setErr =
		(await page.textContent("#password-modal-error").catch(() => "")) || "";
	H.check(
		"设置成功有「密码已保存」toast",
		toastText.includes("密码已保存"),
		`toast=${JSON.stringify(toastText)} modalError=${JSON.stringify(setErr)}`,
	);
	H.check("设置成功后 #password-modal 关闭", await waitForHidden("#password-modal"));
	statusText = await waitForText("#password-status", "已设置");
	H.check(
		"设置后安全页显示「已设置」",
		statusText.includes("已设置"),
		statusText,
	);
	H.check(
		"设置后 #password-remove-btn 不再隐藏",
		await page.isVisible("#password-remove-btn"),
	);

	// ---------- 5. API：状态真的是 hasPassword=true ----------
	const st1 = await H.req(server.base, "/v1/auth/password", {
		session: sess,
	});
	H.eq("GET 密码状态 → 200（设置后）", st1.status, 200);
	H.eq("设置后 hasPassword === true", st1.json?.hasPassword, true);
	H.check(
		"设置后 updatedAt > 0",
		Number(st1.json?.updatedAt) > 0,
		`updatedAt=${st1.json?.updatedAt}`,
	);

	// ---------- 6. 登出 → 登录页用密码登录（错 → 对） ----------
	H.eq(
		"登出 → 200",
		(
			await H.req(server.base, "/v1/auth/logout", {
				session: sess,
				method: "POST",
			})
		).status,
		200,
	);
	H.eq(
		"登出后 …/tasks → 401",
		(await H.req(server.base, V.P.tasks(NS), { session: sess })).status,
		401,
	);

	await H.gotoStable(page, server.base + "/login.html");
	await H.waitForAppReady(page, "login");
	// #381：首次访问（本浏览器没有本站登录记录）+ 401 时，登录页默认落在「注册」
	// tab（见 web-src/pages/login.html 的 applyFirstRunDefault）。这里要测的是密码
	// **登录**，所以先显式切回登录 tab —— 顺便把切 tab 本身也真实验证一次
	// （断言没删，只是补上了新的必经交互）。
	await page.click("#tab-login");
	await page.waitForSelector("#login-panel:not(.hidden)", { timeout: 5000 });
	H.check(
		"切到登录 tab 后 #login-panel 可见",
		await page.isVisible("#login-panel"),
	);
	await page.click("#password-login-toggle");
	await page.waitForSelector("#password-panel:not(.hidden)", { timeout: 5000 });
	H.check(
		"点「用密码登录」后 #password-panel 可见",
		await page.isVisible("#password-panel"),
	);
	H.eq(
		"展开后 aria-expanded === true",
		await page.getAttribute("#password-login-toggle", "aria-expanded"),
		"true",
	);

	// 错密码（第 1 次密码登录尝试）
	await page.fill("#password-username", username);
	await page.fill("#password-password", "DefinitelyWrong!1");
	await page.click("#password-login-btn");
	const wrongMsg = await waitForNonEmptyText("#status-box");
	H.check(
		"错密码有可见错误提示",
		wrongMsg.trim().length > 0,
		`status-box="${wrongMsg}"`,
	);
	H.check(
		"错密码后仍停留在登录页",
		page.url().includes("login.html"),
		page.url(),
	);
	H.check(
		"错密码提示体现失败原因（失败 / 401 / 错误）",
		/失败|401|错误/.test(wrongMsg),
		`status-box="${wrongMsg}"`,
	);
	H.check(
		"错密码提示不泄漏内部包前缀 auth:（#592）",
		!/auth:/.test(wrongMsg),
		`status-box="${wrongMsg}"`,
	);

	// 对密码（第 2 次密码登录尝试）→ 跳工作台
	await page.fill("#password-username", username);
	await page.fill("#password-password", P1);
	await page.click("#password-login-btn");
	const landed = await waitForWorkspaceNav();
	let landedPath = "";
	try {
		landedPath = new URL(landed).pathname;
	} catch {
		/* 保持空串：下面会报失败并带上原始 URL */
	}
	H.check(
		"正确密码登录后进入工作台（index.html，服务端规范化为 /）",
		landedPath === "/" || landedPath.endsWith("/index.html"),
		landed,
	);
	H.check(
		"进入工作台后侧栏已挂载",
		await page
			.waitForSelector("#sidebar", { timeout: 10000 })
			.then(() => true)
			.catch(() => false),
	);
	sess = await cookieVal();
	H.check("密码登录后浏览器会话 Cookie 已建立", !!sess);
	const me1 = await H.req(server.base, "/v1/auth/me", { session: sess });
	H.eq("密码登录后 GET /v1/auth/me → 200", me1.status, 200);
	H.eq("密码登录后 me.username 正确", me1.json?.username, username);

	// ---------- 7. 两套模型并存：Passkey 登录未被破坏 ----------
	H.eq(
		"登出（Passkey 登录前）→ 200",
		(
			await H.req(server.base, "/v1/auth/logout", {
				session: sess,
				method: "POST",
			})
		).status,
		200,
	);
	await H.gotoStable(page, server.base + "/login.html");
	H.eq(
		"Passkey 登录仍然 → 200（两套模型并存）",
		await webauthnLogin(username),
		200,
	);
	sess = await cookieVal();
	H.check(
		"Passkey 登录后会话可访问受保护 API",
		!!sess &&
			(await H.req(server.base, V.P.tasks(NS), { session: sess })).status === 200,
	);

	// ---------- 8. UI：安全页改密码（修改态必须填当前密码） ----------
	await H.gotoStable(page, server.base + "/security.html");
	await H.waitForAppReady(page, "workspace", { dataAnchor: "#password-status" });
	statusText = await waitForText("#password-status", "已设置");
	H.check(
		"改密码前状态为「已设置」",
		statusText.includes("已设置"),
		statusText,
	);
	const changeLabel =
		(await waitForText("#password-edit-btn", "修改密码")) || "";
	H.check(
		"已设置时 #password-edit-btn 文案为「修改密码」",
		changeLabel.includes("修改密码"),
		changeLabel,
	);

	await page.click("#password-edit-btn");
	await page.waitForSelector("#password-modal:not(.hidden)", { timeout: 5000 });
	H.check(
		"修改态显示当前密码字段 #pwd-current",
		await page.isVisible("#pwd-current"),
	);
	const filledChange = await fillStable([
		["#pwd-new", P2],
		["#pwd-confirm", P2],
		["#pwd-current", P1],
	]);
	H.check(
		"改密码表单三个字段值已就位（未被密码管理器改写）",
		filledChange,
	);
	// 抓这一次 POST 的响应：400/401/500 与响应体是排障的关键证据
	// （否则只剩「toast 没出现」这种没有信息量的失败）。
	const respP = page
		.waitForResponse(
			(r) =>
				r.url().includes("/v1/auth/") &&
				r.url().endsWith("/password") &&
				r.request().method() === "POST",
			{ timeout: 15000 },
		)
		.catch(() => null);
	await page.click("#password-modal-submit");
	const changeResp = await respP;
	// 只要状态码：response.text() 在「body 已被页面 fetch 消费」时会等不到 EOF
	// （实测会把套件挂死），错误文案由 #password-modal-error 提供。
	const respInfo = changeResp ? `status=${changeResp.status()}` : "status=NO_RESPONSE";
	const changeToast = await waitForText("#anotify-toast-host", "密码已保存", 12000);
	// 失败时把弹层里的错误一起带进 detail：否则「toast 没出现」这条断言
	// 只剩一个空 detail，看不出是 400（当前密码错）/ 500 / 请求没发出去。
	const changeErr =
		(await page.textContent("#password-modal-error").catch(() => "")) || "";
	H.check(
		"改密码成功有「密码已保存」toast",
		changeToast.includes("密码已保存"),
		`toast=${JSON.stringify(changeToast)} modalError=${JSON.stringify(changeErr)} ${respInfo}`,
	);
	H.check(
		"改密码成功后 #password-modal 关闭",
		await waitForHidden("#password-modal"),
	);
	statusText = await waitForText("#password-status", "已设置");
	H.check(
		"改密码后状态仍为「已设置」",
		statusText.includes("已设置"),
		statusText,
	);

	// ---------- 9. 旧密码失效 / 新密码生效 ----------
	H.eq(
		"登出（改密码后）→ 200",
		(
			await H.req(server.base, "/v1/auth/logout", {
				session: sess,
				method: "POST",
			})
		).status,
		200,
	);
	// 第 3 次密码登录尝试：旧密码 → 401
	const oldPw = await H.req(server.base, "/v1/auth/password/login", {
		method: "POST",
		body: { username, password: P1 },
	});
	H.eq("旧密码登录 → 401", oldPw.status, 401);
	// 第 4 次密码登录尝试：新密码 → 200
	const newPw = await H.req(server.base, "/v1/auth/password/login", {
		method: "POST",
		body: { username, password: P2 },
	});
	H.eq("新密码登录 → 200", newPw.status, 200);
	sess = sessionFromSetCookie(newPw.headers["set-cookie"]);
	H.check(
		"新密码登录返回会话 Cookie",
		!!sess &&
			(await H.req(server.base, "/v1/auth/me", { session: sess })).status === 200,
	);

	// ---------- 10. 已设置密码时允许删最后一个 Passkey ----------
	const pkList = await H.req(server.base, "/v1/auth/passkeys", { session: sess });
	H.eq("GET /v1/auth/passkeys → 200", pkList.status, 200);
	const passkeys = pkList.json?.passkeys || [];
	H.eq("账号当前只有 1 个 Passkey", passkeys.length, 1);
	const pkId = passkeys[0]?.id;
	H.eq(
		"已设置密码时删除最后一个 Passkey → 200",
		(
			await H.req(
				server.base,
				"/v1/auth/passkeys/" + encodeURIComponent(String(pkId)),
				{ session: sess, method: "DELETE" },
			)
		).status,
		200,
	);

	// ---------- 11. 纯密码账号可登录（Passkey 已删光） ----------
	H.eq(
		"登出（删 Passkey 后）→ 200",
		(
			await H.req(server.base, "/v1/auth/logout", {
				session: sess,
				method: "POST",
			})
		).status,
		200,
	);
	// 第 5 次密码登录尝试
	const pureLogin = await H.req(
		server.base,
		"/v1/auth/password/login",
		{ method: "POST", body: { username, password: P2 } },
	);
	H.eq("纯密码账号（0 个 Passkey）可登录 → 200", pureLogin.status, 200);
	sess = sessionFromSetCookie(pureLogin.headers["set-cookie"]);
	H.check("纯密码登录返回会话 Cookie", !!sess);
	await ctx.addCookies([
		{
			name: "anotify_session",
			value: sess,
			domain: new URL(server.base).hostname,
			path: "/",
			httpOnly: true,
		},
	]);

	// ---------- 12. 无 Passkey 时移除密码 → 409，且密码没被清掉 ----------
	await H.gotoStable(page, server.base + "/security.html");
	await H.waitForAppReady(page, "workspace", { dataAnchor: "#password-status" });
	await waitForText("#password-status", "已设置");
	const removeDisabled = await page
		.waitForFunction(() => {
			const btn = document.getElementById("password-remove-btn");
			const hint = document.getElementById("password-remove-hint");
			return (
				!!btn &&
				btn.disabled &&
				!btn.classList.contains("hidden") &&
				!!hint &&
				!hint.classList.contains("hidden") &&
				(hint.textContent || "").includes("先添加 Passkey 才能移除密码")
			);
		}, null, { timeout: 8000 })
		.then(() => true)
		.catch(() => false);
	H.check(
		"#1270 纯密码账号 0 Passkey 时移除密码按钮直接禁用并给行内说明",
		removeDisabled,
		await page.evaluate(() => ({
			btnDisabled: document.getElementById("password-remove-btn")?.disabled,
			btnHidden: document.getElementById("password-remove-btn")?.classList.contains("hidden"),
			hint: document.getElementById("password-remove-hint")?.textContent || "",
		})).then((v) => JSON.stringify(v)),
	);
	const removeResp = await H.req(server.base, "/v1/auth/password", {
		session: sess,
		method: "DELETE",
		body: { currentPassword: P2 },
	});
	H.eq("无 Passkey 时移除密码 → 409", removeResp.status, 409);
	H.check(
		"409 文案说明「至少保留一种登录方式」",
		String(removeResp.json?.error || "").includes("至少保留一种登录方式"),
		String(removeResp.json?.error || ""),
	);
	const st2 = await H.req(server.base, "/v1/auth/password", {
		session: sess,
	});
	H.eq("移除失败后 hasPassword 仍 === true", st2.json?.hasPassword, true);
	// 第 6 次密码登录尝试：失败操作没有清掉密码
	const stillLogin = await H.req(
		server.base,
		"/v1/auth/password/login",
		{ method: "POST", body: { username, password: P2 } },
	);
	H.eq("移除失败后密码登录仍 200", stillLogin.status, 200);

	// ---------- 13. 用密码注册（第二种注册方式） ----------
	// 当前会话属于纯密码账号（步骤 12 之后密码仍是 P2），先登出再走注册 UI。
	const signupUser = "pwd_signup_" + Date.now();
	const SIGNUP_PASS = "Signup!Passw0rd";
	await H.req(server.base, "/v1/auth/logout", {
		session: sess,
		method: "POST",
	});

	await H.gotoStable(page, server.base + "/login.html");
	await H.waitForAppReady(page, "login");
	await page.click("#tab-signup");
	await page.waitForSelector("#signup-panel:not(.hidden)", { timeout: 5000 });
	H.check(
		"切到注册 tab 后 #signup-panel 可见",
		await page.isVisible("#signup-panel"),
	);
	H.check(
		"密码注册面板默认收起",
		!(await page.isVisible("#password-signup-panel")),
	);

	await page.fill("#new-username", signupUser);
	await page.click("#password-signup-toggle");
	await page.waitForSelector("#password-signup-panel:not(.hidden)", {
		timeout: 5000,
	});
	H.eq(
		"展开密码注册面板后 aria-expanded === true",
		await page.getAttribute("#password-signup-toggle", "aria-expanded"),
		"true",
	);
	const filledSignup = await fillStable([
		["#signup-password", SIGNUP_PASS],
		["#signup-password-confirm", SIGNUP_PASS],
	]);
	H.check("密码注册表单字段值已就位（未被密码管理器改写）", filledSignup);
	// 在用户名框里按 Enter：密码注册面板已展开，回车必须走密码注册，
	// 不能退回 Passkey ceremony（后者会建出 1 个 Passkey，后面的断言会抓到）。
	await page.click("#new-username");
	await page.keyboard.press("Enter");

	// 密码注册成功同样展示一次性恢复码（复用 #codes-modal）
	const codesShown = await page
		.waitForSelector("#codes-modal:not(.hidden)", { timeout: 12000 })
		.then(() => true)
		.catch(() => false);
	H.check("密码注册成功后展示一次性恢复码", codesShown);
	const signupCodeCount = await page.evaluate(
		() => document.querySelectorAll("#codes-grid .code-row").length,
	);
	H.eq("恢复码一次展示 8 个", signupCodeCount, 8);
	// #715：确认位只能在用户勾选并点「继续」时写；弹层出现本身不是确认。
	// 把 ack 挪到 showCodesPanel 开头（= 打开弹层即确认）的变异就靠这条抓。
	H.eq(
		"#715 弹层已出现但还没勾选 → 本机没有确认位",
		await page.evaluate(
			(name) => window.Anotify.recoveryAcked(name),
			signupUser,
		),
		false,
	);
	// #381：恢复码弹窗加了「我已保存」硬门禁 —— 未勾选时 #codes-continue 真的是 disabled
	// （置灰 + 点不动），所以这里先勾上。断言不删，只补上新的必经交互。
	H.check(
		"恢复码未勾「我已保存」前「继续」禁用",
		await page.isDisabled("#codes-continue"),
	);

	const codesUrlBeforeDismiss = page.url();
	const defaultViewport = page.viewportSize() || { width: 1280, height: 720 };
	await page.keyboard.press("Escape"); // #581（回归）：未勾选时 Esc 不许关掉恢复码弹层
	const afterEsc = await H.observeCodesModal(page);
	H.check(
		"#581：未勾选时按 Esc → 恢复码弹层仍在（未被关闭）",
		afterEsc.visible && !afterEsc.sawClosing && !afterEsc.sawHidden,
		JSON.stringify(afterEsc),
	);
	H.eq("#581：按 Esc 后「继续」仍禁用", afterEsc.continueDisabled, true);
	H.check(
		"#581：按 Esc 在弹层里给出「先勾选」提示",
		afterEsc.hintShown && afterEsc.hintText.length > 0,
		JSON.stringify(afterEsc),
	);
	H.eq("#581：按 Esc 不跳转（URL 未变）", afterEsc.url, codesUrlBeforeDismiss);
	H.eq(
		"#581：未勾选时 beforeunload 会先问一句（刷新/后退不静默丢掉明文）",
		await H.beforeUnloadPrevented(page),
		true,
	);

	await page.setViewportSize({ width: 390, height: 844 }); // #581 review r1：issue 自己列的最窄复现视口
	await page.keyboard.press("Escape");
	const onMobile = await H.observeCodesModal(page, 250);
	H.check(
		"#581：390×844 下提示句与勾选框都在弹层可视区内（不再被裁在 body 下沿）",
		onMobile.hintInView && onMobile.ackInView,
		JSON.stringify(onMobile),
	);
	H.check(
		"#581：390×844 下按 Esc 也关不掉",
		onMobile.visible && !onMobile.sawClosing && !onMobile.sawHidden,
		JSON.stringify(onMobile),
	);
	await page.setViewportSize(defaultViewport);

	const clearedForBackdrop = await page.evaluate(() => { // 点遮罩：先清掉提示/抖动，只断言新 handler 才产生的副作用（未修复版本本来就关不掉 → 断言「弹层仍在」是假绿，review r1）
		const hint = document.getElementById("codes-hint");
		hint.classList.add("hidden");
		hint.textContent = "";
		document
			.querySelector("#codes-modal .codes-ack")
			?.classList.remove("is-nudge");
		return {
			hintHidden: hint.classList.contains("hidden"),
			nudged: !!document
				.querySelector("#codes-modal .codes-ack")
				?.classList.contains("is-nudge"),
		};
	});
	H.check(
		"#581：点遮罩前提示/抖动已清空（下面的断言才有区分力）",
		clearedForBackdrop.hintHidden && !clearedForBackdrop.nudged,
		JSON.stringify(clearedForBackdrop),
	);
	await page.click("#codes-modal", { position: { x: 4, y: 300 } }); // 点遮罩（弹层边缘；y=300 避开顶栏 header 的 z-20 叠层）同样不放行
	const afterBackdrop = await H.observeCodesModal(page, 250);
	H.check(
		"#581：点遮罩 → 提示句重新出现（新 handler 的真实副作用）",
		afterBackdrop.hintShown,
		JSON.stringify(afterBackdrop),
	);
	H.check(
		"#581：点遮罩 → 勾选框拿到 is-nudge",
		afterBackdrop.nudged,
		JSON.stringify(afterBackdrop),
	);
	H.check(
		"#581：点遮罩后弹层仍在且「继续」仍禁用",
		afterBackdrop.visible &&
			!afterBackdrop.sawClosing &&
			afterBackdrop.continueDisabled,
		JSON.stringify(afterBackdrop),
	);

	await page.check("#codes-saved-ack");
	H.check(
		"勾选“我已保存”后「继续」可用",
		await page.isEnabled("#codes-continue"),
	);
	H.eq(
		"#581：勾选后 beforeunload 不再拦（守卫按勾选态放行）",
		await H.beforeUnloadPrevented(page),
		false,
	);
	H.eq(
		"#581：勾选后（唯一出口打开）提示句收起",
		await page.evaluate(
			() =>
				!!document.getElementById("codes-hint")?.classList.contains("hidden"),
		),
		true,
	);
	await page.uncheck("#codes-saved-ack");
	const uncheckedAgain = await page.evaluate(() => ({
		disabled: !!document.getElementById("codes-continue")?.disabled,
		hintShown:
			!document.getElementById("codes-hint")?.classList.contains("hidden"),
	}));
	H.eq("#581：取消勾选 → 「继续」重新禁用", uncheckedAgain.disabled, true);
	H.eq(
		"#581：取消勾选 → 提示句回来（不再只能显示一次）",
		uncheckedAgain.hintShown,
		true,
	);
	await page.check("#codes-saved-ack");
	await page.click("#codes-continue");
	const signupLanded = await waitForWorkspaceNav();
	let signupPath = "";
	try {
		signupPath = new URL(signupLanded).pathname;
	} catch {
		/* 保持空串：下面会报失败并带上原始 URL */
	}
	H.check(
		"密码注册后进入工作台",
		signupPath === "/" || signupPath.endsWith("/index.html"),
		signupLanded,
	);
	await page.waitForLoadState("load").catch(() => {});

	const signupSess = await cookieVal();
	H.eq(
		"#715 勾选「我已保存」后写入本机恢复码确认位",
		await page.evaluate(
			(name) => window.Anotify.recoveryAcked(name),
			signupUser,
		),
		true,
	);
	H.check("密码注册后会话 Cookie 已建立", !!signupSess);
	const me2 = await H.req(server.base, "/v1/auth/me", { session: signupSess });
	H.eq("密码注册后 GET /v1/auth/me → 200", me2.status, 200);
	H.eq("密码注册的 username 正确", me2.json?.username, signupUser);
	const pk2 = await H.req(server.base, "/v1/auth/passkeys", {
		session: signupSess,
	});
	H.eq("密码注册后 GET /v1/auth/passkeys → 200", pk2.status, 200);
	H.check(
		"密码注册账号没有 Passkey（空数组 []）",
		Array.isArray(pk2.json?.passkeys) && pk2.json.passkeys.length === 0,
		JSON.stringify(pk2.json?.passkeys),
	);
	const st3 = await H.req(server.base, "/v1/auth/password", {
		session: signupSess,
	});
	H.eq("密码注册后 hasPassword === true", st3.json?.hasPassword, true);

	// 重复用户名 / 过短密码（API 级；注册端点 IP 限速 10/min，本套件共 3 次）
	const dupSignup = await H.req(server.base, "/v1/auth/password/register", {
		method: "POST",
		body: { username: signupUser, password: SIGNUP_PASS },
	});
	H.eq("重复用户名密码注册 → 400", dupSignup.status, 400);
	H.check(
		"重复用户名文案不含数据库约束细节",
		!/UNIQUE|constraint|insert user/i.test(String(dupSignup.json?.error || "")),
		String(dupSignup.json?.error || ""),
	);
	const weakSignup = await H.req(server.base, "/v1/auth/password/register", {
		method: "POST",
		body: { username: signupUser + "_weak", password: "short" },
	});
	H.eq("过短密码注册 → 400", weakSignup.status, 400);

	// 登出后用密码登录这个新账号
	await H.req(server.base, "/v1/auth/logout", {
		session: signupSess,
		method: "POST",
	});
	const signupLogin = await H.req(server.base, "/v1/auth/password/login", {
		method: "POST",
		body: { username: signupUser, password: SIGNUP_PASS },
	});
	H.eq("密码注册的账号可密码登录 → 200", signupLogin.status, 200);
	H.check(
		"密码注册账号登录返回会话 Cookie",
		!!sessionFromSetCookie(signupLogin.headers["set-cookie"]),
	);

	// 14. 无密码 + 有 Passkey：重签走 WebAuthn 复核（#598⑤ 的浏览器路径）。
	// 以前只有 Go 的软件认证器覆盖，解码回归发现不了（#886 review #3）。
	{
		const stepupUser = "stepup_" + Date.now();
		await H.gotoStable(page, server.base + "/login.html");
		H.eq(
			"#598⑤ 注册一个无密码、有 Passkey 的账号",
			await webauthnRegister(stepupUser),
			200,
		);
		const stepupSess = await cookieVal();
		H.check("#598⑤ 注册后会话 Cookie 已建立", !!stepupSess);

		await H.gotoStable(page, server.base + "/security.html");
		await H.waitForAppReady(page, "workspace", { dataAnchor: "#password-status" });
		await waitForText("#password-status", "未设置");
		const pkLoaded = await page
			.waitForFunction(
				() => document.querySelectorAll("#passkey-list .list-row").length > 0,
				null,
				{ timeout: 8000 },
			)
			.then(() => true)
			.catch(() => false);
		const pkRows = await page.evaluate(
			() => document.querySelectorAll("#passkey-list .list-row").length,
		);
		H.check(
			"#598⑤ WebAuthn 分支前提：账号有 1 枚 Passkey",
			pkLoaded && pkRows === 1,
			`loaded=${pkLoaded} rows=${pkRows}`,
		);
		const hintState = await page.evaluate(() => {
			const el = document.getElementById("recovery-stepup-hint");
			return {
				text: (el && el.textContent) || "",
				hidden: !!el && el.classList.contains("hidden"),
			};
		});
		H.check(
			"#1270 正常账号的恢复码区块不常驻规则说明",
			hintState.hidden && hintState.text.trim() === "",
			JSON.stringify(hintState),
		);

		const errsBefore = pageErrors.length;
		await page.click("#recovery-regen-btn");
		await page.waitForSelector("#anotify-dialog:not(.hidden)", { timeout: 5000 });
		await page.click("#anotify-dialog [data-dialog-ok]");
		const codesShown = await page
			.waitForFunction(
				() => document.querySelectorAll("#recovery-codes .sec-rec-row").length === 8,
				null,
				{ timeout: 15000 },
			)
			.then(() => true)
			.catch(() => false);
		H.check("#598⑤ WebAuthn 复核后渲染 8 枚新码", codesShown);
		H.check(
			"#598⑤ WebAuthn 分支没有弹密码框",
			(await page.isVisible("#anotify-input-dialog")) === false,
		);
		const st = await H.req(server.base, "/v1/auth/recovery/status", {
			session: stepupSess,
		});
		H.eq("#598⑤ 服务端确认重新生成后未用码数为 8", st.json?.unusedCount, 8);
		H.check(
			"#598⑤ WebAuthn 复核路径无 JS pageerror",
			pageErrors.length === errsBefore,
			pageErrors.slice(errsBefore, errsBefore + 3).join(" | "),
		);
	}

	// ---------- 15. 前端无未捕获异常 ----------
	H.check(
		"UI 流程无未捕获前端异常（pageerror）",
		pageErrors.length === 0,
		pageErrors.slice(0, 3).join(" | "),
	);

	const passed = H.summary(SUITE);
	await browser.close();
	server.stop();
	process.exit(passed ? 0 : 1);
}
main().catch(async (e) => {
	console.error(e);
	try {
		const tail = String(server?.log?.() || "")
			.split("\n")
			.slice(-40)
			.join("\n");
		if (tail) console.error("--- server log (tail) ---\n" + tail);
	} catch {
		/* ignore */
	}
	try {
		await browser?.close();
		server?.stop();
	} catch {
		/* ignore */
	}
	process.exit(1);
});
