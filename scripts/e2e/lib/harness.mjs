/* Anotify E2E 测试底座：服务生命周期 / HTTP 客户端 / 断言 / 播种。
 * 每个 suite 通过 import * as H 使用，独立进程内天然隔离。
 *
 * 新增能力（v2 重构）:
 * - waitForAppReady(page, pageType, opts): 事件等待替代固定 sleep
 * - SUITE_PORTS + findFreePort: 确定性端口分配，避免并行冲突
 * - startTimer/stopTimer/writeResults: 结构化 JSON 结果输出
 * 断言器 API（ok/bad/check/eq/summary）签名不变，向后兼容。 */
import { spawn, execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import {
	mkdtempSync,
	rmSync,
	mkdirSync,
	writeFileSync,
	readFileSync,
	existsSync,
	readdirSync,
} from "node:fs";
import { tmpdir, homedir } from "node:os";
import { DatabaseSync } from "node:sqlite";
import { createRequire } from "node:module";
import net from "node:net";
import path from "node:path";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(
	path.dirname(fileURLToPath(import.meta.url)),
	"../../..",
);
export const BIN =
	process.env.ANOTIFY_BIN || path.join(ROOT, ".e2e-bin/anotify");
export const DEVSEED_BIN =
	process.env.DEVSEED_BIN || path.join(ROOT, ".e2e-bin/devseed");
// ANODE_BIN 是 v4 节点二进制（cmd/anode）；v3 的 AGENT_BIN / cmd/agent 已退役。
// 只在需要**真执行**的套件里用（node_v4）；缺文件时套件必须报错而不是跳过。
export const ANODE_BIN =
	process.env.ANODE_BIN || path.join(ROOT, ".e2e-bin/anode");
export const ANOTIFYCTL_BIN =
	process.env.ANOTIFYCTL_BIN || path.join(ROOT, ".e2e-bin/anotifyctl");
export const ROOT_DIR = ROOT;

const PLAYWRIGHT_CACHE = path.join(homedir(), ".cache/ms-playwright");
const HEADLESS_SHELL_INSTALL = "npx playwright-core install chromium-headless-shell";
const HEADLESS_SHELL_INSTALL_ALT = "npx playwright install chromium-headless-shell";
const SYSTEM_CHROME_CANDIDATES = [
	"/usr/bin/google-chrome",
	"/usr/bin/google-chrome-stable",
	"/opt/google/chrome/chrome",
	"/usr/bin/chromium",
	"/usr/bin/chromium-browser",
	"/snap/bin/chromium",
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
];
const HEADLESS_SHELL_BINARIES = [
	"chrome-headless-shell-linux64/chrome-headless-shell",
	"chrome-linux/headless_shell",
	"chrome-linux64/headless_shell",
];
const CHROMIUM_BINARIES = ["chrome-linux/chrome", "chrome-linux64/chrome"];

function firstExisting(files) {
	for (const file of files) if (file && existsSync(file)) return file;
	return "";
}

function playwrightRevision(name) {
	try {
		const pkg = path.dirname(
			createRequire(import.meta.url).resolve("playwright-core/package.json"),
		);
		const meta = JSON.parse(
			readFileSync(path.join(pkg, "browsers.json"), "utf8"),
		);
		const hit = (meta.browsers || []).find((b) => b.name === name);
		return hit && hit.revision !== undefined ? String(hit.revision) : "";
	} catch {
		return "";
	}
}

function cacheBrowsers(prefix, pinnedRevision, relatives) {
	let names = [];
	try {
		names = readdirSync(PLAYWRIGHT_CACHE);
	} catch {
		return [];
	}
	const revision = (name) => name.slice(prefix.length);
	const dirs = names
		.filter((name) => name.startsWith(prefix) && /^\d+$/.test(revision(name)))
		.sort((a, b) => Number(revision(b)) - Number(revision(a)));
	const pinned = pinnedRevision ? prefix + pinnedRevision : "";
	const at = dirs.indexOf(pinned);
	if (at > 0) dirs.unshift(dirs.splice(at, 1)[0]);
	return dirs.flatMap((dir) =>
		relatives.map((rel) => path.join(PLAYWRIGHT_CACHE, dir, rel)),
	);
}

function systemChrome() {
	return firstExisting(SYSTEM_CHROME_CANDIDATES);
}

function missingBrowserError() {
	return new Error(
		`找不到 e2e 浏览器：${PLAYWRIGHT_CACHE} 里没有 chromium_headless_shell-*／chromium-*，` +
			`系统 Chrome 也不在 ${SYSTEM_CHROME_CANDIDATES.join(" / ")}。` +
			`修复：${HEADLESS_SHELL_INSTALL}（等价：${HEADLESS_SHELL_INSTALL_ALT}；本仓只装了 playwright-core，前者装的 rev 与它登记的 revision 一致）`,
	);
}

export function browserSelection(env = process.env) {
	const explicit = env.E2E_CHROME_PATH;
	if (explicit) {
		if (!existsSync(explicit))
			throw new Error(
				`E2E_CHROME_PATH 指向的文件不存在：${explicit}（改对它，或 unset 掉改用默认的 chrome-headless-shell）`,
			);
		return {
			kind: "env-chrome-path",
			label: "E2E_CHROME_PATH",
			target: explicit,
			executablePath: explicit,
		};
	}
	const wanted = String(env.E2E_BROWSER || "").trim();
	if (wanted && wanted !== "chrome")
		throw new Error(
			`E2E_BROWSER=${wanted} 不认识：只接受 chrome（排查渲染差异用的系统 Chrome）；不设就是 Playwright 自带的 chrome-headless-shell`,
		);
	if (wanted === "chrome") {
		const found = systemChrome();
		if (!found)
			throw new Error(
				`E2E_BROWSER=chrome 但找不到系统 Chrome（试过 ${SYSTEM_CHROME_CANDIDATES.join(" / ")}）：装上它，或 unset E2E_BROWSER 改用 ${HEADLESS_SHELL_INSTALL}`,
			);
		return {
			kind: "chrome-channel",
			label: "E2E_BROWSER=chrome（系统 Chrome）",
			target: `channel: chrome → ${found}`,
			channel: "chrome",
		};
	}
	const shell = firstExisting(
		cacheBrowsers(
			"chromium_headless_shell-",
			playwrightRevision("chromium-headless-shell"),
			HEADLESS_SHELL_BINARIES,
		),
	);
	if (shell)
		return {
			kind: "headless-shell",
			label: "Playwright 自带 chrome-headless-shell",
			target: shell,
			executablePath: shell,
		};
	const chromium = firstExisting(
		cacheBrowsers(
			"chromium-",
			playwrightRevision("chromium"),
			CHROMIUM_BINARIES,
		),
	);
	if (chromium)
		return {
			kind: "chromium",
			label: "Playwright 自带 chromium（没装 chrome-headless-shell）",
			target: chromium,
			executablePath: chromium,
		};
	const system = systemChrome();
	if (system)
		return {
			kind: "system-chrome",
			label: "系统 Chrome（Playwright 浏览器没装，也没设 E2E_BROWSER）",
			target: system,
			executablePath: system,
		};
	throw missingBrowserError();
}

export function chromePath() {
	const selection = browserSelection();
	if (!selection.executablePath)
		throw new Error(
			`${selection.label} 没有可执行文件路径（${selection.target}）：要固定路径就设 E2E_CHROME_PATH`,
		);
	return selection.executablePath;
}

let browserBannerShown = false;

export function printBrowserBanner(selection, reason = "") {
	if (browserBannerShown) return selection;
	browserBannerShown = true;
	console.log(
		`🖥️  e2e 浏览器：${selection.label}${reason ? `（${reason}）` : ""} — ${selection.target}`,
	);
	return selection;
}

function launchPlan(opts) {
	const { args = [], reason = "", executablePath, channel, ...rest } = opts;
	if (executablePath) {
		if (!existsSync(executablePath))
			throw new Error(
				`浏览器可执行文件不存在：${executablePath}${reason ? `（${reason}）` : ""}`,
			);
		return {
			selection: {
				kind: "explicit-path",
				label: "调用方指定的 executablePath",
				target: executablePath,
				executablePath,
			},
			reason,
			args,
			rest,
		};
	}
	if (channel) {
		const found = channel === "chrome" ? systemChrome() : "";
		if (channel === "chrome" && !found)
			throw new Error(
				`channel: "chrome" 需要系统 Chrome（试过 ${SYSTEM_CHROME_CANDIDATES.join(" / ")}）：装上它，或改用默认的 ${HEADLESS_SHELL_INSTALL}`,
			);
		return {
			selection: {
				kind: "explicit-channel",
				label: `调用方指定 channel: ${channel}`,
				target: `channel: ${channel}${found ? ` → ${found}` : ""}`,
				channel,
			},
			reason,
			args,
			rest,
		};
	}
	return { selection: browserSelection(), reason, args, rest };
}

export async function launchBrowser(opts = {}) {
	const plan = launchPlan(opts);
	printBrowserBanner(plan.selection, plan.reason);
	let chromium;
	try {
		({ chromium } = await import("playwright-core"));
	} catch (e) {
		throw new Error(
			`launchBrowser 需要 playwright-core（npm ci）：${e && e.message ? e.message : e}`,
		);
	}
	const launchOpts = { headless: true, ...plan.rest, args: [...plan.args] };
	if (plan.selection.executablePath)
		launchOpts.executablePath = plan.selection.executablePath;
	if (plan.selection.channel) launchOpts.channel = plan.selection.channel;
	return chromium.launch(launchOpts);
}

/* E2E 默认浏览器语言 = 站点默认语言（zh-CN）。
 *
 * 语言提示条（.lang-hint）按「浏览器首选语言 ≠ 当前页语言」全站生效。
 * Playwright 默认的 en-US 会让**每个中文页**凭空多出一条 45px 横幅，
 * 给那些和 i18n 无关的套件（布局/几何/截图断言）加噪声。
 * Chrome 在没给 `locale` 时会从 LANGUAGE 推导 navigator.languages，所以这里钉住；
 * 需要别的语言就用 `browser.newContext({ locale })` 显式指定（会覆盖这里的默认值）。
 * 真的想换全局默认：E2E_BROWSER_LANG=en_US.UTF-8。 */
process.env.LANGUAGE = process.env.E2E_BROWSER_LANG || "zh_CN.UTF-8";

let passCount = 0;
let failCount = 0;
const failures = [];
const assertions = [];
let timerStart = 0;
let summaryCalled = false; // summary() 跑到过 = 套件正常收尾
let resultsWritten = false;
// 崩溃兜底用的套件名提示（argv 文件名取不到时才用得上）。
let suiteNameHint = "";
let pendingCrash = null;

export function ok(name) {
	passCount++;
	assertions.push({ name, pass: true });
	console.log("  ✅ " + name);
}
export function bad(name, detail = "") {
	failCount++;
	failures.push(name + (detail ? ` — ${detail}` : ""));
	assertions.push({ name, pass: false, detail: detail || undefined });
	console.log("  ❌ " + name + (detail ? ` — ${detail}` : ""));
}
export function check(name, cond, detail) {
	cond ? ok(name) : bad(name, detail);
}
export function eq(name, actual, expected) {
	const a =
		typeof actual === "object" ? JSON.stringify(actual) : String(actual);
	const e =
		typeof expected === "object" ? JSON.stringify(expected) : String(expected);
	check(name, a === e, `期望 ${e} 实际 ${a}`);
}

// ---------- 临时目录（#326） ----------
//
// 本机 `/tmp` 是 tmpfs：泄漏的临时目录吃的是**内存**，不是磁盘。2026-11 一次
// 清理就从 /tmp 回收了 4.5G（281 个 anotify-agent-bin + 1424 个 anotify-e2e-*）。
//
// 所以 e2e 里**不允许**裸写 `mkdtempSync(tmpdir(), ...)`，统一走 mkdtempTmp：
//   - 创建即登记（liveTmpDirs）；
//   - 正常路径调用 removeTmpDir(dir) 立刻删并注销（建议放 finally）；
//   - 进程退出（断言崩溃 / process.exit / 未捕获异常）由 exit hook 兜底删。
//     exit hook 里只能做同步操作，而 rmSync 恰好是同步的。
//
// 新增套件即使忘了 finally 也不会把 /tmp 撑爆；scripts/check-tmp-leaks.mjs
// 会在 `make ci` / `run_all.sh` 里断言「本次运行没有新增 /tmp/anotify-*」。
const liveTmpDirs = new Set();
let tmpExitHookInstalled = false;

function sleepSync(ms) {
	Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms);
}

