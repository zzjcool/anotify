#!/usr/bin/env node
/**
 * 丢弃返回值检查（#1167）：调用 errcheck，并校验它的排除表登记。
 *
 * 起因：Go 侧的 gofmt / 包注释 / go vet / staticcheck(SA*,U1000) 都不看「返回值被丢弃」。
 *
 * 判据：
 *   ① `errcheck -blank -ignoretests -exclude scripts/errcheck-excludes.txt ./...` 零命中；
 *   ② 排除表每条必须带 `why:` 与 `expires:`（YYYY-MM-DD），缺一、日期坏、已过期、重复登记都报错；
 *   ③ 条目不再命中任何调用点（把其余条目一起传、只去掉这一条重跑 errcheck：零命中 ⇒ 没人需要它）同样报错；
 *   ④ 反假绿：打印排除条目数与未排除的丢弃数；条目数低于下限、二进制装不上都退 2（不是「跳过」）。
 *
 * 用法：
 *   node scripts/check-errcheck.mjs              全量（缺少 .bin/errcheck 时按 Makefile 装）
 *   node scripts/check-errcheck.mjs --self-test  判据自身的两侧自证（不碰 errcheck 二进制）
 *   node scripts/check-errcheck.mjs --help
 *
 * 退出码：0 通过 / 1 违规 / 2 用法错误、基础设施缺失或判据失明（排除表低于下限）。
 */
import { spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const EXCLUDES_FILE = "scripts/errcheck-excludes.txt";
export const BIN = ".bin/errcheck";
export const MIN_EXCLUDES = 8;
export const STALE_CONCURRENCY = 8;
export const CHILD_TIMEOUT_MS = 600000;

export const CODES = {
	ERRCHECK_FINDINGS: "ERRCHECK_FINDINGS",
	ERRCHECK_EXCLUDE_NO_WHY: "ERRCHECK_EXCLUDE_NO_WHY",
	ERRCHECK_EXCLUDE_NO_EXPIRY: "ERRCHECK_EXCLUDE_NO_EXPIRY",
	ERRCHECK_EXCLUDE_BAD_EXPIRY: "ERRCHECK_EXCLUDE_BAD_EXPIRY",
	ERRCHECK_EXCLUDE_EXPIRED: "ERRCHECK_EXCLUDE_EXPIRED",
	ERRCHECK_EXCLUDE_DUP: "ERRCHECK_EXCLUDE_DUP",
	ERRCHECK_EXCLUDE_ORPHAN: "ERRCHECK_EXCLUDE_ORPHAN",
	ERRCHECK_EXCLUDE_STALE: "ERRCHECK_EXCLUDE_STALE",
	ERRCHECK_SURFACE_EMPTY: "ERRCHECK_SURFACE_EMPTY",
	ERRCHECK_BINARY_MISSING: "ERRCHECK_BINARY_MISSING",
};

const DATE = /^\d{4}-\d{2}-\d{2}$/;

export function parseExcludes(text) {
	const entries = [];
	const orphans = [];
	let pending = {};
	for (const [i, raw] of text.split("\n").entries()) {
		const line = raw.trim();
		if (line === "") continue;
		if (line.startsWith("//")) {
			const m = line.match(/^\/\/\s*([A-Za-z_]+):\s*(.*)$/);
			if (m) pending[m[1]] = m[2].trim();
			continue;
		}
		if (line.startsWith("#")) continue;
		entries.push({ symbol: line, line: i + 1, ...pending });
		pending = {};
	}
	for (const key of Object.keys(pending)) orphans.push({ key, value: pending[key] });
	return { entries, orphans };
}

export function validateExcludes(entries, { today = new Date(), minEntries = MIN_EXCLUDES } = {}) {
	const violations = [];
	const seen = new Map();
	if (entries.length === 0) {
		violations.push({ code: CODES.ERRCHECK_SURFACE_EMPTY, message: "排除表里一条符号都没有——「绿」与「没检查」同形" });
	} else if (entries.length < minEntries) {
		violations.push({
			code: CODES.ERRCHECK_SURFACE_EMPTY,
			message: `排除表只剩 ${entries.length} 条（下限 ${minEntries}）：条目被删光时主判据会被空转成绿`,
		});
	}
	for (const e of entries) {
		if (!e.why) {
			violations.push({ code: CODES.ERRCHECK_EXCLUDE_NO_WHY, symbol: e.symbol, line: e.line, message: `${e.symbol} 没有 why: —— 没有理由的例外就是永久后门` });
		}
		if (!e.expires) {
			violations.push({ code: CODES.ERRCHECK_EXCLUDE_NO_EXPIRY, symbol: e.symbol, line: e.line, message: `${e.symbol} 没有 expires:（YYYY-MM-DD）—— 例外必须自己过期` });
		} else if (!DATE.test(e.expires) || Number.isNaN(Date.parse(`${e.expires}T00:00:00Z`))) {
			violations.push({ code: CODES.ERRCHECK_EXCLUDE_BAD_EXPIRY, symbol: e.symbol, line: e.line, message: `${e.symbol} 的 expires 不是 YYYY-MM-DD：${e.expires}` });
		} else if (Date.parse(`${e.expires}T23:59:59Z`) < today.getTime()) {
			violations.push({ code: CODES.ERRCHECK_EXCLUDE_EXPIRED, symbol: e.symbol, line: e.line, message: `${e.symbol} 已过期（${e.expires}）：过期例外必须重新论证或删掉` });
		}
		if (seen.has(e.symbol)) {
			violations.push({ code: CODES.ERRCHECK_EXCLUDE_DUP, symbol: e.symbol, line: e.line, message: `${e.symbol} 重复登记（首次在第 ${seen.get(e.symbol)} 行）` });
		} else {
			seen.set(e.symbol, e.line);
		}
	}
	return violations;
}

export function staleSymbols(entries, hits) {
	return entries.filter((e) => (hits[e.symbol] ?? 0) === 0).map((e) => e.symbol);
}

export function orphanViolations(orphans) {
	return orphans.map((o) => ({
		code: CODES.ERRCHECK_EXCLUDE_ORPHAN,
		message: `// ${o.key}: 后面没有跟着任何符号行——错位的 why/expires 会被静默丢弃`,
	}));
}

export function exitCode(violations, findings, stale) {
	if (violations.some((v) => v.code === CODES.ERRCHECK_SURFACE_EMPTY)) return 2;
	return violations.length + findings.length + stale.length === 0 ? 0 : 1;
}

function errcheckArgs(excludeFile) {
	const args = ["-blank", "-ignoretests"];
	if (excludeFile) args.push("-exclude", excludeFile);
	args.push("./...");
	return args;
}

function runErrcheck(excludeFile) {
	const bin = path.join(ROOT, BIN);
	const r = spawnSync(bin, errcheckArgs(excludeFile), { cwd: ROOT, encoding: "utf8", maxBuffer: 64 * 1024 * 1024, timeout: CHILD_TIMEOUT_MS });
	if (r.error) return { status: "infra", message: String(r.error.message) };
	if (r.signal) return { status: "infra", message: `errcheck 被信号 ${r.signal} 终止（超时 ${CHILD_TIMEOUT_MS}ms）：门禁不许挂死` };
	const findings = `${r.stdout ?? ""}${r.stderr ?? ""}`.split("\n").filter((l) => l.trim() !== "");
	if (r.status !== 0 && r.status !== 1) return { status: "infra", message: `errcheck 退出码 ${r.status}：\n${findings.slice(0, 10).join("\n")}` };
	return { status: "ok", findings };
}

function ensureBinary() {
	if (existsSync(path.join(ROOT, BIN))) return true;
	const r = spawnSync("make", ["tools"], { cwd: ROOT, stdio: "inherit" });
	return r.status === 0 && existsSync(path.join(ROOT, BIN));
}

async function limitMap(items, limit, fn) {
	const out = new Array(items.length);
	let next = 0;
	const workers = Array.from({ length: Math.min(limit, items.length) }, async () => {
		while (next < items.length) {
			const i = next++;
			out[i] = await fn(items[i], i);
		}
	});
	await Promise.all(workers);
	return out;
}

async function countHits(entries, tmpDir) {
	const results = await limitMap(entries, STALE_CONCURRENCY, async (e, i) => {
		const file = path.join(tmpDir, `without-${i}.txt`);
		writeFileSync(file, entries.filter((_, j) => j !== i).map((x) => x.symbol).join("\n") + "\n");
		const r = runErrcheck(file);
		if (r.status !== "ok") throw new Error(r.message);
		return r.findings.length;
	});
	const hits = {};
	entries.forEach((e, i) => {
		hits[e.symbol] = results[i];
	});
	return hits;
}

function report(violations) {
	for (const v of violations) {
		const where = v.line ? `${EXCLUDES_FILE}:${v.line}` : EXCLUDES_FILE;
		console.error(`❌ ${v.code} ${v.symbol ? `${v.symbol} ` : ""}${where} → ${v.message}`);
	}
}

export async function main(argv = []) {
	if (argv.includes("--self-test")) return selfTest();
	if (argv.includes("--help")) {
		console.log("用法: node scripts/check-errcheck.mjs [--self-test] [--help]");
		return 0;
	}
	const text = readFileSync(path.join(ROOT, EXCLUDES_FILE), "utf8");
	const { entries, orphans } = parseExcludes(text);
	const violations = [...validateExcludes(entries), ...orphanViolations(orphans)];
	report(violations);
	if (!ensureBinary()) {
		console.error(`❌ ${CODES.ERRCHECK_BINARY_MISSING} 缺少 ${BIN} 且 make tools 失败：先跑一次 make tools（需要网络）`);
		return 2;
	}
	const full = runErrcheck(EXCLUDES_FILE);
	if (full.status !== "ok") {
		console.error(`❌ ${CODES.ERRCHECK_BINARY_MISSING} ${full.message}`);
		return 2;
	}
	for (const line of full.findings) console.error(`❌ ${CODES.ERRCHECK_FINDINGS} ${line}`);
	const tmpDir = mkdtempSync(path.join(tmpdir(), "errcheck-stale-"));
	let stale = [];
	try {
		const hits = await countHits(entries, tmpDir);
		stale = staleSymbols(entries, hits);
		for (const symbol of stale) {
			console.error(`❌ ${CODES.ERRCHECK_EXCLUDE_STALE} ${symbol} → 排除表里这条已经不再命中任何调用点（改好了就删掉它，别让它变成永久后门）`);
		}
	} finally {
		rmSync(tmpDir, { recursive: true, force: true });
	}
	console.log(
		`errcheck(#1167)：排除 ${entries.length} 条（都带 why/expires）· 未排除的丢弃 ${full.findings.length} 处 · 过期/无理由 ${violations.length} 条 · stale ${stale.length} 条`,
	);
	return exitCode(violations, full.findings, stale);
}

const cases = [
	{ name: "正常条目", text: "// why: 收尾\n// expires: 2099-01-01\n(io.Closer).Close\n", want: [] },
	{ name: "缺 why", text: "// expires: 2099-01-01\n(io.Closer).Close\n", want: [CODES.ERRCHECK_EXCLUDE_NO_WHY] },
	{ name: "缺 expires", text: "// why: 收尾\n(io.Closer).Close\n", want: [CODES.ERRCHECK_EXCLUDE_NO_EXPIRY] },
	{ name: "expires 形态错", text: "// why: 收尾\n// expires: 2099/01/01\n(io.Closer).Close\n", want: [CODES.ERRCHECK_EXCLUDE_BAD_EXPIRY] },
	{ name: "已过期", text: "// why: 收尾\n// expires: 2000-01-01\n(io.Closer).Close\n", want: [CODES.ERRCHECK_EXCLUDE_EXPIRED] },
	{
		name: "重复登记",
		text: "// why: a\n// expires: 2099-01-01\n(io.Closer).Close\n// why: b\n// expires: 2099-01-01\n(io.Closer).Close\n",
		want: [CODES.ERRCHECK_EXCLUDE_DUP],
	},
	{ name: "空表", text: "", want: [CODES.ERRCHECK_SURFACE_EMPTY] },
	{
		name: "只登记一条（低于下限）",
		text: "// why: 收尾\n// expires: 2099-01-01\n(io.Closer).Close\n",
		want: [CODES.ERRCHECK_SURFACE_EMPTY],
	},
];

export function selfTest() {
	let failed = 0;
	const check = (name, ok, detail) => {
		if (ok) return;
		failed++;
		console.error(`❌ 自测失败：${name} → ${detail}`);
	};
	for (const c of cases) {
		const minEntries = c.name.startsWith("正常") || c.name.startsWith("缺") || c.name.includes("expires") || c.name === "已过期" || c.name === "重复登记" ? 1 : MIN_EXCLUDES;
		const got = validateExcludes(parseExcludes(c.text).entries, { minEntries }).map((v) => v.code);
		check(c.name, JSON.stringify(got) === JSON.stringify(c.want), `code=${JSON.stringify(got)} 期望 ${JSON.stringify(c.want)}`);
	}
	const real = parseExcludes(readFileSync(path.join(ROOT, EXCLUDES_FILE), "utf8"));
	check("真文件解析出 ≥ 下限条", real.entries.length >= MIN_EXCLUDES, `entries=${real.entries.length}`);
	check("真文件没有孤儿 why/expires", real.orphans.length === 0, `orphans=${JSON.stringify(real.orphans)}`);
	check("stale 判定：零命中算 stale", JSON.stringify(staleSymbols([{ symbol: "a" }, { symbol: "b" }], { a: 1, b: 0 })) === '["b"]', "零命中的条目必须被判 stale");
	check("stale 判定：全命中不算 stale", staleSymbols([{ symbol: "a" }], { a: 3 }).length === 0, "有命中却判 stale = 假红");
	check("排除表里每条都带 why/expires 且未过期", validateExcludes(real.entries).length === 0, JSON.stringify(validateExcludes(real.entries)));
	check("孤儿 why/expires 判红", JSON.stringify(orphanViolations(parseExcludes("// why: 收尾\n").orphans).map((v) => v.code)) === JSON.stringify([CODES.ERRCHECK_EXCLUDE_ORPHAN]), "错位的 why: 必须报 ORPHAN");
	check("退出码：干净为 0", exitCode([], [], []) === 0, `got ${exitCode([], [], [])}`);
	check("退出码：违规为 1", exitCode([{ code: CODES.ERRCHECK_EXCLUDE_NO_WHY }], [], []) === 1 && exitCode([], ["x"], []) === 1 && exitCode([], [], ["x"]) === 1, "违规/未排除丢弃/stale 都必须为 1");
	check("退出码：判据失明为 2", exitCode([{ code: CODES.ERRCHECK_SURFACE_EMPTY }], [], []) === 2, `got ${exitCode([{ code: CODES.ERRCHECK_SURFACE_EMPTY }], [], [])}`);
	if (failed > 0) return 1;
	console.log(`check-errcheck 自测：${cases.length + 10} 组判据通过（解析 / why / expires / 过期 / 重复 / 下限 / 孤儿 / 退出码 / stale）`);
	return 0;
}

if (runsAsMain(import.meta.url)) {
	main(process.argv.slice(2))
		.then((code) => process.exit(code))
		.catch((err) => {
			console.error(`❌ ${CODES.ERRCHECK_BINARY_MISSING} ${err?.stack ?? err}`);
			process.exit(2);
		});
}
