#!/usr/bin/env node
import { test } from "node:test";
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { gotoStable } from "./lib/harness.mjs";
import { gotoGuarded, gotoPage } from "./fixtures/f3/f3-ui-helper.mjs";

const SUITE_DIR = path.join(path.dirname(fileURLToPath(import.meta.url)), "suites");
const FIXTURE_DIR = path.join(path.dirname(fileURLToPath(import.meta.url)), "fixtures");

const interrupted = (url, other) =>
	new Error(`page.goto: Navigation to "${url}" is interrupted by another navigation to "${other}"`);

function makePage(plan = {}) {
	const calls = [];
	const loads = [];
	const later = [];
	let current = plan.url || "http://localhost/index.html";
	let ticks = 0;
	let seq = 0;
	const settle = () => {
		while (later.length && ticks >= later[0].at) current = later.shift().to;
	};
	const page = {
		calls,
		loads,
		navigate: (to) => {
			current = to;
		},
		url: () => {
			ticks++;
			settle();
			return plan.drift ? `${current}?tick=${ticks}` : current;
		},
		waitForLoadState: async (state, opts) => {
			loads.push({ state, opts, seq: ++seq });
			if (plan.onLoad) plan.onLoad(page, loads.length);
			return "complete";
		},
		waitForFunction: async () => null,
		waitForTimeout: async () => {},
		waitForURL: async () => {
			if (plan.waitForUrlError) throw plan.waitForUrlError;
			return current;
		},
		evaluate: async () => (typeof plan.readyState === "function" ? plan.readyState(ticks) : plan.readyState || "complete"),
		goto: async (target, opts) => {
			calls.push({ target, opts, seq: ++seq });
			const steps = plan.steps || [];
			const step = steps[Math.min(calls.length - 1, steps.length - 1)] || {};
			if (step.to) {
				if (step.after) later.push({ to: step.to, at: ticks + step.after });
				else current = step.to;
			}
			if (step.thenTo) later.push({ to: step.thenTo, at: ticks + (step.thenAfter || 1) });
			if (step.error) throw step.error;
			return null;
		},
	};
	return page;
}

test("[#1215] 「is interrupted by another navigation」（文案里没有 ERR_ABORTED）→ 等页面自己落定后返回", async () => {
	const to = "http://localhost/login.html?next=index.html";
	const page = makePage({
		steps: [
			{
				to,
				after: 1,
				error: interrupted("http://localhost/login.html", to),
			},
		],
	});
	const landed = await gotoStable(page, "http://localhost/login.html", { settleMs: 3000, quietMs: 20 });
	assert.equal(landed, to);
	assert.equal(page.calls.length, 1, "被页面自己的跳转打断后不许盲目再抢一次导航（会把 ?next= 丢掉）");
	assert.equal(page.calls[0].opts.waitUntil, "domcontentloaded");
	assert.equal(page.loads[0].state, "load", "goto 前必须等上一个文档 load 收尾（否则会把它 abort 掉）");
	assert.ok(page.loads[0].seq < page.calls[0].seq, "等 load 必须发生在 goto 之前");
});

test("[#1215] net::ERR_ABORTED 仍然容忍（#1184 的既有行为不回退）", async () => {
	const page = makePage({
		url: "http://localhost/index.html",
		steps: [
			{
				to: "http://localhost/login.html",
				error: new Error("page.goto: net::ERR_ABORTED at http://localhost/login.html"),
			},
		],
	});
	const landed = await gotoStable(page, "http://localhost/login.html", { settleMs: 3000, quietMs: 20 });
	assert.equal(landed, "http://localhost/login.html");
	assert.equal(page.calls.length, 1);
});

test("[#1215] 其它导航失败照常抛，不重试也不吞", async () => {
	const boom = new Error("page.goto: net::ERR_CONNECTION_REFUSED at http://localhost:7250/login.html");
	const page = makePage({ steps: [{ error: boom }] });
	await assert.rejects(() => gotoStable(page, "http://localhost/login.html", { settleMs: 3000, quietMs: 20 }), /ERR_CONNECTION_REFUSED/);
	assert.equal(page.calls.length, 1);
});

test("[#1215] 打断后落到别的页面 → 重试 goto 并返回目标页", async () => {
	const page = makePage({
		steps: [
			{
				to: "http://localhost/other.html",
				error: interrupted("http://localhost/login.html", "http://localhost/other.html"),
			},
			{ to: "http://localhost/login.html" },
		],
	});
	const landed = await gotoStable(page, "http://localhost/login.html", { settleMs: 3000, quietMs: 20 });
	assert.equal(landed, "http://localhost/login.html");
	assert.equal(page.calls.length, 2);
});

