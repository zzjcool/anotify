#!/usr/bin/env node
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/**
 * 覆盖率口径与包级下限（#1170 方案第 1 条）@count node scripts/check-coverage.mjs
 *
 * 为什么必须统一口径：`go test ./internal/store/...` 报 72.8%，其中**不含** `internal/store/v4test`
 * （314 个用例、对 store 覆盖 46.7%）@count node scripts/check-coverage.mjs，因为 go test 只统计「本包非测试文件被本包测试覆盖」，
 * 一个测试包（v4test）对被测包的覆盖在默认口径下**整段消失**。引用 72.8% 当真实值会低估，
 * 反过来某些包也会高估（自己测自己的热点）。两种口径的数字放进同一个讨论里，等于没有数字。
 *
 * 本脚本只做一件事：读 `-coverpkg=./internal/...` 的合并 profile（跨包覆盖都在里面），
 * 按包算 covered/total，并按 `docs/coverage-baseline.json` 的包级下限判红。
 *
 * 判据（下限只许升）：
 *   · 基线里的每个包当前覆盖率 **低于** 下限 → 红（CodeCoverageDrop）
 *   · 基线里的包在当前 profile 里**不存在** → 红（包被删/改名，先确认再 `--update`）
 *   · 覆盖率升高**不红**（提升是目的；每加一条测试就改基线只会让人改数字）
 *   · `--update` 拒绝写下比旧下限更低的数字（`--allow-drop` 是显式逃生口，会逐包打印）
 *
 * 用法：
 *   make cover-report                                    # 跑合并 profile 并打印表 + 判红
 *   node scripts/check-coverage.mjs /tmp/merged.cover      # 复用已有 profile
 *   node scripts/check-coverage.mjs --files /tmp/x.cover   # 附带列出低覆盖文件
 *   node scripts/check-coverage.mjs --update /tmp/x.cover  # 只许上调包级下限
 *   node scripts/check-coverage.mjs --self-test            # 纯函数自测（红/绿双侧）
 *
 * 退出码：0 全绿 / 1 有包低于下限或基线过期 / 2 用法错误或 profile 不可解析。
 */
export const MODULE_PREFIX = "github.com/zzjcool/anotify/";
export const BASELINE_PATH = "docs/coverage-baseline.json";
export const LOW_COVERAGE_PCT = 60;

const BLOCK_RE = /^(.+):(\d+)\.\d+,(\d+)\.\d+ (\d+) (\d+)$/;

export function parseProfile(text) {
	const blocks = new Map();
	let mode = null;
	for (const raw of text.split("\n")) {
		const line = raw.trim();
		if (line === "") continue;
		if (line.startsWith("mode:")) {
			mode = line.slice("mode:".length).trim();
			continue;
		}
		const m = BLOCK_RE.exec(line);
		if (!m) throw new Error(`无法解析 profile 行：${line}`);
		const key = `${m[1]}:${m[2]}:${m[3]}`;
		const stmts = Number(m[4]);
		const count = Number(m[5]);
		const prev = blocks.get(key);
		if (prev) prev.count = Math.max(prev.count, count);
		else blocks.set(key, { file: m[1], stmts, count });
	}
	if (mode !== "count" && mode !== "set") throw new Error(`profile 的 mode 头不是 count/set：${mode}`);
	return { mode, blocks: [...blocks.values()] };
}

function packageOf(relPath) {
	const at = relPath.lastIndexOf("/");
	return at < 0 ? "." : relPath.slice(0, at);
}

