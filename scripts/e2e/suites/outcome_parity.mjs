#!/usr/bin/env node
import { spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import { DatabaseSync } from "node:sqlite";
import path from "node:path";
import * as H from "../lib/harness.mjs";
import * as V from "../lib/v4.mjs";

const SUITE = "outcome_parity";
const NS = V.DEFAULT_NS;
const SOURCE = "parity-source";
const CAP_NAME = "parity-cap";
const LANGS = ["zh-CN", "en", "ja", "es"];
const LOCALES = { "zh-CN": "zh-CN", en: "en-US", ja: "ja-JP", es: "es-ES" };
const PREFIXES = { "zh-CN": "", en: "/en", ja: "/ja", es: "/es" };
const SHA_A = "a".repeat(64);
const SHA_B = "b".repeat(64);

function sum(kind, extra = {}) {
	return {
		kind,
		value: extra.value || "",
		reason: extra.reason || "",
		phase: extra.phase || "",
		artifacts: extra.artifacts || 0,
		attempt: extra.attempt ?? null,
		maxAttempts: extra.maxAttempts ?? null,
		rootCount: extra.rootCount || 0,
		parts: extra.parts || [],
	};
}

function lnk(url, kind, number) {
	return { url, kind, number };
}

function art(filePath, sha256, taskId) {
	return {
		path: filePath,
		sha256,
		taskId,
		namespace: NS,
		href: `/v1/namespaces/${NS}/tasks/${taskId}/artifacts/${sha256}`,
	};
}

function cnt(total, succeeded = 0, failed = 0, running = 0, pending = 0, stopped = 0) {
	return { total, succeeded, failed, running, pending, stopped };
}

function expDoc(o) {
	const artifacts = o.artifacts || [];
	return {
		kind: o.kind,
		tone: o.tone,
		summary: o.summary,
		detail: o.detail || "",
		findings: o.findings || "",
		error: o.error || "",
		resultSummary: o.resultSummary || "",
		rawOutcome: o.rawOutcome || "",
		reasonCode: o.reasonCode || "",
		links: o.links || [],
		artifacts,
		artifactsCount: artifacts.length,
		prunedCount: o.prunedCount || 0,
		prunedReasons: o.prunedReasons || [],
		prunedItems: o.prunedItems || [],
		taskId: o.taskId || "",
		namespace: NS,
		capability: o.capability || "",
		phase: o.phase || "",
		traceUID: o.traceUID || "",
		attempt: o.attempt ?? null,
		maxAttempts: o.maxAttempts ?? null,
		counts: o.counts || cnt(0),
		eventsCount: o.eventsCount || 0,
		source: o.source || "",
		eventType: o.eventType || "",
		attention: o.attention || [],
		rootCount: o.rootCount ?? 0,
		roots: o.roots || [],
		needsHuman: !!o.needsHuman,
		unknown: !!o.unknown,
		primaryTaskId: o.primaryTaskId || "",
		isTaskOutcome: !!o.isTaskOutcome,
		rootTaskId: o.rootTaskId || "",
		rootTaskCapability: o.rootTaskCapability || "",
		rootTaskPhase: o.rootTaskPhase || "",
	};
}

function projectCore(doc) {
	const artifacts = Array.isArray(doc.artifacts) ? doc.artifacts : [];
	return {
		kind: doc.kind,
		tone: doc.tone,
		summary: doc.summary,
		detail: doc.detail || "",
		findings: doc.findings || "",
		error: doc.error || "",
		resultSummary: doc.resultSummary || "",
		rawOutcome: doc.rawOutcome || "",
		reasonCode: doc.reasonCode || "",
		links: doc.links || [],
		artifacts,
		artifactsCount: doc.artifactsCount,
		prunedCount: doc.prunedCount || 0,
		prunedReasons: doc.prunedReasons || [],
		prunedItems: doc.prunedItems || [],
		taskId: doc.taskId || "",
		namespace: doc.namespace || "",
		capability: doc.capability || "",
		phase: doc.phase || "",
		traceUID: doc.traceUID || "",
		attempt: doc.attempt ?? null,
		maxAttempts: doc.maxAttempts ?? null,
		counts: doc.counts,
		eventsCount: doc.eventsCount || 0,
		source: doc.source || "",
		eventType: doc.eventType || "",
		attention: doc.attention || [],
		rootCount: doc.rootCount ?? 0,
		needsHuman: !!doc.needsHuman,
		unknown: !!doc.unknown,
		primaryTaskId: doc.primaryTaskId || "",
		isTaskOutcome: !!doc.isTaskOutcome,
		rootTaskId: doc.rootTaskId || "",
		rootTaskCapability: doc.rootTaskCapability || "",
		rootTaskPhase: doc.rootTaskPhase || "",
	};
}

function projectDoc(doc) {
	return {
		...projectCore(doc),
		roots: (Array.isArray(doc.roots) ? doc.roots : []).map((root) => ({
			...projectCore(root),
			roots: [],
		})),
	};
}

function attFrom(exp) {
	return {
		taskId: exp.taskId,
		namespace: NS,
		capability: exp.capability,
		phase: exp.phase,
		kind: exp.kind,
		tone: exp.tone,
		summary: exp.summary,
		reasonCode: exp.reasonCode,
		rawOutcome: exp.rawOutcome,
	};
}

function canonical(value) {
	if (Array.isArray(value)) return value.map(canonical);
	if (value && typeof value === "object") {
		const out = {};
		for (const key of Object.keys(value).sort()) out[key] = canonical(value[key]);
		return out;
	}
	return value;
}

function buildFixtures(cap) {
	const base = Math.floor(Date.now() / 1000) - 1000;
	const t = (offset) => base + offset;
	const ids = {
		success: "tsk_outcome_success",
		handoff: "tsk_outcome_handoff",
		failed: "tsk_outcome_failed",
		running: "tsk_outcome_running",
		pending: "tsk_outcome_pending",
		stopped: "tsk_outcome_stopped",
		unknown: "tsk_outcome_unknown",
		multi_fail: "tsk_outcome_multi_fail",
		multi_ok: "tsk_outcome_multi_ok",
		multi_child: "tsk_outcome_multi_child",
	};
	const traces = {
		success: "trc_outcome_success",
		handoff: "trc_outcome_handoff",
		failed: "trc_outcome_failed",
		running: "trc_outcome_running",
		pending: "trc_outcome_pending",
		stopped: "trc_outcome_stopped",
		unknown: "trc_outcome_unknown",
		pruned: "trc_outcome_pruned",
		multi: "trc_outcome_multi",
	};
	const trigger = (name, offset) => ({
		id: `evt_outcome_${name}_trigger`,
		source: SOURCE,
		type: "parity.trigger",
		reason: "Ingested",
		payload: { repo: "acme/parity" },
		createdAt: t(offset),
	});
	const pruneEvent = (name, offset, reason, detail, type) => ({
		id: `evt_outcome_${name}_pruned`,
		source: "route",
		type: type || reason,
		reason: "Pruned",
		payload: { reason, detail, to: CAP_NAME },
		createdAt: t(offset),
	});
	const successFindings = "";
	const handoffFindings = "冲突未解决 https://github.com/acme/parity/pull/88 与 https://example.com/parity/evidence";
	const failedFindings = "失败原因见 https://example.com/parity/failure";
	const unknownFindings = "未知结局需要人工核查";
	const multiFindings = "根任务失败 https://example.com/parity/multi";
	const taskDefs = {
		success: {
			id: ids.success,
			traceId: traces.success,
			phase: "succeeded",
			attempt: 1,
			params: { repo: "acme/parity", pr: 77, issue: "#1392" },
			summary: "已生成报告 https://example.com/reports/42",
			artifacts: [{ path: "artifacts/report.md", sha256: SHA_A }],
			createdAt: t(10),
			startedAt: t(15),
			finishedAt: t(20),
		},
		handoff: {
			id: ids.handoff,
			traceId: traces.handoff,
			phase: "failed",
			attempt: 1,
			params: { outcome: "conflict", findings: handoffFindings, repo: "acme/parity", issue: "#188" },
			summary: "脚本执行失败",
			artifacts: [{ path: "artifacts/conflict.diff", sha256: SHA_B }],
			resultJson: { phase: "failed", reason: "script_failed", error: "合并失败: conflict", summary: "脚本执行失败", artifacts: [] },
			createdAt: t(12),
			startedAt: t(25),
			finishedAt: t(28),
		},
		failed: {
			id: ids.failed,
			traceId: traces.failed,
			phase: "failed",
			attempt: 1,
			params: { outcome: "approved", findings: failedFindings, repo: "acme/parity", pr: 99 },
			summary: "执行失败摘要",
			resultJson: { phase: "failed", reason: "script_failed", error: "exit 1", summary: "执行失败摘要", artifacts: [] },
			createdAt: t(14),
			startedAt: t(30),
			finishedAt: t(32),
		},
		running: {
			id: ids.running,
			traceId: traces.running,
			phase: "running",
			attempt: 2,
			params: { outcome: "merge_escalate" },
			summary: "运行中的任务",
			createdAt: t(16),
			startedAt: t(35),
			finishedAt: null,
		},
		pending: {
			id: ids.pending,
			traceId: traces.pending,
			phase: "pending",
			attempt: 1,
			params: { outcome: "approved" },
			summary: "等待重试的任务",
			waitingReason: "retry_backoff",
			nextAttemptAt: Math.floor(Date.now() / 1000) + 3600,
			createdAt: t(18),
			startedAt: null,
			finishedAt: null,
		},
		stopped: {
			id: ids.stopped,
			traceId: traces.stopped,
			phase: "cancelled",
			attempt: 1,
			params: { outcome: "approved" },
			summary: "已取消的任务",
			createdAt: t(20),
			startedAt: t(40),
			finishedAt: t(41),
		},
		unknown: {
			id: ids.unknown,
			traceId: traces.unknown,
			phase: "succeeded",
			attempt: 1,
			params: { outcome: "mystery_value", findings: unknownFindings },
			summary: "任务完成但结局未识别",
			createdAt: t(22),
			startedAt: t(45),
			finishedAt: t(48),
		},
		multi_fail: {
			id: ids.multi_fail,
			traceId: traces.multi,
			phase: "failed",
			attempt: 2,
			params: { outcome: "failure", findings: multiFindings, repo: "acme/parity", issue: 301 },
			summary: "failed root",
			resultJson: { phase: "failed", reason: "script_failed", error: "boom", summary: "failed root", artifacts: [] },
			createdAt: t(50),
			startedAt: t(55),
			finishedAt: t(57),
		},
		multi_ok: {
			id: ids.multi_ok,
			traceId: traces.multi,
			phase: "succeeded",
			attempt: 1,
			params: { outcome: "approved" },
			summary: "approved root",
			artifacts: [{ path: "artifacts/multi.txt", sha256: SHA_B }],
			createdAt: t(52),
			startedAt: t(58),
			finishedAt: t(60),
		},
		multi_child: {
			id: ids.multi_child,
			traceId: traces.multi,
			parent: ids.multi_ok,
			phase: "succeeded",
			attempt: 1,
			params: { outcome: "approved" },
			summary: "child approved",
			createdAt: t(54),
			startedAt: t(61),
			finishedAt: t(62),
		},
	};
	const traceDefs = [
		{
			key: "success",
			id: traces.success,
			events: [
				trigger("success", 1),
				pruneEvent("success", 2, "no_match", "事件类型不匹配目标"),
			],
		},
		{ key: "handoff", id: traces.handoff, events: [trigger("handoff", 3)] },
		{ key: "failed", id: traces.failed, events: [trigger("failed", 5)] },
		{ key: "running", id: traces.running, events: [trigger("running", 7)] },
		{ key: "pending", id: traces.pending, events: [trigger("pending", 9)] },
		{ key: "stopped", id: traces.stopped, events: [trigger("stopped", 11)] },
		{ key: "unknown", id: traces.unknown, events: [trigger("unknown", 13)] },
		{
			key: "pruned",
			id: traces.pruned,
			events: [
				trigger("pruned", 15),
				pruneEvent("pruned", 16, "no_target", "源没有目标 — 已剪枝 https://example.com/parity/pruned", "no_target"),
			],
		},
		{ key: "multi", id: traces.multi, events: [trigger("multi", 17)] },
	];
	const taskList = Object.values(taskDefs);
	const tasksByTrace = new Map();
	for (const tr of traceDefs) tasksByTrace.set(tr.id, []);
	for (const tk of taskList) tasksByTrace.get(tk.traceId).push(tk);
	for (const list of tasksByTrace.values()) list.sort((a, b) => a.createdAt - b.createdAt || a.id.localeCompare(b.id));
	return { cap, base, ids, traces, taskDefs, taskList, traceDefs, tasksByTrace };
}

function buildExpected(fx) {
	const taskId = fx.ids;
	const traceId = fx.traces;
	const taskExps = {};
	taskExps.success = expDoc({
		kind: "success",
		tone: "success",
		summary: sum("success_artifacts", { artifacts: 1 }),
		detail: "已生成报告 https://example.com/reports/42",
		resultSummary: "已生成报告 https://example.com/reports/42",
		links: [
			lnk("https://example.com/reports/42", "link", ""),
			lnk("https://github.com/acme/parity/pull/77", "pr", "77"),
			lnk("https://github.com/acme/parity/issues/1392", "issue", "1392"),
		],
		artifacts: [art("artifacts/report.md", SHA_A, taskId.success)],
		taskId: taskId.success,
		capability: CAP_NAME,
		phase: "succeeded",
		traceUID: traceId.success,
		attempt: 1,
		maxAttempts: 3,
		counts: cnt(1, 1),
		rootCount: 1,
		primaryTaskId: taskId.success,
		isTaskOutcome: true,
	});
	taskExps.handoff = expDoc({
		kind: "needs_human",
		tone: "warn",
		summary: sum("value", { value: "conflict" }),
		detail: "冲突未解决 https://github.com/acme/parity/pull/88 与 https://example.com/parity/evidence",
		findings: "冲突未解决 https://github.com/acme/parity/pull/88 与 https://example.com/parity/evidence",
		error: "合并失败: conflict",
		resultSummary: "脚本执行失败",
		rawOutcome: "conflict",
		reasonCode: "script_failed",
		links: [
			lnk("https://github.com/acme/parity/pull/88", "pr", "88"),
			lnk("https://example.com/parity/evidence", "link", ""),
			lnk("https://github.com/acme/parity/issues/188", "issue", "188"),
		],
		artifacts: [art("artifacts/conflict.diff", SHA_B, taskId.handoff)],
		taskId: taskId.handoff,
		capability: CAP_NAME,
		phase: "failed",
		traceUID: traceId.handoff,
		attempt: 1,
		maxAttempts: 3,
		counts: cnt(1, 0, 1),
		rootCount: 1,
		needsHuman: true,
		primaryTaskId: taskId.handoff,
		isTaskOutcome: true,
	});
	taskExps.failed = expDoc({
		kind: "failed",
		tone: "error",
		summary: sum("failed", { value: "approved", reason: "script_failed" }),
		detail: "失败原因见 https://example.com/parity/failure",
		findings: "失败原因见 https://example.com/parity/failure",
		error: "exit 1",
		resultSummary: "执行失败摘要",
		rawOutcome: "approved",
		reasonCode: "script_failed",
		links: [
			lnk("https://example.com/parity/failure", "link", ""),
			lnk("https://github.com/acme/parity/pull/99", "pr", "99"),
		],
		taskId: taskId.failed,
		capability: CAP_NAME,
		phase: "failed",
		traceUID: traceId.failed,
		attempt: 1,
		maxAttempts: 3,
		counts: cnt(1, 0, 1),
		rootCount: 1,
		primaryTaskId: taskId.failed,
		isTaskOutcome: true,
	});
	taskExps.running = expDoc({
		kind: "running",
		tone: "info",
		summary: sum("running", { attempt: 2, maxAttempts: 3 }),
		detail: "运行中的任务",
		resultSummary: "运行中的任务",
		rawOutcome: "merge_escalate",
		taskId: taskId.running,
		capability: CAP_NAME,
		phase: "running",
		traceUID: traceId.running,
		attempt: 2,
		maxAttempts: 3,
		counts: cnt(1, 0, 0, 1),
		rootCount: 1,
		primaryTaskId: taskId.running,
		isTaskOutcome: true,
	});
	taskExps.pending = expDoc({
		kind: "pending",
		tone: "warn",
		summary: sum("pending", { reason: "retry_backoff" }),
		detail: "等待重试的任务",
		resultSummary: "等待重试的任务",
		rawOutcome: "approved",
		taskId: taskId.pending,
		capability: CAP_NAME,
		phase: "pending",
		traceUID: traceId.pending,
		attempt: 1,
		maxAttempts: 3,
		counts: cnt(1, 0, 0, 0, 1),
		rootCount: 1,
		primaryTaskId: taskId.pending,
		isTaskOutcome: true,
	});
	taskExps.stopped = expDoc({
		kind: "stopped",
		tone: "neutral",
		summary: sum("stopped", { phase: "cancelled" }),
		detail: "已取消的任务",
		resultSummary: "已取消的任务",
		rawOutcome: "approved",
		taskId: taskId.stopped,
		capability: CAP_NAME,
		phase: "cancelled",
		traceUID: traceId.stopped,
		attempt: 1,
		maxAttempts: 3,
		counts: cnt(1, 0, 0, 0, 0, 1),
		rootCount: 1,
		primaryTaskId: taskId.stopped,
		isTaskOutcome: true,
	});
	taskExps.unknown = expDoc({
		kind: "unknown",
		tone: "neutral",
		summary: sum("unknown"),
		detail: "未知结局需要人工核查",
		findings: "未知结局需要人工核查",
		resultSummary: "任务完成但结局未识别",
		rawOutcome: "mystery_value",
		taskId: taskId.unknown,
		capability: CAP_NAME,
		phase: "succeeded",
		traceUID: traceId.unknown,
		attempt: 1,
		maxAttempts: 3,
		counts: cnt(1, 1),
		rootCount: 1,
		unknown: true,
		primaryTaskId: taskId.unknown,
		isTaskOutcome: true,
	});
	taskExps.multi_fail = expDoc({
		kind: "failed",
		tone: "error",
		summary: sum("failed", { value: "failure", reason: "script_failed" }),
		detail: "根任务失败 https://example.com/parity/multi",
		findings: "根任务失败 https://example.com/parity/multi",
		error: "boom",
		resultSummary: "failed root",
		rawOutcome: "failure",
		reasonCode: "script_failed",
		links: [
			lnk("https://example.com/parity/multi", "link", ""),
			lnk("https://github.com/acme/parity/issues/301", "issue", "301"),
		],
		taskId: taskId.multi_fail,
		capability: CAP_NAME,
		phase: "failed",
		traceUID: traceId.multi,
		attempt: 2,
		maxAttempts: 3,
		counts: cnt(1, 0, 1),
		rootCount: 1,
		primaryTaskId: taskId.multi_fail,
		isTaskOutcome: true,
	});
	taskExps.multi_ok = expDoc({
		kind: "success",
		tone: "success",
		summary: sum("value", { value: "approved" }),
		detail: "approved root",
		resultSummary: "approved root",
		rawOutcome: "approved",
		artifacts: [art("artifacts/multi.txt", SHA_B, taskId.multi_ok)],
		taskId: taskId.multi_ok,
		capability: CAP_NAME,
		phase: "succeeded",
		traceUID: traceId.multi,
		attempt: 1,
		maxAttempts: 3,
		counts: cnt(1, 1),
		rootCount: 1,
		primaryTaskId: taskId.multi_ok,
		isTaskOutcome: true,
	});
	taskExps.multi_child = expDoc({
		kind: "success",
		tone: "success",
		summary: sum("value", { value: "approved" }),
		detail: "child approved",
		resultSummary: "child approved",
		rawOutcome: "approved",
		taskId: taskId.multi_child,
		capability: CAP_NAME,
		phase: "succeeded",
		traceUID: traceId.multi,
		attempt: 1,
		maxAttempts: 3,
		counts: cnt(1, 1),
		rootCount: 1,
		primaryTaskId: taskId.multi_child,
		isTaskOutcome: true,
	});
	const traceSingle = (traceKey, taskKey, overrides = {}) => {
		const te = taskExps[taskKey];
		return expDoc({
			...te,
			traceUID: traceId[traceKey],
			isTaskOutcome: false,
			source: SOURCE,
			eventType: "parity.trigger",
			eventsCount: 1,
			attention: ["needs_human", "failed", "unknown"].includes(te.kind) ? [attFrom(te)] : [],
			rootTaskId: te.taskId,
			rootTaskCapability: CAP_NAME,
			rootTaskPhase: te.phase,
			...overrides,
		});
	};
	const traceExps = {
		success: traceSingle("success", "success", {
			eventsCount: 2,
			prunedCount: 1,
			prunedReasons: ["no_match"],
			prunedItems: [{ code: "no_match", detail: "事件类型不匹配目标", target: CAP_NAME }],
		}),
		handoff: traceSingle("handoff", "handoff"),
		failed: traceSingle("failed", "failed"),
		running: traceSingle("running", "running"),
		pending: traceSingle("pending", "pending"),
		stopped: traceSingle("stopped", "stopped"),
		unknown: traceSingle("unknown", "unknown"),
		pruned: expDoc({
			kind: "pruned",
			tone: "warn",
			summary: sum("pruned", { reason: "no_target" }),
			detail: "源没有目标 — 已剪枝 https://example.com/parity/pruned",
			reasonCode: "no_target",
			prunedCount: 1,
			prunedReasons: ["no_target"],
			prunedItems: [{ code: "no_target", detail: "源没有目标 — 已剪枝 https://example.com/parity/pruned", target: CAP_NAME }],
			traceUID: traceId.pruned,
			eventsCount: 2,
			source: SOURCE,
			eventType: "parity.trigger",
			counts: cnt(0),
		}),
	};
	const failExp = taskExps.multi_fail;
	const okExp = taskExps.multi_ok;
	const rootFail = expDoc({
		...failExp,
		traceUID: traceId.multi,
		isTaskOutcome: false,
		attention: [attFrom(failExp)],
		rootTaskId: failExp.taskId,
		rootTaskCapability: CAP_NAME,
		rootTaskPhase: failExp.phase,
	});
	const rootOk = expDoc({
		...okExp,
		traceUID: traceId.multi,
		isTaskOutcome: false,
		counts: cnt(2, 2),
		attention: [],
		rootTaskId: okExp.taskId,
		rootTaskCapability: CAP_NAME,
		rootTaskPhase: okExp.phase,
	});
	traceExps.multi = expDoc({
		kind: "multi",
		tone: "error",
		summary: sum("multi", {
			rootCount: 2,
			parts: [
				{ kind: "failed", count: 1 },
				{ kind: "success", count: 1 },
			],
		}),
		detail: failExp.findings,
		findings: failExp.findings,
		error: failExp.error,
		resultSummary: failExp.resultSummary,
		rawOutcome: failExp.rawOutcome,
		reasonCode: failExp.reasonCode,
		links: failExp.links,
		artifacts: [art("artifacts/multi.txt", SHA_B, taskId.multi_ok)],
		taskId: failExp.taskId,
		capability: CAP_NAME,
		phase: "failed",
		traceUID: traceId.multi,
		attempt: 2,
		maxAttempts: 3,
		counts: cnt(3, 2, 1),
		eventsCount: 1,
		source: SOURCE,
		eventType: "parity.trigger",
		attention: [attFrom(failExp)],
		rootCount: 2,
		roots: [rootFail, rootOk],
		primaryTaskId: failExp.taskId,
	});
	return { taskExps, traceExps };
}

function assertOutcome(label, doc, exp) {
	const actual = projectDoc(doc);
	const expected = expDoc(exp);
	H.eq(
		`${label}: 核心结局字段`,
		JSON.stringify(canonical(actual)),
		JSON.stringify(canonical(expected)),
	);
}

function seedFixture(dbPath, nsId, fx) {
	const db = new DatabaseSync(dbPath);
	try {
		db.exec("PRAGMA busy_timeout = 10000");
		db.exec("BEGIN IMMEDIATE");
		try {
			const insEvent = db.prepare(
				"INSERT INTO events (id, namespace_id, trace_id, source, type, payload, delivery_id, reason, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			);
			for (const tr of fx.traceDefs) {
				for (const ev of tr.events) {
					insEvent.run(
						ev.id,
						nsId,
						tr.id,
						ev.source,
						ev.type,
						JSON.stringify(ev.payload || {}),
						null,
						ev.reason || "Ingested",
						ev.createdAt,
					);
				}
			}
			const insTask = db.prepare(
				`INSERT INTO tasks (
					id, namespace_id, trace_id, parent_task_id, capability_id, capability, version, digest,
					params, phase, attempt, max_attempts, idempotent, waiting_reason, next_attempt_at,
					reported, summary, artifacts, error, created_at, started_at, finished_at, result_json,
					result_accepted_at, outcome_dispatched_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			);
			for (const tk of fx.taskList) {
				const terminal = ["succeeded", "failed", "cancelled", "abandoned"].includes(tk.phase);
				insTask.run(
					tk.id,
					nsId,
					tk.traceId,
					tk.parent || null,
					fx.cap.id,
					fx.cap.name,
					fx.cap.version,
					fx.cap.digest,
					JSON.stringify(tk.params || {}),
					tk.phase,
					tk.attempt,
					tk.maxAttempts ?? 3,
					1,
					tk.waitingReason || "",
					tk.nextAttemptAt ?? null,
					terminal ? 1 : 0,
					tk.summary || "",
					JSON.stringify(tk.artifacts || []),
					tk.error || "",
					tk.createdAt,
					tk.startedAt ?? null,
					tk.finishedAt ?? null,
					tk.resultJson ? JSON.stringify(tk.resultJson) : "",
					tk.finishedAt ?? null,
					terminal ? tk.finishedAt : null,
				);
			}
			db.exec("COMMIT");
		} catch (error) {
			db.exec("ROLLBACK");
			throw error;
		}
	} finally {
		db.close();
	}
}

function runCtlOutcome(socketPath, id, label) {
	if (!existsSync(H.ANOTIFYCTL_BIN)) {
		H.bad(`${label}: 真实 anotifyctl 二进制缺失`, H.ANOTIFYCTL_BIN);
		return null;
	}
	const res = spawnSync(
		H.ANOTIFYCTL_BIN,
		["outcome", id, "--server", `unix://${socketPath}`, "--namespace", NS, "--json"],
		{
			encoding: "utf8",
			timeout: 30000,
			env: {
				...process.env,
				ANOTIFY_SERVER: "",
				ANOTIFY_LOCAL_SOCKET: "",
				ANOTIFY_CLI_URL: "",
				ANOTIFY_CLI_CREDENTIAL_FILE: "",
				ANOTIFY_NAMESPACE: "",
				LANGUAGE: "C",
			},
		},
	);
	H.eq(`${label}: anotifyctl outcome 退出码 0`, res.status, 0);
	if (res.status !== 0) {
		H.bad(`${label}: anotifyctl stderr`, String(res.stderr || res.error || "").slice(0, 500));
		return null;
	}
	let doc = null;
	try {
		doc = JSON.parse(res.stdout);
	} catch (error) {
		H.bad(`${label}: anotifyctl --json 输出可解析`, `${error.message} stdout=${String(res.stdout).slice(0, 300)}`);
		return null;
	}
	H.check(
		`${label}: anotifyctl 返回 outcome 对象`,
		!!doc && typeof doc === "object" && !Array.isArray(doc) && typeof doc.kind === "string",
		String(res.stdout).slice(0, 300),
	);
	return doc;
}

const HELPERS = {
	expectedSummaryText: (doc) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		const kind = String(doc.kind || "");
		const summary = doc.summary && typeof doc.summary === "object" ? doc.summary : {};
		const valueText = doc.rawOutcome ? t(`outcome.value.${String(doc.rawOutcome).toLowerCase()}`) : "";
		const reasonCode = doc.reasonCode || "";
		const reasonLabel = reasonCode ? window.Anotify.codeLabel("taskReason", reasonCode) || reasonCode : "";
		const code = String(summary.kind || "");
		if (code === "value") return valueText || t("outcome.summary.needs_human");
		if (code === "failed" || code === "failed_no_reason") {
			const reason = reasonLabel
				? t("outcome.summary.failed", { reason: reasonLabel })
				: t("outcome.summary.failed_no_reason");
			return valueText ? `${valueText} \u00b7 ${reason}` : reason;
		}
		if (code === "success_artifacts") {
			return t("outcome.summary.success_artifacts", { n: String((doc.artifacts || []).length) });
		}
		if (code === "success") {
			if (valueText) return valueText;
			const n = (doc.artifacts || []).length;
			return n
				? t("outcome.summary.success_artifacts", { n: String(n) })
				: t("outcome.summary.success");
		}
		if (code === "running" || code === "running_plain") {
			if (code === "running_plain" || doc.attempt == null || doc.maxAttempts == null) {
				return t("outcome.summary.running_plain");
			}
			return t("outcome.summary.running", { a: String(doc.attempt), m: String(doc.maxAttempts) });
		}
		if (code === "pending" || code === "pending_plain") {
			if (code === "pending_plain") return t("outcome.summary.pending_plain");
			const raw = summary.reason || doc.waitingReason || "";
			const reason = raw ? window.Anotify.codeLabel("waitingReason", raw) || raw : "";
			return reason
				? t("outcome.summary.pending", { reason })
				: t("outcome.summary.pending_plain");
		}
		if (code === "stopped") {
			const raw = summary.phase || doc.phase || "";
			const phase = raw ? window.Anotify.codeLabel("phase", raw) || raw : "";
			return t("outcome.summary.stopped", { phase });
		}
		if (code === "pruned" || code === "pruned_no_reason") {
			if (code === "pruned_no_reason") return t("outcome.summary.pruned_no_reason");
			const raw = summary.reason || (doc.prunedItems && doc.prunedItems[0] && doc.prunedItems[0].code) || "";
			const reason = raw ? window.Anotify.pruneReason(raw) || raw : "";
			return reason
				? t("outcome.summary.pruned", { reason })
				: t("outcome.summary.pruned_no_reason");
		}
		if (code === "multi") {
			const n = String(doc.rootCount || summary.rootCount || (doc.roots || []).length);
			const parts = (summary.parts || [])
				.map((part) => t("outcome.multi_part", { kind: t(`outcome.kind.${part.kind}`), n: String(part.count) }))
				.join(" \u00b7 ");
			return t("outcome.summary.multi", { n, parts });
		}
		if (kind === "unknown") return t("outcome.summary.unknown");
		return t("outcome.summary.unknown");
	},
	expectedFacts: (doc) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		const facts = {};
		if (doc.source || doc.eventType) facts.trigger = [doc.source, doc.eventType].filter(Boolean).join(" \u00b7 ");
		if (doc.attempt != null) {
			facts.attempts = doc.maxAttempts != null ? `${doc.attempt}/${doc.maxAttempts}` : String(doc.attempt);
		}
		if (doc.durationMs != null && doc.kind !== "running") {
			if (doc.durationMs < 1000) {
				facts.duration = t("outcome.duration_ms", { n: String(Math.round(doc.durationMs)) });
			} else {
				const seconds = Math.round(doc.durationMs / 100) / 10;
				facts.duration = t("outcome.duration_s", { n: String(seconds) });
			}
		}
		if (doc.traceUID) facts.traceId = doc.traceUID;
		if (doc.prunedCount > 0) {
			const reasons = (doc.prunedItems || [])
				.map((item) => (item.code ? window.Anotify.pruneReason(item.code) || item.code : ""))
				.filter(Boolean)
				.join(" \u00b7 ");
			facts.pruned = `${doc.prunedCount}${reasons ? ` \u00b7 ${reasons}` : ""}`;
		}
		if (doc.rawOutcome) facts.outcome = doc.rawOutcome;
		if (doc.phase) {
			const phase = window.Anotify.codeLabel("phase", doc.phase) || doc.phase;
			const reasonLabel = doc.reasonCode ? window.Anotify.codeLabel("taskReason", doc.reasonCode) : "";
			const reason = reasonLabel && doc.reasonCode && doc.reasonCode !== doc.rawOutcome ? ` \u00b7 ${reasonLabel}` : "";
			facts.taskPhase = phase + reason;
		}
		if (doc.eventsCount > 0 && doc.kind === "unknown") facts.events = String(doc.eventsCount);
		if (doc.counts && doc.counts.total > 0) {
			const c = doc.counts;
			facts.taskCounts = t("outcome.task_counts", {
				total: String(c.total),
				succeeded: String(c.succeeded),
				failed: String(c.failed),
				running: String(c.running),
				pending: String(c.pending),
			});
		}
		return facts;
	},
	expectedLinks: (doc) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		return (doc.links || []).map((link) => {
			let text = link.url;
			if (link.kind === "pr") {
				const match = /\/pull\/(\d+)/.exec(link.url);
				text = t("outcome.link_pr", { n: match ? match[1] : link.number || "" });
			} else if (link.kind === "issue") {
				const match = /\/issues\/(\d+)/.exec(link.url);
				text = t("outcome.link_issue", { n: match ? match[1] : link.number || "" });
			}
			return { kind: link.kind, href: link.url, text };
		});
	},
	expectedActions: (doc, primaryPhase) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		const ns = encodeURIComponent(doc.namespace || "default");
		const traceId = encodeURIComponent(doc.traceUID || "");
		const taskLink = (id) =>
			`task.html?namespace=${ns}&id=${encodeURIComponent(id)}&from=trace&name=${traceId}`;
		const actions = [];
		const primaryId = doc.primaryTaskId || "";
		if (primaryId) {
			actions.push({
				action: "logs",
				text: t("trace.task_actions.logs"),
				href: `${taskLink(primaryId)}#task-logs`,
			});
		}
		if (primaryId && primaryPhase === "failed") {
			actions.push({ action: "rerun", text: t("trace.task_actions.rerun"), href: null });
		}
		if (primaryId) {
			actions.push({
				action: "capability",
				text: t("trace.task_actions.capability"),
				href: `capability.html?namespace=${ns}&name=${encodeURIComponent(doc.capability || "")}`,
			});
			actions.push({ action: "task", text: t("outcome.action.task"), href: taskLink(primaryId) });
		}
		if (doc.prunedCount > 0) {
			actions.push({ action: "pruned", text: t("outcome.action.pruned"), href: "#trace-pruned" });
		}
		if (doc.source && doc.namespace) {
			actions.push({
				action: "source",
				text: t("outcome.action.source"),
				href: `source-detail.html?namespace=${ns}&name=${encodeURIComponent(doc.source)}`,
			});
		}
		return actions;
	},
	expectedAttention: (doc) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		const ns = encodeURIComponent(doc.namespace || "default");
		const traceId = encodeURIComponent(doc.traceUID || "");
		return (doc.attention || []).map((item) => ({
			task: item.taskId,
			kind: item.kind,
			label: t(`outcome.kind.${item.kind}`),
			jump: item.taskId,
			jumpHref: `#trace-task-${encodeURIComponent(item.taskId)}`,
			taskHref: `task.html?namespace=${ns}&id=${encodeURIComponent(item.taskId)}&from=trace&name=${traceId}`,
			capability: item.capability,
		}));
	},
	expectedRoots: (doc) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		const ns = encodeURIComponent(doc.namespace || "default");
		const traceId = encodeURIComponent(doc.traceUID || "");
		return (doc.roots || []).map((root) => {
			const rootId = root.rootTaskId || root.taskId || "";
			let summaryText = "";
			const s = root.summary || {};
			const valueText = root.rawOutcome ? t(`outcome.value.${String(root.rawOutcome).toLowerCase()}`) : "";
			const reasonLabel = root.reasonCode
				? window.Anotify.codeLabel("taskReason", root.reasonCode) || root.reasonCode
				: "";
			const code = String(s.kind || "");
			if (code === "value") summaryText = valueText || t("outcome.summary.needs_human");
			else if (code === "failed" || code === "failed_no_reason") {
				const reason = reasonLabel
					? t("outcome.summary.failed", { reason: reasonLabel })
					: t("outcome.summary.failed_no_reason");
				summaryText = valueText ? `${valueText} \u00b7 ${reason}` : reason;
			} else if (code === "success_artifacts") {
				summaryText = t("outcome.summary.success_artifacts", { n: String((root.artifacts || []).length) });
			} else if (code === "success") {
				summaryText = valueText || t("outcome.summary.success");
			} else {
				summaryText = root.summary && root.summary.text ? root.summary.text : "";
			}
			return {
				root: rootId,
				kind: root.kind,
				kindLabel: t(`outcome.kind.${root.kind}`),
				href: `task.html?namespace=${ns}&id=${encodeURIComponent(rootId)}&from=trace&name=${traceId}`,
				capability: root.rootTaskCapability || root.capability || "",
				summary: summaryText,
				detail: root.detail || "",
			};
		});
	},
	expectedTaskRows: (tasks) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		return tasks.map((tk) => ({
			id: tk.id,
			phase: tk.phase,
			phaseText: window.Anotify.codeLabel("phase", tk.phase) || "\u2014",
			waitingReason: tk.waitingReason || null,
			parent: tk.parent || "",
			reason: tk.resultJson && tk.resultJson.reason
				? window.Anotify.codeLabel("taskReason", tk.resultJson.reason) || tk.resultJson.reason
				: null,
		}));
	},
	expectedTaskFacts: (doc, task) => {
		const facts = {};
		facts.attempt = doc.maxAttempts != null ? `${doc.attempt}/${doc.maxAttempts}` : String(doc.attempt);
		if (task.waitingReason) {
			const label = window.Anotify.codeLabel("waitingReason", task.waitingReason);
			const text = label && label !== task.waitingReason ? `${label} \u00b7 ${task.waitingReason}` : task.waitingReason;
			facts.waitingReason = text;
		}
		if (task.parent) facts.parentTaskId = task.parent;
		return facts;
	},
	expectedTaskConclusion: (doc) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		const kind = String(doc.kind || "");
		const handoff = kind === "needs_human";
		const reasonCode = doc.reasonCode || "";
		const reasonLabel = reasonCode ? window.Anotify.codeLabel("taskReason", reasonCode) || reasonCode : "";
		const valueText = doc.rawOutcome ? t(`outcome.value.${String(doc.rawOutcome).toLowerCase()}`) : "";
		const title = handoff
			? t("task.v4.conclusion_handoff_reason", { reason: valueText || t("outcome.summary.needs_human") })
			: reasonLabel && reasonLabel !== reasonCode
				? t("task.v4.conclusion_failed_reason", { reason: reasonLabel })
				: t("task.v4.conclusion_failed");
		const hint = handoff ? t("task.v4.conclusion_handoff_hint") : null;
		const findingsLabel = t("task.v4.evidence_findings_label");
		const evidence = (doc.links || []).map((link) => {
			const pr = link.kind === "pr" ? /\/pull\/(\d+)/.exec(link.url) : null;
			const issue = link.kind === "issue" ? /\/issues\/(\d+)/.exec(link.url) : null;
			const text = pr
				? t("task.v4.evidence_pr") + (pr[1] ? ` #${pr[1]}` : "")
				: issue
					? t("task.v4.evidence_issue") + (issue[1] ? ` #${issue[1]}` : "")
					: t("task.v4.evidence_link");
			return { kind: link.kind, href: link.url, text };
		});
		if (doc.traceUID) {
			evidence.push({
				kind: "trace",
				href: `trace.html?namespace=${encodeURIComponent(doc.namespace || "default")}&traceId=${encodeURIComponent(doc.traceUID)}`,
				text: t("events.v4.trace"),
			});
		}
		return {
			handoff,
			title,
			hint,
			findingsLabel,
			findings: doc.findings ? `${findingsLabel} ${doc.findings}` : null,
			evidence,
			rawAttr: handoff ? doc.rawOutcome || kind : null,
			role: handoff ? "status" : "alert",
		};
	},
};

