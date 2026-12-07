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
 * 判定方法（两个来源取并集，任一存在即放行）：
 *   · `internal/**` 里**所有** struct 的 `json:"name"` tag —— 服务端能吐出的字段名；
 *   · `api/*.yaml` 里的属性名（`properties:` 下的键 + 行首的 `name:`）—— 契约面。
 *
 * 只扫 model 层的读取点（`spec.X` / `st.X` / `status.X` 在 web/partials.js 里），
 * 不扫页面里对**已建模对象**的访问 —— 那一层是 `model.event().reason` 这种形态，
 * 名字已经过这次校验。
 *
 * 退出码：0 通过 / 1 未知字段或过期豁免 / 2 `api/*.yaml` 解析失败（不静默跳过）。
 */
import fs from "node:fs";
import path from "node:path";
import YAML from "yaml";

import { runsAsMain } from "./lib/direct-run.mjs";

const ROOT = process.cwd();

const CODES = {
	UNKNOWN_FIELD: "UNKNOWN_FIELD",
	KNOWN_DEAD_STALE: "KNOWN_DEAD_STALE",
	KNOWN_DEAD_EXPIRED: "KNOWN_DEAD_EXPIRED",
	API_PARSE: "API_PARSE",
};

const MODEL_SCHEMA = {
	modelEvent: { spec: "EventSpec", status: "EventStatus" },
	modelSource: { spec: "SourceSpec", status: "SourceStatus" },
	modelCapability: { spec: "CapabilitySpec", status: "CapabilityStatus" },
	modelTask: { spec: "TaskSpec", status: "TaskStatus" },
	modelNode: { spec: "NodeSpec", status: "NodeStatus" },
	modelPlaybook: { spec: "PlaybookSpec", status: "PlaybookStatus" },
	modelNamespace: { spec: "NamespaceSpec", status: "NamespaceStatus" },
};

const WORTH_SCANNING = ["web/partials.js", "web/traceview.js", "web/graphs.js", "web/source-editor.js"];

/* 白名单：这些名字属于「模块自己的选项对象」或「DOM 变量」，不是资源字段。 */
const WHITELIST = new Set([
	// graphs.js 的 options（布局参数），不是资源 spec
	"animate",
	"beats",
	"idle",
	"nodeSep",
	"rankSep",
	"rankdir",
	"root",
	"scope",
	"preview",
	"showFullscreen",
	"onNodeClick",
	"t",
	"nodes",
	"edges",
	"next",
	"vertical",
	"hidePruned",
	"expandedCaps",
	"onToggleAttempts",
	"flipFrom",
	"carryZoom",
	"stackSiblings",
]);

const KNOWN_DEAD_UNTIL = "2027-06-30";

/* 已知遗留：服务端不发、契约里也没有，但当前**不产生用户可见的错误显示**。
 * @guard scripts/check-wire-fields.mjs#UNKNOWN_FIELD
 * 写在这里是为了让守卫只对「新出现」的字段报错；每条都注明为什么不修。 */
const KNOWN_DEAD = new Map([
	["warnings@web/partials.js", "API 错误信封（Status）的可选 warnings：Status 契约里没有这个字段、服务端恒不发；前端是「有就用」，无展示位。资源写入回执的顶层 warnings[]（string[]，见 CONTRACT.md §3.1）是另一条面，不在本条目范围内——本条目带文件后缀，只豁免这一个读取点"],
	["machineLimits", "node：服务端不发，页面已回退到 localLimits（显示正确）"],
	["overrideStale", "node：服务端不发，node.html 仅 `=== true` 时渲染徽章（永不出现）"],
	["dispatched", "event：EventStatus 只有 pruned；页面已不再展示，模型层保留透传"],
	["deliveredAt", "event：契约里没有；模型层保留，没有展示位"],
	["instanceId", "task：TaskStatus 没有；message.html 那一行已删"],
	["localLimits", "node：NodeStatus 没有；页面回退到 spec.limits（显示正确）"],
]);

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

