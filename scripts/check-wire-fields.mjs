#!/usr/bin/env node
/**
 * 契约字段守卫：前端 model 层读的 `spec.X` / `status.X` 必须在**服务端真的会发**。
 *
 * 两次真实事故：① `model.event` 透传 `spec.type`（EventSpec 没有）→ 首页事件行渲染出空
 * chip，被 44px 最小触控尺寸撑成空圆圈；② 「查看原始 JSON」里印 `"dispatched": []` ——
 * EventStatus 只有 `pruned`，服务端从不发，那是一条假事实。两次都不是逻辑写错，而是
 * 「前端以为有这个字段」：mock 比契约宽松，e2e/截图全绿，只有真机才露。
 *
 * 判据（#965）：每个读取点按**它所在作用域登记的那几个 schema** 精确判，对不上号即红。
 * 名字并集（全仓 json tag ∪ 全 api 属性名）已经删掉 —— 它防的是「从来没有过的字段」，
 * 防不住「刚被删的字段」：同名在别处活着，前端读它就永远绿，而后者正是上面两次的形状。
 *
 * 登记表过期即红：作用域改名/消失、schema 名不存在、声明了某类读取却一条都没有 ——
 * 门禁自己的绿不代表事实成立，所以登记表也要有执行者。
 */
import fs from "node:fs";
import path from "node:path";
import YAML from "yaml";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = process.cwd();
export const TOP = "(top)";
export const SCAN = ["web/partials.js", "web/traceview.js", "web/graphs.js", "web/source-editor.js"];

export const RULE = {
	UNREGISTERED: "unregistered-scope",
	NO_KIND: "kind-not-registered",
	NOT_IN_SCHEMA: "field-not-in-schema",
	STALE: "stale-registry",
	NO_WITNESS: "witness-unresolved",
};

/* 作用域 = `<文件>:<顶层函数名>`。值是该作用域里 `spec.` / `st.` 分别指向的 schema。
 * `st.attemptIndex` 只能由 TaskStatus 担保 —— 别处同名不算数。 */
const WIRE = {
	"web/partials.js:modelEvent": { spec: ["EventSpec"], status: ["EventStatus"] },
	"web/partials.js:modelSource": { spec: ["SourceSpec"], status: ["SourceStatus"] },
	"web/partials.js:modelCapability": { status: ["CapabilityStatus"] },
	"web/partials.js:modelTask": { spec: ["TaskSpec"], status: ["TaskStatus"] },
	"web/partials.js:modelNode": { spec: ["NodeSpec"], status: ["NodeStatus"] },
	"web/partials.js:modelPlaybook": { spec: ["PlaybookSpec"], status: ["PlaybookStatus"] },
	"web/partials.js:apiError": { status: ["Status", "AuthError"] },
	"web/partials.js:observedOf": { status: ["CapabilityStatus"] },
	"web/partials.js:mountLayout": { status: ["NamespaceStatus"] },
	"web/traceview.js:normalizeTask": { spec: ["TaskSpec"], status: ["TaskStatus"] },
	"web/graphs.js:nextOf": { spec: ["CapabilitySpec"] },
	"web/graphs.js:targetsOf": { spec: ["SourceSpec"] },
	"web/graphs.js:taskOf": { spec: ["TaskSpec"], status: ["TaskStatus"] },
	"web/source-editor.js:(top)": { spec: ["EventSpec", "SourceSpec"] },
};

/* 名字叫 spec/st 但**不是** wire 对象的作用域（本地选项 / 视图模型）。必须给理由与证人，
 * 作用域消失或证人失效即红 —— 这是「免检」唯一的口子，且它有执行者。 */
const LOCAL = {
	"web/graphs.js:renderFlow": {
		kinds: ["spec"],
		why: "renderFlow(host, spec, silk) 的 spec 是调用方传的布局选项（nodes/edges/rankdir/rankSep/…），不是任何资源的 payload",
		witness: "web/graphs.js:capabilityFlow",
	},
};

/* 已知遗留：服务端不发、契约里也没有，但当前**不产生用户可见的错误显示**。
 * 写在这里是为了让守卫只对「新出现」的字段报错；每条都注明为什么不修。 */
