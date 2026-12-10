#!/usr/bin/env node
/* Anotify · 文档端点检查（#457）
 *
 * 判据（纯函数，可 --self-test 自证红/绿两侧）
 *   a. 事实源：`api/*.yaml` 的 `paths:` 块里缩进两格的 `/…:` 键（五份 v4 spec 合并去重）。
 *   b. 扫面：`web-src/`（sitegen 的输入面 = 用户最终看到的文档）、两份 README，以及
 *      `docs/contracts`、`docs/reports`（#961：契约与报告里的错端点同样会让下一个读者照抄）。
 *      `docs/history` 是原件档案、`DEVELOPMENT.md` 是内部手册，二者**不在**扫面内。
 *   c. 归一化：去 `?query` / `#fragment` / 行尾标点；`/v1/<path>` 按 `/` 切段逐段比对，
 *      spec 里的 `{param}`（或 `:param`）段可被文档里的任何非空段命中，因此
 *      `…/namespaces/team-a/events`、`/v1/hooks/src_xxx` 这类**带具体值**的写法合法；
 *      文档里的 `{ns}` / `...` / `:id` 也都能命中对应的 spec 段。
 *   d. 历史提及（#961 收紧：措辞本身不再是免死金牌）：
 *      ① 同一行既写了「已废弃 / 已删除 / 已下线 / 已退役」等措辞，**又**带决策号 `V4-D<n>`，且该号必须真的在决策索引里（探测顺序同 `@decision`）；
 *      ② 整段包进 `<!-- docs-endpoints:historical V4-D<n> … -->` … `<!-- /docs-endpoints:historical -->`，决策号同样要能在索引里找到；
 *      ③ 整份文档是归档件：只认本检查器登记表 ARCHIVE_DOCS（reason + witness；证人不在或没豁免任何引用即红）—— 文档自己写的 snapshot-doc / frozen-doc 在这里都不生效；
 *      ④ 同一行在引用之前写「不新增 / 不提供 / 不存在 / 禁止 / 不得」——它断言的就是「这条路径不该有」。四种都对「引用不存在」生效，端点存在时照常算解析成功。
 *   e. 反假绿：`html` 里的 `<script>` 与 HTML 注释先遮罩（那是客户端代码/给人看的注释，
 *      不是教学文案）；扫面解析出空集（spec 路径 / 文件 / 引用任一为 0）一律**退出码 2** ——
 *      「绿」与「没检查」不能同形。`paths:` 块解析必须 fail-loud，不认识的形状不许静默跳过。
 *
 * 用法
 *   node scripts/check-doc-endpoints.mjs               # 体检（CI 用）；有 findings ⇒ exit 1
 *   node scripts/check-doc-endpoints.mjs --self-test   # 判据自身的红/绿自证（含变异用例）
 *   node scripts/check-doc-endpoints.mjs --report      # 只列 findings，不判红，exit 0
 *   退出码：0 = 通过 / 1 = 有 findings / 2 = 用法或环境问题（含「一条都没扫到」）
 */
import { existsSync, promises as fs } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { DECISION_DOC_CANDIDATES, decisionIdFound } from "./check-annotations.mjs";
import { runsAsMain } from "./lib/direct-run.mjs";

/** 文档扫面：由浅到深显式声明，缺一个就少一块覆盖，所以列成常量而不是 glob 猜。 */
export const TARGET_DIRS = ["web-src/pages", "web-src/layouts", "web-src/locales", "docs/contracts", "docs/reports"];
export const TARGET_FILES = ["README.md", "README.en.md"];
const EXTS = new Set([".html", ".yaml", ".md"]);

/** 下限（反假绿）：解析面坏了会归零或只剩个位数。#961 把契约与报告纳入后引用在近百处。 */
export const FLOORS = { specPaths: 50, files: 20, tokens: 60 };

export const DECISION_ID_RE = /\bV\d+-D\d+\b/g;
export const DECISION_MIN_IDS = 5;

export function decisionIdsIn(line) {
	return [...String(line).matchAll(DECISION_ID_RE)].map((m) => m[0]);
}

export async function loadDecisionText(root) {
	const parts = [];
	for (const rel of DECISION_DOC_CANDIDATES) {
		const file = path.join(root, rel);
		if (existsSync(file)) parts.push(await fs.readFile(file, "utf8"));
	}
	return parts.join("\n");
}

