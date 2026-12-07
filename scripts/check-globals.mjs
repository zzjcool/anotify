#!/usr/bin/env node

import fs from "node:fs";
import path from "node:path";
import { mkdtempSync, rmSync, mkdirSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

/**
 * 全局可变状态检查（#947；与 docs/lint-guards.md 的 L3 同批）
 *
 * `internal/server` 的限速器曾经是包级变量（`pollG` / `trustProxyHeaders`），代价是
 * 测试只能靠「记得重置」+ `time.Sleep(2200ms)` 绕开它，失败形态是「先跑哪个用例决定
 * 后跑的结果」（`-shuffle` 必现）。收进 app 实例后，同样的形态必须有一个执行者拦住。
 *
 * @guard scripts/check-globals.mjs#GLOBAL_MUTABLE
 * @count node scripts/check-globals.mjs
 *
 * 判据（纯文本形态，不做语法树）：
 *   `GLOBAL_MUTABLE`（判红）包级 `var` 满足任一条件：
 *     ① 初始化式以 `&` / `new(` / `make(` 开头 —— 共享可变单例（`pollG` 就是这种）；
 *     ② 非测试文件里被赋值（`x = …` 出现在函数体中）—— 运行期改写包级状态
 *        （`trustProxyHeaders = cfg.TrustProxy` 就是这种）。按包（同目录全部文件）建
 *        「var 名 → 声明」索引再扫写回，所以 a.go 声明、b.go 写回同样命中。
 *   合法形态是**只读值**：`errors.New` / `regexp.MustCompile` / 字面量表 / `embed.FS` /
 *   `sync.Pool`（进程级缓存，无实例语义）。
 *   显式例外写在声明行或上一行：`//nolint:global <理由正文明说>`（空理由 = 判红）。
 *
 * 扫描面：`internal/server`（`*.go`，含 `_test.go`）。②只扫非测试文件：
 *   测试里 `old := knob; knob = 小值; t.Cleanup(还原)` 是有意的局部覆盖，
 *   那种形态由 `scripts/check-test-discipline.mjs` 的 time.Sleep 项间接兜。
 *   边界：包级 knob + 测试还原（`static.go:52` 的 `staticInlineMax` 加
 *   `TestStaticInlineMaxStreamsLargeFiles` 的 `t.Cleanup`）①/② 都放行；「除 NewApp 与 const 外
 *   禁止包级 var」若按字面执行，本守卫只覆盖 ①/② 两种形态。
 *
 * 用法：
 *   node scripts/check-globals.mjs              检查本仓
 *   node scripts/check-globals.mjs --self-test  红/绿双侧自证（内存 fixture）
 *   node scripts/check-globals.mjs --help
 * 退出码：0 = 干净；1 = 有命中；2 = 用法错误。
 */
export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const TARGET = "internal/server";
const CODES = { GLOBAL_MUTABLE: "GLOBAL_MUTABLE" };
const NO_LINT = /\/\/\s*nolint:global\b(.*)$/;
const VAR_OPEN = /^var\s*\(\s*$/;
const VAR_DECL = /^var\s+(?:\(\s*)?([^=\s]+)(?:\s+([^=\s]+))?\s*(?:=\s*(.*))?$/;
const MUTABLE_INIT = /^(&|new\(|make\()/;

function goFiles(dir) {
	const out = [];
	for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
		const full = path.join(dir, entry.name);
		if (entry.isDirectory()) out.push(...goFiles(full));
		else if (entry.name.endsWith(".go")) out.push(full);
	}
	return out;
}

function declsIn(lines) {
	const found = [];
	for (let i = 0; i < lines.length; i++) {
		const line = lines[i];
		const open = VAR_OPEN.test(line);
		const single = !open && /^var\s+/.test(line);
		if (!open && !single) continue;
		for (let j = open ? i + 1 : i; j < lines.length; j++) {
			const body = lines[j];
			if (open && /^\s*\)\s*$/.test(body)) break;
			const m = body.match(open ? /^\s+([^=\s]+)(?:\s+([^=\s]+))?\s*(?:=\s*(.*))?$/ : VAR_DECL);
			if (!m || m[1].startsWith("//")) {
				if (!open) break;
				continue;
			}
			found.push({ line: j + 1, name: m[1], init: (m[3] ?? "").trim(), declLine: j });
		}
	}
	return found;
}

function reasonAt(lines, declLine) {
	for (const idx of [declLine, declLine - 1]) {
		if (idx < 0) continue;
		const m = lines[idx].match(NO_LINT);
		if (m && m[1].trim()) return m[1].trim();
	}
	return null;
}

function assignRe(name) {
	return new RegExp(`^\\s*${name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}\\s*=[^=]`);
}

function checkPackage(parsed) {
	const violations = [];
	const decls = [];
	for (const f of parsed) for (const d of declsIn(f.lines)) decls.push({ ...d, owner: f });
	for (const d of decls) {
		if (!MUTABLE_INIT.test(d.init)) continue;
		if (reasonAt(d.owner.lines, d.declLine) !== null) continue;
		violations.push({ file: d.owner.rel, line: d.line, code: CODES.GLOBAL_MUTABLE, name: d.name, why: `包级可变单例（初始化式 \`${d.init.slice(0, 24)}\`）` });
	}
	for (const d of decls) {
		if (d.owner.isTest || MUTABLE_INIT.test(d.init)) continue;
		if (reasonAt(d.owner.lines, d.declLine) !== null) continue;
		const assign = assignRe(d.name);
		for (const f of parsed) {
			if (f.isTest) continue;
			const hit = f.lines.findIndex((line, i) => !(f === d.owner && i === d.declLine) && assign.test(line));
			if (hit < 0) continue;
			violations.push({ file: f.rel, line: hit + 1, code: CODES.GLOBAL_MUTABLE, name: d.name, why: "运行期改写包级状态" });
		}
	}
	return violations;
}

export function runCheck(root = ROOT) {
	const dir = path.join(root, TARGET);
	if (!fs.existsSync(dir)) return [];
	const byPkg = new Map();
	for (const file of goFiles(dir)) {
		const pkg = path.dirname(file);
		if (!byPkg.has(pkg)) byPkg.set(pkg, []);
		byPkg.get(pkg).push({ rel: path.relative(root, file), isTest: file.endsWith("_test.go"), lines: fs.readFileSync(file, "utf8").split("\n") });
	}
	const violations = [];
	for (const parsed of byPkg.values()) violations.push(...checkPackage(parsed));
	return violations;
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
	const repo = mkdtempSync(path.join(tmpdir(), "globals-"));
	const dir = path.join(repo, TARGET);
	mkdirSync(dir, { recursive: true });
	const write = (name, text) => writeFileSync(path.join(dir, name), text);
	try {
		write("ok.go", [
			"package server",
			"",
			'import "errors"',
			"",
			"const k = 1",
			"",
			"var errBoom = errors.New(\"boom\")",
			"",
			'var table = map[string]string{"a": "b"}',
			"",
			"var pool = sync.Pool{New: func() any { return nil }}",
			"",
		].join("\n"));
		check("① 只读值（errors/字面量表/sync.Pool）→ 绿", runCheck(repo).length === 0, JSON.stringify(runCheck(repo)));

		write("bad_ptr.go", ["package server", "", "var guard = &guardState{last: map[string]int{}}", ""].join("\n"));
		check("② 包级 &T{} 单例 → 红", runCheck(repo).some((v) => v.code === CODES.GLOBAL_MUTABLE && v.file.endsWith("bad_ptr.go")));

		write("bad_ptr.go", ["package server", "", "var guard = &guardState{} //nolint:global 假时钟夹具无法下放", ""].join("\n"));
		check("③ 带理由的 nolint:global → 绿", runCheck(repo).length === 0, JSON.stringify(runCheck(repo)));

		write("bad_ptr.go", ["package server", "", "var guard = &guardState{} //nolint:global", ""].join("\n"));
		check("④ 空理由的 nolint → 红（例外必须给理由）", runCheck(repo).length === 1);

		write("bad_ptr.go", ["package server", "", "var made = make(map[string]int)", ""].join("\n"));
		check("⑤ 包级 make(...) → 红", runCheck(repo).length === 1);

		write("bad_ptr.go", [
			"package server",
			"",
			"var trustProxy bool",
			"",
			"func wire(v bool) {",
			"\ttrustProxy = v",
			"}",
			"",
		].join("\n"));
		check("⑥ 函数体里改写包级 var → 红", runCheck(repo).length === 1);

		write("bad_ptr.go", [
			"package server",
			"",
			"var trustProxy bool",
			"",
			"func read() bool { return trustProxy }",
			"",
		].join("\n"));
		check("⑦ 只读包级 var → 绿", runCheck(repo).length === 0, JSON.stringify(runCheck(repo)));

		write("bad_ptr.go", ["package server", "", "var knob = 8", ""].join("\n"));
		write("knob_test.go", ["package server", "", "func TestKnob(t *testing.T) {", "\told := knob", "\tknob = 1", "\tt.Cleanup(func() { knob = old })", "}", ""].join("\n"));
		check("⑧ 测试里的局部覆盖不算命中", runCheck(repo).length === 0, JSON.stringify(runCheck(repo)));

		write("knob_test.go", ["package server", "", "var seed = &counter{}", ""].join("\n"));
		check("⑨ 测试文件里的包级单例同样红", runCheck(repo).some((v) => v.file.endsWith("knob_test.go")));

		write("split_decl.go", ["package server", "", "var trustProxyHeaders bool", ""].join("\n"));
		write("split_writer.go", [
			"package server",
			"",
			"func NewApp(trustProxy bool) {",
			"\ttrustProxyHeaders = trustProxy",
			"}",
			"",
		].join("\n"));
		const split = runCheck(repo).filter((v) => v.file.endsWith("split_writer.go"));
		check("⑩ 声明与写回分两个文件 → 红（按包建索引）", split.length === 1 && split[0].line === 4 && split[0].why === "运行期改写包级状态", JSON.stringify(split));
	} finally {
		rmSync(repo, { recursive: true, force: true });
	}
	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（只读值/单例/make/写回/测试覆盖/空理由/跨文件写回 十态）");
	return 0;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-globals.mjs              检查 internal/server 的包级可变状态",
			"  node scripts/check-globals.mjs --self-test  判据红/绿双侧自证",
			"退出码：0 干净 / 1 有命中 / 2 用法错误",
		].join("\n"),
	);
}

function main() {
	const argv = process.argv.slice(2);
	for (const a of argv) {
		if (a === "--self-test") return selfTest();
		if (a === "--help" || a === "-h") return usage(), 0;
		console.error(`未知参数：${a}`);
		usage();
		return 2;
	}
	const violations = runCheck(ROOT);
	if (!violations.length) {
		console.log(`✅ ${TARGET} 没有包级可变状态（#947）：${CODES.GLOBAL_MUTABLE}`);
		return 0;
	}
	console.error(`❌ [${CODES.GLOBAL_MUTABLE}] ${violations.length} 处包级可变状态（#947）—— 收进 serverDeps / rateLimiters 等实例，或写 //nolint:global <理由>：`);
	for (const v of violations) console.error(`  · ${v.file}:${v.line}  ${v.name}  ${v.why}`);
	return 1;
}

if (runsAsMain(import.meta.url)) process.exit(main());