const helperSource = { value: "" };

function callHelper(page, name, payload, args = []) {
	return page.evaluate(
		({ source, fn, payload, args }) => {
			const helpers = (0, eval)(`(${source})`);
			return helpers[fn](payload, ...args);
		},
		{ source: helperSource.value, fn: name, payload, args },
	);
}

async function readTraceDom(page) {
	return page.evaluate(() => {
		const txt = (el) => (el ? (el.textContent || "").trim() : null);
		const box = document.getElementById("trace-outcome");
		const rawSection = (id) => {
			const el = document.getElementById(id);
			if (!el) return { present: false, raw: null };
			const raw = el.querySelector("[data-raw-content]");
			return { present: true, raw: txt(raw || el) };
		};
		const facts = {};
		for (const el of document.querySelectorAll("#trace-outcome-facts [data-field]")) {
			const dd = el.querySelector("dd");
			facts[el.getAttribute("data-field")] = txt(dd || el);
		}
		const links = [...document.querySelectorAll("#trace-outcome-links a[data-outcome-link]")].map((a) => ({
			kind: a.getAttribute("data-outcome-link"),
			href: a.getAttribute("href"),
			text: txt(a),
		}));
		const artifacts = [...document.querySelectorAll("#trace-outcome-artifacts a[data-outcome-artifact]")].map((a) => ({
			token: a.getAttribute("data-outcome-artifact"),
			href: a.getAttribute("href"),
			text: txt(a),
		}));
		const attention = [...document.querySelectorAll("#trace-outcome-attention [data-outcome-task]")].map((row) => {
			const jump = row.querySelector("[data-outcome-jump]");
			const taskLink = row.querySelector("[data-outcome-task-link]");
			return {
				task: row.getAttribute("data-outcome-task"),
				kind: row.getAttribute("data-outcome-task-kind"),
				jump: jump ? jump.getAttribute("data-outcome-jump") : null,
				jumpHref: jump ? jump.getAttribute("href") : null,
				taskHref: taskLink ? taskLink.getAttribute("href") : null,
				text: txt(row),
			};
		});
		const roots = [...document.querySelectorAll("#trace-outcome-roots [data-outcome-root]")].map((row) => {
			const a = row.querySelector("a[href]");
			return {
				root: row.getAttribute("data-outcome-root"),
				kind: row.getAttribute("data-outcome-kind"),
				href: a ? a.getAttribute("href") : null,
				text: txt(row),
			};
		});
		const actions = [...document.querySelectorAll("#trace-outcome-actions [data-outcome-action]")].map((el) => ({
			action: el.getAttribute("data-outcome-action"),
			text: txt(el),
			href: el.getAttribute("href"),
		}));
		const taskRows = [...document.querySelectorAll("#trace-tasks [data-task]")].map((row) => {
			const phase = row.querySelector("[data-phase]");
			const waiting = row.querySelector('[data-field="waitingReason"]');
			const reason = row.querySelector('[data-field="taskReason"]');
			return {
				id: row.getAttribute("data-task"),
				phase: phase ? phase.getAttribute("data-phase") : null,
				phaseText: txt(phase),
				waitingReason: waiting ? waiting.getAttribute("title") : null,
				parent: row.getAttribute("data-parent") || "",
				reason: txt(reason),
			};
		});
		return {
			lang: document.documentElement.lang,
			exists: !!box,
			kind: box ? box.getAttribute("data-outcome-kind") : null,
			tone: box ? box.getAttribute("data-outcome-tone") : null,
			badgeKind: document.getElementById("trace-outcome-badge")
				? document.getElementById("trace-outcome-badge").getAttribute("data-outcome-kind")
				: null,
			badgeText: txt(document.getElementById("trace-outcome-badge")),
			summary: txt(document.getElementById("trace-outcome-summary")),
			findings: rawSection("trace-outcome-findings"),
			error: rawSection("trace-outcome-error"),
			result: rawSection("trace-outcome-result"),
			links,
			artifacts,
			attention,
			roots,
			actions,
			facts,
			taskRows,
			prunedText: txt(document.getElementById("trace-pruned")),
			text: txt(box),
		};
	});
}

