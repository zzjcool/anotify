#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/**
 * 发布通道的版本注入检查（#960）：GHCR 官方镜像曾经一个 build-arg 都不传，
 * 于是镜像里的 anotify 与自带 anode 恒报 dev —— isUniqueVersion 拒绝 dev 当升级目标，
 * 「已是最新」永不命中，用 compose 部署的用户每次点升级都真的重启一次节点。
 *
 * 判据是「注入只有一处定义」：
 *   ① `-X …internal/version.{Version,Commit,BuiltAt}` 与 `-X main.{version,commit}`
 *      只允许出现在 scripts/build-version.sh（构建面逐文件扫；白名单每条带理由，过期即红）；
 *   ② .github/workflows/docker.yml 的 build-args 必须有 VERSION / GIT_SHA / BUILT_AT，
 *      值只能取自调用那个脚本的步骤输出（写死常量同样失败：版本会与代码事实脱钩）。
 *
 * 用法: node scripts/check-release-injection.mjs [--self-test]
 * 退出码: 0 全绿 / 1 有违规 / 2 扫描面为空或用法错误。
 */
export const CODES = {
	ARTIFACT_EMPTY: "ARTIFACT_EMPTY",
	BUILD_ARGS_MISSING: "BUILD_ARGS_MISSING",
	BUILD_ARGS_LITERAL: "BUILD_ARGS_LITERAL",
	BUILD_ARGS_STEP_UNWIRED: "BUILD_ARGS_STEP_UNWIRED",
	LDFLAGS_FORKED: "LDFLAGS_FORKED",
	LDFLAGS_OWNER_EMPTY: "LDFLAGS_OWNER_EMPTY",
	ALLOW_STALE: "ALLOW_STALE",
};

export const LDFLAGS_OWNER = "scripts/build-version.sh";
export const SELF = "scripts/check-release-injection.mjs";
export const DOCKER_WORKFLOW = ".github/workflows/docker.yml";
export const REQUIRED_BUILD_ARGS = ["VERSION", "GIT_SHA", "BUILT_AT"];
export const SERVER_FIELDS = ["Version", "Commit", "BuiltAt"];
export const ANODE_FIELDS = ["version", "commit"];
export const MIN_SURFACE_FILES = 5;

export const LDFLAGS_ALLOW = [
	{
		file: "scripts/check_anode_skill.py",
		why: "夹具：用假 label 构建真 anode 自证 --version 形状（#334），产物不进任何发布通道",
	},
];

export const INJECTION_RE =
	/-\s?X\s+(?:main\.(?:version|commit)\b|github\.com\/zzjcool\/anotify\/internal\/version\.(?:Version|Commit|BuiltAt)\b)/;

export function isBuildSurface(file) {
	if (file === "Makefile" || file === "Dockerfile" || file === "Dockerfile.anode") return true;
	if (/^\.github\/workflows\/.+\.ya?ml$/.test(file)) return true;
	if (/^docker-compose.*\.ya?ml$/.test(file)) return true;
	return /^scripts\/.+\.(?:sh|mjs|py)$/.test(file);
}

export function listSurfaceFiles(root = ROOT) {
	const out = execFileSync("git", ["ls-files", "-z", "--cached", "--others", "--exclude-standard"], {
		cwd: root,
		encoding: "utf8",
	});
	return out.split("\0").filter((f) => f && isBuildSurface(f));
}

export function readSurface(root = ROOT) {
	return listSurfaceFiles(root).map((file) => ({ path: file, text: readFileSync(path.join(root, file), "utf8") }));
}

export function parseBuildArgs(workflowText) {
	const lines = workflowText.split("\n");
	const args = new Map();
	for (let i = 0; i < lines.length; i++) {
		const head = /^(\s*)build-args:\s*\|?\s*$/.exec(lines[i]);
		if (!head) continue;
		const baseIndent = head[1].length;
		for (let j = i + 1; j < lines.length; j++) {
			const line = lines[j];
			if (line.trim() === "") continue;
			const indent = line.length - line.trimStart().length;
			if (indent <= baseIndent) break;
			const kv = /^\s*([A-Za-z_][A-Za-z0-9_]*)\s*[:=]\s*(.*)$/.exec(line);
			if (kv) args.set(kv[1], kv[2].trim());
		}
	}
	return args;
}

