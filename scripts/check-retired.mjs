#!/usr/bin/env node
/* 已退役功能登记表（#961 / docs/lint-guards.md L15）
 * @guard scripts/check-retired.mjs#RETIRED_LIVE
 * @guard scripts/check-retired.mjs#RETIRED_ALLOW_STALE
 * @count node scripts/check-retired.mjs --report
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
	RETIRED_REGISTRY: "RETIRED_REGISTRY",
	RETIRED_SCAN_TOO_SMALL: "RETIRED_SCAN_TOO_SMALL",
};
export const KINDS = new Set(["endpoint", "field", "scope", "page", "localePrefix", "table", "env", "file"]);

const TABLE_FILES = new Set(["internal/store/schema.sql", "internal/store/migrate.go"]);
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
	return new RegExp(`${escapeRe(id)}(?![A-Za-z0-9_])`);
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
	for (const entry of prefixes) {
		let parsed;
		try {
			parsed = parseLocale(text, rel).entries;
		} catch {
			return [{ file: rel, line: 1, id: entry.id, kind: entry.kind, unparsable: true }];
		}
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

	for (const entry of entries) {
		const allow = Array.isArray(entry.allow) ? entry.allow : [];
		const allowedFiles = new Set();
		for (const a of allow) {
			const where = `${entry.id} → ${a?.file}`;
			if (a?.file !== undefined) allowedFiles.add(a.file);
			if (typeof a?.reason !== "string" || a.reason.trim().length < 8) {
				failures.push({ kind: CODES.RETIRED_ALLOW_BAD, message: `${where}：allow 条目必须写理由（≥8 字）` });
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
				message: `${h.file}:${h.line} 仍出现已退役的 ${h.kind}「${h.id}」（决策 ${entry.decision}）——漏删一处，或把它登记成带理由与证人的负例`,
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

function listFiles(root) {
	const out = execFileSync("git", ["ls-files", "-z", "--cached", "--others", "--exclude-standard"], { cwd: root, encoding: "utf8" });
	return out
		.split("\0")
		.filter(Boolean)
		.filter((f) => f !== REGISTRY_FILE && !EXCLUDED_PREFIXES.some((p) => f.startsWith(p)))
		.filter((f) => LITERAL_EXTS.has(path.extname(f)) || LITERAL_BASENAMES.has(f))
		.sort();
}

export function loadRegistry(root) {
	const text = readFileSync(path.join(root, REGISTRY_FILE), "utf8");
	return JSON.parse(text);
}

function collect(root) {
	const registry = loadRegistry(root);
	const entries = registry.entries ?? [];
	const files = listFiles(root);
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
	return { registry, texts, hits, files, localeFiles };
}

function main() {
	const root = path.resolve(process.argv.find((a) => a.startsWith("--root="))?.slice(7) ?? ROOT);
	const reportOnly = process.argv.includes("--report");
	const { registry, texts, hits, files, localeFiles } = collect(root);
	const res = evaluate({ registry, hits, texts, filesScanned: files.length, localeFiles });
	const c = res.counts;
	console.log(`🔍 退役登记表：${c.entries} 条退役项 · ${c.allows} 条负例白名单 · 扫 ${c.files} 个文件 / ${c.localeFiles} 份 locale · 命中 ${c.hits} 处`);
	if (res.ok) {
		console.log("✅ 退役登记表：所有命中都落在带理由与证人的负例白名单里，且白名单没有过期");
		return 0;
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
	return reportOnly ? 0 : 1;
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
	const base = {
		schemaVersion: 1,
		entries: [
			{
				kind: "endpoint",
				id: EP,
				decision: "V4-D7",
				at: "2026-11-25",
				allow: [{ file: "server_test.go", reason: "负例：断言端点已下线", witness: "TestRetiredGone" }],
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
		const noReason = { ...base, entries: [{ ...base.entries[0], allow: [{ file: "server_test.go", reason: "", witness: "TestRetiredGone" }] }] };
		const res = evaluate({ registry: noReason, hits: negative, texts, filesScanned: 400, localeFiles: 4, floors: FIXTURE_FLOORS });
		check("red: allow 没有理由 ⇒ 不许当豁免", !res.ok && res.failures.some((f) => f.kind === CODES.RETIRED_ALLOW_BAD), JSON.stringify(res.failures));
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
