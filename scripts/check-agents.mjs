#!/usr/bin/env node
/* Anotify · 模块约定（AGENTS.md）漂移检查
 *
 * 作用：防止「模块约定文档」与代码慢慢脱节。这类文件的失效方式很安静 ——
 * 代码挪了一行、函数改名，文档里的 `mux.go:421` 就指向了别的东西，
 * 而读它的人（尤其是子 agent）会把错的当成约定照做。本轮已真实发生过两次：
 *   ① 迁移块规则：`baselineLayout()` 硬校验单块，两份模块约定却给出相反结论；
 *   ② 根索引里指向 `internal/broker/`、`api/openapi.yaml`、workspace `.pi/agents/` 的悬空引用。
 *
 * 校验规则（任一失败即非零退出）：
 *   ① 根 `AGENTS.md` 的 §0 索引表：标「已写」的模块约定必须存在；标「待写」的必须**不**存在
 *      （后者防「文件写了但索引没更新」→ 没有子 agent 会去读它）。
 *   ② 根 `AGENTS.md` 里的本地 markdown 链接必须能解析（防悬空指路）。
 *   ②b 入口必读文档（根 `AGENTS.md` / `DEVELOPMENT.md` / `E2E_TESTING.md` / `docs/README.md` / README*）：
 *      `<file>.go:<行号>` 即红，只许 `path#Symbol`（符号须真在该文件里有 func/type/const/var 定义）；解析数归零判空转（#942）。
 *   ③ 每个模块 `AGENTS.md`（非根）：≤ 80 行、前 5 行内有 `as_of:`、所有 `path:line`
 *      引用必须落在真实文件的行范围内。
 *   ④ 迁移块号的散文副本（#941）：`schema.sql` 的最大块号必须等于 `migrate.go` 的 `headVersion`；
 *      三份规范性文档不得写死块号；带迁移上下文的「当前/现在/目前 是/到 N」全仓 markdown 都禁；
 *      其余 markdown 的块号引用必须真在 `schema.sql` 里。行内 `agents-ref-ignore` 照样豁免。
 *
 * 引用解析顺序：先按「该 AGENTS.md 所在目录」解析（模块约定惯例：写 `mux.go:69`），
 * 再按仓库根解析（写全路径的）。两处都不存在才算悬空。
 *
 * 转义：某一行确实要举例一个不存在的路径时，在该行加 `agents-ref-ignore` 标记。
 *
 * 用法：
 *   node scripts/check-agents.mjs              # 检查本仓库
 *   node scripts/check-agents.mjs --self-test  # 跑脚本自身的红/绿自测（临时目录 fixture）
 *   node scripts/check-agents.mjs --root=<dir> # 检查指定目录（测试/复用）
 */
import { existsSync, readFileSync, readdirSync, mkdirSync, writeFileSync, rmSync } from "node:fs";
import { join, dirname, resolve, relative, sep } from "node:path";

const MAX_MODULE_LINES = 80;
const DOC_BUDGET_PATH = ".anotify/doc-budget.json";
const CONTEXT_PATH = "docs/agent-context.md";
const CONTEXT_MAX_BYTES = 8192;
const DOC_SURFACE_CODES = {
	PATH_MISSING: "doc-path-missing",
	PATH_FLOOR: "doc-path-floor",
	BUDGET_MISSING: "doc-budget-missing",
	BUDGET_UNLISTED: "doc-budget-unlisted",
	BUDGET_EXCEEDED: "doc-budget-exceeded",
	BUDGET_HARD: "doc-budget-hard",
	BUDGET_STALE: "doc-budget-stale",
	CONTEXT_ABSENT: "doc-context-absent",
	CONTEXT_STALE: "doc-context-stale",
	CONTEXT_OVERSIZE: "doc-context-oversize",
	CONTEXT_AREA: "doc-context-area-missing",
};
const SKIP_DIRS = new Set([
	".git", "node_modules", ".pi-subagents", ".e2e-bin", ".tmp", "perf-b5",
	"web", // 生成物，可能带第三方 AGENTS.md
]);

// 只认「有扩展名的文件:行号」，避免把 `http://x:8080` 之类当引用。
const REF_RE = /([A-Za-z0-9_][A-Za-z0-9_./-]*\.(?:go|sql|md|mjs|js|py|yaml|yml|sh|html|css|json)):(\d+)/g;
const LINK_RE = /\[[^\]]*\]\(([^)\s]+)\)/g;

const ENTRY_DOCS = [
	"AGENTS.md",
	"DEVELOPMENT.md",
	"E2E_TESTING.md",
	"docs/README.md",
	"README.md",
	"README.en.md",
];
const ENTRY_SYMBOL_MIN = 1;
const DOC_ANCHOR_CODES = {
	LINE_ANCHOR: "doc-line-anchor",
	SYMBOL_UNRESOLVED: "doc-symbol-unresolved",
	ANCHOR_FLOOR: "doc-anchor-floor",
};
const GO_LINE_ANCHOR_RE = /([A-Za-z0-9_][A-Za-z0-9_./-]*\.go):(\d+)/g;
const GO_SYMBOL_REF_RE = /([A-Za-z0-9_][A-Za-z0-9_./-]*\.go)#([A-Za-z0-9_.()*]+)/g;

function symbolName(ref) {
	const parts = ref.split(/[^A-Za-z0-9_]+/).filter(Boolean);
	return parts[parts.length - 1] ?? "";
}

