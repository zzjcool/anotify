#!/usr/bin/env node
import fs from "node:fs";
import os from "node:os";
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
 *   · 低于下限不足 FLOOR_TOLERANCE_PCT（0.5pp）→ 只告警（时序相关用例造成的语句抖动）
 *   · 基线里的包在当前 profile 里**不存在** → 红（包被删/改名，先确认再 `--update`）
 *   · 覆盖率升高**不红**（提升是目的；每加一条测试就改基线只会让人改数字）
 *   · `--update` 拒绝写下比旧下限更低的数字（`--allow-drop` 是显式逃生口，会逐包打印）
 *
 * 用法：
 *   make cover-report                                    # 跑合并 profile 并打印表 + 判红
 *   node scripts/check-coverage.mjs /tmp/merged.cover      # 复用已有 profile
 *   node scripts/check-coverage.mjs --files /tmp/x.cover   # 附带列出低覆盖文件
 *   node scripts/check-coverage.mjs --update /tmp/x.cover  # 只许上调包级下限，并删掉 profile 里消失的包
 *   node scripts/check-coverage.mjs --self-test            # 自测（纯函数 + CLI 退出码路径，红/绿双侧）
 *
 * 退出码：0 全绿 / 1 有包低于下限或基线过期 / 2 用法错误、profile 不可解析或基线缺失。
 */
export const MODULE_PREFIX = "github.com/zzjcool/anotify/";
export const BASELINE_PATH = "docs/coverage-baseline.json";
export const LOW_COVERAGE_PCT = 60;
export const FLOOR_TOLERANCE_PCT = 0.5;

export function baselineFile() {
	return path.join(ROOT, BASELINE_PATH);
}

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
	const warnings = [];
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
			const gap = round1(floor - row.pct);
			const item = {
				kind: gap <= FLOOR_TOLERANCE_PCT ? "coverage-within-tolerance" : "coverage-drop",
				subject: pkg,
				message:
					gap <= FLOOR_TOLERANCE_PCT
						? `${pkg}: ${row.pct}% < 下限 ${floor}%（${row.covered}/${row.total} 条语句）—— 差 ${gap}pp 在 ${FLOOR_TOLERANCE_PCT}pp 容差内（时序相关用例的抖动，只提示）`
						: `${pkg}: ${row.pct}% < 下限 ${floor}%（${row.covered}/${row.total} 条语句）—— 下限只许升`,
			};
			if (item.kind === "coverage-drop") issues.push(item);
			else warnings.push(item);
		}
	}
	return { issues, warnings };
}

export function updateBaseline({ rows, baseline, allowDrop = false }) {
	const packages = { ...(baseline.packages ?? {}) };
	const seen = new Set(rows.map((r) => r.pkg));
	const pruned = Object.keys(packages)
		.filter((pkg) => !seen.has(pkg))
		.sort();
	for (const pkg of pruned) delete packages[pkg];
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
	return { baseline: out, refused, dropped, pruned };
}

export function readBaseline(file, { allowMissing = false } = {}) {
	if (!fs.existsSync(file)) {
		if (allowMissing) return null;
		throw new Error(`基线文件不存在：${file}（被改名/移动了？首次落地或删包/改名后用 make cover-update 同步）`);
	}
	const parsed = JSON.parse(fs.readFileSync(file, "utf8"));
	if (
		!parsed ||
		typeof parsed !== "object" ||
		!parsed.packages ||
		typeof parsed.packages !== "object" ||
		Array.isArray(parsed.packages)
	) {
		throw new Error(`${file} 不是 { "packages": { "internal/x": 71.2 } } 形状`);
	}
	return parsed;
}

export function checkAgainstBaseline({ rows, baseline }) {
	if (!baseline) {
		return { code: 2, message: `基线文件不存在（${BASELINE_PATH}）—— 守卫没有判据就是假绿；先 make cover-update 落地` };
	}
	const entries = Object.keys(baseline.packages ?? {});
	if (entries.length === 0) {
		return { code: 2, message: `${BASELINE_PATH} 里没有任何包级下限 —— 登记缺失不是绿；先 make cover-update 落地` };
	}
	const findings = compareToBaseline({ rows, baseline });
	if (findings.issues.length > 0) return { code: 1, issues: findings.issues, warnings: findings.warnings, count: entries.length };
	return { code: 0, issues: [], warnings: findings.warnings, count: entries.length };
}