async function assertTraceDom(page, lang, fixture, cli) {
	const dom = await readTraceDom(page);
	const task = fixture.tasksByTrace.get(cli.traceUID);
	H.eq(`${lang}/${cli.traceUID}: html lang`, dom.lang, lang);
	H.check(`${lang}/${cli.traceUID}: #trace-outcome 已渲染`, dom.exists && dom.kind !== null, JSON.stringify({ exists: dom.exists, kind: dom.kind }));
	H.eq(`${lang}/${cli.traceUID}: kind/tone/badge`, { kind: dom.kind, tone: dom.tone, badgeKind: dom.badgeKind }, {
		kind: cli.kind,
		tone: cli.tone,
		badgeKind: cli.kind,
	});
	const kindLabel = await callHelper(page, "kindLabel", cli.kind);
	H.eq(`${lang}/${cli.traceUID}: 结论文案`, dom.badgeText, kindLabel);
	const summary = await callHelper(page, "expectedSummaryText", cli);
	H.eq(`${lang}/${cli.traceUID}: 摘要文案`, dom.summary, summary);
	H.eq(`${lang}/${cli.traceUID}: findings 区域`, dom.findings, cli.findings ? { present: true, raw: cli.findings } : { present: false, raw: null });
	H.eq(`${lang}/${cli.traceUID}: error 区域`, dom.error, cli.error ? { present: true, raw: cli.error } : { present: false, raw: null });
	const resultVisible = cli.resultSummary && cli.resultSummary !== cli.findings && cli.resultSummary !== cli.error;
	H.eq(
		`${lang}/${cli.traceUID}: 结果摘要区域`,
		dom.result,
		resultVisible ? { present: true, raw: cli.resultSummary } : { present: false, raw: null },
	);
	const expectedLinks = await callHelper(page, "expectedLinks", cli);
	H.eq(`${lang}/${cli.traceUID}: 链接与 CLI 一致`, dom.links, expectedLinks);
	const expectedArtifacts = cli.artifacts.map((a) => ({
		token: a.sha256 || a.path,
		href: a.href,
		text: a.path || a.sha256,
	}));
	H.eq(`${lang}/${cli.traceUID}: 产物与 CLI 一致`, dom.artifacts, expectedArtifacts);
	const expectedAttention = await callHelper(page, "expectedAttention", cli);
	H.eq(`${lang}/${cli.traceUID}: attention 行`, dom.attention.map((a) => ({
		task: a.task,
		kind: a.kind,
		jump: a.jump,
		jumpHref: a.jumpHref,
		taskHref: a.taskHref,
	})), expectedAttention.map((a) => ({
		task: a.task,
		kind: a.kind,
		jump: a.jump,
		jumpHref: a.jumpHref,
		taskHref: a.taskHref,
	})));
	for (const item of expectedAttention) {
		const row = dom.attention.find((a) => a.task === item.task && a.kind === item.kind);
		H.check(
			`${lang}/${cli.traceUID}: attention ${item.task} 渲染标签与能力`,
			!!row && row.text.includes(item.label) && row.text.includes(item.capability),
			row ? row.text : "missing row",
		);
	}
	const expectedRoots = await callHelper(page, "expectedRoots", cli);
	H.eq(`${lang}/${cli.traceUID}: roots 结构`, dom.roots.map((r) => ({ root: r.root, kind: r.kind, href: r.href })), expectedRoots.map((r) => ({
		root: r.root,
		kind: r.kind,
		href: r.href,
	})));
	for (let i = 0; i < expectedRoots.length; i++) {
		const exp = expectedRoots[i];
		const row = dom.roots[i];
		H.check(
			`${lang}/${cli.traceUID}: root ${exp.root} 渲染摘要/能力/详情`,
			!!row &&
				row.text.includes(exp.kindLabel) &&
				row.text.includes(exp.capability) &&
				row.text.includes(exp.summary) &&
				row.text.includes(exp.detail),
			row ? row.text : "missing root",
		);
	}
	const expectedFacts = await callHelper(page, "expectedFacts", cli);
	if (cli.kind === "running") {
		const duration = dom.facts.duration;
		delete dom.facts.duration;
		delete expectedFacts.duration;
		H.check(`${lang}/${cli.traceUID}: running 耗时已渲染且不是原始 key`, !!duration && !duration.includes("outcome."), String(duration));
	}
	H.eq(`${lang}/${cli.traceUID}: 事实区与 CLI 一致`, dom.facts, expectedFacts);
	const primaryTask = task.find((tk) => tk.id === cli.primaryTaskId);
	const expectedActions = await callHelper(page, "expectedActions", cli, [primaryTask ? primaryTask.phase : ""]);
	H.eq(`${lang}/${cli.traceUID}: 动作区与 CLI 一致`, dom.actions, expectedActions);
	if (cli.prunedCount > 0) {
		const details = (cli.prunedItems || []).map((item) => item.detail).filter(Boolean);
		H.check(
			`${lang}/${cli.traceUID}: 剪枝块展示详情`,
			!!dom.prunedText && details.every((d) => dom.prunedText.includes(d)),
			String(dom.prunedText),
		);
	}
	const expectedTaskRows = await callHelper(page, "expectedTaskRows", task, []);
	H.eq(`${lang}/${cli.traceUID}: 任务行状态/父子/原因`, dom.taskRows, expectedTaskRows);
	H.check(
		`${lang}/${cli.traceUID}: 结论卡无原始 key / undefined`,
		!/(?:outcome\.(?:kind|summary|label|value|action)\.|undefined|null)/.test(dom.text || ""),
		dom.text,
	);
}

