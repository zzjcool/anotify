#!/usr/bin/env node
import { promises as fs } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

const DIRECT_RUN = runsAsMain(import.meta.url);
const SELF_TEST = process.argv.includes("--self-test");

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const MANIFEST_PATH = "scripts/e2e/dom-selectors.json";
export const ALLOW_PATH = "scripts/e2e/dom-contract-allow.json";
export const E2E_GLOB_DIR = "scripts/e2e";
export const PAGE_GLOB_DIRS = ["web-src/pages", "web-src/layouts"];
export const PAGE_JS_DIR = "web";

export const CODES = {
	SELECTOR_UNRESOLVED: "SELECTOR_UNRESOLVED",
	MANIFEST_STALE: "MANIFEST_STALE",
	ALLOW_STALE: "ALLOW_STALE",
	ALLOW_UNREASONED: "ALLOW_UNREASONED",
	SCAN_TOO_SMALL: "SCAN_TOO_SMALL",
	DEAD_HOOK: "DEAD_HOOK",
};

export const MIN_SEEN = { attrs: 40, ids: 200 };
export const MIN_REASON = 12;
export const WATCHED_HOOKS = ["data-testid", "data-sec"];
const SELECTOR_CALLEES = new Set([
	"locator",
	"querySelector",
	"querySelectorAll",
	"$",
	"$$",
	"$eval",
	"$$eval",
	"waitForSelector",
]);
const REGEX_PREV = "([{,;:=!&|?+-*%~^<>";

function regexSpanEnd(src, start) {
	let inClass = false;
	for (let j = start + 1; j < src.length; j += 1) {
		const ch = src[j];
		if (ch === "\n") return -1;
		if (ch === "\\") j += 1;
		else if (ch === "[") inClass = true;
		else if (ch === "]") inClass = false;
		else if (ch === "/" && !inClass) return j + 1;
	}
	return -1;
}

function regexMayStart(src, start) {
	let j = start - 1;
	while (j >= 0 && (src[j] === " " || src[j] === "\t" || src[j] === "\r")) j -= 1;
	return j < 0 || src[j] === "\n" || REGEX_PREV.includes(src[j]);
}

function calleeBefore(src, openParen) {
	let j = openParen - 1;
	while (j >= 0 && /\s/.test(src[j])) j -= 1;
	const end = j + 1;
	while (j >= 0 && /[\w$.]/.test(src[j])) j -= 1;
	const raw = src.slice(j + 1, end);
	return raw.slice(raw.lastIndexOf(".") + 1);
}

function lineIndex(text) {
	const starts = [0];
	for (let i = 0; i < text.length; i += 1)
		if (text[i] === "\n") starts.push(i + 1);
	return (index) => {
		let lo = 0;
		let hi = starts.length - 1;
		while (lo < hi) {
			const mid = (lo + hi + 1) >> 1;
			if (starts[mid] <= index) lo = mid;
			else hi = mid - 1;
		}
		return lo + 1;
	};
}

function readLiteral(src, start) {
	const quote = src[start];
	const parts = [];
	let buf = "";
	let dynamic = false;
	let partStart = start + 1;
	let i = start + 1;
	while (i < src.length) {
		const ch = src[i];
		if (ch === "\\") {
			buf += src[i + 1] ?? "";
			i += 2;
			continue;
		}
		if (quote === "`" && ch === "$" && src[i + 1] === "{") {
			dynamic = true;
			parts.push({ text: buf, dynamic, index: partStart });
			buf = "";
			i += 2;
			partStart = i;
			let depth = 1;
			let inner = "";
			while (i < src.length && depth > 0) {
				const c = src[i];
				if (c === "\\") {
					inner += src[i + 1] ?? "";
					i += 2;
					continue;
				}
				if (c === "{") depth += 1;
				else if (c === "}") {
					depth -= 1;
					if (depth === 0) {
						i += 1;
						break;
					}
				}
				inner += c;
				i += 1;
			}
			parts.push({ text: inner, dynamic: true, expression: true, index: partStart });
			buf = "";
			partStart = i;
			continue;
		}
		if (ch === quote) {
			i += 1;
			break;
		}
		buf += ch;
		i += 1;
	}
	parts.push({ text: buf, dynamic, index: partStart });
	return { end: i, parts };
}

