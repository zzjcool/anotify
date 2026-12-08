#!/usr/bin/env node
/**
 * 零引用资产：导出函数/方法的生产调用点、go.mod 里没人 import 的直接依赖（#970）
 *
 * 判据是**剥掉注释与字符串字面量后的真实标识符引用**（doc 注释里提到自己不算调用点），
 * 并把引用归属到「包目录 + 名称」：`pkg.Foo` 用该文件自己的 import 别名解析，
 * 所以 `route.NewWithClock` / `trigger.NewWithClock` 不会因为 `source.NewWithClock`
 * 还活着就一起假绿。导出 type/const/var 不在面内 —— 要判它们得接 go/types，不是文本层的活。
 *
 *   DEAD_EXPORT      生产 0 次、测试 0 次 —— 删掉，或登记进 ALLOWLIST 带理由
 *   TEST_ONLY_EXPORT 生产 0 次、测试有调用 —— 修调用方 / 迁进 _test.go / 登记「只服务测试」
 *   DEAD_DEP         go.mod 的 require（非 indirect）没有任何 .go 文件 import
 *   ALLOWLIST_STALE  登记项已不再零引用或符号已消失 —— 过期豁免就是下一次增长的口子
 *   ALLOWLIST_NO_REASON 登记项没写理由 / BASELINE_STALE 冻结项已修好（提示，不阻断）
 *
 * 方法按「选择子名（x.Name）∪ 仓内 interface 声明的方法名」计数，再排除 IFACE_DISPATCH_METHODS
 * 那几个 stdlib 经 interface 派发的名字（errors.Is/As、encoding/json 没有文本调用点）。
 *
 * 用法：node scripts/check-dead-exports.mjs [--self-test] [--report] [--root <dir>]
 * 退出码：0 无未登记项 / 1 有 / 2 用法错误
 */
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

export const CODES = {
	DEAD_EXPORT: "DEAD_EXPORT",
	TEST_ONLY_EXPORT: "TEST_ONLY_EXPORT",
	DEAD_DEP: "DEAD_DEP",
	ALLOWLIST_STALE: "ALLOWLIST_STALE",
	ALLOWLIST_NO_REASON: "ALLOWLIST_NO_REASON",
	BASELINE_STALE: "BASELINE_STALE",
};

export const ALLOWLIST = [
	{
		key: "internal/auth/webauthn.go#WebAuthnName",
		reason: "webauthn.User 接口方法：文本零调用，删了 Passkey 注册/登录就不满足接口",
	},
	{
		key: "internal/auth/webauthn.go#WebAuthnDisplayName",
		reason: "webauthn.User 接口方法：文本零调用，删了 Passkey 注册/登录就不满足接口",
	},
	{
		key: "internal/store/namespace_credential.go#GetNamespaceSecret",
		reason: "只服务测试：值是只写不读面，#532 起生产只经 GetNamespaceCredential 取值",
	},
	{
		key: "internal/store/source.go#GetSource",
		reason: "只服务测试：store/v4test 断言单条源事实，生产读路径走列表与统计查询",
	},
	{
		key: "internal/store/store.go#OpenWithDriver",
		reason: "只服务测试：用自定义 driver 打开库（生产只走 Open）",
	},
	{
		key: "internal/source/source.go#NewWithClock",
		reason:
			"只服务测试：internal/server 的资源测试要固定 now 才能断言时间字段，生产一律走 New（真实时钟）；" +
			"同名的 route/trigger NewWithClock 已删，别拿它们当「还在用」的凭据",
	},
];

const IFACE_DISPATCH_METHODS = new Set(["Unwrap", "MarshalJSON", "UnmarshalJSON"]);