const KNOWN_DEAD = new Map([
	["warnings@web/partials.js", "API 错误信封（Status）的可选 warnings：Status 契约里没有这个字段、服务端恒不发；前端是「有就用」，无展示位。资源写入回执的顶层 warnings[]（string[]，见 CONTRACT.md §3.1）是另一条面，不在本条目范围内——本条目带文件后缀，只豁免这一个读取点"],
	["blocker", "playbook status 的 v3 遗留：if 分支在真实数据下不执行；mock 仍在造（G1 系列测试依赖），另立事项"],
	["machineLimits", "node：服务端不发，页面已回退到 localLimits（显示正确）"],
	["overrideStale", "node：服务端不发，node.html 仅 `=== true` 时渲染徽章（永不出现）"],
	["dispatched", "event：EventStatus 只有 pruned；页面已不再展示，模型层保留透传"],
	["deliveredAt", "event：契约里没有；模型层保留，没有展示位"],
	["instanceId", "task：TaskStatus 没有；message.html 那一行已删"],
	["localLimits", "node：NodeStatus 没有；页面回退到 spec.limits（显示正确）"],
]);

const READ_RE = /\b(spec|st|status)\.([A-Za-z_][A-Za-z0-9_]*)/g;
const FN_RE = /^\tfunction\s+(\w+)/;
const COMMENT_RE = /^\s*(\*|\/\/|\/\*)/;

export function scanFile(file, text) {
	const out = [];
	let fn = TOP;
	text.split("\n").forEach((line, i) => {
		const decl = FN_RE.exec(line);
		if (decl) fn = decl[1];
		if (COMMENT_RE.test(line)) return;
		for (const m of line.matchAll(READ_RE)) {
			out.push({ file, scope: `${file}:${fn}`, kind: m[1] === "spec" ? "spec" : "status", name: m[2], line: i + 1, text: line.trim() });
		}
	});
	return out;
}

export function audit({ files, schemas, repo, wire = WIRE, local = LOCAL, knownDead = KNOWN_DEAD }) {
	const problems = [];
	const seen = new Map();
	for (const [file, text] of files) {
		for (const r of scanFile(file, text)) {
			if (!seen.has(r.scope)) seen.set(r.scope, new Set());
			seen.get(r.scope).add(r.kind);
			if (knownDead.has(r.name) || knownDead.has(`${r.name}@${r.file}`)) continue;
			const localScope = local[r.scope];
			if (localScope && localScope.kinds.includes(r.kind)) continue;
			const entry = wire[r.scope];
			if (!entry) {
				problems.push({ rule: RULE.UNREGISTERED, file: r.file, line: r.line, name: `${r.kind === "spec" ? "spec" : "st"}.${r.name}`,
					detail: `作用域 ${r.scope} 没有登记 schema`, text: r.text });
				continue;
			}
			const schemasOfKind = entry[r.kind];
			if (!schemasOfKind) {
				problems.push({ rule: RULE.NO_KIND, file: r.file, line: r.line, name: `${r.kind}.${r.name}`,
					detail: `${r.scope} 没登记 ${r.kind} 指向的 schema`, text: r.text });
				continue;
			}
			if (schemasOfKind.some((s) => schemas.get(s)?.has(r.name))) continue;
			problems.push({ rule: RULE.NOT_IN_SCHEMA, file: r.file, line: r.line, name: `${r.kind}.${r.name}`,
				detail: `不在 ${schemasOfKind.join(" / ")}`, text: r.text });
		}
	}
	const dedup = new Map();
	for (const p of problems) dedup.set(`${p.rule}|${p.file}|${p.line}|${p.name}`, p);
	problems.length = 0;
	problems.push(...dedup.values());
	problems.push(...registryProblems({ files, schemas, repo, seen, wire, local }));
	return { problems, seen };
}

