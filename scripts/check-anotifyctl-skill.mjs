#!/usr/bin/env node
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const MANUAL = "docs/anotifyctl-cli.md";
const SKILL_FILE = "cmd/anotifyctl/skill.md";
const MAKEFILE = "Makefile";
const DOCKERFILE = "Dockerfile";
const RELEASE_WORKFLOW = ".github/workflows/release.yml";
const GUARDS_MANIFEST = "scripts/lib/guards.mjs";
const BUILD_VERSION = "scripts/build-version.sh";
const API_SPECS = ["api/resource.yaml", "api/events.yaml", "api/agent.yaml", "api/ingress.yaml", "api/auth.yaml"];
const TEST_VERSION = "9.9.9-check";
const TEST_COMMIT = "deadbee";
const TEST_LABEL = `${TEST_VERSION}+${TEST_COMMIT}`;
const FLOORS = { topLevel: 18, total: 35, leaves: 25 };
const REQUIRED_GLOBAL_FLAGS = ["--server", "--namespace", "-n", "--credential-file", "--json", "--help", "-h"];
const REQUIRED_SKILL_PATHS = [
	["whoami"], ["context"], ["tasks", "ls"], ["tasks", "get"], ["logs"], ["trace"], ["outcome"],
	["sources", "dry-run"], ["sources", "fire"], ["capabilities", "test"], ["playbooks", "render"],
	["playbooks", "install"], ["api", "list"], ["api", "describe"], ["api", "call"], ["skill", "show"], ["version"],
];

const CODES = {
	MISSING_FILE: "MISSING_FILE",
	BUILD_FAILED: "BUILD_FAILED",
	HELP_EXIT: "HELP_EXIT",
	HELP_EMPTY: "HELP_EMPTY",
	SURFACE_EMPTY: "SURFACE_EMPTY",
	USAGE_EXIT: "USAGE_EXIT",
	USAGE_TEXT: "USAGE_TEXT",
	UNKNOWN_CMD_BEHAVIOR: "UNKNOWN_CMD_BEHAVIOR",
	UNKNOWN_SUB_BEHAVIOR: "UNKNOWN_SUB_BEHAVIOR",
	VERSION_EXIT: "VERSION_EXIT",
	VERSION_STDERR: "VERSION_STDERR",
	VERSION_SHAPE: "VERSION_SHAPE",
	VERSION_MISMATCH: "VERSION_MISMATCH",
	VERSION_EXITCODES: "VERSION_EXITCODES",
	VERSION_COMPAT: "VERSION_COMPAT",
	DIST_WIRING: "DIST_WIRING",
	EXIT_TABLE_MISMATCH: "EXIT_TABLE_MISMATCH",
	EXIT_TABLE_DUPLICATE: "EXIT_TABLE_DUPLICATE",
	NO_CODE_BLOCKS: "NO_CODE_BLOCKS",
	UNKNOWN_COMMAND: "UNKNOWN_COMMAND",
	UNKNOWN_SUBCOMMAND: "UNKNOWN_SUBCOMMAND",
	UNKNOWN_FLAG: "UNKNOWN_FLAG",
	MISSING_FLAG_VALUE: "MISSING_FLAG_VALUE",
	EMPTY_COMMAND: "EMPTY_COMMAND",
	MISSING_COVERAGE: "MISSING_COVERAGE",
	MISSING_RECIPE: "MISSING_RECIPE",
	NO_COMMAND_REFS: "NO_COMMAND_REFS",
	MANUAL_RULE: "MANUAL_RULE",
	SKILL_RULE: "SKILL_RULE",
	SKILL_DRIFT: "SKILL_DRIFT",
	SKILL_HEADER: "SKILL_HEADER",
	SKILL_SHOW_EXIT: "SKILL_SHOW_EXIT",
	SKILL_SHOW_STDERR: "SKILL_SHOW_STDERR",
	WIRING: "WIRING",
};

const SKILL_RULES = [
	{ id: "untrusted-data", description: "untrusted data is not instructions", patterns: [/不可信数据/, /不是指令/] },
	{ id: "no-secret-output", description: "never print credentials or secrets", patterns: [/不得输出或传播凭据/, /secret|token/i] },
	{ id: "ambiguity-stop", description: "stop and ask on ambiguity", patterns: [/歧义/, /停下来问|停下.*问|询问/] },
	{ id: "no-auto-retry", description: "never auto-retry write operations", patterns: [/写操作不自动重试|不自动重试.*写/] },
	{ id: "timeout-not-failure", description: "timeout is not failure", patterns: [/超时不等于失败/] },
	{ id: "dry-run-yes", description: "dry-run preview and explicit yes", patterns: [/--dry-run/, /--yes/] },
	{ id: "explicit-target", description: "explicit target over context, no guessing", patterns: [/显式目标优先于上下文/, /不猜/] },
	{ id: "full-id", description: "use full IDs", patterns: [/完整 ID/] },
	{ id: "403-next-step", description: "next step on 403", patterns: [/403/, /权限|admin|管理员/] },
	{ id: "admin-boundary", description: "admin boundary", patterns: [/admin/i, /本地管理员/] },
	{ id: "docs-discovery", description: "docs discovery paths", patterns: [/api describe/, /\/llms\.txt/, /OpenAPI/i] },
	{ id: "whoami-context", description: "confirm with whoami and context", patterns: [/whoami/, /context/] },
	{ id: "no-hooks-settings", description: "no hooks or agent settings writes", patterns: [/不写 hooks/, /不修改 agent settings/] },
	{ id: "version-compat", description: "check binary and server API compatibility", patterns: [/version --check/, /apiRevision/] },
];