export const TEST_ONLY_BASELINE = [
	// 存量 test-only 导出（跨包测试夹具：store 写入口、protocol 枚举表、anode 内部件）。
	// 只降不升：新增一项即红，符号删掉后这条会被提示「已修好，删掉它」。
	"cmd/anode/internal/app/app.go#UploadClient",
	"cmd/anode/internal/capability/fetch.go#IsCode",
	"cmd/anode/internal/capability/fetch.go#SetHTTPClient",
	"cmd/anode/internal/clock/clock.go#Advance",
	"cmd/anode/internal/clock/clock.go#NewFake",
	"cmd/anode/internal/clock/clock.go#PendingDue",
	"cmd/anode/internal/emitgw/gateway.go#Inflight",
	"cmd/anode/internal/node/node.go#AppliedError",
	"cmd/anode/internal/node/node.go#AppliedPresent",
	"cmd/anode/internal/node/node.go#CollectCapabilityCache",
	"cmd/anode/internal/node/node.go#EffectiveNamespaces",
	"cmd/anode/internal/node/node.go#HasCapability",
	"cmd/anode/internal/resultstore/store.go#Finish",
	"cmd/anode/internal/resultstore/store.go#Logs",
	"cmd/anode/internal/resultstore/store.go#Record",
	"cmd/anode/internal/resultstore/store.go#RunningRecords",
	"cmd/anode/internal/resultstore/store.go#SetLeaseID",
	"cmd/anode/internal/resultstore/store.go#SetSlot",
	"cmd/anode/internal/runner/runner.go#ActiveDigests",
	"cmd/anode/internal/runner/runner.go#MarkTerminating",
	"cmd/anode/internal/runner/runner.go#Recover",
	"cmd/anode/internal/upload/upload.go#IsCode",
	"internal/artifact/artifact.go#ExpandLockName",
	"internal/artifact/artifact.go#ResolveLocks",
	"internal/artifact/artifact.go#SameFold",
	"internal/artifact/templates.go#Render",
	"internal/auth/apikey.go#CacheStats",
	"internal/auth/apikey.go#InvalidateAll",
	"internal/auth/authtest/authenticator.go#Assertion",
	"internal/auth/authtest/authenticator.go#New",
	"internal/auth/authtest/authenticator.go#Passkey",
	"internal/auth/cliauth.go#SetClock",
	"internal/auth/cliauth.go#SetCodeGenerator",
	"internal/auth/enroll.go#SetClock",
	"internal/auth/enroll.go#SetCodeGenerator",
	"internal/auth/session.go#WithUserID",
	"internal/auth/session_cache.go#CacheStats",
	"internal/auth/session_cache.go#InvalidateAll",
	"internal/auth/session_cache.go#TouchWriteCount",
	"internal/lease/lease.go#OccupancyByNode",
	"internal/logging/logging.go#FromContext",
	"internal/logging/logging.go#WithUserID",
	"internal/playbook/plan.go#EmptyExisting",
	"internal/playbook/plan.go#Plan",
	"internal/playbook/playbook.go#InstallsFoldKey",
	"internal/playbook/playbook.go#IsCode",
	"internal/playbook/render.go#Render",
	"internal/protocol/artifact_transfer.go#ArtifactUploadErrorCodes",
	"internal/protocol/codec.go#DownstreamFrames",
	"internal/protocol/codec.go#UpstreamFrames",
	"internal/protocol/emit_frames.go#EmitErrorCodes",
	"internal/protocol/enums.go#ConditionReasons",
	"internal/protocol/enums.go#ConditionReasonsAll",
	"internal/protocol/enums.go#ConditionStatuses",
	"internal/protocol/enums.go#ConditionTypes",
	"internal/protocol/enums.go#IsConditionReason",
	"internal/protocol/enums.go#IsRetryableInfra",
	"internal/protocol/enums.go#TaskCancelReasons",
	"internal/protocol/enums.go#TaskPhases",
	"internal/protocol/enums.go#TaskRejectReasons",
	"internal/protocol/enums.go#WaitingReasons",
	"internal/protocol/errors.go#IsFrameErrorCode",
	"internal/protocol/ops_frames.go#UpgradeStatusPhases",
	"internal/protocol/ops_frames.go#UpgradeTimelinePhases",
	"internal/route/join.go#OnTaskTerminal",
	"internal/schema/schema.go#FromRaw",
	"internal/server/config.go#StatsInterval",
	"internal/server/mux.go#LeaseSweeper",
	"internal/sitegen/openapi.go#LoadOpenAPIGroups",
	"internal/source/poll.go#WithClock",
	"internal/source/source.go#Hook",
	"internal/source/webhook_sign.go#SignHookBody",
	"internal/sourcespec/template.go#RenderParams",
	"internal/store/admin.go#ListUsersWithStats",
	"internal/store/admin.go#UpdateUserDisabled",
	"internal/store/artifact_manifest.go#RegisterArtifactUpload",
	"internal/store/auth.go#ClearUserPassword",
	"internal/store/auth.go#CreateUser",
	"internal/store/auth.go#ListAPIKeysByUser",
	"internal/store/auth.go#ListUnusedRecoveryCodesByUser",
	"internal/store/auth.go#TouchSession",
	"internal/store/authz.go#AuthorizeNamespaceForNode",
	"internal/store/authz.go#AuthorizeNamespaceTx",
	"internal/store/capability.go#CapabilityNamespace",
	"internal/store/capability.go#GetCapabilityByID",
	"internal/store/capability.go#NextCapabilityVersion",
	"internal/store/capability.go#SetCapabilityDisplayName",
	"internal/store/capability.go#UpdateJoin",
	"internal/store/capability.go#UpdateNext",
	"internal/store/capability_switch.go#AppendCapabilityAudit",
	"internal/store/config.go#EffectiveLimits",
	"internal/store/config.go#PutNamespaceConfig",
	"internal/store/config.go#PutNodeConfigBatch",
	"internal/store/config.go#ResolveRequiredValues",
	"internal/store/deployment.go#DeleteDeployment",
	"internal/store/deployment.go#DeploymentsForNode",
	"internal/store/deployment.go#MarkDeployResult",
	"internal/store/event.go#InsertEvent",
	"internal/store/event.go#InsertPruneEvent",
	"internal/store/event_page.go#ListEventsBefore",
	"internal/store/execution_auth.go#CompleteTaskAuthorized",
	"internal/store/execution_auth.go#DispatchBudgets",
	"internal/store/graph.go#EdgesFrom",
	"internal/store/graph.go#ListEdges",
	"internal/store/graph.go#ReplaceCapabilityEdges",
	"internal/store/graph.go#ReplaceSourceEdges",
	"internal/store/migrate.go#SchemaVersion",
	"internal/store/namespace.go#DeleteNamespace",
	"internal/store/node.go#DeleteNode",
	"internal/store/node.go#LeaseSlot",
	"internal/store/node.go#UpdateNodeAgentVersion",
	"internal/store/node.go#UpsertInstances",
	"internal/store/orphan.go#AbandonPendingTask",
	"internal/store/playbook.go#CreatePlaybook",
	"internal/store/playbook.go#InstallPlaybook",
	"internal/store/playbook.go#ListPlaybooks",
	"internal/store/playbook.go#RenderPlaybook",
	"internal/store/playbook.go#ReplacePlaybook",
	"internal/store/playbook_export.go#GetPlaybookReleaseExport",
	"internal/store/playbook_uninstall.go#UninstallPlaybookRelease",
	"internal/store/retention.go#DeleteExpiredPlaybookInstalls",
	"internal/store/retention.go#DeleteExpiredTasks",
	"internal/store/source.go#DeleteSource",
	"internal/store/source.go#SourceKinds",
	"internal/store/stats.go#TaskStats",
	"internal/store/store.go#OpenWithConns",
	"internal/store/task.go#AssignTask",
	"internal/store/task.go#CountOpenTasks",
	"internal/store/task.go#CountTasksByPhase",
	"internal/store/task.go#CreateTasks",
	"internal/store/task.go#IsTaskPhase",
	"internal/store/task.go#ListDispatchableTasks",
	"internal/store/task.go#RecoverLostLeases",
	"internal/store/task.go#RejectAssignment",
	"internal/store/task.go#TaskInputs",
	"internal/store/task_attempt.go#ReapTaskAttempt",
	"internal/store/terminal.go#ReleaseSlot",
	"internal/store/upgrade.go#CheckUpgrade",
	"internal/store/users.go#InsertUser",
	"internal/ws/hub.go#WithClock",
	"internal/ws/hub.go#WithHelloTimeout",
	"internal/ws/hub.go#WithWriteTimeout",
	"internal/yamldoc/yamldoc.go#StructType",
];