test("[#1215] goto 成功但落定在别的文档（页面自己的 401 守卫赢了）→ 不算成功，重试后返回目标", async () => {
	const page = makePage({
		steps: [
			{
				to: "http://localhost/login.html",
				thenTo: "http://localhost/other.html",
				thenAfter: 2,
			},
			{ to: "http://localhost/login.html" },
		],
	});
	const landed = await gotoStable(page, "http://localhost/login.html", { settleMs: 3000, quietMs: 20 });
	assert.equal(landed, "http://localhost/login.html");
	assert.equal(page.calls.length, 2, "成功分支也必须校验落点，落点不是目标就要重试");
	assert.equal(page.loads.length, 2, "落点不是目标要立刻重试，不能再白等一次 load 才回头");
});

test("[#1215] goto 成功、落定在目标，随后在 load 收尾期间又被跳走 → 不算成功，重试后返回目标", async () => {
	const page = makePage({
		steps: [{ to: "http://localhost/login.html" }, { to: "http://localhost/login.html" }],
		onLoad: (p, n) => {
			if (p.calls.length === 1 && n === 2) p.navigate("http://localhost/other.html");
		},
	});
	const landed = await gotoStable(page, "http://localhost/login.html", { settleMs: 3000, quietMs: 20 });
	assert.equal(landed, "http://localhost/login.html");
	assert.equal(page.calls.length, 2, "落定后还要在等 load 之后再读一次 URL，被改写就重试");
});

test("[#1215] goto 成功后又换了地址（同文档带 ?next=）→ 返回静默后落定的地址，不是过渡地址", async () => {
	const page = makePage({
		steps: [
			{
				to: "http://localhost/login.html",
				thenTo: "http://localhost/login.html?next=index.html",
				thenAfter: 2,
			},
		],
	});
	const landed = await gotoStable(page, "http://localhost/login.html", { settleMs: 3000, quietMs: 100 });
	assert.equal(landed, "http://localhost/login.html?next=index.html");
	assert.equal(page.calls.length, 1);
});

test("[#1215] 每次都打断且落点不对 → 有界抛出，保留原始导航错误", async () => {
	const page = makePage({
		steps: [
			{
				to: "http://localhost/other.html",
				error: interrupted("http://localhost/login.html", "http://localhost/other.html"),
			},
		],
	});
	await assert.rejects(
		() => gotoStable(page, "http://localhost/login.html", { attempts: 3, settleMs: 3000, quietMs: 20 }),
		/is interrupted by another navigation/,
	);
	assert.equal(page.calls.length, 3, "重试次数必须是 attempts，不是无限");
});

test("[#1215] 文档一直在 loading（URL 对但没落定）→ 不算成功，到预算收手并抛出", async () => {
	const page = makePage({
		readyState: () => "loading",
		steps: [{ to: "http://localhost/login.html" }],
	});
	await assert.rejects(
		() => gotoStable(page, "http://localhost/login.html", { attempts: 3, settleMs: 400, quietMs: 20 }),
		/400ms 预算内没有落定到 http:\/\/localhost\/login\.html/,
	);
	assert.ok(page.calls.length >= 1);
});

test("[#1215] 打断后 URL 停在导航前（页面自己没动）→ 只等一个静默窗口就重试，不白烧满预算", async () => {
	const page = makePage({
		url: "http://localhost/index.html",
		steps: [
			{ error: interrupted("http://localhost/login.html", "http://localhost/index.html") },
			{ to: "http://localhost/login.html" },
		],
	});
	const started = Date.now();
	const landed = await gotoStable(page, "http://localhost/login.html", { settleMs: 4000, quietMs: 100 });
	const elapsed = Date.now() - started;
	assert.equal(landed, "http://localhost/login.html");
	assert.equal(page.calls.length, 2);
	assert.ok(elapsed < 1500, `URL 没动时不该白等满 settleMs：${elapsed}ms`);
});

test("[#1215] 页面一直不稳定（URL 每轮都变）→ 到期限收手，不死循环也不空转重试", async () => {
	const page = makePage({
		drift: true,
		steps: [{ error: interrupted("http://localhost/login.html", "http://localhost/other.html") }],
	});
	const started = Date.now();
	await assert.rejects(
		() => gotoStable(page, "http://localhost/login.html", { attempts: 2, settleMs: 300, quietMs: 50 }),
		/is interrupted by another navigation/,
	);
	const elapsed = Date.now() - started;
	assert.ok(elapsed < 300 + 1000, `超出 settleMs 预算：${elapsed}ms`);
	assert.equal(page.calls.length, 1, "预算已被第一轮耗尽，不许再起一次裸 goto");
});

