#!/usr/bin/env node
import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { readFileSync, readdirSync } from "node:fs";
import path from "node:path";

import {
	crashDiagnosis,
	markCleanExit,
	mkdtempTmp,
	removeTmpDir,
} from "./lib/harness.mjs";

markCleanExit();

const HARNESS_URL = new URL("./lib/harness.mjs", import.meta.url).href;
const DUMP = '--- server log (tail) ---\n{"time":"2026-12-11T09:01:52Z","level":"INFO","msg":"request"}';

const runChild = (body, dir) =>
	spawnSync(process.execPath, ["-e", `import(${JSON.stringify(HARNESS_URL)}).then((h) => {\n${body}\n});`], {
		env: { ...process.env, E2E_RESULTS_DIR: dir },
		encoding: "utf8",
	});

const resultsIn = (dir) =>
	readdirSync(dir)
		.filter((f) => f.endsWith(".json"))
		.map((f) => JSON.parse(readFileSync(path.join(dir, f), "utf8")));

test("[1194-a] 真异常之后的诊断 dump 不许覆盖它", () => {
	crashDiagnosis.reset();
	console.error(new Error("boom"));
	console.error(DUMP);
	const d = crashDiagnosis.describe(1);
	assert.match(d.reason, /boom/);
	assert.equal(d.reason.includes("server log"), false, `失败名被 dump 覆盖：${d.reason}`);
	assert.equal(d.kind, "exception");
	assert.equal(d.caughtBy, "main().catch");
	assert.equal(d.ignored.length, 1);
	assert.match(d.ignored[0].preview, /server log/);
	assert.match(d.name, /boom/);
	assert.match(d.name, /另有 1 条后续输出未采用/);
});

test("[1194-b] 只有诊断 dump → 保留 dump 但标注「无异常信息」", () => {
	crashDiagnosis.reset();
	console.error(DUMP);
	const d = crashDiagnosis.describe(1);
	assert.equal(d.kind, "dump");
	assert.equal(d.noException, true);
	assert.match(d.reason, /server log \(tail\)/);
	assert.match(d.name, /无异常信息/);
	assert.equal(d.caughtBy, "none");
});

test("[1194-h] console.error(标签, 异常) 形态 → 取异常那一个参数（orphans / capacity / lang_hint 的崩法）", () => {
	crashDiagnosis.reset();
	console.error("SUITE: orphans 崩溃：", new Error("boom"));
	console.error(DUMP);
	const d = crashDiagnosis.describe(1);
	assert.match(d.reason, /boom/);
	assert.equal(d.kind, "exception");
	assert.equal(d.ignored.length, 1);
});

test("[1194-c] 多条同类异常 → 取第一条而不是最后一条", () => {
	crashDiagnosis.reset();
	console.error(new Error("first-boom"));
	console.error(new Error("second-boom"));
	const d = crashDiagnosis.describe(1);
	assert.match(d.reason, /first-boom/);
	assert.equal(d.reason.includes("second-boom"), false);
	assert.equal(d.ignored.length, 1);
	assert.match(d.ignored[0].preview, /second-boom/);
});

test("[1194-d] 先 dump 后真异常 → 真异常胜出，dump 留 trace", () => {
	crashDiagnosis.reset();
	console.error(DUMP);
	console.error(new Error("late-boom"));
	const d = crashDiagnosis.describe(1);
	assert.match(d.reason, /late-boom/);
	assert.equal(d.kind, "exception");
	assert.equal(d.ignored.length, 1);
	assert.match(d.ignored[0].preview, /server log/);
});

test("[1194-e] 退出路径：退出码 / main().catch / signal / uncaught 可分辨", () => {
	crashDiagnosis.reset();
	assert.match(crashDiagnosis.describe(1).name, /退出码 1/);
	assert.match(crashDiagnosis.describe(1).name, /未见异常栈/);
	assert.equal(crashDiagnosis.describe(undefined).exitCode, null);
	assert.match(crashDiagnosis.describe(undefined).name, /退出码 未知/);

	console.error(new Error("boom"));
	const d = crashDiagnosis.describe(2);
	assert.equal(d.exitCode, 2);
	assert.match(d.name, /退出码 2/);
	assert.match(d.name, /main\(\)\.catch 已打印异常/);

	crashDiagnosis.noteSignal("SIGTERM");
	assert.match(crashDiagnosis.describe(1).name, /收到 SIGTERM/);

	crashDiagnosis.reset();
	crashDiagnosis.capture(new Error("uncaught-boom"), "uncaught");
	assert.match(crashDiagnosis.describe(1).name, /未捕获异常（uncaughtException）/);
});

test("[1194-f] 端到端：崩掉的子进程，结果 JSON 的失败名里带真异常", () => {
	const dir = mkdtempTmp("anotify-crash-diag-");
	try {
		const r = runChild(
			`\tconsole.error(new Error("boom"));\n\tconsole.error(${JSON.stringify(DUMP)});\n\tprocess.exit(1);`,
			dir,
		);
		assert.equal(r.status, 1, `子进程应 exit 1（实际 ${r.status}）：${r.stderr}`);
		const results = resultsIn(dir);
		assert.equal(results.length, 1, `应恰好落一份结果，实际 ${results.length}`);
		const result = results[0];
		const name = String((result.failures || [])[0] || "");
		assert.match(name, /boom/);
		assert.equal(
			name.split("（另有")[0].includes("server log"),
			false,
			`失败名被 dump 覆盖：${name}`,
		);
		assert.equal(result.failed, 1);
		assert.equal(result.crash?.exitCode, 1);
		assert.equal(result.crash?.caughtBy, "main().catch");
		assert.equal(result.crash?.noException, false);
	} finally {
		removeTmpDir(dir);
	}
});

test("[1194-g] 非套件进程调 markCleanExit() 后不再落假的崩溃结果", () => {
	const dir = mkdtempTmp("anotify-crash-clean-");
	try {
		const r = runChild("\th.markCleanExit();", dir);
		assert.equal(r.status, 0, `子进程应 exit 0（实际 ${r.status}）：${r.stderr}`);
		assert.equal(resultsIn(dir).length, 0, "非套件进程不该写 results/*.json");
	} finally {
		removeTmpDir(dir);
	}
});
