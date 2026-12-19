/* Anotify · 共享 UI 片段（侧栏 / 顶栏 / 工具函数） */
(() => {
	function el(tag, attrs, ...children) {
		const node = document.createElement(tag);
		if (attrs) {
			for (const [k, v] of Object.entries(attrs)) {
				if (v == null) continue;
				if (k === "class") node.className = v;
				else if (k === "text") node.textContent = v;
				else if (k.startsWith("on") && typeof v === "function")
					node.addEventListener(k.slice(2).toLowerCase(), v);
				else node.setAttribute(k, v);
			}
		}
		for (const c of children) {
			if (c == null) continue;
			node.append(c.nodeType ? c : document.createTextNode(String(c)));
		}
		return node;
	}

	const PLACEHOLDER = /\{(\w+)\}/g;

	/** vars 里没有的占位符原样保留：词序不同的语言不会因为少一个值就丢内容。 */
	function interpolate(text, vars) {
		const s = text == null ? "" : String(text);
		if (!vars || typeof vars !== "object") return s;
		return s.replace(PLACEHOLDER, (m, name) =>
			Object.hasOwn(vars, name) ? String(vars[name]) : m,
		);
	}

	/**
	 * 第二参按 `typeof` 重载：字符串 = 兜底文案，对象 = 占位符变量（兜底随后顺延到第三参，
	 * `t(key, { n: 3 }, "共 {n} 条")`）。空译文/缺 key 都退到兜底、再退到 key。
	 */
	function t(key, vars, fallback) {
		if (typeof vars === "string") {
			fallback = vars;
			vars = null;
		}
		const dict = window.AnotifyI18n;
		const translated = dict && Object.hasOwn(dict, key) ? dict[key] : "";
		const raw = translated || (fallback !== undefined ? fallback : key);
		return interpolate(raw, vars);
	}

	const CODE_PREFIX = {
		phase: "task.v4.phase.",
		eventReason: "code.event_reason.",
		prune: "prune.",
		cond: "caps.cond.",
		condStatus: "code.cond_status.",
		condReason: "code.cond_reason.",
		itemState: "code.item_state.",
		deployState: "code.deploy_state.",
		sourceHealth: "code.source_health.",
		waitingReason: "task.v4.waiting_reason.",
		reclaimReason: "code.reclaim_reason.",
		taskReason: "code.task_reason.",
		routeReason: "code.route_reason.",
	};
	function codeLabel(kind, code) {
		const raw = code == null ? "" : String(code);
		if (!raw) return raw;
		if (kind === "reclaimReason") return t("code.reclaim_reason." + raw, raw);
		if (kind === "taskReason") return t("code.task_reason." + raw, raw);
		if (kind === "routeReason") return t("code.route_reason." + raw, raw);
		if (kind === "eventReason") {
			const direct = t("code.event_reason." + raw, "");
			return direct || t("code.route_reason." + raw, raw);
		}
		if (kind === "prune") {
			const direct = t("prune." + raw, "");
			return direct || t("code.route_reason." + raw, raw);
		}
		const prefix = CODE_PREFIX[kind];
		return prefix ? t(prefix + raw, raw) : raw;
	}
	function codeTitle(kind, code) {
		const raw = code == null ? "" : String(code);
		const prefix = CODE_PREFIX[kind];
		const dict = window.AnotifyI18n;
		if (!raw || !prefix || !dict) return null;
		if ((kind === "eventReason" || kind === "prune") && !Object.hasOwn(dict, prefix + raw) && Object.hasOwn(dict, "code.route_reason." + raw)) {
			return null;
		}
		return Object.hasOwn(dict, prefix + raw) ? null : "未知状态码：" + raw;
	}
	function pruneReason(reason) {
		return codeLabel("prune", reason);
	}

	const PRUNE_TARGET = {
		no_target: "source",
		event_schema: "source",
		param_schema: "capability",
		param_type: "capability",
		param_missing: "capability",
		capability_disabled: "capability",
		no_match: "capability",
		downstream_missing: "capability",
		max_hops: "trace",
		budget: "trace",
		concurrency_active: "trace",
		router_failed: "task",
		outcome_dropped: "task",
		outcome_error: "task",
		outcome_not_declared: "task",
		no_decision: "task",
		decision_already_taken: "task",
		target_not_declared: "task",
	};

	const LINKIFY_URL_RE = /https?:\/\/[^\s<>\x22\x27\x60。，；：！？、（）【】「」『』《》〈〉“”‘’…]+/gi;

	function trimLinkifyUrl(raw) {
		let url = String(raw || "");
		for (;;) {
			const before = url;
			url = url.replace(/[.,;:!?]+$/g, "").replace(/[。，；：！？、）】」』》〉”’…]+$/g, "");
			for (const [open, close] of [["(", ")"], ["[", "]"], ["{", "}"]]) {
				while (url.endsWith(close)) {
					let opens = 0;
					let closes = 0;
					for (const ch of url) {
						if (ch === open) opens += 1;
						else if (ch === close) closes += 1;
					}
					if (closes <= opens) break;
					url = url.slice(0, -1).replace(/[.,;:!?]+$/g, "").replace(/[。，；：！？、）】」』》〉”’…]+$/g, "");
				}
			}
			if (url === before) break;
		}
		return url;
	}

	function linkifyTokens(text) {
		const raw = text == null ? "" : String(text);
		const tokens = [];
		const re = new RegExp(LINKIFY_URL_RE.source, LINKIFY_URL_RE.flags);
		let last = 0;
		let match;
		while ((match = re.exec(raw))) {
			const url = trimLinkifyUrl(match[0]);
			if (!/^https?:\/\/[^\s/?#]+/i.test(url)) continue;
			const start = match.index;
			const end = start + url.length;
			if (start > last) tokens.push({ type: "text", text: raw.slice(last, start) });
			tokens.push({ type: "link", url });
			last = end;
			re.lastIndex = end;
		}
		if (last < raw.length) tokens.push({ type: "text", text: raw.slice(last) });
		return tokens;
	}

	function linkify(text, opts) {
		const markRaw = !(opts && opts.raw === false);
		return linkifyTokens(text).map((token) => {
			if (token.type === "link") {
				const inner = el("span", markRaw ? { "data-raw-content": "", text: token.url } : { text: token.url });
				return el("a", { href: token.url, target: "_blank", rel: "noopener noreferrer" }, inner);
			}
			return markRaw ? el("span", { "data-raw-content": "", text: token.text }) : document.createTextNode(token.text);
		});
	}

	function stateProjection(kind, state, ctx) {
		if (kind && typeof kind === "object") {
			ctx = state;
			state = kind;
			kind = state.kind || state.stateKind || "";
		}
		const s = state && typeof state === "object" ? state : {};
		const c = ctx && typeof ctx === "object" ? ctx : {};
		const enc = encodeURIComponent;
		const str = (v) => (v == null ? "" : String(v));
		const query = (parts) => parts.filter(Boolean).join("&");
		const taskHref = (ns, id, hash) =>
			id ? "task.html?" + query([ns ? "namespace=" + enc(ns) : "", "id=" + enc(id)]) + (hash || "") : "";
		const traceHref = (ns, uid) =>
			uid ? "trace.html?" + query([ns ? "namespace=" + enc(ns) : "", "traceId=" + enc(uid)]) : "";
		const sourceHref = (ns, name) =>
			name ? "source-detail.html?" + query([ns ? "namespace=" + enc(ns) : "", "name=" + enc(name)]) : "sources.html";
		const capabilityHref = (ns, name) =>
			name ? "capability.html?" + query([ns ? "namespace=" + enc(ns) : "", "name=" + enc(name)]) : "capabilities.html";
		const linkAction = (id, label, href) => ({ id, label, href });
		const replayAction = (eventId, ns) => ({
			id: "replay",
			label: t("events.v4.replay", "重放"),
			replay: true,
			eventId,
			namespace: ns,
		});

		if (kind === "task") {
			const phase = str(s.phase).toLowerCase();
			const taskId = str(s.name || s.id || s.taskId || c.taskId);
			const ns = str(s.namespace || c.namespace);
			const traceUID = str(s.traceUID || c.traceUID);
			const capName = str((s.capability && s.capability.name) || s.capability || c.capability);
			const self = c.taskPage === true || c.self === true;
			const taskLink = (hash) => (self ? hash || "" : taskHref(ns, taskId, hash));
			const capAction = capName
				? linkAction("capability", t("state.action_deploy", "去能力详情查看并部署"), capabilityHref(ns, capName))
				: linkAction("capabilities", t("state.action_capability", "查看能力"), ns ? "capabilities.html?namespace=" + enc(ns) : "capabilities.html");
			if (phase === "failed") {
				const reasonCode = str(
					(s.result && s.result.error && s.result.error.reason) || s.failureReason || s.errorReason || c.failureReason,
				);
				const reasonLabel = reasonCode ? codeLabel("taskReason", reasonCode) : "";
				const logs = taskId
					? linkAction("logs", t("state.action_logs", "看这次日志"), taskLink("#task-logs"))
					: null;
				const rerun = { id: "rerun", label: t("state.action_rerun", "重跑") };
				const actions = [logs, rerun].filter(Boolean);
				return {
					kind,
					conclusion: reasonLabel
						? t("state.failed", { reason: reasonLabel }, "执行失败：{reason}")
						: t("state.failed_no_reason", "执行失败"),
					severity: "error",
					action: logs || actions[0] || null,
					actions,
				};
			}
			if (phase === "pending") {
				const waiting = str(s.waitingReason || c.waitingReason);
				let action = null;
				if (waiting === "retry_backoff") {
					action = taskId
						? linkAction("logs", t("task.v4.pending_next_logs", "查看上一次执行日志"), taskLink("#task-logs"))
						: null;
				} else if (waiting === "waiting_for_slot" || waiting === "no_eligible_node") {
					action = linkAction("nodes", t("task.v4.pending_next_nodes", "查看在线节点"), "nodes.html");
				} else if (waiting === "waiting_for_predecessor" && traceUID && ns) {
					action = linkAction("trace", t("events.v4.trace", "查看链路"), traceHref(ns, traceUID));
				} else if (waiting === "waiting_for_config" && ns) {
					action = linkAction("namespace", t("state.action_config", "去应用配置"), "namespace.html?name=" + enc(ns));
				} else {
					action = capAction;
				}
				return {
					kind,
					conclusion: waiting
						? t("state.pending_waiting", { reason: codeLabel("waitingReason", waiting) }, "待执行：{reason}")
						: t("state.pending", "待执行 · 还没有派发出去"),
					severity: "warn",
					action,
					actions: action ? [action] : [],
				};
			}
			const phaseLabel = phase ? codeLabel("phase", phase) : t("state.unknown", "状态未知");
			const severity = phase === "succeeded" ? "success" : phase === "running" ? "info" : "neutral";
			return { kind, conclusion: phaseLabel, severity, action: null, actions: [] };
		}

		if (kind === "prune") {
			const reason = str(s.reason || s.pruneReason || c.reason);
			const detail = str(s.detail || s.pruneDetail || c.detail);
			const ns = str(s.namespace || c.namespace);
			const traceUID = str(s.traceUID || c.traceUID);
			const rawSource = str(s.source || c.source);
			const sourceName = rawSource === "route" ? "" : rawSource;
			const payload = isObj(s.payload) ? s.payload : isObj(c.payload) ? c.payload : {};
			const capName = str(s.capability || c.capability || payload.to || payload.capability);
			const taskId = str(s.taskId || payload.taskId || c.taskId);
			const eventId = str(s.eventId || s.name || c.eventId);
			const label = reason ? codeLabel("prune", reason) : "—";
			const target = PRUNE_TARGET[reason] || "";
			let primary = null;
			if (target === "source") {
				primary = sourceName
					? linkAction(
						"source",
						t("state.action_edit_source", "去源详情改配置"),
						sourceHref(ns, sourceName),
					)
					: linkAction("sources", t("state.action_source", "查看源"), ns ? "sources.html?namespace=" + enc(ns) : "sources.html");
			} else if (target === "capability") {
				primary = capName
					? linkAction(
						"capability",
						t("state.action_edit_capability", "去能力改参数"),
						capabilityHref(ns, capName),
					)
					: linkAction("capabilities", t("state.action_capability", "查看能力"), ns ? "capabilities.html?namespace=" + enc(ns) : "capabilities.html");
			} else if (target === "trace") {
				primary = traceUID && ns ? linkAction("trace", t("state.action_trace", "查看链路"), traceHref(ns, traceUID)) : null;
			} else if (target === "task") {
				primary = taskId && ns
					? linkAction("task", t("state.action_open_task", "打开受影响任务"), taskHref(ns, taskId))
					: traceUID && ns
						? linkAction("trace", t("state.action_trace", "查看链路"), traceHref(ns, traceUID))
						: null;
			}
			const replayable = s.replayable === true || c.replayable === true;
			const actions = [];
			if (primary) actions.push(primary);
			if (replayable && eventId && ns) actions.push(replayAction(eventId, ns));
			return {
				kind,
				conclusion: t("state.pruned", { reason: label }, "已剪枝：{reason}"),
				severity: "warn",
				detail,
				action: primary || actions[0] || null,
				actions,
			};
		}

		if (kind === "route" || kind === "observation") {
			const eventType = str(s.reason || s.eventType || c.reason);
			const payload = isObj(s.payload) ? s.payload : isObj(c.payload) ? c.payload : {};
			const ns = str(s.namespace || c.namespace);
			const traceUID = str(s.traceUID || c.traceUID);
			const taskId = str(payload.taskId || s.taskId || c.taskId);
			const resumeTasks = Array.isArray(payload.resumeTasks) ? payload.resumeTasks.map(String).filter(Boolean) : [];
			const rerunTaskId = str(payload.rerunTaskId || resumeTasks[0] || "");
			const fallbackTasks = Array.isArray(payload.fallbackTasks)
				? payload.fallbackTasks.map(String).filter(Boolean)
				: [];
			const capName = str(payload.capability || s.capability || c.capability);
			const openTask = (id) =>
				id && ns ? linkAction("task", t("state.action_open_task", "打开受影响任务"), taskHref(ns, id)) : null;
			let conclusion = "";
			let severity = "warn";
			let action = null;
			if (eventType === "task_failed") {
				const failureReason = str(payload.failureReason);
				conclusion = failureReason
					? t("state.route_task_failed", { reason: codeLabel("taskReason", failureReason) }, "任务失败：{reason}")
					: t("code.route_reason.task_failed", "任务失败");
				severity = "error";
				action = openTask(taskId);
			} else if (eventType === "downstream_missing") {
				conclusion = t(
					"state.route_downstream_missing",
					{ capability: capName || "—" },
					"下游能力不存在：{capability}",
				);
				severity = "error";
				action = openTask(taskId) || (capName && ns
					? linkAction("capability", t("state.action_capability", "查看能力"), capabilityHref(ns, capName))
					: null);
			} else if (eventType === "auto_resumed") {
				conclusion = t(
					"state.route_auto_resumed",
					{
						round: payload.round == null ? "—" : String(payload.round),
						maxRounds: payload.maxRounds == null ? "—" : String(payload.maxRounds),
					},
					"已自动续跑（第 {round}/{maxRounds} 轮）",
				);
				severity = "info";
				action = rerunTaskId && ns
					? linkAction(
						"task",
						t("state.action_open_resume_task", "打开续跑任务"),
						taskHref(ns, rerunTaskId),
					)
					: openTask(taskId);
			} else if (eventType === "outcome_dropped") {
				conclusion = t(
					"state.route_outcome_dropped",
					{ outcome: str(payload.outcome) || "—" },
					"结局未派发：{outcome}",
				);
				action = openTask(taskId);
			} else if (eventType === "outcome_not_declared") {
				conclusion = codeLabel("routeReason", "outcome_not_declared");
				severity = "error";
				action = openTask(taskId);
			} else if (eventType === "outcome_error") {
				const failureReason = str(payload.error);
				conclusion = failureReason
					? t("state.route_outcome_error", { reason: failureReason }, "结局派发失败：{reason}")
					: codeLabel("routeReason", "outcome_error");
				severity = "error";
				action = openTask(taskId);
			} else if (eventType === "no_decision") {
				conclusion = t("state.route_no_decision", "任务成功但没有判决结局");
				action = openTask(taskId);
			} else if (eventType === "router_failed") {
				conclusion = t("state.route_router_failed", "任务未成功，结局未执行");
				action = openTask(taskId);
			} else {
				const label = codeLabel("routeReason", eventType) || codeLabel("prune", eventType) || eventType;
				conclusion = t("state.route_observation", { reason: label }, "路由观察：{reason}");
				action = openTask(taskId);
				if (!action && capName && ns) {
					action = linkAction("capability", t("state.action_capability", "查看能力"), capabilityHref(ns, capName));
				}
				if (!action && traceUID && ns) {
					action = linkAction("trace", t("state.action_trace", "查看链路"), traceHref(ns, traceUID));
				}
			}
			const actions = action ? [action] : [];
			const linkedTasks = [];
			if (taskId) linkedTasks.push({ id: taskId, role: "failed" });
			for (const id of fallbackTasks) linkedTasks.push({ id, role: "fallback" });
			for (const id of resumeTasks) linkedTasks.push({ id, role: "resume" });
			if (rerunTaskId && !linkedTasks.some((x) => x.id === rerunTaskId)) {
				linkedTasks.push({ id: rerunTaskId, role: "resume" });
			}
			return { kind: "route", conclusion, severity, action, actions, linkedTasks, payload };
		}

		if (kind === "event") {
			const ev = s;
			if (ev.pruned) {
				const payload = isObj(ev.payload) ? ev.payload : {};
				const involved = isObj(ev.involvedObject) ? ev.involvedObject : {};
				return stateProjection("prune", {
					reason: ev.pruned.reason,
					detail: ev.pruned.detail,
					capability: ev.pruned.capability || payload.to || payload.capability || "",
					source: involved.kind === "Source" && involved.name !== "route" ? involved.name : "",
					namespace: ev.namespace,
					traceUID: ev.traceUID,
					payload,
					eventId: ev.name,
					replayable: ev.replayable,
				});
			}
			const label = codeLabel("eventReason", ev.reason || ev.eventType || "");
			return {
				kind,
				conclusion: label || t("state.unknown", "状态未知"),
				severity: "neutral",
				action: null,
				actions: [],
			};
		}

		const code = str(s.reason || s.code || s.eventType || "");
		const label = code ? codeLabel("routeReason", code) : "";
		return {
			kind,
			conclusion: label || t("state.unknown", "状态未知"),
			severity: str(s.severity) || "neutral",
			action: null,
			actions: [],
		};
	}

	const OUTCOME_HUMAN = new Set([
		"merge_escalate",
		"escalate",
		"stuck",
		"interrupted",
		"not_green",
		"conflict",
	]);
	const OUTCOME_FAILED = new Set(["failure", "invalid"]);
	const OUTCOME_SUCCESS = new Set([
		"approved",
		"clean",
		"valid",
		"covered",
		"closed",
		"noop",
		"released",
	]);
	const OUTCOME_URL_RE =
		/https?:\/\/[^\s"'\x60<>)\]}，。；：！？、（）【】「」『』《》〈〉…”’]+/gi;

	function outcomeKindTone(kind) {
		if (kind === "success") return "success";
		if (kind === "failed") return "error";
		if (kind === "needs_human" || kind === "pruned" || kind === "pending" || kind === "multi") return "warn";
		if (kind === "running") return "info";
		return "neutral";
	}

	function outcomeKindLabel(kind) {
		if (kind === "success") return t("outcome.kind.success", "成功完成");
		if (kind === "needs_human") return t("outcome.kind.needs_human", "需要人接手");
		if (kind === "failed") return t("outcome.kind.failed", "执行失败");
		if (kind === "pruned") return t("outcome.kind.pruned", "已剪枝");
		if (kind === "running") return t("outcome.kind.running", "运行中");
		if (kind === "pending") return t("outcome.kind.pending", "等待中");
		if (kind === "stopped") return t("outcome.kind.stopped", "已终止");
		if (kind === "multi") return t("outcome.kind.multi", "多个结局");
		return t("outcome.kind.unknown", "未识别结局");
	}

	function outcomeValueText(raw) {
		const text = raw == null ? "" : String(raw).trim();
		if (!text) return "";
		return t("outcome.value." + text, "");
	}

	function outcomeText(value) {
		if (value == null) return "";
		if (typeof value === "string") return value.trim();
		if (typeof value === "number" || typeof value === "boolean") return String(value);
		return "";
	}

	function outcomeLongText(value) {
		if (value == null) return "";
		if (typeof value === "string") return value.trim();
		if (typeof value === "number" || typeof value === "boolean") return String(value);
		if (Array.isArray(value)) return value.map(outcomeLongText).filter(Boolean).join("; ");
		if (isObj(value)) {
			try {
				return JSON.stringify(value);
			} catch (e) {
				return "";
			}
		}
		return "";
	}

	function outcomeUrlsIn(text, out) {
		if (!text) return;
		const raw = String(text);
		OUTCOME_URL_RE.lastIndex = 0;
		let m;
		while ((m = OUTCOME_URL_RE.exec(raw))) {
			const url = m[0].replace(/[.,;:!?)\]}\x22\x27。，；：！？…”’]+$/g, "");
			if (url) out.add(url);
		}
	}

	function outcomeFailedSummary(valueText, reasonLabel) {
		const reason = reasonLabel
			? t("outcome.summary.failed", { reason: reasonLabel }, "执行失败：{reason}")
			: t("outcome.summary.failed_no_reason", "执行失败");
		return valueText ? valueText + " · " + reason : reason;
	}

	function outcomeCollectUrls(value, out, depth) {
		if (depth > 6 || value == null) return;
		if (typeof value === "string") {
			outcomeUrlsIn(value, out);
			return;
		}
		if (typeof value !== "object") return;
		if (Array.isArray(value)) {
			for (const item of value) outcomeCollectUrls(item, out, depth + 1);
			return;
		}
		for (const item of Object.values(value)) outcomeCollectUrls(item, out, depth + 1);
	}

	function outcomeLinkText(url, kind) {
		const m = /\/(?:pull|issues)\/(\d+)/.exec(url);
		if (kind === "pr" && m) return t("outcome.link_pr", { n: m[1] }, "PR #{n}");
		if (kind === "issue" && m) return t("outcome.link_issue", { n: m[1] }, "Issue #{n}");
		return url;
	}

	function outcomeDurationMs(facts) {
		let start = Infinity;
		let end = -Infinity;
		let active = false;
		for (const f of facts) {
			const s = Date.parse(f.startedAt || "");
			if (Number.isFinite(s) && s < start) start = s;
			const e = Date.parse(f.finishedAt || "");
			if (Number.isFinite(e) && e > end) end = e;
			if (!f.finishedAt && (f.phase === "running" || f.phase === "pending")) active = true;
		}
		if (!Number.isFinite(start)) return null;
		if (active) end = Math.max(end, Date.now());
		if (!Number.isFinite(end) || end < start) return null;
		return end - start;
	}

	function outcomeTaskFacts(input, opts) {
		const o = isObj(opts) ? opts : {};
		const r = isObj(input) ? input : {};
		const isResource = isObj(r.metadata) || isObj(r.spec) || isObj(r.status);
		const task = isResource ? modelTask(r) : r;
		const capRaw = task.capability;
		let capability = "";
		if (typeof capRaw === "string") capability = capRaw;
		else if (isObj(capRaw) && capRaw.name != null) capability = String(capRaw.name);
		const params = isObj(task.params) ? task.params : {};
		const resultRaw = isObj(task.result) ? task.result : {};
		const errorRaw = isObj(resultRaw.error) ? resultRaw.error : null;
		const artifactsRaw = Array.isArray(resultRaw.artifacts) ? resultRaw.artifacts : [];
		const attemptsRaw = Array.isArray(task.attempts) ? task.attempts : [];
		const artifacts = artifactsRaw
			.filter(isObj)
			.map((a) => ({
				path: a.path == null ? "" : String(a.path),
				sha256: a.sha256 == null ? "" : String(a.sha256),
			}))
			.filter((a) => a.path || a.sha256);
		const attemptVal = Number(task.attempt);
		const attemptIndexVal = Number(task.attemptIndex);
		const maxVal = Number(task.maxAttempts);
		let attempt = null;
		if (Number.isFinite(attemptVal) && attemptVal > 0) attempt = attemptVal;
		else if (Number.isFinite(attemptIndexVal) && attemptIndexVal > 0) attempt = attemptIndexVal;
		else if (attemptsRaw.length > 0) attempt = attemptsRaw.length;
		const maxAttempts = Number.isFinite(maxVal) && maxVal > 0 ? maxVal : null;
		return {
			name: outcomeText(task.name),
			namespace: outcomeText(task.namespace != null ? task.namespace : o.namespace),
			capability,
			phase: outcomeText(task.phase).toLowerCase(),
			params,
			outcomeValue: outcomeText(isObj(params) ? params.outcome : ""),
			findings: isObj(params) ? outcomeLongText(params.findings) : "",
			resultSummary: outcomeLongText(resultRaw.summary),
			errorReason: errorRaw && errorRaw.reason != null ? String(errorRaw.reason) : "",
			errorMessage: errorRaw ? outcomeLongText(errorRaw.message) : "",
			artifacts,
			attempt,
			maxAttempts,
			waitingReason: outcomeText(task.waitingReason),
			startedAt: task.startedAt != null ? task.startedAt : null,
			finishedAt: task.finishedAt != null ? task.finishedAt : null,
			parentTaskId: outcomeText(task.parentTaskId),
			traceUID: outcomeText(task.traceUID != null ? task.traceUID : o.traceUID),
		};
	}

	function outcomeFromFacts(f, opts) {
		const urls = new Set();
		outcomeCollectUrls(f.params, urls, 0);
		outcomeUrlsIn(f.findings, urls);
		outcomeUrlsIn(f.resultSummary, urls);
		outcomeUrlsIn(f.errorMessage, urls);
		const params = isObj(f.params) ? f.params : {};
		const repo = outcomeText(params.repo).trim();
		if (/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(repo)) {
			for (const [kind, raw] of [
				["pull", params.pr],
				["issues", params.issue],
			]) {
				if (raw == null) continue;
				const match = /^#?(\d+)$/.exec(String(raw).trim());
				if (!match) continue;
				urls.add("https://github.com/" + repo + "/" + kind + "/" + match[1]);
			}
		}
		const links = [];
		for (const url of urls) {
			const kind = /\/pull\/\d+/.test(url) ? "pr" : /\/issues\/\d+/.test(url) ? "issue" : "link";
			links.push({ url, kind, text: outcomeLinkText(url, kind) });
		}
		const artifacts = f.artifacts.map((a) => ({
			path: a.path,
			sha256: a.sha256,
			taskId: f.name,
			namespace: f.namespace,
			href:
				f.namespace && f.name && a.sha256
					? "/v1/namespaces/" +
						encodeURIComponent(f.namespace) +
						"/tasks/" +
						encodeURIComponent(f.name) +
						"/artifacts/" +
						encodeURIComponent(a.sha256)
					: "",
		}));
		const reasonLabel = f.errorReason ? codeLabel("taskReason", f.errorReason) : "";
		const value = f.outcomeValue;
		const valueText = outcomeValueText(value);
		let kind = "unknown";
		let summary = "";
		if (f.phase === "pending") {
			kind = "pending";
			const waiting = f.waitingReason ? codeLabel("waitingReason", f.waitingReason) : "";
			summary = f.waitingReason
				? t("outcome.summary.pending", { reason: waiting }, "等待中：{reason}")
				: t("outcome.summary.pending_plain", "等待执行");
		} else if (f.phase === "running") {
			kind = "running";
			summary =
				f.attempt != null && f.maxAttempts != null
					? t(
							"outcome.summary.running",
							{ a: String(f.attempt), m: String(f.maxAttempts) },
							"正在执行（第 {a}/{m} 次尝试）",
						)
					: t("outcome.summary.running_plain", "正在执行");
		} else if (f.phase === "cancelled" || f.phase === "abandoned") {
			kind = "stopped";
			summary = t(
				"outcome.summary.stopped",
				{ phase: codeLabel("phase", f.phase) },
				"已终止：{phase}",
			);
		} else if (value) {
			if (OUTCOME_HUMAN.has(value)) {
				kind = "needs_human";
				summary = valueText || t("outcome.summary.needs_human", "已交回人处理");
			} else if (OUTCOME_FAILED.has(value)) {
				kind = "failed";
				summary = outcomeFailedSummary(valueText, reasonLabel);
			} else if (OUTCOME_SUCCESS.has(value)) {
				if (f.phase === "failed") {
					kind = "failed";
					summary = outcomeFailedSummary(valueText, reasonLabel);
				} else {
					kind = "success";
					summary =
						valueText ||
						(artifacts.length
							? t(
									"outcome.summary.success_artifacts",
									{ n: String(artifacts.length) },
									"已成功完成，生成 {n} 个产物",
								)
							: t("outcome.summary.success", "已成功完成"));
				}
			} else {
				kind = "unknown";
				summary = t("outcome.summary.unknown", "无法从现有事实判断这次运行的结局");
			}
		} else if (f.phase === "succeeded") {
			kind = "success";
			summary = artifacts.length
				? t(
						"outcome.summary.success_artifacts",
						{ n: String(artifacts.length) },
						"已成功完成，生成 {n} 个产物",
					)
				: t("outcome.summary.success", "已成功完成");
		} else if (f.phase === "failed") {
			kind = "failed";
			summary = outcomeFailedSummary("", reasonLabel);
		} else {
			kind = "unknown";
			summary = t("outcome.summary.unknown", "无法从现有事实判断这次运行的结局");
		}
		const findings = f.findings;
		const error = f.errorMessage;
		const resultSummary = f.resultSummary;
		const counts = {
			total: 1,
			succeeded: f.phase === "succeeded" ? 1 : 0,
			failed: f.phase === "failed" ? 1 : 0,
			running: f.phase === "running" ? 1 : 0,
			pending: f.phase === "pending" ? 1 : 0,
			stopped: f.phase === "cancelled" || f.phase === "abandoned" ? 1 : 0,
		};
		return {
			kind,
			tone: outcomeKindTone(kind),
			label: outcomeKindLabel(kind),
			summary,
			detail: findings || error || resultSummary || "",
			findings,
			error,
			resultSummary,
			rawOutcome: value,
			valueText,
			reasonCode: f.errorReason,
			reasonLabel,
			links,
			artifacts,
			artifactsCount: artifacts.length,
			prunedCount: 0,
			prunedReasons: [],
			prunedItems: [],
			taskId: f.name,
			namespace: f.namespace,
			capability: f.capability,
			phase: f.phase,
			rawPhase: f.phase,
			traceUID: f.traceUID,
			attempt: f.attempt,
			maxAttempts: f.maxAttempts,
			durationMs: outcomeDurationMs([f]),
			counts,
			eventsCount: 0,
			source: "",
			eventType: "",
			origin: "",
			attention: [],
			roots: [],
			rootCount: 1,
			needsHuman: kind === "needs_human",
			unknown: kind === "unknown",
			primaryTaskId: f.name,
			isTaskOutcome: true,
		};
	}

	function outcomeAggregate(entries, opts) {
		const o = isObj(opts) ? opts : {};
		const list = entries.map((e) => e.o);
		const facts = entries.map((e) => e.f);
		const pick = (kind) => list.find((x) => x.kind === kind) || null;
		const primary =
			pick("needs_human") ||
			pick("failed") ||
			pick("running") ||
			pick("pending") ||
			pick("unknown") ||
			pick("stopped") ||
			list[0];
		let kind = primary.kind;
		let summary = primary.summary;
		if (kind === "success" && !(primary.rawOutcome && OUTCOME_SUCCESS.has(primary.rawOutcome))) {
			let artifactCount = 0;
			for (const x of list) artifactCount += x.artifactsCount;
			summary = artifactCount
				? t(
						"outcome.summary.success_artifacts",
						{ n: String(artifactCount) },
						"已成功完成，生成 {n} 个产物",
					)
				: t("outcome.summary.success", "已成功完成");
		}
		const counts = { total: list.length, succeeded: 0, failed: 0, running: 0, pending: 0, stopped: 0 };
		for (const c of list) {
			counts.succeeded += c.counts.succeeded;
			counts.failed += c.counts.failed;
			counts.running += c.counts.running;
			counts.pending += c.counts.pending;
			counts.stopped += c.counts.stopped;
		}
		const links = [];
		const seenLinks = new Set();
		const artifacts = [];
		const seenArtifacts = new Set();
		for (const x of list) {
			for (const link of x.links) {
				if (seenLinks.has(link.url)) continue;
				seenLinks.add(link.url);
				links.push(link);
			}
			for (const a of x.artifacts) {
				const key = (a.namespace || "") + "/" + (a.taskId || "") + "/" + a.sha256 + "/" + a.path;
				if (seenArtifacts.has(key)) continue;
				seenArtifacts.add(key);
				artifacts.push(a);
			}
		}
		const firstText = (key) => {
			for (const x of [primary, ...list]) if (x[key]) return x[key];
			return "";
		};
		const findings = firstText("findings");
		const error = firstText("error");
		const resultSummary = firstText("resultSummary");
		const reasonCode = primary.reasonCode || firstText("reasonCode");
		const reasonLabel = primary.reasonLabel || firstText("reasonLabel");
		const attention = [];
		for (const wanted of ["needs_human", "failed", "unknown"]) {
			for (const x of list) {
				if (x.kind !== wanted) continue;
				attention.push({
					taskId: x.taskId,
					namespace: x.namespace,
					capability: x.capability,
					phase: x.phase,
					kind: x.kind,
					label: x.label,
					summary: x.summary,
					tone: x.tone,
					reasonCode: x.reasonCode,
					reasonLabel: x.reasonLabel,
					rawOutcome: x.rawOutcome,
				});
			}
		}
		let attempt = primary.attempt;
		let maxAttempts = primary.maxAttempts;
		if (attempt == null) {
			const withAttempt = list.filter((x) => x.attempt != null);
			if (withAttempt.length) {
				attempt = Math.max(...withAttempt.map((x) => x.attempt));
				const maxes = list.map((x) => x.maxAttempts).filter((v) => v != null);
				maxAttempts = maxes.length ? Math.max(...maxes) : null;
			}
		}
		const taskId = primary.taskId;
		const namespace = primary.namespace || firstText("namespace");
		const traceUID =
			o.traceUID != null && o.traceUID !== "" ? String(o.traceUID) : firstText("traceUID") || "";
		return {
			kind,
			tone: outcomeKindTone(kind),
			label: outcomeKindLabel(kind),
			summary,
			detail: findings || error || resultSummary || "",
			findings,
			error,
			resultSummary,
			rawOutcome: primary.rawOutcome,
			valueText: primary.valueText,
			reasonCode,
			reasonLabel,
			links,
			artifacts,
			artifactsCount: artifacts.length,
			prunedCount: 0,
			prunedReasons: [],
			prunedItems: [],
			taskId,
			namespace,
			capability: primary.capability,
			phase: primary.phase,
			rawPhase: primary.phase,
			traceUID,
			attempt,
			maxAttempts,
			durationMs: outcomeDurationMs(facts),
			counts,
			eventsCount: 0,
			source: "",
			eventType: "",
			origin: "",
			attention,
			roots: [],
			rootCount: 1,
			needsHuman: kind === "needs_human",
			unknown: kind === "unknown",
			primaryTaskId: taskId,
			isTaskOutcome: false,
		};
	}

	function outcomePruneItem(fact) {
		const f = isObj(fact) ? fact : {};
		const isEvent = isObj(f.metadata) || isObj(f.spec) || isObj(f.status);
		if (isEvent) {
			const ev = modelEvent(f);
			const pruned = isObj(ev.pruned) ? ev.pruned : {};
			const payload = isObj(ev.payload) ? ev.payload : {};
			const inv = isObj(ev.involvedObject) ? ev.involvedObject : {};
			return {
				code: outcomeText(pruned.reason || ev.eventType || ev.reason),
				detail: outcomeLongText(pruned.detail),
				target: outcomeText(
					pruned.capability || payload.to || payload.capability || (inv.kind === "Task" ? inv.name : ""),
				),
			};
		}
		return {
			code: outcomeText(f.reason || f.code),
			detail: outcomeLongText(f.detail || f.message || ""),
			target: outcomeText(f.to || ""),
		};
	}

	function outcomePrunedItems(doc) {
		const list = Array.isArray(doc.pruned) ? doc.pruned : [];
		const out = [];
		for (const fact of list) {
			const item = outcomePruneItem(fact);
			if (item.code || item.detail) out.push(item);
		}
		if (out.length) return out;
		const events = Array.isArray(doc.events) ? doc.events : [];
		for (const raw of events) {
			const ev = modelEvent(raw);
			if (!isObj(ev.pruned) && outcomeText(ev.reason) !== "Pruned") continue;
			const item = outcomePruneItem(raw);
			if (item.code || item.detail) out.push(item);
		}
		return out;
	}

	function outcomeTriggerFrom(events) {
		const list = Array.isArray(events) ? events : [];
		for (const raw of list) {
			const ev = modelEvent(raw);
			const inv = isObj(ev.involvedObject) ? ev.involvedObject : {};
			if (inv.kind !== "Source" || !inv.name || inv.name === "route") continue;
			return {
				source: String(inv.name),
				eventType: outcomeText(ev.eventType || ev.reason || ""),
				origin: outcomeText(ev.origin || ""),
			};
		}
		return { source: "", eventType: "", origin: "" };
	}

	function outcomeFromTrace(doc, opts) {
		const o = isObj(opts) ? opts : {};
		const rawTasks = Array.isArray(doc.tasks) ? doc.tasks : [];
		const facts = rawTasks.map((t) => outcomeTaskFacts(t, o));
		const prunedItems = outcomePrunedItems(doc);
		const trigger = outcomeTriggerFrom(doc.events);
		const eventsCount = Array.isArray(doc.events) ? doc.events.length : 0;
		let traceUID = o.traceUID != null ? String(o.traceUID) : "";
		if (!traceUID) {
			for (const f of facts) {
				if (f.traceUID) {
					traceUID = f.traceUID;
					break;
				}
			}
		}
		let namespace = o.namespace != null ? String(o.namespace) : "";
		if (!namespace) {
			for (const f of facts) {
				if (f.namespace) {
					namespace = f.namespace;
					break;
				}
			}
		}
		const prunedReasons = prunedItems.map((p) => p.code).filter(Boolean);
		const finish = (out) => {
			out.traceUID = traceUID || out.traceUID || "";
			out.namespace = namespace || out.namespace || "";
			out.eventsCount = eventsCount;
			out.source = trigger.source;
			out.eventType = trigger.eventType;
			out.origin = trigger.origin;
			out.prunedItems = prunedItems;
			out.prunedCount = prunedItems.length;
			out.prunedReasons = prunedReasons;
			out.needsHuman = out.kind === "needs_human" || (out.roots || []).some((r) => r.needsHuman);
			out.unknown = out.kind === "unknown" || (out.roots || []).some((r) => r.unknown);
			return out;
		};
		if (!facts.length) {
			const base = {
				findings: "",
				error: "",
				resultSummary: "",
				rawOutcome: "",
				valueText: "",
				links: [],
				artifacts: [],
				artifactsCount: 0,
				taskId: "",
				namespace: "",
				capability: "",
				phase: "",
				rawPhase: "",
				traceUID: "",
				attempt: null,
				maxAttempts: null,
				durationMs: null,
				counts: { total: 0, succeeded: 0, failed: 0, running: 0, pending: 0, stopped: 0 },
				attention: [],
				roots: [],
				rootCount: 0,
				primaryTaskId: "",
				isTaskOutcome: false,
			};
			if (prunedItems.length) {
				const first = prunedItems[0];
				const reasonLabel = first.code ? codeLabel("prune", first.code) : "";
				return finish(
					Object.assign(base, {
						kind: "pruned",
						tone: outcomeKindTone("pruned"),
						label: outcomeKindLabel("pruned"),
						summary: reasonLabel
							? t("outcome.summary.pruned", { reason: reasonLabel }, "已剪枝：{reason}")
							: t("outcome.summary.pruned_no_reason", "已剪枝"),
						detail: first.detail || "",
						reasonCode: first.code,
						reasonLabel,
					}),
				);
			}
			return finish(
				Object.assign(base, {
					kind: "unknown",
					tone: outcomeKindTone("unknown"),
					label: outcomeKindLabel("unknown"),
					summary: t("outcome.summary.unknown", "无法从现有事实判断这次运行的结局"),
					detail: "",
					reasonCode: "",
					reasonLabel: "",
				}),
			);
		}
		const per = facts.map((f) => outcomeFromFacts(f, o));
		const byName = new Map();
		facts.forEach((f, i) => {
			if (f.name) byName.set(f.name, i);
		});
		const rootIndexOf = (idx) => {
			let cur = idx;
			const seen = new Set();
			for (;;) {
				const f = facts[cur];
				const parent = f && f.parentTaskId;
				if (!parent || !byName.has(parent) || seen.has(cur)) return cur;
				seen.add(cur);
				cur = byName.get(parent);
			}
		};
		const groups = new Map();
		facts.forEach((f, i) => {
			const r = rootIndexOf(i);
			if (!groups.has(r)) groups.set(r, []);
			groups.get(r).push({ f, o: per[i] });
		});
		const rootEntries = [];
		for (const [rootIndex, entries] of groups) {
			entries.sort((a, b) => {
				const ar = a.f.name && a.f.name === facts[rootIndex].name ? 0 : 1;
				const br = b.f.name && b.f.name === facts[rootIndex].name ? 0 : 1;
				return ar - br;
			});
			const rootOutcome = outcomeAggregate(entries, { traceUID, namespace });
			const rootFact = facts[rootIndex];
			rootOutcome.rootTaskId = rootFact.name || rootOutcome.taskId;
			rootOutcome.rootTaskCapability = rootFact.capability || "";
			rootOutcome.rootTaskPhase = rootFact.phase || "";
			rootEntries.push(rootOutcome);
		}
		if (rootEntries.length === 1) {
			const only = rootEntries[0];
			only.roots = [];
			only.rootCount = 1;
			return finish(only);
		}
		const kinds = [];
		const kindCounts = new Map();
		for (const entry of rootEntries) {
			if (!kindCounts.has(entry.kind)) {
				kinds.push(entry.kind);
				kindCounts.set(entry.kind, 0);
			}
			kindCounts.set(entry.kind, kindCounts.get(entry.kind) + 1);
		}
		const parts = kinds
			.map((k) =>
				t(
					"outcome.multi_part",
					{ kind: outcomeKindLabel(k), n: String(kindCounts.get(k)) },
					"{kind} ×{n}",
				),
			)
			.join(" · ");
		const ranked = ["needs_human", "failed", "running", "pending", "unknown", "stopped", "success"];
		const topKind = ranked.find((k) => kindCounts.has(k)) || "unknown";
		const overall = outcomeAggregate(
			facts.map((f, i) => ({ f, o: per[i] })),
			{ traceUID, namespace },
		);
		overall.kind = "multi";
		overall.tone =
			topKind === "failed" ? "error" : topKind === "success" ? "success" : "warn";
		overall.label = outcomeKindLabel("multi");
		overall.summary = t(
			"outcome.summary.multi",
			{ n: String(rootEntries.length), parts },
			"共 {n} 个根任务：{parts}",
		);
		overall.roots = rootEntries;
		overall.rootCount = rootEntries.length;
		return finish(overall);
	}

	function runOutcome(input, opts) {
		const o = isObj(opts) ? opts : {};
		const src = isObj(input) ? input : {};
		if (Array.isArray(src.tasks) || Array.isArray(src.pruned) || Array.isArray(src.events)) {
			return outcomeFromTrace(src, o);
		}
		return outcomeFromFacts(outcomeTaskFacts(src, o), o);
	}

	const REDUCE_MOTION =
		typeof window.matchMedia === "function"
			? window.matchMedia("(prefers-reduced-motion: reduce)")
			: { matches: false };

	const SVG_NS = "http://www.w3.org/2000/svg";
	function icon(paths, cls) {
		const svg = document.createElementNS(SVG_NS, "svg");
		svg.setAttribute("class", cls || "h-4 w-4");
		svg.setAttribute("viewBox", "0 0 24 24");
		svg.setAttribute("fill", "none");
		svg.setAttribute("stroke", "currentColor");
		svg.setAttribute("stroke-width", "2");
		svg.setAttribute("stroke-linecap", "round");
		svg.setAttribute("stroke-linejoin", "round");
		for (const d of [].concat(paths)) {
			const p = document.createElementNS(SVG_NS, "path");
			p.setAttribute("d", d);
			svg.appendChild(p);
		}
		return svg;
	}

	const ICONS = {
		overview: [
			"M3 3h7v9H3z",
			"M14 3h7v5h-7z",
			"M14 12h7v9h-7z",
			"M3 16h7v5H3z",
		],
		nodes: [
			"M5.45 5.11 2 12v6a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-6l-3.45-6.89A2 2 0 0 0 16.76 4H7.24a2 2 0 0 0-1.79 1.11z",
			"M2 12h20",
			"M6 16h.01",
			"M10 16h.01",
		],
		namespaces: [
			"M3 5h18v5H3z",
			"M6 10h15v5H6z",
			"M9 15h12v4H9z",
		],
		events: [
			"M8 6h13",
			"M8 12h13",
			"M8 18h13",
			"M3 6h.01",
			"M3 12h.01",
			"M3 18h.01",
		],
		tasks: [
			"m3 17 2 2 4-4",
			"m3 7 2 2 4-4",
			"M13 6h8",
			"M13 12h8",
			"M13 18h8",
		],
		capabilities: [
			"M15.39 4.39a1 1 0 0 0 1.68-.474 2.5 2.5 0 1 1 3.014 3.015 1 1 0 0 0-.474 1.68l1.683 1.682a2.414 2.414 0 0 1 0 3.414L19.61 15.39a1 1 0 0 1-1.68-.474 2.5 2.5 0 1 0-3.014 3.015 1 1 0 0 1 .474 1.68l-1.683 1.682a2.414 2.414 0 0 1-3.414 0L8.61 19.61a1 1 0 0 0-1.68.474 2.5 2.5 0 1 1-3.014-3.015 1 1 0 0 0 .474-1.68l-1.683-1.682a2.414 2.414 0 0 1 0-3.414L4.39 8.61a1 1 0 0 1 1.68.474 2.5 2.5 0 1 0 3.014-3.015 1 1 0 0 1-.474-1.68l1.683-1.682a2.414 2.414 0 0 1 3.414 0z",
		],
		playbooks: [
			"M5 3h4a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2z",
			"M7 11v2a3 3 0 0 0 3 3h3",
			"M15 13h4a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2h-4a2 2 0 0 1-2-2v-4a2 2 0 0 1 2-2z",
		],
		keys: [
			"M21 2l-2 2m-7.61 7.61a5.5 5.5 0 1 1-7.778 7.778 5.5 5.5 0 0 1 7.777-7.777zm0 0L15.5 7.5m0 0l3 3L22 7l-3-3m-3.5 3.5L19 4",
		],
		orphans: [
			"M12 22a10 10 0 1 0 0-20 10 10 0 0 0 0 20z",
			"M10 9v6",
			"M14 9v6",
		],
		api: ["M16 18l6-6-6-6", "M8 6l-6 6 6 6"],
		search: ["M11 19a8 8 0 1 0 0-16 8 8 0 0 0 0 16z", "m21 21-4.3-4.3"],
		security: ["M3 11h18v11H3z", "M7 11V7a5 5 0 0 1 10 0v4"],
		home: ["M3 9l9-7 9 7v11a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"],
		sources: ["M13 2L3 14h8l-1 8 10-12h-8z"],
		logout: [
			"M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4",
			"M16 17l5-5-5-5",
			"M21 12H9",
		],
		collapse: ["M11 17l-5-5 5-5", "M18 17l-5-5 5-5"],
		expand: ["M13 17l5-5-5-5", "M6 17l5-5-5-5"],
		/* 主题三态：跟随系统（monitor）/ 深色（moon）/ 浅色（sun） */
		themeAuto: [
			"M4 3h16a1 1 0 0 1 1 1v11a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1z",
			"M8 21h8",
			"M12 17v4",
		],
		themeDark: ["M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"],
		themeLight: [
			"M12 17a5 5 0 1 0 0-10 5 5 0 0 0 0 10z",
			"M12 1v2",
			"M12 21v2",
			"M4.22 4.22l1.42 1.42",
			"M18.36 18.36l1.42 1.42",
			"M1 12h2",
			"M21 12h2",
			"M4.22 19.78l1.42-1.42",
			"M18.36 5.64l1.42-1.42",
		],
	};

	const NAV_CARET = {
		open: ["M6 9l6 6 6-6"],
		folded: ["M9 6l6 6-6 6"],
	};

	const NAV = [
		{
			key: "observe",
			groupLabelKey: "ui.nav.group_observe",
			groupFallback: "观察",
			items: [
				{
					id: "overview",
					labelKey: "common.nav.overview",
					fallback: "总览",
					href: "index.html",
					icon: "overview",
				},
				{
					id: "events",
					labelKey: "common.nav.events",
					fallback: "事件流",
					href: "events.html",
					icon: "events",
				},
				{
					id: "tasks",
					labelKey: "common.nav.tasks",
					fallback: "任务",
					href: "tasks.html",
					icon: "tasks",
				},
				{
					id: "orphans",
					labelKey: "common.nav.orphans",
					fallback: "任务异常",
					href: "orphans.html",
					icon: "orphans",
				},
			],
		},
		{
			key: "resources",
			groupLabelKey: "ui.nav.group_resources",
			groupFallback: "执行资源",
			items: [
				{
					id: "sources",
					labelKey: "common.nav.sources",
					fallback: "源",
					href: "sources.html",
					icon: "sources",
				},
				{
					id: "capabilities",
					labelKey: "common.nav.capabilities",
					fallback: "能力",
					href: "capabilities.html",
					icon: "capabilities",
				},
				{
					id: "playbooks",
					labelKey: "common.nav.playbooks",
					fallback: "预案",
					href: "playbooks.html",
					icon: "playbooks",
				},
				{
					id: "nodes",
					labelKey: "common.nav.nodes",
					fallback: "节点",
					href: "nodes.html",
					icon: "nodes",
				},
				{
					/* #436：命名空间是独立的管理对象（它是唯一的硬隔离边界），
					     不再寄生在节点页的「命名空间 vars 配置」里。 */
					id: "namespaces",
					labelKey: "common.nav.namespaces",
					fallback: "命名空间",
					href: "namespaces.html",
					icon: "namespaces",
				},
			],
		},
		{
			key: "credentials",
			groupLabelKey: "ui.nav.group_credentials",
			groupFallback: "凭据与文档",
			items: [
				{
					id: "keys",
					labelKey: "common.nav.keys",
					fallback: "API Keys",
					href: "keys.html",
					icon: "keys",
				},
				{
					id: "api",
					labelKey: "common.nav.api",
					fallback: "接入文档",
					href: "docs.html",
					icon: "api",
				},
				{
					id: "security",
					labelKey: "common.nav.security",
					fallback: "安全与登录",
					href: "security.html",
					icon: "security",
				},
			],
		},
	];

	/* 品牌标（SH-1/SH-2）。三个元素原先互相打架：黑底方块 + 暗灰手写 “An”
	 * + 一颗无解释的红点 + 旁边再写一遍 cursive “Anotify”。改成：
	 *   · 方块：品牌色渐变（tokens.css 的 --brand-tile-*，两套主题都成立，
	 *     不再是纯黑墨块），白字实测 dark 6.8:1 / light 5.4:1；
	 *   · 删掉那颗红点：它没有语义（不表示在线/未读，顶栏铃铛才是通知位），
	 *     却在一屏里最抢眼。
	 *   · 字标不再重画一遍：方块就是品牌，旁边那句 cursive “Anotify” 保留
	 *     （与登录页一致），但只在展开态出现；折叠态只剩方块。 */
	function logo(size) {
		const s = size || "h-9 w-9";
		return el(
			"div",
			{ class: `brand-tile ${s} rounded-lg` },
			el("span", {
				class: "brand-mark font-script leading-none",
				/* 品牌字标保持 "An"（与旧版/登录页一致）；wave 2 曾为折叠态
				 * 紧凑改成单字 "A"，用户反馈与旧版不一致，恢复。 */
				text: "An",
			}),
		);
	}

	/* ---------- 主题（light / dark / auto） ----------
	 *
	 * 三层职责分得很开，改的时候别混：
	 *   · tokens.css    —— 两套色值，`<html data-theme>` 一换就全站生效；
	 *   · layout <head> —— 同步内联脚本，在首帧前就把 data-theme 落到 <html>
	 *                      （防 FOUC，不能 defer）；
	 *   · 本文件        —— 运行期三态切换（auto/dark/light）、持久化、跟随系统。
	 *
	 * `auto` 不是第三个主题，是「不指定」：实际渲染色由 prefers-color-scheme 决定。
	 * 所以 dataset.theme 永远只有 dark/light 两个值，"auto" 只活在 localStorage 与
	 * 按钮图标里——CSS 不需要知道 auto 的存在。
	 */
	const THEME_KEY = "anotify-theme"; // "auto" | "dark" | "light"
	const THEME_MODES = ["auto", "dark", "light"];
	const THEME_ICON_BY_MODE = {
		auto: "themeAuto",
		dark: "themeDark",
		light: "themeLight",
	};
	// {mode} 占位符里用的是「模式本身的名字」，不是解析后的主题名：
	// 选了 auto 却显示「当前主题：深色」会让人以为手动选了深色。
	const THEME_MODE_FALLBACK = { auto: "跟随系统", dark: "深色", light: "浅色" };

	function readThemeMode() {
		try {
			const v = localStorage.getItem(THEME_KEY);
			return THEME_MODES.includes(v) ? v : "auto";
		} catch (e) {
			return "auto"; /* 隐私模式下 localStorage 读不到 */
		}
	}

	function resolveTheme(mode) {
		if (mode === "dark" || mode === "light") return mode;
		try {
			return window.matchMedia("(prefers-color-scheme: dark)").matches
				? "dark"
				: "light";
		} catch (e) {
			return "dark";
		}
	}

	function themeToggleLabel(mode) {
		const name = t("ui.theme." + mode, THEME_MODE_FALLBACK[mode] || mode);
		return t("ui.theme.current", { mode: name }, "当前主题：{mode}");
	}

	/* 图标+文案反映的是「模式」（auto 显示显示器图标），不是解析后的主题。
	   这样点一下就能预测下一次点击会到哪个模式。 */
	function paintThemeToggle(mode) {
		const btn = document.getElementById("theme-toggle");
		if (!btn) return; /* 非外壳页（login/focus）没有这个按钮 */
		while (btn.firstChild) btn.removeChild(btn.firstChild);
		btn.append(icon(ICONS[THEME_ICON_BY_MODE[mode] || "themeAuto"], "h-5 w-5"));
		const label = themeToggleLabel(mode);
		btn.setAttribute("aria-label", label);
		btn.setAttribute("title", label);
	}

	/* 主题翻转遮罩：切换前先把旧 --bg 铺满视口，同步写完 data-theme 后
	 * 200ms 淡出。只做视觉过渡，data-theme 不延迟（e2e 立即断言）。
	 * reduce 下返回 null（直接换主题，不插遮罩）。 */
	function createThemeVeil() {
		if (REDUCE_MOTION.matches || !document.body) return null;
		const prevBg = getComputedStyle(document.documentElement)
			.getPropertyValue("--bg")
			.trim();
		if (!prevBg) return null;
		document
			.querySelectorAll(".theme-flip-overlay")
			.forEach((n) => n.remove());
		const veil = document.createElement("div");
		veil.className = "theme-flip-overlay";
		veil.setAttribute("aria-hidden", "true");
		veil.style.background = prevBg;
		document.body.appendChild(veil);
		return veil;
	}

	/* 主题切换降并发（D4/D5）：换色那 220ms 把全站过渡关掉，避免一次换主题
	   同时起 100+ 条颜色过渡（实测 99–181 条 / 150ms 长帧）。只锁这个窗口，
	   遮罩自身的淡出在 CSS 里被排除。reduce 下完全跳过。 */
	const THEME_LOCK_MS = 220;
	let themeLockTimer = 0;
	function lockThemeTransitions() {
		if (REDUCE_MOTION.matches) return;
		const root = document.documentElement;
		root.classList.add("theme-switching");
		if (themeLockTimer) clearTimeout(themeLockTimer);
		themeLockTimer = setTimeout(() => {
			themeLockTimer = 0;
			root.classList.remove("theme-switching");
		}, THEME_LOCK_MS);
	}

	function fadeThemeVeil(veil) {
		if (!veil) return;
		const dur =
			parseFloat(
				getComputedStyle(document.documentElement)
					.getPropertyValue("--dur")
					.trim(),
			) || 200;
		requestAnimationFrame(() => {
			veil.classList.add("is-fading");
			setTimeout(() => veil.remove(), dur + 60);
		});
	}

	function applyTheme(mode, persist) {
		const m = THEME_MODES.includes(mode) ? mode : "auto";
		const theme = resolveTheme(m);
		const root = document.documentElement;
		/* 只有用户主动切换（persist）且主题真的变了才铺遮罩；
		 * 首帧 / 跟随系统（persist=false）不铺。 */
		const changed = persist && theme !== root.dataset.theme;
		const veil = changed ? createThemeVeil() : null;
		if (changed) lockThemeTransitions();
		root.dataset.theme = theme;
		root.style.colorScheme = theme;
		const meta = document.querySelector('meta[name="theme-color"]');
		if (meta)
			meta.setAttribute("content", theme === "dark" ? "#08080e" : "#f7f8fc");
		if (persist) {
			try {
				localStorage.setItem(THEME_KEY, m);
			} catch (e) {
				/* 写不进去就退化成“本次会话有效”，不影响渲染 */
			}
		}
		paintThemeToggle(m);
		document.dispatchEvent(
			new CustomEvent("anotify:theme", { detail: { theme, mode: m } }),
		);
		fadeThemeVeil(veil);
		return theme;
	}

	function cycleTheme() {
		const next = { auto: "dark", dark: "light", light: "auto" };
		applyTheme(next[readThemeMode()] || "dark", true);
	}

	/* 系统主题变化：只在「跟随系统」时重算。手动选定的主题不该被系统设置抢走。 */
	try {
		const mq = window.matchMedia("(prefers-color-scheme: dark)");
		const onSchemeChange = () => {
			if (readThemeMode() === "auto") applyTheme("auto", false);
		};
		if (typeof mq.addEventListener === "function")
			mq.addEventListener("change", onSchemeChange);
		else if (typeof mq.addListener === "function") mq.addListener(onSchemeChange);
	} catch (e) {
		/* 老环境不支持 matchMedia：停在 layout 内联脚本算出的主题 */
	}

	/* 与 layout <head> 内联脚本对齐（幂等：同 mode → 同结果，不会闪） */
	applyTheme(readThemeMode(), false);

	const SIDEBAR_KEY = "anotify-sidebar"; // "collapsed" | "expanded"
	const NAV_GROUPS_KEY = "anotify-nav-groups";

	function readSidebarCollapsed() {
		try {
			return localStorage.getItem(SIDEBAR_KEY) === "collapsed";
		} catch (e) {
			return false; /* 默认展开 */
		}
	}

	function readFoldedNavGroups() {
		try {
			return new Set(
				(localStorage.getItem(NAV_GROUPS_KEY) || "").split(",").filter(Boolean),
			);
		} catch (e) {
			return new Set();
		}
	}

	function writeFoldedNavGroups(folded) {
		try {
			localStorage.setItem(NAV_GROUPS_KEY, Array.from(folded).join(","));
		} catch (e) {}
	}

	/* 移动抽屉的对话语义：只在「抽屉态」挂 dialog 角色（D1/D3）。
	   桌面常驻侧栏是普通导航，不能标 aria-modal。 */
	function setDrawerDialog(sb, on) {
		if (!sb) return;
		if (on) {
			sb.setAttribute("role", "dialog");
			sb.setAttribute("aria-modal", "true");
			sb.setAttribute("aria-label", t("common.nav.menu", "菜单"));
		} else {
			sb.removeAttribute("role");
			sb.removeAttribute("aria-modal");
			sb.removeAttribute("aria-label");
		}
	}

	/* 移动端抽屉：开。三个状态必须成对维护——
	   state class（-translate-x-full / hidden）、body 滚动锁、aria-expanded。 */
	function openSidebar() {
		const sb = document.getElementById("sidebar");
		const ov = document.getElementById("sidebar-overlay");
		if (sb) sb.classList.remove("-translate-x-full");
		setDrawerDialog(sb, true);
		if (ov) ov.classList.remove("hidden");
		document.body.style.overflow = "hidden";
		const mb = document.getElementById("menu-btn");
		if (mb) mb.setAttribute("aria-expanded", "true");
		/* 抽屉打开后把焦点送进面板（关闭按钮），否则 Tab 仍从页面顶栏开始，
		 * 读屏用户不知道抽屉已经出现。等滑入动画一帧后再聚焦，避免浏览器
		 * 把 focus 滚动到不可见位置。 */
		requestAnimationFrame(() => {
			const closeBtn = document.getElementById("sidebar-close");
			if (closeBtn) closeBtn.focus();
		});
	}

	/* 移动端抽屉：关。`keepFocus === false` 时不抢焦点（点导航链接要跟住跳转）。 */
	function closeSidebar(keepFocus) {
		const sb = document.getElementById("sidebar");
		const ov = document.getElementById("sidebar-overlay");
		if (sb) sb.classList.add("-translate-x-full");
		setDrawerDialog(sb, false);
		if (ov) ov.classList.add("hidden");
		document.body.style.overflow = "";
		const mb = document.getElementById("menu-btn");
		if (mb) {
			mb.setAttribute("aria-expanded", "false");
			if (keepFocus !== false) mb.focus();
		}
	}

	/* ---------- 语言习惯的本机记忆（localStorage） ----------
	 *
	 * 语言提示条（.lang-hint）按「浏览器首选语言 ≠ 当前页语言」出现，所以要记住用户表过态的：
	 *
	 *   chosen    主动选过的语言：切换器点任一项（**含当前语言**＝「保持」）、横幅的「切换」
	 *             或「保持」。它等于当前页语言时完全不弹，也不拿浏览器语言去劝他换。
	 *   dismissed 用户 X 掉的目标语言列表（按语言码记，不是全局静音）：关掉英文提示后，
	 *             若浏览器首选语言换成日文，新的日文提示仍然有效。
	 *
	 * 存储形状：{ "chosen": "en", "dismissed": ["en"] }，键名 anotify-lang-hint。
	 * 会话内只提示一次（LANG_HINT_SESSION_KEY）；localStorage 不可用时退化成每会话一次。 */
	const LANG_HINT_KEY = "anotify-lang-hint";
	const LANG_HINT_SESSION_KEY = LANG_HINT_KEY + "-shown";
	function readLangHintState() {
		const empty = { chosen: "", dismissed: [] };
		try {
			const raw = JSON.parse(localStorage.getItem(LANG_HINT_KEY) || "null");
			/* 早期版本只存了一个目标语言数组，兼容一下 */
			if (Array.isArray(raw))
				return { chosen: "", dismissed: raw.filter((c) => typeof c === "string") };
			if (!raw || typeof raw !== "object") return empty;
			return {
				chosen: typeof raw.chosen === "string" ? raw.chosen : "",
				dismissed: Array.isArray(raw.dismissed)
					? raw.dismissed.filter((c) => typeof c === "string")
					: [],
			};
		} catch (_) {
			return empty;
		}
	}
	function writeLangHintState(state) {
		try {
			localStorage.setItem(LANG_HINT_KEY, JSON.stringify(state));
		} catch (_) {
			/* 写不进去：本次照常，只是下次还会提示 */
		}
	}
	function rememberDismissedLang(code) {
		const state = readLangHintState();
		if (!state.dismissed.some((c) => c.toLowerCase() === code.toLowerCase()))
			state.dismissed.push(code);
		writeLangHintState(state);
	}
	function rememberChosenLang(code) {
		const state = readLangHintState();
		state.chosen = code;
		writeLangHintState(state);
	}
	function langHintShownThisSession() {
		try {
			return sessionStorage.getItem(LANG_HINT_SESSION_KEY) === "1";
		} catch (_) {
			return false;
		}
	}
	function markLangHintShown() {
		try {
			sessionStorage.setItem(LANG_HINT_SESSION_KEY, "1");
		} catch (_) {
			/* 写不进去：同一标签页后面的页面还会再弹，仅此而已 */
		}
	}
	/* 语言菜单里点当前语言 = 「保持」：要顺手收起横幅（由 mountLangHint 注册） */
	let langHintRemove = null;

	/* ---------- Language switcher dropdown (shared builder) ----------
	 * Creates a trigger button + popup menu from language data.
	 * Used by both the sidebar switcher (JS-built) and the login page
	 * switcher (template-rendered flat links enhanced by JS).
	 *
	 * @param {Object}   cfg
	 * @param {Array}    cfg.items       - [{code, label, href, isCurrent}]
	 * @param {string}   cfg.direction   - "up" (sidebar) or "down" (login)
	 * @param {string}   cfg.width        - "full" (sidebar) or "auto" (login)
	 * @param {string}   cfg.align        - "left" or "right" (menu horizontal alignment)
	 * @returns {{host: HTMLElement, open: Function, close: Function}}
	 */
	function createLangDropdown(cfg) {
		const { items, direction, width, align } = cfg;

		const triggerClass =
			"lang-trigger flex " +
			(width === "full" ? "w-full " : "") +
			"items-center gap-2.5 rounded-lg px-3 py-2 text-sm";
		const trigger = el(
			"button",
			{
				class: triggerClass,
				"aria-haspopup": "true",
				"aria-expanded": "false",
				"aria-label": t(
					"common.lang.switcher_label",
					"\u5207\u6362\u8bed\u8a00",
				),
			},
			icon(
				[
					"M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20z",
					"M2 12h20",
					"M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z",
				],
				"h-4 w-4",
			),
			el("span", {
				class: "text-sm",
				style: "color: var(--muted)",
				text: items.find((i) => i.isCurrent)?.label || items[0]?.label || "",
			}),
			icon(
				["M6 9l6 6 6-6"],
				"h-3.5 w-3.5 " +
					(width === "full" ? "ml-auto" : "ml-1") +
					" lang-chevron",
			),
		);

		const menuPosClass =
			direction === "up"
				? "absolute bottom-full left-0 right-0 mb-2"
				: "absolute top-full " +
					(align === "right" ? "right-0" : "left-0") +
					" mt-2";
		const menu = el("div", {
			class: "lang-menu hidden z-50 p-1.5 " + menuPosClass + " min-w-[160px]",
			role: "menu",
			"aria-orientation": "vertical",
			style: "max-height: 60vh; overflow-y: auto",
		});

		const menuItems = [];
		for (const item of items) {
			const checkSlot = el("span", {
				class: "w-3.5 flex-shrink-0 text-center",
				style: "color: var(--accent); font-size: 0.75rem",
			});
			if (item.isCurrent) checkSlot.textContent = "\u2713";
			const a = el(
				"a",
				{
					href: item.href,
					hreflang: item.code,
					lang: item.code,
					"data-lang-label": item.label, // 原生名：「保持」文案要用它，不能读 <a>.textContent（含 ✓）
					class:
						"lang-menu-item flex items-center gap-2.5 rounded-lg px-3 py-2 text-sm",
					role: "menuitem",
					style: item.isCurrent
						? "color: var(--text); background: var(--accent-soft)"
						: "color: var(--muted)",
				},
				checkSlot,
				el("span", { text: item.label }),
			);
			if (item.isCurrent) a.setAttribute("aria-current", "true");
			/* 点任一项都算语言习惯（LANG_HINT_KEY）：只在点非当前语言时记的话，
			 * 「我就要中文」这个最明确的表态会被忽略。点当前语言＝「保持」：
			 * 记下、收起横幅、不跳转（当前语言项的 href 指向本页）。 */
			a.addEventListener("click", (e) => {
				if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0)
					return; // 修饰键/非左键＝开新标签，不是表态，也别吞掉当前项的默认跳转
				rememberChosenLang(item.code);
				if (!item.isCurrent) return;
				e.preventDefault();
				if (langHintRemove) langHintRemove();
				closeMenu();
				trigger.focus();
			});
			menuItems.push(a);
			menu.append(a);
		}

		const host = el("div", { class: "relative" }, trigger, menu);

		function openMenu() {
			menu.classList.remove("hidden");
			trigger.setAttribute("aria-expanded", "true");
			const current = menuItems.find(
				(m) => m.getAttribute("aria-current") === "true",
			);
			if (current) current.focus();
		}
		function closeMenu() {
			menu.classList.add("hidden");
			trigger.setAttribute("aria-expanded", "false");
		}
		function toggleMenu() {
			if (menu.classList.contains("hidden")) openMenu();
			else closeMenu();
		}

		trigger.addEventListener("click", toggleMenu);

		menu.addEventListener("keydown", (e) => {
			const idx = menuItems.indexOf(document.activeElement);
			if (e.key === "ArrowDown") {
				e.preventDefault();
				menuItems[(idx + 1) % menuItems.length].focus();
			} else if (e.key === "ArrowUp") {
				e.preventDefault();
				menuItems[(idx - 1 + menuItems.length) % menuItems.length].focus();
			} else if (e.key === "Home") {
				e.preventDefault();
				menuItems[0].focus();
			} else if (e.key === "End") {
				e.preventDefault();
				menuItems[menuItems.length - 1].focus();
			} else if (e.key === "Escape") {
				e.preventDefault();
				closeMenu();
				trigger.focus();
			} else if (e.key === "Tab") {
				closeMenu();
			}
		});

		trigger.addEventListener("keydown", (e) => {
			if (e.key === "Enter" || e.key === " " || e.key === "ArrowDown") {
				e.preventDefault();
				openMenu();
			}
		});

		document.addEventListener("click", (e) => {
			if (!host.contains(e.target)) closeMenu();
		});

		return { host, open: openMenu, close: closeMenu };
	}

	/* ---------- Language switcher (sidebar) ----------
	 * Reads the template-rendered language link list (#lang-switcher-data)
	 * and enhances it into a trigger button + dropdown menu.
	 * The template renders <a> links at build time with correct hrefs and
	 * language metadata (from sitegen .Langs — single source of truth).
	 * This function appends query/hash, builds the dropdown, and removes
	 * the data block from the DOM after consuming it.
	 * Progressive enhancement: if the data block is missing (single-lang
	 * build or template error), returns null (no switcher rendered).
	 */
	function buildLangSwitcher() {
		const dataEl = document.getElementById("lang-switcher-data");
		if (!dataEl) return null; /* not rendered (single-lang build) */

		const linkEls = dataEl.querySelectorAll("a[hreflang]");
		if (linkEls.length <= 1) return null; /* single-language, no switcher */

		const qs = location.search || "";
		const hash = location.hash || "";

		const items = [];
		for (const a of linkEls) {
			const code = a.getAttribute("hreflang") || "";
			const label = a.textContent || code;
			let href = a.getAttribute("href") || "";
			if (qs && !href.includes("?")) href += qs;
			if (hash && !href.includes("#")) href += hash;
			items.push({
				code,
				label,
				href,
				isCurrent: a.getAttribute("aria-current") === "true",
			});
		}

		dataEl.remove();

		const { host } = createLangDropdown({
			items,
			direction: "up",
			width: "full",
			align: "left",
		});
		host.id = "lang-switcher";
		return host;
	}

	/* ---------- Language switcher (login page) ----------
	 * Enhances the template-rendered flat link list (#lang-switcher-login)
	 * into a trigger button + dropdown menu.
	 * The template renders <a> links at build time with correct hrefs;
	 * this function reads them, appends query/hash, and builds the dropdown.
	 * Progressive enhancement: without JS, the flat links are still usable.
	 */
	function mountLoginLangSwitcher() {
		const hostEl = document.getElementById("lang-switcher-login");
		if (!hostEl) return; /* not on login page or single-lang build */

		const linkEls = hostEl.querySelectorAll("[data-lang-list] a[hreflang]");
		if (linkEls.length <= 1) return; /* single-language, no switcher */

		const qs = location.search || "";
		const hash = location.hash || "";

		const items = [];
		for (const a of linkEls) {
			const code = a.getAttribute("hreflang") || "";
			const label =
				a.querySelector("span:not(.lang-check):not(.sr-only)")?.textContent ||
				code;
			let href = a.getAttribute("href") || "";
			if (qs && !href.includes("?")) href += qs;
			if (hash && !href.includes("#")) href += hash;
			items.push({
				code,
				label,
				href,
				isCurrent: a.getAttribute("aria-current") === "true",
			});
		}

		const { host: dropdown } = createLangDropdown({
			items,
			direction: "down",
			width: "auto",
			align: "right",
		});

		while (hostEl.firstChild) hostEl.removeChild(hostEl.firstChild);
		hostEl.append(dropdown);
	}

	/* ---------- 布局挂载：在 body 开头注入「侧栏 + 主栏容器」 ----------
	 * 页面把主内容放在 <div id="page-main"></div> 里，本函数把它包进布局。
	 */
	// 侧栏顶部的「命名空间」切换器。
	// 一个触发器 + 一个分节菜单。**刻意不用原生 <select>**：原生下拉在暗色界面里就是系统控件的样子（白底、方角、系统字体、没有悬浮反馈），
	// 放在侧栏顶部，跟整套设计像两个时代的拼贴。
	//
	// v4 起列表是 `NamespaceList` 信封：条目读 `metadata.name`（slug，也是路径
	// 里的 {namespace}）与 `metadata.displayName`（人读名）。`data-ns-id` 属性
	// 保留给 e2e 定位，值就是 namespace name。
	async function mountNamespaceSwitcher(box, slot, opts) {
		/* 「全部命名空间」只由 mountLayout({scopeAll:true}) 的页面渲染（index / events / orphans）。
		 * 这里只是**多一项可选**：其他页面不传 = DOM 与行为逐字不变。 */
		const switcher = opts || {};
		const showAll = !!switcher.scopeAll;
		const allActive = showAll && !!switcher.scopeAllActive;
		if (switcher.scopeLevel === "deployment") return mountDeploymentScope(box, slot); // 集群级页面：没有范围可切（见 mountDeploymentScope）
		/* 失败路径：骨架让位（不再预留 53px）。侧栏一次性上移，用户看到的就是
		 * 「没有切换器」—— 与今天「加载失败就不渲染」的行为一致（已知遗留）。 */
		const giveUp = () => {
			const skel = slot ? slot.querySelector(".scope-skel") : null;
			if (skel) skel.remove();
			if (slot) slot.classList.add("scope-slot--empty");
		};
		let list = [];
		const mapList = (j) => {
			if (!j || !Array.isArray(j.items)) return null;
			return j.items
				.map((it) => {
					const meta = it && it.metadata;
					if (!meta || typeof meta.name !== "string" || !meta.name) return null;
					return {
						name: meta.name,
						displayName:
							typeof meta.displayName === "string" && meta.displayName
								? meta.displayName
								: meta.name,
					};
				})
				.filter(Boolean);
		};
		try {
			if ((await bootMe()).status === 401) {
				giveUp();
				return;
			}
			const r = await apiFetch("/v1/namespaces", null);
			if (!r.ok) {
				giveUp();
				return;
			}
			/* v4 严格：200 但 `items` 不是数组（裸数组 / {namespaces:[]} / 缺字段）
			 * 一律当成加载失败。以前这里会静默回退，结果骨架永久脉动、
			 * #scope-switcher 永远 hidden —— 比直接不渲染更难排查。
			 * 空 `items:[]` 仍是合法列表 → 走 .scope-empty 空态。 */
			const j = await r.json().catch(() => null);
			const mapped = mapList(j);
			if (mapped === null) {
				giveUp();
				return;
			}
			list = mapped;
		} catch (e) {
			giveUp();
			return;
		}

		// 存着的选择可能已经失效（换了账号、删了这个命名空间），回落到第一个；URL 锁定的本页范围保持原值，不假勾选。
		// 全部模式下**不回落**：视图是「全部命名空间」，没有任何具体 ns 被选中
		// （回落会把 #prod 画成选中态，与 KPI / 事件流的聚合口径自相矛盾）。
		const storedNs = allActive ? "" : scopeNamespace();
		const storedKnown = list.some((n) => n.name === storedNs);
		let nsId = allActive
			? ""
			: storedKnown || pageScopeNamespace
				? storedNs
				: (list[0] || {}).name || "";

		/* #573 自愈：scope 的 ns 已不在列表里 ⇒ 回落写进 scope + 整页重载（否则控件说 default、主区按已删的 ns 取数 404）。 */
		if (!pageScopeNamespace && storedNs && nsId && !storedKnown) {
			saveScope({ namespace: nsId });
			if (
				markScopeHeal(storedNs, nsId) &&
				typeof location.reload === "function"
			) {
				location.reload();
				return { syncScope() {} };
			}
		}

		const nsOf = () =>
			list.find((n) => n.name === nsId) ||
			(nsId && pageScopeNamespace ? { name: nsId, displayName: nsId } : list[0] || null);

		/* 全部模式下 lead 是 `*`（与 URL 的 `?namespace=*` 同形）：写 `#` 会读成
		 * 「真的有一个叫『全部命名空间』的命名空间」。 */
		const hashEl = el("span", { class: "scope-hash", text: "#" });
		const nsText = el("span", { class: "scope-ns" });
		const trigger = el(
			"button",
			{
				type: "button",
				class: "scope-trigger",
				"aria-haspopup": "menu",
				"aria-expanded": "false",
				"aria-label": t("scope.switcher_label", "切换命名空间"),
			},
			hashEl,
			el("span", { class: "scope-text" }, nsText),
			icon(["M6 9l6 6 6-6"], "h-3.5 w-3.5 scope-chevron"),
		);

		const menu = el("div", {
			class: "lang-menu scope-menu hidden",
			role: "menu",
			"aria-orientation": "vertical",
		});

		const item = (ns) => {
			const checked = ns.name === nsId;
			const b = el(
				"button",
				{
					type: "button",
					class: "scope-item",
					role: "menuitemradio",
					"aria-checked": checked ? "true" : "false",
					// e2e 靠它定位条目（比人读名稳），别删。v4 起值 = namespace name
					"data-ns-id": ns.name,
				},
				el("span", { class: "scope-hash", text: "#" }),
				el("span", { class: "scope-item-name", "data-raw-content": "", text: ns.displayName }),
				el("span", { class: "scope-item-sub", "data-raw-content": "", text: ns.name }),
				checked ? icon(["M20 6L9 17l-5-5"], "h-3.5 w-3.5 scope-check") : null,
			);
			b.addEventListener("click", () => {
				/* 声明了 scopeAll 的页面选具体 ns：URL 是页面视图的唯一真源，
				 * 所以跳 `?namespace=<ns>` 整页重载；同时落盘让其他页面跟随
				 * （与 switchScope 的落盘语义一致，只是目标是显式 URL）。
				 * 其他页面仍走既有 switchScope（内部 reload），一字不改。 */
				if (showAll) {
					saveScope({ namespace: ns.name });
					navigateKeepingQuery((url) =>
						url.searchParams.set("namespace", ns.name),
					);
					return;
				}
				switchScope(ns.name);
			});
			return b;
		};

		/* 「全部命名空间」项（只有 scopeAll 页面有，D7 的 DOM 契约）：
		 *   button.scope-item[data-ns-id="*"] role=menuitemradio aria-checked
		 *     > .scope-item-name = scope.all_namespaces
		 *     > .scope-item-sub  = scope.all_sub
		 * 名字/副行是 i18n 文案（不是数据），所以不带 data-raw-content。 */
		const allItem = () => {
			const b = el(
				"button",
				{
					type: "button",
					class: "scope-item",
					role: "menuitemradio",
					"aria-checked": allActive ? "true" : "false",
					"data-ns-id": "*",
				},
				el("span", { class: "scope-hash", text: "*" }),
				el("span", {
					class: "scope-item-name",
					text: t("scope.all_namespaces"),
				}),
				el("span", { class: "scope-item-sub", text: t("scope.all_sub") }),
				allActive
					? icon(["M20 6L9 17l-5-5"], "h-3.5 w-3.5 scope-check")
					: null,
			);
			b.addEventListener("click", goAllNamespaces);
			return b;
		};

		/* 切到「全部命名空间」：整页重载，不写 localStorage；已在全部模式则保持原 URL（#1085）。 */
		function goAllNamespaces() {
			if (allActive) {
				close();
				return;
			}
			navigateKeepingQuery((url) => {
				if (switcher.scopeAllDropsParam) url.searchParams.delete("namespace");
				else url.searchParams.set("namespace", "*");
			});
		}

		/* 导航到 `url` 改过的同一页（保留 lang / u 等其余 query）：scope 切换必须是
		 * **整页**导航，页面里所有读模型都得重新取。file:// 等拼不出绝对 URL 的环境
		 * 退回首页裸链接（那里没有别的 query 可保）。 */
		function navigateKeepingQuery(mutate) {
			try {
				const url = new URL(location.href);
				mutate(url);
				rememberResumeSpot(url, "navigate");
				location.assign(url.href);
			} catch (e) {
				location.assign("index.html");
			}
		}

		const plus = el("button", { // 新建：建完落在新 ns 上（切换器存在的前提就是「范围可切」）
			type: "button",
			class: "scope-group-btn",
			title: t("scope.new_ns", "新建命名空间"),
			"aria-label": t("scope.new_ns", "新建命名空间"),
			text: "+",
		});
		plus.addEventListener("click", async () => {
			const created = await createNamespace();
			if (created) switchScope(created);
		});

		// 空态：一个命名空间都没有时**替代**列表，绝不渲染空下拉 ——
		// 空下拉只会让人以为界面坏了，看不出「先新建一个」这个下一步。
		const emptyCta = el("button", {
			type: "button",
			class: "scope-empty-cta",
			text: t("scope.new_ns", "新建命名空间"),
		});
		emptyCta.addEventListener("click", async () => {
			const created = await createNamespace();
			if (created) switchScope(created);
		});
		const empty = el(
			"div",
			{ class: "scope-empty" },
			el("p", {
				class: "scope-empty-text",
				text: t("scope.empty_hint", "还没有命名空间，先建一个再开始。"),
			}),
			emptyCta,
		);

		const paint = () => {
			const n = nsOf();
			nsText.removeAttribute("data-raw-content");
			if (allActive) {
				hashEl.textContent = "*";
				nsText.textContent = t("scope.all_namespaces");
			} else {
				hashEl.textContent = "#";
				const known = n && list.some((entry) => entry.name === n.name);
				nsText.textContent = n
					? known
						? `${n.displayName} · ${n.name}`
						: n.name
					: t("scope.none", "（还没有命名空间）");
				if (n) nsText.setAttribute("data-raw-content", "");
			}
			menu.textContent = "";
			menu.append(
				el(
					"div",
					{ class: "scope-group" },
					el("span", { text: t("scope.section_ns", "命名空间") }),
					plus,
				),
			);
			if (showAll) menu.append(allItem());
			if (!list.length) {
				menu.append(empty);
				return;
			}
			for (const ns of list) menu.append(item(ns));
			menu.append(el("div", { class: "scope-divider" }));
			menu.append(
				el("p", {
					class: "scope-shared-note",
					text: t("scope.shared_note", "这个部署里的命名空间由所有成员共用"), // #621：一套部署只有一个 default，全团队共用（用户正好在这里问「哪个是我的」）
				}),
			);
		};

		const onDocClick = (ev) => {
			if (menu.contains(ev.target) || trigger.contains(ev.target)) return;
			close();
		};
		const close = () => {
			menu.classList.add("hidden");
			trigger.setAttribute("aria-expanded", "false");
			document.removeEventListener("click", onDocClick, true);
		};
		// focusItem：只有**键盘**打开才把焦点送进菜单。
		// 鼠标点开时自动聚焦第一条会画出一圈 focus ring，
		// 看起来像"这条被选中了"，容易误读。
		const open = (focusItem) => {
			paint();
			menu.classList.remove("hidden");
			trigger.setAttribute("aria-expanded", "true");
			document.addEventListener("click", onDocClick, true);
			if (focusItem) {
				const first = menu.querySelector(".scope-item");
				if (first) first.focus();
			}
		};

		trigger.addEventListener("click", (ev) => {
			ev.stopPropagation();
			// detail === 0 ⇔ 由键盘（Enter/Space）触发，而不是鼠标
			if (menu.classList.contains("hidden")) open(ev.detail === 0);
			else close();
		});
		menu.addEventListener("keydown", (ev) => {
			if (ev.key !== "ArrowDown" && ev.key !== "ArrowUp") return;
			ev.preventDefault();
			const items = Array.from(menu.querySelectorAll(".scope-item"));
			if (!items.length) return;
			const i = items.indexOf(document.activeElement);
			const next =
				ev.key === "ArrowDown"
					? (i + 1) % items.length
					: (i - 1 + items.length) % items.length;
			items[next].focus();
		});
		document.addEventListener("keydown", (ev) => {
			if (ev.key === "Escape" && !menu.classList.contains("hidden")) close();
		});

		const healed = takeScopeHeal(); // 刷新前记下的提示：等新文档画完再弹，否则 toast 跟着旧文档一起被丢弃
		if (healed) {
			toast(
				t(
					"scope.healed", { ns: healed.to },
					"你之前所在的命名空间已被删除，已切换到 {ns}"),
				"warn",
			);
		}
		box.append(el("div", { class: "scope-block" }, trigger, menu));
		/* 拆骨架与揭盖必须在**同一个同步块**里：中间只要有一帧只有骨架或只剩空槽
		 * （或者反过来「block 已插入但还 hidden」），nav 就会先上移再下移 —— 那正是
		 * 用户看到的一下。骨架 53px、真 block 53px，所以这一步在几何上是零位移。 */
		const skel = slot ? slot.querySelector(".scope-skel") : null;
		if (skel) skel.remove();
		box.classList.remove("hidden");
		paint();
		if (!allActive && !pageScopeNamespace) saveScope({ namespace: nsId });

		/* 页内控件改了范围（namespace.html 的 `#config-namespace`）时，顶栏必须跟着变：
		 * 「显示 A、实际写 B」不能共存（#455）。只更新顶栏 DOM（触发器文案 + 菜单勾选），
		 * **不写 URL、不 reload** —— URL 与数据归调用方（页面）自己管，页内切换的
		 * ABA/CAS 判据依赖「同一份文档」，重新导航会把那套判据一起废掉。 */
		function syncScope(name) {
			if (allActive || !name || name === nsId) return;
			if (!list.some((n) => n.name === name)) return;
			nsId = name;
			paint();
		}
		async function refresh() {
			try {
				const r = await apiFetch("/v1/namespaces", null);
				if (!r.ok) return false;
				const mapped = mapList(await r.json().catch(() => null));
				if (mapped === null) return false;
				list = mapped;
				if (!allActive && !pageScopeNamespace && !list.some((n) => n.name === nsId)) nsId = (list[0] || {}).name || "";
				paint();
				return true;
			} catch (e) {
				return false;
			}
		}
		return { syncScope, refresh };
	}

	async function createNamespace() { // 返回新建的 name（取消/失败返回空串，提示已留在弹层里）；调用方决定建完去哪（切换器 or 详情页）
		const slugRe = /^[a-z0-9][a-z0-9-]{0,30}$/;
		return new Promise((resolve) => {
			const backdrop = el("div", {
				class: "modal-backdrop hidden",
				role: "dialog",
				"aria-modal": "true",
				"aria-labelledby": "ns-create-title",
			});
			const closeBtn = el("button", {
				type: "button",
				class: "btn btn-ghost btn-icon",
				"aria-label": t("common.action.close", "关闭"),
				text: "×",
			});
			const head = el(
				"div",
				{ class: "modal-head" },
				el(
					"div",
					{ class: "modal-head-main" },
					el(
						"div",
						{ class: "modal-title-wrap" },
						el("h2", {
							id: "ns-create-title",
							class: "modal-title",
							text: t("scope.new_ns", "新建命名空间"),
						}),
					),
				),
				closeBtn,
			);
			const nameInput = el("input", {
				id: "ns-create-name",
				class: "input",
				type: "text",
				autocomplete: "off",
				spellcheck: "false",
				maxlength: "31",
				placeholder: "payments",
			});
			const nameError = el("p", { id: "ns-create-name-error", class: "field-error", hidden: "" });
			const displayInput = el("input", {
				id: "ns-create-display",
				class: "input",
				type: "text",
				autocomplete: "off",
			});
			const failText = el("p", { id: "ns-create-error", class: "field-error", hidden: "" });
			const body = el(
				"div",
				{ class: "modal-body" },
				el(
					"div",
					{ class: "field" },
					el("label", {
						class: "field-label",
						for: "ns-create-name",
						text: t("scope.new_ns_name", "名字"),
					}),
					nameInput,
					el("p", {
						class: "field-hint",
						text: t(
							"scope.new_ns_name_hint",
							"只能用小写字母、数字和 -，以字母或数字开头，最长 31 位。例如 payments",
						),
					}),
					nameError,
				),
				el(
					"div",
					{ class: "field" },
					el("label", {
						class: "field-label",
						for: "ns-create-display",
						text: t("scope.new_ns_display", "显示名（可选）"),
					}),
					displayInput,
					el("p", {
						class: "field-hint",
						text: t("scope.new_ns_display_hint", "留空时与名字相同。"),
					}),
				),
				failText,
			);
			const cancel = el("button", {
				type: "button",
				id: "ns-create-cancel",
				class: "btn btn-ghost",
				text: t("common.dialog.cancel", "取消"),
			});
			const ok = el("button", {
				type: "button",
				id: "ns-create-ok",
				class: "btn btn-primary",
				disabled: "",
				text: t("scope.new_ns_create", "创建"),
			});
			const foot = el("div", { class: "modal-foot" }, cancel, ok);
			backdrop.append(el("div", { class: "modal-panel" }, head, body, foot));
			document.body.append(backdrop);

			let settled = false;
			const finish = (value) => {
				if (settled) return;
				settled = true;
				closeModal(backdrop);
				backdrop.remove();
				resolve(value);
			};
			const valid = () => slugRe.test(nameInput.value.trim());
			const paint = () => {
				const slug = nameInput.value.trim();
				const bad = slug !== "" && !valid();
				nameInput.classList.toggle("is-invalid", bad);
				nameError.hidden = !bad;
				if (bad) nameError.textContent = t("scope.new_ns_name_hint", "只能用小写字母、数字和 -，以字母或数字开头，最长 31 位。例如 payments");
				if (displayInput.value === "") displayInput.placeholder = slug;
				ok.disabled = !valid();
			};
			const submit = async () => {
				paint();
				if (!valid()) {
					nameInput.focus();
					return;
				}
				const slug = nameInput.value.trim();
				const displayName = displayInput.value.trim() || slug;
				ok.disabled = true;
				failText.hidden = true;
				try {
					const created = await api("/v1/namespaces", {
						method: "POST",
						headers: { "content-type": "application/json" },
						body: JSON.stringify({
							apiVersion: "anotify/v1",
							kind: "Namespace",
							metadata: { name: slug, displayName },
							spec: {},
						}),
					});
					const name =
						created && created.metadata && created.metadata.name
							? String(created.metadata.name)
							: slug;
					markNamespaceCreated(name);
					finish(name);
				} catch (e) {
					failText.hidden = false;
					failText.textContent =
						e && e.status === 409 && e.reason === "AlreadyExists"
							? t("scope.new_ns_taken", { name: slug }, "已经有叫 {name} 的命名空间了")
							: t("scope.new_ns_failed", "创建失败") +
								(e && e.detail ? "：" + e.detail : "");
					paint();
					nameInput.focus();
				}
			};
			nameInput.addEventListener("input", paint);
			for (const field of [nameInput, displayInput]) {
				field.addEventListener("keydown", (event) => {
					if (event.key === "Enter") {
						event.preventDefault();
						submit();
					}
				});
			}
			ok.addEventListener("click", submit);
			cancel.addEventListener("click", () => finish(""));
			closeBtn.addEventListener("click", () => finish(""));
			backdrop.addEventListener("click", (event) => {
				if (event.target === backdrop) finish("");
			});
			backdrop.addEventListener("modal:dismiss", (event) => {
				event.preventDefault();
				finish("");
			});
			paint();
			openModal(backdrop);
			nameInput.focus();
		});
	}

	/* 全局页面（节点列表 / 命名空间 / API Keys / 安全 / 管理）的侧栏槽位（#573）——**全站约定就在这一处**：内容不随 ns 变的页面只给静态徽标 + 「新建命名空间」，不给点了只 reload 的切换器。 */
	function mountDeploymentScope(box, slot) {
		const skel = slot ? slot.querySelector(".scope-skel") : null;
		if (skel) skel.remove();
		const plus = el("button", {
			type: "button",
			class: "scope-group-btn",
			title: t("scope.new_ns", "新建命名空间"),
			"aria-label": t("scope.new_ns", "新建命名空间"),
			text: "+",
		});
		plus.addEventListener("click", async () => {
			const created = await createNamespace();
			if (created) {
				location.assign("namespace.html?name=" + encodeURIComponent(created));
			}
		});
		const badge = el(
			"div",
			{
				class: "scope-trigger scope-trigger--static",
				"aria-disabled": "true",
				title: t("scope.no_namespace_here", "此页不随命名空间切换变化"),
			},
			el("span", { class: "scope-hash", text: "✦" }), // 折叠态只剩它（.scope-text 折叠时隐藏）⇒ 不能是 #（会读成真的有一个 ns）
			el(
				"span",
				{ class: "scope-text" },
				el("span", {
					class: "scope-ns",
					text: t("scope.deployment_scope", "全局"),
				}),
			),
		);
		box.append(el("div", { class: "scope-block scope-block--static" }, badge, plus));
		box.classList.remove("hidden");
		return { syncScope() {} }; // 与真切换器同形：syncScope 空操作（无范围可切），但 namespace.html 的 setScope() 不关心槽位种类
	}

	/* 抽屉陷阱与弹层 Tab 环共用（契约 D2）：summary 与 contenteditable 也是天然可聚焦元素。 */
	const FOCUSABLE_SELECTOR =
		'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), summary, [contenteditable]:not([contenteditable="false"]), [tabindex]:not([tabindex="-1"])';

	function focusableItems(root) {
		if (!root || typeof root.querySelectorAll !== "function") return [];
		return Array.prototype.filter.call(
			root.querySelectorAll(FOCUSABLE_SELECTOR),
			(n) => n.offsetWidth > 0 || n.offsetHeight > 0,
		);
	}

	function mountLayout(opts) {
		const o = Object.assign(
			{
				active: "",
				title: "",
				/* #611：首帧不许出现具体人名 —— 账号名只来自 /v1/auth/me。 */
				username: "",
				// "deployment" = 这一页不随命名空间切换（节点列表 / 命名空间 / API Keys /
				// 安全 / 管理）；节点详情的变量、部署与任务按当前命名空间读取，不能用
				// 这枚全局徽标。页面必须标出来，否则用户切了命名空间发现列表没变，只会以为功能坏了。
				scopeLevel: "",
				/* 「全部命名空间」是一等视图，**只有**声明了 scopeAll 的页面（index / events /
				 * orphans）才有：侧栏选择器多第一项，面包屑写「全部命名空间」。
				 *   scopeAllActive = 当前就在全部模式（URL 是首页裸链接或 `?namespace=*`）。 */
				scopeAll: false,
				scopeAllActive: false,
				scopeAllDropsParam: false,
				/* 本页的范围参数：全站默认 `?namespace=`；页面若用**别的** query 表达
				 * 「本页看/改哪个命名空间」（namespace.html 的 `?name=`）就显式声明。
				 * 不声明它，顶栏切换只改 localStorage，页面停在旧值 —— 也就是「顶栏显示
				 * A、表单还在写 B」这条唯一的写错配置路径（#455）。 */
				scopeParam: "",
			},
			opts || {},
		);
		/* 模块级旗标：全部模式页的 scope 引导/落盘一律短路（见 ensureScope /
		 * adoptUrlNamespace）。其他页面永远是 false。 */
		scopeAllMode = !!(o.scopeAll && o.scopeAllActive);
		scopeParam = typeof o.scopeParam === "string" ? o.scopeParam.trim() : "";
		const accountName = String(o.username || "").trim();
		/* #611：名字到之前头像位是骨架，不是首字母也不是占位人名。 */
		const avatarContent = () =>
			accountName
				? accountName[0].toUpperCase()
				: el("span", {
						class: "skeleton h-full w-full",
						style: "border-radius: var(--r-full)",
						"aria-hidden": "true",
					});
		// 侧栏、首帧与之后的读写必须看到同一个显式范围：先 adopt，再挂任何 DOM。
		// 页面自有参数（`?name=`）比 `?namespace=` 更具体，后 adopt ⇒ 以它为准。
		adoptUrlNamespace();
		adoptScopeParam();
		const pageMain = document.getElementById("page-main");
		if (!pageMain) {
			console.error('[partials] 需要 <div id="page-main"> 包裹主内容');
			return;
		}
		const justCreated = takeNamespaceCreated();
		if (justCreated) {
			toast(
				t("scope.new_ns_created", { name: justCreated }, "已创建命名空间 {name}"),
			);
		}

		/* ----- 折叠态（桌面：图标轨 ↔ 展开） -----
		 * 状态只写到 #app-shell 的 data-collapsed 上，宽度收敛全部交给 ui.css 的
		 * 纯 CSS（#app-shell[data-collapsed="true"] { --shell-sidebar-w: ... }）。
		 * 这里**不重建 DOM、也不删任何文字节点**：导航名与折叠提示都从这些节点取。 */
		let collapsedNow = readSidebarCollapsed();
		/* 顶栏上下文里的命名空间节点（SH-4）：由 header 创建时赋值，
		 * 命名空间列表回来后再画一次（存本地的选择可能已失效，切换器会回落到第一个）。 */
		let scopeCrumbEl = null;

		function paintScopeCrumb() {
			if (!scopeCrumbEl) return;
			/* 全部模式：面包屑说「全部命名空间」，**不是** scopeLevel:"deployment"
			 * 那枚「全局」徽标（那是「本页不随 ns 变化」的另一种语义，
			 * 首页恰恰是随 ns 变化的，只是当前选了「全部」）。 */
			if (scopeAllMode) {
				scopeCrumbEl.textContent = t("scope.all_namespaces");
				scopeCrumbEl.title = t("scope.all_sub");
				scopeCrumbEl.dataset.ns = "*";
				return;
			}
			const ns = scopeNamespace();
			scopeCrumbEl.textContent = ns ? "#" + ns : "—";
			scopeCrumbEl.title = ns
				? t("shell.scope_hint", "当前命名空间，可在左侧切换")
				: t("scope.missing", "还没有确定命名空间");
			scopeCrumbEl.dataset.ns = ns;
		}
		// 登记给 setScope()：页内控件改范围时顶栏面包屑必须一起重画（#455）。
		scopeCrumbPaint = paintScopeCrumb;

		function paintCollapseBtn() {
			/* 文案说的是「点一下会发生什么」：展开态按钮的动作是「收起侧栏」。 */
			const label = collapsedNow
				? t("ui.sidebar.expand", "展开侧栏")
				: t("ui.sidebar.collapse", "收起侧栏");
			collapseBtn.setAttribute("aria-label", label);
			collapseBtn.setAttribute("title", label);
			/* aria-expanded 描述「侧栏当前是否展开」，不是「按钮按没按下」 */
			collapseBtn.setAttribute(
				"aria-expanded",
				collapsedNow ? "false" : "true",
			);
			while (collapseBtn.firstChild)
				collapseBtn.removeChild(collapseBtn.firstChild);
			collapseBtn.append(
				icon(collapsedNow ? ICONS.expand : ICONS.collapse, "h-4 w-4"),
			);
		}

		function applyCollapsed(next, persist) {
			collapsedNow = !!next;
			root.dataset.collapsed = collapsedNow ? "true" : "false";
			if (persist !== false) {
				try {
					localStorage.setItem(
						SIDEBAR_KEY,
						collapsedNow ? "collapsed" : "expanded",
					);
				} catch (e) {
					/* 隐私模式写不进去：本次会话有效即可 */
				}
			}
			paintCollapseBtn();
			paintCollapsedHints();
		}

		/* 折叠态的可访问性兜底：CSS 把文字收起来了（display:none / font-size:0），
		 * 但鼠标悬停与屏幕阅读器仍需拿到名字——折叠时补 title，展开时移除（展开态
		 * 已有可见文字，多挂 title 只是噪音）。title 也是唯一手段：滚动容器会裁掉
		 * ::after tooltip，且 admin 链接在 loadMe 之后注入，注入路径要再调一次。 */
		function paintCollapsedHints() {
			const links = root.querySelectorAll("a.side-link");
			for (const a of links) {
				const label = a.dataset.tip || a.dataset.label || "";
				if (collapsedNow) a.setAttribute("title", label);
				else a.removeAttribute("title");
			}
			/* 品牌链接折叠后只剩 logo mark，补个 title 告诉它去哪 */
			const brand = root.querySelector(".app-brand > a");
			if (brand) {
				if (collapsedNow) brand.setAttribute("title", "Anotify");
				else brand.removeAttribute("title");
			}
		}

		const collapseBtn = el("button", {
			id: "sidebar-collapse",
			type: "button",
			/* 尺寸/位置全由 .app-brand-btn 提供（≤1023px 时它 display:none：折叠只属于桌面） */
			class: "app-brand-btn",
			onclick: () => applyCollapsed(!collapsedNow),
		});

		const adminNav = el("div", {
			id: "admin-nav-section",
			/* 初始 hidden（member 用户保持隐藏，e2e 断言 classList 含 hidden）；
			   超管由 loadMe 去 hidden 并注入 .side-label + a.side-link[admin.html]。
			   它在 <nav> 之外：e2e 的 `#sidebar nav .side-label` 只该看到 nav 自己的分组标签，
			   但它和 nav 同属 .app-nav-scroll（#578）：分开放时只有 nav 能收缩/滚动。
			   **不加 px-\***：这一组和 nav 里的 .side-group 必须同基线，多一层 12px
			   内边距会让「管理」标题和「管理后台」文字整体右移（用户反馈的对齐问题）。 */
			class: "hidden side-group",
		});
		const nav = el("nav", { class: "app-nav" });
		const foldedGroups = readFoldedNavGroups();
		for (const group of NAV) {
			const g = el("div", { class: "side-group" });
			const links = [];
			const activeInGroup = group.items.some((item) => item.id === o.active);
			let folded = foldedGroups.has(group.key) && !activeInGroup;
			let toggle = null;
			let caret = null;
			if (group.groupLabelKey) {
				const groupLabel = t(group.groupLabelKey, group.groupFallback);
				caret = icon(
					folded ? NAV_CARET.folded : NAV_CARET.open,
					"h-3.5 w-3.5",
				);
				toggle = el(
					"button",
					{
						type: "button",
						class: "side-label",
						"data-nav-group": group.key,
						"aria-expanded": folded ? "false" : "true",
					},
					el(
						"span",
						{ class: "flex w-full items-center justify-between" },
						el("span", { text: groupLabel }),
						caret,
					),
				);
				g.append(toggle);
			}
			for (const item of group.items) {
				const isActive = item.id === o.active;
				const label = t(item.labelKey, item.fallback);
				const a = el("a", {
					href: item.href,
					class: `side-link ${isActive ? "active" : ""}`,
					/* data-tip：折叠态 title 兜底的取名来源（折叠提示只走 title —— 导航
					   滚动容器会裁掉绝对定位的 tooltip）。data-label 保留为历史名字
					   （wave 1 的 CSS 与外部脚本可能引用）。 */
					"data-tip": label,
					"data-label": label,
				});
				if (isActive) a.setAttribute("aria-current", "page");
				a.append(icon(ICONS[item.icon]), label);
				if (folded) a.classList.add("hidden");
				g.append(a);
				links.push(a);
			}
			if (toggle)
				toggle.addEventListener("click", () => {
					folded = !folded;
					toggle.setAttribute("aria-expanded", folded ? "false" : "true");
					const next = icon(
						folded ? NAV_CARET.folded : NAV_CARET.open,
						"h-3.5 w-3.5",
					);
					caret.replaceWith(next);
					caret = next;
					for (const a of links) a.classList.toggle("hidden", folded);
					const saved = readFoldedNavGroups();
					if (folded) saved.add(group.key);
					else saved.delete(group.key);
					writeFoldedNavGroups(saved);
				});
			nav.append(g);
		}

		/* ----- 命名空间槽位（P0-1：开页不再把 nav 往下顶） -----
		 * `#scope-switcher` 保持「数据到了才去掉 hidden」的语义不变：
		 * scripts/e2e/suites/frontend.mjs:4497-4505 把
		 * `#scope-switcher:not(.hidden)` 当作「命名空间已加载完成」信号，随后在同一个
		 * evaluate 里立刻取 `.scope-trigger` 点开菜单断言空态。所以这里不是给它去
		 * hidden，而是在外面再包一层 `#scope-slot`：骨架 `.scope-skel` 用 CSS 占住与
		 * 真实 `.scope-block` 完全相同的 53px（展开/折叠同高），数据到达后在同一个
		 * 同步块里「skel.remove() → 去 hidden」，几何不变，nav 永不下移。 */
		const scopeBox = el("div", { id: "scope-switcher", class: "hidden" });
		const scopeSlot = el(
			"div",
			{ id: "scope-slot", class: "scope-slot" },
			el(
				"div",
				{ class: "scope-skel", "aria-hidden": "true" },
				el("div", { class: "scope-skel-dot" }),
				el("div", { class: "scope-skel-bar" }),
			),
			scopeBox,
		);
		const nsSwitcherReady = mountNamespaceSwitcher(scopeBox, scopeSlot, o);

		const brandRow = el(
			"div",
			{ class: "app-brand" },
			(() => {
				const a = el("a", {
					href: "index.html",
					class: "flex items-center gap-2.5",
				});
				a.append(
					logo(),
					el("span", {
						/* 折叠态由 CSS 隐藏 .app-brand-text（display:none），文本节点保留 */
						class: "app-brand-text font-script text-xl leading-none",
						text: "Anotify",
					}),
				);
				return a;
			})(),
			collapseBtn,
			/* 移动抽屉的可见关闭按钮：抽屉从左侧滑出后，遮罩之外没有「关」的
			 * 可点目标，键盘用户也没有可聚焦的出口。桌面折叠按钮在 ≤1023 隐藏，
			 * 这里补一个只在移动端出现的 X（样式见 ui.css .sidebar-close）。 */
			el(
				"button",
				{
					id: "sidebar-close",
					type: "button",
					class: "app-icon-btn sidebar-close",
					"aria-label": t("ui.action.close", "关闭"),
					onclick: () => closeSidebar(),
				},
				icon(["M6 6l12 12", "M18 6L6 18"], "h-4 w-4"),
			),
		);

		const logoutLink = el(
			"a",
			{
				href: "#logout",
				class: "side-icon-btn",
				title: t("ui.menu.logout", "退出登录"),
				"aria-label": t("ui.menu.logout", "退出登录"),
			},
			icon(ICONS.logout, "h-4 w-4"),
		);
		const userBlock = el(
			"div",
			{ class: "side-user" },
			/* 头像本身是链接（进账户安全页）：折叠态下这是 footer 里唯一的入口，
			 * 所以它必须具备可点击语义，不能只是个装饰性 span。 */
			el(
				"a",
				{
					href: "security.html",
					id: "sidebar-avatar",
					/* ui.css 没给这个 id 配套组件类（.app-avatar-btn 是按钮样式，
					 * 带 cursor:pointer + hover 背景，用在这里会看起来像按钮）。
					 * 这里用 token 内联：两套主题自动跟着走，不出现硬编码色值。 */
					class:
						"flex h-9 w-9 shrink-0 items-center justify-center rounded-full text-sm font-medium",
					style:
						"background: var(--accent-soft); color: var(--accent-strong); border: 1px solid var(--line-strong)",
					"aria-label": t("ui.menu.security", "账户安全"),
				},
				avatarContent(),
			),
			el(
				"div",
				{ class: "side-user-main" },
				el(
					"div",
					{ id: "sidebar-username", class: "truncate" },
					accountName ||
						el("span", { class: "skeleton h-3 w-10", "aria-hidden": "true" }),
				),
				el("div", {
					class: "side-user-meta",
					text: t("common.sidebar.deployment", "私有化部署 · 主工作台"),
				}),
			),
			logoutLink,
		);

		const sidebar = el(
			"aside",
			{
				id: "sidebar",
				/* -translate-x-full = 移动端抽屉的「关闭态」（今天就是这样：手机上首屏
				   侧栏必须在屏外，桌面由 lg:translate-x-0 抵消）。折叠态只改宽度，绝不碰
				   这两个状态类 —— 两者是正交的两套状态。宽度/固定定位/层级全由
				   .app-sidebar （ui.css，含 ≤1023px 的抽屉媒体查询）负责。 */
				class:
					"app-sidebar -translate-x-full transform transition-transform duration-300 lg:static lg:translate-x-0",
			},
			el(
				"div",
				{ class: "flex h-full flex-col" },
				brandRow,
				scopeSlot,
				el("div", { class: "app-nav-scroll" }, nav, adminNav),
				el(
					"div",
					{ class: "app-sidebar-foot" },
					buildLangSwitcher(),
					userBlock,
				),
			),
		);

		const overlay = el("div", {
			id: "sidebar-overlay",
			class: "sidebar-overlay fixed inset-0 z-30 hidden lg:hidden",
			onclick: () => closeSidebar(),
		});

		const menuBtn = el(
			"button",
			{
				id: "menu-btn",
				type: "button",
				class: "app-icon-btn lg:hidden",
				"aria-label": t("common.nav.menu", "菜单"),
				"aria-controls": "sidebar",
				"aria-expanded": "false",
				onclick: openSidebar,
			},
			icon(["M3 6h18", "M3 12h18", "M3 18h18"], "h-5 w-5"),
		);

		/* 汉堡只属于移动端。不能只靠 Tailwind 的 lg:hidden：ui.css 里的
		 * .app-icon-btn 也声明了 display（文件在后，同优先级赢），会把 lg:hidden
		 * 的 display:none 覆盖掉，结果是桌面顶栏多出一个汉堡、点一下还会锁住
		 * body 滚动。用内联 display 兜底（内联 > 任何选择器），顺带正确处理缩放。 */
		const mobileMQ = window.matchMedia("(max-width: 1023px)");
		const syncMenuBtn = () => {
			menuBtn.style.display = mobileMQ.matches ? "" : "none";
		};
		syncMenuBtn();
		if (typeof mobileMQ.addEventListener === "function")
			mobileMQ.addEventListener("change", syncMenuBtn);
		else if (typeof mobileMQ.addListener === "function")
			mobileMQ.addListener(syncMenuBtn);

		const NOTIFY_SEEN_PREFIX = "anotify.notify.seen-failed.";
		function notifySeenKey() {
			return NOTIFY_SEEN_PREFIX + (scopeAllMode ? "*" : scopeNamespace() || "-");
		}
		function readNotifySeen(key) {
			try {
				const raw = localStorage.getItem(key);
				const n = raw == null ? 0 : Number(raw);
				return Number.isFinite(n) && n >= 0 ? n : 0;
			} catch (e) {
				return 0;
			}
		}
		function writeNotifySeen(key, n) {
			try {
				localStorage.setItem(key, String(n));
			} catch (e) {}
		}
		async function notifyFailedTotal() {
			const ns = scopeAllMode ? "*" : scopeNamespace();
			if (!ns) return null;
			const r = await apiFetch("/v1/namespaces", null);
			if (!r.ok) return null;
			const j = await r.json().catch(() => null);
			if (!j || !Array.isArray(j.items)) return null;
			const failedOf = (it) => {
				const stats = it && it.status && it.status.stats;
				const byPhase = stats && stats.tasksByPhase;
				if (!byPhase || typeof byPhase !== "object") return null; // 没给口径 ≠ 没有失败
				return Number.isFinite(byPhase.failed) ? byPhase.failed : 0; // 没这个相位 = 真的没有
			};
			if (ns === "*") {
				if (!j.items.length) return 0;
				let total = 0;
				for (const it of j.items) {
					const n = failedOf(it);
					if (n == null) return null;
					total += n;
				}
				return total;
			}
			const mine = j.items.find((it) => it && it.metadata && it.metadata.name === ns);
			return mine ? failedOf(mine) : null;
		}
		async function paintNotifyBell() {
			let total = null;
			try {
				await ready(); // 全新浏览器首次打开时 scope 还没定：先让它解析完再数
				total = await notifyFailedTotal();
			} catch (e) {
				total = null;
			}
			if (total == null) {
				bellBtn.title = t(
					"common.nav.notification_unavailable",
					"通知暂时取不到",
				);
				return;
			}
			bellBtn.dataset.failed = String(total);
			const key = notifySeenKey();
			let seen = readNotifySeen(key);
			if (seen > total) {
				writeNotifySeen(key, total);
				seen = total;
			}
			const fresh = Math.max(0, total - seen);
			if (!fresh) {
				bellDot.hidden = true;
				bellDot.textContent = "";
				const quiet = t("common.nav.notification_quiet", "通知：没有未读失败任务");
				bellBtn.setAttribute("aria-label", quiet);
				bellBtn.title = quiet;
				return;
			}
			bellDot.hidden = false;
			bellDot.textContent = fresh > 9 ? "9+" : String(fresh);
			const label = t("common.nav.notification_count", { n: String(fresh) }, "通知：{n} 条未读失败任务");
			bellBtn.setAttribute("aria-label", label);
			bellBtn.title = label;
		}
		function openNotifications() {
			const total = Number(bellBtn.dataset.failed);
			if (bellBtn.dataset.failed != null && Number.isFinite(total)) {
				writeNotifySeen(notifySeenKey(), total);
			}
			const failedScope = scopeAllMode ? "*" : scopeNamespace();
			location.href =
				"orphans.html?view=failed" +
				(failedScope ? "&namespace=" + encodeURIComponent(failedScope) : "");
		}

		/* D3 / #1113：抽屉态放大到桌面 = 关抽屉，角色与 body 滚动锁必须一并收口。 */
		const syncDrawerRole = () => {
			if (mobileMQ.matches) return;
			const ov = document.getElementById("sidebar-overlay");
			if (ov && !ov.classList.contains("hidden")) closeSidebar(false);
			else setDrawerDialog(document.getElementById("sidebar"), false);
		};
		syncDrawerRole();
		if (typeof mobileMQ.addEventListener === "function")
			mobileMQ.addEventListener("change", syncDrawerRole);
		else if (typeof mobileMQ.addListener === "function")
			mobileMQ.addListener(syncDrawerRole);

		const paletteLabel = t("palette.shortcut.palette", "打开命令面板");
		const paletteBtn = el(
			"button",
			{
				id: "palette-open",
				type: "button",
				class: "app-icon-btn",
				"aria-label": paletteLabel,
				"aria-keyshortcuts": "Meta+K Control+K",
				title: paletteLabel + " (⌘K / Ctrl K)",
				onclick: () => {
					if (window.AnotifyPalette && typeof window.AnotifyPalette.open === "function")
						window.AnotifyPalette.open();
				},
			},
			icon(ICONS.search, "h-5 w-5"),
		);

		/* 主题三态按钮：图标/文案由 paintThemeToggle 画（依赖当前 mode，不是 resolved） */
		const themeBtn = el("button", {
			id: "theme-toggle",
			type: "button",
			class: "app-icon-btn",
			onclick: () => window.Anotify.theme.cycle(),
		});

		/* #601：红点是数据：没有失败任务就不画，点击落到任务异常页的失败任务视图（#1280）。 */
		const bellDot = el("span", { class: "notify-count", hidden: "", "aria-hidden": "true" });
		const bellBtn = el(
			"button",
			{
				id: "notify-bell",
				type: "button",
				class: "app-icon-btn relative",
				"aria-label": t("common.nav.notification", "通知"),
				onclick: openNotifications,
			},
			icon(
				[
					"M18 8A6 6 0 0 0 6 8c0 7-3 9-3 9h18s-3-2-3-9",
					"M13.73 21a2 2 0 0 1-3.46 0",
				],
				"h-5 w-5",
			),
			bellDot,
		);

		const avatarBtn = el(
			"button",
			{
				id: "topbar-avatar",
				type: "button",
				/* 尺寸/圆形/主题色全由 .app-avatar-btn 提供（ui.css） */
				class: "app-avatar-btn",
				"aria-haspopup": "menu",
				"aria-expanded": "false",
				"aria-label": t("ui.menu.account", "账户菜单"),
			},
			avatarContent(),
		);

		const topbarMenu = el("div", {
			id: "topbar-menu",
			/* 定位/层级由 .menu 负责；hidden 是唯一的开合状态类 */
			class: "menu hidden",
			role: "menu",
		});
		topbarMenu.append(
			el(
				"a",
				{ class: "menu-item", role: "menuitem", href: "security.html" },
				icon(ICONS.security, "h-4 w-4"),
				t("ui.menu.security", "账户安全"),
			),
			el(
				"button",
				{
					type: "button",
					class: "menu-item",
					role: "menuitem",
					onclick: () => {
						setTopbarMenu(false, false);
						logout();
					},
				},
				icon(ICONS.logout, "h-4 w-4"),
				t("ui.menu.logout", "退出登录"),
			),
		);
		let topbarMenuOpen = false;
		function setTopbarMenu(open, focusAvatar) {
			topbarMenuOpen = !!open;
			topbarMenu.classList.toggle("hidden", !topbarMenuOpen);
			avatarBtn.setAttribute(
				"aria-expanded",
				topbarMenuOpen ? "true" : "false",
			);
			if (!topbarMenuOpen && focusAvatar) avatarBtn.focus();
		}
		avatarBtn.addEventListener("click", (e) => {
			e.stopPropagation();
			setTopbarMenu(!topbarMenuOpen, false);
		});
		document.addEventListener("click", (e) => {
			if (!topbarMenuOpen) return;
			if (topbarMenu.contains(e.target) || avatarBtn.contains(e.target)) return;
			setTopbarMenu(false, true);
		});
		document.addEventListener("keydown", (e) => {
			if (e.key !== "Escape" || !topbarMenuOpen) return;
			e.preventDefault();
			setTopbarMenu(false, true);
		});

		const header = el(
			"header",
			{
				class:
					"app-topbar sticky top-0 z-20 flex items-center justify-between gap-4 border-b px-5 sm:px-8",
			},
			el(
				"div",
				{ class: "flex items-center gap-3 min-w-0" },
				menuBtn,
				el(
					"div",
					{ class: "min-w-0" },
					/* 全站唯一的 h1 = **页面名**（E-4）：o.title 由各页 mountLayout 传入，
					 * 与内容区 .page-title 是同一句，所以「我在哪一页」由标题本身回答。
					 * 内容区 28px 的 .page-title 仍是主标题；顶栏这份字号刻意更小（15px），
					 * 同一句文字不抢读者注意力。 */
					el("h1", { class: "app-topbar-title", text: o.title || "" }),
					(() => {
						const ctx = el("div", { class: "app-topbar-context" });
						if (o.scopeLevel === "deployment") {
							ctx.append(
								el("span", {
									class: "scope-badge",
									title: t(
										"scope.deployment_wide_hint",
										"此页不随命名空间切换变化",
									),
									text: t("scope.deployment_wide", "全局"),
								}),
							);
						} else {
							/* id 是契约 D5 的断言锚点（`#scope-crumb`）：全部模式下这里的
							 * 文本是「全部命名空间」，其余页面仍是 `#<name>`。 */
							const scopeEl = el("span", {
								id: "scope-crumb",
								class: "app-topbar-scope",
							});
							ctx.append(scopeEl);
							scopeCrumbEl = scopeEl;
							paintScopeCrumb();
						}
						return ctx;
					})(),
				),
			),
			el(
				"div",
				{ class: "relative flex items-center gap-2" },
				paletteBtn,
				themeBtn,
				bellBtn,
				avatarBtn,
				topbarMenu,
			),
		);

		const footer = el("footer", {
			class: "app-footer",
			text: t("common.footer.copyright", "Anotify · MIT License"),
		});
		pageMain.parentNode && pageMain.parentNode.removeChild(pageMain);
		const main = el("main", { class: "app-main flex-1 px-5 py-8 sm:px-8" });
		if (pageScopeNamespace && o.scopeLevel !== "deployment") main.appendChild(deepLinkScopeNotice(pageScopeNamespace));
		main.appendChild(pageMain);

		const appCol = el(
			"div",
			{ class: "app-col flex min-w-0 flex-1 flex-col" },
			header,
			main,
			footer,
		);
		const root = el(
			"div",
			{
				id: "app-shell",
				class: "app-shell flex min-h-dvh",
				"data-collapsed": collapsedNow ? "true" : "false",
			},
			sidebar,
			overlay,
			appCol,
		);
		document.body.prepend(root);
		/* #588 D3：Tab 顺序按 DOM 走 —— prepend(root) 把 .skip-link 挤到外壳后面，再顶回 body 首位（fixed，布局不变）。 */
		const skipLink = document.querySelector(".skip-link");
		if (skipLink) document.body.prepend(skipLink);
		/* 顶栏上下文里的命名空间：命名空间列表回来后再画一次 ——
		 * 首帧时 scope 可能还是空的（全新浏览器 / 深链），mountNamespaceSwitcher
		 * 会在拿到列表后把真正生效的 name 写进 scope 并 resolve。 */
		if (nsSwitcherReady && typeof nsSwitcherReady.then === "function") {
			nsSwitcherReady
				.then((switcherApi) => {
					/* 登记切换器的「就地重新勾选」入口（拿不到就退化成只更新面包屑：
					 * 顶栏至少不会在同一个动作之后显示旧 ns）。 */
					scopeSwitcherSync =
						switcherApi && typeof switcherApi.syncScope === "function"
							? switcherApi.syncScope
							: null;
					scopeSwitcherRefresh =
						switcherApi && typeof switcherApi.refresh === "function"
							? switcherApi.refresh
							: null;
					paintScopeCrumb();
				})
				.catch(() => {});
		}
		/* P1：外壳已经挂载 —— 关掉 base.html <head> 里的预排版规则
		 * （html:not([data-shell-ready]) #page-main 的左/上内距）。必须同步、同一任务，
		 * 否则正常加载会先按预排版排一帧、再被真正的 .app-main 排一遍（双倍 padding）。 */
		document.documentElement.dataset.shellReady = "1";
		restoreResumeSpot();
		bootMe()
			.then((gate) => (gate && gate.me ? paintNotifyBell() : null))
			.catch(() => {});

		/* #573 全站同步：别的标签页换了范围 ⇒ 本页控件与数据不再同口径，只能整页重来（范围是请求入参，
		 * 不是能就地重画的本地状态）。先改 URL 再 reload —— 否则 adoptUrlNamespace() 会把刚跟随的范围顶回去。 */
		window.addEventListener("storage", (ev) => {
			if (!ev || ev.key !== SCOPE_KEY) return;
			if (scopeParam && scopeParam !== "namespace") return;
			if (pageScopeNamespace) return;
			let next = "";
			try {
				next = (JSON.parse(ev.newValue || "{}") || {}).namespace || "";
			} catch (e) {
				return; // 畸形值：不猜，本页保持现状
			}
			if (!next || next === scopeNamespace()) return;
			if (hasUnsavedWork()) {
				toast(
					t(
						"scope.sync_deferred",
						"另一个标签页切换了命名空间：此页有未保存的修改，保存或放弃后再刷新即可同步",
					),
					"warn",
				);
				return;
			}
			try {
				const url = new URL(location.href);
				if (url.searchParams.has("namespace")) {
					url.searchParams.set("namespace", next);
					history.replaceState(null, "", url.pathname + url.search + url.hash);
				}
			} catch (e) { /* 没有 URL/history 的环境：直接重载，scope 从存储里读新值 */
			}
			reloadKeepingSpot();
		});

		/* 首帧把折叠态与主题按钮画好（persist=false：这次只是回放已存的状态） */
		applyCollapsed(collapsedNow, false);
		paintThemeToggle(readThemeMode());
		document.addEventListener("keydown", (e) => {
			if (e.key === "Escape" && !overlay.classList.contains("hidden"))
				closeSidebar();
		});

		/* 焦点陷阱（D2）：抽屉开着时 Tab / Shift+Tab 在面板内首尾循环。
		   不用 inert —— 它会挡住 e2e 的合成点击；也不改 tabindex。
		   守卫必须同时认断点：≥1024 时遮罩是靠 CSS（lg:hidden）藏的，`hidden` 类
		   还在，只查 hidden 会让「移动端开抽屉 → 放大到桌面」后仍被陷阱卡住
		   （桌面侧栏只是常驻导航，WCAG 2.1.2 键盘陷阱）。 */
		document.addEventListener("keydown", (e) => {
			/* 弹层开着时 Tab 归弹层环管（同一时刻只有一个焦点环）。 */
			if (topOpenModal()) return;
			if (e.key !== "Tab") return;
			if (!mobileMQ.matches || overlay.classList.contains("hidden")) return;
			const items = focusableItems(sidebar);
			if (!items.length) return;
			const first = items[0];
			const last = items[items.length - 1];
			const active = document.activeElement;
			const inside = sidebar.contains(active);
			if (e.shiftKey) {
				if (!inside || active === first) {
					e.preventDefault();
					last.focus();
				}
			} else if (!inside || active === last) {
				e.preventDefault();
				first.focus();
			}
		});
		sidebar.addEventListener("click", (e) => {
			const a =
				e.target && e.target.closest ? e.target.closest("a.side-link") : null;
			if (a) closeSidebar(false);
		});

		const io = new IntersectionObserver(
			(entries) =>
				entries.forEach(
					(e) => e.isIntersecting && e.target.classList.add("visible"),
				),
			{ threshold: 0.08 },
		);
		document.querySelectorAll(".reveal").forEach((n) => io.observe(n));

		document.querySelectorAll('a[href="#logout"]').forEach((a) =>
			a.addEventListener("click", (e) => {
				e.preventDefault();
				logout();
			}),
		);

		loadMe().then((me) => {
			const su = document.getElementById("sidebar-username");
			const sa = document.getElementById("sidebar-avatar");
			const ta = document.getElementById("topbar-avatar");
			if (!me) {
				/* #611：拿不到身份时说「未连接」，而不是留一个像人的名字。 */
				if (su) su.textContent = t("common.sidebar.not_connected", "未连接");
				if (sa) sa.textContent = "…";
				if (ta) ta.textContent = "…";
				return;
			}
			const name = me.displayName || me.username || "";
			const initial = (name[0] || "A").toUpperCase();
			if (su) su.textContent = name;
			if (sa) sa.textContent = initial;
			if (ta) ta.textContent = initial;

			if (me.role !== "admin") return;

			/* 超管：在侧栏注入「管理后台」入口（dataset.mounted 保证幂等） */
			const section = document.getElementById("admin-nav-section");
			if (section && !section.dataset.mounted) {
				section.dataset.mounted = "1";
				section.classList.remove("hidden");
				section.append(
					el("div", {
						class: "side-label",
						text: t("common.nav.admin_section", "管理"),
					}),
				);
				const label = t("common.nav.admin", "管理后台");
				const a = el("a", {
					href: "admin.html",
					class: `side-link ${o.active === "admin" ? "active" : ""}`,
					"data-label": label,
				});
				if (o.active === "admin") a.setAttribute("aria-current", "page");
				a.append(
					icon(["M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"]),
					label,
				);
				section.append(a);
				paintCollapsedHints();
			}

			/* 超管：顶栏头像菜单里补一条「管理后台」（插在退出登录之前） */
			if (!topbarMenu.querySelector('a[href="admin.html"]')) {
				const adminItem = el(
					"a",
					{ class: "menu-item", role: "menuitem", href: "admin.html" },
					icon(["M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"], "h-4 w-4"),
					t("ui.menu.admin", "管理后台"),
				);
				topbarMenu.insertBefore(
					adminItem,
					topbarMenu.querySelector("button.menu-item"),
				);
			}
		});

		/* Language hint banner: must run after body.prepend(root) above
		 * so the banner lands as body's first child (above the layout root). */
		mountLangHint();
		/* 横幅同样 prepend，会把 .skip-link 再挤下去 —— 同样顶回来。 */
		const skipLinkTop = document.querySelector(".skip-link");
		if (skipLinkTop) document.body.prepend(skipLinkTop);
	}

	const isAuthedPage = !/(?:login|passkey-enroll)\.html$/.test(location.pathname);

	//
	// 命名空间是隔离单位（`internal/store/namespace.go`）：sources / edges / events /
	// tasks / stats / capabilities / nodes / playbooks 全都属于命名空间。
	// 组织那一层在 UI 上已经不存在了（#203），前端手里只有命名空间。
	//
	// v4：命名空间资源全部走显式路径 /v1/namespaces/{namespace}/...，scope 里
	// 只存 `{ namespace }`（= Namespace 的 metadata.name）。v3 的命名空间 query
	// 补参与扁平路径兼容层已彻底删除（不保留旧库/旧字段兜底）。
	//
	// 选择记在 localStorage：刷新、切页面、深链都保持同一个范围。
	const SCOPE_KEY = "anotify.scope";
	let pageScopeNamespace = "";
	let scope = readScope();

	/* 全部命名空间模式（只有声明了 scopeAll 的页面会置位，见 mountLayout 的 scopeAll/scopeAllActive）：
	 *   · scope 引导不 bootstrap、不落盘（ensureScope 直接短路）
	 *   · 选择器不回落 list[0]、不写回生效值，面包屑写「全部命名空间」
	 * 其他页面永远是 false —— 它们的单 ns 行为逐字不变。 */
	let scopeAllMode = false;

	/* 「当前范围」的两个顶栏显示面（面包屑 / 侧栏切换器）由 mountLayout 挂载时登记：
	 * 页内控件改了范围时，setScope() 用它们把顶栏一起改掉（#455）。
	 *   scopeCrumbPaint      —— 重画顶栏 `#<ns>` 面包屑
	 *   scopeSwitcherSync    —— 把切换器换成新 ns（触发器文案 + 菜单 aria-checked）
	 *   scopeParam           —— 本页用哪个 query 参数表达范围（空串 = 全站约定的 `namespace`） */
	let scopeCrumbPaint = null;
	let scopeSwitcherSync = null;
	let scopeSwitcherRefresh = null;
	let scopeParam = "";

	function readScope() {
		try {
			const stored = JSON.parse(localStorage.getItem(SCOPE_KEY) || "{}") || {};
			if (pageScopeNamespace) return Object.assign({}, stored, { namespace: pageScopeNamespace });
			return stored;
		} catch (e) {
			return pageScopeNamespace ? { namespace: pageScopeNamespace } : {};
		}
	}
	function saveScope(v) {
		const next = Object.assign({}, v || {});
		/* D1：“禁止写 `*` 进 localStorage”的唯一一道口子在这里：
		 * `*` = 「全部命名空间」，它只属于**首页的 URL**，永远不是一个真实范围。
		 * 各页面自己的深链采纳（如 events.html 的 `saveScope({namespace: query})`）
		 * 会把 query 原样递进来，所以在这一层集中拦，而不是逐个页面改：
		 * 掉键 = 当成「没给」→ 内存与磁盘都保持原来的真实 ns。 */
		if (typeof next.namespace === "string" && next.namespace.trim() === "*") {
			delete next.namespace;
		}
		/* 历史脏值（旧版本页把 `*` 写进去过）：这次写盘顺手清掉，不继续带它走。 */
		if (scope && scope.namespace === "*") scope.namespace = "";
		scope = Object.assign({}, scope, next);
		if (typeof next.namespace === "string" && next.namespace.trim()) pageScopeNamespace = "";
		delete scope.namespaceId;
		try {
			localStorage.setItem(SCOPE_KEY, JSON.stringify(scope));
		} catch (e) {
			/* 隐私模式下写不进去：退化成"本次会话有效"，不影响功能 */
		}
		if (scopeCrumbPaint) scopeCrumbPaint(); // #573：写盘后两个显示面（面包屑 + 侧栏切换器）同帧跟上，深链采纳/引导落盘/页内 setScope 走同一出口
		if (scopeSwitcherSync && next && typeof next.namespace === "string") {
			scopeSwitcherSync(next.namespace);
		}
	}

	/* #573 自愈记账：sessionStorage 记「谁被换成了谁」，刷新后弹提示；同一条边只刷新一次（列表抖动时不无限重载）。 */
	const SCOPE_HEAL_KEY = "anotify.scope.heal";
	function markScopeHeal(from, to) {
		try {
			const prev = JSON.parse(sessionStorage.getItem(SCOPE_HEAL_KEY) || "null");
			if (prev && prev.from === from) return false; // 同一条边只处理一次，否则列表一直说「不在」就会无限重载
			sessionStorage.setItem(
				SCOPE_HEAL_KEY,
				JSON.stringify({ from: from, to: to }),
			);
		} catch (e) { /* 隐私模式 / 单测 sandbox 没有 sessionStorage：照样自愈，只是少一道防循环 */
		}
		return true;
	}
	function takeScopeHeal() {
		try {
			const raw = sessionStorage.getItem(SCOPE_HEAL_KEY);
			if (!raw) return null;
			sessionStorage.removeItem(SCOPE_HEAL_KEY);
			const note = JSON.parse(raw);
			return note && typeof note.to === "string" && note.to ? note : null;
		} catch (e) {
			return null;
		}
	}

	const NS_CREATED_KEY = "anotify.ns.created";
	function markNamespaceCreated(name) {
		try {
			sessionStorage.setItem(NS_CREATED_KEY, String(name));
		} catch (e) { /* 隐私模式：少一条提示，不影响已经建出来的命名空间 */ }
	}
	function takeNamespaceCreated() {
		try {
			const name = sessionStorage.getItem(NS_CREATED_KEY);
			if (!name) return "";
			sessionStorage.removeItem(NS_CREATED_KEY);
			return name;
		} catch (e) {
			return "";
		}
	}

	let urlNamespaceAdopted = false;
	function adoptUrlNamespace() {
		if (urlNamespaceAdopted) return scope;
		let explicit = "";
		try {
			explicit = (new URLSearchParams(location.search).get("namespace") || "").trim();
			urlNamespaceAdopted = true;
		} catch (e) {
			return scope;
		}
		if (explicit === "*") return scope;
		if (explicit && explicit !== scopeNamespace()) pageScopeNamespace = explicit;
		return scope;
	}

	function deepLinkScopeNotice(ns) {
		const box = el("div", {
			id: "scope-deep-link-notice",
			class: "card notice-bar mb-3 flex items-center gap-3",
			role: "status",
		});
		box.append(
			el("span", {
				class: "notice-bar-text flex-1 min-w-0",
				text: t("scope.deep_link_notice", { ns }, "本页已切到命名空间 {ns}（全站默认范围未改变）"),
			}),
			el(
				"span",
				{ class: "notice-bar-actions flex items-center gap-2" },
				el("a", {
					id: "scope-deep-link-all",
					class: "btn btn-ghost btn-sm",
					href: "index.html?namespace=*",
					text: t("scope.back_all", "回到全部"),
				}),
			),
		);
		return box;
	}

	/* 页面自有的范围参数（mountLayout({scopeParam:"name"})）：namespace.html 的 `?name=`
	 * 是**这一页要编辑的那个命名空间**，比 `?namespace=`（跳页深链的默认约定）更具体。
	 *
	 * 两者不一致时以页面参数为准，并把 `?namespace=` 同步成同一个值 —— 同一个「当前
	 * 命名空间」不能在 URL 里写两个值，否则深链一刷新就有两种读法（#455）。
	 * 不往 localStorage 写 `*`（那是首页的聚合视图，不是命名空间名，见 D1）。 */
	function adoptScopeParam() {
		if (!scopeParam || scopeParam === "namespace") return scope;
		let explicit = "";
		try {
			explicit = (new URLSearchParams(location.search).get(scopeParam) || "").trim();
		} catch (e) {
			return scope; // 畸形 query 不是深链
		}
		if (!explicit || explicit === "*") return scope;
		if (explicit !== scopeNamespace()) saveScope({ namespace: explicit });
		try {
			const url = new URL(location.href);
			if (
				url.searchParams.has("namespace") &&
				url.searchParams.get("namespace") !== explicit
			) {
				url.searchParams.set("namespace", explicit);
				history.replaceState(null, "", url.pathname + url.search + url.hash);
			}
		} catch (e) {
			/* 没有 URL/history 的环境（file://）：内存与落盘已对齐，够用 */
		}
		return scope;
	}

	/* 页内控件改了范围时的统一入口：落盘 + 顶栏两个显示面一起更新。
	 * **不写 URL、不 reload** —— 调用方（页面）自己决定要不要导航。
	 * namespace.html 的 `#config-namespace` 故意保持页内切换（CAS/ABA 用同一份
	 * 文档里的请求代号判新旧），所以只能在这里对齐「顶栏显示 == 实际编辑目标」(#455)。 */
	function setScope(namespace) {
		if (namespace && namespace !== scopeNamespace()) {
			saveScope({ namespace: namespace });
			if (scopeSwitcherSync) scopeSwitcherSync(namespace);
		}
		if (scopeCrumbPaint) scopeCrumbPaint();
	}

	async function refreshNamespaceSwitcher() {
		if (scopeSwitcherRefresh) await scopeSwitcherRefresh();
	}

	// 切换范围：持久化 scope 与 URL 一起改，再整页重载。
	// 只改 localStorage 的话，深链页 reload 时 adoptUrlNamespace() 会把用户刚选的
	// 范围顶回 URL 里那个旧值 —— 切换器会变成摆设。
	//
	// #455：页面若用自有参数表达范围（namespace.html 的 `?name=`），**必须**一起改。
	// 旧实现只认 `?namespace=`，于是在 `namespace.html?name=default` 上顶栏显示
	// default-2、表单仍然写 default —— 同一页两套「当前命名空间」，也是唯一能把
	// 配置写进错对象的一条路。
	function switchScope(namespace) {
		saveScope({ namespace: namespace });
		try {
			const url = new URL(location.href);
			let changed = false;
			if (url.searchParams.has("namespace")) {
				url.searchParams.set("namespace", namespace);
				changed = true;
			}
			if (scopeParam && scopeParam !== "namespace") {
				url.searchParams.set(scopeParam, namespace);
				changed = true;
			}
			if (changed) {
				history.replaceState(null, "", url.pathname + url.search + url.hash);
			}
		} catch (e) {
			/* 没有 URL/history 的环境（file://、旧浏览器）退化为仅持久化 */
		}
		reloadKeepingSpot();
	}

	// scope 里的命名空间 name（= Namespace.metadata.name，路径里的 {namespace}）。
	function scopeNamespace() {
		if (pageScopeNamespace) return pageScopeNamespace;
		const ns = scope && typeof scope.namespace === "string" ? scope.namespace : "";
		return ns.trim();
	}

	function scopeMissingError() {
		const err = new Error(t("scope.missing", "还没有确定命名空间"));
		err.reason = "namespace_required";
		return err;
	}

	/* #611：引导失败的真实原因优先 —— 网络不通要报「连不上服务端」，
	 * 不能一律说成「还没有确定命名空间」。 */
	function scopePathError() {
		return scopeGuideError || scopeMissingError();
	}

	/**
	 * v4 命名空间私有资源路径：`/v1/namespaces/{ns}/{plural}[/{name}]`。
	 *
	 * 拿不到 scope 就直接抛（`reason = namespace_required`）：宁可显示错误，
	 * 也不能静默请求 `/v1/namespaces//capabilities` 这种畸形 URL。
	 */
	function nsPath(plural, name) {
		const ns = scopeNamespace();
		if (!ns) throw scopePathError();
		const base = "/v1/namespaces/" + encodeURIComponent(ns) + "/" + String(plural);
		return name == null || name === "" ? base : base + "/" + encodeURIComponent(name);
	}

	/** cluster-scoped 资源路径：`/v1/{plural}[/{name}]`（nodes/namespaces/...）。 */
	function clusterPath(plural, name) {
		const base = "/v1/" + String(plural);
		return name == null || name === "" ? base : base + "/" + encodeURIComponent(name);
	}

	// 默认命名空间引导（#162）。
	//
	// 全新浏览器（清过缓存 / 换了设备）第一次打开页面时 scope 是空的；没有
	// scope 就拼不出 v4 路径，页面直接空白。这里在缺省时拉一次
	// `GET /v1/namespaces`，从 `items[].metadata.name` 里取 `default`（没有就取
	// 第一项）存进 scope。
	//
	// v4 严格：`items` 非数组（裸数组 / `{namespaces:[]}`）视为失败，不静默回退
	// 旧形状；失败不缓存（后端刚起来时下一次请求还能再试）。失败不阻塞页面，
	// 也不 reject：`api()` 对 cluster 级路径也调本函数，引导请求挂了不该把节点 /
	// 命名空间这类不需要 scope 的读面一起拉黑。失败原因存在 `scopeGuideError`，
	// 由 `nsPath()` 把它当可显示错误抛上去（#611：连不上服务端不等于「还没有确定
	// 命名空间」）。
	let scopeReady = null;
	let scopeGuideError = null;
	function ensureScope() {
		// 所有 ns 路径/请求的唯一入口：先对齐 URL 的显式 namespace，再判断要不要引导。
		adoptUrlNamespace();
		/* 全部模式页：scope 就是「全部」，既没有可引导的默认 ns，也不许写盘。
		 * 短路成 resolved 后，页面的 `await ready()` 变成彻底无副作用的一行
		 * （否则全新浏览器第一帧就会把 default 写进 scope，其他页面被动跟随）。 */
		if (scopeAllMode) return Promise.resolve(scope);
		if (scopeNamespace()) return Promise.resolve(scope);
		if (scopeReady) return scopeReady;
		scopeReady = apiFetch("/v1/namespaces", null)
			.then((r) => {
				if (r.ok) return r.json().then((j) => ({ body: j }));
				return r
					.json()
					.then(
						(j) => ({ error: apiError(r.status, j, responseRequestID(r)) }),
						() => ({ error: apiError(r.status, null, responseRequestID(r)) }),
					);
			})
			.then((out) => {
				if (out.error) {
					scopeReady = null;
					scopeGuideError = out.error;
					return scope;
				}
				const j = out.body;
				if (!j || !Array.isArray(j.items)) {
					// 畸形列表：不能当成空列表，也不能缓存这次结果
					scopeReady = null;
					return scope;
				}
				const names = j.items
					.map((it) => (it && it.metadata ? it.metadata.name : null))
					.filter((n) => typeof n === "string" && n);
				if (!names.length) {
					scopeGuideError = null;
					return scope;
				}
				saveScope({
					namespace: names.indexOf("default") >= 0 ? "default" : names[0],
				});
				scopeGuideError = null;
				return scope;
			})
			.catch((err) => {
				// 失败不缓存：下一次请求还能再试（后端刚起来时常见）
				scopeReady = null;
				/* 不判 instanceof：跨 realm 的 Error（iframe / vm）也要原样留下，
				 * errorKind 靠 message 才认得出「连不上服务端」。 */
				scopeGuideError =
					err && typeof err === "object"
						? err
						: new Error(String(err == null ? "" : err));
				return scope;
			});
		return scopeReady;
	}

	/** `ready()`：页面在拼 ns 路径、渲染 ns 相关数据前先 `await ready()`。 */
	async function ready() {
		const gate = await bootMe();
		if (gate.status === 401) return scope;
		return ensureScope();
	}

	/* ---------- 图渲染库就绪（唯一事实源）----------
	 *
	 * 图库（flograph → graphs）由 layout 的 graph-libs 槽位以
	 * **defer** 引入：规范上在「文档解析完成之后、DOMContentLoaded 之前」按文档顺序
	 * 执行。本文件是解析期执行的非 defer 脚本（base.html 里必须如此——页面脚本一被
	 * 解析就调 t()/mountLayout()），所以**在这里**挂 DCL 监听才是安全的：只有解析期
	 * 挂上的监听才能区分「readyState 已是 interactive、defer 还没跑完」（该等）和
	 * 「DCL 已经发过」（才说明库真缺）—— 后者再挂监听会永远等不到。
	 *
	 * 事故（TRACE-STARTUP / SOURCE-STARTUP）：页面在 fetch 续体里同步读
	 * `window.AnotifyGraphs`。Trace 响应 132ms 就回、DCL 152ms 才到，于是画出
	 * 「图组件未加载」；SOURCE 页同构（API 命中缓存/弱网时 100% 复现）。
	 *
	 * 页面唯一需要做的：解析期调一次 `expectGraphics()`（声明「本页会画图」），
	 * 画图处 `const G = await graphLib(文案)`。页面**不得**直接读 window.AnotifyGraphs
	 * （scripts/check-graph-access.mjs 会拦）。
	 */
	let graphicsGate = null;

	/** 解析期声明本页会画图：把「等 defer 图库执行完」的门闩挂上（幂等）。 */
	function expectGraphics() {
		if (graphicsGate) return;
		graphicsGate =
			document.readyState === "loading"
				? new Promise((resolve) =>
						document.addEventListener("DOMContentLoaded", () => resolve(), { once: true }),
					)
				: Promise.resolve();
	}

	/**
	 * 取图库：等 defer 库执行完再读，缺库抛**可显示**错误（reason=graph_unavailable）。
	 *
	 * 重试天然成立：门闩 resolved 之后再调，只是重新读一次 window.AnotifyGraphs，
	 * 那时库可能已经在（脚本晚到）——不需要第二个 Promise，也不需要轮询。
	 */
	async function graphLib(message) {
		const err = new Error(message || "图组件未加载，请重新加载。");
		err.reason = "graph_unavailable";
		if (!graphicsGate) {
			/* 页面忘了在解析期声明：不许在这里现挂门闩 —— 此刻可能正处于
			 * 「interactive 但 defer 未执行」的窗口，现挂会直接判成「已就绪」。
			 * 宁可显式报错（可见、可重试），也不把竞态放回页面。 */
			err.code = "graph_barrier_missing";
			throw err;
		}
		await graphicsGate;
		const lib = window.AnotifyGraphs;
		if (lib) return lib;
		throw err;
	}

	/**
	 * 页面数据入口（ns 私有资源）：**先**引导 scope，**再**拼路径发请求。
	 *
	 * 直接写 `api(nsPath("capabilities"))` 是错的：参数先于 `api()` 求值，
	 * scope 还没引导就已经抛 `namespace_required`。这里把顺序固定住；
	 * 引导失败不兜底 —— 拿不到命名空间时 `nsPath()` 照常抛可显示错误。
	 */
	async function nsApi(plural, name, opts) {
		await ensureScope();
		return api(nsPath(plural, name), opts);
	}

	/** 列表版 `nsApi`：先引导 scope，再 GET `KindList`（严格 `items[]` 校验）。
	 *
	 * `limit=500` 是显式的，不是装饰：#377 给 8 个列表接口加了 keyset 分页、
	 * 缺省 limit=50。这里的调用方（能力/源/拓扑）要的是**整份列表**去计数与建图，
	 * 跟着缺省走就会在第 51 项上静默截断 —— 计数变假、拓扑少节点，而且不报错。
	 * 分页是给"列表页"用的；这里显式要上限，行为和加接口之前一致。 */
	const NS_LIST_LIMIT = 500;

	async function nsList(plural) {
		await ensureScope();
		const list = await apiList(nsPath(plural) + "?limit=" + NS_LIST_LIMIT);
		list.truncated = list.items.length >= NS_LIST_LIMIT;
		list.limit = NS_LIST_LIMIT;
		return list;
	}

	/**
	 * loadSourceTopology —— 「一个源的配置拓扑」的唯一异步入口。
	 *
	 * 三个页面（首页「最新事件链路」/ 链路页 / 源详情页）都要把「源 + 能力表」喂给
	 * `AnotifyGraphs.sourceTopology`。**取数与降级规则只写这一份**，页面不要再各抄一遍：
	 *   · 取源走**列表**（源已删 / trace 来自未知源时，单条 GET 会打一条 4xx，
	 *     而"页面不该有失败请求"是观测断言里的硬约束）；
	 *   · 拿不到源 / 图库未加载 → 返回 null，调用方退回"只画执行链"：
	 *     不白屏，也不编造一条不存在的拓扑。
	 *
	 * @param {string} name 源名（metadata.name）
	 * @param {{sources?: Array, capabilities?: Array, edges?: Array}} [opts]
	 *        已经取到的资源（源详情页手上就有），省掉重复请求；缺省时自己拉。
	 * @returns {Promise<{nodes: Array, edges: Array, truncated: boolean}|null>}
	 */
	async function loadSourceTopology(name, opts) {
		const o = opts || {};
		const wanted = String(name == null ? "" : name).trim();
		if (!wanted) return null;
		const graphs = window.AnotifyGraphs;
		if (!graphs || typeof graphs.sourceTopology !== "function") return null;
		const asItems = (res) => (Array.isArray(res) ? res : itemsOf(res));
		try {
			const [sources, capabilities] = await Promise.all([
				o.sources ? asItems(o.sources) : nsList("sources").then(asItems),
				o.capabilities ? asItems(o.capabilities) : nsList("capabilities").then(asItems),
			]);
			const source = sources.find((s) => s && s.metadata && s.metadata.name === wanted) || null;
			if (!source) return null;
			return graphs.sourceTopology({ source, capabilities, edges: o.edges || [] });
		} catch (error) {
			return null;
		}
	}

	/* #611：错误体里的 message/error 可能是对象（网关把 `{"error":{...}}` 包一层），
	 * 直接 String() 会把 `[object Object]` 当「服务端原文」画进错误态。 */
	function statusText(raw) {
		if (raw == null) return "";
		if (typeof raw === "string") return raw;
		if (typeof raw !== "object") return String(raw);
		if (typeof raw.message === "string" && raw.message) return raw.message;
		try {
			const text = JSON.stringify(raw);
			return text.length > 200 ? text.slice(0, 200) + "…" : text;
		} catch (e) {
			return "";
		}
	}

	// apiError 把 v4 的 `Status` 错误体摊平成 Error 上的字段：
	//	 err.status / code / reason / message / details / currentResourceVersion。
	// `err.message` 同时保留在 `err.detail`（老页面/保留域仍在读 detail）。
	// 非 Status 的响应体（网关错误页、旧式 `{error}`）不伪造 reason，只留原文。
	function apiError(status, body, requestId) {
		const st = body && typeof body === "object" ? body : null;
		const isStatus = !!st && (st.kind === "Status" || typeof st.reason === "string");
		const rawMessage = st ? statusText(st.message != null ? st.message : st.error) : "";
		const message = rawMessage.replace(/^auth:\s*/, "");
		const err = new Error(message || "HTTP " + status);
		err.status = status;
		err.detail = message;
		// #378：错误详情可复制 —— 把服务端的 request_id 一并留在错误对象上。
		// 中枢在 accessLog 里把它同时写进访问日志和 `X-Request-Id` 响应头（#806）；
		// 这里仍是「有就用」：网关/反向代理若改写或补齐这个头，前端零改动。
		if (requestId) err.requestId = String(requestId);
		if (isStatus) {
			err.code = st.code != null ? st.code : status;
			err.reason = st.reason || "";
			err.details = st.details || null;
			const cur = st.details && st.details.current;
			err.currentResourceVersion = (cur && cur.resourceVersion) || null;
			// Status.details 里若带 requestId，同样收下（同一条「有就用」）。
			if (!err.requestId && st.details && st.details.requestId) {
				err.requestId = String(st.details.requestId);
			}
		}
		if (st && Array.isArray(st.warnings)) err.warnings = st.warnings;
		return err;
	}

	// 读失败一律当作“没有”：它只影响详情里的一行，不影响错误本身的语义。
	function responseRequestID(res) {
		try {
			const h = res && res.headers;
			if (!h || typeof h.get !== "function") return "";
			return h.get("X-Request-Id") || h.get("X-Request-ID") || "";
		} catch (e) {
			return "";
		}
	}

	/**
	 * loginHref 生成登录页链接（#378）：页名走白名单、查询串只允许安全字符，防 open redirect。
	 */
	function loginHref() {
		const known = Array.isArray(window.AnotifyPages) ? window.AnotifyPages : [];
		const name = location.pathname.split("/").pop();
		const page = known.includes(name) ? name : "index.html";
		// 保留查询串（如推送深链 ?msg=<id>），登录后仍能跳到目标消息。
		const qs = /^[?][\w\-=&%.]*$/.test(location.search) ? location.search : "";
		return "login.html?next=" + encodeURIComponent(page + qs);
	}

	/**
	 * redirectToLogin 跳登录页。
	 * 只由 api() 在**首个** 401 时调用一次（并发请求不会互相打断同一个导航）。
	 */
	function redirectToLogin() {
		location.href = loginHref();
	}

	// 一次 401 只跳一次登录页：并发请求各自拿到 401，重复写 location.href 会让浏览器
	// 反复取消/重启同一个导航（net::ERR_ABORTED）。首个 401 负责跳转，其余只抛错。
	let loginRedirecting = false;

	const API_TIMEOUT_MS = 30000;

	function apiTimeoutMs(asked) {
		if (typeof asked !== "number" || !Number.isFinite(asked) || asked < 0) return API_TIMEOUT_MS;
		return asked;
	}

	async function apiFetch(path, init, asked, consume) {
		const timeoutMs = apiTimeoutMs(asked);
		const o = Object.assign({ credentials: "include" }, init);
		const caller = o.signal;
		const controller = typeof AbortController === "function" ? new AbortController() : null;
		const onCallerAbort = () => controller.abort();
		let timedOut = false;
		let timer = null;
		if (controller && timeoutMs > 0) {
			timer = setTimeout(() => {
				timedOut = true;
				controller.abort();
			}, timeoutMs);
		}
		if (controller) {
			if (caller) {
				if (caller.aborted) controller.abort();
				else if (caller.addEventListener) caller.addEventListener("abort", onCallerAbort);
			}
			o.signal = controller.signal;
		}
		try {
			const res = await fetch(path, o);
			return consume ? await consume(res) : res;
		} catch (err) {
			if (!timedOut) throw err;
			const timeout = new Error(
				t("common.err.msg.timeout", { seconds: String(Math.max(1, Math.round(timeoutMs / 1000))) }, "等待 {seconds} 秒没有响应"),
			);
			timeout.status = 0;
			timeout.reason = "Timeout";
			throw timeout;
		} finally {
			if (timer) clearTimeout(timer);
			if (caller && caller.removeEventListener) caller.removeEventListener("abort", onCallerAbort);
		}
	}

	// 会话门闩（#592）：先取一次 me，401 立即跳登录页，不让页面白打四条 401。
	function bootMe() {
		if (!isAuthedPage) return Promise.resolve({ status: 0, me: null });
		if (meGate) return meGate;
		meGate = apiFetch("/v1/auth/me", null, API_TIMEOUT_MS)
			.then(async (res) => {
				if (res.status === 401) {
					if (!loginRedirecting) {
						loginRedirecting = true;
						redirectToLogin();
					}
					return { status: 401, me: null };
				}
				if (!res.ok) return { status: res.status, me: null };
				return { status: res.status, me: await res.json().catch(() => null) };
			})
			.catch(() => {
				meGate = null;
				return { status: 0, me: null };
			});
		return meGate;
	}

	let meGate = null;

	/**
	 * api 是页面访问后端的唯一入口：会话门闩、首个 401 跳转去抖、Status 拆解、requestId、204/空体都在这里。
	 * `raw: true` 时不解析也不按状态码抛错，回传 `{ res, status }` —— 给要读 text()/blob()/响应头
	 * 或要按状态码分支的调用点（#938）；这类点再给 `read: (res) => res.text()` 就让正文也在超时窗口内读完，失败按 errorFrom(res) 折错。超时默认 30s（#1117），`timeoutMs: 0` 表示这一次不限时。
	 */
	async function api(path, opts) {
		// 写入口按 Content-Type 判 415（#919）：带 body 的调用默认按 JSON 发，显式给了头的不动。
		const o = Object.assign({}, opts);
		const raw = !!o.raw;
		const read = typeof o.read === "function" ? o.read : null;
		const asked = o.timeoutMs;
		delete o.raw;
		delete o.read;
		delete o.timeoutMs;
		if (o.body != null && !(o.headers && (o.headers["Content-Type"] || o.headers["content-type"]))) {
			o.headers = Object.assign({ "Content-Type": "application/json" }, o.headers || {});
		}
		const gate = await bootMe();
		if (gate.status === 401) {
			const unauthorized = new Error("HTTP 401");
			unauthorized.status = 401;
			throw unauthorized;
		}
		// scope 引导顺手做一次（cluster 路径、保留域页面也受益；ensureScope 内部
		// 已 catch，不会 reject）。但它**改不了已经求值过的 path** —— ns 私有资源
		// 必须走 `nsApi`/`nsList`，先引导再拼路径。公开页没有会话，引不出 scope。
		if (isAuthedPage) await ensureScope();
		return apiFetch(path, o, asked, (res) => settleResponse(res, raw, read));
	}

	async function settleResponse(res, raw, read) {
		// 401 = 未登录/会话过期：**首个** 401 负责跳登录页（见 loginRedirecting），
		// 不是“后端未连接”：如实跳转，不伪造数据。raw 模式由调用方判（登录页要读 401 的正文）。
		if (res.status === 401) {
			if (isAuthedPage && !loginRedirecting) {
				loginRedirecting = true;
				redirectToLogin();
			}
			if (!raw) {
				// 401 也是一个**可分类的错误**（#378）：带上 status / requestId，
				// 页面把它交给 loadErrorNode 时能落到「登录已过期」而不是「请求失败」。
				const unauthorized = new Error("HTTP 401");
				unauthorized.status = 401;
				const rid = responseRequestID(res);
				if (rid) unauthorized.requestId = rid;
				throw unauthorized;
			}
		}
		if (raw) {
			const out = { res, status: res.status };
			if (read) out.body = await read(res);
			return out;
		}
		if (!res.ok) throw await errorFrom(res);
		// 204 No Content / 205 Reset Content 没有响应体（v4 的 DELETE 一律 204，见
		// internal/server/resource_*.go 的 `WriteHeader(http.StatusNoContent)`）。
		// 无条件 `res.json()` 会抛 SyntaxError，把一次**成功**的删除变成页面报错、
		// 列表不刷新（source-actions 的删除分支就是这么红的）。
		if (res.status === 204 || res.status === 205) return null;
		// 其它成功状态也允许「无内容」：先读原文，空体给 null 而不是解析失败；
		// 有体但不是 JSON（网关的 text/plain 200）同样按无内容处理，不伪造资源。
		const text = typeof res.text === "function" ? await res.text() : "";
		if (text.trim() === "") return null;
		try {
			return JSON.parse(text);
		} catch (e) {
			const err = new Error("HTTP " + res.status + " 响应不是合法 JSON");
			err.status = res.status;
			err.detail = text;
			err.cause = e;
			throw err;
		}
	}

	/** errorFrom 把 raw 模式拿到的 Response 折成 api() 同形状的错误（status / reason / message / details / requestId）。 */
	async function errorFrom(res, body) {
		let parsed = body;
		if (parsed === undefined) {
			try {
				parsed = await res.json();
			} catch (e) {
				/* 非 JSON（网关错误页、二进制体）：不伪造 reason，只留状态码 */
			}
		} else if (typeof parsed === "string") {
			try {
				parsed = JSON.parse(parsed);
			} catch (e) {
				parsed = null;
			}
		}
		return apiError(res && res.status, parsed, responseRequestID(res));
	}

	/* ---------- 当前用户 / 登出 ---------- */
	async function loadMe() {
		if (isAuthedPage) {
			const gate = await bootMe();
			return gate.me;
		}
		try {
			return await api("/v1/auth/me");
		} catch {
			return null;
		}
	}

	async function logout() {
		try {
			await apiFetch("/v1/auth/logout", { method: "POST" }, API_TIMEOUT_MS);
		} catch {
			/* 忽略网络错误，仍跳登录页 */
		}
		location.href = "login.html";
	}

	/* #715：服务端没有「恢复码已确认」这个字段，确认位只落本机；值 = 确认时的用户名，
	   读不到或换了用户都按未确认处理（宁可多提醒一次，也不把没保存的人当成已保存）。 */
	const RECOVERY_ACK_KEY = "anotify.recovery-ack";
	function recoveryAcked(username) {
		const want = String(username || "").trim().toLowerCase();
		if (!want) return false;
		try {
			const got = String(localStorage.getItem(RECOVERY_ACK_KEY) || "");
			return got.trim().toLowerCase() === want;
		} catch {
			return false;
		}
	}
	function ackRecoveryCodes(username) {
		const name = String(username || "").trim().toLowerCase();
		if (!name) return false;
		try {
			localStorage.setItem(RECOVERY_ACK_KEY, name);
			return true;
		} catch {
			return false;
		}
	}
	function forgetRecoveryAck() {
		try {
			localStorage.removeItem(RECOVERY_ACK_KEY);
		} catch {}
	}

	/* ---------- 小工具 ---------- */
	/* 剪贴板只有一个失败口：调用方拿到 true/false 再决定文案，不抛未捕获 rejection。
	 * 非安全上下文（http + 非 localhost）下 `navigator.clipboard` 根本不存在（#611）。 */
	function clipWrite(text) {
		return new Promise((resolve) => {
			try {
				if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
					navigator.clipboard.writeText(text).then(
						() => resolve(true),
						() => resolve(false),
					);
					return;
				}
			} catch (e) {
				/* 落到 false */
			}
			resolve(false);
		});
	}

	/* #611：复制失败时把文本选中，用户 Ctrl+C 就能救回来（按钮文案只说「手动选择复制」）。
	 * 容器是 1px 透明框（ui.css .copy-fallback）：不占位、不闪，选区就是那段文本。 */
	function selectCopyFallback(text) {
		try {
			let box = document.getElementById("copy-fallback-text");
			if (!box) {
				box = el("pre", {
					id: "copy-fallback-text",
					class: "copy-fallback",
					"aria-hidden": "true",
				});
				document.body.append(box);
			}
			box.textContent = text == null ? "" : String(text);
			const range = document.createRange();
			range.selectNodeContents(box);
			const sel = window.getSelection();
			if (!sel) return;
			sel.removeAllRanges();
			sel.addRange(range);
		} catch (e) {
			/* 选区不可用（无 Range 的环境）：至少按钮已报失败 */
		}
	}

	function clearCopyFallback() {
		const box = document.getElementById("copy-fallback-text");
		if (box) box.remove();
	}

	// copyText 的第二个参数：函数 = 取文本的闭包，字符串 = 文本本身；第三个参数（可选）是写剪贴板失败时的手工兜底（默认 #611 的 1px 选区，#598④ 的恢复码弹层由页面传入）。
	// #584 之前字符串被当成 CSS 选择器（document.querySelector(getText).innerText），
	// 命令文本不是合法选择器 → SyntaxError、剪贴板没内容。别把选择器分支加回来。
	function copyText(btn, getText, onFail) {
		const text = typeof getText === "function" ? getText() : getText;
		const idle = btn.dataset.copyIdle || btn.textContent;
		btn.dataset.copyIdle = idle;
		clipWrite(text).then((ok) => {
			if (!ok) {
				if (typeof onFail === "function") onFail(text);
				else selectCopyFallback(text);
			}
			btn.textContent = ok
				? t("common.copy.copied", "已复制 ✓")
				: t("common.copy.failed", "复制失败，请手动选择复制");
			setTimeout(() => (btn.textContent = idle), 1500);
		});
	}

	/* 共享 toast（#anotify-toast-host）：时序/位置/层级都在 ui.css，这里只给类名，reduce 下直接 remove。
	 * #378：错误不走自动退场（3.6s 读不完也复制不到），改走持久可关的 errorBar()，成功/警告照旧。 */
	function toastExitMs() {
		const raw = getComputedStyle(document.documentElement)
			.getPropertyValue("--dur-mid")
			.trim();
		return parseFloat(raw) || 160;
	}

	function toastHost() {
		let host = document.getElementById("anotify-toast-host");
		if (!host) {
			host = el("div", {
				id: "anotify-toast-host",
				class: "anotify-toast-host",
			});
			/* 容器是 `left:50%` + translateX(-50%) 且没有 width：**可用宽度只剩视口的一半**
			 * （fixed 定位下 left 之后的空间才是可用宽度）。短 toast 看不出来，但错误条的
			 * 长文案会在 390 屏上被压成一列一个字。给容器一个明确的宽度，子元素仍然各自
			 * 收缩到内容宽度（align-items:center 不拉伸）。 */
			host.setAttribute("style", "width: calc(100vw - 32px); max-width: 560px");
			document.body.append(host);
		}
		return host;
	}

	/* ---------- 错误详情：一份可复制的纯文本 ----------
	 * 只取有语义的字段（message / status / reason / requestId）。
	 * 不 stringify 整个错误对象：它可能含 URL、堆栈甚至请求体。 */
	function detailLines(value) {
		if (value == null) return [];
		if (typeof value !== "object") {
			const text = String(value).trim();
			return text ? [text] : [];
		}
		const out = [];
		if (typeof value.message === "string" && value.message.trim()) out.push(value.message.trim());
		else if (typeof value.detail === "string" && value.detail.trim()) out.push(value.detail.trim());
		if (value.status) out.push("status: " + value.status);
		if (value.reason) out.push("reason: " + String(value.reason));
		if (value.requestId) out.push("requestId: " + String(value.requestId));
		return out;
	}

	function copyButton(text, label, cls) {
		const idle = label || t("common.err.copy", "复制详情");
		const btn = el("button", { type: "button", class: cls || "btn btn-ghost btn-sm", text: idle });
		// e2e / 无障碍都靠这个钩子找「复制详情」，不靠文案（四语言文案各不相同）。
		btn.setAttribute("data-copy-details", "");
		const reset = () => setTimeout(() => (btn.textContent = idle), 1500);
		btn.addEventListener("click", () => {
			const ok = () => {
				btn.textContent = t("common.copy.copied", "已复制 ✓");
				reset();
			};
			const fail = () => {
				btn.textContent = t("common.copy.failed", "复制失败，请手动选择复制");
				selectCopyFallback(text);
				reset();
			};
			clipWrite(text).then((done) => (done ? ok() : fail()));
		});
		return btn;
	}

	/* #645：fieldMap 的键是去掉 `spec.` 前缀的文档路径，值是控件 id / 选择器；前缀命中即可。
	 * 命中 → aria-invalid + 红框 + 下一行 message（第一条 focus），没命中留在 rest[]；message 原样展示（`create source: ` 这类定位前缀由后端 `sourceConfigMessage` 剪，前端再抄一张表就是第二份真相）。 */
	const CAUSE_MARKS = new WeakMap();
	const CAUSE_HINT_ATTR = "data-cause-for";
	let CAUSE_SLOT_SEQ = 0;

	/* 标题按动作走：同一份清单挂在保存与试运行两个入口上，试运行失败不能冒「保存失败」；0 条本来就没清单（调用点先数条数）。 */
	const CAUSE_TITLES = {
		save: ["common.save_failed_fields", "保存失败：{n} 处需要修改"],
		preview: ["sources.v4.preview_failed_fields", "计划预览失败：{n} 处需要修改"],
	};

	function causeTitle(action, n) {
		const entry = CAUSE_TITLES[action] || CAUSE_TITLES.save;
		return t(entry[0], { n: String(n) }, entry[1]);
	}

	const causeText = (message) => (message == null ? "" : String(message).trim());

	function causeFieldKey(field) {
		const raw = field == null ? "" : String(field).trim();
		return raw.startsWith("spec.") ? raw.slice(5) : raw;
	}

	function fieldStep(map, field) {
		const key = causeFieldKey(field);
		let hit = "";
		for (const name of Object.keys(map || {})) {
			const nested = key === name || key.startsWith(name + ".") || key.startsWith(name + "[");
			if (nested && name.length > hit.length) hit = name;
		}
		return (hit && Number(map[hit])) || 0;
	}

	function causeMapKey(map, path) {
		let hit = "";
		for (const key of Object.keys(map || {})) {
			if (!key) continue;
			const nested =
				path === key || path.startsWith(key + ".") || path.startsWith(key + "[");
			if (nested && key.length > hit.length) hit = key;
		}
		return hit;
	}

	function causeControl(root, target) {
		if (!target) return null;
		if (typeof target !== "string") return target.nodeType ? target : null;
		const selector =
			target.startsWith("#") || target.startsWith("[")
				? target
				: '[id="' + target.replace(/["\\]/g, "\\$&") + '"]';
		try {
			return root.querySelector(selector) || document.querySelector(selector);
		} catch (e) {
			return null;
		}
	}

	function causeLabel(root, control, fallback) {
		const id = control && control.id ? String(control.id) : "";
		let label = null;
		if (id) {
			try {
				label = root.querySelector(
					'label[for="' + id.replace(/["\\]/g, "\\$&") + '"]',
				);
			} catch (e) {
				label = null;
			}
		}
		if (!label && control && typeof control.closest === "function") {
			const field = control.closest(".field");
			if (field) label = field.querySelector(".field-label");
		}
		const text = label ? String(label.textContent || "").trim() : "";
		const aria = control && control.getAttribute ? control.getAttribute("aria-label") : "";
		return text || String(aria || "").trim() || fallback || "";
	}

	function clearCauseMarks(root) {
		const marks = CAUSE_MARKS.get(root);
		if (!marks) return;
		for (const mark of marks) {
			mark.control.removeAttribute("aria-invalid");
			mark.control.classList.toggle("is-invalid", mark.hadInvalid);
			if (mark.created) mark.hint.remove();
			else {
				mark.hint.textContent = mark.prev.text;
				mark.hint.classList.toggle("hidden", mark.prev.hidden);
			}
		}
		CAUSE_MARKS.delete(root);
	}

	/* 标记按 root 存在 WeakMap 里，不随表单值重置消失：打开/关闭编辑器必须显式收掉上一轮。 */
	function clearCauses(root) {
		clearCauseMarks(root && root.querySelector ? root : document);
	}

	function markCause(root, control, message) {
		const id = control.id ? String(control.id) : "";
		let hint = null;
		if (id) {
			try {
				hint = root.querySelector('[id="' + id.replace(/["\\]/g, "\\$&") + '-error"]');
			} catch (e) {
				hint = null;
			}
		}
		const slot = id || "slot-" + ++CAUSE_SLOT_SEQ;
		if (!hint) hint = root.querySelector("[" + CAUSE_HINT_ATTR + '="' + slot + '"]');
		const created = !hint;
		if (created) {
			hint = el("p", { class: "field-error", role: "alert" });
			hint.setAttribute(CAUSE_HINT_ATTR, slot);
			if (typeof control.after === "function") control.after(hint);
			else if (control.parentElement) control.parentElement.append(hint);
		}
		const marks = CAUSE_MARKS.get(root) || [];
		marks.push({
			control,
			hint,
			created,
			hadInvalid: control.classList.contains("is-invalid"),
			prev: { text: hint.textContent, hidden: hint.classList.contains("hidden") },
		});
		CAUSE_MARKS.set(root, marks);
		control.setAttribute("aria-invalid", "true");
		control.classList.add("is-invalid");
		hint.textContent = message;
		hint.classList.remove("hidden");
	}

	function focusCause(control) {
		if (!control || typeof control.focus !== "function") return;
		try {
			control.focus({ preventScroll: true });
		} catch (e) {
			control.focus();
		}
		if (typeof control.scrollIntoView === "function") {
			control.scrollIntoView({ block: "center", inline: "nearest" });
		}
	}

	function applyCauses(root, err, fieldMap) {
		const host = root && root.querySelector ? root : document;
		const map = fieldMap && typeof fieldMap === "object" ? fieldMap : {};
		const causes = (
			err && err.details && Array.isArray(err.details.causes)
				? err.details.causes
				: []
		).filter((cause) => cause && typeof cause === "object");
		const out = { causes, fields: [], rest: [] };
		clearCauseMarks(host);
		const grouped = new Map();
		for (const cause of causes) {
			const key = causeFieldKey(cause.field);
			const control = key ? causeControl(host, map[causeMapKey(map, key)]) : null;
			if (!control) {
				out.rest.push({ cause, label: key });
				continue;
			}
			let entry = grouped.get(control);
			if (!entry) {
				entry = { control, label: causeLabel(host, control, key), messages: [] };
				grouped.set(control, entry);
			}
			const message = causeText(cause.message);
			if (message && !entry.messages.includes(message)) entry.messages.push(message);
			out.fields.push({ cause, control, label: entry.label });
		}
		for (const entry of grouped.values()) {
			markCause(host, entry.control, entry.messages.join("；"));
		}
		if (out.fields.length) focusCause(out.fields[0].control);
		return out;
	}

	function causeReport(err, result, opts) {
		const o = opts && typeof opts === "object" ? opts : {};
		const res =
			result && Array.isArray(result.causes)
				? result
				: applyCauses(document, err, null);
		const jump = (control) => {
			if (typeof o.jump === "function") o.jump(control);
			else focusCause(control);
		};
		const box = el("div", { class: "cause-report", role: "alert" });
		const title = el("p", { class: "cause-report-title" });
		title.textContent = causeTitle(o.action, res.causes.length);
		box.append(title);
		const fields = new Map((res.fields || []).map((item) => [item.cause, item]));
		const rest = new Map((res.rest || []).map((item) => [item.cause, item]));
		const list = el("ul", { class: "cause-report-list" });
		for (const cause of res.causes) {
			const hit = fields.get(cause);
			const missed = rest.get(cause);
			const label = (hit && hit.label) || (missed && missed.label) || "";
			const message = causeText(cause.message);
			const li = el("li");
			const row = hit
				? el("button", { type: "button", class: "cause-report-item" })
				: el("p", { class: "cause-report-item" });
			if (label) row.append(el("span", { class: "cause-report-field", text: label + "：" }));
			row.append(el("span", { text: message }));
			if (hit) {
				row.setAttribute("data-cause-jump", hit.control.id || "");
				row.addEventListener("click", () => jump(hit.control, hit.cause.field));
			}
			li.append(row);
			list.append(li);
		}
		if (res.causes.length) box.append(list);
		const raw = JSON.stringify(
			{
				status: err && err.status != null ? err.status : undefined,
				reason: err && err.reason ? err.reason : undefined,
				message: err && err.message ? causeText(err.message) : undefined,
				details: err && err.details ? err.details : undefined,
			},
			null,
			2,
		);
		if (raw !== undefined) {
			const fold = el("details", { class: "cause-report-raw" });
			fold.append(el("summary", null, t("common.save_failed_raw", "JSON 原文")));
			const pre = el("pre");
			const code = el("span");
			code.setAttribute("data-raw-content", "");
			code.textContent = raw;
			pre.append(code);
			fold.append(pre);
			fold.append(
				copyButton(
				raw,
				t("common.save_failed_copy", "复制"),
				"btn btn-ghost btn-sm",
			),
			);
			box.append(fold);
		}
		return box;
	}

	const ERROR_BAR_MAX = 4;

	/**
	 * errorBar 持久错误条（#378）：不自动退场，带「复制详情」与「关闭」。
	 *
	 * @param {string|object} value 文案，或一个错误对象（含 status/reason/requestId）
	 * @returns {HTMLElement}
	 */
	function errorBar(value) {
		const host = toastHost();
		const text =
			detailLines(value).join("\n") || t("common.request_failed", "请求失败");
		const bar = el("div", {
			class:
				"card notice-bar is-error tx-name flex items-center gap-3 px-4 py-3 text-sm shadow-2xl",
			role: "alert",
		});
		bar.setAttribute("data-error-bar", "");
		bar.append(
			el("span", { class: "dot", style: "background: var(--error)" }),
			el("span", { class: "notice-bar-text flex-1 min-w-0", text: text }),
		);
		const close = el("button", {
			type: "button",
			class: "btn btn-ghost btn-icon btn-sm",
			"aria-label": t("common.action.close", "关闭"),
			text: "×",
		});
		close.addEventListener("click", () => bar.remove());
		const actions = el("span", {
			class: "notice-bar-actions flex items-center gap-2",
		});
		actions.append(copyButton(text), close);
		bar.append(actions);
		host.append(bar);
		try {
			const open = host.querySelectorAll("[data-error-bar]");
			for (let i = 0; i < open.length - ERROR_BAR_MAX; i++) open[i].remove();
		} catch (e) {
			/* querySelectorAll 不可用（单测 sandbox）：不做条数限制 */
		}
		return bar;
	}

	function toast(msg, kind) {
		/* kind 归一化：error / err / danger（以及布尔 true）都按错误处理。
		 * 旧实现只认精确的 "error"，其他失败调用会落回绿点。 */
		const isError =
			kind === "error" || kind === "err" || kind === "danger" || kind === true;
		// #378：错误**不自动消失** —— 手动关闭 + 复制详情。
		if (isError) return errorBar(msg);
		const host = toastHost();
		const color = kind === "warn" ? "var(--warn)" : "var(--success)";
		const node = el(
			"div",
			{
				class:
					"card anotify-toast tx-name flex items-center gap-2.5 px-4 py-3 text-sm shadow-2xl" +
					(REDUCE_MOTION.matches ? "" : " is-in"),
				role: "status",
				style: "background: var(--bg-raise)",
			},
			el("span", { class: "dot", style: `background: ${color}` }),
			msg,
		);
		host.append(node);
		setTimeout(() => {
			if (REDUCE_MOTION.matches) {
				node.remove();
				return;
			}
			node.classList.remove("is-in");
			node.classList.add("is-out");
			setTimeout(() => node.remove(), toastExitMs());
		}, 3600);
		// 返回节点：单测据此断言「成功还是那条自动退场的 toast、错误走持久条」。
		return node;
	}

	function b64urlToBuf(b64) {
		const s = b64.replace(/-/g, "+").replace(/_/g, "/");
		const bin = atob(s + "=".repeat((4 - (s.length % 4)) % 4));
		const buf = new Uint8Array(bin.length);
		for (let i = 0; i < bin.length; i++) buf[i] = bin.charCodeAt(i);
		return buf.buffer;
	}
	function bufToB64url(buf) {
		const bytes = new Uint8Array(buf);
		let bin = "";
		for (const b of bytes) bin += String.fromCharCode(b);
		return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
	}

	const PLATFORM_META = {
		ios: { icon: "📱", label: "iOS Safari" },
		mac: { icon: "💻", label: "macOS" },
		win: { icon: "🖥️", label: "Windows" },
		android: { icon: "🤖", label: "Android" },
		other: { icon: "🌐", label: t("common.platform.browser", "浏览器") },
	};

	function detectPlatform() {
		const ua = navigator.userAgent || "";
		if (/iPhone|iPad|iPod/.test(ua)) return "ios";
		if (/Android/.test(ua)) return "android";
		if (/Mac OS X/.test(ua)) return "mac";
		if (/Windows/.test(ua)) return "win";
		return "other";
	}

	/* 时间格式化：全站唯一实现（#604）—— 列表走相对、详情走本地绝对、日期取本地、节点带 datetime/title */
	const MS_THRESHOLD = 1e11; // 秒 vs 毫秒：本仓 API 给秒，1e11 秒 = 5138 年，两个方向都不误判
	const RELATIVE_MAX_MS = 7 * 86400e3; // 相对时间上限：超过 7 天只说日期，「37 天前」既不准也没人读

	function pad2(n) {
		return (n < 10 ? "0" : "") + n;
	}

	function pageLang() { // 页面语言（<html lang>，用户主动选的），不是浏览器语言
		const root = typeof document === "undefined" ? null : document.documentElement;
		const lang = root && root.lang ? String(root.lang).trim() : "";
		return lang || "zh-CN";
	}

	function timeMs(value) { // 归一化到毫秒；解析不出来给 NaN（调用方原样显示，不静默吞掉）
		if (value == null || value === "") return NaN;
		if (Object.prototype.toString.call(value) === "[object Date]")
			return value.getTime();
		if (typeof value === "number")
			return Math.abs(value) >= MS_THRESHOLD ? value : value * 1000;
		return Date.parse(String(value));
	}

	function localParts(ms) {
		const d = new Date(ms);
		return {
			y: d.getFullYear(),
			mo: pad2(d.getMonth() + 1),
			d: pad2(d.getDate()),
			h: pad2(d.getHours()),
			mi: pad2(d.getMinutes()),
			s: pad2(d.getSeconds()),
		};
	}

	function localAbsolute(ms) { // 不调 toLocaleString：那是**浏览器** locale 的格式，/en/ + 中文浏览器会漂
		const p = localParts(ms);
		return p.y + "-" + p.mo + "-" + p.d + " " + p.h + ":" + p.mi + ":" + p.s;
	}

	function localDate(ms) { // 本地时区取年月日：切 ISO 串取的是 UTC 的日期（东八区早上 8 点前差一天）
		const p = localParts(ms);
		return p.y + "-" + p.mo + "-" + p.d;
	}

	function tzLabel(ms) { // 偏移按**那个时刻**算（夏令时不同），输出 UTC+08:00 这种固定宽度
		const off = -new Date(ms).getTimezoneOffset();
		const abs = Math.abs(off);
		return (
			"UTC" +
			(off < 0 ? "-" : "+") +
			pad2(Math.floor(abs / 60)) +
			":" +
			pad2(abs % 60)
		);
	}

	function isoUtc(ms) {
		return new Date(ms).toISOString().replace(/\.\d{3}Z$/, "Z");
	}

	function timeTitle(ms) { // 悬停的一句话：本地时间 + 时区 + UTC 原文
		const hint = t("common.time.tz_hint", { tz: tzLabel(ms) }, "（本地时间 {tz}）");
		return localAbsolute(ms) + " " + hint + " · " + isoUtc(ms);
	}

	let RELATIVE_FMT = null;
	function relativeFormat() {
		const lang = pageLang();
		if (RELATIVE_FMT && RELATIVE_FMT.lang === lang) return RELATIVE_FMT.fmt;
		let fmt;
		try {
			fmt = new Intl.RelativeTimeFormat(lang, { numeric: "auto" }); // 单复数与未来时态由它给
		} catch (e) {
			fmt = new Intl.RelativeTimeFormat("en", { numeric: "auto" }); // 老浏览器：退回英文，不炸整页
		}
		RELATIVE_FMT = { lang, fmt };
		return fmt;
	}

	function relativeText(ms) {
		const diff = Date.now() - ms; // >0 = 过去，<0 = 未来
		if (Math.abs(diff) < 60e3) return t("common.time.just_now", "刚刚");
		if (diff > RELATIVE_MAX_MS) return localDate(ms);
		const rtf = relativeFormat();
		const abs = Math.abs(diff);
		if (abs < 3600e3) return rtf.format(Math.round(-diff / 60e3), "minute");
		if (abs < 86400e3) return rtf.format(Math.round(-diff / 3600e3), "hour");
		return rtf.format(Math.round(-diff / 86400e3), "day");
	}

	function timeNode(value, opts) { // mode: relative（列表，默认）| absolute（详情字段）| date（只要日期）
		const o = opts || {};
		const empty = o.empty == null ? "—" : o.empty;
		const cls = o.class ? { class: o.class } : null;
		if (value == null || value === "") return el("span", Object.assign({ text: empty }, cls || {}));
		const ms = timeMs(value);
		if (Number.isNaN(ms))
			return el(
				"span",
				Object.assign(
					{
						title: t("common.time.unparsable", "无法解析的时间"),
						text: String(value),
					},
					cls || {},
				),
			);
		const node = el("time", cls);
		node.setAttribute("datetime", isoUtc(ms));
		node.setAttribute("title", timeTitle(ms));
		node.textContent =
			o.mode === "date"
				? localDate(ms)
				: o.mode === "absolute"
					? localAbsolute(ms)
					: relativeText(ms);
		return node;
	}

	function timeText(value, mode, empty) { // 字符串形态给 i18n 句子；能收节点的位置用 fmt.time
		if (value == null || value === "") return empty == null ? "—" : empty;
		const ms = timeMs(value);
		if (Number.isNaN(ms)) return String(value);
		if (mode === "date") return localDate(ms);
		if (mode === "relative") return relativeText(ms);
		return localAbsolute(ms);
	}

	const fmt = {
		time: timeNode,
		text: timeText,
		date: (value) => timeText(value, "date"),
		absolute: (value) => timeText(value, "absolute"),
		relative: (value) => timeText(value, "relative"),
		title: (value) => {
			const ms = timeMs(value);
			return Number.isNaN(ms) ? "" : timeTitle(ms);
		},
		ms: timeMs,
		tz: tzLabel,
	};

	function timeAgo(isoOrSec) { // 旧名字：调用点太多，语义没变（相对时间）
		return timeText(isoOrSec, "relative");
	}

	/* ---------- 下拉刷新（触屏 / standalone PWA 公共能力） ----------
	 * 各列表/详情页一行启用：mountPullRefresh(onRefresh)
	 * 仅在触屏设备或 display-mode: standalone 时激活，桌面浏览器不启用。
	 * 指示器 DOM 由本函数自建，调用页无需改 HTML；文案走 i18n
	 * ui.index.pull_hint / pull_ready / pull_loading / pull_done。
	 */
	function mountPullRefresh(onRefresh, opts) {
		if (typeof onRefresh !== "function") return;
		const isTouch =
			"ontouchstart" in window ||
			window.matchMedia("(pointer: coarse)").matches ||
			window.matchMedia("(display-mode: standalone)").matches ||
			window.navigator.standalone === true;
		if (!isTouch) return;

		const THRESHOLD = (opts && opts.threshold) || 70;
		const MAX = (opts && opts.max) || 110;

		/* 指示器 DOM（fixed 顶部，初始上移隐藏在视口外） */
		const spinner = icon(
			["M21 12a9 9 0 1 1-6.219-8.56"],
			"h-4 w-4 tx-meta transition-transform duration-200",
		);
		spinner.id = "pull-spinner";
		const textEl = el("span", {
			id: "pull-text",
			text: t("ui.index.pull_hint", "下拉刷新"),
		});
		const pill = el(
			"div",
			{
				class:
					"card tx-meta flex items-center gap-2 rounded-full px-4 py-2 text-xs backdrop-blur-sm",
			},
			spinner,
			textEl,
		);
		const indicator = el(
			"div",
			{
				id: "pull-indicator",
				/* 不用 -translate-y-full class：inline transform 会覆盖 class，
				   回弹要靠 inline 设回 -100% 才能隐藏 */
				class:
					"pointer-events-none fixed inset-x-0 top-0 z-[60] flex items-center justify-center transition-transform duration-200 ease-out",
				style: "transform: translateY(-100%)",
				"aria-hidden": "true",
			},
			pill,
		);
		document.body.append(indicator);

		const style = document.createElement("style");
		style.textContent =
			"@keyframes anotify-spin { to { transform: rotate(360deg); } }";
		document.head.append(style);

		let state = "idle"; /* idle | pulling | ready | loading */
		let startY = 0;
		let delta = 0;

		function setState(s) {
			state = s;
			const labels = {
				idle: t("ui.index.pull_hint", "下拉刷新"),
				pulling: t("ui.index.pull_hint", "下拉刷新"),
				ready: t("ui.index.pull_ready", "松开刷新"),
				loading: t("ui.index.pull_loading", "正在刷新…"),
				done: t("ui.index.pull_done", "已刷新"),
			};
			textEl.textContent = labels[s] || labels.idle;
			spinner.style.animation =
				s === "loading" ? "anotify-spin 0.8s linear infinite" : "";
		}

		function applyOffset(offset) {
			/* offset<=0 → 隐藏在视口外（-100%）；否则跟手下移 */
			indicator.style.transform =
				offset <= 0
					? "translateY(-100%)"
					: `translateY(${Math.max(0, offset)}px)`;
			if (state === "pulling" || state === "ready") {
				const ratio = Math.min(offset / THRESHOLD, 1);
				spinner.style.transform = `rotate(${ratio * 180}deg)`;
			}
		}

		async function trigger() {
			if (state === "loading") return;
			setState("loading");
			applyOffset(THRESHOLD);
			try {
				await onRefresh();
				setState("done");
			} catch {
				setState("done");
			} finally {
				setTimeout(() => {
					applyOffset(0);
					spinner.style.transform = "";
					setTimeout(() => setState("idle"), 200);
				}, 400);
			}
		}

		document.addEventListener(
			"touchstart",
			(e) => {
				if (state === "loading") return;
				if (window.scrollY > 0) return;
				startY = e.touches[0].clientY;
				delta = 0;
				setState("pulling");
			},
			{ passive: true },
		);

		document.addEventListener(
			"touchmove",
			(e) => {
				if (state !== "pulling" && state !== "ready") return;
			delta = e.touches[0].clientY - startY;
				if (delta <= 0) {
					applyOffset(0);
					return;
			}
				if (e.cancelable) e.preventDefault();
				const damped =
					delta < MAX ? delta : MAX + (delta - MAX) * 0.3;
				applyOffset(Math.min(damped, MAX + 20));
				if (damped >= THRESHOLD) {
					if (state !== "ready") {
						setState("ready");
						if (navigator.vibrate) navigator.vibrate(10);
					}
				} else if (state === "ready") {
					setState("pulling");
				}
			},
			{ passive: false },
		);

		document.addEventListener("touchend", () => {
			if (state === "ready") {
				trigger();
			} else if (state === "pulling") {
				applyOffset(0);
				spinner.style.transform = "";
				setTimeout(() => setState("idle"), 200);
			}
		});

		return { trigger };
	}

	/* 主题 API（契约 §4.3）：get() 返回**模式**（auto|dark|light），不是解析后的
	 * 主题（dark|light）——调用方想知道的是“用户选了什么”，不是“今天渲染成什么”。 */
	const themeApi = {
		get: () => readThemeMode(),
		set: (mode) => applyTheme(mode, true),
		cycle: () => cycleTheme(),
	};

	function sourceKindLabel(kind) { // 唯一真源：四份 locale 的 sources.kind.<kind>；表里没有的 kind 回落原值（宁可露出英文，也不要空白）
		const raw = kind == null ? "" : String(kind).trim();
		if (!raw) return "—";
		return t("sources.kind." + raw, raw);
	}

	/**
	 * capLabel 统一决定"能力在界面上怎么显示"。
	 *
	 * 一个地方决定，所有页面照用 —— 否则 capabilities/edges/sources/图
	 * 各拼各的，用户给能力取了名字却只有某一页生效，比不取还困惑。
	 *
	 * 规则：
	 *   displayName 有值 → 「分析 PR」（干净、给人读）
	 *   displayName 为空 → 「analyze-pr@1」（回落到真名，不隐藏技术身份）
	 *
	 * 可选 withVersion=true 时，有 displayName 也带上 @版本 ——
	 * 用在"必须区分版本"的地方（同一能力的 @1 和 @2 并存时）。
	 *
	 * @param {object} cap  能力对象 { name, version, displayName }
	 * @param {object} [opts]
	 * @param {boolean} [opts.withVersion] 有 displayName 时也追加 @version
	 * @param {boolean} [opts.withRaw]     有 displayName 时括号里补真名
	 */
	function capLabel(cap, opts) {
		if (!cap) return "";
		const o = opts || {};
		const raw = cap.name + (cap.version != null ? "@" + cap.version : "");
		const dn = (cap.displayName || "").trim();
		if (!dn) return raw;
		let out = dn;
		if (o.withVersion && cap.version != null) out += "@" + cap.version;
		if (o.withRaw) out += "（" + raw + "）";
		return out;
	}

	/* ---------- 错误分级（#378） ----------「我该怎么办」不是「HTTP 几」；裸 HTTP 码不上面，机器事实留在「复制详情」里。 */
	const ERROR_KINDS = [
		{
			id: "unauthorized",
			match: (s) => s === 401,
			title: () => t("common.err.title.unauthorized", "登录已过期"),
			hint: () =>
				t(
					"common.err.hint.unauthorized",
					"会话已失效。重新登录后会回到这一页。",
				),
			retry: false,
			login: true,
		},
		{
			id: "forbidden",
			match: (s) => s === 403,
			title: () => t("common.err.title.forbidden", "你没有权限执行这个操作"),
			hint: () =>
				t(
					"common.err.hint.forbidden",
					"这是权限，不是故障。命名空间内的资源找命名空间所有者，实例级设置找实例管理员。",
				),
			retry: false,
			// 403 不是死路：说清找谁之后，还得给一条能走的路。
			back: true,
		},
		{
			id: "not_found",
			match: (s) => s === 404,
			title: () => t("common.err.title.not_found", "找不到这个内容"),
			hint: () =>
				t(
					"common.err.hint.not_found",
					"可能已被删除，也可能链接里的名字不对。",
				),
			retry: true,
			retryLabel: () => t("common.err.reload", "重新加载"),
			back: true,
		},
		{
			// #803：409 先看 reason 再看状态码（首个匹配胜出）——被在飞任务挡住时「重新加载」永远不会成功。
			id: "in_flight_tasks",
			match: (s, reason) => s === 409 && reason === "in_flight_tasks",
			title: () => t("common.err.title.in_flight_tasks", "还有任务在跑"),
			hint: () =>
				t(
					"common.err.hint.in_flight_tasks",
					"这些任务跑完才能卸载它。现在就撤掉，用卸载时的「强制卸载」。",
				),
			retry: false,
			back: true,
		},
		{
			id: "conflict",
			match: (s) => s === 409,
			title: () => t("common.err.title.conflict", "内容已被别人改过"),
			hint: () =>
				t(
					"common.err.hint.conflict",
					"别人先改过它。重新加载拿到最新版本，再改一次。",
				),
			retry: true,
			retryLabel: () => t("common.err.reload", "重新加载"),
			back: true,
		},
		{
			id: "gone",
			match: (s) => s === 410,
			title: () => t("common.err.title.gone", "内容已过期"),
			hint: () =>
				t(
					"common.err.hint.gone",
					"已被清理或超过保留期，不会再恢复。",
				),
			retry: false,
			back: true,
		},
		{
			id: "throttled",
			match: (s) => s === 429,
			title: () => t("common.err.title.throttled", "操作太频繁"),
			hint: () =>
				t(
					"common.err.hint.throttled",
					"等一分钟再试；连续重试只会继续被拒。",
				),
			retry: true,
		},
		{
			id: "rejected",
			match: (s) => s >= 400 && s < 500,
			title: () => t("common.err.title.rejected", "请求没有被接受"),
			hint: () =>
				t("common.err.hint.rejected", "按提示改好输入再试一次。"),
			retry: true,
		},
		{
			id: "server",
			match: (s) => s >= 500,
			title: () => t("common.err.title.server", "服务端出错"),
			hint: () =>
				t(
					"common.err.hint.server",
					"不是你操作的问题。等几秒再重试；一直失败就把详情发给管理员。",
				),
			retry: true,
		},
		{
			id: "offline",
			match: () => false,
			title: () => t("common.err.title.offline", "连不上服务端"),
			hint: () =>
				t(
					"common.err.hint.offline",
					"检查网络，或服务端进程是否在运行，然后重试。",
				),
			retry: true,
		},
		{
			id: "local",
			match: (s, reason) =>
				!s && (reason === "local" || reason === "invalid_json"),
			title: () => t("common.err.title.local", "输入有误"),
			hint: () =>
				t(
					"common.err.hint.local",
					"请检查填写的内容后再试。",
				),
			retry: false,
		},
	];

	function localError(message) {
		const err = new Error(message == null ? "" : String(message));
		err.local = true;
		err.reason = "local";
		return err;
	}

	function isLocalError(err) {
		return !!(
			err &&
			typeof err === "object" &&
			(err.local === true || err.name === "SyntaxError")
		);
	}

	/* errorKind 状态码 + reason + 原文 → 处境；无 status 时只有超时/原文像网络失败才叫「连不上」，显式本地错走本地分类，其余归「请求失败」。 */
	function errorKind(status, message, reason, local) {
		const s = Number(status) || 0;
		for (const kind of ERROR_KINDS) if (kind.match(s, reason)) return kind;
		if (!s && local) return ERROR_KINDS.find((k) => k.id === "local");
		if (
			!s &&
			(reason === "Timeout" ||
				/Failed to fetch|NetworkError|load failed|network error/i.test(message))
		)
			return ERROR_KINDS.find((k) => k.id === "offline");
		return {
			id: "failed",
			title: () => t("common.err.title.failed", "请求失败"),
			hint: () =>
				t(
					"common.err.hint.failed",
					"稍后再试；一直失败就把详情发给管理员。",
				),
			retry: true,
		};
	}

	/* 详情页 → 它的列表页（404/410 的「返回列表」落点）。
	 * 只收「有真实列表」的详情页；其余回落到首页。 */
	const LIST_OF = {
		// 源只读详情 → 源列表（404/410 的「返回列表」落点，见 loadErrorNode）。
		"source-detail.html": "sources.html",
		// 能力详情 → 能力列表（404/410 的「返回列表」落点，见 loadErrorNode）。
		"capability.html": "capabilities.html",
		"playbook.html": "playbooks.html",
		"release.html": "playbooks.html",
		"node.html": "nodes.html",
		"trace.html": "events.html",
		"task.html": "events.html",
	};

	function listHref() {
		const name = String(location.pathname || "").split("/").pop();
		const target = LIST_OF[name] || "index.html";
		let ns = "";
		try {
			ns = readScope().namespace || "";
		} catch (e) {
			ns = "";
		}
		const fallback = target + (ns ? "?namespace=" + encodeURIComponent(ns) : "");
		return listBackHref(target, { fallback, namespace: ns });
	}

	const LIST_MEMORY_KEY = "anotify.list.from"; // #585：列表状态 ⇄ URL（详情页「返回列表」据此带回筛选）
	const ONCE_PARAMS = ["deleted", "reinstall", "register"];

	function memoryUrl() {
		let params;
		try {
			params = new URLSearchParams(location.search);
		} catch (e) {
			return location.pathname || "";
		}
		for (const key of ONCE_PARAMS) params.delete(key);
		const qs = params.toString();
		return (location.pathname || "") + (qs ? "?" + qs : "");
	}

	function listMemory() {
		try {
			const raw = sessionStorage.getItem(LIST_MEMORY_KEY);
			const map = raw ? JSON.parse(raw) : null;
			return map && typeof map === "object" && !Array.isArray(map) ? map : {};
		} catch (e) {
			return {};
		}
	}

	function memoryHref(entry) {
		if (typeof entry === "string") return entry;
		if (entry && typeof entry === "object" && entry.url != null) return String(entry.url);
		return "";
	}

	function memoryScroll(entry) {
		const y = entry && typeof entry === "object" ? Number(entry.scrollY) : 0;
		return Number.isFinite(y) && y > 0 ? Math.round(y) : 0;
	}

	function scrollTopNow() {
		const y =
			typeof window === "undefined"
				? 0
				: Number(window.scrollY || window.pageYOffset || 0);
		return Number.isFinite(y) && y > 0 ? Math.round(y) : 0;
	}

	const RESUME_KEY = "anotify.reload.resume";
	const RESUME_TTL_MS = 60 * 1000;
	const RESUME_MAX_STEPS = 64;
	const RESUME_RETRY_MAX = 40;
	const RESUME_RETRY_MS = 200;
	const RESUME_CANCEL_EVENTS = ["wheel", "touchstart", "keydown", "pointerdown"];

	function resumePath(url) {
		if (!url) return memoryUrl();
		let params;
		try {
			params = new URLSearchParams(url.search || "");
		} catch (e) {
			return memoryUrl();
		}
		for (const key of ONCE_PARAMS) params.delete(key);
		const qs = params.toString();
		return String(url.pathname || "") + (qs ? "?" + qs : "");
	}

	function resumeNodePath(node) {
		const parts = [];
		let cur = node;
		for (let guard = 0; cur && cur.nodeType === 1 && guard < RESUME_MAX_STEPS; guard++) {
			const parent = cur.parentElement || cur.parentNode || null;
			if (!parent || !parent.children) break;
			let index = -1;
			for (let i = 0; i < parent.children.length; i++) {
				if (parent.children[i] === cur) {
					index = i;
					break;
				}
			}
			if (index < 0) break;
			parts.unshift(String(cur.tagName || "").toLowerCase() + ":" + index);
			if (parent === document.body) break;
			cur = parent;
		}
		return parts.join(">");
	}

	function resumeNodeAt(path) {
		let cur = document.body;
		if (!cur || !path) return null;
		for (const step of String(path).split(">")) {
			const at = step.lastIndexOf(":");
			if (at <= 0 || !cur.children) return null;
			const child = cur.children[Number(step.slice(at + 1))];
			if (!child) return null;
			if (String(child.tagName || "").toLowerCase() !== step.slice(0, at)) return null;
			cur = child;
		}
		return cur && cur !== document.body ? cur : null;
	}

	function resumeFocusKey(node) {
		if (!node || node.nodeType !== 1) return null;
		if (/^(body|html)$/i.test(String(node.tagName || ""))) return null;
		const key = {};
		const id = node.id ? String(node.id) : "";
		const act = node.getAttribute ? String(node.getAttribute("data-act") || "") : "";
		if (id) key.id = id;
		else {
			const row = rowOfFocus(node, document.body);
			if (row) key.row = { attr: row.attr, key: String(row.key == null ? "" : row.key) };
			else key.path = resumeNodePath(node);
		}
		if (act) key.act = act;
		return key.id || key.row || key.path ? key : null;
	}

	function resumeRowNode(row) {
		if (!row || !row.attr) return null;
		try {
			const host = document.body;
			if (!host || typeof host.querySelectorAll !== "function") return null;
			for (const node of host.querySelectorAll("[" + row.attr + "]"))
				if (String(node.getAttribute(row.attr) || "") === String(row.key)) return node;
		} catch (e) {
			return null;
		}
		return null;
	}

	function resumeActIn(row, act) {
		if (!act || !row || typeof row.querySelectorAll !== "function") return null;
		try {
			for (const node of row.querySelectorAll("[data-act]"))
				if (String(node.getAttribute("data-act") || "") === act) return node;
		} catch (e) {
			return null;
		}
		return null;
	}

	function resumeFocusTarget(key) {
		if (!key || typeof key !== "object") return null;
		if (key.row) {
			const row = resumeRowNode(key.row);
			if (!row) return null;
			return resumeActIn(row, key.act) || focusablesIn(row)[0] || row;
		}
		if (key.id) return document.getElementById(key.id) || null;
		if (key.path) return resumeNodeAt(key.path);
		return null;
	}

	/* #1111 A3：命中的元素可能还在 `[hidden]` 容器里（数据未渲染 / #ns-body 收起），
	 * 这时 focus() 静默丢回 body —— 先看可见性，不可见就留给重试。 */
	function resumeVisible(node) {
		let cur = node;
		for (let guard = 0; cur && cur.nodeType === 1 && guard < RESUME_MAX_STEPS; guard++) {
			try {
				if (cur.hidden) return false;
				const cs =
					typeof window !== "undefined" && typeof window.getComputedStyle === "function"
						? window.getComputedStyle(cur)
						: null;
				if (cs && (cs.display === "none" || cs.visibility === "hidden")) return false;
			} catch (e) {
				return true;
			}
			cur = cur.parentElement || cur.parentNode || null;
		}
		return !!node;
	}

	/* #1111 A4：重新加载被 beforeunload 取消时记录留在盘上；只认「真的是一次 reload」，
	 * 否则之后 60s 内任何同 URL 的普通导航都会被这条陈旧记录跳滚 + 抢焦点。 */
	function resumeNavigationType() {
		try {
			if (typeof performance === "undefined" || !performance) return "";
			if (typeof performance.getEntriesByType !== "function") return "";
			const entries = performance.getEntriesByType("navigation");
			const first = entries && entries[0];
			return first && typeof first.type === "string" ? first.type : "";
		} catch (e) {
			return "";
		}
	}

	function rememberResumeSpot(url, nav) {
		try {
			const focus = resumeFocusKey(document.activeElement);
			const scrollY = scrollTopNow();
			if (!focus && !scrollY) return false;
			sessionStorage.setItem(
				RESUME_KEY,
				JSON.stringify({
					url: resumePath(url),
					scrollY: scrollY,
					focus: focus,
					nav: nav === "navigate" ? "navigate" : "reload",
					at: Date.now(),
				}),
			);
			return true;
		} catch (e) {
			return false;
		}
	}

	function reloadKeepingSpot(url) {
		rememberResumeSpot(url, "reload");
		location.reload();
	}

	function takeResumeSpot() {
		let raw = null;
		try {
			raw = sessionStorage.getItem(RESUME_KEY);
		} catch (e) {
			return null;
		}
		if (!raw) return null;
		const drop = () => {
			try {
				sessionStorage.removeItem(RESUME_KEY);
			} catch (e) {
			}
		};
		let rec = null;
		try {
			rec = JSON.parse(raw);
		} catch (e) {
			rec = null;
		}
		if (!rec || typeof rec !== "object") {
			drop();
			return null;
		}
		if (String(rec.url || "") !== resumePath()) return null;
		const at = Number(rec.at);
		if (!Number.isFinite(at) || Date.now() - at > RESUME_TTL_MS) {
			drop();
			return null;
		}
		const nav = resumeNavigationType();
		if (rec.nav === "reload" && nav && nav !== "reload") {
			drop();
			return null;
		}
		drop();
		return rec;
	}

	/* #1111 A1：恢复不是一次性的 —— mountLayout 跑在解析期，数据是 DCL 之后 fetch 渲染的，
	 * 此刻文档只有一屏高，scrollTo 会被浏览器截断到 0。按「到没到目标」有界重试，
	 * 数据把文档撑高后的那一帧才真的落位；用户一动（滚轮/触摸/按键）立即让位。 */
	let resumePending = null;
	let resumeTimer = 0;

	function resumeCancel() {
		if (resumePending) resumePending.stopped = true;
		resumePending = null;
		if (resumeTimer) {
			try {
				clearTimeout(resumeTimer);
			} catch (e) {
			}
			resumeTimer = 0;
		}
	}

	function resumeFocusStep(p) {
		if (p.focused || !p.key) return;
		if (safeActiveElement()) {
			p.focused = true;
			return;
		}
		const target = resumeFocusTarget(p.key);
		if (!target || !resumeVisible(target)) return;
		focusQuietly(target);
		p.focused = true;
	}

	function resumeStep() {
		const p = resumePending;
		if (resumeTimer) {
			try {
				clearTimeout(resumeTimer);
			} catch (e) {
			}
			resumeTimer = 0;
		}
		if (!p || p.stopped) return;
		if (!p.scrolled && p.y > 0) {
			const canScroll = typeof window !== "undefined" && typeof window.scrollTo === "function";
			if (canScroll) {
				try {
					window.scrollTo(0, p.y);
				} catch (e) {
					resumeCancel();
					return;
				}
			}
			if (!canScroll || scrollTopNow() >= p.y - 1) p.scrolled = true;
		}
		resumeFocusStep(p);
		p.tries += 1;
		if (p.scrolled && p.focused) {
			resumeCancel();
			return;
		}
		if (p.tries >= RESUME_RETRY_MAX) {
			resumeCancel();
			return;
		}
		if (typeof setTimeout !== "function") return;
		resumeTimer = setTimeout(resumeStep, RESUME_RETRY_MS);
	}

	/** 渲染完成后的显式入口（页面可重复调用）：有界重试之外再给一次立即尝试。 */
	function restoreResumeSpot() {
		if (resumePending) {
			resumeStep();
			return true;
		}
		const rec = takeResumeSpot();
		if (!rec) return false;
		const y = Math.round(Number(rec.scrollY) || 0);
		const key = rec.focus && typeof rec.focus === "object" ? rec.focus : null;
		if (!(y > 0) && !key) return false;
		resumePending = {
			y: y > 0 ? y : 0,
			key: key,
			tries: 0,
			scrolled: !(y > 0),
			focused: !key,
			stopped: false,
		};
		if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
			for (const name of RESUME_CANCEL_EVENTS) {
				try {
					window.addEventListener(name, resumeCancel, { passive: true, once: true });
				} catch (e) {
					break;
				}
			}
			try {
				window.addEventListener("load", resumeStep);
			} catch (e) {
			}
		}
		resumeStep();
		if (typeof window !== "undefined" && typeof window.requestAnimationFrame === "function")
			window.requestAnimationFrame(resumeStep);
		return true;
	}

	function listState(spec) {
		const o = spec && typeof spec === "object" ? spec : {};
		const keys = Array.isArray(o.keys)
			? o.keys.filter((k) => typeof k === "string" && k)
			: [];
		const defaults = o.defaults && typeof o.defaults === "object" ? o.defaults : {};
		const bindIds = o.bind && typeof o.bind === "object" ? o.bind : {};
		const drop = Array.isArray(o.drop)
			? o.drop.filter((k) => typeof k === "string" && k)
			: [];
		const page = String(
			o.page || String(location.pathname || "").split("/").pop() || "index.html",
		);
		const state = {};
		const dflt = (key) =>
			Object.hasOwn(defaults, key) ? String(defaults[key]) : "";
		const control = (key) =>
			bindIds[key] ? document.getElementById(bindIds[key]) : null;
		let pendingScroll = memoryScroll(listMemory()[page]);

		function accepted(key, raw) {
			const value = raw == null ? "" : String(raw);
			const node = control(key);
			if (node && node.tagName === "SELECT" && node.options) {
				for (const opt of node.options) if (opt.value === value) return value;
				return dflt(key); // 控件表达不出来的取值回落默认，免得 URL 与页面各说一套
			}
			return value === "" ? dflt(key) : value;
		}

		function read() {
			let params;
			try {
				params = new URLSearchParams(location.search);
			} catch (e) {
				params = new URLSearchParams();
			}
			for (const key of keys) {
				const raw = params.get(key);
				state[key] = raw == null ? dflt(key) : accepted(key, raw);
			}
		}

		function applyKey(key) {
			const node = control(key);
			if (!node || node.value === state[key]) return;
			node.value = state[key];
		}

		function remember() {
			try {
				const map = listMemory();
				map[page] = { url: memoryUrl(), scrollY: scrollTopNow() };
				sessionStorage.setItem(LIST_MEMORY_KEY, JSON.stringify(map));
			} catch (e) {
				return; // 写不进去只是少了「返回列表」的精确落点
			}
		}

		function write() {
			let params;
			try {
				params = new URLSearchParams(location.search);
			} catch (e) {
				params = new URLSearchParams();
			}
			let changed = false;
			for (const key of drop) {
				if (params.has(key)) {
					params.delete(key);
					changed = true;
				}
			}
			for (const key of keys) {
				const value = state[key] == null ? "" : String(state[key]);
				if (value === "" || value === dflt(key)) {
					if (params.has(key)) {
						params.delete(key);
						changed = true;
					}
				} else if (params.get(key) !== value) {
					params.set(key, value);
					changed = true;
				}
			}
			if (changed) {
				const qs = params.toString();
				const target =
					location.pathname + (qs ? "?" + qs : "") + (location.hash || "");
				try {
					history.replaceState(history.state, "", target);
				} catch (e) {
					changed = false; // file:// 等不支持改 URL：查询照常，只是链接不可分享
				}
			}
			remember();
		}

		const api = {
			page,
			keys: keys.slice(),
			get(key) {
				return Object.hasOwn(state, key) ? state[key] : dflt(key);
			},
			set(key, value) {
				if (!keys.includes(key)) return api;
				state[key] = accepted(key, value);
				applyKey(key);
				write();
				return api;
			},
			clear() {
				for (const key of keys) state[key] = dflt(key);
				for (const key of keys) applyKey(key);
				write();
				return api;
			},
			activeCount(subset) {
				const list = Array.isArray(subset) ? subset : keys;
				return list.filter((key) => {
					const value = state[key] == null ? "" : String(state[key]);
					return value !== "" && value !== dflt(key);
				}).length;
			},
			restoreScroll() {
				const y = pendingScroll;
				pendingScroll = 0;
				if (!(y > 0) || typeof window === "undefined") return false;
				const apply = () => {
					if (typeof window.scrollTo === "function") window.scrollTo(0, y);
				};
				if (typeof window.requestAnimationFrame === "function")
					window.requestAnimationFrame(apply);
				else apply();
				return true;
			},
		};

		read();
		for (const key of keys) applyKey(key);
		write();
		if (typeof window !== "undefined" && typeof window.addEventListener === "function")
			window.addEventListener("pagehide", remember);
		return api;
	}

	/** #1116/#1107：tablist 的选中态 = roving tabindex + 方向键 + `#tab=<name>`；`opts.user` 区分用户动作。 */
	function tabs(spec) {
		const o = spec && typeof spec === "object" ? spec : {};
		const root = typeof o.root === "string" ? document.getElementById(o.root) : o.root;
		const selector = o.selector || '[role="tab"]';
		const all =
			root && typeof root.querySelectorAll === "function"
				? Array.from(root.querySelectorAll(selector))
				: [];
		if (!all.length) return null;
		const nameOf =
			typeof o.name === "function"
				? o.name
				: (node) => String(node.dataset.tab || node.dataset.as || (node.id || "").replace(/^tab-/, ""));
		const hashKey = o.hashKey === false ? "" : String(o.hashKey || "tab");
		const onSelect = typeof o.onSelect === "function" ? o.onSelect : null;
		let current = "";
		let fromHash = false;

		const hashParams = () => {
			const raw = String((window.location && window.location.hash) || "").replace(/^#/, "");
			if (!raw) return null;
			if (raw.indexOf("=") < 0) return null;
			try {
				return new URLSearchParams(raw);
			} catch (error) {
				return null;
			}
		};
		const hashName = () => {
			if (!hashKey) return "";
			const params = hashParams();
			return (params && params.get(hashKey)) || "";
		};
		const writeHash = (name) => {
			if (!hashKey) return;
			const rawHash = String((window.location && window.location.hash) || "").replace(/^#/, "");
			if (rawHash && rawHash.indexOf("=") < 0) return;
			const params = hashParams() || new URLSearchParams();
			params.set(hashKey, name);
			try {
				window.history.replaceState(
					window.history.state,
					"",
					(location.pathname || "") +
						(location.search || "") +
						"#" +
						params.toString(),
				);
			} catch (error) {
				/* 改不了地址时不抛 */
			}
		};
		const select = (name, opts) => {
			const at = all.findIndex((node) => nameOf(node) === name);
			if (at < 0) return false;
			const user = !!(opts && opts.user);
			current = name;
			all.forEach((node, i) => {
				node.classList.toggle("active", i === at);
				node.setAttribute("aria-selected", i === at ? "true" : "false");
				node.setAttribute("tabindex", i === at ? "0" : "-1");
			});
			if (onSelect) onSelect(name, all[at], { user: user });
			if (opts && opts.focus) focusQuietly(all[at]);
			if (user || fromHash) writeHash(name);
			return true;
		};

		root.addEventListener("keydown", (event) => {
			const hit =
				event.target && typeof event.target.closest === "function"
					? event.target.closest(selector)
					: null;
			const at = hit ? all.indexOf(hit) : -1;
			if (at < 0) return;
			const step =
				event.key === "ArrowRight" || event.key === "ArrowDown"
					? 1
					: event.key === "ArrowLeft" || event.key === "ArrowUp"
						? -1
						: 0;
			let next = -1;
			if (step) {
				for (let i = 1; i <= all.length; i++) {
					const cand = all[(at + step * i + all.length * i) % all.length];
					if (cand.disabled) continue;
					next = all.indexOf(cand);
					break;
				}
			} else if (event.key === "Home" || event.key === "End") {
				const order = event.key === "Home" ? all.slice() : all.slice().reverse();
				const hit = order.find((node) => !node.disabled);
				next = hit ? all.indexOf(hit) : -1;
			} else return;
			if (next < 0) return;
			event.preventDefault();
			select(nameOf(all[next]), { user: true, focus: true });
		});

		root.addEventListener("click", (event) => {
			const target = event.target;
			const node =
				target && typeof target.closest === "function"
					? target.closest(selector)
					: null;
			if (!node || all.indexOf(node) < 0) return;
			select(nameOf(node), { user: true });
		});

		const wanted = hashName();
		if (wanted) fromHash = select(wanted, {});
		if (!fromHash) {
			const active = all.find((node) => node.classList.contains("active")) || all[0];
			select(nameOf(active), {});
		}

		return {
			root: root,
			names: all.map(nameOf),
			current: () => current,
			node: (name) => all.find((node) => nameOf(node) === name) || null,
			fromHash: () => fromHash,
			select: (name, opts) => select(name, opts),
		};
	}

	function listBackHref(page, opts) {
		const o =
			typeof opts === "string"
				? { fallback: opts }
				: opts && typeof opts === "object"
					? opts
					: {};
		const want = String(page || "").split("/").pop() || "index.html";
		const base = location.href || location.pathname || "/";
		const candidates = [];
		const remembered = memoryHref(listMemory()[want]);
		if (remembered) candidates.push(remembered);
		for (const candidate of candidates) {
			let url;
			try {
				url = new URL(String(candidate), base);
			} catch (e) {
				continue; // base 解析不了（单测的假 location）：当作没有来源
			}
			if (url.origin !== location.origin) continue;
			if ((url.pathname.split("/").pop() || "") !== want) continue;
			for (const key of ONCE_PARAMS) url.searchParams.delete(key);
			let filtered = false;
			for (const [key] of url.searchParams) if (key !== "namespace") filtered = true;
			if (!filtered) continue;
			if (o.namespace && !url.searchParams.get("namespace"))
				url.searchParams.set("namespace", String(o.namespace));
			return url.pathname + url.search + url.hash;
		}
		return o.fallback ? String(o.fallback) : "";
	}

	function crumbBar(host, opts) {
		if (!host) return null;
		const o = opts && typeof opts === "object" ? opts : {};
		host.replaceChildren();
		host.setAttribute(
			"aria-label",
			String(o.label || t("common.crumb_label", "面包屑")),
		);
		if (o.href) {
			host.append(
				el("a", {
					class: "page-crumb-link",
					href: String(o.href),
					text: String(o.back || ""),
				}),
				el("span", {
					class: "page-crumb-sep",
					"aria-hidden": "true",
					text: "›",
				}),
			);
		}
		host.append(
			el("span", {
				class: "page-crumb-current",
				text: String(o.current == null ? "" : o.current),
			}),
		);
		return host;
	}

	function actionMenu(items) {
		const wrap = el("div", { class: "act-menu" });
		const trigger = el("button", {
			type: "button",
			class: "btn btn-ghost btn-sm act-more",
			text: "⋯",
		});
		trigger.setAttribute("aria-haspopup", "menu");
		trigger.setAttribute("aria-expanded", "false");
		trigger.setAttribute("aria-label", t("nodes.v4.more", "更多操作"));
		const menu = el("div", { class: "menu hidden" });
		menu.setAttribute("role", "menu");
		const focusables = [];
		let open = false;
		const close = () => {
			open = false;
			menu.classList.add("hidden");
			trigger.setAttribute("aria-expanded", "false");
		};
		const place = () => {
			const vw = Number(window.innerWidth) || 1024;
			const vh = Number(window.innerHeight) || 768;
			const gap = 8,
				pad = 8;
			menu.style.left = "";
			menu.style.top = "";
			if (typeof trigger.getBoundingClientRect !== "function") return;
			const box = trigger.getBoundingClientRect();
			if (box.bottom < 0 || box.top > vh) {
				close();
				return;
			}
			const w = menu.offsetWidth || 0,
				h = menu.offsetHeight || 0;
			const left = Math.min(
				Math.max(pad, box.right - w),
				Math.max(pad, vw - pad - w),
			);
			let top = box.bottom + gap;
			if (top + h > vh - pad && box.top - gap - h >= pad) top = box.top - gap - h;
			top = Math.min(Math.max(pad, top), Math.max(pad, vh - pad - h));
			menu.style.left = left + "px";
			menu.style.top = top + "px";
			if (typeof menu.getBoundingClientRect !== "function") return;
			const rect = menu.getBoundingClientRect();
			if (Math.abs(rect.left - left) > 0.5 || Math.abs(rect.top - top) > 0.5) {
				menu.style.left = left + (left - rect.left) + "px";
				menu.style.top = top + (top - rect.top) + "px";
			}
		};
		const focusItem = (at) => {
			if (!focusables.length) return;
			focusQuietly(focusables[(at + focusables.length) % focusables.length]);
		};
		trigger.onclick = (ev) => {
			open = !open;
			menu.classList.toggle("hidden", !open);
			trigger.setAttribute("aria-expanded", open ? "true" : "false");
			if (!open) return;
			place();
			if (ev && ev.detail === 0) focusItem(0);
		};
		menu.onkeydown = (ev) => {
			const key = ev.key;
			if (key === "Escape") {
				ev.preventDefault();
				ev.stopPropagation();
				close();
				focusQuietly(trigger);
				return;
			}
			if (key === "Tab") {
				close();
				return;
			}
			const at = focusables.indexOf(ev.target);
			if (at < 0) return;
			if (key === "ArrowDown") focusItem(at + 1);
			else if (key === "ArrowUp") focusItem(at - 1);
			else if (key === "Home") focusItem(0);
			else if (key === "End") focusItem(focusables.length - 1);
			else return;
			ev.preventDefault();
			ev.stopPropagation();
		};
		for (const item of items || []) {
			if (item.info) {
				const info = el("button", { type: "button" });
				info.className = "menu-item act-item";
				info.disabled = true;
				info.setAttribute("role", "menuitem");
				info.setAttribute("aria-disabled", "true");
				info.append(
					el("span", { text: item.label }),
					el("span", { class: "act-item-hint mono", text: item.value }),
				);
				menu.append(info);
				continue;
			}
			const button = el("button", { type: "button" });
			button.className = "menu-item act-item" + (item.danger ? " act-danger" : "");
			button.setAttribute("role", "menuitem");
			if (item.id) button.setAttribute("id", item.id);
			if (item.act) button.dataset.act = item.act;
			if (item.hint)
				button.append(
					el("span", { text: item.label }),
					el("span", { class: "act-item-hint", text: item.hint }),
				);
			else button.textContent = item.label;
			button.onclick = () => {
				close();
				if (typeof item.run === "function") item.run(button);
			};
			focusables.push(button);
			menu.append(button);
		}
		wrap.append(trigger, menu);
		wrap.__close = close;
		wrap.__place = place;
		return wrap;
	}

	function openActionMenus() {
		return Array.from(document.querySelectorAll(".act-menu .menu:not(.hidden)"));
	}

	function closeActionMenus(except) {
		for (const menu of openActionMenus()) {
			const wrap = menu.parentElement;
			if (!wrap) continue;
			if (except && wrap.contains(except)) continue;
			if (typeof wrap.__close === "function") wrap.__close();
		}
	}

	function reflowActionMenus() {
		for (const menu of openActionMenus()) {
			const wrap = menu.parentElement;
			if (wrap && typeof wrap.__place === "function") wrap.__place();
		}
	}

	document.addEventListener("click", (event) => closeActionMenus(event.target));
	document.addEventListener("keydown", (event) => {
		if (event.key !== "Escape") return;
		const open = openActionMenus();
		if (!open.length) return;
		const wrap = open[0].parentElement;
		closeActionMenus(null);
		const trigger = wrap && wrap.querySelector ? wrap.querySelector(".act-more") : null;
		if (trigger) trigger.focus();
	});
	document.addEventListener("scroll", reflowActionMenus, { passive: true, capture: true });
	window.addEventListener("resize", reflowActionMenus);
	document.addEventListener("transitionend", reflowActionMenus, true);

	function truncatedText(limit, text) {
		if (text != null && text !== "") return String(text);
		return t(
			"common.truncated",
			{ n: String(limit) },
			"仅显示前 {n} 条，完整数量更大",
		);
	}

	function truncatedCount(n, limit, truncated) {
		const shown = Number(n) || 0;
		const cut = truncated === true || (limit > 0 && shown >= limit);
		return String(shown) + (cut ? "+" : "");
	}

	function truncatedNode(limit, text, id) {
		const node = el("p", { class: "field-hint", "data-truncated": "" });
		if (id) node.id = id;
		node.textContent = truncatedText(limit, text);
		return node;
	}

	function paintTruncated(target, truncated, limit, text) {
		const node =
			typeof target === "string" ? document.getElementById(target) : target;
		if (!node) return null;
		node.hidden = !truncated;
		node.textContent = truncated ? truncatedText(limit, text) : "";
		return node;
	}

	function auxFailNode(err, onRetry) {
		const facts = errorFacts(err);
		const row = el("p", { class: "field-error", "data-aux-fail": "" });
		row.append(
			el("span", {
				text: t(
					"common.aux_failed",
					{ reason: facts.title },
					"未取到（{reason}）",
				),
			}),
		);
		if (typeof onRetry === "function" && facts.retry) {
			row.append(
				el("span", { text: " · " }),
				el("button", {
					type: "button",
					class: "btn btn-ghost btn-sm",
					"data-aux-retry": "",
					text: facts.retryLabel,
					onclick: onRetry,
				}),
			);
		}
		return row;
	}

	function emptyNode(spec) {
		const o = spec && typeof spec === "object" ? spec : {};
		const box = el("div", {
			class: "empty" + (o.compact ? " is-compact" : ""),
		});
		box.setAttribute("data-empty-node", "");
		if (o.icon) {
			const mark = el("span", { class: "empty-icon", "aria-hidden": "true" });
			if (o.icon.nodeType === 1) mark.append(o.icon);
			else mark.innerHTML = String(o.icon);
			box.append(mark);
		}
		if (o.title != null && o.title !== "")
			box.append(el("p", { class: "empty-title", text: String(o.title) }));
		if (o.desc != null && o.desc !== "")
			box.append(el("p", { class: "empty-desc", text: String(o.desc) }));
		const actions = [].concat(o.actions == null ? [] : o.actions).filter(
			(node) => node && node.nodeType === 1,
		);
		if (actions.length)
			box.append(el("div", { class: "empty-actions" }, ...actions));
		return box;
	}

	function noMatchNode(onClear) {
		const actions = [];
		if (typeof onClear === "function") {
			actions.push(
				el("button", {
					type: "button",
					class: "btn btn-ghost btn-sm",
					text: t("paging.clear_filters", "清除筛选"),
					onclick: onClear,
				}),
			);
		}
		return emptyNode({
			title: t("paging.filtered_empty", "没有符合筛选条件的条目"),
			actions,
		});
	}

	function pagedList(spec) {
		const o = spec && typeof spec === "object" ? spec : {};
		if (typeof o.fetch !== "function")
			throw new Error("pagedList: fetch(cursor) 必需");
		const items = [];
		const index = new Map();
		const state = o.state && typeof o.state.set === "function" ? o.state : null;
		const keyOf = (row) => {
			const raw =
				typeof o.keyOf === "function"
					? o.keyOf(row)
					: row && row.metadata
						? row.metadata.name
						: row;
			return String(raw == null ? "" : raw);
		};
		let cursor = "";
		let more = false;
		let pages = 1;
		let generation = 0;
		let busy = false;
		let settled = false;

		const errorBox = () => {
			const node = typeof o.errorBox === "function" ? o.errorBox() : o.errorBox;
			return node && node.nodeType === 1 ? node : null;
		};
		const notify = () => {
			if (typeof o.onChange === "function") o.onChange();
		};
		const setBusy = (flag) => {
			busy = flag;
			if (typeof o.onBusy === "function") o.onBusy(flag);
		};
		const remember = () => {
			if (state) state.set("pages", String(pages));
		};
		const clearError = () => {
			const target = errorBox();
			if (target) target.replaceChildren();
		};
		const report = (err, retry) => {
			const target = errorBox();
			if (target) {
				target.replaceChildren(loadErrorNode(err, retry));
				return;
			}
			toast(err && err.message ? String(err.message) : String(err), "error");
		};

		function absorb(page, mode) {
			if (mode === "replace") {
				items.length = 0;
				index.clear();
				pages = 1;
			}
			for (const row of page.items) {
				const key = keyOf(row);
				const at = index.get(key);
				if (at === undefined) {
					index.set(key, items.length);
					items.push(row);
				} else if (mode === "keep") {
					items[at] = row;
				}
			}
			if (mode === "keep" && more) return;
			cursor = typeof page.cursor === "string" ? page.cursor : "";
			more = !!cursor;
		}

		async function fetchPage(value, mode) {
			const gen = generation;
			clearError();
			setBusy(true);
			try {
				const page = await o.fetch(value);
				if (gen !== generation) return false;
				absorb(page, mode);
				if (mode === "append") {
					pages++;
					remember();
				}
				notify();
				return true;
			} finally {
				if (gen === generation) setBusy(false);
			}
		}

		async function restore() {
			if (!state) return pages;
			pages = await replayPages(state.get("pages"), () => loadMore());
			remember();
			return pages;
		}

		async function load(opts) {
			const mode = opts && opts.keep ? "keep" : "replace";
			const ok = await fetchPage("", mode);
			if (ok && mode === "replace" && state) await restore();
			if (ok && mode === "replace" && !settled) {
				settled = true;
				if (state && typeof state.restoreScroll === "function") state.restoreScroll();
			}
			return items;
		}

		async function loadMore() {
			if (busy || !more) return false;
			try {
				return await fetchPage(cursor, "append");
			} catch (err) {
				report(err, () => loadMore());
				return false;
			}
		}

		async function reset() {
			generation++;
			settled = true;
			items.length = 0;
			index.clear();
			cursor = "";
			more = false;
			pages = 1;
			if (state) state.set("pages", "1");
			await load();
			return items;
		}

		function remove(key) {
			const wanted = String(key == null ? "" : key);
			const at = index.get(wanted);
			if (at === undefined) return false;
			items.splice(at, 1);
			index.delete(wanted);
			for (let i = at; i < items.length; i++) index.set(keyOf(items[i]), i);
			notify();
			return true;
		}

		return {
			items,
			load,
			loadMore,
			reset,
			remove,
			get pages() {
				return pages;
			},
			get more() {
				return more;
			},
			get busy() {
				return busy;
			},
		};
	}

	async function replayPages(want, nextPage) {
		const target = Math.max(1, Math.min(20, Number(want) || 1)); // pages 只记翻到第几页：游标是服务端不透明串
		let done = 1;
		while (done < target) {
			let more = false;
			try {
				more = !!(await nextPage());
			} catch (e) {
				more = false;
			}
			if (!more) break;
			done++;
		}
		return done;
	}

	/* 「找不到」组件的图标：放大镜，不是警示三角 —— 失效链接不是故障（#576）。 */
	const NOTFOUND_ICON =
		'<svg viewBox="0 0 24 24" width="22" height="22" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M11 19a8 8 0 1 0 0-16 8 8 0 0 0 0 16z"/><path d="M21 21l-4.35-4.35"/></svg>';

	/**
	 * notFoundState 渲染「找不到这个资源」（404）与「链接不完整」（缺参数）的统一空态。
	 *
	 * 为什么要有它（#576）：8 个详情页原来各写一套 404 空态 —— 8 种标题、8 种说法，
	 * 其中几套把服务端英文原文（`source not found`、`not found`）印在中文说明下面，
	 * 还有的留着「重新加载 / 复制详情」。失效链接是**高频正常场景**（推送通知里的任务
	 * 过了保留期、同事贴的旧链接、删除后按后退），用户此时只需要三件事：
	 * **东西不在了、为什么可能不在、去哪儿**。把 404 画成「载入失败」会让人以为系统
	 * 故障去重试；可复制的机器事实（status/reason/requestId）对 404 也没有意义。
	 *
	 * 与 loadErrorNode 的分工：401/403/409/410/5xx/网络错误仍走分级错误态（那边有重试、
	 * 有 requestId）；只有 404 与缺参数走这里。页面级写操作（预案的「安装 / 升级」、
	 * 能力的「编辑 / 部署 / 停用」）由调用方在 404 态隐藏或禁用 —— 组件不管页面动作条。
	 *
	 * @param {{kind?: string, name?: string, namespace?: string, back?: string,
	 *   backLabel?: string, retention?: boolean, incomplete?: boolean}} [opts]
	 *   kind     资源类型的**本地化名词**（能力 / 源 / 预案 …）：服务端 reason 是英文协议串，
	 *            翻译只能由页面给（各页的 t 前缀不同），默认「内容」
	 *   name     链接里的名字（用户数据，用 <code> 显示，超长省略）
	 *   namespace 命名空间级资源：显示当前 ns 并给「换一个命名空间」；传 "" 表示不显示
	 *   back     返回列表的落点（默认 listHref()，已带 ?namespace=）
	 *   retention 任务 / 事件 / 链路：说明改用「已过保留期被清理」这一句
	 *   incomplete 缺参数（不是「不存在」）：标题改为「链接不完整：缺少{kind}名」
	 * @returns {HTMLElement}
	 */
	function notFoundState(opts) {
		const o = opts && typeof opts === "object" ? opts : {};
		const kind =
			typeof o.kind === "string" && o.kind
				? o.kind
				: t("common.notfound.kind_generic", "内容");
		const name = o.name == null ? "" : String(o.name);
		const incomplete = !!o.incomplete;
		let ns = "";
		if (o.namespace != null) {
			ns = String(o.namespace);
		} else {
			try {
				ns = readScope().namespace || "";
			} catch (e) {
				ns = "";
			}
		}

		const box = document.createElement("div");
		box.className = "empty";
		/* 机器可判的标记：e2e 用它断言「8 个页面用的是同一个组件」，比匹配文案稳。 */
		box.setAttribute("data-not-found", incomplete ? "incomplete" : "missing");

		const mark = document.createElement("span");
		mark.className = "empty-icon";
		mark.setAttribute("aria-hidden", "true");
		mark.innerHTML = NOTFOUND_ICON;
		box.appendChild(mark);

		const title = document.createElement("p");
		title.className = "empty-title";
		if (incomplete) {
			title.textContent = t(
				"common.notfound.incomplete", { kind: kind },
				"链接不完整：缺少{kind}名");
		} else {
			/* 名字是用户数据：单独一个 <code>（等宽 + 超长省略），也是 data-raw-content ——
			 * 多语言残留扫描不会把用户的名字当成没翻译的界面字。用哨兵占位再切开，
			 * 这样 key 与兜底文案都留在字面量里，占位符能被静态核对。 */
			const MARK = "\u0000name";
			const tpl = name
				? t("common.notfound.title", { kind: kind, name: MARK }, "找不到{kind}「{name}」")
				: t("common.notfound.title_plain", { kind: kind }, "找不到{kind}");
			const at = name ? tpl.indexOf(MARK) : -1;
			if (at < 0) {
				title.textContent = tpl;
			} else {
				const code = document.createElement("code");
				code.className = "mono nf-name";
				code.setAttribute("data-raw-content", "");
				code.textContent = name;
				title.append(
					document.createTextNode(tpl.slice(0, at)),
					code,
					document.createTextNode(tpl.slice(at + MARK.length)),
				);
			}
		}
		box.appendChild(title);

		const desc = document.createElement("p");
		desc.className = "empty-desc";
		desc.textContent = incomplete
			? t("common.notfound.why_incomplete", "链接里少一个参数，页面没法知道你要看哪一条。")
			: o.retention
				? t(
						"common.notfound.why_retention",
						"它可能已过保留期被清理，或者链接里的名字不对。",
					)
				: t(
						"common.notfound.why",
						"它可能已被删除，或者链接里的名字不对。",
					);
		box.appendChild(desc);

		/* 当前命名空间：跨 ns 的链接打错 ns 是「找不到」最常见的原因之一，
		 * 所以把 ns 摆出来（命名空间自己 404 时调用方传 namespace:""）。 */
		if (ns && !incomplete) {
			const scopeLine = document.createElement("p");
			scopeLine.className = "empty-desc";
			const code = document.createElement("code");
			code.className = "mono";
			code.textContent = "#" + ns;
			scopeLine.append(
				document.createTextNode(
					t("common.notfound.ns_label", "命名空间") + " ",
				),
				code,
			);
			box.appendChild(scopeLine);
		}

		const actions = document.createElement("div");
		actions.className = "empty-actions";
		/* 主动作 = 回对应的列表（带 ?namespace=）：这是用户此刻唯一能继续的路。 */
		const back = document.createElement("a");
		back.className = "btn";
		back.setAttribute("data-notfound-action", "back");
		back.setAttribute(
			"href",
			typeof o.back === "string" && o.back ? o.back : listHref(),
		);
		back.textContent =
			typeof o.backLabel === "string" && o.backLabel
				? o.backLabel
				: t("common.err.back_to_list", "返回列表");
		actions.appendChild(back);
		/* 「换一个命名空间」：只在这页真的能切的时候给（侧栏切换器由 mountLayout 建，
		 * 拿不到命名空间列表时它一直是 hidden —— 那就不给一个点了没反应的按钮）。 */
		const switcher = document.getElementById("scope-switcher");
		const trigger =
			switcher && !switcher.classList.contains("hidden")
				? switcher.querySelector(".scope-trigger")
				: null;
		if (ns && !incomplete && trigger) {
			const other = document.createElement("button");
			other.type = "button";
			other.className = "btn btn-ghost";
			other.setAttribute("data-notfound-action", "switch-ns");
			other.textContent = t("common.notfound.other_ns", "换一个命名空间");
			other.addEventListener("click", () => {
				trigger.focus();
				trigger.click();
			});
			actions.appendChild(other);
		}
		box.appendChild(actions);
		return box;
	}

	/**
	 * loadErrorNode 渲染「载入失败 + 为什么 + 下一步」，是一个 DOM 节点，调用方自己塞进合适的位置。
	 *
	 * 为什么要有它：页面**绝不**在后端失败时伪造数据（#273）。演示数据只有 make mock
	 * 那条路——cmd/fe-preview 给每个 HTML 注入 /mock.js，由它在 fetch 层应答，
	 * 页面代码不需要知道"演示数据"的存在。真实部署下把失败画成示例数据，
	 * 只会让人把「服务挂了」看成「功能如此」。
	 *
	 * err 约定：fetch 层会带 status（见 api()）；网络错误没有 status。
	 *
	 * @param {*} err 错误对象 / 字符串
	 * @param {Function} [onRetry] 重试回调
	 * @param {{back?: string, backLabel?: string, kind?: string, name?: string,
	 *   namespace?: string, retention?: boolean, incomplete?: boolean, inline?: boolean}} [opts]
	 *   back 覆盖「返回列表」的落点；kind/name/namespace/retention/incomplete 只在 404 时
	 *   用到（见 notFoundState）；inline=true 表示「面板内子资源」，404 也保留分级错误
	 */
	function loadErrorNode(err, onRetry, opts) {
		const o = opts && typeof opts === "object" ? opts : {};
		/* F2：调用方有时只传 {status}；直接 String(err) 会印出 "[object Object]"，所以只接受字符串 / 带 message 的对象。 */
		const msg =
			typeof err === "string"
				? err
				: err && typeof err === "object" && typeof err.message === "string"
					? err.message
					: "";
		const status =
			(err && typeof err === "object" && Number(err.status)) || 0;
		const reason =
			(err && typeof err === "object" && typeof err.reason === "string" && err.reason) || "";
		const requestId =
			(err && typeof err === "object" && err.requestId) || "";
		/* 404 不是「载入失败」：没有可重试的东西，也没有值得报障的机器事实（#576）。
		 * 面板内的**子资源**（版本正文、依赖表…）用 {inline:true} 保留分级错误 ——
		 * 一个大号空态塞进小卡片只会把那一块撑成整页。 */
		if (status === 404 && !o.inline) {
			return notFoundState({
				kind: o.kind,
				name: o.name,
				namespace: o.namespace,
				back: o.back,
				backLabel: o.backLabel,
				retention: o.retention,
				incomplete: o.incomplete,
			});
		}
		const kind = errorKind(status, msg, reason, isLocalError(err));
		const localKind = kind.id === "local";

		const box = document.createElement("div");
		box.className = "flex flex-col items-center gap-3 px-6 py-10 text-center";
		const title = document.createElement("p");
		title.className = "text-sm tx-meta";
		title.textContent = localKind
			? kind.title()
			: t("common.load_failed_prefix", "载入失败：") + kind.title();
		box.appendChild(title);
		// 下一步：谁去找谁 / 能不能重试。
		const hint = document.createElement("p");
		hint.className = "text-xs tx-meta";
		hint.textContent = kind.hint();
		box.appendChild(hint);
		// 服务端原文是数据，单独以纯文本叶子展示（只有它带 data-raw-content）。
		if (msg) {
			const detail = document.createElement("span");
			detail.className = "text-sm tx-meta";
			detail.setAttribute("data-raw-content", "");
			detail.textContent = msg;
			box.appendChild(detail);
		}
		// 报障要对得上日志：服务端/网关给了 request id 就印出来（没有就不占位）。
		if (requestId && !localKind) {
			const rid = document.createElement("p");
			rid.className = "text-xs tx-meta";
			rid.setAttribute("data-request-id", String(requestId));
			rid.textContent = t("common.err.request_id", { id: String(requestId) }, "请求 ID：{id}");
			box.appendChild(rid);
		}

		const actions = document.createElement("div");
		actions.className = "flex items-center gap-2";
		const addAction = (node) => actions.appendChild(node);
		const mkBtn = (label, action, handler) => {
			const btn = document.createElement("button");
			btn.type = "button";
			btn.className = "btn btn-ghost btn-sm";
			btn.setAttribute("data-err-action", action);
			btn.textContent = label;
			if (handler) btn.addEventListener("click", handler);
			return btn;
		};
		const mkLink = (label, action, href) => {
			const a = document.createElement("a");
			a.className = "btn btn-ghost btn-sm";
			a.setAttribute("data-err-action", action);
			a.setAttribute("href", href);
			a.textContent = label;
			return a;
		};

		/* 重试：只给真的可能变好的处境（401/403/410 重试只是浪费一次点击）。
		 * 404/409 的重试语义是「拿最新的一份」，所以叫“重新加载”。 */
		if (typeof onRetry === "function" && kind.retry !== false) {
			addAction(
				mkBtn(
					kind.retryLabel
						? kind.retryLabel()
						: t("common.retry", "重试"),
					"retry",
					onRetry,
				),
			);
		}
		if (kind.login) {
			addAction(
				mkLink(t("common.err.go_login", "去登录"), "login", loginHref()),
			);
		}
		if (kind.back) {
			addAction(
				mkLink(
					t("common.err.back_to_list", "返回列表"),
					"back",
					o.back && typeof o.back === "string" ? o.back : listHref(),
				),
			);
		}
		// 复制详情：带 status / reason / requestId 的机器事实（报障用）。
		const copyText = detailLines(
			err && typeof err === "object" ? err : { message: msg },
		).join("\n");
		if (copyText && !localKind) {
			const copyBtn = copyButton(
				copyText,
				t("common.err.copy", "复制详情"),
				"btn btn-ghost btn-sm",
			);
			copyBtn.setAttribute("data-err-action", "copy");
			addAction(copyBtn);
		}
		if (actions.childNodes ? actions.childNodes.length : actions.children.length) {
			box.appendChild(actions);
		}
		return box;
	}

	/**
	 * errorFacts 把一个错误收敛成「处境 + 人话 + 该有哪些动作」。
	 *
	 * loadErrorNode 自己用不上它（它直接建 DOM），但 trace/message 的错误态有自己的
	 * 视觉骨架（图标 + 标题 + 说明 + 动作），不能整个换成 loadErrorNode。它们又各拄了
	 * 一份「HTTP 码 → 文案」的映射 —— #378 里裸 HTTP 码就是从这两份拄出来的。
	 * 所以分级只留一处，排版各页自己做。
	 *
	 * @param {*} err 错误对象 / 字符串
	 * @returns {{kind: string, status: number, message: string, requestId: string,
	 *   title: string, hint: string, retry: boolean, retryLabel: string,
	 *   back: boolean, login: boolean, copy: string}}
	 */
	function errorFacts(err) {
		const isObj = err && typeof err === "object";
		const message =
			typeof err === "string"
				? err
				: isObj && typeof err.message === "string"
					? err.message
					: "";
		const status = (isObj && Number(err.status)) || 0;
		const reason = (isObj && typeof err.reason === "string" && err.reason) || "";
		const kind = errorKind(status, message, reason, isLocalError(err));
		return {
			kind: kind.id,
			status,
			message,
			requestId: kind.id === "local" ? "" : (isObj && err.requestId) || "",
			title: kind.title(),
			hint: kind.hint(),
			retry: kind.retry !== false,
			retryLabel: kind.retryLabel ? kind.retryLabel() : t("common.retry", "重试"),
			back: !!kind.back,
			login: !!kind.login,
			copy: kind.id === "local" ? message : detailLines(isObj ? err : { message }).join("\n"),
		};
	}

	function errorLine(err) {
		const facts = errorFacts(err);
		const reason = err && typeof err === "object" ? String(err.reason || "") : "";
		if (facts.status === 409 && reason === "resource_version_conflict")
			return t("nodes.v4.stale", "内容已被别处修改，草稿完整保留。请先刷新再重试，不会自动覆盖。");
		if (facts.kind === "local" && facts.message) return facts.message;
		if (!facts.status && !reason && facts.kind === "failed" && facts.message)
			return facts.message;
		return facts.hint ? facts.title + " · " + facts.hint : facts.title;
	}

	/* ---------- 弹层：共享开关 + 退场（D6/D7） ----------
	 * 9 个页内 modal 各自维护 hidden↔flex（见 web-src/pages/*.html）。这里只补
	 * 三件共享的事，不改各页的打开逻辑与 aria：
	 *   1) 退场：加 .is-closing 播 140ms 淡出，计时到点才切 hidden（原本硬切）；
	 *   2) 重开：清掉可能残留的 .is-closing —— 140ms 窗口内重开若不清，会卡在淡出态；
	 *   3) #378：Esc 关掉**最上层**那个（C5），关完把焦点还给打开它的控件。
	 * 幂等：重复调用 / 已隐藏 / 传空都不抛错、不重复计时。 */
	const MODAL_CLOSE_TIMERS = new WeakMap();
	const MODAL_CLOSE_FALLBACK_MS = 140;
	// 打开中的弹层栈（栈顶 = 最上层）；Esc 只关最上面那个，不一次关一排。
	const MODAL_STACK = [];
	// backdrop → 打开之前的焦点元素（关闭时还回去）。
	const MODAL_RETURN_FOCUS = new WeakMap();
	let MODAL_ESCAPE_BOUND = false;

	function safeActiveElement() {
		try {
			const a = document.activeElement;
			return a && a !== document.body ? a : null;
		} catch (e) {
			return null;
		}
	}

	function topOpenModal() {
		for (let i = MODAL_STACK.length - 1; i >= 0; i--) {
			const el = MODAL_STACK[i];
			if (!el || !el.classList) continue;
			if (el.classList.contains("hidden") || el.classList.contains("is-closing")) continue;
			return el;
		}
		return null;
	}

	function onModalEscape(event) {
		if (event.key !== "Escape" && event.key !== "Esc") return;
		const top = topOpenModal();
		if (!top) return;
		event.preventDefault();
		/* 先给页面一次自行收尾的机会（清 token、还原选择…）：
		 * 监听者 preventDefault() 就表示它自己关，这里不再插手。 */
		let handled = false;
		try {
			const ev = new CustomEvent("modal:dismiss", {
				bubbles: true,
				cancelable: true,
				detail: { reason: "escape" },
			});
			handled = top.dispatchEvent(ev) === false;
		} catch (e) {
			handled = false;
		}
		if (!handled) closeModal(top);
	}

	function bindModalEscape() {
		if (MODAL_ESCAPE_BOUND) return;
		MODAL_ESCAPE_BOUND = true;
		// capture 阶段：页面自己的 keydown 处理不会先把 Esc 吃掉。
		document.addEventListener("keydown", onModalEscape, true);
	}

	function returnModalFocus(backdrop) {
		const prev = MODAL_RETURN_FOCUS.get(backdrop);
		MODAL_RETURN_FOCUS.delete(backdrop);
		const at = MODAL_STACK.indexOf(backdrop);
		if (at >= 0) MODAL_STACK.splice(at, 1);
		/* 先撤 inert 再还焦点：inert 子树里的 focus() 是空操作（真 Chrome 实测），反序会静默失效。 */
		syncModalInert();
		if (!prev || typeof prev.focus !== "function") return;
		try {
			if (prev.isConnected === false) return; // 触发它的行/按钮已重渲染：不抢焦点
			prev.focus({ preventScroll: true });
		} catch (e) {
		}
	}

	const ROW_KEY_ATTRS = ["data-name", "data-uid", "data-node", "data-task"];

	function focusablesIn(root) {
		if (!root || typeof root.querySelectorAll !== "function") return [];
		return Array.from(root.querySelectorAll(FOCUSABLE_SELECTOR));
	}

	function rowOfFocus(node, root) {
		let cur = node;
		while (cur && cur.nodeType === 1) {
			for (const attr of ROW_KEY_ATTRS) {
				if (cur.hasAttribute && cur.hasAttribute(attr))
					return { el: cur, attr: attr, key: cur.getAttribute(attr) };
			}
			if (cur === root) break;
			cur = cur.parentElement || cur.parentNode || null;
		}
		return null;
	}

	function rowElements(root) {
		if (!root || typeof root.querySelectorAll !== "function") return [];
		const rows = [];
		for (const attr of ROW_KEY_ATTRS) {
			for (const row of Array.from(root.querySelectorAll("[" + attr + "]")))
				if (rows.indexOf(row) < 0) rows.push(row);
		}
		return rows;
	}

	function visibleInTree(node, root) {
		let cur = node;
		while (cur && cur !== root) {
			if (cur.classList && cur.classList.contains("hidden")) return false;
			if (cur.hasAttribute && (cur.hasAttribute("hidden") || cur.hasAttribute("inert")))
				return false;
			cur = cur.parentElement || cur.parentNode || null;
		}
		return true;
	}

	function focusAfterRender(selector, origin, prefer) {
		const host =
			typeof selector === "string" ? document.querySelector(selector) : selector;
		const active =
			origin && origin.nodeType === 1 ? origin : safeActiveElement();
		const row =
			host && active && typeof host.contains === "function" && host.contains(active)
				? rowOfFocus(active, host)
				: null;
		const act = row && active.getAttribute ? active.getAttribute("data-act") || "" : "";
		const index = row ? rowElements(host).indexOf(row.el) : -1;
		const usable = (node) =>
			!!node &&
			node.disabled !== true &&
			!(node.hasAttribute && node.hasAttribute("disabled")) &&
			!(node.getAttribute && node.getAttribute("aria-disabled") === "true");
		const firstIn = (rowEl) => {
			for (const candidate of focusablesIn(rowEl))
				if (usable(candidate) && visibleInTree(candidate, rowEl)) return candidate;
			return null;
		};
		const actIn = (rowEl) => {
			if (!act || typeof rowEl.querySelectorAll !== "function") return null;
			for (const node of Array.from(rowEl.querySelectorAll("[data-act]")))
				if (
					node.getAttribute("data-act") === act &&
					usable(node) &&
					visibleInTree(node, rowEl)
				)
					return node;
			return null;
		};
		const preferIn = (rowEl) => {
			if (!prefer || typeof rowEl.querySelectorAll !== "function") return null;
			for (const node of Array.from(rowEl.querySelectorAll(prefer)))
				if (usable(node) && visibleInTree(node, rowEl)) return node;
			return null;
		};
		const settleOn = (node) => {
			if (!node) return null;
			if (!node.hasAttribute("tabindex")) node.setAttribute("tabindex", "-1");
			return node;
		};
		return function restore() {
			if (!row) return false;
			const root =
				typeof selector === "string" ? document.querySelector(selector) : selector;
			if (!root) return false;
			const rows = rowElements(root);
			const same = rows.find((el) => el.getAttribute(row.attr) === row.key) || null;
			let target = null;
			if (same) {
				target = actIn(same) || preferIn(same) || firstIn(same) || settleOn(same);
			} else {
				const next = rows[index] || rows[rows.length - 1] || null;
				target = (next && (actIn(next) || preferIn(next) || firstIn(next))) || settleOn(next);
			}
			if (!target) target = settleOn(root);
			focusQuietly(target);
			return true;
		};
	}

	/* ---------- #588 · 弹层焦点管理（D2）：初始焦点 / 外壳 inert / Tab 环都以 topOpenModal() 为准 ---------- */

	const MODAL_INERT_ARIA = new WeakMap();
	let MODAL_INERTED = [];
	let MODAL_TRAP_BOUND = false;

	/* 不用原生 autofocus（那是页面加载时抢焦点）；顺序：data-autofocus → 首个可聚焦 → 面板本身。 */
	function focusModalEntry(backdrop) {
		if (!backdrop || typeof backdrop.querySelector !== "function") return;
		try {
			if (backdrop.isConnected === false) return; /* 弹层已被移出文档：不抢焦点 */
			let target = backdrop.querySelector("[data-autofocus]");
			if (target && !(target.offsetWidth > 0 || target.offsetHeight > 0)) target = null; // 不可见的标记等于没标（focus() 静默失败）
			if (!target) target = focusableItems(backdrop)[0] || null;
			if (!target) {
				target = backdrop.querySelector(".modal-panel");
				if (!target) return;
				if (!target.hasAttribute("tabindex"))
					target.setAttribute("tabindex", "-1");
			}
			if (typeof target.focus !== "function") return;
			if (target.isConnected === false) return;
			target.focus({ preventScroll: true });
		} catch (e) {
			/* 聚焦失败不影响打开：焦点留在原处比抛错把弹层卡住好查得多 */
		}
	}

	function syncModalInert() {
		const open = topOpenModal();
		let shell = null;
		try {
			shell = document.getElementById("app-shell");
		} catch (e) {
			shell = null; /* login/focus 布局根本没有壳，没有可惰性的东西 */
		}
		/* 默认 inert 外壳；弹层长在壳里（playbooks 的导入弹层）时整壳 inert 会埋掉弹层自己，
		 * 退化成「沿祖先链 inert 旁支子树」= 壳内除弹层这条路外全部退出无障碍树。 */
		const targets = [];
		if (open && shell) {
			if (!shell.contains || !shell.contains(open)) {
				targets.push(shell);
			} else {
				let node = open;
				let guard = 0;
				while (node && node !== shell && guard++ < 64) {
					const parent = node.parentElement || node.parentNode || null;
					if (!parent || !parent.children) break;
					for (let i = 0; i < parent.children.length; i++) {
						if (parent.children[i] !== node) targets.push(parent.children[i]);
					}
					node = parent;
				}
			}
		}
		for (let i = 0; i < MODAL_INERTED.length; i++) {
			const old = MODAL_INERTED[i];
			if (targets.indexOf(old) >= 0) continue;
			try {
				old.removeAttribute("inert");
				const wasAria = MODAL_INERT_ARIA.get(old);
				if (wasAria === null) old.removeAttribute("aria-hidden");
				else old.setAttribute("aria-hidden", wasAria);
				MODAL_INERT_ARIA.delete(old);
			} catch (e) {
				/* 元素已随页面重渲染消失：没有要撤的 */
			}
		}
		/* 再挂这一轮的：inert 挡指针/键盘/读屏，aria-hidden 兜住不认 inert 的老读屏 */
		for (let i = 0; i < targets.length; i++) {
			const el = targets[i];
			if (!el || typeof el.setAttribute !== "function") continue;
			try {
				if (!MODAL_INERT_ARIA.has(el))
					MODAL_INERT_ARIA.set(el, el.getAttribute("aria-hidden"));
				el.setAttribute("inert", "");
				el.setAttribute("aria-hidden", "true");
			} catch (e) {
			}
		}
		MODAL_INERTED = targets;
	}

	/* 焦点搬运不抛错：元素可能已被重渲染掉，下一次 Tab 再试。 */
	function focusQuietly(node) {
		if (!node || typeof node.focus !== "function") return;
		try {
			node.focus({ preventScroll: true });
		} catch (e) {
		}
	}

	function onModalTab(event) {
		if (event.key !== "Tab") return;
		const top = topOpenModal();
		if (!top) return;
		const items = focusableItems(top);
		if (!items.length) {
			/* 弹层里没有任何可聚焦控件：Tab 一律拦掉，别把焦点放回背景。 */
			event.preventDefault();
			return;
		}
		const first = items[0];
		const last = items[items.length - 1];
		const active = safeActiveElement();
		const inside = !!active && typeof top.contains === "function" && top.contains(active); // 包含关系而非 items 成员：summary 不在环里
		if (event.shiftKey) {
			if (inside && active !== first) return;
			event.preventDefault();
			focusQuietly(last);
			return;
		}
		if (inside && active !== last) return;
		event.preventDefault();
		focusQuietly(first);
	}

	function bindModalTrap() {
		if (MODAL_TRAP_BOUND) return;
		MODAL_TRAP_BOUND = true;
		document.addEventListener("keydown", onModalTab, true);
	}

	function openModal(backdrop) {
		if (!backdrop || !backdrop.classList) return;
		const prev = MODAL_CLOSE_TIMERS.get(backdrop);
		if (prev) {
			clearTimeout(prev);
			MODAL_CLOSE_TIMERS.delete(backdrop);
		}
		backdrop.classList.remove("is-closing");
		backdrop.classList.remove("hidden");
		backdrop.classList.add("flex");
		if (!MODAL_RETURN_FOCUS.has(backdrop)) {
			const active = safeActiveElement();
			if (active) MODAL_RETURN_FOCUS.set(backdrop, active);
		}
		const at = MODAL_STACK.indexOf(backdrop);
		if (at >= 0) MODAL_STACK.splice(at, 1);
		MODAL_STACK.push(backdrop);
		bindModalEscape();
		/* #588 D2：先搬焦点再停背景 —— 反序会在焦点仍在背景子树时挂 aria-hidden，Chrome 拒绝应用并告警。 */
		bindModalTrap();
		focusModalEntry(backdrop);
		syncModalInert();
	}

	function closeModal(backdrop) {
		if (!backdrop || !backdrop.classList) return;
		if (backdrop.classList.contains("hidden")) {
			/* 已隐藏：只清残留退场态（幂等），不排计时 */
			backdrop.classList.remove("is-closing");
			return;
		}
		if (backdrop.classList.contains("is-closing")) return; /* 重复调用不叠加 */
		backdrop.classList.add("is-closing");
		returnModalFocus(backdrop);
		/* #588 D2：returnModalFocus 里已按新栈撤过；这里再同步一次是幂等兜底（页面可能直接改过栈）。 */
		syncModalInert();
		/* 时长与 CSS 同源；reduce 下该 token 是 0ms，0 必须当有效值 */
		const raw = parseFloat(
			getComputedStyle(document.documentElement).getPropertyValue(
				"--dur-modal-out",
			),
		);
		const dur = Number.isFinite(raw) ? raw : MODAL_CLOSE_FALLBACK_MS;
		MODAL_CLOSE_TIMERS.set(
			backdrop,
			setTimeout(() => {
				MODAL_CLOSE_TIMERS.delete(backdrop);
				backdrop.classList.add("hidden");
				backdrop.classList.remove("flex");
				backdrop.classList.remove("is-closing");
			}, dur),
		);
	}

	function stepper(root, opts) {
		const o = opts && typeof opts === "object" ? opts : {};
		const host = root && typeof root.querySelectorAll === "function" ? root : document;
		const state = {
			on: o.on !== false,
			max: Math.max(1, Number(o.max) || 3),
			step: 1,
		};
		const collect = (selector) => [...(host.querySelectorAll(selector) || [])];
		const setHidden = (node, hidden) => {
			if (node && node.classList) node.classList.toggle("hidden", !!hidden);
		};
		state.paint = () => {
			setHidden(o.steps, !state.on);
			for (const chip of collect("[data-step-chip]")) {
				const n = Number(chip.getAttribute("data-step-chip"));
				const current = state.on && n === state.step;
				chip.classList.toggle("cap-step-current", current);
				chip.classList.toggle("cap-step-done", state.on && n < state.step);
				if (current) chip.setAttribute("aria-current", "step");
				else chip.removeAttribute("aria-current");
			}
			for (const body of collect("[data-cap-step]")) {
				const n = Number(body.getAttribute("data-cap-step"));
				setHidden(body, state.on && n !== state.step);
			}
			setHidden(o.back, !state.on || state.step <= 1);
			setHidden(o.next, !state.on || state.step >= state.max);
			if (typeof o.onPaint === "function") o.onPaint(state);
			return state;
		};
		state.go = (n) => {
			if (!state.on) return state;
			state.step = Math.min(state.max, Math.max(1, Number(n) || 1));
			state.paint();
			const body = host.querySelector ? host.querySelector(".modal-body") : null;
			if (body) body.scrollTop = 0;
			const at = '[data-cap-step="' + state.step + '"] ';
			const first = host.querySelector
				? host.querySelector(at + 'input:not([type="checkbox"]):not([readonly]), ' + at + "select, " + at + "textarea")
				: null;
			if (first && typeof first.focus === "function") first.focus();
			return state;
		};
		return state;
	}

	/* ---------- 危险操作统一弹层（#378 / C7） ----------
	 * 原生 confirm() 的问题不是丑，是**没有后果**：系统对话框只有一句问句和一个“确定”，
	 * 用户看不出这个动作能不能撤、影响谁。这里集中成一种弹层：
	 *   · 复用页面弹层的 DOM 结构与类（.modal-backdrop/.modal-panel/.modal-foot），
	 *     样式仍归 ui.css，本文件不新增设计语言；
	 *   · 危险动作用 .btn-danger，并且**默认焦点在“取消”** —— 回车不会替用户按下删除；
	 *   · 可撤销的动作在 note 里明文写“5 秒内可以撤销”，不可撤销的写“不可撤销”；
	 *   · Esc / 点背景 / 关闭按钮 都等于取消（openModal 的 Esc 支持）。
	 * 返回 Promise<boolean>：true = 确认，false = 取消。 */
	let DANGER_DIALOG = null;
	let DANGER_SETTLE = null;

	function dangerDialog() {
		if (DANGER_DIALOG) return DANGER_DIALOG;
		const backdrop = el("div", {
			id: "anotify-dialog",
			class: "modal-backdrop hidden",
			role: "dialog",
			"aria-modal": "true",
			"aria-labelledby": "anotify-dialog-title",
			"aria-describedby": "anotify-dialog-body",
		});
		const title = el("h3", {
			id: "anotify-dialog-title",
			class: "card-title",
			text: "",
		});
		const headClose = el("button", {
			type: "button",
			class: "btn btn-ghost btn-icon",
			"aria-label": t("common.action.close", "关闭"),
			"data-dialog-close": "",
			text: "×",
		});
		const head = el("div", { class: "modal-head" }, title, headClose);
		const bodyText = el("p", {
			id: "anotify-dialog-body",
			class: "card-sub",
			text: "",
		});
		const noteText = el("p", { id: "anotify-dialog-note", class: "field-hint", text: "" });
		const expectLabel = el("label", {
			class: "field-label",
			for: "anotify-dialog-expect",
			text: "",
		});
		const expectInput = el("input", {
			id: "anotify-dialog-expect",
			class: "input",
			type: "text",
			autocomplete: "off",
			spellcheck: "false",
		});
		const expectBox = el("div", { id: "anotify-dialog-expect-field", class: "field", hidden: "" }, expectLabel, expectInput);
		const body = el("div", { class: "modal-body" }, bodyText, noteText, expectBox);
		const cancel = el("button", {
			type: "button",
			class: "btn btn-ghost",
			"data-dialog-cancel": "",
			text: t("common.dialog.cancel", "取消"),
		});
		const ok = el("button", {
			type: "button",
			class: "btn btn-danger",
			"data-dialog-ok": "",
			text: t("common.dialog.confirm", "确认"),
		});
		const foot = el("div", { class: "modal-foot" }, cancel, ok);
		const panel = el("div", { class: "modal-panel" }, head, body, foot);
		backdrop.append(panel);
		/* 必须真的挂进文档：openModal 只切 .hidden/.flex，不负责挂载。
		 * （少了这一行弹层永远不可见 —— e2e 只能等到 5s 超时。） */
		document.body.append(backdrop);

		const settle = (value) => {
			if (!DANGER_SETTLE) return;
			const resolve = DANGER_SETTLE;
			DANGER_SETTLE = null;
			closeModal(backdrop);
			resolve(value);
		};
		cancel.addEventListener("click", () => settle(false));
		headClose.addEventListener("click", () => settle(false));
		ok.addEventListener("click", () => settle(true));
		// 点背景 = 取消（与原生 confirm 的 Esc 语义一致）；点面板本身不关。
		backdrop.addEventListener("click", (event) => {
			if (event.target === backdrop) settle(false);
		});
		// Esc 已在 openModal 处理；这里接住事件并自行结算，避免“关了但 promise 没结”。
		backdrop.addEventListener("modal:dismiss", (event) => {
			event.preventDefault();
			settle(false);
		});

		DANGER_DIALOG = {
			backdrop,
			title,
			bodyText,
			noteText,
			expectBox,
			expectLabel,
			expectInput,
			cancel,
			ok,
			settle,
		};
		return DANGER_DIALOG;
	}

	/**
	 * confirmDanger 统一危险/确认弹层，替代原生 confirm()/alert()。
	 *
	 * @param {object} [opts]
	 * @param {string} [opts.title]        标题（默认「危险操作」/「确认操作」）
	 * @param {string} [opts.body]         一句人话（通常直接给页面已有的 confirm 文案）
	 * @param {string} [opts.note]         附加说明（默认按 danger/undo 自动给）
	 * @param {string} [opts.confirmLabel] / [opts.cancelLabel] 主按钮 / 次按钮文案
	 * @param {boolean} [opts.danger]      默认 true；false 用主色按钮
	 * @param {boolean} [opts.undo]        调用方会提供撤销窗口
	 * @param {object} [opts.expect]       输入确认 {value, label}：必须原样输入 value，主按钮才可用
	 * @returns {Promise<boolean>} true=确认，false=取消/Esc
	 */
	function confirmDanger(opts) {
		const o = opts && typeof opts === "object" ? opts : {};
		const dlg = dangerDialog();
		const danger = o.danger !== false;
		return new Promise((resolve) => {
			// 上一个还没结算（连点两次/两条代码路径）时按“取消”结掉，绝不让 promise 挂死。
			if (DANGER_SETTLE) {
				const prev = DANGER_SETTLE;
				DANGER_SETTLE = null;
				prev(false);
			}
			DANGER_SETTLE = resolve;
			dlg.title.textContent =
				o.title ||
				(danger
					? t("common.dialog.title.danger", "危险操作")
					: t("common.dialog.title.confirm", "确认操作"));
			dlg.bodyText.textContent = o.body || "";
			let note = o.note;
			if (note === undefined) {
				if (o.undo) note = t("common.dialog.undoable", "操作后会给你 5 秒撤销。");
				else if (danger) note = t("common.dialog.irreversible", "这个操作不可撤销。");
				else note = "";
			}
			dlg.noteText.textContent = note;
			/* hidden 是布尔属性：**存在即隐藏**，所以必须 remove，不能 setAttribute("")。 */
			if (note) dlg.noteText.removeAttribute("hidden");
			else dlg.noteText.setAttribute("hidden", "");
			dlg.ok.className = danger ? "btn btn-danger" : "btn btn-primary";
			dlg.ok.textContent = o.confirmLabel || t("common.dialog.confirm", "确认");
			dlg.cancel.textContent = o.cancelLabel || t("common.dialog.cancel", "取消");
			const expect = o.expect && typeof o.expect === "object" ? o.expect : null;
			const expected = expect && expect.value != null ? String(expect.value) : "";
			dlg.expectInput.value = "";
			dlg.expectLabel.textContent = expected ? String(expect.label || expected) : "";
			if (expected) dlg.expectBox.removeAttribute("hidden");
			else dlg.expectBox.setAttribute("hidden", "");
			dlg.ok.disabled = !!expected;
			dlg.expectInput.oninput = () => {
				dlg.ok.disabled = !!expected && dlg.expectInput.value.trim() !== expected;
			};
			openModal(dlg.backdrop);
			// 默认焦点放“取消”：危险动作不能靠一次回车完成（与原生 confirm 相反，故意的）。
			try {
				(expected ? dlg.expectInput : dlg.cancel).focus({ preventScroll: true });
			} catch (e) {
			}
		});
	}

	let INPUT_DIALOG = null;
	let INPUT_SETTLE = null;

	function inputDialog() {
		if (INPUT_DIALOG) return INPUT_DIALOG;
		const backdrop = el("div", {
			id: "anotify-input-dialog",
			class: "modal-backdrop hidden",
			role: "dialog",
			"aria-modal": "true",
			"aria-labelledby": "anotify-input-title",
		});
		const title = el("h3", {
			id: "anotify-input-title",
			class: "card-title",
			text: "",
		});
		const headClose = el("button", {
			type: "button",
			class: "btn btn-ghost btn-icon",
			"aria-label": t("common.action.close", "关闭"),
			"data-dialog-close": "",
			text: "×",
		});
		const head = el("div", { class: "modal-head" }, title, headClose);
		const bodyText = el("p", { class: "card-sub", text: "" });
		const label = el("label", {
			class: "field-label",
			for: "anotify-input-field",
			text: "",
		});
		const input = el("input", {
			id: "anotify-input-field",
			class: "input",
			type: "text",
			autocomplete: "off",
		});
		/* 多行模式（#598 review）：单行 <input> 会丢 CR/LF，多枚恢复码会黏成一串。 */
		const textarea = el("textarea", {
			class: "input hidden",
			autocomplete: "off",
			rows: "8",
			spellcheck: "false",
		});
		textarea.style.height = "180px";
		textarea.style.resize = "vertical";
		textarea.style.fontFamily = "ui-monospace, SFMono-Regular, Menlo, monospace";
		const field = el("div", { class: "field" }, label, input, textarea);
		const body = el("div", { class: "modal-body" }, bodyText, field);
		const cancel = el("button", {
			type: "button",
			class: "btn btn-ghost",
			"data-dialog-cancel": "",
			text: t("common.dialog.cancel", "取消"),
		});
		const ok = el("button", {
			type: "button",
			class: "btn btn-primary",
			"data-dialog-ok": "",
			text: t("common.dialog.confirm", "确认"),
		});
		const foot = el("div", { class: "modal-foot" }, cancel, ok);
		const panel = el("div", { class: "modal-panel" }, head, body, foot);
		backdrop.append(panel);
		document.body.append(backdrop);

		const activeField = () => (INPUT_MULTILINE ? textarea : input);
		const settle = (value) => {
			if (!INPUT_SETTLE) return;
			const resolve = INPUT_SETTLE;
			INPUT_SETTLE = null;
			input.value = "";
			textarea.value = "";
			closeModal(backdrop);
			resolve(value);
		};
		const submit = () => settle(activeField().value);
		cancel.addEventListener("click", () => settle(null));
		headClose.addEventListener("click", () => settle(null));
		ok.addEventListener("click", submit);
		input.addEventListener("keydown", (event) => {
			if (event.key === "Enter") {
				event.preventDefault();
				submit();
			}
		});
		backdrop.addEventListener("click", (event) => {
			if (event.target === backdrop) settle(null);
		});
		backdrop.addEventListener("modal:dismiss", (event) => {
			event.preventDefault();
			settle(null);
		});

		INPUT_DIALOG = {
			backdrop,
			title,
			bodyText,
			label,
			field,
			input,
			textarea,
			cancel,
			ok,
		};
		return INPUT_DIALOG;
	}

	let INPUT_MULTILINE = false;
	function promptInput(opts) {
		const o = opts && typeof opts === "object" ? opts : {};
		const dlg = inputDialog();
		return new Promise((resolve) => {
			if (INPUT_SETTLE) {
				const prev = INPUT_SETTLE;
				INPUT_SETTLE = null;
				prev(null);
			}
			INPUT_SETTLE = resolve;
			dlg.title.textContent = o.title || t("common.dialog.input_title", "输入");
			dlg.bodyText.textContent = o.body || "";
			dlg.bodyText.classList.toggle("hidden", !o.body);
			dlg.label.textContent = o.label || "";
			dlg.label.classList.toggle("hidden", !o.label);
			INPUT_MULTILINE = !!o.multiline;
			const active = INPUT_MULTILINE ? dlg.textarea : dlg.input;
			const idle = INPUT_MULTILINE ? dlg.input : dlg.textarea;
			dlg.input.classList.toggle("hidden", INPUT_MULTILINE);
			dlg.textarea.classList.toggle("hidden", !INPUT_MULTILINE);
			dlg.input.id = INPUT_MULTILINE ? "" : "anotify-input-field";
			dlg.textarea.id = INPUT_MULTILINE ? "anotify-input-field" : "";
			dlg.label.setAttribute("for", "anotify-input-field");
			active.value = typeof o.value === "string" ? o.value : "";
			idle.value = "";
			dlg.input.type = o.type === "password" ? "password" : "text";
			active.placeholder = o.placeholder || "";
			dlg.ok.textContent = o.confirmLabel || t("common.dialog.confirm", "确认");
			dlg.cancel.textContent = o.cancelLabel || t("common.dialog.cancel", "取消");
			openModal(dlg.backdrop);
			try {
				active.focus({ preventScroll: true });
				active.select();
			} catch (e) {
			}
		});
	}

	function formSnapshot(root) {
		const out = [];
		if (!root || typeof root.querySelectorAll !== "function") return "";
		for (const node of root.querySelectorAll("input, select, textarea")) {
			if (node.type === "checkbox" || node.type === "radio") out.push(node.checked ? "1" : "0");
			else out.push(String(node.value == null ? "" : node.value));
		}
		return out.join("\u0001");
	}

	const DIRTY_CHECKS = new Set();

	function hasUnsavedWork() {
		for (const check of DIRTY_CHECKS) {
			try {
				if (check()) return true;
			} catch (e) {
				continue;
			}
		}
		return false;
	}

	function guardUnload(isDirty) {
		const handler = (event) => {
			let dirty = false;
			try {
				dirty = !!isDirty();
			} catch (e) {
				dirty = false;
			}
			if (!dirty) return;
			event.preventDefault();
			event.returnValue = "";
			return "";
		};
		if (typeof isDirty === "function") DIRTY_CHECKS.add(isDirty);
		window.addEventListener("beforeunload", handler);
		return () => {
			if (typeof isDirty === "function") DIRTY_CHECKS.delete(isDirty);
			window.removeEventListener("beforeunload", handler);
		};
	}

	function guardDirty(modal, opts) {
		const o = opts || {};
		const modalEl = typeof modal === "string" ? document.getElementById(modal) : modal;
		if (!modalEl || !modalEl.classList) return null;
		const custom = typeof o.isDirty === "function" ? o.isDirty : null;
		let baseline = null;
		let confirmPending = false;
		let discardRunning = false;

		const isDirty = () => {
			if (custom) return !!custom();
			if (baseline === null) return false;
			return formSnapshot(modalEl) !== baseline;
		};
		const isClosingOrHidden = () =>
			modalEl.classList.contains("hidden") || modalEl.classList.contains("is-closing");
		const markClean = () => {
			baseline = formSnapshot(modalEl);
			confirmPending = false;
		};

		const discard = () => {
			discardRunning = true;
			confirmPending = false;
			try {
				if (typeof o.onDiscard === "function") o.onDiscard();
			} finally {
				discardRunning = false;
			}
		};

		const requestClose = () => {
			if (discardRunning || confirmPending || isClosingOrHidden()) return;
			if (!isDirty()) {
				discard();
				return;
			}
			confirmPending = true;
			confirmDanger({
				title: o.title || t("common.dialog.discard_title", "放弃未保存的修改？"),
				body: o.body || t("common.dialog.discard_body", "你在此表单中的修改尚未保存。"),
				note: "",
				danger: true,
				confirmLabel: o.confirmLabel || t("common.dialog.discard_confirm", "放弃修改"),
				cancelLabel: o.cancelLabel || t("common.dialog.keep_editing", "继续编辑"),
			}).then(
				(ok) => {
					confirmPending = false;
					if (ok) discard();
				},
				() => {
					confirmPending = false;
				},
			);
		};

		const onDismiss = (event) => {
			event.preventDefault();
			requestClose();
		};
		modalEl.addEventListener("modal:dismiss", onDismiss);
		const stopUnload = guardUnload(() => !isClosingOrHidden() && isDirty());

		return {
			requestClose,
			isDirty,
			markClean,
			release() {
				modalEl.removeEventListener("modal:dismiss", onDismiss);
				stopUnload();
			},
		};
	}

	/* ---------- 「已删除 · 撤销」（#378） ----------
	 * 删除是不可逆的 API 操作，所以撤销**不是**延迟提交（关页面就丢），而是页面在删除成功后
	 * 用快照重建（见各页 onUndo）。这里只提供条本身：一条 5 秒的撤销窗口 + 手动关闭。
	 * 放在底部居中：顶部已经被错误条占了，两个都出现时不该重叠。 */
	const UNDO_WINDOW_MS = 5000;

	/**
	 * undoBar 显示「已删除 · 撤销（5s）」条。
	 *
	 * @param {object} opts
	 * @param {string} opts.message    主文案（如「已删除「foo」」）
	 * @param {Function} [opts.onUndo] 点「撤销」时回调
	 * @param {string} [opts.actionLabel]
	 * @param {string} [opts.hint]
	 * @param {number} [opts.ms]       默认 5000；e2e 可缩短
	 * @returns {{close: Function, undo: Function}}
	 */
	function undoBar(opts) {
		const o = opts && typeof opts === "object" ? opts : {};
		const ms = Number.isFinite(o.ms) && o.ms >= 0 ? o.ms : UNDO_WINDOW_MS;
		let host = document.getElementById("anotify-undo-host");
		if (!host) {
			host = el("div", { id: "anotify-undo-host", class: "undo-host" });
			document.body.append(host);
		}
		const bar = el("div", {
			class:
				"card notice-bar tx-name flex items-center gap-3 px-4 py-3 text-sm shadow-2xl",
			role: "status",
			"data-undo-bar": "",
		});
		const text = el("span", {
			class: "notice-bar-text flex-1 min-w-0",
			text: o.message || "",
		});
		const hint = el("span", {
			class: "notice-bar-hint text-xs",
			text: o.hint || t("common.undo.hint", "5 秒内可撤销"),
		});
		const undo = el("button", {
			type: "button",
			class: "btn btn-ghost btn-sm",
			"data-undo-action": "",
			text: o.actionLabel || t("common.undo.action", "撤销"),
		});
		bar.append(text, hint, el("span", { class: "notice-bar-actions" }, undo));
		host.append(bar);

		let settled = false;
		let timer = null;
		const close = () => {
			if (settled) return;
			settled = true;
			if (timer) clearTimeout(timer);
			bar.remove();
		};
		undo.addEventListener("click", () => {
			if (settled) return;
			close();
			if (typeof o.onUndo === "function") o.onUndo();
		});
		// 手动关闭 = 放弃撤销（用户已经不改主意了）
		if (ms > 0)
			timer = setTimeout(() => {
				settled = true;
				bar.remove();
			}, ms);
		return { close, undo: () => undo.click() };
	}
	/* ---------- agent 自升级：错误码 → 人话（节点列表页 / 节点详情页共用） ----------
	 * 事实源：`docs/contracts/CONTRACT-agent-upgrade.md` §5.1（控制台读侧，冻结）。
	 *
	 * 为什么收在一处：`need_root` 要给出可直接粘的命令、`bad_sha` 要说清「已拒绝」，
	 * 两个页面各写一份映射迟早漂移；文案仍然只从 i18n 取，JS 里不硬编码句子。
	 *
	 * 三种码的来源不同，必须都接：
	 *   · `node_offline` / `agent_binary_unavailable` —— POST 的 409 / 501（Anotify.api 抛出
	 *     的 err.detail 是响应里的 error 串）；
	 *   · `need_root` / `bad_sha` / `download_failed` / `not_supported` / `drain_unconfirmed` —— 节点 upgrade_ack
	 *     失败后被中枢落库到 `nodes.agent_upgrade.error`，随节点列表读回。 */
	const UPGRADE_ERROR_CODES = [
		"need_root",
		"bad_sha",
		"download_failed",
		"not_supported",
		"drain_unconfirmed",
		"node_offline",
		"agent_binary_unavailable",
	];

	/* upgradeErrorCode 把「HTTP 错误对象」收敛成一个可映射的码。
	 * 先按响应里的 error 串精确命中（契约里 error 就是码本身），再按状态码兜底：
	 * 409 只可能是 node_offline、501 只可能是 agent_binary_unavailable（§5）。 */
	function upgradeErrorCode(err) {
		if (!err) return "";
		const raw = String(err.error || err.detail || err.message || "");
		for (const code of UPGRADE_ERROR_CODES) {
			if (raw.indexOf(code) >= 0) return code;
		}
		if (err.status === 409) return "node_offline";
		if (err.status === 501) return "agent_binary_unavailable";
		return "";
	}

	/* upgradeErrorText 码 → 四语言人话。未识别的码原样回显：宁可露出机器串，
	 * 也不要把「为什么失败」换成一句「操作失败」。 */
	function upgradeErrorText(code) {
		if (!code) return "";
		const key = "nodes.upgrade.err." + code;
		const text = t(key, "");
		return text && text !== key ? text : String(code);
	}

	/* upgradeAckStale：`status=sent` 超过 60s 还没变 ok/failed → 节点大概率没回话
	 * （已经断线 / 进程被 kill / ack 丢在重连窗口里）。
	 *
	 * 为什么按 `at` 算而不是按「点了多久」：中枢把 agent_upgrade 落库了
	 * （契约 §5.1），刷新后 `at` 还在 —— 判据在刷新前后必须一致，否则用户一刷新
	 * 就永远看到「升级中」。 */
	const UPGRADE_ACK_TIMEOUT_SEC = 60;
	function upgradeAckStale(rec) {
		if (!rec || rec.status !== "sent") return false;
		const at = Number(rec.at) || 0;
		if (at <= 0) return false;
		return Date.now() / 1000 - at > UPGRADE_ACK_TIMEOUT_SEC;
	}

	/* ---------- v4 信封 / 列表 / 错误工具 ----------
	 *
	 * 页面不再直接摸 `res.items` / `res.status`：一律走这里的函数。
	 * “严格”是这个层的核心：旧形状（裸数组、`{namespaces:[]}`、扁平对象）一律报
	 * 错，不静默回退 —— 回退会把“后端/URL 错了”伪装成“数据是空的”，比报错难查。 */
	function deepCopy(v) {
		if (v === undefined) return undefined;
		return JSON.parse(JSON.stringify(v));
	}
	function isObj(v) {
		return !!v && typeof v === "object" && !Array.isArray(v);
	}
	function arr(v) {
		return Array.isArray(v) ? deepCopy(v) : [];
	}
	function obj(v) {
		return isObj(v) ? deepCopy(v) : {};
	}
	function metaOf(res) {
		return isObj(res && res.metadata) ? res.metadata : {};
	}
	function specOf(res) {
		return isObj(res && res.spec) ? res.spec : {};
	}

	function malformedListError(path, why) {
		const detail = why || "列表响应格式错误";
		const err = new Error(path ? detail + "：" + path : detail);
		err.reason = "malformed_list";
		return err;
	}

	/** 严格列表：返回 `items`（非数组直接抛 `malformed_list`）。 */
	function itemsOf(res) {
		if (!res || !Array.isArray(res.items)) {
			throw malformedListError("", "响应缺少 items 数组");
		}
		return res.items;
	}

	/**
	 * 部署投影（`GET /v1/namespaces/{ns}/deployments`）的读数：**不是** `*List` 信封。
	 *
	 * 契约（resource.yaml · DeploymentList）是裸 `{deployments:[…]}` —— 没有
	 * apiVersion/kind/items，所以 `apiList()`/`itemsOf()` 在这一份上必然抛
	 * `malformed_list`（真实发生过：节点页「已部署能力的实际状态」整块报错）。
	 * 读它只能走 `api()` + 本函数；非数组同样是畸形响应（空列表服务端保证是 `[]`）。
	 */
	function deploymentsOf(res) {
		if (!res || !Array.isArray(res.deployments)) {
			throw malformedListError("", "响应缺少 deployments 数组");
		}
		return res.deployments;
	}

	/** 顶层 `warnings[]`（与资源四键并列）；无 → `[]`。 */
	function warningsOf(res) {
		return res && Array.isArray(res.warnings) ? res.warnings : [];
	}

	/**
	 * `apiList(path)`：GET 一个 `*List` 并严格校验信封。
	 * 返回 `{items, warnings}`；`kind` 缺失或不是 `*List`、`items` 非数组都抛错。
	 */
	async function apiList(path) {
		const res = await api(path);
		if (!res || typeof res.kind !== "string" || !/List$/.test(res.kind)) {
			throw malformedListError(path, "响应不是 *List 信封");
		}
		return { items: itemsOf(res), warnings: warningsOf(res) };
	}

	function statusOf(o) {
		return isObj(o && o.status) ? o.status : {};
	}
	function readyOf(o) {
		return statusOf(o).ready === true;
	}
	function conditionOf(o, type) {
		const list = statusOf(o).conditions;
		if (!Array.isArray(list)) return null;
		return list.find((c) => c && c.type === type) || null;
	}
	function nodesOf(o) {
		const list = statusOf(o).nodes;
		if (!Array.isArray(list)) return [];
		return list.map((n) => ({
			name: n && n.name != null ? n.name : null,
			state: n && n.state != null ? n.state : null,
		}));
	}
	/**
	 * 部署候选（status.deployCandidates）：**部署**判据的投影，与 nodesOf（已持有哪一版）是
	 * 两件事。首次部署前 nodes 恒空、这里非空 —— 部署弹窗只认这一个列表。
	 */
	function deployCandidatesOf(o) {
		const list = statusOf(o).deployCandidates;
		if (!Array.isArray(list)) return [];
		return list.map((n) => ({
			name: n && n.name != null ? n.name : null,
			online: !!(n && n.online === true),
		}));
	}
	function resolvedNext(o) {
		const resolved = statusOf(o).resolved;
		const list = isObj(resolved) && Array.isArray(resolved.next) ? resolved.next : [];
		return list.map((e) => {
			if (typeof e === "string") {
				// `name@version` 写法（契约允许裸名或 name@version）
				const at = e.lastIndexOf("@");
				return at > 0
					? { name: e.slice(0, at), version: e.slice(at + 1), missing: false }
					: { name: e, version: null, missing: false };
			}
			if (!isObj(e)) return { name: null, version: null, missing: true };
			// 明细原样保留：`capability.md §2` 定的是
			// `{name, version, digest, ready, params, missing?}`（解析不到时还有
			// `reason`）。只留 name/version/missing 会把“为什么解析不到”丢掉。
			return deepCopy(e);
		});
	}
	function observedOf(o) {
		const st = statusOf(o);
		const ob = isObj(st.observed) ? st.observed : {};
		return {
			taskId: ob.taskId == null ? null : ob.taskId,
			emits: arr(ob.emits),
			pruned: arr(ob.pruned),
			tasks: obj(ob.tasks),
		};
	}

	/**
	 * 写请求体：深拷贝并剥离服务端字段。
	 * - 总是剔 `status`（写 status → 400 `status_not_writable`）；
	 * - `{create:true}` 再剔 uid/resourceVersion/creationTimestamp（服务端生成）；
	 * - name/namespace/version/displayName/spec 原样保留。
	 */
	function writable(res, opts) {
		const create = !!(opts && opts.create);
		const body = deepCopy(isObj(res) ? res : {});
		delete body.status;
		if (isObj(body.metadata)) {
			if (create) {
				delete body.metadata.uid;
				delete body.metadata.resourceVersion;
				delete body.metadata.creationTimestamp;
			}
		}
		return body;
	}

	function resourceVersionError() {
		const err = new Error(
			t(
				"common.resource_version_required",
				"写入缺少 resourceVersion，请刷新后重试",
			),
		);
		err.reason = "resource_version_required";
		return err;
	}

	/** PATCH/PUT body 注入 `metadata.resourceVersion`（CAS 不可选）。 */
	function withResourceVersion(body, rv) {
		if (rv == null || rv === "") throw resourceVersionError();
		const out = deepCopy(isObj(body) ? body : {});
		if (!isObj(out.metadata)) out.metadata = {};
		out.metadata.resourceVersion = String(rv);
		return out;
	}

	/** DELETE 的 CAS 传输：`?resourceVersion=<encoded>`（契约 §2.8.2 假设）。 */
	function deletePath(path, rv) {
		if (rv == null || rv === "") throw resourceVersionError();
		const str = String(path);
		return (
			str +
			(str.indexOf("?") >= 0 ? "&" : "?") +
			"resourceVersion=" +
			encodeURIComponent(String(rv))
		);
	}

	function isConflict(err) {
		return !!err && err.status === 409 && err.reason === "resource_version_conflict";
	}

	function isInFlightTasks(err) {
		return !!err && err.status === 409 && err.reason === "in_flight_tasks";
	}

	/**
	 * requestUninstall 发一次卸载；被「还有任务在跑」（409 in_flight_tasks）挡住时问一次再带 force 重发。
	 * 那些任务真的在跑，重新加载永远不会成功（#803）：出路是显式强制卸载，它只关掉新触发解析。
	 * @param {(force: boolean) => Promise<*>} send 发卸载请求（force 为真时自带 ?force=true）
	 * @returns {Promise<boolean>} 真=已卸载（含强制）；假=用户在强制确认里取消
	 */
	async function requestUninstall(send) {
		try {
			await send(false);
			return true;
		} catch (error) {
			if (!isInFlightTasks(error)) throw error;
		}
		const ok = await confirmDanger({
			title: t("common.uninstall_in_flight.title", "还有任务在跑"),
			body: t(
				"common.uninstall_in_flight.body",
				"卸载会删掉这个实例装出的能力与源，而这些能力上还有在跑的任务。",
			),
			note: t(
				"common.uninstall_in_flight.note",
				"强制卸载后它们仍按装的时候那份定义跑完，只是新的触发不再命中它。想等它们跑完，就取消、稍后再试。",
			),
			confirmLabel: t("common.uninstall_in_flight.confirm", "强制卸载"),
		});
		if (!ok) return false;
		await send(true);
		return true;
	}

	/** 编辑 JSON 字段的统一入口；失败抛可显示错误（原文由页面留着，不清空输入）。 */
	function parseJSON(text, label) {
		const src = text == null ? "" : String(text);
		try {
			return JSON.parse(src);
		} catch (e) {
			const err = new Error(
				(label ? label + " " : "") +
					t("common.invalid_json", { msg: e.message }, "不是合法 JSON：{msg}"),
			);
			err.reason = "invalid_json";
			err.text = src;
			err.cause = e;
			throw err;
		}
	}

	/* ---------- v4 资源模型（纯投影，不做旧字段兜底） ----------
	 * 页面只消费这里的形状；缺字段给 null / []，不抛。
	 * 注意：这些函数只读已知 v4 字段 —— 不认识的字段（例如 v3 残留）不会
	 * 被“魔术重命名”成新字段，宁可显示空也不能把旧语义偷渡进来。 */
	function modelCapability(res) {
		const meta = metaOf(res);
		const st = statusOf(res);
		return {
			name: meta.name == null ? null : meta.name,
			namespace: meta.namespace == null ? null : meta.namespace,
			version: meta.version == null ? null : meta.version,
			displayName: meta.displayName == null ? null : meta.displayName,
			resourceVersion: meta.resourceVersion == null ? null : meta.resourceVersion,
			spec: obj(specOf(res)),
			status: obj(st),
			conditions: arr(st.conditions),
			ready: st.ready === true,
			/* #432：status.enabled 是开关行的**派生投影**（契约：没有开关行 = 启用）。
			 * 所以只有显式 false 才算停用 —— 缺字段时按「启用」读，不能凭一个缺字段
			 * 把一个默认启用的能力显示成停用。 */
			enabled: st.enabled !== false,
			nodes: nodesOf(res),
			deployCandidates: deployCandidatesOf(res),
			deployExcluded: arr(st.deployExcluded),
			resolvedNext: resolvedNext(res),
			observed: observedOf(res),
			installedFrom: st.installedFrom == null ? null : st.installedFrom,
		};
	}

	function textOrNull(v) { // 空串与缺字段同义：都不渲染成一个空格，调用方按 null 走「没配」分支
		if (v == null) return null;
		const s = String(v);
		return s === "" ? null : s;
	}

	function modelEnvelope(raw) { // 只投影四个维度（poll 与 webhook 同形状）；没配的维度给 null，由页面自己显示默认语义
		if (!isObj(raw)) return null;
		const src = (v) =>
			isObj(v)
				? {
						header: textOrNull(v.header),
						pointer: textOrNull(v.pointer),
						joinFrom: textOrNull(v.joinFrom),
						whole: v.whole === true,
					}
				: null;
		return {
			items: textOrNull(raw.items),
			type: src(raw.type),
			deliveryId: src(raw.deliveryId),
			payload: src(raw.payload),
		};
	}

	/**
	 * Source 读投影。
	 *
	 * **绝不包含 token / secret**：GET 响应本来就不回显它们，这里再用白名单
	 * 逐字段投影一次（而不是整体展开 config），防止后端误发/页面误用。
	 */
	function modelSource(res) {
		const meta = metaOf(res);
		const spec = specOf(res);
		const st = statusOf(res);
		const cfg = isObj(spec.config) ? spec.config : {};
		return {
			name: meta.name == null ? null : meta.name,
			namespace: meta.namespace == null ? null : meta.namespace,
			resourceVersion: meta.resourceVersion == null ? null : meta.resourceVersion,
			displayName: meta.displayName == null ? null : meta.displayName,
			kind: spec.kind == null ? null : spec.kind,
			enabled: spec.enabled === true,
			config: {
				hookUrl: cfg.hookUrl != null ? cfg.hookUrl : st.hookUrl != null ? st.hookUrl : null,
				secretSet: cfg.secretSet === true,
				payloadSchema: cfg.payloadSchema == null ? null : deepCopy(cfg.payloadSchema),
				sample: cfg.sample == null ? null : deepCopy(cfg.sample),
				payload: cfg.payload == null ? null : deepCopy(cfg.payload),
				expr: cfg.expr == null ? null : cfg.expr,
				tz: cfg.tz == null ? null : cfg.tz,
				url: textOrNull(cfg.url), // kind: poll 的拉取面：同样是白名单投影（headers/secretRef 不进来，前者可能夹带凭据）
				maxBodyBytes: typeof cfg.maxBodyBytes === "number" && Number.isFinite(cfg.maxBodyBytes) ? cfg.maxBodyBytes : null,
				schedule: isObj(cfg.schedule)
					? { expr: textOrNull(cfg.schedule.expr), tz: textOrNull(cfg.schedule.tz) }
					: null,
				timeoutMs: typeof cfg.timeoutMs === "number" ? cfg.timeoutMs : null,
				maxItems: typeof cfg.maxItems === "number" ? cfg.maxItems : null,
				envelope: modelEnvelope(cfg.envelope),
			},
			targets: arr(spec.targets),
			health: st.health == null ? null : st.health,
			lastFiredAt: st.lastFiredAt == null ? null : st.lastFiredAt,
			nextFireAt: st.nextFireAt == null ? null : st.nextFireAt,
			lastPollAt: st.lastPollAt == null ? null : st.lastPollAt,
			lastError: st.lastError == null ? null : String(st.lastError),
			consecutiveFailures: st.consecutiveFailures == null ? 0 : st.consecutiveFailures,
			skippedOverlaps: st.skippedOverlaps == null ? 0 : st.skippedOverlaps,
			cursor: st.cursor == null ? null : st.cursor,
			// 契约 api-conventions §7.2：boolean（所有 target 可解析才是 true）。
			// 明细在 trace/events 的 dispatched/pruned 里，不在这里再存一份数组。
			targetsResolved: !!st.targetsResolved,
			/* 源没有 installedFrom 这个事实（只在 CapabilityStatus 里）。 */
		};
	}

	/** Package YAML reader shared ONLY by Playbook normalization and its mock.
	 * JSON is YAML too. Block/flow collections, quoted scalars and literal/folded
	 * blocks cover authored packages; unsupported YAML is an explicit error, never {}.
	 * The original spec.files map is not serialized by this reader or changed.
	 */
	function parsePlaybookDocument(source) {
		if (typeof source !== "string") throw new Error("Package document must be text");
		try { return JSON.parse(source); } catch (_) { /* Read authored YAML below. */ }
		const lines = source.replace(/\r\n?/g, "\n").split("\n");
		const fail = message => { throw new Error("YAML: " + message); };
		const clean = text => {
			let quote = "";
			for (let i = 0; i < text.length; i++) {
				const char = text[i];
				if (quote) {
					if (char === "\\" && quote === '"') { i++; continue; }
					if (char === quote) {
						if (quote === "'" && text[i + 1] === "'") { i++; continue; }
						quote = "";
					}
				} else if (char === "'" || char === '"') quote = char;
				else if (char === "#" && (i === 0 || /\s/.test(text[i - 1]))) return text.slice(0, i).trimEnd();
			}
			return text.trimEnd();
		};
		const scalar = text => {
			text = clean(text).trim();
			if (!text) return null;
			if (/^[!&*]|^<<:/.test(text)) fail("tags, anchors and aliases are not supported by this package reader");
			if (text.startsWith('"')) { try { return JSON.parse(text); } catch (_) { fail("invalid double-quoted scalar"); } }
			if (text.startsWith("'")) {
				if (!text.endsWith("'")) fail("unterminated single-quoted scalar");
				return text.slice(1, -1).replaceAll("''", "'");
			}
			if (text === "true") return true;
			if (text === "false") return false;
			if (text === "null" || text === "~") return null;
			if (/^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:e[+-]?\d+)?$/i.test(text)) return Number(text);
			return text;
		};
		function flow(text) {
			let pos = 0;
			const ws = () => { while (/\s/.test(text[pos] || "") && pos < text.length) pos++; };
			function token(key = false) {
				ws(); const start = pos;
				if (text[pos] === "'" || text[pos] === '"') {
					const quote = text[pos++]; let closed = false;
					while (pos < text.length) {
						if (text[pos] === "\\" && quote === '"') { pos += 2; continue; }
						if (text[pos++] === quote) {
							if (quote === "'" && text[pos] === "'") { pos++; continue; }
							closed = true; break;
						}
					}
					if (!closed) fail("unterminated flow scalar");
				} else while (pos < text.length && !",]}".includes(text[pos]) && !(key && text[pos] === ":")) pos++;
				return scalar(text.slice(start, pos));
			}
			function value() {
				ws(); const char = text[pos];
				if (char !== "[" && char !== "{") return token();
				pos++; const end = char === "[" ? "]" : "}"; const result = char === "[" ? [] : {};
				ws(); if (text[pos] === end) { pos++; return result; }
				while (pos < text.length) {
					if (char === "[") result.push(value());
					else {
						const key = token(true); ws(); if (text[pos++] !== ":") fail("flow mapping requires colon");
						if (typeof key !== "string" || Object.prototype.hasOwnProperty.call(result, key) || ["__proto__", "constructor", "prototype"].includes(key)) fail("invalid or duplicate mapping key");
						result[key] = value();
					}
					ws(); if (pos >= text.length) fail("unterminated flow collection");
					const separator = text[pos++];
					if (separator === end) return result;
					if (separator !== ",") fail("invalid flow delimiter");
					ws(); if (text[pos] === end) { pos++; return result; }
				}
				fail("unterminated flow collection");
			}
			const result = value(); ws(); if (pos !== text.length) fail("trailing flow content"); return result;
		}
		const inline = text => /^[\[{]/.test(text.trim()) ? flow(clean(text).trim()) : scalar(text);
		const indent = line => { if (/^\s*\t/.test(line)) fail("tab indentation is not supported"); return /^ */.exec(line)[0].length; };
		const blank = line => !clean(line).trim() || ["---", "..."].includes(clean(line).trim());
		let index = 0;
		const skip = () => { while (index < lines.length && blank(lines[index])) index++; };
		const pair = text => {
			let quote = "";
			for (let i = 0; i < text.length; i++) {
				const ch = text[i];
				if (quote) { if (ch === "\\" && quote === '"') i++; else if (ch === quote) quote = ""; }
				else if (ch === "'" || ch === '"') quote = ch;
				else if (ch === ":" && (i + 1 === text.length || /\s/.test(text[i + 1]))) return [scalar(text.slice(0, i)), text.slice(i + 1).trim()];
			}
			return null;
		};
		function blockValue(text, parentIndent) {
			if (/^[|>][+-]?$/.test(text)) {
				const chunk = []; let contentIndent = null;
				while (index < lines.length) {
					const line = lines[index];
					if (line.trim() && indent(line) <= parentIndent) break;
					if (line.trim() && contentIndent == null) contentIndent = indent(line);
					if (line.trim() && indent(line) < contentIndent) fail("invalid indentation in block scalar.");
					chunk.push(line.trim() ? line.slice(contentIndent) : ""); index++;
				}
				let result = chunk.join("\n");
				if (text[0] === ">") result = result.replace(/([^\n])\n(?=[^\n])/g, "$1 ");
				if (text.endsWith("-")) return result.replace(/\n+$/, "");
				if (text.endsWith("+")) return result + "\n";
				return result.replace(/\n+$/, "") + "\n";
			}
			if (text) {
				// 折行标量：续行缩进更深且不是「键:」/序列项 → 同一段文字（YAML 允许），拼空格。
				const parts = [text];
				while (index < lines.length) {
					const line = lines[index];
					if (!line.trim()) { skip(); continue; }
					if (indent(line) <= parentIndent) break;
					const cont = clean(line.slice(indent(line))).trim();
					if (pair(cont) || /^(?:-|>|\|)(?:\s|$)/.test(cont)) break;
					// 引号只开不合的续行不做拼接：那样拼出来的串是坏的，交给 inline() 照旧报「invalid … scalar」。
					if (/^["']/.test(parts[parts.length - 1]) && !/["']$/.test(cont)) break;
					parts.push(cont); index++;
				}
				return inline(parts.join(" "));
			}
			skip(); return index < lines.length && indent(lines[index]) > parentIndent ? block(indent(lines[index])) : null;
		}
		function assign(out, entry, level) {
			const [key, text] = entry;
			if (typeof key !== "string" || !key || Object.prototype.hasOwnProperty.call(out, key) || ["__proto__", "constructor", "prototype", "<<"].includes(key)) fail("invalid or duplicate mapping key");
			out[key] = blockValue(text, level);
		}
		function block(level) {
			skip(); const sequence = /^-(?:\s|$)/.test(lines[index].slice(level)); const out = sequence ? [] : {};
			while (index < lines.length) {
				skip(); if (index >= lines.length || indent(lines[index]) < level) break;
				if (indent(lines[index]) !== level) fail("unexpected indentation at line " + (index + 1));
				const text = clean(lines[index].slice(level)); index++;
				if (sequence) {
					if (!/^-(?:\s|$)/.test(text)) fail("mixed sequence and mapping");
					const rest = text.slice(1).trim(); const entry = pair(rest);
					if (!entry) out.push(blockValue(rest, level));
					else {
						const item = {}; assign(item, entry, level + 2);
						skip();
						if (index < lines.length && indent(lines[index]) > level) {
							const continuation = block(indent(lines[index]));
							if (Array.isArray(continuation)) fail("sequence item continuation must be a mapping");
							for (const [k, v] of Object.entries(continuation)) { if (k in item) fail("duplicate sequence mapping key"); item[k] = v; }
						}
						out.push(item);
					}
				} else {
					const entry = pair(text); if (!entry) fail("expected mapping at line " + index); assign(out, entry, level);
				}
			}
			return out;
		}
		skip(); if (index === lines.length) fail("empty document");
		const result = block(indent(lines[index])); skip(); if (index !== lines.length) fail("trailing document"); return result;
	}

	function modelPlaybook(res) {
		const meta = metaOf(res);
		const spec = specOf(res);
		const st = statusOf(res);
		let manifest = null;
		if (isObj(spec.files) && typeof spec.files["playbook.yaml"] === "string") {
			try { manifest = parsePlaybookDocument(spec.files["playbook.yaml"]); }
			catch (error) { throw new Error(error && error.message != null ? String(error.message) : String(error)); }
		}
		const packageSpec = manifest && isObj(manifest.spec) ? manifest.spec : {};
		const out = {
			slug: meta.name == null ? null : meta.name,
			namespace: meta.namespace == null ? null : meta.namespace,
			version: meta.version == null ? null : meta.version,
			displayName: meta.displayName == null ? null : meta.displayName,
			resourceVersion: meta.resourceVersion == null ? null : meta.resourceVersion,
			valuesSchema: packageSpec.values == null ? null : deepCopy(packageSpec.values),
			capabilities: arr(packageSpec.capabilities),
			sources: arr(packageSpec.sources),
			status: {
				ready: st.ready === true,
				unapplied: arr(st.unapplied),
				total: st.total == null ? null : st.total,
				conditions: arr(st.conditions),
				/* `status.blocker` 不在 PlaybookStatus 里（服务端从不发）：模型不再透传，
			 * 页面也不再渲染「优先处理」。 */
				items: arr(st.items),
				sources: obj(st.sources),
				lastInstallId: st.lastInstallId == null ? null : st.lastInstallId,
			},
		};
		// 只有 ?includeBody=true 的响应才带 files（原始未渲染模板）
		if (isObj(spec.files)) out.files = deepCopy(spec.files);
		return out;
	}

	modelPlaybook.parseDocument = parsePlaybookDocument;

	/** 回执里 created / skipped 的统一形状：`{capabilities:[], sources:[]}`。 */
	function createdBucket(v) {
		return {
			capabilities: arr(isObj(v) ? v.capabilities : null),
			sources: arr(isObj(v) ? v.sources : null),
		};
	}

	function modelReceipt(res) {
		const r = isObj(res) ? res : {};
		const install = isObj(r.install) ? r.install : {};
		const pb = isObj(r.playbook) ? r.playbook : {};
		return {
			// 包身份：按版本安装时 version / filesDigest 记的是**这次真的用的那一份**，回执视图能与版本历史逐字对上。
			playbook: isObj(r.playbook)
				? {
					name: pb.name == null ? null : pb.name,
					version: pb.version == null ? null : pb.version,
					filesDigest: pb.filesDigest == null ? null : pb.filesDigest,
				}
				: null,
			// 顶层 source 是安装来源（inline / oci:…），不是资源的 spec.source。
			source: r.source == null ? null : r.source,
			namespace: r.namespace == null ? null : r.namespace,
			install: {
				id: install.id == null ? null : install.id,
				at: install.at == null ? null : install.at,
				dryRun: install.dryRun === true,
			},
			values: r.values == null ? null : deepCopy(r.values),
			valuesDigest: r.valuesDigest == null ? null : r.valuesDigest,
			// playbook.md §4.5：created / skipped 是**对象**（能力、源两条轴各自一组），
			// 不是数组 —— 用 arr() 强转会把它变成 []，回执 12 格就少两格。
			created: createdBucket(r.created),
			skipped: createdBucket(r.skipped),
			upgraded: arr(r.upgraded),
			unapplied: arr(r.unapplied),
			external: arr(r.external),
			pending: arr(r.pending),
			notes: arr(r.notes),
			conflicts: arr(r.conflicts),
		};
	}

	function modelInstallGroup(group) {
		const g = isObj(group) ? group : {};
		return {
			release: g.release == null ? null : String(g.release),
			valuesDigest: g.valuesDigest == null ? null : g.valuesDigest,
			values: g.values == null ? null : deepCopy(g.values),
			firstAt: g.firstAt == null ? (g.installedAt == null ? null : g.installedAt) : g.firstAt,
			lastAt: g.lastAt == null ? (g.installedAt == null ? null : g.installedAt) : g.lastAt,
			uninstalledAt: g.uninstalledAt == null ? null : g.uninstalledAt,
			attempts: typeof g.attempts === "number" ? g.attempts : 0,
			lastInstallId: g.lastInstallId == null ? null : g.lastInstallId,
			capabilities: arr(g.capabilities),
			sources: arr(g.sources),
		};
	}

	/**
	 * Task 模型。
	 * `phase` 小写成小写（六态）；`envDiagnostics` **只保留 name/source**，
	 * 不显示值（契约：环境变量值只在本机）。
	 */
	function modelTask(res) {
		const meta = metaOf(res);
		const spec = specOf(res);
		const st = statusOf(res);
		const cap = isObj(spec.capability) ? spec.capability : null;
		const result = isObj(st.result) ? st.result : {};
		const attemptPhase = (p) => (p == null ? null : String(p).toLowerCase());
		return {
			name: meta.name == null ? null : meta.name,
			namespace: meta.namespace == null ? null : meta.namespace,
			resourceVersion: meta.resourceVersion == null ? null : meta.resourceVersion,
			creationTimestamp:
				meta.creationTimestamp == null ? null : meta.creationTimestamp,
			traceUID: spec.traceUID == null ? null : spec.traceUID,
			/* TaskSpec 只有 traceUID/parentRef/parentTaskId/capability/params：
			 * `sequence` 与 `sourceRef` 都不在契约里，也不被任何页面消费 —— 删掉，
			 * 免得以后有人拿它们当真实字段用。 */
			parentRef: spec.parentRef == null ? null : spec.parentRef,
			parentTaskId: spec.parentTaskId == null ? null : spec.parentTaskId,
			rerunOf: spec.rerunOf == null ? null : spec.rerunOf,
			capability: cap
				? {
						name: cap.name == null ? null : cap.name,
						version: cap.version == null ? null : cap.version,
						digest: cap.digest == null ? null : cap.digest,
					}
				: null,
			params: spec.params == null ? null : deepCopy(spec.params),
			phase: attemptPhase(st.phase),
			waitingReason: st.waitingReason == null ? null : st.waitingReason,
			nextAttemptAt: st.nextAttemptAt == null ? null : st.nextAttemptAt,
			nodeName: st.nodeName == null ? null : st.nodeName,
			instanceId: st.instanceId == null ? null : st.instanceId,
			attempt: st.attempt == null ? null : st.attempt,
			attemptIndex: st.attemptIndex == null ? 1 : st.attemptIndex,
			maxAttempts: st.maxAttempts == null ? null : st.maxAttempts,
			idempotent: st.idempotent === true,
			leaseExpiresAt: st.leaseExpiresAt == null ? null : st.leaseExpiresAt,
			assignmentExpiresAt: st.assignmentExpiresAt == null ? null : st.assignmentExpiresAt,
			startedAt: st.startedAt == null ? null : st.startedAt,
			finishedAt: st.finishedAt == null ? null : st.finishedAt,
			cancelRequestedAt: st.cancelRequestedAt == null ? null : st.cancelRequestedAt,
			cancelReason: st.cancelReason == null ? null : st.cancelReason,
			stopIntent: st.stopIntent == null ? null : st.stopIntent,
			dispatchStaleRejects: st.dispatchStaleRejects == null ? null : st.dispatchStaleRejects,
			configRevision: st.configRevision == null ? null : st.configRevision,
			namespaceVarsRevision:
				st.namespaceVarsRevision == null ? null : st.namespaceVarsRevision,
			envDiagnostics: (Array.isArray(st.envDiagnostics) ? st.envDiagnostics : [])
				.filter((e) => isObj(e))
				.map((e) => ({
					name: e.name == null ? null : e.name,
					source: e.source == null ? null : e.source,
				})),
			result: {
				summary: result.summary == null ? null : result.summary,
				artifacts: arr(result.artifacts),
				error: isObj(result.error) ? deepCopy(result.error) : null,
			},
			attempts: (Array.isArray(st.attempts) ? st.attempts : [])
				.filter((a) => isObj(a))
				.map((a) => ({
					attempt: a.attempt == null ? null : a.attempt,
					nodeName: a.nodeName == null ? null : a.nodeName,
					slot: a.slot == null ? null : a.slot,
					phase: attemptPhase(a.phase),
					exitCode: a.exitCode == null ? null : a.exitCode,
					error: a.error == null ? null : a.error,
					startedAt: a.startedAt == null ? null : a.startedAt,
					finishedAt: a.finishedAt == null ? null : a.finishedAt,
					reapedAt: a.reapedAt == null ? null : a.reapedAt,
					reclaimReason: a.reclaimReason == null ? null : a.reclaimReason,
					durationSec: a.durationSec == null ? null : a.durationSec,
				})),
		};
	}

	/**
	 * Node 模型（cluster-scoped）。
	 * 三层配置：machineVars / nodeVars / namespaceVars；双 revision：configRevision ≠ appliedRevision。
	 * `connectState` 是页面上唯一的「连接状态」（#614）：「连过」= 此刻有会话（status.online）或节点自报过硬事实；lastSeenAt 只说明见过，不能当判据。
	 */
	function modelNode(res) {
		const meta = metaOf(res), spec = specOf(res), st = statusOf(res);
		// v4：`?namespace=` 的读上下文在**信封顶层**（resource.yaml · Node.context），
		// 不在 status 里 —— 把「读的是哪个 ns」塞进 status，会让它和「这个 ns 的
		// 值」混在一起（resource_node.go · nodeReadEnvelope）。
		const readContext = isObj(res && res.context) ? res.context : {};
		const context = readContext.namespace ? { namespace: readContext.namespace } : null;
		const configRevision = st.configRevision ?? null, appliedRevision = st.appliedRevision ?? null;
		const lastSeenAt = st.lastSeenAt ? String(st.lastSeenAt) : null;
		const agentVersion = st.agentVersion ? String(st.agentVersion) : null;
		const targetVersion = st.targetVersion ? String(st.targetVersion) : null;
		const appliedHash = st.appliedHash ? String(st.appliedHash) : null;
		const appliedNumber = Number(String(appliedRevision ?? ""));
		const everConnected = st.online === true || agentVersion != null || appliedHash != null || (Number.isFinite(appliedNumber) && appliedNumber > 0);
		const pending = everConnected && String(appliedRevision ?? "") !== String(configRevision ?? "");
		const localLimits = obj(st.localLimits), nodeLimits = obj(spec.limits);
		// 实例槽位（v4）：`NodeInstanceRef` 只有 `{id, task, busy}`（api/resource.yaml）。
		// `id` 是实例身份（`nins_…`），**没有** v3 的 slot / taskId / assignmentId /
		// attempt / leaseId —— 那些字段在这里一律不读，也不“等价映射”成旧名，否则
		// 页面会显示一份服务端从未说过的事实。空位身份由调用方的下标提供。
		const instances = Array.isArray(st.instances) ? st.instances.filter(isObj).map(x => {
			// busy 缺失 = 未知；显式 false 才是 idle（终态 Task 不证明物理回收）
			const busy = typeof x.busy === "boolean" ? x.busy : null;
			return {
				id: x.id == null ? null : String(x.id),
				task: x.task == null ? null : String(x.task),
				busy,
				occupancy: busy === null ? "unknown" : busy ? "occupied" : "idle",
			};
		}) : null;
		const node = {
			name: meta.name ?? null, resourceVersion: meta.resourceVersion ?? null,
			spec: { namespaces: arr(spec.namespaces), vars: obj(spec.vars), limits: nodeLimits, tags: arr(spec.tags) },
			status: obj(st), machineVars: obj(st.machineVars), localVars: obj(st.localVars), nodeVars: obj(st.nodeVars),
			localLimits, machineLimits: isObj(st.machineLimits) ? obj(st.machineLimits) : {
				total: localLimits.total ?? nodeLimits.total ?? null,
				perCapability: { ...obj(nodeLimits.perCapability), ...obj(localLimits.perCapability) },
			},
			configRevision, appliedRevision, appliedHash,
			agentVersion, targetVersion,
			lastSeenAt, pending,
			drainedAt: st.draining === true && st.drainedAt ? String(st.drainedAt) : null,
			drainedBy: st.draining === true && st.drainedBy ? String(st.drainedBy) : "",
			connectState: !everConnected
				? "never"
				: st.online === true
					? (pending ? "applying" : st.draining === true ? "draining" : "online")
					: st.online === false ? "offline" : "unknown",
			// 排空是独立事实（api/resource.yaml · NodeStatus.draining）：离线也能被置排空。
			draining: st.draining === true,
			supervisor: st.supervisor == null ? null : String(st.supervisor),
			upgrade: isObj(st.upgrade) ? {
				status: String(st.upgrade.status || ""),
				phase: st.upgrade.phase == null ? null : String(st.upgrade.phase),
				phases: (Array.isArray(st.upgrade.phases) ? st.upgrade.phases : [])
					.filter((p) => isObj(p))
					.map((p) => ({ phase: String(p.phase || ""), at: p.at == null ? null : String(p.at) })),
				fromVersion: st.upgrade.fromVersion == null ? null : String(st.upgrade.fromVersion),
				toVersion: st.upgrade.toVersion == null ? null : String(st.upgrade.toVersion),
				error: st.upgrade.error == null ? null : String(st.upgrade.error),
				message: st.upgrade.message == null ? null : String(st.upgrade.message),
				startedAt: st.upgrade.startedAt == null ? null : String(st.upgrade.startedAt),
				updatedAt: st.upgrade.updatedAt == null ? null : String(st.upgrade.updatedAt),
			} : null,
			overrideStale: typeof st.overrideStale === "boolean" ? st.overrideStale : null,
			instances, effectiveNamespaces: arr(st.effectiveNamespaces), context,
			namespaceVars: context ? obj(st.namespaceVars) : null,
			effectiveVars: context ? obj(st.effectiveVars) : null,
		};
		node.configState = nodeConfigState(node);
		return node;
	}

	function nodeConfigState(n) {
		const connect = n && n.connectState;
		if (connect === "never") return "never";
		if (connect === "offline") return "offline";
		if (connect !== "online" && connect !== "applying" && connect !== "draining") return "unknown";
		const cfg = n && n.configRevision != null ? String(n.configRevision) : "";
		const applied = n && n.appliedRevision != null ? String(n.appliedRevision) : "";
		if (cfg === "" && applied === "") return "unknown";
		if (cfg === applied) return "applied";
		if (applied === "0" || applied === "") return "pending";
		if (cfg === "") return "unknown";
		return "applying";
	}

	const CONFIG_TONE = { applied: "badge-success", applying: "badge-warn", pending: "badge-warn" };
	function nodeConfigTone(n) {
		return CONFIG_TONE[nodeConfigState(n)] || "badge-neutral";
	}
	function nodeConfigLabel(n) {
		const state = nodeConfigState(n);
		if (state === "never") return t("res.common.never_connected");
		if (state === "offline") {
			return n && n.lastSeenAt ? t("res.common.offline_since", { ago: timeAgo(n.lastSeenAt) }) : t("res.common.offline");
		}
		if (state === "pending") return t("namespace.v4.node_status_pending");
		if (state === "applying") return t("res.common.applying_config");
		if (state === "unknown") return t("nodes.v4.unknown");
		return t("namespace.v4.node_status_applied");
	}

	const CONNECT_TONE = { online: "badge-success", applying: "badge-warn", draining: "badge-warn" };
	function nodeConnectTone(n) {
		return CONNECT_TONE[(n && n.connectState) || ""] || "badge-neutral";
	}
	function nodeDrainActive(n) {
		return Boolean(n && n.draining === true && n.connectState !== "draining");
	}
	function nodeUpgradeState(n) {
		const target = n && n.targetVersion ? String(n.targetVersion) : "";
		if (!target) return "";
		if (target === "dev" || target.includes("dirty")) return "available";
		return n.agentVersion === target ? "latest" : "available";
	}
	function nodeConnectLabel(n) {
		const state = n && n.connectState;
		if (state === "never") return t("res.common.never_connected");
		if (state === "offline") {
			return n.lastSeenAt
				? t("res.common.offline_since", { ago: timeAgo(n.lastSeenAt) })
				: t("res.common.offline");
		}
		if (state === "applying") return t("res.common.applying_config");
		if (state === "draining") return t("res.common.draining_online");
		if (state === "online") return t("res.common.online");
		return t("nodes.v4.unknown");
	}

	/**
	 * Edge 只读投影：v4 的 wire 是 `{from, to, kind}`（api/resource.yaml ·
	 * CapabilityEdge，`kind` ∈ `capability|source`），**没有** fromIsSource /
	 * fromRef / toRef / position / port / priority —— 那些是 v3 的边记录形状，
	 * 这里一律不读，也不改名映射（否则页面会显示服务端从未给出的字段）。
	 */
	function modelEdge(item) {
		const e = isObj(item) ? item : {};
		return {
			from: e.from == null ? null : String(e.from),
			to: e.to == null ? null : String(e.to),
			kind: e.kind === "source" || e.kind === "capability" ? e.kind : null,
		};
	}

	/** Event uses the W6 resource envelope only, never the obsolete flat row. */
	function modelEvent(row) {
		const r = isObj(row) ? row : {};
		const meta = metaOf(r);
		const spec = specOf(r);
		const st = statusOf(r);
		return {
			name: meta.name == null ? null : meta.name,
			uid: meta.uid == null ? null : meta.uid,
			creationTimestamp: meta.creationTimestamp == null ? null : meta.creationTimestamp,
			namespace: meta.namespace == null ? null : meta.namespace,
			reason: spec.reason == null ? null : spec.reason,
			/* v4 的 EventSpec **刻意没有 severity**（events.yaml：Normal/Warning 是
			 * v3 的观察字段，v4 用 reason + pruned 表达）。这里原来透传 `spec.type`，
			 * 于是真实数据里恒为 undefined —— 首页每条事件行的第三个 chip 变成空
			 * 药丸，被 #382 的 44px 最小尺寸撑成一个空圆圈。删掉，别再让页面以为
			 * 有这个字段可用。 */
			involvedObject: isObj(spec.involvedObject) ? deepCopy(spec.involvedObject) : null,
			traceUID: spec.traceUID == null ? null : spec.traceUID,
			eventType: spec.eventType == null ? null : spec.eventType,
			/* #432：来源类别（source 外部投递 / test 人工试跑）。事件流默认不含 test 行，
			 * 但 trace 全景与显式 `?origin=test` 会带它们过来——页面据此标「手动试跑」，
			 * 而不是把一次人工动作当成外部输入。 */
			origin: spec.origin == null ? null : spec.origin,
			deliveryId: spec.deliveryId == null ? null : spec.deliveryId,
			payload: spec.payload == null ? null : deepCopy(spec.payload),
			/* EventSpec 没有 signature（events.yaml）：签名事实不在事件信封里。
			 * 之前页面把它印进「查看原始 JSON」的 `"signature": null`，删掉。 */
			dispatched: Number.isFinite(Number(st.dispatched)) ? Number(st.dispatched) : 0,
			failedCount: Number.isFinite(Number(st.failedCount)) ? Number(st.failedCount) : 0,
			prunedCount: Number.isFinite(Number(st.prunedCount)) ? Number(st.prunedCount) : 0,
			// pruned 原样透传（对象 `{reason,detail}` 或 null）：不转计数、不转数组。
			pruned: st.pruned == null ? null : deepCopy(st.pruned),
			deliveredAt: st.deliveredAt == null ? null : st.deliveredAt,
		};
	}

	/* 全站事件流的一行 —— `GET /v1/admin/events`（api/auth.yaml · AdminEvent）。
	 *
	 * 这个端点的数据源是 **events**（#80：事件中心里没有「通知」这个实体），响应键名 `events`，
	 * 行是七个**扁平**字段（internal/store/admin.go · AdminGlobalEvent）：
	 * id / namespaceId / source / type / traceId / deliveryId / createdAt。没有信封、
	 * 也就没有 metadata/spec/status —— 所以这里不用 metaOf/specOf，直接读行。
	 *
	 * 管理后台「全局事件流」表原来按旧通知实体读 title / username / agentState：三个名字服务端
	 * 一个都不发，于是整表空白、第三列印出 `undefined` 徽章（#456）。字段名只在这一层读一次，
	 * 页面拿 `model.adminEvent(row)` 渲染；scripts/admin-messages.test.mjs 就盯这一层
	 * （把名字改回旧名 → 三列断言必红）。
	 */
	function modelAdminEvent(row) {
		const r = isObj(row) ? row : {};
		const str = (v) => (v == null ? "" : String(v));
		return {
			id: str(r.id),
			namespaceId: str(r.namespaceId),
			source: str(r.source),
			type: str(r.type),
			traceId: str(r.traceId),
			/* 外部投递幂等键**可空串**（AdminEvent.deliveryId）：空串本身是事实
			 * （人工/内部事件没有投递键），所以这里保持 ""，展示层自己决定画什么。 */
			deliveryId: str(r.deliveryId),
			/* createdAt 是 int64 Unix **秒**（其它模型里 creationTimestamp 是毫秒），
			 * 页面用 fmtTime(unix) 乘 1000 交给 timeAgo。非数字一律给 null（→ "—"）。 */
			createdAt:
				typeof r.createdAt === "number" && Number.isFinite(r.createdAt)
					? r.createdAt
					: null,
		};
	}

	function modelTrace(res) {
		const r = isObj(res) ? res : {};
		return {
			traceUID: r.traceUID == null ? null : r.traceUID,
			events: arr(r.events),
			tasks: arr(r.tasks),
			pruned: arr(r.pruned),
		};
	}

	const model = {
		capability: modelCapability,
		source: modelSource,
		playbook: modelPlaybook,
		receipt: modelReceipt,
		installGroup: modelInstallGroup,
		task: modelTask,
		node: modelNode,
		edge: modelEdge,
		event: modelEvent,
		trace: modelTrace,
		/* #456：管理后台「全局消息」表的行 —— 扁平的事件行，不是 resource 信封 */
		adminEvent: modelAdminEvent,
	};

	/* v4 执行相位 → CSS 类名后缀（**唯一一份**，ST-5）。
	 * v4 的相位叫 `cancelled`（双 l），而 tokens.css / ui.css 里的历史拼写是
	 * `canceled`（--st-canceled / .st-canceled / .b-canceled）—— 这层归一只允许
	 * 存在一个地方，否则两处漂移时状态点会静默失去颜色（不是报错，是变成默认灰）。
	 * graphs.js 从这里取，不再自己拄一份。 */
	const STATUS_CLASS = {
		pending: "pending",
		running: "running",
		succeeded: "succeeded",
		failed: "failed",
		cancelled: "canceled",
		abandoned: "abandoned",
	};
	/** phase → 类名后缀；未知相位原样返回（不要编一个假状态）。 */
	function statusClass(st) {
		return STATUS_CLASS[st] || String(st || "pending");
	}

	/* ---------- JSON Schema → 表单控件（#432 试跑弹窗） ----------
	 * 渲染策略与 web-src/pages/playbook.html 的 valuesForm() 同源（那边是页面内闭包）：
	 *   · 嵌套 object 逐层摊平成 `a.b` 路径，控件带 data-value-path，收集时按路径还原；
	 *   · enum / boolean → select（空选项 = 不填，由服务端套 schema 默认值）；
	 *   · object / array → textarea（填 JSON）；integer / number → number input；其余 → text input；
	 *   · 空控件一律不写进结果 —— 表单只负责录入，校验的最终判据是服务端。
	 * 为什么抽到这一层：能力的参数契约是 `spec.params`（JSON Schema），试跑弹窗要按同一套
	 * 规则渲染它，与 playbook 的 values 表单是同一件事；复制一份必然漂移。playbook 页保留
	 * 自己的闭包版本（writeOnly 遮盖 / secrets 掩码 / schema 重置是页面专属逻辑）。
	 * 抽不出来的 schema（oneOf / anyOf / allOf / $ref、顶层不是 object）返回 supported:false，
	 * 调用方降级成一个 JSON textarea；不猜、不半画。
	 *
	 * @param {object} schema JSON Schema（顶层应为 object）
	 * @param {{values?: object, onChange?: Function}} [opts] values=初始值（嵌套对象）；
	 *        onChange=任一控件被编辑时回调（无参，调用方用它清掉上一次的错误标记）
	 * @returns {{el: HTMLElement, supported: boolean, controls: Object, values: Function}}
	 */
	const SCHEMA_FORM_OPAQUE = ["oneOf", "anyOf", "allOf", "$ref"];
	/** 深扫整份 schema：出现 oneOf/anyOf/allOf/$ref 或嵌套过深 → 表单抽不出来。 */
	function schemaFormOpaque(node, depth) {
		if (depth > 12) return true;
		if (Array.isArray(node))
			return node.some((item) => schemaFormOpaque(item, depth + 1));
		if (!isObj(node)) return false;
		for (const key of SCHEMA_FORM_OPAQUE)
			if (Object.hasOwn(node, key)) return true;
		for (const value of Object.values(node))
			if (schemaFormOpaque(value, depth + 1)) return true;
		return false;
	}
	function schemaFormSupported(schema) {
		if (!isObj(schema)) return false;
		if (schema.type != null && schema.type !== "object") return false;
		return !schemaFormOpaque(schema, 0);
	}
	let SCHEMA_FORM_SEQ = 0;

	function schemaForm(schema, opts) {
		const o = opts && typeof opts === "object" ? opts : {};
		const box = el("div");
		const controls = Object.create(null);
		const fields = [];
		const supported = schemaFormSupported(schema);
		const onChange = typeof o.onChange === "function" ? o.onChange : null;
		const initial = isObj(o.values) ? o.values : {};
		const seq = ++SCHEMA_FORM_SEQ;
		function pathValue(parts) {
			let cur = initial;
			for (const part of parts) {
				if (!isObj(cur)) return undefined;
				cur = cur[part];
				if (cur === undefined) return undefined;
			}
			return cur;
		}
		function walk(sub, parts, required) {
			if (!isObj(sub)) return;
			if (sub.type === "object" && isObj(sub.properties)) {
				const req = Array.isArray(sub.required) ? sub.required : [];
				for (const [key, child] of Object.entries(sub.properties))
					walk(child, parts.concat([key]), req.includes(key));
				return;
			}
			const path = parts.join(".");
			const fid = "schema-" + seq + "-" + path.replace(/[^\w-]/g, "_");
			const isEnum = Array.isArray(sub.enum);
			const isBool = sub.type === "boolean";
			const isComplex = sub.type === "object" || sub.type === "array";
			const tag = isEnum || isBool ? "select" : isComplex ? "textarea" : "input";
			const input = el(tag, {
				class:
					isEnum || isBool ? "select" : isComplex ? "textarea mono" : "input",
			});
			input.id = fid;
			input.setAttribute("data-value-path", path);
			if (tag === "input") {
				input.type =
					sub.type === "number" || sub.type === "integer" ? "number" : "text";
				input.autocomplete = "off";
				if (sub.pattern != null) input.setAttribute("pattern", String(sub.pattern));
				if (sub.type === "integer") input.setAttribute("step", "1");
			}
			if (tag === "select") {
				const list = isEnum ? sub.enum : [true, false];
				input.append(
					el("option", { value: "", text: t("common.omitted", "留空（用默认值）") }),
				);
				for (const item of list)
					input.append(
						el("option", { value: JSON.stringify(item), text: String(item) }),
					);
			}
			/* 预填：调用方给的 values 优先，其次 schema 的 default。空串 = 没填，不写进结果。 */
			const fromValues = pathValue(parts);
			const seed = fromValues !== undefined ? fromValues : sub.default;
			if (seed !== undefined && seed !== null) {
				if (tag === "select") input.value = JSON.stringify(seed);
				else if (tag === "textarea")
					input.value =
						typeof seed === "string" ? seed : JSON.stringify(seed, null, 2);
				else input.value = String(seed);
			}
			const wrap = el("div", { class: "field" });
			wrap.append(
				el("label", {
					class: "field-label",
					for: fid,
					text: path + (required ? " *" : ""),
				}),
				input,
			);
			const hint = sub.description || sub.type;
			if (hint) {
				/* description 是 **schema 里的服务端数据**（可能带中文，例如作者写的字段说明）：
				 * 按 API 原文豁免，包一层 text-only span[data-raw-content]（与 condRow / preBlock
				 * 同一套约定：带这个标记的纯文本 span 不参与界面文案的翻译比对）。 */
				const note = el("span");
				note.textContent = String(hint);
				note.setAttribute("data-raw-content", "");
				wrap.append(el("p", { class: "field-hint" }, note));
			}
			box.append(wrap);
			controls[path] = input;
			fields.push({ parts, sub, input });
			if (onChange) {
				input.addEventListener("input", () => onChange());
				input.addEventListener("change", () => onChange());
			}
		}
		if (supported) {
			const props = isObj(schema.properties) ? schema.properties : {};
			const req = Array.isArray(schema.required) ? schema.required : [];
			for (const [key, sub] of Object.entries(props))
				walk(sub, [key], req.includes(key));
		}
		/** 收集表单值：空控件不写（服务端套默认值）；`a.b` 路径还原成嵌套对象。 */
		function values() {
			const out = {};
			for (const field of fields) {
				const raw = field.input.value;
				if (raw === "" || raw == null) continue;
				let value;
				if (field.input.tagName === "SELECT") value = JSON.parse(raw);
				else if (field.sub.type === "object" || field.sub.type === "array")
					value = parseJSON(raw, field.parts.join("."));
				else if (field.sub.type === "integer" || field.sub.type === "number") {
					const num = Number(raw);
					/* 非数字原样交给服务端判：它会回一条点名该字段的 400，比前端猜更准。 */
					value = Number.isFinite(num) ? num : raw;
				} else value = raw;
				let parent = out;
				for (const part of field.parts.slice(0, -1)) {
					if (!isObj(parent[part])) parent[part] = {};
					parent = parent[part];
				}
				parent[field.parts[field.parts.length - 1]] = value;
			}
			return out;
		}
		return { el: box, supported, controls, values };
	}

	/* ---------- 入场动画工具类（AN-1）----------
	 * `.anim-stagger` 的子元素按顺序错峰入场；序号由这里写成内联 --stagger-i。
	 *
	 * 为什么不能只靠 CSS：`:nth-child` 只能枚举到写死的那几档（旧实现到第 8 个
	 * 就没了，第 9 项以后完全没延迟），而列表长度是数据决定的。这里：
	 *   · 每项 20ms，**封顶 220ms** —— 三百行的事件流不会排到 6 秒后才出来；
	 *   · 容器自带 MutationObserver：列表整体重渲染（replaceChildren）后自动重排；
	 *   · reduce 用户：CSS 的 --dur-mid 已经是 0ms，动画自然不跑（不写死 timeout）。
	 * 页面无需任何调用，给容器加 class 即可。 */
	const STAGGER_STEP_MS = 20;
	const STAGGER_CAP = 11; /* 11 × 20ms = 220ms，与 ui.css 的 nth-child 兜底同档 */

	function paintStagger(container) {
		const kids = container.children;
		if (!kids) return;
		for (let i = 0; i < kids.length; i++) {
			const v = String(Math.min(i, STAGGER_CAP));
			if (kids[i].style.getPropertyValue("--stagger-i") !== v) {
				kids[i].style.setProperty("--stagger-i", v);
			}
		}
	}

	const STAGGER_SEEN = new WeakSet();
	function watchStagger(box) {
		if (!box || STAGGER_SEEN.has(box)) return;
		STAGGER_SEEN.add(box);
		paintStagger(box);
		if (typeof MutationObserver === "function") {
			new MutationObserver(() => paintStagger(box)).observe(box, {
				childList: true,
			});
		}
	}
	function scanStagger(root) {
		if (!root || root.nodeType !== 1) return;
		if (root.classList && root.classList.contains("anim-stagger"))
			watchStagger(root);
		if (root.querySelectorAll) {
			for (const box of root.querySelectorAll(".anim-stagger")) watchStagger(box);
		}
	}
	/* 动态插入的容器（页面用 JS 建列表）也要接上：整棵 body 观察一次 childList，
	 * 命中判定的开销被 rAF 合并成每帧一次。 */
	function installStagger() {
		if (!document.body) return;
		scanStagger(document.body);
		if (typeof MutationObserver !== "function") return;
		let queued = false;
		const pendingNodes = [];
		new MutationObserver((records) => {
			for (const r of records) {
				for (const n of r.addedNodes) if (n.nodeType === 1) pendingNodes.push(n);
			}
			if (queued || !pendingNodes.length) return;
			queued = true;
			requestAnimationFrame(() => {
				queued = false;
				const batch = pendingNodes.splice(0, pendingNodes.length);
				for (const n of batch) scanStagger(n);
			});
		}).observe(document.body, { childList: true, subtree: true });
	}

	function valuesDiff(schema, nextValues, baseValues) {
		const entries = [];
		const rootSchema = isObj(schema) ? schema : {};
		const after = isObj(nextValues) ? nextValues : {};
		const before = isObj(baseValues) ? baseValues : {};
		const mask = "***";
		const provableKeywords = new Set([
			"type", "properties", "required", "additionalProperties",
			"items", "prefixItems", "writeOnly", "readOnly",
			"enum", "const", "uniqueItems", "multipleOf",
			"minItems", "maxItems", "minLength", "maxLength",
			"pattern", "minimum", "maximum",
			"exclusiveMinimum", "exclusiveMaximum",
			"minProperties", "maxProperties",
			"title", "description", "default", "examples",
			"example", "deprecated", "format",
			"contentMediaType", "contentEncoding",
			"$comment", "$schema", "$id", "$anchor",
			"$dynamicAnchor", "$recursiveAnchor", "$vocabulary",
			"$defs", "definitions",
		]);
		const shapeProvable = (key, value) => {
			if (key === "properties") return isObj(value);
			if (key === "items" || key === "additionalProperties") return isObj(value) || typeof value === "boolean";
			if (key === "prefixItems") return Array.isArray(value);
			return true;
		};
		const cannotProve = (node) => {
			if (!isObj(node)) return false;
			for (const key of Object.keys(node)) {
				if (!provableKeywords.has(key) || !shapeProvable(key, node[key])) return true;
			}
			return false;
		};
		const writeOnly = (node) => isObj(node) && node.writeOnly === true;
		const additionalPropertiesSchema = (node) =>
			isObj(node) && isObj(node.additionalProperties) ? node.additionalProperties : undefined;
		const subtreeHasWriteOnly = (node) => {
			if (!isObj(node)) return false;
			if (writeOnly(node) || cannotProve(node)) return true;
			if (isObj(node.properties)) {
				for (const child of Object.values(node.properties)) {
					if (subtreeHasWriteOnly(child)) return true;
				}
			}
			if (isObj(node.items) && subtreeHasWriteOnly(node.items)) return true;
			if (Array.isArray(node.prefixItems)) {
				for (const child of node.prefixItems) {
					if (subtreeHasWriteOnly(child)) return true;
				}
			}
			const addl = additionalPropertiesSchema(node);
			return !!addl && subtreeHasWriteOnly(addl);
		};
		const childSchema = (node, key) => {
			if (!isObj(node)) return undefined;
			if (isObj(node.properties) && Object.hasOwn(node.properties, key) && isObj(node.properties[key])) {
				return node.properties[key];
			}
			const addl = additionalPropertiesSchema(node);
			return addl && subtreeHasWriteOnly(addl) ? addl : undefined;
		};
		const arrayElementSchema = (node, index) => {
			if (!isObj(node)) return undefined;
			const prefix = Array.isArray(node.prefixItems) ? node.prefixItems : [];
			if (index < prefix.length && isObj(prefix[index]) && subtreeHasWriteOnly(prefix[index])) {
				return prefix[index];
			}
			return isObj(node.items) ? node.items : undefined;
		};
		const stable = (value) => {
			if (value === null || typeof value !== "object") return JSON.stringify(value);
			if (Array.isArray(value)) return "[" + value.map(stable).join(",") + "]";
			return (
				"{" +
				Object.keys(value)
					.sort()
					.map((key) => JSON.stringify(key) + ":" + stable(value[key]))
					.join(",") +
				"}"
			);
		};
		const maskValue = (node, value) => {
			if (writeOnly(node) || cannotProve(node)) return mask;
			if (Array.isArray(value)) {
				return value.map((child, index) => maskValue(arrayElementSchema(node, index), child));
			}
			if (isObj(value)) {
				const out = {};
				for (const key of Object.keys(value)) {
					out[key] = maskValue(childSchema(node, key), value[key]);
				}
				return out;
			}
			return value;
		};
		const valueMasked = (node, value) => stable(maskValue(node, value)) !== stable(value);
		const push = (path, kind, oldValue, newValue, sensitive) => {
			entries.push({
				path: path || "values",
				kind,
				before: kind === "added" ? null : sensitive ? mask : oldValue,
				after: kind === "removed" ? null : sensitive ? mask : newValue,
				sensitive,
			});
		};
		const walk = (node, path, oldValue, newValue) => {
			const sensitive = writeOnly(node) || cannotProve(node);
			const oldHas = oldValue !== undefined;
			const newHas = newValue !== undefined;
			if (sensitive) {
				if (!newHas || newValue === "" || newValue == null) return;
				if (!oldHas) {
					push(path, "added", null, newValue, true);
					return;
				}
				push(path, "changed", oldValue, newValue, true);
				return;
			}
			if (oldHas && newHas && isObj(oldValue) && isObj(newValue)) {
				const keys = [...new Set([...Object.keys(oldValue), ...Object.keys(newValue)])].sort();
				if (!keys.length) return;
				for (const key of keys) {
					walk(childSchema(node, key), path ? path + "." + key : key, oldValue[key], newValue[key]);
				}
				return;
			}
			if (oldHas && newHas && Array.isArray(oldValue) && Array.isArray(newValue) && subtreeHasWriteOnly(node)) {
				const indexes = [...new Set([...oldValue.keys(), ...newValue.keys()])].sort((a, b) => a - b);
				if (!indexes.length) return;
				for (const index of indexes) {
					walk(arrayElementSchema(node, index), path ? path + "." + index : String(index), oldValue[index], newValue[index]);
				}
				return;
			}
			if (oldHas && !newHas && isObj(oldValue)) {
				const keys = Object.keys(oldValue).sort();
				if (!keys.length) {
					push(path, "removed", oldValue, null, false);
					return;
				}
				for (const key of keys) {
					walk(childSchema(node, key), path ? path + "." + key : key, oldValue[key], undefined);
				}
				return;
			}
			if (oldHas && !newHas && Array.isArray(oldValue) && subtreeHasWriteOnly(node)) {
				const indexes = [...oldValue.keys()].sort((a, b) => a - b);
				if (!indexes.length) {
					push(path, "removed", oldValue, null, false);
					return;
				}
				for (const index of indexes) {
					walk(arrayElementSchema(node, index), path ? path + "." + index : String(index), oldValue[index], undefined);
				}
				return;
			}
			if (!oldHas && newHas && isObj(newValue)) {
				const keys = Object.keys(newValue).sort();
				if (!keys.length) {
					push(path, "added", null, newValue, false);
					return;
				}
				for (const key of keys) {
					walk(childSchema(node, key), path ? path + "." + key : key, undefined, newValue[key]);
				}
				return;
			}
			if (!oldHas && newHas && Array.isArray(newValue) && subtreeHasWriteOnly(node)) {
				const indexes = [...newValue.keys()].sort((a, b) => a - b);
				if (!indexes.length) {
					push(path, "added", null, newValue, false);
					return;
				}
				for (const index of indexes) {
					walk(arrayElementSchema(node, index), path ? path + "." + index : String(index), undefined, newValue[index]);
				}
				return;
			}
			if (!oldHas && !newHas) return;
			if (!oldHas) {
				push(path, "added", null, newValue, valueMasked(node, newValue));
				return;
			}
			if (!newHas) {
				push(path, "removed", oldValue, null, valueMasked(node, oldValue));
				return;
			}
			if (valueMasked(node, oldValue) || valueMasked(node, newValue)) {
				push(path, "changed", oldValue, newValue, true);
				return;
			}
			if (stable(oldValue) !== stable(newValue)) push(path, "changed", oldValue, newValue, false);
		};
		walk(rootSchema, "", before, after);
		const added = entries.filter((entry) => entry.kind === "added").length;
		const changed = entries.filter((entry) => entry.kind === "changed").length;
		const removed = entries.filter((entry) => entry.kind === "removed").length;
		return { entries, added, changed, removed, hasChanges: entries.length > 0 };
	}

	/* ---------- 导出 ---------- */
	window.Anotify = {
		el,
		loadErrorNode,
		// #576：404 / 缺参数的统一「找不到」组件（loadErrorNode 也按 404 分流到它）
		notFoundState,
		// #378：错误分级 / 持久错误条 / 统一危险弹层 / 已删除·撤销
		errorBar,
		errorFacts,
		errorLine,
		localError,
		isLocalError,
		confirmDanger,
		promptInput,
		guardDirty,
		guardUnload,
		hasUnsavedWork,
		undoBar,
		loginHref,
		listHref,
		listState, // #585：列表状态 ⇄ URL + 详情页「返回列表」带回筛选
		tabs, // #1116/#1107：tablist 的 roving tabindex + 方向键，选中页签写 #tab=
		listBackHref,
		crumbBar,
		actionMenu,
		closeActionMenus,
		reflowActionMenus,
		noMatchNode,
		emptyNode,
		truncatedCount,
		truncatedNode,
		paintTruncated,
		auxFailNode,
		pagedList,
		replayPages,
		icon,
		capLabel,
		sourceKindLabel,
		mountLayout,
		mountPullRefresh,
		closeSidebar,
		openModal,
		closeModal,
		topOpenModal,
		stepper,
		focusAfterRender,
		theme: themeApi,
		api,
		errorFrom,
		copyText,
		clearCopyFallback,
		applyCauses,
		clearCauses,
		fieldStep,
		causeReport,
		causeTitle,
		focusCause,
		toast,
		t,
		interpolate,
		codeLabel,
		codeTitle,
		pruneReason,
		linkify,
		stateProjection,
		runOutcome,
		upgradeErrorCode,
		upgradeErrorText,
		upgradeAckStale,
		b64urlToBuf,
		bufToB64url,
		PLATFORM_META,
		detectPlatform,
		timeAgo,
		nodeConfigLabel,
		nodeConfigState,
		nodeConfigTone,
		nodeConnectLabel,
		nodeConnectTone,
		nodeDrainActive,
		nodeUpgradeState,
		fmt,
		loadMe,
		logout,
		RECOVERY_ACK_KEY,
		recoveryAcked,
		ackRecoveryCodes,
		forgetRecoveryAck,
		mountLoginLangSwitcher,
		mountLangHint,
		/* v4 canonical scope / API / 模型层（页面与 scripts/v4-frontend.test.mjs 统一用） */
		SCOPE_KEY,
		readScope,
		scopeNamespace,
		saveScope,
		adoptUrlNamespace,
		switchScope,
		setScope,
		refreshNamespaceSwitcher,
		ensureScope,
		createNamespace,
		ready,
		expectGraphics,
		graphLib,
		nsApi,
		nsList,
		loadSourceTopology,
		nsPath,
		clusterPath,
		apiList,
		itemsOf,
		deploymentsOf,
		warningsOf,
		statusOf,
		readyOf,
		conditionOf,
		nodesOf,
		resolvedNext,
		observedOf,
		writable,
		withResourceVersion,
		deletePath,
		isConflict,
		requestUninstall,
		parseJSON,
		/* #432：JSON Schema → 表单控件（试跑弹窗按 spec.params 渲染，playbook 的
		 * valuesForm 是页面内闭包版；这里只放可复用的渲染策略） */
		schemaForm,
		valuesDiff,
		model,
		/* v4 相位 → CSS 类名后缀（唯一一份，graphs.js 共用） */
		STATUS_CLASS,
		statusClass,
		/* 入场动画工具类（AN-1）：页面重渲染后想手动重排一次时可以用 */
		stagger: paintStagger,
		restoreResumeSpot,
	};

	/* Auto-mount login page language switcher on load. */
	mountLoginLangSwitcher();

	/* 入场动画（AN-1）：.anim-stagger 容器接上错峰序号，动态渲染的也接。
	 * 放在这里而不是 mountLayout 里：login/focus 布局同样适用。 */
	try {
		installStagger();
	} catch (e) {
		/* 观察器装不上不影响任何功能（动画退化为同时出现） */
	}

	/* ---------- Language hint banner (progressive enhancement) ----------
	 * Shows a dismissible top banner when the visitor's browser language
	 * differs from the current page language AND the site has that language.
	 * Pure client-side: no redirect, no build-time DOM.
	 * Full-site (incl. login): decided by "browser language ≠ page language", not by page
	 * name. Must run AFTER mountLayout so the banner lands as body's first child. How much
	 * it nags is bounded by LANG_HINT_KEY (chosen / dismissed) plus one hint per session. */

	function langNativeName(code) { // 当前页语言的原生名：优先 data-lang-label，无切换器时退回 Intl / 语言码
		const fromMenu = document
			.querySelector('.lang-menu a[hreflang="' + code + '"]')
			?.getAttribute("data-lang-label");
		if (fromMenu) return fromMenu;
		try {
			const name = new Intl.DisplayNames([code], { type: "language" }).of(code);
			if (name) return name;
		} catch (_) { /* Intl.DisplayNames 不可用（或拿不到名字）：退回语言码 */ }
		return code;
	}

	function mountLangHint() {
		/* Idempotent: don't double-insert */
		if (document.querySelector(".lang-hint")) return;

		/* 1) Build available-languages map from <link rel=alternate> (exclude x-default).
		   Keys are canonical-case (e.g. "zh-CN") for i18n key lookup and
		   hreflang/lang attributes. A lowercase→canonical map is used for
		   case-insensitive matching against navigator.languages. */
		const alternates = {}; /* canonical code → href */
		const lowerToCanon = {}; /* lowercased code → canonical code */
		const links = document.head.querySelectorAll(
			'link[rel="alternate"][hreflang]',
		);
		for (const l of links) {
			const code = l.getAttribute("hreflang") || "";
			const lower = code.toLowerCase();
			if (!lower || lower === "x-default") continue;
			alternates[code] = l.getAttribute("href") || "";
			lowerToCanon[lower] = code;
		}
		if (Object.keys(alternates).length === 0) return; /* single-lang build */

		const currentLower = (document.documentElement.lang || "").toLowerCase();

		/* 2) User language preferences (lowercased for matching) */
		const prefs = (navigator.languages || [navigator.language] || [])
			.map((p) => (p || "").toLowerCase())
			.filter(Boolean);
		if (prefs.length === 0) return;

		/* 3) Resolve the browser's FIRST supported preference (exact match
		   first, then primary-subtag prefix). That first resolvable entry is
		   the user's preferred site language: if it equals the current page
		   language, the visitor is already where they want to be — no banner.
		   Never skip a matching-current entry to suggest a lower-priority
		   language (e.g. prefs ["zh-CN","en"] on a zh-CN page must NOT
		   produce an English hint). */
		let target = null;
		for (const pref of prefs) {
			let resolved = null;
			/* exact match */
			for (const lower of Object.keys(lowerToCanon)) {
				if (lower === pref) {
					resolved = lowerToCanon[lower];
					break;
				}
			}
			/* primary-subtag prefix match */
			if (!resolved) {
				const primary = pref.split("-")[0];
				for (const lower of Object.keys(lowerToCanon)) {
					if (lower.split("-")[0] === primary) {
						resolved = lowerToCanon[lower];
						break;
					}
				}
			}
			if (resolved) {
				if (resolved.toLowerCase() !== currentLower) {
					target = { code: resolved, href: alternates[resolved] };
				}
				break; /* first resolvable preference decides, for better or worse */
			}
		}
		/* 3b) 语言习惯优先：用户主动选过语言就以那次选择为准（侧栏/登录页切换器，
		 * 或点过横幅的「切换」）。浏览器首选语言只是“没选过”时的默认值。
		 * 这顺手解决一个反向骚扰：中文浏览器手动切到英文站后，不该在英文页上
		 * 又劝他切回中文。注意必须放在下面的 return 之前 —— chosen 不等于当前页时
		 * 即使浏览器首选语言就是当前页，也仍然值得提示。 */
		const hintState = readLangHintState();
		if (hintState.chosen) {
			target =
				hintState.chosen.toLowerCase() === currentLower ||
				!alternates[hintState.chosen]
					? null
					: { code: hintState.chosen, href: alternates[hintState.chosen] };
		}
		if (!target)
			return; /* 已经在用户要的语言里，或浏览器首选语言 = 当前页、站点不支持他的语言 */

		/* 3c) 本机已关掉过同一个目标语言 → 不再弹。
		 * 记的是目标语言码而不是一个 bool：换了浏览器首选语言、或页面本身换了语言，
		 * 新的提示仍然是新信息（如已知英文的人到了日语页，提示中文是有效的）。 */
		if (
			hintState.dismissed.some(
				(c) => c.toLowerCase() === target.code.toLowerCase(),
			)
		)
			return;

		/* 4) Validate i18n strings resolved (prevent bare-key banner, §6.4) */
		const textKey = "common.lang.hint.text." + target.code;
		const actionKey = "common.lang.hint.action." + target.code;
		const dismissKey = "common.lang.hint.dismiss." + target.code;
		const keepKey = "common.lang.hint.keep." + target.code;
		const text = t(textKey);
		const action = t(actionKey);
		const dismiss = t(dismissKey);
		/* 「保持中文」要叫得出当前语言（原生名，不含菜单的 ✓ 勾选） */
		const currentCode = lowerToCanon[currentLower] || currentLower;
		const currentName = langNativeName(currentCode);
		const keep = t(keepKey, { lang: currentName });
		if (
			text === textKey ||
			action === actionKey ||
			dismiss === dismissKey ||
			keep === keepKey
		)
			return; /* i18n not loaded (file://) — silent */

		/* 本会话已经提示过一次：后续页面不再弹（跨会话不记，记的是 chosen/dismissed） */
		if (langHintShownThisSession()) return;

		/* 5) Build DOM (el(), no innerHTML) */
		const globe = icon(
			[
				"M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20z",
				"M2 12h20",
				"M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z",
			],
			"lang-hint-icon h-4 w-4 shrink-0",
		);

		const actionHref =
			target.href + (location.search || "") + (location.hash || "");

		const actionEl = el(
			"a",
			{
				class:
					"lang-hint-action shrink-0 ml-auto rounded-full px-3 py-1 text-[13px] font-medium",
				href: actionHref,
				hreflang: target.code,
				lang: target.code,
			},
			document.createTextNode(action),
		);

		const closeBtn = el(
			"button",
			{
				class: "lang-hint-close shrink-0 rounded-md p-1.5",
				type: "button",
				"aria-label": dismiss,
			},
			icon(["M18 6L6 18", "M6 6l12 12"], "h-4 w-4"),
		);
		/* 点「切换」= 用户表了态（选了目标语言）：记进语言习惯，之后以它为准。
		 * 不只在 dismissed 里记：否则回到原语言页会又弹一次，等于没记住用户的选择。 */
		actionEl.addEventListener("click", () => rememberChosenLang(target.code));

		/* 「保持」= 在当前语言上表态：记 chosen（不是 dismissed：别的语言页仍该提示）。 */
		const keepBtn = el(
			"button",
			{
				class: "lang-hint-keep shrink-0 rounded-full px-3 py-1 text-[13px]",
				type: "button",
			},
			document.createTextNode(keep),
		);
		keepBtn.addEventListener("click", () => {
			rememberChosenLang(currentCode);
			removeBanner();
		});

		const inner = el(
			"div",
			{
				class:
					"lang-hint-inner mx-auto flex max-w-6xl items-center gap-3 px-5 py-2 sm:px-8",
				lang: target.code,
			},
			globe,
			el(
				"p",
				{ class: "lang-hint-text text-[13px]" },
				document.createTextNode(text),
			),
			actionEl,
			keepBtn,
			closeBtn,
		);

		const regionLabel = t("common.lang.label", "Language");
		const banner = el(
			"div",
			{
				class: "lang-hint",
				role: "region",
				"aria-label": regionLabel,
			},
			inner,
		);

		document.body.prepend(banner);
		markLangHintShown();

		/* 5b) F8：提示条在流内（不是 overlay），会把整页推下去。侧栏是
		 * height:100dvh 的 sticky 元素，不修正就会比视口多出一条提示条的高度，
		 * 底部用户块被裁。把「横幅还占着多少视口高度」写给 --shell-top-offset
		 * （见 ui.css .app-sidebar）。
		 *
		 * 但这个偏移量必须跟着滚动走，不能写死成横幅高度：横幅会随页面滚出视口，
		 * 一旦滚出去它就不再占位，而侧栏还挂着 45px 的 top —— 顶栏是 sticky top:0，
		 * 于是下滑之后侧栏顶部永远比顶栏低一条横幅（截图里的那条空白）。
		 * 所以写的是「横幅还有多少没滚出视口」= clamp(横幅高 − scrollY, 0, 横幅高)：
		 * top 与 height 用同一个量，侧栏底边在整段滚动里都贴着视口底（F8 不复发），
		 * 滚过横幅后 top 归 0，与顶栏重新对齐。
		 *
		 * P0-2：首帧即终态。--instant 关掉 max-height/opacity 过渡，插入的同一任务内
		 * 就加 --open 并立刻量高。旧实现用双 rAF 展开 + ResizeObserver 逐帧回写，
		 * 结果 #app-shell 在首帧之后从 y=0 逐帧下滑 44–45px（banner 段 CLS 0.03+）。
		 * 窄屏两行按实际高度量，不写死 45。 */
		banner.classList.add("lang-hint--instant", "lang-hint--open");

		let bannerH = 0;
		let appliedOffset = -1; /* 已写进 CSS 变量的值，避免同一帧重复写 */
		const applyTopOffset = () => {
			/* 关闭后（断开连接）不再写变量：否则滞后一次 resize/字体/滚动回调会把
			 * 已归零的偏移写回一个高度，侧栏又莫名短一截。 */
			if (!banner.isConnected) return;
			const raw = bannerH - window.scrollY;
			/* 留 0.01 的容差：滚到头时把浮点残渣归成真 0，否则 top 永远差个亚像素，
			 * 侧栏就不会干净地贴回视口顶。 */
			const offset = raw <= 0.01 ? 0 : Math.round(raw * 100) / 100;
			if (offset === appliedOffset) return;
			appliedOffset = offset;
			document.documentElement.style.setProperty(
				"--shell-top-offset",
				offset + "px",
			);
		};

		/* 滚动时逐帧只写一个 CSS 变量（已按 rAF 合并、值不变就不写）：
		 * 不量布局、不碰别的元素，所以不会带回 CLS 那类抖动。 */
		let scrollRaf = 0;
		const onScroll = () => {
			if (scrollRaf) return;
			scrollRaf = requestAnimationFrame(() => {
				scrollRaf = 0;
				applyTopOffset();
			});
		};

		const syncTopOffset = () => {
			if (!banner.isConnected) return;
			bannerH = banner.getBoundingClientRect().height;
			appliedOffset = -1;
			applyTopOffset();
		};
		syncTopOffset();
		/* passive：滚动是热路径，别让监听器挡住合成器滚动 */
		window.addEventListener("scroll", onScroll, { passive: true });

		/* 只有两件事会改 banner 高度：字体加载完（换行点变）/ 旋转或缩放。
		 * 不用 ResizeObserver 逐帧写 —— 那正是外壳逐帧下滑的来源。 */
		if (document.fonts && document.fonts.ready)
			document.fonts.ready.then(syncTopOffset);
		let resizeTimer = 0;
		const onResize = () => {
			clearTimeout(resizeTimer);
			resizeTimer = setTimeout(syncTopOffset, 150);
		};
		window.addEventListener("resize", onResize);

		/* 6) Close：一次性瞬时收起（不跑过渡帧）：偏移归零 + 移除同步完成。
		 * 保留焦点转移：关掉横幅后焦点不能丢在 body 上。 */
		function removeBanner() {
			langHintRemove = null;
			window.removeEventListener("resize", onResize);
			window.removeEventListener("scroll", onScroll);
			clearTimeout(resizeTimer);
			if (scrollRaf) cancelAnimationFrame(scrollRaf);
			/* 提示条消失 = 顶部偏移归零，侧栏恢复满高 */
			document.documentElement.style.setProperty("--shell-top-offset", "0px");
			banner.remove();
			/* Move focus to first focusable in header or main */
			const focusTarget =
				document.querySelector(
					"header a, header button, main a, main button",
				) || null;
			if (focusTarget) focusTarget.focus();
		}
		/* 点 × = 明确拒绝这个目标语言：记本机，以后不再弹同一个提示。
		 * 必须在 banner.remove() 前写：target 是外层的语言对象。 */
		function dismissHint() {
			rememberDismissedLang(target.code);
			removeBanner();
		}
		langHintRemove = removeBanner;

		closeBtn.addEventListener("click", dismissHint);

		/* Esc closes when focus is within the banner */
		banner.addEventListener("keydown", (e) => {
			if (e.key === "Escape") {
				e.preventDefault();
				dismissHint();
			}
		});
	}

	/* Run lang-hint on login page (no mountLayout there).
	 * Workspace pages get mountLangHint() called at the end of mountLayout(). */
	if (/login\.html$/.test(location.pathname)) {
		mountLangHint();
	}
})();