test("[#1215] 预算口径：goto 与等 load 都在 settleMs 之内（不再各自吃 Playwright 的 30s 默认）", async () => {
	const page = makePage({
		steps: [{ to: "http://localhost/login.html" }],
	});
	const settleMs = 3000;
	await gotoStable(page, "http://localhost/login.html", { settleMs, quietMs: 20 });
	assert.ok(page.calls.length >= 1);
	for (const call of page.calls) {
		assert.ok(call.opts.timeout > 0 && call.opts.timeout <= settleMs, `goto 超时越界：${call.opts.timeout}`);
	}
	for (const load of page.loads) {
		assert.ok(load.opts.timeout > 0 && load.opts.timeout <= settleMs, `waitForLoadState 超时越界：${load.opts.timeout}`);
	}
});

test("[#1215] evaluate 迟迟不返回（导航没 commit）→ 到 settleMs 收手，不被它拖过预算", async () => {
	const page = makePage({
		readyState: () => new Promise((r) => setTimeout(() => r("complete"), 3000).unref()),
		steps: [{ to: "http://localhost/login.html" }],
	});
	const started = Date.now();
	await assert.rejects(
		() => gotoStable(page, "http://localhost/login.html", { attempts: 2, settleMs: 300, quietMs: 20 }),
		/300ms 预算内没有落定到 http:\/\/localhost\/login\.html/,
	);
	const elapsed = Date.now() - started;
	assert.ok(elapsed < 300 + 500, `evaluate 没有超时兜底，越过了 settleMs 预算：${elapsed}ms`);
});

const racePage = () =>
	makePage({
		url: "http://localhost/index.html",
		waitForUrlError: interrupted("http://localhost/login.html", "http://localhost/login.html?next=index.html"),
		steps: [
			{
				to: "http://localhost/login.html?next=index.html",
				after: 1,
				thenTo: "http://localhost/login.html?next=keys.html",
				thenAfter: 2,
				error: interrupted("http://localhost/index.html", "http://localhost/login.html?next=index.html"),
			},
		],
	});

const legacyWaitLogin = async (page) => {
	try {
		await page.waitForURL("**/login.html**", { waitUntil: "domcontentloaded" });
	} catch (error) {
		if (!/ERR_ABORTED/.test(String(error))) throw error;
		await page.waitForURL("**/login.html**", { waitUntil: "domcontentloaded" });
	}
};

test("[#1217] expect 换判据：落点不是入参 URL（guest 401 自跳）也算成功，且不重抢导航", async () => {
	const page = racePage();
	const landed = await gotoGuarded(page, "http://localhost/index.html");
	assert.equal(landed, "http://localhost/login.html?next=keys.html");
	assert.equal(page.calls.length, 1, "页面自己跳到 login.html 就算落定（重抢一次导航会把 ?next= 丢掉）");
	assert.equal(page.loads[0].state, "load", "打断容忍与 gotoStable 共用：goto 前仍等上一个文档 load 收尾");
});

test("[#1217] expect 落点始终没出现 → 有界抛出并报出期望落点，不死等也不无限重抢", async () => {
	const page = makePage({ url: "http://localhost/index.html", steps: [{ to: "http://localhost/other.html" }] });
	const started = Date.now();
	await assert.rejects(
		() => gotoGuarded(page, "http://localhost/index.html", { settleMs: 400, quietMs: 20 }),
		/400ms 预算内没有落定到 .*login/,
	);
	assert.equal(page.calls.length, 1, "落点已稳在另一份文档时，只花完这一轮预算，不靠重抢碰运气");
	assert.ok(Date.now() - started < 400 + 500, "预算必须真住在 settleMs 里");
});

test("[#1217] expect 模式不吞真实导航失败（连接被拒照常抛，不等到落点）", async () => {
	const page = makePage({ steps: [{ error: new Error("page.goto: net::ERR_CONNECTION_REFUSED at http://localhost/index.html") }] });
	await assert.rejects(() => gotoGuarded(page, "http://localhost/index.html", { settleMs: 8000, quietMs: 20 }), /ERR_CONNECTION_REFUSED/);
	assert.equal(page.calls.length, 1);
});

