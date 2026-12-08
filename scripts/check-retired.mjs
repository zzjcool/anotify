#!/usr/bin/env node
/* 已退役功能登记表（#961 / docs/lint-guards.md L20）
 * @guard scripts/check-retired.mjs#RETIRED_LIVE
 * @guard scripts/check-retired.mjs#RETIRED_ALLOW_STALE
 * @guard scripts/check-retired.mjs#RETIRED_ALLOW_DRIFT
 * @count node scripts/check-retired.mjs --report
 *
 * 三种匹配面：
 *   · 文本：`endpoint` / `field` / `scope` / `localePrefix` / `table` / `file` 的字面量出现在扫描面里；
 *     `env` 的 id 允许 `_` 续写：登记的是完整变量名时，带额外 `_` 后缀的变体也算命中（不允许续写的话，登记项会因为一个下划线而永远不落网）。
 *   · 存在：`page` / `file` 命中 `git ls-files` 里的真实路径 —— 把退役页面/文件原样加回来不写它的名字，
 *     文本匹配抓不到；光靠文本等于「重建文件不红，只有别人恰好写了指向它的链接才红」。
 *   · allow 的粒度是「文件 × 钉住的命中数」（`hits: n`）：同一文件里再多一处同类命中即红，
 *     不只是「这个文件出现过一次就永久放行」。
 */
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { parseLocale } from "./check-i18n-keys.mjs";
import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const REGISTRY_FILE = ".anotify/retired.json";
export const CODES = {
	RETIRED_LIVE: "RETIRED_LIVE",
	RETIRED_ALLOW_STALE: "RETIRED_ALLOW_STALE",
	RETIRED_ALLOW_BAD: "RETIRED_ALLOW_BAD",
	RETIRED_ALLOW_DRIFT: "RETIRED_ALLOW_DRIFT",
	RETIRED_REGISTRY: "RETIRED_REGISTRY",
	RETIRED_LOCALE_UNPARSABLE: "RETIRED_LOCALE_UNPARSABLE",
	RETIRED_SCAN_TOO_SMALL: "RETIRED_SCAN_TOO_SMALL",
};
export const KINDS = new Set(["endpoint", "field", "scope", "page", "localePrefix", "table", "env", "file"]);

const TABLE_FILES = new Set(["internal/store/schema.sql", "internal/store/migrate.go"]);
export const PAGE_DIR = "web-src/pages";
export const EXISTENCE_KINDS = new Set(["page", "file"]);
export const LOCALE_DIR = "web-src/locales";
const LITERAL_EXTS = new Set([".go", ".mjs", ".js", ".ts", ".html", ".css", ".sh", ".yml", ".yaml", ".sql", ".json", ".example", ".toml"]);
const LITERAL_BASENAMES = new Set(["Makefile", "Dockerfile", "Dockerfile.anode", ".gitignore", ".dockerignore", ".golangci.yml"]);
const EXCLUDED_PREFIXES = ["docs/", "web/vendor/", "internal/server/dist/", "node_modules/", ".pi-subagents/", "dist/"];

export const FLOORS = { entries: 5, files: 300, localeFiles: 4 };

const escapeRe = (s) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

/** 每种 kind 的匹配器（纯函数，自测直接喂文本）。 */
export function matcherFor(entry) {
	const id = String(entry.id ?? "");
	if (id === "") throw new Error("退役条目缺少 id");
	if (!KINDS.has(entry.kind)) throw new Error(`退役条目 ${id} 的 kind「${entry.kind}」不在 ${[...KINDS].join("/")} 里`);
	if (entry.kind === "field" || entry.kind === "table") return new RegExp(`\\b${escapeRe(id)}\\b`);
	if (entry.kind === "env") return new RegExp(`\\b${escapeRe(id)}(?![A-Za-z0-9])`);
	return new RegExp(`${escapeRe(id)}(?![A-Za-z0-9_])`);
}

