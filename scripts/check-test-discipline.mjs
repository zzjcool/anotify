#!/usr/bin/env node
/**
 * 测试纪律棘轮守卫（docs/lint-guards.md · L3）
 *
 * 为什么需要它 —— 四条线，每条都对应真实返工，不是「最佳实践」清单：
 *
 *   ① `waitForTimeout` 当成「就绪」用：`edc71233` / `44184536` 里 e2e 等抽屉动画
 *      用的是 `await page.waitForTimeout(300)`，随后 `mouse.wheel` 打在**抽屉**上
 *      （不是页面），`window.scrollY` 恒为 0，于是「页面不可滚动」这个断言成立 ——
 *      一次静默的错误结论。等待必须是有条件的（等元素/等状态），不是等时间。
 *   ② `.catch(() => {})` 吞掉等待失败后继续断言半渲染 DOM：等待超时 → 异常被吞 →
 *      后面的断言跑在一个**没渲染完**的页面上，红的绿的都是假的。全仓 33 处这种
 *      「无理由标注」的空 catch，就是这么攒起来的。
 *   ③ `t.Skip` 静默跳过：`internal/server/static_test.go` 三个产物级守卫曾在 dist
 *      不存在时直接 skip，`go test` 输出仍然是 `ok`（#965 改成默认 `t.Fatalf`，只剩
 *      显式 `SKIP_DIST=1`）。「跳过」和「通过」在 CI 里长得一模一样 —— 最贵的一种假绿。
 *   ④ 裸标签定位器 + `.first()`：`d910474b` / `588f075a` 用
 *      `locator("button").first()` 把「真的命中了两个按钮」（结构回归）静默降级成
 *      「点了第一个」。选择器越宽测试越安全，回归越看不见。
 *
 * 判据（棘轮 ratchet，全部纯静态、零 npm 依赖）：另加三条判据 —— `test-race` 目标必须存在且被 CI 引用，`t.Parallel()` 只许出现在 `PARALLEL_ALLOWLIST` 登记过的文件里（#946），`for … range` 循环体里裸 `t.Setenv` 的形态（#1077）
 *
 *   1. `scripts/e2e/**\/*.mjs` 的 `waitForTimeout(`                      ≤ BASELINE.waitForTimeout
 *   2. 同目录 `.catch(() => {})` / `.catch(()=>{})` / `.catch(() => null)` ≤ BASELINE.swallowCatch
 *   3. `internal/**\/*_test.go` 的 `t.Skip(` / `t.Skipf(`                 ≤ BASELINE.testSkip
 *      且**每一处**都必须在 SKIP_ALLOWLIST 里登记理由；未登记的新增点必红
 *   4. 同目录 `time.Sleep(`                                              ≤ BASELINE.timeSleep
 *   5. `scripts/e2e/**\/*.mjs` 里「裸标签选择器 + 紧跟 `.first()`/`.nth(`」 ≤ BASELINE.bareTagFirstNth；
 *      `internal/**` + `cmd/**` 的 `for … range` 循环体里裸 `t.Setenv(` / `os.Setenv(` / `t.Chdir(` ≤ BASELINE.loopEnvAssign
 *      （同循环的 `t.Run(` 闭包内的不算；每个子测试自己 set/restore 才是隔离，#1077）
 *   6. **双向棘轮**：当前值**低于**基线也红（「已改善，请同步下调基线」）。
 *      基线一旦过期就变成下一次回归的挡箭牌；本仓已有这条纪律的范本 ——
 *      `internal/server/vocabulary_test.go:303`「白名单不许过期」。
 *
 * 口径（这是判据的一部分，别按印象读）：
 *   · 「计数」= **剥掉注释与字符串之后的**命中数。注释里的 `time.Sleep(`、
 *     字符串里的 `waitForTimeout(` 不算（见 --self-test ⑤⑥）。所以 `grep -c time.Sleep(`
 *     目前是 23，本守卫是 21 —— 差的那些是 `internal/server/backpressure_test.go:663` /
 *     `capability_gc_test.go:334` 的注释，它们在解释反例；`grep -c 'catch(() => {})'` 是 33，
 *     本守卫是 32 —— 差的那一条是 `scripts/e2e/lib/harness.mjs:285` 的注释，它在解释
 *     「调方一旦写 .catch(() => {}) 会拿到旧地址」。这两处「grep 多出来的」正是遮罩存在的理由。
 *   · 第 2 项只数「空 body」与「返回 null」两种形态；`.catch(() => false)` /
 *     `.catch(() => true)`（6 处）、body 里已经写了注释理由的 `.catch(() => { ... })`（2 处）
 *     不在判据内 —— 前者是「返回一个值」，后者已经写了理由。要扩判据就改这里 + 重置基线。
 *   · 第 5 项的「裸标签」= 选择器是**字符串字面量**且整体匹配 `^[a-z][a-z0-9]*$`
 *     （单标签、无 `#`/`.`/`[`/空格/组合符）。`locator('#pb-receipt a').first()`、
 *     `locator('a[href]')` 都不算，因为它们本来就该命中唯一一个；`locator(sel)` /
 *     `locator(ready)` 也不算 —— 变量不是「宽选择器」（这两处是实测出来的假阳性）。
 *     `page.click("button")` 这类动作调用也在「裸标签定位器」的识别面里，但判据要求
 *     **紧跟 `.first()/.nth(`** 才算命中。
 *   · 扫描范围剔除 `node_modules/`、`.pi` 系列目录、`_tmp_` 系列、`vendor/`、`.git/`。
 *
 * 用法：
 *   node scripts/check-test-discipline.mjs               # 跑守卫（CI 用这个）
 *   node scripts/check-test-discipline.mjs --self-test   # 守卫自身的红/绿双侧自证（内存 fixture）
 *   node scripts/check-test-discipline.mjs --help
 *
 * 退出码：0 = 全部判据吻合基线且竞态元断言成立；1 = 有一项判据不成立（超基线/低于基线/未登记的 skip 或 helper/文件数过少/test-race 目标或 CI 引用缺失）；
 *         2 = 用法错误（未知参数）或读不到 Makefile / 工作流。
 *
 *
 * 边界（明确不做）：
 *   · 不做语法树分析：判据是「形态计数」，宁可少抓一种写法，也不做会误报的启发式。
 *   · 不做语义判断：`.catch(() => null)` 也可能真的是合法兜底 —— 它的成本是「证明一次」，
 *     不是「一定错」。要放行就把计数降到基线以下并**同步下调 BASELINE**（守卫会提醒）。
 *   · 不联网、不依赖仓库外状态、不读写任何被测文件。
 *
 *   （55 个 e2e mjs / 201 个 internal 测试文件）。
 *   复现命令（与脚本口径一致，剥注释后的值）见每项注释里的 grep 基线命令。
 */
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/* ============================ 基线与登记表 ============================ */

/**
 * 棘轮基线（实测值，见头注释的日期与命令）。
 * 只允许**下调**：改善后守卫会红并提示同步下调，这是刻意的 —— 基线过期 = 下一次回归
 * 的挡箭牌。
 */
export const BASELINE = {
	// grep -rn 'waitForTimeout(' scripts/e2e --include='*.mjs' | wc -l  → 21；
	// V4-D7 删掉 receivers 页用例后为 19（真实减少，同批下调）；#1215 删掉套件里「只认 ERR_ABORTED」的重试退避后为 18
	waitForTimeout: 18,
	// grep -rn 'catch(() => {})' → 33，'catch(() => null)' → 7，共 40；其中 3 条出现在
	// 注释里（harness.mjs:285 的 `.catch(() => {})`，f3-ui-cases.mjs:854/859 的
	// `.catch(()=>{})`）都在解释反例 —— 剥注释后 32 + 7 = 39；V4-D7 后 34，#591 后 33；#1215 后 32
	swallowCatch: 32,
	// grep -rnE 't\.Skipf?\(' internal --include='*_test.go' | wc -l → 1（#965 把 dist 缺失从静默跳过改成默认失败，只剩 SKIP_DIST=1）
	testSkip: 1,
	// grep -rn 'time.Sleep(' internal --include='*_test.go' | wc -l → 23，剥掉
	// backpressure_test.go:663 / capability_gc_test.go:334 的注释后 21（本守卫口径；#947 删掉轮询的 2200ms sleep）
	timeSleep: 21,
	// 裸标签 + .first()/.nth(；实测点：f3-source.mjs:145/147、f3-i18n-cases.mjs:139
	bareTagFirstNth: 3,
	loopEnvAssign: 0, // #1077：range 循环体里裸 t.Setenv/os.Setenv/t.Chdir（不在同循环的 t.Run 闭包内）；两处已抽子测试，故 0
	// @count node scripts/check-test-discipline.mjs —— 判据：函数体里只有错误存在性断言（见 scanAssertionShapes）
	errNilOnly: 120,
	// @count node scripts/check-test-discipline.mjs —— 每条命中都要在 ASSERTION_HELPER_ALLOWLIST 登记 helper 名 + 理由
	assertionInHelper: 53,
};

/** 判据名（打印用），顺序即判据顺序。 */
export const ITEMS = [
	{ key: "waitForTimeout", name: "e2e/waitForTimeout" },
	{ key: "swallowCatch", name: "e2e/swallow-catch" },
	{ key: "testSkip", name: "go/t.Skip" },
	{ key: "timeSleep", name: "go/time.Sleep" },
	{ key: "bareTagFirstNth", name: "e2e/bare-tag-first-nth" },
	{ key: "loopEnvAssign", name: "go/loop-env-assign" },
	{ key: "errNilOnly", name: "go/err-nil-only" },
	{ key: "assertionInHelper", name: "go/assertion-in-helper" },
];

