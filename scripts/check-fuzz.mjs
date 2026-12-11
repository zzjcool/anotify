#!/usr/bin/env node
/**
 * @guard scripts/check-fuzz.mjs#FUZZ_TARGET_MISSING
 * @guard scripts/check-fuzz.mjs#FUZZ_CI_UNWIRED
 *
 * fuzz 接线检查（#1169）：从 0 到 1 加完 fuzz 之后，最可能的退化是「目标还在、语料没了」
 * 或「目标还在、夜间没人跑」——两者都静默。判据把四处绑在一起：
 *
 *   ① 登记的每个目标都有 <pkg> 里的 `func Xxx(f *testing.F)`；
 *   ② 每个目标在 <pkg>/testdata/fuzz/<目标>/ 下有入库语料（`go test` 默认重放它们）；
 *   ③ Makefile 的 fuzz 目标把每个登记目标都跑一遍，且带 -fuzztime（没有上界的一次 fuzz 会挂住）；
 *   ④ 工作流的 full-e2e job 跑 make fuzz，并把 testdata/fuzz 留成 artifact（反方向：别的 job 一律不得跑）；
 *   ⑤ 反方向：internal/ 里出现的任何 func Fuzz 都必须登记（否则它永远不在夜间探索里）。
 *
 * 判据坏了与接线坏了必须可区分：--self-test 在内存 fixture 上给每条判据各一个红/绿用例。
 *
 * 用法：
 *   node scripts/check-fuzz.mjs               # 检查本仓
 *   node scripts/check-fuzz.mjs --self-test   # 判据自身的红/绿双侧自证（内存 fixture）
 *   node scripts/check-fuzz.mjs --help
 * 退出码：0 = 四处同时成立 / 1 = 有 findings / 2 = 用法错误或扫描面为空
 */
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const MAKE_TARGET = "fuzz";
export const CI_JOB = "full-e2e";
export const WORKFLOW = ".github/workflows/ci.yml";

export const TARGETS = [
	{ pkg: "internal/protocol", name: "FuzzProtocolDecode" },
	{ pkg: "internal/protocol", name: "FuzzArtifactPathHeader" },
	{ pkg: "internal/sourcespec", name: "FuzzParseCron" },
	{ pkg: "internal/sourcespec", name: "FuzzParsePointer" },
	{ pkg: "internal/playbook", name: "FuzzPlaybookParse" },
	{ pkg: "internal/yamldoc", name: "FuzzYAMLDecode" },
	{ pkg: "internal/schema", name: "FuzzParseParams" },
];

export const CODES = {
	FUZZ_TARGET_MISSING: "FUZZ_TARGET_MISSING",
	FUZZ_TARGET_UNREGISTERED: "FUZZ_TARGET_UNREGISTERED",
	FUZZ_SEED_MISSING: "FUZZ_SEED_MISSING",
	FUZZ_MAKE_TARGET_MISSING: "FUZZ_MAKE_TARGET_MISSING",
	FUZZ_MAKE_TARGET_INCOMPLETE: "FUZZ_MAKE_TARGET_INCOMPLETE",
	FUZZ_MAKE_RECIPE_UNBOUNDED: "FUZZ_MAKE_RECIPE_UNBOUNDED",
	FUZZ_CI_UNWIRED: "FUZZ_CI_UNWIRED",
	FUZZ_ARTIFACT_MISSING: "FUZZ_ARTIFACT_MISSING",
	SURFACE_EMPTY: "SURFACE_EMPTY",
};

const FUNC_RE = /func\s+(Fuzz[A-Za-z0-9_]*)\s*\(\s*[A-Za-z_][A-Za-z0-9_]*\s+\*testing\.F\s*\)/g;
const CORPUS_HEADER = "go test fuzz v1";

