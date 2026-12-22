#!/usr/bin/env node
/* spec-doc: 本文件是「每个 server 文件写哪族错误信封」这条检查自己的规格说明 —— 登记表语义、判据、例外面与 --self-test 夹具都写在本文件里，它描述的是本文件实现的检查。
 * 错误信封归属守卫（#1165）
 *
 * 两套错误信封是契约明文规定的，不是 bug：
 *   · auth 域 = `{"error":"…"}`（`AuthError`，`api/auth.yaml` 头部「本域 4xx/5xx 全部是 AuthError*」）；
 *   · 资源域 = `Status` 信封（apiVersion/kind/status/code/reason，`writeAPIError`）；
 *   · 产物上传 = A1 动作文档 `{"error":"<协议码>"}`（`NodeUploadError`，节点侧只认这个形状）。
 *
 * 危险不在「两套并存」，而在**抄隔壁文件抄错**：编译通过、成功响应测试通过、错误分支的断言
 * 通常只看状态码 —— 于是同一个 400 在两个端点有不同正文，客户端被迫维护两套解析路径
 * （`internal/server/api_page.go` 的 `pageLimit` / `pageLimitPlain` 就是这条缝的化石）。
 *
 * 判据（登记 + 反证，不猜）：
 *   登记表 `internal/server/error-envelopes.json` 逐个文件声明 `family`（auth / status / nodeUpload）。
 *   ① `UNREGISTERED_FILE`：文件里有写出口调用却没登记 —— 新增 handler 必须**做一次选择**；
 *   ② `FAMILY_MISMATCH`：登记 auth 却调 `writeAPIError(`（或反之）；
 *   ③ `FAMILY_MIXED`：同一个文件同时写两族（契约说的是「按文件切」，混用即分叉的开始）；
 *   ④ `STALE_FILE`：登记了但文件里一条写出口调用/定义都扫不到（改名/删除/搬走 → 登记要跟）；
 *   ⑤ `HANDROLLED_ENVELOPE`：写出口函数体**之外**手拼 `map[string]string{"error"…}`（绕过出口）；
 *   ⑥ `REGISTRY_INVALID`：登记表本身坏了（未知 family、写出口重名、写出口定义已不存在）→ 退 2；
 *   ⑦ `SCAN_FLOOR`：调用点总数低于下限（解析器坏了会让整个守卫静默变绿）→ 退 2。
 *
 * @guard scripts/check-error-envelopes.mjs#FAMILY_MISMATCH
 * @count node scripts/check-error-envelopes.mjs
 *
 * 用法：
 *   node scripts/check-error-envelopes.mjs              检查本仓
 *   node scripts/check-error-envelopes.mjs --self-test  红/绿双侧自证（含真文件变异）
 *   node scripts/check-error-envelopes.mjs --help
 * 退出码：0 通过 / 1 有违规 / 2 登记表或扫描面坏了。
 */
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const SCAN_DIR = "internal/server";
export const REGISTRY_PATH = "internal/server/error-envelopes.json";
export const MIN_CALL_SITES = 600;

export const CODES = {
	UNREGISTERED_FILE: "UNREGISTERED_FILE",
	FAMILY_MISMATCH: "FAMILY_MISMATCH",
	FAMILY_MIXED: "FAMILY_MIXED",
	STALE_FILE: "STALE_FILE",
	HANDROLLED_ENVELOPE: "HANDROLLED_ENVELOPE",
	REGISTRY_INVALID: "REGISTRY_INVALID",
	SCAN_FLOOR: "SCAN_FLOOR",
};