export function scanJs(text) {
	const strings = [];
	const code = [];
	const stack = [];
	let i = 0;
	while (i < text.length) {
		const ch = text[i];
		if (ch === "/" && text[i + 1] === "/") {
			const nl = text.indexOf("\n", i);
			i = nl === -1 ? text.length : nl;
			continue;
		}
		if (ch === "/" && text[i + 1] === "*") {
			const close = text.indexOf("*/", i + 2);
			i = close === -1 ? text.length : close + 2;
			continue;
		}
		if (ch === "/" && regexMayStart(text, i)) {
			const end = regexSpanEnd(text, i);
			if (end > 0) {
				i = end;
				continue;
			}
		}
		if (ch === '"' || ch === "'" || ch === "`") {
			const { end, parts } = readLiteral(text, i);
			const inSelector = stack.some((c) => SELECTOR_CALLEES.has(c));
			for (const part of parts) {
				if (!part.text) continue;
				strings.push({
					text: part.text,
					dynamic: Boolean(part.dynamic),
					expression: Boolean(part.expression),
					inSelector,
					index: part.index,
				});
			}
			i = end;
			continue;
		}
		if (ch === "(") {
			stack.push(calleeBefore(text, i));
			code.push(ch);
			i += 1;
			continue;
		}
		if (ch === ")") {
			stack.pop();
			code.push(ch);
			i += 1;
			continue;
		}
		code.push(ch);
		i += 1;
	}
	return { strings, code: code.join("") };
}

