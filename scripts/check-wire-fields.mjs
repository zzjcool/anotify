#!/usr/bin/env node
/**
 * 契约字段守卫：前端 model 层读的 `spec.X` / `status.X` 必须在**服务端真的会发**。
 *
 * 为什么需要它（真实事故，两次）：
 *   ① `model.event` 透传 `spec.type`（v4 的 EventSpec 没有 severity）→ 首页事件行
 *      渲染出一个空 chip，被 44px 最小触控尺寸撑成空圆圈；
 *   ② 「查看原始 JSON」里印 `"dispatched": []` —— EventStatus 只有 `pruned`，
 *      服务端从不发这个字段，那是一条假事实。
 * 两次都不是逻辑写错，而是「前端以为有这个字段」。mock 又往往比契约宽松，
 * 于是 e2e/截图全绿，只有真机才露。
 *
 * 判定方法（#965 起按作用域登记精确判）：作用域 = `<文件>:<顶层函数名>`，`WIRE` 里登记它读的
 * `spec.` / `st.` 各指向哪几个 `api/*.yaml` schema —— 字段只由登记的那几个担保（旧判据是全仓
 * json tag ∪ api 属性名并集，任一存在即放行，防不住「刚被删、同名在别处还活着」的字段）。
 *
 * 登记表也有执行者（过期即红）：指向的文件/函数已不存在、schema 名不存在、登记了某类读取却
 * 一条 `x.y` 都没扫到，都判红（三条各有一组自测钉着，见 ⑪⑫⑬）。
 * `LOCAL` 是「名字叫 spec/st 但不是 wire 对象」的唯一口子，必须给理由 + 证人（证人解析不了即红）。
 *
 * 只扫 model 层的读取点（`spec.X` / `st.X` / `status.X`），不扫页面里对**已建模对象**的访问 ——
 * 那一层是 `model.event().reason` 这种形态，名字已经过这次校验。
 *
 * 退出码：0 通过 / 1 未知字段或过期登记 / 2 `api/*.yaml` 解析失败、扫描面缺失或解析归零（不静默跳过）。
 */
import fs from "node:fs";
import path from "node:path";
import YAML from "yaml";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = process.cwd();
export const TOP = "(top)";

const SCAN = ["web/partials.js", "web/traceview.js", "web/graphs.js", "web/source-editor.js"];

export const CODES = {
	UNKNOWN_FIELD: "UNKNOWN_FIELD",
	UNREGISTERED_SCOPE: "UNREGISTERED_SCOPE",
	KIND_NOT_REGISTERED: "KIND_NOT_REGISTERED",
	STALE_REGISTRY: "STALE_REGISTRY",
	WITNESS_UNRESOLVED: "WITNESS_UNRESOLVED",
	KNOWN_DEAD_STALE: "KNOWN_DEAD_STALE",
	KNOWN_DEAD_EXPIRED: "KNOWN_DEAD_EXPIRED",
	API_PARSE: "API_PARSE",
};

/* 值是该作用域里 `spec.` / `st.` 分别指向的 schema。`st.attemptIndex` 只能由 TaskStatus 担保 ——
 * 别处同名不算数。 */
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

/* 名字叫 spec/st 但**不是** wire 对象的作用域（本地选项 / 视图模型）。免检的唯一口子，且它有执行者。 */
const LOCAL = {
	"web/graphs.js:renderFlow": {
		kinds: ["spec"],
		why: "renderFlow(host, spec, silk) 的 spec 是调用方传的布局选项（nodes/edges/rankdir/rankSep/…），不是任何资源的 payload",
		witness: "web/graphs.js:capabilityFlow",
	},
};

export const KNOWN_DEAD_UNTIL = "2027-06-30";

/* 已知遗留：服务端不发、契约里也没有，但当前**不产生用户可见的错误显示**。
 * @guard scripts/check-wire-fields.mjs#UNKNOWN_FIELD
 * 写在这里是为了让守卫只对「新出现」的字段报错；每条都注明为什么不修。
 * 登记了却没有读取点命中 → KNOWN_DEAD_STALE；过了 KNOWN_DEAD_UNTIL → KNOWN_DEAD_EXPIRED。 */
