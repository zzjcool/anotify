#!/usr/bin/env node
/**
 * 零引用资产：导出符号的生产调用点、go.mod 里没人 import 的直接依赖（#970）
 *
 * 为什么需要它：staticcheck 的 U1000 只管未导出符号，而本仓是应用不是库 —— 导出的死
 * API 永远不会被它发现（`store.IsValidSourceKind` 就是这样活到现在的）。判据取纯文本
 * 事实：全仓非测试 .go 里除定义本身外一次都没出现 = 零生产调用点。
 *
 *   DEAD_EXPORT      生产 0 次、测试 0 次 —— 删掉，或登记进 ALLOWLIST 带理由
 *   TEST_ONLY_EXPORT 生产 0 次、测试有调用 —— 修调用方 / 迁进 _test.go / 登记「只服务测试」
 *   DEAD_DEP         go.mod 的 require（非 indirect）没有任何 .go 文件 import
 *   ALLOWLIST_STALE  登记项已不再零引用或符号已消失 —— 过期豁免就是下一次增长的口子
 *   ALLOWLIST_NO_REASON 登记项没写理由
 *
 * 用法：node scripts/check-dead-exports.mjs [--self-test] [--report] [--root <dir>]
 * 退出码：0 无未登记项 / 1 有 / 2 用法错误
 */
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

export const CODES = {
	DEAD_EXPORT: "DEAD_EXPORT",
	TEST_ONLY_EXPORT: "TEST_ONLY_EXPORT",
	DEAD_DEP: "DEAD_DEP",
	ALLOWLIST_STALE: "ALLOWLIST_STALE",
	ALLOWLIST_NO_REASON: "ALLOWLIST_NO_REASON",
};

export const ALLOWLIST = [
	{
		key: "internal/auth/webauthn.go#WebAuthnName",
		reason: "webauthn.User 接口方法：文本零调用，删了 Passkey 注册/登录就不满足接口",
	},
	{
		key: "internal/store/namespace_credential.go#GetNamespaceSecret",
		reason: "只服务测试：值是只写不读面，#532 起生产只经 GetNamespaceCredential 取值",
	},
	{
		key: "internal/store/source.go#GetSource",
		reason: "只服务测试：store/v4test 断言单条源事实，生产读路径走列表与统计查询",
	},
	{
		key: "internal/store/store.go#OpenWithDriver",
		reason: "只服务测试：用自定义 driver 打开库（生产只走 Open）",
	},
];

const DEF_RE = /^func\s+(?:\([^)]*\)\s*)?([A-Z][A-Za-z0-9_]*)/gm;
const IDENT_RE = /[A-Za-z_][A-Za-z0-9_]*/g;
const SCAN_PREFIXES = ["internal/", "cmd/"];

const read = (root, file) => readFileSync(path.join(root, file), "utf8");

export function goFiles(root) {
	return execFileSync("git", ["ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go"], {
		cwd: root,
		encoding: "utf8",
	})
		.split("\0")
		.filter(Boolean);
}

export function definitionsOf(file, text) {
	const out = [];
	DEF_RE.lastIndex = 0;
	let m;
	while ((m = DEF_RE.exec(text))) {
		out.push({ file, name: m[1], line: text.slice(0, m.index).split("\n").length });
	}
	return out;
}

export function identifierCounts(sources) {
	const counts = new Map();
	for (const s of sources) {
		for (const id of s.text.match(IDENT_RE) ?? []) counts.set(id, (counts.get(id) ?? 0) + 1);
	}
	return counts;
}

export function directRequires(goModText) {
	const out = [];
	let inBlock = false;
	for (const raw of goModText.split("\n")) {
		const code = raw.replace(/\/\/.*$/, "").trim();
		if (!inBlock && code === "require (") {
			inBlock = true;
			continue;
		}
		if (inBlock && code === ")") {
			inBlock = false;
			continue;
		}
		let entry = null;
		if (inBlock) entry = code;
		else {
			const m = /^require\s+(.+)$/.exec(code);
			if (m) entry = m[1];
		}
		if (!entry || /\/\/\s*indirect\b/.test(raw)) continue;
		const mod = entry.split(/\s+/)[0];
		if (mod) out.push(mod);
	}
	return out;
}

export function unimportedRequires(requires, prodTexts, testTexts) {
	const texts = [...prodTexts, ...testTexts];
	return requires.filter((mod) => !texts.some((t) => t.includes(`"${mod}`)));
}

export function zeroRefExports({ definitions, prodCounts, testCounts }) {
	const defCount = new Map();
	for (const d of definitions) defCount.set(d.name, (defCount.get(d.name) ?? 0) + 1);
	const out = [];
	const seen = new Set();
	for (const d of definitions) {
		const key = `${d.file}#${d.name}`;
		if (seen.has(key)) continue;
		seen.add(key);
		const prod = (prodCounts.get(d.name) ?? 0) - (defCount.get(d.name) ?? 0);
		if (prod > 0) continue;
		const test = testCounts.get(d.name) ?? 0;
		out.push({ key, name: d.name, file: d.file, line: d.line, kind: test > 0 ? "test-only" : "dead" });
	}
	return out;
}