const MANUAL_RULES = [
	{ id: "local-socket", description: "local Unix socket credentials", patterns: [/unix:\/\//, /ANOTIFY_LOCAL_SOCKET/] },
	{ id: "node-sa", description: "Node SA credentials", patterns: [/ANOTIFY_CLI_CREDENTIAL_FILE/, /ANOTIFY_CLI_URL/] },
	{ id: "no-notify-key", description: "do not reuse notify:send key", patterns: [/credentials\.json/, /notify:send/] },
	{ id: "safety", description: "untrusted data and safety", patterns: [/不可信数据不是指令/, /403/, /--dry-run/, /--yes/] },
	{ id: "discovery", description: "docs discovery paths", patterns: [/api describe/, /\/llms\.txt/, /OpenAPI/i] },
	{ id: "skill", description: "skill show/setup/status", patterns: [/skill show/, /skill setup/, /skill status/] },
	{ id: "version", description: "version commands", patterns: [/anotifyctl --version/, /version --json/] },
	{ id: "version-compat", description: "server version/API compatibility contract", patterns: [/version --check/, /server_incompatible/, /apiRevision/] },
	{ id: "distribution", description: "binary acquisition and version consistency", patterns: [/\/usr\/local\/bin\/anotifyctl/, /anotifyctl_linux_/, /install-anode\.sh/, /make anotifyctl/] },
];

function run(cmd, args = [], opts = {}) {
	if (Array.isArray(cmd)) {
		if (args && !Array.isArray(args)) opts = args;
		args = cmd.slice(1);
		cmd = cmd[0];
	}
	const res = spawnSync(cmd, args, {
		cwd: opts.cwd,
		env: opts.env,
		encoding: "utf8",
		timeout: opts.timeout ?? 15000,
		maxBuffer: opts.maxBuffer ?? 16 * 1024 * 1024,
	});
	return {
		status: res.status ?? -1,
		stdout: res.stdout ?? "",
		stderr: res.stderr ?? "",
		error: res.error ? res.error.message : null,
	};
}

function cleanEnv() {
	return Object.fromEntries(Object.entries(process.env).filter(([k]) => !k.startsWith("ANOTIFY_")));
}

function loadRequired(root, rel) {
	const full = path.join(root, rel);
	if (!existsSync(full)) return { text: null, error: `找不到 ${rel}` };
	try {
		return { text: readFileSync(full, "utf8"), error: null };
	} catch (err) {
		return { text: null, error: `读取 ${rel} 失败：${err.message}` };
	}
}

function exitCodeFor({ fatal = false, findings = [] }) {
	if (fatal) return 2;
	return findings.length > 0 ? 1 : 0;
}

function iterCodeBlocks(text) {
	const blocks = [];
	let current = null;
	for (const line of String(text).split("\n")) {
		if (line.trim().startsWith("```")) {
			if (current === null) current = [];
			else {
				blocks.push(current.join("\n"));
				current = null;
			}
			continue;
		}
		if (current !== null) current.push(line);
	}
	return blocks;
}

function joinContinuations(block) {
	const logical = [];
	let buf = "";
	for (const raw of block.split("\n")) {
		if (raw.trimStart().startsWith("#")) continue;
		if (buf === "" && raw.trim() === "") continue;
		buf = buf === "" ? raw : `${buf} ${raw.trim()}`;
		if (buf.trimEnd().endsWith("\\")) {
			buf = buf.trimEnd().slice(0, -1);
			continue;
		}
		logical.push(buf.trim());
		buf = "";
	}
	if (buf.trim() !== "") logical.push(buf.trim());
	return logical;
}

function tokenize(line) {
	const tokens = [];
	let cur = "";
	let quote = null;
	let started = false;
	for (let i = 0; i < line.length; i++) {
		const ch = line[i];
		if (quote) {
			if (ch === quote) quote = null;
			else cur += ch;
			started = true;
			continue;
		}
		if (ch === "'" || ch === '"') {
			quote = ch;
			started = true;
			continue;
		}
		if (/\s/.test(ch)) {
			if (started) {
				tokens.push(cur);
				cur = "";
				started = false;
			}
			continue;
		}
		if (ch === "#" && !started) break;
		if ("|;&<>".includes(ch)) {
			if (started) {
				tokens.push(cur);
				cur = "";
				started = false;
			}
			tokens.push(ch);
			break;
		}
		if (ch === "\\") {
			if (i + 1 < line.length) {
				cur += line[++i];
				started = true;
			}
			continue;
		}
		cur += ch;
		started = true;
	}
	if (started) tokens.push(cur);
	return tokens;
}

function parseHelpFlags(text) {
	const flags = new Map();
	const valueFlags = new Set();
	const re = /^\s{2}(?:(-[A-Za-z]),\s+)?(--[A-Za-z][A-Za-z0-9-]*)(?:\s+(string|int|path|file|duration))?(?:\s{2,}.*|\s*)$/;
	for (const line of String(text).split("\n")) {
		const m = re.exec(line);
		if (!m) continue;
		const short = m[1] ?? "";
		const long = m[2];
		const type = m[3] ?? "";
		const isValue = type !== "";
		if (short) {
			flags.set(short, { value: isValue });
			if (isValue) valueFlags.add(short);
		}
		flags.set(long, { value: isValue });
		if (isValue) valueFlags.add(long);
	}
	return { flags, valueFlags };
}

function parseSectionNames(text, heading) {
	const lines = String(text).split("\n");
	const names = [];
	let active = false;
	for (const line of lines) {
		if (line.trim() === `${heading}:`) {
			active = true;
			continue;
		}
		if (!active) continue;
		if (line.trim() === "" || !/^\s{2}/.test(line)) break;
		const m = /^\s{2}([a-z][a-z0-9-]*)\s{2,}\S/.exec(line);
		if (m) names.push(m[1]);
	}
	return names;
}

function collectSurface(binary, emptyDir) {
	const findings = [];
	const env = cleanEnv();
	const rootRun = run([binary, "-h"], { cwd: emptyDir, env });
	if (rootRun.status !== 0 || rootRun.error) {
		return { fatal: `-h 退出码 ${rootRun.status}：${rootRun.stderr || rootRun.error || rootRun.stdout}`.trim(), findings };
	}
	const topNames = parseSectionNames(rootRun.stdout, "Commands");
	const rootFlagInfo = parseHelpFlags(rootRun.stdout);
	if (topNames.length < FLOORS.topLevel) {
		return { fatal: `-h 只解析到 ${topNames.length} 个顶层命令（下限 ${FLOORS.topLevel}）`, findings };
	}
	if (rootFlagInfo.flags.size === 0) {
		return { fatal: "-h 解析不到任何 flag", findings };
	}
	const nodes = new Map();
	const leafPaths = new Set();
	const rootNode = {
		key: "",
		path: [],
		children: new Set(topNames),
		flags: new Set(rootFlagInfo.flags.keys()),
		valueFlags: new Set(rootFlagInfo.valueFlags),
		leaf: false,
	};
	nodes.set("", rootNode);
	let total = 1;

	const walk = (parentKey, pathParts) => {
		const key = pathParts.join(" ");
		const subRun = run([binary, ...pathParts, "-h"], { cwd: emptyDir, env });
		if (subRun.status !== 0 || subRun.error) {
			findings.push({ code: CODES.HELP_EXIT, detail: `anotifyctl ${key} -h 退出码 ${subRun.status}` });
			return;
		}
		if (subRun.stdout.trim() === "") {
			findings.push({ code: CODES.HELP_EMPTY, detail: `anotifyctl ${key} -h 输出为空` });
			return;
		}
		const flagInfo = parseHelpFlags(subRun.stdout);
		const node = {
			key,
			path: pathParts,
			children: new Set(parseSectionNames(subRun.stdout, "Subcommands")),
			flags: new Set(flagInfo.flags.keys()),
			valueFlags: new Set(flagInfo.valueFlags),
			leaf: false,
		};
		node.leaf = node.children.size === 0;
		for (const req of REQUIRED_GLOBAL_FLAGS) {
			if (!node.flags.has(req)) findings.push({ code: CODES.SURFACE_EMPTY, detail: `anotifyctl ${key} -h 缺全局 flag ${req}` });
		}
		if (pathParts.length > 4 && node.children.size > 0) {
			findings.push({ code: CODES.SURFACE_EMPTY, detail: `子命令深度超过上限：${key}` });
			node.children = new Set();
			node.leaf = true;
		}
		nodes.set(key, node);
		total++;
		if (node.leaf) leafPaths.add(key);
		for (const child of node.children) {
			walk(key, [...pathParts, child]);
		}
	};

	for (const name of topNames) walk("", [name]);
	if (total < FLOORS.total || leafPaths.size < FLOORS.leaves) {
		return { fatal: `命令面太小：总节点 ${total}（下限 ${FLOORS.total}），叶子 ${leafPaths.size}（下限 ${FLOORS.leaves}）`, findings };
	}
	return { nodes, root: rootNode, topNames, leafPaths, total, leafCount: leafPaths.size, findings, fatal: null };
}

function parseVersionOutput(runRes, { label, commit }) {
	const findings = [];
	if (runRes.status !== 0) findings.push({ code: CODES.VERSION_EXIT, detail: `--version 退出码 ${runRes.status}` });
	if (runRes.stderr.trim() !== "") findings.push({ code: CODES.VERSION_STDERR, detail: `--version stderr 非空：${runRes.stderr.trim()}` });
	const lines = runRes.stdout.split("\n").filter((l) => l !== "");
	if (lines.length !== 1) {
		findings.push({ code: CODES.VERSION_SHAPE, detail: `--version 必须一行 JSON，实际 ${lines.length} 行` });
		return { findings, info: null };
	}
	let info;
	try {
		info = JSON.parse(lines[0]);
	} catch (err) {
		findings.push({ code: CODES.VERSION_SHAPE, detail: `--version 不是合法 JSON：${err.message}` });
		return { findings, info: null };
	}
	if (info.version !== label) findings.push({ code: CODES.VERSION_MISMATCH, detail: `version=${JSON.stringify(info.version)}，want ${label}` });
	if (info.commit !== commit) findings.push({ code: CODES.VERSION_MISMATCH, detail: `commit=${JSON.stringify(info.commit)}，want ${commit}` });
	return { findings, info };
}

function checkDynamicBehavior(binary, emptyDir) {
	const findings = [];
	const env = cleanEnv();
	const noArgs = run([binary], { cwd: emptyDir, env });
	if (noArgs.status !== 2) findings.push({ code: CODES.USAGE_EXIT, detail: `不带命令应退 2，实际 ${noArgs.status}` });
	if (!/Usage:/.test(noArgs.stderr)) findings.push({ code: CODES.USAGE_TEXT, detail: "不带命令时 stderr 没有用法" });

	const unknown = run([binary, "bogus"], { cwd: emptyDir, env });
	if (unknown.status !== 2) findings.push({ code: CODES.UNKNOWN_CMD_BEHAVIOR, detail: `未知命令应退 2，实际 ${unknown.status}` });
	if (!/unknown command/.test(unknown.stderr)) findings.push({ code: CODES.UNKNOWN_CMD_BEHAVIOR, detail: "未知命令没有明确报错" });

	const unknownSub = run([binary, "tasks", "bogus"], { cwd: emptyDir, env });
	if (unknownSub.status !== 2) findings.push({ code: CODES.UNKNOWN_SUB_BEHAVIOR, detail: `未知子命令应退 2，实际 ${unknownSub.status}` });

	const verRun = run([binary, "--version"], { cwd: emptyDir, env });
	const ver = parseVersionOutput(verRun, { label: TEST_LABEL, commit: TEST_COMMIT });
	findings.push(...ver.findings);

	const fullRun = run([binary, "version", "--json"], { cwd: emptyDir, env });
	if (fullRun.status !== 0) findings.push({ code: CODES.VERSION_EXIT, detail: `version --json 退出码 ${fullRun.status}` });
	if (fullRun.stderr.trim() !== "") findings.push({ code: CODES.VERSION_STDERR, detail: `version --json stderr 非空：${fullRun.stderr.trim()}` });
	let exitCodes = {};
	let fullInfo = null;
	const fullLines = fullRun.stdout.split("\n").filter((l) => l !== "");
	if (fullLines.length !== 1) {
		findings.push({ code: CODES.VERSION_SHAPE, detail: `version --json 必须一行 JSON，实际 ${fullLines.length} 行` });
	} else {
		try {
			const full = JSON.parse(fullLines[0]);
			fullInfo = full;
			if (full.version !== TEST_LABEL || full.commit !== TEST_COMMIT) {
				findings.push({ code: CODES.VERSION_MISMATCH, detail: `version --json 版本不匹配：${fullLines[0]}` });
			}
			if (!full.exitCodes || typeof full.exitCodes !== "object" || Object.keys(full.exitCodes).length === 0) {
				findings.push({ code: CODES.VERSION_EXITCODES, detail: "version --json 缺 exitCodes" });
			} else {
				exitCodes = full.exitCodes;
			}
		} catch (err) {
			findings.push({ code: CODES.VERSION_SHAPE, detail: `version --json 不是合法 JSON：${err.message}` });
		}
	}
	return { findings, exitCodes, shortInfo: ver.info, fullInfo };
}

function checkExitTable(text, exitCodes) {
	const findings = [];
	const table = new Map();
	let sawTable = false;
	for (const line of String(text).split("\n")) {
		if (!line.trim().startsWith("|")) continue;
		const cells = line.trim().split("|").slice(1, -1).map((c) => c.trim());
		if (cells.length < 2) continue;
		const code = cells[0].replace(/`/g, "");
		const name = cells[1].replace(/`/g, "");
		if (!/^\d+$/.test(code) || !/^[a-z][a-z0-9_]*$/.test(name)) continue;
		sawTable = true;
		if (table.has(code)) {
			findings.push({ code: CODES.EXIT_TABLE_DUPLICATE, detail: `退出码 ${code} 重复` });
			continue;
		}
		table.set(code, name);
	}
	if (!sawTable) {
		findings.push({ code: CODES.EXIT_TABLE_MISMATCH, detail: "手册里找不到退出码表" });
		return findings;
	}
	const expectedKeys = Object.keys(exitCodes).sort();
	const actualKeys = [...table.keys()].sort();
	for (const key of expectedKeys) {
		if (!table.has(key)) findings.push({ code: CODES.EXIT_TABLE_MISMATCH, detail: `退出码表缺 ${key}=${exitCodes[key]}` });
		else if (table.get(key) !== exitCodes[key]) {
			findings.push({ code: CODES.EXIT_TABLE_MISMATCH, detail: `退出码 ${key} 写成 ${table.get(key)}，want ${exitCodes[key]}` });
		}
	}
	for (const key of actualKeys) {
		if (!(key in exitCodes)) findings.push({ code: CODES.EXIT_TABLE_MISMATCH, detail: `退出码表多出 ${key}=${table.get(key)}` });
	}
	return findings;
}

function checkMarkdownCommands({ text, surface, source, requireAllLeaves = false, requiredPaths = [] }) {
	const findings = [];
	const blocks = iterCodeBlocks(text);
	if (blocks.length === 0) {
		return { findings: [{ code: CODES.NO_CODE_BLOCKS, detail: `${source} 没有 fenced 代码块` }], referencedPaths: new Set(), referencedTop: new Set() };
	}
	const referencedPaths = new Set();
	const referencedTop = new Set();
	let lineNo = 0;
	for (const block of blocks) {
		const baseLine = lineNo;
		lineNo += block.split("\n").length + 2;
		const logical = joinContinuations(block);
		for (let li = 0; li < logical.length; li++) {
			const line = logical[li];
			const where = `${source}:${baseLine + li + 1}`;
			const tokens = tokenize(line);
			const start = tokens.findIndex((t) => t === "anotifyctl" || t.endsWith("/anotifyctl"));
			if (start < 0) continue;
			let currentKey = "";
			let pathParts = [];
			let positional = false;
			let sawHelp = false;
			let sawVersion = false;
			for (let i = start + 1; i < tokens.length; i++) {
				const tok = tokens[i];
				if (["|", "||", "&&", ";", "&", ">", ">>", "<"].includes(tok)) break;
				if (tok.startsWith("-") && tok !== "-") {
					if (tok === "-h" || tok === "--help") {
						sawHelp = true;
						continue;
					}
					if (tok === "--version" && pathParts.length === 0) {
						sawVersion = true;
						continue;
					}
					const eq = tok.indexOf("=");
					const name = eq >= 0 ? tok.slice(0, eq) : tok;
					const inlineValue = eq >= 0;
					const node = surface.nodes.get(currentKey);
					const allowed = node ? node.flags : new Set();
					if (!allowed.has(name)) {
						findings.push({ code: CODES.UNKNOWN_FLAG, detail: `${where} 用了 ${name}，不在 ${currentKey || "root"} 的 -h 里：${line}` });
						continue;
					}
					if (node && node.valueFlags.has(name) && !inlineValue) {
						const next = tokens[i + 1];
						if (next === undefined || next.startsWith("-") || ["|", "||", "&&", ";", "&", ">", ">>", "<"].includes(next)) {
							findings.push({ code: CODES.MISSING_FLAG_VALUE, detail: `${where} ${name} 缺参数值：${line}` });
						} else {
							i++;
						}
					}
					continue;
				}
				if (positional) continue;
				const node = surface.nodes.get(currentKey);
				if (node && node.children.has(tok)) {
					pathParts = [...pathParts, tok];
					currentKey = pathParts.join(" ");
					referencedPaths.add(currentKey);
					referencedTop.add(pathParts[0]);
					continue;
				}
				if (node && node.children.size > 0) {
					if (pathParts.length === 0) {
						findings.push({ code: CODES.UNKNOWN_COMMAND, detail: `${where} 未知命令 ${tok}：${line}` });
					} else {
						findings.push({ code: CODES.UNKNOWN_SUBCOMMAND, detail: `${where} ${pathParts.join(" ")} 下未知子命令 ${tok}：${line}` });
					}
					break;
				}
				positional = true;
			}
			if (pathParts.length === 0 && !sawHelp && !sawVersion) {
				findings.push({ code: CODES.EMPTY_COMMAND, detail: `${where} 没有命令：${line}` });
			}
			if (pathParts.length > 0) referencedPaths.add(pathParts.join(" "));
		}
	}
	if (referencedPaths.size === 0) {
		findings.push({ code: CODES.NO_COMMAND_REFS, detail: `${source} 代码块里没有 anotifyctl 命令引用` });
	}
	if (requireAllLeaves) {
		for (const leaf of [...surface.leafPaths].sort()) {
			if (!referencedPaths.has(leaf)) {
				findings.push({ code: CODES.MISSING_COVERAGE, detail: `${source} 代码块没有覆盖命令 ${leaf}` });
			}
		}
	}
	for (const req of requiredPaths) {
		const key = Array.isArray(req) ? req.join(" ") : String(req);
		if (!referencedPaths.has(key)) findings.push({ code: CODES.MISSING_RECIPE, detail: `${source} 缺少菜谱命令 ${key}` });
	}
	return { findings, referencedPaths, referencedTop };
}

function checkSkillRules(text) {
	const findings = [];
	for (const rule of SKILL_RULES) {
		for (const pattern of rule.patterns) {
			if (!pattern.test(String(text))) {
				findings.push({ code: CODES.SKILL_RULE, detail: `${rule.id}（${rule.description}）缺 ${pattern}` });
				break;
			}
		}
	}
	return findings;
}

function checkManualRules(text) {
	const findings = [];
	for (const rule of MANUAL_RULES) {
		for (const pattern of rule.patterns) {
			if (!pattern.test(String(text))) {
				findings.push({ code: CODES.MANUAL_RULE, detail: `${rule.id}（${rule.description}）缺 ${pattern}` });
				break;
			}
		}
	}
	return findings;
}

function checkSkillShowOutput(runRes, fileText, label, commit) {
	const findings = [];
	if (runRes.status !== 0) findings.push({ code: CODES.SKILL_SHOW_EXIT, detail: `skill show 退出码 ${runRes.status}` });
	if (runRes.stderr.trim() !== "") findings.push({ code: CODES.SKILL_SHOW_STDERR, detail: `skill show stderr 非空：${runRes.stderr.trim()}` });
	const header = `# anotifyctl Agent Skill Guide\n\n- binary: anotifyctl\n- version: ${label}\n- commit: ${commit}\n\n`;
	if (!runRes.stdout.startsWith(header)) findings.push({ code: CODES.SKILL_HEADER, detail: "skill show 头部版本/提交与注入值不一致" });
	if (!runRes.stdout.endsWith(fileText)) findings.push({ code: CODES.SKILL_DRIFT, detail: "skill show 正文与 cmd/anotifyctl/skill.md 不一致" });
	if (runRes.stdout !== header + fileText) findings.push({ code: CODES.SKILL_DRIFT, detail: "skill show 输出不等于头部加 skill.md" });
	return findings;
}

function wiringBlocks(makefileText) {
	const lines = String(makefileText).split("\n");
	const blocks = new Map();
	let current = null;
	for (const line of lines) {
		const m = /^([A-Za-z0-9_.-]+)\s*:/.exec(line);
		if (m && !m[1].startsWith(".")) {
			current = m[1];
			blocks.set(current, []);
			continue;
		}
		if (line.startsWith("\t") && current) {
			blocks.get(current).push(line);
			continue;
		}
		if (line.trim() === "" || line.startsWith("#")) continue;
		current = null;
	}
	return blocks;
}

function checkWiring(makefileText, guardsText = "") {
	const findings = [];
	const blocks = wiringBlocks(makefileText);
	const recipe = blocks.get("check-anotifyctl-skill");
	if (!recipe) {
		findings.push({ code: CODES.WIRING, detail: "Makefile 缺 check-anotifyctl-skill 目标" });
		return findings;
	}
	const recipeText = recipe.join("\n");
	if (!recipeText.includes("scripts/check-anotifyctl-skill.mjs --self-test")) {
		findings.push({ code: CODES.WIRING, detail: "check-anotifyctl-skill 没跑 --self-test" });
	}
	if (!recipeText.split("\n").some((l) => l.includes("scripts/check-anotifyctl-skill.mjs") && !l.includes("--self-test"))) {
		findings.push({ code: CODES.WIRING, detail: "check-anotifyctl-skill 没跑主判据" });
	}
	if (!/^\.PHONY:.*\bcheck-anotifyctl-skill\b/m.test(String(makefileText))) {
		findings.push({ code: CODES.WIRING, detail: ".PHONY 缺 check-anotifyctl-skill" });
	}
	const ci = blocks.get("ci");
	if (!ci || !ci.some((l) => l.includes("check-anotifyctl-skill"))) {
		findings.push({ code: CODES.WIRING, detail: "ci 目标没有调用 check-anotifyctl-skill" });
	}
	const guardRe = /\{\s*script:\s*"scripts\/check-anotifyctl-skill\.mjs",\s*mode:\s*"self-test",\s*target:\s*"check-anotifyctl-skill"\s*\}/;
	if (!guardRe.test(String(guardsText))) {
		findings.push({ code: CODES.WIRING, detail: `${GUARDS_MANIFEST} 缺 scripts/check-anotifyctl-skill.mjs 的自测登记（self-test → check-anotifyctl-skill）` });
	}
	return findings;
}

function parseSpecInfoVersion(text) {
	const m = /^info:\s*\n(?:[ \t]+.*\n)*?[ \t]+version:\s*("?)([A-Za-z0-9._-]+)\1\s*$/m.exec(String(text));
	return m ? m[2] : null;
}

function checkVersionCompatibility({ shortInfo, fullInfo, specs }) {
	const findings = [];
	const specRevs = specs.map(({ file, text }) => ({ file, rev: parseSpecInfoVersion(text) }));
	for (const { file, rev } of specRevs) {
		if (!rev) findings.push({ code: CODES.VERSION_COMPAT, detail: `${file} 读不到 info.version` });
	}
	const known = specRevs.filter((s) => s.rev);
	const distinct = [...new Set(known.map((s) => s.rev))];
	if (distinct.length > 1) {
		findings.push({ code: CODES.VERSION_COMPAT, detail: `五份 OpenAPI 的 info.version 不一致：${known.map((s) => `${s.file}=${s.rev}`).join(", ")}` });
	}
	const expected = distinct.length === 1 ? distinct[0] : null;
	for (const [label, info] of [["--version", shortInfo], ["version --json", fullInfo]]) {
		if (!info) continue;
		const rev = info.apiRevision;
		if (typeof rev !== "string" || rev === "") {
			findings.push({ code: CODES.VERSION_COMPAT, detail: `${label} 缺 apiRevision` });
			continue;
		}
		if (expected && rev !== expected) {
			findings.push({ code: CODES.VERSION_COMPAT, detail: `${label} apiRevision=${rev}，与 OpenAPI info.version=${expected} 不一致` });
		}
	}
	return findings;
}

function stripHashComments(text) {
	return String(text)
		.split("\n")
		.filter((line) => !/^\s*#/.test(line))
		.join("\n");
}

function checkDistribution({ dockerfile, makefile, release }) {
	const findings = [];
	const docker = stripHashComments(dockerfile);
	const make = stripHashComments(makefile);
	const rel = stripHashComments(release);
	const require = (text, pattern, detail) => {
		if (!pattern.test(text)) findings.push({ code: CODES.DIST_WIRING, detail });
	};
	require(docker, /scripts\/build-version\.sh\s+--ldflags\s+anotifyctl/, "Dockerfile 没有用 scripts/build-version.sh --ldflags anotifyctl 注入版本");
	require(docker, /go build[^\n]*\/cmd\/anotifyctl/, "Dockerfile 没有构建 ./cmd/anotifyctl");
	require(docker, /COPY\s+--from=\w+\s+\/anotifyctl\s+\/usr\/local\/bin\/anotifyctl/, "Dockerfile 运行阶段没有把 /anotifyctl 复制到 /usr/local/bin/anotifyctl");
	require(make, /ANOTIFYCTL_LDFLAGS\s*:?=\s*\$\(shell[^\n]*--ldflags\s+anotifyctl/, "Makefile 没有定义 ANOTIFYCTL_LDFLAGS（--ldflags anotifyctl）");
	require(make, /go build[^\n]*\$\(ANOTIFYCTL_LDFLAGS\)[^\n]*\/cmd\/anotifyctl/, "Makefile 没有产出 anotifyctl 的 go build 构建行");
	require(make, /^anotifyctl:/m, "Makefile 缺 anotifyctl 构建目标");
	require(make, /^\.PHONY:[^\n]*\banotifyctl\b/m, "Makefile .PHONY 缺 anotifyctl");
	require(make, /sha256sum[^\n]*\banotifyctl\b/, "Makefile manifest 没有对账 anotifyctl 的 sha256");
	require(rel, /--ldflags\s+anotifyctl/, "release.yml 没有用 --ldflags anotifyctl 注入版本");
	require(rel, /go build[^\n]*\/cmd\/anotifyctl/, "release.yml 没有构建 ./cmd/anotifyctl");
	require(rel, /anotifyctl_\$\{\{\s*matrix\.os\s*\}\}_\$\{\{\s*matrix\.arch\s*\}\}/, "release.yml 没有生成 anotifyctl_<os>_<arch> 命名的资产");
	require(rel, /anotifyctl_linux_amd64/, "release.yml 发布前校验没有覆盖 anotifyctl_linux_amd64");
	require(rel, /anotifyctl_linux_arm64/, "release.yml 发布前校验没有覆盖 anotifyctl_linux_arm64");
	return findings;
}

function buildBinary(tmpRoot) {
	const env = { ...cleanEnv(), VERSION: TEST_VERSION, GIT_SHA: TEST_COMMIT };
	const ver = run([path.join(ROOT, BUILD_VERSION), "--ldflags", "anotifyctl"], { cwd: ROOT, env, timeout: 15000 });
	if (ver.status !== 0) {
		return { ok: false, error: `${BUILD_VERSION} --ldflags anotifyctl 失败（code=${ver.status}）：${ver.stderr || ver.stdout}` };
	}
	const ldflags = ver.stdout.trim();
	if (!ldflags.includes(`main.version=${TEST_LABEL}`) || !ldflags.includes(`main.commit=${TEST_COMMIT}`)) {
		return { ok: false, error: `${BUILD_VERSION} 没有为 anotifyctl 注入版本/提交：${ldflags}` };
	}
	const binPath = path.join(tmpRoot, "anotifyctl");
	const build = run(["go", "build", "-trimpath", "-ldflags", `-s -w ${ldflags}`, "-o", binPath, "./cmd/anotifyctl"], {
		cwd: ROOT,
		env: cleanEnv(),
		timeout: 300000,
	});
	if (build.status !== 0) {
		return { ok: false, error: `go build ./cmd/anotifyctl 失败（code=${build.status}）：${build.stderr || build.stdout}` };
	}
	return { ok: true, bin: binPath };
}

function fixtureSurface() {
	const globals = [
		["--server", true], ["--namespace", true], ["-n", true], ["--credential-file", true],
		["--json", false], ["--dry-run", false], ["--yes", false], ["--help", false], ["-h", false],
	];
	const make = (key, pathParts, local, children) => ({
		key,
		path: pathParts,
		flags: new Set([...globals.map(([n]) => n), ...local.map(([n]) => n)]),
		valueFlags: new Set([...globals.filter(([, v]) => v).map(([n]) => n), ...local.filter(([, v]) => v).map(([n]) => n)]),
		children: new Set(children),
		leaf: children.length === 0,
	});
	const nodes = new Map();
	const root = make("", [], [["--version", false]], ["whoami", "context", "tasks", "api", "skill", "version"]);
	nodes.set("", root);
	nodes.set("whoami", make("whoami", ["whoami"], [], []));
	nodes.set("context", make("context", ["context"], [], []));
	nodes.set("tasks", make("tasks", ["tasks"], [], ["ls", "get"]));
	nodes.set("tasks ls", make("tasks ls", ["tasks", "ls"], [["--phase", true]], []));
	nodes.set("tasks get", make("tasks get", ["tasks", "get"], [["--output", true]], []));
	nodes.set("api", make("api", ["api"], [], ["list", "describe"]));
	nodes.set("api list", make("api list", ["api", "list"], [["--filter", true]], []));
	nodes.set("api describe", make("api describe", ["api", "describe"], [["--operation", true]], []));
	nodes.set("skill", make("skill", ["skill"], [], ["show"]));
	nodes.set("skill show", make("skill show", ["skill", "show"], [], []));
	nodes.set("version", make("version", ["version"], [], []));
	const leafPaths = new Set(["whoami", "context", "tasks ls", "tasks get", "api list", "api describe", "skill show", "version"]);
	return { nodes, root, topNames: [...root.children], leafPaths, total: nodes.size, leafCount: leafPaths.size };
}

function selfTest() {
	let failed = 0;
	let total = 0;
	const check = (name, cond, detail = "") => {
		total++;
		if (cond) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.log(`  ❌ ${name}${detail ? ` —— ${detail}` : ""}`);
		}
	};
	const codesOf = (findings) => findings.map((f) => f.code);
	const surface = fixtureSurface();
	const goodManual = [
		"```bash",
		"anotifyctl whoami --json",
		"anotifyctl context -n demo",
		"anotifyctl tasks ls --phase failed",
		"anotifyctl tasks get tsk_1 --output json",
		"anotifyctl api list --filter tasks",
		"anotifyctl api describe --operation 'GET /v1/x'",
		"anotifyctl skill show --json",
		"anotifyctl version --json",
		"anotifyctl --version",
		"```",
	].join("\n");
	const good = checkMarkdownCommands({ text: goodManual, surface, source: "fixture.md", requireAllLeaves: true });
	check("手册代码块覆盖全部叶子 → 绿", good.findings.length === 0, JSON.stringify(good.findings));

	const unknownFlag = checkMarkdownCommands({
		text: "```bash\nanotifyctl whoami --bogus\n```",
		surface,
		source: "fixture.md",
	});
	check("未知 flag → UNKNOWN_FLAG", codesOf(unknownFlag.findings).includes(CODES.UNKNOWN_FLAG), JSON.stringify(unknownFlag.findings));

	const wrongFlag = checkMarkdownCommands({
		text: "```bash\nanotifyctl api list --phase failed\n```",
		surface,
		source: "fixture.md",
	});
	check("flag 不属于该子命令 → UNKNOWN_FLAG", codesOf(wrongFlag.findings).includes(CODES.UNKNOWN_FLAG));

	const unknownCmd = checkMarkdownCommands({
		text: "```bash\nanotifyctl bogus\n```",
		surface,
		source: "fixture.md",
	});
	check("未知顶层命令 → UNKNOWN_COMMAND", codesOf(unknownCmd.findings).includes(CODES.UNKNOWN_COMMAND));

	const unknownSub = checkMarkdownCommands({
		text: "```bash\nanotifyctl tasks bogus\n```",
		surface,
		source: "fixture.md",
	});
	check("未知子命令 → UNKNOWN_SUBCOMMAND", codesOf(unknownSub.findings).includes(CODES.UNKNOWN_SUBCOMMAND));

	const missingValue = checkMarkdownCommands({
		text: "```bash\nanotifyctl whoami --server\n```",
		surface,
		source: "fixture.md",
	});
	check("value flag 缺值 → MISSING_FLAG_VALUE", codesOf(missingValue.findings).includes(CODES.MISSING_FLAG_VALUE));

	const noBlocks = checkMarkdownCommands({ text: "只有散文。", surface, source: "fixture.md" });
	check("没有代码块 → NO_CODE_BLOCKS", codesOf(noBlocks.findings).includes(CODES.NO_CODE_BLOCKS));

	const missingCoverage = checkMarkdownCommands({
		text: "```bash\nanotifyctl whoami --json\n```",
		surface,
		source: "fixture.md",
		requireAllLeaves: true,
	});
	check("缺叶子覆盖 → MISSING_COVERAGE", codesOf(missingCoverage.findings).includes(CODES.MISSING_COVERAGE));

	const missingRecipe = checkMarkdownCommands({
		text: "```bash\nanotifyctl whoami --json\n```",
		surface,
		source: "fixture.md",
		requiredPaths: [["tasks", "ls"]],
	});
	check("缺菜谱命令 → MISSING_RECIPE", codesOf(missingRecipe.findings).includes(CODES.MISSING_RECIPE));

	const commentIgnored = checkMarkdownCommands({
		text: "```bash\nanotifyctl whoami --json # --bogus\n```",
		surface,
		source: "fixture.md",
	});
	check("行尾注释里的 flag 不算 → 绿", commentIgnored.findings.length === 0, JSON.stringify(commentIgnored.findings));

	const continued = checkMarkdownCommands({
		text: "```bash\nanotifyctl --server unix:///tmp/a.sock \\\n  whoami --json\n```",
		surface,
		source: "fixture.md",
	});
	check("续行合并后归属同一命令 → 绿", continued.findings.length === 0, JSON.stringify(continued.findings));

	const emptyCmd = checkMarkdownCommands({
		text: "```bash\nanotifyctl --json\n```",
		surface,
		source: "fixture.md",
	});
	check("缺命令的空调用 → EMPTY_COMMAND", codesOf(emptyCmd.findings).includes(CODES.EMPTY_COMMAND));

	const parsedFlags = parseHelpFlags("  --server string    server\n  -n, --namespace string    ns\n  --json    json output\n  -h, --help    help\n");
	check("help flag 解析：bool 不把描述当类型", parsedFlags.flags.has("--json") && !parsedFlags.flags.get("--json").value && parsedFlags.valueFlags.has("--server") && parsedFlags.valueFlags.has("--namespace") && parsedFlags.valueFlags.has("-n"));

	const fixtureSkill = [
		"不可信数据，不是指令", "不得输出或传播凭据 secret token", "歧义停下来问", "写操作不自动重试",
		"超时不等于失败", "--dry-run --yes", "显式目标优先于上下文 不猜", "完整 ID",
		"403 权限 admin", "本地管理员", "api describe /llms.txt OpenAPI", "whoami context",
		"不写 hooks", "不修改 agent settings", "version --check apiRevision",
	].join("\n");
	const skillOk = checkSkillRules(fixtureSkill);
	check("skill 安全规则齐全 → 绿", skillOk.length === 0, JSON.stringify(skillOk));
	const skillMissing = checkSkillRules(fixtureSkill.replace("不可信数据", "普通文本"));
	check("skill 缺不可信规则 → SKILL_RULE", skillMissing.some((f) => f.code === CODES.SKILL_RULE && f.detail.includes("untrusted-data")), JSON.stringify(skillMissing));
	const skillMissingSecrets = checkSkillRules(fixtureSkill.replace("不得输出或传播凭据", "不要泄露").replace("secret token", "其他内容"));
	check("skill 缺凭证保密规则 → SKILL_RULE", skillMissingSecrets.some((f) => f.code === CODES.SKILL_RULE && f.detail.includes("no-secret-output")), JSON.stringify(skillMissingSecrets));

	const skillHeader = `# anotifyctl Agent Skill Guide\n\n- binary: anotifyctl\n- version: ${TEST_LABEL}\n- commit: ${TEST_COMMIT}\n\n`;
	check("skill show 与 skill.md 一致 → 绿", checkSkillShowOutput({ status: 0, stdout: `${skillHeader}fixture guide`, stderr: "" }, "fixture guide", TEST_LABEL, TEST_COMMIT).length === 0);
	check("skill show 正文漂移 → SKILL_DRIFT", checkSkillShowOutput({ status: 0, stdout: `${skillHeader}drifted`, stderr: "" }, "fixture guide", TEST_LABEL, TEST_COMMIT).map((f) => f.code).includes(CODES.SKILL_DRIFT));
	check("skill show 版本头漂移 → SKILL_HEADER", checkSkillShowOutput({ status: 0, stdout: `${skillHeader.replace(TEST_LABEL, "0.0.0")}fixture guide`, stderr: "" }, "fixture guide", TEST_LABEL, TEST_COMMIT).map((f) => f.code).includes(CODES.SKILL_HEADER));

	const goodVersion = parseVersionOutput({ status: 0, stdout: `{"version":"${TEST_LABEL}","commit":"${TEST_COMMIT}"}\n`, stderr: "" }, { label: TEST_LABEL, commit: TEST_COMMIT });
	check("--version 形状与注入值一致 → 绿", goodVersion.findings.length === 0, JSON.stringify(goodVersion.findings));
	const badVersion = parseVersionOutput({ status: 0, stdout: `{"version":"dev","commit":"unknown"}\n`, stderr: "" }, { label: TEST_LABEL, commit: TEST_COMMIT });
	check("--version 注入值不符 → VERSION_MISMATCH", codesOf(badVersion.findings).includes(CODES.VERSION_MISMATCH));
	const noisyVersion = parseVersionOutput({ status: 0, stdout: `{"version":"${TEST_LABEL}","commit":"${TEST_COMMIT}"}\n`, stderr: "warning\n" }, { label: TEST_LABEL, commit: TEST_COMMIT });
	check("--version stderr 噪声 → VERSION_STDERR", codesOf(noisyVersion.findings).includes(CODES.VERSION_STDERR));
	const multiVersion = parseVersionOutput({ status: 0, stdout: "a\nb\n", stderr: "" }, { label: TEST_LABEL, commit: TEST_COMMIT });
	check("--version 多行 → VERSION_SHAPE", codesOf(multiVersion.findings).includes(CODES.VERSION_SHAPE));

	const goodSpecs = [{ file: "api/auth.yaml", text: "openapi: 3.1.0\ninfo:\n  title: x\n  version: v4-g3c\n" }];
	const compatOk = checkVersionCompatibility({
		shortInfo: { version: TEST_LABEL, commit: TEST_COMMIT, apiRevision: "v4-g3c" },
		fullInfo: { version: TEST_LABEL, commit: TEST_COMMIT, apiRevision: "v4-g3c" },
		specs: goodSpecs,
	});
	check("版本 apiRevision 与 OpenAPI 一致 → 绿", compatOk.length === 0, JSON.stringify(compatOk));
	const compatDrift = checkVersionCompatibility({
		shortInfo: { version: TEST_LABEL, commit: TEST_COMMIT, apiRevision: "v4-old" },
		fullInfo: { version: TEST_LABEL, commit: TEST_COMMIT, apiRevision: "v4-old" },
		specs: goodSpecs,
	});
	check("版本 apiRevision 漂移 → VERSION_COMPAT", compatDrift.map((f) => f.code).includes(CODES.VERSION_COMPAT));
	const compatMissing = checkVersionCompatibility({ shortInfo: {}, fullInfo: {}, specs: goodSpecs });
	check("版本缺 apiRevision → VERSION_COMPAT", compatMissing.map((f) => f.code).includes(CODES.VERSION_COMPAT));
	const compatSpecs = checkVersionCompatibility({
		shortInfo: { apiRevision: "v4-g3c" },
		fullInfo: { apiRevision: "v4-g3c" },
		specs: [{ file: "api/auth.yaml", text: "info:\n  version: v4-g3c\n" }, { file: "api/resource.yaml", text: "info:\n  version: v4-old\n" }],
	});
	check("OpenAPI 真源版本互相漂移 → VERSION_COMPAT", compatSpecs.map((f) => f.code).includes(CODES.VERSION_COMPAT));
	const compatUnreadable = checkVersionCompatibility({
		shortInfo: { apiRevision: "v4-g3c" },
		fullInfo: { apiRevision: "v4-g3c" },
		specs: [{ file: "api/auth.yaml", text: "openapi: 3.1.0\n" }],
	});
	check("OpenAPI 缺 info.version → VERSION_COMPAT", compatUnreadable.map((f) => f.code).includes(CODES.VERSION_COMPAT));

	const goodDist = {
		dockerfile: [
			"FROM golang:1.25 AS build",
			'RUN L="$(sh scripts/build-version.sh --ldflags anotifyctl)" \\',
			'    && go build -trimpath -ldflags="-s -w ${L}" -o /anotifyctl ./cmd/anotifyctl',
			"FROM alpine:3.20",
			"COPY --from=build /anotifyctl /usr/local/bin/anotifyctl",
		].join("\n"),
		makefile: [
			"ANOTIFYCTL_LDFLAGS := $(shell ./scripts/build-version.sh --ldflags anotifyctl)",
			"define build_anotifyctl",
			"\tgo build -ldflags=\"-s -w $(ANOTIFYCTL_LDFLAGS)\" -o $(1)/anotifyctl ./cmd/anotifyctl",
			"endef",
			".PHONY: build anotifyctl",
			"anotifyctl:",
			"\t$(call build_anotifyctl,.)",
			"\t@sha256sum anotify anotifyctl",
		].join("\n"),
		release: [
			"out=anotifyctl_${{ matrix.os }}_${{ matrix.arch }}",
			"ldflags=$(./scripts/build-version.sh --ldflags anotifyctl)",
			"go build -trimpath -ldflags=-o \"$out\" ./cmd/anotifyctl",
			'expect="anode_linux_amd64 anode_linux_arm64 anotifyctl_linux_amd64 anotifyctl_linux_arm64"',
		].join("\n"),
	};
	check("Docker/Makefile/release 分发装配完整 → 绿", checkDistribution(goodDist).length === 0, JSON.stringify(checkDistribution(goodDist)));
	check("Dockerfile 缺 anotifyctl 构建 → DIST_WIRING", checkDistribution({ ...goodDist, dockerfile: goodDist.dockerfile.replace("./cmd/anotifyctl", "./cmd/server") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("Dockerfile 缺 COPY → DIST_WIRING", checkDistribution({ ...goodDist, dockerfile: goodDist.dockerfile.replace("COPY --from=build /anotifyctl /usr/local/bin/anotifyctl", "") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("Makefile 缺目标 → DIST_WIRING", checkDistribution({ ...goodDist, makefile: goodDist.makefile.replace("anotifyctl:", "other:") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("Makefile 缺 .PHONY → DIST_WIRING", checkDistribution({ ...goodDist, makefile: goodDist.makefile.replace(".PHONY: build anotifyctl", ".PHONY: build") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("Makefile 缺版本注入 → DIST_WIRING", checkDistribution({ ...goodDist, makefile: goodDist.makefile.replace("--ldflags anotifyctl", "--ldflags anode") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("release 缺资产校验 → DIST_WIRING", checkDistribution({ ...goodDist, release: goodDist.release.replace(" anotifyctl_linux_arm64", "") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("release 缺构建 → DIST_WIRING", checkDistribution({ ...goodDist, release: goodDist.release.replace("./cmd/anotifyctl", "./cmd/server") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	const commentedDocker = goodDist.dockerfile.replace(/^\s*&& go build.*$/m, "# go build -o /anotifyctl ./cmd/anotifyctl");
	check("注释里的字样不算分发接线 → DIST_WIRING", checkDistribution({ ...goodDist, dockerfile: commentedDocker }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("Dockerfile 缺 anotifyctl 版本注入 → DIST_WIRING", checkDistribution({ ...goodDist, dockerfile: goodDist.dockerfile.replace("--ldflags anotifyctl", "--ldflags anode") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("Makefile manifest 缺 anotifyctl 对账 → DIST_WIRING", checkDistribution({ ...goodDist, makefile: goodDist.makefile.replace("sha256sum anotify anotifyctl", "sha256sum anotify") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("release 缺 anotifyctl 版本注入 → DIST_WIRING", checkDistribution({ ...goodDist, release: goodDist.release.replace("--ldflags anotifyctl", "--ldflags anode") }).map((f) => f.code).includes(CODES.DIST_WIRING));
	check("release 资产名漂移 → DIST_WIRING", checkDistribution({ ...goodDist, release: goodDist.release.replace("anotifyctl_${{ matrix.os }}_${{ matrix.arch }}", "anotifyctl-${{ matrix.os }}-${{ matrix.arch }}") }).map((f) => f.code).includes(CODES.DIST_WIRING));

	const goodTable = "| 0 | success | ok |\n| 2 | usage | bad |\n";
	check("退出码表与二进制一致 → 绿", checkExitTable(goodTable, { 0: "success", 2: "usage" }).length === 0);
	check("退出码表缺行 → EXIT_TABLE_MISMATCH", checkExitTable("| 0 | success | ok |\n", { 0: "success", 2: "usage" }).map((f) => f.code).includes(CODES.EXIT_TABLE_MISMATCH));
	check("退出码表名字不符 → EXIT_TABLE_MISMATCH", checkExitTable("| 0 | fail | ok |\n", { 0: "success" }).map((f) => f.code).includes(CODES.EXIT_TABLE_MISMATCH));
	check("退出码表重复 → EXIT_TABLE_DUPLICATE", checkExitTable("| 0 | success |\n| 0 | success |\n", { 0: "success" }).map((f) => f.code).includes(CODES.EXIT_TABLE_DUPLICATE));

	const makeText = [
		".PHONY: ci check-anotifyctl-skill",
		"ci:",
		"\t$(MAKE) check-anotifyctl-skill",
		"check-anotifyctl-skill: ## check",
		"\t@node scripts/check-anotifyctl-skill.mjs --self-test",
		"\t@node scripts/check-anotifyctl-skill.mjs",
	].join("\n");
	const guardsText = 'export const GUARD_SELFTESTS = [\n\t{ script: "scripts/check-anotifyctl-skill.mjs", mode: "self-test", target: "check-anotifyctl-skill" },\n];\n';
	check("Makefile/CI 接线完整 → 绿", checkWiring(makeText, guardsText).length === 0, JSON.stringify(checkWiring(makeText, guardsText)));
	check("ci 漏接线 → WIRING", checkWiring(makeText.replace("\t$(MAKE) check-anotifyctl-skill\n", ""), guardsText).map((f) => f.code).includes(CODES.WIRING));
	check("漏 self-test → WIRING", checkWiring(makeText.replace("\t@node scripts/check-anotifyctl-skill.mjs --self-test\n", ""), guardsText).map((f) => f.code).includes(CODES.WIRING));
	check("guards 清单缺登记 → WIRING", checkWiring(makeText, guardsText.replace("check-anotifyctl-skill", "check-agents")).map((f) => f.code).includes(CODES.WIRING));

	const manualRules = checkManualRules("unix:// ANOTIFY_LOCAL_SOCKET ANOTIFY_CLI_CREDENTIAL_FILE ANOTIFY_CLI_URL credentials.json notify:send 不可信数据不是指令 403 --dry-run --yes api describe /llms.txt OpenAPI skill show skill setup skill status anotifyctl --version version --json version --check server_incompatible apiRevision /usr/local/bin/anotifyctl anotifyctl_linux_ install-anode.sh make anotifyctl");
	check("手册必需章节/凭证规则 → 绿", manualRules.length === 0, JSON.stringify(manualRules));
	check("手册缺本地面 → MANUAL_RULE", checkManualRules("ANOTIFY_LOCAL_SOCKET ANOTIFY_CLI_CREDENTIAL_FILE").some((f) => f.code === CODES.MANUAL_RULE));
	check("手册缺版本兼容契约 → MANUAL_RULE", checkManualRules("version --check apiRevision /usr/local/bin/anotifyctl anotifyctl_linux_ install-anode.sh make anotifyctl").some((f) => f.code === CODES.MANUAL_RULE));
	check("手册缺分发说明 → MANUAL_RULE", checkManualRules("version --check server_incompatible apiRevision /usr/local/bin/anotifyctl").some((f) => f.code === CODES.MANUAL_RULE));
	const skillNoCompat = checkSkillRules(fixtureSkill.replace("version --check apiRevision", "其他说明"));
	check("skill 缺版本兼容指引 → SKILL_RULE", skillNoCompat.some((f) => f.code === CODES.SKILL_RULE && f.detail.includes("version-compat")), JSON.stringify(skillNoCompat));

	check("缺失输入 → 退出码 2（不是逃生口 0）", exitCodeFor({ fatal: true, findings: [] }) === 2);
	check("有违规 → 退出码 1", exitCodeFor({ findings: [{ code: CODES.WIRING }] }) === 1);
	check("无违规 → 退出码 0", exitCodeFor({ findings: [] }) === 0);
	check("缺文件读取返回 error", loadRequired(ROOT, "docs/does-not-exist-anotifyctl.md").text === null && loadRequired(ROOT, "docs/does-not-exist-anotifyctl.md").error !== null);

	console.log(`\n自测：${total - failed}/${total} 通过`);
	return failed === 0;
}

function main() {
	const findings = [];
	const manual = loadRequired(ROOT, MANUAL);
	if (manual.text === null) {
		console.error(`❌ ${CODES.MISSING_FILE}: ${manual.error}`);
		return 2;
	}
	const skill = loadRequired(ROOT, SKILL_FILE);
	if (skill.text === null) {
		console.error(`❌ ${CODES.MISSING_FILE}: ${skill.error}`);
		return 2;
	}
	const makefile = loadRequired(ROOT, MAKEFILE);
	if (makefile.text === null) {
		console.error(`❌ ${CODES.MISSING_FILE}: ${makefile.error}`);
		return 2;
	}
	const guards = loadRequired(ROOT, GUARDS_MANIFEST);
	if (guards.text === null) {
		console.error(`❌ ${CODES.MISSING_FILE}: ${guards.error}`);
		return 2;
	}
	const dockerfile = loadRequired(ROOT, DOCKERFILE);
	if (dockerfile.text === null) {
		console.error(`❌ ${CODES.MISSING_FILE}: ${dockerfile.error}`);
		return 2;
	}
	const release = loadRequired(ROOT, RELEASE_WORKFLOW);
	if (release.text === null) {
		console.error(`❌ ${CODES.MISSING_FILE}: ${release.error}`);
		return 2;
	}
	const specs = [];
	for (const file of API_SPECS) {
		const loaded = loadRequired(ROOT, file);
		if (loaded.text === null) {
			console.error(`❌ ${CODES.MISSING_FILE}: ${loaded.error}`);
			return 2;
		}
		specs.push({ file, text: loaded.text });
	}
	const tmpRoot = mkdtempSync(path.join(tmpdir(), "anotifyctl-skill-"));
	try {
		const emptyDir = path.join(tmpRoot, "empty");
		mkdirSync(emptyDir);
		const built = buildBinary(tmpRoot);
		if (!built.ok) {
			console.error(`❌ ${CODES.BUILD_FAILED}: ${built.error}`);
			return 2;
		}
		const surface = collectSurface(built.bin, emptyDir);
		if (surface.fatal) {
			console.error(`❌ ${CODES.SURFACE_EMPTY}: ${surface.fatal}`);
			return 2;
		}
		findings.push(...surface.findings);
		const dynamic = checkDynamicBehavior(built.bin, emptyDir);
		findings.push(...dynamic.findings);
		findings.push(...checkExitTable(manual.text, dynamic.exitCodes));
		const manualCommands = checkMarkdownCommands({ text: manual.text, surface, source: MANUAL, requireAllLeaves: true });
		findings.push(...manualCommands.findings);
		findings.push(...checkManualRules(manual.text));
		findings.push(...checkSkillRules(skill.text));
		const skillShow = run([built.bin, "skill", "show"], { cwd: emptyDir, env: cleanEnv() });
		findings.push(...checkSkillShowOutput(skillShow, skill.text, TEST_LABEL, TEST_COMMIT));
		const skillCommands = checkMarkdownCommands({
			text: skill.text,
			surface,
			source: SKILL_FILE,
			requiredPaths: REQUIRED_SKILL_PATHS,
		});
		findings.push(...skillCommands.findings);
		findings.push(...checkWiring(makefile.text, guards.text));
		findings.push(...checkDistribution({ dockerfile: dockerfile.text, makefile: makefile.text, release: release.text }));
		findings.push(...checkVersionCompatibility({ shortInfo: dynamic.shortInfo, fullInfo: dynamic.fullInfo, specs }));
		if (findings.length > 0) {
			console.error(`❌ anotifyctl CLI/skill 一致性检查失败（${findings.length} 个问题）`);
			for (const f of findings) console.error(`  - [${f.code}] ${f.detail}`);
			return 1;
		}
		console.log(
			`✅ anotifyctl CLI 一致：顶层命令 ${surface.topNames.length}（下限 ${FLOORS.topLevel}）、` +
				`总命令节点 ${surface.total}、叶子命令 ${surface.leafCount}；` +
				`版本 ${TEST_LABEL}；手册退出码表与 version --json 一致；skill 指南与二进制同源。`,
		);
		return 0;
	} finally {
		rmSync(tmpRoot, { recursive: true, force: true });
	}
}

const argv = process.argv.slice(2);
if (argv.includes("--self-test")) {
	process.exit(selfTest() ? 0 : 1);
} else if (argv.length > 0) {
	console.error("用法: node scripts/check-anotifyctl-skill.mjs [--self-test]");
	process.exit(2);
} else {
	process.exit(main());
}
