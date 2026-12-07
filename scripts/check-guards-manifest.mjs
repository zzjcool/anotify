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
};

const MJS_GUARD = /^scripts\/check[^/]*\.mjs$/;
const PY_GUARD = /^scripts\/check_[^/]*\.py$/;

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
	let cur = null;
	for (const raw of text.split("\n")) {
		const line = raw.replace(/\r$/, "");
		if (line.startsWith("\t")) {
			if (cur) cur.lines.push(expandVars(line, vars));
			continue;
		}
		if (!line.trim() || line.trimStart().startsWith("#")) {
			cur = null;
			continue;
		}
		const assign = line.match(/^([A-Za-z_][A-Za-z0-9_]*)\s*(?::=|\?=|=)\s*(.*)$/);
		if (assign && !assign[2].includes("$(")) {
			vars.set(assign[1], assign[2].trim());
			cur = null;
			continue;
		}
		const target = line.match(/^([A-Za-z0-9_.-]+)\s*:([^=]*)$/);
		if (target) {
			cur = {
				name: target[1],
				prereqs: target[2]
					.replace(/#.*$/, "")
					.trim()
					.split(/\s+/)
					.filter(Boolean),
				lines: [],
			};
			targets.set(cur.name, cur);
			continue;
		}
		cur = null;
	}
	return { vars, targets };
}

export function reachableTargets(targets, root = "ci") {
	const seen = new Set();
	const stack = [root];
	while (stack.length) {
		const name = stack.pop();
		if (seen.has(name)) continue;
		const node = targets.get(name);
		if (!node) continue;
		seen.add(name);
		for (const p of node.prereqs) stack.push(p);
		for (const line of node.lines) {
			for (const m of line.matchAll(/\$\(MAKE\)\s+([A-Za-z0-9_.-]+)/g)) stack.push(m[1]);
		}
	}
	return seen;
}

function selftestHit(line, entry) {
	if (!line.includes(entry.via ?? entry.script)) return false;
	if (entry.mode === "self-test") return line.includes("--self-test");
	if (entry.mode === "node-test") return line.includes("--test");
	return true;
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
	const { targets } = parseMakefile(makefileText);
	const reachable = reachableTargets(targets, root);
	if (!targets.has(root)) add(CODES.MAKEFILE_UNPARSED, `Makefile 里找不到 target ${root}：清单无法对账`);

	for (const file of mjsFiles) {
		if (!readText(file).includes("--self-test"))
			add(CODES.GUARD_SELFTEST_MISSING, `${file} 没有 --self-test —— 它坏了也只能是绿的`);
	}
	for (const file of pyFiles) {
		const src = readText(file);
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
	const runnerInvocations = [...reachable].filter((t) =>
		linesOf(t).some((l) => l.includes(RUNNER) && l.includes(`--run=${AGGREGATE_TARGET}`)),
	).length;

	for (const entry of manifest) {
		if (readText(entry.script) === null) continue;
		if (!reachable.has(entry.target))
			add(
				CODES.GUARD_SELFTEST_UNREACHABLE,
				`${entry.script} 挂在 ${entry.target}，但 ${root} 走不到那个 target —— 它的自测在门禁里不存在`,
			);
		let hits = 0;
		for (const t of reachable) for (const line of linesOf(t)) if (selftestHit(line, entry)) hits++;
		const ownTargetRuns = linesOf(entry.target).some((l) => selftestHit(l, entry));
		if (entry.target === AGGREGATE_TARGET) hits += runnerInvocations;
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
		"scripts/check-a.mjs": "#!/usr/bin/env node\n// node scripts/check-a.mjs --self-test\n",
		"scripts/check-b.mjs": "#!/usr/bin/env node\n// node scripts/check-b.mjs --self-test\n",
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
		texts: { "scripts/check-c.mjs": "// --self-test\n" },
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

	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（缺自测/漏登记/过期登记/重复登记/跑两遍/没接线/不可达/下限/python/变量展开/空跑/代跑 十四态）");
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
				"判据：每个 scripts/check*.mjs 有 --self-test、每个 scripts/check_*.py 有 def self_test；",
				"两者都登记在 scripts/lib/guards.mjs，且自测在 make ci 里恰好跑一次；脚本数不得低于下限。",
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
