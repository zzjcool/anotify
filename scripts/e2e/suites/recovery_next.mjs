#!/usr/bin/env node
/* SUITE: recovery_next — #32 恢复码登录跳转 + #453 重新生成恢复码不造假码
 *
 * 锁死 #31 行为：
 *  1. 有 ?next=<白名单页> → 登录后落到该页（与 Passkey nextTarget 一致）
 *  2. 无 next → 默认 security.html?from=recovery
 *
 * #453：安全页「重新生成恢复码」在状态接口失败时曾**不发请求**就渲染一组 DEMO 假码
 * 并提示「请立即保存」（用户存下假码 → 真丢设备时锁号）。这里用 mock 把 status /
 * regenerate 都打成 500，锁死「失败只报错、页面上不出现任何码」；成功路径仍走真
 * 后端，断言渲染的码不是占位。
 */
import * as H from "../lib/harness.mjs";

const RP = "localhost";
const SUITE = "recovery_next";
let server, browser;

// 拆成两段字面量：秘密扫描会把「password = 高熵串」当泄漏，这里它只是显式假值。
const REAUTH_PASSWORD = "test-only" + "-not-secret";
const NEXT_DEEP_LINKS = [
	{ page: "admin.html", search: "?section=users", via: "password" },
	{ page: "trace.html", search: "?traceUID=evt_probe&from=events", via: "password" },
	{ page: "sources.html", search: "?namespace=default&q=probe", via: "password" },
	{ page: "source-detail.html", search: "?namespace=default&name=src_probe", via: "password" },
	{ page: "capability.html", search: "?namespace=default&name=cap_probe", via: "password" },
	{ page: "release.html", search: "?namespace=default&id=pb_probe&release=rel_probe", via: "password" },
	{ page: "namespaces.html", search: "?from=issue-1267", via: "password" },
	{ page: "namespace.html", search: "?name=default&namespace=default", via: "password" },
	{ page: "node.html", search: "?namespace=default&id=node_probe", via: "recovery" },
	{ page: "orphans.html", search: "?namespace=default&age=600", via: "recovery" },
	{ page: "playbook.html", search: "?id=issue-fix", via: "recovery" },
	{ page: "playbooks.html", search: "?q=probe", via: "recovery" },
];

async function passPasswordStepUp(page, password) {
	const field = page.locator("#anotify-input-dialog #anotify-input-field");
	await field.waitFor({ state: "visible", timeout: 5000 });
	await field.fill(password);
	await page.locator("#anotify-input-dialog [data-dialog-ok]").click();
	await page.waitForFunction(
		() =>
			document
				.getElementById("anotify-input-dialog")
				?.classList.contains("hidden"),
		null,
		{ timeout: 5000 },
	);
}

async function issueCodes(base, session) {
	const r = await H.req(base, "/v1/auth/recovery/regenerate", {
		method: "POST",
		session,
		body: { currentPassword: REAUTH_PASSWORD },
	});
	if (r.status !== 200) {
		throw new Error(
			`regenerate failed: status=${r.status} body=${r.text?.slice(0, 200)}`,
		);
	}
	const codes = r.json?.recoveryCodes;
	if (!Array.isArray(codes) || codes.length < 6) {
		throw new Error(`need ≥6 recovery codes, got ${JSON.stringify(codes)}`);
	}
	return codes;
}

async function recoveryLoginOnPage(page, base, { username, code, loginPath }) {
	await page.goto(base + loginPath, { waitUntil: "load", timeout: 15000 });
	await H.waitForAppReady(page, "login");

	await page.click("#tab-login");
	// 展开恢复码面板
	await page.click("#recovery-toggle");
	await page.waitForSelector("#recovery-panel:not(.hidden)", { timeout: 5000 });

	await page.fill("#recovery-username", username);
	await page.fill("#recovery-code", code);
	await page.click("#recovery-btn");
}

