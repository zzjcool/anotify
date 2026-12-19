/* 源编辑器（共享组件）
 *
 * 为什么是共享模块：源的写表单在「列表页行内编辑 / 新建」和「源详情页就地编辑」两处都要用。
 * 复制一份 DOM 或逻辑，下一次改字段（见 ./sources.html 的历史）就会两边不同步，所以只有这一份：
 *   · 弹层 DOM 由本模块注入到 <body>（一次性，幂等），id/class 与历史实现完全一致；
 *   · 取数、写信封、CAS/409、草稿试运行、变量建议、字段级错误都在这里；
 *   · 调用方只提供上下文：要编辑的资源（或 null = 新建）、命名空间、保存成功后的回调。
 *
 * 用法：await Anotify.sourceEditor.open({ resource, namespace, onSaved })；close() 关闭。
 *
 * 深链（同一份 DOM，e2e 锚点一致）：
 *   · sources.html?edit=<name>     → 列表页打开；
 *   · source-detail.html?…&edit=1  → 详情页加载完后打开。
 */
(function () {
  "use strict";
  const A = window.Anotify;
  /* 前缀包装器：check-i18n-keys 能据此还原出 sources.v4.<key> / res.sources.<key>。 */
  const t = (key, vars, fallback) => A.t("sources.v4." + key, vars, fallback);
  const xt = (key, vars, fallback) => A.t("res.sources." + key, vars, fallback);
  const $ = (id) => document.getElementById(id);
  const el = (tag, cls, text) => {
    const n = document.createElement(tag);
    n.className = cls || "";
    if (text != null) n.textContent = String(text);
    return n;
  };
  const action = (key, fn) => {
    const b = el("button", "btn btn-ghost btn-sm", t(key));
    b.type = "button";
    b.onclick = () => fn(b);
    return b;
  };

  const MARKUP = `<div id="src-modal" class="modal-backdrop hidden" role="dialog" aria-modal="true" aria-labelledby="modal-title">
<div class="modal-panel">
<div class="modal-head">
<h3 id="modal-title">
</h3>
<button id="modal-close" class="btn btn-ghost btn-icon" type="button" aria-label="${A.t("common.action.close")}">
✕
</button>
</div>
<!-- SRC-6：body 可滚（.modal-body 自带 overflow-y:auto）、footer 粘底（.modal-foot 是
     面板的固定末行）。内容按「基本 / 载荷 / 目标 / 其它」分段，不再是一列 14 个字段。 -->
<div id="src-modal-body" class="modal-body src-modal-body">
<div class="source-form">

<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${A.t("res.sources.group_basic")}</span><span class="src-group-hint">${A.t("res.sources.group_basic_hint")}</span></div>
<div class="src-cols">
<div class="field">
<label class="field-label" for="f-name">
${A.t("sources.v4.name")}
</label>
<input id="f-name" class="input"  />
<p id="f-name-error" class="field-error hidden" role="alert"></p>
</div>
<div class="field">
<label class="field-label" for="f-display">
${A.t("sources.v4.display")}
</label>
<input id="f-display" class="input"  />
</div>
</div>
<div class="field">
<label class="field-label" for="f-kind">
${A.t("sources.v4.kind")}
</label>
<select id="f-kind" class="select">
<option value="cron">${A.t("sources.kind.cron")}</option>
<option value="webhook">${A.t("sources.kind.webhook")}</option>
<option value="manual">${A.t("sources.kind.manual")}</option>
<option value="poll">${A.t("sources.kind.poll")}</option>
</select>
<p class="field-hint">
${A.t("sources.v4.immutable")}
</p>
<p id="f-kept" class="field-hint hidden" role="note">
</p>
</div>
<div id="f-cron-wrap">
<div class="src-cols">
<div class="field">
<label class="field-label" for="f-expr">
<span id="f-expr-label">${A.t("sources.v4.expr")}</span>
</label>
<input id="f-expr" class="input"  />
</div>
<div class="field">
<label class="field-label" for="f-tz">
${A.t("sources.v4.tz")}
</label>
<input id="f-tz" class="input"  />
</div>
</div>
<!-- #379：cron 预设。i18n 里本来就有 sources.preset.* 四个键但页面 0 引用，
     用户得手写五段表达式。点一下写进 #f-expr（写进输入框后仍可继续改）。 -->
<div id="cron-presets" class="source-hints" role="group" aria-label="${A.t("sources.preset.label")}">
<button type="button" class="btn btn-ghost btn-sm" data-cron="*/15 * * * *">${A.t("sources.preset.every15")}</button>
<button type="button" class="btn btn-ghost btn-sm" data-cron="0 * * * *">${A.t("sources.preset.hourly")}</button>
<button type="button" class="btn btn-ghost btn-sm" data-cron="0 3 * * *">${A.t("sources.preset.daily3")}</button>
<button type="button" class="btn btn-ghost btn-sm" data-cron="0 9 * * 1-5">${A.t("sources.preset.weekdays9")}</button>
</div>
</div>
<div id="f-poll-wrap" class="hidden">
<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${t("poll_transport")}</span><span class="src-group-hint">${t("poll_transport_hint")}</span></div>
<div class="field">
<label class="field-label" for="f-poll-url">
${A.t("source_detail.poll_url")}
</label>
<input id="f-poll-url" class="input mono" />
<p id="f-poll-url-error" class="field-error hidden" role="alert"></p>
<p class="field-hint">
${t("poll_url_hint")}
</p>
</div>
<div class="field">
<div class="field-label">
${t("poll_headers")}
</div>
<div id="f-poll-headers" class="source-form">
</div>
<button id="add-poll-header" type="button" class="btn btn-ghost">
${t("poll_header_add")}
</button>
<p id="f-poll-headers-error" class="field-error hidden" role="alert"></p>
<p class="field-hint">
${t("poll_headers_hint")}
</p>
</div>
<div class="src-cols">
<div class="field">
<label class="field-label" for="f-poll-timeout">
${A.t("source_detail.poll_timeout")}
</label>
<input id="f-poll-timeout" class="input" type="number" min="1000" max="120000" step="1000" />
</div>
<div class="field">
<label class="field-label" for="f-poll-maxitems">
${A.t("source_detail.poll_max_items")}
</label>
<input id="f-poll-maxitems" class="input" type="number" min="1" max="500" />
</div>
</div>
<p class="field-hint">
${t("poll_limits_hint")}
</p>
<div class="src-group-head"><span class="src-group-title">${t("poll_cred")}</span><span class="src-group-hint">${t("poll_cred_hint")}</span></div>
<div class="src-cols">
<div class="field">
<label class="field-label" for="f-poll-cred-name">
${t("poll_cred_name")}
</label>
<input id="f-poll-cred-name" class="input mono" />
</div>
<div class="field">
<label class="field-label" for="f-poll-cred-header">
${t("poll_cred_header")}
</label>
<input id="f-poll-cred-header" class="input mono" />
</div>
</div>
<div class="field">
<label class="field-label" for="f-poll-cred-prefix">
${t("poll_cred_prefix")}
</label>
<input id="f-poll-cred-prefix" class="input mono" />
</div>
<div class="field">
<label class="field-label" for="f-poll-secret">
${t("poll_secret")}
</label>
<input id="f-poll-secret" class="input" type="password" autocomplete="new-password" />
<p class="field-hint">
${t("poll_secret_set")}
</p>
</div>
</div>
<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${A.t("source_detail.poll_envelope")}</span><span class="src-group-hint">${A.t("source_detail.poll_env_hint")}</span></div>
<div class="src-cols">
<div class="field">
<label class="field-label" for="f-env-items">
${A.t("source_detail.poll_env_items")}
</label>
<input id="f-env-items" class="input mono" />
</div>
<div class="field">
<label class="field-label" for="f-env-type">
${A.t("source_detail.poll_env_type")}
</label>
<input id="f-env-type" class="input mono" />
</div>
</div>
<div class="src-cols">
<div class="field">
<label class="field-label" for="f-env-delivery">
${A.t("source_detail.poll_env_delivery")}
</label>
<input id="f-env-delivery" class="input mono" />
</div>
<div class="field">
<label class="field-label" for="f-env-payload">
${A.t("source_detail.poll_env_payload")}
</label>
<input id="f-env-payload" class="input mono" />
</div>
</div>
<label class="field-label">
<input id="f-env-payload-whole" type="checkbox" /> ${t("poll_env_whole")}
</label>
</div>
</div>
<div id="f-hook-wrap" class="hidden">
<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${A.t("sources.v4.sender")}</span><span class="src-group-hint">${A.t("sources.v4.sender_hint")}</span></div>
<div id="f-sender" class="source-hints" role="radiogroup" aria-label="${A.t("sources.v4.sender")}">
<label class="field-label"><input id="f-sender-github" type="radio" name="src-sender" value="github" /> ${A.t("sources.v4.sender_github")}</label>
<label class="field-label"><input id="f-sender-envelope" type="radio" name="src-sender" value="custom" /> ${A.t("sources.v4.sender_envelope")}</label>
</div>
<div id="f-gh-wrap" class="hidden">
<div class="field">
<div class="field-label">
${A.t("sources.v4.gh_events")}
</div>
<div id="f-gh-events" class="source-hints" role="group" aria-label="${A.t("sources.v4.gh_events")}">
</div>
<p class="field-hint">
${A.t("sources.v4.gh_events_hint")}
</p>
<p id="f-gh-types-hint" class="field-hint hidden" role="note">
</p>
</div>
<div class="source-hints">
<button id="f-gh-sample" class="btn btn-ghost btn-sm" type="button">${A.t("sources.v4.gh_sample_fill")}</button>
<button id="f-gh-secret-gen" class="btn btn-ghost btn-sm" type="button">${A.t("sources.v4.gh_secret_gen")}</button>
<button id="f-gh-secret-copy" class="btn btn-ghost btn-sm" type="button">${A.t("sources.v4.gh_secret_copy")}</button>
</div>
</div>
<div id="f-custom-wrap" class="hidden">
<p class="field-hint">
${A.t("sources.v4.sender_custom_hint")}
</p>
</div>
<div id="f-envelope-advanced" class="hidden">
<details id="f-envelope-details" class="src-advanced">
<summary>${A.t("sources.v4.advanced_title")}</summary>
<p class="field-hint">${A.t("sources.v4.advanced_hint")}</p>
<div class="src-cols">
<div class="field">
<label class="field-label" for="f-envelope-json">${A.t("sources.v4.advanced_envelope")}</label>
<textarea id="f-envelope-json" class="textarea mono" rows="4" spellcheck="false">
</textarea>
<p id="f-envelope-json-error" class="field-error hidden" role="alert"></p>
</div>
<div class="field">
<label class="field-label" for="f-signature-json">${A.t("sources.v4.advanced_signature")}</label>
<textarea id="f-signature-json" class="textarea mono" rows="4" spellcheck="false">
</textarea>
<p id="f-signature-json-error" class="field-error hidden" role="alert"></p>
</div>
</div>
</details>
</div>
</div>
<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${A.t("res.sources.group_credentials")}</span><span id="f-cred-hint" class="src-group-hint">${A.t("sources.v4.blank_credentials")}</span></div>
<div class="src-cols">
<div class="field">
<label class="field-label" for="f-token">
${A.t("sources.v4.token")}
</label>
<input id="f-token" class="input" type="password" autocomplete="new-password" />
<p id="f-token-hint" class="field-hint hidden">
</p>
</div>
<div class="field">
<label class="field-label" for="f-secret">
${A.t("sources.v4.secret")}
</label>
<input id="f-secret" class="input" type="password" autocomplete="new-password" />
</div>
</div>
<div class="field">
<label class="field-label" for="f-sample">
${A.t("sources.v4.sample")}
</label>
<textarea id="f-sample" class="textarea mono" rows="3">
</textarea>
</div>
<div id="hook-read" class="source-wrap">
</div>
<p id="f-secret-hint" class="field-hint">
${A.t("sources.v4.hmac")}
</p>
</div>
</div>
</div>

<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${A.t("res.sources.group_payload")}</span><span class="src-group-hint">${A.t("res.sources.group_payload_hint")}</span></div>
<div id="f-payload-wrap">
<div class="field">
<label class="field-label" for="f-payload">
${A.t("sources.v4.payload")}
</label>
<textarea id="f-payload" class="textarea mono" rows="3">
</textarea>
</div>
</div>
<div class="field">
<label class="field-label" for="f-payload-schema">
${A.t("sources.v4.schema")}
</label>
<textarea id="f-payload-schema" class="textarea mono" rows="3">
</textarea>
<p class="field-hint">
${A.t("sources.v4.schema_hint")}
</p>
</div>
</div>

<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${A.t("res.sources.group_targets")}</span><span class="src-group-hint">${A.t("res.sources.group_targets_hint")}</span></div>
<div class="field">
<div id="f-targets" class="source-form">
</div>
<button id="add-target" type="button" class="btn btn-ghost">
${A.t("sources.v4.add_target")}
</button>
<datalist id="source-capabilities">
</datalist>
<div id="caps-notice" class="field-hint" hidden></div>
<p class="field-hint">
${A.t("sources.v4.params_hint")}
</p>
</div>
</div>

<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${A.t("res.sources.group_other")}</span><span class="src-group-hint">${A.t("res.sources.group_other_hint")}</span></div>
<label class="field-label">
<input id="f-enabled" type="checkbox" /> ${A.t("sources.v4.enabled")}
</label>
<div class="field">
<label class="field-label" for="dry-payload">
${A.t("sources.v4.override")}
</label>
<textarea id="dry-payload" class="textarea mono" rows="3">
</textarea>
<p class="field-hint">
${A.t("sources.v4.omitted")}
</p>
</div>
<div>
<div class="field-label">
${A.t("sources.v4.suggestions")}
</div>
<p id="avail-src" class="field-hint">
</p>
<div id="events-notice" class="field-hint" hidden></div>
<div id="avail-vars-body" class="source-hints">
</div>
</div>
<div id="form-result" aria-live="polite" class="source-wrap">
</div>
<button id="reload-draft" class="btn btn-ghost hidden" type="button">
${A.t("sources.v4.reload_draft")}
</button>
</div>

</div>
</div>
<div id="src-done" class="modal-body hidden">
<div class="src-group">
<div class="src-group-head"><span class="src-group-title">${A.t("sources.v4.done_title")}</span><span class="src-group-hint">${A.t("sources.v4.done_lead")}</span></div>
<div id="src-done-steps" class="src-group">
</div>
<p id="src-done-wait" class="source-status" aria-live="polite">
</p>
<p id="src-done-hint" class="field-hint hidden">
</p>
<div class="source-hints">
<button id="src-done-run" class="btn btn-primary hidden" type="button">
${A.t("sources.v4.fire")}
</button>
<a id="src-done-view" class="btn btn-ghost hidden">
${A.t("sources.v4.view")}
</a>
</div>
</div>
</div>
<div class="modal-foot">
<button id="modal-cancel" class="btn btn-ghost" type="button">
${A.t("res.common.cancel")}
</button>
<button id="btn-dry" class="btn btn-ghost">
${A.t("sources.v4.draft_dry")}
</button>
<button id="modal-save" class="btn">
${A.t("sources.v4.save")}
</button>
<button id="src-done-later" class="btn btn-ghost hidden" type="button">
${A.t("sources.v4.done_later")}
</button>
<button id="src-done-close" class="btn hidden" type="button">
${A.t("sources.v4.done_finish")}
</button>
</div>
</div>
</div>`;

  const CTX = { onSaved: null, onClose: null, onRun: null, namespace: "" };
  let DOM = null;
  let EDITING = null;
  let LAST_SAVED = null;
  let EVENTS = [];
  let CAPS = [];
  let CAPS_ERR = null;
  let CAPS_TRUNCATED = false;
  const LIST_LIMIT = 500;
  let editorSeq = 0;
  /* 读投影里没有 headers/secretRef/allowInsecure ⇒ 打开时另读原始 config 当基底；读不到就置 POLLERR。 */
  let POLLCFG = null;
  let POLLERR = null;
  let KIND = null;
  let GUARD = null;
  let SENDER_AT_OPEN = "github";
  let ENVELOPE_AT_OPEN = false;
  let GH_TYPES_DIRTY = false;
  const POLL_HEADER_MAX = 10;
  const POLL_TIMEOUT_DEFAULT = 10000;
  const POLL_MAXITEMS_DEFAULT = 100;
  const FORM_OWNS = { /* 表单 own 的 config 键（每 kind 一张）：不在表里的键**没有控件**，保存时从存储值原样带走（见 configBase，#568） */
    cron: ["expr", "tz", "payload", "payloadSchema"],
    webhook: ["token", "secret", "sample", "payloadSchema"],
    manual: ["payload", "payloadSchema"],
    poll: ["url", "headers", "secretRef", "secret", "schedule", "timeoutMs", "maxItems", "envelope", "payload", "payloadSchema"],
  };
  const ORIG_TARGETS = new WeakMap(); /* 行 → 存储的 target：表单行只有 capability + params 两个控件，match / outcomes 保存时以原对象为底带上（#568） */
  const GH_EVENTS = [
    ["pull_request.opened", "gh_ev_opened"],
    ["pull_request.synchronize", "gh_ev_synchronize"],
    ["pull_request.reopened", "gh_ev_reopened"],
    ["pull_request.closed", "gh_ev_closed"],
  ];
  const GH_DEFAULT_TYPES = ["pull_request.opened", "pull_request.synchronize", "pull_request.reopened"];
  const GITHUB_ENVELOPE = {
    type: { header: "x-github-event", joinFrom: "$.action" },
    deliveryId: { header: "x-github-delivery" },
    payload: { whole: true },
  };
  const GITHUB_SIGNATURE = { scheme: "github-sha256" };
  const GH_SAMPLE = {
    action: "opened",
    number: 12,
    pull_request: {
      number: 12,
      title: "Add health endpoint",
      html_url: "https://github.com/acme/api/pull/12",
      user: { login: "octocat" },
      head: { ref: "feature/health" },
      base: { ref: "main" },
    },
    repository: { full_name: "acme/api", name: "api", owner: { login: "acme" } },
    sender: { login: "octocat" },
  };
  const PING_LIMIT_MS = 600000;

  /* 当前命名空间：调用方给的资源 ns 优先（详情页深链的权威来源），否则才用持久化 scope。 */
  function nsNow() {
    const own = typeof CTX.namespace === "string" ? CTX.namespace.trim() : "";
    if (own) return own;
    const scoped = A.readScope().namespace;
    return typeof scoped === "string" ? scoped.trim() : "";
  }
  function nsBase(plural) {
    return "/v1/namespaces/" + encodeURIComponent(nsNow()) + "/" + plural;
  }
  /* 编辑器自己的请求：路径用 nsNow()，不靠全局 nsPath（详情页可能 scope≠资源 ns）。 */
  const request = (name, body, suffix = "", method = "POST") => {
    const base = nsBase("sources");
    const url = (name ? base + "/" + encodeURIComponent(name) : base) + suffix;
    const opts = { method };
    if (body !== null && body !== undefined) opts.body = JSON.stringify(body);
    return A.api(url, opts);
  };
  async function loadCaps() {
    try {
      const doc = await A.api(nsBase("capabilities") + "?limit=" + LIST_LIMIT);
      CAPS = A.itemsOf(doc);
      CAPS_ERR = null;
      CAPS_TRUNCATED = CAPS.length >= LIST_LIMIT;
    } catch (e) {
      CAPS = [];
      CAPS_TRUNCATED = false;
      CAPS_ERR = e;
    }
    return CAPS;
  }
  async function loadEvents() {
    try {
      const doc = await A.api(nsBase("events") + "?limit=" + LIST_LIMIT);
      const items = A.itemsOf(doc);
      return { items, truncated: items.length >= LIST_LIMIT, error: null };
    } catch (e) {
      return { items: [], truncated: false, error: e };
    }
  }

const json = (box, optional=false) => {
  const raw=box.value.trim();
  if(!raw)return optional ? undefined : {
  };
  const value=A.parseJSON(raw,box.id);
  if(!value||typeof value!=="object"||Array.isArray(value))throw new Error(t("object_required"));
  return value;
};

const CAUSE_FIELDS={
  name:"f-name",
  displayName:"f-display",
  kind:"f-kind",
  "config.url":"f-poll-url",
  "config.schedule":"f-expr",
  "config.schedule.expr":"f-expr",
  "config.schedule.tz":"f-tz",
  "config.timeoutMs":"f-poll-timeout",
  "config.maxItems":"f-poll-maxitems",
  "config.headers":"f-poll-headers",
  "config.secretRef":"f-poll-cred-name",
  "config.secret":"f-poll-secret",
  "config.envelope":"f-env-items",
  "config.payload":"f-payload",
  "config.payloadSchema":"f-payload-schema",
  "config.expr":"f-expr",
  "config.tz":"f-tz",
  targets:"f-targets",
};
function causeFields(kind){
  if(kind!=="webhook")return CAUSE_FIELDS;
  return Object.assign({
  },CAUSE_FIELDS,{
  "config.envelope":"f-envelope-json","config.signature":"f-signature-json"
  });
}
function serverFieldError(kind,err){
  if(kind!=="webhook")return "";
  const message=err&&typeof err.message==="string" ? err.message.trim() : "";
  const hit=/\bconfig\.(envelope|signature)\b/.exec(message);
  return hit ? (hit[1]==="envelope" ? "f-envelope-json" : "f-signature-json") : "";
}
function error(box, err, action){
  const kind=$("f-kind").value;
  const map=causeFields(kind);
  const res=A.applyCauses($("src-modal-body"),err,map);
  for(const hit of res.fields||[]){
    const details=hit.control&&hit.control.closest ? hit.control.closest("details") : null;
    if(details)details.open=true;
  }
  const field=res.causes.length ? "" : serverFieldError(kind,err);
  if(field){
    flagField(field,err.message);
    const p=el("p","source-error",err.message);
    if(A.errorFacts){
      const facts=A.errorFacts(err);
      if(facts.copy)p.title=facts.copy;
    }
    box.replaceChildren(p);
    return;
  }
  if(res.causes.length){
    box.replaceChildren(A.causeReport(err,res,{action}));
    return;
  }
  const facts=A.errorFacts(err), p=el("p","source-error",A.errorLine(err));
  if(facts.copy)p.title=facts.copy;
  box.replaceChildren(p);
}

function preview(box,res,note){
  box.replaceChildren(el("h4","card-title",t("preview")));
  if(note)box.append(el("p","field-hint",note));
  if(!res.targets.length)box.append(el("p","card-sub",t("no_target")));
  const shown=new Set();
  for(const row of res.targets){
    const p=el("div","source-target");
    p.append(el("strong","source-wrap",row.capability+(row.version ? "@"+row.version : "")+" · "+row.state),el("pre","source-json mono",JSON.stringify(row.params,null,2)));
    if(row.reason)p.append(el("p","source-error",row.reason+": "+row.detail));
    shown.add([row.capability,row.reason,row.detail].join("\u0000"));
    box.append(p);
  }for(const row of res.pruned){
    if(shown.has([row.capability,row.reason,row.detail].join("\u0000")))continue;
    box.append(el("p","source-error",[row.capability,row.reason,row.detail].filter(Boolean).join(" · ")));
  }
}
function targetRow(target={
  capability:"",params:{
  }
}){
  const row=el("div","source-target");
  const label=el("label","field-label",t("capability"));
  const cap=el("input","input");
  cap.setAttribute("aria-label",t("capability"));
  cap.setAttribute("list","source-capabilities");
  cap.value=target.capability;
  label.append(cap);
  const paramLabel=el("label","field-label",t("params"));
  const params=el("textarea","textarea mono source-params");
  params.setAttribute("aria-label",t("params"));
  params.value=JSON.stringify(target.params||{
  },null,2);
  paramLabel.append(params);
  row.append(label,paramLabel,action("remove_target",()=>row.remove()));
  const kept=[...(target.match ? ["match"] : []),...(target.outcomes ? ["outcomes"] : [])]; /* 这一行还有表单不认识的条件：说出来，否则用户以为「表单里没有 = 没配」 */
  if(kept.length)row.append(el("p","field-hint",t("kept_target", { keys: kept.join(" · ") })));
  ORIG_TARGETS.set(row,target);
  return row;
}

  /* ---------- 打开 / 关闭 ---------- */
async function openEditor(src){
  const seq=++editorSeq;
  EDITING=src;
  EVENTS=[];
  const m=src ? A.model.source(src) : null;
  const cfg=m?.config||{
  };
  const rawCfg=src&&src.spec&&src.spec.config&&typeof src.spec.config==="object"&&!Array.isArray(src.spec.config) ? src.spec.config : {
  };
  $("modal-title").textContent=t(src?"edit":"new");
  $("f-name").value=m?.name||"";
  $("f-name").disabled=!!src;
  $("f-display").value=m?.displayName||"";
  $("f-kind").value=m?.kind||"manual";
  $("f-kind").disabled=!!src;
  $("f-enabled").checked=m ? m.enabled : true;
  $("f-expr").value=cfg.expr||"0 3 * * *";
  $("f-tz").value=cfg.tz||"Local";
  for(const [id,value] of [["f-payload",cfg.payload],["f-sample",cfg.sample],["f-payload-schema",cfg.payloadSchema]])$(id).value=value ? JSON.stringify(value,null,2) : "";
  $("f-token").value="";
  $("f-secret").value="";
  $("dry-payload").value="";
  $("f-secret").type="password";
  renderGithubEvents(targetEventTypes(m?.targets));
  SENDER_AT_OPEN=senderOf(m?.kind==="webhook" ? rawCfg : null,!!m);
  ENVELOPE_AT_OPEN=!!(m?.kind==="webhook"&&(rawCfg.envelope||rawCfg.signature));
  GH_TYPES_DIRTY=false;
  $("f-envelope-json").value=rawCfg.envelope ? JSON.stringify(rawCfg.envelope,null,2) : "";
  $("f-signature-json").value=rawCfg.signature ? JSON.stringify(rawCfg.signature,null,2) : "";
  flagField("f-envelope-json","");
  flagField("f-signature-json","");
  $("f-envelope-details").open=false;
  setSender(SENDER_AT_OPEN);
  resetDoneView();
  KIND=null;
  POLLCFG=null;
  POLLERR=null;
  resetPollForm();
  /* #637：清理必须先于读取 —— 原来清在读取之后，读取失败写进去的提示正好被它擦掉。 */
  $("form-result").replaceChildren();
  if(m?.kind==="poll"){
    try{
      const doc=await request(m.name,null,"","GET");
      if(seq!==editorSeq)return;
      POLLCFG=(doc.spec||{
      }).config||{
      };
      fillPollForm(POLLCFG);
    }catch(err){
      if(seq!==editorSeq)return;
      pollLoadFailed(err);
    }
  }
  $("f-targets").replaceChildren(...(m?.targets||[]).map(targetRow));
  renderCaps();
  $("reload-draft").classList.add("hidden");
  $("hook-read").replaceChildren();
  if(cfg.hookUrl)$("hook-read").append(el("code","source-wrap",cfg.hookUrl),el("p","source-status",cfg.secretSet?A.t("source_detail.secret_set_yes","HMAC 签名已设置（只写不读）"):A.t("source_detail.secret_set_no","没有 HMAC 签名")));
  syncKind();
  syncKept();
  syncEditorLocks();
  A.openModal($("src-modal"));
  if(POLLERR)scrollToResult(); // 打开之前滚是空操作（弹层还 hidden），所以补在 openModal 之后
  syncScrollHint();
  suggest();
  if(GUARD)GUARD.markClean();
  try{
    const events = await loadEvents();
    if(seq!==editorSeq)return;
    const eventsNotice=$("events-notice");
    if(events.error){
      eventsNotice.hidden=false;
      eventsNotice.replaceChildren(A.auxFailNode(events.error, () => openEditor(EDITING)));
      return;
    }
    EVENTS=events.items.filter(e=>e.spec.involvedObject?.name===m?.name && e.spec.reason==="Ingested").sort((a,b)=>b.metadata.creationTimestamp.localeCompare(a.metadata.creationTimestamp));
    eventsNotice.hidden=!events.truncated;
    eventsNotice.replaceChildren(...(events.truncated?[A.truncatedNode(LIST_LIMIT)]:[]));
    suggest();
  }catch(err){
    const eventsNotice=$("events-notice");
    eventsNotice.hidden=false;
    eventsNotice.replaceChildren(A.auxFailNode(err, () => openEditor(EDITING)));
  }
}

function renderCaps(){
  $("source-capabilities").replaceChildren(...CAPS.map(cap=>{
    const opt=el("option");opt.value=cap.metadata.name;return opt;
  }));
  const box=$("caps-notice");
  if(!box)return;
  if(CAPS_ERR){
    box.hidden=false;
    box.replaceChildren(A.auxFailNode(CAPS_ERR, () => { loadCaps().then(renderCaps); }));
    return;
  }
  if(CAPS_TRUNCATED){
    box.hidden=false;
    box.replaceChildren(A.truncatedNode(LIST_LIMIT));
    return;
  }
  box.hidden=true;
  box.replaceChildren();
}

function syncKind(){
  const kind=$("f-kind").value;
  const prev=KIND;
  KIND=kind;
  /* poll 的排期与 cron 是同一套输入（同一个 #f-expr/#f-tz/#cron-presets），只是标签换成「排期」。 */
  $("f-cron-wrap").classList.toggle("hidden",kind!=="cron"&&kind!=="poll");
  $("f-expr-label").textContent=kind==="poll" ? A.t("source_detail.poll_schedule") : t("expr");
  $("f-poll-wrap").classList.toggle("hidden",kind!=="poll");
  $("f-hook-wrap").classList.toggle("hidden",kind!=="webhook");
  $("f-payload-wrap").classList.toggle("hidden",kind==="webhook");
  syncSender();
  if(prev&&prev!==kind)clearKindFields(prev);
  suggest();
}
/* 新建时切 kind：另一类的字段必须当场清掉，不能只在提交时忽略（否则草稿里还留着 webhook 的 token）。 */
function senderNow(){
  const box=$("f-sender");
  if(!box)return "github";
  const picked=[...box.querySelectorAll("input")].find(input=>input.checked);
  return picked ? picked.value : "github";
}
function senderOf(cfg,editing){
  const ref=cfg&&typeof cfg==="object" ? cfg : {
  };
  const scheme=ref.signature&&ref.signature.scheme;
  const header=ref.envelope&&ref.envelope.type&&ref.envelope.type.header;
  if(scheme==="github-sha256"||String(header||"").toLowerCase()==="x-github-event")return "github";
  if(ref.envelope&&Object.keys(ref.envelope).length)return "custom";
  return editing ? "custom" : "github";
}
function advancedVisible(sender,senderAtOpen,hasEnvelope){
  return sender==="custom"&&senderAtOpen==="custom"&&!!hasEnvelope;
}
function applyCustomEnvelope(cfg,opts){
  const o=opts||{
  };
  if(o.keepStored){
    setOrDrop(cfg,"envelope",o.envelope);
    setOrDrop(cfg,"signature",o.signature);
  }else{
    delete cfg.envelope;
    delete cfg.signature;
  }
  return cfg;
}
function credentialsHintKeys(editing,sender,secretSet){
  const custom=sender!=="github";
  return {
    credentials:editing ? "blank_credentials" : custom ? "new_credentials_custom" : "new_credentials_github",
    secret:custom ? ["hmac"] : secretSet ? ["gh_secret_hint","gh_secret_keep"] : ["gh_secret_hint","gh_secret_required"],
    token:editing ? null : "token_new_hint",
  };
}
function syncSender(){
  if(!$("f-sender"))return;
  const sender=senderNow();
  $("f-gh-wrap").classList.toggle("hidden",sender!=="github");
  $("f-custom-wrap").classList.toggle("hidden",sender!=="custom");
  $("f-envelope-advanced").classList.toggle("hidden",!advancedVisible(sender,SENDER_AT_OPEN,ENVELOPE_AT_OPEN));
  syncCredentialsHint(sender);
  syncGithubTypesHint();
  syncKept();
}
function syncCredentialsHint(sender){
  const keys=credentialsHintKeys(!!EDITING,sender,!!EDITING?.spec?.config?.secretSet);
  $("f-cred-hint").textContent=t(keys.credentials);
  $("f-secret-hint").textContent=keys.secret.map(key=>t(key)).join(" ");
  $("f-token-hint").textContent=keys.token ? t(keys.token) : "";
  $("f-token-hint").classList.toggle("hidden",!keys.token);
}
function setSender(value){
  for(const input of $("f-sender").querySelectorAll("input"))input.checked=input.value===value;
  syncSender();
}
function renderGithubEvents(selected){
  const box=$("f-gh-events");
  if(!box)return;
  const known=new Set(GH_EVENTS.map(row=>row[0]));
  const extra=(selected||[]).filter(type=>!known.has(type));
  const rows=[...GH_EVENTS.map(([type,key])=>[type,t(key)]),...extra.map(type=>[type,type])];
  const checked=selected&&selected.length ? selected : GH_DEFAULT_TYPES;
  box.replaceChildren(...rows.map(([type,label])=>{
    const wrap=el("label","field-label");
    const input=el("input");
    input.type="checkbox";
    input.value=type;
    input.checked=checked.includes(type);
    wrap.append(input," ",label);
    return wrap;
  }));
}
function checkedTypes(){
  const box=$("f-gh-events");
  if(!box)return [];
  return [...box.querySelectorAll("input")].filter(input=>input.checked).map(input=>input.value);
}
function targetEventTypes(targets){
  const out=[];
  for(const target of targets||[]){
    const types=target&&target.match&&Array.isArray(target.match.types) ? target.match.types : [];
    for(const type of types)if(!out.includes(type))out.push(type);
  }
  return out;
}
function withMatchTypes(targets,types){
  for(const target of targets){
    const match=Object.assign({
    },target.match||{
    });
    if(types.length)match.types=types.slice();
    else delete match.types;
    if(Object.keys(match).length)target.match=match;
    else delete target.match;
  }
  return targets;
}
function typesDiffer(targets){
  const seen=new Set();
  for(const target of targets||[]){
    const types=target&&target.match&&Array.isArray(target.match.types) ? target.match.types : [];
    seen.add(types.map(String).sort().join("\u0000"));
    if(seen.size>1)return true;
  }
  return false;
}
function syncGithubTypesHint(){
  const box=$("f-gh-types-hint");
  if(!box)return;
  const show=!!EDITING&&senderNow()==="github"&&typesDiffer(EDITING?.spec?.targets);
  box.textContent=show ? t("gh_types_split") : "";
  box.classList.toggle("hidden",!show);
}
/* GitHub 发送方只在新建 / 显式切换时写 envelope / signature / 事件清单：编辑已有源一律以存储为准，
 * 否则「只改显示名」也会改掉投递语义（#627 BLOCKER-0 / HIGH-3 / MEDIUM-4）。secret 省略 = 保留已有
 * （sourcespec.MergeConfig）：没记下 secret 的用户必须还能改名（#627 BLOCKER-1）。 */
function applyGithubPreset(cfg,targets,opts){
  if(opts.rewrite){
    cfg.envelope=JSON.parse(JSON.stringify(GITHUB_ENVELOPE));
    cfg.signature=JSON.parse(JSON.stringify(GITHUB_SIGNATURE));
  }
  if(!cfg.secret&&!opts.secretSet)throw failField("f-secret",t("gh_secret_required"));
  if(opts.rewrite||opts.typesDirty)withMatchTypes(targets,opts.types);
  return cfg;
}
function randomSecret(){
  const bytes=new Uint8Array(24);
  if(window.crypto&&typeof window.crypto.getRandomValues==="function")window.crypto.getRandomValues(bytes);
  else for(let i=0;i<bytes.length;i++)bytes[i]=Math.floor(Math.random()*256);
  return [...bytes].map(byte=>byte.toString(16).padStart(2,"0")).join("");
}
function absoluteHook(hook){
  const text=String(hook||"");
  return !text||/^https?:\/\//i.test(text) ? text : location.origin+text;
}
function clearKindFields(prev){
  if(prev==="webhook"){
    $("f-token").value="";
    $("f-secret").value="";
    $("f-sample").value="";
    $("f-secret").type="password";
    $("hook-read").replaceChildren();
  }
  if(prev==="poll")resetPollForm();
}
function failField(field,message){
  const err=new Error(message);
  err.field=field;
  return err;
}
function headerRow(key="",value=""){
  const row=el("div","source-target");
  const kLabel=el("label","field-label",t("poll_header_key"));
  const k=el("input","input mono");
  k.value=key;
  kLabel.append(k);
  const vLabel=el("label","field-label",t("poll_header_value"));
  const v=el("input","input mono");
  v.value=value;
  vLabel.append(v);
  row.append(kLabel,vLabel,action("remove_target",()=>{
    row.remove();
    syncHeaderCap();
  }));
  return row;
}
function syncHeaderCap(){
  $("add-poll-header").disabled=$("f-poll-headers").children.length>=POLL_HEADER_MAX;
}
function resetPollForm(){
  A.clearCauses($("src-modal-body"));
  for(const id of ["f-poll-url","f-poll-cred-name","f-poll-cred-header","f-poll-cred-prefix","f-poll-secret","f-env-items","f-env-type","f-env-delivery"])$(id).value="";
  $("f-poll-timeout").value=POLL_TIMEOUT_DEFAULT;
  $("f-poll-maxitems").value=POLL_MAXITEMS_DEFAULT;
  $("f-poll-headers").replaceChildren(headerRow());
  $("f-env-payload-whole").checked=false;
  $("f-env-payload").value="";
  $("f-env-payload").disabled=false;
  flagField("f-poll-url","");
  flagField("f-poll-headers","");
  syncHeaderCap();
}
function fillPollForm(cfg){
  const sched=cfg.schedule||{
  };
  const ref=cfg.secretRef||{
  };
  const env=cfg.envelope||{
  };
  $("f-expr").value=sched.expr||"*/15 * * * *";
  $("f-tz").value=sched.tz||"Local";
  $("f-poll-url").value=cfg.url||"";
  $("f-poll-timeout").value=cfg.timeoutMs==null ? POLL_TIMEOUT_DEFAULT : cfg.timeoutMs;
  $("f-poll-maxitems").value=cfg.maxItems==null ? POLL_MAXITEMS_DEFAULT : cfg.maxItems;
  $("f-poll-cred-name").value=ref.name||"";
  $("f-poll-cred-header").value=ref.header||"";
  $("f-poll-cred-prefix").value=ref.prefix||"";
  const rows=Object.entries(cfg.headers||{
  }).map(([k,v])=>headerRow(k,v));
  $("f-poll-headers").replaceChildren(...(rows.length ? rows : [headerRow()]));
  $("f-env-items").value=env.items||"";
  $("f-env-type").value=(env.type||{
  }).pointer||"";
  $("f-env-delivery").value=(env.deliveryId||{
  }).pointer||"";
  const whole=(env.payload||{
  }).whole===true;
  $("f-env-payload-whole").checked=whole;
  $("f-env-payload").value=whole ? "" : (env.payload||{
  }).pointer||"";
  $("f-env-payload").disabled=whole;
  syncHeaderCap();
}
/* #637：poll 原始 config 没读到 ⇒ 表单只有默认值，存下去就是静默丢配置：弹层照开 + 表单/保存/试运行锁死 + 重试。 */
function pollLoadFailed(err,notify){
  POLLERR=err||new Error(t("poll_load_blocked"));
  const detail=[POLLERR.reason,POLLERR.message].filter(Boolean).join(": ")||String(POLLERR.status||"");
  const msg=t("poll_load_failed", { reason: detail||"?" });
  const box=$("form-result");
  box.replaceChildren(el("p","source-error",msg));
  const retry=el("button","btn btn-ghost btn-sm",t("poll_load_retry"));
  retry.type="button";
  retry.id="poll-reload";
  retry.setAttribute("data-err-action","retry");
  retry.onclick=reloadPollConfig;
  box.append(retry);
  syncEditorLocks();
  // 只写 #form-result 仍然看不见：它在可滚动的 .modal-body 末尾（poll 表单很高）⇒ 按 W2-4 的口径补错误条 + 滚进视口
  if(notify!==false)A.toast(msg,"error");
  scrollToResult();
}
function scrollToResult(){
  const box=$("form-result");
  if(typeof box.scrollIntoView==="function")box.scrollIntoView({
    block:"nearest"
  });
}
const LOCKED=new Set(); // 读不到基底就锁表单：否则先填再重试，fillPollForm 会静默覆盖刚填的（只恢复这里锁过的，别碰自带禁用口径的控件）
function syncEditorLocks(){
  const blocked=!!POLLERR;
  $("modal-save").disabled=blocked;
  $("btn-dry").disabled=blocked;
  for(const node of LOCKED)node.disabled=false;
  LOCKED.clear();
  if(!blocked)return;
  for(const node of $("src-modal-body").querySelectorAll("input,textarea,select,button")){
    if(node.disabled||node.dataset.errAction)continue;
    node.disabled=true;
    LOCKED.add(node);
  }
}
/* 重试：再读一次原始 config。序号 + EDITING 双检 —— 等待期间弹层可能被关掉或换了源。 */
async function reloadPollConfig(){
  const target=EDITING,seq=editorSeq,btn=$("poll-reload");
  if(!target)return;
  if(btn)btn.disabled=true;
  try{
    const doc=await request(target.metadata.name,null,"","GET");
    if(seq!==editorSeq||EDITING!==target)return;
    POLLCFG=(doc.spec||{
    }).config||{
    };
    POLLERR=null;
    syncEditorLocks(); // 先解锁再回填：fillPollForm 自己的禁用口径（whole 载荷）不能被解锁盖掉
    fillPollForm(POLLCFG);
    $("form-result").replaceChildren();
  }catch(err){
    if(seq!==editorSeq||EDITING!==target)return;
    pollLoadFailed(err);
  }
}
function schemaPaths(schema,root="payload"){
  return Object.entries(schema?.properties||{
  }).flatMap(([k,v])=>{
    const p=root+"."+k;return [p,...schemaPaths(v,p),...(v.items ? schemaPaths(v.items,p+".0") : [])];
  });
}
function dataPaths(value,root="payload"){
  if(!value||typeof value!=="object")return [];
  return Object.keys(value).flatMap(k=>{
    const p=root+"."+k;return [p,...dataPaths(value[k],p)];
  });
}
function suggest(){
  try{
    const dry=json($("dry-payload"),true);
    const sample=json($("f-sample"),true);
    const schema=json($("f-payload-schema"),true);
    const payload=json($("f-payload"),true);
    let value,source,paths;
    if(dry){
      value=dry;
      source="suggest_dry";
    }else if(EDITING && EVENTS.length){
      value=EVENTS[0].spec.payload;
      source="suggest_event";
    }else if($("f-kind").value==="webhook" && sample){
      value=sample;
      source="suggest_sample";
    }else if(schema){
      paths=schemaPaths(schema);
      source="suggest_schema";
    }else{
      value=payload||{
      };
      source="suggest_payload";
    }$("avail-src").textContent=t(source);
    const values=["payload",...(paths||dataPaths(value))];
    $("avail-vars-body").replaceChildren(...values.map(p=>{
      const token="$("+p+")";const b=el("button","btn btn-ghost btn-sm mono",token);b.type="button";b.onclick=()=>A.copyText(b,()=>token);return b;
    }));
  }catch(err){
    error($("avail-src"),err);
  }
}
function configBase(){ /* 基底 = 存储的那份 config（同 #540 的 poll，只覆盖表单 own 的键）：拿字面量重建会静默抹掉 webhook 的 envelope / signature / payload 与任意 kind 的 sample（#568） */
  const stored=EDITING?.spec?.config;
  const cfg=stored&&typeof stored==="object"&&!Array.isArray(stored) ? JSON.parse(JSON.stringify(stored)) : {
  };
  delete cfg.hookUrl; /* 读投影不是配置：写进请求体会被服务端当未知字段拒掉（400） */
  delete cfg.secretSet;
  return cfg;
}
function syncKept(){ /* 表单不认识但会被原样保留的 config 键必须说出来：否则用户以为「表单里没有 = 没配」 */
  const stored=EDITING?.spec?.config||{
  };
  const kind=$("f-kind").value;
  const sender=senderNow();
  const advancedOwned=kind==="webhook"&&(sender==="custom"||SENDER_AT_OPEN==="custom");
  const own=[...(FORM_OWNS[kind]||[]),...(advancedOwned ? ["envelope","signature"] : [])];
  const keys=Object.keys(stored).filter(k=>!own.includes(k)&&k!=="hookUrl"&&k!=="secretSet").sort();
  const box=$("f-kept");
  if(!box)return;
  box.textContent=keys.length ? t("kept_config", { keys: keys.join(" · ") }) : "";
  box.classList.toggle("hidden",!keys.length);
}
function advancedJson(id,key){
  const raw=$(id).value.trim();
  if(!raw)return undefined;
  try{
    const value=A.parseJSON(raw,t(key));
    if(!value||typeof value!=="object"||Array.isArray(value))throw new Error(t("object_required"));
    return value;
  }catch(err){
    throw failField(id,err.message);
  }
}
function writeSource(){
  const kind=$("f-kind").value;
  const targets=[...$("f-targets").children].map(row=>Object.assign({ /* 以原 target 为底：只覆盖两个控件 own 的键，match / outcomes 原样带走 */
  },ORIG_TARGETS.get(row)||{
  },{
    capability:row.querySelector("input").value.trim(),params:json(row.querySelector("textarea"))
  }));
  const config=kind==="poll" ? pollConfig() : configBase();
  if(kind!=="poll"){
    config.payloadSchema=json($("f-payload-schema"),true)||null;
    if(kind==="cron"){
      config.expr=$("f-expr").value.trim();
      config.tz=$("f-tz").value.trim()||"Local";
    }if(kind==="webhook"){
      config.sample=json($("f-sample"));
      for(const key of ["token","secret"]){
        const value=$("f-"+key).value.trim();
        if(value)config[key]=value;
      }
      const sender=senderNow();
      if(sender==="github")applyGithubPreset(config,targets,{
        rewrite:!EDITING||sender!==SENDER_AT_OPEN,
        secretSet:!!EDITING?.spec?.config?.secretSet,
        types:checkedTypes(),
        typesDirty:GH_TYPES_DIRTY,
      });
      else{
        const keepStored=advancedVisible(sender,SENDER_AT_OPEN,ENVELOPE_AT_OPEN);
        applyCustomEnvelope(config,{
          keepStored,
          envelope:keepStored ? advancedJson("f-envelope-json","advanced_envelope") : undefined,
          signature:keepStored ? advancedJson("f-signature-json","advanced_signature") : undefined,
        });
      }
    }else config.payload=json($("f-payload")); /* cron 与 manual 共用这个 else：cron 的 payload 也是表单控件（#f-payload-wrap 只对 webhook 隐藏），摘掉它 = 在表单里改 cron 的 payload 保存后静默不生效（review r1 BLOCKER） */
  }
  const name=$("f-name").value.trim();
  /* 必填失败必须给出看得见的反馈（字段红框 + 文案 + toast）：只写进 #form-result 在可视区外。 */
  if(!name){
    const err=new Error(t("name_required"));
    err.field="name";
    throw err;
  }
  if(targets.some(x=>!x.capability)){
    const err=new Error(t("capability_required"));
    err.field="targets";
    throw err;
  }
  return {
    apiVersion:"anotify/v1",kind:"Source",metadata:{
      name,namespace:nsNow(),displayName:$("f-display").value.trim()
    },spec:{
      kind,enabled:$("f-enabled").checked,config,targets
    }
  };
}
function setOrDrop(cfg,key,value){
  const empty=value==null||(typeof value==="object"&&!Array.isArray(value)&&!Object.keys(value).length);
  if(empty)delete cfg[key];
  else cfg[key]=value;
}
function intOr(box,dflt){
  const raw=box.value.trim();
  const n=Number(raw);
  return raw!==""&&Number.isFinite(n) ? Math.trunc(n) : dflt;
}
function collectHeaders(){
  const out={
  };
  for(const row of $("f-poll-headers").children){
    const inputs=row.querySelectorAll("input");
    const key=inputs[0].value.trim();
    if(!key)continue;
    if(Object.prototype.hasOwnProperty.call(out,key))throw failField("f-poll-headers",t("poll_header_dup")+": "+key);
    out[key]=inputs[1].value;
  }
  return out;
}
function collectSecretRef(){
  const name=$("f-poll-cred-name").value.trim();
  const header=$("f-poll-cred-header").value.trim();
  const prefix=$("f-poll-cred-prefix").value;
  if(!name&&!header)return null;
  if(!name||!header)throw failField("f-poll-cred-name",t("poll_cred_pair"));
  const ref={
    name,header
  };
  if(prefix!=="")ref.prefix=prefix;
  return ref;
}
function collectEnvelope(){
  const env={
  };
  const items=$("f-env-items").value.trim();
  const type=$("f-env-type").value.trim();
  const delivery=$("f-env-delivery").value.trim();
  const payload=$("f-env-payload").value.trim();
  if(items)env.items=items;
  if(type)env.type={
    pointer:type
  };
  if(delivery)env.deliveryId={
    pointer:delivery
  };
  if($("f-env-payload-whole").checked)env.payload={
    whole:true
  };
  else if(payload)env.payload={
    pointer:payload
  };
  return Object.keys(env).length ? env : null;
}
function pollConfig(){
  /* 编辑已有 poll 源时 config 只以服务器那份为基底、只覆盖表单 own 的键：拿不到基底就只剩读投影，保存会静默抹掉 headers / sample / allowInsecure / secretRef / envelope（#540 / #637）。 */
  if(EDITING && !POLLCFG)throw new Error(t("poll_load_blocked"));
  const cfg=POLLCFG ? JSON.parse(JSON.stringify(POLLCFG)) : {
  };
  const url=$("f-poll-url").value.trim();
  if(!url)throw failField("f-poll-url",t("poll_url_required"));
  cfg.url=url;
  cfg.schedule={
    expr:$("f-expr").value.trim(),tz:$("f-tz").value.trim()||"Local"
  };
  cfg.timeoutMs=intOr($("f-poll-timeout"),POLL_TIMEOUT_DEFAULT);
  cfg.maxItems=intOr($("f-poll-maxitems"),POLL_MAXITEMS_DEFAULT);
  setOrDrop(cfg,"headers",collectHeaders());
  setOrDrop(cfg,"secretRef",collectSecretRef());
  setOrDrop(cfg,"envelope",collectEnvelope());
  setOrDrop(cfg,"payload",json($("f-payload"),true));
  setOrDrop(cfg,"payloadSchema",json($("f-payload-schema"),true));
  const secret=$("f-poll-secret").value;
  if(secret!=="")cfg.secret=secret;
  else delete cfg.secret;
  return cfg;
}
function flagField(id,message){
  const input=$(id),box=$(id+"-error");
  if(!input)return;
  input.classList.toggle("is-invalid",!!message);
  /* aria-invalid 与动态 cause hint 是 applyCauses 的通道，flagField 不清就会与红框脱节。 */
  if(message)input.setAttribute("aria-invalid","true");
  else{
    input.removeAttribute("aria-invalid");
    const stale=document.querySelector('[data-cause-for="'+id+'"]');
    if(stale)stale.remove();
  }
  if(box){
    box.textContent=message||"";
    box.classList.toggle("hidden",!message);
  }
  if(message){
    const details=input.closest ? input.closest("details") : null;
    if(details)details.open=true;
    input.focus();
    if(typeof input.scrollIntoView==="function")input.scrollIntoView({
      block:"center"
    });
  }
}

let PINGSEQ=0,PINGTIMER=null;
function stopPing(){
  PINGSEQ+=1;
  if(PINGTIMER){
    clearTimeout(PINGTIMER);
    PINGTIMER=null;
  }
}
function doneStep(title,body){
  const head=el("div","code-head");
  head.append(el("span",null,title));
  const copy=el("button","copy-btn",t("done_copy"));
  copy.type="button";
  copy.onclick=()=>A.copyText(copy,()=>body);
  head.append(copy);
  const box=el("div","code-block");
  box.append(head,el("pre","code-body mono",body));
  return box;
}
function sourceDetailHref(name,namespace){
  const ns=namespace||CTX.namespace||(A.readScope ? A.readScope().namespace : "");
  const parts=[];
  if(ns)parts.push("namespace="+encodeURIComponent(ns));
  if(name)parts.push("name="+encodeURIComponent(name));
  return "source-detail.html"+(parts.length ? "?"+parts.join("&") : "");
}
function showDone(info){
  $("src-modal-body").classList.add("hidden");
  $("src-done").classList.remove("hidden");
  for(const id of ["modal-cancel","btn-dry","modal-save"])$(id).classList.add("hidden");
  for(const id of ["src-done-later","src-done-close"])$(id).classList.remove("hidden");
  LAST_SAVED=info.resource||null;
  const view=$("src-done-view");
  view.setAttribute("href",sourceDetailHref(info.name,info.namespace));
  view.classList.toggle("hidden",!info.name);
  $("src-done-run").classList.toggle("hidden",!(LAST_SAVED&&typeof CTX.onRun==="function"&&(!LAST_SAVED.spec||LAST_SAVED.spec.enabled!==false)));
  $("src-done-steps").replaceChildren(
    el("p","field-hint",t("done_steps")),
    doneStep(t("done_payload_url"),info.hookUrl),
    doneStep(t("done_content_type"),"application/json"),
    doneStep(t("done_secret"),info.secret||"—"),
    doneStep(t("done_events"),info.types.join("\n")||t("done_events_all")));
  $("src-done-hint").textContent=t("done_retry_hint");
  $("src-done-hint").classList.add("hidden");
  $("src-done-wait").textContent=t("done_wait");
  if(typeof $("src-done").scrollIntoView==="function")$("src-done").scrollIntoView({
    block:"nearest"
  });
  watchPing(info.name,info.watermark);
}
function resetDoneView(){
  stopPing();
  LAST_SAVED=null;
  $("src-done").classList.add("hidden");
  $("src-modal-body").classList.remove("hidden");
  for(const id of ["src-done-later","src-done-close","src-done-run","src-done-view"])$(id).classList.add("hidden");
  for(const id of ["modal-cancel","btn-dry","modal-save"])$(id).classList.remove("hidden");
}
function watchPing(name,watermark){
  stopPing();
  const seq=PINGSEQ,started=Date.now();
  const tick=async()=>{
    if(seq!==PINGSEQ)return;
    try{
      const doc=await A.api(nsBase("events")+"?source="+encodeURIComponent(name)+"&limit=5");
      if(seq!==PINGSEQ)return;
      const newest=(A.itemsOf(doc)||[])[0];
      const key=newest&&newest.metadata ? newest.metadata.name : "";
      if(key&&key!==watermark){
        $("src-done-wait").textContent=t("done_ok");
        return;
      }
    }catch(err){
      if(seq!==PINGSEQ)return;
    }
    if(Date.now()-started>=PING_LIMIT_MS){
      $("src-done-wait").textContent=t("done_timeout");
      $("src-done-hint").classList.remove("hidden");
      return;
    }
    PINGTIMER=setTimeout(tick,5000);
  };
  PINGTIMER=setTimeout(tick,4000);
}

    function bindActions() {
  $("modal-save").onclick=async()=>{
    const btn=$("modal-save");
    btn.disabled=true;
    try{
      let body=writeSource();
      const created=!EDITING;
      if(EDITING)body=A.withResourceVersion(body,EDITING.metadata.resourceVersion);
      const saved=await request(EDITING?.metadata.name,body,"",EDITING?"PATCH":"POST");
      const savedCfg=(saved&&saved.spec&&saved.spec.config)||{
      };
      /* 完成页的「Secret 只显示一次」只在新建时是真的：编辑时省略 secret = 保留存储那份（#627 BLOCKER-2）。 */
      const donePage=created&&body.spec.kind==="webhook"&&senderNow()==="github"&&savedCfg.hookUrl;
      await (CTX.onSaved ? CTX.onSaved(saved, { created, done: !!donePage }) : Promise.resolve());
      if(donePage){
        if(GUARD)GUARD.markClean();
        showDone({
          name:body.metadata.name,
          namespace:(saved&&saved.metadata&&saved.metadata.namespace)||body.metadata.namespace,
          hookUrl:absoluteHook(savedCfg.hookUrl),
          secret:body.spec.config.secret||"",
          types:checkedTypes(),
          watermark:EVENTS[0]?.metadata?.name||"",
          resource:saved
        });
        return;
      }
      /* 统一走 closeEditor：清凭据 + EDITING，并通知宿主（详情页据此移除 URL 上的 edit=1）。 */
      closeEditor();
    }catch(err){
      if(POLLERR)pollLoadFailed(POLLERR,false); // 被 pollConfig() 拦下时重试入口必须留在原处（错误条由下面那句 toast 统一给）
      else error($("form-result"),err,"save");
      /* 校验类错误：字段红框 + 立即可见的 toast（W2-4）；带 causes 时 toast 只报条数。 */
      const causes=err.details&&Array.isArray(err.details.causes)?err.details.causes:[];
      if(err.field)flagField(err.field,err.message);
      else if(causes.length)A.toast(A.causeTitle("save",causes.length),"error");
      else if(!serverFieldError($("f-kind").value,err))A.toast(A.errorLine(err),"error");
      if(err.field==="targets")A.toast(err.message,"error");
      if(A.isConflict(err)||err.reason==="resource_version_required"){
        if(!A.isConflict(err))$("form-result").append(el("p","field-hint",t("draft_preserved")));
        $("reload-draft").classList.remove("hidden");
      }
    }finally{
      btn.disabled=false;
      syncEditorLocks();
    }
  };

  $("btn-dry").onclick=async()=>{
    const btn=$("btn-dry");
    btn.disabled=true;
    try{
      /* 未保存源的 dry-run 请求体是 InlinePreviewBody：`source` 是 InlineSourceDraft，metadata
       * 只认 name/displayName（additionalProperties:false），多塞 namespace 会被严格解码拒掉。 */
      const envelope=writeSource();
      const source={
        apiVersion:envelope.apiVersion,
        kind:envelope.kind,
        metadata:{name:envelope.metadata.name,displayName:envelope.metadata.displayName},
        spec:envelope.spec
      };
      const payload=json($("dry-payload"),true);
      const sample=json($("f-sample"),true);
      const useSample=payload===undefined&&!!sample&&!!Object.keys(sample).length;
      const out={
        source
      };
      if(payload!==undefined)out.payload=payload;
      else if(useSample)out.payload=sample;
      if(envelope.spec.kind==="webhook"&&senderNow()==="github")out.type=checkedTypes()[0]||"pull_request.opened";
      const note=[t("draft_label")];
      if(useSample)note.push(t("dry_from_sample"));
      if(out.type)note.push(t("dry_event_type", { type: out.type }));
      preview($("form-result"),await request("dry-run",out),note.join(" · "));
    }catch(err){
      if(POLLERR)pollLoadFailed(POLLERR,false); // 试运行同样过 pollConfig() 闸门：被拦下也要留住重试入口
      else error($("form-result"),err,"preview");
      const causes=err.details&&Array.isArray(err.details.causes)?err.details.causes:[];
      if(causes.length)A.toast(A.causeTitle("preview",causes.length),"error");
      else if(!serverFieldError($("f-kind").value,err))A.toast(A.errorLine(err),"error");
    }finally{
      btn.disabled=false;
      syncEditorLocks();
    }
  };

  $("reload-draft").onclick=async()=>{
    if(!(await A.confirmDanger({
      body:t("reload_confirm")
    })))return;
    try{
      const src=await request(EDITING.metadata.name, null, "", "GET");
      await openEditor(src);
    }catch(err){
      error($("form-result"),err);
    }
  };
  }

  function closeEditor() {
    const done = CTX.onClose;
    CTX.onClose = null;
    CTX.onSaved = null;
    CTX.onRun = null;
    /* 关掉弹层只隐藏 DOM，标记不清就会活到下一次打开，在新表单上报上一轮的错。 */
    A.clearCauses($("src-modal-body"));
    A.closeModal($("src-modal"));
    resetDoneView();
    $("f-token").value="";
    $("f-secret").value="";
    $("f-poll-secret").value="";
    $("f-envelope-json").value="";
    $("f-signature-json").value="";
    flagField("f-envelope-json","");
    flagField("f-signature-json","");
    ENVELOPE_AT_OPEN=false;
    POLLCFG=null;
    POLLERR=null;
    syncEditorLocks();
    flagField("f-name","");
    EDITING=null;
    if (GUARD) GUARD.markClean();
    if (done) {
      try {
        done();
      } catch (e) {
        /* 关闭回调只是让宿主同步自己的 URL/状态，失败不该吃掉关闭动作 */
      }
    }
  }

  /* ---------- 弹层滚动提示 ---------- */
function syncScrollHint(){
  const body=$("src-modal-body");
  if(!body)return;
  const more=body.scrollHeight-body.clientHeight-body.scrollTop>8;
  body.classList.toggle("is-more",more);
}

  function wire() {
    /* Esc：openModal 的默认逃生门只切 class，不跑收尾逻辑（凭据/EDITING 都要清），
       所以拦下 modal:dismiss 交给脏检查（闸门未就绪时退回直接关，别让 Esc 变死键）。 */
    DOM.addEventListener("modal:dismiss", (event) => {
      event.preventDefault();
      if (GUARD) GUARD.requestClose();
      else closeEditor();
    });
    bindActions();
    $("modal-close").onclick = () => (GUARD ? GUARD.requestClose() : closeEditor());
    $("modal-cancel").onclick = () => (GUARD ? GUARD.requestClose() : closeEditor());
    $("f-name").addEventListener("input", () => flagField("f-name", ""));
    $("f-kind").onchange = syncKind;
    $("f-sender").addEventListener("change", syncSender);
    $("f-gh-events").addEventListener("change", () => {
      GH_TYPES_DIRTY = true;
    });
    $("f-gh-sample").onclick = () => {
      $("f-sample").value = JSON.stringify(GH_SAMPLE, null, 2);
      suggest();
    };
    $("f-gh-secret-gen").onclick = () => {
      $("f-secret").value = randomSecret();
      $("f-secret").type = "text";
      flagField("f-secret", "");
    };
    $("f-gh-secret-copy").onclick = () => A.copyText($("f-gh-secret-copy"), () => $("f-secret").value);
    $("src-done-close").onclick = () => closeEditor();
    $("src-done-later").onclick = () => closeEditor();
    $("src-done-view").onclick = () => closeEditor();
    $("src-done-run").onclick = () => {
      const saved = LAST_SAVED;
      const run = CTX.onRun;
      closeEditor();
      if (typeof run === "function" && saved) run(saved);
    };
    $("add-target").onclick = () => $("f-targets").append(targetRow());
    $("add-poll-header").onclick = () => {
      if ($("f-poll-headers").children.length >= POLL_HEADER_MAX) return;
      $("f-poll-headers").append(headerRow());
      flagField("f-poll-headers", "");
      syncHeaderCap();
    };
    $("f-env-payload-whole").onchange = () => {
      const whole = $("f-env-payload-whole").checked;
      if (whole) $("f-env-payload").value = "";
      $("f-env-payload").disabled = whole;
    };
    for (const btn of document.querySelectorAll("#cron-presets [data-cron]")) {
      btn.onclick = () => {
        $("f-expr").value = btn.getAttribute("data-cron");
        $("f-expr").focus();
      };
    }
    for (const id of ["dry-payload", "f-sample", "f-payload-schema", "f-payload"]) $(id).oninput = suggest;
    syncScrollHint();
    const body = $("src-modal-body");
    body.addEventListener("scroll", syncScrollHint, { passive: true });
    window.addEventListener("resize", syncScrollHint);
  }

  function ensureDom() {
    if (DOM) return DOM;
    const host = document.createElement("div");
    host.innerHTML = MARKUP;
    DOM = host.firstElementChild;
    document.body.append(DOM);
    wire();
    GUARD = A.guardDirty(DOM, { onDiscard: closeEditor });
    return DOM;
  }

  async function open(opts) {
    const o = opts || {};
    CTX.onSaved = typeof o.onSaved === "function" ? o.onSaved : null;
    CTX.onClose = typeof o.onClose === "function" ? o.onClose : null;
    CTX.onRun = typeof o.onRun === "function" ? o.onRun : null;
    CTX.namespace = typeof o.namespace === "string" ? o.namespace : "";
    ensureDom();
    if (Array.isArray(o.caps)) { CAPS = o.caps; CAPS_ERR = null; CAPS_TRUNCATED = o.capsTruncated === true; }
    else await loadCaps();
    await openEditor(o.resource || null);
  }
  function close() {
    if (DOM) closeEditor();
  }

  A.sourceEditor = {
    open,
    close,
    preset: {
      senderOf,
      eventTypes: targetEventTypes,
      typesDiffer,
      withMatchTypes,
      applyGithubPreset,
      applyCustomEnvelope,
      advancedVisible,
      credentialsHintKeys,
      envelope: GITHUB_ENVELOPE,
      signature: GITHUB_SIGNATURE,
      defaultTypes: GH_DEFAULT_TYPES,
    },
  };
})();