export function evaluate({ exports, deadDeps, allowlist }) {
	const findings = [];
	const byKey = new Map(allowlist.map((a) => [a.key, a]));
	for (const e of exports) {
		const entry = byKey.get(e.key);
		if (entry) continue;
		findings.push({
			code: e.kind === "dead" ? CODES.DEAD_EXPORT : CODES.TEST_ONLY_EXPORT,
			message: `${e.file}:${e.line} ${e.name}（${e.kind === "dead" ? "生产 0 调用、测试 0 调用" : "生产 0 调用，只有测试在用"}）`,
			key: e.key,
		});
	}
	for (const mod of deadDeps) findings.push({ code: CODES.DEAD_DEP, message: `go.mod require ${mod} —— 没有任何 .go 文件 import`, key: mod });
	const seen = new Set(exports.map((e) => e.key));
	for (const a of allowlist) {
		if (!seen.has(a.key)) findings.push({ code: CODES.ALLOWLIST_STALE, message: `${a.key} 已不再零引用（或符号已删）—— 删掉这条登记`, key: a.key });
		if (!a.reason || !a.reason.trim()) findings.push({ code: CODES.ALLOWLIST_NO_REASON, message: `${a.key} 没写理由`, key: a.key });
	}
	return findings;
}

export function inspect(root = ROOT) {
	const files = goFiles(root);
	const prod = files.filter((f) => !f.endsWith("_test.go"));
	const tests = files.filter((f) => f.endsWith("_test.go"));
	const prodSources = prod.map((f) => ({ file: f, text: read(root, f) }));
	const testSources = tests.map((f) => ({ file: f, text: read(root, f) }));
	const definitions = prodSources.filter((s) => SCAN_PREFIXES.some((p) => s.file.startsWith(p))).flatMap((s) => definitionsOf(s.file, s.text));
	const exports = zeroRefExports({
		definitions,
		prodCounts: identifierCounts(prodSources),
		testCounts: identifierCounts(testSources),
	});
	const requires = directRequires(read(root, "go.mod"));
	const deadDeps = unimportedRequires(
		requires,
		prodSources.map((s) => s.text),
		testSources.map((s) => s.text),
	);
	return { exports, deadDeps, files: files.length, definitions: definitions.length, requires: requires.length };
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
	const defs = [
		{ file: "internal/a/a.go", name: "DeadOne", line: 3 },
		{ file: "internal/a/a.go", name: "TestOnlyOne", line: 7 },
		{ file: "internal/a/a.go", name: "UsedOne", line: 11 },
		{ file: "internal/a/a.go", name: "IfaceOne", line: 15 },
	];
	const prodCounts = new Map([
		["DeadOne", 1],
		["TestOnlyOne", 1],
		["UsedOne", 3],
		["IfaceOne", 1],
	]);
	const testCounts = new Map([["TestOnlyOne", 2]]);
	const exports = zeroRefExports({ definitions: defs, prodCounts, testCounts });
	const keys = (list) => list.map((f) => f.key).sort();
	check(
		"① 生产 0 次即入列：死导出与只被测试用的分开报，有生产调用点的不报",
		keys(exports).join(",") === "internal/a/a.go#DeadOne,internal/a/a.go#IfaceOne,internal/a/a.go#TestOnlyOne" &&
			exports.find((e) => e.name === "TestOnlyOne").kind === "test-only",
		JSON.stringify(exports),
	);
	const allowAll = ["DeadOne", "IfaceOne", "TestOnlyOne"].map((n) => ({ key: `internal/a/a.go#${n}`, reason: "接口/测试" }));
	check(
		"② 带理由登记后为零 finding",
		evaluate({ exports, deadDeps: [], allowlist: allowAll }).length === 0,
		JSON.stringify(evaluate({ exports, deadDeps: [], allowlist: allowAll })),
	);
	const stale = evaluate({ exports, deadDeps: [], allowlist: [...allowAll, { key: "internal/a/a.go#UsedOne", reason: "x" }] });
	check("③ 登记项已不再零引用 → ALLOWLIST_STALE", stale.some((f) => f.code === CODES.ALLOWLIST_STALE), JSON.stringify(stale));
	const noReason = evaluate({ exports, deadDeps: [], allowlist: [{ key: "internal/a/a.go#DeadOne", reason: " " }] });
	check("④ 登记项没写理由 → ALLOWLIST_NO_REASON", noReason.some((f) => f.code === CODES.ALLOWLIST_NO_REASON), JSON.stringify(noReason));
	const unlisted = evaluate({ exports, deadDeps: [], allowlist: [] }).map((f) => f.code);
	check(
		"⑤ 未登记的死导出 / 测试专用导出各报自己的码",
		unlisted.includes(CODES.DEAD_EXPORT) && unlisted.includes(CODES.TEST_ONLY_EXPORT),
		JSON.stringify(unlisted),
	);
	const goMod = [
		"module github.com/x/y",
		"",
		"require (",
		"\tgithub.com/used/prod v1.0.0",
		"\tgithub.com/used/test v1.0.0",
		"\tgithub.com/unused/dep v1.2.3",
		"\tgithub.com/indirect/one v1.0.0 // indirect",
		")",
		"",
		"require github.com/single/line v0.1.0",
		"",
	].join("\n");
	const requires = directRequires(goMod);
	const deadDeps = unimportedRequires(
		requires,
		['import (\n\t"github.com/used/prod/client"\n)'],
		['\t"github.com/used/test"'],
	);
	check(
		"⑥ go.mod：只被测试 import 也算在用、间接依赖不算、零 import 的才报",
		requires.length === 4 && deadDeps.join(",") === "github.com/unused/dep,github.com/single/line",
		JSON.stringify({ requires, deadDeps }),
	);
	check(
		"⑦ 死依赖进 finding（DEAD_DEP），删依赖后 finding 消失",
		evaluate({ exports: [], deadDeps, allowlist: [] }).every((f) => f.code === CODES.DEAD_DEP) &&
			evaluate({ exports: [], deadDeps: [], allowlist: [] }).length === 0,
	);
	const defsText = "package a\n\nfunc Exported() {}\nfunc (r *Recv) Method() {}\nfunc unexported() {}\n";
	check(
		"⑧ 定义识别：包级导出函数 + 导出方法，未导出不算",
		definitionsOf("a.go", defsText)
			.map((d) => d.name)
			.join(",") === "Exported,Method",
		JSON.stringify(definitionsOf("a.go", defsText)),
	);
	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（死导出/测试专用/登记/过期/无理由/依赖/定义识别）");
	return 0;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-dead-exports.mjs           扫全仓：导出符号的零生产调用点 + go.mod 零 import 的直接依赖",
			"  node scripts/check-dead-exports.mjs --report  只列清单（ALLOWLIST 命中也打印）",
			"  node scripts/check-dead-exports.mjs --self-test 判据自己的红/绿双侧自证",
			"退出码：0 无未登记项 / 1 有 / 2 用法错误",
		].join("\n"),
	);
}

