(function () {
  "use strict";
  const A = window.Anotify;
  if (!A) return;

  const deploymentCache = new Map();
  const DEPLOYMENT_TTL_MS = 15000;

  function el(tag, cls, text) {
    const n = document.createElement(tag);
    n.className = cls || "";
    if (text != null) n.textContent = String(text);
    return n;
  }

  function enc(value) {
    return encodeURIComponent(String(value));
  }

  function errDetail(err) {
    if (!err) return "unknown";
    if (err.status) return "HTTP " + err.status;
    const msg = err.message != null ? String(err.message) : "";
    return msg || "unknown";
  }

  function fmtValue(value) {
    if (typeof value === "string") return value;
    if (value === null) return "null";
    if (typeof value === "undefined") return "";
    if (typeof value === "object") {
      try {
        return JSON.stringify(value);
      } catch (e) {
        return String(value);
      }
    }
    return String(value);
  }

  function stateLabel(state) {
    if (state === "ready") return A.t("plan_preview.state_ready", null, "就绪");
    if (state === "pruned") return A.t("plan_preview.state_pruned", null, "已剪枝");
    if (state === "missing") return A.t("plan_preview.state_missing", null, "目标缺失");
    return A.t("plan_preview.state_unknown", null, "状态未知");
  }

  function stateTone(state) {
    if (state === "ready") return "badge badge-success";
    if (state === "pruned") return "badge badge-warn";
    if (state === "missing") return "badge badge-error";
    return "badge badge-neutral";
  }

  function reasonLabel(reason) {
    const raw = reason == null ? "" : String(reason);
    if (!raw) return "";
    const human = typeof A.pruneReason === "function" ? A.pruneReason(raw) : raw;
    return human && human !== raw ? human + " (" + raw + ")" : raw;
  }

  function condReasonLabel(reason) {
    const raw = reason == null ? "" : String(reason);
    if (!raw) return "";
    const human = typeof A.codeLabel === "function" ? A.codeLabel("condReason", raw) : raw;
    return human && human !== raw ? human + " (" + raw + ")" : raw;
  }

  function paramsNode(params) {
    const box = el("div", "pp-params-wrap");
    const keys = params && typeof params === "object" && !Array.isArray(params) ? Object.keys(params) : [];
    if (!keys.length) {
      box.append(el("p", "field-hint", A.t("plan_preview.params_empty", null, "这个目标没有参数")));
      return box;
    }
    box.append(el("p", "pp-label", A.t("plan_preview.params", null, "映射后的参数")));
    const dl = el("dl", "pp-params");
    for (const key of keys) {
      dl.append(el("dt", "pp-param-key mono", key), el("dd", "pp-param-val mono", fmtValue(params[key])));
    }
    box.append(dl);
    const det = el("details", "pp-json-details");
    det.append(el("summary", null, A.t("plan_preview.raw_json", null, "原始 JSON")));
    let raw = "";
    try {
      raw = JSON.stringify(params, null, 2);
    } catch (e) {
      raw = String(params);
    }
    det.append(el("pre", "source-json mono", raw));
    box.append(det);
    return box;
  }

  function factNode(key, vars, fallback, cls) {
    return el("p", "pp-fact" + (cls ? " " + cls : ""), A.t(key, vars, fallback));
  }

  function targetNode(row, index) {
    const box = el("div", "source-target pp-target");
    const state = row.state == null ? "" : String(row.state);
    const capability = row.capability == null ? "" : String(row.capability);
    box.setAttribute("data-plan-target", String(index));
    box.setAttribute("data-plan-capability", capability);
    box.setAttribute("data-plan-state", state);

    const head = el("div", "pp-target-head");
    const name = capability + (row.version != null && row.version !== "" ? "@" + row.version : "");
    head.append(el("strong", "source-wrap pp-target-name", name || "—"));
    const label = stateLabel(state);
    head.append(el("span", stateTone(state), A.t("plan_preview.state_label", { state: label + (state ? " · " + state : "") }, "状态：{state}")));
    box.append(head);

    const deploy = el("div", "pp-deploy");
    deploy.setAttribute("data-plan-deploy", "");
    deploy.setAttribute("data-state", "checking");
    deploy.append(el("span", "badge badge-neutral", A.t("plan_preview.deploy_checking", null, "正在检查部署状态…")));
    box.append(deploy);

    if (row.reason) box.append(factNode("plan_preview.reason_label", { reason: reasonLabel(row.reason) }, "原因：{reason}", "pp-reason"));
    if (row.field) box.append(factNode("plan_preview.field_label", { field: row.field }, "字段：{field}", "pp-field"));
    if (row.detail) box.append(factNode("plan_preview.detail_label", { detail: row.detail }, "详情：{detail}", "pp-detail"));

    box.append(paramsNode(row.params));
    return { node: box, deploy: deploy };
  }

  function paintDeploy(node, info) {
    const data = info && typeof info === "object" ? info : { state: "unknown", reason: "no_facts" };
    node.replaceChildren();
    node.setAttribute("data-state", data.state || "unknown");
    let tone = "badge badge-neutral";
    let text = "";
    if (data.state === "deployed") {
      tone = "badge badge-success";
      text = A.t("plan_preview.deploy_deployed", { nodes: (data.nodes || []).join(", ") || "—" }, "已部署到在线节点：{nodes}");
    } else if (data.state === "not_deployed") {
      tone = "badge badge-warn";
      text = data.reason === "capability_missing"
        ? A.t("plan_preview.deploy_missing", null, "未部署（目标能力不存在）")
        : A.t("plan_preview.deploy_not_deployed", null, "未部署到任何在线节点");
    } else if (data.state === "offline") {
      tone = "badge badge-warn";
      text = A.t("plan_preview.deploy_offline", { nodes: (data.nodes || []).join(", ") || "—" }, "已部署，但没有在线节点：{nodes}");
    } else if (data.state === "unknown") {
      if (data.reason === "version_mismatch") {
        text = A.t("plan_preview.deploy_version_mismatch", { current: data.current, target: data.target }, "无法确认：当前版本 v{current} 与目标版本 v{target} 不同");
      } else if (data.reason === "read_failed") {
        text = A.t("plan_preview.deploy_read_failed", { reason: data.detail || "—" }, "无法确认：读取能力状态失败（{reason}）");
      } else if (data.reason === "no_facts" || data.reason === "no_online_facts") {
        text = A.t("plan_preview.deploy_no_facts", null, "无法确认：能力状态没有部署事实");
      } else {
        text = A.t("plan_preview.deploy_unknown", null, "无法确认部署状态");
      }
    }
    node.append(el("span", tone, text));
    if (data.reason && data.reason !== "capability_missing" && data.reason !== "version_mismatch" && data.reason !== "read_failed") {
      const reason = data.reason === "no_facts" || data.reason === "no_online_facts" ? "" : condReasonLabel(data.reason);
      if (reason) node.append(el("span", "field-hint", A.t("plan_preview.reason_label", { reason: reason }, "原因：{reason}")));
    }
    if (data.detail && data.reason !== "read_failed" && data.reason !== "version_mismatch") {
      node.append(el("span", "field-hint", String(data.detail)));
    }
  }

  async function fetchDeployment(ns, name, version) {
    let res;
    try {
      res = await A.api("/v1/namespaces/" + enc(ns) + "/capabilities/" + enc(name));
    } catch (err) {
      if (err && err.status === 404) return { state: "not_deployed", reason: "capability_missing" };
      return { state: "unknown", reason: "read_failed", detail: errDetail(err) };
    }
    if (!res || typeof res !== "object") return { state: "unknown", reason: "no_facts" };
    const meta = res.metadata && typeof res.metadata === "object" ? res.metadata : {};
    const status = res.status && typeof res.status === "object" ? res.status : {};
    const currentRaw = status.version != null ? status.version : meta.version;
    const current = Number(currentRaw);
    const want = Number(version);
    if (Number.isInteger(want) && want > 0 && Number.isInteger(current) && current > 0 && want !== current) {
      return { state: "unknown", reason: "version_mismatch", current: String(current), target: String(want) };
    }
    if (!Array.isArray(status.nodes) || !Array.isArray(status.deployCandidates)) {
      return { state: "unknown", reason: "no_facts" };
    }
    const online = new Set();
    for (const candidate of status.deployCandidates) {
      if (candidate && candidate.online === true && candidate.name != null) online.add(String(candidate.name));
    }
    const deployed = [];
    for (const item of status.nodes) {
      if (item && item.name != null && String(item.state || "") === "deployed") deployed.push(String(item.name));
    }
    const onlineDeployed = deployed.filter(function (name) {
      return online.has(name);
    });
    if (onlineDeployed.length) return { state: "deployed", nodes: onlineDeployed };
    if (deployed.length) return { state: "offline", nodes: deployed };
    const conditions = Array.isArray(status.conditions) ? status.conditions : [];
    let deployedCond = null;
    for (const condition of conditions) {
      if (condition && condition.type === "Deployed") {
        deployedCond = condition;
        break;
      }
    }
    if (deployedCond && deployedCond.status === "False") {
      return {
        state: "not_deployed",
        reason: deployedCond.reason ? String(deployedCond.reason) : "NotDeployed",
        detail: deployedCond.message ? String(deployedCond.message) : "",
      };
    }
    if (deployedCond && deployedCond.status === "True") return { state: "unknown", reason: "no_facts" };
    if (!deployedCond && status.nodes.length === 0) return { state: "not_deployed", reason: "NotDeployed" };
    return { state: "unknown", reason: "no_facts" };
  }

  function readDeployment(ns, name, version) {
    const key = [ns, name, version == null ? "" : String(version)].join("\u0000");
    const now = Date.now();
    const hit = deploymentCache.get(key);
    if (hit && now - hit.at < DEPLOYMENT_TTL_MS) return hit.promise;
    const promise = fetchDeployment(ns, name, version)
      .catch(function (err) {
        return { state: "unknown", reason: "read_failed", detail: errDetail(err) };
      })
      .then(function (info) {
        if (info && info.reason === "read_failed") deploymentCache.delete(key);
        return info;
      });
    deploymentCache.set(key, { at: now, promise: promise });
    return promise;
  }

  function deploymentFor(ns, target) {
    if (String(target.state || "") === "missing") return Promise.resolve({ state: "not_deployed", reason: "capability_missing" });
    const name = target.capability == null ? "" : String(target.capability);
    if (!name) return Promise.resolve({ state: "unknown", reason: "no_facts" });
    const namespace = ns || "";
    if (!namespace) return Promise.resolve({ state: "unknown", reason: "no_facts" });
    return readDeployment(namespace, name, target.version);
  }

  function normalizePreview(preview) {
    const source = preview && typeof preview === "object" ? preview : {};
    return {
      targets: Array.isArray(source.targets) ? source.targets : [],
      pruned: Array.isArray(source.pruned) ? source.pruned : [],
    };
  }

  function render(box, opts) {
    if (!box) return;
    const options = opts || {};
    const data = normalizePreview(options.preview);
    const namespace = String(
      options.namespace ||
        (A.readScope && typeof A.readScope === "function" ? A.readScope().namespace || "" : ""),
    );
    const root = el("div", "pp-root");
    root.setAttribute("data-plan-preview", "");

    const head = el("div", "pp-head");
    head.append(el("h4", "card-title", A.t("plan_preview.title", null, "计划预览（不写入）")));
    if (typeof A.copyText === "function") {
      const copy = el("button", "btn btn-ghost btn-sm pp-copy", A.t("plan_preview.copy_json", null, "复制计划 JSON"));
      copy.type = "button";
      copy.addEventListener("click", function () {
        A.copyText(copy, function () {
          return JSON.stringify({ targets: data.targets, pruned: data.pruned }, null, 2);
        });
      });
      head.append(copy);
    }
    root.append(head);
    if (options.note) root.append(el("p", "field-hint", options.note));
    root.append(el("p", "pp-summary", A.t("plan_preview.summary", { targets: String(data.targets.length), pruned: String(data.pruned.length) }, "命中 {targets} 个目标，剪枝 {pruned} 个")));

    if (!data.targets.length) {
      const legal = data.pruned.length === 0 || data.pruned.some(function (row) {
        return row && row.reason === "no_target";
      });
      if (legal) root.append(el("p", "pp-empty field-hint", A.t("plan_preview.no_target_legal", null, "源没有配置目标：这是合法剪枝（no_target），事件仍会入库，但不派发任务。")));
      else root.append(el("p", "pp-empty field-hint", A.t("plan_preview.no_target_config", null, "本次没有解析出目标，但存在配置或载荷问题。请检查载荷与参数。")));
    }

    const checks = [];
    if (data.targets.length) {
      root.append(el("div", "pp-section-title", A.t("plan_preview.targets", null, "目标")));
      data.targets.forEach(function (row, index) {
        const target = row && typeof row === "object" ? row : {};
        const built = targetNode(target, index);
        root.append(built.node);
        checks.push(deploymentFor(namespace, target).then(function (info) {
          paintDeploy(built.deploy, info);
        }, function () {
          paintDeploy(built.deploy, { state: "unknown", reason: "read_failed", detail: "unknown" });
        }));
      });
    }

    const shown = new Set();
    for (const row of data.targets) {
      if (!row || !row.reason) continue;
      shown.add([row.capability || "", row.reason || "", row.detail || ""].join("\u0000"));
    }
    const rest = [];
    for (const row of data.pruned) {
      if (!row || typeof row !== "object") continue;
      const key = [row.capability || "", row.reason || "", row.detail || ""].join("\u0000");
      if (shown.has(key)) continue;
      shown.add(key);
      rest.push(row);
    }
    if (rest.length) {
      root.append(el("div", "pp-section-title", A.t("plan_preview.pruned", null, "剪枝")));
      rest.forEach(function (row, index) {
        const item = el("div", "pp-pruned");
        item.setAttribute("data-plan-pruned", String(index));
        if (row.capability) item.append(el("strong", "source-wrap pp-target-name", String(row.capability)));
        if (row.reason) item.append(factNode("plan_preview.reason_label", { reason: reasonLabel(row.reason) }, "原因：{reason}", "pp-reason"));
        if (row.field) item.append(factNode("plan_preview.field_label", { field: row.field }, "字段：{field}", "pp-field"));
        if (row.detail) item.append(factNode("plan_preview.detail_label", { detail: row.detail }, "详情：{detail}", "pp-detail"));
        root.append(item);
      });
    }

    box.replaceChildren(root);
    for (const check of checks) check.then(function () {}, function () {});
  }

  const api = { render: render };
  window.AnotifyPlanPreview = api;
  A.planPreview = api;
})();