const DEF_RE = /^func\s+(\([^)]*\)\s*)?([A-Z][A-Za-z0-9_]*)/gm;
const TOKEN_RE = /[A-Za-z_][A-Za-z0-9_]*|[^\sA-Za-z0-9_]/g;
const IDENT_RE = /^[A-Za-z_]/;
const SCAN_PREFIXES = ["internal/", "cmd/"];
const SKIP_DIRS = new Set([".git", "node_modules", "web", "web-src", "dist"]);

const read = (root, file) => readFileSync(path.join(root, file), "utf8");
const bump = (map, key) => map.set(key, (map.get(key) ?? 0) + 1);

export function goFiles(root) {
	try {
		return execFileSync("git", ["ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go"], {
			cwd: root,
			encoding: "utf8",
			stdio: ["ignore", "pipe", "ignore"],
		})
			.split("\0")
			.filter(Boolean);
	} catch {
		return walkGoFiles(root);
	}
}

function walkGoFiles(dir, base = dir, out = []) {
	for (const e of readdirSync(dir, { withFileTypes: true })) {
		if (e.isDirectory()) {
			if (!SKIP_DIRS.has(e.name)) walkGoFiles(path.join(dir, e.name), base, out);
		} else if (e.name.endsWith(".go")) out.push(path.relative(base, path.join(dir, e.name)).split(path.sep).join("/"));
	}
	return out;
}