const KNOWN_DEAD = new Map([
	["warnings@web/partials.js", "API 错误信封（Status）的可选 warnings：Status 契约里没有这个字段、服务端恒不发；前端是「有就用」，无展示位。资源写入回执的顶层 warnings[]（string[]，见 CONTRACT.md §3.1）是另一条面，不在本条目范围内——本条目带文件后缀，只豁免这一个读取点"],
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

function walk(dir, out = []) {
	const abs = path.resolve(ROOT, dir);
	if (!fs.existsSync(abs)) return out;
	for (const e of fs.readdirSync(abs, { withFileTypes: true })) {
		const rel = path.join(dir, e.name);
		if (e.isDirectory()) walk(rel, out);
		else out.push(rel);
	}
	return out;
}

export function parseApiDocs(sources) {
	const schemaProps = new Map();
	const parseErrors = [];
	for (const { file, text } of sources) {
		let doc;
		try {
			doc = YAML.parse(text);
		} catch (e) {
			parseErrors.push(`${file}: ${String(e.message).split("\n")[0]}`);
			continue;
		}
		for (const [name, sch] of Object.entries(doc?.components?.schemas || {})) {
			const props = new Set(Object.keys(sch?.properties || {}));
			if (props.size) schemaProps.set(name, props);
		}
	}
	return { schemaProps, parseErrors };
}

export function scanSources(sources) {
	const reads = [];
	for (const { file, text } of sources) {
		let fn = TOP;
		text.split("\n").forEach((line, i) => {
			const decl = FN_RE.exec(line);
			if (decl) fn = decl[1];
			if (COMMENT_RE.test(line)) return;
			for (const m of line.matchAll(READ_RE)) {
				reads.push({
					file,
					scope: `${file}:${fn}`,
					kind: m[1] === "spec" ? "spec" : "status",
					name: m[2],
					line: i + 1,
					text: line.trim(),
				});
			}
		});
	}
	return reads;
}

export function registryProblems({ files, schemaProps, wire, local, seen }) {
	const problems = [];
	const stale = (rule, key, detail) => problems.push({ code: rule, file: key.split(":")[0], line: 0, name: key, detail, text: "" });
	for (const [key, entry] of Object.entries(wire)) {
		const [file, fn] = key.split(":");
		const text = files.get(file);
		if (text == null) {
			stale(CODES.STALE_REGISTRY, key, `登记的作用域文件不在扫描面 ${SCAN.join(" / ")}`);
			continue;
		}
		if (fn !== TOP && !new RegExp(`^\\tfunction\\s+${fn}\\b`, "m").test(text)) {
			stale(CODES.STALE_REGISTRY, key, "登记的函数已不存在（改名/删除 → 登记要跟）");
		}
		for (const kind of Object.keys(entry).filter((k) => k === "spec" || k === "status")) {
			if (!seen.get(key)?.has(kind)) {
				stale(CODES.STALE_REGISTRY, key, `登记了 ${kind}，但该作用域一条 ${kind}.x 都没读到（读取点已搬走 → 登记要删）`);
			}
			for (const s of entry[kind]) {
				if (!schemaProps.has(s)) stale(CODES.STALE_REGISTRY, key, `登记的 schema ${s} 在 api/*.yaml 里不存在`);
			}
		}
	}
	for (const [key, entry] of Object.entries(local)) {
		const [file, fn] = key.split(":");
		const text = files.get(file);
		if (text == null) {
			stale(CODES.STALE_REGISTRY, key, `登记的作用域文件不在扫描面 ${SCAN.join(" / ")}`);
			continue;
		}
		if (fn !== TOP && !new RegExp(`^\\tfunction\\s+${fn}\\b`, "m").test(text)) {
			stale(CODES.STALE_REGISTRY, key, "登记的函数已不存在（改名/删除 → 登记要跟）");
		}
		for (const kind of entry.kinds) {
			if (!seen.get(key)?.has(kind)) {
				stale(CODES.STALE_REGISTRY, key, `登记了 ${kind}，但该作用域一条 ${kind}.x 都没读到（读取点已搬走 → 登记要删）`);
			}
		}
		if (!entry.why) stale(CODES.WITNESS_UNRESOLVED, key, "LOCAL 登记缺理由");
		const [wfile, ident] = String(entry.witness || "").split(":");
		const wtext = ident ? files.get(wfile) : null;
		if (wtext == null || !new RegExp(`\\b${ident}\\b`).test(wtext)) {
			stale(CODES.WITNESS_UNRESOLVED, key, `证人 ${entry.witness} 解析不了（不在扫描面或不含该标识）`);
		}
	}
	return problems;
}

export function audit({ reads, schemaProps, files, wire = WIRE, local = LOCAL, knownDead = KNOWN_DEAD }) {
	const problems = [];
	const hits = new Set();
	const seen = new Map();
	for (const r of reads) {
		if (!seen.has(r.scope)) seen.set(r.scope, new Set());
		seen.get(r.scope).add(r.kind);
		const qualified = `${r.name}@${r.file}`;
		const deadKey = knownDead.has(r.name) ? r.name : knownDead.has(qualified) ? qualified : null;
		if (deadKey) {
			hits.add(deadKey);
			continue;
		}
		if (local[r.scope]?.kinds.includes(r.kind)) continue;
		const entry = wire[r.scope];
		const name = `${r.kind === "spec" ? "spec" : "st"}.${r.name}`;
		if (!entry) {
			problems.push({ code: CODES.UNREGISTERED_SCOPE, file: r.file, line: r.line, name, detail: `作用域 ${r.scope} 没有登记 schema`, text: r.text });
			continue;
		}
		const schemasOfKind = entry[r.kind];
		if (!schemasOfKind) {
			problems.push({ code: CODES.KIND_NOT_REGISTERED, file: r.file, line: r.line, name, detail: `${r.scope} 没登记 ${r.kind} 指向的 schema`, text: r.text });
			continue;
		}
		if (schemasOfKind.some((s) => schemaProps.get(s)?.has(r.name))) continue;
		problems.push({ code: CODES.UNKNOWN_FIELD, file: r.file, line: r.line, name, detail: `不在 ${schemasOfKind.join(" / ")}`, text: r.text });
	}
	const uniq = new Map();
	for (const p of problems) uniq.set(`${p.code}|${p.file}|${p.line}|${p.name}`, p);
	const merged = [...uniq.values(), ...registryProblems({ files, schemaProps, wire, local, seen })];
	return { problems: merged, hits };
}

export function exemptionFindings({ knownDead, hits, until, today }) {
	const findings = [];
	for (const key of knownDead.keys()) {
		if (!hits.has(key))
			findings.push({
				code: CODES.KNOWN_DEAD_STALE,
				detail: `${key} 已不再命中任何读取点 —— 删掉这条登记（例外表过期即红）`,
			});
	}
	if (today > until)
		findings.push({
			code: CODES.KNOWN_DEAD_EXPIRED,
			detail: `KNOWN_DEAD 的到期日 ${until} 已过（今天 ${today}）：${[...knownDead.keys()].length} 条豁免必须收掉或重新裁决`,
		});
	return findings;
}

export function evaluate({
	apiSources,
	modelSources,
	today,
	knownDead = KNOWN_DEAD,
	until = KNOWN_DEAD_UNTIL,
	wire = WIRE,
	local = LOCAL,
}) {
	const api = parseApiDocs(apiSources);
	if (api.parseErrors.length) {
		return { exitCode: 2, problems: [], findings: [], parseErrors: api.parseErrors, stats: null };
	}
	const reads = scanSources(modelSources);
	const files = new Map(modelSources.map((s) => [s.file, s.text]));
	const { problems, hits } = audit({ reads, schemaProps: api.schemaProps, files, wire, local, knownDead });
	const findings = exemptionFindings({ knownDead, hits, until, today: today ?? new Date().toISOString().slice(0, 10) });
	return {
		exitCode: problems.length || findings.length ? 1 : 0,
		problems,
		findings,
		parseErrors: [],
		stats: {
			schemas: api.schemaProps.size,
			scopes: new Set(reads.map((r) => r.scope)).size,
			reads: reads.length,
			wire: Object.keys(wire).length,
			local: Object.keys(local).length,
			exemptions: knownDead.size,
		},
	};
}

export function selfTest() {
	const apiDoc = ({ taskStatus = ["state"], otherStatus = ["attemptIndex"] } = {}) =>
		[
			"components:",
			"  schemas:",
			"    EventSpec:",
			"      properties:",
			"        kind:",
			"    EventStatus:",
			"      properties:",
			"        pruned:",
			"    TaskStatus:",
			"      properties:",
			...taskStatus.map((p) => `        ${p}:`),
			"    OtherStatus:",
			"      properties:",
			...otherStatus.map((p) => `        ${p}:`),
		].join("\n");
	const api = [{ file: "api/events.yaml", text: apiDoc() }];
	const narrow = [{ file: "api/events.yaml", text: apiDoc({ taskStatus: ["state"], otherStatus: ["attemptIndex"] }) }];
	const wrap = (fn, body) => [
		{ file: "web/partials.js", text: `(function () {\n\tfunction ${fn}(x) {\n${body}\n\t}\n})();\n` },
	];
	const modelEvent = (body) => wrap("modelEvent", body);
	const wire = { "web/partials.js:modelEvent": { spec: ["EventSpec"], status: ["EventStatus"] } };
	let failed = 0;
	const run = (name, want, patch, { count } = {}) => {
		const res = evaluate({
			apiSources: api,
			modelSources: modelEvent("\t\treturn [e.spec.kind, e.st.pruned];"),
			today: "2026-12-07",
			knownDead: new Map(),
			wire,
			local: {},
			...patch,
		});
		const codes = [...res.problems.map((p) => p.code), ...res.findings.map((f) => f.code)];
		const got = res.exitCode === 2 ? CODES.API_PARSE : codes.includes(want) ? want : res.exitCode === 0 ? "GREEN" : codes.join(",");
		const exact = count === undefined || res.problems.length === count;
		if (got === want && exact) console.log(`  ✅ ${name}`);
		else {
			failed++;
			const off = exact ? "" : `（报 ${res.problems.length} 处，应为 ${count}）`;
			console.error(`  ❌ ${name} — want ${want}，实际 ${got}${off}${res.parseErrors.length ? `（${res.parseErrors[0]}）` : ""}`);
		}
	};

	run("① EventSpec 没有的字段（spec.type）→ 红 UNKNOWN_FIELD", CODES.UNKNOWN_FIELD, {
		modelSources: modelEvent("\t\treturn [e.spec.type, e.st.pruned];"),
	});
	run("② 字段存在（spec.kind）→ 绿", "GREEN", {});
	run("③ KNOWN_DEAD 命中的读取点 → 绿（并记一次命中）", "GREEN", {
		knownDead: new Map([["dispatched", "自测：豁免"]]),
		modelSources: modelEvent("\t\treturn [e.spec.kind, e.status.dispatched];"),
	});
	run("④ api/*.yaml 解析失败 → 退出码 2（不是 continue）", CODES.API_PARSE, {
		apiSources: [{ file: "api/broken.yaml", text: "components: [unclosed\n" }],
	});
	run("⑤ 作用域没登记 → 红 UNREGISTERED_SCOPE（不再按全仓并集放行）", CODES.UNREGISTERED_SCOPE, {
		modelSources: wrap("modelCustom", "\t\treturn e.spec.kind;"),
	});
	run("⑥ LOCAL 登记（理由 + 证人解析成功）→ 绿", "GREEN", {
		wire: {},
		modelSources: modelEvent("\t\treturn e.spec.kind;"),
		local: { "web/partials.js:modelEvent": { kinds: ["spec"], why: "自测：选项对象", witness: "web/partials.js:modelEvent" } },
	});
	run("⑦ LOCAL 证人解析不了 → 红 WITNESS_UNRESOLVED", CODES.WITNESS_UNRESOLVED, {
		wire: {},
		modelSources: modelEvent("\t\treturn e.spec.kind;"),
		local: { "web/partials.js:modelEvent": { kinds: ["spec"], why: "自测：选项对象", witness: "web/partials.js:noSuchThing" } },
	});
	run("⑧ KNOWN_DEAD 里没有命中的登记 → 红 KNOWN_DEAD_STALE", CODES.KNOWN_DEAD_STALE, {
		knownDead: new Map([["nobody-reads-me", "自测：登记了但没人读"]]),
	});
	run("⑨ KNOWN_DEAD 到期日已过 → 红 KNOWN_DEAD_EXPIRED", CODES.KNOWN_DEAD_EXPIRED, {
		knownDead: new Map([["dispatched", "自测：豁免"]]),
		until: "2026-01-01",
		modelSources: modelEvent("\t\treturn [e.spec.kind, e.status.dispatched];"),
	});
	run("⑩ 注释行里的旧字段名不算读取 → 绿", "GREEN", {
		modelSources: modelEvent("\t\t/* e.spec.type 是旧字段 */\n\t\treturn [e.spec.kind, e.st.pruned];"),
	});
	run("⑪ 登记项过期（函数已改名）→ 红 STALE_REGISTRY", CODES.STALE_REGISTRY, {
		modelSources: wrap("renamed", "\t\treturn [e.spec.kind, e.st.pruned];"),
	});
	run("⑫ 登记项过期（该作用域一条 status 读取都没有）→ 红 STALE_REGISTRY", CODES.STALE_REGISTRY, {
		wire: { "web/partials.js:modelEvent": { spec: ["EventSpec"], status: ["EventStatus", "TaskStatus"] } },
		modelSources: modelEvent("\t\treturn e.status.pruned;"),
	});
	run("⑬ 登记的 schema 名不存在 → 红 STALE_REGISTRY", CODES.STALE_REGISTRY, {
		wire: { "web/partials.js:modelEvent": { spec: ["NoSuchSchema"] } },
	});
	run(
		"⑭ 字段只在**别的** schema 里还活着（并集时代的假绿）→ 红，且只报这一处",
		CODES.UNKNOWN_FIELD,
		{
			apiSources: narrow,
			wire: { "web/partials.js:modelEvent": { status: ["TaskStatus"] } },
			modelSources: modelEvent("\t\treturn st.attemptIndex;"),
		},
		{ count: 1 },
	);
	run("⑮ KNOWN_DEAD 带文件后缀只豁免那一个读取点（别处同名仍红）", CODES.UNKNOWN_FIELD, {
		knownDead: new Map([["dispatched@web/graphs.js", "自测：豁免只对 graphs.js 生效"]]),
		modelSources: modelEvent("\t\treturn [e.spec.kind, e.status.dispatched];"),
	});

	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（精确判定 / 未登记作用域 / LOCAL 与证人 / 登记过期 / 已知遗留命中与过期 / YAML 解析失败 / 注释 十六态；⑭ 钉死只报 1 处 —— OtherStatus 里同名还活着也不放行）");
	return 0;
}

function main(argv) {
	if (argv.includes("--self-test")) return selfTest();
	if (argv.includes("--help") || argv.includes("-h")) {
		console.error(
			[
				"用法：node scripts/check-wire-fields.mjs [--self-test]",
				`扫描面：${SCAN.join(" / ")}（作用域登记见脚本内 WIRE / LOCAL）`,
				"退出码：0 通过 / 1 未知字段或过期登记 / 2 api/*.yaml 解析失败或扫描面归零",
			].join("\n"),
		);
		return 0;
	}
	const unknown = argv.filter((a) => !["--self-test", "--help", "-h"].includes(a));
	if (unknown.length) {
		console.error(`未知参数：${unknown[0]}\n\n用法：node scripts/check-wire-fields.mjs [--self-test|--help]`);
		return 2;
	}
	const apiSources = walk("api")
		.filter((f) => f.endsWith(".yaml"))
		.map((file) => ({ file, text: fs.readFileSync(path.resolve(ROOT, file), "utf8") }));
	const modelSources = [];
	for (const file of SCAN) {
		const text = fs.existsSync(path.resolve(ROOT, file)) ? fs.readFileSync(path.resolve(ROOT, file), "utf8") : null;
		if (text == null) {
			console.error(`✗ 扫描面文件不存在：${file} —— 守卫会静默变绿，按环境问题退出 2`);
			return 2;
		}
		modelSources.push({ file, text });
	}
	const res = evaluate({ apiSources, modelSources });
	if (res.exitCode === 2) {
		console.error(`✗ [${CODES.API_PARSE}] api/*.yaml 解析失败（解析器坏了会让整个守卫静默变绿）：`);
		for (const e of res.parseErrors) console.error(`  ${e}`);
		return 2;
	}
	if (!res.stats.schemas) {
		console.error("✗ api/*.yaml 里一个带 properties 的 schema 都没解析到（契约面归零 ≠ 通过）");
		return 2;
	}
	if (!res.stats.reads || !res.stats.scopes) {
		console.error("✗ 扫描面里一个 `spec.x` / `st.x` 读取点都没扫到（解析器归零 ≠ 通过）");
		return 2;
	}
	if (res.problems.length || res.findings.length) {
		if (res.problems.length) {
			console.error(`✗ 契约字段守卫失败（${res.problems.length} 处）：\n`);
			for (const p of res.problems) {
				console.error(`  [${p.code}] ${p.file}:${p.line}  ${p.name}  ${p.detail}`);
				if (p.text) console.error(`     ${p.text.slice(0, 90)}`);
			}
			console.error(
				"\n修法三选一：①页面/模型不该读这个字段 → 删掉；②它确实该存在 → 先加进 api/*.yaml 与 Go DTO，再来读；" +
					"\n③这个作用域读的是本地选项/视图模型 → 登记进 LOCAL（写清理由 + 证人）。",
			);
		}
		for (const f of res.findings) console.error(`✗ [${f.code}] ${f.detail}`);
		return 1;
	}
	console.log(
		`✅ 契约字段守卫通过（${res.stats.schemas} 个 schema、${res.stats.scopes} 个作用域、${res.stats.reads} 个读取点；` +
			`登记 wire ${res.stats.wire} / local ${res.stats.local}、已知遗留 ${res.stats.exemptions} 条，到期日 ${KNOWN_DEAD_UNTIL}）`,
	);
	return 0;
}

if (runsAsMain(import.meta.url)) process.exit(main(process.argv.slice(2)));