export function applyUpdate({ rows, baseline, file, allowDrop = false }) {
	const { baseline: next, refused, dropped, pruned } = updateBaseline({
		rows,
		baseline: baseline ?? { packages: {} },
		allowDrop,
	});
	fs.writeFileSync(file, `${JSON.stringify(next, null, 2)}\n`);
	return { code: refused.length === 0 ? 0 : 1, next, refused, dropped, pruned };
}

function pad(s, n) {
	return s.length >= n ? s : s + " ".repeat(n - s.length);
}

export function report(profilePath, { showFiles = false } = {}) {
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
		console.error("缺少 profile 路径（先用 make cover-report 生成）");
		return usage();
	}
	const rows = report(profilePath, { showFiles: flags.has("--files") });
	if (!Array.isArray(rows)) return rows;

	const updating = flags.has("--update");
	const file = baselineFile();
	let baseline;
	try {
		baseline = readBaseline(file, { allowMissing: updating });
	} catch (e) {
		console.error(`❌ 基线不可用（${e?.message ?? e}）`);
		return 2;
	}

	if (updating) {
		if (baseline === null) console.log(`   （${BASELINE_PATH} 不存在：首次落地，按本次 profile 写入）`);
		const result = applyUpdate({ rows, baseline, file, allowDrop: flags.has("--allow-drop") });
		for (const d of result.dropped) console.log(`   ⚠️  ${d.pkg} 下限下调 ${d.prev}% → ${d.next}%（--allow-drop 显式允许）`);
		for (const p of result.pruned) console.log(`   🗑  ${p} 已不在本次 profile 里：基线条目删除`);
		console.log(`✅ 已写入 ${BASELINE_PATH}（${Object.keys(result.next.packages).length} 个包，删除 ${result.pruned.length} 个）`);
		if (result.refused.length > 0) {
			console.error(`❌ ${result.refused.length} 个包拒绝下调（下限只许升；确属删测试就带 --allow-drop 并说明）：`);
			for (const r of result.refused) console.error(`    - ${r.pkg}: 基线 ${r.prev}% > 本次 ${r.next}%`);
			return result.code;
		}
		return result.code;
	}

	const verdict = checkAgainstBaseline({ rows, baseline });
	if (verdict.code === 2) {
		console.error(`❌ ${verdict.message}`);
		return 2;
	}
	for (const w of verdict.warnings) console.log(`   ⚠️  ${w.message}`);
	if (verdict.code === 0) {
		console.log(`✅ ${verdict.count} 个包的覆盖率都不低于 ${BASELINE_PATH} 的下限（容差 ${FLOOR_TOLERANCE_PCT}pp）`);
		return 0;
	}
	console.error(`❌ 覆盖率下限不成立（${verdict.issues.length} 项）：`);
	for (const it of verdict.issues) console.error(`    - ${it.message}`);
	return 1;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-coverage.mjs <profile>            打印按包覆盖率并按 docs/coverage-baseline.json 判红",
			"  node scripts/check-coverage.mjs --files <profile>    附带列出低于 60% 的文件",
			"  node scripts/check-coverage.mjs --update <profile>   写入包级下限（拒绝下调；profile 里消失的包删除；--allow-drop 是显式逃生口）",
			"  node scripts/check-coverage.mjs --self-test          自测（纯函数 + 基线缺失/--update 退出码路径）",
			"退出码：0 全绿 / 1 有包低于下限或基线过期 / 2 用法错误、profile 不可解析或基线缺失",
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
		const near = compareToBaseline({ rows, baseline: { packages: { "internal/a": 50.3 } } });
		const red = compareToBaseline({ rows, baseline: { packages: { "internal/a": 51 } } });
		const missing = compareToBaseline({ rows, baseline: { packages: { "internal/gone": 10 } } });
		check(
			"⑤ 下限判定：等于下限绿 / 容差内只告警 / 超容差红 / 基线里的包消失红",
			green.issues.length === 0 &&
				green.warnings.length === 0 &&
				near.issues.length === 0 &&
				near.warnings.map((i) => i.kind).join() === "coverage-within-tolerance" &&
				red.issues.map((i) => i.kind).join() === "coverage-drop" &&
				missing.issues.map((i) => i.kind).join() === "coverage-package-missing",
			JSON.stringify({ green, near, red, missing }),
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

	{
		const dir = fs.mkdtempSync(path.join(os.tmpdir(), "coverage-selftest-"));
		const ok = path.join(dir, "ok.cover");
		const empty = path.join(dir, "empty.cover");
		const bad = path.join(dir, "bad.cover");
		fs.writeFileSync(ok, profile);
		fs.writeFileSync(empty, "mode: count\n");
		fs.writeFileSync(bad, "mode: count\nnot-a-block\n");
		const rows = report(ok);
		check(
			"⑦ report()：空 profile / 坏行 / 读不到文件都退 2（口径写错不许当绿）",
			Array.isArray(rows) && rows.length === 3 && report(empty) === 2 && report(bad) === 2 && report(path.join(dir, "nope.cover")) === 2,
			JSON.stringify({ rows: Array.isArray(rows) ? rows.length : rows }),
		);
	}

	{
		const rows = coverageByPackage(parseProfile(profile).blocks);
		const absent = checkAgainstBaseline({ rows, baseline: null });
		const empty = checkAgainstBaseline({ rows, baseline: { packages: {} } });
		const green = checkAgainstBaseline({ rows, baseline: { packages: { "internal/a": 50 } } });
		const red = checkAgainstBaseline({ rows, baseline: { packages: { "internal/a": 51 } } });
		const near = checkAgainstBaseline({ rows, baseline: { packages: { "internal/a": 50.3 } } });
		const gone = checkAgainstBaseline({ rows, baseline: { packages: { "internal/gone": 10 } } });
		check(
			"⑧ 判据缺失 = 红：基线文件不存在退 2 / packages 为空退 2 / 超容差与缺包退 1；容差内只告警退 0",
			absent.code === 2 &&
				empty.code === 2 &&
				green.code === 0 &&
				red.code === 1 &&
				near.code === 0 &&
				near.warnings.length === 1 &&
				gone.code === 1 &&
				red.issues[0].kind === "coverage-drop" &&
				gone.issues[0].kind === "coverage-package-missing",
			JSON.stringify({ absent, empty, green, red, near, gone }),
		);
	}

	{
		const dir = fs.mkdtempSync(path.join(os.tmpdir(), "coverage-selftest-"));
		const file = path.join(dir, "baseline.json");
		const rows = coverageByPackage(parseProfile(profile).blocks);
		const refused = applyUpdate({ rows, baseline: { packages: { "internal/a": 80 } }, file });
		const kept = JSON.parse(fs.readFileSync(file, "utf8"));
		const pruned = applyUpdate({ rows, baseline: { packages: { "internal/a": 50, "internal/gone": 10 } }, file });
		const after = JSON.parse(fs.readFileSync(file, "utf8"));
		check(
			"⑨ --update：拒绝下调退 1；profile 里消失的包被删掉并列出",
			refused.code === 1 &&
				kept.packages["internal/a"] === 80 &&
				pruned.code === 0 &&
				pruned.pruned.join() === "internal/gone" &&
				after.packages["internal/gone"] === undefined &&
				after.packages["internal/a"] === 50,
			JSON.stringify({ refused: refused.code, kept: kept.packages, pruned: pruned.pruned, after: after.packages }),
		);
	}

	{
		const dir = fs.mkdtempSync(path.join(os.tmpdir(), "coverage-selftest-"));
		const absent = path.join(dir, "absent.json");
		const broken = path.join(dir, "broken.json");
		fs.writeFileSync(broken, '{ "packages": [] }\n');
		let absentThrew = false;
		let brokenThrew = false;
		try {
			readBaseline(absent);
		} catch {
			absentThrew = true;
		}
		try {
			readBaseline(broken);
		} catch {
			brokenThrew = true;
		}
		check(
			"⑩ readBaseline：缺失在 check 模式抛错（main 退 2），--update 允许首次创建；数组 packages 不算合法",
			absentThrew && brokenThrew && readBaseline(absent, { allowMissing: true }) === null,
			JSON.stringify({ absentThrew, brokenThrew }),
		);
	}

	if (failed > 0) {
		console.error(`❌ 覆盖率报告自测失败（${failed} 项）`);
		return 1;
	}
	console.log("  ✅ 覆盖率报告自测通过（解析/分组/合并/下限/下调拒绝/CLI 退出码/基线缺失/删除同步 十组）");
	return 0;
}

const invokedDirectly = runsAsMain(import.meta.url);
if (invokedDirectly) process.exitCode = main();
