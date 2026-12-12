#!/usr/bin/env node
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/**
 * Makefile 结构检查（#936）
 *
 * 起因：Makefile 是本仓唯一入口（CI / e2e / 前端构建 / 发布都挂在上面），但它的结构
 * 从来没有执行者，实测到的形态都是「装了雷、已经炸过一处」：
 *
 *   · `dist` / `e2e` / `pr-ready` / `e2e-quick` 等目标不在 `.PHONY` 里 —— 一旦有人把产物
 *     落到同名目录，make 认为「已是最新」而静默不跑，旁边的 CI 却一切正常。
 *   · `.PHONY` 里的 `keys` 没有对应定义：`grep 'keys:'` 零命中，整仓也没有引用它。
 *   · `make help` 的 grep 字符类不含数字与下划线，`e2e-quick` / `check-e2e-lock` /
 *     `test-frontend-v4` 这类目标在新人第一入口里根本不存在（四个 e2e 变体全在其中）。
 *   · `$(MAKE) xxx` 写错一个字母不会立刻报错：make 会先把它当文件目标去找。
 *   · 同一条 `go build … ./cmd/server` 抄了不止一份，其中 e2e 那份曾经不带 ldflags ——
 *     版本注入收敛到 `scripts/build-version.sh` 之后，构建命令行本身仍是散的。
 *
 * 判据（全部是文本事实，纯解析，零 npm 依赖）：
 *   ① PHONY_MISSING     每个定义的目标都在 `.PHONY` 里
 *   ② PHONY_GHOST       `.PHONY` 每一项都有定义（`.PHONY` 按 make 的逻辑行取：反斜杠续行拼接、行尾注释剥掉）
 *   ③ HELP_MISSING      每个目标都带 `## ` 帮助行
 *   ④ MAKE_REF_UNKNOWN  `$(MAKE) x` 的 x 必须是已定义目标
 *   ⑤ HELP_HIDDEN       用 `make help` 自己那条 grep -E 正则跑一遍：带 `## ` 的目标
 *                       必须全部在 help 里可见（两边用同一条正则是这套判据的关键 ——
 *                       从 Makefile 里读正则，复制一份就会重新分叉）
 *   ⑥ BUILD_DUP         产出二进制的 `go build -o … ./cmd/<x>` 在 Makefile 与
 *                       `scripts/**\/*.sh` 里各只允许一份（`-o /dev/null` 是编译冒烟，不算；
 *                       `scripts/perf/` 是量性能的夹具，它把源码拷到临时目录自己构建）
 *   ⑦ TEST_REPORTER_DEV  `--test-reporter-destination` 不许指向 `/dev/*`：node 走文件流并在关闭时
 *                       fsync，stdout 是管道时 EINVAL ⇒ 用例全绿而进程 exit 1（CI 与 `| tee` 都中）
 *   ⑧ TIMINGS_DIR_MISSING 写 `$(NODE_TEST_TAP)=<file>` 的 target 必须先 `mkdir -p $(TIMINGS_DIR)`
 *
 * 用法：
 *   node scripts/check-makefile.mjs              检查本仓 Makefile（`make ci` 用这个）
 *   node scripts/check-makefile.mjs --self-test  判据自己的通过/失败双侧自证（内存 fixture）
 *   node scripts/check-makefile.mjs --help
 *
 * 退出码：0 八条全部成立 / 1 有违规 / 2 用法错误或扫描面为空。
 *
 * 边界（明确不做）：
 *   · 不执行 make：它的 `-n` 模式会真的展开 shell 与 include，而判据要的是文本事实；
 *   · 不判断依赖可达、不判断 recipe 内容（那是 e2e / CI 的事），只看登记类事实；
 *   · `$(MAKE)` 只在非注释行上算引用 —— 注释里的写法是行文，不会被执行。
 */
export const CODES = {
	PHONY_MISSING: "PHONY_MISSING",
	PHONY_GHOST: "PHONY_GHOST",
	HELP_MISSING: "HELP_MISSING",
	MAKE_REF_UNKNOWN: "MAKE_REF_UNKNOWN",
	HELP_HIDDEN: "HELP_HIDDEN",
	HELP_PATTERN: "HELP_PATTERN",
	BUILD_DUP: "BUILD_DUP",
	TEST_REPORTER_DEV: "TEST_REPORTER_DEV",
	TIMINGS_DIR_MISSING: "TIMINGS_DIR_MISSING",
	ALLOW_STALE: "ALLOW_STALE",
	SURFACE_EMPTY: "SURFACE_EMPTY",
};