export const ASSERTION_HELPER_ALLOWLIST = [
	{ helper: "assertCode", reason: "断言错误的领域码（pkgspec.Code），不是「有没有错」；自测 TestAssertCodeHelperSelfTest* 三态：绿侧无记录、没有错误时红、码不符时红" },
	{ helper: "uploadAssertError", reason: "断言状态码 + 错误体 reason，并把「一次 artifact 写都没发生」作为同一判据" },
	{ helper: "trReason", reason: "断言 Status 信封的 kind + reason 两字段；自测 TestTRReasonHelperSelfTest* 覆盖码不符/缺 reason/kind 错三种红态" },
	{ helper: "nsrReason", reason: "断言 Status 信封的 reason + kind；自测 TestNSRReasonHelperSelfTest* 覆盖码不符/缺 reason/kind 错三种红态" },
	{ helper: "wantStatus", reason: "断言响应状态码并解码正文（码不符即红），后续字段断言在同一 doc 上继续" },
	{ helper: "fatalIfProblems", reason: "把 problems 非空直接判红（一致性检查必须零问题），不是只看退出码" },
	{ helper: "assertStepUpQuotaTrips", reason: "断言复核配额被真实触发（限流态），不是「没崩」" },
	{ helper: "cronProbeNextN", reason: "用真实 cron 迭代算出 N 次触发点再断言单调/间隔，判据在 helper 内部" },
	{ helper: "testNodeFullChain", reason: "端到端链条（冷启动→派发→租约→结果→日志→重连）逐段断言，缺一段即红" },
	{ helper: "testSelfCheck", reason: "断言升级自检的结论与二进制保留事实" },
	{ helper: "requireInvariantPanic", reason: "断言 debug 构建下违反具名不变量必须 panic，且 panic 消息带该不变量名（recover + strings.Contains）；不 panic / 消息不符都 t.Fatalf，判据全在 helper 内" },
	{ helper: "assertPayloadPrune", reason: "断言 payload 剪枝后的具体键集合" },
	{ helper: "downloadAssertStatus", reason: "断言 artifact 下载的状态码 + 未发生字节读取" },
	{ helper: "pageProbeCheckError", reason: "断言分页探针的错误被显式返回（不是吞掉后假绿）" },
	{ helper: "cronProbeDailyProblem", reason: "断言每日触发的次数与时刻约束，判据在 helper 内部" },
	{ helper: "assertReservationRejectedOnDimension", reason: "断言预约因指定维度被拒，不是「随便报了个错」" },
	{ helper: "runInstallFailureContract", reason: "断言安装失败时服务被还原且退出码/码位符合契约" },
	{ helper: "runHeartbeatLeaseAckReceipt", reason: "断言租约回执配对的 wire 事实" },
	{ helper: "waitUntil", reason: "有上界的轮询并断言最终态（超时即红），用于异步组队/回收事实" },
	{ helper: "", reason: "这些用例把断言留在生产式流程里（property/differential 的 failure 回调、t.Run 派发、外部断言库），函数体本身没有 t.Error/Fatal 调用" },
];

/**
 * `t.Skip` 登记表：**每一处**跳过都必须在这里登记理由。
 * 匹配方式 = 同文件 + 行文本（空白折叠后）包含 `match`；所以行号漂移不会假红，
 * 但「跳过理由被改写」会红（提醒你同步登记）。
 * 未被任何命中点用到的条目 = 过期条目 = 红（`vocabulary_test.go:303` 的纪律）。
 */
export const SKIP_ALLOWLIST = [
	{
		file: "internal/server/static_test.go",
		match: "SKIP_DIST=1：显式跳过 dist 侧守卫",
		reason:
			"#965：dist 缺失默认 t.Fatalf（先 make fe），只有显式 SKIP_DIST=1 才走到这里；skip 文案点名了本次没验的东西（入口产物名单 / ETag / 304 / 416 / gzip），不再有「静默绿」",
	},
];

/**
 * 扫描文件数下限（反假绿：解析出 0 文件 = 守卫失明，不是绿）。
 * 判定是「**不得少于**下限」而不是「等于」：并行开发每天都在加文件，等于会天天假红；
 * 少了下限则一定是有文件没被解析（过滤写错、目录改名、读失败）—— 那才是真问题。
 */
export const MIN_SCANNED_FILES = {
	// find scripts/e2e -name '*.mjs' | wc -l → 55（2026-11-16 实测）
	e2e: 55,
	// find internal -name '*_test.go' | wc -l → 201（2026-11-16 实测；随后兄弟任务又加 1 个）
	go: 201,
};

export const RACE_TARGET = "test-race";
export const RACE_WORKFLOW = ".github/workflows/ci.yml";
export const RACE_DETECTOR = "scripts/test-race-detector.sh";
export const RACE_PACKAGES = [
	"./internal/ws/...",
	"./cmd/anode/internal/runner/...",
	"./internal/resultspool/...",
	"./internal/source/...",
];

function recipeAfter(makefile, head) {
	const rest = makefile.slice(head.index + head[0].length);
	const m = /^(?:\t[^\n]*\n?)+/.exec(rest);
	return m ? m[0] : "";
}

