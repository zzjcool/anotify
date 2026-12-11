#!/usr/bin/env node
/**
 * @guard scripts/check-mutation.mjs#MUTATION_MAKE_MISMATCH
 * @guard scripts/check-mutation.mjs#MUTATION_CI_UNWIRED
 * @guard scripts/check-mutation.mjs#MUTATION_OPERATOR_DRIFT
 *
 * 变异测试接线检查（#1172）：引擎、登记包、基线、Makefile、夜间工作流五处必须同时成立，
 * 否则「mutation score」会退化成没有人跑、或者跑了但基线可以随手抬高的数字。
 *
 * 判据：
 *   ① 基线（.anotify/mutation-baseline.json）里的每个包都真实存在、有产品代码、有 *_test.go，
 *      且 minScore ∈ [0,1]、maxSurvivors ≥ 0；
 *   ② Makefile 的 MUTATION_PACKAGES 与基线登记包**集合相等**（不多不少），且 mutate 目标真的跑 ./cmd/mutate；
 *   ③ 夜间工作流的独立 mutation job 跑 make mutate、上传报告 artifact，且别的 job 不许跑（预算只有一份）；
 *   ④ 引擎的算子清单与这里的 EXPECTED_OPERATORS 一致（删一个算子会静默降低发现率，必须点名）；
 *   ⑤ 报告文件名在 Makefile 与工作流 artifact 之间一致（写一个名字、传另一个名字 = 没有报告）。
 *
 * 判据坏了与接线坏了必须可区分：--self-test 在临时 fixture 树上给每条判据各一个红/绿用例。
 *
 * 用法：
 *   node scripts/check-mutation.mjs               # 检查本仓
 *   node scripts/check-mutation.mjs --self-test   # 判据自身的红/绿双侧自证
 * 退出码：0 = 五处同时成立 / 1 = 有 findings / 2 = 用法错误或扫描面为空
 */
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const BASELINE = ".anotify/mutation-baseline.json";
export const REPORT = "mutation-report.json";
export const MAKE_TARGET = "mutate";
export const CI_JOB = "mutation";
export const WORKFLOW = ".github/workflows/ci.yml";
export const OPERATORS_GO = "cmd/mutate/operators.go";

export const EXPECTED_OPERATORS = ["boundary", "cond_negate", "return_value", "stmt_delete"];

export const CODES = {
	MUTATION_BASELINE_INVALID: "MUTATION_BASELINE_INVALID",
	MUTATION_PACKAGE_UNTESTED: "MUTATION_PACKAGE_UNTESTED",
	MUTATION_MAKE_MISMATCH: "MUTATION_MAKE_MISMATCH",
	MUTATION_CI_UNWIRED: "MUTATION_CI_UNWIRED",
	MUTATION_OPERATOR_DRIFT: "MUTATION_OPERATOR_DRIFT",
	MUTATION_ARTIFACT_MISMATCH: "MUTATION_ARTIFACT_MISMATCH",
	SURFACE_EMPTY: "SURFACE_EMPTY",
};

const read = (root, rel) => {
	try {
		return fs.readFileSync(path.join(root, rel), "utf8");
	} catch {
		return null;
	}
};

export function targetBlock(makefile, name) {
	const lines = makefile.split("\n");
	const start = lines.findIndex((line) => new RegExp(`^${name}\\s*:`).test(line));
	if (start < 0) return null;
	const out = [lines[start]];
	for (const line of lines.slice(start + 1)) {
		if (/^[A-Za-z0-9_./-]+\s*:/.test(line)) break;
		out.push(line);
	}
	return out.join("\n");
}

export function makeVar(makefile, name) {
	const m = new RegExp(`^${name}\\s*[:?+]?=\\s*(.*)$`, "m").exec(makefile);
	return m ? m[1].trim() : null;
}

export function jobBlock(workflow, name) {
	const lines = workflow.split("\n");
	const start = lines.findIndex((line) => new RegExp(`^  ${name}:\\s*$`).test(line));
	if (start < 0) return null;
	let end = lines.length;
	for (let i = start + 1; i < lines.length; i++) {
		if (/^ {0,2}[A-Za-z0-9_-]+:\s*$/.test(lines[i])) {
			end = i;
			break;
		}
	}
	return { body: lines.slice(start, end).join("\n"), start, end };
}

export function operatorNames(source) {
	const m = /operatorNames\s*=\s*\[\]string\{([^}]*)\}/.exec(source ?? "");
	if (!m) return null;
	return m[1]
		.split(",")
		.map((s) => s.trim().replace(/^"|"$/g, ""))
		.filter(Boolean);
}