export function coverageByPackage(blocks, { prefix = MODULE_PREFIX, minStatements = 1 } = {}) {
	const acc = new Map();
	for (const b of blocks) {
		if (!b.file.startsWith(prefix)) continue;
		const rel = b.file.slice(prefix.length);
		const pkg = packageOf(rel);
		let row = acc.get(pkg);
		if (!row) {
			row = { pkg, covered: 0, total: 0, files: new Map() };
			acc.set(pkg, row);
		}
		row.total += b.stmts;
		if (b.count > 0) row.covered += b.stmts;
		let f = row.files.get(rel);
		if (!f) {
			f = { file: rel, covered: 0, total: 0 };
			row.files.set(rel, f);
		}
		f.total += b.stmts;
		if (b.count > 0) f.covered += b.stmts;
	}
	return [...acc.values()]
		.filter((r) => r.total >= minStatements)
		.map((r) => ({
			pkg: r.pkg,
			covered: r.covered,
			total: r.total,
			pct: round1((r.covered * 100) / r.total),
			files: [...r.files.values()]
				.map((f) => ({ ...f, pct: round1((f.covered * 100) / f.total) }))
				.sort((a, b) => a.pct - b.pct || (a.file < b.file ? -1 : 1)),
		}))
		.sort((a, b) => a.pkg < b.pkg ? -1 : 1);
}

export function round1(x) {
	return Math.round(x * 10) / 10;
}

export function totals(rows) {
	const covered = rows.reduce((n, r) => n + r.covered, 0);
	const total = rows.reduce((n, r) => n + r.total, 0);
	return { covered, total, pct: total === 0 ? 0 : round1((covered * 100) / total) };
}

export function compareToBaseline({ rows, baseline }) {
	const issues = [];
	const byPkg = new Map(rows.map((r) => [r.pkg, r]));
	for (const [pkg, floor] of Object.entries(baseline.packages ?? {}).sort()) {
		const row = byPkg.get(pkg);
		if (!row) {
			issues.push({
				kind: "coverage-package-missing",
				subject: pkg,
				message: `${pkg} 在基线里记着 ${floor}%，但本次 profile 里没有这个包（删了/改名了就 --update 同步；别让它静默消失）`,
			});
			continue;
		}
		if (row.pct < floor) {
			issues.push({
				kind: "coverage-drop",
				subject: pkg,
				message: `${pkg}: ${row.pct}% < 下限 ${floor}%（${row.covered}/${row.total} 条语句）—— 下限只许升`,
			});
		}
	}
	return issues;
}

export function updateBaseline({ rows, baseline, allowDrop = false }) {
	const packages = { ...(baseline.packages ?? {}) };
	const refused = [];
	const dropped = [];
	for (const row of rows) {
		const prev = packages[row.pkg];
		if (prev !== undefined && row.pct < prev && !allowDrop) {
			refused.push({ pkg: row.pkg, prev, next: row.pct });
			continue;
		}
		if (prev !== undefined && row.pct < prev) dropped.push({ pkg: row.pkg, prev, next: row.pct });
		packages[row.pkg] = row.pct;
	}
	const out = { ...baseline, packages: Object.fromEntries(Object.entries(packages).sort()) };
	return { baseline: out, refused, dropped };
}

function readBaseline(file) {
	if (!fs.existsSync(file)) return { packages: {} };
	const parsed = JSON.parse(fs.readFileSync(file, "utf8"));
	if (!parsed || typeof parsed !== "object" || typeof parsed.packages !== "object") {
		throw new Error(`${file} 不是 { "packages": { "internal/x": 71.2 } } 形状`);
	}
	return parsed;
}

function pad(s, n) {
	return s.length >= n ? s : s + " ".repeat(n - s.length);
}

function report(profilePath, { showFiles = false } = {}) {
	let parsed;
	try {
		parsed = parseProfile(fs.readFileSync(profilePath, "utf8"));
	} catch (e) {
		console.error(`❌ 读不到 / 解析不了 profile（${e?.message ?? e}）`);
		return 2;
	}
	const rows = coverageByPackage(parsed.blocks);
	if (rows.length === 0) {
		console.error("❌ profile 里没有任何本仓包 —— 口径写错了（忘了 -coverpkg=./internal/... ？）");
		return 2;
	}
	const total = totals(rows);
	const low = rows.filter((r) => r.pct < LOW_COVERAGE_PCT);

	console.log("📊 覆盖率（-coverpkg=./internal/... 合并口径：跨测试包覆盖也算进来）");
	console.log(`   ${pad("包", 46)} ${pad("语句", 12)} 覆盖率`);
	for (const r of rows) {
		const marker = r.pct < LOW_COVERAGE_PCT ? "⚠️ " : "   ";
		console.log(`   ${marker}${pad(r.pkg, 44)} ${pad(`${r.covered}/${r.total}`, 12)} ${r.pct}%`);
	}
	console.log(`   ${pad("合计", 46)} ${pad(`${total.covered}/${total.total}`, 12)} ${total.pct}%`);
	if (low.length > 0) console.log(`   ⚠️  ${low.length} 个包低于 ${LOW_COVERAGE_PCT}%（只提示，判红看包级下限）`);
	if (showFiles) {
		for (const r of rows) {
			const worst = r.files.filter((f) => f.pct < LOW_COVERAGE_PCT);
			if (worst.length === 0) continue;
			console.log(`\n   ${r.pkg}`);
			for (const f of worst) console.log(`     ${pad(`${f.pct}%`, 7)} ${f.file} (${f.covered}/${f.total})`);
		}
	}
	return rows;
}