/** page / file：退役路径重新出现在 `git ls-files` 里就是命中（报在路径上，不受文件内容影响）。 */
export function scanExistence(paths, entries) {
	const hits = [];
	for (const entry of entries) {
		if (!EXISTENCE_KINDS.has(entry.kind)) continue;
		const want = entry.kind === "page" ? `${PAGE_DIR}/${entry.id}` : entry.id;
		for (const p of paths) {
			const matched = entry.kind === "page" ? p === want : p === want || p.endsWith(`/${want}`);
			if (matched) hits.push({ file: p, line: 1, id: entry.id, kind: entry.kind, exists: true });
		}
	}
	return hits;
}

/** 逐个字面量 kind 的扫描：返回 [{file, line, id, kind}]。 */
export function scanText(rel, text, entries) {
	const hits = [];
	const lines = text.split("\n");
	for (const entry of entries) {
		if (entry.kind === "localePrefix") continue;
		if (entry.kind === "table" && !TABLE_FILES.has(rel)) continue;
		const re = matcherFor(entry);
		for (let i = 0; i < lines.length; i++) {
			if (re.test(lines[i])) hits.push({ file: rel, line: i + 1, id: entry.id, kind: entry.kind });
		}
	}
	return hits;
}

/** localePrefix：按扁平 key 比对（删一半的命名空间比整串字面量更常见）。 */
export function scanLocaleText(rel, text, entries) {
	const hits = [];
	const prefixes = entries.filter((e) => e.kind === "localePrefix");
	if (prefixes.length === 0) return hits;
	let parsed;
	try {
		parsed = parseLocale(text, rel).entries;
	} catch (e) {
		return [{ file: rel, line: 1, kind: "localePrefix", unparsable: true, message: e.message }];
	}
	for (const entry of prefixes) {
		for (const [key, slot] of parsed) {
			if (key.startsWith(entry.id)) hits.push({ file: rel, line: slot.line, id: entry.id, kind: entry.kind });
		}
	}
	return hits;
}

function validateRegistry(registry) {
	const failures = [];
	if (!Array.isArray(registry?.entries)) return [{ kind: CODES.RETIRED_REGISTRY, message: "登记表缺少 entries 数组" }];
	const seen = new Set();
	for (const entry of registry.entries) {
		if (!KINDS.has(entry?.kind)) {
			failures.push({ kind: CODES.RETIRED_REGISTRY, message: `条目 ${entry?.id ?? "(无 id)"} 的 kind「${entry?.kind}」不在 ${[...KINDS].join("/")} 里` });
			continue;
		}
		if (typeof entry.id !== "string" || entry.id === "") {
			failures.push({ kind: CODES.RETIRED_REGISTRY, message: `条目 kind=${entry.kind} 缺少 id` });
			continue;
		}
		if (!/^V\d+-D\d+$/.test(String(entry.decision ?? ""))) {
			failures.push({ kind: CODES.RETIRED_REGISTRY, message: `条目 ${entry.id} 的 decision「${entry.decision}」不是 V<n>-D<n> 形态` });
		}
		if (!/^\d{4}-\d{2}-\d{2}$/.test(String(entry.at ?? ""))) {
			failures.push({ kind: CODES.RETIRED_REGISTRY, message: `条目 ${entry.id} 的 at「${entry.at}」不是 YYYY-MM-DD` });
		}
		if (seen.has(entry.id)) failures.push({ kind: CODES.RETIRED_REGISTRY, message: `条目 ${entry.id} 重复登记` });
		seen.add(entry.id);
	}
	return failures;
}

/**
 * @guard scripts/check-retired.mjs#RETIRED_LIVE
 * @guard scripts/check-retired.mjs#RETIRED_ALLOW_STALE
 */