export const ARCHIVE_DOCS = new Map([
	["docs/contracts/CONTRACT.md", { reason: "v1 冻结契约原件（v4 全量切换后不再是判据），端点与 DDL 按原样保留", witness: "v1 快照（历史文档）" }],
	["docs/contracts/console-declares/CONTRACT-protocol.md", { reason: "2026-11-19 迁移原件：协议端点按当时形态保留，不对应当前 api/*.yaml", witness: "冻结契约 · 协议与部署状态机" }],
	["docs/contracts/console-declares/CONTRACT-artifact.md", { reason: "2026-11-19 迁移原件：产物格式与端点按当时形态保留", witness: "冻结契约 · 能力产物格式（Artifact v1）" }],
	["docs/contracts/console-declares/ISSUE.md", { reason: "v3 史诗原件（cmd/agent 已退役）：文内端点与引用按原样保留", witness: "v3 史诗原件" }],
	["docs/reports/docs-endpoint-guard.md", { reason: "#457 交付报告原件：文中端点是当时的对照样本", witness: "历史快照" }],
	["docs/reports/ui-audit-whitebox.md", { reason: "2026-11-19 白盒审计原件：端点是当时的现场记录", witness: "历史快照" }],
	["docs/reports/admin-global-messages.md", { reason: "#456 交付报告原件：端点与响应键名是 #1158 改名前的现场记录", witness: "历史快照" }],
	["docs/reports/retire-push.md", { reason: "V4-D7 退役动工原件：已删端点按原样保留", witness: "推送域整体退役（V4-D7）" }],
	["docs/reports/capacity-and-backpressure.md", { reason: "容量体检报告原件：复算命令见文内，端点按当时形态保留", witness: "容量体检的定格数字" }],
	["docs/reports/observe-events-race.md", { reason: "#493 取证报告原件：现场命令、端点与输出按当时形态保留", witness: "取证与交付时的定格数字" }],
	["docs/reports/issue-612-write-validation-r2.md", { reason: "2026-11-27 返工取证原件：门禁输出与端点引用按当次实跑定格", witness: "返工取证快照" }],
	["docs/reports/vars-visibility.md", { reason: "#476 实施报告原件：行号、命令与端点引用是当次运行的快照", witness: "#476 的实测证据" }],
	["docs/reports/ui-audit-remediation.md", { reason: "#453–#458 批量处置报告原件：数量与行号取自那次收尾实测", witness: "一次批量处置的**当时快照**" }],
]);
export const ACTIVE_CONTRACT_PREFIX = "docs/contracts/v4/";

// @guard scripts/check-doc-endpoints.mjs#ACTIVE_CONTRACT
export function archiveProblems(archive = ARCHIVE_DOCS) {
	const problems = [];
	for (const [file, entry] of archive) {
		if (file.startsWith(ACTIVE_CONTRACT_PREFIX)) {
			problems.push(`[ACTIVE_CONTRACT] ${file}: 活契约不许登记进 ARCHIVE_DOCS（登记即整篇豁免，等于自己给自己发免死金牌）—— 端点写错了就改契约`);
		}
		if (typeof entry?.reason !== "string" || entry.reason.trim() === "" || typeof entry?.witness !== "string" || entry.witness.trim() === "") {
			problems.push(`${file}: ARCHIVE_DOCS 每条都要写 reason 与 witness（两者都是「这条豁免凭什么」的锚点）`);
		}
	}
	return problems;
}

export const NEGATED_RE = /(不新增|不提供|不存在|禁止|不得|不是端点|非端点)/;
export const NEGATED_MAX = 10;

export const HIST_START = "docs-endpoints:historical";
export const HIST_START_RE = /^\s*(?:>\s*)?<!--\s*docs-endpoints:historical\b/;
export const HIST_END = "/docs-endpoints:historical";

/** 「明确标注已废弃」的措辞（大小写不敏感）。 */
export const DEPRECATED_WORDS = [
	"已废弃",
	"已删除",
	"已下线",
	"已退役",
	"废弃",
	"下线",
	"退役",
	"deprecated",
	"retired",
	"removed",
	"deleted",
];

/**
 * 从一份 OpenAPI 文本里取 `paths:` 块的路径键。
 * fail-loud：`paths:` 之后一旦出现顶格的新键就结束；块内出现既不是路径也不是
 * 注释/空行的形状，返回 error 而不是跳过（静默跳过 = 假绿的经典入口）。
 */