async function readTaskDom(page) {
	return page.evaluate(() => {
		const txt = (el) => (el ? (el.textContent || "").trim() : null);
		const phase = document.getElementById("task-phase");
		const conclusion = document.getElementById("task-conclusion");
		const pending = document.getElementById("task-pending-diagnosis");
		const facts = {};
		for (const el of document.querySelectorAll("#task-facts dl [data-field]")) {
			const dd = el.querySelector("dd");
			facts[el.getAttribute("data-field")] = txt(dd || el);
		}
		const artifacts = [...document.querySelectorAll('#task-result a[href*="/artifacts/"]')].map((a) => ({
			href: a.getAttribute("href"),
			text: txt(a),
		}));
		const evidence = [...document.querySelectorAll("#task-conclusion [data-evidence]")].map((a) => ({
			kind: a.getAttribute("data-evidence"),
			href: a.getAttribute("href"),
			text: txt(a),
		}));
		const errorReason = document.querySelector('#task-result [data-field="result.error.reason"] dd');
		const traceLink = document.getElementById("msg-trace");
		return {
			lang: document.documentElement.lang,
			phase: phase ? phase.getAttribute("data-phase") : null,
			phaseText: txt(phase),
			conclusion: conclusion
				? {
						className: conclusion.className,
						role: conclusion.getAttribute("role"),
						dataOutcome: conclusion.getAttribute("data-outcome"),
						title: txt(document.getElementById("task-conclusion-title")),
						findings: txt(document.getElementById("task-conclusion-findings")),
						text: txt(conclusion),
						evidence,
					}
				: null,
			pending: pending
				? { title: txt(document.getElementById("task-pending-title")), text: txt(pending) }
				: null,
			facts,
			resultText: txt(document.getElementById("task-result")),
			artifacts,
			errorReason: txt(errorReason),
			traceHref: traceLink ? traceLink.getAttribute("href") : null,
			traceHidden: traceLink ? traceLink.hidden : null,
			title: txt(document.getElementById("msg-title")),
			sub: txt(document.getElementById("msg-sub")),
			errorText: txt(document.getElementById("msg-error")),
		};
	});
}