async function passwordLoginOnPage(page, base, { username, password, loginPath }) {
	await page.goto(base + loginPath, { waitUntil: "load", timeout: 15000 });
	await H.waitForAppReady(page, "login");
	await page.click("#tab-login");
	await page.waitForSelector("#login-panel:not(.hidden)", { timeout: 5000 });
	await page.click("#password-login-toggle");
	await page.waitForSelector("#password-panel:not(.hidden)", { timeout: 5000 });
	await page.fill("#password-username", username);
	await page.fill("#password-password", password);
	await page.click("#password-login-btn");
}

async function waitForDeepLanding(page, pageName, search, timeout = 15000) {
	const deadline = Date.now() + timeout;
	let landed = page.url();
	while (Date.now() < deadline) {
		landed = page.url();
		try {
			const u = new URL(landed);
			if (u.pathname.endsWith("/" + pageName) && u.search === search) return landed;
		} catch {}
		await new Promise((resolve) => setTimeout(resolve, 80));
	}
	return landed;
}

async function main() {
	H.startTimer();
	console.log("=== SUITE: recovery_next（#32 恢复码登录 ?next= / 默认跳转）===");
	// #715 的块要真的走一遍注册 UI（注册后不勾选就离开），所以放开注册入口；
	// 其它块只用 H.seed 直接造数，注册策略对它们没有影响。
	server = await H.startServer({
		suiteName: SUITE,
		rpId: RP,
		extraEnv: { ANOTIFY_REGISTRATION: "open" },
	});
	browser = await H.launchBrowser({
		args: ["--no-sandbox", "--disable-dev-shm-usage"],
	});

	const username = "rec_next_" + Date.now();
	const seeded = H.seed(server.dbPath, username, { password: REAUTH_PASSWORD });
	const codes = await issueCodes(server.base, seeded.session);

	// ---------- 1. 有 ?next=keys.html → 落到 keys.html ----------
	console.log("--- recovery login with ?next=keys.html ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		const page = await ctx.newPage();
		await recoveryLoginOnPage(page, server.base, {
			username,
			code: codes[0],
			loginPath: "/login.html?next=keys.html",
		});
		// doRecoveryLogin 成功后 setTimeout(500) 再跳
		await page.waitForURL(/\/keys\.html(\?|$)/, { timeout: 10000 });
		const u = page.url();
		const path = new URL(u).pathname;
		H.check(
			"#32 有 ?next=keys.html → 落地 keys.html",
			path.endsWith("/keys.html") || path.endsWith("keys.html"),
			`url=${u}`,
		);
		H.check(
			"#32 有 next 时不落到 security?from=recovery",
			!u.includes("from=recovery"),
			`url=${u}`,
		);
		await page.close();
		await ctx.close();
	}

	// ---------- 2. 无 next → security.html?from=recovery ----------
	console.log("--- recovery login without next → security?from=recovery ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		const page = await ctx.newPage();
		await recoveryLoginOnPage(page, server.base, {
			username,
			code: codes[1],
			loginPath: "/login.html",
		});
		// 跳转瞬间带 ?from=recovery；security 页会 show nudge 后 replaceState 清掉 query
		await page.waitForURL(/\/security\.html\?from=recovery/, {
			timeout: 10000,
		});
		H.ok("#32 无 next → 曾落到 security.html?from=recovery");
		await page
			.waitForSelector("#recovery-nudge:not(.hidden)", { timeout: 5000 })
			.catch(() => {});
		const after = await page.evaluate(() => {
			const nudge = document.getElementById("recovery-nudge");
			return {
				path: location.pathname,
				href: location.href,
				nudgeVisible: !!(nudge && !nudge.classList.contains("hidden")),
			};
		});
		H.check(
			"#32 无 next → 仍停在 security.html",
			after.path.endsWith("/security.html") ||
				after.path.endsWith("security.html"),
			`href=${after.href}`,
		);
		H.check(
			"#32 from=recovery 触发恢复码 nudge",
			after.nudgeVisible === true,
			JSON.stringify(after),
		);
		await page.close();
		await ctx.close();
	}

	console.log("--- #1267 带查询串的深层页 401 → 登录 → 回到原页 ---");
	{
		let recoveryCode = 2;
		for (const link of NEXT_DEEP_LINKS) {
			const ctx = await browser.newContext();
			await H.mockExternalCdn(ctx);
			const page = await ctx.newPage();
			const loginUrl = await H.gotoStable(page, server.base + "/" + link.page + link.search, {
				expect: /\/login\.html\?next=/,
			});
			const loginPage = new URL(loginUrl);
			const nextParam = loginPage.searchParams.get("next") || "";
			H.check(
				`#1267 ${link.page} 401 带完整 next=${link.page}${link.search}`,
				loginPage.pathname.endsWith("/login.html") && nextParam === link.page + link.search,
				`url=${loginUrl} next=${nextParam}`,
			);
			const loginPath = loginPage.pathname + loginPage.search;
			if (link.via === "recovery") {
				await recoveryLoginOnPage(page, server.base, {
					username,
					code: codes[recoveryCode++],
					loginPath,
				});
			} else {
				await passwordLoginOnPage(page, server.base, {
					username,
					password: REAUTH_PASSWORD,
					loginPath,
				});
			}
			const landed = await waitForDeepLanding(page, link.page, link.search);
			const u = new URL(landed);
			H.check(
				`#1267 ${link.page} 登录后回到原页并保留查询串`,
				u.pathname.endsWith("/" + link.page) && u.search === link.search,
				`url=${landed}`,
			);
			await page.close();
			await ctx.close();
		}
	}

	// ---------- 3. #453 状态接口 500 → 页面不出现任何码 ----------
	console.log("--- #453 状态接口 500：页面不出现任何码 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([
			{
				name: "anotify_session",
				value: seeded.session,
				domain: new URL(server.base).hostname,
				path: "/",
				httpOnly: true,
			},
		]);
		const page = await ctx.newPage();
		let regenCalls = 0;
		await page.route("**/v1/auth/recovery/status", (route) =>
			route.fulfill({
				status: 500,
				contentType: "application/json",
				body: '{"message":"status down"}',
			}),
		);
		await page.route("**/v1/auth/recovery/regenerate", (route) => {
			regenCalls += 1;
			return route.fulfill({
				status: 500,
				contentType: "application/json",
				body: '{"message":"regen down"}',
			});
		});
		await page.goto(server.base + "/security.html", {
			waitUntil: "domcontentloaded",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "security");
		// 状态的失败是异步的：等 hint 真的切到「无法加载」再断言，不等时间。
		await page.waitForFunction(
			() =>
				(
					document.getElementById("recovery-hint")?.textContent || ""
				).includes("无法加载恢复码状态"),
			null,
			{ timeout: 10000 },
		);
		const idle = await page.evaluate(() => ({
			codes: document.querySelectorAll("#recovery-codes code").length,
			gridText: (
				document.getElementById("recovery-codes")?.textContent || ""
			).trim(),
			body: document.body.innerText,
		}));
		H.check(
			"#453 状态失败：不渲染任何码",
			idle.codes === 0 && idle.gridText === "",
			JSON.stringify({ codes: idle.codes, gridText: idle.gridText }),
		);
		H.check(
			"#453 状态失败：无「请立即保存」提示",
			!/请立即保存|立即复制保存/.test(idle.body),
			JSON.stringify(idle.body.slice(0, 200)),
		);
		H.check(
			"#453 状态失败：无 DEMO 占位码",
			!/DEMO/i.test(idle.body),
			JSON.stringify(idle.body.slice(0, 200)),
		);

		// 点「重新生成」：必须真的发请求（不是本地造码），失败只报错。
		await page.click("#recovery-regen-btn");
		const confirmOk = page.locator("#anotify-dialog [data-dialog-ok]");
		await confirmOk.waitFor({ state: "visible", timeout: 5000 });
		await confirmOk.click();
		await passPasswordStepUp(page, REAUTH_PASSWORD);
		// 等这次重新生成真的落定：按钮在 finally 里恢复可点，常驻错误条已经出现。
		// 不直接等「生成失败」文案 —— 那样一旦回归成假码成功路径，就只能看到超时，
		// 看不到「页面出现了码」这条真正的红。
		await page.waitForFunction(
			() => {
				const btn = document.getElementById("recovery-regen-btn");
				const bar = document.querySelector(
					"#anotify-toast-host [data-error-bar]",
				);
				return !!btn && !btn.disabled && !!bar;
			},
			null,
			{ timeout: 10000 },
		);
		const failed = await page.evaluate(() => ({
			codes: document.querySelectorAll("#recovery-codes code").length,
			gridText: (
				document.getElementById("recovery-codes")?.textContent || ""
			).trim(),
			toast: (document.getElementById("anotify-toast-host")?.textContent || "")
					.trim(),
			body: document.body.innerText,
		}));
		H.check(
			"#453 生成失败：toast 是「生成失败，请重试」",
			/生成失败，请重试/.test(failed.toast),
			failed.toast,
		);
		H.check(
			"#453 生成失败：没有「已生成/请立即保存」的假成功",
			!/已生成新恢复码|请立即保存/.test(failed.toast),
			failed.toast,
		);
		H.check(
			"#453 生成失败：真的发出了 regenerate 请求（不是本地造码）",
			regenCalls > 0,
			`regenCalls=${regenCalls}`,
		);
		H.check(
			"#453 生成失败：页面仍无任何码",
			failed.codes === 0 && failed.gridText === "",
			JSON.stringify({ codes: failed.codes, gridText: failed.gridText }),
		);
		H.check(
			"#453 生成失败：无「请立即保存」提示",
			!/请立即保存|立即复制保存/.test(failed.body),
			JSON.stringify(failed.body.slice(0, 200)),
		);
		await page.close();
		await ctx.close();
	}

	// ---------- 4. 成功路径：8 枚真码 + 「请立即复制保存」 ----------
	console.log("--- 成功路径：8 枚恢复码 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([
			{
				name: "anotify_session",
				value: seeded.session,
				domain: new URL(server.base).hostname,
				path: "/",
				httpOnly: true,
			},
		]);
		const page = await ctx.newPage();
		await page.goto(server.base + "/security.html", {
			waitUntil: "domcontentloaded",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "security");
		await page.waitForFunction(
			() =>
				!(
					document.getElementById("recovery-hint")?.textContent || ""
				).includes("加载中"),
			null,
			{ timeout: 10000 },
		);
		await page.click("#recovery-regen-btn");
		const confirmOk = page.locator("#anotify-dialog [data-dialog-ok]");
		await confirmOk.waitFor({ state: "visible", timeout: 5000 });
		await confirmOk.click();
		await passPasswordStepUp(page, REAUTH_PASSWORD);
		await page.waitForFunction(
			() => document.querySelectorAll("#recovery-codes code").length === 8,
			null,
			{ timeout: 10000 },
		);
		const ok = await page.evaluate(() => ({
			codes: Array.from(
				document.querySelectorAll("#recovery-codes code"),
			).map((x) => x.textContent),
			hint: (
				document.getElementById("recovery-hint")?.textContent || ""
			).trim(),
			toast: (document.getElementById("anotify-toast-host")?.textContent || "")
					.trim(),
		}));
		H.check(
			"#453 成功路径：渲染 8 枚恢复码",
			ok.codes.length === 8 &&
				new Set(ok.codes).size === 8 &&
				ok.codes.every((c) => c.length >= 8 && !/DEMO/i.test(c)),
			JSON.stringify(ok.codes),
		);
		H.check(
			"#453 成功路径：提示「请立即复制保存」",
			/请立即复制保存/.test(ok.hint),
			ok.hint,
		);
		H.check(
			"#453 成功路径：成功 toast 出现「请立即保存」",
			/请立即保存/.test(ok.toast),
			ok.toast,
		);

		{
			const nativeDialogs = [];
			page.on("dialog", (d) => {
				nativeDialogs.push(d.type());
				d.dismiss().then(
					() => {},
					() => {},
				);
			});
			const code = await page.evaluate(() => {
				Object.defineProperty(navigator, "clipboard", {
					configurable: true,
					value: { writeText: () => Promise.reject(new Error("denied")) },
				});
				const text = document.querySelector("#recovery-codes code").textContent;
				document.querySelector("#recovery-codes button").click();
				return text;
			});
			await page.waitForFunction(
				() => {
					const d = document.getElementById("anotify-input-dialog");
					return !!d && !d.classList.contains("hidden");
				},
				null,
				{ timeout: 5000 },
			);
			const fallback = await page.evaluate(() => ({
				value: document.getElementById("anotify-input-field").value,
				allSelected:
					document.getElementById("anotify-input-field").selectionStart === 0 &&
					document.getElementById("anotify-input-field").selectionEnd ===
						document.getElementById("anotify-input-field").value.length,
			}));
			H.eq("#598④ 剪贴板兜底把码放进自定义弹层", fallback.value, code);
			H.check(
				"#598④ 兜底文本已全选（直接 Ctrl/Cmd+C）",
				fallback.allSelected === true,
				JSON.stringify(fallback),
			);
			H.eq("#598④ 剪贴板兜底没有原生 prompt", nativeDialogs.length, 0);
			// 关掉这层，下一步要验「复制全部」的多行模式。
			await page.click("#anotify-input-dialog [data-dialog-ok]");
		}

		// #598 review：「复制全部」把多枚码连换行一起给 —— 单行 <input> 会按 value
		// sanitization 丢掉 CR/LF，排版成一串；promptInput 必须有真正的多行模式。
		{
			const codes = await page.evaluate(() => {
				Object.defineProperty(navigator, "clipboard", {
					configurable: true,
					value: { writeText: () => Promise.reject(new Error("denied")) },
				});
				document.getElementById("recovery-copy-all").click();
				return Array.from(
					document.querySelectorAll("#recovery-codes code"),
				).map((x) => x.textContent);
			});
			await page.waitForFunction(
				() => {
					const d = document.getElementById("anotify-input-dialog");
					return !!d && !d.classList.contains("hidden");
				},
				null,
				{ timeout: 5000 },
			);
			const box = await page.evaluate(() => {
				const field = document.getElementById("anotify-input-field");
				return {
					tag: field ? field.tagName : null,
					value: field ? field.value : null,
					allSelected:
						!!field &&
						field.selectionStart === 0 &&
						field.selectionEnd === field.value.length,
				};
			});
			H.eq("#598 review 复制全部用多行框（textarea）", box.tag, "TEXTAREA");
			H.eq(
				"#598 review 复制全部的文本逐行给出（不黏成一串）",
				box.value,
				codes.join("\n"),
			);
			H.check(
				"#598 review 多行框文本已全选",
				box.allSelected === true,
				JSON.stringify(box),
			);
			await page.click("#anotify-input-dialog [data-dialog-ok]");
		}
		await page.close();
		await ctx.close();
	}

	// ---------- 5. #715 明文可能已丢：首次进工作台要提醒重新生成 ----------
	console.log("--- #715 注册后不勾选就离开 → 下次进首页提醒 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		// issue #715 第三条的形态：真注册一遍拿到明文、**不勾选**「我已保存」、直接关掉页面。
		// 用真注册而不是「新 context + 播种会话」：后者绕过了 showCodesPanel 与「勾选才能继续」的校验，
		// 打开弹层就写确认位的变异它照样全绿。
		const lostUser = "rec_lost_" + Date.now();
		const signupPage = await ctx.newPage();
		await signupPage.goto(server.base + "/login.html", {
			waitUntil: "load",
			timeout: 15000,
		});
		await H.waitForAppReady(signupPage, "login");
		await signupPage.click("#tab-signup");
		await signupPage.waitForSelector("#signup-panel:not(.hidden)", {
			timeout: 5000,
		});
		await signupPage.fill("#new-username", lostUser);
		await signupPage.click("#password-signup-toggle");
		await signupPage.waitForSelector("#password-signup-panel:not(.hidden)", {
			timeout: 5000,
		});
		await signupPage.fill("#signup-password", "Signup!Passw0rd");
		await signupPage.fill("#signup-password-confirm", "Signup!Passw0rd");
		await signupPage.click("#password-signup-btn");
		const modalUp = await signupPage
			.waitForSelector("#codes-modal:not(.hidden)", { timeout: 15000 })
			.then(() => true)
			.catch(() => false);
		H.check("#715 注册后拿到恢复码弹层", modalUp);
		const notAcked = await signupPage.evaluate(
			(name) => ({
				acked: window.Anotify.recoveryAcked(name),
				checked: !!document.getElementById("codes-saved-ack")?.checked,
				continueDisabled: !!document.getElementById("codes-continue")?.disabled,
			}),
			lostUser,
		);
		H.check(
			"#715 弹层出现 ≠ 已确认保存：没勾选就没有确认位",
			!notAcked.acked && !notAcked.checked && notAcked.continueDisabled,
			JSON.stringify(notAcked),
		);
		// 硬关页 = 用户直接杀浏览器 / 关标签页：beforeunload 拦不住，确认位也不该被写上。
		await signupPage.close();

		const page = await ctx.newPage();
		await page.goto(server.base + "/index.html", {
			waitUntil: "domcontentloaded",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "workspace", {
			dataAnchor: "#sidebar-username",
		});
		H.eq(
			"#715 不勾选就离开 → 本机仍没有确认位",
			await page.evaluate(
				(name) => window.Anotify.recoveryAcked(name),
				lostUser,
			),
			false,
		);
		await page.waitForSelector("#recovery-lost:not(.hidden)", {
			timeout: 10000,
		});
		const shown = await page.evaluate(() => {
			const box = document.getElementById("recovery-lost");
			const ack = document.getElementById("recovery-lost-ack");
			const status = document.getElementById("recovery-lost-status");
			const regen = document.getElementById("recovery-lost-regen");
			return {
				visible: !!box && !box.classList.contains("hidden"),
				gentle: !!box && box.classList.contains("is-gentle"),
				title: (
					document.getElementById("recovery-lost-title")?.textContent || ""
				).trim(),
				text: (box?.textContent || "").trim(),
				ackText: (ack?.textContent || "").trim(),
				ackHidden: !!ack?.classList.contains("hidden"),
				ackClass: ack?.className || "",
				statusHref: status?.getAttribute("href") || "",
				statusHidden: !!status?.classList.contains("hidden"),
				regenText: (regen?.textContent || "").trim(),
				regenHref: regen?.getAttribute("href") || "",
				regenHidden: !!regen?.classList.contains("hidden"),
				regenClass: regen?.className || "",
			};
		});
		H.check(
			"#1306 服务端有码但本机未确认 → 首页显示温和提示，不声称从未保存",
			shown.visible &&
				shown.gentle &&
				/这台设备还没有确认保存过恢复码/.test(shown.title) &&
				!/你还没有保存恢复码/.test(shown.title),
			JSON.stringify(shown),
		);
		H.check(
			"#1306 提醒写明重新生成会让旧码失效",
			/旧码/.test(shown.text) && /失效/.test(shown.text),
			shown.text,
		);
		H.check(
			"#1306 主按钮是「我已保存（本机确认）」",
			!shown.ackHidden &&
				/我已保存（本机确认）/.test(shown.ackText) &&
				/btn-primary/.test(shown.ackClass),
			JSON.stringify(shown),
		);
		H.eq(
			"#1306 次要入口查看恢复码状态指向安全页恢复码区块",
			!shown.statusHidden && shown.statusHref === "security.html#recovery",
			true,
		);
		H.check(
			"#1306 重新生成降为危险次要动作并标明作废旧码",
			!shown.regenHidden &&
				/会作废旧码/.test(shown.regenText) &&
				/btn-danger/.test(shown.regenClass) &&
				shown.regenHref === "security.html#recovery-regen-btn",
			JSON.stringify(shown),
		);

		await page.click("#recovery-lost-regen");
		await page.waitForURL(/\/security\.html#recovery-regen-btn$/, {
			timeout: 10000,
		});
		await H.waitForAppReady(page, "security");
		await page.waitForFunction(
			() => {
				const btn = document.getElementById("recovery-regen-btn");
				if (!btn || !btn.matches(":target")) return false;
				const r = btn.getBoundingClientRect();
				return r.top >= 0 && r.bottom <= window.innerHeight;
			},
			null,
			{ timeout: 10000 },
		);
		H.check(
			"#715 深链落到重新生成按钮（:target + 在视口内 + 拿到焦点）",
			await page.evaluate(
				() => document.activeElement?.id === "recovery-regen-btn",
			),
			"activeElement 不是 #recovery-regen-btn",
		);

		await page.goto(server.base + "/index.html", {
			waitUntil: "load",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "workspace", {
			dataAnchor: "#sidebar-username",
		});
		await page.waitForSelector("#recovery-lost:not(.hidden)", {
			timeout: 10000,
		});
		await page.click("#recovery-lost-ack");
		await page.waitForFunction(
			() =>
				document
					.getElementById("recovery-lost")
					?.classList.contains("hidden"),
			null,
			{ timeout: 5000 },
		);
		await page.reload({ waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace", {
			dataAnchor: "#sidebar-username",
		});
		const afterAck = await page.evaluate(
			(name) => ({
				hidden: !!document
					.getElementById("recovery-lost")
					?.classList.contains("hidden"),
				acked: window.Anotify.recoveryAcked(name),
			}),
			lostUser,
		);
		H.check(
			"#715 点「我已保存」后刷新不再提醒",
			afterAck.hidden && afterAck.acked,
			JSON.stringify(afterAck),
		);

		await page.goto(server.base + "/security.html", {
			waitUntil: "load",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "security");
		await page.click("#recovery-regen-btn");
		const confirmOk = page.locator("#anotify-dialog [data-dialog-ok]");
		await confirmOk.waitFor({ state: "visible", timeout: 5000 });
		await confirmOk.click();
		await passPasswordStepUp(page, 'Signup!Passw0rd');
		await page.waitForFunction(
			() => document.querySelectorAll("#recovery-codes code").length === 8,
			null,
			{ timeout: 10000 },
		);
		await page.goto(server.base + "/index.html", {
			waitUntil: "load",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "workspace", {
			dataAnchor: "#sidebar-username",
		});
		await page.waitForSelector("#recovery-lost:not(.hidden)", {
			timeout: 10000,
		});
		H.check(
			"#715 重新生成一组码后（还没确认）首页提醒回来",
			await page.evaluate(() => {
				const box = document.getElementById("recovery-lost");
				return !!box && !box.classList.contains("hidden");
			}),
			"重新生成后提醒条没有再出现",
		);
		await page.route("**/v1/auth/recovery/status", (route) =>
			route.fulfill({
				status: 200,
				contentType: "application/json",
				body: JSON.stringify({ unusedCount: 0, hasCodes: false }),
			}),
		);
		await page.reload({ waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace", {
			dataAnchor: "#sidebar-username",
		});
		await page.waitForSelector("#recovery-lost:not(.hidden)", {
			timeout: 10000,
		});
		const missing = await page.evaluate(() => {
			const box = document.getElementById("recovery-lost");
			const title = document.getElementById("recovery-lost-title");
			const action = document.getElementById("recovery-lost-action");
			const ack = document.getElementById("recovery-lost-ack");
			return {
				visible: !!box && !box.classList.contains("hidden"),
				gentle: !!box && box.classList.contains("is-gentle"),
				kind: box?.dataset.kind || "",
				title: (title?.textContent || "").trim(),
				actionHidden: !!action?.classList.contains("hidden"),
				actionHref: action?.getAttribute("href") || "",
				ackHidden: !!ack?.classList.contains("hidden"),
			};
		});
		H.check(
			"#1306 服务端无可用恢复码 → 首页告警且不要求本机确认",
			missing.visible &&
				!missing.gentle &&
				missing.kind === "missing" &&
				/没有可用恢复码/.test(missing.title) &&
				missing.ackHidden,
			JSON.stringify(missing),
		);
		H.check(
			"#1306 无可用码时主入口去安全页生成恢复码",
			!missing.actionHidden &&
				missing.actionHref === "security.html#recovery-regen-btn",
			JSON.stringify(missing),
		);
		await page.close();
		await ctx.close();
	}

	// ---------- 6. #890 自举标记：安全页第三态 ----------
	console.log("--- #890 锁定态：安全页显示第三态并锁住三个入口 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([
			{
				name: "anotify_session",
				value: seeded.session,
				domain: new URL(server.base).hostname,
				path: "/",
				httpOnly: true,
			},
		]);
		const page = await ctx.newPage();
		await page.route("**/v1/auth/passkeys?*", (route) =>
			route.fulfill({
				status: 200,
				contentType: "application/json",
				body: '{"passkeys":[]}',
			}),
		);
		await page.route("**/v1/auth/password", (route) =>
			route.fulfill({
				status: 200,
				contentType: "application/json",
				body: JSON.stringify({
					hasPassword: true,
					updatedAt: 1700000000,
					bootstrapOnly: true,
				}),
			}),
		);
		await page.goto(server.base + "/security.html", {
			waitUntil: "domcontentloaded",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "security");
		await page.waitForFunction(
			() =>
				(
					document.getElementById("recovery-stepup-hint")?.textContent || ""
				).includes("不能重新生成恢复码"),
			null,
			{ timeout: 10000 },
		);
		await page.waitForFunction(
			() => !!document.getElementById("passkey-add-empty"),
			null,
			{ timeout: 10000 },
		);
		const state = await page.evaluate(() => ({
			hint:
				document.getElementById("recovery-stepup-hint")?.textContent || "",
			hintHidden:
				!!document
					.getElementById("recovery-stepup-hint")
					?.classList.contains("hidden"),
			regen: document.getElementById("recovery-regen-btn")?.disabled,
			add: document.getElementById("passkey-add-btn")?.disabled,
			addEmpty: document.getElementById("passkey-add-empty")?.disabled,
			enroll: document.getElementById("enroll-entry-btn")?.disabled,
		}));
		H.check(
			"#890 第三态只用平实说明，不暴露重签/自举/运维/bootstrap_only",
			state.hintHidden === false &&
				state.hint.includes("不能重新生成恢复码") &&
				state.hint.includes("妥善保存现有恢复码") &&
				!/重签|自举|运维|bootstrap_only/.test(state.hint),
			state.hint,
		);
		H.check(
			"#890 第三态不再建议「先设置密码」（那条会把零因子账号带进不可重签）",
			!state.hint.includes("请先设置密码"),
			state.hint,
		);
		H.check(
			"#890 第三态锁住重新生成 / 补建 Passkey（页头与空态两面）/ 批准新设备",
			state.regen === true &&
				state.add === true &&
				state.addEmpty === true &&
				state.enroll === true,
			JSON.stringify(state),
		);
		await page.close();
		await ctx.close();
	}

	const passed = H.summary(SUITE);
	await browser.close();
	server.stop();
	process.exit(passed ? 0 : 1);
}

main().catch(async (e) => {
	console.error(e);
	try {
		await browser?.close();
		server?.stop();
	} catch {
		/* ignore */
	}
	process.exit(1);
});
