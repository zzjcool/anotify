#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { countLines, langOf, ROOT, SOURCE_EXCLUDE, SOURCE_EXTS } from "./check-comment-density.mjs";
import { runsAsMain } from "./lib/direct-run.mjs";

const CODES = { PR_COMMENTS_ADDED: "PR_COMMENTS_ADDED" };
const ANCHOR_LINE = /(^|[\s*/])@(guard|decision|count)\b/;
const PACKAGE_DOC_LINE = /^\/\/ Package (\w+)(?:$| )/;
const GUARD_SCRIPT = /^scripts\/check-[^/]+\.mjs$/;
const MAX_HINTS = 6;

const git = (args, cwd) => execFileSync("git", args, { cwd, encoding: "utf8", maxBuffer: 64 * 1024 * 1024, stdio: ["ignore", "pipe", "pipe"] });

const SHEBANG_LINE = /^\s*#!/;

function stripAnchors(text) {
	return text
		.split("\n")
		.filter((line) => !ANCHOR_LINE.test(line) && !SHEBANG_LINE.test(line))
		.join("\n");
}

const BUILD_CONSTRAINT_LINE = /^\s*\/\/\s*(go:build|\+build)\b/;

function stripNewFilePreamble(text) {
	const lines = text.split("\n");
	let i = 0;
	while (i < lines.length && (BUILD_CONSTRAINT_LINE.test(lines[i]) || lines[i].trim() === "")) i++;
	const doc = (lines[i] ?? "").match(PACKAGE_DOC_LINE);
	const pkg = (lines[i + 1] ?? "").match(/^package (\w+)\s*$/);
	const drop = new Set();
	for (let j = 0; j < i; j++) if (BUILD_CONSTRAINT_LINE.test(lines[j])) drop.add(j);
	if (doc && pkg && doc[1] === pkg[1]) drop.add(i);
	return lines.filter((_, idx) => !drop.has(idx)).join("\n");
}

function counts(text, file) {
	const lang = langOf(file);
	if (!lang) return null;
	const c = countLines(stripAnchors(text), lang);
	return { doc: c.doc, impl: c.impl };
}

function baseText(cwd, ref, file) {
	try {
		return git(["show", `${ref}:${file}`], cwd);
	} catch {
		return null;
	}
}

function changedFiles(cwd, ref) {
	const raw = git(["diff", "--name-status", "-z", "-M", ref], cwd).split("\0");
	const out = [];
	for (let i = 0; i < raw.length; ) {
		const status = raw[i++];
		if (!status) break;
		if (status.startsWith("R") || status.startsWith("C")) {
			out.push({ status: status[0], from: raw[i++], to: raw[i++] });
			continue;
		}
		out.push({ status: status[0], from: raw[i], to: raw[i] });
		i++;
	}
	for (const f of git(["ls-files", "-z", "--others", "--exclude-standard"], cwd).split("\0").filter(Boolean)) {
		out.push({ status: "A", from: f, to: f });
	}
	return out;
}

function isCounted(file) {
	return SOURCE_EXTS.includes(path.extname(file)) && !SOURCE_EXCLUDE.some((p) => file.startsWith(p));
}

function ciBase(cwd) {
	const evPath = process.env.GITHUB_EVENT_PATH;
	if (!evPath) return null;
	const ev = JSON.parse(readFileSync(evPath, "utf8"));
	const sha = ev?.pull_request?.base?.sha;
	if (!sha) return null;
	try {
		git(["cat-file", "-e", `${sha}^{commit}`], cwd);
	} catch {
		git(["fetch", "--no-tags", "--depth=1", "origin", sha], cwd);
	}
	return sha;
}

function resolveBase(cwd, ref) {
	for (const cand of [ref, "HEAD~1"]) {
		try {
			return git(["merge-base", cand, "HEAD"], cwd).trim();
		} catch {}
	}
	throw new Error(`算不出基准（试过 ${ref} / HEAD~1）：浅克隆时给 checkout 加 fetch-depth: 0，或用 --base 显式给`);
}