export function parseSpecPaths(text, file = "spec.yaml") {
	const paths = [];
	const errs = [];
	const lines = text.split("\n");
	let inPaths = false;
	let sawPaths = false;
	for (let i = 0; i < lines.length; i++) {
		const line = lines[i];
		const trimmed = line.trim();
		if (!inPaths) {
			if (/^paths:\s*$/.test(line)) {
				inPaths = true;
				sawPaths = true;
			}
			continue;
		}
		if (trimmed === "" || trimmed.startsWith("#")) continue;
		if (/^\S/.test(line)) break; // 顶格新键 ⇒ paths 块结束
		if (line.startsWith("  /")) {
			const m = /^  (\/\S*?):\s*$/.exec(line);
			if (!m) {
				errs.push(`${file}:${i + 1} 无法解析的 paths 键：${line.trim()}`);
				continue;
			}
			paths.push(m[1]);
			continue;
		}
		if (/^ {1,3}\S/.test(line)) {
			errs.push(`${file}:${i + 1} paths 块内出现无法识别的行（禁止静默跳过）：${line.trim()}`);
		}
	}
	if (!sawPaths) errs.push(`${file}: 没有 paths: 块`);
	if (sawPaths && paths.length === 0) errs.push(`${file}: paths: 块里一条路径都没解析出来`);
	return { paths, errs };
}

const PATH_TAIL_CHARS = "/{}:?=&%._~+-*…";

function isPathChar(ch) {
	const c = ch.charCodeAt(0);
	if (c >= 48 && c <= 57) return true; // 0-9
	if (c >= 65 && c <= 90) return true; // A-Z
	if (c >= 97 && c <= 122) return true; // a-z
	return PATH_TAIL_CHARS.includes(ch);
}

/** 去 query / fragment / 行尾标点 / 尾斜杠。 */
export function normalizeDocPath(raw) {
	let s = raw;
	const q = s.indexOf("?");
	if (q >= 0) s = s.slice(0, q);
	const h = s.indexOf("#");
	if (h >= 0) s = s.slice(0, h);
	while (s.length > 0) {
		const last = s[s.length - 1];
		if (last === "/" || last === "." || last === "," || last === ";" || last === ":" || last === "!") {
			s = s.slice(0, -1);
			continue;
		}
		if (last === ")" || last === "]" || last === "}") {
			// 括号只在成对出现时保留（`{param}` 是路径段），否则是行文括号
			const open = last === ")" ? "(" : last === "]" ? "[" : "{";
			if (s.indexOf(open) < 0) {
				s = s.slice(0, -1);
				continue;
			}
		}
		break;
	}
	return s;
}

function segments(p) {
	return p.split("/").filter((x) => x.length > 0);
}

function isTemplateSegment(seg) {
	if (seg.length >= 3 && seg.startsWith("{") && seg.endsWith("}")) return true;
	if (seg.length >= 2 && seg.startsWith(":")) return true;
	return false;
}

function isWildcardSegment(seg) {
	return seg === "..." || seg === "*" || seg === "…";
}

/** spec 段是 `{param}`/`:param` ⇒ 文档里任何非空段都合法。 */
function matchesSegment(docSeg, specSeg) {
	if (isWildcardSegment(docSeg) || isTemplateSegment(docSeg)) return true;
	if (isTemplateSegment(specSeg)) return docSeg.length > 0;
	return docSeg === specSeg;
}

/**
 * 文档里的 `/v1/...` 是否真的存在于 spec 路径集合里。
 * 另允许「基路径」写法（以 / 结尾且是某条 spec 路径的前缀，如页面脚本里的 `/v1/system/`）——
 * 它指向的是一棵子树而不是一个端点。
 */
export function docPathExists(docPath, specPaths) {
	const raw = docPath.trim();
	const basePath = raw.endsWith("/"); // 归一化会吃掉尾斜杠，先记下来
	const doc = normalizeDocPath(raw);
	if (doc === "/v1" || doc === "/v1/") return true; // 版本前缀本身不是端点
	const docSegs = segments(doc);
	for (const spec of specPaths) {
		const specSegs = segments(spec);
		if (specSegs.length !== docSegs.length) continue;
		let ok = true;
		for (let i = 0; i < specSegs.length; i++) {
			if (!matchesSegment(docSegs[i], specSegs[i])) {
				ok = false;
				break;
			}
		}
		if (ok) return true;
	}
	if (basePath) {
		const prefix = doc.replace(/\/+$/, "") + "/";
		for (const spec of specPaths) if (spec.startsWith(prefix)) return true;
	}
	return false;
}

/** HTML 注释与 <script> 不是教学文案（前者是给人看的注，后者是客户端代码）。 */
export function maskNonCopy(text, isHtml) {
	let out = text.replace(/<!--[\s\S]*?-->/g, (m) => m.replace(/[^\n]/g, " "));
	if (isHtml) {
		out = out.replace(/<script\b[\s\S]*?<\/script>/gi, (m) => m.replace(/[^\n]/g, " "));
	}
	return out;
}