function pidDead(pid) {
	if (pid === undefined) return true;
	try {
		process.kill(pid, 0);
	} catch {
		return true;
	}
	try {
		const stat = readFileSync(`/proc/${pid}/stat`, "utf8");
		const close = stat.lastIndexOf(")");
		if (close < 0) return false;
		const state = stat.charAt(close + 2);
		return state === "Z" || state === "X";
	} catch {
		return false;
	}
}

function waitPidDead(pid, timeoutMs) {
	const deadline = Date.now() + timeoutMs;
	for (;;) {
		if (pidDead(pid)) return true;
		if (Date.now() >= deadline) return false;
		sleepSync(10);
	}
}

function stopProcSync(proc, termMs = 3000, killMs = 1000) {
	if (!proc || proc.exitCode !== null || proc.signalCode !== null || pidDead(proc.pid)) return;
	try {
		proc.kill();
	} catch {}
	if (waitPidDead(proc.pid, termMs)) return;
	try {
		proc.kill("SIGKILL");
	} catch {}
	waitPidDead(proc.pid, killMs);
}

function waitProcExit(proc, timeoutMs) {
	if (proc.exitCode !== null || proc.signalCode !== null || pidDead(proc.pid)) return Promise.resolve(true);
	return new Promise((resolve) => {
		let settled = false;
		let timer = null;
		const finish = (value) => {
			if (settled) return;
			settled = true;
			clearTimeout(timer);
			proc.off("exit", onExit);
			resolve(value);
		};
		const onExit = () => finish(true);
		proc.once("exit", onExit);
		if (proc.exitCode !== null || proc.signalCode !== null || pidDead(proc.pid)) {
			finish(true);
			return;
		}
		timer = setTimeout(() => finish(pidDead(proc.pid)), timeoutMs);
	});
}

async function stopProc(proc, termMs = 3000, killMs = 1000) {
	if (!proc || proc.exitCode !== null || proc.signalCode !== null || pidDead(proc.pid)) return;
	try {
		proc.kill();
	} catch {}
	if (await waitProcExit(proc, termMs)) return;
	try {
		proc.kill("SIGKILL");
	} catch {}
	await waitProcExit(proc, killMs);
}

