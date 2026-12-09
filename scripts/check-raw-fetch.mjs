#!/usr/bin/env node
import { promises as fs } from "node:fs";
import path from "node:path";

import { inlineScriptBlocks, lineOf, tokenize } from "./check-config-writes.mjs";
import { runsAsMain } from "./lib/direct-run.mjs";

/**
 * spec-doc: 本文件是「页面不得自己调 fetch，且短别名 `A` 必须在本块绑定」这条检查自己的规格说明 —— 判据、例外面与 --self-test 夹具都写在本文件里，它描述的是本文件实现的检查。
 * Anotify · 页面裸 fetch 守卫（#938）
 * 拦的事故
 *   `web/partials.js` 的 `A.api` 已经收口了全套传输语义：会话门闩（#592）、**首个** 401
 *   才跳登录页的去抖（`loginRedirecting`，并发 401 重复写 `location.href` 会让浏览器反复
 *   取消/重启同一个导航 = `net::ERR_ABORTED`）、`Status{message,reason,code,details}` 拆解、
 *   `X-Request-Id` 落成 `err.requestId`（#378/#806）、204/205 与空体、非 JSON 体。
 *   可页面里仍保留着各自的 `fetch(`，keys / security / admin 还自建了 `fetchApi` /
 *   `fetchApiResult` 包装：同一份 500 在两页给两种文案（一个有 requestId 可复制、一个没有），
 *   release 页的 401 绕过去抖 —— 没有运行期报错，只能在静态面上锁死。
 * 判据（复用 check-config-writes 的扫描器，不另造一份）
 *   ① 扫描面：`web-src/pages/*.html` + `web-src/layouts/*.html` 的内联 `<script>` 块，加上
 *      它们用 `<script src>` 引的本地脚本（`/x.js` → `web/x.js`；`/vendor/` 与 `partials.js`
 *      不在面内 —— 前者第三方，后者就是传输实现本身；布局的 `{{.Lang}}` 占位符跳过）。
 *      注释与字符串内容在代码视图里已被抹空 ——
 *      `// fetch(url)`、`"fetch(url)"` 不算调用，模板字符串 `${…}` 里的表达式仍参与判据。
 *   ② 违规形态：代码视图里任何 `fetch(` 调用点，含 `window.fetch(` / `self.fetch(` / `x.fetch(`
 *      —— 成员形态同样是绕过 `A.api` 的直接传输；`prefetch(` / `myFetch(` / `fetchApi(` 不判。
 *   ③ 例外只有一个且是**能力**不是文件名单：要裸 Response 就用 `A.api(url, { raw: true })`
 *      （读 `text()`/`blob()`/响应头，或按状态码分支：release 的 YAML、message 的附件、
 *      security 的 WebAuthn / enroll 的 409/403），失败时 `A.errorFrom(res)` 折回同形状
 *      错误 —— 页面里不该再有第二种传输实现。
 *   ④ 解析失败（字符串/块注释没闭合）⇒ 退出码 2，不静默跳过；判据解析出错时「绿」
 *      与「没检查」同形。
 *   ⑤ 短别名 `A` 必须在**同一块**里有绑定（`const A = Anotify` / `A =` / `window.A =`）。
 *      页面第一段 script 只解构了 `const { api, t, el } = Anotify;`，在里面写 `A.api(`
 *      是 ReferenceError —— 它被动作自己的 `catch` 吞掉，用户看到的是「网络错误」、
 *      请求根本没发出去，没有日志线索（#1011 review 实测）。这是 `fetch(` 判据看不见的一类。
 *   ⑥ 反假绿下限：页面数 / 内联 script 块数 / `.api(` 调用点数 / `<script src>` 本地文件数
 *      各带下限（少一个都红）；目录读不到也退 2。`web/partials.js` 里的 `fetch(` 必须仍在，
 *      否则「页面里没有裸 fetch」也可能只是连实现都被删了。
 *   ⑦ 共享实现只有一份（#969）：页面的代码视图里出现 `navigator.clipboard` 或
 *      `function toast(` ⇒ 判红 —— 剪贴板走 `A.copyText`（#611 的非安全上下文兜底），
 *      提示走 `A.toast`（错误落常驻 errorBar，#378）。
 * 变异口径（--self-test 里每条都自证过）
 *   红：`await fetch(url)` / `fetch(url, init)` / `window.fetch(url)` / `self.fetch(url)` /
 *       模板表达式与另一个 script 块里的 `fetch(url)` / `<script src>` 脚本里的 `fetch(url)` /
 *       `navigator.clipboard` / `function toast(` / 块内 `A.api(` 而没有 `A` 绑定。
 *   绿：`await A.api(url)`（块内有 `const A = window.Anotify`）/ `A.api(url, { raw: true })` /
 *       注释里的 `// fetch(url)` / 块注释与字符串里的 `fetch(url)` /
 *       `prefetch(url)` `myFetch(url)` `fetchApi(url)` / `<script src>` 块本身；
 *       每条绿用例断言 `.api(` 或 script 块计数非空（证明扫描面非空）。
 * 用法
 *   node scripts/check-raw-fetch.mjs [--src=web-src] [--self-test]
 * @guard scripts/check-raw-fetch.mjs#page-bare-fetch
 */