/** 抽一行里的所有 `/v1/...`（保序，含列号）。 */
export function tokensIn(line) {
	const out = [];
	let i = 0;
	for (;;) {
		const j = line.indexOf("/v1/", i);
		if (j < 0) break;
		let k = j;
		while (k < line.length && isPathChar(line[k])) k += 1;
		out.push({ token: line.slice(j, k), col: j });
		i = k > j ? k : j + 4;
	}
	return out;
}

function lowerAscii(s) {
	return s.toLowerCase();
}

export function lineMarksDeprecated(line) {
	const low = lowerAscii(line);
	for (const w of DEPRECATED_WORDS) if (low.includes(lowerAscii(w))) return true;
	return false;
}

export function lineExemptsHistory(line, decisionText = null) {
	if (!lineMarksDeprecated(line)) return false;
	const ids = decisionIdsIn(line);
	if (ids.length === 0) return false;
	return decisionText === null || ids.some((id) => decisionIdFound(id, decisionText));
}

/**
 * 扫一份文档。纯函数（无 fs / 无全局状态），self-test 直接喂 fixture。
 * 返回 { findings, tokens, historical, negated, markerErrors }。
 */
export function scanDoc(name, text, specPaths, archive = ARCHIVE_DOCS.get(name) ?? null, decisionText = null) {
	const isHtml = name.endsWith(".html");
	const rawLines = text.split("\n");
	const maskedLines = maskNonCopy(text, isHtml).split("\n");
	// 历史区：`<!-- docs-endpoints:historical -->` … `<!-- /docs-endpoints:historical -->`
	const historicalLines = new Set();
	const markerErrors = [];
	let inHist = false;
	for (let i = 0; i < rawLines.length; i++) {
		const line = rawLines[i];
		const starts = HIST_START_RE.test(line);
		const ends = line.includes(HIST_END);
		if (!inHist && starts) {
			inHist = true;
			const markerIds = decisionIdsIn(line);
			if (markerIds.length === 0) markerErrors.push(`${name}:${i + 1} 历史区标记必须带决策号（V4-D<n>），否则等于换个措辞的免死金牌`);
			else if (decisionText !== null && !markerIds.some((id) => decisionIdFound(id, decisionText))) {
				markerErrors.push(`${name}:${i + 1} 历史区标记的决策号 ${markerIds.join("/")} 不在决策索引里 —— 编一个号就等于自己给自己发免死金牌`);
			}
			if (ends && line.indexOf(HIST_END) > line.indexOf(HIST_START)) inHist = false;
			continue;
		}
		if (inHist && ends) {
			inHist = false;
			continue;
		}
		if (inHist) historicalLines.add(i);
	}
	if (inHist) markerErrors.push(`${name}: 历史区标记没闭合（缺 ${HIST_END}）`);

	const findings = [];
	let tokens = 0;
	let historical = 0;
	let negated = 0;
	let archived = 0;
	for (let i = 0; i < maskedLines.length; i++) {
		for (const t of tokensIn(maskedLines[i])) {
			tokens += 1;
			if (docPathExists(t.token, specPaths)) continue;
			if (archive) {
				historical += 1;
				archived += 1;
				continue;
			}
			if (NEGATED_RE.test(rawLines[i].slice(0, t.col))) {
				negated += 1;
				continue;
			}
			if (lineExemptsHistory(rawLines[i], decisionText) || lineExemptsHistory(rawLines[i - 1] ?? "", decisionText)) {
				historical += 1;
				continue;
			}
			if (historicalLines.has(i)) {
				historical += 1;
				continue;
			}
			findings.push({ file: name, line: i + 1, token: t.token });
		}
	}
	if (archive) {
		if (!text.includes(archive.witness)) {
			markerErrors.push(`${name}: ARCHIVE_DOCS 登记的证人「${archive.witness}」不在文件里 —— 文档形态变了就重核对这条豁免`);
		}
		if (archived === 0) {
			markerErrors.push(`${name}: ARCHIVE_DOCS 登记的整篇豁免没用上（该文件的端点现在都能解析）—— 删掉这条登记`);
		}
	}
	return { findings, tokens, historical, negated, markerErrors, archived };
}

async function walk(dir, root) {
	const out = [];
	let entries = [];
	try {
		entries = await fs.readdir(dir, { withFileTypes: true });
	} catch {
		return out;
	}
	for (const e of entries.sort((a, b) => a.name.localeCompare(b.name))) {
		const full = path.join(dir, e.name);
		if (e.isDirectory()) out.push(...(await walk(full, root)));
		else if (EXTS.has(path.extname(e.name))) out.push(path.relative(root, full));
	}
	return out;
}