async function assertTaskDom(page, lang, fixture, task, cli) {
	const dom = await readTaskDom(page);
	H.eq(`${lang}/${task.id}: html lang`, dom.lang, lang);
	H.eq(`${lang}/${task.id}: 页面标题/子标题`, { title: dom.title, sub: dom.sub }, {
		title: `${CAP_NAME}@${fixture.cap.version}`,
		sub: `${NS} \u00b7 ${task.id}`,
	});
	H.eq(`${lang}/${task.id}: phase 徽章`, { phase: dom.phase, text: dom.phaseText }, {
		phase: cli.phase,
		text: await callHelper(page, "phaseLabel", cli.phase),
	});
	H.eq(`${lang}/${task.id}: 链路入口`, { href: dom.traceHref, hidden: dom.traceHidden }, {
		href: `trace.html?namespace=${NS}&traceId=${encodeURIComponent(cli.traceUID)}`,
		hidden: false,
	});
	const expectedFacts = await callHelper(page, "expectedTaskFacts", cli, [task]);
	const gotFacts = { attempt: dom.facts.attempt };
	if (task.waitingReason) {
		gotFacts.waitingReason = dom.facts.waitingReason;
		H.check(`${lang}/${task.id}: 下次尝试时间已渲染`, !!dom.facts.nextAttemptAt, String(dom.facts.nextAttemptAt));
	} else {
		H.check(`${lang}/${task.id}: 非等待任务无 waitingReason 事实`, !("waitingReason" in dom.facts), JSON.stringify(dom.facts));
		H.check(`${lang}/${task.id}: 非等待任务无 nextAttemptAt 事实`, !("nextAttemptAt" in dom.facts), JSON.stringify(dom.facts));
	}
	if (task.parent) {
		gotFacts.parentTaskId = dom.facts.parentTaskId;
	} else {
		H.check(`${lang}/${task.id}: 无父任务事实`, !("parentTaskId" in dom.facts), JSON.stringify(dom.facts));
	}
	H.eq(`${lang}/${task.id}: 诊断事实（attempt/waiting/parent）`, gotFacts, expectedFacts);
	H.check(
		`${lang}/${task.id}: 结果摘要包含服务端 summary`,
		!!dom.resultText && dom.resultText.includes(cli.resultSummary),
		`${cli.resultSummary} not in ${dom.resultText}`,
	);
	H.check(
		`${lang}/${task.id}: 错误信息渲染`,
		cli.error ? dom.resultText.includes(cli.error) : dom.errorReason === null,
		dom.resultText,
	);
	const expectedArtifacts = [];
	for (const artifact of cli.artifacts) {
		expectedArtifacts.push({
			href: `/v1/namespaces/${NS}/tasks/${task.id}/artifacts/${artifact.sha256}`,
			text: await callHelper(page, "artifactDownloadText", artifact, []),
		});
		H.check(
			`${lang}/${task.id}: 结果包含产物路径与哈希`,
			dom.resultText.includes(artifact.path) && dom.resultText.includes(artifact.sha256),
			`${artifact.path} / ${artifact.sha256}`,
		);
	}
	H.eq(`${lang}/${task.id}: 产物下载链接`, dom.artifacts, expectedArtifacts);
	const expectedReason = cli.reasonCode ? await callHelper(page, "taskReasonLabel", cli.reasonCode) : null;
	H.eq(`${lang}/${task.id}: 结果错误原因`, dom.errorReason, cli.error ? expectedReason : null);
	const shouldConclusion = cli.phase === "failed" || cli.kind === "needs_human";
	if (shouldConclusion) {
		H.check(`${lang}/${task.id}: 失败结论块存在`, !!dom.conclusion, JSON.stringify(dom));
		if (dom.conclusion) {
			const expected = await callHelper(page, "expectedTaskConclusion", cli);
			H.eq(`${lang}/${task.id}: 结论标题/角色/属性`, {
				title: dom.conclusion.title,
				role: dom.conclusion.role,
				dataOutcome: dom.conclusion.dataOutcome,
			}, {
				title: expected.title,
				role: expected.role,
				dataOutcome: expected.rawAttr,
			});
			H.check(
				`${lang}/${task.id}: 结论类名`,
				expected.handoff
					? dom.conclusion.className.includes("is-handoff") && dom.conclusion.className.includes("is-warn")
					: dom.conclusion.className.includes("is-error"),
				dom.conclusion.className,
			);
			if (expected.hint) {
				H.check(`${lang}/${task.id}: 交回人提示文案`, dom.conclusion.text.includes(expected.hint), dom.conclusion.text);
			}
			H.eq(`${lang}/${task.id}: 关键发现文本`, dom.conclusion.findings, expected.findings);
			H.eq(`${lang}/${task.id}: 证据与动作链接`, dom.conclusion.evidence, expected.evidence);
			H.check(
				`${lang}/${task.id}: 结论块无原始 key / undefined`,
				!/(?:task\.v4\.(?:conclusion_|evidence_|outcome\.)|outcome\.(?:kind|summary|value)\.|undefined)/.test(dom.conclusion.text || ""),
				dom.conclusion.text,
			);
		}
	} else {
		H.check(`${lang}/${task.id}: 无失败结论块`, dom.conclusion === null, JSON.stringify(dom.conclusion));
	}
	if (cli.phase === "pending") {
		H.check(`${lang}/${task.id}: 待执行诊断块存在`, !!dom.pending, JSON.stringify(dom.pending));
		if (dom.pending) {
			const expectedPending = await callHelper(page, "expectedPending", cli);
			H.eq(`${lang}/${task.id}: 待执行标题`, dom.pending.title, expectedPending.title);
			H.check(
				`${lang}/${task.id}: 待执行原因文案`,
				dom.pending.text.includes(expectedPending.reason),
				dom.pending.text,
			);
			H.check(
				`${lang}/${task.id}: 待执行块无原始 key / undefined`,
				!/(?:task\.v4\.pending_|outcome\.(?:summary|value)\.|undefined)/.test(dom.pending.text || ""),
				dom.pending.text,
			);
		}
	} else {
		H.check(`${lang}/${task.id}: 无待执行诊断块`, dom.pending === null, JSON.stringify(dom.pending));
	}
}

