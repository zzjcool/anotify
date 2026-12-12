#!/usr/bin/env node
/**
 * 耗时表 + 预算判据（#1175）
 *
 * 为什么需要它：反馈回路的长度决定「一次错误多久被发现」，而这条链路上此前一个数字都没有 ——
 * `make ci` 的耗时只是散落在几份报告里的快照，没有 artifact、没有预算、没有「这次比上次慢多少」。
 * 本脚本读 `go test -json` 与 `node --test --test-reporter=tap` 的日志，产出
 * `.ci-timings/summary.json`（每包 / 每测试文件 / 最慢用例），并按 `.anotify/timings-budget.json` 判定。
 *
 * 判据（锚点指向的常量即规则码，`@guard` 由 `scripts/check-annotations.mjs` 复算存在性）：
 *   TIMINGS_PACKAGE_OVER   单包超出上限 → 只告警（上限来自单机实测，CI 4 vCPU 未验证；拿到 artifact 数字前不挡合入）
 *   @guard scripts/check-ci-timings.mjs#TIMINGS_PACKAGE_MISSING  预算登记过的包没出现在日志里 → 失败
 *   @guard scripts/check-ci-timings.mjs#TIMINGS_NO_EVIDENCE      包为零，或包只有 start 没有终止事件（截断/中断）→ 失败（没有证据不是绿）
 *   @guard scripts/check-ci-timings.mjs#TIMINGS_TEST_FAILED      日志里有失败用例 / 包的 build-fail → 失败（替 `make test` 收口退出码；t.Skip 不算失败），并把每个失败用例的 output 尾部（`FAILURE_TAIL_LINES` / `FAILURE_TAIL_BYTES`）打出来——只有用例名的 `--- FAIL` 说不清挂在哪个断言（#1210）
 *   TIMINGS_WALL_SOFT / TIMINGS_CASE_SLOW → 只告警（软预算，不挡合入）
 *   @guard scripts/check-ci-timings.mjs#TIMINGS_BUDGET_INVALID   预算文件不可解析或缺字段 → 退出码 2（判据缺失不是绿）
 *
 * 用法：
 *   node scripts/check-ci-timings.mjs --go-log .ci-timings/go.json [--node-log .ci-timings/node.tap] [--out .ci-timings/summary.json]
 *   node scripts/check-ci-timings.mjs --compare .ci-timings/summary.prev.json --cur .ci-timings/summary.json
 *   node scripts/check-ci-timings.mjs --self-test
 *   node scripts/check-ci-timings.mjs --help
 *
 * 退出码：0 = 全部判据成立（可能带软预算告警）/ 1 = 有失败项 / 2 = 用法错误、日志或预算读不到。
 */