export async function collectTargets(root) {
	const files = [];
	for (const rel of TARGET_DIRS) files.push(...(await walk(path.join(root, rel), root)));
	for (const rel of TARGET_FILES) {
		try {
			await fs.access(path.join(root, rel));
			files.push(rel);
		} catch {
			// 缺文件会撞到下方的文件数下限（不静默放过）
		}
	}
	return files;
}

export async function loadSpecPaths(root) {
	const dir = path.join(root, "api");
	let entries = [];
	try {
		entries = await fs.readdir(dir);
	} catch {
		return { paths: [], errs: [`无法读取 ${dir}（事实源缺失 ⇒ 检查面为空，不是通过）`], files: [] };
	}
	const names = entries.filter((n) => n.endsWith(".yaml")).sort();
	const paths = new Set();
	const errs = [];
	if (names.length === 0) errs.push(`${dir} 下没有 *.yaml`);
	for (const n of names) {
		const text = await fs.readFile(path.join(dir, n), "utf8");
		const r = parseSpecPaths(text, n);
		errs.push(...r.errs);
		for (const p of r.paths) paths.add(p);
	}
	return { paths: [...paths].sort(), errs, files: names };
}

/** 下限自证（纯函数，自测直接喂数）。 */
export function floorProblems(counts) {
	const bad = [];
	if (counts.specPaths < FLOORS.specPaths)
		bad.push(`spec 路径只解析出 ${counts.specPaths} 条（下限 ${FLOORS.specPaths}）：paths 解析面可能坏了`);
	if (counts.files < FLOORS.files)
		bad.push(`只扫到 ${counts.files} 个文档文件（下限 ${FLOORS.files}）：扫面可能被裁掉了`);
	if (counts.tokens < FLOORS.tokens)
		bad.push(`只看到 ${counts.tokens} 处 /v1/ 引用（下限 ${FLOORS.tokens}）：token 解析面可能坏了`);
	return bad;
}

async function main() {
	const root = path.resolve(process.argv.find((a) => a.startsWith("--root="))?.slice(7) ?? ".");
	const reportOnly = process.argv.includes("--report");

	const { paths: specPaths, errs: specErrs, files: specFiles } = await loadSpecPaths(root);
	if (specErrs.length) {
		console.error("❌ 文档端点检查：api/*.yaml 的 paths 块解析失败（fail-loud）");
		for (const e of specErrs) console.error(`   ${e}`);
		process.exit(2);
	}

	const decisionText = await loadDecisionText(root);
	const decisionIds = new Set(decisionIdsIn(decisionText));
	if (decisionIds.size < DECISION_MIN_IDS) {
		console.error(`❌ 文档端点检查：决策索引只解析到 ${decisionIds.size} 个决策号（下限 ${DECISION_MIN_IDS}，探测 ${DECISION_DOC_CANDIDATES.join(" / ")}）—— 豁免判据没法校验，不是通过`);
		process.exit(2);
	}

	const targets = await collectTargets(root);
	if (targets.length === 0) {
		console.error("❌ 文档端点检查：一个文档文件都没扫到（扫面坏了，不是通过）");
		process.exit(2);
	}

	const findings = [];
	const markerErrors = [];
	let tokens = 0;
	let historical = 0;
	let negated = 0;
	for (const rel of targets) {
		const text = await fs.readFile(path.join(root, rel), "utf8");
		const r = scanDoc(rel, text, specPaths, ARCHIVE_DOCS.get(rel) ?? null, decisionText);
		findings.push(...r.findings);
		markerErrors.push(...r.markerErrors);
		tokens += r.tokens;
		historical += r.historical;
		negated += r.negated;
	}
	for (const rel of ARCHIVE_DOCS.keys()) {
		if (!targets.includes(rel)) markerErrors.push(`${rel}: ARCHIVE_DOCS 登记了它，但它不在扫描面内 —— 删掉这条登记（否则豁免是假的）`);
	}
	markerErrors.push(...archiveProblems());
	if (negated > NEGATED_MAX) {
		markerErrors.push(`明确否定的引用 ${negated} 处 > 上限 ${NEGATED_MAX}：这已经不像「个别几条不该存在的路径」，先逐条核对再用`);
	}

	const floors = floorProblems({ specPaths: specPaths.length, files: targets.length, tokens });
	if (floors.length) {
		console.error("❌ 文档端点检查：检查面不足（这不是通过）");
		for (const f of floors) console.error(`   ${f}`);
		process.exit(2);
	}

	const head = `${specPaths.length} 条 spec 路径（${specFiles.join(" / ")}）· ${targets.length} 个文档文件 · ${tokens} 处 /v1/ 引用`;
	const exempted = `历史提及 ${historical} 处 / 明确否定 ${negated} 处`;

	if (markerErrors.length) {
		console.error(`❌ 文档端点检查：豁免标记坏了 ${markerErrors.length} 处`);
		for (const e of markerErrors) console.error(`   ${e}`);
		if (!reportOnly) process.exit(1);
	}

	if (findings.length) {
		console.error(`❌ 文档端点检查：${findings.length} 处端点不存在于 api/*.yaml（必 404）`);
		for (const f of findings) {
			console.error(`   ${f.file}:${f.line}  ${f.token}`);
		}
		console.error("");
		console.error("   改法只有四种（#961）：① 换成本仓真实存在的端点；");
		console.error(`   ② 历史对照：同一行同时写「已废弃」与决策号（V4-D<n>），或用`);
		console.error(`      <!-- ${HIST_START} V4-D<n> --> … <!-- ${HIST_END} --> 包住；`);
		console.error("   ③ 整份文档是归档件 ⇒ 在 scripts/check-doc-endpoints.mjs 的 ARCHIVE_DOCS 登记 {file, reason, witness}（文档自己写的 marker 不算）；");
		console.error("   ④ 明确否定：同一行在路径之前写「不新增/不提供/不存在/禁止/不得」（仅对存在于文档里的非端点生效，单独计数）。");
		console.error(`   本轮检查面：${head}；${exempted}`);
		if (!reportOnly) process.exit(1);
		return;
	}

	console.log(`✅ 文档端点检查：${head} 全部存在于 api/*.yaml（${exempted}）`);
}