const FUNC_DEF = /^func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)\s*\(/;
const COMMENT_LINE = /^\s*(\/\/|\*|\/\*)/;
const TOP_LEVEL = /^(?:\}|(?:var|const|type|import)\b)/;
const HANDROLLED = /map\[string\]string\{\s*"error"/;
const OUTLET_CALL = /(^|[^\w.])(writeErr|writeAPIError|writeStatus|writeStatusDoc|writeInternal|writeReadJSONErr|writeArtifactActionError)\(/;
const stripOutletCalls = (text) => text.split("\n").filter((line) => FUNC_DEF.test(line) || !OUTLET_CALL.test(line)).join("\n");

export function goFiles(dir) {
	const out = [];
	for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
		const rel = path.join(dir, entry.name);
		if (entry.isDirectory()) {
			if (entry.name === "dist" || entry.name === "testdata") continue;
			out.push(...goFiles(rel));
		} else if (entry.name.endsWith(".go") && !entry.name.endsWith("_test.go")) out.push(rel);
	}
	return out;
}

export function outletMap(registry) {
	const map = new Map();
	const problems = [];
	for (const [family, def] of Object.entries(registry?.families || {})) {
		const outlets = Array.isArray(def?.outlets) ? def.outlets : null;
		if (!outlets || !outlets.length) {
			problems.push(`family ${family} 没有 outlets 列表`);
			continue;
		}
		if (!def.schema) problems.push(`family ${family} 没有 schema 名（契约里它对应哪个响应体）`);
		for (const name of outlets) {
			if (map.has(name)) problems.push(`写出口 ${name} 同时登记在 ${map.get(name)} 与 ${family}`);
			else map.set(name, family);
		}
	}
	return { map, problems };
}

export function scanFile(file, text, outlets) {
	const calls = [];
	const definitions = [];
	const handrolled = [];
	let fn = null;
	text.split("\n").forEach((line, i) => {
		if (COMMENT_LINE.test(line)) return;
		const def = FUNC_DEF.exec(line);
		if (def) {
			fn = def[1];
			if (outlets.has(fn)) definitions.push({ name: fn, family: outlets.get(fn), line: i + 1 });
			return;
		}
		if (TOP_LEVEL.test(line)) fn = null;
		if (HANDROLLED.test(line) && !(fn && outlets.has(fn))) {
			handrolled.push({ file, line: i + 1, text: line.trim() });
		}
		for (const [name, family] of outlets) {
			if (new RegExp(`(^|[^\\w.])${name}\\(`).test(line)) {
				calls.push({ file, name, family, line: i + 1, text: line.trim() });
			}
		}
	});
	return { file, calls, definitions, handrolled };
}

export function evaluate({ sources, registry }) {
	const { map: outlets, problems: outletProblems } = outletMap(registry);
	const files = registry?.files;
	const registryProblems = [...outletProblems];
	if (!files || typeof files !== "object") registryProblems.push("登记表缺 files");
	const known = new Set(Object.keys(registry?.families || {}));
	const declared = new Map();
	for (const [file, entry] of Object.entries(files || {})) {
		const family = typeof entry === "string" ? entry : entry?.family;
		if (!known.has(family)) registryProblems.push(`${file} 登记的 family ${family} 不在 families 里`);
		declared.set(file, family);
	}
	const scanned = sources.map((s) => scanFile(s.file, s.text, outlets));
	const definedOutlets = new Set(scanned.flatMap((s) => s.definitions.map((d) => d.name)));
	for (const name of outlets.keys()) {
		if (!definedOutlets.has(name)) {
			registryProblems.push(`写出口 ${name} 在扫描面里没有定义（改名/删除后登记必须跟着改，否则判据静默归零）`);
		}
	}
	const problems = [];
	for (const s of scanned) {
		const families = new Set([...s.calls.map((c) => c.family), ...s.definitions.map((d) => d.family)]);
		if (families.size > 1) {
			const detail = [...families].join(" + ");
			problems.push({ code: CODES.FAMILY_MIXED, file: s.file, line: 0, detail: `同一文件写了两族信封（${detail}）` });
		}
		if (families.size) {
			const actual = [...families][0];
			if (!declared.has(s.file)) {
				problems.push({
					code: CODES.UNREGISTERED_FILE,
					file: s.file,
					line: [...s.calls, ...s.definitions].sort((a, b) => a.line - b.line)[0].line,
					detail: `用了 ${actual} 信封但没登记（新文件必须在 ${REGISTRY_PATH} 里选一族）`,
				});
			} else if (declared.get(s.file) !== actual) {
				for (const c of [...s.calls, ...s.definitions]) {
					if (c.family === declared.get(s.file)) continue;
					problems.push({
						code: CODES.FAMILY_MISMATCH,
						file: s.file,
						line: c.line,
						detail: `登记 ${declared.get(s.file)}，这里用 ${c.name}( → ${c.family}`,
						text: c.text,
					});
				}
			}
		}
		for (const h of s.handrolled) {
			problems.push({
				code: CODES.HANDROLLED_ENVELOPE,
				file: h.file,
				line: h.line,
				detail: "手拼 {\"error\"…} 信封：走登记过的写出口（writeErr / writeArtifactActionError）",
				text: h.text,
			});
		}
	}
	const byFile = new Map(scanned.map((s) => [s.file, s]));
	for (const file of declared.keys()) {
		const s = byFile.get(file);
		if (!s) {
			problems.push({ code: CODES.STALE_FILE, file, line: 0, detail: "登记的文件不在扫描面（已删除/改名 → 删掉这条登记）" });
			continue;
		}
		if (!s.calls.length && !s.definitions.length) {
			problems.push({ code: CODES.STALE_FILE, file, line: 0, detail: "登记了但该文件一条写出口调用/定义都没扫到（过期条目）" });
		}
	}
	const callSites = scanned.reduce((n, s) => n + s.calls.length, 0);
	const stats = { files: scanned.length, callSites, registered: declared.size, families: known.size, outlets: outlets.size };
	if (registryProblems.length) return { exitCode: 2, problems: [], registryProblems, fatal: CODES.REGISTRY_INVALID, stats };
	if (callSites < MIN_CALL_SITES) {
		return {
			exitCode: 2,
			problems: [],
			registryProblems: [`扫描面只有 ${callSites} 个写出口调用（下限 ${MIN_CALL_SITES}）—— 解析器归零不等于通过`],
			fatal: CODES.SCAN_FLOOR,
			stats,
		};
	}
	return { exitCode: problems.length ? 1 : 0, problems, registryProblems: [], fatal: null, stats };
}

function readRepo(root, rel) {
	return fs.readFileSync(path.resolve(root, rel), "utf8");
}

export function loadRepo(root = ROOT) {
	const registry = JSON.parse(readRepo(root, REGISTRY_PATH));
	const sources = goFiles(path.join(root, SCAN_DIR)).map((abs) => {
		const file = path.relative(root, abs).split(path.sep).join("/");
		return { file, text: fs.readFileSync(abs, "utf8") };
	});
	return { registry, sources };
}

function firstReplace(text, from, to) {
	const i = text.indexOf(from);
	if (i < 0) return null;
	return text.slice(0, i) + to + text.slice(i + from.length);
}

function insertAfterFunc(text, name, insert) {
	const start = text.indexOf(`func ${name}(`);
	if (start < 0) return null;
	const end = text.indexOf("\n}\n", start);
	if (end < 0) return null;
	return `${text.slice(0, end + 3)}\n${insert}\n${text.slice(end + 3)}`;
}

function selfTest() {
	let failed = 0;
	const run = (name, want, patch) => {
		const base = loadRepo();
		const patched = { registry: base.registry, sources: base.sources, ...patch(base) };
		const res = evaluate(patched);
		const codes = [...res.problems.map((p) => p.code), ...(res.fatal ? [res.fatal] : [])];
		const got = res.exitCode === 0 ? "GREEN" : res.exitCode === 2 ? res.fatal : codes.join(",");
		const okRes = want === "GREEN" ? res.exitCode === 0 && res.stats.callSites >= MIN_CALL_SITES : codes.includes(want);
		if (okRes) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name} — 期望 ${want}，实际 ${got}${res.registryProblems.length ? `（${res.registryProblems[0]}）` : ""}`);
		}
	};
	const withText = (file, fn) => (base) => ({
		sources: base.sources.map((s) => (s.file === file ? { file, text: fn(s.text) } : s)),
	});
	const withRegistry = (fn) => (base) => ({ registry: fn(structuredClone(base.registry)) });

	run("① 本仓当前登记与实际一致 → 绿", "GREEN", (base) => base);
	run(
		"② auth_handlers.go 里 writeErr( 改成 writeAPIError( → 红 FAMILY_MISMATCH",
		CODES.FAMILY_MISMATCH,
		withText("internal/server/auth_handlers.go", (t) => firstReplace(t, "writeErr(", "writeAPIError(")),
	);
	run(
		"③ resource_task.go 里 writeAPIError( 改成 writeErr( → 红 FAMILY_MISMATCH",
		CODES.FAMILY_MISMATCH,
		withText("internal/server/resource_task.go", (t) => firstReplace(t, "writeAPIError(", "writeErr(")),
	);
	run(
		"④ 同一文件既 writeErr( 又 writeAPIError( → 红 FAMILY_MIXED",
		CODES.FAMILY_MIXED,
		withText("internal/server/resource_task.go", (t) => `${t}\nfunc x(w http.ResponseWriter) {\n\twriteErr(w, 400, "x")\n}\n`),
	);
	run(
		"⑤ 新文件没登记 → 红 UNREGISTERED_FILE",
		CODES.UNREGISTERED_FILE,
		(base) => ({
			sources: [...base.sources, { file: "internal/server/resource_brand_new.go", text: "package server\n\nfunc y(w http.ResponseWriter) {\n\twriteAPIError(w, nil)\n}\n" }],
		}),
	);
	run(
		"⑥ 登记了但一条都没扫到 → 红 STALE_FILE",
		CODES.STALE_FILE,
		withRegistry((r) => {
			r.files["internal/server/config.go"] = { family: "status" };
			return r;
		}),
	);
	run(
		"⑦ 登记的文件已删除 → 红 STALE_FILE",
		CODES.STALE_FILE,
		withRegistry((r) => {
			r.files["internal/server/gone_forever.go"] = { family: "status" };
			return r;
		}),
	);
	run(
		"⑧ 写出口函数体之外手拼 {error} → 红 HANDROLLED_ENVELOPE",
		CODES.HANDROLLED_ENVELOPE,
		withText("internal/server/resource_node.go", (t) => `${t}\nfunc z(w http.ResponseWriter) {\n\twriteJSON(w, 400, map[string]string{"error": "x"})\n}\n`),
	);
	run(
		"⑨ 登记表里写出口拼错（writeErrX）→ 退 2 REGISTRY_INVALID",
		CODES.REGISTRY_INVALID,
		withRegistry((r) => {
			r.families.auth.outlets = ["writeErrX", "writeInternal", "writeReadJSONErr"];
			return r;
		}),
	);
	run(
		"⑩ 同一写出口登记进两族 → 退 2",
		CODES.REGISTRY_INVALID,
		withRegistry((r) => {
			r.families.status.outlets.push("writeErr");
			return r;
		}),
	);
	run(
		"⑪ 扫描面归零 → 退 2 SCAN_FLOOR（不许静默变绿）",
		CODES.SCAN_FLOOR,
		(base) => ({ sources: base.sources.map((s) => ({ file: s.file, text: stripOutletCalls(s.text) })) }),
	);
	run(
		"⑫ 登记表多一个不存在的 family → 退 2",
		CODES.REGISTRY_INVALID,
		withRegistry((r) => {
			r.files["internal/server/resource_task.go"] = { family: "sql_errors" };
			return r;
		}),
	);
	run(
		"⑬ 写出口定义之后的包级手拼信封 → 红 HANDROLLED_ENVELOPE",
		CODES.HANDROLLED_ENVELOPE,
		withText("internal/server/handlers.go", (t) => insertAfterFunc(t, "writeErr", 'var sneakyErrBody = map[string]string{"error": "x"}')),
	);
	{
		const base = loadRepo();
		const printed = [];
		const code = runCheck({
			repo: { registry: base.registry, sources: base.sources.map((s) => ({ file: s.file, text: stripOutletCalls(s.text) })) },
			log: () => {},
			error: (line) => printed.push(String(line)),
		});
		if (code === 2 && printed.some((line) => line.includes(`[${CODES.SCAN_FLOOR}]`))) console.log("  ✅ ⑭ 判据自身坏了 → 退出码 2 且报出规则码（不是一律打 REGISTRY_INVALID）");
		else {
			failed++;
			console.error(`  ❌ ⑭ 判据自坏路径 —— 期望 exit 2 + [${CODES.SCAN_FLOOR}]，实际 exit ${code}，输出 ${JSON.stringify(printed).slice(0, 160)}`);
		}
	}

	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（本仓真绿 / 两族互串 / 同文件混用 / 未登记新文件 / 过期登记两条 / 手拼信封两条 / 登记表三条 / 扫描面归零；⑪⑭ 共用同一份扫描面归零变异，⑭ 多钉一步「退出码 2 + 报出规则码」；②③⑬ 是对**真文件**做的变异，不靠 fixture）");
	return 0;
}

export function runCheck({ repo, log = console.log, error = console.error } = {}) {
	let loaded;
	try {
		loaded = repo || loadRepo();
	} catch (err) {
		error(`✗ 读不了扫描面或登记表（${err.message}）—— 按环境问题退出 2`);
		return 2;
	}
	const res = evaluate(loaded);
	if (res.registryProblems.length) {
		error(`✗ [${res.fatal || CODES.REGISTRY_INVALID}] 判据自身坏了：`);
		for (const p of res.registryProblems) error(`  ${p}`);
		return 2;
	}
	if (res.problems.length) {
		error(`✗ 错误信封归属守卫失败（${res.problems.length} 处）：\n`);
		for (const p of res.problems) {
			error(`  [${p.code}] ${p.file}:${p.line}  ${p.detail}`);
			if (p.text) error(`     ${p.text.slice(0, 90)}`);
		}
		error(
			`\n修法：①这个文件就该用这一族 → 改回对应写出口（auth=writeErr，资源=writeAPIError，产物上传=writeArtifactActionError）；` +
				`\n②它确实是另一族 → 在 ${REGISTRY_PATH} 改登记（并说明为什么这个文件该跨族）；` +
				"\n③新文件 → 先在登记表里选一族。",
		);
		return 1;
	}
	log(
		`✅ 错误信封归属一致（${res.stats.files} 个文件、${res.stats.callSites} 个写出口调用点；` +
			`登记 ${res.stats.registered} 个文件 / ${res.stats.outlets} 个写出口 → ${res.stats.families} 族信封）`,
	);
	return 0;
}

function main(argv) {
	if (argv.includes("--self-test")) return selfTest();
	if (argv.includes("--help") || argv.includes("-h")) {
		console.error(
			[
				"用法：node scripts/check-error-envelopes.mjs [--self-test]",
				`扫描面：${SCAN_DIR}/*.go（不含 _test.go / dist）；登记表：${REGISTRY_PATH}`,
				"退出码：0 通过 / 1 未登记、混用或登记不符 / 2 登记表或扫描面坏了",
			].join("\n"),
		);
		return 0;
	}
	const unknown = argv.filter((a) => !["--self-test", "--help", "-h"].includes(a));
	if (unknown.length) {
		console.error(`未知参数：${unknown[0]}\n\n用法：node scripts/check-error-envelopes.mjs [--self-test|--help]`);
		return 2;
	}
	return runCheck();
}

if (runsAsMain(import.meta.url)) process.exit(main(process.argv.slice(2)));