export function stepBody(workflowText, stepId) {
	const lines = workflowText.split("\n");
	const idx = lines.findIndex((line) => new RegExp(`^\\s*id:\\s*${stepId}\\s*$`).test(line));
	if (idx < 0) return null;
	const body = [];
	for (let i = idx + 1; i < lines.length; i += 1) {
		if (/^\s*- (?:name|uses|id):/.test(lines[i])) break;
		body.push(lines[i]);
	}
	return body.join("\n");
}

export function checkWorkflow(workflowText, { scriptText = "", file = DOCKER_WORKFLOW } = {}) {
	if (!workflowText.trim()) {
		return [{ code: CODES.ARTIFACT_EMPTY, detail: `${file} 为空或读不到 —— 检查面是空的就不许算绿` }];
	}
	const issues = [];
	const args = parseBuildArgs(workflowText);
	for (const key of REQUIRED_BUILD_ARGS) {
		const value = args.get(key);
		if (!value) {
			issues.push({
				code: CODES.BUILD_ARGS_MISSING,
				detail: `${file} 的 build-args 缺 ${key}（镜像里的版本会退回 dev，升级永不命中「已是最新」）`,
			});
			continue;
		}
		const ref = /^\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\s*\}\}$/.exec(value);
		if (!ref) {
			issues.push({
				code: CODES.BUILD_ARGS_LITERAL,
				detail: `${file} 的 ${key}=${value} 不是步骤输出 —— 写死的版本会与代码事实脱钩，改用 ${LDFLAGS_OWNER} 的输出`,
			});
			continue;
		}
		const body = stepBody(workflowText, ref[1]);
		if (body === null) {
			issues.push({
				code: CODES.BUILD_ARGS_STEP_UNWIRED,
				detail: `${file} 的 ${key} 引用 steps.${ref[1]}，但没有 id: ${ref[1]} 的步骤`,
			});
			continue;
		}
		const unwired = [];
		if (!body.includes(LDFLAGS_OWNER)) unwired.push(`调用 ${LDFLAGS_OWNER}`);
		if (!body.includes("--github-output")) unwired.push("--github-output");
		if (unwired.length > 0) {
			issues.push({
				code: CODES.BUILD_ARGS_STEP_UNWIRED,
				detail: `${file} 的 steps.${ref[1]} 缺 ${unwired.join(" / ")} —— ${key} 不是那份实现算出来的`,
			});
		}
		if (scriptText && !scriptText.includes(`${ref[2]}=`)) {
			issues.push({
				code: CODES.BUILD_ARGS_STEP_UNWIRED,
				detail: `${LDFLAGS_OWNER} 的 --github-output 里没有 ${ref[2]}= —— ${file} 引用了不存在的输出`,
			});
		}
	}
	return issues;
}

export function checkOwner(scriptText) {
	const missing = [];
	for (const field of SERVER_FIELDS) if (!scriptText.includes(`.${field}=`)) missing.push(`internal/version.${field}`);
	for (const field of ANODE_FIELDS) if (!scriptText.includes(`main.${field}=`)) missing.push(`main.${field}`);
	if (missing.length === 0) return [];
	return [
		{
			code: CODES.LDFLAGS_OWNER_EMPTY,
			detail: `${LDFLAGS_OWNER} 里找不到 ${missing.join(" / ")} —— 唯一的那份实现没在拼这些注入`,
		},
	];
}

export function checkForked(files) {
	const issues = [];
	const allowFiles = new Set(LDFLAGS_ALLOW.map((a) => a.file));
	for (const { path: file, text } of files) {
		if (file === LDFLAGS_OWNER || file === SELF || allowFiles.has(file)) continue;
		const lines = text.split("\n");
		for (let i = 0; i < lines.length; i += 1) {
			if (!INJECTION_RE.test(lines[i])) continue;
			issues.push({
				code: CODES.LDFLAGS_FORKED,
				detail: `${file}:${i + 1} 自己拼了版本注入 —— 只能由 ${LDFLAGS_OWNER} 产出（各路径各自拼会让某一条漏掉）`,
			});
		}
	}
	return issues;
}