const SPEC_FIXTURE = [
	"/v1/namespaces/{namespace}/events",
	"/v1/namespaces/{namespace}/tasks",
	"/v1/keys",
	"/v1/cli-auth/sessions/{id}",
	"/v1/hooks/{token}",
	"/v1/system/config",
	"/v1/console/events",
];

const ABSENT_PATH = "/v1/" + "keys-v3-legacy";
const DECISION_FIXTURE = "| V4-D6 | 有限保留与引用完整性 |\n| V4-D7 | 推送域整体退役 |";

export function selfTestCases() {
	return [
		{
			name: "green: 存在的端点",
			src: "POST /v1/keys 新建 Key",
			want: [],
		},
		{
			name: "green: 带 {param} 的 v4 入口",
			src: "POST /v1/namespaces/{namespace}/events",
			want: [],
		},
		{
			name: "green: 具体值落在 {param} 位上（hook token）",
			src: "回调地址形如 /v1/hooks/src_xxx",
			want: [],
		},
		{
			name: "green: query string 不算路径差异",
			src: "GET /v1/console/events?limit=50&cursor=abc",
			want: [],
		},
		{
			name: "green: 行尾标点/尾斜杠被归一化",
			src: "见 /v1/keys.",
			want: [],
		},
		{
			name: "red（变异）：已删除的 /v1/notify",
			src: "携带 Key POST /v1/notify。",
			want: ["doc-endpoint-missing"],
		},
		{
			name: "red（变异）：已下线的扁平 /v1/events",
			src: "用 POST /v1/events 提交第一个。",
			want: ["doc-endpoint-missing"],
		},
		{
			name: "red: 不存在的子路径（前缀对不上不算通过）",
			src: "GET /v1/keys/abc/extra",
			want: ["doc-endpoint-missing"],
		},
		{
			name: "green: 同一行「已废弃」+ 决策号 ⇒ 历史提及",
			src: "（已废弃，V4-D7）POST /v1/notify → 改用 POST /v1/namespaces/{namespace}/events",
			want: [],
		},
		{
			name: "green: 整段 historical 标记带决策号",
			src: `<!-- ${HIST_START} V4-D7 · v3 快照 -->\n| POST /v1/notify | 旧入口 |\n<!-- ${HIST_END} -->`,
			want: [],
		},
		{
			name: "red: 历史区结束后立刻恢复判红",
			src: `<!-- ${HIST_START} V4-D7 -->\nPOST /v1/notify\n<!-- ${HIST_END} -->\nPOST /v1/notify`,
			want: ["doc-endpoint-missing"],
		},
		{
			name: "red: 决策号写法合法但索引里没有（V4-D99）",
			src: `（已废弃，V4-D99）POST ${ABSENT_PATH}`,
			want: ["doc-endpoint-missing"],
			decisions: DECISION_FIXTURE,
		},
		{
			name: "green: 决策号在索引里 ⇒ 历史提及成立",
			src: `（已废弃，V4-D7）POST ${ABSENT_PATH}`,
			want: [],
			decisions: DECISION_FIXTURE,
		},
		{
			name: "red: 历史区标记的决策号不在索引里",
			src: `<!-- ${HIST_START} V4-D99 -->\nPOST ${ABSENT_PATH}\n<!-- ${HIST_END} -->`,
			want: [],
			wantMarkers: 1,
			decisions: DECISION_FIXTURE,
		},
		{
			name: "green: 历史区标记的决策号在索引里",
			src: `<!-- ${HIST_START} V4-D7 -->\nPOST ${ABSENT_PATH}\n<!-- ${HIST_END} -->`,
			want: [],
			decisions: DECISION_FIXTURE,
		},
		{
			name: "red: 历史区标记没闭合（fail-loud）",
			src: `<!-- ${HIST_START} V4-D7 -->\nPOST /v1/notify`,
			want: [],
			wantMarkers: 1,
		},
		{
			name: "green: HTML 注释里的端点不是教学文案",
			src: "<!-- 旧入口 POST /v1/notify 已删除 -->\n<p>hi</p>",
			want: [],
			html: true,
		},
		{
			name: "green: <script> 里拼的路径是客户端代码",
			src: '<div>x</div>\n<script>\nfetch("/v1/notify", {});\n</script>',
			want: [],
			html: true,
		},
		{
			name: "red: script 之外同样的字符串要判红",
			src: '<div>x</div>\n<p>POST /v1/notify</p>\n<script>\nfetch("/v1/keys");\n</script>',
			want: ["doc-endpoint-missing"],
			html: true,
		},
		{
			name: "green: /v1/ 版本前缀本身不是端点",
			src: "所有动态接口带 /v1/ 前缀",
			want: [],
		},
		{
			name: "green: 守卫侧登记的归档件（reason + witness）整篇豁免",
			src: "# 历史快照\nPOST /v1/notify",
			want: [],
			archive: { reason: "交付报告原件", witness: "历史快照" },
		},
		{
			name: "red: snapshot-doc: 不再豁免整篇（它只豁免 check-annotations 的计数棘轮）",
			src: "# 体检快照\n> snapshot-doc: 2026-11-19 的数字定格\nPOST /v1/notify",
			want: ["doc-endpoint-missing"],
		},
		{
			name: "red: 文档自己写 frozen-doc 也不豁免（豁免只能登记在守卫侧的 ARCHIVE_DOCS）",
			src: "> frozen-doc: 2026-11-19 的原件定格\nPOST /v1/notify",
			want: ["doc-endpoint-missing"],
		},
		{
			name: "red: ARCHIVE_DOCS 登记的证人不在文件里 ⇒ 豁免过期",
			src: "POST /v1/notify",
			want: [],
			wantMarkers: 1,
			archive: { reason: "交付报告原件", witness: "历史快照" },
		},
		{
			name: "red: ARCHIVE_DOCS 登记没豁免任何引用 ⇒ 删掉这条登记",
			src: "POST /v1/keys",
			want: [],
			wantMarkers: 1,
			archive: { reason: "交付报告原件", witness: "POST" },
		},
		{
			name: "green: 同一行在路径之前明确否定（不新增） ⇒ 不是端点引用",
			src: "不新增 `/v1/notify`、`/v1/events` 或旧路径兼容alias",
			want: [],
		},
		{
			name: "red: 否定词在路径之后不算（不能事后补一块牌子）",
			src: "POST /v1/notify 不新增",
			want: ["doc-endpoint-missing"],
		},
		{
			name: "red: 否定词在上一行不算（逐行判定，不逐段）",
			src: "不新增这些别名：\nPOST /v1/notify",
			want: ["doc-endpoint-missing"],
		},
		{
			name: "green: 否定只对「引用不存在」生效（真端点照常算解析成功）",
			src: "不新增 POST /v1/keys",
			want: [],
		},
	];
}