function symbolDefined(src, name) {
	if (!name) return false;
	const n = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
	const topLevel = [
		new RegExp(`^\\s*func\\s+(?:\\([^)\\n]*\\)\\s*)?${n}\\s*[\\[(]`, "m"),
		new RegExp(`^\\s*(?:type|const|var)\\s+${n}\\b`, "m"),
	];
	if (topLevel.some((re) => re.test(src))) return true;
	let inGroup = false;
	for (const line of src.split("\n")) {
		const text = line.trim();
		if (!inGroup) {
			inGroup = /^(?:type|const|var)\s*\(/.test(text);
			continue;
		}
		if (text.startsWith(")")) {
			inGroup = false;
			continue;
		}
		if (!text || text.startsWith("//")) continue;
		const names = text
			.replace(/\/\/.*$/, "")
			.split("=")[0]
			.split(",")
			.map((s) => s.trim().split(/\s+/)[0]);
		if (names.includes(name)) return true;
	}
	return false;
}
const MIGRATION_BLOCK_RE = /^-- \+migration (\d+)/gm;
const MIGRATION_MENTION_RE = /\+migration\s+(\d+)/g;
const MIGRATION_CLAIM_RE =
	/(?:迁移|migration|baseline|schema\.sql|增量块|块数)[^。，\n]{0,12}(?:当前|目前|现在)(?:到|是)\s*\d+/i;
const NORMATIVE_DOCS = ["AGENTS.md", "DEVELOPMENT.md", "internal/store/AGENTS.md"];

function stripUrls(line) {
	return line.replace(/https?:\/\/\S+/g, "");
}

function walkAgents(dir, out = []) {
	for (const name of readdirSync(dir, { withFileTypes: true })) {
		if (name.isDirectory()) {
			if (SKIP_DIRS.has(name.name)) continue;
			walkAgents(join(dir, name.name), out);
		} else if (name.name === "AGENTS.md") {
			out.push(join(dir, name.name));
		}
	}
	return out;
}

function docPathToken(token, tops) {
	if (!/^[A-Za-z0-9_.-]+(?:\/[A-Za-z0-9_.-]+)+\/?$/.test(token)) return null;
	if (token.includes("*") || token.includes("<") || token.includes("{")) return null;
	const parts = token.replace(/\/$/, "").split("/");
	if (!tops.has(parts[0])) return null;
	const hasExt = /\.(?:go|md|mjs|js|py|ya?ml|sh|html|css|json|sql|svg|png|txt|lock)$/.test(token);
	if (!hasExt && parts.slice(1).some((p) => p.includes("."))) return null;
	return token.replace(/\/$/, "");
}

function topLevelNames(root) {
	try {
		return new Set(readdirSync(root, { withFileTypes: true }).filter((e) => e.isDirectory() && !e.name.startsWith(".")).map((e) => e.name));
	} catch {
		return new Set();
	}
}

function docSurfaceFiles(root, entryDocs, moduleFiles) {
	const set = new Set(entryDocs);
	for (const f of moduleFiles) set.add(f);
	const lintGuards = join(root, "docs/lint-guards.md");
	if (existsSync(lintGuards)) set.add(lintGuards);
	const ctx = join(root, CONTEXT_PATH);
	if (existsSync(ctx)) set.add(ctx);
	return [...set].sort();
}

function checkProsePaths(root, files, { report, fail }) {
	const tops = topLevelNames(root);
	let tokens = 0;
	for (const file of files) {
		const rel = relative(root, file).split(sep).join("/");
		readFileSync(file, "utf8")
			.split("\n")
			.forEach((line, i) => {
				if (line.includes("agents-ref-ignore")) return;
				for (const m of line.matchAll(/`([^`\n]+)`/g)) {
					const token = docPathToken(m[1].trim(), tops);
					if (!token) continue;
					tokens++;
					if (existsSync(resolve(root, token)) || existsSync(resolve(dirname(file), token))) continue;
					fail(`${rel}:${i + 1} 路径 ${token} 不存在 —— 指路悬空，子 agent 会照做`, DOC_SURFACE_CODES.PATH_MISSING);
				}
			});
	}
	if (tokens === 0) fail("入口文档里一条仓库路径都没解析到 —— 判据空转", DOC_SURFACE_CODES.PATH_FLOOR);
	else if (!report.some((l) => l.includes(`（${DOC_SURFACE_CODES.PATH_MISSING}）`)))
		report.push(`✅ 入口文档散文路径：${tokens} 处全部落在真实目录/文件上`);
}

function measureBudget(root, files) {
	const sizes = {};
	for (const file of files) sizes[relative(root, file).split(sep).join("/")] = Buffer.byteLength(readFileSync(file, "utf8"), "utf8");
	return sizes;
}

function evaluateDocBudget(root, files, { report, fail }) {
	const rel = DOC_BUDGET_PATH;
	const full = join(root, rel);
	const sizes = measureBudget(root, files);
	if (!existsSync(full)) {
		fail(`缺少 ${rel} —— 入口必读面没有字节上限，文档可以无声长胖`, DOC_SURFACE_CODES.BUDGET_MISSING);
		return sizes;
	}
	let cfg;
	try {
		cfg = JSON.parse(readFileSync(full, "utf8"));
	} catch (err) {
		fail(`${rel} 解析失败：${err.message}`, DOC_SURFACE_CODES.BUDGET_MISSING);
		return sizes;
	}
	const budgets = cfg?.budgets ?? {};
	const hard = cfg?.hard ?? {};
	const targets = cfg?.targets ?? {};
	const before = report.length;
	for (const [file, size] of Object.entries(sizes)) {
		const cap = file === "AGENTS.md" ? hard.root : /AGENTS\.md$/.test(file) ? hard.module : undefined;
		if (Number.isInteger(cap) && size > cap)
			fail(`${file}：${size} 字节，超过硬上限 ${cap} —— 必读面不能无限长`, DOC_SURFACE_CODES.BUDGET_HARD);
		if (!Number.isInteger(budgets[file])) {
			fail(`${file} 没有登记字节预算（跑 --update-doc-budget 记录当前 ${size}）`, DOC_SURFACE_CODES.BUDGET_MISSING);
			continue;
		}
		if (size > budgets[file])
			fail(`${file}：${size} 字节 > 预算 ${budgets[file]} —— 先在同文件删掉等量内容`, DOC_SURFACE_CODES.BUDGET_EXCEEDED);
		else if (size < budgets[file])
			fail(`${file}：${size} 字节 < 预算 ${budgets[file]} —— 省下来的要锁进预算：--update-doc-budget`, DOC_SURFACE_CODES.BUDGET_STALE);
	}
	for (const file of Object.keys(budgets)) {
		if (file in sizes) continue;
		fail(`预算里登记了不存在的 ${file}`, DOC_SURFACE_CODES.BUDGET_UNLISTED);
	}
	if (report.length === before) {
		const total = Object.values(sizes).reduce((a, b) => a + b, 0);
		const dist = Object.entries(targets)
			.filter(([f, t]) => Number.isInteger(t) && Number.isInteger(sizes[f]) && sizes[f] > t)
			.map(([f, t]) => `${f} 还差 ${sizes[f] - t}`);
		report.push(`✅ 必读面字节预算：${Object.keys(sizes).length} 份共 ${total} 字节，全部锁定在预算内${dist.length ? `（距目标：${dist.join("、")}）` : ""}`);
	}
	return sizes;
}

function renderContext(root) {
	let cfg = {};
	try {
		cfg = JSON.parse(readFileSync(join(root, ".anotify", "modules.json"), "utf8"));
	} catch {
		cfg = {};
	}
	const mods = Array.isArray(cfg?.modules) ? cfg.modules : [];
	const out = [];
	out.push("# 智能体上下文索引（生成物 · 勿手改）");
	out.push("");
	out.push("真源：`.anotify/modules.json` 的 area / paths / verify / redlines，加各 area 的模块约定。重新生成：`make agent-context`。");
	out.push("");
	out.push(`默认 area：\`${cfg?.defaultArea ?? "?"}\``);
	out.push("");
	out.push("## 全局门禁（`make ci` 已含）");
	out.push((cfg?.commonGuards ?? []).map((g) => `\`${String(g).replace(/^node /, "")}\``).join(" · "));
	out.push("");
	out.push("## 共享热点（改前确认没有别人的 PR 在同一处）");
	out.push((cfg?.sharedHotspots ?? []).map((s) => `\`${s}\``).join(" · "));
	for (const m of mods) {
		out.push("");
		out.push(`## ${m.area}`);
		out.push(`必读 \`${m.agents}\` · 门禁 ${(m.verify ?? []).map((v) => `\`${v}\``).join(" · ")}`);
		for (const r of m.redlines ?? []) out.push(`- ${r}`);
	}
	out.push("");
	return out.join("\n");
}

function checkContext(root, { report, fail }) {
	const full = join(root, CONTEXT_PATH);
	const rendered = renderContext(root);
	if (!existsSync(full)) {
		fail(`缺少 ${CONTEXT_PATH} —— 跑 make agent-context 生成`, DOC_SURFACE_CODES.CONTEXT_ABSENT);
		return;
	}
	const text = readFileSync(full, "utf8");
	const bytes = Buffer.byteLength(text, "utf8");
	let bad = false;
	if (bytes > CONTEXT_MAX_BYTES) {
		fail(`${CONTEXT_PATH}：${bytes} 字节 > ${CONTEXT_MAX_BYTES} —— 它是索引，不是文档`, DOC_SURFACE_CODES.CONTEXT_OVERSIZE);
		bad = true;
	}
	if (text !== rendered) {
		fail(`${CONTEXT_PATH} 与生成结果不一致 —— 改 modules.json 后跑 make agent-context`, DOC_SURFACE_CODES.CONTEXT_STALE);
		bad = true;
	}
	for (const line of rendered.split("\n").filter((l) => l.startsWith("## ") && !l.includes("全局门禁") && !l.includes("共享热点"))) {
		const area = line.slice(3).trim();
		if (text.includes(`## ${area}`)) continue;
		fail(`${CONTEXT_PATH} 缺 area ${area}`, DOC_SURFACE_CODES.CONTEXT_AREA);
		bad = true;
	}
	if (!bad) report.push(`✅ 智能体上下文索引：${bytes} 字节，${rendered.split("\n").filter((l) => l.startsWith("## ")).length} 节与 modules.json 一致`);
}

function walkMarkdown(dir, out = []) {
	for (const ent of readdirSync(dir, { withFileTypes: true })) {
		if (ent.isDirectory()) {
			if (SKIP_DIRS.has(ent.name)) continue;
			walkMarkdown(join(dir, ent.name), out);
		} else if (ent.name.endsWith(".md")) {
			out.push(join(dir, ent.name));
		}
	}
	return out;
}

function lineCount(path) {
	const text = readFileSync(path, "utf8");
	// 末尾换行不应多算一行
	return text.length === 0 ? 0 : text.split("\n").length - (text.endsWith("\n") ? 1 : 0);
}

/** 解析 §0 索引表：返回 [{area, path, status}] */
function parseIndex(rootAgents) {
	const lines = readFileSync(rootAgents, "utf8").split("\n");
	const rows = [];
	for (const line of lines) {
		if (!line.startsWith("|")) continue;
		const cells = line.split("|").map((c) => c.trim());
		if (cells.length < 5) continue;
		const [, area, , docCell, status] = cells;
		if (area === "area" || /^-+$/.test(area)) continue;
		const link = docCell.match(/\]\(([^)]+)\)/);
		const inline = docCell.match(/`([^`]+\.md)`/);
		const doc = link ? link[1] : inline ? inline[1] : "";
		if (!doc) continue;
		rows.push({ area, doc, status });
	}
	return rows;
}

function check(root, { report, codes = [] }) {
	let failed = 0;
	const fail = (msg, code = "") => {
		failed++;
		codes.push(code);
		report.push(`❌ ${msg}${code ? `（${code}）` : ""}`);
	};
	const ok = (msg) => report.push(`✅ ${msg}`);

	const rootAgents = join(root, "AGENTS.md");
	if (!existsSync(rootAgents)) {
		fail("仓库根缺少 AGENTS.md");
		return failed;
	}

	const rows = parseIndex(rootAgents);
	if (rows.length === 0) {
		fail("根 AGENTS.md 的 §0 索引表为空或格式变了（找不到「| area | 目录 | 文档 | 状态 |」行）");
	}
	for (const { area, doc, status } of rows) {
		const exists = existsSync(join(root, doc));
		if (status.includes("已写") && !exists) fail(`§0 索引第${area}行标「已写」，但 ${doc} 不存在`);
		if (status.includes("待写") && exists)
			fail(`§0 索引第${area}行标「待写」，但 ${doc} 已存在 —— 索引没更新，子 agent 不会去读它`);
	}
	if (rows.length > 0) ok(`§0 索引表：${rows.length} 个 area，与模块约定文件一致`);

	const modulesFile = join(root, ".anotify", "modules.json");
	if (existsSync(modulesFile)) {
		try {
			const cfg = JSON.parse(readFileSync(modulesFile, "utf8"));
			const mods = Array.isArray(cfg?.modules) ? cfg.modules : [];
			const byArea = new Map();
			for (const m of mods) {
				if (!m?.area || typeof m.area !== "string") {
					fail(".anotify/modules.json 存在缺少 area 的条目");
					continue;
				}
				if (byArea.has(m.area)) fail(`.anotify/modules.json 重复声明 area "${m.area}"`);
				byArea.set(m.area, m);
				if (!Array.isArray(m.paths) || m.paths.length === 0)
					fail(`.anotify/modules.json 的 area "${m.area}" 缺少 paths`);
				if (!Array.isArray(m.verify) || m.verify.length === 0)
					fail(`.anotify/modules.json 的 area "${m.area}" 缺少 verify 门禁`);
				if (!Array.isArray(m.redlines) || m.redlines.length === 0)
					fail(`.anotify/modules.json 的 area "${m.area}" 缺少 redlines（上下文索引不能把这个 area 缩成一句「读 AGENTS.md」）`);
				if (m.agents && !existsSync(join(root, m.agents)))
					fail(`.anotify/modules.json 的 area "${m.area}" 指向不存在的 ${m.agents}`);
			}
			const def = cfg?.defaultArea;
			if (!def || typeof def !== "string") fail(".anotify/modules.json 缺少 defaultArea");
			else if (!byArea.has(def)) fail(`.anotify/modules.json 的 defaultArea "${def}" 没有对应的 modules 条目`);
			const indexAreas = new Map(rows.map((r) => [r.area.replace(/`/g, ""), r.doc]));
			for (const [area, doc] of indexAreas) {
				const m = byArea.get(area);
				if (!m) fail(`AGENTS.md §0 的 area "${area}" 未登记在 .anotify/modules.json`);
				else if (m.agents !== doc)
					fail(`area "${area}" 的模块约定路径不一致：AGENTS.md=${doc} vs modules.json=${m.agents}`);
			}
			for (const area of byArea.keys()) {
				if (!indexAreas.has(area))
					fail(`.anotify/modules.json 的 area "${area}" 未登记在 AGENTS.md §0 索引表`);
			}
			if (failed === 0) ok(`.anotify/modules.json：${mods.length} 个模块与 AGENTS.md §0 一致`);
		} catch (err) {
			fail(`.anotify/modules.json 解析失败：${err.message}`);
		}
	}

	// ② 本地链接：根与模块约定都查（模块约定里写链接的相对路径按仓库根解析）
	const checkLinks = (file, rel, text) => {
		let links = 0;
		let bad = 0;
		text.split("\n").forEach((line, i) => {
			if (line.includes("agents-ref-ignore")) return;
			for (const m of stripUrls(line).matchAll(LINK_RE)) {
				const target = m[1].split("#")[0].replace(/^</, "").replace(/>$/, "");
				if (!target || /^[a-z]+:/i.test(target)) continue;
				links++;
				if (!existsSync(resolve(root, target))) {
					fail(`${rel}:${i + 1} 悬空链接 → ${target}`);
					bad++;
				}
			}
		});
		return { links, bad };
	};

	const rootText = readFileSync(rootAgents, "utf8");
	const rootLinks = checkLinks(rootAgents, "AGENTS.md", rootText);
	if (rootLinks.links > 0) ok(`根文档本地链接：${rootLinks.links} 条全部可解析`);

	const entryDocs = ENTRY_DOCS.map((rel) => join(root, rel)).filter((p) => existsSync(p));
	const beforeDocs = failed;
	let docSymbolRefs = 0;
	let docLineAnchors = 0;
	for (const file of entryDocs) {
		const rel = relative(root, file).split(sep).join("/");
		readFileSync(file, "utf8")
			.split("\n")
			.forEach((line, i) => {
				if (line.includes("agents-ref-ignore")) return;
				const clean = stripUrls(line);
				for (const m of clean.matchAll(GO_LINE_ANCHOR_RE)) {
					docLineAnchors++;
					fail(
						`${rel}:${i + 1} 行号锚点 ${m[1]}:${m[2]} —— 行号会随改代码腐烂，改成 ${m[1]}#<Symbol>`,
						DOC_ANCHOR_CODES.LINE_ANCHOR,
					);
				}
				for (const m of clean.matchAll(GO_SYMBOL_REF_RE)) {
					docSymbolRefs++;
					const hit = [resolve(dirname(file), m[1]), resolve(root, m[1])].find((c) => existsSync(c));
					if (!hit) {
						fail(`${rel}:${i + 1} 引用 ${m[1]}#${m[2]} —— 文件不存在`, DOC_ANCHOR_CODES.SYMBOL_UNRESOLVED);
						continue;
					}
					if (!symbolDefined(readFileSync(hit, "utf8"), symbolName(m[2])))
						fail(
							`${rel}:${i + 1} 引用 ${m[1]}#${m[2]} —— 该文件里没有这个符号的定义`,
							DOC_ANCHOR_CODES.SYMBOL_UNRESOLVED,
						);
				}
			});
	}
	if (entryDocs.length === 0) {
		fail(`入口必读文档一份都没找到（${ENTRY_DOCS.join(" / ")}）—— 判据空转`, DOC_ANCHOR_CODES.ANCHOR_FLOOR);
	} else if (docSymbolRefs < ENTRY_SYMBOL_MIN) {
		fail(
			`入口必读文档只解析到 ${docSymbolRefs} 处 path#Symbol 引用（下限 ${ENTRY_SYMBOL_MIN}）—— 判据空转`,
			DOC_ANCHOR_CODES.ANCHOR_FLOOR,
		);
	} else if (docLineAnchors === 0 && failed === beforeDocs) {
		ok(`入口必读文档 ${entryDocs.length} 份：${docSymbolRefs} 处 path#Symbol 全部可解析，无行号锚点`);
	}

	const files = walkAgents(root).filter((f) => f !== rootAgents);	for (const file of files) {
		const rel = relative(root, file).split(sep).join("/");
		const n = lineCount(file);
		const before = failed;
		if (n > MAX_MODULE_LINES) fail(`${rel}: ${n} 行，超过 ${MAX_MODULE_LINES} 行预算（超了就不会有人读完）`);

		const text = readFileSync(file, "utf8");
		const lines = text.split("\n");
		if (!lines.slice(0, 5).some((l) => l.includes("as_of:")))
			fail(`${rel}: 前 5 行缺少 \`as_of:\`（无法判断这份约定是什么时候校准的）`);

		let refs = 0;
		lines.forEach((line, i) => {
			if (line.includes("agents-ref-ignore")) return;
			for (const m of stripUrls(line).matchAll(REF_RE)) {
				const [, ref, rawLine] = m;
				refs++;
				const want = Number(rawLine);
				const candidates = [resolve(dirname(file), ref), resolve(root, ref)];
				const hit = candidates.find((c) => existsSync(c));
				if (!hit) {
					fail(`${rel}:${i + 1} 引用 ${ref}:${want} —— 文件不存在（按模块目录与仓库根都找不到）`);
					continue;
				}
				const total = lineCount(hit);
				if (want < 1 || want > total)
					fail(`${rel}:${i + 1} 引用 ${ref}:${want} 越界（该文件只有 ${total} 行）`);
			}
		});
		const l = checkLinks(file, rel, text);
		if (failed === before) ok(`${rel}: ${n} 行，${refs} 处引用 + ${l.links} 条链接全部可解析，带 as_of`);
	}
	if (files.length === 0) ok("没有模块级 AGENTS.md（不算失败）");

	const surface = docSurfaceFiles(root, entryDocs, files);
	checkProsePaths(
		root,
		surface.filter((f) => !relative(root, f).split(sep).join("/").endsWith("docs/lint-guards.md")),
		{ report, fail },
	);
	evaluateDocBudget(root, surface, { report, fail });
	checkContext(root, { report, fail });

	const schemaFile = join(root, "internal/store/schema.sql");
	const migrateFile = join(root, "internal/store/migrate.go");
	if (!existsSync(schemaFile) || !existsSync(migrateFile)) {
		ok("没有 internal/store 迁移块（夹具根），跳过块号对账");
		return failed;
	}
	const beforeMigration = failed;
	const blocks = [...readFileSync(schemaFile, "utf8").matchAll(MIGRATION_BLOCK_RE)].map((m) => Number(m[1]));
	const head = Number(readFileSync(migrateFile, "utf8").match(/const headVersion = (\d+)/)?.[1]);
	if (blocks.length === 0 || !Number.isInteger(head)) {
		fail("迁移块号：解析不到 schema.sql 的 `-- +migration` 块或 migrate.go 的 `headVersion`（看不见事实不算通过）");
		return failed;
	}
	if (Math.max(...blocks) !== head)
		fail(`迁移块号：schema.sql 最大块号 ${Math.max(...blocks)} ≠ migrate.go 的 headVersion ${head}`);
	const normative = new Set(NORMATIVE_DOCS.map((p) => resolve(root, p)));
	const docs = new Set(walkMarkdown(root));
	for (const rel of NORMATIVE_DOCS) docs.add(resolve(root, rel));
	let mentions = 0;
	for (const file of [...docs].sort()) {
		if (!existsSync(file)) continue;
		const rel = relative(root, file).split(sep).join("/");
		const frozen = normative.has(resolve(file));
		readFileSync(file, "utf8")
			.split("\n")
			.forEach((line, i) => {
				if (line.includes("agents-ref-ignore")) return;
				for (const m of line.matchAll(MIGRATION_MENTION_RE)) {
					mentions++;
					if (frozen)
						fail(`${rel}:${i + 1} 写死了迁移块号 ${m[1]} —— 只写占位符 N，块号以 schema.sql 为准（#941）`);
					else if (!blocks.includes(Number(m[1])))
						fail(`${rel}:${i + 1} 引用不存在的迁移块 ${m[1]}（schema.sql 里没有这一块）`);
				}
				if (MIGRATION_CLAIM_RE.test(line))
					fail(
						`${rel}:${i + 1} 把迁移块数写成散文：${line.trim().slice(0, 60)} —— 块数只有 schema.sql 的块 + migrate.go 的 headVersion（#941）`,
					);
			});
	}
	if (failed === beforeMigration)
		ok(`迁移块号：headVersion=${head} 与 schema.sql 一致，文档里 ${mentions} 处块号引用都落在真实块内`);

	return failed;
}