function main() {
	const argv = process.argv.slice(2);
	if (argv.includes("--self-test")) return selfTest();
	const flags = new Set(argv.filter((a) => a.startsWith("--")));
	const positional = argv.filter((a) => !a.startsWith("--"));
	for (const a of flags) {
		if (!["--update", "--files", "--self-test", "--help", "-h", "--allow-drop"].includes(a)) {
			console.error(`未知参数：${a}`);
			return 2;
		}
	}
	if (flags.has("--help") || flags.has("-h")) {
		usage();
		return 0;
	}
	const profilePath = positional[0];
	if (!profilePath) {
		console.error("缺少 profile 路径（先用 make cover-profile 生成）");
		return usage();
	}
	const rows = report(profilePath, { showFiles: flags.has("--files") });
	if (!Array.isArray(rows)) return rows;

	let baseline;
	try {
		baseline = readBaseline(BASELINE_PATH);
	} catch (e) {
		console.error(`❌ 基线不可用（${e?.message ?? e}）`);
		return 2;
	}

	if (flags.has("--update")) {
		const { baseline: next, refused, dropped } = updateBaseline({
			rows,
			baseline,
			allowDrop: flags.has("--allow-drop"),
		});
		for (const d of dropped) console.log(`   ⚠️  ${d.pkg} 下限下调 ${d.prev}% → ${d.next}%（--allow-drop 显式允许）`);
		fs.writeFileSync(BASELINE_PATH, `${JSON.stringify(next, null, 2)}\n`);
		console.log(`✅ 已写入 ${BASELINE_PATH}（${Object.keys(next.packages).length} 个包）`);
		if (refused.length > 0) {
			console.error(`❌ ${refused.length} 个包拒绝下调（下限只许升；确属删测试就带 --allow-drop 并说明）：`);
			for (const r of refused) console.error(`    - ${r.pkg}: 基线 ${r.prev}% > 本次 ${r.next}%`);
			return 1;
		}
		return 0;
	}

	const issues = compareToBaseline({ rows, baseline });
	if (Object.keys(baseline.packages ?? {}).length === 0) {
		console.log(`   （${BASELINE_PATH} 还没有下限条目：先跑一次 --update 落地）`);
		return 0;
	}
	if (issues.length === 0) {
		console.log(`✅ ${Object.keys(baseline.packages).length} 个包的覆盖率都不低于 ${BASELINE_PATH} 的下限`);
		return 0;
	}
	console.error(`❌ 覆盖率下限不成立（${issues.length} 项）：`);
	for (const it of issues) console.error(`    - ${it.message}`);
	return 1;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-coverage.mjs <profile>            打印按包覆盖率并按 docs/coverage-baseline.json 判红",
			"  node scripts/check-coverage.mjs --files <profile>    附带列出低于 60% 的文件",
			"  node scripts/check-coverage.mjs --update <profile>   写入包级下限（拒绝下调，--allow-drop 是显式逃生口）",
			"  node scripts/check-coverage.mjs --self-test          纯函数自测",
			"退出码：0 全绿 / 1 有包低于下限或基线过期 / 2 用法错误或 profile 不可解析",
		].join("\n"),
	);
	return 2;
}