export function checkRun(cwd, baseRef) {
	return runAgainst(cwd, resolveBase(cwd, baseRef));
}

export function runAgainst(cwd, base) {
	const violations = [];
	for (const entry of changedFiles(cwd, base)) {
		const { status, from, to } = entry;
		if (status === "D") continue;
		if (!isCounted(to)) continue;
		if (status === "A" && GUARD_SCRIPT.test(to)) continue;
		const headText = (() => {
			try {
				return readFileSync(path.join(cwd, to), "utf8");
			} catch {
				return null;
			}
		})();
		if (headText === null) continue;
		const head = counts(status === "A" && path.extname(to) === ".go" ? stripNewFilePreamble(headText) : headText, to);
		if (!head) continue;
		let delta = head;
		if (status !== "A") {
			const before = baseText(cwd, base, from);
			const prev = before === null ? null : counts(before, from);
			if (prev) delta = { doc: head.doc - prev.doc, impl: head.impl - prev.impl };
		}
		if (delta.doc > 0 || delta.impl > 0) violations.push({ file: to, status, ...delta });
	}
	return { base, violations };
}

function hints(cwd, base, file) {
	try {
		return git(["diff", "-U0", base, "--", file], cwd)
			.split("\n")
			.filter((l) => /^\+\s*(\/\/|\/\*|\*|#)/.test(l) && !l.startsWith("+++"))
			.slice(0, MAX_HINTS);
	} catch {
		return [];
	}
}

export function selfTest() {
	let failed = 0;
	const check = (name, cond, detail = "") => {
		if (cond) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
		}
	};
	const repo = mkdtempSync(path.join(tmpdir(), "pr-comments-"));
	const commit = (msg) => {
		git(["add", "-A"], repo);
		git(["-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", msg], repo);
	};
	{
		git(["init", "-q", "-b", "base"], repo);
		writeFileSync(path.join(repo, "a.go"), "package a\n\n// 旧注释\nvar A = 1\n");
		commit("base");
		git(["checkout", "-q", "-b", "feat"], repo);

		writeFileSync(path.join(repo, "a.go"), "package a\n\n// 旧注释\n// 新注释\nvar A = 1\n");
		commit("add comment");
		check("① 新增一行注释 → 判红", checkRun(repo, "base").violations.length === 1);

		writeFileSync(path.join(repo, "a.go"), "package a\n\nvar A = 1\n");
		commit("delete comments");
		check("② 净减注释 → 放行", checkRun(repo, "base").violations.length === 0);

		writeFileSync(path.join(repo, "b.go"), "package a\n\n// 新文件里的注释\nvar B = 2\n");
		commit("new file with comment");
		check("③ 新文件带注释 → 判红（不是「新文件免费」）", checkRun(repo, "base").violations.length === 1);

		writeFileSync(path.join(repo, "b.go"), "package a\n\n/** doc 也拦 */\nvar B = 2\n");
		commit("doc comment");
		check("④ doc 注释同样拦", checkRun(repo, "base").violations.length === 1);

		writeFileSync(path.join(repo, "b.go"), "package a\n\n// @guard scripts/x.mjs#CODE\nvar B = 2\n");
		commit("anchor line");
		check("⑤ 锚点行（@guard/@decision/@count）不算新增注释", checkRun(repo, "base").violations.length === 0);

		writeFileSync(path.join(repo, "b.go"), "// Package a 是自测用的包。\npackage a\n\nvar B = 2\n");
		commit("single package doc line");
		check("⑨ 新文件第 1 行单行包注释 → 放行（新包绕不开 go list 的包注释要求）", checkRun(repo, "base").violations.length === 0);

		writeFileSync(path.join(repo, "b.go"), "// Package a 是自测用的包。\n// 第二行描述。\npackage a\n\nvar B = 2\n");
		commit("two-line package doc");
		check("⑩ 新文件包注释第二行 → 判红（只免那 1 行）", checkRun(repo, "base").violations.length === 1);

		writeFileSync(path.join(repo, "b.go"), "// Package other 是自测用的包。\npackage a\n\nvar B = 2\n");
		commit("mismatched package doc");
		check("⑪ 包注释名与 package 子句不一致 → 判红", checkRun(repo, "base").violations.length === 1);

		writeFileSync(path.join(repo, "b.go"), "// Package a 是自测用的包。\n\npackage a\n\nvar B = 2\n");
		commit("detached package doc");
		check("⑫ 包注释与 package 子句隔空行（go doc 看不见）→ 判红", checkRun(repo, "base").violations.length === 1);

		writeFileSync(path.join(repo, "b.go"), "// Package a 是自测用的包。\npackage a\n\nvar B = 2\n");
		commit("back to single package doc line");

		writeFileSync(path.join(repo, "b.go"), "//go:build linux\n\npackage a\n\nvar B = 2\n");
		commit("build constraint only");
		check("⑭ 新文件只有构建约束行 → 放行（//go:build 是编译器输入，不是注释）", checkRun(repo, "base").violations.length === 0);

		writeFileSync(path.join(repo, "b.go"), "//go:build linux\n\n// Package a 是自测用的包。\npackage a\n\nvar B = 2\n");
		commit("build constraint + package doc");
		check("⑮ 构建约束 + 单行包注释 → 放行", checkRun(repo, "base").violations.length === 0);

		writeFileSync(path.join(repo, "b.go"), "//go:build linux\n\n// Package a 是自测用的包。\n// 第二行描述。\npackage a\n\nvar B = 2\n");
		commit("build constraint + two-line package doc");
		check("⑯ 构建约束不免第二行包注释 → 判红", checkRun(repo, "base").violations.length === 1);

		writeFileSync(path.join(repo, "b.go"), "//go:build linux\n\npackage a\n\n// 解释性注释\nvar B = 2\n");
		commit("build constraint + body comment");
		check("⑰ 构建约束不是解释性注释的免死金牌 → 判红", checkRun(repo, "base").violations.length === 1);

		writeFileSync(path.join(repo, "b.go"), "// Package a 是自测用的包。\npackage a\n\nvar B = 2\n");
		commit("back to single package doc line again");

		writeFileSync(path.join(repo, "a.go"), "// Package a 是自测用的包。\npackage a\n// 旧注释\nvar A = 1\n");
		commit("package doc in existing file");
		check("⑬ 已存在文件补包注释 → 判红（豁免只给新增文件）", checkRun(repo, "base").violations.length === 1);
		writeFileSync(path.join(repo, "a.go"), "package a\n\nvar A = 1\n");
		commit("restore");

		writeFileSync(path.join(repo, "c.go"), "package a\n\n// 未跟踪的新文件\nvar C = 3\n");
		check("⑥ 未提交（untracked）的新文件也数得见", checkRun(repo, "base").violations.length === 1);
		rmSync(path.join(repo, "c.go"), { force: true });

		writeFileSync(path.join(repo, "a.go"), "package a\n\n// 又一行\nvar A = 1\n");
		commit("add one more");
		check("⑦ 没有 origin/main（CI 浅克隆）时退回 HEAD~1，仍然判红", checkRun(repo, "origin/main").violations.length === 1);
		rmSync(repo, { recursive: true, force: true });
	}
	{
		const sh = mkdtempSync(path.join(tmpdir(), "pr-comments-sh-"));
		try {
			git(["init", "-q", "-b", "base"], sh);
			writeFileSync(path.join(sh, "keep.txt"), "keep\n");
			git(["add", "-A"], sh);
			git(["-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "base"], sh);
			git(["checkout", "-q", "-b", "feat"], sh);
			writeFileSync(path.join(sh, "s.sh"), "#!/bin/sh\nset -eu\n");
			git(["add", "-A"], sh);
			git(["-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "script"], sh);
			check("⑧ shebang 不是注释（新脚本的第一行不算新增注释）", checkRun(sh, "base").violations.length === 0);
		} finally {
			rmSync(sh, { recursive: true, force: true });
		}
	}
	{
		const yml = mkdtempSync(path.join(tmpdir(), "pr-comments-yml-"));
		try {
			git(["init", "-q", "-b", "base"], yml);
			writeFileSync(path.join(yml, "keep.txt"), "keep\n");
			git(["add", "-A"], yml);
			git(["-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "base"], yml);
			git(["checkout", "-q", "-b", "feat"], yml);
			writeFileSync(path.join(yml, "c.yaml"), "spec:\n  run:\n    files:\n      run.sh: |\n        #!/bin/sh\n        set -eu\n");
			git(["add", "-A"], yml);
			git(["-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "cap"], yml);
			check("⑧b 缩进 shebang 不是注释（yaml 内嵌脚本的解释器指令）", checkRun(yml, "base").violations.length === 0);
			writeFileSync(path.join(yml, "c.yaml"), "spec:\n  run:\n    files:\n      run.sh: |\n        #!/bin/sh\n        # 真注释\n        set -eu\n");
			git(["add", "-A"], yml);
			git(["-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "add comment"], yml);
			check("⑧c 同一文件里的真注释仍判红（豁免不放水）", checkRun(yml, "base").violations.length === 1);
		} finally {
			rmSync(yml, { recursive: true, force: true });
		}
	}
	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（新增/净减/新文件/doc/锚点/未跟踪/浅克隆/shebang + 新文件包注释 放行/多行/名不符/隔空行/已存在文件五态）");
	return 0;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-pr-comments.mjs              对 merge-base(origin/main)..HEAD 判「净新增注释 = 0」",
			"  node scripts/check-pr-comments.mjs --base <ref> 换基线（默认 origin/main，也可用 PR_BASE）",
			"  node scripts/check-pr-comments.mjs --root <dir> 换仓库根（默认本仓库）",
			"  node scripts/check-pr-comments.mjs --self-test  判据红/绿双侧自证",
			"退出码：0 没有净新增注释 / 1 有 / 2 用法错误",
		].join("\n"),
	);
}

function main() {
	const argv = process.argv.slice(2);
	let base = process.env.PR_BASE || "origin/main";
	let root = ROOT;
	for (let i = 0; i < argv.length; i++) {
		const a = argv[i];
		if (a === "--self-test") return selfTest();
		if (a === "--help" || a === "-h") return usage(), 0;
		if (a === "--base") base = argv[++i];
		else if (a === "--root") root = path.resolve(argv[++i]);
		else {
			console.error(`未知参数：${a}`);
			usage();
			return 2;
		}
	}
	if (process.env.GITHUB_EVENT_NAME === "push") {
		console.log("ℹ️  push 事件（提交已在 main 上）：差量门禁不适用，跳过");
		return 0;
	}
	let mergeBase = null;
	let violations;
	try {
		mergeBase = ciBase(root);
		if (mergeBase) violations = runAgainst(root, mergeBase).violations;
		else ({ base: mergeBase, violations } = checkRun(root, base));
	} catch (e) {
		console.error(`❌ 无法判定：${e.message}`);
		return 2;
	}
	if (!violations.length) {
		console.log(`✅ 净新增注释 0 行（基线 ${mergeBase.slice(0, 8)}）：AGENTS.md §3`);
		return 0;
	}
	console.error(`❌ [${CODES.PR_COMMENTS_ADDED}] 有 ${violations.length} 个文件净新增了注释（基线 ${mergeBase.slice(0, 8)}）—— 删掉它们：`);
	for (const v of violations) {
		console.error(`  · ${v.file}  doc +${v.doc} / impl +${v.impl}`);
		for (const h of hints(root, mergeBase, v.file)) console.error(`      ${h}`);
	}
	console.error("\n解释写进 commit message / PR body / docs；只有 @guard/@decision/@count 锚点行例外。");
	return 1;
}

if (runsAsMain(import.meta.url)) process.exit(main());