export function checkAllowlist(files) {
	const issues = [];
	for (const entry of LDFLAGS_ALLOW) {
		const hit = files.find((f) => f.path === entry.file);
		if (!hit) {
			issues.push({ code: CODES.ALLOW_STALE, detail: `白名单里的 ${entry.file} 已不存在 —— 删掉这条（${entry.why}）` });
			continue;
		}
		if (!INJECTION_RE.test(hit.text)) {
			issues.push({ code: CODES.ALLOW_STALE, detail: `${entry.file} 已经不拼版本注入了 —— 删掉这条白名单` });
		}
	}
	return issues;
}

export function inspect(files) {
	const issues = [];
	if (files.length < MIN_SURFACE_FILES) {
		issues.push({ code: CODES.ARTIFACT_EMPTY, detail: `构建面只扫到 ${files.length} 个文件（下限 ${MIN_SURFACE_FILES}）` });
	}
	const owner = files.find((f) => f.path === LDFLAGS_OWNER);
	const workflow = files.find((f) => f.path === DOCKER_WORKFLOW);
	if (!owner) issues.push({ code: CODES.ARTIFACT_EMPTY, detail: `扫描面里没有 ${LDFLAGS_OWNER}` });
	if (!workflow) issues.push({ code: CODES.ARTIFACT_EMPTY, detail: `扫描面里没有 ${DOCKER_WORKFLOW}` });
	issues.push(...checkOwner(owner?.text ?? ""));
	issues.push(...checkWorkflow(workflow?.text ?? "", { scriptText: owner?.text ?? "" }));
	issues.push(...checkAllowlist(files));
	issues.push(...checkForked(files));
	return issues;
}

function dropLines(text, re) {
	const lines = text.split("\n");
	const idx = lines.findIndex((line) => re.test(line));
	if (idx < 0) return { text, dropped: false };
	const baseIndent = lines[idx].length - lines[idx].trimStart().length;
	let end = idx + 1;
	while (end < lines.length) {
		if (lines[end].trim() !== "" && lines[end].length - lines[end].trimStart().length <= baseIndent) break;
		end += 1;
	}
	return { text: [...lines.slice(0, idx), ...lines.slice(end)].join("\n"), dropped: true };
}