Object.assign(HELPERS, {
	kindLabel: (kind) => window.Anotify.t(`outcome.kind.${kind}`, {}),
	phaseLabel: (phase) => window.Anotify.codeLabel("phase", phase) || phase,
	artifactDownloadText: () => window.Anotify.t("task.v4.artifact_download", {}),
	taskReasonLabel: (code) => window.Anotify.codeLabel("taskReason", code) || code,
	expectedPending: (doc) => {
		const t = (k, v) => window.Anotify.t(k, v || {});
		const raw = (doc.summary && doc.summary.reason) || "";
		const label = raw ? window.Anotify.codeLabel("waitingReason", raw) || raw : "";
		const reasonText = raw ? (label && label !== raw ? `${label} \u00b7 ${raw}` : raw) : "";
		return {
			title: t("task.v4.pending_waiting_title"),
			reason: `${t("task.v4.pending_reason_label")}${reasonText}`,
		};
	},
});

function encodeHelpersSource() {
	const entries = Object.entries(HELPERS).map(([name, fn]) => `${JSON.stringify(name)}: ${fn.toString()}`);
	return `{${entries.join(",")}}`;
}

function rebuildHelpersSource() {
	helperSource.value = encodeHelpersSource();
}

async function main() {
	H.startTimer();
	console.log(`=== SUITE: ${SUITE}（CLI outcome 与 Web trace/task 同源渲染一致性）===`);
	let server = null;
	let browser = null;
	rebuildHelpersSource();
	try {
		server = await H.startServer({ suiteName: SUITE, rpId: "localhost" });
		const seeded = H.seed(server.dbPath, "outcomeparity");
		const ns = await H.defaultNamespace(server.base, seeded.session);
		const cap = await V.mkCapability(server.base, seeded.session, CAP_NAME, {
			body: V.capabilityBody({ name: CAP_NAME }),
		});
		await V.mkSource(server.base, seeded.session, SOURCE, {
			namespace: NS,
			targets: [{ capability: CAP_NAME }],
		});
		const fx = buildFixtures(cap);
		const expected = buildExpected(fx);
		seedFixture(server.dbPath, ns.id, fx);
		const socketPath = path.join(server.tmp, "anotify.sock");
		H.check("服务端本地 Unix socket 已建立", existsSync(socketPath), socketPath);

		const cliTraces = new Map();
		for (const tr of fx.traceDefs) {
			const label = `CLI trace ${tr.key}`;
			const doc = runCtlOutcome(socketPath, tr.id, label);
			const httpRes = await H.req(server.base, `/v1/namespaces/${NS}/traces/${tr.id}/outcome`, { session: seeded.session });
			H.eq(`${label}: HTTP outcome 200`, httpRes.status, 200);
			if (doc) {
				H.eq(
					`${label}: CLI --json 与 HTTP /outcome 同源一致`,
					JSON.stringify(canonical(doc)),
					JSON.stringify(canonical(httpRes.json)),
				);
				assertOutcome(label, doc, expected.traceExps[tr.key]);
				cliTraces.set(tr.id, doc);
			}
		}
		const cliTasks = new Map();
		for (const tk of fx.taskList) {
			const label = `CLI task ${tk.id}`;
			const doc = runCtlOutcome(socketPath, tk.id, label);
			const httpRes = await H.req(server.base, `/v1/namespaces/${NS}/tasks/${tk.id}/outcome`, { session: seeded.session });
			H.eq(`${label}: HTTP outcome 200`, httpRes.status, 200);
			if (doc) {
				H.eq(
					`${label}: CLI --json 与 HTTP /outcome 同源一致`,
					JSON.stringify(canonical(doc)),
					JSON.stringify(canonical(httpRes.json)),
				);
				assertOutcome(label, doc, expected.taskExps[tk.id.replace("tsk_outcome_", "")]);
				cliTasks.set(tk.id, doc);
			}
		}

		const seenTraceKinds = [...new Set(Array.from(cliTraces.values(), (doc) => doc.kind))].sort();
		H.eq(
			"CLI trace 覆盖全部 9 个 kind",
			seenTraceKinds,
			["failed", "multi", "needs_human", "pending", "pruned", "running", "stopped", "success", "unknown"],
		);
		H.eq("CLI trace 返回条数", cliTraces.size, fx.traceDefs.length);
		H.eq("CLI task 返回条数", cliTasks.size, fx.taskList.length);

		browser = await H.launchBrowser({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });
		const origin = new URL(server.base);
		for (const lang of LANGS) {
			const ctx = await browser.newContext({ locale: LOCALES[lang], timezoneId: "UTC" });
			await H.mockExternalCdn(ctx);
			await ctx.addCookies([
				{
					name: "anotify_session",
					value: seeded.session,
					domain: origin.hostname,
					path: "/",
					httpOnly: true,
					secure: origin.protocol === "https:",
				},
			]);
			const page = await ctx.newPage();
			const pageErrors = [];
			page.on("pageerror", (error) => pageErrors.push(String(error)));
			const prefix = PREFIXES[lang];
			for (const tr of fx.traceDefs) {
				const cli = cliTraces.get(tr.id);
				if (!cli) {
					H.bad(`${lang}/${tr.key}: 缺少真实 CLI outcome，无法做渲染对比`, tr.id);
					continue;
				}
				const before = pageErrors.length;
				const url =
					`${server.base}${prefix}/trace.html?namespace=${encodeURIComponent(NS)}&traceId=${encodeURIComponent(tr.id)}`;
				await page.goto(url, { waitUntil: "load", timeout: 15000 });
				await page.waitForSelector("#trace-content:not([aria-busy])", { timeout: 12000 });
				await page.waitForSelector("#trace-outcome", { timeout: 12000 });
				H.check(
					`${lang}/${tr.key}: 页面加载无 pageerror`,
					pageErrors.length === before,
					pageErrors.slice(before).join(" | "),
				);
				await assertTraceDom(page, lang, fx, cli);
			}
			for (const tk of fx.taskList) {
				const cli = cliTasks.get(tk.id);
				if (!cli) {
					H.bad(`${lang}/${tk.id}: 缺少真实 CLI outcome，无法做渲染对比`, tk.id);
					continue;
				}
				const before = pageErrors.length;
				const url = `${server.base}${prefix}/task.html?namespace=${encodeURIComponent(NS)}&id=${encodeURIComponent(tk.id)}`;
				await page.goto(url, { waitUntil: "load", timeout: 15000 });
				await page.waitForSelector("#msg-title", { timeout: 12000 });
				await page.waitForSelector("#msg-content:not([aria-busy])", { timeout: 12000 });
				H.check(
					`${lang}/${tk.id}: 页面加载无 pageerror`,
					pageErrors.length === before,
					pageErrors.slice(before).join(" | "),
				);
				await assertTaskDom(page, lang, fx, tk, cli);
			}
			await page.close();
			await ctx.close();
		}
	} finally {
		if (browser) await browser.close();
		if (server) server.stop();
	}
	const passed = H.summary(SUITE);
	process.exit(passed ? 0 : 1);
}

main().catch((error) => {
	console.error(error);
	process.exit(1);
});
