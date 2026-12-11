#!/usr/bin/env node
import fs from "node:fs";
import path from "node:path";

import { runsAsMain } from "./lib/direct-run.mjs";
import { AGGREGATE_TARGET, GUARD_SELFTESTS, MIN_GUARD_SCRIPTS, ROOT, RUNNER } from "./lib/guards.mjs";

const CODES = {
	GUARD_SELFTEST_MISSING: "GUARD_SELFTEST_MISSING",
	GUARD_MANIFEST_UNLISTED: "GUARD_MANIFEST_UNLISTED",
	GUARD_MANIFEST_STALE: "GUARD_MANIFEST_STALE",
	GUARD_MANIFEST_DUP: "GUARD_MANIFEST_DUP",
	GUARD_SELFTEST_UNWIRED: "GUARD_SELFTEST_UNWIRED",
	GUARD_SELFTEST_DUPLICATE: "GUARD_SELFTEST_DUPLICATE",
	GUARD_SELFTEST_UNREACHABLE: "GUARD_SELFTEST_UNREACHABLE",
	GUARD_COUNT_BELOW_FLOOR: "GUARD_COUNT_BELOW_FLOOR",
	MAKEFILE_UNPARSED: "MAKEFILE_UNPARSED",
	MAKEFILE_MAKE_NO_TARGET: "MAKEFILE_MAKE_NO_TARGET",
};