export function evaluate({ registry, hits, texts, filesScanned, localeFiles, floors = FLOORS }) {
	const failures = [...validateRegistry(registry)];
	const entries = Array.isArray(registry?.entries) ? registry.entries.filter((e) => KINDS.has(e?.kind)) : [];
	const hitsByFile = new Map();
	for (const h of hits) {
		if (!hitsByFile.has(h.file)) hitsByFile.set(h.file, []);
		hitsByFile.get(h.file).push(h);
	}

	for (const h of hits) {
		if (!h.unparsable) continue;
		failures.push({
			kind: CODES.RETIRED_LOCALE_UNPARSABLE,
			message: `${h.file}:${h.line} 的 locale 解析失败（${h.message}）—— localePrefix 判据对整份文件失效，不许当成「没有命中」`,
		});
	}

	for (const entry of entries) {
		const allow = Array.isArray(entry.allow) ? entry.allow : [];
		const allowedFiles = new Set();
		for (const a of allow) {
			const where = `${entry.id} → ${a?.file}`;
			if (a?.file !== undefined) allowedFiles.add(a.file);
			if (typeof a?.reason !== "string" || a.reason.trim().length < 8) {
				failures.push({ kind: CODES.RETIRED_ALLOW_BAD, message: `${where}：allow 条目必须写理由（≥8 字）` });
			}
			const pinned = a?.hits;
			if (!Number.isInteger(pinned) || pinned < 1) {
				failures.push({
					kind: CODES.RETIRED_ALLOW_BAD,
					message: `${where}：allow 必须钉住该文件里的命中数（hits: 正整数）—— 不钉的话同一文件里新增的同类命中会被一并放行`,
				});
			}
			if (typeof a?.witness !== "string" || a.witness.trim() === "") {
				failures.push({ kind: CODES.RETIRED_ALLOW_BAD, message: `${where}：allow 条目必须给证人符号（witness）` });
				continue;
			}
			const text = texts.get(a.file);
			if (text === undefined) {
				failures.push({ kind: CODES.RETIRED_ALLOW_STALE, message: `${where}：文件不存在或不在扫描面（删掉这条 allow）` });
				continue;
			}
			const own = (hitsByFile.get(a.file) ?? []).filter((h) => h.id === entry.id);
			if (own.length === 0) {
				failures.push({ kind: CODES.RETIRED_ALLOW_STALE, message: `${where}：该文件里已没有「${entry.id}」——负例消失，删掉这条 allow` });
			} else if (Number.isInteger(pinned) && pinned >= 1 && own.length !== pinned) {
				failures.push({
					kind: CODES.RETIRED_ALLOW_DRIFT,
					message: `${where}：allow 钉住 ${pinned} 处命中，实测 ${own.length} 处（行 ${own.map((h) => h.line).join(",")}）—— 新增/消失的命中点要逐条核对，并把 hits 改成实测值`,
				});
			}
			if (!text.includes(a.witness)) {
				failures.push({ kind: CODES.RETIRED_ALLOW_STALE, message: `${where}：证人符号「${a.witness}」不在了——allow 已过期` });
			}
		}
		for (const h of hits) {
			if (h.id !== entry.id) continue;
			if (allowedFiles.has(h.file)) continue;
			failures.push({
				kind: CODES.RETIRED_LIVE,
				message: h.exists
					? `${h.file} 就是已退役的 ${h.kind}「${h.id}」（决策 ${entry.decision}）——文件本身又回来了，不是「文本里提到」`
					: `${h.file}:${h.line} 仍出现已退役的 ${h.kind}「${h.id}」（决策 ${entry.decision}）——漏删一处，或把它登记成带理由与证人的负例`,
			});
		}
	}

	if (entries.length < floors.entries) {
		failures.push({ kind: CODES.RETIRED_SCAN_TOO_SMALL, message: `登记表只有 ${entries.length} 条（下限 ${FLOORS.entries}）—— 登记面坏了，不是通过` });
	}
	if (filesScanned < floors.files) {
		failures.push({ kind: CODES.RETIRED_SCAN_TOO_SMALL, message: `只扫到 ${filesScanned} 个文件（下限 ${FLOORS.files}）—— 扫描面坏了` });
	}
	if (localeFiles < floors.localeFiles) {
		failures.push({ kind: CODES.RETIRED_SCAN_TOO_SMALL, message: `只扫到 ${localeFiles} 份 locale（下限 ${FLOORS.localeFiles}）` });
	}
	return { ok: failures.length === 0, failures, counts: { entries: entries.length, files: filesScanned, localeFiles, hits: hits.length, allows: entries.reduce((n, e) => n + (Array.isArray(e.allow) ? e.allow.length : 0), 0) } };
}