export function stripGoLiterals(text) {
	const out = [];
	const blank = (s) => s.replace(/[^\n]/g, " ");
	let i = 0;
	while (i < text.length) {
		const c = text[i];
		if (c === "/" && text[i + 1] === "/") {
			const end = text.indexOf("\n", i);
			const stop = end === -1 ? text.length : end;
			out.push(blank(text.slice(i, stop)));
			i = stop;
			continue;
		}
		if (c === "/" && text[i + 1] === "*") {
			const end = text.indexOf("*/", i + 2);
			const stop = end === -1 ? text.length : end + 2;
			out.push(blank(text.slice(i, stop)));
			i = stop;
			continue;
		}
		if (c === "`" || c === '"' || c === "'") {
			let j = i + 1;
			while (j < text.length) {
				if (c !== "`" && text[j] === "\\") {
					j += 2;
					continue;
				}
				if (text[j] === c || (c !== "`" && text[j] === "\n")) {
					j++;
					break;
				}
				j++;
			}
			const stop = Math.min(j, text.length);
			out.push(blank(text.slice(i, stop)));
			i = stop;
			continue;
		}
		out.push(c);
		i++;
	}
	return out.join("");
}

export function definitionsOf(file, text) {
	const out = [];
	const stripped = stripGoLiterals(text);
	const dir = path.posix.dirname(file);
	DEF_RE.lastIndex = 0;
	let m;
	while ((m = DEF_RE.exec(stripped))) {
		out.push({
			file,
			dir,
			name: m[2],
			kind: m[1] ? "method" : "func",
			line: stripped.slice(0, m.index).split("\n").length,
		});
	}
	return out;
}

export function importsOf(text, stripped, modulePath) {
	const aliases = new Map();
	if (!modulePath) return aliases;
	const add = (alias, spec) => {
		if (!spec.startsWith(`${modulePath}/`)) return;
		const dir = spec.slice(modulePath.length + 1);
		aliases.set(alias ?? path.posix.basename(dir), dir);
	};
	const raw = text.split("\n");
	const code = stripped.split("\n");
	let inBlock = false;
	for (let i = 0; i < code.length; i++) {
		const c = code[i].trim();
		if (inBlock) {
			if (c.startsWith(")")) {
				inBlock = false;
				continue;
			}
			const m = /^(?:([A-Za-z_]\w*|\.|_)\s+)?"([^"]+)"/.exec((raw[i] ?? "").trim());
			if (m && m[1] !== "_") add(m[1] ?? null, m[2]);
			continue;
		}
		if (/^import\s*\($/.test(c)) {
			inBlock = true;
			continue;
		}
		const single = /^import\s+(?:([A-Za-z_]\w*|\.|_)\s+)?"([^"]+)"/.exec((raw[i] ?? "").trim());
		if (single && single[1] !== "_") add(single[1] ?? null, single[2]);
	}
	return aliases;
}