// mkdtempTmp 建临时目录并登记。parentDir 只给「套件自己的根目录下再建子目录」
// 用（例如 live_agent 的项目目录）；默认就是系统临时目录。
export function mkdtempTmp(prefix, parentDir) {
	const dir = mkdtempSync(path.join(parentDir || tmpdir(), prefix));
	liveTmpDirs.add(dir);
	if (!tmpExitHookInstalled) {
		tmpExitHookInstalled = true;
		process.on("exit", () => {
			killAllLiveServers();
			for (const d of [...liveTmpDirs]) removeTmpDir(d);
		});
	}
	return dir;
}

// removeTmpDir 删除并注销一个 mkdtempTmp 目录（幂等，空路径是 no-op）。
export function removeTmpDir(dir) {
	if (!dir) return;
	for (let attempt = 0; attempt < 3; attempt++) {
		try {
			rmSync(dir, { recursive: true, force: true });
			liveTmpDirs.delete(dir);
			return;
		} catch {
			if (attempt < 2) sleepSync(15);
		}
	}
}

export function summary(suiteName) {
	summaryCalled = true;
	console.log(`\n[${suiteName}] ${passCount} 通过 / ${failCount} 失败`);
	if (failures.length) {
		console.log("失败项:");
		failures.forEach((f) => console.log("  - " + f));
	}
	// 自动写 JSON 结果（向后兼容：现有套件不调 writeResults 也能有结果文件）
	writeResults(suiteName, stopTimer());
	return failCount === 0;
}
export function resetCounts() {
	passCount = 0;
	failCount = 0;
	failures.length = 0;
	assertions.length = 0;
}

// ---------- 结构化结果（JSON） ----------
// startTimer/stopTimer 在套件入口/出口调用，writeResults 写 JSON 结果文件。
export function startTimer() {
	timerStart = Date.now();
}

// #483：重试计数必须进结果文件，否则并行汇总里「重试」会变成静默掩盖。
// 只有真的重试过的套件（f3 的 frontend / ui_shift / i18n / i18n_coverage /
// ux_regression_19_23）会调它；其余套件的结果 JSON 形状一个字都不变。
let retryStats = null;
export function setRetryStats(stats) {
	retryStats = stats || null;
}
// #483：结果目录的唯一规则（同时给「首次 incomplete 的现场取证」找同一个目录：
// 它必须落在 `.e2e-bin/results` 下，CI 的 e2e artifact 已经整目录上传）。
export function resultsDir() {
	return process.env.E2E_RESULTS_DIR || path.join(ROOT, ".e2e-bin", "results");
}
export function stopTimer() {
	return timerStart ? Date.now() - timerStart : 0;
}
export function writeResults(suiteName, durationMs) {
	resultsWritten = true;
	if (suiteName) suiteNameHint = suiteName;
	const dir = resultsDir();
	mkdirSync(dir, { recursive: true });
	const result = {
		suite: suiteName,
		passed: passCount,
		failed: failCount,
		failures: [...failures],
		durationMs,
		assertions: [...assertions],
	};
	if (retryStats) result.retries = retryStats;
	if (pendingCrash) result.crash = pendingCrash;
	writeFileSync(path.join(dir, `${suiteName}.json`), JSON.stringify(result, null, 2));
}

// ---------- 崩溃也要留结果（#210） ----------
//
// 问题：套件崩在 await 里（典型：#210 的造数失败 → undefined 绑 sqlite）时，
// 只要没走到 summary()，results/<suite>.json 就不会生成，并行汇总里只剩一个空洞的
// 「0通过/0失败」——和超时 / 环境 / 资源不够完全没法区分（本轮已经为它误判过一次）。
//
// 修法：进程退出时如果没跑到 summary()，就先把失败记上、把**部分结果**落盘。
// 汇总于是变成「0通过/1失败 — 套件异常终止（未跑到 summary）…」，而不是 0/0。
//
// 两点必须守住：
//   ① 崩了就是**红**，不能因为「已通过的断言都还绿」而变成 pass-warning；
//      否则崩溃会被当成「清理阶段异常」静默放行（那才是真丢信号）。
//   ② exit 钩子里只能做同步事：不调 console（管道写入在 exit 时可能丢），
//      只 writeFileSync。
function crashSuiteName() {
	// 以套件文件名为准（并行执行器就是按这个名字读 results/*.json）；
	// startServer 的 suiteName 只在没有 argv 时兜底。
	const argv1 = process.argv[1] || "";
	const base = path.basename(argv1).replace(/\.mjs$/, "");
	if (base && base !== "-") return base;
	return suiteNameHint || "unknown_suite";
}

// 崩溃原因收集（#215 / #1194）：套件入口都是 `main().catch((e) => { console.error(e); …dump; process.exit(1) })`，
// 异常被自己接住 → uncaughtExceptionMonitor 不触发，只能拦 console.error。拦截必须「第一条真异常优先」
// 而不是「最后一次调用优先」：崩路线上异常之后紧跟 server 日志 dump，覆盖后失败名里只剩访问日志。
// 判据：scripts/e2e/crash_diagnosis.test.mjs；返回 {capture, describe, reset, noteSignal, snapshot}，
// describe(exitCode).name 即写进 results/<suite>.json 的失败名。
const CRASH_DUMP_LINE = /^-{3,}(\s|$)/;
const CRASH_STACK_LINE = /^\s+at\s+\S/;
const CRASH_ERROR_SHAPE = /(^|\n)\s*(?:[A-Za-z_$][\w$]*)?Error:\s/;
const CRASH_IGNORED_MAX = 5;

function classifyCrashText(value, text) {
	if (value instanceof Error) return "exception";
	const lines = text.split("\n");
	if (lines.some((l) => CRASH_STACK_LINE.test(l))) return "exception";
	if (CRASH_ERROR_SHAPE.test(text)) return "exception";
	if (lines.some((l) => CRASH_DUMP_LINE.test(l.trim()))) return "dump";
	return "other";
}

export function createCrashDiagnosis() {
	let reason = "";
	let kind = "none";
	let caughtBy = "none";
	let signal = "";
	let ignoredCount = 0;
	const ignored = [];
	const head = (t) => String(t).split("\n").filter(Boolean)[0].slice(0, 60);
	const skip = (k, t) => {
		ignoredCount++;
		if (ignored.length < CRASH_IGNORED_MAX) ignored.push({ kind: k, preview: head(t) });
	};
	const capture = (value, by = "main().catch") => {
		const raw =
			value instanceof Error ? String(value.message || value) : String(value ?? "");
		// 只留前两行：首行常是「服务启动失败（试 5 个端口均不可用）:」，有信息量的根因在第二行。
		const text = raw.split("\n").filter(Boolean).slice(0, 2).join(" ⏎ ").slice(0, 300);
		if (!text) return;
		const next = classifyCrashText(value, raw);
		if (!reason) {
			reason = text;
			kind = next;
			caughtBy = next === "exception" ? by : "none";
			return;
		}
		if (next === "exception" && kind !== "exception") {
			skip(kind, reason);
			reason = text;
			kind = next;
			caughtBy = by;
			return;
		}
		skip(next, raw);
	};
	const exitPath = (code) => {
		const parts = [`退出码 ${code === undefined || code === null ? "未知" : code}`];
		if (signal) parts.push(`收到 ${signal}`);
		if (caughtBy === "uncaught") parts.push("未捕获异常（uncaughtException）");
		else if (caughtBy === "main().catch") parts.push("main().catch 已打印异常");
		else parts.push("未见异常栈");
		return parts.join(" / ");
	};
	const describe = (code) => {
		const noException = kind !== "exception";
		const why = reason ? `${noException ? "无异常信息·" : ""}${reason}` : "无异常信息";
		let name = `套件异常终止（未跑到 summary，断言数不完整；${exitPath(code)}）：${why}`;
		if (ignoredCount) {
			const previews = ignored.map((i) => i.preview).join(" / ");
			name += `（另有 ${ignoredCount} 条后续输出未采用：${previews}）`;
		}
		return {
			name,
			reason,
			kind,
			caughtBy,
			signal,
			noException,
			exitCode: code ?? null,
			ignored: [...ignored],
		};
	};
	return {
		capture,
		describe,
		reset: () => {
			reason = "";
			kind = "none";
			caughtBy = "none";
			signal = "";
			ignoredCount = 0;
			ignored.length = 0;
		},
		noteSignal: (sig) => {
			signal = signal || String(sig);
		},
		snapshot: () => ({ reason, kind, caughtBy, signal, ignored: [...ignored] }),
	};
}