const ATTR_CLOSED = /\[(data-[a-zA-Z0-9_-]+)([^\]]*)\]/g;
const ATTR_OPEN_TAIL = /\[(data-[a-zA-Z0-9_-]+)([=\s][^\]]*)?$/;
const ATTR_VALUE = /^=\s*(["'])([^"'${}]*)\1/;
const ID_TOKEN = /#([a-zA-Z][\w-]*)/g;
const SELECTOR_START = /^[\s]*[#.\[]/;

function scanSelectorStrings(text, lineOf) {
	const strings = scanJs(text).strings;
	const attrs = [];
	const ids = [];
	for (const part of strings) {
		if (part.expression) continue;
		const line = lineOf(part.index);
		let lastClosedEnd = -1;
		for (const m of part.text.matchAll(ATTR_CLOSED)) {
			const value = (m[2] ?? "").match(ATTR_VALUE);
			attrs.push({ token: m[1], value: value ? value[2] : "", line, dynamic: part.dynamic });
			lastClosedEnd = m.index + m[0].length;
		}
		const tail = part.text.match(ATTR_OPEN_TAIL);
		if (tail && lastClosedEnd !== part.text.length)
			attrs.push({ token: tail[1], value: "", line, dynamic: true });
		if (!part.inSelector) continue;
		if (!SELECTOR_START.test(part.text)) continue;
		for (const m of part.text.matchAll(ID_TOKEN))
			ids.push({ token: m[1], line, dynamic: part.dynamic });
	}
	return { attrs, ids };
}

const HTML_COMMENT = /<!--[\s\S]*?-->/g;
const SCRIPT_BLOCK = /<script\b[^>]*>([\s\S]*?)<\/script\s*>/gi;
const ATTR_OCCURRENCE = /\b(data-[a-zA-Z0-9_-]+)(?:\s*=\s*(["'])([^"'`${}\s]*)\2)?/g;
const ID_ATTR = /\bid\s*=\s*["'`]([^"'`${\s]+)["'`]/g;
const DATASET = /\bdataset\.([a-zA-Z0-9_]+)/g;

function camelToKebab(name) {
	return name.replace(/[A-Z]/g, (c) => `-${c.toLowerCase()}`);
}

function emptyScan() {
	return { attrs: new Set(), ids: new Set(), idPrefixes: new Set(), hookValues: new Map() };
}

function addHook(scan, name, value) {
	if (!WATCHED_HOOKS.includes(name) || !value) return;
	if (!scan.hookValues.has(name)) scan.hookValues.set(name, new Set());
	scan.hookValues.get(name).add(value);
}

function addAttrOccurrences(scan, text) {
	for (const m of text.matchAll(ATTR_OCCURRENCE)) {
		scan.attrs.add(m[1]);
		if (m[3] !== undefined) addHook(scan, m[1], m[3]);
	}
	for (const m of text.matchAll(DATASET)) scan.attrs.add(`data-${camelToKebab(m[1])}`);
}

const ID_DECL = /\bid\s*[=:]\s*["'`]([^"'`${\s]+)["'`]/g;
const TOKENISH = /^[a-zA-Z][\w.-]*$/;
const TOKENISH_PREFIX = /^[a-zA-Z][\w.-]*-$/;

function addIdPrefix(scan, id) {
	if (id.length < 6 || id.length > 40 || !TOKENISH.test(id)) return;
	for (let cut = 6; cut <= id.length; cut += 1)
		if (/[-_.]/.test(id[cut - 1])) scan.idPrefixes.add(id.slice(0, cut));
}

function addIdLiterals(scan, parts) {
	for (const part of parts) {
		if (part.expression) continue;
		addAttrOccurrences(scan, part.text);
		if (TOKENISH.test(part.text)) scan.ids.add(part.text);
		if (TOKENISH_PREFIX.test(part.text) && part.text.length >= 6) scan.idPrefixes.add(part.text);
		for (const m of part.text.matchAll(ID_DECL)) {
			scan.ids.add(m[1]);
			addIdPrefix(scan, m[1]);
		}
	}
}

export function scanPage(text) {
	const scan = emptyScan();
	let markup = text.replace(HTML_COMMENT, "");
	markup = markup.replace(SCRIPT_BLOCK, (all, body) => {
		const js = scanJs(body);
		addIdLiterals(scan, js.strings);
		addAttrOccurrences(scan, js.code);
		return " ";
	});
	addAttrOccurrences(scan, markup);
	for (const m of markup.matchAll(ID_ATTR)) scan.ids.add(m[1]);
	addIdLiterals(scan, []);
	return scan;
}

export function scanPageJs(text) {
	const scan = emptyScan();
	const js = scanJs(text);
	addIdLiterals(scan, js.strings);
	addAttrOccurrences(scan, js.code);
	return scan;
}

function mergePages(scans) {
	const out = emptyScan();
	for (const scan of scans) {
		for (const a of scan.attrs) out.attrs.add(a);
		for (const i of scan.ids) out.ids.add(i);
		for (const p of scan.idPrefixes) out.idPrefixes.add(p);
		for (const [name, values] of scan.hookValues)
			for (const value of values) addHook(out, name, value);
	}
	return out;
}

function resolves(corpus, kind, token) {
	if (kind === "attr") return corpus.attrs.has(token);
	if (corpus.ids.has(token)) return true;
	for (const prefix of corpus.idPrefixes) if (token.startsWith(prefix)) return true;
	return false;
}

export function collect(sources) {
	const attrs = new Map();
	const ids = new Map();
	const values = new Map();
	for (const { file, text } of sources) {
		const lineOf = lineIndex(text);
		const found = scanSelectorStrings(text, lineOf);
		for (const [kind, map] of [
			["attr", attrs],
			["id", ids],
		]) {
			for (const hit of found[`${kind}s`]) {
				if (!map.has(hit.token)) map.set(hit.token, { kind, staticRefs: [], dynamicRefs: [] });
				const entry = map.get(hit.token);
				const ref = { file, line: hit.line };
				if (hit.dynamic) entry.dynamicRefs.push(ref);
				else entry.staticRefs.push(ref);
			}
		}
		for (const hit of found.attrs) {
			if (!values.has(hit.token)) values.set(hit.token, { pinned: new Set(), generic: false });
			const entry = values.get(hit.token);
			if (hit.value) entry.pinned.add(hit.value);
			else if (!hit.dynamic) entry.generic = true;
		}
	}
	return { attrs, ids, values };
}

export function manifestOf(extracted) {
	const selectors = [];
	for (const map of [extracted.attrs, extracted.ids])
		for (const [token, entry] of map)
			if (entry.staticRefs.length > 0) selectors.push({ kind: entry.kind, token });
	selectors.sort((a, b) =>
		a.kind === b.kind ? a.token.localeCompare(b.token) : a.kind.localeCompare(b.kind),
	);
	return { schemaVersion: 1, generatedBy: "node scripts/check-dom-contract.mjs --update", selectors };
}

function allowIndex(allow) {
	const index = new Map();
	for (const entry of allow.entries ?? []) {
		if (index.has(entry.token)) index.get(entry.token).duplicate = true;
		index.set(entry.token, entry);
	}
	return index;
}

function fmtRefs(refs) {
	return refs.map((r) => `${r.file}:${r.line}`).join(", ");
}

export function evaluate({ e2e, page, allow, manifest, minSeen = MIN_SEEN }) {
	const findings = [];
	const warn = [];
	const add = (code, detail) => findings.push({ code, detail });
	const extracted = collect(e2e);
	if (extracted.attrs.size < minSeen.attrs || extracted.ids.size < minSeen.ids)
		add(
			CODES.SCAN_TOO_SMALL,
			`e2e 里只抽出 ${extracted.attrs.size} 个 data-* 属性 / ${extracted.ids.size} 个 #id（下限 ${minSeen.attrs}/${minSeen.ids}）—— 抽取器坏了与「没有违规」同形`,
		);
	if (extracted.ids.size === 0 || extracted.attrs.size === 0) return { findings, warn, extracted, resolved: new Map() };

	const corpus = mergePages(page);
	const allowMap = allowIndex(allow);
	const resolved = new Map();

	for (const [kind, map] of [
		["attr", extracted.attrs],
		["id", extracted.ids],
	]) {
		for (const [token, entry] of map) {
			const ok = resolves(corpus, kind, token);
			resolved.set(`${kind}:${token}`, ok);
			if (ok || allowMap.has(token)) continue;
			const refs = [...entry.staticRefs, ...entry.dynamicRefs];
			add(
				CODES.SELECTOR_UNRESOLVED,
				`${fmtRefs(refs)} 依赖 ${kind === "attr" ? `[${token}]` : `#${token}`}，但 ${PAGE_GLOB_DIRS.join(" / ")} 与 ${PAGE_JS_DIR}/*.js 里都没有它`,
			);
		}
	}

	for (const entry of allow.entries ?? []) {
		const key = `${entry.kind}:${entry.token}`;
		if (entry.duplicate)
			add(CODES.ALLOW_UNREASONED, `allow 里 ${entry.token} 登记了两次 —— 只留一条`);
		if (typeof entry.why !== "string" || entry.why.trim().length < MIN_REASON)
			add(CODES.ALLOW_UNREASONED, `allow 条目 ${key} 缺少 ${MIN_REASON} 字以上的 why`);
		const hits = extracted.attrs.get(entry.token) ?? extracted.ids.get(entry.token);
		if (!hits) {
			add(CODES.ALLOW_STALE, `allow 条目 ${key} 已无任何 e2e 引用 —— 删掉这条豁免`);
			continue;
		}
		if (entry.kind === "dynamic") {
			if (hits.dynamicRefs.length === 0)
				add(CODES.ALLOW_STALE, `allow 条目 ${key} 标为动态，但 e2e 里只剩静态引用 —— 按静态选择器登记`);
			continue;
		}
		if (entry.kind === "unresolved") {
			const now = resolved.get(`attr:${entry.token}`) ?? resolved.get(`id:${entry.token}`);
			if (now)
				add(CODES.ALLOW_STALE, `allow 条目 ${key} 标为不可解析，但现在页面里能解析到 —— 删掉这条豁免`);
			continue;
		}
		add(CODES.ALLOW_UNREASONED, `allow 条目 ${key} 的 kind=${JSON.stringify(entry.kind)} 只允许 dynamic / unresolved`);
	}

	const expected = manifestOf(extracted);
	const actual = normalizeManifest(manifest);
	const want = new Set(expected.selectors.map((s) => `${s.kind}:${s.token}`));
	const have = new Set((actual.selectors ?? []).map((s) => `${s.kind}:${s.token}`));
	const added = [...want].filter((k) => !have.has(k)).sort();
	const removed = [...have].filter((k) => !want.has(k)).sort();
	if (added.length || removed.length)
		add(
			CODES.MANIFEST_STALE,
			`${MANIFEST_PATH} 与 e2e 实际引用不一致：新增 ${added.length ? added.join(", ") : "无"}；过期 ${removed.length ? removed.join(", ") : "无"}（运行 node scripts/check-dom-contract.mjs --update 并核对页面）`,
		);

	for (const hook of WATCHED_HOOKS) {
		const used = extracted.values.get(hook);
		if (used?.generic) continue;
		for (const value of [...(corpus.hookValues.get(hook) ?? [])].sort())
			if (!used?.pinned.has(value))
				warn.push(
					`${CODES.DEAD_HOOK}: 页面声明了 [${hook}="${value}"]，但没有任何 e2e 选择器引用它（补断言，或清掉废弃钩子）`,
				);
	}

	return { findings, warn, extracted, resolved, corpus };
}

function normalizeManifest(manifest) {
	return { schemaVersion: manifest.schemaVersion, selectors: manifest.selectors ?? [] };
}

function manifestText(manifest) {
	const rows = manifest.selectors.map(
		(entry) => `\t\t{"kind": ${JSON.stringify(entry.kind)}, "token": ${JSON.stringify(entry.token)}}`,
	);
	return `{\n\t"schemaVersion": ${manifest.schemaVersion},\n\t"generatedBy": ${JSON.stringify(manifest.generatedBy)},\n\t"selectors": [\n${rows.join(",\n")}\n\t]\n}\n`;
}

async function walk(dir) {
	const out = [];
	const entries = await fs.readdir(dir, { withFileTypes: true });
	for (const entry of entries) {
		const file = path.join(dir, entry.name);
		if (entry.isDirectory()) out.push(...(await walk(file)));
		else if (entry.name.endsWith(".mjs")) out.push(file);
	}
	return out;
}

async function loadSources(files) {
	const out = [];
	for (const file of files) out.push({ file, text: await fs.readFile(path.join(ROOT, file), "utf8") });
	return out;
}

async function repoInputs() {
	const e2eFiles = (await walk(path.join(ROOT, E2E_GLOB_DIR))).map((f) => path.relative(ROOT, f)).sort();
	const pageFiles = [];
	for (const dir of PAGE_GLOB_DIRS)
		for (const name of (await fs.readdir(path.join(ROOT, dir))).sort())
			if (name.endsWith(".html")) pageFiles.push(path.join(dir, name));
	const jsFiles = (await fs.readdir(path.join(ROOT, PAGE_JS_DIR)))
		.filter((name) => name.endsWith(".js") && !name.startsWith("i18n.") && name !== "tailwind.css")
		.sort()
		.map((name) => path.join(PAGE_JS_DIR, name));
	const page = [];
	for (const file of pageFiles)
		page.push(scanPage(await fs.readFile(path.join(ROOT, file), "utf8")));
	for (const file of jsFiles)
		page.push(scanPageJs(await fs.readFile(path.join(ROOT, file), "utf8")));
	return {
		e2e: await loadSources(e2eFiles),
		page,
	};
}

async function loadJson(file) {
	try {
		return JSON.parse(await fs.readFile(path.join(ROOT, file), "utf8"));
	} catch (error) {
		if (error.code === "ENOENT") return { schemaVersion: 1, entries: [] };
		throw error;
	}
}

async function update() {
	const { e2e } = await repoInputs();
	const manifest = manifestOf(collect(e2e));
	await fs.writeFile(path.join(ROOT, MANIFEST_PATH), manifestText(manifest));
	console.log(`✅ 已写出 ${MANIFEST_PATH}（${manifest.selectors.length} 条静态选择器）`);
	return 0;
}

async function check() {
	const { e2e, page } = await repoInputs();
	const manifest = await loadJson(MANIFEST_PATH);
	const allow = await loadJson(ALLOW_PATH);
	const { findings, warn } = evaluate({ e2e, page, allow, manifest });
	for (const w of warn) console.warn(`⚠️  ${w}`);
	if (!findings.length) {
		console.log(
			`✅ DOM 契约一致：${manifest.selectors.length} 条静态选择器全部在页面/脚本里命中（豁免 ${allow.entries?.length ?? 0} 条）`,
		);
		return 0;
	}
	console.error(`✗ DOM 契约守卫发现 ${findings.length} 处问题：`);
	for (const f of findings) console.error(`  [${f.code}] ${f.detail}`);
	return 1;
}

function selfTest() {
	let failed = 0;
	const t = (name, ok, detail = "") => {
		if (ok) console.log(`  ✅ ${name}`);
		else {
			failed += 1;
			console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
		}
	};
	const fixture = (map) => Object.entries(map).map(([file, text]) => ({ file, text }));
	const E2E = fixture({
		"scripts/e2e/suites/a.mjs":
			'await page.locator("[data-task-id]").waitFor();\nawait page.locator("#task-title").click();\n',
		"scripts/e2e/suites/b.mjs": 'await page.locator(`[data-cap="${name}"]`).click();\n',
	});
	const FULL_PAGE = scanPage(
		'<p data-task-id="x" data-cap="x" id="task-title"></p><script>const id = "pb-value-" + key;</script>',
	);
	const NO_CAP = scanPage('<p data-task-id="x" id="task-title"></p>');
	const NO_ATTR = scanPage('<p data-cap="x" id="task-title"></p>');
	const manifest = (selectors) => ({ schemaVersion: 1, selectors });
	const base = {
		e2e: E2E,
		page: [FULL_PAGE],
		allow: { schemaVersion: 1, entries: [] },
		manifest: manifestOf(collect(E2E)),
		minSeen: { attrs: 1, ids: 1 },
	};
	const codes = (patch) => evaluate({ ...base, ...patch }).findings.map((f) => f.code);
	const details = (patch) => evaluate({ ...base, ...patch }).findings.map((f) => f.detail);

	t("① 静态命中（属性 + id 都在页面里）→ 绿", codes({}).length === 0, JSON.stringify(codes({})));
	t(
		"② 删掉页面里的属性 → SELECTOR_UNRESOLVED，报出 e2e 位置与选择器",
		codes({ page: [NO_ATTR] }).includes(CODES.SELECTOR_UNRESOLVED) &&
			details({ page: [NO_ATTR] }).some((d) => d.includes("a.mjs:1") && d.includes("[data-task-id]")),
	);
	t(
		"③ 动态选择器（模板拼装）未经豁免 → 红；登记 dynamic → 绿",
		codes({ page: [NO_CAP] }).includes(CODES.SELECTOR_UNRESOLVED) &&
			codes({
				page: [NO_CAP],
				allow: {
					schemaVersion: 1,
					entries: [{ kind: "dynamic", token: "data-cap", why: "取值来自 fixture 常量" }],
				},
			}).length === 0,
	);
	t(
		"④ 豁免已过期（e2e 不再引用）→ ALLOW_STALE",
		codes({
			allow: {
				schemaVersion: 1,
				entries: [{ kind: "dynamic", token: "data-gone", why: "取值来自 fixture 常量" }],
			},
		}).includes(CODES.ALLOW_STALE),
	);
	t(
		"④b 豁免标为 unresolved 但页面已能解析 → ALLOW_STALE",
		codes({
			allow: {
				schemaVersion: 1,
				entries: [{ kind: "unresolved", token: "data-task-id", why: "负面断言：该元素必须不存在" }],
			},
		}).includes(CODES.ALLOW_STALE),
	);
	t(
		"⑤ 清单与抽取结果不一致（少了/多了）→ MANIFEST_STALE 双向",
		codes({ manifest: manifest(manifestOf(collect(E2E)).selectors.slice(1)) }).includes(
			CODES.MANIFEST_STALE,
		) &&
			codes({ manifest: manifest([...manifestOf(collect(E2E)).selectors, { kind: "id", token: "ghost" }]) }).includes(
				CODES.MANIFEST_STALE,
			),
	);
	t(
		"⑥ 豁免缺理由 → ALLOW_UNREASONED",
		codes({
			page: [NO_CAP],
			allow: { schemaVersion: 1, entries: [{ kind: "dynamic", token: "data-cap", why: "x" }] },
		}).includes(CODES.ALLOW_UNREASONED),
	);
	t(
		"⑦ 抽取器失明（扫描面为空）→ SCAN_TOO_SMALL",
		codes({
			e2e: fixture({ "scripts/e2e/suites/empty.mjs": "export const x = 1;\n" }),
			minSeen: MIN_SEEN,
		}).includes(CODES.SCAN_TOO_SMALL),
	);
	t(
		"⑧ 注释/表达式里的选择器不算引用",
		!collect(fixture({ "scripts/e2e/x.mjs": '// page.locator("[data-retired]")\nconst y = `[data-tpl="${z}"]`;\n' }))
			.attrs.has("data-retired"),
	);
	t(
		"⑨ 页面动态拼 id（\"pb-value-\" + key）能解析静态选择器",
		collect(fixture({ "x.mjs": 'page.locator("#pb-value-project");' })).ids.size === 1 &&
			codes({}).length === 0,
	);
	t(
		"⑩ 页面 data-testid 无 e2e 引用 → DEAD_HOOK（WARN，不判红）",
		(() => {
			const res = evaluate({
				...base,
				page: [scanPage('<p data-task-id="x" data-cap="x" id="task-title" data-testid="old"></p>')],
			});
			return (
				res.findings.length === 0 &&
				res.warn.some((w) => w.includes(CODES.DEAD_HOOK) && w.includes('data-testid="old"'))
			);
		})(),
	);

	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log(
		"\n✅ 自测通过（静态命中 / 缺失定位 / 动态豁免 / 过期豁免 / 反向过期豁免 / 清单双向 / 缺理由 / 抽取器失明 / 注释不算引用 / 动态拼 id / 死钩子 WARN 十一态）",
	);
	return 0;
}

async function main(argv) {
	if (argv.includes("--update")) return update();
	return check();
}

if (DIRECT_RUN && SELF_TEST) process.exit(selfTest());

if (DIRECT_RUN)
	main(process.argv.slice(2)).then(
		(code) => process.exit(code),
		(error) => {
			console.error(error);
			process.exit(1);
		},
	);
