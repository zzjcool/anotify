#!/usr/bin/env node
import { readFileSync, writeFileSync, existsSync, readdirSync, unlinkSync, mkdtempSync, mkdirSync, rmSync } from "node:fs";
import { join, dirname, relative } from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

const ROOT = join(dirname(fileURLToPath(import.meta.url)), "..");

const blockSpan = (text, startKey, endKey) => {
	const i = text.indexOf(startKey);
	if (i < 0) throw new Error(`找不到锚点键：${startKey}`);
	const keyEnd = i + startKey.length;
	const j = text.indexOf(endKey, keyEnd);
	if (j < 0) throw new Error(`找不到锚点键：${endKey}`);
	return { head: text.slice(0, keyEnd), block: text.slice(keyEnd, j), tail: text.slice(j) };
};

const blockBetween = (text, startKey, endKey, lines) => {
	const { head, tail } = blockSpan(text, startKey, endKey);
	return head + "\n" + lines.join("\n") + "\n" + tail;
};

const readRequired = (root, path, label) => {
	if (!existsSync(path)) throw new Error(`找不到${label}：${relative(root, path) || path}`);
	return readFileSync(path, "utf8");
};

const HANDWRITTEN = [
	"triage",
	"review",
	"fix",
	"record",
	"merge",
	"nightly-check",
	"nightly-fix",
	"nightly-review",
	"nightly-record",
	"release-prepare",
	"release-fix",
	"release-review",
	"release-record",
].map((n) => `capabilities/${n}.yaml`);

export function planAt(root, { check = false } = {}) {
	const playbookDir = join(root, "examples/playbooks/issue-fix");
	const capsDir = join(playbookDir, "capabilities");
	const tmplPath = join(playbookDir, "templates/implement.yaml.tmpl");
	const cfgPath = join(root, ".anotify/modules.json");

	const cfgText = readRequired(root, cfgPath, "模块清单");
	let cfg;
	try {
		cfg = JSON.parse(cfgText);
	} catch (err) {
		throw new Error(`解析 .anotify/modules.json 失败：${err.message}`);
	}
	if (!Array.isArray(cfg.modules)) throw new Error(".anotify/modules.json 缺少 modules 数组");

	const tmpl = readRequired(root, tmplPath, "能力模板");
	if (tmpl.includes("__AREA__") || tmpl.includes("@@AGENTS@@")) {
		throw new Error("implement 模板仍含旧占位符（__AREA__ / @@AGENTS@@）");
	}

	const problems = [];
	const writes = [];
	const record = (message, write) => {
		if (check) problems.push(message);
		else if (write) writes.push(write);
	};

	const implementPath = join(capsDir, "implement.yaml");
	const currentImplement = existsSync(implementPath) ? readFileSync(implementPath, "utf8") : null;
	if (currentImplement !== tmpl) {
		record(`与模板不一致：${relative(root, implementPath)}`, [implementPath, tmpl]);
	}

	for (const f of existsSync(capsDir) ? readdirSync(capsDir) : []) {
		if (!/^implement-.+\.yaml$/.test(f)) continue;
		record(`历史分模块生成物残留：capabilities/${f}`, [join(capsDir, f), null]);
	}

	const names = [...HANDWRITTEN, "capabilities/implement.yaml"];
	const targets = [
		"    - '{{values.project}}-record'",
		"    - '{{values.project}}-fix'",
		"    - '{{values.project}}-implement'",
	];

	const pbPath = join(playbookDir, "playbook.yaml");
	const pb = readRequired(root, pbPath, "playbook.yaml");
	const pbCur = blockSpan(pb, "  capabilities:", "  sources:").block;
	if (/implement-[a-z0-9]/i.test(pbCur)) {
		record("playbook.yaml 的 capabilities 列表仍含 implement-<area> 残留", null);
	}
	const pbNext = blockBetween(pb, "  capabilities:", "  sources:", names.map((n) => `    - ${n}`));
	if (pbNext !== pb) {
		record("playbook.yaml 的 capabilities 列表与清单不一致", [pbPath, pbNext]);
	}

	const triagePath = join(capsDir, "triage.yaml");
	const triage = readRequired(root, triagePath, "triage 能力");
	const triageCur = blockSpan(triage, "  next:", "  requires:").block;
	if (/implement-[a-z0-9]/i.test(triageCur)) {
		record("triage.yaml 的 next 列表仍含 implement-<area> 残留", null);
	}
	const triageNext = blockBetween(triage, "  next:", "  requires:", targets);
	if (triageNext !== triage) {
		record("triage.yaml 的 next 列表与清单不一致", [triagePath, triageNext]);
	}

	return { problems, writes, moduleCount: cfg.modules.length };
}