export function registryProblems({ files, schemas, repo, seen, wire, local }) {
	const problems = [];
	const check = (key, entry, isLocal) => {
		const [file, fn] = key.split(":");
		const text = files.get(file);
		const stale = (detail) => problems.push({ rule: RULE.STALE, file, line: 0, name: key, detail, text: "" });
		if (text == null) return stale(`${key} 指向的文件不在扫描面 ${SCAN.join(" / ")}`);
		if (fn !== TOP && !new RegExp(`^\\tfunction\\s+${fn}\\b`, "m").test(text)) return stale(`${key} 指向的函数已不存在（改名/删除 → 登记要跟）`);
		const kinds = isLocal ? entry.kinds : Object.keys(entry).filter((k) => k === "spec" || k === "status");
		for (const kind of kinds) {
			if (seen.get(key)?.has(kind)) continue;
			stale(`${key} 登记了 ${kind}，但该作用域一条 ${kind}.x 都没读到（读取点已搬走 → 登记要删）`);
		}
		if (isLocal) {
			if (!entry.why) problems.push({ rule: RULE.NO_WITNESS, file, line: 0, name: key, detail: "LOCAL 登记缺理由", text: "" });
			const [wfile, ident] = String(entry.witness || "").split(":");
			const wtext = ident ? repo.read(wfile) : null;
			if (wtext == null || !wtext.includes(ident)) {
				problems.push({ rule: RULE.NO_WITNESS, file, line: 0, name: key, detail: `证人 ${entry.witness} 解析不了（文件不存在或不含该标识）`, text: "" });
			}
		}
		if (!isLocal) {
			for (const kind of kinds) for (const s of entry[kind]) {
				if (!schemas.has(s)) problems.push({ rule: RULE.STALE, file, line: 0, name: key, detail: `登记的 schema ${s} 在 api/*.yaml 里不存在`, text: "" });
			}
		}
	};
	for (const [key, entry] of Object.entries(wire)) check(key, entry, false);
	for (const [key, entry] of Object.entries(local)) check(key, entry, true);
	return problems;
}

export function loadSchemas(readText) {
	const schemas = new Map();
	let files = 0;
	for (const f of fs.readdirSync(path.join(ROOT, "api")).filter((x) => x.endsWith(".yaml")).sort()) {
		let doc;
		try {
			doc = YAML.parse(readText(`api/${f}`));
		} catch (e) {
			return { err: `api/${f} 解析失败：${e.message}` };
		}
		files++;
		for (const [name, sch] of Object.entries(doc?.components?.schemas || {})) {
			const props = new Set(Object.keys(sch?.properties || {}));
			if (props.size) schemas.set(name, props);
		}
	}
	return { schemas, files };
}

const USAGE = `用法：
  node scripts/check-wire-fields.mjs              # 体检：exit 0 绿 / 1 有 findings / 2 环境或解析问题
  node scripts/check-wire-fields.mjs --self-test  # 守卫自身的红/绿双侧自证
  node scripts/check-wire-fields.mjs --help

判据（#965）：扫描面 ${SCAN.join(" / ")} 里每个 \`spec.x\` / \`st.x\` 读取点，
按它所在作用域在 WIRE 里登记的 schema 精确判字段；作用域没登记 → 红（LOCAL 是唯一
「不是 wire」的口子，带理由 + 证人）；登记表指向不存在的函数 / schema / 空作用域 → 红。`;