function main() {
	const argv = process.argv.slice(2);
	let root = ROOT;
	let report = false;
	for (let i = 0; i < argv.length; i++) {
		const a = argv[i];
		if (a === "--self-test") return selfTest();
		if (a === "--report") report = true;
		else if (a === "--root") root = path.resolve(argv[++i]);
		else if (a === "--help" || a === "-h") return usage(), 0;
		else {
			console.error(`未知参数：${a}`);
			usage();
			return 2;
		}
	}
	let scanned;
	try {
		scanned = inspect(root);
	} catch (e) {
		console.error(`❌ 扫描失败：${e.message}`);
		return 2;
	}
	const { exports, deadDeps, files, definitions, requires } = scanned;
	if (report) {
		const allowed = new Set(ALLOWLIST.map((a) => a.key));
		for (const e of exports) console.log(`  ${allowed.has(e.key) ? "（已登记）" : "（未登记）"} ${e.kind} ${e.key}:${e.line}`);
		for (const mod of deadDeps) console.log(`  （未登记）死依赖 ${mod}`);
	}
	const findings = evaluate({ exports, deadDeps, allowlist: ALLOWLIST });
	if (!findings.length) {
		console.log(
			`✅ 零引用检查通过：${files} 个 .go 文件 / ${definitions} 个导出函数 / ${requires} 条直接依赖；登记 ${ALLOWLIST.length} 项（各带理由）`,
		);
		return 0;
	}
	const byCode = new Map();
	for (const f of findings) {
		if (!byCode.has(f.code)) byCode.set(f.code, []);
		byCode.get(f.code).push(f);
	}
	console.error(`❌ 零引用检查不通过（${findings.length} 项）：`);
	for (const [code, list] of byCode) {
		console.error(`  · [${code}]`);
		for (const f of list) console.error(`    - ${f.message}`);
	}
	console.error(
		[
			"",
			"删掉它，或按下面三条逐个决定：",
			"  ① 生产该用而没用 → 修调用方；",
			"  ② 只服务测试 → 迁进同包 _test.go；",
			"  ③ 接口方法 / 测试读入口 → 登记进 ALLOWLIST 并写清理由（条目过期会红）。",
		].join("\n"),
	);
	return 1;
}

if (runsAsMain(import.meta.url)) process.exit(main());