function listRepoPaths(root) {
	const out = execFileSync("git", ["ls-files", "-z", "--cached", "--others", "--exclude-standard"], { cwd: root, encoding: "utf8" });
	return out.split("\0").filter(Boolean).sort();
}

function listFiles(root, paths = listRepoPaths(root)) {
	return paths
		.filter((f) => f !== REGISTRY_FILE && !EXCLUDED_PREFIXES.some((p) => f.startsWith(p)))
		.filter((f) => LITERAL_EXTS.has(path.extname(f)) || LITERAL_BASENAMES.has(f));
}

export function loadRegistry(root) {
	const text = readFileSync(path.join(root, REGISTRY_FILE), "utf8");
	return JSON.parse(text);
}

function collect(root) {
	const registry = loadRegistry(root);
	const entries = registry.entries ?? [];
	const paths = listRepoPaths(root);
	const files = listFiles(root, paths);
	const texts = new Map();
	const hits = [];
	let localeFiles = 0;
	for (const rel of files) {
		const text = readFileSync(path.join(root, rel), "utf8");
		texts.set(rel, text);
		hits.push(...scanText(rel, text, entries));
		if (rel.startsWith(`${LOCALE_DIR}/`)) {
			localeFiles += 1;
			hits.push(...scanLocaleText(rel, text, entries));
		}
	}
	hits.push(...scanExistence(paths, entries));
	return { registry, texts, hits, files, localeFiles };
}

/**
 * @guard scripts/check-retired.mjs#RETIRED_REGISTRY
 */
export function exitCodeFor(res, { reportOnly = false } = {}) {
	if (res.ok) return 0;
	if (res.failures.some((f) => f.kind === CODES.RETIRED_REGISTRY)) return 2;
	return reportOnly ? 0 : 1;
}

function main() {
	const root = path.resolve(process.argv.find((a) => a.startsWith("--root="))?.slice(7) ?? ROOT);
	const reportOnly = process.argv.includes("--report");
	const { registry, texts, hits, files, localeFiles } = collect(root);
	const res = evaluate({ registry, hits, texts, filesScanned: files.length, localeFiles });
	const code = exitCodeFor(res, { reportOnly });
	const c = res.counts;
	console.log(`🔍 退役登记表：${c.entries} 条退役项 · ${c.allows} 条负例白名单 · 扫 ${c.files} 个文件 / ${c.localeFiles} 份 locale · 命中 ${c.hits} 处`);
	const idle = (registry.entries ?? []).filter(
		(e) => KINDS.has(e?.kind) && !hits.some((h) => h.id === e.id) && !(Array.isArray(e.allow) && e.allow.length > 0),
	);
	if (idle.length) {
		console.log(`   ℹ️ 0 命中且 0 allow：${idle.map((e) => `${e.kind}:${e.id}`).join("、")}（退役后 0 命中是常态；列在这里是为了核对每个 id 的形状真能匹配到人写的形态）`);
	}
	if (res.ok) {
		console.log("✅ 退役登记表：所有命中都落在带理由与证人的负例白名单里，且白名单没有过期");
		return code;
	}
	const byKind = new Map();
	for (const f of res.failures) {
		if (!byKind.has(f.kind)) byKind.set(f.kind, []);
		byKind.get(f.kind).push(f.message);
	}
	console.error(`❌ 退役登记表：${res.failures.length} 处问题`);
	for (const [kind, list] of byKind) {
		console.error(`  · [${kind}]`);
		for (const m of list.slice(0, 40)) console.error(`    - ${m}`);
		if (list.length > 40) console.error(`    … 其余 ${list.length - 40} 处同类`);
	}
	console.error("");
	console.error(`  改法：删掉残留；确属负例就在 ${REGISTRY_FILE} 的该条目 allow 里登记 {file, reason, witness}。`);
	console.error("  白名单过期（负例消失 / 证人不见 / 文件不在扫描面）同样是红 —— 删掉那条 allow。");
	if (code === 2) console.error(`  ${CODES.RETIRED_REGISTRY} 是登记表自身坏了（不是扫描命中）—— 先把它改回合法形态再跑。`);
	return code;
}