/**
 * 构建命令行判据的例外表：每条都必须**真的**命中一份带构建行的脚本，否则过期即红
 * （`internal/server/vocabulary_test.go:303` 的纪律：白名单不许烂在那里）。
 */
export const SHELL_BUILD_ALLOW = [
	{
		prefix: "scripts/perf/",
		why: "性能夹具：它把源码**拷到临时目录**、按自己那份 dist 与 taskset 亲和性构建，量的是被拷树的性能而不是本仓产物，故自带构建行",
	},
];

/** `make help` 里那条 grep 的正则：从 Makefile 读，不在本文件复制一份。 */
export const HELP_RECIPE_RE = /grep\s+-E\s+'([^']+)'/;

export const MAKE_REF_RE = /\$\(MAKE\)\s+(?:--no-print-directory\s+)?([^\s;\\|&()]+)/g;

/** 产出二进制的构建行；`-o /dev/null`（编译冒烟）不算产物。 */
export const BUILD_ARTIFACT_RE = /go build\b[^\n]*?\s-o\s+(?!\/dev\/null\s)\S+\s+\.\/cmd\/([a-z][a-z0-9]*)/g;

export const SPECIAL_TARGET = /^\.(?:PHONY|DEFAULT|SUFFIXES|INTERMEDIATE|SECONDARY|NOTPARALLEL|ONESHELL|POSIX|EXPORT_ALL_VARIABLES|DELETE_ON_ERROR|IGNORE|SILENT|PRECIOUS|LOW_RESOLUTION_TIME|SECONDEXPANSION)$/;

export const NOT_A_TARGET = /[%$\\/(){}]/;

export const TEST_REPORTER_DEV_RE = /--test-reporter-destination=\/dev\/\S+/;

export const NODE_TEST_TAP_ASSIGN_RE = /\$\(NODE_TEST_TAP\)\s*=/;

export const TIMINGS_MKDIR_RE = /mkdir\s+-p\s+\$\(TIMINGS_DIR\)/;

/** 一行是不是注释（含 recipe 里的 `@#` 与续行注释）。 */
export const COMMENT_LINE = /^\s*@?#/;

function trailingBackslashes(s) {
	let n = 0;
	while (n < s.length && s[s.length - 1 - n] === "\\") n++;
	return n;
}

/** 未转义的 `#` 到行尾是注释；`\#` 是字面量（GNU make 的注释规则）。 */
export function stripComment(line) {
	for (let i = 0; i < line.length; i++) {
		if (line[i] !== "#") continue;
		let esc = 0;
		while (i - 1 - esc >= 0 && line[i - 1 - esc] === "\\") esc++;
		if (esc % 2 === 0) return line.slice(0, i);
	}
	return line;
}

/**
 * make 的逻辑行：`\`+换行拼成一行、行尾注释剥掉（#936）。`.PHONY` 必须按这个口径取 ——
 * GNU make 认续行（tab 续行同样有效），按物理行取会把续行上的目标当「漏登记」、
 * 把行尾注释里的词当「幽灵项」，两个方向都是假结论。
 */
export function logicalLines(text) {
	const raw = text.split("\n");
	const out = [];
	for (let i = 0; i < raw.length; i++) {
		const line = i + 1;
		let body = "";
		while (trailingBackslashes(raw[i]) % 2 === 1 && i + 1 < raw.length) {
			body += `${raw[i].slice(0, -1)} `;
			i++;
		}
		out.push({ line, end: i + 1, text: stripComment(body + raw[i]) });
	}
	return out;
}

/**
 * 纯文本解析：目标定义（跳过 recipe / 注释 / define 块）与 `.PHONY` 登记项
 * （按 make 的逻辑行取：续行拼接、行尾注释剥掉）。
 * 行号从 1 开始，用来把 findings 指回具体位置。
 */
