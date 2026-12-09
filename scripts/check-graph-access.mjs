#!/usr/bin/env node
/* Anotify · 图库访问守卫（`make fe` 拦下）
 *
 * 图渲染库（flograph → graphs）是 defer 脚本，页面在 fetch 续体里画图时它可能
 * 还没执行完（TRACE-STARTUP：响应 132ms、DCL 152ms；SOURCE-STARTUP 同构）。
 * 唯一正确入口是 Anotify.graphLib()（partials.js 解析期挂的 DCL 门闩）。
 *
 * 判据：① 页面模板出现 AnotifyGraphs（注释不算）→ 改 `const G = await A.graphLib(文案);`
 *      ② 调了 graphLib( 却没在解析期调 expectGraphics() → 必抛 graph_barrier_missing
 *      ③ 页面又加载 dagre / traceview.js（#934 已删：图的唯一路径是 silk）
 *      ④ `web/flograph.js` 里又长出 dagre 或 silk 开关（#934：classic 引擎已删）
 *
 * 用法：node scripts/check-graph-access.mjs [--src=web-src] [--self-test]
 */
import { promises as fs } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const SRC = path.resolve(
	process.argv.find((a) => a.startsWith("--src="))?.split("=")[1] ?? path.join(ROOT, "web-src"),
);
const TREE = path.resolve(SRC, "..");

/** 剥掉 HTML 注释：注释里解释这个 bug 不算违规（`<!-- ... AnotifyGraphs ... -->`）。 */
function stripHtmlComments(html) {
	return html.replace(/<!--[\s\S]*?-->/g, (m) => m.replace(/[^\n]/g, ""));
}

/** 行号：在原文（保留行结构）里定位 needle。 */
function lineOf(text, index) {
	return text.slice(0, index).split("\n").length;
}

