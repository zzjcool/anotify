#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const ENTRY_DOC = "docs/README.md";
export const ENTRY_HEADING = /^##\s+3[.、]/;
export const ANY_HEADING = /^##\s/;
export const DOCS_PREFIX = "docs/";
export const ROOT_DOC_FILES = ["CHANGELOG.md"];

export const UNLISTED = [
	{
		match: "docs/reports/**",
		reason: "事故/交付的取证快照，只读归档；入口是 README §3 的 `reports/` 行，逐份登记会让每一轮报告都要改入口表",
	},
	{
		match: "docs/history/**",
		reason: "更早的档案与已迁移台账，只读归档；入口是 README §3 的 `history/` 行",
	},
	{
		match: "docs/contracts/**",
		reason: "冻结契约，文件数与行数另有棘轮（scripts/check-comment-density.mjs 基线里的 docs.contracts，超出报 DOC_DIR_OVER）；入口是 README §3 的 `contracts/` 行",
	},
];

export const CODES = {
	UNLISTED: "DOC_INDEX_UNLISTED",
	DEAD_LINK: "DOC_INDEX_DEAD_LINK",
	UNLISTED_STALE: "DOC_INDEX_UNLISTED_STALE",
	UNLISTED_NO_REASON: "DOC_INDEX_UNLISTED_NO_REASON",
	SCAN_EMPTY: "DOC_INDEX_SCAN_EMPTY",
};

export const FLOORS = { files: 100, links: 6 };

const LINK_RE = /\[[^\]]*\]\(([^)\s]+)\)/g;