export const RULE = {
	BARE_FETCH: "page-bare-fetch",
	UNBOUND_ALIAS: "page-transport-alias-unbound",
	UNTERMINATED: "parse-unterminated-literal",
	NO_PAGES: "no-pages-scanned",
	NO_SCRIPTS: "no-script-blocks",
	NO_API_CALLS: "no-api-call-sites",
	NO_SCRIPT_SRC: "no-script-src-files",
	NO_TRANSPORT: "no-transport-implementation",
	PAGE_CLIPBOARD: "page-bare-clipboard",
	PAGE_LOCAL_TOAST: "page-local-toast",
};

export const FLOORS = { pages: 24, scripts: 25, apiCalls: 60, scriptSrc: 6 };

const FETCH_CALL = /(?<![\w$])fetch\s*\(/g;
const API_CALL = /\.api\s*\(/g;
const ALIAS_MEMBER = /(?<![\w$.])A\s*\./g;
const ALIAS_BOUND = /(?:(?:const|let|var)\s+A\s*=|(?<![\w$.])A\s*=|(?:window|globalThis|self)\.A\s*=)(?![=>])/;
const BARE_CLIPBOARD = /(?<![\w$.])navigator\s*\.\s*clipboard\b/g;
const LOCAL_TOAST = /(?<![\w$.])function\s+toast\s*\(/g;

const SCRIPT_SRC_URL = /<script\b([^>]*)>/gi;
const SRC_ATTR = /\bsrc\s*=\s*["']([^"']+)["']/i;
const SCRIPT_SRC_SKIP = /^\/(?:vendor\/|partials\.js$)/;

/** 页面用 `<script src>` 引的本地脚本（站内绝对路径，第三方与 partials.js 除外）。 */
export function localScriptSrcs(html) {
	const out = [];
	for (const m of html.matchAll(SCRIPT_SRC_URL)) {
		const src = SRC_ATTR.exec(m[1] ?? "");
		if (!src) continue;
		const url = src[1];
		if (!url.startsWith("/") || url.startsWith("//")) continue;
		const clean = url.split(/[?#]/)[0];
		if (SCRIPT_SRC_SKIP.test(clean)) continue;
		out.push(clean);
	}
	return out;
}

function scanSharedImpl(name, text, view, at) {
	const out = [];
	for (const m of view.code.matchAll(BARE_CLIPBOARD)) {
		out.push({
			file: name,
			line: lineOf(text, at + m.index),
			rule: RULE.PAGE_CLIPBOARD,
			call: view.raw.slice(m.index, m.index + 60).replace(/\s+/g, " "),
		});
	}
	for (const m of view.code.matchAll(LOCAL_TOAST)) {
		out.push({
			file: name,
			line: lineOf(text, at + m.index),
			rule: RULE.PAGE_LOCAL_TOAST,
			call: view.raw.slice(m.index, m.index + 60).replace(/\s+/g, " "),
		});
	}
	return out;
}

/** 扫一个页面外的本地脚本（`web/x.js`）：判据与内联块相同。 */
export function scanScriptText(name, text) {
	const view = tokenize(text);
	const errors = view.errors.map((e) => ({
		file: name,
		rule: RULE.UNTERMINATED,
		line: lineOf(text, e.offset),
		message: e.message,
	}));
	const violations = scanSharedImpl(name, text, view, 0);
	for (const m of view.code.matchAll(FETCH_CALL)) {
		const call = view.raw.slice(m.index, m.index + 120).replace(/\s+/g, " ");
		violations.push({
			file: name,
			line: lineOf(text, m.index),
			rule: RULE.BARE_FETCH,
			call: call.length > 100 ? `${call.slice(0, 97)}…` : call,
		});
	}
	return { violations, errors };
}

export function scanPageHtml(name, html) {
	const violations = [];
	const errors = [];
	const { blocks, skipped } = inlineScriptBlocks(html);
	let apiCalls = 0;
	for (const block of blocks) {
		const view = tokenize(block.src);
		for (const e of view.errors) {
			errors.push({
				file: name,
				rule: RULE.UNTERMINATED,
				line: lineOf(html, block.at + e.offset),
				message: e.message,
			});
		}
		for (const m of view.code.matchAll(FETCH_CALL)) {
			const call = view.raw.slice(m.index, m.index + 120).replace(/\s+/g, " ");
			violations.push({
				file: name,
				line: lineOf(html, block.at + m.index),
				rule: RULE.BARE_FETCH,
				call: call.length > 100 ? `${call.slice(0, 97)}…` : call,
			});
		}
		const aliasUses = [...view.code.matchAll(ALIAS_MEMBER)];
		if (aliasUses.length && !ALIAS_BOUND.test(view.code)) {
			for (const m of aliasUses) {
				const call = view.raw.slice(m.index, m.index + 60).replace(/\s+/g, " ");
				violations.push({
					file: name,
					line: lineOf(html, block.at + m.index),
					rule: RULE.UNBOUND_ALIAS,
					call: call.length > 100 ? `${call.slice(0, 97)}…` : call,
				});
			}
		}
		violations.push(...scanSharedImpl(name, html, view, block.at));
		apiCalls += [...view.code.matchAll(API_CALL)].length;
	}
	return {
		violations,
		errors,
		stats: { scripts: blocks.length, skipped, apiCalls, srcs: localScriptSrcs(html) },
	};
}

export function judgeFloors(counts, floors = FLOORS) {
	const out = [];
	const push = (rule, label, have, want) =>
		out.push({ rule, message: `${label} ${have}（下限 ${want}）—— 扫描面是空的，「绿」与「没检查」同形` });
	if (counts.pages < floors.pages) push(RULE.NO_PAGES, "页面文件数", counts.pages, floors.pages);
	if (counts.scripts < floors.scripts) push(RULE.NO_SCRIPTS, "内联 script 块数", counts.scripts, floors.scripts);
	if (counts.apiCalls < floors.apiCalls) push(RULE.NO_API_CALLS, "A.api 调用点数", counts.apiCalls, floors.apiCalls);
	if ((counts.scriptSrc ?? 0) < floors.scriptSrc) {
		push(RULE.NO_SCRIPT_SRC, "<script src> 本地文件数", counts.scriptSrc ?? 0, floors.scriptSrc);
	}
	return out;
}

function labelOf(root, full) {
	const rel = path.relative(process.cwd(), full);
	return (rel && !rel.startsWith("..") ? rel : path.join(path.basename(root), path.relative(root, full)))
		.split(path.sep)
		.join("/");
}

async function main() {
	const src = path.resolve(process.argv.find((a) => a.startsWith("--src="))?.split("=")[1] ?? "web-src");
	const pageDir = path.join(src, "pages");
	let names;
	try {
		names = await fs.readdir(pageDir);
	} catch (e) {
		console.error(`✗ 读不到 ${pageDir}：${e.message}`);
		console.error("  —— 扫描面缺失时不许报绿（退出码 2）");
		process.exit(2);
	}
	const files = names.filter((n) => n.endsWith(".html")).sort();
	const counts = { pages: files.length, scripts: 0, skipped: 0, apiCalls: 0, scriptSrc: 0 };
	const violations = [];
	const errors = [];
	const srcs = new Set();
	for (const n of files) {
		const full = path.join(pageDir, n);
		const r = scanPageHtml(labelOf(src, full), await fs.readFile(full, "utf8"));
		violations.push(...r.violations);
		errors.push(...r.errors);
		counts.scripts += r.stats.scripts;
		counts.skipped += r.stats.skipped;
		counts.apiCalls += r.stats.apiCalls;
		for (const s of r.stats.srcs) srcs.add(s);
	}

	const layoutDir = path.join(src, "layouts");
	let layoutNames = [];
	try {
		layoutNames = await fs.readdir(layoutDir);
	} catch {
		layoutNames = [];
	}
	for (const n of layoutNames.filter((x) => x.endsWith(".html")).sort()) {
		const full = path.join(layoutDir, n);
		const r = scanPageHtml(labelOf(src, full), await fs.readFile(full, "utf8"));
		violations.push(...r.violations);
		errors.push(...r.errors);
		for (const s of r.stats.srcs) if (!s.includes("{{")) srcs.add(s);
	}

	counts.scriptSrc = srcs.size;
	const webDir = path.join(src, "..", "web");
	for (const s of [...srcs].sort()) {
		const full = path.join(webDir, s);
		let text;
		try {
			text = await fs.readFile(full, "utf8");
		} catch (e) {
			console.error(`✗ 页面用 <script src> 引了 ${s}，但读不到 ${full}：${e.message}`);
			console.error("  —— 扫描面缺失时不许报绿（退出码 2）");
			process.exit(2);
		}
		const r = scanScriptText(labelOf(webDir, full), text);
		violations.push(...r.violations);
		errors.push(...r.errors);
	}

	const partials = path.join(webDir, "partials.js");
	let transport = 0;
	try {
		const text = await fs.readFile(partials, "utf8");
		transport = [...tokenize(text).code.matchAll(FETCH_CALL)].length;
	} catch (e) {
		console.error(`✗ 读不到 ${partials}：${e.message}`);
		process.exit(2);
	}

	const printCounts = () => {
		console.log(
			`   扫描面：页面 ${counts.pages} · 内联 script 块 ${counts.scripts}` +
				`（跳过 <script src> ${counts.skipped}）· A.api 调用点 ${counts.apiCalls}` +
				` · <script src> 本地文件 ${counts.scriptSrc}` +
				` · web/partials.js 传输实现 ${transport} 处`,
		);
		console.log(
			`   下限：页面 ${FLOORS.pages} · script 块 ${FLOORS.scripts} · A.api 调用点 ${FLOORS.apiCalls}` +
				` · <script src> 本地文件 ${FLOORS.scriptSrc}`,
		);
	};

	if (errors.length) {
		console.error(`✗ 裸 fetch 守卫：解析失败 ${errors.length} 处（退出码 2，不静默跳过）`);
		for (const e of errors) console.error(`   ${e.file}:${e.line} → [${e.rule}] ${e.message}`);
		printCounts();
		process.exit(2);
	}

	if (violations.length) {
		const bare = violations.filter((v) => v.rule === RULE.BARE_FETCH);
		const unbound = violations.filter((v) => v.rule === RULE.UNBOUND_ALIAS);
		const shared = violations.filter((v) => v.rule === RULE.PAGE_CLIPBOARD || v.rule === RULE.PAGE_LOCAL_TOAST);
		console.error(`✗ 裸 fetch 守卫：${violations.length} 处违规（走 A.api，要裸 Response 就用 raw: true #938）`);
		for (const v of [...bare, ...unbound, ...shared]) {
			console.error(`   ${v.file}:${v.line} → ${v.call} → ${v.rule}`);
		}
		console.error("");
		if (bare.length) {
			console.error("   裸 fetch 处置：A.api(url) 拿解析后的 JSON；A.api(url, { raw: true }) 拿 { res, status }；");
			console.error("   失败文案用 A.errorFrom(res)，别自己拼 \"HTTP \" + status（Status.message/requestId 会丢）。");
		}
		if (unbound.length) {
			console.error("   未绑定 A 的处置：这块只解构了 `const { api } = Anotify` 时用 `api(`，");
			console.error("   要用短别名就先在同一块里 `const A = Anotify`（跨块的全局不顶用，ReferenceError 会被 catch 吞成「网络错误」）。");
		}
		if (shared.length) {
			console.error("   共享实现处置：剪贴板走 A.copyText(btn, text)（含 #611 非安全上下文兜底），");
			console.error("   提示走 A.toast(msg, \"error\")（错误落常驻可复制的 errorBar，#378），页面里不留副本。");
		}
		printCounts();
		process.exit(1);
	}

	const floorFails = judgeFloors(counts);
	if (transport === 0) {
		floorFails.push({
			rule: RULE.NO_TRANSPORT,
			message: "web/partials.js 里找不到 fetch( —— 传输实现没了，「页面 0 处裸 fetch」也就没有意义",
		});
	}
	if (floorFails.length) {
		console.error(`✗ 裸 fetch 守卫：${floorFails.length} 项低于下限（反假绿）`);
		for (const f of floorFails) console.error(`   [${f.rule}] ${f.message}`);
		printCounts();
		process.exit(1);
	}

	console.log("✅ 裸 fetch 守卫：页面只走 A.api / A.copyText / A.toast（裸实现只有 partials.js 一处）");
	printCounts();
}

const page = (js) => `<script>\n${js}\n</script>`;
const CONTROL = "const A = window.Anotify;\nawait A.api('/v1/keys');";

export function selfTestCases() {
	return [
		{ name: "红① await fetch(url)", html: page("await fetch('/v1/keys');"), wantRules: [RULE.BARE_FETCH] },
		{ name: "红② fetch(url, init) 不 await", html: page("fetch('/v1/keys', {});"), wantRules: [RULE.BARE_FETCH] },
		{ name: "红③ window.fetch — 成员形态同样绕过 A.api", html: page("await window.fetch('/v1/keys');"), wantRules: [RULE.BARE_FETCH] },
		{ name: "红④ self.fetch — 别名不是口子", html: page("await self.fetch('/v1/keys');"), wantRules: [RULE.BARE_FETCH] },
		{
			name: "红⑤ 模板表达式里的 fetch 是真代码",
			html: page("const u = `/v1/keys/${await fetch('/v1/x')}`;"),
			wantRules: [RULE.BARE_FETCH],
		},
		{
			name: "红⑥ 另一个 script 块里的 fetch 也算数（页面级判据）",
			html: `${page(CONTROL)}\n<script>\nawait fetch('/v1/keys');\n</script>`,
			wantRules: [RULE.BARE_FETCH],
			wantApiCalls: 1,
		},
		{ name: "绿① A.api 普通读取", html: page(`${CONTROL}\nawait A.api('/v1/keys', { method: 'POST', body: '{}' });`), wantRules: [], wantApiCalls: 2 },
		{ name: "绿② A.api 的 raw 模式（要读 text()/blob() 的调用点）", html: page("const { res } = await Anotify.api(url, { raw: true });"), wantRules: [], wantApiCalls: 1 },
		{
			name: "绿③ 注释里的 fetch 不算（行注释 + 块注释）",
			html: page(`// await fetch('/v1/keys')\n/* await fetch('/v1/keys') */\n${CONTROL}`),
			wantRules: [],
			wantApiCalls: 1,
		},
		{
			name: "绿④ 字符串里的 fetch 不算",
			html: page(`const hint = "fetch(url)";\nconst tpl = \`fetch(url)\`;\n${CONTROL}`),
			wantRules: [],
			wantApiCalls: 1,
		},
		{
			name: "绿⑤ 标识符里含 fetch 不是传输实现",
			html: page(`prefetch(url);\nmyFetch(url);\nfetchKeyPage(url);\n${CONTROL}`),
			wantRules: [],
			wantApiCalls: 1,
		},
		{ name: "绿⑥ <script src> 块跳过（不算扫描面、也不算违规）", html: '<script src="/partials.js"></script><script defer src="/graphs.js"></script>', wantRules: [], wantScripts: 0, wantSkipped: 2 },
		{
			name: "红⑦ 块内用 A. 而块内没有 A 绑定（ReferenceError 会被 catch 吞成网络错误）",
			html: page("const { api, t } = Anotify;\nawait A.api('/v1/admin/users/u2/role', { method: 'PATCH' });"),
			wantRules: [RULE.UNBOUND_ALIAS],
			wantApiCalls: 1,
		},
		{
			name: "红⑧ 前一块的 A 不顶用：绑定必须在本块",
			html: `${page("const A = window.Anotify;\nawait A.api('/v1/keys');")}\n${page("await A.api('/v1/admin/stats');")}`,
			wantRules: [RULE.UNBOUND_ALIAS],
			wantApiCalls: 2,
		},
		{
			name: "绿⑦ A 的两种块内绑定写法都算（window.A = / const A = Anotify, $ = …）",
			html: `${page("window.A = window.Anotify;\nawait A.api('/v1/keys');")}\n${page("const A = Anotify, $ = (id) => id;\nawait A.api('/v1/admin/stats');")}`,
			wantRules: [],
			wantApiCalls: 2,
		},
		{ name: "红⑨ 页面裸写 navigator.clipboard（#969：剪贴板只有 A.copyText 一份）", html: page(`${CONTROL}\nawait navigator.clipboard.writeText(text);`), wantRules: [RULE.PAGE_CLIPBOARD], wantApiCalls: 1 },
		{ name: "红⑩ 页面自定义 function toast（#969：错误提示必须落常驻 errorBar）", html: page(`${CONTROL}\nfunction toast(msg, err) { console.log(msg, err); }`), wantRules: [RULE.PAGE_LOCAL_TOAST], wantApiCalls: 1 },
		{ name: "绿⑧ 共享实现的调用点（A.copyText / A.toast）不算违规", html: page(`${CONTROL}\nA.copyText(btn, () => text);\nA.toast('已保存', 'error');`), wantRules: [], wantApiCalls: 1 },
		{
			name: "解析错误：块注释没闭合 ⇒ 点名而不是静默跳过",
			html: page("/* await fetch('/v1/keys');"),
			wantRules: [],
			wantErrorRule: RULE.UNTERMINATED,
		},
		{
			name: "解析错误与违规同时存在时两者都报（字符串没闭合也不吞掉 fetch）",
			html: page("await fetch('/v1/keys);"),
			wantRules: [RULE.BARE_FETCH],
			wantErrorRule: RULE.UNTERMINATED,
		},
	];
}

async function selfTest() {
	let failed = 0;
	let cases = 0;
	const test = (name, ok, detail) => {
		cases += 1;
		if (ok) console.log(`  ✅ ${name}`);
		else {
			failed += 1;
			console.error(`  ❌ ${name}${detail ? ` —— ${detail}` : ""}`);
		}
	};

	for (const c of selfTestCases()) {
		const r = scanPageHtml("fixture.html", c.html);
		const got = r.violations.map((v) => v.rule).sort();
		const want = [...c.wantRules].sort();
		test(
			c.name,
			JSON.stringify(got) === JSON.stringify(want),
			`want ${JSON.stringify(want)}, got ${JSON.stringify(got)}` +
				(r.violations.length ? ` (${r.violations.map((v) => `${v.line}:${v.call}`).join(" | ")})` : ""),
		);
		if (c.wantApiCalls !== undefined) {
			test(`  ↳ A.api 调用计数 = ${c.wantApiCalls}`, r.stats.apiCalls === c.wantApiCalls, `got ${r.stats.apiCalls}`);
		}
		if (c.wantScripts !== undefined) {
			test(`  ↳ script 块数 = ${c.wantScripts}`, r.stats.scripts === c.wantScripts, `got ${r.stats.scripts}`);
		}
		if (c.wantSkipped !== undefined) {
			test(`  ↳ 跳过 <script src> = ${c.wantSkipped}`, r.stats.skipped === c.wantSkipped, `got ${r.stats.skipped}`);
		}
		if (c.wantErrorRule) {
			const gotErrors = r.errors.map((e) => e.rule);
			test(`  ↳ 解析错误点名 ${c.wantErrorRule}`, gotErrors.includes(c.wantErrorRule), `got ${JSON.stringify(gotErrors)}`);
		}
		if (c.wantRules.length === 0 && c.wantErrorRule === undefined && c.wantScripts === undefined) {
			test("  ↳ 绿用例的扫描面非空（A.api 调用点 > 0）", r.stats.apiCalls > 0, `apiCalls=${r.stats.apiCalls}`);
		}
	}

	const lineCase = scanPageHtml("fixture.html", "<script>\nawait fetch('/v1/keys');\n</script>");
	test("行号指向真实行（第 2 行）", lineCase.violations[0]?.line === 2, JSON.stringify(lineCase.violations.map((v) => v.line)));

	const zero = judgeFloors({ pages: 0, scripts: 0, apiCalls: 0, scriptSrc: 0 });
	test(
		"四项计数全 0 ⇒ 下限判红并逐项点名",
		zero.length === 4 &&
			[RULE.NO_PAGES, RULE.NO_SCRIPTS, RULE.NO_API_CALLS, RULE.NO_SCRIPT_SRC].every((r) => zero.some((f) => f.rule === r)),
		JSON.stringify(zero.map((f) => f.rule)),
	);
	test("计数达标 ⇒ 下限不判红", judgeFloors({ ...FLOORS }).length === 0);
	test(
		"少一个页面 / 少一块脚本 / 少一处调用点 / 少一门 <script src> 都单独判红（钉的是实测值，不是 10 这种远低值）",
		[
			["pages", RULE.NO_PAGES],
			["scripts", RULE.NO_SCRIPTS],
			["apiCalls", RULE.NO_API_CALLS],
			["scriptSrc", RULE.NO_SCRIPT_SRC],
		].every(([k, rule]) => judgeFloors({ ...FLOORS, [k]: FLOORS[k] - 1 }).some((f) => f.rule === rule)),
		JSON.stringify(FLOORS),
	);

	const external = scanScriptText("web/x.js", "const A = Anotify;\nfetch('/v1/keys');");
	test(
		"<script src> 引的本地脚本里裸 fetch 也判红（扫描面不只内联块）",
		external.violations.length === 1 && external.violations[0].rule === RULE.BARE_FETCH && external.violations[0].line === 2,
		JSON.stringify(external.violations),
	);
	const externalClean = scanScriptText("web/x.js", "// fetch(url)\nconst hint = 'fetch(url)';\nprefetch(url);");
	test("外部脚本的注释 / 字符串 / prefetch 不算", externalClean.violations.length === 0, JSON.stringify(externalClean.violations));
	const srcs = localScriptSrcs(
		'<script src="/graphs.js"></script><script src="/vendor/marked.min.js"></script>' +
			'<script src="/partials.js"></script><script src="https://cdn.example/x.js"></script><script src="/vars-view.js?v=2"></script>',
	);
	test(
		"<script src> 只收站内本地脚本：vendor / partials.js / 跨站跳过",
		JSON.stringify(srcs) === JSON.stringify(["/graphs.js", "/vars-view.js"]),
		JSON.stringify(srcs),
	);

	const mutated = scanPageHtml("fixture.html", page(`const res = await Anotify.api(url, { raw: true });\nfetch(url);`));
	test(
		"变异：raw 模式旁边多一条裸 fetch 必须转红（判据有牙）",
		mutated.violations.length === 1 && mutated.violations[0].rule === RULE.BARE_FETCH,
		JSON.stringify(mutated.violations.map((v) => v.rule)),
	);

	console.log(failed === 0 ? `✅ self-test ${cases}/${cases} 通过` : `✗ self-test ${cases - failed}/${cases} 通过`);
	return failed === 0;
}

if (runsAsMain(import.meta.url)) {
	const argv = process.argv.slice(2);
	for (const a of argv) {
		if (a.startsWith("--src=") || a === "--self-test") continue;
		console.error(`✗ 不认识的参数：${a}`);
		console.error("用法：node scripts/check-raw-fetch.mjs [--src=web-src] [--self-test]");
		process.exit(2);
	}
	if (argv.includes("--self-test")) {
		selfTest()
			.then((passed) => process.exit(passed ? 0 : 1))
			.catch((e) => {
				console.error(e);
				process.exit(2);
			});
	} else {
		main().catch((e) => {
			console.error(e);
			process.exit(2);
		});
	}
}