function selfTest() {
	let failed = 0;
	const check = (name, cond, detail = "") => {
		if (cond) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
		}
	};
	const profile = [
		"mode: count",
		`${MODULE_PREFIX}internal/a/a.go:1.1,2.2 10 3`,
		`${MODULE_PREFIX}internal/a/a.go:3.1,4.2 10 0`,
		`${MODULE_PREFIX}internal/a/sub/b.go:1.1,2.2 5 1`,
		`${MODULE_PREFIX}internal/c/c.go:1.1,2.2 4 4`,
		"",
	].join("\n");

	{
		const parsed = parseProfile(profile);
		check("① profile 解析：跨目录分组成包，count=0 的块算语句数不算覆盖", (() => {
			const rows = coverageByPackage(parsed.blocks);
			const a = rows.find((r) => r.pkg === "internal/a");
			const sub = rows.find((r) => r.pkg === "internal/a/sub");
			const c = rows.find((r) => r.pkg === "internal/c");
			return a.pct === 50 && sub.pct === 100 && c.pct === 100 && rows.length === 3;
		})(), JSON.stringify(coverageByPackage(parsed.blocks).map((r) => [r.pkg, r.pct])));
	}

	{
		const parsed = parseProfile("mode: count\n");
		check("② 空 profile → 0 个包（调用方据此判「口径错了」，不是绿）", coverageByPackage(parsed.blocks).length === 0);
	}

	{
		let threw = false;
		try {
			parseProfile("mode: count\nnot-a-block\n");
		} catch {
			threw = true;
		}
		let modeThrew = false;
		try {
			parseProfile("mode: bogus\n");
		} catch {
			modeThrew = true;
		}
		check("③ 坏行 / 坏 mode 头 → 抛错（不许静默跳过残缺 profile）", threw && modeThrew);
	}

	{
		const parsed = parseProfile([
			"mode: count",
			`${MODULE_PREFIX}internal/a/a.go:1.1,2.2 10 2`,
			`${MODULE_PREFIX}internal/a/a.go:1.1,2.2 10 7`,
			"",
		].join("\n"));
		const rows = coverageByPackage(parsed.blocks);
		check("④ 同一块重复出现按最大 count 合并（不重复计语句）", rows[0].total === 10 && rows[0].pct === 100, JSON.stringify(rows));
	}

	{
		const rows = coverageByPackage(parseProfile(profile).blocks);
		const green = compareToBaseline({ rows, baseline: { packages: { "internal/a": 50, "internal/c": 100 } } });
		const red = compareToBaseline({ rows, baseline: { packages: { "internal/a": 50.1 } } });
		const missing = compareToBaseline({ rows, baseline: { packages: { "internal/gone": 10 } } });
		check(
			"⑤ 下限判定：等于下限绿 / 低于下限红 / 基线里的包消失红",
			green.length === 0 && red.map((i) => i.kind).join() === "coverage-drop" && missing.map((i) => i.kind).join() === "coverage-package-missing",
			JSON.stringify({ green, red, missing }),
		);
	}

	{
		const rows = coverageByPackage(parseProfile(profile).blocks);
		const up = updateBaseline({ rows, baseline: { packages: { "internal/a": 10 } } });
		const down = updateBaseline({ rows, baseline: { packages: { "internal/a": 80 } } });
		const forced = updateBaseline({ rows, baseline: { packages: { "internal/a": 80 } }, allowDrop: true });
		check(
			"⑥ --update 拒绝下调下限；--allow-drop 才写并逐包记录",
			up.refused.length === 0 &&
				up.baseline.packages["internal/a"] === 50 &&
				down.refused.length === 1 &&
				down.baseline.packages["internal/a"] === 80 &&
				forced.baseline.packages["internal/a"] === 50 &&
				forced.dropped.length === 1,
			JSON.stringify({ up: up.baseline.packages, down, forced: forced.dropped }),
		);
	}

	if (failed > 0) {
		console.error(`❌ 覆盖率报告自测失败（${failed} 项）`);
		return 1;
	}
	console.log("  ✅ 覆盖率报告自测通过（解析/分组/合并/下限/下调拒绝 六组）");
	return 0;
}

const invokedDirectly = runsAsMain(import.meta.url);
if (invokedDirectly) process.exitCode = main();