function escapeRe(text) {
	return text.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

export function matchGlob(glob, file) {
	if (glob.endsWith("/**")) {
		const prefix = glob.slice(0, -2);
		return file.startsWith(prefix) && file.length > prefix.length;
	}
	if (!glob.includes("*")) return file === glob;
	const parts = glob.split("*").map(escapeRe);
	return new RegExp(`^${parts.join("[^/]*")}$`).test(file);
}

export function isDocFile(file) {
	if (file === ENTRY_DOC) return false;
	if (ROOT_DOC_FILES.includes(file)) return true;
	return file.startsWith(DOCS_PREFIX) && file.endsWith(".md");
}

export function entryLinkTargets(markdown) {
	const out = [];
	let inSection = false;
	for (const line of String(markdown).split("\n")) {
		if (!inSection) {
			if (ENTRY_HEADING.test(line)) inSection = true;
			continue;
		}
		if (ANY_HEADING.test(line)) break;
		LINK_RE.lastIndex = 0;
		let m;
		while ((m = LINK_RE.exec(line)) !== null) out.push(m[1]);
	}
	return out;
}

export function resolveLink(target) {
	if (/^(?:[a-zA-Z][a-zA-Z0-9+.-]*:|#|\/)/.test(target)) return null;
	const clean = target.split("#")[0].trim();
	if (!clean) return null;
	const resolved = path.posix.normalize(path.posix.join("docs", clean));
	if (resolved === ".." || resolved.startsWith("../")) return null;
	return resolved;
}

export function exitCode(findings) {
	if (findings.some((f) => f.code === CODES.SCAN_EMPTY)) return 2;
	return findings.length ? 1 : 0;
}

export function classifyFile(file, { links, unlisted }) {
	if (links.has(file)) return { state: "LISTED", via: file };
	for (const entry of unlisted) if (matchGlob(entry.match, file)) return { state: "UNLISTED_OK", via: entry.match };
	return { state: "UNLISTED", via: null };
}

export function evaluate({ tracked, readmeText, unlisted = UNLISTED, floors = FLOORS }) {
	const findings = [];
	const links = new Set();
	const dirs = [];
	const external = [];
	for (const raw of entryLinkTargets(readmeText)) {
		const resolved = resolveLink(raw);
		if (resolved === null) {
			external.push(raw);
			continue;
		}
		const isDir = raw.split("#")[0].endsWith("/");
		if (isDir) {
			dirs.push(resolved.endsWith("/") ? resolved : `${resolved}/`);
			continue;
		}
		if (!tracked.has(resolved)) {
			findings.push({ code: CODES.DEAD_LINK, detail: `入口表链接 \`${raw}\` 解析到 ${resolved}，它不在 git ls-files 里` });
			continue;
		}
		links.add(resolved);
	}
	for (const dir of dirs) {
		if (![...tracked].some((f) => f.startsWith(dir))) {
			findings.push({ code: CODES.DEAD_LINK, detail: `入口表的目录行 \`${dir}\` 下没有任何被跟踪文件` });
		}
	}
	const files = [...tracked].filter(isDocFile).sort();
	const states = { LISTED: 0, UNLISTED_OK: 0, UNLISTED: 0 };
	const hits = new Map(unlisted.map((e) => [e, 0]));
	for (const file of files) {
		const verdict = classifyFile(file, { links, unlisted });
		states[verdict.state]++;
		if (verdict.state === "UNLISTED") {
			findings.push({
				code: CODES.UNLISTED,
				detail: `${file} 没有出现在 ${ENTRY_DOC} §3 的入口表里，也没有 \`unlisted:\` 理由`,
			});
		}
		if (verdict.state === "UNLISTED_OK") {
			const entry = unlisted.find((e) => e.match === verdict.via);
			hits.set(entry, (hits.get(entry) ?? 0) + 1);
		}
	}
	for (const entry of unlisted) {
		if (!String(entry.reason ?? "").trim()) {
			findings.push({ code: CODES.UNLISTED_NO_REASON, detail: `unlisted 条目 \`${entry.match}\` 没有写理由` });
		}
		if ((hits.get(entry) ?? 0) === 0) {
			findings.push({
				code: CODES.UNLISTED_STALE,
				detail: `unlisted 条目 \`${entry.match}\` 一份文档都没豁免 —— 删掉这条，否则它是永久的通行证`,
			});
		}
	}
	if (files.length < floors.files) {
		findings.push({
			code: CODES.SCAN_EMPTY,
			detail: `只枚举到 ${files.length} 份文档（下限 ${floors.files}）—— 扫描面塌了，绿与没检查同形`,
		});
	}
	if (links.size + dirs.length < floors.links) {
		findings.push({
			code: CODES.SCAN_EMPTY,
			detail: `入口表只解析出 ${links.size + dirs.length} 条链接（下限 ${floors.links}）—— 表格没被读到`,
		});
	}
	return { findings, stats: { files: files.length, links: links.size, dirs: dirs.length, external: external.length, states }, hits };
}

function gitLsFiles() {
	return execFileSync("git", ["ls-files", "-z"], { cwd: ROOT, encoding: "utf8", maxBuffer: 64 << 20 })
		.split("\0")
		.filter(Boolean);
}

function report(result) {
	const { findings, stats, hits } = result;
	console.log("文档入口检查 · docs/README.md §3 是 docs 目录的机器投影");
	console.log(
		`  扫描：${stats.files} 份文档 / 入口表 ${stats.links} 条文件链接 + ${stats.dirs} 条目录行（另有 ${stats.external} 条外部或锚点）`,
	);
	console.log(`  覆盖：入口表 ${stats.states.LISTED} / unlisted ${stats.states.UNLISTED_OK} / 未登记 ${stats.states.UNLISTED}`);
	for (const entry of UNLISTED) console.log(`    unlisted ${entry.match} → ${hits.get(entry) ?? 0} 份`);
	if (!findings.length) {
		console.log("  ✅ 每份文档都有入口");
		return 0;
	}
	for (const f of findings) console.log(`  ✗ ${f.code}  ${f.detail}`);
	const code = exitCode(findings);
	console.log(code === 2 ? "  ❌ 扫面/解析不足（exit 2）" : "  ❌ 入口表过期（exit 1）");
	return code;
}

function selfTest() {
	const base = {
		tracked: new Set([
			"CHANGELOG.md",
			"docs/README.md",
			"docs/glossary.md",
			"docs/reports/a.md",
			"docs/reports/b.md",
			"docs/history/c.md",
			"docs/contracts/d.md",
		]),
		unlisted: [
			{ match: "docs/reports/**", reason: "归档快照" },
			{ match: "docs/history/**", reason: "归档快照" },
			{ match: "docs/contracts/**", reason: "冻结契约" },
		],
		floors: { files: 3, links: 1 },
	};
	const readme = (...lines) => ["# 入口", "", "## 3. 面向使用者的文档", "", ...lines, "", "## 4. 改行为的规矩", "见 [x](missing.md)"].join("\n");
	const cases = [
		{
			name: "绿：文件链接 + unlisted 归档",
			readme: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |", "| [`reports/`](reports/) | 排障 | 快照 |", "| [`../CHANGELOG.md`](../CHANGELOG.md) | 所有人 | 版本 |"),
			tracked: new Set([...base.tracked, "docs/reports/a.md"]),
			want: 0,
			wantExit: 0,
		},
		{
			name: "红：新增 docs/*.md 没进表",
			readme: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |", "| [`reports/`](reports/) | 排障 | 快照 |", "| [`../CHANGELOG.md`](../CHANGELOG.md) | 所有人 | 版本 |"),
			tracked: new Set([...base.tracked, "docs/newdoc.md", "docs/reports/a.md"]),
			want: 1,
			wantExit: 1,
			code: CODES.UNLISTED,
		},
		{
			name: "红：兄弟目录撞前缀（docs/reports-old/ 不在 docs/reports/** 里）",
			readme: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |", "| [`reports/`](reports/) | 排障 | 快照 |", "| [`../CHANGELOG.md`](../CHANGELOG.md) | 所有人 | 版本 |"),
			tracked: new Set([...base.tracked, "docs/reports/a.md", "docs/reports-old/x.md"]),
			want: 1,
			wantExit: 1,
			code: CODES.UNLISTED,
		},
		{
			name: "红：CHANGELOG 没有入口",
			readme: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |", "| [`reports/`](reports/) | 排障 | 快照 |"),
			want: 1,
			wantExit: 1,
			code: CODES.UNLISTED,
		},
		{
			name: "红：入口表链接指向不存在的文件",
			readme: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |", "| [`gone.md`](gone.md) | 谁 | 无 |", "| [`reports/`](reports/) | 排障 | 快照 |", "| [`../CHANGELOG.md`](../CHANGELOG.md) | 所有人 | 版本 |"),
			want: 1,
			wantExit: 1,
			code: CODES.DEAD_LINK,
		},
		{
			name: "红：unlisted 条目过期（一份都没豁免）",
			readme: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |", "| [`reports/`](reports/) | 排障 | 快照 |", "| [`../CHANGELOG.md`](../CHANGELOG.md) | 所有人 | 版本 |"),
			unlisted: [{ match: "docs/nowhere/**", reason: "空目录" }],
			want: 1,
			wantExit: 1,
			code: CODES.UNLISTED_STALE,
		},
		{
			name: "红：unlisted 条目没写理由",
			readme: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |", "| [`reports/`](reports/) | 排障 | 快照 |", "| [`../CHANGELOG.md`](../CHANGELOG.md) | 所有人 | 版本 |"),
			unlisted: [{ match: "docs/reports/**", reason: " " }],
			want: 1,
			wantExit: 1,
			code: CODES.UNLISTED_NO_REASON,
		},
		{
			name: "红：扫面塌了",
			readme: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |"),
			floors: { files: 99, links: 1 },
			want: 1,
			wantExit: 2,
			code: CODES.SCAN_EMPTY,
		},
	];
	let failed = 0;
	const check = (name, cond, detail = "") => {
		if (cond) {
			console.log(`  ✅ ${name}`);
			return;
		}
		failed++;
		console.log(`  ✗ ${name}${detail ? ` —— ${detail}` : ""}`);
	};
	for (const c of cases) {
		const result = evaluate({
			tracked: c.tracked ?? base.tracked,
			readmeText: c.readme,
			unlisted: c.unlisted ?? base.unlisted,
			floors: c.floors ?? base.floors,
		});
		const hit = c.code ? result.findings.filter((f) => f.code === c.code).length : result.findings.length;
		const code = exitCode(result.findings);
		check(c.name, hit === c.want && code === c.wantExit, `findings=${JSON.stringify(result.findings.map((f) => f.code))} exit=${code}`);
	}
	check("外部链接与锚点不进扫描面", resolveLink("https://example.com/x.md") === null && resolveLink("#4-改行为") === null);
	check("相对链接按 docs/ 解析", resolveLink("../CHANGELOG.md") === "CHANGELOG.md" && resolveLink("reports/") === "docs/reports/");
	check(
		"glob 前缀匹配（末尾斜杠保住，兄弟目录不算）",
		matchGlob("docs/reports/**", "docs/reports/x.md") &&
			!matchGlob("docs/reports/**", "docs/history/x.md") &&
			!matchGlob("docs/reports/**", "docs/reports-old/x.md"),
	);
	check("目录行必须真的存在", evaluate({ tracked: new Set(["docs/glossary.md"]), readmeText: readme("| [`glossary.md`](glossary.md) | 新人 | 词表 |", "| [`gone/`](gone/) | 谁 | 无 |"), unlisted: [], floors: { files: 1, links: 1 } }).findings.some((f) => f.code === CODES.DEAD_LINK));
	console.log(failed ? `❌ self-test 失败 ${failed} 条` : "✅ self-test 全绿");
	return failed ? 1 : 0;
}

function main(argv) {
	if (argv.includes("--self-test")) return selfTest();
	const readmeText = (() => {
		try {
			return readFileSync(path.join(ROOT, ENTRY_DOC), "utf8");
		} catch {
			console.error(`✗ 读不到 ${ENTRY_DOC}`);
			return null;
		}
	})();
	if (readmeText === null) return 2;
	return report(evaluate({ tracked: new Set(gitLsFiles()), readmeText }));
}

if (runsAsMain(import.meta.url)) process.exit(main(process.argv.slice(2)));