export function collectGoFields(sources) {
	const allowed = new Set();
	for (const { file, text } of sources) {
		if (!file.endsWith(".go") || file.endsWith("_test.go")) continue;
		for (const m of text.matchAll(/json:"([A-Za-z0-9_]+)/g)) allowed.add(m[1]);
	}
	return allowed;
}

export function parseApiDocs(sources) {
	const allowed = new Set();
	const schemaProps = new Map();
	const parseErrors = [];
	for (const { file, text } of sources) {
		for (const m of text.matchAll(/^\s{4,}([a-zA-Z][A-Za-z0-9_]*):/gm)) allowed.add(m[1]);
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
	return { allowed, schemaProps, parseErrors };
}

export function scanSources(sources, { allowed, schemaProps, whitelist, knownDead, modelSchema }) {
	const problems = [];
	const hits = new Set();
	for (const { file, text } of sources) {
		let curModel = null;
		text.split("\n").forEach((line, i) => {
			const fn = line.match(/^\tfunction\s+(\w+)/);
			if (fn) curModel = fn[1];
			if (/^\s*(\*|\/\/|\/\*)/.test(line)) return;
			for (const m of line.matchAll(/\b(spec|st|status)\.([A-Za-z_][A-Za-z0-9_]*)/g)) {
				const name = m[2];
				const qualified = `${name}@${file}`;
				const deadKey = knownDead.has(name) ? name : knownDead.has(qualified) ? qualified : null;
				if (whitelist.has(name) || deadKey) {
					if (deadKey) hits.add(deadKey);
					continue;
				}
				const mapped = curModel ? modelSchema[curModel] : null;
				const schemaName = mapped ? mapped[m[1] === "spec" ? "spec" : "status"] : null;
				const schemaPropsOfModel = schemaName ? schemaProps.get(schemaName) : null;
				if (schemaPropsOfModel) {
					if (!schemaPropsOfModel.has(name)) {
						problems.push({
							code: CODES.UNKNOWN_FIELD,
							file,
							line: i + 1,
							name: `${m[1]}.${name}`,
							schema: schemaName,
							text: line.trim().slice(0, 90),
						});
					}
					continue;
				}
				if (allowed.has(name)) continue;
				problems.push({
					code: CODES.UNKNOWN_FIELD,
					file,
					line: i + 1,
					name: `${m[1]}.${name}`,
					schema: null,
					text: line.trim().slice(0, 90),
				});
			}
		});
	}
	const uniq = [];
	const seen = new Set();
	for (const p of problems) {
		const k = `${p.file}:${p.line}:${p.name}`;
		if (seen.has(k)) continue;
		seen.add(k);
		uniq.push(p);
	}
	return { problems: uniq, hits };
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

export function evaluate({ goSources, apiSources, modelSources, today, knownDead = KNOWN_DEAD, until = KNOWN_DEAD_UNTIL }) {
	const allowed = collectGoFields(goSources);
	const api = parseApiDocs(apiSources);
	for (const name of api.allowed) allowed.add(name);
	if (api.parseErrors.length) {
		return { exitCode: 2, problems: [], findings: [], parseErrors: api.parseErrors, stats: null };
	}
	const { problems, hits } = scanSources(modelSources, {
		allowed,
		schemaProps: api.schemaProps,
		whitelist: WHITELIST,
		knownDead,
		modelSchema: MODEL_SCHEMA,
	});
	const findings = exemptionFindings({ knownDead, hits, until, today: today ?? new Date().toISOString().slice(0, 10) });
	return {
		exitCode: problems.length || findings.length ? 1 : 0,
		problems,
		findings,
		parseErrors: [],
		stats: { schemas: api.schemaProps.size, fields: allowed.size, exemptions: knownDead.size },
	};
}

function selfTest() {
	const api = [
		{
			file: "api/events.yaml",
			text: [
				"components:",
				"  schemas:",
				"    EventSpec:",
				"      properties:",
				"        kind:",
				"          type: string",
				"    EventStatus:",
				"      properties:",
				"        pruned:",
				"          type: boolean",
			].join("\n"),
		},
	];
	const go = [{ file: "internal/api/events.go", text: 'type Event struct {\n\tKind string `json:"kind"`\n}\n' }];
	const model = (body) => [{ file: "web/partials.js", text: body }];
	let failed = 0;
	const run = (name, want, patch) => {
		const res = evaluate({
			goSources: go,
			apiSources: api,
			modelSources: model("\tfunction modelEvent(e) {\n\t\treturn e.spec.kind;\n\t}\n"),
			today: "2026-12-07",
			knownDead: new Map(),
			...patch,
		});
		const codes = [...res.problems.map((p) => p.code), ...res.findings.map((f) => f.code)];
		const got = res.exitCode === 2 ? CODES.API_PARSE : codes.includes(want) ? want : res.exitCode === 0 ? "GREEN" : codes.join(",");
		if (got === want) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name} — want ${want}，实际 ${got}${res.parseErrors.length ? `（${res.parseErrors[0]}）` : ""}`);
		}
	};

	run("① EventSpec 没有的字段（spec.type）→ 红 UNKNOWN_FIELD", CODES.UNKNOWN_FIELD, {
		modelSources: model("\tfunction modelEvent(e) {\n\t\treturn e.spec.type;\n\t}\n"),
	});
	run("② 字段存在（spec.kind）→ 绿", "GREEN", {});
	run("③ KNOWN_DEAD 命中的读取点 → 绿（并记一次命中）", "GREEN", {
		knownDead: new Map([["dispatched", "自测：豁免"]]),
		modelSources: model("\tfunction modelEvent(e) {\n\t\treturn e.status.dispatched;\n\t}\n"),
	});
	run("④ api/*.yaml 解析失败 → 退出码 2（不是 continue）", CODES.API_PARSE, {
		apiSources: [{ file: "api/broken.yaml", text: "components: [unclosed\n" }],
	});
	run("⑤ 对不上 schema 的自定义视图模型仍按名字并集判：并集里没有 → 红", CODES.UNKNOWN_FIELD, {
		modelSources: model("\tfunction modelCustom(e) {\n\t\treturn e.spec.notAnywhere;\n\t}\n"),
	});
	run("⑥ 名字并集里有的字段 → 绿", "GREEN", {
		modelSources: model("\tfunction modelCustom(e) {\n\t\treturn e.spec.kind;\n\t}\n"),
	});
	run("⑦ 白名单（选项对象）→ 绿", "GREEN", {
		modelSources: model("\tfunction modelGraph(e) {\n\t\treturn e.spec.rankdir;\n\t}\n"),
	});
	run("⑧ KNOWN_DEAD 里没有命中的登记 → 红 KNOWN_DEAD_STALE", CODES.KNOWN_DEAD_STALE, {
		knownDead: new Map([["nobody-reads-me", "自测：登记了但没人读"]]),
	});
	run("⑨ KNOWN_DEAD 到期日已过 → 红 KNOWN_DEAD_EXPIRED", CODES.KNOWN_DEAD_EXPIRED, {
		knownDead: new Map([["dispatched", "自测：豁免"]]),
		until: "2026-01-01",
		modelSources: model("\tfunction modelEvent(e) {\n\t\treturn e.status.dispatched;\n\t}\n"),
	});
	run("⑩ 注释行里的旧字段名不算读取 → 绿", "GREEN", {
		modelSources: model("\tfunction modelEvent(e) {\n\t\t/* e.spec.type 是旧字段 */\n\t\treturn e.spec.kind;\n\t}\n"),
	});

	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（未知字段/已知字段/KNOWN_DEAD 命中/YAML 解析失败/名字并集/白名单/过期登记/到期日/注释 十态）");
	return 0;
}

function main(argv) {
	if (argv.includes("--self-test")) return selfTest();
	if (argv.includes("--help") || argv.includes("-h")) {
		console.error(
			[
				"用法：node scripts/check-wire-fields.mjs [--self-test]",
				"退出码：0 通过 / 1 未知字段或过期豁免 / 2 api/*.yaml 解析失败",
			].join("\n"),
		);
		return 0;
	}
	const goSources = walk("internal").map((file) => ({ file, text: fs.readFileSync(path.resolve(ROOT, file), "utf8") }));
	const apiSources = walk("api")
		.filter((f) => f.endsWith(".yaml"))
		.map((file) => ({ file, text: fs.readFileSync(path.resolve(ROOT, file), "utf8") }));
	const modelSources = WORTH_SCANNING.filter((f) => fs.existsSync(path.resolve(ROOT, f))).map((file) => ({
		file,
		text: fs.readFileSync(path.resolve(ROOT, file), "utf8"),
	}));
	const res = evaluate({ goSources, apiSources, modelSources });
	if (res.exitCode === 2) {
		console.error(`✗ [${CODES.API_PARSE}] api/*.yaml 解析失败（解析器坏了会让整个守卫静默变绿）：`);
		for (const e of res.parseErrors) console.error(`  ${e}`);
		return 2;
	}
	if (res.problems.length || res.findings.length) {
		if (res.problems.length) {
			console.error(`✗ 前端读了服务端不发、契约里也没有的字段（${res.problems.length} 处）：\n`);
			for (const p of res.problems) {
				console.error(`  ${p.file}:${p.line}  ${p.name}${p.schema ? `  (不在 ${p.schema})` : ""}\n     ${p.text}`);
			}
			console.error(
				"\n修法二选一：①页面/模型不该读这个字段 → 删掉；②它确实该存在 → 先加进 api/*.yaml 与 Go DTO，再来读。",
			);
		}
		for (const f of res.findings) console.error(`✗ [${f.code}] ${f.detail}`);
		return 1;
	}
	console.log(
		`✅ 契约字段守卫通过（${res.stats.schemas} 个 schema、${res.stats.fields} 个已知字段；` +
			`已知遗留 ${res.stats.exemptions} 个，到期日 ${KNOWN_DEAD_UNTIL}，见脚本内 KNOWN_DEAD）`,
	);
	return 0;
}

if (runsAsMain(import.meta.url)) process.exit(main(process.argv.slice(2)));