const MJS_GUARD = /^scripts\/check[^/]*\.mjs$/;
const PY_GUARD = /^scripts\/check_[^/]*\.py$/;
const SELFTEST_ARGV = /(?:includes\(\s*["'`]--self-test["'`]\s*\)|===\s*["'`]--self-test["'`])/;
const ASSIGN_LINE = /^[A-Za-z_][A-Za-z0-9_]*\s*[:?+]?=/;
const TARGET_DECL_LINE = /^[A-Za-z0-9_.-]+:/;

function endOfQuoted(src, start, sep) {
	let i = start + sep.length;
	while (i < src.length) {
		if (src[i] === "\\") {
			i += 2;
			continue;
		}
		if (src.startsWith(sep, i)) return i + sep.length;
		i++;
	}
	return src.length;
}

function stripJsComments(src) {
	let out = "";
	let i = 0;
	while (i < src.length) {
		const ch = src[i];
		if (ch === '"' || ch === "'" || ch === "`") {
			const end = endOfQuoted(src, i, ch);
			out += src.slice(i, end);
			i = end;
			continue;
		}
		if (ch === "/" && src[i + 1] === "/") {
			const nl = src.indexOf("\n", i);
			i = nl === -1 ? src.length : nl;
			continue;
		}
		if (ch === "/" && src[i + 1] === "*") {
			const close = src.indexOf("*/", i + 2);
			i = close === -1 ? src.length : close + 2;
			continue;
		}
		out += ch;
		i++;
	}
	return out;
}

function stripPyComments(src) {
	let out = "";
	let i = 0;
	while (i < src.length) {
		const ch = src[i];
		if (ch === '"' || ch === "'") {
			const triple = src.slice(i, i + 3) === ch.repeat(3);
			const end = endOfQuoted(src, i, triple ? ch.repeat(3) : ch);
			out += src.slice(i, end);
			i = end;
			continue;
		}
		if (ch === "#") {
			const nl = src.indexOf("\n", i);
			i = nl === -1 ? src.length : nl;
			continue;
		}
		out += ch;
		i++;
	}
	return out;
}

function stripShellComment(line) {
	let out = "";
	let quote = null;
	for (let i = 0; i < line.length; i++) {
		const ch = line[i];
		if (quote) {
			out += ch;
			if (ch === quote) quote = null;
			continue;
		}
		if (ch === '"' || ch === "'") {
			quote = ch;
			out += ch;
			continue;
		}
		if (ch === "#" && (i === 0 || /\s/.test(line[i - 1]))) break;
		out += ch;
	}
	return out;
}

function recipeBody(raw) {
	return stripShellComment(raw.slice(1).replace(/^[@+-]+/, "")).trim();
}

function expandVars(line, vars) {
	let out = line;
	for (let i = 0; i < 4; i++) {
		const next = out.replace(/\$\(([A-Za-z_][A-Za-z0-9_]*)\)/g, (m, name) =>
			vars.has(name) ? vars.get(name) : m,
		);
		if (next === out) break;
		out = next;
	}
	return out;
}

export function parseMakefile(text) {
	const vars = new Map();
	const targets = new Map();
	let declarations = 0;
	let cur = null;
	for (const raw of text.split("\n")) {
		const line = raw.replace(/\r$/, "");
		if (line.startsWith("\t")) {
			const body = recipeBody(line);
			if (cur && body) cur.lines.push(expandVars(body, vars));
			continue;
		}
		if (!line.trim() || line.trimStart().startsWith("#")) {
			cur = null;
			continue;
		}
		if (ASSIGN_LINE.test(line)) {
			const assign = line.match(/^([A-Za-z_][A-Za-z0-9_]*)\s*[:?+]?=\s*(.*)$/);
			if (assign && !assign[2].includes("$(")) {
				vars.set(assign[1], assign[2].trim());
			}
			cur = null;
			continue;
		}
		const decl = line.replace(/#.*$/, "");
		const target = decl.match(/^([A-Za-z0-9_.-]+)\s*:\s*([^=]*)$/);
		if (target) {
			declarations++;
			cur = {
				name: target[1],
				prereqs: target[2]
					.split(/\s+/)
					.filter(Boolean),
				lines: [],
			};
			targets.set(cur.name, cur);
			continue;
		}
		cur = null;
	}
	return { vars, targets, declarations };
}

const TARGET_TOKEN = /^[A-Za-z0-9_.-]+$/;
const MAKE_ASSIGN_TOKEN = /^[A-Za-z_][A-Za-z0-9_.]*[+:?]?=/;
const MAKE_OPTION_WITH_VALUE = new Set([
	"-C",
	"--directory",
	"-f",
	"--file",
	"-I",
	"--include",
	"-o",
	"--old-file",
	"-W",
	"--what-if",
	"--eval",
]);
const MAKE_OPTION_OPTIONAL_NUMBER = new Set(["-j", "--jobs", "-l", "--load-average"]);
const SHELL_TAIL = /[;&|)<>`"']+$/;
const SHELL_HEAD = /^[;&|(`"]+/;

export function makeTargetsOfLine(line) {
	const out = [];
	for (const m of line.matchAll(/\$\(MAKE\)/g)) {
		const tokens = line.slice(m.index + m[0].length).split(/\s+/).filter(Boolean);
		const found = [];
		for (let i = 0; i < tokens.length; i++) {
			const raw = tokens[i];
			const head = raw.replace(SHELL_TAIL, "").replace(SHELL_HEAD, "");
			const endsCommand = SHELL_TAIL.test(raw);
			if (!head) break;
			const isOption = head.startsWith("-");
			if (!isOption && !MAKE_ASSIGN_TOKEN.test(head)) {
				if (!TARGET_TOKEN.test(head)) break;
				found.push(head);
			} else if (isOption) {
				if (MAKE_OPTION_WITH_VALUE.has(head)) i++;
				else if (MAKE_OPTION_OPTIONAL_NUMBER.has(head) && /^\d+$/.test(tokens[i + 1] ?? "")) i++;
			}
			if (endsCommand) break;
		}
		out.push(...(found.length ? found : [null]));
	}
	return out;
}

function builtByMake(targets, root) {
	const built = new Set();
	const stack = [root];
	while (stack.length) {
		const name = stack.pop();
		if (built.has(name) || !targets.has(name)) continue;
		built.add(name);
		for (const p of targets.get(name).prereqs) stack.push(p);
	}
	return built;
}

export function targetExecutions(targets, root = "ci") {
	const counts = new Map();
	const walk = (name, chain) => {
		if (chain.includes(name)) return;
		const next = [...chain, name];
		for (const t of builtByMake(targets, name)) {
			counts.set(t, (counts.get(t) ?? 0) + 1);
			for (const line of targets.get(t).lines)
				for (const target of makeTargetsOfLine(line)) if (target) walk(target, next);
		}
	};
	walk(root, []);
	return counts;
}

export function reachableTargets(targets, root = "ci") {
	return new Set(targetExecutions(targets, root).keys());
}

function selftestHit(line, entry) {
	if (/^(?:echo|printf)\b/.test(line) && !/[;&|]/.test(line)) return false;
	if (!line.includes(entry.via ?? entry.script)) return false;
	if (entry.mode === "self-test") return line.includes("--self-test");
	if (entry.mode === "node-test") return line.includes("--test");
	return true;
}

function declaredTargetLines(text) {
	return text
		.split("\n")
		.map((l) => l.replace(/\r$/, ""))
		.filter((l) => TARGET_DECL_LINE.test(l) && !ASSIGN_LINE.test(l)).length;
}

export function checkGuardManifest({
	mjsFiles,
	pyFiles,
	manifest,
	makefileText,
	floor,
	readText,
	root = "ci",
}) {
	const findings = [];
	const add = (code, detail) => findings.push({ code, detail });
	const { targets, declarations } = parseMakefile(makefileText);
	for (const [name, t] of targets)
		for (const line of t.lines)
			for (const target of makeTargetsOfLine(line))
				if (!target)
					add(
						CODES.MAKEFILE_MAKE_NO_TARGET,
						`${name} 的 recipe 里有一处 $(MAKE) 剥掉 make 选项后没有目标：「${line}」—— 这条边被静默丢掉，被递归的 target 不参与「恰好跑一次」计数`,
					);
	const runs = targetExecutions(targets, root);
	const reachable = new Set(runs.keys());
	if (!targets.has(root)) add(CODES.MAKEFILE_UNPARSED, `Makefile 里找不到 target ${root}：清单无法对账`);
	const declared = declaredTargetLines(makefileText);
	if (declared !== declarations)
		add(
			CODES.MAKEFILE_UNPARSED,
			`Makefile 里有 ${declared} 行形如 <target>: 的声明，解析器只认出 ${declarations} 个 —— 被丢掉的 target 连同它的 recipe 一起不参与计数（那里的自测永远不会被发现重复或缺失）`,
		);

	for (const file of mjsFiles) {
		if (!SELFTEST_ARGV.test(stripJsComments(readText(file) ?? "")))
			add(
				CODES.GUARD_SELFTEST_MISSING,
				`${file} 没有可执行的 --self-test 分发（注释或用法字符串不算；认 argv.includes("--self-test") 这类判据）—— 它坏了也只能是绿的`,
			);
	}
	for (const file of pyFiles) {
		const src = stripPyComments(readText(file) ?? "");
		if (!/^def self_test\(/m.test(src)) {
			add(CODES.GUARD_SELFTEST_MISSING, `${file} 没有 def self_test —— 它坏了也只能是绿的`);
			continue;
		}
		if (!src.replace(/^def self_test\(.*$/m, "").includes("self_test()"))
			add(CODES.GUARD_SELFTEST_MISSING, `${file} 定义了 self_test 但没人调用（自测永远不会跑）`);
	}

	const registered = new Map();
	for (const entry of manifest) {
		if (registered.has(entry.script))
			add(
				CODES.GUARD_MANIFEST_DUP,
				`${entry.script} 登记了两次（${registered.get(entry.script)} / ${entry.target}）—— 自测会跑两遍`,
			);
		registered.set(entry.script, entry.target);
		if (readText(entry.script) === null)
			add(CODES.GUARD_MANIFEST_STALE, `${entry.script} 清单里有、磁盘上没了 —— 删掉这条登记`);
	}
	for (const file of [...mjsFiles, ...pyFiles]) {
		if (!registered.has(file))
			add(CODES.GUARD_MANIFEST_UNLISTED, `${file} 不在 scripts/lib/guards.mjs 里 —— 没有任何 target 负责它的自测`);
	}

	const linesOf = (t) => targets.get(t)?.lines || [];
	let aggregateRuns = 0;
	for (const [t, execs] of runs)
		for (const line of linesOf(t))
			if (line.includes(RUNNER) && line.includes(`--run=${AGGREGATE_TARGET}`)) aggregateRuns += execs;

	for (const entry of manifest) {
		if (readText(entry.script) === null) continue;
		if (!reachable.has(entry.target))
			add(
				CODES.GUARD_SELFTEST_UNREACHABLE,
				`${entry.script} 挂在 ${entry.target}，但 ${root} 走不到那个 target —— 它的自测在门禁里不存在`,
			);
		let hits = 0;
		for (const [t, execs] of runs)
			for (const line of linesOf(t)) if (selftestHit(line, entry)) hits += execs;
		const ownTargetRuns = linesOf(entry.target).some((l) => selftestHit(l, entry));
		if (entry.target === AGGREGATE_TARGET) hits += aggregateRuns;
		else if (!ownTargetRuns)
			add(
				CODES.GUARD_SELFTEST_UNWIRED,
				`${entry.target} 的 recipe 里没有 ${entry.via ?? entry.script} 的自测调用 —— 登记与 Makefile 各说各话`,
			);
		if (hits === 0)
			add(CODES.GUARD_SELFTEST_UNWIRED, `${entry.script} 的自测在 ${root} 里一次都不跑（清单说挂在 ${entry.target}）`);
		else if (hits > 1)
			add(CODES.GUARD_SELFTEST_DUPLICATE, `${entry.script} 的自测在 ${root} 里跑了 ${hits} 次（只该跑 1 次）`);
	}

	const total = mjsFiles.length + pyFiles.length;
	if (total < floor)
		add(
			CODES.GUARD_COUNT_BELOW_FLOOR,
			`守卫脚本实测 ${total} 个，低于下限 ${floor} —— 删脚本时同步下调下限，别让数字悄悄变小`,
		);
	return { findings, total, floor, reachable: reachable.size };
}

function selfTest() {
	const MAKEFILE = [
		"ci: contract",
		"\t$(MAKE) check-guard-selftest",
		"\t$(MAKE) check-a",
		"",
		"check-guard-selftest:",
		`\tnode ${RUNNER} --run=${AGGREGATE_TARGET}`,
		"",
		"check-a:",
		"\tnode scripts/check-a.mjs --self-test",
		"\tnode scripts/check-a.mjs",
		"",
		"contract:",
		"\tpython3 scripts/check_p.py",
		"",
	].join("\n");
	const TEXTS = {
		"scripts/check-a.mjs":
			"#!/usr/bin/env node\nconst argv = process.argv.slice(2);\nif (argv.includes(\"--self-test\")) process.exit(selfTest());\n",
		"scripts/check-b.mjs":
			"#!/usr/bin/env node\nconst argv = process.argv.slice(2);\nif (argv.includes(\"--self-test\")) process.exit(selfTest());\n",
		"scripts/check_p.py": "def self_test():\n    return []\n\n\ndef main():\n    for f in self_test():\n        print(f)\n",
		"scripts/lib/direct-run.test.mjs": "import test from \"node:test\";\n",
	};
	const MANIFEST = [
		{ script: "scripts/check-a.mjs", mode: "self-test", target: "check-a" },
		{ script: "scripts/check-b.mjs", mode: "self-test", target: AGGREGATE_TARGET },
		{ script: "scripts/check_p.py", mode: "inline", target: "contract" },
		{ script: "scripts/lib/direct-run.test.mjs", mode: "node-test", target: AGGREGATE_TARGET },
	];
	const base = {
		mjsFiles: ["scripts/check-a.mjs", "scripts/check-b.mjs"],
		pyFiles: ["scripts/check_p.py"],
		manifest: MANIFEST,
		makefileText: MAKEFILE,
		floor: 3,
		readText: (f) => (f in TEXTS ? TEXTS[f] : null),
	};
	let failed = 0;
	const run = (name, patch, want) => {
		const spec = { ...base, ...patch };
		const readText = spec.texts ? (f) => (f in spec.texts ? spec.texts[f] : spec.readText(f)) : spec.readText;
		const { findings } = checkGuardManifest({ ...spec, readText });
		const codes = findings.map((f) => f.code);
		const ok = want === null ? codes.length === 0 : codes.includes(want);
		if (ok) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name} — want ${want ?? "无 findings"}，实际 ${JSON.stringify(codes)}`);
		}
	};

	run("① 基线（每个自测恰好跑一次）→ 绿", {}, null);
	run("② 守卫缺 --self-test → 红", {
		texts: { "scripts/check-b.mjs": "#!/usr/bin/env node\n" },
	}, CODES.GUARD_SELFTEST_MISSING);
	run("③ 新守卫没登记进清单 → 红", {
		mjsFiles: [...base.mjsFiles, "scripts/check-c.mjs"],
		texts: { "scripts/check-c.mjs": "#!/usr/bin/env node\nif (process.argv.includes(\"--self-test\")) process.exit(0);\n" },
	}, CODES.GUARD_MANIFEST_UNLISTED);
	run("④ 清单登记了已删的脚本 → 红", {
		manifest: [...MANIFEST, { script: "scripts/check-gone.mjs", mode: "self-test", target: "check-a" }],
	}, CODES.GUARD_MANIFEST_STALE);
	run("⑤ 同一脚本登记两次 → 红", {
		manifest: [...MANIFEST, { script: "scripts/check-a.mjs", mode: "self-test", target: "check-guard-selftest" }],
	}, CODES.GUARD_MANIFEST_DUP);
	run("⑥ 自测在 ci 里跑两遍 → 红", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) check-a\n\tnode scripts/check-a.mjs --self-test\n"),
	}, CODES.GUARD_SELFTEST_DUPLICATE);
	run("⑦ target 里没接自测 → 红", {
		makefileText: MAKEFILE.replace("\tnode scripts/check-a.mjs --self-test\n", ""),
	}, CODES.GUARD_SELFTEST_UNWIRED);
	run("⑧ 登记的 target 在 ci 里不可达 → 红", {
		manifest: MANIFEST.map((e) => (e.script === "scripts/check-a.mjs" ? { ...e, target: "nowhere" } : e)),
	}, CODES.GUARD_SELFTEST_UNREACHABLE);
	run("⑨ 脚本数低于下限 → 红", { floor: 99 }, CODES.GUARD_COUNT_BELOW_FLOOR);
	run("⑩ python 守卫没有 def self_test → 红", {
		texts: { "scripts/check_p.py": "def main():\n    return 0\n" },
	}, CODES.GUARD_SELFTEST_MISSING);
	run("⑪ Makefile 变量里的自测命令（$(TMP_GUARD) 形态）认得出来 → 绿", {
		makefileText: [
			"ci: contract",
			"\t$(MAKE) check-guard-selftest",
			"\t$(MAKE) check-t",
			"",
			"check-guard-selftest:",
			`\tnode ${RUNNER} --run=${AGGREGATE_TARGET}`,
			"",
			"TMP_GUARD := node scripts/check-a.mjs",
			"",
			"check-t:",
			"\t$(TMP_GUARD) --self-test",
			"",
			"contract:",
			"\tpython3 scripts/check_p.py",
			"",
		].join("\n"),
		manifest: MANIFEST.map((e) => (e.script === "scripts/check-a.mjs" ? { ...e, target: "check-t" } : e)),
	}, null);
	run("⑫ 聚合 target 没跑清单运行器 → 红", {
		makefileText: MAKEFILE.replace(`\tnode ${RUNNER} --run=${AGGREGATE_TARGET}\n`, ""),
	}, CODES.GUARD_SELFTEST_UNWIRED);
	run("⑬ 自测由另一个脚本代跑（via）→ 绿", {
		manifest: [...MANIFEST, { script: "scripts/check_q.py", mode: "inline", target: "contract", via: "scripts/check_p.py" }],
		pyFiles: [...base.pyFiles, "scripts/check_q.py"],
		texts: {
			"scripts/check_q.py": "def self_test():\n    return []\n\n\ndef main():\n    for f in self_test():\n        print(f)\n",
		},
		floor: 4,
	}, null);
	run("⑭ via 指向的脚本不在 target 里 → 红", {
		manifest: [...MANIFEST, { script: "scripts/check_q.py", mode: "inline", target: "contract", via: "scripts/check_zzz.py" }],
		pyFiles: [...base.pyFiles, "scripts/check_q.py"],
		texts: {
			"scripts/check_q.py": "def self_test():\n    return []\n\n\ndef main():\n    for f in self_test():\n        print(f)\n",
		},
		floor: 4,
	}, CODES.GUARD_SELFTEST_UNWIRED);
	run("⑮ 自测 recipe 被注释掉（# node … --self-test）→ 红", {
		makefileText: MAKEFILE.replace(
			"\tnode scripts/check-a.mjs --self-test\n",
			"\t# node scripts/check-a.mjs --self-test\n",
		),
	}, CODES.GUARD_SELFTEST_UNWIRED);
	run("⑯ ci 里 $(MAKE) check-a 写两遍（同一个 target 真跑两遍）→ 红", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) check-a\n\t$(MAKE) check-a\n"),
	}, CODES.GUARD_SELFTEST_DUPLICATE);
	run("⑰ 同一 target 从两条独立 sub-make 可达（各跑一遍）→ 红", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) check-a\n\t$(MAKE) wrapper\n").replace(
			"check-a:\n",
			"wrapper: check-a\n\ncheck-a:\n",
		),
	}, CODES.GUARD_SELFTEST_DUPLICATE);
	run("⑱ --self-test 只写在注释里 → 红", {
		texts: { "scripts/check-a.mjs": "#!/usr/bin/env node\n// node scripts/check-a.mjs --self-test\n" },
	}, CODES.GUARD_SELFTEST_MISSING);
	run("⑲ --self-test 只出现在用法字符串里 → 红", {
		texts: {
			"scripts/check-a.mjs":
				"#!/usr/bin/env node\nconsole.log(\"用法：node scripts/check-a.mjs [--self-test]\");\n",
		},
	}, CODES.GUARD_SELFTEST_MISSING);
	run("⑳ python 的 self_test() 调用只在注释里 → 红", {
		texts: { "scripts/check_p.py": "def self_test():\n    return []\n\n\n# self_test()\n" },
	}, CODES.GUARD_SELFTEST_MISSING);
	run("㉑ 自测被 @echo 掉（打印不等于执行）→ 红", {
		makefileText: MAKEFILE.replace(
			"\tnode scripts/check-a.mjs --self-test\n",
			"\t@echo node scripts/check-a.mjs --self-test\n",
		),
	}, CODES.GUARD_SELFTEST_UNWIRED);

	run("㉒ 帮助文本里有等号的 target 仍参与计数 → 绿", {
		makefileText: MAKEFILE.replace("check-a:\n", "check-a: ## 复跑一次（PI_E2E_FULL=1 时）\n"),
	}, null);
	run("㉓ 帮助文本带等号的 target 里自测跑第二遍 → 红", {
		makefileText:
			MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) check-a\n\t$(MAKE) check-extra\n") +
			"\ncheck-extra: ## 复跑一次（PI_E2E_FULL=1 时）\n\tnode scripts/check-a.mjs --self-test\n",
	}, CODES.GUARD_SELFTEST_DUPLICATE);
	run("㉔ 形如 <target>: 的声明被解析器丢掉 → 红", {
		makefileText: `${MAKEFILE}\ncheck-zzz: A=1\n`,
	}, CODES.MAKEFILE_UNPARSED);
	run("㉕ $(MAKE) --no-print-directory X 只写一次 → 自测算跑过（边不被丢）→ 绿", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) --no-print-directory check-a\n"),
	}, null);
	run("㉖ $(MAKE) -s -- X 与普通 $(MAKE) X 指向同一 target → 两条边都要算（自测跑两遍）→ 红", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) check-a\n\t$(MAKE) -s -- check-a\n"),
	}, CODES.GUARD_SELFTEST_DUPLICATE);
	run("㉗ 只写选项、没有目标（$(MAKE) --no-print-directory）→ 红（不许静默丢边）", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) check-a\n\t$(MAKE) --no-print-directory\n"),
	}, CODES.MAKEFILE_MAKE_NO_TARGET);
	run("㉘ $(MAKE) -C <dir> X 里的 -C 值不被当成目标 → 绿", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) -C sub check-a\n"),
	}, null);

	run("㉛ $(MAKE) FOO=bar check-a（make 变量赋值不是目标）→ 绿", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) FOO=bar check-a\n"),
	}, null);
	run("㉜ $(MAKE) -j check-a（-j 的计数参数可选，不吞目标）→ 绿", {
		makefileText: MAKEFILE.replace("\t$(MAKE) check-a\n", "\t$(MAKE) -j check-a\n"),
	}, null);

	const parsed = {
		multi: makeTargetsOfLine("\t$(MAKE) --no-print-directory build-server anode"),
		optValue: makeTargetsOfLine("\t$(MAKE) -C sub -s check-a"),
		noTarget: makeTargetsOfLine("\t$(MAKE) -n -s --"),
		assign: makeTargetsOfLine("\t$(MAKE) FOO=bar check-a"),
		jobsBare: makeTargetsOfLine("\t$(MAKE) -j check-a"),
		jobsCount: makeTargetsOfLine("\t$(MAKE) -j 4 check-a"),
		shellTail: makeTargetsOfLine("\t@if [ -n x ]; then $(MAKE) --no-print-directory check-a; fi"),
	};
	const wantParsed = {
		multi: ["build-server", "anode"],
		optValue: ["check-a"],
		noTarget: [null],
		assign: ["check-a"],
		jobsBare: ["check-a"],
		jobsCount: ["check-a"],
		shellTail: ["check-a"],
	};
	if (JSON.stringify(parsed) === JSON.stringify(wantParsed)) {
		console.log("  ✅ ㉙ makeTargetsOfLine：选项剥离 / -C 取值 / 多目标 / VAR=值 / -j / shell 结尾 / 只有选项 → null");
	} else {
		failed++;
		console.error(`  ❌ ㉙ makeTargetsOfLine —— ${JSON.stringify({ parsed, wantParsed })}`);
	}

	const realTargets = parseMakefile(readRepoText("Makefile") ?? "").targets;
	const realRuns = targetExecutions(realTargets, "ci");
	const droppedEdges = [...realTargets].flatMap(([name, t]) =>
		t.lines.flatMap((l) => makeTargetsOfLine(l).filter((x) => x === null).map(() => name)),
	);
	const notOnce = ["check-dist-fresh", "test", "check-guard-manifest", "check-annotations"].filter(
		(t) => realRuns.get(t) !== 1,
	);
	const multiTargetEdge =
		(realRuns.get("anode") ?? 0) > 0 &&
		(realTargets.get("build")?.lines ?? []).flatMap((l) => makeTargetsOfLine(l)).filter((t) => t === "build-server" || t === "anode").length === 2;
	if (notOnce.length === 0 && droppedEdges.length === 0 && multiTargetEdge) {
		console.log(
			"  ✅ ㉚ 真 Makefile：ci 里 check-dist-fresh / test / check-guard-manifest / check-annotations 各恰跑 1 次，$(MAKE) 多目标两条边都记"
		);
	} else {
		failed++;
		console.error(
			`  ❌ ㉚ 真 Makefile 执行图 —— ${JSON.stringify({ notOnce, droppedEdges, buildServer: realRuns.get("build-server"), anode: realRuns.get("anode") })}`,
		);
	}

	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log(
		"\n✅ 自测通过（缺自测/漏登记/过期登记/重复登记/跑两遍/没接线/不可达/下限/python/变量展开/空跑/代跑/注释 recipe/重复 $(MAKE)/双 sub-make 可达/注释里的 --self-test/用法字符串/注释里的 self_test()/@echo/帮助文本带等号/解析器丢 target/make 选项剥离/多目标/VAR=值/-j/只有选项/空目标/真 Makefile 执行图 三十二态）",
	);
	return 0;
}

function readRepoText(file) {
	try {
		return fs.readFileSync(path.join(ROOT, file), "utf8");
	} catch {
		return null;
	}
}

function main(argv) {
	if (argv.includes("--self-test")) return selfTest();
	if (argv.includes("--help") || argv.includes("-h")) {
		console.error(
			[
				"用法：node scripts/check-guards-manifest.mjs [--self-test]",
				"判据：每个 scripts/check*.mjs 真的分发 --self-test（注释/用法字符串不算）、每个 scripts/check_*.py 有 def self_test 且有调用点；",
				"两者都登记在 scripts/lib/guards.mjs，且自测在 make ci 的实际执行图里按次数计恰好跑一次；脚本数不得低于下限。",
				"退出码：0 通过 / 1 违规 / 2 用法或 Makefile 解析失败",
			].join("\n"),
		);
		return 0;
	}
	const files = fs.readdirSync(path.join(ROOT, "scripts"));
	const mjsFiles = files.filter((f) => MJS_GUARD.test(`scripts/${f}`)).map((f) => `scripts/${f}`).sort();
	const pyFiles = files.filter((f) => PY_GUARD.test(`scripts/${f}`)).map((f) => `scripts/${f}`).sort();
	const makefileText = readRepoText("Makefile");
	if (makefileText === null) {
		console.error("✗ 找不到 Makefile —— 清单无法对账");
		return 2;
	}
	if (!parseMakefile(makefileText).targets.has("ci")) {
		console.error(`✗ [${CODES.MAKEFILE_UNPARSED}] Makefile 里解析不到 target ci（解析器或 Makefile 结构变了）`);
		return 2;
	}
	const res = checkGuardManifest({
		mjsFiles,
		pyFiles,
		manifest: GUARD_SELFTESTS,
		makefileText,
		floor: MIN_GUARD_SCRIPTS,
		readText: readRepoText,
	});
	if (res.findings.length) {
		console.error(`✗ 守卫自测清单不一致（${res.findings.length} 处）：`);
		for (const f of res.findings) console.error(`  [${f.code}] ${f.detail}`);
		console.error(
			"\n处置：新守卫先写 --self-test / def self_test，再登记进 scripts/lib/guards.mjs（每个自测只挂一个 target）；" +
				"删脚本时同时删登记、必要时下调 MIN_GUARD_SCRIPTS。",
		);
		return 1;
	}
	console.log(
		`✅ 守卫自测清单一致：check*.mjs ${mjsFiles.length} + check_*.py ${pyFiles.length} = ${res.total} 个` +
			`（下限 ${res.floor}），make ci 可达 ${res.reachable} 个 target，每个自测恰好跑 1 次`,
	);
	return 0;
}

if (runsAsMain(import.meta.url)) process.exit(main(process.argv.slice(2)));
