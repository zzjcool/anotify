import { spawnSync } from "node:child_process";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
export const AGGREGATE_TARGET = "check-guard-selftest";
export const RUNNER = "scripts/lib/guards.mjs";
export const MIN_GUARD_SCRIPTS = 30;

export const GUARD_SELFTESTS = [
	{ script: "scripts/check-agents.mjs", mode: "self-test", target: "check-agents" },
	{ script: "scripts/check-anotifyctl-skill.mjs", mode: "self-test", target: "check-anotifyctl-skill" },
	{ script: "scripts/check-annotations.mjs", mode: "self-test", target: "check-annotations" },
	{ script: "scripts/check-ci-timings.mjs", mode: "self-test", target: "check-timings" },
	{ script: "scripts/check-classes.mjs", mode: "self-test", target: AGGREGATE_TARGET },
	{ script: "scripts/check-comment-density.mjs", mode: "self-test", target: "check-comment-density" },
	{ script: "scripts/check-config-writes.mjs", mode: "self-test", target: "check-config-writes" },
	{ script: "scripts/check-contrast.mjs", mode: "self-test", target: AGGREGATE_TARGET },
	{ script: "scripts/check-coverage.mjs", mode: "self-test", target: AGGREGATE_TARGET },
	{ script: "scripts/check-css.mjs", mode: "self-test", target: "check-css" },
	{ script: "scripts/check-dead-exports.mjs", mode: "self-test", target: "lint-go-core" },
	{ script: "scripts/check-dom-contract.mjs", mode: "self-test", target: "check-dom-contract" },
	{ script: "scripts/check-doc-endpoints.mjs", mode: "self-test", target: "check-doc-endpoints" },
	{ script: "scripts/check-doc-fields.mjs", mode: "self-test", target: "check-doc-fields" },
	{ script: "scripts/check-doc-index.mjs", mode: "self-test", target: "check-doc-index" },
	{ script: "scripts/check-doc-links.mjs", mode: "self-test", target: "check-doc-links" },
	{ script: "scripts/check-env-docs.mjs", mode: "self-test", target: "check-env-docs" },
	{ script: "scripts/check-examples.mjs", mode: "self-test", target: "check-examples" },
	{ script: "scripts/check-fuzz.mjs", mode: "self-test", target: "check-fuzz" },
	{ script: "scripts/check-globals.mjs", mode: "self-test", target: "check-globals" },
	{ script: "scripts/check-error-envelopes.mjs", mode: "self-test", target: "check-error-envelopes" },
	{ script: "scripts/check-errcheck.mjs", mode: "self-test", target: "check-errcheck" },
	{ script: "scripts/check-graph-access.mjs", mode: "self-test", target: AGGREGATE_TARGET },
	{ script: "scripts/check-guards-manifest.mjs", mode: "self-test", target: "check-guard-manifest" },
	{ script: "scripts/check-i18n-keys.mjs", mode: "self-test", target: "check-i18n-keys" },
	{ script: "scripts/check-makefile.mjs", mode: "self-test", target: "check-makefile" },
	{ script: "scripts/check-mutation.mjs", mode: "self-test", target: "check-mutation" },
	{ script: "scripts/check-no-raw-errors.mjs", mode: "self-test", target: "check-no-raw-errors" },
	{ script: "scripts/check-pr-comments.mjs", mode: "self-test", target: "check-pr-comments" },
	{ script: "scripts/check-raw-fetch.mjs", mode: "self-test", target: "check-raw-fetch" },
	{ script: "scripts/check-release-injection.mjs", mode: "self-test", target: "check-release-injection" },
	{ script: "scripts/check-retired.mjs", mode: "self-test", target: "check-retired" },
	{ script: "scripts/check-secrets.mjs", mode: "self-test", target: "check-secrets" },
	{ script: "scripts/check-tailwind-css.mjs", mode: "self-test", target: "check-tailwind" },
	{ script: "scripts/check-test-discipline.mjs", mode: "self-test", target: "check-test-discipline" },
	{ script: "scripts/check-tmp-leaks.mjs", mode: "self-test", target: "tmp-leak-guard" },
	{ script: "scripts/check-ui-copy.mjs", mode: "self-test", target: "check-ui-copy" },
	{ script: "scripts/check-wire-fields.mjs", mode: "self-test", target: "check-wire-fields" },
	{ script: "scripts/check-yaml-doc.mjs", mode: "self-test", target: "check-yaml-doc" },
	{ script: "scripts/dist-stamp.mjs", mode: "self-test", target: "check-dist-fresh" },
	{ script: "scripts/check_anode_skill.py", mode: "inline", target: "check-anode-skill" },
	{ script: "scripts/check_contract.py", mode: "inline", target: "contract" },
	{ script: "scripts/check_envelope.py", mode: "inline", target: "contract", via: "scripts/check_contract.py" },
	{ script: "scripts/check_openapi.py", mode: "inline", target: "contract" },
	{ script: "scripts/lib/direct-run.test.mjs", mode: "node-test", target: AGGREGATE_TARGET },
	{ script: "scripts/e2e/envelopes.test.mjs", mode: "node-test", target: "test-frontend" },
];

export function commandFor(entry) {
	if (entry.mode === "node-test") return ["node", "--test", entry.script];
	if (entry.mode === "inline") return ["python3", entry.script, "--self-test"];
	return ["node", entry.script, "--self-test"];
}

export function selectionFor(target) {
	return GUARD_SELFTESTS.filter((e) => e.target === target);
}

export function runTarget(target, { cwd = ROOT } = {}) {
	const entries = selectionFor(target);
	if (!entries.length) {
		console.error(`✗ 清单里没有挂到 ${target} 的自测 —— 空跑与没跑同形（scripts/lib/guards.mjs）`);
		return 2;
	}
	const failed = [];
	for (const entry of entries) {
		const [cmd, ...args] = commandFor(entry);
		const res = spawnSync(cmd, args, { cwd, stdio: "inherit" });
		if (res.status !== 0) {
			failed.push(entry.script);
			console.error(`✗ ${entry.script} 自测失败（exit ${res.status ?? res.signal}）`);
		}
	}
	if (failed.length) {
		console.error(`✗ 守卫自测 ${entries.length - failed.length}/${entries.length} 通过：${failed.join(", ")}`);
		return 1;
	}
	console.log(
		`✅ 守卫自测 ${entries.length}/${entries.length} 通过（target=${target}，清单 scripts/lib/guards.mjs）`,
	);
	return 0;
}

function main(argv) {
	const run = argv.find((a) => a.startsWith("--run="))?.split("=")[1];
	if (run) return runTarget(run);
	if (argv.includes("--list")) {
		console.log(`清单：${GUARD_SELFTESTS.length} 条（下限 ${MIN_GUARD_SCRIPTS} 个守卫脚本）`);
		for (const e of GUARD_SELFTESTS) console.log(`  ${e.script}\t${e.mode}\t${e.target}`);
		return 0;
	}
	console.error(
		[
			"用法：",
			"  node scripts/lib/guards.mjs --run=<make target>  跑清单里挂在该 target 的全部自测",
			"  node scripts/lib/guards.mjs --list               打印清单（脚本 / 触发方式 / 唯一负责的 target）",
		].join("\n"),
	);
	return 2;
}

if (runsAsMain(import.meta.url)) process.exit(main(process.argv.slice(2)));