export function packagesFromMake(makefile) {
	const raw = makeVar(makefile, "MUTATION_PACKAGES");
	if (raw === null) return null;
	return raw
		.split(/\s+/)
		.filter(Boolean)
		.map((p) => p.replace(/^\.\//, "").replace(/\/$/, ""))
		.sort();
}

export function audit(root) {
	const findings = [];
	const add = (code, message) => findings.push({ code, message });

	const rawBaseline = read(root, BASELINE);
	if (rawBaseline === null) {
		add(CODES.MUTATION_BASELINE_INVALID, `缺少 ${BASELINE}`);
		return findings;
	}
	let baseline;
	try {
		baseline = JSON.parse(rawBaseline);
	} catch (err) {
		add(CODES.MUTATION_BASELINE_INVALID, `${BASELINE} 不是合法 JSON: ${err.message}`);
		return findings;
	}
	const registered = Object.entries(baseline.packages ?? {}).sort(([a], [b]) => (a < b ? -1 : 1));
	if (registered.length === 0) {
		add(CODES.MUTATION_BASELINE_INVALID, `${BASELINE} 没有登记任何包 —— 空基线等于没有棘轮`);
	}
	if (!Number.isInteger(baseline.maxPerPackage) || baseline.maxPerPackage < 1) {
		add(CODES.MUTATION_BASELINE_INVALID, `${BASELINE} 的 maxPerPackage 必须是正整数（抽样规模决定分数，不能缺）`);
	}
	if (!/^\d{4}-\d{2}-\d{2}$/.test(baseline.measuredAt ?? "")) {
		add(CODES.MUTATION_BASELINE_INVALID, `${BASELINE} 的 measuredAt 必须是 YYYY-MM-DD`);
	}
	for (const [pkg, floor] of registered) {
		const dir = path.join(root, pkg);
		if (!fs.existsSync(dir) || !fs.statSync(dir).isDirectory()) {
			add(CODES.MUTATION_BASELINE_INVALID, `${pkg} 不存在（基线登记了不存在的包）`);
			continue;
		}
		const files = fs.readdirSync(dir);
		if (!files.some((f) => f.endsWith(".go") && !f.endsWith("_test.go"))) {
			add(CODES.MUTATION_BASELINE_INVALID, `${pkg} 没有产品 .go 文件（变异无处可注入）`);
		}
		if (!files.some((f) => f.endsWith("_test.go"))) {
			add(CODES.MUTATION_PACKAGE_UNTESTED, `${pkg} 没有 *_test.go —— 每个变异都会被判存活，分数恒为 0`);
		}
		if (typeof floor.minScore !== "number" || floor.minScore < 0 || floor.minScore > 1) {
			add(CODES.MUTATION_BASELINE_INVALID, `${pkg} 的 minScore 必须是 [0,1] 的数字，实际 ${floor.minScore}`);
		}
		if (!Number.isInteger(floor.maxSurvivors) || floor.maxSurvivors < 0) {
			add(CODES.MUTATION_BASELINE_INVALID, `${pkg} 的 maxSurvivors 必须是非负整数，实际 ${floor.maxSurvivors}`);
		}
		if (floor.sample !== undefined && (!Number.isInteger(floor.sample) || floor.sample < 1)) {
			add(CODES.MUTATION_BASELINE_INVALID, `${pkg} 的 sample 必须是正整数（每包抽样规模决定它的分母），实际 ${floor.sample}`);
		}
	}

	const makefile = read(root, "Makefile");
	if (makefile === null) {
		add(CODES.MUTATION_MAKE_MISMATCH, "读不到 Makefile");
	} else {
		const block = targetBlock(makefile, MAKE_TARGET);
		if (block === null) {
			add(CODES.MUTATION_MAKE_MISMATCH, `Makefile 没有 ${MAKE_TARGET} 目标`);
		} else if (!/\.\/cmd\/mutate/.test(block)) {
			add(CODES.MUTATION_MAKE_MISMATCH, `make ${MAKE_TARGET} 没有调用 ./cmd/mutate`);
		}
		const listed = packagesFromMake(makefile);
		if (listed === null) {
			add(CODES.MUTATION_MAKE_MISMATCH, "Makefile 没有 MUTATION_PACKAGES");
		} else {
			const registeredNames = registered.map(([pkg]) => pkg).sort();
			if (listed.join(",") !== registeredNames.join(",")) {
				add(
					CODES.MUTATION_MAKE_MISMATCH,
					`MUTATION_PACKAGES [${listed.join(", ")}] 与基线登记 [${registeredNames.join(", ")}] 不一致`,
				);
			}
		}
		const declaredMax = makeVar(makefile, "MUTATION_MAX");
		if (declaredMax !== String(baseline.maxPerPackage)) {
			add(
				CODES.MUTATION_MAKE_MISMATCH,
				`MUTATION_MAX（${declaredMax ?? "缺失"}）与基线采样的 maxPerPackage（${baseline.maxPerPackage}）不一致 —— 抽样规模变了，分数不可比`,
			);
		}
		if (block !== null && !block.includes(`-out ${REPORT}`)) {
			add(CODES.MUTATION_ARTIFACT_MISMATCH, `make ${MAKE_TARGET} 没有把报告写到 ${REPORT}`);
		}
	}

	const workflow = read(root, WORKFLOW);
	if (workflow === null) {
		add(CODES.MUTATION_CI_UNWIRED, `读不到 ${WORKFLOW}`);
	} else {
		const job = jobBlock(workflow, CI_JOB);
		if (job === null) {
			add(CODES.MUTATION_CI_UNWIRED, `${WORKFLOW} 里没有 ${CI_JOB} job`);
		} else {
			if (!new RegExp(`make ${MAKE_TARGET}\\b`).test(job.body)) {
				add(CODES.MUTATION_CI_UNWIRED, `${CI_JOB} 没有跑 make ${MAKE_TARGET}`);
			}
			if (!job.body.includes(REPORT)) {
				add(CODES.MUTATION_ARTIFACT_MISMATCH, `${CI_JOB} 没有上传 ${REPORT}`);
			}
		}
		const lines = workflow.split("\n");
		lines.forEach((line, index) => {
			if (!new RegExp(`make ${MAKE_TARGET}\\b`).test(line)) return;
			if (job !== null && index >= job.start && index < job.end) return;
			add(CODES.MUTATION_CI_UNWIRED, `make ${MAKE_TARGET} 只许出现在 ${CI_JOB} job 里（第 ${index + 1} 行）`);
		});
	}

	const opsSource = read(root, OPERATORS_GO);
	const ops = operatorNames(opsSource);
	if (ops === null) {
		add(CODES.MUTATION_OPERATOR_DRIFT, `${OPERATORS_GO} 里找不到 operatorNames`);
	} else {
		const missing = EXPECTED_OPERATORS.filter((op) => !ops.includes(op));
		const extra = ops.filter((op) => !EXPECTED_OPERATORS.includes(op));
		if (missing.length || extra.length) {
			add(
				CODES.MUTATION_OPERATOR_DRIFT,
				`算子清单漂移：缺 [${missing.join(", ")}] 多 [${extra.join(", ")}]（期望 ${EXPECTED_OPERATORS.join(", ")}）`,
			);
		}
		for (const op of EXPECTED_OPERATORS) {
			if (opsSource !== null && !new RegExp(`"${op}"`).test(opsSource)) {
				add(CODES.MUTATION_OPERATOR_DRIFT, `${op} 声明了但没有任何地方按名字产出它`);
			}
		}
	}

	if (registered.length === 0 && findings.length === 0) {
		add(CODES.SURFACE_EMPTY, "扫描面为空");
	}
	return findings;
}

export function report(findings, stdout = process.stdout) {
	if (findings.length === 0) {
		stdout.write(`✅ 变异测试接线成立（基线 / Makefile / ${CI_JOB} / 算子 / artifact 五处一致）\n`);
		return 0;
	}
	for (const f of findings) stdout.write(`✗ ${f.code}: ${f.message}\n`);
	stdout.write(`❌ ${findings.length} 条 findings\n`);
	return 1;
}

function writeTree(files) {
	const root = fs.mkdtempSync(path.join(os.tmpdir(), "check-mutation-"));
	for (const [rel, body] of Object.entries(files)) {
		const target = path.join(root, rel);
		fs.mkdirSync(path.dirname(target), { recursive: true });
		fs.writeFileSync(target, body);
	}
	return root;
}

const GOOD_MAKE = `MUTATION_PACKAGES ?= ./internal/lease ./internal/route
MUTATION_MAX ?= 12

mutate: ## 变异测试
\tgo run ./cmd/mutate -pkgs "$(MUTATION_PACKAGES)" -out mutation-report.json

check-mutation:
\tnode scripts/check-mutation.mjs
`;

const GOOD_JOB = `  mutation:
    name: mutation
    steps:
      - name: 变异测试
        run: make mutate
      - name: 上传
        uses: actions/upload-artifact@v4
        with:
          name: mutation-report
          path: |
            mutation-report.json

  quick:
    name: quick
    steps:
      - run: make build
`;

const GOOD_BASELINE = JSON.stringify({
	schemaVersion: 1,
	measuredAt: "2026-12-11",
	maxPerPackage: 12,
	packages: {
		"internal/lease": { minScore: 0.5, maxSurvivors: 3 },
		"internal/route": { minScore: 0.5, maxSurvivors: 3 },
	},
});

const GOOD_OPS = `var operatorNames = []string{"boundary", "cond_negate", "return_value", "stmt_delete"}
const _ = "boundary"
const _ = "cond_negate"
const _ = "return_value"
const _ = "stmt_delete"
`;

function goodTree() {
	return {
		[BASELINE]: GOOD_BASELINE,
		Makefile: GOOD_MAKE,
		[WORKFLOW]: GOOD_JOB,
		[OPERATORS_GO]: GOOD_OPS,
		"internal/lease/lease.go": "package lease\n",
		"internal/lease/lease_test.go": "package lease\n",
		"internal/route/route.go": "package route\n",
		"internal/route/route_test.go": "package route\n",
	};
}

export function selfTest() {
	const cases = [];
	const expect = (name, files, code, present) => cases.push({ name, files, code, present });
	expect("good tree is green", goodTree(), null, false);
	expect(
		"baseline lists a package without tests",
		{ ...goodTree(), "internal/route/route_test.go": undefined },
		CODES.MUTATION_PACKAGE_UNTESTED,
		true,
	);
	expect(
		"makefile packages drift from baseline",
		{ ...goodTree(), Makefile: GOOD_MAKE.replace("./internal/route", "./internal/store") },
		CODES.MUTATION_MAKE_MISMATCH,
		true,
	);
	expect(
		"make target lost the runner",
		{ ...goodTree(), Makefile: GOOD_MAKE.replace("go run ./cmd/mutate", "echo skip") },
		CODES.MUTATION_MAKE_MISMATCH,
		true,
	);
	expect(
		"nightly job lost make mutate",
		{ ...goodTree(), [WORKFLOW]: GOOD_JOB.replace("run: make mutate", "run: echo none") },
		CODES.MUTATION_CI_UNWIRED,
		true,
	);
	expect(
		"mutate leaked into another job",
		{ ...goodTree(), [WORKFLOW]: `${GOOD_JOB}      - run: make mutate\n` },
		CODES.MUTATION_CI_UNWIRED,
		true,
	);
	expect(
		"operator removed from engine",
		{ ...goodTree(), [OPERATORS_GO]: GOOD_OPS.replace('"stmt_delete"}', "}") },
		CODES.MUTATION_OPERATOR_DRIFT,
		true,
	);
	expect(
		"report name drifted",
		{ ...goodTree(), Makefile: GOOD_MAKE.replace("-out mutation-report.json", "-out report.json") },
		CODES.MUTATION_ARTIFACT_MISMATCH,
		true,
	);
	expect(
		"sample size drifted from baseline",
		{ ...goodTree(), Makefile: GOOD_MAKE.replace("MUTATION_PACKAGES ?=", "MUTATION_MAX ?= 7\nMUTATION_PACKAGES ?=") },
		CODES.MUTATION_MAKE_MISMATCH,
		true,
	);
	expect(
		"baseline floor is out of range",
		{
			...goodTree(),
			[BASELINE]: JSON.stringify({ schemaVersion: 1, measuredAt: "2026-12-11", maxPerPackage: 12, packages: { "internal/lease": { minScore: 2, maxSurvivors: 0 } } }),
		},
		CODES.MUTATION_BASELINE_INVALID,
		true,
	);
	expect("baseline missing", { ...goodTree(), [BASELINE]: undefined }, CODES.MUTATION_BASELINE_INVALID, true);
	expect(
		"per-package sample is not a positive integer",
		{
			...goodTree(),
			[BASELINE]: JSON.stringify({
				schemaVersion: 1,
				measuredAt: "2026-12-11",
				maxPerPackage: 12,
				packages: { "internal/lease": { minScore: 0.5, maxSurvivors: 3, sample: 0 } },
			}),
		},
		CODES.MUTATION_BASELINE_INVALID,
		true,
	);

	let failed = 0;
	for (const c of cases) {
		const files = Object.fromEntries(Object.entries(c.files).filter(([, v]) => v !== undefined));
		const root = writeTree(files);
		let codes = [];
		try {
			codes = audit(root).map((f) => f.code);
		} finally {
			fs.rmSync(root, { recursive: true, force: true });
		}
		const ok = c.code === null ? codes.length === 0 : codes.includes(c.code);
		if (ok) {
			process.stdout.write(`✅ ${c.name}\n`);
		} else {
			failed++;
			process.stdout.write(`✗ ${c.name}：期望 ${c.code ?? "全绿"}，实际 [${codes.join(", ")}]\n`);
		}
	}
	process.stdout.write(failed === 0 ? `✅ 自测 ${cases.length}/${cases.length} 通过\n` : `❌ 自测 ${failed}/${cases.length} 失败\n`);
	return failed === 0 ? 0 : 1;
}

if (runsAsMain(import.meta.url)) {
	const args = process.argv.slice(2);
	if (args.includes("--help")) {
		process.stdout.write("用法: node scripts/check-mutation.mjs [--self-test]\n");
		process.exit(0);
	}
	if (args.includes("--self-test")) process.exit(selfTest());
	process.exit(report(audit(ROOT)));
}