export function checkRaceTarget({ makefile = "", ci = "", detectorPresent = null } = {}) {
	const issues = [];
	const head = new RegExp(`^${RACE_TARGET}:[^\\n]*\\n`, "m").exec(makefile);
	if (!head) {
		issues.push({
			kind: "race-target-missing",
			subject: RACE_TARGET,
			message: `Makefile 里没有 ${RACE_TARGET} 目标 —— nightly 的竞态检测面整个消失`,
		});
	} else {
		const recipe = recipeAfter(makefile, head);
		const runsDetector = recipe
			.split("\n")
			.some((l) => !l.trim().startsWith("#") && l.includes(RACE_DETECTOR));
		if (!runsDetector || detectorPresent === false) {
			issues.push({
				kind: "race-detector-missing",
				subject: RACE_DETECTOR,
				message: `${RACE_TARGET} 的 recipe 不再真的执行 ${RACE_DETECTOR}：检测器活性没人证明，-race 空转也只报 ok`,
			});
		}
		if (!/go test[^\n]*\s-race\b/.test(recipe)) {
			issues.push({
				kind: "race-target-no-flag",
				subject: RACE_TARGET,
				message: `${RACE_TARGET} 的 recipe 里没有 -race：目标还在，检测器没开`,
			});
		} else {
			for (const pkg of RACE_PACKAGES) {
				if (recipe.includes(pkg)) continue;
				issues.push({
					kind: "race-target-package-missing",
					subject: pkg,
					message: `${RACE_TARGET} 不再覆盖 ${pkg}（包删了/改名了就同步改 RACE_PACKAGES，别静默缩小检测面）`,
				});
			}
		}
	}
	const ranInCi = ci
		.split("\n")
		.map((l) => l.trim())
		.some((l) => l && !l.startsWith("#") && /(?:^|\s)make\s+test-race(?=\s*(?:#|&&|$))/.test(l));
	if (!ranInCi) {
		issues.push({
			kind: "race-ci-missing",
			subject: RACE_WORKFLOW,
			message: `没有一处 CI 步骤跑 make ${RACE_TARGET} —— 目标存在但没人执行它（nightly 是唯一出口）`,
		});
	}
	return issues;
}

/** 剔除的目录段（非目标目录，避免误报与拖慢）。 */
export const EXCLUDED_SEGMENTS = [
	/^node_modules$/,
	/^vendor$/,
	/^\.git$/,
	/^\.pi/, // .pi / .pi-orchestrator / .pi-subagents …
	/^_tmp_/, // 临时工作目录 _tmp_pbvalidate 之类
];

/* ============================ 纯函数：词法遮罩 ============================ */

const REGEX_PREV_CHARS = new Set("(,=:[!&|?{};+-*%~^<>".split(""));
const REGEX_PREV_WORDS = new Set([
	"return", "typeof", "case", "in", "of", "new", "delete", "void",
	"instanceof", "do", "else", "yield", "await",
]);

function skipQuoted(text, i) {
	const quote = text[i];
	i++;
	while (i < text.length) {
		if (text[i] === "\\") {
			i += 2;
			continue;
		}
		if (text[i] === quote) return i + 1;
		i++;
	}
	return i;
}

function skipRegex(text, i) {
	i++; // 跳过起始 `/`
	let inClass = false;
	while (i < text.length) {
		const c = text[i];
		if (c === "\\") {
			i += 2;
			continue;
		}
		if (c === "\n") return i; // 正则不能跨行：说明这不是正则，退回原样
		if (c === "[") inClass = true;
		else if (c === "]") inClass = false;
		else if (c === "/" && !inClass) return i + 1;
		i++;
	}
	return i;
}

/**
 * maskCode(text, lang) —— 返回与 text 等长的 Uint8Array：
 * 1 = 真正的代码字符，0 = 注释 / 字符串 / 模板字面量 / 正则字面量的内容。
 *
 * 为什么要遮罩而不是用 grep：注释里写 `time.Sleep(` 是在解释反例，不该计入棘轮；
 * 字符串里写 `waitForTimeout(` 是文档/fixture，也不该计入。**误报会让开发者
 * 去改注释来"过守卫"**，那是把守卫变成噪音的第一步。
 *
 * 换行符属于代码（mask=1），这样行号/列号不会漂。
 */
export function maskCode(text, lang = "js") {
	const n = text.length;
	const mask = new Uint8Array(n);
	const isGo = lang === "go";
	// 容器栈：code（普通代码 / 模板的 ${} 表达式）与 template（模板字面量正文）
	const stack = [{ kind: "code" }];
	let i = 0;
	let prev = ""; // 上一个非空白代码字符（判断 `/` 是除号还是正则）
	let lastWord = ""; // 上一个标识符（判断 return /re/ 这类）

	while (i < n) {
		const top = stack[stack.length - 1];
		const c = text[i];

		if (top.kind === "template") {
			if (c === "\\") {
				i += 2;
				continue;
			}
			if (c === "`") {
				stack.pop();
				prev = "`";
				lastWord = "";
				i++;
				continue;
			}
			// Go 的 raw string 没有插值，整段当字符串正文跳过
			if (!isGo && c === "$" && text[i + 1] === "{") {
				stack.push({ kind: "code", template: true, depth: 0 });
				prev = "{";
				lastWord = "";
				i += 2;
				continue;
			}
			i++;
			continue;
		}

		// ---- code ----
		if (c === "/" && text[i + 1] === "/") {
			while (i < n && text[i] !== "\n") i++;
			continue;
		}
		if (c === "/" && text[i + 1] === "*") {
			i += 2;
			while (i < n && !(text[i] === "*" && text[i + 1] === "/")) i++;
			i += 2;
			continue;
		}
		if (c === '"' || c === "'") {
			i = skipQuoted(text, i);
			prev = c;
			lastWord = "";
			continue;
		}
		if (c === "`") {
			stack.push({ kind: "template" });
			prev = "`";
			lastWord = "";
			i++;
			continue;
		}
		if (!isGo && c === "/" && (prev === "" || REGEX_PREV_CHARS.has(prev) || REGEX_PREV_WORDS.has(lastWord))) {
			i = skipRegex(text, i);
			prev = "/";
			lastWord = "";
			continue;
		}

		if (top.template) {
			if (c === "{") top.depth++;
			else if (c === "}") {
				if (top.depth === 0) {
					stack.pop();
					prev = "}";
					lastWord = "";
					i++;
					continue;
				}
				top.depth--;
			}
		}

		mask[i] = 1;
		if (/[A-Za-z0-9_$]/.test(c)) {
			lastWord = i > 0 && /[A-Za-z0-9_$]/.test(text[i - 1]) ? lastWord + c : c;
		} else {
			lastWord = "";
		}
		if (!/\s/.test(c)) prev = c;
		i++;
	}
	return mask;
}

/* ============================ 纯函数：扫描 ============================ */

function lineStarts(text) {
	const starts = [0];
	for (let i = 0; i < text.length; i++) if (text[i] === "\n") starts.push(i + 1);
	return starts;
}

function position(starts, idx) {
	let lo = 0;
	let hi = starts.length - 1;
	while (lo < hi) {
		const mid = (lo + hi + 1) >> 1;
		if (starts[mid] <= idx) lo = mid;
		else hi = mid - 1;
	}
	return { line: lo + 1, col: idx - starts[lo] + 1 };
}

/** buildSource(path, text, lang) —— 扫描单元（纯函数，--self-test 直接喂内存字符串）。 */
export function buildSource(filePath, text, lang) {
	return { path: filePath, text, lang, mask: maskCode(text, lang), starts: lineStarts(text) };
}

function hitAt(src, idx, snippet) {
	const { line, col } = position(src.starts, idx);
	return { path: src.path, line, col, snippet };
}

/** 逐个正则扫（只认遮罩为代码的命中点）。 */
function scanPattern(sources, regexes) {
	const hits = [];
	for (const src of sources) {
		for (const re of regexes) {
			re.lastIndex = 0;
			let m;
			while ((m = re.exec(src.text)) !== null) {
				if (m[0].length === 0) {
					re.lastIndex++;
					continue;
				}
				if (src.mask[m.index] !== 1) continue; // 注释/字符串里：不算
				hits.push(hitAt(src, m.index, m[0].trim()));
			}
		}
	}
	return hits.sort((a, b) => (a.path === b.path ? a.line - b.line : a.path < b.path ? -1 : 1));
}

/** ① e2e 的 `waitForTimeout(` */
export function scanWaitForTimeout(sources) {
	return scanPattern(sources, [/waitForTimeout\s*\(/g]);
}

/** ② e2e 的吞异常 catch（空 body / 返回 null） */
export function scanSwallowedCatch(sources) {
	return scanPattern(sources, [
		/\.catch\(\s*\(\s*\)\s*=>\s*\{\s*\}\s*\)/g,
		/\.catch\(\s*\(\s*\)\s*=>\s*null\s*\)/g,
	]);
}

/** ③ go 测试里的 `t.Skip(` / `t.Skipf(` */
export function scanTestSkips(sources) {
	return scanPattern(sources, [/\bt\.Skipf?\s*\(/g]);
}

/** ④ go 测试里的 `time.Sleep(` */
export function scanTimeSleep(sources) {
	return scanPattern(sources, [/\btime\.Sleep\s*\(/g]);
}

export const LOOP_ENV_CALLS = [/\bt\.Setenv\s*\(/g, /\bos\.Setenv\s*\(/g, /\bt\.Chdir\s*\(/g];
export const RUN_CALL = /\bt\.Run\s*\(/g;

function maskedSlice(src, from, to) {
	let out = "";
	for (let i = from; i < to; i++) out += src.mask[i] === 1 ? src.text[i] : " ";
	return out;
}

function matchingBrace(src, open) {
	let depth = 0;
	for (let i = open; i < src.text.length; i++) {
		if (src.mask[i] !== 1) continue;
		const c = src.text[i];
		if (c === "{") depth++;
		else if (c === "}") {
			depth--;
			if (depth === 0) return i;
		}
	}
	return -1;
}

function nextCodeIndex(src, from) {
	for (let i = from; i < src.text.length; i++) if (src.mask[i] === 1 && !/\s/.test(src.text[i])) return i;
	return -1;
}

export function rangeLoopBodies(src) {
	const bodies = [];
	const forRe = /\bfor\b/g;
	let m;
	while ((m = forRe.exec(src.text)) !== null) {
		if (src.mask[m.index] !== 1) continue;
		let from = m.index + 3;
		for (;;) {
			const open = nextCodeIndex(src, from);
			if (open < 0) break;
			if (src.text[open] === ";" || src.text[open] === "}") break;
			if (src.text[open] !== "{") {
				from = open + 1;
				continue;
			}
			const header = maskedSlice(src, m.index, open);
			if (!/\brange\b/.test(header)) break;
			const close = matchingBrace(src, open);
			if (close < 0) break;
			const after = nextCodeIndex(src, close + 1);
			if (after >= 0 && src.text[after] === "{") {
				from = close + 1;
				continue;
			}
			bodies.push({ open, close });
			break;
		}
	}
	return bodies;
}

export function scanLoopEnvAssigns(sources) {
	const hits = [];
	const seen = new Set();
	for (const src of sources) {
		for (const body of rangeLoopBodies(src)) {
			const runSpans = [];
			RUN_CALL.lastIndex = body.open;
			let rm;
			while ((rm = RUN_CALL.exec(src.text)) !== null) {
				if (rm.index > body.close) break;
				if (src.mask[rm.index] !== 1) continue;
				const close = matchParen(src.text, src.mask, rm.index + rm[0].length - 1);
				if (close > rm.index) runSpans.push({ open: rm.index, close });
			}
			for (const re of LOOP_ENV_CALLS) {
				re.lastIndex = body.open;
				let m;
				while ((m = re.exec(src.text)) !== null) {
					if (m.index > body.close) break;
					if (src.mask[m.index] !== 1) continue;
					if (runSpans.some((s) => m.index > s.open && m.index < s.close)) continue;
					const hit = hitAt(src, m.index, m[0].trim());
					const key = `${hit.path}:${hit.line}:${hit.col}`;
					if (seen.has(key)) continue;
					seen.add(key);
					hits.push(hit);
				}
			}
		}
	}
	return hits.sort((a, b) => (a.path === b.path ? a.line - b.line : a.path < b.path ? -1 : 1));
}

export const PARALLEL_ALLOWLIST = [
	{
		file: "internal/inflight/guard_test.go",
		match: "t.Parallel()",
		reason: "Table 用例各用独立实例，仓库文件扫描只读；#1175 恢复并行",
	},
	{
		file: "internal/inflight/inflight_test.go",
		match: "t.Parallel()",
		reason: "Table 用例各用独立实例，仓库文件扫描只读；#1175 恢复并行",
	},
	{
		file: "internal/inflight/invariant_debug_test.go",
		match: "t.Parallel()",
		reason: "Table 用例各用独立实例，仓库文件扫描只读；#1175 恢复并行",
	},
	{
		file: "internal/inflight/invariant_release_test.go",
		match: "t.Parallel()",
		reason: "Table 用例各用独立实例，仓库文件扫描只读；#1175 恢复并行",
	},
	{
		file: "internal/protocol/artifact_transfer_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/deploy_frames_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/emit_frames_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/emit_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/env_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/fuzz_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/hash_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/join_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/logs_frames_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/node_endpoints_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/ops_frames_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/protocol_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/slot_frames_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/protocol/spec_enums_test.go",
		match: "t.Parallel()",
		reason: "纯帧编解码与封闭枚举，无 IO、无全局可变状态；#1175 恢复并行",
	},
	{
		file: "internal/schema/param_test.go",
		match: "t.Parallel()",
		reason: "纯 JSON Schema 校验，pattern 缓存自带锁；#1175 恢复并行",
	},
	{
		file: "internal/schema/ref_test.go",
		match: "t.Parallel()",
		reason: "纯 JSON Schema 校验，pattern 缓存自带锁；#1175 恢复并行",
	},
	{
		file: "internal/schema/schema_test.go",
		match: "t.Parallel()",
		reason: "纯 JSON Schema 校验，pattern 缓存自带锁；#1175 恢复并行",
	},
	{
		file: "internal/schema/validate_test.go",
		match: "t.Parallel()",
		reason: "纯 JSON Schema 校验，pattern 缓存自带锁；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/cron_property_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/cron_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/derived_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/envelope_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/match_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/name_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/outcomes_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/payloadschema_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/sourcespec/spec_test.go",
		match: "t.Parallel()",
		reason: "纯配置校验；poll 私网开关只在 poll_test.go 里顺序 set/restore，那份文件未并发化；#1175 恢复并行",
	},
	{
		file: "internal/yamldoc/internal_test.go",
		match: "t.Parallel()",
		reason: "纯文档序列化，无 IO、无全局状态；#1175 恢复并行",
	},
	{
		file: "internal/yamldoc/yamldoc_test.go",
		match: "t.Parallel()",
		reason: "纯文档序列化，无 IO、无全局状态；#1175 恢复并行",
	},
];
export const MIN_PARALLEL_SCAN_FILES = { internal: 400, cmd: 55 };

export function scanParallelCalls(sources) {
	return scanPattern(sources, [/\bt\.Parallel\s*\(\)/g]);
}

export function judgeParallel({
	sources = [],
	hits = [],
	allowlist = PARALLEL_ALLOWLIST,
	minFiles = MIN_PARALLEL_SCAN_FILES,
} = {}) {
	const issues = [];
	if (typeof minFiles === "number") {
		if (sources.length < minFiles) {
			issues.push({
				kind: "parallel-scan-too-few",
				subject: "internal+cmd",
				message: `只扫到 ${sources.length} 个测试文件（下限 ${minFiles}）—— 扫描面失明时「没人用 t.Parallel()」不是结论`,
			});
		}
	} else {
		for (const [root, floor] of Object.entries(minFiles)) {
			const n = sources.filter((s) => s.path === root || s.path.startsWith(`${root}/`)).length;
			if (n >= floor) continue;
			issues.push({
				kind: "parallel-scan-too-few",
				subject: root,
				message: `${root} 下只扫到 ${n} 个测试文件（下限 ${floor}）—— 少一整棵树时「没人用 t.Parallel()」不是结论`,
			});
		}
	}
	const byPath = new Map(sources.map((s) => [s.path, s]));
	const used = new Set();
	for (const hit of hits) {
		const src = byPath.get(hit.path);
		const lineText = src ? normalizeWs(lineTextOf(src, hit.line)) : "";
		let matched = -1;
		allowlist.forEach((entry, idx) => {
			if (entry.file !== hit.path) return;
			if (!lineText.includes(normalizeWs(entry.match))) return;
			if (matched < 0) matched = idx;
		});
		if (matched < 0) {
			issues.push({
				kind: "parallel-unregistered",
				subject: hit.path,
				message: `${hit.path}:${hit.line} 用了 t.Parallel()，但没在 PARALLEL_ALLOWLIST 登记（#946：老文件一律不动，新文件登记后才放开）`,
			});
			continue;
		}
		used.add(matched);
	}
	allowlist.forEach((entry, idx) => {
		if (!normalizeWs(entry.reason)) {
			issues.push({
				kind: "parallel-allowlist-no-reason",
				subject: entry.file,
				message: `PARALLEL_ALLOWLIST 第 ${idx + 1} 条（${entry.file}）没写理由 —— 并发化的代价要写清才能豁免`,
			});
		}
		if (!used.has(idx)) {
			issues.push({
				kind: "parallel-allowlist-stale",
				subject: entry.file,
				message: `PARALLEL_ALLOWLIST 第 ${idx + 1} 条（${entry.file}：${entry.match}）已无对应 t.Parallel()，删掉这条过期豁免`,
			});
		}
	});
	return issues;
}

/* ---- ⑤ 裸标签选择器 + 紧跟 .first()/.nth( ---- */

const SELECTOR_METHODS = [
	"locatorAll", "locator",
	"waitForSelector", "waitForFunction",
	"dblclick", "dispatchEvent", "dragAndDrop",
	"click", "tap", "hover", "fill", "press", "type", "selectOption",
	"check", "uncheck", "isVisible", "isHidden", "textContent", "innerText",
	"getAttribute", "setInputFiles", "boundingBox", "focus", "blur",
];

/** 裸标签 = 单个 html 标签名（无 #/./[/空格/组合符）。 */
export function isBareTagSelector(selector) {
	return /^[a-z][a-z0-9]*$/.test(selector);
}

function matchParen(text, mask, open) {
	let depth = 0;
	for (let i = open; i < text.length; i++) {
		if (mask[i] !== 1) continue; // 字符串/注释里的括号不参与配对
		const c = text[i];
		if (c === "(") depth++;
		else if (c === ")") {
			depth--;
			if (depth === 0) return i;
		}
	}
	return -1;
}

function firstArgRaw(text, mask, open, close) {
	let depth = 0;
	for (let i = open + 1; i < close; i++) {
		if (mask[i] !== 1) continue;
		const c = text[i];
		if (c === "(" || c === "[" || c === "{") depth++;
		else if (c === ")" || c === "]" || c === "}") depth--;
		else if (c === "," && depth === 0) return text.slice(open + 1, i);
	}
	return text.slice(open + 1, close);
}

/**
 * unquoteLiteral —— 只接受**引号包住的字符串字面量**，其它返回 null。
 * 这条很关键：`locator(sel)` / `locator(ready)` 里的 `sel` 是变量，形如裸标签名
 * 但根本不是「宽选择器」——把它算进来就是假阳性（实测误报过 2 处：
 * f3-i18n-cases.mjs:35 的 `locator(sel)` 与 parent-repair-evidence.mjs:43 的
 * `locator(ready)`）。
 */
function unquoteLiteral(raw) {
	const s = raw.trim();
	if (s.length < 2) return null;
	const q = s[0];
	if (q !== '"' && q !== "'" && q !== "`") return null;
	if (s[s.length - 1] !== q) return null;
	return s.slice(1, -1);
}

function nextCodeToken(text, mask, from) {
	for (let i = from; i < text.length; i++) {
		if (mask[i] === 1 && !/\s/.test(text[i])) return i;
	}
	return -1;
}

/**
 * ⑤ 「裸标签定位器后紧跟 `.first()` / `.nth(`」。
 * 判据 = 选择器是裸标签（宽定位）**且**紧接着用 `.first()/.nth(` 取其中一个 ——
 * 这两件事同时出现，就等于「真的双命中」被静默降级成「点了第一个」。
 */
export function scanBareTagFirstNth(sources) {
	const callRe = new RegExp(`\\.\\s*(${SELECTOR_METHODS.join("|")})\\s*\\(`, "g");
	const hits = [];
	for (const src of sources) {
		const { text, mask } = src;
		callRe.lastIndex = 0;
		let m;
		while ((m = callRe.exec(text)) !== null) {
			if (mask[m.index] !== 1) continue;
			const open = m.index + m[0].length - 1;
			const close = matchParen(text, mask, open);
			if (close < 0) continue;
			const selector = unquoteLiteral(firstArgRaw(text, mask, open, close));
			if (selector === null || !isBareTagSelector(selector)) continue;
			const tok = nextCodeToken(text, mask, close + 1);
			if (tok < 0 || text[tok] !== ".") continue;
			const follow = /^\.\s*(first|nth)\s*\(/.exec(text.slice(tok));
			if (!follow) continue;
			hits.push(hitAt(src, m.index, `.${m[1]}(${selector}) → ${follow[1]}()`));
		}
	}
	return hits.sort((a, b) => (a.path === b.path ? a.line - b.line : a.path < b.path ? -1 : 1));
}

export const ASSERTION_METHODS = ["Fatal", "Fatalf", "Error", "Errorf", "Fail", "FailNow"];

const ERR_VALUE = /^(?:err[0-9]*|e)$/;
const ERR_TEXT = /^(?:err[0-9]*|e)(?:\.Error\(\)|\.String\(\))?$/;

export function testFunctions(src) {
	const out = [];
	const re = /\bfunc\s+(Test[A-Za-z0-9_]*)\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s+\*testing\.(?:T|TB)\s*\)\s*\{/g;
	let m;
	while ((m = re.exec(src.text)) !== null) {
		if (src.mask[m.index] !== 1) continue;
		const open = m.index + m[0].length - 1;
		const close = matchingBrace(src, open);
		if (close < 0) continue;
		out.push({ name: m[1], param: m[2], open, close });
	}
	return out;
}

function splitCallArgs(src, from, to) {
	const parts = [];
	let depth = 0;
	let start = from;
	for (let i = from; i < to; i++) {
		if (src.mask[i] !== 1) continue;
		const c = src.text[i];
		if (c === "(" || c === "[" || c === "{") depth++;
		else if (c === ")" || c === "]" || c === "}") depth--;
		else if (c === "," && depth === 0) {
			parts.push(src.text.slice(start, i).trim());
			start = i + 1;
		}
	}
	const tail = src.text.slice(start, to).trim();
	if (tail !== "" || parts.length > 0) parts.push(tail);
	return parts;
}

function isWeakAssertion(method, args) {
	if (method === "Fail" || method === "FailNow") return false;
	if (args.length === 0) return true;
	if (!method.endsWith("f")) return args.length === 1 && ERR_VALUE.test(args[0]);
	if (unquoteLiteral(args[0]) === null) return false;
	if (args.length === 1) return true;
	return args.length === 2 && (ERR_VALUE.test(args[1]) || ERR_TEXT.test(args[1]));
}

export function assertionCalls(src, from, to, param) {
	const re = new RegExp(`\\b${param}\\s*\\.\\s*(${ASSERTION_METHODS.join("|")})\\s*\\(`, "g");
	re.lastIndex = from;
	const out = [];
	let m;
	while ((m = re.exec(src.text)) !== null) {
		if (m.index >= to) break;
		if (src.mask[m.index] !== 1) continue;
		const open = m.index + m[0].length - 1;
		const close = matchParen(src.text, src.mask, open);
		if (close < 0 || close > to) continue;
		out.push({ index: m.index, method: m[1], weak: isWeakAssertion(m[1], splitCallArgs(src, open + 1, close)) });
	}
	return out;
}

export function helperCallPattern(helpers) {
	const names = [...helpers].sort((a, b) => b.length - a.length);
	if (names.length === 0) return null;
	return new RegExp(`\\b(${names.join("|")})\\s*\\(`, "g");
}

export function assertionHelperNames(testSources) {
	const candidates = [];
	const re = /\bfunc\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s/g;
	for (const src of testSources) {
		let m;
		re.lastIndex = 0;
		while ((m = re.exec(src.text)) !== null) {
			if (src.mask[m.index] !== 1) continue;
			if (/^(?:Test|Benchmark|Fuzz|Example)/.test(m[1])) continue;
			let open = -1;
			for (let i = m.index + m[0].length; i < src.text.length; i++) {
				if (src.mask[i] !== 1) continue;
				if (src.text[i] === "{") {
					open = i;
					break;
				}
				if (src.text[i] === ";") break;
			}
			if (open < 0) continue;
			const close = matchingBrace(src, open);
			if (close < 0) continue;
			const helperRe = new RegExp(`\\b${m[2]}\\s*\\.\\s*Helper\\s*\\(`);
			if (!helperRe.test(src.text.slice(open, close))) continue;
			candidates.push({ src, name: m[1], param: m[2], open, close });
		}
	}
	const names = new Set();
	for (const c of candidates) {
		if (assertionCalls(c.src, c.open, c.close, c.param).length > 0) names.add(c.name);
	}
	for (let round = 0; round < 4; round++) {
		let grown = false;
		for (const c of candidates) {
			if (names.has(c.name)) continue;
			const body = c.src.text.slice(c.open, c.close);
			for (const nested of names) {
				if (new RegExp(`\\b${nested}\\s*\\(\\s*${c.param}\\s*[,)]`).test(body)) {
					names.add(c.name);
					grown = true;
					break;
				}
			}
		}
		if (!grown) break;
	}
	return names;
}

export function scanAssertionShapes(sources, helpers = new Set()) {
	const errNilOnly = [];
	const assertionInHelper = [];
	const helperRe = helperCallPattern(helpers);
	const containsRe = /\bstrings\s*\.\s*Contains\s*\(/g;
	let weakContains = 0;
	let testFuncs = 0;
	for (const src of sources) {
		for (const fn of testFunctions(src)) {
			testFuncs++;
			const calls = assertionCalls(src, fn.open, fn.close, fn.param);
			const strong = calls.filter((c) => !c.weak).length;
			const weak = calls.length - strong;
			const where = { path: src.path, line: position(src.starts, fn.open).line, col: 1, snippet: fn.name };
			if (weak > 0 && strong === 0) {
				errNilOnly.push(where);
				continue;
			}
			if (calls.length === 0) {
				const used = [];
				if (helperRe) {
					helperRe.lastIndex = fn.open;
					let m;
					while ((m = helperRe.exec(src.text)) !== null) {
						if (m.index >= fn.close) break;
						if (src.mask[m.index] !== 1) continue;
						if (!used.includes(m[1])) used.push(m[1]);
					}
				}
				assertionInHelper.push({ ...where, helpers: used });
			}
			containsRe.lastIndex = fn.open;
			let m;
			while ((m = containsRe.exec(src.text)) !== null) {
				if (m.index >= fn.close) break;
				if (src.mask[m.index] === 1) weakContains++;
			}
		}
	}
	return { errNilOnly, assertionInHelper, weakContains, testFuncs };
}

/* ============================ 纯函数：棘轮判定 ============================ */

function normalizeWs(s) {
	return String(s ?? "").replace(/\s+/g, " ").trim();
}

function lineTextOf(src, line) {
	const { text, starts } = src;
	const start = starts[line - 1] ?? 0;
	const end = line < starts.length ? starts[line] - 1 : text.length;
	return text.slice(start, end);
}

/**
 * evaluate —— 棘轮判定（纯函数，--self-test 就是靠它做红/绿双侧自证）。
 *
 * 入参：
 *   sources  = buildSource 的数组（用于把 skip 命中点对到登记表行文本）
 *   counts   = { waitForTimeout, swallowCatch, testSkip, timeSleep, bareTagFirstNth, loopEnvAssign }
 *   skipHits = scanTestSkips 的命中点（未登记即红）
 *   baseline / allowlist / scanned / minScanned / items
 * 出参：{ rows, issues }；rows 每条判据一行（打印 `name: count / baseline`）。
 */
export function evaluate({
	sources = [],
	counts = {},
	baseline = BASELINE,
	skipHits = [],
	allowlist = SKIP_ALLOWLIST,
	assertionHits = [],
	helperAllowlist = ASSERTION_HELPER_ALLOWLIST,
	scanned = {},
	minScanned = MIN_SCANNED_FILES,
	items = ITEMS,
} = {}) {
	const rows = [];
	const issues = [];

	// ---- 反假绿：文件数下限 ----
	for (const [kind, min] of Object.entries(minScanned)) {
		const got = scanned[kind] ?? 0;
		if (got < min) {
			issues.push({
				kind: "files-too-few",
				subject: kind,
				message:
					got === 0
						? `扫描到 0 个 ${kind} 文件 —— 守卫失明，不是绿（路径/过滤写错了？）`
						: `只扫描到 ${got} 个 ${kind} 文件，低于下限 ${min} —— 解析漏文件即假绿`,
			});
		}
	}

	// ---- 双向棘轮（超也红、低也红） ----
	for (const item of items) {
		const count = counts[item.key] ?? 0;
		const base = baseline[item.key] ?? 0;
		let status = "ok";
		if (count > base) {
			status = "over";
			issues.push({
				kind: "over",
				subject: item.key,
				message: `${item.name}: ${count} > 基线 ${base}（新增了 ${count - base} 处）`,
			});
		} else if (count < base) {
			status = "under";
			issues.push({
				kind: "under",
				subject: item.key,
				message: `${item.name}: ${count} < 基线 ${base} —— 已改善，请同步下调 BASELINE.${item.key} 到 ${count}`,
			});
		}
		rows.push({ key: item.key, name: item.name, count, baseline: base, status });
	}

	// ---- `t.Skip` 登记表：未登记即红 ----
	const byPath = new Map(sources.map((s) => [s.path, s]));
	const usedEntries = new Set();
	for (const hit of skipHits) {
		const src = byPath.get(hit.path);
		const lineText = src ? normalizeWs(lineTextOf(src, hit.line)) : "";
		let matched = -1;
		allowlist.forEach((entry, idx) => {
			if (entry.file !== hit.path) return;
			if (!lineText.includes(normalizeWs(entry.match))) return;
			if (matched < 0) matched = idx;
		});
		if (matched < 0) {
			issues.push({
				kind: "skip-unregistered",
				subject: hit.path,
				message: `${hit.path}:${hit.line} 的 t.Skip 没在 SKIP_ALLOWLIST 里登记理由：${hit.snippet}`,
			});
			continue;
		}
		usedEntries.add(matched);
	}

	// ---- 「白名单不许过期」：没写理由 / 已无对应命中点的条目 ----
	allowlist.forEach((entry, idx) => {
		if (!normalizeWs(entry.reason)) {
			issues.push({
				kind: "allowlist-no-reason",
				subject: entry.file,
				message: `SKIP_ALLOWLIST 第 ${idx + 1} 条（${entry.file}）没写理由 —— 豁免必须说明为什么`,
			});
		}
		if (!usedEntries.has(idx)) {
			issues.push({
				kind: "allowlist-stale",
				subject: entry.file,
				message: `SKIP_ALLOWLIST 第 ${idx + 1} 条（${entry.file}：${entry.match}）已无对应跳过点，请删掉这条过期豁免`,
			});
		}
	});

	const usedHelpers = new Set();
	for (const hit of assertionHits) {
		const matched = helperAllowlist
			.map((entry, idx) => ({ entry, idx }))
			.filter(({ entry }) => (entry.helper === "" ? hit.helpers.length === 0 : hit.helpers.includes(entry.helper)));
		if (matched.length === 0) {
			issues.push({
				kind: "assertion-helper-unregistered",
				subject: hit.path,
				message: `${hit.path}:${hit.line} 的 ${hit.snippet} 一条直接断言都没有（helper=${hit.helpers.join("|") || "无"}）：在 ASSERTION_HELPER_ALLOWLIST 登记承接它的 helper 名与理由`,
			});
			continue;
		}
		for (const { idx } of matched) usedHelpers.add(idx);
	}
	helperAllowlist.forEach((entry, idx) => {
		if (!normalizeWs(entry.reason)) {
			issues.push({
				kind: "assertion-helper-no-reason",
				subject: entry.helper || "无 helper",
				message: `ASSERTION_HELPER_ALLOWLIST 第 ${idx + 1} 条（${entry.helper || "无 helper"}）没写理由 —— 豁免必须说明「凭什么这个 helper 值得信」`,
			});
		}
		if (!usedHelpers.has(idx)) {
			issues.push({
				kind: "assertion-helper-stale",
				subject: entry.helper || "无 helper",
				message: `ASSERTION_HELPER_ALLOWLIST 第 ${idx + 1} 条（${entry.helper || "无 helper"}）已无对应用例，删掉这条过期豁免`,
			});
		}
	});

	return {
		rows,
		issues,
		// stats 只用于打印“登记表是否真的活着”（3/3 命中比一句“绿”信息量大）
		stats: {
			skipHits: skipHits.length,
			skipRegistered: usedEntries.size,
			allowlistEntries: allowlist.length,
			helperHits: assertionHits.length,
			helperRegistered: usedHelpers.size,
			helperEntries: helperAllowlist.length,
		},
	};
}

/* ============================ 从磁盘收集文件 ============================ */

function excluded(relPath) {
	return relPath.split("/").some((seg) => EXCLUDED_SEGMENTS.some((re) => re.test(seg)));
}

function walk(relDir, accept) {
	const out = [];
	const root = path.join(ROOT, relDir);
	if (!fs.existsSync(root)) return out;
	const stack = [relDir];
	while (stack.length) {
		const dir = stack.pop();
		for (const ent of fs.readdirSync(path.join(ROOT, dir), { withFileTypes: true })) {
			const rel = `${dir}/${ent.name}`;
			if (excluded(rel)) continue;
			if (ent.isDirectory()) stack.push(rel);
			else if (accept(rel)) out.push(rel);
		}
	}
	return out.sort();
}

export function collectSources() {
	const e2eFiles = walk("scripts/e2e", (p) => p.endsWith(".mjs"));
	const goFiles = walk("internal", (p) => p.endsWith("_test.go"));
	const read = (p) => fs.readFileSync(path.join(ROOT, p), "utf8");
	const e2e = e2eFiles.map((p) => buildSource(p, read(p), "js"));
	const go = goFiles.map((p) => buildSource(p, read(p), "go"));
	return { e2e, go, files: { e2e: e2eFiles, go: goFiles } };
}

export function collectTestSources() {
	const files = [...walk("internal", (p) => p.endsWith("_test.go")), ...walk("cmd", (p) => p.endsWith("_test.go"))];
	return files.map((p) => buildSource(p, fs.readFileSync(path.join(ROOT, p), "utf8"), "go"));
}

/* ============================ --self-test ============================ */

const E2E = "scripts/e2e/selftest-fixture.mjs";
const GO = "internal/selftest/fixture_test.go";

function zeroBaseline(overrides = {}) {
	return {
		waitForTimeout: 0,
		swallowCatch: 0,
		testSkip: 0,
		timeSleep: 0,
		bareTagFirstNth: 0,
		loopEnvAssign: 0,
		errNilOnly: 0,
		assertionInHelper: 0,
		...overrides,
	};
}

/** 把一个内存 fixture 跑完整判据（与真实运行同一条纯函数链）。 */
function runFixture({ e2eText = "", goText = "", baseline = zeroBaseline(), allowlist = [], helperAllowlist = [] }) {
	const e2e = e2eText ? [buildSource(E2E, e2eText, "js")] : [];
	const go = goText ? [buildSource(GO, goText, "go")] : [];
	const sources = [...e2e, ...go];
	const shapes = scanAssertionShapes(go, assertionHelperNames(go));
	const counts = {
		waitForTimeout: scanWaitForTimeout(e2e).length,
		swallowCatch: scanSwallowedCatch(e2e).length,
		testSkip: scanTestSkips(go).length,
		timeSleep: scanTimeSleep(go).length,
		bareTagFirstNth: scanBareTagFirstNth(e2e).length,
		loopEnvAssign: scanLoopEnvAssigns(go).length,
		errNilOnly: shapes.errNilOnly.length,
		assertionInHelper: shapes.assertionInHelper.length,
	};
	const res = evaluate({
		sources,
		counts,
		baseline,
		skipHits: scanTestSkips(go),
		allowlist,
		assertionHits: shapes.assertionInHelper,
		helperAllowlist,
		scanned: { e2e: e2e.length, go: go.length },
		minScanned: { e2e: e2e.length, go: go.length },
	});
	return { ...res, counts, shapes };
}

function selfTest() {
	let failed = 0;
	const check = (name, cond, detail = "") => {
		if (cond) {
			console.log(`  ✅ ${name}`);
		} else {
			failed++;
			console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
		}
	};
	const kinds = (res) => res.issues.map((i) => i.kind);

	// ① 超基线必须红
	{
		const res = runFixture({
			e2eText: "await page.waitForTimeout(100);\nawait page.waitForTimeout(200);\n",
			baseline: zeroBaseline({ waitForTimeout: 1 }),
		});
		check("① 超基线 → 红", res.counts.waitForTimeout === 2 && kinds(res).includes("over"), JSON.stringify(res.counts));
	}

	// ② 低于基线必须红（提示同步下调）
	{
		const res = runFixture({
			e2eText: "await page.waitForTimeout(100);\n",
			baseline: zeroBaseline({ waitForTimeout: 3 }),
		});
		const under = res.issues.find((i) => i.kind === "under");
		check("② 低于基线 → 红并提示同步下调", !!under && under.message.includes("BASELINE.waitForTimeout"), JSON.stringify(res.issues));
	}

	// ③ 等于基线必须绿
	{
		const res = runFixture({
			e2eText: "await page.waitForTimeout(100);\nawait page.waitForTimeout(200);\n",
			baseline: zeroBaseline({ waitForTimeout: 2 }),
		});
		check("③ 等于基线 → 绿", res.issues.length === 0, JSON.stringify(res.issues));
	}

	// ④ ALLOWLIST 未登记的 t.Skip 必须红
	{
		const goText = 'func TestX(t *testing.T) {\n\tif got != want {\n\t\tt.Fatalf("got %v want %v", got, want)\n\t}\n\tt.Skip("dist 不存在")\n}\n';
		const unregistered = runFixture({ goText, baseline: zeroBaseline({ testSkip: 1 }) });
		check("④ 未登记的 t.Skip → 红", kinds(unregistered).includes("skip-unregistered"), JSON.stringify(kinds(unregistered)));
		const registered = runFixture({
			goText,
			baseline: zeroBaseline({ testSkip: 1 }),
			allowlist: [{ file: GO, match: 't.Skip("dist 不存在")', reason: "fixture：产物缺失时无法检查" }],
		});
		check("④' 已登记的 t.Skip → 绿", registered.issues.length === 0, JSON.stringify(registered.issues));
		const noReason = runFixture({
			goText,
			baseline: zeroBaseline({ testSkip: 1 }),
			allowlist: [{ file: GO, match: 't.Skip("dist 不存在")', reason: "" }],
		});
		check("④'' 登记但没写理由 → 红", kinds(noReason).includes("allowlist-no-reason"), JSON.stringify(kinds(noReason)));
	}

	// ⑤ 注释里的 time.Sleep( 不得误报；同一行的真调用必须数到
	{
		const goText = [
			"func TestY(t *testing.T) {",
			"\t// 裸 time.Sleep(1h) 会让这里超时（反例，不是调用）",
			"\t/* time.Sleep(time.Second) 块注释里的目录也不是调用 */",
			'\tmsg := "time.Sleep(time.Second) 字符串里也不是调用"',
			"\t_ = msg",
			"\ttime.Sleep(time.Millisecond) // 只有这一处是真的",
			"}",
			"",
		].join("\n");
		const res = runFixture({ goText });
		check("⑤ 注释/字符串里的 time.Sleep( 不算命中", res.counts.timeSleep === 1, JSON.stringify(res.counts));
	}

	// ⑥ 字符串里的 waitForTimeout( 不得误报
	{
		const res = runFixture({ e2eText: 'const doc = "await page.waitForTimeout(100)";\n' });
		check("⑥ 字符串里的 waitForTimeout( 不算命中", res.counts.waitForTimeout === 0, JSON.stringify(res.counts));
	}

	// ⑦ 裸标签 + .first()/.nth( 命中；带 id/属性的宽选择器不命中
	{
		const res = runFixture({
			e2eText: [
				"await page.locator('a').first().click();",
				"await row.locator(\"button\").nth(2).click();",
				"await page.locator('#pb-receipt a').first().click();",
				"await page.locator('a[href]').first().click();",
				"await page.locator('body').innerText();",
				"// await page.locator('a').first();  // 注释里不算",
				"",
			].join("\n"),
		});
		check("⑦ 只数「裸标签 + first/nth」两处", res.counts.bareTagFirstNth === 2, JSON.stringify(res.counts));
	}

	// ⑧ ALLOWLIST 过期条目必须红
	{
		const res = runFixture({
			goText: "func TestZ(t *testing.T) {}\n",
			allowlist: [{ file: GO, match: "已经不存在的跳过点", reason: "fixture" }],
		});
		check("⑧ 过期登记条目 → 红", kinds(res).includes("allowlist-stale"), JSON.stringify(kinds(res)));
	}

	// ⑨ 文件数不足必须红（含 0 文件 = 失明）
	{
		const zero = evaluate({
			sources: [],
			counts: zeroBaseline(),
			baseline: zeroBaseline(),
			scanned: { e2e: 0, go: 0 },
			minScanned: { e2e: 55, go: 201 },
		});
		check(
			"⑨ 0 文件 → 红（守卫失明不是绿）",
			zero.issues.filter((i) => i.kind === "files-too-few").length === 2,
			JSON.stringify(kinds(zero)),
		);
	}

	// ⑩ 吞异常 catch 的三种形态都数，带理由的注释 body 不数
	{
		const res = runFixture({
			e2eText: [
				"await p.waitForSelector('x').catch(() => {});",
				"await p.waitForSelector('x').catch(()=>{});",
				"await p.waitForSelector('x').catch(() => null);",
				"await p.waitForSelector('x').catch(() => { /* 有理由 */ });",
				"await p.waitForSelector('x').catch(() => false);",
				"",
			].join("\n"),
		});
		check("⑩ 只数空 body / null 两种吞异常形态（3 处）", res.counts.swallowCatch === 3, JSON.stringify(res.counts));
	}

	// —— 以下是实测出来的两类假阳性，必须钉住（否则底座一旦“修正”成宽口径就全仓红）——

	// ⑪ 选择器是变量时不算「裸标签」：locator(sel) / locator(ready) 不是宽选择器
	{
		const res = runFixture({
			e2eText: [
				"await page.locator(sel).first().click();",
				"await page.locator(ready).first().click();",
				"await page.locator('a').first().click();",
				"",
			].join("\n"),
		});
		check("⑪ 变量选择器不误报（只数字符串字面量那 1 处）", res.counts.bareTagFirstNth === 1, JSON.stringify(res.counts));
	}

	// ⑫ 注释里的 `.catch(() => {})` 不算（harness.mjs:285 就是这种：它在解释反例）；⑬ 竞态检测元断言；⑭ t.Parallel allowlist（有/无两侧）
	{
		const res = runFixture({
			e2eText: [
				"// 调用方一旦写 .catch(() => {}) 就拿到旧地址",
				"await p.waitForSelector('x').catch(() => {});",
				"",
			].join("\n"),
		});
		check("⑫ 注释里的吞异常不误报", res.counts.swallowCatch === 1, JSON.stringify(res.counts));
	}

	{
		const mk = [
			"test-race: ## 竞态",
			"\t@sh scripts/test-race-detector.sh",
			"\tgo test -race ./internal/ws/... ./cmd/anode/internal/runner/... ./internal/resultspool/... ./internal/source/... -count=1",
			"",
		].join("\n");
		const ci = "      - name: x\n        if: github.event_name == 'schedule'\n        run: make test-race\n";
		const raceKinds = (o) => checkRaceTarget(o).map((i) => i.kind);
		check(
			"⑬ 竞态元断言：目标/-race/包/CI 引用齐了绿；缺任一项（含只在注释里提）都红",
			raceKinds({ makefile: mk, ci }).length === 0 &&
				raceKinds({ makefile: "test: ## x\n\tgo test ./...\n", ci }).includes("race-target-missing") &&
				raceKinds({ makefile: mk.replace("-race ", "-count=1 "), ci }).includes("race-target-no-flag") &&
				raceKinds({ makefile: mk.replace(" ./internal/source/...", ""), ci }).includes("race-target-package-missing") &&
				raceKinds({ makefile: mk, ci: "      - run: make ci\n" }).includes("race-ci-missing") &&
				raceKinds({ makefile: mk, ci: "# run: make test-race\n" }).includes("race-ci-missing") &&
				raceKinds({ makefile: mk, ci: "      - run: make test-race-gone\n" }).includes("race-ci-missing") &&
				raceKinds({ makefile: mk, ci: "      - run: make test-race  # nightly\n" }).length === 0 &&
				raceKinds({ makefile: mk, ci: "      - run: make test-race && make e2e\n" }).length === 0 &&
				raceKinds({ makefile: mk.replace("\t@sh scripts/test-race-detector.sh\n", ""), ci }).includes(
					"race-detector-missing",
				) &&
				raceKinds({ makefile: mk.replace("\t@sh scripts/test-race-detector.sh", "\t#@sh scripts/test-race-detector.sh"), ci }).includes(
					"race-detector-missing",
				) &&
				raceKinds({ makefile: mk, ci, detectorPresent: false }).includes("race-detector-missing"),
			JSON.stringify({
				ok: raceKinds({ makefile: mk, ci }),
				missing: raceKinds({ makefile: "test: ## x\n\tgo test ./...\n", ci }),
			}),
		);
	}

	{
		const src = (p, text) => buildSource(p, text, "go");
		const withPar = src("internal/x_test.go", "func TestA(t *testing.T) {\n\tt.Parallel()\n}\n");
		const plain = src("cmd/y/y_test.go", "func TestB(t *testing.T) {}\n");
		const sources = [withPar, plain];
		const hits = scanParallelCalls(sources);
		const kindsOf = (o) => judgeParallel({ sources, hits, minFiles: 2, allowlist: [], ...o }).map((i) => i.kind);
		const treeText = "package x\n";
		const trees = (n) => Array.from({ length: n }, (_, i) => src(`internal/gen/f${i}_test.go`, treeText));
		const cmdTree = (n) => Array.from({ length: n }, (_, i) => src(`cmd/gen/g${i}_test.go`, treeText));
		const perTree = { internal: 400, cmd: 55 };
		const treeKinds = (s) => judgeParallel({ sources: s, hits: [], minFiles: perTree, allowlist: [] }).map((i) => i.kind);
		check(
			"⑭ t.Parallel allowlist：未登记红 / 已登记绿 / 登记过期红 / 扫描面失明红 / 只丢一棵树也红",
			hits.length === 1 &&
				kindsOf({}).includes("parallel-unregistered") &&
				kindsOf({ allowlist: [{ file: "internal/x_test.go", match: "t.Parallel()", reason: "fixture" }] }).length === 0 &&
				kindsOf({ hits: [], allowlist: [{ file: "internal/x_test.go", match: "t.Parallel()", reason: "fixture" }] }).includes(
					"parallel-allowlist-stale",
				) &&
				kindsOf({ hits: [], minFiles: 3 }).includes("parallel-scan-too-few") &&
				treeKinds([...trees(400), ...cmdTree(55)]).length === 0 &&
				treeKinds(trees(415)).includes("parallel-scan-too-few") &&
				treeKinds(cmdTree(63)).includes("parallel-scan-too-few"),
			JSON.stringify({ hits: hits.length, unregistered: kindsOf({}) }),
		);
	}

	{
		const goText = [
			"func TestLoop(t *testing.T) {",
			'\tfor _, c := range []struct{ raw string }{{ "a" }, { "b" }} {',
			'\t\tt.Setenv("K", c.raw)',
			"\t}",
			'\tfor _, c := range []struct{ raw string }{{ "a" }} {',
			"\t\tt.Run(c.raw, func(t *testing.T) {",
			'\t\t\tos.Setenv("K", c.raw)',
			"\t\t})",
			"\t}",
			"\tfor i := 0; i < 3; i++ {",
			'\t\tt.Setenv("K", "x")',
			"\t}",
			'\t// for _, c := range cases { t.Setenv("K", c.raw) }',
			'\tmsg := "for _, c := range cases { t.Setenv(`K`, c.raw) }"',
			"\t_ = msg",
			"}",
			"",
		].join("\n");
		const hits = scanLoopEnvAssigns([buildSource(GO, goText, "go")]);
		const over = runFixture({ goText });
		check(
			"⑮ 循环体裸 t.Setenv/os.Setenv 命中（复合字面量头部不误判）；t.Run 内 / 非 range 循环 / 注释 / 字符串不算",
			hits.length === 1 && hits[0].line === 3 && kinds(over).includes("over"),
			JSON.stringify({ hits, counts: over.counts }),
		);
	}

	{
		const weak = [
			'func TestWeak(t *testing.T) {',
			"\tif err := do(); err != nil {",
			'\t\tt.Fatal(err)',
			"\t}",
			"}",
			"func TestBoom(t *testing.T) {",
			'\tt.Fatalf("boom")',
			"}",
			"func TestErrText(t *testing.T) {",
			"\terr := do()",
			'\tif err != nil {',
			'\t\tt.Fatalf("do: %w", err)',
			"\t}",
			"}",
			"func TestStrong(t *testing.T) {",
			"\tif got != want {",
			'\t\tt.Fatalf("got %d, want %d", got, want)',
			"\t}",
			"}",
			"func TestParentOnlyRun(t *testing.T) {",
			'\tfor _, tc := range cases {',
			'\t\tt.Run(tc.name, func(t *testing.T) {',
			"\t\t\tif tc.got != tc.want {",
			'\t\t\t\tt.Errorf("got %v want %v", tc.got, tc.want)',
			"\t\t\t}",
			"\t\t})",
			"\t}",
			"}",
			"func TestCommented(t *testing.T) {",
			"\t// t.Fatal(err) 在注释里不算",
			'\tmsg := "t.Fatalf(\\"boom\\")"',
			"\t_ = msg",
			"}",
		].join("\n");
		const res = runFixture({
			goText: weak,
			baseline: zeroBaseline({ errNilOnly: 3, assertionInHelper: 1 }),
			helperAllowlist: [{ helper: "", reason: "fixture：TestCommented 故意不写断言，只证明注释/字符串不计数" }],
		});
		check(
			"⑯ err-nil-only 只数「弱断言且无强断言」的三个函数，compare/子测试/注释字符串不算",
			res.counts.errNilOnly === 3 &&
				res.counts.assertionInHelper === 1 &&
				res.issues.length === 0 &&
				res.shapes.errNilOnly.map((h) => h.snippet).join(",") === "TestWeak,TestBoom,TestErrText",
			JSON.stringify({ counts: res.counts, issues: res.issues }),
		);
	}

	{
		const helperGo = [
			"func mustPhase(t *testing.T, got, want string) {",
			"\tt.Helper()",
			"\tif got != want {",
			'\t\tt.Fatalf("phase = %q, want %q", got, want)',
			"\t}",
			"}",
			"func TestHelperOnly(t *testing.T) {",
			'\tmustPhase(t, "running", "running")',
			"}",
			"func TestContains(t *testing.T) {",
			'\tif !strings.Contains(msg, "boom") {',
			'\t\tt.Fatalf("msg = %q", msg)',
			"\t}",
			"}",
		].join("\n");
		const base = zeroBaseline({ assertionInHelper: 1 });
		const unregistered = runFixture({ goText: helperGo, baseline: base });
		const registered = runFixture({
			goText: helperGo,
			baseline: base,
			helperAllowlist: [{ helper: "mustPhase", reason: "fixture：helper 内部 t.Fatalf" }],
		});
		const stale = runFixture({
			goText: "func TestPlain(t *testing.T) { t.Fatal(err) }\n",
			baseline: zeroBaseline({ errNilOnly: 1 }),
			helperAllowlist: [{ helper: "mustPhase", reason: "fixture" }],
		});
		const noReason = runFixture({
			goText: helperGo,
			baseline: base,
			helperAllowlist: [{ helper: "mustPhase", reason: "" }],
		});
		const over = runFixture({ goText: helperGo, baseline: zeroBaseline({ assertionInHelper: 0 }) });
		check(
			"⑰ assertion-in-helper：未登记红 / 已登记绿 / 过期红 / 无理由红 / 超基线红；weak-contains 只计数",
			kinds(unregistered).includes("assertion-helper-unregistered") &&
				registered.issues.length === 0 &&
				kinds(stale).includes("assertion-helper-stale") &&
				kinds(noReason).includes("assertion-helper-no-reason") &&
				kinds(over).includes("over") &&
				registered.counts.assertionInHelper === 1 &&
				registered.shapes.weakContains === 1 &&
				registered.issues.every((i) => !String(i.message).includes("weak-contains")),
			JSON.stringify({
				unregistered: kinds(unregistered),
				registered: registered.issues,
				weakContains: registered.shapes.weakContains,
			}),
		);
		check(
			"⑰' 无任何断言且无 helper 的函数也要登记（空 helper 条目）",
			kinds(runFixture({ goText: "func TestNothing(t *testing.T) { do() }\n", baseline: zeroBaseline({ assertionInHelper: 1 }) })).includes(
				"assertion-helper-unregistered",
			),
			"空 helper 集也必须登记",
		);
		check(
			"⑰'' 一条 hit 调多个已登记 helper 时每条登记都记 used（不报过期假红）",
			(() => {
				const multi = [
					"func assertAlpha(t *testing.T, got string) {",
					"\tt.Helper()",
					'\tif got != "alpha" {',
					'\t\tt.Fatalf("alpha = %q", got)',
					"\t}",
					"}",
					"func assertBeta(t *testing.T, got string) {",
					"\tt.Helper()",
					'\tif got != "beta" {',
					'\t\tt.Fatalf("beta = %q", got)',
					"\t}",
					"}",
					"func TestTwoHelpers(t *testing.T) {",
					'\tassertAlpha(t, "alpha")',
					'\tassertBeta(t, "beta")',
					"}",
				].join("\n");
				const res = runFixture({
					goText: multi,
					baseline: zeroBaseline({ assertionInHelper: 1 }),
					helperAllowlist: [
						{ helper: "assertAlpha", reason: "fixture：第一个 helper" },
						{ helper: "assertBeta", reason: "fixture：第二个 helper" },
					],
				});
				return res.issues.length === 0 && res.shapes.assertionInHelper.length === 1;
			})(),
			"两个已登记 helper 同处一条 hit：第二条不许被判过期",
		);
	}

	if (failed > 0) {
		console.error(`❌ 守卫自测失败（${failed} 项）—— 先修守卫，别让它假绿`);
		return 1;
	}
	console.log("  ✅ 守卫自测通过（超/低/等/登记/过期/注释/字符串/裸标签/文件数/吞异常/两类假阳性/竞态元断言/t.Parallel allowlist/循环体 env 赋值/多 helper 命中 十八组都钉住了）");
	return 0;
}

/* ============================ CLI ============================ */

function pad(s, n) {
	return s.length >= n ? s : s + " ".repeat(n - s.length);
}

function runCheck() {
	const { e2e, go } = collectSources();
	const sources = [...e2e, ...go];

	const testSources = collectTestSources();
	const helpers = assertionHelperNames(testSources);
	const shapes = scanAssertionShapes(testSources, helpers);
	const counts = {
		waitForTimeout: scanWaitForTimeout(e2e).length,
		swallowCatch: scanSwallowedCatch(e2e).length,
		testSkip: scanTestSkips(go).length,
		timeSleep: scanTimeSleep(go).length,
		bareTagFirstNth: scanBareTagFirstNth(e2e).length,
		loopEnvAssign: scanLoopEnvAssigns(testSources).length,
		errNilOnly: shapes.errNilOnly.length,
		assertionInHelper: shapes.assertionInHelper.length,
	};
	const skipHits = scanTestSkips(go);

	let race;
	try {
		race = checkRaceTarget({
			makefile: fs.readFileSync(path.join(ROOT, "Makefile"), "utf8"),
			ci: fs.readFileSync(path.join(ROOT, RACE_WORKFLOW), "utf8"),
			detectorPresent: fs.existsSync(path.join(ROOT, RACE_DETECTOR)),
		});
	} catch (e) {
		console.error(`❌ 读不到 Makefile / ${RACE_WORKFLOW}（${e?.message ?? e}）—— 竞态元断言无法判定`);
		return 2;
	}

	const parallelHits = scanParallelCalls(testSources);
	const parallel = judgeParallel({ sources: testSources, hits: parallelHits });

	const { rows, issues, stats } = evaluate({
		sources,
		counts,
		skipHits,
		assertionHits: shapes.assertionInHelper,
		scanned: { e2e: e2e.length, go: go.length },
	});

	console.log("🔍 测试纪律棘轮（docs/lint-guards.md · L3）");
	console.log(
		`   扫描 ${pad("scripts/e2e/**/*.mjs", 24)} = ${e2e.length} 个（下限 ${MIN_SCANNED_FILES.e2e}）`,
	);
	console.log(
		`   扫描 ${pad("internal/**/*_test.go", 24)} = ${go.length} 个（下限 ${MIN_SCANNED_FILES.go}）`,
	);
	console.log("");

	const width = Math.max(...rows.map((r) => r.name.length));
	for (const r of rows) {
		const marker = r.status === "ok" ? "✅" : r.status === "over" ? "❌ 超基线" : "❌ 低于基线";
		console.log(`   ${pad(r.name, width)}: ${String(r.count).padStart(3)} / ${String(r.baseline).padStart(3)}   ${marker}`);
	}
	console.log("");

	console.log(
		`   断言形态（#1170）：err-nil-only ${shapes.errNilOnly.length} / assertion-in-helper ${shapes.assertionInHelper.length}（登记 ${ASSERTION_HELPER_ALLOWLIST.length}）/ weak-contains ${shapes.weakContains} 处（共 ${shapes.testFuncs} 个 Test 函数，仅计数不判红）`,
	);
	console.log(
		`   竞态检测 ${RACE_TARGET}: ${race.length === 0 ? "✅ 目标 / 检测器 / -race / 包 / CI 引用都在" : `❌ ${race.length} 处缺失`}`,
	);
	const parallelFloor = Object.entries(MIN_PARALLEL_SCAN_FILES)
		.map(([root, n]) => `${root}≥${n}`)
		.join(" · ");
	console.log(
		`   t.Parallel() ：${parallelHits.length} 处 / 登记 ${PARALLEL_ALLOWLIST.length}（扫描 ${testSources.length} 个测试文件，下限 ${parallelFloor}）`,
	);

	const detail = {
		over: "新增的这类写法回到了历史事故的形态：请改代码（有条件的等待、显式断言、收窄选择器），别上调基线。",
		under: "已改善：把 BASELINE 下调到实测值再提交（基线过期会变成下一次回归的挡箭牌）。",
		"skip-unregistered": "跳过 = 静默的绿。要么让它在 CI 里真的跑（先 make fe 生成 embed 产物），要么在 SKIP_ALLOWLIST 登记理由。",
		"allowlist-no-reason": "豁免必须写清「为什么跳过的代价可以接受」。",
		"allowlist-stale": "登记表不许过期：清掉已经没有对应跳过点的条目。",
		"files-too-few": "守卫自己的扫描范围出问题了（过滤/路径/解析），先修守卫 —— 它现在什么都看不见。",
		"race-target-missing": "补回 Makefile 的 test-race 目标：没有它，竞态检测又变成「某个人某天手跑一次」。",
		"race-detector-missing": "recipe 必须真的执行 scripts/test-race-detector.sh：检测器活性不被证明时，-race 的绿是假绿。",
		"race-target-no-flag": "recipe 必须有一条 go test … -race …（-race 被摘掉等于目标空转）。",
		"race-target-package-missing": "覆盖包变少就是检测面变窄：确属删包/改名，就同批改 RACE_PACKAGES 并说明。",
		"race-ci-missing": "在 nightly 那一段加一条 run: make test-race —— 不接进 CI 的目标没人跑。",
		"parallel-unregistered": "并发化一个测试等于把它与其他用例的共享状态当成无争用：先在 PARALLEL_ALLOWLIST 登记理由再写 t.Parallel()。",
		"parallel-allowlist-no-reason": "豁免必须写清「为什么这个文件开并发是安全的」。",
		"parallel-allowlist-stale": "登记表不许过期：清掉已经没有 t.Parallel() 的条目。",
		"parallel-scan-too-few": "扫描面比下限还小 —— 先修扫描范围，别让「一条都没找到」冒充绿。",
		"assertion-helper-unregistered":
			"断言全在 helper 里：改弱一个 helper 能让一整面用例静默失效。在 ASSERTION_HELPER_ALLOWLIST 登记 helper 名与理由（并给 helper 加红/绿双侧自测）。",
		"assertion-helper-no-reason": "豁免必须写清「凭什么这个 helper 值得信」。",
		"assertion-helper-stale": "登记表不许过期：清掉已经没有对应用例的 helper 条目。",
	};

	issues.push(...race, ...parallel);
	if (issues.length === 0) {
		console.log(
			`✅ 全部判据与基线一致（t.Skip 登记 ${stats.skipRegistered}/${stats.skipHits} 命中）—— ` +
				"有改善请同步下调基线；新增必须在此刻被拦住",
		);
		return 0;
	}

	const byKind = new Map();
	for (const it of issues) {
		if (!byKind.has(it.kind)) byKind.set(it.kind, []);
		byKind.get(it.kind).push(it);
	}
	console.error(`❌ 测试纪律守卫不通过（${issues.length} 项）：`);
	for (const [kind, list] of byKind) {
		console.error("");
		console.error(`  · ${detail[kind] ?? kind}`);
		for (const it of list) console.error(`    - ${it.message}`);
	}
	return 1;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-test-discipline.mjs              跑守卫（八项基线棘轮 + 竞态元断言 + t.Parallel 登记，共十项，超/低于基线都红）",
			"  node scripts/check-test-discipline.mjs --self-test  守卫自身的红/绿双侧自证（内存 fixture）",
			"  node scripts/check-test-discipline.mjs --help",
			"退出码：0 全绿 / 1 判据不成立 / 2 用法错误",
		].join("\n"),
	);
}

function main() {
	const argv = process.argv.slice(2);
	for (const a of argv) {
		if (a === "--self-test") return selfTest();
		if (a === "--help" || a === "-h") {
			usage();
			return 0;
		}
		if (a !== "--check") {
			console.error(`未知参数：${a}`);
			usage();
			return 2;
		}
	}
	return runCheck();
}

// 只在「被当作脚本执行」时跑 CLI：本文件同时导出纯函数（--self-test 与将来的
// 单测都要能 import 它而不触发一次全仓扫描）。
const invokedDirectly = runsAsMain(import.meta.url);
if (invokedDirectly) process.exitCode = main();