import fs from "node:fs";
import { mkdtempSync, writeFileSync, rmSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const MODULE_PREFIX = "github.com/zzjcool/anotify/";
export const BUDGET_PATH = ".anotify/timings-budget.json";
export const DEFAULT_TOP = 10;
export const PACKAGE_FLOOR_SEC = 0.05;
export const FAILURE_TAIL_LINES = 15;
export const FAILURE_TAIL_BYTES = 4096;

export const CODES = {
	TIMINGS_PACKAGE_OVER: "TIMINGS_PACKAGE_OVER",
	TIMINGS_PACKAGE_MISSING: "TIMINGS_PACKAGE_MISSING",
	TIMINGS_NO_EVIDENCE: "TIMINGS_NO_EVIDENCE",
	TIMINGS_TEST_FAILED: "TIMINGS_TEST_FAILED",
	TIMINGS_BUDGET_INVALID: "TIMINGS_BUDGET_INVALID",
	TIMINGS_WALL_SOFT: "TIMINGS_WALL_SOFT",
	TIMINGS_CASE_SLOW: "TIMINGS_CASE_SLOW",
};

const round = (n, digits = 3) => {
	if (!Number.isFinite(n)) return 0;
	const f = 10 ** digits;
	return Math.round(n * f) / f;
};

const num = (v) => (typeof v === "number" && Number.isFinite(v) ? v : 0);

export function normalizePkg(name) {
	let n = String(name ?? "").trim();
	if (n.startsWith(MODULE_PREFIX)) n = n.slice(MODULE_PREFIX.length);
	if (n.startsWith("./")) n = n.slice(2);
	return n.replace(/\/+$/, "");
}

function tail(lines, n = 20) {
	const out = (lines ?? []).map((l) => String(l).replace(/\n$/, ""));
	return out.slice(Math.max(0, out.length - n)).join("\n");
}

const NO_FAILURE_OUTPUT = "（没有 output 事件：失败正文不可得，看 .ci-timings/ 里的原始日志）";

function trimToBytes(text, maxBytes) {
	const buf = Buffer.from(text, "utf8");
	if (buf.length <= maxBytes) return { text, truncated: false };
	let cut = buf.length - maxBytes;
	while (cut < buf.length && (buf[cut] & 0xc0) === 0x80) cut++;
	return { text: buf.subarray(cut).toString("utf8"), truncated: true };
}

export function failureTail(value) {
	const lines = Array.isArray(value) ? value : String(value ?? "").split("\n");
	const kept = lines.map((l) => String(l).replace(/\n$/, ""));
	const cut = trimToBytes(kept.slice(-FAILURE_TAIL_LINES).join("\n").trim(), FAILURE_TAIL_BYTES);
	return { text: cut.text, truncated: kept.length > FAILURE_TAIL_LINES || cut.truncated };
}

export function formatFailureBlocks(failures) {
	const blocks = (failures ?? []).map((f) => {
		const named = f.test || f.name || "";
		const label = [f.package, named].filter(Boolean).join(" ") || "（未命名）";
		const bounded = typeof f.outputTruncated === "boolean" ? { text: String(f.output ?? ""), truncated: f.outputTruncated } : failureTail(f.output);
		const head = bounded.truncated ? `…（只保留尾部：最后 ${FAILURE_TAIL_LINES} 行 / ${FAILURE_TAIL_BYTES} 字节）\n` : "";
		return `  ── ${label}${named ? "" : "（包级）"} ──\n${head}${bounded.text || NO_FAILURE_OUTPUT}`;
	});
	return blocks.join("\n");
}

export function parseGoTestJSON(text) {
	const pkgs = new Map();
	const failures = [];
	let events = 0;
	let malformed = 0;
	let minTime = Number.POSITIVE_INFINITY;
	let maxTime = Number.NEGATIVE_INFINITY;
	const touch = (ev) => {
		const t = Date.parse(ev?.Time ?? "");
		if (!Number.isFinite(t)) return null;
		if (t < minTime) minTime = t;
		if (t > maxTime) maxTime = t;
		return t;
	};
	const pkgOf = (name) => {
		let p = pkgs.get(name);
		if (!p) {
			p = { package: name, name: normalizePkg(name), ok: true, action: "", elapsedSec: 0, output: [], tests: new Map(), ended: false, endedAt: null };
			pkgs.set(name, p);
		}
		return p;
	};
	const testOf = (p, name) => {
		let t = p.tests.get(name);
		if (!t) {
			t = { name, action: "", elapsedSec: 0, output: [] };
			p.tests.set(name, t);
		}
		return t;
	};
	for (const raw of String(text ?? "").split("\n")) {
		const line = raw.trim();
		if (!line) continue;
		let ev;
		try {
			ev = JSON.parse(line);
		} catch {
			malformed++;
			continue;
		}
		if (!ev || (typeof ev.Package !== "string" && typeof ev.ImportPath !== "string")) {
			malformed++;
			continue;
		}
		events++;
		const at = touch(ev);
		const p = pkgOf(typeof ev.Package === "string" ? ev.Package : ev.ImportPath);
		const action = String(ev.Action ?? "");
		if (typeof ev.Test === "string" && ev.Test) {
			const t = testOf(p, ev.Test);
			if (action === "output") {
				t.output.push(ev.Output ?? "");
				continue;
			}
			if (action === "pass" || action === "fail" || action === "skip") {
				t.action = action;
				t.elapsedSec = num(ev.Elapsed);
				if (action === "fail") failures.push({ package: p.name, name: ev.Test, action, elapsedSec: t.elapsedSec, output: tail(t.output) });
			}
			continue;
		}
		if (action === "output" || action === "build-output") {
			p.output.push(ev.Output ?? "");
			continue;
		}
		if (action.startsWith("start")) {
			p.startedAt = at;
			continue;
		}
		if (action === "build-fail") {
			p.action = "fail";
			p.ok = false;
			p.ended = true;
			p.endedAt = at;
			if (!failures.some((f) => f.package === p.name)) failures.push({ package: p.name, name: "", action, elapsedSec: 0, output: tail(p.output) });
			continue;
		}
		if (action === "pass" || action === "fail" || action === "skip") {
			p.action = action;
			p.ok = action !== "fail";
			p.elapsedSec = num(ev.Elapsed);
			p.ended = true;
			p.endedAt = at;
			if (action === "fail" && !failures.some((f) => f.package === p.name)) {
				failures.push({ package: p.name, name: "", action, elapsedSec: p.elapsedSec, output: tail(p.output) });
			}
			continue;
		}
	}
	const packages = [...pkgs.values()].map((p) => {
		const tests = [...p.tests.values()].map((t) => ({
			name: t.name,
			action: t.action,
			elapsedSec: round(t.elapsedSec),
		}));
		tests.sort((a, b) => b.elapsedSec - a.elapsedSec);
		return {
			name: p.name,
			ok: p.ok,
			action: p.action,
			complete: p.ended === true,
			elapsedSec: round(p.elapsedSec),
			testCount: tests.filter((t) => t.action === "pass").length,
			skippedCount: tests.filter((t) => t.action === "skip").length,
			tests,
			output: p.output,
		};
	});
	packages.sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
	const wallSec = Number.isFinite(minTime) && Number.isFinite(maxTime) ? round((maxTime - minTime) / 1000) : 0;
	return { packages, failures, events, malformed, wallSec };
}

const NODE_OK = /^\s*(not ok|ok)\s+\d+\s+-\s+(.*)$/;
const NODE_DURATION = /^\s*duration_ms:\s*([\d.]+)\s*$/;

export function parseNodeTAP(text) {
	const suites = [];
	const failures = [];
	let pending = null;
	let malformed = 0;
	for (const raw of String(text ?? "").split("\n")) {
		const line = raw.replace(/\r$/, "");
		const head = line.match(NODE_OK);
		if (head) {
			pending = { name: head[2].trim(), ok: head[1].trim() === "ok", durationMs: 0 };
			continue;
		}
		const dur = line.match(NODE_DURATION);
		if (dur && pending) {
			pending.durationMs = Number(dur[1]);
			suites.push(pending);
			if (!pending.ok) failures.push({ name: pending.name });
			pending = null;
			continue;
		}
		if (/^\s*(not ok|ok)\s+\d+/.test(line)) malformed++;
	}
	const totalSec = round(suites.reduce((s, x) => s + num(x.durationMs), 0) / 1000);
	return { suites, failures, totalSec, malformed };
}

export function summarize({ go, node = null, generatedAt = "", top = DEFAULT_TOP } = {}) {
	const packages = (go?.packages ?? []).map((p) => ({
		name: p.name,
		elapsedSec: round(p.elapsedSec),
		testCount: p.testCount ?? 0,
		ok: p.ok !== false,
		complete: p.complete !== false,
	}));
	packages.sort((a, b) => b.elapsedSec - a.elapsedSec || (a.name < b.name ? -1 : 1));
	const cases = [];
	for (const p of go?.packages ?? []) {
		for (const t of p.tests ?? []) {
			if (t.action !== "pass" || !(t.elapsedSec > 0)) continue;
			cases.push({ package: p.name, test: t.name, elapsedSec: round(t.elapsedSec) });
		}
	}
	cases.sort((a, b) => b.elapsedSec - a.elapsedSec || (a.package < b.package ? -1 : 1));
	const suiteList = (node?.suites ?? []).map((s) => ({ name: s.name, elapsedSec: round(num(s.durationMs) / 1000), ok: s.ok !== false }));
	suiteList.sort((a, b) => b.elapsedSec - a.elapsedSec || (a.name < b.name ? -1 : 1));
	return {
		schemaVersion: 1,
		generatedAt,
		go: {
			wallSec: round(go?.wallSec ?? 0),
			totalSec: round(packages.reduce((s, p) => s + p.elapsedSec, 0)),
			packageCount: packages.length,
			testCount: packages.reduce((s, p) => s + p.testCount, 0),
			skippedCount: (go?.packages ?? []).reduce((s, p) => s + (p.skippedCount ?? 0), 0),
			packages,
			failedTests: (go?.failures ?? []).map((f) => {
				const out = failureTail(f.output);
				return { package: f.package, test: f.name, action: f.action, output: out.text, outputTruncated: out.truncated };
			}),
		},
		node: node ? { totalSec: round(node.totalSec ?? 0), suiteCount: suiteList.length, suites: suiteList, failedTests: node.failures ?? [] } : null,
		slowestCases: cases.slice(0, top),
	};
}

export function loadBudget(text, file = "budget") {
	let raw;
	try {
		raw = JSON.parse(text);
	} catch (err) {
		throw new Error(`${CODES.TIMINGS_BUDGET_INVALID}: ${file} 不是合法 JSON（${err.message}）`);
	}
	if (!raw || typeof raw !== "object" || Array.isArray(raw)) throw new Error(`${CODES.TIMINGS_BUDGET_INVALID}: ${file} 顶层必须是对象`);
	if (raw.schemaVersion !== 1) throw new Error(`${CODES.TIMINGS_BUDGET_INVALID}: ${file} 的 schemaVersion 必须是 1`);
	if (typeof raw.wallSoftSec !== "number" || !(raw.wallSoftSec > 0)) throw new Error(`${CODES.TIMINGS_BUDGET_INVALID}: ${file} 缺 wallSoftSec（软预算，正数秒）`);
	if (typeof raw.caseSoftSec !== "number" || !(raw.caseSoftSec > 0)) throw new Error(`${CODES.TIMINGS_BUDGET_INVALID}: ${file} 缺 caseSoftSec（单用例告警门槛，正数秒）`);
	if (!raw.packages || typeof raw.packages !== "object" || Array.isArray(raw.packages)) throw new Error(`${CODES.TIMINGS_BUDGET_INVALID}: ${file} 缺 packages 表`);
	const packages = {};
	for (const [name, cap] of Object.entries(raw.packages)) {
		if (!cap || typeof cap !== "object" || typeof cap.maxSec !== "number" || !(cap.maxSec > 0))
			throw new Error(`${CODES.TIMINGS_BUDGET_INVALID}: ${file} 的 packages.${name} 缺 maxSec（正数秒）`);
		packages[normalizePkg(name)] = { maxSec: cap.maxSec };
	}
	if (!Object.keys(packages).length) throw new Error(`${CODES.TIMINGS_BUDGET_INVALID}: ${file} 的 packages 为空 —— 空预算等于没有判据`);
	return { schemaVersion: 1, wallSoftSec: raw.wallSoftSec, caseSoftSec: raw.caseSoftSec, packages };
}

export function judgeTimings(summary, budget) {
	const failures = [];
	const warnings = [];
	const packages = summary?.go?.packages ?? [];
	if (!packages.length) {
		failures.push({ code: CODES.TIMINGS_NO_EVIDENCE, message: "日志里解析到零个包 —— 空日志/解析器失明与「全绿」同形，不许当绿" });
	}
	const truncated = packages.filter((p) => p.complete === false);
	if (truncated.length) {
		failures.push({ code: CODES.TIMINGS_NO_EVIDENCE, message: `${truncated.length} 个包只有 start 没有终止事件（日志被截断/进程被中断）：${truncated.map((p) => p.name).join(", ")}` });
	}
	const failed = [...(summary?.go?.failedTests ?? []), ...(summary?.node?.failedTests ?? [])];
	if (failed.length) {
		const names = failed.map((f) => (f.test ? `${f.package} ${f.test}` : f.package || f.name)).join(", ");
		failures.push({ code: CODES.TIMINGS_TEST_FAILED, message: `${failed.length} 项失败：${names}\n${formatFailureBlocks(failed)}` });
	}
	const known = new Map(packages.map((p) => [normalizePkg(p.name), p]));
	for (const [name, cap] of Object.entries(budget?.packages ?? {})) {
		const hit = known.get(normalizePkg(name));
		if (!hit) {
			failures.push({ code: CODES.TIMINGS_PACKAGE_MISSING, message: `${name} 在上限表里，但这次日志没有它 —— 预算没有被实测，不能算通过` });
			continue;
		}
		if (hit.elapsedSec > cap.maxSec) {
			warnings.push({ code: CODES.TIMINGS_PACKAGE_OVER, message: `${hit.name} ${hit.elapsedSec}s > 上限 ${cap.maxSec}s（超 ${round(hit.elapsedSec - cap.maxSec)}s）—— 上限来自单机实测、CI 4 vCPU 尚未验证，先只告警` });
		}
	}
	const wall = num(summary?.go?.wallSec);
	if (budget?.wallSoftSec && wall > budget.wallSoftSec) {
		warnings.push({ code: CODES.TIMINGS_WALL_SOFT, message: `墙钟 ${wall}s 超出软预算 ${budget.wallSoftSec}s（软预算不挡合入，但请说明本次为什么变慢）` });
	}
	const caseCap = num(budget?.caseSoftSec);
	const slowCases = caseCap > 0 ? (summary?.slowestCases ?? []).filter((c) => c.elapsedSec > caseCap) : [];
	if (slowCases.length) {
		const head = slowCases.slice(0, 5).map((c) => `${c.package} ${c.test} ${c.elapsedSec}s`).join("；");
		warnings.push({ code: CODES.TIMINGS_CASE_SLOW, message: `${slowCases.length} 个用例超过 ${caseCap}s（${head}）—— 新增慢用例看上面的 top-N 表` });
	}
	return { failures, warnings };
}

function pad(s, n) {
	const str = String(s);
	const width = [...str].reduce((w, ch) => w + (ch.codePointAt(0) > 0x2e80 ? 2 : 1), 0);
	return str + " ".repeat(Math.max(0, n - width));
}

export function formatReport(summary, { budget = null, verdict = null, top = DEFAULT_TOP } = {}) {
	const lines = [];
	const go = summary?.go ?? {};
	lines.push(`== go test（墙钟 ${go.wallSec ?? 0}s / 包 ${go.packageCount ?? 0} / 用例 ${go.testCount ?? 0} / 跳过 ${go.skippedCount ?? 0}）==`);
	lines.push(`  ${pad("包", 34)}${pad("耗时", 10)}${pad("用例", 8)}预算`);
	const allPkgs = go.packages ?? [];
	const shown = allPkgs.filter((p) => p.elapsedSec >= PACKAGE_FLOOR_SEC || budget?.packages?.[normalizePkg(p.name)]);
	for (const p of shown) {
		const cap = budget?.packages?.[normalizePkg(p.name)];
		const mark = cap ? (p.elapsedSec > cap.maxSec ? `⚠️ 超出 ${cap.maxSec}s` : `≤ ${cap.maxSec}s`) : "";
		lines.push(`  ${pad(p.name, 34)}${pad(`${p.elapsedSec}s`, 10)}${pad(p.testCount ?? 0, 8)}${mark}`);
	}
	if (allPkgs.length > shown.length) lines.push(`  …… 其余 ${allPkgs.length - shown.length} 个包低于 ${PACKAGE_FLOOR_SEC}s（未列出）`);
	lines.push("");
	lines.push(`== 最慢用例 top-${top} ==`);
	const cases = (summary?.slowestCases ?? []).slice(0, top);
	if (!cases.length) lines.push("  （没有解析到带耗时的用例）");
	for (const [i, c] of cases.entries()) lines.push(`  ${String(i + 1).padStart(2)}. ${pad(`${c.package} ${c.test}`, 58)} ${c.elapsedSec}s`);
	if (summary?.node) {
		lines.push("");
		lines.push(`== node --test（合计 ${summary.node.totalSec}s / 文件 ${summary.node.suiteCount}）==`);
		for (const s of (summary.node.suites ?? []).slice(0, top)) lines.push(`  ${pad(s.name, 58)}${s.elapsedSec}s`);
	}
	for (const w of verdict?.warnings ?? []) lines.push(`⚠️  ${w.code}: ${w.message}`);
	for (const f of verdict?.failures ?? []) lines.push(`❌ ${f.code}: ${f.message}`);
	return lines.join("\n");
}

export function formatDiff(prev, cur, top = DEFAULT_TOP) {
	const before = new Map(((prev?.go?.packages ?? [])).map((p) => [normalizePkg(p.name), p.elapsedSec]));
	const after = new Map(((cur?.go?.packages ?? [])).map((p) => [normalizePkg(p.name), p.elapsedSec]));
	const rows = [];
	for (const [name, sec] of after) {
		if (!before.has(name)) {
			rows.push({ name, kind: "new", delta: sec, cur: sec, prev: null });
			continue;
		}
		rows.push({ name, kind: "same", delta: round(sec - before.get(name)), cur: sec, prev: before.get(name) });
	}
	for (const [name, sec] of before) if (!after.has(name)) rows.push({ name, kind: "gone", delta: round(-sec), cur: null, prev: sec });
	rows.sort((a, b) => Math.abs(b.delta) - Math.abs(a.delta) || (a.name < b.name ? -1 : 1));
	const shown = rows.filter((r) => r.kind !== "same" || Math.abs(r.delta) >= 0.1).slice(0, top);
	const lines = [`== 与上一份对比（${prev?.generatedAt ?? "?"} → ${cur?.generatedAt ?? "?"}）==`];
	lines.push(`  合计 ${prev?.go?.wallSec ?? 0}s → ${cur?.go?.wallSec ?? 0}s（墙钟）`);
	for (const r of shown) {
		if (r.kind === "new") lines.push(`  新增 ${pad(r.name, 34)} ${r.cur}s`);
		else if (r.kind === "gone") lines.push(`  消失 ${pad(r.name, 34)} ${r.prev}s`);
		else {
			const sign = r.delta > 0 ? "+" : "";
			lines.push(`  ${pad(`${sign}${r.delta}s`, 10)}${pad(r.name, 34)} ${r.prev}s → ${r.cur}s`);
		}
	}
	const rest = rows.length - shown.length;
	if (rest > 0) lines.push(`  其余 ${rest} 个包波动 < 0.1s（未列出）`);
	return lines.join("\n");
}

function readJson(file) {
	let text;
	try {
		text = fs.readFileSync(file, "utf8");
	} catch (err) {
		throw new Error(`读不到 ${file}：${err.message}`);
	}
	try {
		return JSON.parse(text);
	} catch (err) {
		throw new Error(`${file} 不是合法 JSON：${err.message}`);
	}
}

function selfTest() {
	let failed = 0;
	const verdictOf = (name, ok, detail = "") => {
		if (ok) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
		}
	};
	const codes = (v) => [...v.failures, ...v.warnings].map((x) => x.code);

	const ev = (extra) => JSON.stringify({ Time: "2026-12-11T00:00:00.000Z", Package: "github.com/zzjcool/anotify/internal/protocol", ...extra });
	const baseLog = [
		ev({ Action: "start" }),
		ev({ Action: "run", Test: "TestFast" }),
		ev({ Action: "pass", Test: "TestFast", Elapsed: 0.01 }),
		ev({ Action: "run", Test: "TestSlow" }),
		ev({ Action: "pass", Test: "TestSlow", Elapsed: 2.5 }),
		JSON.stringify({ Time: "2026-12-11T00:00:06.000Z", Action: "output", Package: "github.com/zzjcool/anotify/internal/protocol", Output: "PASS\n" }),
		JSON.stringify({ Time: "2026-12-11T00:00:06.000Z", Action: "pass", Package: "github.com/zzjcool/anotify/internal/protocol", Elapsed: 6 }),
		JSON.stringify({ Time: "2026-12-11T00:00:06.000Z", Action: "start", Package: "github.com/zzjcool/anotify/internal/store" }),
		JSON.stringify({ Time: "2026-12-11T00:01:06.000Z", Action: "pass", Package: "github.com/zzjcool/anotify/internal/store", Elapsed: 60 }),
	].join("\n");
	const baseBudget = { schemaVersion: 1, wallSoftSec: 240, caseSoftSec: 1, packages: { "internal/protocol": { maxSec: 10 }, "internal/store": { maxSec: 120 } } };

	const go = parseGoTestJSON(baseLog);
	verdictOf(
		"① 解析 go test -json：两包耗时 / 用例耗时 / 墙钟",
		go.packages.length === 2 &&
			go.packages.find((p) => p.name === "internal/protocol")?.elapsedSec === 6 &&
			go.packages.find((p) => p.name === "internal/store")?.elapsedSec === 60 &&
			go.wallSec === 66 &&
			go.packages.find((p) => p.name === "internal/protocol").tests.some((t) => t.name === "TestSlow" && t.elapsedSec === 2.5),
		JSON.stringify({ wall: go.wallSec, pkgs: go.packages.map((p) => `${p.name}:${p.elapsedSec}`) }),
	);

	const sum = summarize({ go, generatedAt: "t0", top: 3 });
	verdictOf("② summary：包按耗时降序 + 最慢用例 top-3 + 别名家已去模块前缀", sum.go.packages[0].name === "internal/store" && sum.slowestCases[0].test === "TestSlow" && sum.go.failedTests.length === 0, JSON.stringify(sum.go.packages));
	verdictOf("③ 上限之内的包不报红（绿侧）", judgeTimings(sum, baseBudget).failures.length === 0, JSON.stringify(codes(judgeTimings(sum, baseBudget))));

	const tight = { ...baseBudget, packages: { "internal/protocol": { maxSec: 5 }, "internal/store": { maxSec: 120 } } };
	const tightV = judgeTimings(sum, tight);
	verdictOf("④ 单包超出上限 → TIMINGS_PACKAGE_OVER 告警（上限来自单机实测、CI 4 vCPU 未验证，先只告警不挡合入）", tightV.warnings.some((f) => f.code === CODES.TIMINGS_PACKAGE_OVER && f.message.includes("internal/protocol")) && tightV.failures.length === 0, JSON.stringify(codes(tightV)));

	const missing = judgeTimings(sum, { ...baseBudget, packages: { ...baseBudget.packages, "internal/server": { maxSec: 100 } } });
	verdictOf("⑤ 预算登记过的包不在日志里 → TIMINGS_PACKAGE_MISSING", missing.failures.some((f) => f.code === CODES.TIMINGS_PACKAGE_MISSING && f.message.includes("internal/server")), JSON.stringify(codes(missing)));

	const empty = summarize({ go: parseGoTestJSON(""), generatedAt: "t0" });
	const emptyV = judgeTimings(empty, { ...baseBudget, packages: {} });
	verdictOf("⑥ 空日志 → TIMINGS_NO_EVIDENCE（空与全绿必须可区分）", emptyV.failures.some((f) => f.code === CODES.TIMINGS_NO_EVIDENCE), JSON.stringify(codes(emptyV)));

	const truncLog = [ev({ Action: "start" }), JSON.stringify({ Time: "2026-12-11T00:00:00.000Z", Action: "start", Package: "github.com/zzjcool/anotify/internal/store" })].join("\n");
	const truncGo = parseGoTestJSON(truncLog);
	const truncV = judgeTimings(summarize({ go: truncGo, generatedAt: "t0" }), { ...baseBudget, packages: {} });
	verdictOf("⑥b 包只有 start、没有终止事件（OOM/中断留下的半份日志）→ TIMINGS_NO_EVIDENCE", truncGo.packages.length === 2 && truncGo.packages.every((p) => p.complete === false) && truncV.failures.some((f) => f.code === CODES.TIMINGS_NO_EVIDENCE && f.message.includes("截断")), JSON.stringify(codes(truncV)));

	const failLog = [
		ev({ Action: "run", Test: "TestBroken" }),
		ev({ Action: "output", Test: "TestBroken", Output: "    x_test.go:12: want 1, got 2\n" }),
		JSON.stringify({ Time: "2026-12-11T00:00:01.000Z", Action: "fail", Package: "github.com/zzjcool/anotify/internal/protocol", Test: "TestBroken", Elapsed: 0.2 }),
		JSON.stringify({ Time: "2026-12-11T00:00:01.000Z", Action: "fail", Package: "github.com/zzjcool/anotify/internal/protocol", Elapsed: 0.4 }),
	].join("\n");
	const failGo = parseGoTestJSON(failLog);
	const failSum = summarize({ go: failGo, generatedAt: "t0" });
	const failV = judgeTimings(failSum, baseBudget);
	verdictOf("⑦ 失败用例 → TIMINGS_TEST_FAILED，且点名用例并带日志尾行", failV.failures.some((f) => f.code === CODES.TIMINGS_TEST_FAILED && f.message.includes("TestBroken")) && failGo.failures.some((f) => f.output.includes("want 1, got 2")), JSON.stringify(failGo.failures));

	const failMsg = failV.failures.find((f) => f.code === CODES.TIMINGS_TEST_FAILED)?.message ?? "";
	verdictOf("⑦d 失败正文进日志：TIMINGS_TEST_FAILED 里能读到 t.Fatalf 文本（不是只有用例名）", failMsg.includes("TestBroken") && failMsg.includes("want 1, got 2") && failMsg.includes("──"), failMsg);

	const failedEvent = (test) => JSON.stringify({ Time: "2026-12-11T00:00:01.000Z", Action: "fail", Package: "github.com/zzjcool/anotify/internal/protocol", Test: test, Elapsed: 0.2 });
	const failureMessage = (log) => {
		const v = judgeTimings(summarize({ go: parseGoTestJSON(log), generatedAt: "t0" }), baseBudget);
		return v.failures.find((f) => f.code === CODES.TIMINGS_TEST_FAILED)?.message ?? "";
	};

	const verboseLog = [
		ev({ Action: "run", Test: "TestVerbose" }),
		...Array.from({ length: 40 }, (_, i) => ev({ Action: "output", Test: "TestVerbose", Output: `    verbose_test.go:${i + 1}: 第 ${i + 1} 行\n` })),
		failedEvent("TestVerbose"),
	].join("\n");
	const verboseMsg = failureMessage(verboseLog);
	verdictOf(
		"⑦e 正文只留最后 15 行：早期行被砍掉，并明说只保留了尾部",
		verboseMsg.includes("第 40 行") && verboseMsg.includes("第 26 行") && !verboseMsg.includes("第 25 行") && !verboseMsg.includes("第 1 行") && verboseMsg.includes("只保留尾部"),
		verboseMsg.slice(0, 400),
	);

	const hugeLog = [
		ev({ Action: "run", Test: "TestHuge" }),
		ev({ Action: "output", Test: "TestHuge", Output: `${"x".repeat(8000)}\n` }),
		ev({ Action: "output", Test: "TestHuge", Output: "    huge_test.go:9: TAIL-MARKER 正文尾部\n" }),
		failedEvent("TestHuge"),
	].join("\n");
	const hugeMsg = failureMessage(hugeLog);
	verdictOf(
		"⑦f 超长正文按 4KB 上限截断（不切坏 UTF-8），尾部标记仍在",
		hugeMsg.includes("TAIL-MARKER") && hugeMsg.includes("只保留尾部") && Buffer.byteLength(hugeMsg, "utf8") <= FAILURE_TAIL_BYTES + 400,
		`bytes=${Buffer.byteLength(hugeMsg, "utf8")}`,
	);

	const silentMsg = failureMessage([ev({ Action: "run", Test: "TestSilent" }), failedEvent("TestSilent")].join("\n"));
	verdictOf(
		"⑦g 没有 output 事件时不是静默空白：明说正文不可得，失败仍然成立",
		silentMsg.includes("没有 output 事件") && silentMsg.includes("TestSilent"),
		silentMsg,
	);

	const skipLog = [
		ev({ Action: "start" }),
		ev({ Action: "run", Test: "TestNeedsDist" }),
		ev({ Action: "output", Test: "TestNeedsDist", Output: "    static_test.go:114: SKIP_DIST=1\n" }),
		ev({ Action: "skip", Test: "TestNeedsDist", Elapsed: 0 }),
		ev({ Action: "pass", Elapsed: 2 }),
		JSON.stringify({ Time: "2026-12-11T00:00:02.000Z", Action: "skip", Package: "github.com/zzjcool/anotify/internal/notests" }),
	].join("\n");
	const skipGo = parseGoTestJSON(skipLog);
	const skipSum = summarize({ go: skipGo, generatedAt: "t0" });
	const skipV = judgeTimings(skipSum, { ...baseBudget, packages: { "internal/protocol": { maxSec: 10 } } });
	verdictOf(
		"⑦b t.Skip 与被跳过的包（[no test files]）不算失败：单独计数、包仍 ok（SKIP_DIST=1 的 make test 必须绿）",
		skipGo.failures.length === 0 && skipSum.go.failedTests.length === 0 && skipSum.go.skippedCount === 1 && skipV.failures.length === 0 && skipSum.go.packages.every((p) => p.ok),
		JSON.stringify({ failures: skipGo.failures, skipped: skipSum.go.skippedCount }),
	);

	const buildLog = [
		JSON.stringify({ ImportPath: "github.com/zzjcool/anotify/internal/protocol", Action: "build-output", Output: "# github.com/zzjcool/anotify/internal/protocol\n" }),
		JSON.stringify({ ImportPath: "github.com/zzjcool/anotify/internal/protocol", Action: "build-output", Output: "./p.go:3:23: undefined: undefinedSymbol\n" }),
		JSON.stringify({ ImportPath: "github.com/zzjcool/anotify/internal/protocol", Action: "build-fail" }),
	].join("\n");
	const buildGo = parseGoTestJSON(buildLog);
	const buildV = judgeTimings(summarize({ go: buildGo, generatedAt: "t0" }), { ...baseBudget, packages: { "internal/protocol": { maxSec: 10 } } });
	verdictOf(
		"⑦c 编译/vet 错误（ImportPath + build-output/build-fail）算包失败、正文进 output，不计 malformed（make test 不再只打 [build failed]）",
		buildGo.malformed === 0 && buildGo.events === 3 && buildGo.failures.length === 1 && buildGo.failures[0].output.includes("undefined: undefinedSymbol") && buildV.failures.some((f) => f.code === CODES.TIMINGS_TEST_FAILED && f.message.includes("internal/protocol")) && !buildV.failures.some((f) => f.code === CODES.TIMINGS_NO_EVIDENCE),
		JSON.stringify({ malformed: buildGo.malformed, failures: buildGo.failures }),
	);

	const softV = judgeTimings(sum, { ...baseBudget, wallSoftSec: 10 });
	verdictOf("⑧ 墙钟超出软预算 → 只出 TIMINGS_WALL_SOFT 告警，不产生失败项", softV.warnings.some((w) => w.code === CODES.TIMINGS_WALL_SOFT) && softV.failures.length === 0, JSON.stringify(codes(softV)));

	const sleepV = judgeTimings(sum, baseBudget);
	verdictOf("⑨ 单个 2.5s 用例 → TIMINGS_CASE_SLOW 告警点名它，且排在最慢用例第一位（time.Sleep(2s) 的判据）", sleepV.warnings.some((w) => w.code === CODES.TIMINGS_CASE_SLOW && w.message.includes("TestSlow")) && sum.slowestCases[0].test === "TestSlow", JSON.stringify(codes(sleepV)));

	const tap = [
		"TAP version 13",
		"# Subtest: scripts/v4-frontend.test.mjs",
		"ok 1 - scripts/v4-frontend.test.mjs",
		"  ---",
		"  duration_ms: 120.5",
		"  ...",
		"# Subtest: scripts/hash.test.mjs",
		"ok 2 - scripts/hash.test.mjs",
		"  ---",
		"  duration_ms: 27.5",
		"  ...",
	].join("\n");
	const node = parseNodeTAP(tap);
	const nodeSum = summarize({ go, node, generatedAt: "t0" });
	verdictOf("⑩ 解析 node TAP：每文件耗时 + 合计", node.suites.length === 2 && node.totalSec === 0.148 && nodeSum.node.suites[0].name === "scripts/v4-frontend.test.mjs", JSON.stringify({ total: node.totalSec, suites: node.suites }));

	const nodeFail = parseNodeTAP(["TAP version 13", "# Subtest: x.test.mjs", "not ok 1 - x.test.mjs", "  ---", "  duration_ms: 5", "  ..."].join("\n"));
	verdictOf("⑪ node TAP 的 not ok → 失败项（不被当成通过）", nodeFail.failures.length === 1 && nodeFail.suites[0].ok === false, JSON.stringify(nodeFail.failures));

	const prev = summarize({ go: parseGoTestJSON(["", JSON.stringify({ Time: "2026-12-11T00:00:00.000Z", Action: "start", Package: "github.com/zzjcool/anotify/internal/protocol" }), JSON.stringify({ Time: "2026-12-11T00:00:03.000Z", Action: "pass", Package: "github.com/zzjcool/anotify/internal/protocol", Elapsed: 3 }), JSON.stringify({ Time: "2026-12-11T00:00:03.000Z", Action: "pass", Package: "github.com/zzjcool/anotify/internal/gone", Elapsed: 1 })].filter(Boolean).join("\n")), generatedAt: "t-prev" });
	const diff = formatDiff(prev, sum);
	verdictOf("⑫ 差异表：变慢带 +、消失的包单独标出", diff.includes("+3s") && diff.includes("internal/gone") && diff.includes("消失"), diff);

	const budgetOk = (() => {
		try {
			return loadBudget(JSON.stringify(baseBudget), "fixture");
		} catch {
			return null;
		}
	})();
	const budgetBad = (() => {
		try {
			loadBudget("{not json", "fixture");
			return null;
		} catch (err) {
			return err.message;
		}
	})();
	const budgetNoCap = (() => {
		try {
			loadBudget(JSON.stringify({ ...baseBudget, packages: { "internal/protocol": {} } }), "fixture");
			return null;
		} catch (err) {
			return err.message;
		}
	})();
	verdictOf("⑬ 预算文件：合法则归一化包名，坏 JSON / 缺 maxSec 一律 TIMINGS_BUDGET_INVALID", budgetOk?.packages?.["internal/protocol"]?.maxSec === 10 && budgetBad?.includes(CODES.TIMINGS_BUDGET_INVALID) && budgetNoCap?.includes(CODES.TIMINGS_BUDGET_INVALID), JSON.stringify({ budgetBad, budgetNoCap }));

	const report = formatReport(sum, { budget: loadBudget(JSON.stringify(baseBudget), "fixture"), verdict: judgeTimings(sum, loadBudget(JSON.stringify(baseBudget), "fixture")) });
	verdictOf("⑭ 报表：每包耗时 + top-N 用例 + 预算标记", report.includes("internal/store") && report.includes("TestSlow") && report.includes("≤ 10s"), report.split("\n").slice(0, 4).join(" / "));

	const dir = mkdtempSync(path.join(tmpdir(), "ci-timings-selftest-"));
	try {
		const goLog = path.join(dir, "go.json");
		writeFileSync(goLog, baseLog);
		const budgetFile = path.join(dir, "budget.json");
		writeFileSync(budgetFile, JSON.stringify(baseBudget));
		const out = path.join(dir, "summary.json");
		const run = (args) => spawnSync(process.execPath, [fileURLToPath(import.meta.url), ...args], { encoding: "utf8" });
		const good = run(["--go-log", goLog, "--budget", budgetFile, "--out", out]);
		const written = fs.existsSync(out) ? JSON.parse(fs.readFileSync(out, "utf8")) : null;
		verdictOf("⑮ CLI 绿：exit 0 并写 summary.json（含 slowestCases）", good.status === 0 && written?.go?.packageCount === 2 && written.slowestCases[0].test === "TestSlow", `status=${good.status} out=${good.stdout.slice(-200)} err=${good.stderr.slice(-200)}`);

		const again = run(["--go-log", goLog, "--budget", budgetFile, "--out", out]);
		verdictOf("⑯ 第二次运行：旧 summary 轮转成 .prev（对比有对象）", again.status === 0 && fs.existsSync(`${out}.prev`) && again.stdout.includes("与上一份对比"), `status=${again.status} ${again.stdout.slice(-200)}`);

		const tightFile = path.join(dir, "tight.json");
		writeFileSync(tightFile, JSON.stringify(tight));
		const soft = run(["--go-log", goLog, "--budget", tightFile, "--out", path.join(dir, "soft.json")]);
		verdictOf("⑰ CLI 超上限：exit 0 + 打出 TIMINGS_PACKAGE_OVER 告警（基建方差不会把 CI 判红）", soft.status === 0 && `${soft.stdout}${soft.stderr}`.includes(CODES.TIMINGS_PACKAGE_OVER), `status=${soft.status} out=${soft.stdout.slice(-300)}`);

		const failFile = path.join(dir, "fail.json");
		writeFileSync(failFile, failLog);
		const red = run(["--go-log", failFile, "--no-budget", "--out", path.join(dir, "red.json")]);
		verdictOf("⑰b CLI 红：失败用例 exit 1，且失败正文（t.Fatalf 文本）进 CI 日志", red.status === 1 && `${red.stdout}${red.stderr}`.includes(CODES.TIMINGS_TEST_FAILED) && `${red.stdout}${red.stderr}`.includes("want 1, got 2"), `status=${red.status} out=${red.stdout.slice(-300)} err=${red.stderr.slice(-300)}`);

		const truncFile = path.join(dir, "trunc.json");
		writeFileSync(truncFile, truncLog);
		const truncatedRun = run(["--go-log", truncFile, "--no-budget"]);
		verdictOf("⑰c CLI 红：截断日志 exit 1 且打出 TIMINGS_NO_EVIDENCE", truncatedRun.status === 1 && `${truncatedRun.stdout}${truncatedRun.stderr}`.includes(CODES.TIMINGS_NO_EVIDENCE), `status=${truncatedRun.status}`);

		const noBudget = run(["--go-log", goLog, "--no-budget", "--out", path.join(dir, "nb.json")]);
		verdictOf("⑱ --no-budget：只收口用例失败，不做预算判定", noBudget.status === 0 && !`${noBudget.stdout}${noBudget.stderr}`.includes(CODES.TIMINGS_PACKAGE_MISSING), `status=${noBudget.status} out=${noBudget.stdout.slice(-200)}`);

		const usage = run([]);
		verdictOf("⑲ 用法错误（缺 --go-log）→ exit 2", usage.status === 2, `status=${usage.status}`);
		const missingLog = run(["--go-log", path.join(dir, "nope.json"), "--budget", budgetFile]);
		verdictOf("⑳ 日志读不到 → exit 2（不是绿）", missingLog.status === 2, `status=${missingLog.status}`);
		const cmp = run(["--compare", `${out}.prev`, "--cur", out]);
		verdictOf("㉑ --compare：打印差异表，exit 0", cmp.status === 0 && cmp.stdout.includes("与上一份对比"), `status=${cmp.status}`);
	} finally {
		rmSync(dir, { recursive: true, force: true });
	}

	if (failed) {
		console.error(`❌ 自测失败 ${failed} 项（耗时判据自身坏了，先修它）`);
		return 1;
	}
	console.log("✅ 自测全部通过（解析 / 预算 / 告警 / top-N / 差异表 / CLI 退出码 双侧自证）");
	return 0;
}