/** 扫一份页面模板，返回违规列表 [{ file, line, rule, message }]（纯函数，自测直接喂 fixture）。 */
export function scanTemplate(name, source) {
	const out = [];
	const text = stripHtmlComments(source);

	const lib = /\bAnotifyGraphs\b/.exec(text);
	if (lib) {
		out.push({
			file: name,
			line: lineOf(text, lib.index),
			rule: "no-direct-graph-lib",
			message:
				"页面不得直接引用 AnotifyGraphs（defer 图库还没执行时读到 undefined）—— 改用 `const G = await A.graphLib(文案);`",
		});
	}

	const usesLib = /\bgraphLib\s*\(/.test(text);
	const armsGate = /\bexpectGraphics\s*\(/.test(text);
	if (usesLib && !armsGate) {
		const call = /\bgraphLib\s*\(/.exec(text);
		out.push({
			file: name,
			line: lineOf(text, call.index),
			rule: "missing-expect-graphics",
			message:
				"调用了 graphLib() 但没在解析期调 expectGraphics()：门闩没挂上，graphLib 会抛 graph_barrier_missing —— 在页面脚本顶部加一行 `A.expectGraphics();`",
		});
	}
	return out;
}

/** 已退役的图库（#934）：页面再引入它们就是把第二套渲染路径接回来。 */
export const RETIRED_GRAPH_LIBS = ["dagre", "traceview"];

/** 只看 `<script src>`：注释/文案里提到历史不算违规。 */
export function scanGraphScripts(name, source) {
	const out = [];
	const text = stripHtmlComments(source);
	const re = /<script\b[^>]*\bsrc="([^"]+)"/g;
	let m;
	while ((m = re.exec(text))) {
		const src = m[1];
		const hit = RETIRED_GRAPH_LIBS.find((lib) => src.toLowerCase().includes(lib));
		if (!hit) continue;
		out.push({
			file: name,
			line: lineOf(text, m.index),
			rule: "retired-graph-lib",
			message: `页面不得加载已退役的 ${hit}（#934）：图的唯一渲染路径是 flograph 的 Silk 舞台，用 graph-libs-scripts 槽位`,
		});
	}
	return out;
}

/** classic 引擎已删（#934）：不得再出现 dagre 依赖或 silk 开关。 */
function stripJsLiterals(code) {
	let out = "";
	let i = 0;
	while (i < code.length) {
		const c = code[i];
		const next = code[i + 1];
		if (c === "/" && next === "/") {
			const end = code.indexOf("\n", i);
			const stop = end < 0 ? code.length : end;
			out += " ".repeat(stop - i);
			i = stop;
			continue;
		}
		if (c === "/" && next === "*") {
			const end = code.indexOf("*/", i + 2);
			const stop = end < 0 ? code.length : end + 2;
			out += code.slice(i, stop).replace(/[^\n]/g, " ");
			i = stop;
			continue;
		}
		if (c === '"' || c === "'" || c === "`") {
			let j = i + 1;
			while (j < code.length && code[j] !== c) j += code[j] === "\\" ? 2 : 1;
			const stop = Math.min(j + 1, code.length);
			out += code.slice(i, stop).replace(/[^\n]/g, " ");
			i = stop;
			continue;
		}
		out += c;
		i += 1;
	}
	return out;
}

export function scanRenderPath(name, source) {
	const out = [];
	const code = stripJsLiterals(source);
	const dagre = /\bdagre\b/.exec(code);
	if (dagre) {
		out.push({
			file: name,
			line: lineOf(code, dagre.index),
			rule: "single-render-path",
			message: "dagre 布局已删（#934）：布局在 mountSilk 的 computeGeo，别再引入第三方布局",
		});
	}
	const dispatch = /\bsilk\b/.exec(code);
	if (dispatch) {
		out.push({
			file: name,
			line: lineOf(code, dispatch.index),
			rule: "single-render-path",
			message: "mount 不得再按 silk 开关分派（#934）：mount() 只有 mountSilk 一条路径",
		});
	}
	return out;
}

async function htmlFiles() {
	const files = [];
	for (const dir of ["pages", "layouts"]) {
		const full = path.join(SRC, dir);
		let names = [];
		try {
			names = await fs.readdir(full);
		} catch {
			continue; // 目录不存在（裁剪过的树）不算失败
		}
		for (const n of names.filter((x) => x.endsWith(".html")).sort()) {
			files.push(path.join(full, n));
		}
	}
	return files;
}

async function main() {
	const files = await htmlFiles();
	const violations = [];
	for (const file of files) {
		const src = await fs.readFile(file, "utf8");
		const rel = path.join(path.basename(SRC), path.relative(SRC, file));
		violations.push(...scanTemplate(rel, src));
		violations.push(...scanGraphScripts(rel, src));
	}
	const flograph = path.join(TREE, "web/flograph.js");
	let renderer = null;
	try {
		renderer = await fs.readFile(flograph, "utf8");
	} catch {}
	if (renderer !== null) {
		violations.push(...scanRenderPath(path.relative(TREE, flograph), renderer));
	}
	if (violations.length) {
		console.error(`❌ 图库访问守卫：${violations.length} 处违规`);
		for (const v of violations) {
			console.error(`   ${v.file}:${v.line}  [${v.rule}]`);
			console.error(`       ${v.message}`);
		}
		console.error("");
		console.error("   正确写法（trace.html 同款，index.html 的图库入口同一形态）：");
		console.error('     解析期：A.expectGraphics();');
		console.error('     画图处：const G = await A.graphLib(t("...nolib"));');
		process.exit(1);
	}
	console.log(`✅ 图库访问守卫：${files.length} 个页面模板都只走 Anotify.graphLib()`);
}

async function selfTest() {
	const cases = [
		{
			name: "green: graphLib + expectGraphics",
			src: '<script>\nA.expectGraphics();\nconst G = await A.graphLib(t("x"));\n</script>',
			want: [],
		},
		{
			name: "green: 注释里提到 AnotifyGraphs 不算违规",
			src: "<!-- 别直接读 window.AnotifyGraphs，走 graphLib -->\n<p>hi</p>",
			want: [],
		},
		{
			name: "red: 裸读图库全局",
			src: '<script>\nif (!window.AnotifyGraphs) showError();\n</script>',
			want: ["no-direct-graph-lib"],
		},
		{
			name: "red: 用了 graphLib 但没挂门闩",
			src: '<script>\nconst G = await A.graphLib(t("x"));\n</script>',
			want: ["missing-expect-graphics"],
		},
		{
			name: "red: 两个都犯（行号各自指向真实位置）",
			src: '<script>\nA.mountLayout({});\nconst G = await A.graphLib(t("x"));\nwindow.AnotifyGraphs.taskChain();\n</script>',
			want: ["no-direct-graph-lib", "missing-expect-graphics"],
		},
	];
	let failed = 0;
	for (const c of cases) {
		const got = scanTemplate("fixture.html", c.src).map((v) => v.rule).sort();
		const want = [...c.want].sort();
		const ok = JSON.stringify(got) === JSON.stringify(want);
		console.log(`${ok ? "✅" : "❌"} ${c.name}${ok ? "" : ` —— want ${JSON.stringify(want)}, got ${JSON.stringify(got)}`}`);
		if (!ok) failed += 1;
	}
	// 行号断言：违规必须指向真实行，不能是一句「某处」。
	const lineCheck = scanTemplate("fixture.html", '<script>\n\nif (window.AnotifyGraphs) x();\n</script>');
	const lineOk = lineCheck[0] && lineCheck[0].line === 3;
	console.log(`${lineOk ? "✅" : "❌"} line numbers point at the offending line`);
	if (!lineOk) failed += 1;

	// #934：页面不得再把退役图库接回来。
	const scriptCases = [
		{
			name: "green: graph-libs 槽位只加载 flograph/graphs",
			src: '<script defer src="/flograph.js"></script>\n<script defer src="/graphs.js"></script>',
			want: [],
		},
		{
			name: "red: 页面又加载 traceview.js",
			src: '<script src="/partials.js"></script>\n<script defer src="/traceview.642fc03d.js"></script>',
			want: ["retired-graph-lib"],
		},
		{
			name: "red: 页面又加载 dagre",
			src: '<script defer src="/vendor/dagre.min.54a503e3.js"></script>',
			want: ["retired-graph-lib"],
		},
		{
			name: "green: 注释里提到 traceview 不算违规",
			src: '<!-- traceview.js 已删（#934） -->\n<script defer src="/flograph.js"></script>',
			want: [],
		},
	];
	for (const c of scriptCases) {
		const got = scanGraphScripts("fixture.html", c.src).map((v) => v.rule).sort();
		const want = [...c.want].sort();
		const ok = JSON.stringify(got) === JSON.stringify(want);
		console.log(`${ok ? "✅" : "❌"} ${c.name}${ok ? "" : ` —— want ${JSON.stringify(want)}, got ${JSON.stringify(got)}`}`);
		if (!ok) failed += 1;
	}

	const pathCases = [
		{
			name: "green: 单一渲染路径（mount 直接进 mountSilk）",
			src: "function mount(container, opts) {\n\treturn mountSilk(container, opts || {});\n}",
			want: [],
		},
		{
			name: "green: 注释里的 dagre / options.silk 历史说明不算违规",
			src: "/* 旧 dagre 路径与 options.silk 已删（#934） */\nfunction mount(c, o) {\n\treturn mountSilk(c, o || {});\n}",
			want: [],
		},
		{
			name: "green: 字符串里的 flograph--silk / --silk-h 不算违规",
			src: 'c.classList.add("flograph", "flograph--silk");\nc.style.setProperty("--silk-h", "120px");\nd.className = "silk-glyph";',
			want: [],
		},
		{
			name: "red: dagre 又被引回来",
			src: "const g = new dagre.graphlib.Graph();",
			want: ["single-render-path"],
		},
		{
			name: "red: mount 又按 silk 开关分派",
			src: "function mount(c, o) {\n\tif (o.silk) return mountSilk(c, o);\n\treturn null;\n}",
			want: ["single-render-path"],
		},
		{
			name: "red: 三元表达式也会分派",
			src: "function mount(c, o) {\n\tconst impl = o.silk ? mountSilk : mountClassic;\n\treturn impl(c, o);\n}",
			want: ["single-render-path"],
		},
		{
			name: "red: switch 分派",
			src: "function mount(c, o) {\n\tswitch (o.silk) {\n\t\tcase true: return mountSilk(c, o);\n\t}\n}",
			want: ["single-render-path"],
		},
		{
			name: "red: 解构出来的开关也算",
			src: "function mount(c, o) {\n\tconst { silk } = o;\n\treturn silk && mountSilk(c, o);\n}",
			want: ["single-render-path"],
		},
	];
	for (const c of pathCases) {
		const got = scanRenderPath("web/flograph.js", c.src).map((v) => v.rule).sort();
		const want = [...c.want].sort();
		const ok = JSON.stringify(got) === JSON.stringify(want);
		console.log(`${ok ? "✅" : "❌"} ${c.name}${ok ? "" : ` —— want ${JSON.stringify(want)}, got ${JSON.stringify(got)}`}`);
		if (!ok) failed += 1;
	}
	return failed === 0;
}

const isDirectRun = runsAsMain(import.meta.url);
if (isDirectRun) {
	if (process.argv.includes("--self-test")) {
		selfTest()
			.then((passed) => process.exit(passed ? 0 : 1))
			.catch((e) => {
				console.error(e);
				process.exit(1);
			});
	} else {
		main().catch((e) => {
			console.error(e);
			process.exit(1);
		});
	}
}
