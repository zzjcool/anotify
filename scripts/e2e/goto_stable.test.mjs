#!/usr/bin/env node
import { test } from "node:test";
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { gotoStable } from "./lib/harness.mjs";

const SUITE_DIR = path.join(path.dirname(fileURLToPath(import.meta.url)), "suites");

const interrupted = (url, other) =>
	new Error(`page.goto: Navigation to "${url}" is interrupted by another navigation to "${other}"`);

function makePage(plan = {}) {
	const calls = [];
	let current = plan.url || "http://localhost/index.html";
	let ticks = 0;
	const later = [];
	const settle = () => {
		while (later.length && ticks >= later[0].at) current = later.shift().to;
	};
	return {
		calls,
		url: () => {
			ticks++;
			settle();
			return plan.drift ? `${current}?tick=${ticks}` : current;
		},
		waitForLoadState: async () => "complete",
		evaluate: async () => plan.readyState || "complete",
		goto: async (target, opts) => {
			calls.push({ target, opts });
			const steps = plan.steps || [];
			const step = steps[Math.min(calls.length - 1, steps.length - 1)] || {};
			if (step.to) {
				if (step.commitsAfter) later.push({ to: step.to, at: ticks + step.commitsAfter });
				else current = step.to;
			}
			if (step.error) throw step.error;
			return null;
		},
	};
}

test("[#1215] 「is interrupted by another navigation」（文案里没有 ERR_ABORTED）→ 等页面自己落定后返回", async () => {
	const to = "http://localhost/login.html?next=index.html";
	const page = makePage({
		steps: [
			{
				to,
				commitsAfter: 3,
				error: interrupted("http://localhost/login.html", to),
			},
		],
	});
	const landed = await gotoStable(page, "http://localhost/login.html", { settleMs: 3000, quietMs: 20 });
	assert.equal(landed, to);
	assert.equal(page.calls.length, 1, "被页面自己的跳转打断后不许盲目再抢一次导航（会把 ?next= 丢掉）");
	assert.equal(page.calls[0].opts.waitUntil, "domcontentloaded");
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
		() => gotoStable(page, "http://localhost/login.html", { attempts: 3, settleMs: 200, quietMs: 20 }),
		/is interrupted by another navigation/,
	);
	assert.equal(page.calls.length, 3, "重试次数必须是 attempts，不是无限");
});

test("[#1215] 页面一直不稳定（URL 每轮都变）→ 到期限收手，不死循环", async () => {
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
	assert.ok(elapsed < 5000, `超出有界等待：${elapsed}ms`);
	assert.equal(page.calls.length, 2);
});

test("[#1215] 接线：套件不再自带「只认 ERR_ABORTED」的 goto 重试，改走 H.gotoStable", () => {
	const files = readdirSync(SUITE_DIR).filter((f) => f.endsWith(".mjs"));
	assert.ok(files.length >= 20, `套件目录只解析到 ${files.length} 个文件，判据可能已失明`);
	const source = new Map(files.map((f) => [f, readFileSync(path.join(SUITE_DIR, f), "utf8")]));
	const narrow = files.filter((f) => source.get(f).includes("ERR_ABORTED"));
	assert.deepEqual(narrow, [], "仍有套件用 ERR_ABORTED 当唯一的重试判据（#1215 的错误文案里没有它）");
	const wired = files.filter((f) => source.get(f).includes("H.gotoStable("));
	assert.ok(wired.length >= 1, "没有任何套件使用 H.gotoStable —— 修复没有接线");
});
