#!/usr/bin/env node
/* 核对已提交的 web/tailwind.css 覆盖源码里的 Tailwind 工具类。
 * 只用 Node 标准库，供 make fe / make ci 在不安装 tailwindcss 时拦下漏生成。
 *
 * 工具类来源：web-src class 属性、JS 的 class:/classList/引号里的类名串。
 * ui.css、tokens.css、页面 <style> 里定义过的组件类不算工具类。
 */
import { promises as fs } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { isTailwind } from "./check-classes.mjs";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const CSS_OUT = path.join(root, "web", "tailwind.css");

const SHORT_UTILS = new Set([
	"flex",
	"grid",
	"block",
	"inline",
	"inline-block",
	"inline-flex",
	"hidden",
	"table",
	"contents",
	"relative",
	"absolute",
	"fixed",
	"sticky",
	"static",
	"truncate",
	"transform",
	"italic",
	"underline",
	"antialiased",
	"container",
	"group",
	"peer",
	"sr-only",
	"visible",
	"invisible",
	"collapse",
]);

// 一个 token 像不像 Tailwind 类（含变体、任意值、透明度、负值）。
const CLASS_RE =
	/^!?(?:[a-z0-9-]+:)*-?[a-z][a-z0-9]*(?:-[a-z0-9.]+|-\[[^\]]+\]|\/(?:[a-z0-9.]+|\[[^\]]+\]))*$/;

function stripTpl(s) {
	return s.replace(/\{\{[\s\S]*?\}\}/g, " ");
}

function addBlob(tokens, blob) {
	if (!blob) return;
	for (const raw of stripTpl(blob).split(/\s+/)) {
		const t = raw.trim();
		if (!t || t.includes("${") || t.includes("{{") || t.includes("}}")) continue;
		tokens.add(t);
	}
}

function considerQuoted(tokens, blob) {
	// 只收「空格分隔的类名串」。单个引号 token 多半是 id / aria，不是 class。
	if (
		!blob ||
		blob.length > 240 ||
		!blob.includes(" ") ||
		blob.includes("${") ||
		blob.includes("://")
	)
		return;
	const parts = stripTpl(blob).split(/\s+/).filter(Boolean);
	if (parts.length < 2) return;
	if (!parts.every((p) => CLASS_RE.test(p))) return;
	if (!parts.some((p) => p.includes("-") || SHORT_UTILS.has(p))) return;
	for (const p of parts) tokens.add(p);
}

function collectFromSource(src, tokens) {
	for (const m of src.matchAll(/\bclass\s*=\s*"([^"]*)"/g)) addBlob(tokens, m[1]);
	for (const m of src.matchAll(/\bclass\s*=\s*'([^']*)'/g)) addBlob(tokens, m[1]);
	for (const m of src.matchAll(/\bclass:\s*"([^"]*)"/g)) addBlob(tokens, m[1]);
	for (const m of src.matchAll(/\bclass:\s*'([^']*)'/g)) addBlob(tokens, m[1]);
	for (const m of src.matchAll(/\bclass:\s*`([^`]*)`/g)) addBlob(tokens, m[1]);
	for (const m of src.matchAll(/classList\.(?:add|remove|toggle)\(([^)]*)\)/g)) {
		for (const s of m[1].matchAll(/["'`]([^"'`]+)["'`]/g)) addBlob(tokens, s[1]);
	}
	for (const m of src.matchAll(/"([^"\n]*)"/g)) considerQuoted(tokens, m[1]);
	for (const m of src.matchAll(/'([^'\n]*)'/g)) considerQuoted(tokens, m[1]);
}

function cssClassNames(css) {
	const out = new Set();
	for (const m of css.matchAll(/\.(-?[A-Za-z_][\w-]*)/g)) out.add(m[1]);
	return out;
}

function escapeClass(cls) {
	return cls.replace(/([^a-zA-Z0-9_-])/g, "\\$1");
}

function builtLooksLikeTailwind(built) {
	return built.includes(".flex{") || built.includes(".flex ");
}

function missingClasses(tokens, defined, built) {
	const missing = [];
	for (const cls of tokens) {
		if (defined.has(cls)) continue;
		if (!isTailwind(cls)) continue;
		if (!built.includes("." + escapeClass(cls))) missing.push(cls);
	}
	return missing.sort();
}

async function walkHtml(dir) {
	const out = [];
	let entries = [];
	try {
		entries = await fs.readdir(dir, { withFileTypes: true });
	} catch {
		return out;
	}
	for (const e of entries) {
		const full = path.join(dir, e.name);
		if (e.isDirectory()) out.push(...(await walkHtml(full)));
		else if (e.name.endsWith(".html")) out.push(full);
	}
	return out;
}

