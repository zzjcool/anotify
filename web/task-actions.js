(function () {
  "use strict";
  const A = window.Anotify;
  const t = (key, vars, fallback) => A.t("task_actions." + key, vars, fallback);
  const ACTIONS = ["rerun", "abandon", "cancel"];
  const PHASE_ORDER = ["pending", "running", "succeeded", "failed", "cancelled", "abandoned"];
  const TERMINAL = ["succeeded", "failed", "cancelled", "abandoned"];
  const DEFAULT_DELAY_MS = 120;
  let dialog = null;
  let active = null;
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

  function normalizeTask(input) {
    const source = input && typeof input === "object" ? input : {};
    const meta = source.metadata && typeof source.metadata === "object" ? source.metadata : {};
    const spec = source.spec && typeof source.spec === "object" ? source.spec : {};
    const status = source.status && typeof source.status === "object" ? source.status : {};
    const id = String(source.name != null ? source.name : (meta.name != null ? meta.name : (source.id != null ? source.id : ""))).trim();
    const namespace = String(source.namespace != null ? source.namespace : (meta.namespace != null ? meta.namespace : (source.ns != null ? source.ns : ""))).trim();
    const phase = String(source.phase != null ? source.phase : (status.phase != null ? status.phase : "")).toLowerCase();
    const capSource = source.capability != null ? source.capability : (spec.capability != null ? spec.capability : null);
    let capabilityName = "";
    if (typeof capSource === "string") capabilityName = capSource;
    else if (capSource && typeof capSource === "object" && capSource.name != null) capabilityName = String(capSource.name);
    else if (source.capabilityName != null) capabilityName = String(source.capabilityName);
    const idempotent = source.idempotent !== undefined
      ? source.idempotent !== false
      : (status.idempotent !== undefined ? status.idempotent !== false : true);
    const cancelRequestedAt = source.cancelRequestedAt != null ? source.cancelRequestedAt : (status.cancelRequestedAt != null ? status.cancelRequestedAt : null);
    const stopIntent = source.stopIntent != null ? source.stopIntent : (status.stopIntent != null ? status.stopIntent : null);
    const traceUID = source.traceUID != null ? source.traceUID : (spec.traceUID != null ? spec.traceUID : null);
    return {
      id,
      name: id,
      namespace,
      ns: namespace,
      phase,
      idempotent,
      capabilityName,
      capability: capSource,
      cancelRequestedAt,
      stopIntent,
      traceUID,
      source,
    };
  }

  function normalizeTasks(tasks, fallbackNamespace) {
    const list = Array.isArray(tasks) ? tasks : (tasks ? [tasks] : []);
    const seen = new Set();
    const out = [];
    for (const raw of list) {
      const task = normalizeTask(raw);
      if (!task.namespace && fallbackNamespace) {
        task.namespace = String(fallbackNamespace);
        task.ns = task.namespace;
      }
      const key = task.id ? task.namespace + "/" + task.id : "";
      if (key && seen.has(key)) continue;
      if (key) seen.add(key);
      out.push(task);
    }
    return out;
  }

  function actionLabel(action) {
    if (action === "abandon") return t("abandon", null, "放弃");
    if (action === "cancel") return t("cancel", null, "取消任务");
    return t("rerun", null, "重跑");
  }

  function actionTitle(action) {
    if (action === "abandon") return t("abandon_title", null, "放弃所选任务");
    if (action === "cancel") return t("cancel_title", null, "取消所选任务");
    return t("rerun_title", null, "重跑所选任务");
  }

  function confirmLabel(action) {
    if (action === "abandon") return t("confirm_abandon", null, "确认放弃");
    if (action === "cancel") return t("confirm_cancel", null, "确认取消");
    return t("confirm_rerun", null, "确认重跑");
  }

  function consequence(action) {
    if (action === "abandon") return t("abandon_consequence", null, "放弃会停止任务，它们不会自动重试。");
    if (action === "cancel") return t("cancel_consequence", null, "取消会撤回执行授权并停止任务。");
    return t("rerun_consequence", null, "重跑会为每个任务新建一条任务，沿用原链路，原任务保持不变。");
  }

  function statusLabel(status) {
    if (status === "ok") return t("status_ok", null, "成功");
    if (status === "failed") return t("status_failed", null, "失败");
    if (status === "skipped") return t("status_skipped", null, "已跳过");
    if (status === "running") return t("status_running", null, "执行中");
    return t("status_pending", null, "待执行");
  }

  function eligibility(taskInput, actionInput) {
    const task = normalizeTask(taskInput);
    const action = String(actionInput || "").toLowerCase();
    if (!ACTIONS.includes(action)) {
      return { allowed: false, reasonKey: "reason.unknown_action", reason: t("reason.unknown_action", null, "不支持的操作") };
    }
    if (!task.id || !task.namespace) {
      return { allowed: false, reasonKey: "reason.missing_task", reason: t("reason.missing_task", null, "任务缺少名称或命名空间") };
    }
    if (action === "rerun") {
      if (!task.capabilityName) {
        return { allowed: false, reasonKey: "reason.capability_missing", reason: t("reason.capability_missing", null, "任务没有能力名，无法重跑") };
      }
      if (!TERMINAL.includes(task.phase)) {
        return { allowed: false, reasonKey: "reason.rerun_terminal", reason: t("reason.rerun_terminal", null, "只有已结束的任务可以重跑") };
      }
      return { allowed: true, reasonKey: "", reason: "" };
    }
    if (TERMINAL.includes(task.phase)) {
      return { allowed: false, reasonKey: "reason.active_only", reason: t("reason.active_only", null, "只有尚未结束的任务可以放弃或取消") };
    }
    if (task.cancelRequestedAt != null || task.stopIntent) {
      return { allowed: false, reasonKey: "reason.stopping", reason: t("reason.stopping", null, "任务正在停止中，请等待节点确认") };
    }
    if (task.phase !== "pending" && task.phase !== "running") {
      return { allowed: false, reasonKey: "reason.active_only", reason: t("reason.active_only", null, "只有尚未结束的任务可以放弃或取消") };
    }
    return { allowed: true, reasonKey: "", reason: "" };
  }

  function can(task, action) {
    return eligibility(task, action).allowed;
  }

  function reason(task, action) {
    return eligibility(task, action).reason;
  }

  function isNonIdempotent(task) {
    return normalizeTask(task).idempotent === false;
  }

  function summarize(actionInput, tasks, fallbackNamespace) {
    const action = String(actionInput || "").toLowerCase();
    const list = normalizeTasks(tasks, fallbackNamespace);
    const counts = {};
    const eligibleTasks = [];
    const skipped = [];
    const nonIdempotent = [];
    for (const task of list) {
      const phase = task.phase || "unknown";
      counts[phase] = (counts[phase] || 0) + 1;
      const check = eligibility(task, action);
      if (check.allowed) {
        eligibleTasks.push(task);
        if (action === "rerun" && task.idempotent === false) nonIdempotent.push(task);
      } else {
        skipped.push({ task, id: task.id, namespace: task.namespace, reasonKey: check.reasonKey, reason: check.reason });
      }
    }
    return {
      action,
      total: list.length,
      eligible: eligibleTasks.length,
      skippedCount: skipped.length,
      eligibleTasks,
      skipped,
      skippedTasks: skipped,
      counts,
      nonIdempotent,
      tasks: list,
    };
  }

  function describeError(error) {
    const obj = error && typeof error === "object" ? error : {};
    const status = Number(obj.status) || 0;
    const errReason = obj.reason != null ? String(obj.reason) : "";
    const detail = typeof obj.message === "string"
      ? obj.message.trim()
      : (typeof error === "string" ? error.trim() : "");
    let human = "";
    if (A && typeof A.errorLine === "function") human = A.errorLine(error);
    if (!human) human = t("error.unknown", null, "操作失败");
    let message = human;
    if (detail && detail !== human && !human.includes(detail)) message = human + " · " + detail;
    return { status, reason: errReason, message, detail, human };
  }

  async function runAction(actionInput, taskInput, opts) {
    const o = opts && typeof opts === "object" ? opts : {};
    const action = String(actionInput || "").toLowerCase();
    const task = normalizeTask(taskInput);
    if (!task.namespace && o.namespace) {
      task.namespace = String(o.namespace);
      task.ns = task.namespace;
    }
    const base = {
      action,
      id: task.id,
      namespace: task.namespace,
      task,
      ok: false,
      status: "failed",
      skipped: false,
      attempts: 1,
      createdTaskId: "",
      phase: "",
      reason: "",
      statusCode: 0,
      message: "",
      detail: "",
    };
    const check = eligibility(task, action);
    if (!check.allowed) {
      return Object.assign(base, {
        status: "skipped",
        skipped: true,
        attempts: 0,
        reasonKey: check.reasonKey,
        reason: check.reason,
      });
    }
    const api = typeof o.api === "function" ? o.api : A.api;
    const path = "/v1/namespaces/" + encodeURIComponent(task.namespace) + "/tasks/" + encodeURIComponent(task.id) + "/" + action;
    try {
      const doc = await api(path, { method: "POST", body: "{}" });
      const out = Object.assign(base, { ok: true, status: "ok" });
      if (action === "rerun") {
        const createdId = String((doc && doc.metadata && doc.metadata.name) || (doc && doc.name) || "");
        if (!createdId) {
          const malformed = new Error(t("error.malformed", null, "服务端返回的任务缺少名称"));
          malformed.reason = "malformed_response";
          throw malformed;
        }
        out.createdTaskId = createdId;
        out.createdTask = doc;
      } else {
        out.phase = doc && doc.status && doc.status.phase ? String(doc.status.phase) : "";
        out.updatedTask = doc;
      }
      return out;
    } catch (error) {
      const info = describeError(error);
      return Object.assign(base, {
        status: "failed",
        ok: false,
        reason: info.reason || "action_failed",
        statusCode: info.status,
        message: info.message,
        detail: info.detail,
        error,
      });
    }
  }

  function recount(result) {
    const items = Array.isArray(result.items) ? result.items : [];
    let ok = 0;
    let fail = 0;
    let skip = 0;
    let pending = 0;
    const skipped = [];
    for (const item of items) {
      if (!item) continue;
      if (item.status === "ok") ok++;
      else if (item.status === "failed") fail++;
      else if (item.status === "skipped") {
        skip++;
        skipped.push(item);
      } else pending++;
    }
    result.total = items.length;
    result.succeeded = ok;
    result.failed = fail;
    result.skippedCount = skip;
    result.skipped = skipped;
    result.pending = pending;
    result.eligible = items.length - skip;
    return result;
  }

  async function retryFailed(batch, opts) {
    const o = opts && typeof opts === "object" ? opts : {};
    const result = batch && typeof batch === "object" ? batch : null;
    if (!result || !Array.isArray(result.items) || result.running) return result;
    const only = Array.isArray(o.only) ? new Set(o.only) : null;
    const targets = [];
    for (let i = 0; i < result.items.length; i++) {
      const item = result.items[i];
      if (!item || item.status !== "failed" || item.skipped) continue;
      if (only && !only.has(i)) continue;
      targets.push(i);
    }
    if (!targets.length) return result;
    const action = o.action || result.action;
    const api = typeof o.api === "function" ? o.api : (typeof result.api === "function" ? result.api : A.api);
    const delayMs = o.delayMs != null ? Math.max(0, Number(o.delayMs) || 0) : (result.delayMs != null ? result.delayMs : DEFAULT_DELAY_MS);
    result.running = true;
    result.api = api;
    result.delayMs = delayMs;
    try {
      if (typeof o.onStart === "function") o.onStart(result);
      let sent = 0;
      for (const index of targets) {
        if (sent > 0 && delayMs > 0) await sleep(delayMs);
        sent++;
        const old = result.items[index];
        const prior = {
          status: old.status,
          ok: old.ok,
          reason: old.reason,
          message: old.message,
          detail: old.detail,
          statusCode: old.statusCode,
          attempt: old.attempt || 1,
        };
        result.items[index] = Object.assign({}, old, { status: "running" });
        if (typeof o.onProgress === "function") o.onProgress(result);
        const next = await runAction(action, old.task || { id: old.id, namespace: old.namespace }, { api, namespace: old.namespace });
        next.attempt = (old.attempt || 1) + 1;
        next.previous = (Array.isArray(old.previous) ? old.previous : []).concat([prior]);
        result.items[index] = next;
        recount(result);
        if (typeof o.onItem === "function") o.onItem(next, index, result);
        if (typeof o.onProgress === "function") o.onProgress(result);
      }
    } finally {
      result.running = false;
      recount(result);
      if (typeof o.onFinish === "function") o.onFinish(result);
    }
    return result;
  }

  async function runBatch(opts) {
    const o = opts && typeof opts === "object" ? opts : {};
    const action = String(o.action || "rerun").toLowerCase();
    const namespace = o.namespace != null ? String(o.namespace) : "";
    const summary = summarize(action, o.tasks, namespace);
    const items = summary.tasks.map((task) => {
      const check = eligibility(task, action);
      if (!check.allowed) {
        return {
          action,
          id: task.id,
          namespace: task.namespace,
          task,
          ok: false,
          status: "skipped",
          skipped: true,
          attempts: 0,
          reasonKey: check.reasonKey,
          reason: check.reason,
        };
      }
      return {
        action,
        id: task.id,
        namespace: task.namespace,
        task,
        ok: false,
        status: "pending",
        skipped: false,
        attempts: 0,
        createdTaskId: "",
        phase: "",
        reason: "",
        statusCode: 0,
        message: "",
        detail: "",
      };
    });
    const delayMs = o.delayMs != null ? Math.max(0, Number(o.delayMs) || 0) : DEFAULT_DELAY_MS;
    const result = {
      action,
      total: items.length,
      eligible: summary.eligible,
      succeeded: 0,
      failed: 0,
      skippedCount: summary.skippedCount,
      skipped: [],
      pending: 0,
      items,
      api: typeof o.api === "function" ? o.api : A.api,
      delayMs,
      running: true,
    };
    recount(result);
    result.retryFailed = (retryOpts) => retryFailed(result, Object.assign({ api: result.api, delayMs: result.delayMs }, retryOpts || {}));
    try {
      if (typeof o.onStart === "function") o.onStart(result);
      let sent = 0;
      for (let i = 0; i < items.length; i++) {
        if (result.items[i].status !== "pending") continue;
        if (sent > 0 && delayMs > 0) await sleep(delayMs);
        sent++;
        const task = result.items[i].task;
        const oldAttempt = result.items[i].attempt || 0;
        result.items[i] = Object.assign({}, result.items[i], { status: "running" });
        if (typeof o.onProgress === "function") o.onProgress(result);
        const next = await runAction(action, task, { api: result.api, namespace: task.namespace });
        next.attempt = oldAttempt + 1;
        result.items[i] = next;
        recount(result);
        if (typeof o.onItem === "function") o.onItem(next, i, result);
        if (typeof o.onProgress === "function") o.onProgress(result);
      }
    } finally {
      result.running = false;
      recount(result);
      if (typeof o.onFinish === "function") o.onFinish(result);
    }
    return result;
  }

  function taskLink(ns, id) {
    return "task.html?namespace=" + encodeURIComponent(ns) + "&id=" + encodeURIComponent(id || "");
  }

  function ensureDialog() {
    if (dialog) return dialog;
    const backdrop = A.el("div", {
      id: "task-actions-modal",
      class: "modal-backdrop hidden",
      role: "dialog",
      "aria-modal": "true",
      "aria-labelledby": "task-actions-title",
    });
    const title = A.el("h2", { id: "task-actions-title", class: "modal-title", text: "" });
    const sub = A.el("p", { id: "task-actions-sub", class: "modal-sub", text: "" });
    const closeHead = A.el("button", {
      id: "task-actions-close",
      type: "button",
      class: "modal-close",
      "aria-label": A.t("common.action.close", null, "关闭"),
      text: "×",
    });
    const head = A.el("div", { class: "modal-head" },
      A.el("div", { class: "modal-title-wrap" }, title, sub),
      closeHead);
    const body = A.el("div", { id: "task-actions-body", class: "modal-body ta-body" });
    const foot = A.el("div", { id: "task-actions-foot", class: "modal-foot" });
    const panel = A.el("div", { class: "modal-panel ta-panel" }, head, body, foot);
    backdrop.append(panel);
    document.body.append(backdrop);
    dialog = { backdrop, title, sub, body, foot, closeHead, panel };
    closeHead.addEventListener("click", () => dismissDialog());
    backdrop.addEventListener("click", (event) => {
      if (event && event.target === backdrop) dismissDialog();
    });
    backdrop.addEventListener("modal:dismiss", (event) => {
      if (event && typeof event.preventDefault === "function") event.preventDefault();
      dismissDialog();
    });
    return dialog;
  }

  function resetDialog() {
    const d = ensureDialog();
    d.body.replaceChildren();
    d.foot.replaceChildren();
    d.title.textContent = "";
    d.sub.textContent = "";
    d.closeHead.disabled = false;
    return d;
  }

  function dismissDialog() {
    if (!dialog) return;
    if (active && active.running) return;
    const state = active;
    active = null;
    if (state && !state.settled) {
      state.settled = true;
      state.resolve(null);
    }
    if (A && typeof A.closeModal === "function") A.closeModal(dialog.backdrop);
    else {
      dialog.backdrop.classList.add("hidden");
      dialog.backdrop.classList.remove("flex");
    }
  }

  function orderedPhases(counts) {
    const keys = Object.keys(counts || {});
    const order = PHASE_ORDER.filter((phase) => keys.includes(phase));
    for (const key of keys.sort()) if (!order.includes(key)) order.push(key);
    return order;
  }

  function summaryNode(summary) {
    const box = A.el("div", { class: "ta-summary" });
    const chips = A.el("div", { class: "ta-counts" },
      A.el("span", { class: "ta-chip", text: t("selected_total", { n: String(summary.total) }, "已选择 {n} 个任务") }),
      A.el("span", { class: "ta-chip ta-chip-ok", text: t("eligible_count", { n: String(summary.eligible) }, "可执行 {n} 个") }));
    if (summary.skippedCount > 0) {
      chips.append(A.el("span", { class: "ta-chip ta-chip-warn", text: t("skipped_count", { n: String(summary.skippedCount) }, "跳过 {n} 个") }));
    }
    box.append(chips);
    const dist = A.el("div", { class: "ta-distribution" },
      A.el("span", { class: "ta-dist-label", text: t("phase_distribution", null, "状态分布") }));
    for (const phase of orderedPhases(summary.counts)) {
      const label = A.codeLabel("phase", phase) || phase || "—";
      dist.append(A.el("span", {
        class: "ta-phase-chip",
        "data-phase": phase,
        text: t("phase_item", { phase: label, n: String(summary.counts[phase]) }, "{phase} {n}"),
      }));
    }
    box.append(dist);
    if (summary.action === "rerun" && summary.nonIdempotent.length) {
      box.append(A.el("p", {
        id: "task-actions-idempotent-warning",
        class: "ta-warn",
        role: "note",
        text: t("non_idempotent_warning", { n: String(summary.nonIdempotent.length) }, "{n} 个任务没有重复执行保护，重跑可能重复副作用。"),
      }));
      box.append(A.el("p", {
        class: "ta-warn-ids",
        text: summary.nonIdempotent.map((task) => task.id).join(" · "),
      }));
    }
    box.append(A.el("p", { class: "ta-consequence", text: consequence(summary.action) }));
    return box;
  }

  function skippedNode(summary) {
    const block = A.el("div", { class: "ta-skipped-block" });
    block.append(A.el("h3", {
      id: "task-actions-skipped-title",
      class: "ta-section-title",
      text: t("skipped_title", { n: String(summary.skippedCount) }, "将跳过 {n} 个不满足条件的任务"),
    }));
    const list = A.el("ul", { id: "task-actions-skipped", class: "ta-skipped-list" });
    for (const entry of summary.skipped) {
      list.append(A.el("li", {
        "data-task-id": entry.id || "",
        "data-reason": entry.reasonKey || "",
        text: t("skipped_item", { id: entry.id || "—", reason: entry.reason }, "{id}：{reason}"),
      }));
    }
    block.append(list);
    return block;
  }

  function renderConfirm(d, state) {
    const summary = state.summary;
    d.title.textContent = actionTitle(state.action);
    d.sub.textContent = t("selected_total", { n: String(summary.total) }, "已选择 {n} 个任务");
    d.body.replaceChildren(summaryNode(summary));
    if (summary.skippedCount > 0) d.body.append(skippedNode(summary));
    const cancel = A.el("button", {
      id: "task-actions-cancel",
      type: "button",
      class: "btn btn-ghost",
      text: A.t("common.dialog.cancel", null, "取消"),
    });
    cancel.addEventListener("click", () => dismissDialog());
    const confirm = A.el("button", {
      id: "task-actions-confirm",
      type: "button",
      class: "btn " + (state.action === "rerun" ? "btn-primary" : "btn-danger"),
      text: confirmLabel(state.action),
    });
    confirm.disabled = summary.eligible === 0;
    confirm.addEventListener("click", () => {
      if (state.confirmed || state.running) return;
      beginExecution(d, state);
    });
    d.foot.replaceChildren(cancel, confirm);
  }

  function receiptRow(item, index, state, running) {
    const row = A.el("div", {
      class: "ta-receipt-row ta-row-" + item.status,
      "data-task-id": item.id || "",
      "data-task-ns": item.namespace || "",
      "data-task-status": item.status,
    });
    row.append(A.el("span", { class: "ta-receipt-id mono", text: item.id || "—" }));
    row.append(A.el("span", { class: "ta-receipt-state", text: statusLabel(item.status) }));
    const msg = A.el("span", { class: "ta-receipt-msg" });
    if (item.status === "ok" && item.action === "rerun" && item.createdTaskId) {
      msg.append(A.el("a", {
        class: "ta-receipt-link mono",
        href: taskLink(item.namespace, item.createdTaskId),
        "data-created-task": item.createdTaskId,
        text: t("rerun_created", { id: item.createdTaskId }, "已新建 {id}"),
      }));
    } else if (item.status === "failed") {
      msg.textContent = item.message || t("error.unknown", null, "操作失败");
      if (item.reason) msg.setAttribute("data-reason", item.reason);
      if (item.statusCode) msg.setAttribute("data-status-code", String(item.statusCode));
      const facts = [item.statusCode ? "HTTP " + item.statusCode : "", item.reason || "", item.detail || ""].filter(Boolean).join(" · ");
      if (facts) msg.setAttribute("title", facts);
    } else if (item.status === "skipped") {
      msg.textContent = item.reason || statusLabel("skipped");
    } else if (item.status === "ok") {
      msg.textContent = item.phase ? (A.codeLabel("phase", item.phase) || item.phase) : "";
    }
    row.append(msg);
    if (item.status === "failed" && !item.skipped && !running) {
      const retry = A.el("button", {
        type: "button",
        class: "btn btn-ghost btn-sm ta-receipt-retry",
        "data-task-retry": item.id || "",
        text: t("retry_item", null, "重试"),
      });
      retry.addEventListener("click", () => retryOne(d, state, index));
      row.append(retry);
    }
    return row;
  }

  function renderReceipt(d, state) {
    const result = state.result;
    if (!result) return;
    const running = !!state.running || !!result.running;
    d.title.textContent = t("receipt_title", null, "执行结果");
    const done = (result.succeeded || 0) + (result.failed || 0);
    const progress = t("receipt_progress", { done: String(done), total: String(result.eligible || 0) }, "正在执行 {done}/{total}…");
    const complete = t("receipt_complete", {
      ok: String(result.succeeded || 0),
      fail: String(result.failed || 0),
      skip: String(result.skippedCount || 0),
    }, "已完成：成功 {ok} · 失败 {fail} · 跳过 {skip}");
    const summaryLine = running ? progress : complete;
    d.sub.textContent = summaryLine;
    const summaryBox = A.el("div", { class: "ta-receipt-summary-block" },
      A.el("p", { id: "task-actions-receipt-summary", class: "ta-receipt-summary", role: "status", text: summaryLine }));
    const list = A.el("div", { id: "task-actions-receipt", class: "ta-receipt-list" });
    for (let i = 0; i < result.items.length; i++) {
      list.append(receiptRow(result.items[i], i, state, running));
    }
    d.body.replaceChildren(summaryBox, list);
    const retryAll = A.el("button", {
      id: "task-actions-retry-failed",
      type: "button",
      class: "btn btn-ghost",
      text: t("retry_failed", null, "重试失败项"),
    });
    retryAll.disabled = running || !(result.failed > 0);
    retryAll.addEventListener("click", () => retryAllItems(d, state));
    const close = A.el("button", {
      id: "task-actions-done",
      type: "button",
      class: "btn btn-primary",
      text: t("close", null, "关闭"),
    });
    close.disabled = running;
    close.addEventListener("click", () => dismissDialog());
    d.closeHead.disabled = running;
    d.foot.replaceChildren(retryAll, close);
  }

  function runRetry(d, state, opts) {
    const result = state.result;
    if (!result || result.running || state.running) return;
    const only = opts && Array.isArray(opts.only) ? opts.only : null;
    const hasTarget = only
      ? only.some((index) => result.items[index] && result.items[index].status === "failed" && !result.items[index].skipped)
      : result.failed > 0;
    if (!hasTarget) return;
    state.running = true;
    renderReceipt(d, state);
    const callbacks = {
      api: state.callbacks.api,
      delayMs: state.callbacks.delayMs,
      onProgress(res) {
        state.result = res;
        renderReceipt(d, state);
      },
      onItem(item, index, res) {
        state.result = res;
        renderReceipt(d, state);
        if (typeof state.callbacks.onItem === "function") state.callbacks.onItem(item, index, res);
      },
      onFinish(res) {
        state.running = false;
        state.result = res;
        renderReceipt(d, state);
        if (typeof state.callbacks.onDone === "function") state.callbacks.onDone(res);
      },
    };
    Promise.resolve(retryFailed(result, Object.assign({}, opts || {}, callbacks)))
      .then((res) => {
        if (state.running) {
          state.running = false;
          state.result = res;
          renderReceipt(d, state);
        }
      })
      .catch(() => {
        if (state.running) {
          state.running = false;
          renderReceipt(d, state);
        }
      });
  }

  function retryAllItems(d, state) {
    runRetry(d, state, {});
  }

  function retryOne(d, state, index) {
    runRetry(d, state, { only: [index] });
  }

  function beginExecution(d, state) {
    if (!state || state.confirmed || state.running) return;
    state.confirmed = true;
    state.running = true;
    const callbacks = {
      api: state.callbacks.api,
      delayMs: state.callbacks.delayMs,
      onStart(result) {
        state.result = result;
        renderReceipt(d, state);
      },
      onItem(item, index, result) {
        state.result = result;
        renderReceipt(d, state);
        if (typeof state.callbacks.onItem === "function") state.callbacks.onItem(item, index, result);
      },
      onProgress(result) {
        state.result = result;
      },
      onFinish(result) {
        state.running = false;
        state.result = result;
        renderReceipt(d, state);
        if (!state.settled) {
          state.settled = true;
          state.resolve(result);
        }
        if (typeof state.callbacks.onDone === "function") state.callbacks.onDone(result);
      },
    };
    Promise.resolve(runBatch({
      action: state.action,
      tasks: state.summary.tasks,
      namespace: state.namespace,
      api: state.callbacks.api,
      delayMs: state.callbacks.delayMs,
      onStart: callbacks.onStart,
      onItem: callbacks.onItem,
      onProgress: callbacks.onProgress,
      onFinish: callbacks.onFinish,
    })).catch(() => {
      if (state.running) {
        state.running = false;
        renderReceipt(d, state);
      }
      if (!state.settled) {
        state.settled = true;
        state.resolve(state.result);
      }
    });
  }

  function confirmAndRun(opts) {
    const o = opts && typeof opts === "object" ? opts : {};
    const action = String(o.action || "rerun").toLowerCase();
    const tasks = Array.isArray(o.tasks) ? o.tasks : (o.tasks ? [o.tasks] : []);
    const namespace = o.namespace != null ? String(o.namespace) : "";
    if (active && dialog && !dialog.backdrop.classList.contains("hidden")) return active.promise;
    const summary = summarize(action, tasks, namespace);
    const d = resetDialog();
    const delayMs = o.delayMs != null ? Math.max(0, Number(o.delayMs) || 0) : DEFAULT_DELAY_MS;
    let resolveFn = null;
    const promise = new Promise((resolve) => { resolveFn = resolve; });
    active = {
      action,
      namespace,
      summary,
      running: false,
      confirmed: false,
      settled: false,
      result: null,
      resolve: resolveFn,
      promise,
      callbacks: {
        onItem: typeof o.onItem === "function" ? o.onItem : null,
        onDone: typeof o.onDone === "function" ? o.onDone : null,
        api: typeof o.api === "function" ? o.api : null,
        delayMs,
      },
    };
    renderConfirm(d, active);
    if (A && typeof A.openModal === "function") A.openModal(d.backdrop);
    else {
      d.backdrop.classList.remove("hidden");
      d.backdrop.classList.add("flex");
    }
    return promise;
  }

  function rowActions(taskInput, opts) {
    const o = opts && typeof opts === "object" ? opts : {};
    const actions = Array.isArray(o.actions) && o.actions.length ? o.actions : ["rerun", "abandon"];
    const fallbackNamespace = o.namespace != null ? String(o.namespace) : "";
    const task = normalizeTask(taskInput);
    if (!task.namespace && fallbackNamespace) {
      task.namespace = fallbackNamespace;
      task.ns = fallbackNamespace;
    }
    const box = A.el("div", {
      class: "ta-actions",
      role: "group",
      "aria-label": t("group_label", null, "任务操作"),
    });
    if (task.id) box.setAttribute("data-task-id", task.id);
    if (task.namespace) box.setAttribute("data-task-ns", task.namespace);
    for (const rawAction of actions) {
      const action = String(rawAction || "").toLowerCase();
      if (!ACTIONS.includes(action)) continue;
      const check = eligibility(task, action);
      if (!check.allowed && o.hideUnavailable) continue;
      const button = A.el("button", {
        type: "button",
        class: "btn btn-ghost btn-sm ta-action" + (action === "abandon" || action === "cancel" ? " ta-action-danger" : ""),
        "data-task-action": action,
        text: actionLabel(action),
      });
      button.disabled = !check.allowed;
      if (!check.allowed) {
        button.setAttribute("aria-disabled", "true");
        button.setAttribute("title", check.reason);
        button.setAttribute("data-reason", check.reasonKey);
      } else {
        let pending = false;
        button.addEventListener("click", () => {
          if (pending) return;
          pending = true;
          Promise.resolve(confirmAndRun({
            action,
            tasks: [task],
            namespace: task.namespace,
            onItem: o.onItem,
            onDone: o.onDone,
            api: o.api,
            delayMs: o.delayMs,
          })).finally(() => { pending = false; });
        });
      }
      box.append(button);
    }
    return box;
  }

  const api = {
    ACTIONS,
    PHASES: PHASE_ORDER,
    normalizeTask,
    normalizeTasks,
    eligibility,
    can,
    reason,
    isNonIdempotent,
    summarize,
    describeError,
    runAction,
    runBatch,
    retryFailed,
    confirmAndRun,
    confirmAction: confirmAndRun,
    openConfirm: confirmAndRun,
    rowActions,
    inlineActions: rowActions,
  };
  window.AnotifyTaskActions = api;
  if (window.Anotify) window.Anotify.taskActions = api;
})();
