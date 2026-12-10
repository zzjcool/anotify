#!/usr/bin/env node
// 命名空间列表纯逻辑单测（#631 review）：清理目标不猜、无 label 不回落、范围自愈不只看内存 scope。
import { readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import test from "node:test";
import assert from "node:assert/strict";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const MODULE_PATH = "web/namespace-list.js";
const MODULE_SRC = readFileSync(path.join(ROOT, MODULE_PATH), "utf8");

const plain = (value) => JSON.parse(JSON.stringify(value));

function load(src = MODULE_SRC) {
	const ctx = vm.createContext({ console, JSON, Object, Array, String, Number, RegExp });
	vm.runInContext("globalThis.window = globalThis;", ctx);
	vm.runInContext(src, ctx, { filename: MODULE_PATH });
	const api = ctx.window && ctx.window.AnotifyNamespaceList;
	assert.ok(api, "namespace-list.js 必须挂载 window.AnotifyNamespaceList");
	return api;
}

const DICT = {
	"namespaces.v4.col_capabilities": "能力",
	"namespaces.v4.col_sources": "源",
	"namespaces.v4.delete_blocked_unreaped": "还有 {n} 个任务没收尾、{m} 个占用记录没清",
	"namespaces.v4.delete_blocked_retained": "别的命名空间还在引用这里的对象",
	"namespaces.v4.delete_blocked_unknown": "服务端还报告了未列出的依赖项",
	"namespaces.v4.delete_blocked_generic": "命名空间里还有依赖项，删除被拒绝。",
	"namespaces.v4.stale": "这个命名空间刚在别处被改过。",
	"common.request_failed": "请求失败",
};
const t = (key, vars) => {
	const text = key in DICT ? DICT[key] : key;
	if (!vars || typeof vars !== "object") return text;
	return text.replace(/\{(\w+)\}/g, (m, name) => (name in vars ? String(vars[name]) : m));
};
const cause = (message) => ({ reason: "Conflict", field: "blocking", message });

test("blockersOf：label=count 逐条翻成「本地化列名 + 数量」，顺序不变", () => {
	const { blockersOf } = load();
	const out = plain(blockersOf([cause("capabilities=2"), cause("sources=1"), cause("tasks=4")], t));
	assert.deepEqual(out.map((x) => x.label), ["capabilities", "sources", "tasks"]);
	assert.deepEqual(out.map((x) => x.text), ["能力 2", "源 1", "tasks 4"]);
	assert.equal(out[2].label, "tasks", "locale 缺 col_tasks 时保留原始 label，不编造文案");
});

test("blockersOf：force 守卫的两条英文句子翻成本地化人话（数字不丢）", () => {
	const { blockersOf } = load();
	const out = plain(blockersOf([
		cause("unreaped executions=2, busy/unknown namespace ledger=1; cancel/abandon and wait for reliable process-group reap before force"),
		cause("retained references owned by another namespace; force cannot destroy them"),
	], t));
	assert.deepEqual(out.map((x) => x.text), ["还有 2 个任务没收尾、1 个占用记录没清", "别的命名空间还在引用这里的对象"]);
	assert.deepEqual(out.map((x) => x.label), ["", ""]);
});

test("blockersOf：认不出的句子不把英文原文塞进正文（原文留在 raw/title 排障）", () => {
	const { blockersOf } = load();
	const out = plain(blockersOf([cause("something odd happened")], t));
	assert.deepEqual(out, [{ label: "", text: "服务端还报告了未列出的依赖项", raw: "something odd happened" }]);
	assert.deepEqual(plain(blockersOf([], t)), []);
	assert.deepEqual(plain(blockersOf([cause(""), null], t)), [], "空消息/空 cause 不占一行");
});

test("cleanupTarget：按阻塞项挑真实清理页；全认不出就不给目标（不回落 sources.html）", () => {
	const { cleanupTarget } = load();
	assert.equal(cleanupTarget([{ label: "capabilities" }]), "capabilities.html");
	assert.equal(cleanupTarget([{ label: "unknown" }, { label: "sources" }]), "sources.html", "跳过认不出的，取第一个有目标的");
	assert.equal(cleanupTarget([{ label: "tasks" }]), "", "任务列表只在 node.html（需要 ?id=），不能从列表页直接送过去");
	assert.equal(cleanupTarget([{ label: "deployments" }]), "", "部署列表同上（#node-deployments）");
	assert.equal(cleanupTarget([{ label: "" }, { label: "weird" }]), "", "认不出目标时宁可不出按钮");
	assert.equal(cleanupTarget([]), "");
});

test("cleanupTarget：映射里的每个目标页都真的存在（死目标回归）", () => {
	const { CLEANUP_PAGE } = load();
	const pages = new Set(readdirSync(path.join(ROOT, "web-src/pages")).filter((f) => f.endsWith(".html")));
	const targets = plain(CLEANUP_PAGE);
	for (const [label, page] of Object.entries(targets)) {
		assert.ok(pages.has(page), `${label} → ${page} 不存在（清理按钮会落到 404）`);
	}
	assert.equal("tasks" in targets, false, "events.html 没有任务列表，tasks/deployments 不该有清理目标");
});

test("nextScope：优先 default，其次剩下的第一个，删空了给空串", () => {
	const { nextScope } = load();
	assert.equal(nextScope(["team-a", "default"], "team-a"), "default");
	assert.equal(nextScope(["team-a", "team-b"], "team-a"), "team-b");
	assert.equal(nextScope(["team-a"], "team-a"), "");
	assert.equal(nextScope(["default", "team-a"], "team-b"), "default", "删的不是列表里的名字时仍给出稳定范围");
	assert.equal(nextScope(null, "x"), "");
});

test("errorText：已知 reason 翻人话，未知只给通用失败（原文进 data-reason）", () => {
	const { errorText } = load();
	assert.equal(errorText({ reason: "resource_version_conflict" }, t), DICT["namespaces.v4.stale"]);
	assert.equal(errorText({ reason: "Conflict" }, t), DICT["namespaces.v4.delete_blocked_generic"]);
	assert.equal(errorText({ reason: "boom", message: "raw english" }, t), DICT["common.request_failed"]);
	assert.equal(errorText(null, t), DICT["common.request_failed"]);
});

test("页面接线：删除失败走 NL.errorText（页面里没有裸 errText）", () => {
	const page = readFileSync(path.join(ROOT, "web-src/pages/namespaces.html"), "utf8");
	const script = page.slice(page.indexOf('{{define "script"}}'));
	assert.doesNotMatch(script, /(?<![.\w])errText\s*\(/, "namespaces.html 不得调用页内不存在的 errText（#631 第二轮重构删掉了页内定义）");
	assert.match(script, /A\.toast\(NL\.errorText\(e, A\.t\), 'error'\)/, "删除失败必须用共享 errorText 翻出 stale 文案");
});

/* 变异点按函数边界定位，不按源码缩进/空行：格式化一次就会让精确匹配假红（#631 review）。 */
function mutateCleanupFallback(src) {
	const start = src.indexOf("function cleanupTarget(");
	const end = src.indexOf("function nextScope(", start);
	assert.ok(start >= 0 && end > start, "变异锚点必须命中 cleanupTarget 的函数体");
	const body = src.slice(start, end);
	const mutated = body.replace("return '';", "return 'sources.html';");
	assert.notEqual(mutated, body, "变异点必须真的命中 cleanupTarget 的兜底 return");
	return src.slice(0, start) + mutated + src.slice(end);
}

test("变异自证：把「不猜目标」改回 sources.html 兜底，全认不出的用例必须变红", () => {
	const mutated = mutateCleanupFallback(MODULE_SRC);
	assert.equal(load(mutated).cleanupTarget([{ label: "" }]), "sources.html");
	assert.notEqual(load().cleanupTarget([{ label: "" }]), "sources.html", "原实现不许回落");
});