async function main() {
	let built = "";
	try {
		built = await fs.readFile(CSS_OUT, "utf8");
	} catch {
		console.error(
			`缺少 ${path.relative(root, CSS_OUT)}。请执行：npm install && node scripts/build-tailwind.mjs`,
		);
		process.exit(1);
	}
	if (!builtLooksLikeTailwind(built)) {
		console.error("web/tailwind.css 不像 Tailwind 产物（找不到 .flex）。请重新生成。");
		process.exit(1);
	}

	const defined = new Set();
	for (const file of ["web/ui.css", "web/tokens.css"]) {
		try {
			const css = await fs.readFile(path.join(root, file), "utf8");
			for (const name of cssClassNames(css)) defined.add(name);
		} catch {
			/* ignore */
		}
	}

	const tokens = new Set();
	const htmlFiles = await walkHtml(path.join(root, "web-src"));
	for (const file of htmlFiles) {
		const src = await fs.readFile(file, "utf8");
		for (const name of cssClassNames(src)) defined.add(name);
		collectFromSource(src, tokens);
	}
	try {
		const src = await fs.readFile(path.join(root, "web/partials.js"), "utf8");
		collectFromSource(src, tokens);
	} catch {
		/* partials.js 可能尚未生成（sitegen 之前） */
	}

	const missing = missingClasses(tokens, defined, built);
	if (missing.length) {
		console.error(
			`web/tailwind.css 缺少 ${missing.length} 个工具类（页面上这些 class 不会生效）。`,
		);
		console.error("请执行：npm install && node scripts/build-tailwind.mjs");
		for (const cls of missing) console.error("  - " + cls);
		process.exit(1);
	}
	console.log(
		`✅ tailwind.css 覆盖 ${tokens.size} 个源码类名（组件类已排除）`,
	);
}

function selfTest() {
	let failed = 0;
	const run = (name, cond, detail = "") => {
		if (cond) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
		}
	};
	const tokensFrom = (src) => {
		const tokens = new Set();
		collectFromSource(src, tokens);
		return tokens;
	};
	const built = (classes) => classes.map((c) => `.${escapeClass(c)}{}`).join("\n");

	const tokens = tokensFrom('<div class="mt-2 flex card"></div>');
	run("① class 属性里的类名进扫描面", tokens.has("mt-2") && tokens.has("flex"), [...tokens].join(","));
	run(
		"② 产物缺一个工具类 → 判红",
		JSON.stringify(missingClasses(tokens, new Set(), built(["flex"]))) === JSON.stringify(["mt-2"]),
		JSON.stringify(missingClasses(tokens, new Set(), built(["flex"]))),
	);
	run("③ 产物齐了 → 绿", missingClasses(tokens, new Set(), built(["mt-2", "flex"])).length === 0);
	run("④ ui.css 里定义过的组件类不要求产物里有", missingClasses(new Set(["card"]), new Set(["card"]), built(["flex"])).length === 0);
	const tpl = tokensFrom('<div class="mt-{{size}} ${extra}"></div>');
	run(
		"⑤ 页面模板表达式（{{}} / ${}）里的占位符不变成类名",
		!tpl.has("size") && !tpl.has("extra") && ![...tpl].some((t) => t.includes("$") || t.includes("{{")),
		[...tpl].join(","),
	);
	run(
		"⑥ JS 里的 class: 字面量与 classList.add 也扫",
		tokensFrom('x = { class: "gap-2" }; el.classList.add("p-1")').has("gap-2") &&
			tokensFrom('x = { class: "gap-2" }; el.classList.add("p-1")').has("p-1"),
	);
	run("⑦ 单个词的引号串（id / aria）不算类名", !tokensFrom('el.setAttribute("id", "panel")').has("panel"));
	run(
		"⑧ 产物不像 Tailwind 输出 → 判红（不会「缺 0 个类」假绿）",
		builtLooksLikeTailwind("body{}") === false && builtLooksLikeTailwind(".flex{display:flex}") === true,
	);
	run("⑨ 非 Tailwind 形状的自定义类不进产物要求", missingClasses(new Set(["input-field"]), new Set(), "").length === 0);
	run(
		"⑩ 变体前缀类（md:w-1/2）按转义后的选择器在产物里命中",
		missingClasses(new Set(["md:w-1/2"]), new Set(), built(["md:w-1/2"])).length === 0 &&
			missingClasses(new Set(["md:w-1/2"]), new Set(), built(["w-1/2"])).length === 1,
	);

	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（扫描面/缺类/产物齐/组件类/模板/JS 字面量/引号串/产物形状/自定义类/变体前缀 十态）");
	return 0;
}

if (process.argv.includes("--self-test")) {
	process.exit(selfTest());
}

main().catch((e) => {
	console.error(e);
	process.exit(1);
});