export function selfTest(root = ROOT) {
	const files = readSurface(root);
	const byPath = new Map(files.map((f) => [f.path, f.text]));
	const docker = byPath.get(DOCKER_WORKFLOW) ?? "";
	const script = byPath.get(LDFLAGS_OWNER) ?? "";
	const codes = (issues) => issues.map((i) => i.code).sort();
	const cases = [];

	cases.push({ name: "绿：真实扫描面（构建面无分叉 + docker.yml 三个 arg 都来自脚本）", got: codes(inspect(files)), want: [] });
	cases.push({ name: "绿：真实 docker.yml", got: codes(checkWorkflow(docker, { scriptText: script })), want: [] });

	const noArgs = dropLines(docker, /^\s*build-args:\s*\|?\s*$/);
	cases.push({
		name: "红：整段 build-args 被删（#960 的原始形态）",
		got: noArgs.dropped ? codes(checkWorkflow(noArgs.text, { scriptText: script })) : ["<drop 失败>"],
		want: [...REQUIRED_BUILD_ARGS.map(() => CODES.BUILD_ARGS_MISSING)].sort(),
	});

	const noSha = dropLines(docker, /^\s*GIT_SHA=/);
	cases.push({
		name: "红：build-args 漏掉 GIT_SHA",
		got: noSha.dropped ? codes(checkWorkflow(noSha.text, { scriptText: script })) : ["<drop 失败>"],
		want: [CODES.BUILD_ARGS_MISSING],
	});

	const literal = docker.replace(/VERSION=\$\{\{ steps\.\w+\.outputs\.\w+ \}\}/, "VERSION=1.2.3");
	cases.push({
		name: "红：VERSION 写成常量",
		got: literal === docker ? ["<mutate 失败>"] : codes(checkWorkflow(literal, { scriptText: script })),
		want: [CODES.BUILD_ARGS_LITERAL],
	});

	const shiftedId = docker.replace(/^(\s*)id: ver\s*$/m, "$1id: version-meta");
	cases.push({
		name: "红：build-args 引用的步骤 id 不存在",
		got: shiftedId === docker ? ["<mutate 失败>"] : codes(checkWorkflow(shiftedId, { scriptText: script })),
		want: [...REQUIRED_BUILD_ARGS.map(() => CODES.BUILD_ARGS_STEP_UNWIRED)].sort(),
	});

	const noOwnerStep = dropLines(docker, /^\s*\.\/scripts\/build-version\.sh --github-output/);
	cases.push({
		name: "红：版本步骤不再调用 scripts/build-version.sh",
		got: noOwnerStep.dropped ? codes(checkWorkflow(noOwnerStep.text, { scriptText: script })) : ["<drop 失败>"],
		want: [...REQUIRED_BUILD_ARGS.map(() => CODES.BUILD_ARGS_STEP_UNWIRED)].sort(),
	});

	const forkedMake = byPath.get("Makefile") ?? "";
	cases.push({
		name: "红：Makefile 自己拼 -X main.version",
		got: codes(checkForked([{ path: "Makefile", text: `${forkedMake}\nANODE_LDFLAGS := -X main.version=$(VERSION_LABEL)\n` }])),
		want: [CODES.LDFLAGS_FORKED],
	});
	cases.push({
		name: "红：Dockerfile 自己拼 internal/version.Version",
		got: codes(checkForked([{ path: "Dockerfile", text: 'RUN go build -ldflags="-X github.com/zzjcool/anotify/internal/version.Version=dev"\n' }])),
		want: [CODES.LDFLAGS_FORKED],
	});
	cases.push({
		name: "绿：白名单里的夹具不被判红",
		got: codes(checkForked([{ path: "scripts/check_anode_skill.py", text: '-X main.version={LABEL} -X main.commit={SHA}\n' }])),
		want: [],
	});
	cases.push({
		name: "红：白名单过期（夹具不再拼注入）",
		got: codes(checkAllowlist([{ path: "scripts/check_anode_skill.py", text: "print('no build here')\n" }])),
		want: [CODES.ALLOW_STALE],
	});
	cases.push({
		name: "红：空 docker.yml（解析面为空不许算绿）",
		got: codes(checkWorkflow("   \n", { scriptText: script })),
		want: [CODES.ARTIFACT_EMPTY],
	});
	cases.push({
		name: "红：唯一实现不再拼 anode 注入",
		got: codes(checkOwner(script.replace(/-X main\.version=[^\n]*/, ""))),
		want: [CODES.LDFLAGS_OWNER_EMPTY],
	});

	let failed = 0;
	for (const c of cases) {
		const ok = JSON.stringify(c.got) === JSON.stringify(c.want);
		console.log(`${ok ? "✅" : "❌"} ${c.name}${ok ? "" : ` —— want ${JSON.stringify(c.want)}, got ${JSON.stringify(c.got)}`}`);
		if (!ok) failed += 1;
	}
	console.log(`\n自测：${cases.length - failed}/${cases.length} 通过`);
	return failed === 0;
}

function main() {
	const files = readSurface();
	const issues = inspect(files);
	const parsed = issues.filter((i) => i.code !== CODES.ARTIFACT_EMPTY);
	console.log("🔍 发布通道版本注入检查（#960）");
	console.log(`   扫描 ${files.length} 个构建面文件（唯一实现 ${LDFLAGS_OWNER}，扫描面含未跟踪文件）`);
	for (const issue of issues) console.log(`   ❌ [${issue.code}] ${issue.detail}`);
	if (issues.length === 0) {
		const docker = files.find((f) => f.path === DOCKER_WORKFLOW);
		const args = parseBuildArgs(docker?.text ?? "");
		const summary = REQUIRED_BUILD_ARGS.map((k) => `${k}=${args.get(k) ?? "?"}`).join(" ");
		console.log(`✅ build-args 三件齐且都来自 ${LDFLAGS_OWNER}：${summary}`);
		console.log("✅ 版本注入（-X …Version/Commit/BuiltAt、-X main.version/commit）只在那份实现里");
		return 0;
	}
	const empty = issues.every((i) => i.code === CODES.ARTIFACT_EMPTY) && parsed.length === 0 && files.length < MIN_SURFACE_FILES;
	return empty ? 2 : 1;
}

if (runsAsMain(import.meta.url)) {
	if (process.argv.includes("--self-test")) {
		try {
			process.exit(selfTest() ? 0 : 1);
		} catch (e) {
			console.error(e);
			process.exit(1);
		}
	} else if (process.argv.length > 2) {
		console.error("用法: node scripts/check-release-injection.mjs [--self-test]");
		process.exit(2);
	} else {
		process.exit(main());
	}
}