function selfTest() {
	const base = join(process.cwd(), ".tmp", "check-agents-selftest");
	rmSync(base, { recursive: true, force: true });
	const indexRow = (status) =>
		`| \`m\` | \`internal/m/\` | [\`internal/m/AGENTS.md\`](internal/m/AGENTS.md) | ${status} |\n`;
	const rootDoc = (status) =>
		`# root\n\n指路 \`internal/m/a.go#Foo\`，目录 \`internal/m/\`。\n\n| area | 目录 | 模块约定 | 状态 |\n| --- | --- | --- | --- |\n${indexRow(status)}`;
	const moduleDoc = "as_of: 2026-01-01\n\n参考 `a.go:3`。\n";
	const goDoc = [
		"package m",
		"",
		"type Phase string",
		"",
		"const (",
		'\tPhaseFailed Phase = "failed"',
		"\tA, B = 1, 2",
		")",
		"",
		"type (",
		"\tBar struct{}",
		")",
		"",
		"type T struct{}",
		"",
		"func (t *T) Meth() {}",
		"",
		"func Foo() {}",
		"",
	].join("\n");
	const green = (w, doc = rootDoc("✅ 已写")) => {
		w("AGENTS.md", doc);
		w("internal/m/AGENTS.md", moduleDoc);
		w("internal/m/a.go", goDoc);
	};
	const modules = (cfg) => (w) => w(".anotify/modules.json", JSON.stringify(cfg));
	const oneModule = [
		{
			area: "m",
			agents: "internal/m/AGENTS.md",
			paths: ["internal/m/**"],
			verify: ["go test ./..."],
			redlines: ["别越界"],
		},
	];
	const seedDocSurface = (dir) => {
		const entry = ENTRY_DOCS.map((rel) => join(dir, rel)).filter((rel) => existsSync(rel));
		const mods = walkAgents(dir).filter((f) => f !== join(dir, "AGENTS.md"));
		if (entry.length === 0) return;
		const files = () => docSurfaceFiles(dir, entry, mods);
		const put = (p, s) => {
			const full = join(dir, p);
			mkdirSync(dirname(full), { recursive: true });
			writeFileSync(full, s);
		};
		if (!existsSync(join(dir, CONTEXT_PATH))) put(CONTEXT_PATH, renderContext(dir));
		if (!existsSync(join(dir, DOC_BUDGET_PATH)))
			put(DOC_BUDGET_PATH, JSON.stringify({ schemaVersion: 1, hard: { root: 16384, module: 8192 }, budgets: measureBudget(dir, files()) }));
	};
	const relock = (dir) => {
		const entry = ENTRY_DOCS.map((rel) => join(dir, rel)).filter((rel) => existsSync(rel));
		const mods = walkAgents(dir).filter((f) => f !== join(dir, "AGENTS.md"));
		writeFileSync(
			join(dir, DOC_BUDGET_PATH),
			JSON.stringify({ schemaVersion: 1, hard: { root: 16384, module: 8192 }, budgets: measureBudget(dir, docSurfaceFiles(dir, entry, mods)) }),
		);
	};
	const ref = (symbol) => rootDoc("✅ 已写").replace("#Foo", `#${symbol}`);
	const storeRepo = (w, blocks, head) => {
		green(w);
		w("DEVELOPMENT.md", "规则见 `internal/store/schema.sql`。\n");
		modules({ defaultArea: "m", modules: oneModule })(w);
		w("internal/store/schema.sql", blocks.map((n) => `-- +migration ${n} b\n`).join(""));
		w("internal/store/migrate.go", `const headVersion = ${head}\n`);
	};

	const cases = [
		["绿｜索引已写 + 引用可解析", (w) => green(w), 0, []],
		["引用越界", (w) => {
			green(w);
			w("internal/m/AGENTS.md", "as_of: 2026-01-01\n\n参考 `a.go:99`。\n");
		}, 1, []],
		["引用文件不存在", (w) => {
			green(w);
			w("internal/m/AGENTS.md", "as_of: 2026-01-01\n\n参考 `nope.go:1`。\n");
		}, 1, []],
		["待写却已存在", (w) => green(w, rootDoc("待写")), 1, []],
		["超行数预算", (w) => {
			green(w);
			w("internal/m/AGENTS.md", "as_of: 2026-01-01\n" + "x\n".repeat(90));
		}, 1, []],
		["缺 as_of", (w) => {
			green(w);
			w("internal/m/AGENTS.md", "# no as_of\n");
		}, 1, []],
		["modules.json 漏登记 area", (w) => {
			green(w);
			modules({ modules: [] })(w);
		}, 2, []],
		["modules.json 与 §0 一致", (w) => {
			green(w);
			modules({ defaultArea: "m", modules: oneModule })(w);
		}, 0, []],
		["defaultArea 指向不存在的模块", (w) => {
			green(w);
			modules({ defaultArea: "nope", modules: oneModule })(w);
		}, 1, []],
		["迁移块号与 headVersion 不一致", (w) => storeRepo(w, [1, 2], 3), 1, []],
		["规范性文档写死迁移块号", (w) => {
			storeRepo(w, [1, 2], 2);
			w("DEVELOPMENT.md", "追加 `-- +migration 2 <name>` 块。\n");
		}, 1, []],
		["规范性文档写「当前到 N」", (w) => {
			storeRepo(w, [1, 2], 2);
			w("DEVELOPMENT.md", "增量块当前是 9。\n");
		}, 1, []],
		["文档引用不存在的迁移块号", (w) => {
			storeRepo(w, [1, 2], 2);
			w("docs/r.md", "追加 `-- +migration 9 x`。\n");
		}, 1, []],
		["块号只写占位符 + 引用真实块", (w) => {
			storeRepo(w, [1, 2], 2);
			w("docs/r.md", "追加 `-- +migration 2 x`。\n");
		}, 0, []],
		["规范性文档写 `+migration N` 占位符", (w) => {
			storeRepo(w, [1, 2], 2);
			w("DEVELOPMENT.md", "追加 `-- +migration N <name>` 块。\n");
			w("AGENTS.md", `${rootDoc("✅ 已写")}\n新增列 = 追加 \`-- +migration N\` 块。\n`);
		}, 0, []],
		["无迁移上下文的「当前是 N」", (w) => {
			storeRepo(w, [1, 2], 2);
			w("DEVELOPMENT.md", "本模块当前是 3 个测试入口，改动后逐一跑。\n");
		}, 0, []],
		["agents-ref-ignore 豁免写死块号", (w) => {
			storeRepo(w, [1, 2], 2);
			w("DEVELOPMENT.md", "举例：`-- +migration 2 <name>`（agents-ref-ignore）\n");
		}, 0, []],
		["非规范文档把块数写成散文", (w) => {
			storeRepo(w, [1, 2], 2);
			w("docs/r.md", "迁移块现在到 9，追加 `-- +migration 1` 即可。\n");
		}, 1, []],
		["同一处违规只报一条", (w) => {
			storeRepo(w, [1, 2], 2);
			w("DEVELOPMENT.md", "追加 `-- +migration 9 x`。\n");
		}, 1, []],
		["入口文档行号锚点", (w) => green(w, `${rootDoc("✅ 已写")}\n还看 \`internal/m/a.go:5\`。\n`), 1, [
			DOC_ANCHOR_CODES.LINE_ANCHOR,
		]],
		["入口文档符号不存在", (w) => green(w, ref("Nope")), 1, [DOC_ANCHOR_CODES.SYMBOL_UNRESOLVED]],
		["入口文档符号所在的文件不存在", (w) => green(w, rootDoc("✅ 已写").replace("internal/m/a.go#Foo", "internal/nope/a.go#Foo")), 1, [
			DOC_ANCHOR_CODES.SYMBOL_UNRESOLVED,
		]],
		["入口文档锚点空转", (w) => green(w, rootDoc("✅ 已写").replace("internal/m/a.go#Foo", "")), 1, [
			DOC_ANCHOR_CODES.ANCHOR_FLOOR,
		]],
		["const 分组成员（显式类型）可解析", (w) => green(w, ref("PhaseFailed")), 0, []],
		["const 分组多名字赋值可解析", (w) => green(w, ref("B")), 0, []],
		["type 分组成员可解析", (w) => green(w, ref("Bar")), 0, []],
		["方法接收者可解析", (w) => green(w, ref("(*T).Meth")), 0, []],
		["const 分组成员名字写错", (w) => green(w, ref("PhaseFaild")), 1, [DOC_ANCHOR_CODES.SYMBOL_UNRESOLVED]],
		["散文路径指向不存在的目录", (w) => {
			green(w);
			w("DEVELOPMENT.md", "目录结构见 `internal/ghost/`。\n");
		}, 1, [DOC_SURFACE_CODES.PATH_MISSING]],
		["散文路径 agents-ref-ignore 豁免", (w) => {
			green(w);
			w("DEVELOPMENT.md", "v3 的 `internal/ghost/` 已删除（agents-ref-ignore）\n");
		}, 0, []],
		["符号点号不是路径", (w) => {
			green(w);
			w("DEVELOPMENT.md", "看 `internal/m.Table` 与 `os/exec`。\n");
		}, 0, []],
		["入口文档字节超预算", (w) => green(w), 1, [DOC_SURFACE_CODES.BUDGET_EXCEEDED], (dir) => {
			const file = join(dir, DOC_BUDGET_PATH);
			const cfg = JSON.parse(readFileSync(file, "utf8"));
			cfg.budgets["AGENTS.md"] -= 1;
			writeFileSync(file, JSON.stringify(cfg));
		}],
		["入口文档瘦了但预算没锁", (w) => green(w), 1, [DOC_SURFACE_CODES.BUDGET_STALE], (dir) => {
			const file = join(dir, DOC_BUDGET_PATH);
			const cfg = JSON.parse(readFileSync(file, "utf8"));
			cfg.budgets["AGENTS.md"] += 1;
			writeFileSync(file, JSON.stringify(cfg));
		}],
		["根 AGENTS.md 超硬上限", (w) => green(w), 1, [DOC_SURFACE_CODES.BUDGET_HARD], (dir) => {
			const file = join(dir, DOC_BUDGET_PATH);
			const cfg = JSON.parse(readFileSync(file, "utf8"));
			cfg.hard = { root: 10, module: 8192 };
			writeFileSync(file, JSON.stringify(cfg));
		}],
		["modules.json 缺 redlines", (w) => {
			green(w);
			modules({ defaultArea: "m", modules: [{ ...oneModule[0], redlines: undefined }] })(w);
		}, 1, []],
		["上下文索引与生成结果不一致", (w) => green(w), 1, [DOC_SURFACE_CODES.CONTEXT_STALE], (dir) => {
			const file = join(dir, CONTEXT_PATH);
			writeFileSync(file, `${readFileSync(file, "utf8")}\n手写的一行\n`);
			relock(dir);
		}],
		["上下文索引超 8KB", (w) => green(w), 2, [DOC_SURFACE_CODES.CONTEXT_OVERSIZE, DOC_SURFACE_CODES.CONTEXT_STALE], (dir) => {
			writeFileSync(join(dir, CONTEXT_PATH), `${"x".repeat(CONTEXT_MAX_BYTES)}\n## m\n`);
			relock(dir);
		}],
		["上下文索引缺 area", (w) => {
			green(w);
			modules({ defaultArea: "m", modules: oneModule })(w);
		}, 2, [DOC_SURFACE_CODES.CONTEXT_STALE, DOC_SURFACE_CODES.CONTEXT_AREA], (dir) => {
			const file = join(dir, CONTEXT_PATH);
			writeFileSync(file, readFileSync(file, "utf8").replace(`## m\n`, "## 别的\n"));
			relock(dir);
		}],
		["上下文索引缺失", (w) => green(w), 2, [DOC_SURFACE_CODES.CONTEXT_ABSENT, DOC_SURFACE_CODES.BUDGET_UNLISTED], (dir) => {
			rmSync(join(dir, CONTEXT_PATH), { force: true });
		}],
	];

	let bad = 0;
	cases.forEach(([name, setup, wantFail, wantCodes = [], after], i) => {
		const dir = join(base, `case-${i}`);
		const w = (p, s) => {
			const full = join(dir, p);
			mkdirSync(dirname(full), { recursive: true });
			writeFileSync(full, s);
		};
		setup(w);
		seedDocSurface(dir);
		if (after) after(dir);
		const report = [];
		const codes = [];
		const failed = check(dir, { report, codes });
		const missing = wantCodes.filter((c) => !codes.includes(c));
		const unexpected = codes.filter((c) => c && !wantCodes.includes(c));
		if (failed === wantFail && missing.length === 0 && unexpected.length === 0) {
			console.log(`✅ self-test「${name}」`);
			return;
		}
		bad++;
		console.error(
			`❌ self-test「${name}」：期望 ${wantFail} 处失败 / 规则码 ${wantCodes.join(",") || "无"}，实际 ${failed} 处 / 规则码 ${codes.filter(Boolean).join(",") || "无"}`,
		);
		console.error(report.join("\n"));
	});
	rmSync(base, { recursive: true, force: true });
	if (bad > 0) {
		console.error(`self-test 失败 ${bad} 项`);
		process.exit(1);
	}
	console.log("self-test 全绿");
}