export function selfTest() {
	let failed = 0;
	const check = (name, cond, detail = "") => {
		console.log(`${cond ? "✅" : "❌"} ${name}${cond ? "" : ` —— ${detail}`}`);
		if (!cond) failed += 1;
	};
	const FIXTURE_FLOORS = { entries: 1, files: 1, localeFiles: 1 };
	const EP = "/v1/dev" + "ices";
	const SCOPE = "notify:" + "receive";
	const ENV_PREFIX = "ANOTIFY_" + "VAPID";
	const ENV_PUBLIC = `${ENV_PREFIX}_PUB` + "LIC_KEY";
	const ENV_PRIVATE = `${ENV_PREFIX}_PRI` + "VATE_KEY";
	const PAGE_ID = "receiv" + "ers.html";
	const FILE_ID = "vap" + "id.json";
	const base = {
		schemaVersion: 1,
		entries: [
			{
				kind: "endpoint",
				id: EP,
				decision: "V4-D7",
				at: "2026-11-25",
				allow: [{ file: "server_test.go", reason: "负例：断言端点已下线", witness: "TestRetiredGone", hits: 1 }],
			},
		],
	};
	const texts = new Map([["server_test.go", `func TestRetiredGone() {\n\t// ${EP} 不再注册\n}`]]);
	const live = [{ file: "mux.go", line: 3, id: EP, kind: "endpoint" }];
	const negative = [{ file: "server_test.go", line: 2, id: EP, kind: "endpoint" }];

	{
		const res = evaluate({ registry: base, hits: [...live, ...negative], texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: 白名单之外还有一处命中", !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_LIVE && f.message.includes("mux.go:3")), JSON.stringify(res.failures));
	}
	{
		const res = evaluate({ registry: base, hits: negative, texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("green: 命中全在负例白名单里", res.ok, JSON.stringify(res.failures));
	}
	{
		const stale = { ...base, entries: [{ ...base.entries[0], allow: [{ ...base.entries[0].allow[0], witness: "TestGone" }] }] };
		const res = evaluate({ registry: stale, hits: negative, texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: 证人符号不见 ⇒ 白名单过期", !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_ALLOW_STALE && f.message.includes("证人")), JSON.stringify(res.failures));
	}
	{
		const res = evaluate({ registry: base, hits: [], texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: 负例消失（文件里已没有该 id）⇒ 白名单过期", !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_ALLOW_STALE && f.message.includes("负例消失")), JSON.stringify(res.failures));
	}
	{
		const ghost = { ...base, entries: [{ ...base.entries[0], allow: [{ file: "gone.go", reason: "负例：断言端点已下线", witness: "x" }] }] };
		const res = evaluate({ registry: ghost, hits: [], texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: allow 指向不在扫描面的文件", !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_ALLOW_STALE && f.message.includes("不在扫描面")), JSON.stringify(res.failures));
	}
	{
		const noReason = { ...base, entries: [{ ...base.entries[0], allow: [{ file: "server_test.go", reason: "", witness: "TestRetiredGone", hits: 1 }] }] };
		const res = evaluate({ registry: noReason, hits: negative, texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: allow 没有理由 ⇒ 不许当豁免", !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_ALLOW_BAD), JSON.stringify(res.failures));
	}
	{
		const noPin = { ...base, entries: [{ ...base.entries[0], allow: [{ file: "server_test.go", reason: "负例：断言端点已下线", witness: "TestRetiredGone" }] }] };
		const res = evaluate({ registry: noPin, hits: negative, texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: allow 没钉命中数 ⇒ 同一文件里新增命中会被一并放行", !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_ALLOW_BAD && f.message.includes("hits")), JSON.stringify(res.failures));
	}
	{
		const second = { file: "server_test.go", line: 3, id: EP, kind: "endpoint" };
		const res = evaluate({ registry: base, hits: [...negative, second], texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: 白名单文件里多了第 2 处命中 ⇒ allow 命中数漂移", !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_ALLOW_DRIFT && f.message.includes("钉住 1")), JSON.stringify(res.failures));
	}
	{
		const bad = { entries: [{ kind: "nope", id: "x", decision: "V4-D7", at: "2026-11-25" }, { kind: "env", id: "y", decision: "later", at: "11月" }] };
		const res = evaluate({ registry: bad, hits: [], texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: 未知 kind / 非 V<n>-D<n> 决策 / 非日期 ⇒ 登记表自身红", !res.ok && res.failures.filter((f) => f.kind === CODES.RETIRED_REGISTRY).length >= 3, JSON.stringify(res.failures));
	}
	{
		const res = evaluate({ registry: { entries: [] }, hits: [], texts, filesScanned: 3, localeFiles: 1 });
		check("red: 扫描面/登记表塌了 ⇒ RETIRED_SCAN_TOO_SMALL", res.failures.filter((f) => f.kind === CODES.RETIRED_SCAN_TOO_SMALL).length === 3, JSON.stringify(res.failures));
	}
	{
		const bad = { entries: [{ kind: "localePrefix", id: "gone.", decision: "V4-D7", at: "2026-11-25" }] };
		const hits = scanLocaleText("web-src/locales/zh-CN.yaml", "fallen:\n\tgone.other: y\n", bad.entries);
		const res = evaluate({ registry: bad, hits, texts: new Map(), filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check(
			"red: locale 解析失败 ⇒ 报在文件上、不栽给某个 localePrefix 条目",
			!res.ok && hits.length === 1 && hits[0].id === undefined && res.failures.some((f) => f.kind === CODES.RETIRED_LOCALE_UNPARSABLE && f.message.includes("zh-CN.yaml:1") && !f.message.includes("gone.")),
			JSON.stringify([hits, res.failures]),
		);
	}
	{
		const broken = evaluate({ registry: { entries: [{ kind: "nope", id: "x" }] }, hits: [], texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		const violating = evaluate({ registry: base, hits: [...live, ...negative], texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		const ok = evaluate({ registry: base, hits: negative, texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check(
			"退出码：登记表自身坏了退 2（报告模式也退 2）；普通命中退 1；绿退 0",
			exitCodeFor(broken, { reportOnly: true }) === 2 && exitCodeFor(violating, { reportOnly: true }) === 0 && exitCodeFor(violating) === 1 && exitCodeFor(ok) === 0,
			JSON.stringify([exitCodeFor(broken, { reportOnly: true }), exitCodeFor(violating), exitCodeFor(ok)]),
		);
	}
	{
		const e = [{ kind: "table", id: "gone_tbl", decision: "V4-D7", at: "2026-11-25" }];
		const schema = scanText("internal/store/schema.sql", "CREATE TABLE gone_tbl (id TEXT);\n", e);
		const other = scanText("internal/store/handlers.go", "SELECT * FROM gone_tbl\n", e);
		check("table: 只在 schema.sql / migrate.go 里算命中", schema.length === 1 && other.length === 0, JSON.stringify([schema, other]));
	}
	{
		const e = [{ kind: "endpoint", id: EP, decision: "V4-D7", at: "2026-11-25" }];
		const hit = scanText("a.go", `mux.Handle("${EP}", h)\nmux.Handle("${EP}2", h)\n`, e);
		check("endpoint: 命中退役路径但不误伤同前缀的更长子路径", hit.length === 1 && hit[0].line === 1, JSON.stringify(hit));
	}
	{
		const e = [{ kind: "localePrefix", id: "gone.", decision: "V4-D7", at: "2026-11-25" }];
		const yaml = "gone:\n  pair:\n    title: x\n  other: y\nkeys:\n  scope:\n    send: y\n";
		const hits = scanLocaleText("web-src/locales/zh-CN.yaml", yaml, e);
		check("localePrefix: 按扁平 key 前缀命中，且带真实行号", hits.length === 2 && hits[0].line === 3, JSON.stringify(hits));
	}
	{
		const e = [{ kind: "scope", id: SCOPE, decision: "V4-D7", at: "2026-11-25" }];
		const hits = scanText("a.mjs", `scopes: ["${SCOPE}"]\n`, e);
		check("scope: 冒号 id 不被词边界吃掉", hits.length === 1, JSON.stringify(hits));
	}
	{
		const e = [{ kind: "env", id: ENV_PREFIX, decision: "V4-D7", at: "2026-11-25" }];
		const hits = scanText("docker-compose.yml", `environment:\n  ${ENV_PUBLIC}: "abc"\n  OTHER_${ENV_PREFIX}: "x"\n`, e);
		check("env: 前缀能拓到带下划线后缀的真实变量名（_ 续写不算新词）", hits.length === 1 && hits[0].line === 2, JSON.stringify(hits));
	}
	{
		const e = [{ kind: "env", id: ENV_PRIVATE, decision: "V4-D7", at: "2026-11-25" }];
		const hits = scanText("a.env", `${ENV_PRIVATE}="k" # 旧部署\n${ENV_PRIVATE}PAIR="x"\n`, e);
		check("env: 显式变量名命中，且不误伤更长的标识符", hits.length === 1 && hits[0].line === 1, JSON.stringify(hits));
	}
	{
		const e = [{ kind: "page", id: PAGE_ID, decision: "V4-D7", at: "2026-11-25" }];
		const back = scanExistence([`web-src/pages/${PAGE_ID}`], e);
		const elsewhere = scanExistence([`docs/reports/${PAGE_ID}`], e);
		const res = evaluate({ registry: { entries: e }, hits: back, texts: new Map(), filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("page: 页面文件被原样加回来（内容一个字没提它）就判红", back.length === 1 && elsewhere.length === 0 && !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_LIVE && f.message.includes("文件本身")), JSON.stringify([back, elsewhere, res.failures]));
	}
	{
		const e = [{ kind: "file", id: FILE_ID, decision: "V4-D7", at: "2026-11-25" }];
		const back = scanExistence([`deploy/${FILE_ID}`], e);
		const unused = scanExistence(["deploy/other.json"], e);
		check("file: 退役文件名重新入库即命中（绝对路径或子目录下的同名文件）", back.length === 1 && unused.length === 0, JSON.stringify([back, unused]));
	}

	const root = ROOT;
	try {
		const real = loadRegistry(root);
		const files = listFiles(root);
		check("真实登记表可解析，扫描面非空", Array.isArray(real.entries) && files.length >= FLOORS.files, JSON.stringify({ entries: real.entries?.length, files: files.length }));
	} catch (e) {
		check("真实登记表可解析", false, String(e));
	}
	return failed === 0;
}

const isDirectRun = runsAsMain(import.meta.url);
if (isDirectRun) {
	const unknown = process.argv.slice(2).filter((a) => a !== "--self-test" && a !== "--report" && !a.startsWith("--root="));
	if (unknown.length) {
		console.error(`✗ check-retired：不认识的参数 ${unknown.join(" ")}`);
		process.exit(2);
	}
	if (process.argv.includes("--self-test")) process.exit(selfTest() ? 0 : 1);
	else {
		try {
			process.exit(main());
		} catch (e) {
			console.error(e);
			process.exit(2);
		}
	}
}