export const crashDiagnosis = createCrashDiagnosis();

process.on("uncaughtExceptionMonitor", (err) => {
	crashDiagnosis.capture(err, "uncaught");
});

const crashArg = (args) => {
	const list = args.filter((a) => a !== undefined && a !== null);
	return list.find((a) => classifyCrashText(a, a instanceof Error ? "" : String(a)) === "exception") ?? list[0];
};

const origConsoleError = console.error.bind(console);
console.error = (...args) => {
	try {
		crashDiagnosis.capture(crashArg(args));
	} catch {
		/* 记录失败不影响日志输出 */
	}
	origConsoleError(...args);
};

let crashHookInstalled = false;
let crashHookDisabled = false;

export function markCleanExit() {
	crashHookDisabled = true;
}

function installCrashResultsHook() {
	if (crashHookInstalled) return;
	crashHookInstalled = true;
	process.on("exit", (code) => {
		if (crashHookDisabled || summaryCalled || resultsWritten) return;
		const d = crashDiagnosis.describe(code);
		failCount++;
		failures.push(d.name);
		assertions.push({ name: d.name, pass: false, detail: d.reason || "见本次运行的 stderr 异常栈" });
		pendingCrash = {
			reason: d.reason,
			kind: d.kind,
			caughtBy: d.caughtBy,
			signal: d.signal,
			noException: d.noException,
			exitCode: d.exitCode,
			ignored: d.ignored,
		};
		try {
			writeResults(crashSuiteName(), stopTimer());
		} catch {
			/* 落盘失败也没别的办法了：至少 stderr 里还有异常栈 */
		}
	});
}
installCrashResultsHook();

// ---------- 事件等待（替代固定 sleep） ----------
// waitForAppReady 按 pageType 等待 JS 挂载完成的稳定锚点。
// 超时后 console.warn 但不抛（降级，让后续断言自己判）。

// ---------- 外部 CDN mock（离线门禁保障） ----------
// 线上页面已改用构建期 web/tailwind.css，不再请求 Play CDN。
// 这里仍拦截外域，避免回归（有人把 cdn.tailwindcss.com 加回来）或 Google Fonts
// 在外网抖动时把 page.goto(load) 拖到超时：
//   - tailwind Play CDN → 本地 fixtures/tailwind-cdn.js（npm 拉取的官方
//     @tailwindcss/browser v4，类名兼容 v3 语法，无内联 config 依赖）
//   - 其余外域（fonts 等）→ 200 空响应（不阻塞 load，不影响断言）
// 固件更新：npm pack @tailwindcss/browser 后取 package/dist/index.global.js。
const _TW_FIXTURE = (() => {
	try {
		return readFileSync(
			path.join(ROOT_DIR, "scripts/e2e/fixtures/tailwind-cdn.js"),
			"utf8",
		);
	} catch {
		return ""; // 固件缺失时退化为空 mock（样式断言会失败，提示补固件）
	}
})();
export async function mockExternalCdn(ctx) {
	await ctx.route(/^https?:\/\/(?!localhost|127\.0\.0\.1)/, (route) => {
		if (route.request().url().includes("cdn.tailwindcss.com")) {
			return route.fulfill({
				status: 200,
				contentType: "text/javascript",
				body: _TW_FIXTURE,
			});
		}
		return route.fulfill({ status: 200, contentType: "text/plain", body: "" });
	});
}