const args = process.argv.slice(2);
if (args.includes("--self-test")) {
	selfTest();
} else {
	const rootArg = args.find((a) => a.startsWith("--root="));
	const root = resolve(rootArg ? rootArg.slice("--root=".length) : ".");
	if (args.includes("--emit-context")) {
		const target = join(root, CONTEXT_PATH);
		mkdirSync(dirname(target), { recursive: true });
		const text = renderContext(root);
		writeFileSync(target, text);
		console.log(`${CONTEXT_PATH}：${Buffer.byteLength(text, "utf8")} 字节（上限 ${CONTEXT_MAX_BYTES}）`);
		if (Buffer.byteLength(text, "utf8") > CONTEXT_MAX_BYTES) process.exit(1);
		process.exit(0);
	}
	if (args.includes("--update-doc-budget")) {
		const file = join(root, DOC_BUDGET_PATH);
		const old = existsSync(file) ? JSON.parse(readFileSync(file, "utf8")) : {};
		const files = docSurfaceFiles(root, ENTRY_DOCS.map((rel) => join(root, rel)).filter((p) => existsSync(p)), walkAgents(root).filter((f) => f !== join(root, "AGENTS.md")));
		const sizes = measureBudget(root, files);
		const raised = Object.entries(sizes).filter(([f, n]) => Number.isInteger(old?.budgets?.[f]) && n > old.budgets[f]);
		if (raised.length > 0) {
			console.error(`❌ 这些文件比原预算大，--update-doc-budget 只降不升：${raised.map(([f, n]) => `${f} ${old.budgets[f]}→${n}`).join("、")}`);
			process.exit(1);
		}
		const next = { schemaVersion: 1, hard: old?.hard ?? { root: 16384, module: 8192 }, targets: old?.targets ?? {}, budgets: sizes };
		writeFileSync(file, `${JSON.stringify(next, null, 2)}\n`);
		console.log(`${DOC_BUDGET_PATH}：锁定 ${Object.keys(sizes).length} 份文件共 ${Object.values(sizes).reduce((a, b) => a + b, 0)} 字节`);
		process.exit(0);
	}
	const report = [];
	const failed = check(root, { report });
	console.log(report.join("\n"));
	if (failed > 0) {
		console.error(`\n❌ 模块约定漂移：${failed} 处（修完再提交；确属示例的行加 agents-ref-ignore）`);
		process.exit(1);
	}
	console.log("\n✅ 模块约定与代码一致");
}