function usage() {
	return [
		"用法：",
		"  node scripts/check-ci-timings.mjs --go-log <go test -json 日志> [--node-logs <node TAP 日志...>] [--out <summary.json>]",
		"                                     [--budget .anotify/timings-budget.json] [--no-budget] [--top N]",
		"  node scripts/check-ci-timings.mjs --compare <prev.json> [--cur <cur.json>]",
		"  node scripts/check-ci-timings.mjs --self-test",
		"退出码：0 = 判据成立（可带软预算告警）/ 1 = 有失败项 / 2 = 用法错误或输入读不到。",
	].join("\n");
}

function parseArgs(argv) {
	const opts = { goLog: null, nodeLogs: [], out: null, budget: null, noBudget: false, top: DEFAULT_TOP, compare: null, cur: null, selfTest: false, help: false };
	for (let i = 0; i < argv.length; i++) {
		const a = argv[i];
		const take = () => {
			const v = argv[++i];
			if (v === undefined) throw new Error(`${a} 需要一个值`);
			return v;
		};
		if (a === "--self-test") opts.selfTest = true;
		else if (a === "--help" || a === "-h") opts.help = true;
		else if (a === "--go-log") opts.goLog = take();
		else if (a === "--node-log") opts.nodeLogs.push(take());
		else if (a === "--node-logs") {
			while (i + 1 < argv.length && !argv[i + 1].startsWith("--")) opts.nodeLogs.push(argv[++i]);
			if (!opts.nodeLogs.length) throw new Error("--node-logs 至少给一个文件");
		}
		else if (a === "--out") opts.out = take();
		else if (a === "--budget") opts.budget = take();
		else if (a === "--no-budget") opts.noBudget = true;
		else if (a === "--top") opts.top = Number(take());
		else if (a === "--compare") opts.compare = take();
		else if (a === "--cur") opts.cur = take();
		else throw new Error(`不认识的参数 ${a}`);
	}
	return opts;
}