// waitForUrl 等页面导航到指定 URL，**轮询最终状态**而不是监听单次导航事件。
//
// 为什么需要它（真实踩过，多个套件偶发失败）：
//
//   未登录页可能同时发出好几个请求（/v1/auth/me、/v1/tasks、/v1/stats），
//   每个 401 都会执行一次 location.href = "login.html?next=..."。
//   第二次赋值会 **中止** 前一次导航，于是 page.waitForURL() 抛出
//   net::ERR_ABORTED（"maybe frame was detached"）。调用方一旦写
//   .catch(() => {}) 然后立即读 page.url()，拿到的还是被打断前的旧地址，
//   断言就假失败 —— 而且频率随机器负载变化，看起来像是随机 flaky。
//
//   产品行为本身是对的（最终一定会停在 login.html），错的只是测试用
//   “等一次导航事件”去断言“最终落在哪”。所以这里改成轮询 page.url()，
//   中途的 abort 与我们无关。
//
export async function waitForUrl(page, pattern, timeout = 8000) {
	const re =
		pattern instanceof RegExp
			? pattern
			: new RegExp(
					"^" +
						String(pattern)
							.split("*") // 把 Playwright 风格的 **/x* 变成正则
							.map((s) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"))
							.join(".*") +
						"$",
				);
	const deadline = Date.now() + timeout;
	let last = "";
	while (Date.now() < deadline) {
		try {
			last = page.url();
		} catch {
			/* 页面正在换文档时 url() 可能拿到过渡态，下一轮再看 */
		}
		if (re.test(last)) return last;
		await new Promise((r) => setTimeout(r, 100));
	}
	return last;
}

const NAVIGATION_INTERRUPTED = /is interrupted by another navigation|ERR_ABORTED/;

function documentKey(url) {
	try {
		const u = new URL(url);
		return u.origin + (u.pathname === "/index.html" ? "/" : u.pathname);
	} catch {
		return "";
	}
}

async function currentUrl(page) {
	try {
		return page.url();
	} catch {
		return "";
	}
}

async function readyStateWithin(page, ms) {
	let timer;
	try {
		return await Promise.race([
			page.evaluate(() => document.readyState).catch(() => ""),
			new Promise((resolve) => {
				timer = setTimeout(() => resolve(""), Math.max(1, ms));
			}),
		]);
	} finally {
		clearTimeout(timer);
	}
}

async function settledUrl(page, before, deadline, quietMs, landing = null) {
	const started = Date.now();
	let seen = "";
	let since = started;
	while (Date.now() < deadline) {
		const now = await currentUrl(page);
		if (now !== seen) {
			seen = now;
			since = Date.now();
		}
		const ready = await readyStateWithin(page, deadline - Date.now());
		const quiet = Date.now() - since >= quietMs;
		const moved = Boolean(seen) && seen !== before;
		const arrived = landing ? landing(seen) : moved;
		if (seen && ready && ready !== "loading" && quiet && (arrived || (!moved && Date.now() - started >= quietMs))) {
			return seen;
		}
		await new Promise((r) => setTimeout(r, 50));
	}
	return "";
}

function landingCheck(expect, target) {
	if (typeof expect === "function") return (url) => Boolean(url) && Boolean(expect(url));
	if (expect instanceof RegExp) {
		const re = expect.global || expect.sticky ? new RegExp(expect.source, expect.flags.replace(/[gy]/g, "")) : expect;
		return (url) => Boolean(url) && re.test(url);
	}
	return (url) => Boolean(url) && documentKey(url) === target;
}

export async function gotoStable(page, url, opts = {}) {
	const { attempts = 3, settleMs = 8000, quietMs = 250, expect = null, ...gotoOpts } = opts;
	const deadline = Date.now() + settleMs;
	const left = () => deadline - Date.now();
	const target = documentKey(url);
	const landing = expect === null ? null : landingCheck(expect);
	const arrived = landing || landingCheck(null, target);
	const wanted = landing ? (typeof expect === "function" ? "expect 谓词" : String(expect)) : target;
	let interruption = null;
	let landed = "";
	await page.waitForLoadState("load", { timeout: Math.max(1, left()) }).catch(() => false);
	for (let attempt = 0; attempt < attempts && left() > 0; attempt++) {
		if (left() < quietMs) break;
		const before = await currentUrl(page);
		try {
			await page.goto(url, { waitUntil: "domcontentloaded", ...gotoOpts, timeout: Math.max(1, left()) });
		} catch (e) {
			if (!NAVIGATION_INTERRUPTED.test(String((e && e.message) || e))) throw e;
			interruption = e;
		}
		landed = await settledUrl(page, before, deadline, quietMs, landing);
		if (!arrived(landed)) continue;
		await page.waitForLoadState("load", { timeout: Math.max(1, left()) }).catch(() => false);
		landed = await currentUrl(page);
		if (arrived(landed)) return landed;
	}
	throw interruption || new Error(`page.goto: ${settleMs}ms 预算内没有落定到 ${wanted}（最后停在 ${landed || "未落定的页面"}）`);
}

export async function waitForAppReady(page, pageType, opts = {}) {
	const timeout = 10000;
	try {
		if (pageType === "login") {
			await page.waitForSelector(
				"#lang-switcher-login button[aria-haspopup]",
				{ timeout },
			);
		} else {
			// workspace 或 data-page：先等布局挂载
			await page.waitForSelector("#sidebar", { timeout });
			// data-page 额外等数据锚点
			if (opts.dataAnchor) {
				await page.waitForSelector(opts.dataAnchor, { timeout });
			}
		}
	} catch (e) {
		console.warn(
			`  ⚠️ waitForAppReady(${pageType}) 超时: ${e.message}`,
		);
	}
}

export async function expandDetails(page, selector) {
	const details = page.locator(selector);
	if (await details.evaluate((el) => el.open === true)) return;
	await page.locator(selector + " > summary").click();
	if (!(await details.evaluate((el) => el.open === true))) {
		throw new Error(selector + " 没有展开（折叠区里的控件不可见，后续 fill/断言会假绿或超时）");
	}
}

export async function observeCodesModal(page, windowMs = 450) { // #581 恢复码弹层探针：逐帧看弹层是否被关（任何一帧 is-closing/hidden 都算），并收集提示/勾选/可视区几何
	return page.evaluate(async (ms) => {
		const modal = document.getElementById("codes-modal");
		if (!modal) {
			return {
				visible: false,
				sawClosing: false,
				sawHidden: false,
				continueDisabled: false,
				hintShown: false,
				hintText: "",
				nudged: false,
				hintInView: false,
				ackInView: false,
				url: location.href,
			};
		}
		const body = modal.querySelector(".modal-body");
		const hint = document.getElementById("codes-hint");
		const label = modal.querySelector(".codes-ack");
		const box = (el) => {
			const r = el && el.getBoundingClientRect();
			return r ? { top: r.top, bottom: r.bottom } : null;
		};
		const deadline = performance.now() + ms;
		let sawClosing = false;
		let sawHidden = false;
		let hintText = "";
		do {
			if (modal.classList.contains("is-closing")) sawClosing = true;
			if (modal.classList.contains("hidden")) sawHidden = true;
			if (hint && !hint.classList.contains("hidden")) {
				hintText = (hint.textContent || "").trim();
			}
			await new Promise((r) => setTimeout(r, 16));
		} while (performance.now() < deadline);
		const bodyBox = box(body);
		const inView = (r) =>
			!!r &&
			!!bodyBox &&
			r.top >= bodyBox.top - 0.5 &&
			r.bottom <= bodyBox.bottom + 0.5;
		return {
			visible: !modal.classList.contains("hidden"),
			sawClosing,
			sawHidden,
			continueDisabled: !!document.getElementById("codes-continue")?.disabled,
			hintShown: hintText.length > 0,
			hintText,
			nudged: !!label && label.classList.contains("is-nudge"),
			hintInView: inView(box(hint)),
			ackInView: inView(box(label)),
			url: location.href,
		};
	}, windowMs);
}

export async function beforeUnloadPrevented(page) { // #581 未勾选时刷新/后退要被浏览器问一句：监听者 preventDefault 后 dispatchEvent 返回 false
	return page.evaluate(
		() => !window.dispatchEvent(new Event("beforeunload", { cancelable: true })),
	);
}

// ---------- 命名空间（v4：ns 进路径，只有三个保留读模型走 ?namespace=） ----------
//
// v4 把命名空间放进了**路径**：`/v1/namespaces/{ns}/capabilities` 等（契约 §5.2）。
// 所以「出口注入 ns 参数」这件事对资源端点已经**完全不适用**——路径里有了，再补一个
// query 只会让后端拿到两个可能互相矛盾的来源。
//
// 仍然需要 `?namespace=` 的只剩三个**保留域读模型**（api-conventions §8.4，它们不是
// 资源路径）：
//
//   GET /v1/stats?namespace=NAME
//   GET /v1/orphans?namespace=NAME      （`*`  = 跨 ns 汇总）
//   GET /v1/console/events?namespace=NAME
//
// 三者的参数名是 `namespace`（不是 v3 的 `namespaceId`），缺了就 400 —— 后端**绝不**
// 回退默认命名空间（回退等于把人写错的地方藏起来）。
//
// 为什么还留着这个注入层：这三个端点在十几个套件里被调用，靠人记得加参数必然漏，
// 而漏掉的表现是「某天 400 了」，排查成本极高。资源端点则必须在路径里显式写 ns
// ——这正是 v4 想要的显式性，不给它留一条隐式兜底。
const NS_QUERY_PREFIXES = [
	"/v1/stats",
	"/v1/orphans",
	"/v1/console/events",
];

// isNamespaceEndpoint 判断路径是否属于「必须显式带 ?namespace=」的保留读模型。
//
// v4 名字保留（调用点很多），语义已经变成「cluster 路径 + 必填 query」，不再是
// 「命名空间资源端点」。资源端点的 ns 在**路径**里，本函数对它们恒 false。
export function isNamespaceEndpoint(p) {
	const pathname = String(p || "").split("?")[0];
	return NS_QUERY_PREFIXES.some(
		(prefix) => pathname === prefix || pathname.startsWith(prefix + "/"),
	);
}

// 默认命名空间解析结果按 base 进程内缓存：一次 suite 只真正取一次。
// 只缓存**成功**结果——后端还没上线 /v1/namespaces 时下次请求要能重试。
const nsCache = new Map(); // base → {id, slug}（默认命名空间）
const nsInflight = new Map(); // base → 解析中的 Promise（并发请求不重复打）
const nsSessionByBase = new Map(); // base → 最近一次见到的会话（给只有 API Key 的请求兜底）
const nsSessionByDb = new Map(); // dbPath → 会话（seed() 登记；服务重启后同一个库还能用同一会话解析）
const nsDbByBase = new Map(); // base → SQLite 路径（startServer 注册；无会话时按库查）
const nsWarned = new Set(); // base → 已经提示过「解析不到默认命名空间」

// defaultNamespace(base, session) → { id, slug }（默认命名空间）。
//
// 为什么两个都要返回：v4 把 ns 放进了**路径**，而路径里要的是对外的 slug
// （`/v1/namespaces/default/capabilities`）；直插库要用的是内部 id（`ns_…`）。
// 两者不能互推（id 是建库时生成的），所以解析一次同时拿回来。
//
// 用例里**不许**硬编码 ns_xxx；默认 ns 的 slug 是契约固定的 `default`，但也从 API
// 读回来 —— 这样「slug 被改」会变成一条可诊断的失败，而不是一片 404。
export async function defaultNamespace(base, session) {
	if (session) nsSessionByBase.set(base, session);
	const hit = nsCache.get(base);
	if (hit) return hit;
	let inflight = nsInflight.get(base);
	if (!inflight) {
		// 会话来源三选一：本次调用的 → 这个 base 见过的 → seed() 登记过的同一个库的。
		// 最后一条是为「只有 API Key 的请求」准备的：事件 ingress 是机器入口，
		// 没有会话 Cookie，但它要的命名空间跟这个库的会话看到的是同一个。
		const sess =
			session ||
			nsSessionByBase.get(base) ||
			nsSessionByDb.get(nsDbByBase.get(base) || "");
		inflight = resolveDefaultNamespace(base, sess).finally(() =>
			nsInflight.delete(base),
		);
		nsInflight.set(base, inflight);
	}
	const found = await inflight;
	if (found && found.id) nsCache.set(base, found);
	return found;
}

// defaultNamespaceId(base, session) → 默认命名空间的内部 id（直插库用）。
export async function defaultNamespaceId(base, session) {
	const ns = await defaultNamespace(base, session);
	return ns ? ns.id : null;
}

// defaultNamespaceSlug(base, session) → 默认命名空间的对外名（拼路径用）。
export async function defaultNamespaceSlug(base, session) {
	const ns = await defaultNamespace(base, session);
	return ns ? ns.slug : null;
}

// resolveDefaultNamespace 是 defaultNamespace 的实际解析，两条路：
//
//   ① GET /v1/namespaces（契约 §7.5）——唯一事实源。v4 是**列表信封**：
//      `{apiVersion, kind:"NamespaceList", metadata:{}, items:[{metadata:{name,uid}}]}`；
//      默认命名空间的对外名是 `default`（`metadata.name` 就是 slug，`uid` 才是 ns_…）。
//   ② 兜底：事件 ingress 走 Bearer API Key，没有会话 Cookie，拿不到 /v1/namespaces。
//      这时按 startServer 注册的库路径查 namespaces 表。仍然只是「查出来的 id」，
//      不是硬编码；用例侧看不出差别。
async function resolveDefaultNamespace(base, session) {
	if (session) {
		try {
			const res = await fetch(base + "/v1/namespaces", {
				headers: { Cookie: "anotify_session=" + session },
				redirect: "manual",
			});
			if (res.ok) {
				const j = await res.json().catch(() => null);
				// v4 列表信封 → items[]；v3 的 {namespaces:[…]} 已退役，不做兼容分支
				// （两种形状都接会让「后端回到了 v3」这种回归静默通过）。
				const list = Array.isArray(j?.items) ? j.items : [];
				const def =
					list.find((it) => it?.metadata?.name === "default") || list[0];
				const id = def?.metadata?.uid;
				const slug = def?.metadata?.name;
				if (id && slug) return { id, slug };
			}
		} catch {
			/* 端点异常 / 服务刚重启：落到下面的兜底 */
		}
	}
	const dbPath = nsDbByBase.get(base);
	if (dbPath) {
		try {
			const db = new DatabaseSync(dbPath);
			try {
				const row = db
					.prepare(
						`SELECT id, slug FROM namespaces WHERE slug = 'default' ORDER BY created_at LIMIT 1`,
					)
					.get();
				if (row?.id && row?.slug) return { id: row.id, slug: row.slug };
			} finally {
				db.close();
			}
		} catch {
			/* namespaces 表还不存在（库未初始化）：视为解析不到 */
		}
	}
	return null;
}

// withNamespaceQuery 给**保留读模型**补上 ?namespace=（v4 的必填参数）。
//
// 只有 /v1/stats、/v1/orphans、/v1/console/events 三条会命中（见 NS_QUERY_PREFIXES）。
// 资源端点的 ns 在路径里，这里一律不动 —— v4 没有「隐式默认命名空间」这回事。
//
// 调用方显式表态时**不覆盖**：
//   1) 路径里已经带 namespace=（含 namespace=*：跨命名空间汇总用）；
//   2) opts.namespace === null（显式声明「就是不带」，用于断言缺参 400）。
async function withNamespaceQuery(base, p, opts) {
	if (!isNamespaceEndpoint(p)) return p;
	if (opts.namespace === null) return p;
	if (/[?&]namespace=/.test(p)) return p;
	const explicit =
		typeof opts.namespace === "string" && opts.namespace ? opts.namespace : null;
	const slug =
		explicit || (await defaultNamespaceSlug(base, opts.session));
	if (!slug) {
		// 解析不到就保持原样（服务刚起 / 库未初始化时不至于把套件提前打红），
		// 但要说一次，否则严格后端下只会看到一片 400 而不知道原因。
		if (!nsWarned.has(base)) {
			nsWarned.add(base);
			console.warn(
				`  ⚠️ ${base}：解析不到默认命名空间，保留读模型将不带 ?namespace=（后端会 400）`,
			);
		}
		return p;
	}
	return p + (p.includes("?") ? "&" : "?") + "namespace=" + encodeURIComponent(slug);
}

// ---------- HTTP 客户端 ----------
// req(base, path, {method, key, session, body, namespaceId}) → {status, json, text, headers}
// namespaceId 一般不用传：命名空间资源端点会自动补默认命名空间（见 withNamespaceQuery）。
export async function req(base, p, opts = {}) {
	const headers = Object.assign({}, opts.headers);
	if (opts.key) headers["Authorization"] = "Bearer " + opts.key;
	if (opts.session) headers["Cookie"] = "anotify_session=" + opts.session;
	let body;
	if (opts.body !== undefined) {
		if (typeof opts.body === "string") {
			body = opts.body;
		} else {
			body = JSON.stringify(opts.body);
			headers["Content-Type"] = headers["Content-Type"] || "application/json";
		}
	}
	// 保留读模型的必填 ?namespace= 在这里统一注入（见 withNamespaceQuery）。	
	const target = await withNamespaceQuery(base, p, opts);

	// v3 的「POST /v1/edges → PUT …/downstreams」造数桥**已删除**。
	//
	// v4 把边变成了**只读派生投影**（api-conventions §9 / A5）：能力边来自
	// `capability.spec.next`，入口边来自 `source.spec.targets`，POST/DELETE /edges 与
	// PUT …/downstreams 全部退役。留着旧桥等于对 v4 路径包一层 v3 语义：套件看起来
	// 在「建边」，实际打的是一个 404，而否定断言（跨命名空间建边 → 4xx）会因为
	// 404 也属于 4xx 而假绿。造拓扑现在必须改资源本身（PATCH spec.next /
	// PATCH source spec.targets），因此不存在需要翻译的入口。
	const res = await fetch(base + target, {
		method: opts.method || (body ? "POST" : "GET"),
		headers,
		body,
		redirect: "manual",
	});
	const text = await res.text();
	let json = null;
	try {
		json = JSON.parse(text);
	} catch {
		/* not json */
	}
	const hdrs = {};
	res.headers.forEach((v, k) => {
		hdrs[k.toLowerCase()] = v;
	});
	return { status: res.status, json, text, headers: hdrs };
}

// ---------- 确定性端口分配 ----------
// 每套件固定 50 个端口空间，并行时不同套件永不撞端口。
// 冲突时在段内 +1 重试（最多 50 次）。
export const SUITE_PORTS = {
	api_contract: 5900,
	contract: 5850,
	auth_flow: 5950,
	ws_protocol: 6000,
	routing: 6050,
	persistence: 6100,
	security: 6150,
	edge_cases: 6200,
	frontend: 6250,
	deeplink: 6300,
	i18n: 6400,
	lang_hint: 6450,
	cli_auth: 6500,
	i18n_coverage: 6550,
	passkeys: 6600,
	passkey_enroll: 6650,
	admin_flow: 6700,
	reply_e2e: 6750,
	ux_regression_19_23: 6800,
	recovery_next: 6850,
	// #201：真后端 + 真浏览器套件（页面级请求体检 + 起真 cmd/agent）
	real_backend: 6900,
	events_paging: 6950,
	// 批次 5（#229 保留期 / #228 背压）：入口返回码变了，必须进 e2e 门禁。
	// 端口不能与 events_paging 共用 6950（两边同时加的，撞了）：段起始改成 7000。
	capacity: 7000,
	// #270：孤儿 pending 的诊断（/v1/orphans）与处置（abandon）。v4 重写后要起真节点
	// （登记 / hello / config.applied / 部署回执），所以给它自己的固定段而不是随机段
	// （随机段会与其他 worktree 的同名套件撞端口，表现为随机 401 / 0通过0失败）。
	orphans: 7400,
	// console-declares（T6）：部署模型纯 HTTP 套件（templates/artifacts/deployments）。
	deploy: 7050,
	// 开页抖动回归（ui_shift）：Chrome 类，接在 deploy 段之后开新段（7050 段到 7099 止）。
	ui_shift: 7100,
	// P2 工程守卫（p2_guards）：Chrome 类，接在 ui_shift 段之后（7100 段到 7149 止）。
	p2_guards: 7200,
	// 密码登录（password_login）：Chrome 类，接在 p2_guards 段之后（7200 段到 7249 止）。
	password_login: 7250,
	// node_v4：真 anode 二进制 + 真后端（HTTP 类，无 Chrome）。接在 password_login 段之后。
	node_v4: 7300,
	// live_agent：真 anode CLI/生命周期（HTTP + 子进程，无 Chrome）。固定端口段，
	// 别再退回随机段（随机段会与其他 worktree 的套件撞端口，表现为随机 401/0通过0失败）。
	live_agent: 7350,
	// vars_ui（#476）：节点页/命名空间页的可视化 vars（Chrome 类，真 server）。
	// 接在 live_agent 段之后：固定段避免与其他 worktree 的同名套件抢端口。
	vars_ui: 7450,
	playbook_release: 7500,
	namespace_credentials: 7550,
	keys_create: 7600,
	runtime_docs: 7650,
	node_cli_permissions: 7700,
	cli_machine_contract: 7750,
	local_socket_cli: 7800,
	outcome_parity: 7850,
	node_cli_sa: 7900,
};

// findFreePort(base): 用 net.listen 探测端口是否可用，冲突 +1 重试（最多 50 次）。
// 绑定 0.0.0.0 与 anotify server 的 ":port"（绑所有接口）一致，避免地址族不匹配误判。
// close 后加短延迟，确保 OS 释放端口给后续 server 进程。
export function findFreePort(base) {
	return new Promise((resolve, reject) => {
		let attempts = 0;
		const tryPort = (port) => {
			const server = net.createServer();
			server.unref();
			server.on("error", () => {
				attempts++;
				if (attempts >= 50) {
					reject(new Error(`无可用端口（段起始 ${base}，尝试 ${attempts} 次）`));
					return;
				}
				tryPort(port + 1);
			});
			server.listen(port, "0.0.0.0", () => {
				server.close(() => {
					// close 回调后端口可能仍在 TIME_WAIT，短暂延迟确保 OS 释放
					setTimeout(() => resolve(port), 50);
				});
			});
		};
		tryPort(base);
	});
}

// LIVE_SERVERS 记录本进程启动过的 server 子进程：并行运行器超时用 SIGKILL，stop() 执行不到，
// 不兜底就留下孤儿进程占满端口与内存（曾经累积 138 个 / 1.9GB，把 make e2e 逼成随机失败）。
const LIVE_SERVERS = new Set();
function killAllLiveServers() {
	const live = [...LIVE_SERVERS];
	for (const proc of live) {
		try { proc.kill("SIGKILL"); } catch { /* ignore */ }
	}
	for (const proc of live) {
		if (proc && proc.pid !== undefined) waitPidDead(proc.pid, 500);
	}
	LIVE_SERVERS.clear();
}
let exitHookInstalled = false;
function installExitHook() {
	if (exitHookInstalled) return;
	exitHookInstalled = true;
	// exit 只能做同步操作，正好 kill 是同步的
	process.on("exit", killAllLiveServers);
	process.on("SIGTERM", () => { crashDiagnosis.noteSignal("SIGTERM"); killAllLiveServers(); process.exit(1); });
	process.on("SIGINT", () => { crashDiagnosis.noteSignal("SIGINT"); killAllLiveServers(); process.exit(1); });
}

// ---------- 服务生命周期 ----------
// startServer({port, suiteName, portOffset, rpId, extraEnv}) → {base, dbPath, stop()}
// port: 显式指定端口（向后兼容，优先级最高）
// suiteName: 套件名 → 从 SUITE_PORTS 查端口段起始
// portOffset: 段内偏移（同套件多次启动递增，默认 0）
//
// 端口分配策略：不用 findFreePort 预探测（listen-then-close 会在端口上留下
// TIME_WAIT，导致随后 spawn 的 anotify bind 失败）。改为直接 spawn anotify
// 尝试绑定，health 轮询失败（bind 冲突或启动慢）就段内 +1 重试，最多 5 次。
export async function startServer({
	port,
	suiteName,
	portOffset = 0,
	rpId,
	extraEnv = {},
} = {}) {
	let basePort;
	if (port) {
		basePort = port;
	} else if (suiteName && SUITE_PORTS[suiteName]) {
		basePort = SUITE_PORTS[suiteName] + portOffset;
	} else {
		basePort = 5900 + Math.floor(Math.random() * 400);
	}

	// 尝试启动（段内最多 5 次，避免 TIME_WAIT/端口冲突）
	let lastErr = "";
	// 本次 startServer 期望的进程身份（issue #215）。
	//
	// 只判断 "/health 返回 200" 是不够的：同一个端口上**别人的**服务、或者上一次
	// e2e 没退干净的 server，也都返回 200。于是套件会静默连上别人的后端，
	// 症状是随机的 401 + 造数 undefined → 汇总成「0通过/0失败」，
	// 看起来像超时或代码坏了（本轮为此误判过两次）。
	// 解决：把 boot id 传给子进程，/health 原样回显，不匹配就不是"我们起的那个"。
	const expectBoot = `e2e-${randomUUID()}`;
	for (let attempt = 0; attempt < 5; attempt++) {
		const p = basePort + attempt;
		// 每次尝试一个新目录（库里不能带上次的残留），但**必须**在 continue /
		// 重试前删掉：端口冲突失败的那几次正是泄漏大头（1424 个 anotify-e2e-*
		// 主要来自并行套件抢端口）。用 mkdtempTmp 登记后，即使这里漏了删除，
		// 进程退出时也会被兜底收走。
		const tmp = mkdtempTmp("anotify-e2e-");
		const dbPath = path.join(tmp, "test.db");
		const origin =
			rpId === "localhost" ? `http://localhost:${p}` : `https://${rpId}`;
		// 「中枢自带 agent 二进制」这条路必须有覆盖（CONTRACT-agent-upgrade §2）：
		// 不提供一个文件，/v1/node/binary 就是 501、GET /v1/nodes 的
		// targetAgentVersion 是空串，控制台的升级按钮永远走「服务端未提供」分支——
		// 那条断言会假绿（测的是降级路径，不是真路径）。
		//
		// 内容不重要（端点的职责是原样发出 + 报 sha256/版本），但要是**一份真文件**：
		// 升级端点会把它的大小/哈希写进帧里。用 e2e 的 server 二进制当占位。
		const agentBinPath = path.join(tmp, "e2e-agent-binary");
		writeFileSync(agentBinPath, `#!/bin/sh\necho e2e-agent-placeholder\n`, { mode: 0o755 });
		const env = Object.assign(
			{},
			process.env,
			{
				ANOTIFY_ADDR: `:${p}`,
				ANOTIFY_AGENT_BIN: agentBinPath,
				ANOTIFY_DB: dbPath,
				ANOTIFY_STATIC: "",
				ANOTIFY_RP_ID: rpId || "localhost",
				ANOTIFY_RP_ORIGIN: origin,
				// poll 源的回环逃生口（#620）：套件里有多个 httptest/本机 feed（routing 15.x、f3 轮询夹具），
				// 而 spec 的 allowInsecure 现在只放宽 scheme=http。它只放开回环，https 与其它私网段仍然拒
				// （routing 14.1 的 169.254.169.254 / 10.x / localhost 用例照旧 400）。
				ANOTIFY_POLL_ALLOW_PRIVATE: "1",
				// 服务端会在 /health 里回显它（见 Config.BootID / issue #215）
				ANOTIFY_BOOT_ID: expectBoot,
			},
			extraEnv,
		);
		// extraEnv 允许覆盖（比如复现实验），以最终 env 为准
		const bootExpected = env.ANOTIFY_BOOT_ID || expectBoot;
		installExitHook();
		const proc = spawn(BIN, [], { env, stdio: ["ignore", "pipe", "pipe"] });
		LIVE_SERVERS.add(proc);
		proc.on("exit", () => LIVE_SERVERS.delete(proc));
		let logBuf = "";
		proc.stdout.on("data", (d) => { logBuf += d; });
		proc.stderr.on("data", (d) => { logBuf += d; });

		const base = `http://localhost:${p}`;
		// 等待健康（最多 6s）
		const deadline = Date.now() + 6000;
		let up = false;
		// foreign = 端口上确实有服务，但不是我们起的那个（boot 不匹配）
		let foreign = "";
		while (Date.now() < deadline) {
			// 进程意外退出（bind 失败等）→ 立即换端口重试
			if (proc.exitCode !== null) { break; }
			try {
				const r = await fetch(base + "/health");
				if (r.ok) {
					let boot = "";
					try {
						boot = ((await r.json()) || {}).boot || "";
					} catch {
						/* 不是 JSON：更不可能是我们的服务 */
					}
					if (boot === bootExpected) { up = true; break; }
					// 200 但不是我们 → 立刻放弃这个端口，别把别人的后端当自己的用
					foreign = `端口 ${p} 上跑着别的服务（/health 的 boot=${boot || "缺失"}，期望 ${bootExpected}）`;
					break;
				}
			} catch {
				/* not up yet */
			}
			await new Promise((r) => setTimeout(r, 200));
		}
		if (foreign) {
			// 把自己刚 spawn 的进程收掉（它多半已因 bind 失败退出）
			try { proc.kill("SIGKILL"); } catch { /* 已退出 */ }
			await waitProcExit(proc, 1000);
			lastErr = `${foreign} —— 上一次 e2e 的 server 没退干净，或另一个 worktree 正在跑同一套件`;
			removeTmpDir(tmp); // 失败尝试也必须零残留（#326）
			continue;
		}
		if (up) {
			// 注册库路径：无会话的请求（/v1/events 走 Bearer API Key）靠它解析默认命名空间。
			// 同一个 base 重新拉起服务（重试/重启）时旧缓存必须作废：库换了，ns id 也换了。
			// 服务真正用的库：调用方可能用 extraEnv.ANOTIFY_DB 指回老库
			// （persistence 套件的"重启后数据还在"就是这条路）。
			// 记成上面那个新 mkdtemp 的话，兜底会去查一个服务从未打开过的空库，
			// 于是 namespaces 查不到 → 不带 namespaceId → 机器入口 400。
			nsDbByBase.set(base, extraEnv.ANOTIFY_DB || dbPath);
			nsCache.delete(base);
			nsSessionByBase.delete(base);
			return {
				base,
				port: p,
				dbPath,
				tmp,
				log: () => logBuf,
				stop: () => {
					LIVE_SERVERS.delete(proc);
					stopProcSync(proc);
					removeTmpDir(tmp);
				},
			};
		}
		// 健康/启动失败：kill 进程，清理，记日志，换端口重试
		lastErr = logBuf;
		await stopProc(proc, 2000, 1000);
		removeTmpDir(tmp);
	}
	throw new Error(`服务启动失败（试 ${5} 个端口均不可用）:\n${lastErr}`);
}

// ---------- 播种（devseed 后门，仅用于非 auth 套件快速建用户/Key/会话） ----------
//
// `opts.admin`：devseed 的 `-admin`。系统保留期（`/v1/system/config` 与其只读 YAML）
// 是**管理员面**，用 member 会话读写在真实服务上是 403 —— 需要那两条路由的套件必须
// 显式要一个 admin 会话，不能靠「历史上 member 也能写」这个假设。
export function seed(dbPath, username = "e2e", opts = {}) {
	const args = ["-db", dbPath, "-username", username];
	if (opts.admin) args.push("-admin");
	if (opts.password) args.push("-password", opts.password);
	const out = execFileSync(DEVSEED_BIN, args, { encoding: "utf8" });
	const get = (k) => (out.match(new RegExp(`^${k}=(.*)$`, "m")) || [])[1];
	const session = get("SESSION");
	// 登记这个库的会话：#162 之后资源请求要带 namespaceId，而 /v1/events 这类
	// 机器入口只带 API Key（没有 Cookie）。留着会话，解析默认命名空间时就能走
	// 契约端点 GET /v1/namespaces，而不是退化成查库。
	if (session) nsSessionByDb.set(dbPath, session);
	return {
		uid: get("UID"),
		sendKey: get("SEND_KEY"),
		session,
		password: get("PASSWORD") || opts.password || "",
	};
}

const HARNESS_ENTRY = fileURLToPath(import.meta.url);
if (
	process.argv[1] &&
	path.resolve(process.argv[1]) === HARNESS_ENTRY &&
	process.argv.includes("--print-browser")
) {
	try {
		printBrowserBanner(browserSelection());
	} catch (e) {
		console.error(`❌ ${e && e.message ? e.message : e}`);
		process.exitCode = 1;
	}
	markCleanExit();
}

// ---------- 常用构造 ----------