export function parseMakefile(text) {
	const lines = text.split("\n");
	const targets = [];
	const phony = [];
	const consumed = new Set();
	let inDefine = 0;
	for (const entry of logicalLines(text)) {
		if (/^define\b/.test(entry.text)) {
			inDefine++;
			continue;
		}
		if (/^endef\b/.test(entry.text)) {
			inDefine = Math.max(0, inDefine - 1);
			continue;
		}
		if (inDefine > 0) continue;
		const ph = /^\.PHONY\s*:(.*)$/.exec(entry.text);
		if (!ph) continue;
		for (const t of ph[1].split(/\s+/)) if (t) phony.push({ name: t, line: entry.line });
		for (let l = entry.line; l <= entry.end; l++) consumed.add(l);
	}
	inDefine = 0;
	for (let i = 0; i < lines.length; i++) {
		const raw = lines[i];
		const line = i + 1;
		if (consumed.has(line)) continue;
		if (/^define\b/.test(raw)) {
			inDefine++;
			continue;
		}
		if (/^endef\b/.test(raw)) {
			inDefine = Math.max(0, inDefine - 1);
			continue;
		}
		if (inDefine > 0) continue;
		if (COMMENT_LINE.test(raw)) continue;
		if (/^\t/.test(raw)) continue;
		const m = /^([^#=\t][^:=]*?)\s*:(?!=)/.exec(raw);
		if (!m) continue;
		for (const t of m[1].trim().split(/\s+/)) {
			if (!t || SPECIAL_TARGET.test(t) || NOT_A_TARGET.test(t)) continue;
			targets.push({ name: t, line, text: raw, doc: raw.includes("## ") });
		}
	}
	return { targets, phony };
}

/** `make help` 的 recipe 里那条 grep 的 ERE；找不到就返回 null（正反都能判）。 */
export function helpPattern(text) {
	const lines = text.split("\n");
	const start = lines.findIndex((l) => /^help\s*:/.test(l));
	if (start < 0) return null;
	for (let i = start + 1; i < lines.length && /^\t/.test(lines[i]); i++) {
		const m = HELP_RECIPE_RE.exec(lines[i]);
		if (m) return { pattern: m[1], line: i + 1 };
	}
	return null;
}

function helpProbe(t) {
	const at = t.text.indexOf(":");
	return at < 0 ? t.text : `${t.name}${t.text.slice(at)}`;
}

/**
 * 六条判据的纯函数实现。`sources` = [{ path, text }]，第一份必须是 Makefile
 * （`$(MAKE)` 引用与构建行都从它读），其余是 `scripts/**\/*.sh`。
 */
/** 逐行找「产出二进制的构建行」；注释行不算（`# 前置：go build …` 是行文）。 */
export function buildHits(text) {
	const hits = [];
	for (const [i, raw] of text.split("\n").entries()) {
		if (COMMENT_LINE.test(raw)) continue;
		for (const m of raw.matchAll(BUILD_ARTIFACT_RE)) hits.push({ cmd: m[1], line: i + 1 });
	}
	return hits;
}

export function timingsWiringFindings(text) {
	const findings = [];
	const lines = text.split("\n");
	const starts = [...new Set(parseMakefile(text).targets.map((t) => t.line))].sort((a, b) => a - b);
	const blockOf = (line) => {
		let start = null;
		for (const s of starts) {
			if (s > line) break;
			start = s;
		}
		if (start === null) return [];
		const next = starts.find((s) => s > start) ?? lines.length + 1;
		return lines.slice(start - 1, next - 1);
	};
	for (const [i, raw] of lines.entries()) {
		if (COMMENT_LINE.test(raw)) continue;
		if (TEST_REPORTER_DEV_RE.test(raw)) {
			findings.push({ code: CODES.TEST_REPORTER_DEV, message: `${raw.trim()}（Makefile:${i + 1}）—— /dev/* 被当文件流打开并在关闭时 fsync，stdout 是管道时 EINVAL` });
		}
		if (!NODE_TEST_TAP_ASSIGN_RE.test(raw)) continue;
		if (!blockOf(i + 1).some((l) => TIMINGS_MKDIR_RE.test(l))) {
			findings.push({ code: CODES.TIMINGS_DIR_MISSING, message: `$(NODE_TEST_TAP)=… 之前没有 mkdir -p $(TIMINGS_DIR)（Makefile:${i + 1}）—— 干净 checkout 上单跑这个 target 直接 ENOENT` });
		}
	}
	return findings;
}

export function checkMakefileText(text, scripts = [], allow = SHELL_BUILD_ALLOW) {
	const findings = [];
	const add = (code, message) => findings.push({ code, message });
	const { targets, phony } = parseMakefile(text);
	if (!targets.length) {
		add(CODES.SURFACE_EMPTY, "解析出 0 个目标 —— 解析器坏了或 Makefile 换了写法，判据等于没跑");
		return findings;
	}
	const defined = new Set(targets.map((t) => t.name));
	const declared = new Set(phony.map((p) => p.name));

	for (const t of targets) {
		if (!declared.has(t.name)) add(CODES.PHONY_MISSING, `.PHONY 缺 ${t.name}（Makefile:${t.line}）—— 同名目录一出现，make 会「已是最新」静默不跑`);
	}
	for (const p of phony) {
		if (!defined.has(p.name)) add(CODES.PHONY_GHOST, `.PHONY 声明了 ${p.name}，但没有 ${p.name}: 定义（Makefile:${p.line}）`);
	}
	for (const t of targets) {
		if (!t.doc) add(CODES.HELP_MISSING, `${t.name} 没有 "## " 帮助行（Makefile:${t.line}）—— 它在 make help 里不存在`);
	}

	for (const [i, raw] of text.split("\n").entries()) {
		if (COMMENT_LINE.test(raw)) continue;
		for (const m of raw.matchAll(MAKE_REF_RE)) {
			const ref = m[1];
			if (ref.startsWith("-") || NOT_A_TARGET.test(ref)) continue;
			if (!defined.has(ref)) add(CODES.MAKE_REF_UNKNOWN, `$(MAKE) ${ref} 没有对应目标（Makefile:${i + 1}）`);
		}
	}

	const help = helpPattern(text);
	if (!help) {
		add(CODES.HELP_PATTERN, "找不到 make help 的 grep -E 模式 —— 第 ⑤ 条判据无法成立");
	} else {
		let re = null;
		try {
			re = new RegExp(help.pattern);
		} catch (e) {
			add(CODES.HELP_PATTERN, `make help 的正则编译不过（Makefile:${help.line}）：${e.message}`);
		}
		if (re) {
			for (const t of targets) {
				if (!t.doc) continue;
				if (!re.test(helpProbe(t))) add(CODES.HELP_HIDDEN, `${t.name} 带帮助行，但 make help 的正则 ${help.pattern} 匹配不到它（Makefile:${t.line}）`);
			}
		}
	}

	const seen = new Map();
	const claim = (cmd, at) => {
		const key = `./cmd/${cmd}`;
		const prev = seen.get(key);
		if (prev) add(CODES.BUILD_DUP, `${key} 的构建命令行有第二份（${at}；第一份在 ${prev}）—— 改 ldflags 会漏掉一份`);
		else seen.set(key, at);
	};
	for (const h of buildHits(text)) claim(h.cmd, `Makefile:${h.line}`);
	const touched = new Set();
	for (const s of scripts) {
		const hits = buildHits(s.text);
		if (!hits.length) continue;
		const allowed = allow.find((a) => s.path.startsWith(a.prefix));
		if (allowed) {
			touched.add(allowed.prefix);
			continue;
		}
		for (const h of hits) claim(h.cmd, `${s.path}:${h.line}`);
	}
	for (const a of allow) {
		if (!touched.has(a.prefix)) add(CODES.ALLOW_STALE, `例外表里的 ${a.prefix} 已经没有构建行了 —— 删掉这条登记：${a.why}`);
	}
	for (const f of timingsWiringFindings(text)) add(f.code, f.message);
	return findings;
}

/** 扫描面：Makefile + `scripts/**\/*.sh`（e2e 与 dev 的构建路径都在这里）。 */
export function listShellBuildSurface(root = ROOT) {
	const out = [];
	const walk = (dir) => {
		for (const ent of fs.readdirSync(path.join(root, dir), { withFileTypes: true })) {
			const rel = `${dir}/${ent.name}`;
			if (ent.isDirectory()) walk(rel);
			else if (ent.name.endsWith(".sh")) out.push(rel);
		}
	};
	if (fs.existsSync(path.join(root, "scripts"))) walk("scripts");
	return out.sort();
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
	const green = [
		".PHONY: help build e2e-quick",
		"help: ## 显示帮助",
		"\t@grep -E '^[a-zA-Z0-9_.-]+:.*?## ' $(MAKEFILE_LIST)",
		"build: ## 构建",
		"\tgo build -trimpath -ldflags=-s -w -o anotify ./cmd/server",
		"e2e-quick: ## 快检",
		"\t$(MAKE) build",
		"",
	].join("\n");
	const codes = (text, scripts = [], allow = []) => checkMakefileText(text, scripts, allow).map((f) => f.code);

	check("① 全绿 fixture 六条都不报", codes(green).length === 0, codes(green).join(","));
	check(
		"② 从 .PHONY 删一个 → PHONY_MISSING",
		codes(green.replace(".PHONY: help build e2e-quick", ".PHONY: help build")).includes(CODES.PHONY_MISSING),
	);
	check(
		"③ .PHONY 里多一个没定义的 → PHONY_GHOST",
		codes(green.replace(".PHONY: help build", ".PHONY: help build keys")).includes(CODES.PHONY_GHOST),
	);
	check(
		"④ 目标缺 ## → HELP_MISSING",
		codes(green.replace("e2e-quick: ## 快检", "e2e-quick:")).includes(CODES.HELP_MISSING),
	);
	check(
		"⑤ $(MAKE) 指向不存在的目标 → MAKE_REF_UNKNOWN",
		codes(green.replace("$(MAKE) build", "$(MAKE) nope")).includes(CODES.MAKE_REF_UNKNOWN),
	);
	check(
		"⑥ 注释里的 $(MAKE) 写法不算引用（不误报）",
		codes(green.replace("\t$(MAKE) build", "\t@# 这里 $(MAKE) nope 只是行文\n\t$(MAKE) build")).length === 0,
	);
	check(
		"⑦ 旧字符类（无数字/下划线）吞掉带数字的目标 → HELP_HIDDEN",
		codes(green.replace("^[a-zA-Z0-9_.-]+", "^[a-zA-Z_-]+")).includes(CODES.HELP_HIDDEN),
	);
	check(
		"⑧ help 正则改成任意串后仍要求「带 ## 的目标全部可见」",
		codes(green.replace("^[a-zA-Z0-9_.-]+:.*?## ", "^[a-z]+:.*?## ")).filter((c) => c === CODES.HELP_HIDDEN).length === 1,
	);
	check(
		"⑨ 第二条 go build … ./cmd/server（-o 产物）→ BUILD_DUP",
		codes(`${green}\tgo build -o anotify2 ./cmd/server\n`).includes(CODES.BUILD_DUP),
	);
	check(
		"⑩ scripts/*.sh 里再来一份同样判红",
		codes(green, [{ path: "scripts/e2e/run_all.sh", text: "go build -o .e2e-bin/anotify ./cmd/server\n" }]).includes(CODES.BUILD_DUP),
	);
	check(
		"⑪ -o /dev/null（编译冒烟）不算第二份",
		codes(green, [{ path: "scripts/x.sh", text: "go build -o /dev/null ./cmd/server\n" }]).length === 0,
	);
	check(
		"⑫ 解析不到任何目标 → SURFACE_EMPTY（判据不许空转）",
		codes("VAR := 1\n").includes(CODES.SURFACE_EMPTY),
	);
	check(
		"⑬ .sh 里注释行上的 go build 不算构建行（前置说明不是构建）",
		codes(green, [{ path: "scripts/x.sh", text: "# 前置：go build -o .e2e-bin/anotify ./cmd/server\n" }]).length === 0,
	);
	const allowFixture = [{ path: "scripts/perf/a/lib.sh", text: "go build -o /tmp/x ./cmd/server\n" }];
	check(
		"⑭ 例外表命中 → 放行",
		codes(green, allowFixture, SHELL_BUILD_ALLOW).length === 0,
	);
	check(
		"⑮ 例外表条目不再命中任何构建行 → ALLOW_STALE（白名单不许过期）",
		codes(green, [], SHELL_BUILD_ALLOW).includes(CODES.ALLOW_STALE),
	);
	const folded = green.replace(".PHONY: help build e2e-quick", ".PHONY: help build \\\n\te2e-quick keys");
	check(
		"⑯ .PHONY 用反斜杠续行（tab 续行）声明的幽灵项 → PHONY_GHOST",
		codes(folded).includes(CODES.PHONY_GHOST),
		codes(folded).join(","),
	);
	check(
		"⑰ 续行上声明的真实目标不算漏登记（同一条折行 fixture 不得有 PHONY_MISSING）",
		!codes(folded).includes(CODES.PHONY_MISSING),
		codes(folded).join(","),
	);
	check(
		"⑱ .PHONY 行尾注释是注释 → 不产生 PHONY_GHOST / PHONY_MISSING 假红",
		codes(green.replace(".PHONY: help build e2e-quick", ".PHONY: help build e2e-quick # 全部目标")).length === 0,
	);
	const tapTarget = (mkdir) => [".PHONY: help t", "help: ## 显示帮助", "\t@grep -E '^[a-zA-Z0-9_.-]+:.*?## ' $(MAKEFILE_LIST)", "t: ## 前端单测", ...(mkdir ? ["\t@mkdir -p $(TIMINGS_DIR)"] : []), "\t$(NODE_TEST_TAP)=$(TIMINGS_DIR)/x.tap scripts/x.test.mjs", ""].join("\n");
	check(
		"⑲ --test-reporter-destination=/dev/stdout → TEST_REPORTER_DEV（管道下 fsync EINVAL，用例全绿也 exit 1）",
		codes(green.replace("\t$(MAKE) build", "\tnode --test --test-reporter-destination=/dev/stdout x.test.mjs")).includes(CODES.TEST_REPORTER_DEV),
	);
	check("⑳ 写 $(NODE_TEST_TAP) 的 target 没有 mkdir -p $(TIMINGS_DIR) → TIMINGS_DIR_MISSING", codes(tapTarget(false)).includes(CODES.TIMINGS_DIR_MISSING), codes(tapTarget(false)).join(","));
	check("㉑ 同一 target 先 mkdir -p $(TIMINGS_DIR) → 放行（test-frontend 的形态）", codes(tapTarget(true)).length === 0, codes(tapTarget(true)).join(","));
	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（八条判据 + 注释/正则/编译冒烟/空扫描面/例外表/逻辑行/耗时表接线六类边界）");
	return 0;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-makefile.mjs              # 检查本仓 Makefile（.PHONY / help / $(MAKE) / 构建命令行）",
			"  node scripts/check-makefile.mjs --self-test  # 判据的通过/失败双侧自证（内存 fixture）",
			"  node scripts/check-makefile.mjs --help",
			"退出码：0 全部成立 / 1 有违规 / 2 用法错误或扫描面为空",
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
	const makefile = path.join(ROOT, "Makefile");
	if (!fs.existsSync(makefile)) {
		console.error("❌ 找不到 Makefile");
		return 2;
	}
	const scripts = listShellBuildSurface(ROOT).map((p) => ({ path: p, text: fs.readFileSync(path.join(ROOT, p), "utf8") }));
	const findings = checkMakefileText(fs.readFileSync(makefile, "utf8"), scripts);
	const { targets, phony } = parseMakefile(fs.readFileSync(makefile, "utf8"));
	const scope = `目标 ${targets.length} 个 · .PHONY ${phony.length} 项 · scripts/*.sh ${scripts.length} 份`;
	if (!findings.length) {
		console.log(`✅ Makefile 结构检查通过（${scope}）`);
		return 0;
	}
	const surfaceEmpty = findings.some((f) => f.code === CODES.SURFACE_EMPTY);
	console.error(`❌ [${findings[0].code}] 有 ${findings.length} 条不成立（${scope}）：`);
	for (const f of findings) console.error(`  · [${f.code}] ${f.message}`);
	if (surfaceEmpty) return 2;
	return 1;
}

if (runsAsMain(import.meta.url)) process.exit(main());