function main(argv) {
	let opts;
	try {
		opts = parseArgs(argv);
	} catch (err) {
		console.error(`✗ ${err.message}\n${usage()}`);
		return 2;
	}
	if (opts.help) {
		console.log(usage());
		return 0;
	}
	if (opts.selfTest) return selfTest();
	if (!Number.isInteger(opts.top) || opts.top <= 0) {
		console.error(`✗ --top 必须是正整数\n${usage()}`);
		return 2;
	}
	try {
		if (opts.compare) {
			const prev = readJson(opts.compare);
			const cur = readJson(opts.cur ?? opts.out ?? ".ci-timings/summary.json");
			console.log(formatDiff(prev, cur));
			return 0;
		}
		if (!opts.goLog) {
			console.error(`✗ 缺 --go-log（没有实测日志就没有耗时表）\n${usage()}`);
			return 2;
		}
		let goText;
		try {
			goText = fs.readFileSync(opts.goLog, "utf8");
		} catch (err) {
			console.error(`✗ 读不到 go 日志 ${opts.goLog}：${err.message}（先跑 make test / make ci 产出它）`);
			return 2;
		}
		let nodeText = null;
		if (opts.nodeLogs.length) {
			const parts = [];
			for (const file of opts.nodeLogs) {
				try {
					parts.push(fs.readFileSync(file, "utf8"));
				} catch (err) {
					console.error(`✗ 读不到 node 日志 ${file}：${err.message}`);
					return 2;
				}
			}
			nodeText = parts.join("\n");
		}
		let budget = null;
		if (!opts.noBudget) {
			const file = opts.budget ?? path.join(ROOT, BUDGET_PATH);
			let text;
			try {
				text = fs.readFileSync(file, "utf8");
			} catch (err) {
				console.error(`✗ 读不到预算 ${file}：${err.message}（判据缺失不是绿；分跑可用 --no-budget）`);
				return 2;
			}
			try {
				budget = loadBudget(text, file);
			} catch (err) {
				console.error(`✗ ${err.message}`);
				return 2;
			}
		}
		const go = parseGoTestJSON(goText);
		const node = nodeText ? parseNodeTAP(nodeText) : null;
		const summary = summarize({ go, node, generatedAt: new Date().toISOString(), top: opts.top });
		const verdict = judgeTimings(summary, budget ?? { packages: {}, wallSoftSec: 0, caseSoftSec: 0 });
		console.log(formatReport(summary, { budget, verdict, top: opts.top }));
		if (go.malformed) console.error(`⚠️  ${go.malformed} 行无法解析成 go test 事件（已跳过，若数量与输出同量级说明日志被截断）`);
		for (const f of go.failures) console.error(`❌ ${f.package} ${f.name || "(package)"} ${f.action}\n${failureTail(f.output).text || NO_FAILURE_OUTPUT}`);
		for (const f of node?.failures ?? []) console.error(`❌ ${f.name} not ok`);
		if (opts.out) {
			const prevFile = `${opts.out}.prev`;
			try {
				if (fs.existsSync(opts.out)) {
					const prev = readJson(opts.out);
					if (prev?.go?.packages?.length) console.log(`\n${formatDiff(prev, summary)}`);
					fs.renameSync(opts.out, prevFile);
				}
				fs.mkdirSync(path.dirname(opts.out), { recursive: true });
				const tmp = `${opts.out}.tmp`;
				fs.writeFileSync(tmp, `${JSON.stringify(summary, null, "\t")}\n`);
				fs.renameSync(tmp, opts.out);
				console.log(`\n📄 ${opts.out}（下一份对比基准：${prevFile}）`);
			} catch (err) {
				console.error(`✗ 写不出 ${opts.out}：${err.message}`);
				return 2;
			}
		}
		if (verdict.failures.length) return 1;
		return 0;
	} catch (err) {
		console.error(`✗ ${err.message}`);
		return 2;
	}
}

if (runsAsMain(import.meta.url)) process.exit(main(process.argv.slice(2)));
