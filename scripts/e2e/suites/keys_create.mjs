#!/usr/bin/env node
import { chromium } from "playwright-core";
import * as H from "../lib/harness.mjs";

const RP = "localhost";
const SUITE = "keys_create";

let server, browser;

async function openKeysPage(ctx, base) {
	const page = await ctx.newPage();
	await page.goto(base + "/keys.html", { waitUntil: "load", timeout: 15000 });
	await H.waitForAppReady(page, "keys");
	await page.waitForSelector("#btn-create", { timeout: 10000 });
	return page;
}

async function serverKeysNamed(base, session, name) {
	const r = await H.req(base, "/v1/keys?limit=100", { session });
	const keys = Array.isArray(r.json?.keys) ? r.json.keys : [];
	return { all: keys, named: keys.filter((k) => k.name === name) };
}

async function rowsNamed(page, name) {
	return page.evaluate(
		(n) =>
			[...document.querySelectorAll("#keys-body tr")].filter((tr) =>
				(tr.textContent || "").includes(n),
			).length,
		name,
	);
}

async function main() {
	H.startTimer();
	console.log("=== SUITE: keys_create（#616 双击生成 / 列表一致性）===");
	server = await H.startServer({ suiteName: SUITE, rpId: RP });
	browser = await chromium.launch({
		channel: "chrome",
		headless: true,
		args: ["--no-sandbox", "--disable-dev-shm-usage"],
	});

	const seeded = H.seed(server.dbPath, "keys616_" + Date.now());
	const cookie = {
		name: "anotify_session",
		value: seeded.session,
		domain: new URL(server.base).hostname,
		path: "/",
		httpOnly: true,
	};

	console.log("--- #616 双击「生成」只允许 1 个 POST ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([cookie]);
		const page = await openKeysPage(ctx, server.base);
		const name = "c4-dbl-" + Date.now();
		let posts = 0;
		const postErrors = [];
		page.on("request", (req) => {
			if (req.method() === "POST" && /\/v1\/keys(\?|$)/.test(req.url()))
				posts += 1;
		});
		page.on("pageerror", (e) => postErrors.push(String(e)));

		const before = await serverKeysNamed(server.base, seeded.session, name);
		H.eq(`#616 前置：服务端尚无 ${name}`, before.named.length, 0);

		await page.locator("#btn-create").click();
		await page.waitForSelector("#create-step-1:not(.hidden)", {
			timeout: 5000,
		});
		await page.locator("#new-key-name").fill(name);
		await page.locator("#create-submit").dblclick();
		await page.waitForSelector("#create-step-2:not(.hidden)", {
			timeout: 15000,
		});
		await page.waitForLoadState("networkidle", { timeout: 15000 });
		H.eq(`#616 一次双击只发出 1 个 POST /v1/keys`, posts, 1);

		const plaintext = await page.locator("#new-key-value").innerText();
		H.check(
			`#616 弹层展示了明文（可复制的那把）`,
			typeof plaintext === "string" && plaintext.trim().length > 10,
			JSON.stringify(plaintext?.slice(0, 12)),
		);

		const after = await serverKeysNamed(server.base, seeded.session, name);
		H.eq(`#616 服务端同名称只有 1 把 Key`, after.named.length, 1);

		await page.locator("#create-done").click();
		await page.waitForFunction(
			(n) =>
				[...document.querySelectorAll("#keys-body tr")].some((tr) =>
					(tr.textContent || "").includes(n),
				),
			name,
			{ timeout: 10000 },
		);
		const rendered = await rowsNamed(page, name);
		const truth = await serverKeysNamed(server.base, seeded.session, name);
		H.eq(`#616 列表里该名称只有 1 行（不是本地插一条）`, rendered, 1);
		H.eq(
			`#616 列表行数与 GET /v1/keys 一致`,
			rendered,
			truth.named.length,
		);
		H.check(
			`#616 全程无 pageerror`,
			postErrors.length === 0,
			postErrors.join(" | "),
		);
		await page.close();
		await ctx.close();
	}

	console.log("--- #969 复制失败：按钮报失败 + 1px 兜底节点全选，关弹层清明文 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([cookie]);
		const page = await openKeysPage(ctx, server.base);
		const name = "c4-copy-" + Date.now();
		await page.locator("#btn-create").click();
		await page.locator("#new-key-name").fill(name);
		await page.locator("#create-submit").click();
		await page.waitForSelector("#create-step-2:not(.hidden)", {
			timeout: 15000,
		});
		await page.waitForLoadState("networkidle", { timeout: 15000 });
		const plaintext = await page.locator("#new-key-value").innerText();
		await page.evaluate(() => {
			Object.defineProperty(navigator, "clipboard", {
				configurable: true,
				value: { writeText: () => Promise.reject(new Error("denied")) },
			});
		});
		await page.locator("#new-key-copy").click();
		await page.waitForFunction(
			() => !!document.getElementById("copy-fallback-text"),
			null,
			{ timeout: 5000 },
		);
		const failed = await page.evaluate(() => {
			const box = document.getElementById("copy-fallback-text");
			const btn = document.getElementById("new-key-copy");
			return {
				label: btn ? btn.textContent : null,
				text: box ? box.textContent : null,
				selected: window.getSelection().toString(),
			};
		});
		H.check(
			"#969 写剪贴板被拒 → 按钮文案报失败（可见反馈）",
			/复制失败/.test(failed.label || ""),
			JSON.stringify(failed.label),
		);
		H.eq("#969 失败兜底把 Key 明文交给 #copy-fallback-text", failed.text, plaintext);
		H.eq("#969 兜底节点已全选（直接 Ctrl/Cmd+C）", failed.selected, plaintext);
		await page.locator("#create-done").click();
		const swept = await page.evaluate(() => ({
			box: !!document.getElementById("copy-fallback-text"),
			plain: document.getElementById("new-key-value")?.textContent || "",
		}));
		H.check(
			"#969 关弹层后一次性明文不留 DOM（含兜底节点）",
			swept.box === false && swept.plain === "",
			JSON.stringify(swept),
		);
		await page.close();
		await ctx.close();
	}

	console.log("--- #616 请求进行中：按钮 disabled + 生成中… ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([cookie]);
		const page = await openKeysPage(ctx, server.base);
		const name = "c4-inflight-" + Date.now();
		let release;
		const gate = new Promise((resolve) => {
			release = resolve;
		});
		let posts = 0;
		await page.route("**/v1/keys", async (route) => {
			if (route.request().method() !== "POST") return route.continue();
			posts += 1;
			await gate;
			return route.continue();
		});

		await page.locator("#btn-create").click();
		await page.locator("#new-key-name").fill(name);
		const issued = page.waitForRequest(
			(req) =>
				req.method() === "POST" && /\/v1\/keys(\?|$)/.test(req.url()),
			{ timeout: 10000 },
		);
		await page.locator("#create-submit").click();
		await issued;
		const busy = await page.evaluate(() => {
			const btn = document.getElementById("create-submit");
			return { disabled: btn?.disabled, label: btn?.textContent || "" };
		});
		H.check(`#616 进行中 #create-submit 为 disabled`, busy.disabled === true, JSON.stringify(busy));
		H.check(
			`#616 进行中文案切成「生成中…」`,
			/生成中/.test(busy.label),
			busy.label,
		);
		await page.locator("#create-submit").dispatchEvent("click");
		await page.locator("#create-submit").dispatchEvent("click");

		release();
		await page.waitForSelector("#create-step-2:not(.hidden)", {
			timeout: 15000,
		});
		await page.waitForLoadState("networkidle", { timeout: 15000 });
		H.eq(`#616 进行中的额外点击不再发 POST`, posts, 1);
		const created = await serverKeysNamed(server.base, seeded.session, name);
		H.eq(`#616 服务端同名称只有 1 把 Key`, created.named.length, 1);
		await page.close();
		await ctx.close();
	}

	console.log("--- #616 接口失败：按钮恢复可点 + 错误可见 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([cookie]);
		const page = await openKeysPage(ctx, server.base);
		const name = "c4-fail-" + Date.now();
		let posts = 0;
		await page.route("**/v1/keys", (route) => {
			if (route.request().method() !== "POST") return route.continue();
			posts += 1;
			return route.fulfill({
				status: 500,
				contentType: "application/json",
				body: '{"message":"boom-616"}',
			});
		});

		await page.locator("#btn-create").click();
		await page.locator("#new-key-name").fill(name);
		await page.locator("#create-submit").click();
		await page.waitForFunction(
			() =>
				(document.getElementById("create-error")?.textContent || "").includes(
					"boom-616",
				),
			null,
			{ timeout: 15000 },
		);
		const state = await page.evaluate(() => {
			const btn = document.getElementById("create-submit");
			const err = document.getElementById("create-error");
			return {
				disabled: btn?.disabled,
				label: btn?.textContent || "",
				errHidden: err?.classList.contains("hidden"),
				errText: err?.textContent || "",
				step1: !document
					.getElementById("create-step-1")
					?.classList.contains("hidden"),
			};
		});
		H.check(`#616 失败后按钮恢复可点`, state.disabled === false, JSON.stringify(state));
		H.check(
			`#616 失败后文案还原（不是「生成中…」）`,
			!/生成中/.test(state.label) && state.label.trim().length > 0,
			state.label,
		);
		H.check(
			`#616 失败原因显示在 #create-error`,
			state.errHidden === false && state.errText.includes("boom-616"),
			state.errText,
		);
		H.check(`#616 失败后仍停在第一步（可改名称重试）`, state.step1 === true, JSON.stringify(state));
		H.eq(`#616 失败只发 1 个 POST`, posts, 1);
		await page.close();
		await ctx.close();
	}

	console.log("--- #616 完成时重新拉取 GET /v1/keys ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([cookie]);
		const page = await openKeysPage(ctx, server.base);
		const name = "c4-refetch-" + Date.now();
		const elsewhere = "c4-elsewhere-" + Date.now();

		await page.locator("#btn-create").click();
		await page.locator("#new-key-name").fill(name);
		await page.locator("#create-submit").click();
		await page.waitForSelector("#create-step-2:not(.hidden)", {
			timeout: 15000,
		});
		const other = await H.req(server.base, "/v1/keys", {
			method: "POST",
			session: seeded.session,
			body: { name: elsewhere, scopes: ["notify:send"] },
		});
		H.eq(`#616 别处创建的 Key 成功（造数）`, other.status, 200);

		await page.locator("#create-done").click();
		await page.waitForFunction(
			(n) =>
				[...document.querySelectorAll("#keys-body tr")].some((tr) =>
					(tr.textContent || "").includes(n),
				),
			elsewhere,
			{ timeout: 10000 },
		);
		H.ok(`#616 完成时重新拉取（别处创建的那把也出现在列表里）`);
		const rendered = await rowsNamed(page, elsewhere);
		H.eq(`#616 别处创建的那把只渲染 1 行`, rendered, 1);
		await page.close();
		await ctx.close();
	}

	console.log("--- #598 名称必填：空名称不发 POST /v1/keys ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([cookie]);
		const page = await openKeysPage(ctx, server.base);
		const pageErrors = [];
		page.on("pageerror", (e) => pageErrors.push(String(e)));
		let posts = 0;
		page.on("request", (req) => {
			if (req.method() === "POST" && /\/v1\/keys(\?|$)/.test(req.url()))
				posts += 1;
		});

		await page.locator("#btn-create").click();
		await page.waitForSelector("#create-step-1:not(.hidden)", { timeout: 5000 });
		await page.locator("#create-submit").click();
		await page.waitForFunction(
			() =>
				!document.getElementById("create-error")?.classList.contains("hidden"),
			null,
			{ timeout: 5000 },
		);
		const state = await page.evaluate(() => ({
			errText: document.getElementById("create-error")?.textContent || "",
			step1: !document
				.getElementById("create-step-1")
				?.classList.contains("hidden"),
			nameRequired: document.getElementById("new-key-name")?.required === true,
		}));
		H.check(
			"#598 空名称时 #create-error 显示行内错误",
			state.errText.trim().length > 0,
			state.errText,
		);
		H.check("#598 空名称仍停在第一步", state.step1 === true, JSON.stringify(state));
		H.check("#598 名称输入框标了 required", state.nameRequired === true, JSON.stringify(state));
		H.eq("#598 空名称 0 个 POST /v1/keys", posts, 0);

		await page.locator("#new-key-name").fill("c598-name-" + Date.now());
		const errHidden = await page.evaluate(() =>
			document.getElementById("create-error").classList.contains("hidden"),
		);
		H.check("#598 输入名称后行内错误消失", errHidden === true, String(errHidden));
		H.check("#598 全程无 pageerror", pageErrors.length === 0, pageErrors.join(" | "));
		await page.close();
		await ctx.close();
	}

	console.log("--- #598 第 2 步 Esc / 遮罩要二次确认（明文只有这一次） ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await ctx.addCookies([cookie]);
		const page = await openKeysPage(ctx, server.base);
		const name = "c598-esc-" + Date.now();
		await page.locator("#btn-create").click();
		await page.locator("#new-key-name").fill(name);
		await page.locator("#create-submit").click();
		await page.waitForSelector("#create-step-2:not(.hidden)", { timeout: 15000 });
		const plaintext = await page.locator("#new-key-value").innerText();
		H.check(
			"#598 前置：第 2 步已展示明文",
			typeof plaintext === "string" && plaintext.trim().length > 10,
			String(plaintext).slice(0, 12),
		);

		await page.keyboard.press("Escape");
		await page.waitForSelector("#anotify-dialog:not(.hidden)", { timeout: 5000 });
		const afterEsc = await page.evaluate(() => ({
			modalHidden: document
				.getElementById("create-modal")
				.classList.contains("hidden"),
			step2: !document
				.getElementById("create-step-2")
				.classList.contains("hidden"),
			value: document.getElementById("new-key-value").textContent || "",
		}));
		H.check(
			"#598 第 2 步按 Esc 后 #create-modal 仍可见（先问一句）",
			afterEsc.modalHidden === false,
			JSON.stringify(afterEsc),
		);
		H.check("#598 第 2 步按 Esc 明文仍在", afterEsc.value.length > 10, String(afterEsc.value).slice(0, 12));

		await page.locator("#anotify-dialog [data-dialog-cancel]").click();
		await page.waitForFunction(
			() => document.getElementById("anotify-dialog")?.classList.contains("hidden"),
			null,
			{ timeout: 5000 },
		);
		const afterCancel = await page.evaluate(() => ({
			modalHidden: document
				.getElementById("create-modal")
				.classList.contains("hidden"),
			value: document.getElementById("new-key-value").textContent || "",
		}));
		H.check(
			"#598 确认层点「留在这里」：弹层与明文都还在",
			afterCancel.modalHidden === false && afterCancel.value.length > 10,
			JSON.stringify(afterCancel),
		);

		await page.mouse.click(5, 5);
		await page.waitForSelector("#anotify-dialog:not(.hidden)", { timeout: 5000 });
		await page.locator("#anotify-dialog [data-dialog-cancel]").click();
		await page.waitForFunction(
			() => document.getElementById("anotify-dialog")?.classList.contains("hidden"),
			null,
			{ timeout: 5000 },
		);
		H.check(
			"#598 点遮罩也会先确认（#create-modal 仍可见）",
			(await page.evaluate(() =>
				document.getElementById("create-modal").classList.contains("hidden"),
			)) === false,
		);

		// 确认已保存 → 关闭，列表里出现刚建的那把
		await page.keyboard.press("Escape");
		await page.waitForSelector("#anotify-dialog:not(.hidden)", { timeout: 5000 });
		await page.locator("#anotify-dialog [data-dialog-ok]").click();
		await page.waitForFunction(
			() => document.getElementById("create-modal")?.classList.contains("hidden"),
			null,
			{ timeout: 5000 },
		);
		await page.waitForFunction(
			(n) =>
				[...document.querySelectorAll("#keys-body tr")].some((tr) =>
					(tr.textContent || "").includes(n),
				),
			name,
			{ timeout: 10000 },
		);
		const truth = await serverKeysNamed(server.base, seeded.session, name);
		H.eq("#598 确认后关闭：服务端确实有这把 Key", truth.named.length, 1);
		H.ok("#598 确认后关闭：列表按服务端重拉，能看见刚建的那把");
		await page.close();
		await ctx.close();
	}

	console.log("--- #598② 服务端也拒绝空名称（脚本/CLI 不走页面校验） ---");
	{
		const r = await H.req(server.base, "/v1/keys", {
			method: "POST",
			session: seeded.session,
			body: { name: "   ", scopes: ["notify:send"] },
		});
		H.eq("#598② 全空白名称 POST /v1/keys → 400", r.status, 400);
		const after = await H.req(server.base, "/v1/keys?limit=100", {
			session: seeded.session,
		});
		const keys = Array.isArray(after.json?.keys) ? after.json.keys : [];
		H.check(
			"#598② 列表里没有空名称的 Key",
			keys.every((k) => (k.name || "").trim() !== ""),
			keys.map((k) => k.name).join(","),
		);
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
	} finally {
		process.exit(1);
	}
});