export function runCli(root, argv, io = console) {
	const check = argv.includes("--check");
	for (const arg of argv) {
		if (arg !== "--check") {
			io.error(`未知参数：${arg}`);
			return 2;
		}
	}
	let planned;
	try {
		planned = planAt(root, { check });
	} catch (err) {
		io.error(`❌ 模块能力检查失败：${err.message}`);
		return 2;
	}
	if (check) {
		if (planned.problems.length) {
			io.error(`❌ 模块能力与 .anotify/modules.json 漂移（${planned.problems.length} 处）：`);
			for (const p of planned.problems) io.error(`   · ${p}`);
			io.error("   修法：node scripts/gen-module-capabilities.mjs");
			return 1;
		}
		io.log(`✅ 模块能力与 .anotify/modules.json 一致（${planned.moduleCount} 个模块，单个 implement 能力）`);
		return 0;
	}
	for (const [path, body] of planned.writes) {
		if (body === null) {
			unlinkSync(path);
			io.log(`删 ${relative(root, path)}`);
		} else {
			writeFileSync(path, body);
			io.log(`写 ${relative(root, path)}`);
		}
	}
	if (!planned.writes.length) io.log("已是最新，无需改动");
	return 0;
}

function makeFixture() {
	const root = mkdtempSync(join(tmpdir(), "module-capabilities-"));
	const playbookDir = join(root, "examples/playbooks/issue-fix");
	const capsDir = join(playbookDir, "capabilities");
	mkdirSync(join(root, ".anotify"), { recursive: true });
	mkdirSync(join(playbookDir, "templates"), { recursive: true });
	mkdirSync(capsDir, { recursive: true });
	const template = "apiVersion: anotify/v1\nkind: Capability\nmetadata:\n  name: '{{values.project}}-implement'\n";
	writeFileSync(
		join(root, ".anotify/modules.json"),
		JSON.stringify({ modules: [{ area: "web", agents: "web-src/AGENTS.md" }, { area: "store", agents: "internal/store/AGENTS.md" }] }),
	);
	writeFileSync(join(playbookDir, "templates/implement.yaml.tmpl"), template);
	writeFileSync(join(capsDir, "implement.yaml"), template);
	writeFileSync(
		join(capsDir, "triage.yaml"),
		"apiVersion: anotify/v1\nkind: Capability\nspec:\n  next:\n    - '{{values.project}}-record'\n    - '{{values.project}}-fix'\n    - '{{values.project}}-implement'\n  requires:\n    commands: [pi]\n",
	);
	writeFileSync(
		join(playbookDir, "playbook.yaml"),
		"apiVersion: anotify/v1\nkind: Playbook\nspec:\n  capabilities:\n" +
			[...HANDWRITTEN, "capabilities/implement.yaml"].map((n) => `    - ${n}\n`).join("") +
			"  sources:\n    - sources/a.yaml\n",
	);
	return { root, playbookDir, capsDir, template };
}

