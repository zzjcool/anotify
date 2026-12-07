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
 *   ②b 入口必读文档：`<file>.go:<行号>` 出现即红 —— 只许 `path#Symbol`，符号必须真在该文件里
 *      有 `func`/`type`/`const`/`var` 定义（含 `const (` / `var (` / `type (` 分组内的成员）；
 *      `path#Symbol` 解析数归零判据空转。
 *   ③ 每个模块 `AGENTS.md`（非根）：≤ 80 行、前 5 行内有 `as_of:`、所有 `path:line`
 *      引用必须落在真实文件的行范围内。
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

	// ① §0 索引表与真实文件的一致性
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

	// ②b 入口必读文档：只许 `path#Symbol`，且符号必须真在该文件里有定义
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
						fail(
							`${rel}:${i + 1} 引用 ${m[1]}#${m[2]} —— 文件不存在`,
							DOC_ANCHOR_CODES.SYMBOL_UNRESOLVED,
						);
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
		fail(
			`入口必读文档一份都没找到（${ENTRY_DOCS.join(" / ")}）—— 判据空转`,
			DOC_ANCHOR_CODES.ANCHOR_FLOOR,
		);
	} else if (docSymbolRefs < ENTRY_SYMBOL_MIN) {
		fail(
			`入口必读文档只解析到 ${docSymbolRefs} 处 path#Symbol 引用（下限 ${ENTRY_SYMBOL_MIN}）—— 判据空转`,
			DOC_ANCHOR_CODES.ANCHOR_FLOOR,
		);
	} else if (docLineAnchors === 0 && failed === beforeDocs) {
		ok(`入口必读文档 ${entryDocs.length} 份：${docSymbolRefs} 处 path#Symbol 全部可解析，无行号锚点`);
	}

	// ③ 每个模块约定：行数 / as_of / path:line 引用 / 本地链接
	const files = walkAgents(root).filter((f) => f !== rootAgents);
	for (const file of files) {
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

	return failed;
}

function selfTest() {
	const base = join(process.cwd(), ".tmp", "check-agents-selftest");
	rmSync(base, { recursive: true, force: true });
	const indexRow = (status) =>
		`| \`m\` | \`internal/m/\` | [\`internal/m/AGENTS.md\`](internal/m/AGENTS.md) | ${status} |\n`;
	const rootDoc = (status) =>
		`# root\n\n指路 \`internal/m/a.go#Foo\`。\n\n| area | 目录 | 模块约定 | 状态 |\n| --- | --- | --- | --- |\n${indexRow(status)}`;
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
		"func Foo() {}",
		"",
	].join("\n");
	const green = (w, doc = rootDoc("✅ 已写")) => {
		w("AGENTS.md", doc);
		w("internal/m/AGENTS.md", moduleDoc);
		w("internal/m/a.go", goDoc);
	};
	const modules = (cfg) => (w) => w(".anotify/modules.json", JSON.stringify(cfg));
	const oneModule = [{ area: "m", agents: "internal/m/AGENTS.md", paths: ["internal/m/**"], verify: ["go test ./..."] }];
	const ref = (symbol) => rootDoc("✅ 已写").replace("#Foo", `#${symbol}`);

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
		["入口文档行号锚点", (w) => green(w, `${rootDoc("✅ 已写")}\n还看 \`internal/m/a.go:5\`。\n`), 1, [
			DOC_ANCHOR_CODES.LINE_ANCHOR,
		]],
		["入口文档符号不存在", (w) => green(w, ref("Nope")), 1, [DOC_ANCHOR_CODES.SYMBOL_UNRESOLVED]],
		["入口文档锚点空转", (w) => green(w, rootDoc("✅ 已写").replace("指路 `internal/m/a.go#Foo`。\n", "")), 1, [
			DOC_ANCHOR_CODES.ANCHOR_FLOOR,
		]],
		["const 分组成员（显式类型）可解析", (w) => green(w, ref("PhaseFailed")), 0, []],
		["const 分组多名字赋值可解析", (w) => green(w, ref("B")), 0, []],
		["type 分组成员可解析", (w) => green(w, ref("Bar")), 0, []],
		["const 分组成员名字写错", (w) => green(w, ref("PhaseFaild")), 1, [DOC_ANCHOR_CODES.SYMBOL_UNRESOLVED]],
	];

	let bad = 0;
	cases.forEach(([name, setup, wantFail, wantCodes], i) => {
		const dir = join(base, `case-${i}`);
		const w = (p, s) => {
			const full = join(dir, p);
			mkdirSync(dirname(full), { recursive: true });
			writeFileSync(full, s);
		};
		setup(w);
		const report = [];
		const codes = [];
		const failed = check(dir, { report, codes });
		const missing = wantCodes.filter((c) => !codes.includes(c));
		const unexpected = codes.filter((c) => c && !wantCodes.includes(c));
		const got = `${failed} 处失败 / 规则码 ${codes.filter(Boolean).join(",") || "无"}`;
		if (failed === wantFail && missing.length === 0 && unexpected.length === 0) {
			console.log(`✅ self-test「${name}」`);
			return;
		}
		bad++;
		console.error(`❌ self-test「${name}」：期望 ${wantFail} 处失败 / 规则码 ${wantCodes.join(",") || "无"}，实际 ${got}`);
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
	const report = [];
	const failed = check(root, { report });
	console.log(report.join("\n"));
	if (failed > 0) {
		console.error(`\n❌ 模块约定漂移：${failed} 处（修完再提交；确属示例的行加 agents-ref-ignore）`);
		process.exit(1);
	}
	console.log("\n✅ 模块约定与代码一致");
}