export function interfaceMethods(stripped) {
	const names = new Set();
	const OPEN = /interface\s*\{/g;
	let m;
	while ((m = OPEN.exec(stripped))) {
		let depth = 0;
		let i = m.index + m[0].length - 1;
		const start = i;
		for (; i < stripped.length; i++) {
			if (stripped[i] === "{") depth++;
			else if (stripped[i] === "}" && --depth === 0) break;
		}
		for (const hit of stripped.slice(start, i).matchAll(/([A-Za-z_]\w*)\s*\(/g)) names.add(hit[1]);
		OPEN.lastIndex = i;
	}
	return names;
}

export function refIndex(sources, { modulePath } = {}) {
	const pkg = new Map();
	const method = new Map();
	for (const s of sources) {
		const dir = path.posix.dirname(s.file);
		const stripped = stripGoLiterals(s.text);
		const aliases = importsOf(s.text, stripped, modulePath);
		for (const name of interfaceMethods(stripped)) bump(method, name);
		const toks = stripped.match(TOKEN_RE) ?? [];
		for (let i = 0; i < toks.length; i++) {
			const name = toks[i];
			if (!IDENT_RE.test(name)) continue;
			if (toks[i - 1] !== ".") {
				bump(pkg, `${dir}\0${name}`);
				continue;
			}
			const head = toks[i - 2];
			const target = IDENT_RE.test(head ?? "") ? aliases.get(head) : undefined;
			if (target) bump(pkg, `${target}\0${name}`);
			else bump(method, name);
		}
	}
	return { pkg, method };
}

export function directRequires(goModText) {
	const out = [];
	let inBlock = false;
	for (const raw of goModText.split("\n")) {
		const code = raw.replace(/\/\/.*$/, "").trim();
		if (!inBlock && code === "require (") {
			inBlock = true;
			continue;
		}
		if (inBlock && code === ")") {
			inBlock = false;
			continue;
		}
		let entry = null;
		if (inBlock) entry = code;
		else {
			const m = /^require\s+(.+)$/.exec(code);
			if (m) entry = m[1];
		}
		if (!entry || /\/\/\s*indirect\b/.test(raw)) continue;
		const mod = entry.split(/\s+/)[0];
		if (mod) out.push(mod);
	}
	return out;
}

export function unimportedRequires(requires, prodTexts, testTexts) {
	const texts = [...prodTexts, ...testTexts];
	return requires.filter((mod) => !texts.some((t) => t.includes(`"${mod}`)));
}

export function zeroRefExports({ definitions, prodIndex, testIndex }) {
	const defCounts = new Map();
	for (const d of definitions) if (d.kind === "func") bump(defCounts, `${d.dir}\0${d.name}`);
	const out = [];
	const seen = new Set();
	for (const d of definitions) {
		const key = `${d.file}#${d.name}`;
		if (seen.has(key)) continue;
		seen.add(key);
		const byMethod = d.kind === "method";
		if (byMethod && IFACE_DISPATCH_METHODS.has(d.name)) continue;
		const bucket = byMethod ? `${d.name}` : `${d.dir}\0${d.name}`;
		const prod = byMethod
			? (prodIndex.method.get(bucket) ?? 0)
			: (prodIndex.pkg.get(bucket) ?? 0) - (defCounts.get(bucket) ?? 0);
		if (prod > 0) continue;
		const test = byMethod ? (testIndex.method.get(bucket) ?? 0) : (testIndex.pkg.get(bucket) ?? 0);
		out.push({ key, name: d.name, file: d.file, line: d.line, kind: test > 0 ? "test-only" : "dead" });
	}
	return out;
}

export function evaluate({ exports, deadDeps, allowlist, baseline = [] }) {
	const findings = [];
	const byKey = new Map(allowlist.map((a) => [a.key, a]));
	const frozen = new Set(baseline);
	for (const e of exports) {
		if (byKey.has(e.key)) continue;
		if (e.kind === "test-only" && frozen.has(e.key)) continue;
		findings.push({
			code: e.kind === "dead" ? CODES.DEAD_EXPORT : CODES.TEST_ONLY_EXPORT,
			message: `${e.file}:${e.line} ${e.name}（${e.kind === "dead" ? "生产 0 调用、测试 0 调用" : "生产 0 调用，只有测试在用"}）`,
			key: e.key,
		});
	}
	for (const mod of deadDeps) findings.push({ code: CODES.DEAD_DEP, message: `go.mod require ${mod} —— 没有任何 .go 文件 import`, key: mod });
	const seen = new Set(exports.map((e) => e.key));
	for (const a of allowlist) {
		if (!seen.has(a.key)) findings.push({ code: CODES.ALLOWLIST_STALE, message: `${a.key} 已不再零引用（或符号已删）—— 删掉这条登记`, key: a.key });
		if (!a.reason || !a.reason.trim()) findings.push({ code: CODES.ALLOWLIST_NO_REASON, message: `${a.key} 没写理由`, key: a.key });
	}
	return findings;
}

export function staleBaseline({ exports, allowlist, baseline }) {
	const live = new Set(exports.map((e) => e.key));
	const allowed = new Set(allowlist.map((a) => a.key));
	return baseline.filter((k) => !live.has(k) && !allowed.has(k));
}

export function inspect(root = ROOT) {
	const files = goFiles(root);
	const modulePath = /^module\s+(\S+)/m.exec(read(root, "go.mod"))?.[1];
	const prodSources = files.filter((f) => !f.endsWith("_test.go")).map((f) => ({ file: f, text: read(root, f) }));
	const testSources = files.filter((f) => f.endsWith("_test.go")).map((f) => ({ file: f, text: read(root, f) }));
	const definitions = prodSources.filter((s) => SCAN_PREFIXES.some((p) => s.file.startsWith(p))).flatMap((s) => definitionsOf(s.file, s.text));
	const exports = zeroRefExports({
		definitions,
		prodIndex: refIndex(prodSources, { modulePath }),
		testIndex: refIndex(testSources, { modulePath }),
	});
	const requires = directRequires(read(root, "go.mod"));
	const deadDeps = unimportedRequires(
		requires,
		prodSources.map((s) => s.text),
		testSources.map((s) => s.text),
	);
	return { exports, deadDeps, files: files.length, definitions: definitions.length, requires: requires.length };
}

function fixture(files) {
	const dir = mkdtempSync(path.join(tmpdir(), "check-dead-exports-"));
	for (const [rel, text] of Object.entries(files)) {
		mkdirSync(path.join(dir, path.dirname(rel)), { recursive: true });
		writeFileSync(path.join(dir, rel), text);
	}
	return dir;
}

function withFixture(files, fn) {
	const dir = fixture(files);
	try {
		return fn(dir);
	} finally {
		rmSync(dir, { recursive: true, force: true });
	}
}

const GO_MOD = "module example.com/t\n\ngo 1.25.0\n";

function selfTest() {
	let failed = 0;
	const check = (name, cond, detail = "") => {
		if (cond) console.log(`  ✅ ${name}`);
		else {
			failed++;
			console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
		}
	};
	const defs = [
		{ file: "internal/a/a.go", dir: "internal/a", name: "DeadOne", kind: "func", line: 3 },
		{ file: "internal/a/a.go", dir: "internal/a", name: "TestOnlyOne", kind: "func", line: 7 },
		{ file: "internal/a/a.go", dir: "internal/a", name: "UsedOne", kind: "func", line: 11 },
		{ file: "internal/a/a.go", dir: "internal/a", name: "IfaceOne", kind: "method", line: 15 },
	];
	const prodIndex = {
		pkg: new Map([
			["internal/a\0DeadOne", 1],
			["internal/a\0TestOnlyOne", 1],
			["internal/a\0UsedOne", 3],
		]),
		method: new Map(),
	};
	const testIndex = { pkg: new Map([["internal/a\0TestOnlyOne", 2]]), method: new Map() };
	const exports = zeroRefExports({ definitions: defs, prodIndex, testIndex });
	const keys = (list) => list.map((f) => f.key).sort();
	check(
		"① 生产 0 次即入列：死导出与只被测试用的分开报，有生产调用点的不报",
		keys(exports).join(",") === "internal/a/a.go#DeadOne,internal/a/a.go#IfaceOne,internal/a/a.go#TestOnlyOne" &&
			exports.find((e) => e.name === "TestOnlyOne").kind === "test-only",
		JSON.stringify(exports),
	);
	const allowAll = ["DeadOne", "IfaceOne", "TestOnlyOne"].map((n) => ({ key: `internal/a/a.go#${n}`, reason: "接口/测试" }));
	check(
		"② 带理由登记后为零 finding",
		evaluate({ exports, deadDeps: [], allowlist: allowAll }).length === 0,
		JSON.stringify(evaluate({ exports, deadDeps: [], allowlist: allowAll })),
	);
	const stale = evaluate({ exports, deadDeps: [], allowlist: [...allowAll, { key: "internal/a/a.go#UsedOne", reason: "x" }] });
	check("③ 登记项已不再零引用 → ALLOWLIST_STALE", stale.some((f) => f.code === CODES.ALLOWLIST_STALE), JSON.stringify(stale));
	const noReason = evaluate({ exports, deadDeps: [], allowlist: [{ key: "internal/a/a.go#DeadOne", reason: " " }] });
	check("④ 登记项没写理由 → ALLOWLIST_NO_REASON", noReason.some((f) => f.code === CODES.ALLOWLIST_NO_REASON), JSON.stringify(noReason));
	const unlisted = evaluate({ exports, deadDeps: [], allowlist: [] }).map((f) => f.code);
	check(
		"⑤ 未登记的死导出 / 测试专用导出各报自己的码",
		unlisted.includes(CODES.DEAD_EXPORT) && unlisted.includes(CODES.TEST_ONLY_EXPORT),
		JSON.stringify(unlisted),
	);
	const goMod = [
		"module github.com/x/y",
		"",
		"require (",
		"\tgithub.com/used/prod v1.0.0",
		"\tgithub.com/used/test v1.0.0",
		"\tgithub.com/unused/dep v1.2.3",
		"\tgithub.com/indirect/one v1.0.0 // indirect",
		")",
		"",
		"require github.com/single/line v0.1.0",
		"",
	].join("\n");
	const requires = directRequires(goMod);
	const deadDeps = unimportedRequires(requires, ['import (\n\t"github.com/used/prod/client"\n)'], ['\t"github.com/used/test"']);
	check(
		"⑥ go.mod：只被测试 import 也算在用、间接依赖不算、零 import 的才报",
		requires.length === 4 && deadDeps.join(",") === "github.com/unused/dep,github.com/single/line",
		JSON.stringify({ requires, deadDeps }),
	);
	check(
		"⑦ 死依赖进 finding（DEAD_DEP），删依赖后 finding 消失",
		evaluate({ exports: [], deadDeps, allowlist: [] }).every((f) => f.code === CODES.DEAD_DEP) &&
			evaluate({ exports: [], deadDeps: [], allowlist: [] }).length === 0,
	);
	const defsText = "package a\n\nfunc Exported() {}\nfunc (r *Recv) Method() {}\nfunc unexported() {}\n";
	check(
		"⑧ 定义识别：包级导出函数与导出方法分开，未导出不算",
		definitionsOf("a.go", defsText)
			.map((d) => `${d.name}:${d.kind}`)
			.join(",") === "Exported:func,Method:method",
		JSON.stringify(definitionsOf("a.go", defsText)),
	);
	check(
		"⑨ 剥注释/字符串：真实 .go 文本里 doc 注释与字符串提到自己都不算调用点",
		(() => {
			const scanned = withFixture(
				{
					"go.mod": GO_MOD,
					"internal/a/a.go": [
						"package a",
						"",
						"// DeadThing 做某事；字符串里再提一次：",
						"const doc = \"DeadThing\"",
						"func DeadThing() {}",
						"",
						"// Used 有生产调用点。",
						"func Used() {}",
						"",
						"func call() { Used() }",
						"",
					].join("\n"),
				},
				(dir) => inspect(dir),
			);
			return keys(scanned.exports).join(",") === "internal/a/a.go#DeadThing";
		})(),
	);
	check(
		"⑩ 同名跨包各判各的：活着的那份不会替死的那份顶账",
		(() => {
			const scanned = withFixture(
				{
					"go.mod": GO_MOD,
					"internal/a/a.go": "package a\n\n// NewWithClock 是死的。\nfunc NewWithClock() {}\n",
					"internal/b/b.go": "package b\n\nfunc NewWithClock() {}\n",
					"internal/c/c.go": 'package c\n\nimport "example.com/t/internal/b"\n\nvar _ = b.NewWithClock\n',
				},
				(dir) => inspect(dir),
			);
			return keys(scanned.exports).join(",") === "internal/a/a.go#NewWithClock";
		})(),
	);
	check(
		"⑪ 方法：只被仓内 interface 声明也算活；选择子调用算活；两者都没有才报",
		(() => {
			const scanned = withFixture(
				{
					"go.mod": GO_MOD,
					"internal/a/a.go": [
						"package a",
						"",
						"type H interface{ ServeHTTP() }",
						"type S struct{}",
						"",
						"func (s *S) ServeHTTP() {}",
						"func (s *S) Called() {}",
						"func (s *S) Dead() {}",
						"",
						"func use(s *S) { s.Called() }",
						"",
					].join("\n"),
				},
				(dir) => inspect(dir),
			);
			return keys(scanned.exports).join(",") === "internal/a/a.go#Dead";
		})(),
	);
	check(
		"⑫ 冻结清单：已冻结的 test-only 放行，新增的仍红；符号修好后只出 BASELINE_STALE 提示（不阻断）",
		(() => {
			const list = [
				{ file: "internal/a/a.go", dir: "internal/a", name: "FrozenOne", kind: "func", line: 3 },
				{ file: "internal/a/a.go", dir: "internal/a", name: "FreshOne", kind: "func", line: 7 },
			];
			const idx = { pkg: new Map([["internal/a\0FrozenOne", 1]]), method: new Map() };
			const tst = { pkg: new Map([["internal/a\0FrozenOne", 2], ["internal/a\0FreshOne", 1]]), method: new Map() };
			const found = zeroRefExports({ definitions: list, prodIndex: idx, testIndex: tst });
			const codes = evaluate({ exports: found, deadDeps: [], allowlist: [], baseline: ["internal/a/a.go#FrozenOne"] }).map((f) => f.key);
			const stale = staleBaseline({ exports: found, allowlist: [], baseline: ["internal/a/a.go#Gone", "internal/a/a.go#FrozenOne"] });
			return codes.join(",") === "internal/a/a.go#FreshOne" && stale.join(",") === "internal/a/a.go#Gone";
		})(),
	);
	check(
		"⑬ stdlib 经 interface 派发的方法名（Unwrap/MarshalJSON）不报：文本零调用点是正常的",
		(() => {
			const scanned = withFixture(
				{
					"go.mod": GO_MOD,
					"internal/a/a.go": "package a\n\ntype E struct{}\n\nfunc (e *E) Unwrap() error { return nil }\nfunc (e *E) MarshalJSON() ([]byte, error) { return nil, nil }\n",
				},
				(dir) => inspect(dir),
			);
			return scanned.exports.length === 0;
		})(),
	);
	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（死导出/测试专用/登记/过期/无理由/依赖/定义识别/真实文件扫描/同名跨包/方法/冻结清单/interface 派发）");
	return 0;
}

function usage() {
	console.error(
		[
			"用法：",
			"  node scripts/check-dead-exports.mjs           扫全仓：导出函数/方法的生产调用点 + go.mod 零 import 的直接依赖",
			"  node scripts/check-dead-exports.mjs --report  只列清单（ALLOWLIST / 冻结清单命中也打印）",
			"  node scripts/check-dead-exports.mjs --root <dir>  扫别的目录（不套用本仓的登记与冻结清单）",
			"  node scripts/check-dead-exports.mjs --self-test 判据自己的红/绿双侧自证",
			"退出码：0 无未登记项 / 1 有 / 2 用法错误",
		].join("\n"),
	);
}

function main() {
	const argv = process.argv.slice(2);
	let root = ROOT;
	let report = false;
	for (let i = 0; i < argv.length; i++) {
		const a = argv[i];
		if (a === "--self-test") return selfTest();
		if (a === "--report") report = true;
		else if (a === "--root") root = path.resolve(argv[++i]);
		else if (a === "--help" || a === "-h") return usage(), 0;
		else {
			console.error(`未知参数：${a}`);
			usage();
			return 2;
		}
	}
	let scanned;
	try {
		scanned = inspect(root);
	} catch (e) {
		console.error(`❌ 扫描失败：${e.message}`);
		return 2;
	}
	const { exports, deadDeps, files, definitions, requires } = scanned;
	const inRepo = root === ROOT;
	const allowlist = inRepo ? ALLOWLIST : [];
	const baseline = inRepo ? TEST_ONLY_BASELINE : [];
	if (report) {
		const allowed = new Set(allowlist.map((a) => a.key));
		const frozen = new Set(baseline);
		for (const e of exports) {
			const tag = allowed.has(e.key) ? "（已登记）" : frozen.has(e.key) ? "（已冻结）" : "（未登记）";
			console.log(`  ${tag} ${e.kind} ${e.key}:${e.line}`);
		}
		for (const mod of deadDeps) console.log(`  （未登记）死依赖 ${mod}`);
	}
	for (const k of staleBaseline({ exports, allowlist, baseline })) {
		console.log(`  ⚠️ [${CODES.BASELINE_STALE}] ${k} 已不再零引用 —— 修好了就从 TEST_ONLY_BASELINE 删掉这条（只降不升）`);
	}
	const findings = evaluate({ exports, deadDeps, allowlist, baseline });
	if (!findings.length) {
		console.log(
			`✅ 零引用检查通过：${files} 个 .go 文件 / ${definitions} 个导出函数·方法 / ${requires} 条直接依赖；` +
				`登记 ${allowlist.length} 项（各带理由）+ 冻结 ${baseline.length} 项 test-only 存量（只降不升）`,
		);
		return 0;
	}
	const byCode = new Map();
	for (const f of findings) {
		if (!byCode.has(f.code)) byCode.set(f.code, []);
		byCode.get(f.code).push(f);
	}
	console.error(`❌ 零引用检查不通过（${findings.length} 项）：`);
	for (const [code, list] of byCode) {
		console.error(`  · [${code}]`);
		for (const f of list) console.error(`    - ${f.message}`);
	}
	console.error(
		[
			"",
			"删掉它，或按下面三条逐个决定：",
			"  ① 生产该用而没用 → 修调用方；",
			"  ② 只服务测试 → 迁进同包 _test.go；",
			"  ③ 接口方法 / 测试读入口 → 登记进 ALLOWLIST 并写清理由（条目过期会红）。",
		].join("\n"),
	);
	return 1;
}

if (runsAsMain(import.meta.url)) process.exit(main());