export function selfTest() {
	const quiet = { log() {}, error() {} };
	const results = [];
	const check = (name, ok, detail = "") => {
		results.push({ name, ok });
		if (ok) console.log(`  ✅ ${name}`);
		else console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
	};
	const clean = (root) => rmSync(root, { recursive: true, force: true });

	{
		const f = makeFixture();
		check("① 干净夹具 --check 通过", runCli(f.root, ["--check"], quiet) === 0);
		clean(f.root);
	}
	{
		const f = makeFixture();
		const planned = planAt(f.root, { check: true });
		writeFileSync(join(f.playbookDir, "templates/implement.yaml.tmpl"), f.template + "changed: true\n");
		const after = planAt(f.root, { check: true });
		check("② 模板与 implement.yaml 不一致 → --check 红", planned.problems.length === 0 && after.problems.some((p) => p.includes("与模板不一致")));
		check("②' 写入模式重渲染 implement.yaml 后转绿", runCli(f.root, [], quiet) === 0 && planAt(f.root, { check: true }).problems.length === 0);
		clean(f.root);
	}
	{
		const f = makeFixture();
		const residue = join(f.capsDir, "implement-web.yaml");
		writeFileSync(residue, f.template);
		check("③ 旧 implement-<area>.yaml 残留 → --check 红", runCli(f.root, ["--check"], quiet) === 1 && planAt(f.root, { check: true }).problems.some((p) => p.includes("残留")));
		runCli(f.root, [], quiet);
		check("③' 写入模式删除残留文件", !existsSync(residue) && runCli(f.root, ["--check"], quiet) === 0);
		clean(f.root);
	}
	{
		const f = makeFixture();
		const pb = join(f.playbookDir, "playbook.yaml");
		writeFileSync(pb, readFileSync(pb, "utf8").replace("capabilities/implement.yaml", "capabilities/implement-web.yaml"));
		const res = planAt(f.root, { check: true });
		check("④ playbook capabilities 残留 implement-<area> → --check 红", res.problems.some((p) => p.includes("playbook.yaml") && p.includes("残留")));
		runCli(f.root, [], quiet);
		check("④' 写入模式把 capabilities 列表收敛为单个 implement", readFileSync(pb, "utf8").includes("capabilities/implement.yaml") && !readFileSync(pb, "utf8").includes("implement-web") && runCli(f.root, ["--check"], quiet) === 0);
		clean(f.root);
	}
	{
		const f = makeFixture();
		const triage = join(f.capsDir, "triage.yaml");
		writeFileSync(triage, readFileSync(triage, "utf8").replace("-implement", "-implement-web"));
		const res = planAt(f.root, { check: true });
		check("⑤ triage next 残留 implement-<area> → --check 红", res.problems.some((p) => p.includes("triage.yaml") && p.includes("残留")));
		runCli(f.root, [], quiet);
		check("⑤' 写入模式把 next 收敛为 record/fix/implement", readFileSync(triage, "utf8").includes("- '{{values.project}}-implement'") && runCli(f.root, ["--check"], quiet) === 0);
		clean(f.root);
	}
	{
		const f = makeFixture();
		rmSync(join(f.root, ".anotify/modules.json"));
		check("⑥ 缺 .anotify/modules.json → exit 2（不静默放行）", runCli(f.root, ["--check"], quiet) === 2);
		clean(f.root);
	}
	{
		const f = makeFixture();
		rmSync(join(f.playbookDir, "templates/implement.yaml.tmpl"));
		check("⑥' 缺模板文件 → exit 2", runCli(f.root, ["--check"], quiet) === 2);
		clean(f.root);
	}
	{
		const f = makeFixture();
		writeFileSync(join(f.playbookDir, "templates/implement.yaml.tmpl"), f.template.replace("{{values.project}}-implement", "{{values.project}}-implement-__AREA__"));
		check("⑥'' 模板残留旧占位符 → exit 2", runCli(f.root, ["--check"], quiet) === 2);
		clean(f.root);
	}
	{
		const f = makeFixture();
		check("⑥''' 未知参数 → exit 2", runCli(f.root, ["--bogus"], quiet) === 2);
		clean(f.root);
	}

	const failed = results.filter((r) => !r.ok);
	if (failed.length) {
		console.error(`\n❌ 自测 ${failed.length}/${results.length} 组不通过`);
		return 1;
	}
	console.log(`\n✅ 自测全部通过（${results.length} 组）`);
	return 0;
}

function main(argv) {
	if (argv.includes("--self-test")) return selfTest();
	return runCli(ROOT, argv);
}

if (runsAsMain(import.meta.url)) process.exit(main(process.argv.slice(2)));