export function logicalLines(text) {
	const raw = text.split("\n");
	const out = [];
	for (let i = 0; i < raw.length; i++) {
		let line = raw[i];
		while (/\\$/.test(line) && i + 1 < raw.length) line = `${line.slice(0, -1)} ${raw[++i]}`;
		out.push(line.replace(/(^|[^\\])#.*$/, "$1"));
	}
	return out;
}

export function makeVars(text) {
	const vars = new Map();
	for (const line of logicalLines(text)) {
		const m = /^([A-Za-z_][A-Za-z0-9_]*)\s*[:?+]?=\s*(.*)$/.exec(line.trim());
		if (m) vars.set(m[1], m[2].trim());
	}
	return vars;
}

export function phonyNames(text) {
	const out = new Set();
	for (const line of logicalLines(text)) {
		const m = /^\.PHONY\s*:(.*)$/.exec(line.trim());
		if (!m) continue;
		for (const tok of m[1].split(/\s+/)) if (tok) out.add(tok);
	}
	return out;
}

export function makeRecipe(text, name) {
	const raw = text.split("\n");
	const at = raw.findIndex((line) => new RegExp(`^${name}\\s*:(?!=)`).test(line));
	if (at < 0) return null;
	const out = [];
	for (let i = at + 1; i < raw.length; i++) {
		if (!raw[i].startsWith("\t")) break;
		out.push(raw[i].replace(/^\t@?/, ""));
	}
	return out;
}

function expandVars(text, vars) {
	let out = text;
	for (let i = 0; i < 4; i++) {
		const next = out.replace(/\$\(([A-Za-z_][A-Za-z0-9_]*)\)/g, (m, name) => (vars.has(name) ? vars.get(name) : m));
		if (next === out) break;
		out = next;
	}
	return out;
}

export function jobBlock(text, job) {
	const lines = text.split("\n");
	const at = lines.findIndex((line) => new RegExp(`^  ${job}:\\s*$`).test(line));
	if (at < 0) return null;
	const out = [lines[at]];
	for (let i = at + 1; i < lines.length; i++) {
		if (/^  [A-Za-z0-9_-]+:\s*$/.test(lines[i])) break;
		out.push(lines[i]);
	}
	return out.join("\n");
}

export function jobNames(text) {
	const lines = text.split("\n");
	const at = lines.findIndex((line) => /^jobs:\s*$/.test(line));
	if (at < 0) return [];
	const out = [];
	for (let i = at + 1; i < lines.length && !/^\S/.test(lines[i]); i++) {
		const m = /^  ([A-Za-z0-9_.-]+):\s*$/.exec(lines[i]);
		if (m) out.push(m[1]);
	}
	return out;
}

export function checkFuzz({ goFiles = [], corpus = new Map(), makefileText = "", workflowText = "", targets = TARGETS }) {
	const findings = [];
	const add = (code, detail) => findings.push({ code, detail });
	const defined = new Map();
	for (const file of goFiles)
		for (const m of file.text.matchAll(FUNC_RE)) defined.set(m[1], file.path);
	if (!goFiles.length) add(CODES.SURFACE_EMPTY, "没扫到任何 _test.go —— 判据等于没跑");
	if (!defined.size) add(CODES.SURFACE_EMPTY, "扫到的 _test.go 里没有 func Fuzz（解析器坏了或目标被删光）");

	const registered = new Set(targets.map((t) => t.name));
	for (const [name, file] of defined)
		if (!registered.has(name))
			add(CODES.FUZZ_TARGET_UNREGISTERED, `${file} 的 ${name} 没登记在 TARGETS：它不会进 ${MAKE_TARGET}，也没有人要求它的语料`);

	for (const t of targets) {
		const file = defined.get(t.name);
		if (!file) add(CODES.FUZZ_TARGET_MISSING, `${t.pkg} 里找不到 func ${t.name}(f *testing.F)`);
		else if (!file.startsWith(`${t.pkg}/`)) add(CODES.FUZZ_TARGET_MISSING, `${t.name} 定义在 ${file}，不在登记的 ${t.pkg}/`);
		const dir = `${t.pkg}/testdata/fuzz/${t.name}`;
		const files = corpus.get(dir) ?? [];
		if (!files.some((body) => body.startsWith(CORPUS_HEADER)))
			add(CODES.FUZZ_SEED_MISSING, `${dir} 里没有入库语料（每条以 ${CORPUS_HEADER} 开头）—— crasher 重放与种子都没了`);
	}

	if (!phonyNames(makefileText).has(MAKE_TARGET))
		add(CODES.FUZZ_MAKE_TARGET_MISSING, `.PHONY 缺 ${MAKE_TARGET}`);
	const recipe = makeRecipe(makefileText, MAKE_TARGET);
	if (recipe === null) add(CODES.FUZZ_MAKE_TARGET_MISSING, `Makefile 里没有 ${MAKE_TARGET}: 目标`);
	else {
		const body = expandVars(recipe.join("\n"), makeVars(makefileText));
		if (!/go\s+test\b/.test(body)) add(CODES.FUZZ_MAKE_TARGET_INCOMPLETE, `${MAKE_TARGET} 的 recipe 里没有 go test`);
		if (!/-fuzztime[= ]/.test(body))
			add(CODES.FUZZ_MAKE_RECIPE_UNBOUNDED, `${MAKE_TARGET} 的 recipe 没有 -fuzztime：没有上界的一次 fuzz 会挂住夜间任务`);
		for (const t of targets)
			if (!body.includes(t.name)) add(CODES.FUZZ_MAKE_TARGET_INCOMPLETE, `${MAKE_TARGET} 的 recipe 没有跑 ${t.name}`);
	}

	if (!workflowText.trim()) add(CODES.FUZZ_CI_UNWIRED, `没读到 ${WORKFLOW}`);
	else {
		const job = jobBlock(workflowText, CI_JOB);
		if (job === null) add(CODES.FUZZ_CI_UNWIRED, `${WORKFLOW} 里找不到 ${CI_JOB} job（夜间出口没了）`);
		else {
			if (!new RegExp(`\\bmake\\s+${MAKE_TARGET}\\b`).test(job))
				add(CODES.FUZZ_CI_UNWIRED, `${CI_JOB} 没有跑 make ${MAKE_TARGET}`);
			if (!/upload-artifact/.test(job) || !/testdata\/fuzz/.test(job))
				add(CODES.FUZZ_ARTIFACT_MISSING, `${CI_JOB} 没有把 testdata/fuzz 留成 artifact（新增语料与 crasher 都丢了）`);
		}
		for (const name of jobNames(workflowText)) {
			if (name === CI_JOB) continue;
			const block = jobBlock(workflowText, name);
			if (block && new RegExp(`\\bmake\\s+${MAKE_TARGET}\\b`).test(block))
				add(CODES.FUZZ_CI_UNWIRED, `${name} job 也跑了 make ${MAKE_TARGET}：随机探索只能留在 ${CI_JOB}，否则 PR 门禁会被拖长`);
		}
	}
	return findings;
}

function walk(dir, out = []) {
	for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
		const p = path.join(dir, entry.name);
		if (entry.isDirectory()) walk(p, out);
		else out.push(p);
	}
	return out;
}

function repoInputs() {
	const goFiles = ["internal", "cmd"]
		.filter((dir) => fs.existsSync(path.join(ROOT, dir)))
		.flatMap((dir) => walk(path.join(ROOT, dir)))
		.filter((f) => f.endsWith("_test.go"))
		.map((f) => ({ path: path.relative(ROOT, f).split(path.sep).join("/"), text: fs.readFileSync(f, "utf8") }));
	const corpus = new Map();
	for (const t of TARGETS) {
		const dir = path.join(ROOT, t.pkg, "testdata", "fuzz", t.name);
		const key = `${t.pkg}/testdata/fuzz/${t.name}`;
		corpus.set(key, fs.existsSync(dir) ? fs.readdirSync(dir).map((n) => fs.readFileSync(path.join(dir, n), "utf8")) : []);
	}
	return {
		goFiles,
		corpus,
		makefileText: fs.readFileSync(path.join(ROOT, "Makefile"), "utf8"),
		workflowText: fs.readFileSync(path.join(ROOT, WORKFLOW), "utf8"),
	};
}

function selfTest() {
	const FIXTURE = [
		{ pkg: "internal/alpha", name: "FuzzAlpha" },
		{ pkg: "internal/beta", name: "FuzzBeta" },
	];
	const spec = FIXTURE.map((t) => `${t.pkg}:${t.name}`).join(" ");
	const MAKEFILE = [
		`.PHONY: ci ${MAKE_TARGET}`,
		"",
		`FUZZ_TARGETS ?= ${spec}`,
		"FUZZTIME ?= 10s",
		"",
		`${MAKE_TARGET}: ## fuzz`,
		"\t@set -e; for s in $(FUZZ_TARGETS); do go test \"$${s%%:*}\" -fuzztime=$(FUZZTIME); done",
		"",
	].join("\n");
	const WORKFLOW_TEXT = [
		"jobs:",
		"  quick:",
		"    steps:",
		"      - run: make ci",
		"  full-e2e:",
		"    steps:",
		"      - name: fuzz",
		"        run: |",
		"          make fuzz",
		"      - uses: actions/upload-artifact@v4",
		"        with:",
		"          path: |",
		"            **/testdata/fuzz/**",
		"",
	].join("\n");
	const goFiles = FIXTURE.map((t) => ({
		path: `${t.pkg}/fuzz_test.go`,
		text: `package alpha\n\nimport "testing"\n\nfunc ${t.name}(f *testing.F) {\n\tf.Fuzz(func(t *testing.T, v []byte) {})\n}\n`,
	}));
	const corpus = new Map(FIXTURE.map((t) => [`${t.pkg}/testdata/fuzz/${t.name}`, [`${CORPUS_HEADER}\n[]byte("x")\n`]]));
	const base = { goFiles, corpus, makefileText: MAKEFILE, workflowText: WORKFLOW_TEXT, targets: FIXTURE };

	let failed = 0;
	const run = (name, patch, want) => {
		const findings = checkFuzz({ ...base, ...patch });
		const codes = findings.map((f) => f.code);
		const ok = want === null ? codes.length === 0 : codes.includes(want);
		if (ok) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name} — want ${want ?? "无 findings"}，实际 ${JSON.stringify(codes)}`);
		}
	};

	run("① 基线（目标 / 语料 / Makefile / 工作流四处成立）→ 绿", {}, null);
	run("② 目标被删 → 红", { goFiles: goFiles.slice(0, 1) }, CODES.FUZZ_TARGET_MISSING);
	run(
		"③ 目标换了包 → 红",
		{ goFiles: [{ path: "internal/elsewhere/fuzz_test.go", text: goFiles[0].text }, goFiles[1]] },
		CODES.FUZZ_TARGET_MISSING,
	);
	run(
		"④ 新增 func Fuzz 没登记 → 红",
		{ goFiles: [...goFiles, { path: "internal/alpha/more_test.go", text: "func FuzzGamma(f *testing.F) {}\n" }] },
		CODES.FUZZ_TARGET_UNREGISTERED,
	);
	run("⑤ 语料目录空了 → 红", { corpus: new Map([[`${FIXTURE[0].pkg}/testdata/fuzz/${FIXTURE[0].name}`, []]]) }, CODES.FUZZ_SEED_MISSING);
	run(
		"⑥ 语料不是 fuzz 格式 → 红",
		{ corpus: new Map([[`${FIXTURE[0].pkg}/testdata/fuzz/${FIXTURE[0].name}`, ["hello\n"]]]) },
		CODES.FUZZ_SEED_MISSING,
	);
	run("⑦ Makefile 里没有 fuzz 目标 → 红", { makefileText: MAKEFILE.replace(`${MAKE_TARGET}: ## fuzz`, "nothing: ## x") }, CODES.FUZZ_MAKE_TARGET_MISSING);
	run("⑧ .PHONY 缺 fuzz → 红", { makefileText: MAKEFILE.replace(`.PHONY: ci ${MAKE_TARGET}`, ".PHONY: ci") }, CODES.FUZZ_MAKE_TARGET_MISSING);
	run("⑨ recipe 漏了一个目标 → 红", { makefileText: MAKEFILE.replace(spec, FIXTURE[0].pkg + ":" + FIXTURE[0].name) }, CODES.FUZZ_MAKE_TARGET_INCOMPLETE);
	run("⑩ recipe 没设 -fuzztime → 红", { makefileText: MAKEFILE.replace(" -fuzztime=$(FUZZTIME)", "") }, CODES.FUZZ_MAKE_RECIPE_UNBOUNDED);
	run(
		"⑪ 工作流不跑 make fuzz → 红",
		{ workflowText: WORKFLOW_TEXT.replace("          make fuzz", "          make test") },
		CODES.FUZZ_CI_UNWIRED,
	);
	run(
		"⑫ make fuzz 跑到 PR 的 quick job 里 → 红",
		{ workflowText: WORKFLOW_TEXT.replace("      - run: make ci", "      - run: make fuzz") },
		CODES.FUZZ_CI_UNWIRED,
	);
	run(
		"⑬ 没有 artifact 上传 → 红",
		{ workflowText: WORKFLOW_TEXT.replace("      - uses: actions/upload-artifact@v4", "      - run: echo skip") },
		CODES.FUZZ_ARTIFACT_MISSING,
	);
	run("⑭ 扫描面为空 → 红", { goFiles: [] }, CODES.SURFACE_EMPTY);

	if (failed) {
		console.error(`❌ 自测 ${failed} 条不成立`);
		return 1;
	}
	console.log("✅ 自测全部成立（每条判据都有红/绿两侧）");
	return 0;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-fuzz.mjs              # 检查本仓 fuzz 接线",
			"  node scripts/check-fuzz.mjs --self-test  # 判据的红/绿双侧自证（内存 fixture）",
			"  node scripts/check-fuzz.mjs --help",
			"退出码：0 四处成立 / 1 有 findings / 2 用法错误或扫描面为空",
		].join("\n"),
	);
}

function main() {
	const argv = process.argv.slice(2);
	for (const a of argv) {
		if (a === "--self-test") return selfTest();
		if (a === "--help" || a === "-h") {
			usage();
			return 0;
		}
		console.error(`未知参数：${a}`);
		usage();
		return 2;
	}
	const findings = checkFuzz(repoInputs());
	const scope = `目标 ${TARGETS.length} 个`;
	if (!findings.length) {
		console.log(`✅ fuzz 接线成立（${scope}）`);
		return 0;
	}
	console.error(`❌ [${findings[0].code}] 有 ${findings.length} 条不成立：`);
	for (const f of findings) console.error(`  · [${f.code}] ${f.detail}`);
	return findings.some((f) => f.code === CODES.SURFACE_EMPTY) ? 2 : 1;
}

if (runsAsMain(import.meta.url)) process.exit(main());