function main() {
	const argv = process.argv.slice(2);
	if (argv.includes("--self-test")) return selfTest();
	if (argv.includes("--help") || argv.includes("-h")) return console.log(USAGE), 0;
	if (argv.length) {
		console.error(`未知参数：${argv[0]}\n\n${USAGE}`);
		return 2;
	}
	const repo = { read: (p) => { try { return fs.readFileSync(path.join(ROOT, p), "utf8"); } catch { return null; } } };
	const files = new Map();
	for (const f of SCAN) {
		const text = repo.read(f);
		if (text == null) {
			console.error(`❌ 扫描面文件不存在：${f}（扫描面写错或文件被移走 → 守卫会静默变绿）`);
			return 2;
		}
		files.set(f, text);
	}
	const { schemas, files: apiFiles, err } = loadSchemas(repo.read);
	if (err) return console.error(`❌ ${err}`), 2;
	if (!schemas.size || !apiFiles) return console.error("❌ api/*.yaml 里一个 schema 都没解析到（契约面归零 ≠ 通过）"), 2;
	const { problems, seen } = audit({ files, schemas, repo });
	const reads = [...files.values()].reduce((n, t) => n + scanFile("", t).length, 0);
	if (!reads || !seen.size) return console.error("❌ 一个读取点都没扫到（解析器归零 ≠ 通过）"), 2;
	if (problems.length) {
		console.error(`✗ 契约字段守卫失败（${problems.length} 处）：\n`);
		for (const p of problems) {
			console.error(`  [${p.rule}] ${p.file}:${p.line}  ${p.name}  ${p.detail}`);
			if (p.text) console.error(`     ${p.text.slice(0, 90)}`);
		}
		console.error(
			"\n修法三选一：①页面/模型不该读这个字段 → 删掉；②它确实该存在 → 先加进 api/*.yaml 与 Go DTO，再来读；" +
				"\n③这个作用域读的是本地选项/视图模型 → 登记进 LOCAL（写清理由 + 证人）。",
		);
		return 1;
	}
	console.log(
		`✅ 契约字段守卫通过（${schemas.size} 个 schema、${seen.size} 个作用域、${reads} 个读取点；` +
			`登记 wire ${Object.keys(WIRE).length} / local ${Object.keys(LOCAL).length}、已知遗留 ${KNOWN_DEAD.size}）`,
	);
	return 0;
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
	const schemas = new Map([
		["TaskSpec", new Set(["capability"])],
		["TaskStatus", new Set(["attemptIndex"])],
		["OtherStatus", new Set(["attemptIndex"])],
	]);
	const wire = { "a.js:taskOf": { status: ["TaskStatus"] } };
	const repo = { read: (p) => (p === "a.js" ? "function taskOf(tk) {}" : null) };
	const run = (files, opts = {}) =>
		audit({ files, schemas: opts.schemas || schemas, repo: opts.repo || repo, wire: opts.wire || wire, local: opts.local || {}, knownDead: opts.knownDead || new Map() });
	const src = (body) => new Map([["a.js", `(function () {\n\tfunction taskOf(tk) {\n${body}\n\t}\n})();\n`]]);
	const narrowed = new Map([...schemas].map(([k, v]) => [k, new Set([...v].filter((x) => x !== "attemptIndex"))]));

	check("① 字段在登记的 schema 里 → 绿", run(src("\t\treturn st.attemptIndex;")).problems.length === 0);
	check(
		"② 字段只在**别的** schema 里还活着（并集时代的假绿）→ 红",
		(() => {
			const r = run(src("\t\treturn st.attemptIndex;"), { schemas: narrowed });
			return r.problems.length === 1 && r.problems[0].rule === RULE.NOT_IN_SCHEMA;
		})(),
		"删掉 TaskStatus.attemptIndex 后应判红，哪怕 OtherStatus 里还有同名",
	);
	check("③ 作用域没登记 → 红", run(new Map([["a.js", "\tfunction other(x) {\n\t\treturn st.attemptIndex;\n\t}\n"]])).problems.some((p) => p.rule === RULE.UNREGISTERED));
	check(
		"④ LOCAL 登记（理由 + 证人解析成功）→ 绿",
		run(src("\t\treturn spec.nodes;"), { wire: {}, local: { "a.js:taskOf": { kinds: ["spec"], why: "选项对象", witness: "a.js:taskOf" } } }).problems.length === 0,
	);
	check(
		"⑤ LOCAL 证人失效 → 红",
		run(src("\t\treturn spec.nodes;"), { wire: {}, local: { "a.js:taskOf": { kinds: ["spec"], why: "选项对象", witness: "a.js:noSuchThing" } } }).problems.some((p) => p.rule === RULE.NO_WITNESS),
	);
	check(
		"⑥ 登记项过期（函数已改名）→ 红",
		run(new Map([["a.js", "\tfunction renamed(x) {\n\t\treturn st.attemptIndex;\n\t}\n"]])).problems.some((p) => p.rule === RULE.STALE),
	);
	check(
		"⑦ 登记项过期（作用域里一条该 kind 的读取都没有）→ 红",
		run(src("\t\treturn st.attemptIndex;"), { wire: { "a.js:taskOf": { spec: ["TaskSpec"], status: ["TaskStatus"] } } }).problems.some((p) => p.rule === RULE.STALE),
	);
	check(
		"⑧ KNOWN_DEAD（带文件后缀）只豁免那一个读取点 → 绿",
		run(src("\t\treturn st.attemptIndex;"), { knownDead: new Map([["attemptIndex@a.js", "已知遗留"]]) }).problems.length === 0,
	);
	check(
		"⑨ 登记的 schema 名不存在 → 红",
		run(src("\t\treturn st.attemptIndex;"), { wire: { "a.js:taskOf": { status: ["NoSuchSchema"] } } }).problems.some((p) => p.rule === RULE.STALE),
	);
	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（精确判定 / 删字段判红 / 未登记作用域 / LOCAL 与证人 / 登记过期 / 已知遗留 / 空 schema）");
	return 0;
}

if (runsAsMain(import.meta.url)) process.exit(main());