async function selfTest() {
	let failed = 0;
	const check = (ok, label, detail = "") => {
		console.log(`${ok ? "✅" : "❌"} ${label}${ok ? "" : ` —— ${detail}`}`);
		if (!ok) failed += 1;
	};

	for (const c of selfTestCases()) {
		const r = scanDoc(c.html ? "fixture.html" : "fixture.yaml", c.src, SPEC_FIXTURE, c.archive ?? null, c.decisions ?? null);
		const got = r.findings.map(() => "doc-endpoint-missing");
		const ok = JSON.stringify(got) === JSON.stringify(c.want) && (r.markerErrors.length === (c.wantMarkers ?? 0));
		check(ok, c.name, `want ${JSON.stringify(c.want)} markers=${c.wantMarkers ?? 0}, got ${JSON.stringify(got)} markers=${r.markerErrors.length}`);
	}

	const contractInTable = archiveProblems(new Map([[`${ACTIVE_CONTRACT_PREFIX}CONTRACT.md`, { reason: "交付报告原件", witness: "历史快照" }]]));
	check(contractInTable.length === 1 && contractInTable[0].includes("活契约"), "red: 活契约 docs/contracts/v4/ 登记进 ARCHIVE_DOCS ⇒ 判红", JSON.stringify(contractInTable));
	const noWitness = archiveProblems(new Map([["docs/reports/x.md", { reason: "交付报告原件" }]]));
	check(noWitness.length === 1, "red: ARCHIVE_DOCS 条目缺 reason/witness ⇒ 判红", JSON.stringify(noWitness));
	check(archiveProblems().length === 0, "green: 真实 ARCHIVE_DOCS 不含活契约、每条都有 reason 与 witness", JSON.stringify(archiveProblems()));

	const arc = scanDoc("fixture.yaml", "POST /v1/notify", SPEC_FIXTURE, { reason: "交付报告原件", witness: "历史快照" });
	check(arc.archived === 1 && arc.markerErrors.length === 1, "ARCHIVE_DOCS 的证人不在文件里 ⇒ 登记过期", JSON.stringify(arc));
	const arcOk = scanDoc("fixture.yaml", "# 历史快照\nPOST /v1/notify", SPEC_FIXTURE, { reason: "交付报告原件", witness: "历史快照" });
	check(arcOk.archived === 1 && arcOk.markerErrors.length === 0 && arcOk.findings.length === 0, "ARCHIVE_DOCS 登记齐备 ⇒ 豁免生效", JSON.stringify(arcOk));

	// 行号必须指向真实行（不能是一句「某处」）
	const lr = scanDoc("fixture.yaml", "ok\n\nPOST /v1/notify", SPEC_FIXTURE);
	check(lr.findings.length === 1 && lr.findings[0].line === 3, "findings 带真实行号", JSON.stringify(lr.findings));

	// 基路径（页面脚本里的 /v1/system/）指向一棵子树，不算端点缺失
	const base = scanDoc("fixture.yaml", "前缀 /v1/system/ 下", SPEC_FIXTURE);
	check(base.findings.length === 0, "green: 基路径 /v1/system/ 允许", JSON.stringify(base.findings));

	// 下限自证：三项下限任意一项归零都必须判「检查面不足」
	const f0 = floorProblems({ specPaths: 0, files: 0, tokens: 0 });
	check(f0.length === 3, "下限：0/0/0 三项全红", JSON.stringify(f0));
	const fOk = floorProblems({ specPaths: 100, files: 30, tokens: 200 });
	check(fOk.length === 0, "下限：正常规模不误报", JSON.stringify(fOk));

	// spec 侧 fail-loud：paths 块里出现无法识别的行必须报错，而不是静默少算
	const bad = parseSpecPaths("paths:\n  /v1/a:\n    get: {}\n  not-a-path\n");
	check(bad.errs.length >= 1 && bad.paths.length === 1, "spec: paths 块内坏行 fail-loud", JSON.stringify(bad));
	const noPaths = parseSpecPaths("openapi: 3.1.0\ninfo: {}\n");
	check(noPaths.errs.length >= 1, "spec: 没有 paths 块 ⇒ 报错", JSON.stringify(noPaths));
	const good = parseSpecPaths("paths:\n  /v1/a:\n    get: {}\n  # 注释\n\n  /v1/b:\n    post: {}\ncomponents: {}\n");
	check(good.paths.length === 2 && good.errs.length === 0, "spec: 正常解析两条路径", JSON.stringify(good));

	const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
	const realDecisionText = await loadDecisionText(root);
	const realDecisionIds = new Set(decisionIdsIn(realDecisionText));
	check(realDecisionIds.size >= DECISION_MIN_IDS && decisionIdFound("V4-D7", realDecisionText), "真实决策索引能解析出 V4-D7 且条数够下限", `${realDecisionIds.size} 个 / ${[...realDecisionIds].join(",")}`);

	// 本仓库真实事实源能被解析（防「fixture 绿、真文件解析为空」）
	const real = await loadSpecPaths(root);
	check(real.paths.length >= FLOORS.specPaths && real.errs.length === 0, "真实 api/*.yaml 解析通过", `${real.paths.length} 条 / errs=${JSON.stringify(real.errs)}`);

	return failed === 0;
}

const isDirectRun = runsAsMain(import.meta.url);
if (isDirectRun) {
	if (process.argv.includes("--self-test")) {
		selfTest()
			.then((passed) => process.exit(passed ? 0 : 1))
			.catch((e) => {
				console.error(e);
				process.exit(2);
			});
	} else {
		main().catch((e) => {
			console.error(e);
			process.exit(2);
		});
	}
}