test("[#1217] fixtures 的 401 竞态：旧 helper（赌一次 waitForURL、只认 ERR_ABORTED）必红，gotoGuarded 绿", async () => {
	const legacy = makePage({
		url: "http://localhost/index.html",
		waitForUrlError: interrupted("http://localhost/login.html", "http://localhost/login.html?next=index.html"),
		steps: [{ to: "http://localhost/login.html?next=index.html" }],
	});
	await legacy.goto("http://localhost/index.html", { waitUntil: "domcontentloaded" });
	await assert.rejects(
		() => legacyWaitLogin(legacy),
		/is interrupted by another navigation/,
		"旧 helper 的 catch 只认 ERR_ABORTED，而 Playwright 报的是 interrupted by another navigation",
	);
	const landed = await gotoGuarded(racePage(), "http://localhost/index.html");
	assert.equal(landed, "http://localhost/login.html?next=keys.html", "同一竞态下 gotoGuarded 取静默后的最终落点");
});

test("[#1217] f3-ui-helper.gotoPage 的 guest 守卫视图停在 login.html，不因 401 自跳打断而抛", async () => {
	const page = racePage();
	const d = { base: "http://localhost", mock: false, page, archive: async () => {}, report: { errors: [] } };
	await gotoPage(d, "index", {}, "zh-CN", { guest: true });
	assert.equal(new URL(page.url()).pathname, "/login.html");
	assert.equal(page.calls.length, 1);
	assert.equal(page.calls[0].target, "http://localhost/index.html?namespace=default", "guard 入口仍去自己声明的地址，只是落点判据换了");
});

function walkMjs(dir) {
	const out = [];
	for (const entry of readdirSync(dir, { withFileTypes: true })) {
		const full = path.join(dir, entry.name);
		if (entry.isDirectory()) out.push(...walkMjs(full));
		else if (entry.name.endsWith(".mjs")) out.push(full);
	}
	return out;
}

test("[#1217] 接线：fixtures 里不再自带打断判据，三处 guest 守卫导航改走 gotoGuarded", () => {
	const files = walkMjs(FIXTURE_DIR);
	assert.ok(files.length >= 30, `固件目录只解析到 ${files.length} 个 .mjs，判据可能已失明`);
	const source = new Map(files.map((f) => [f, readFileSync(f, "utf8")]));
	const basenames = (list) => list.map((f) => path.basename(f));
	const narrow = files.filter((f) =>
		/\/(?:[^/\n\\]|\\.)*(?:ERR_ABORTED|is interrupted by another navigation)(?:[^/\n\\]|\\.)*\/\.test\(/.test(source.get(f)),
	);
	assert.deepEqual(basenames(narrow), [], "固件自己写打断判据（#1215 的错误文案里没有 ERR_ABORTED）");
	const betOnOneNavigation = files.filter((f) => /waitForURL\([^)]*login\.html/.test(source.get(f)));
	assert.deepEqual(basenames(betOnOneNavigation), [], "401 落点不许再赌一次 waitForURL 导航事件（并发 401 会打断它）");
	const helper = source.get(path.join(FIXTURE_DIR, "f3", "f3-ui-helper.mjs"));
	assert.match(helper, /gotoStable\(page, url, \{ expect: LOGIN_LANDED/, "gotoGuarded 必须把落点判据交给 gotoStable 的 expect，而不是另写一份打断重试");
	assert.match(helper, /if \(guest && page !== "login"\) await gotoGuarded\(d\.page, target\)/, "gotoPage 的 guest 守卫分支必须走 gotoGuarded");
	for (const name of ["f3-cases.mjs", "f3-ui-cases.mjs"]) {
		assert.match(source.get(path.join(FIXTURE_DIR, "f3", name)), /gotoGuarded\(/, name + " 的 guest 守卫导航没有走 gotoGuarded");
	}
});

test("[#1215] 接线：scripts/e2e/suites/ 下不再自带「只认 ERR_ABORTED」的 goto 重试，改走 H.gotoStable", () => {
	const files = readdirSync(SUITE_DIR).filter((f) => f.endsWith(".mjs"));
	assert.ok(files.length >= 20, `套件目录只解析到 ${files.length} 个文件，判据可能已失明`);
	const source = new Map(files.map((f) => [f, readFileSync(path.join(SUITE_DIR, f), "utf8")]));
	const narrow = files.filter((f) => source.get(f).includes("ERR_ABORTED") && /\bgoto\s*\(/.test(source.get(f)));
	assert.deepEqual(narrow, [], "仍有套件把 ERR_ABORTED 当成 goto 的重试判据（#1215 的错误文案里没有它）");
	const wired = files.filter((f) => source.get(f).includes("H.gotoStable("));
	assert.ok(wired.length >= 1, "没有任何套件使用 H.gotoStable —— 修复没有接线");
});
