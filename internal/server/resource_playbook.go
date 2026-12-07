package server

// Playbook 资源域（v4 HTTP 资源层，contract.md D2 / WIRE-HANDOFF.md W3）。三条语义边界：
// 1. **包是清单 + 回执，不是所有权**（playbook.md §7）：DELETE 只删清单行，已装出去的能力 / 源一行不动，响应必须告诉用户留下了什么（kept / values）。
// 2. **默认是摘要**（W3）：包体是 `{相对路径: 正文}` 的整份 map，只有 `?includeBody=true` 才回 `spec.files`；默认摘要**不能**当完整 PUT 模板。
// 3. **安装不部署，冲突 0 写**：有冲突时整包一行不写并回 400 `playbook_conflict`（details 带矩阵明细）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/playbook"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// kindPlaybook 是资源 kind（与包内 `kind: Playbook` 同字面，便于 e2e 断言）。
const kindPlaybook = "Playbook"

// playbookAPI 是 Playbook 资源域的 handler 集合。
// 只持有 serverDeps：作用域 / 授权走 namespace_scope.go，错误映射走 api_status.go， CAS 令牌走 api_cas.go —— 三件共享判据都不在这里再抄一份。
type playbookAPI struct{ d *serverDeps }

// newPlaybookAPI 构造 Playbook 资源域。
func newPlaybookAPI(d *serverDeps) *playbookAPI { return &playbookAPI{d: d} }

// register 注册全部 Playbook 路由（全部 session 包裹，未登录直 401）。
// 方法不匹配**不**兜底方法分派：只挂带方法的 pattern，其余交给末尾的静态兜底（404/503 而不是 405），
// 见 resource_capability.go 的 register() 注释（同仓同结论只在那一处解释）。
func (a *playbookAPI) register(mux *http.ServeMux) {
	const base = "/v1/namespaces/{ns}/playbooks"
	routes := []struct {
		pattern string
		h       http.HandlerFunc
	}{
		{"GET " + base, a.list},
		{"POST " + base, a.create},
		{"GET " + base + "/{slug}", a.get},
		{"PUT " + base + "/{slug}", a.replace},
		{"DELETE " + base + "/{slug}", a.delete},
		{"POST " + base + "/{slug}/render", a.render},
		{"POST " + base + "/{slug}/install", a.install},
		{"GET " + base + "/{slug}/versions", a.listVersions},
		{"DELETE " + base + "/{slug}/releases/{release}", a.uninstallRelease},
		{"GET " + base + "/{slug}/releases/{release}", a.getRelease},
		{"POST " + base + "/{slug}/releases/{release}/restore", a.restore},
		{"GET " + base + "/{slug}/releases/{release}/yaml", a.releaseYAML},
		{"GET " + base + "/{slug}/installs", a.listInstalls},
		{"GET " + base + "/{slug}/installs/{installId}", a.getInstall},
	}
	for _, rt := range routes {
		mux.Handle(rt.pattern, noStore(a.d.session(rt.h)))
	}
}

// ---------- 读端点 ----------

// list 处理 GET …/playbooks：命名空间内的包清单（摘要投影；`limit`/`continue` keyset 分页）。
func (a *playbookAPI) list(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r, "limit", "continue", "includeBody"); err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	limit, err := pageLimit(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	binding := "playbooks|" + ns
	afterAt, afterID, err := pageAfterTimeID(r, binding)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	rows, err := a.d.DB.ListPlaybooksPage(r.Context(), ns, afterAt, afterID, limit+1)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	rows, cont := pageCut(rows, limit, binding, func(row *store.PlaybookRow) []string {
		return []string{pageKeyInt64(row.CreatedAt), row.ID}
	})
	includeBody := includeBodyQuery(r)
	installs := make([]*store.PlaybookInstallList, len(rows))
	groups := make([][]store.PlaybookInstallGroup, len(rows))
	for i, row := range rows {
		list, err := a.d.DB.ListPlaybookInstalls(r.Context(), ns, row.ID)
		if err != nil {
			writePlaybookAPIError(w, err)
			return
		}
		installs[i] = list
		if list != nil {
			groups[i] = list.Installs
		}
	}
	members := a.memberFactsDegraded(r.Context(), ns, groups)
	items := make([]apiEnvelope, 0, len(rows))
	for i, row := range rows {
		st, err := a.statusForWith(r.Context(), ns, row, installs[i], members.caps, members.rows[i])
		if err != nil {
			writePlaybookAPIError(w, err)
			return
		}
		items = append(items, a.envelopeWithStatus(r.Context(), ns, row, includeBody, st))
	}
	// 空列表是 []（writeList 收口 nil → []）；列表 kind 沿 api-conventions §3.3 的 `<Kind>List` 约定（同 `CapabilityList` / `EventList`）。
	writeList(w, http.StatusOK, kindPlaybook+"List", listMeta{Continue: cont}, items)
}

// get 处理 GET …/playbooks/{slug}：默认摘要，`?includeBody=true` 回整份包体。
func (a *playbookAPI) get(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	row, err := a.row(r, ns)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	env, err := a.envelope(r.Context(), ns, row, includeBodyQuery(r))
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

// includeParamUninstalled 是 `include` 的唯一合法值（#553）：其它值一律 400 value_invalid，
// 与 `as` 同口径（不做大小写模糊匹配 —— 猜错参数名比报错更难查）。includeUninstalledQuery 读它。
const includeParamUninstalled = "uninstalled"

func includeUninstalledQuery(r *http.Request) (bool, error) {
	switch strings.TrimSpace(r.URL.Query().Get("include")) {
	case "":
		return false, nil
	case includeParamUninstalled:
		return true, nil
	}
	return false, errStatus(http.StatusBadRequest, reasonValueInvalid, "include must be uninstalled")
}

// listInstalls 处理 GET …/playbooks/{slug}/installs：按 valuesDigest 折叠的实例清单（§4.10）。
// 响应是读模型（total / installs），不是资源列表：一个折叠组不是可寻址对象。
func (a *playbookAPI) listInstalls(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r, "include"); err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	row, err := a.row(r, ns)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	// include=uninstalled 连带已卸载的实例（#553）；缺省只列生效中的（逐字节不变）。
	withGone, err := includeUninstalledQuery(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	listFn := a.d.DB.ListPlaybookInstalls
	if withGone {
		listFn = a.d.DB.ListPlaybookInstallsWithUninstalled
	}
	list, err := listFn(r.Context(), ns, row.ID)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if list == nil {
		list = &store.PlaybookInstallList{Installs: []store.PlaybookInstallGroup{}}
	}
	if list.Installs == nil {
		list.Installs = []store.PlaybookInstallGroup{}
	}
	writeJSON(w, http.StatusOK, list)
}

// listVersions 处理 GET …/playbooks/{slug}/versions：版本历史读模型（#511）—— 只回身份与摘要，
// 不回包体原文；当前版本的真身始终是 `playbooks.files`（本读模型不 join 它）。
func (a *playbookAPI) listVersions(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r); err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	row, err := a.row(r, ns)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	list, err := a.d.DB.ListPlaybookVersions(r.Context(), ns, row.ID, row.Version)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if list == nil {
		list = &store.PlaybookVersionList{Versions: []store.PlaybookVersionEntry{}}
	}
	if list.Versions == nil {
		list.Versions = []store.PlaybookVersionEntry{}
	}
	writeJSON(w, http.StatusOK, list)
}

// getInstall 处理 GET …/playbooks/{slug}/installs/{installId}：单次回执（§4.5）。
// 不要求当前清单存在：回执里的 slug / 包 id 是快照，删包之后仍可按旧 slug 直达（D21）。
func (a *playbookAPI) getInstall(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	installID := strings.TrimSpace(r.PathValue("installId"))
	if slug == "" || installID == "" {
		writePlaybookAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "playbook slug and installId are required"))
		return
	}
	rcpt, err := a.d.DB.GetPlaybookInstall(r.Context(), ns, slug, installID)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	// InstallReceipt 是动作文档（W3 明确例外），不套四键信封。
	writeJSON(w, http.StatusOK, rcpt)
}

// ---------- 写端点 ----------

// create 处理 POST …/playbooks：只落一行清单（不安装）。
// 同 slug 已存在 → store.ErrSlugTaken → 409 slug_taken（api_status.go 已注册）。
func (a *playbookAPI) create(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	var spec playbookWriteSpec
	meta, err := decodeWriteEnvelope(r, kindPlaybook, &spec, "version")
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if err := checkMetaNamespace(meta, r.PathValue("ns")); err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	slug, err := requireMetaName(meta)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	files, source, err := spec.packageBody()
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	row, err := a.d.DB.CreatePlaybookAs(r.Context(), ns, slug, files, source, auth.UserIDFromContext(r.Context()))
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	env, err := a.envelope(r.Context(), ns, row, includeBodyQuery(r))
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusCreated, env)
}

// replace 处理 PUT …/playbooks/{slug}：整体替换包体（CAS 令牌只在 body metadata.resourceVersion）。
// **只换模板**：已装的能力 / 源一行不动，要等下一次 install 才变（§5 / §10）。
func (a *playbookAPI) replace(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		writePlaybookAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "playbook slug is required"))
		return
	}
	var spec playbookWriteSpec
	// resourceVersion 只在 PUT/PATCH 的 body 里；POST 创建不带 CAS，所以 create 不解这个键。
	meta, err := decodeWriteEnvelope(r, kindPlaybook, &spec, "version", "resourceVersion")
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	// namespace 由路径给出（写请求的 metadata 白名单不含它）；这里仍走共享校验，一旦骨架允许 metadata.namespace，冲突会就地报 namespace_mismatch 而不是被忽略。
	if err := checkMetaNamespace(meta, r.PathValue("ns")); err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if meta.Name != "" && meta.Name != slug {
		// 路径就是寻址（slug 不可变）：body 说另一个名字时若照写，GET 会读到自称别的包。
		writePlaybookAPIError(w, errStatus(http.StatusBadRequest, reasonNameImmutable,
			"metadata.name (slug) is immutable: "+slug))
		return
	}
	files, source, err := spec.packageBody()
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	rv, err := casTokenFromMeta(meta)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	row, err := a.d.DB.ReplacePlaybookAs(r.Context(), ns, slug, rv, files, source, auth.UserIDFromContext(r.Context()))
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	env, err := a.envelope(r.Context(), ns, row, includeBodyQuery(r))
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

// delete 处理 DELETE …/playbooks/{slug}?resourceVersion=：只删清单。
// 响应是动作文档（deleted / kept / values / note），不套四键信封：它回答的是 「留下了什么」，不是一个资源的状态。
func (a *playbookAPI) delete(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		writePlaybookAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "playbook slug is required"))
		return
	}
	rv, err := casTokenFromQuery(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	res, err := a.d.DB.DeletePlaybook(r.Context(), ns, slug, rv)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if res == nil {
		writePlaybookAPIError(w, errStatus(http.StatusInternalServerError, reasonInternal, "delete playbook returned no result"))
		return
	}
	if res.Values == nil {
		res.Values = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------- 动作端点（不套资源信封） ----------

// render 处理 POST …/playbooks/{slug}/render：只读渲染（不读安装冲突库、不写库、不产生回执）。
func (a *playbookAPI) render(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		writePlaybookAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "playbook slug is required"))
		return
	}
	body, err := decodePlaybookAction(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	// release 在这里不归一化：store 的 RenderForRelease 用包名做缺省、并按同一套正则校验 （错误码 invalid_playbook 由 writePlaybookAPIError 翻成 400）。
	version, err := body.pinnedVersion()
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	res, err := a.d.DB.RenderPlaybookVersion(r.Context(), ns, slug, body.Release, version, body.Values)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// install 处理 POST …/playbooks/{slug}/install：幂等安装（单事务；不部署）。
// dryRun=true 走同一条代码路径但 0 持久写（回执仍返回，但不落 playbook_installs）。
func (a *playbookAPI) install(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		writePlaybookAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "playbook slug is required"))
		return
	}
	body, err := decodePlaybookAction(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	version, err := body.pinnedVersion()
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	rcpt, err := a.d.DB.InstallPlaybookVersion(r.Context(), ns, slug, body.Release, version, body.Values, body.DryRun)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	// InstallReceipt 是动作文档（W3 明确例外）。
	writeJSON(w, http.StatusOK, rcpt)
}

func uninstallForceFromQuery(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	}
	return false, fmt.Errorf("force 只接受 true / 1（false / 0 / 空为不强制），得到 %q", raw)
}

// uninstallRelease 处理 DELETE …/playbooks/{slug}/releases/{release}：按 release 撤掉它装出的行（#510）。动作文档（不套信封）：它回答「删了什么、留下了什么、为什么留」。`?installId=` 是可选的 钉桩——对不上就 409 而不是照删（客户端据的是过期的回执视图）。
func (a *playbookAPI) uninstallRelease(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	release := strings.TrimSpace(r.PathValue("release"))
	if slug == "" || release == "" {
		writePlaybookAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "playbook slug and release are required"))
		return
	}
	force, err := uninstallForceFromQuery(r.URL.Query().Get("force"))
	if err != nil {
		writePlaybookAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, err.Error()))
		return
	}
	res, err := a.d.DB.UninstallPlaybookReleaseWithOptions(r.Context(), ns, slug, release,
		strings.TrimSpace(r.URL.Query().Get("installId")),
		store.PlaybookUninstallOptions{Force: force})
	if err != nil {
		writePlaybookAPIError(w, err)
		return
	}
	if res == nil {
		writePlaybookAPIError(w, errStatus(http.StatusInternalServerError, reasonInternal, "uninstall playbook returned no result"))
		return
	}
	if res.Removed.Capabilities == nil {
		res.Removed.Capabilities = []string{}
	}
	if res.Removed.Sources == nil {
		res.Removed.Sources = []string{}
	}
	if res.Kept == nil {
		res.Kept = []store.PlaybookUninstallKept{}
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------- 写请求体 ----------

// playbookWriteSpec 是 Playbook 写请求的 spec（W3：只搬包体，不复制根清单）。
// `playbook.yaml` 仍然是唯一根清单：values / 能力 / 源相对引用都从它解析，请求体 **不要求**也不接受第二份并行的 spec.values / spec.capabilities / spec.sources （decodeWriteEnvelope 的严格解码会把它们报成 unknown_field）。
type playbookWriteSpec struct {
	// Files 是整份包体（相对路径 → 正文），含 playbook.yaml。
	Files map[string]string `json:"files"`
	// Source 是 OCI 入口（`oci://…@sha256:…`），与 Files 二选一。
	Source string `json:"source"`
}

// packageBody 校验 files / source 二选一，并返回要交给 store 的实参。三个拒绝分支都是 400，但 reason 不同（封闭词表 playbook.md §9.2）： - 两个都给 / 都不给 → invalid_playbook；
// - 只给 source：W3 要求服务端拉取一次并以解析后的完整 files 存储，而 v4 一期没有 网络拉取实现（playbook.md §11 只留了码位）→ oci_unsupported。这里明确拒绝，而不是让 store 的 Parse 报一个会误导人的 entry_missing（"包缺入口文件"）。
func (s playbookWriteSpec) packageBody() (map[string]string, string, error) {
	files := s.Files
	if len(files) == 0 {
		files = nil
	}
	source := strings.TrimSpace(s.Source)
	switch {
	case files != nil && source != "":
		return nil, "", errStatus(http.StatusBadRequest, playbook.CodeInvalidPlaybook,
			"spec.files 与 spec.source 只能给一个（当前两个都给了）")
	case files == nil && source == "":
		return nil, "", errStatus(http.StatusBadRequest, playbook.CodeInvalidPlaybook,
			"spec.files 或 spec.source 必须给一个（包体是必填）")
	case files == nil:
		return nil, "", errStatus(http.StatusBadRequest, playbook.CodeOCIUnsupported,
			"spec.source（OCI 拉取）在 v4 一期未实现：请直接上传 spec.files")
	}
	return files, source, nil
}

// playbookActionBody 是 render / install 的动作请求体。 它不是资源信封（动作 POST 不套 CAS、不套 status 只读检查），所以用一个宽松的 小结构：`{values, dryRun, release}`。render 忽略 dryRun（render 永远只读）；
// 两个动作都吃 release——render 要用它渲染 `{{release.name}}`，install 还用它判认领。 release 是**动作参数**，不是资源写路径：它不落在 playbook 清单上，也不会因此 多出一条 `PUT …/config`（YAML 仍是模板的唯一编辑面）。
type playbookActionBody struct {
	Values  map[string]any `json:"values"`
	DryRun  bool           `json:"dryRun"`
	Release string         `json:"release"`
	// Version 钉住**哪一个包版本**（nil = 当前版本，也就是老包的行为）。 用指针而不是 0：显式给 0/负数要报 400，而不是被当成「没给」。
	Version *int `json:"version"`
}

// pinnedVersion 把动作请求里的 version 归一成 store 的入参（0 = 当前版本）。
// 非法值（< 1）当场 400：静默当「没给」会让用户以为装的是历史版本，装的却是当前版本。
func (b playbookActionBody) pinnedVersion() (int, error) {
	if b.Version == nil {
		return 0, nil
	}
	if *b.Version < 1 {
		return 0, errStatus(http.StatusBadRequest, playbook.CodeInvalidPlaybook,
			"version 必须 >= 1（缺省 = 当前版本）")
	}
	return *b.Version, nil
}

// decodePlaybookAction 解码动作 POST 的请求体。 空 body 合法（render / install 都可以不带 values：包的 values 可以全有默认值）；
// 非法 JSON / 未知字段仍按写请求的严格口径回 400（静默忽略会让人以为字段生效了）。
func decodePlaybookAction(r *http.Request) (playbookActionBody, error) {
	var body playbookActionBody
	if r == nil || r.Body == nil {
		return body, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return body, errStatus(http.StatusBadRequest, reasonBadRequest, "cannot read request body")
	}
	_ = r.Body.Close()
	if len(bytes.TrimSpace(raw)) == 0 {
		return body, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return body, strictJSONError(err, raw, &body, "")
	}
	return body, nil
}

// ---------- 响应形状 ----------

// playbookStatus 是 Playbook 的 status 读模型（playbook.md §6.1）：每一项都必须真实派生，
// 派不出来就给空（宁少不编）。items / sources / lastInstallId / unapplied 来自回执历史，
// conditions 是成员能力四条 condition 的聚合，ready 由 conditions + unapplied 派生。
// 刻意**没有** `blocker`：条件拿不到时给一个 blocker 就是纯编造，故省略该键。
type playbookStatus struct {
	Ready       bool                      `json:"ready"`
	Unapplied   []playbook.UnappliedEntry `json:"unapplied"`
	Total       int                       `json:"total"`
	Conditions  []playbookCondition       `json:"conditions"`
	Items       []playbookItem            `json:"items"`
	Sources     playbookSourceStatus      `json:"sources"`
	LastInstall string                    `json:"lastInstallId"`
	// Source 是 OCI 来源的只读投影：手传包体时是 null（不是空串，§7.3）。
	Source *string `json:"source"`
}

// playbookCondition 是聚合后的一条 condition（形状对齐 capability.md §2.4）。
type playbookCondition struct {
	Type    string   `json:"type"`
	Status  string   `json:"status"`
	Reason  string   `json:"reason,omitempty"`
	Message string   `json:"message,omitempty"`
	Members []string `json:"members,omitempty"`
}

// playbookItem 是体检的一行（只有 capability / source 两类，§6.1）。
// `state` 只有 `ok`：`no_node`（节点池）/ `blocked`（targets 解析）/ `disabled` （enabled:false）/ `unapplied` 都需要能力或源的读模型，本域拿不到（D0.9），因此只声明「定义在库里」这一个已知事实。
type playbookItem struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version int    `json:"version,omitempty"`
	State   string `json:"state"`
}

// items[].state 的词表（playbook.md §6.1）：能力取 ok / no_node，源取 ok 等四态。
const (
	playbookItemOK             = "ok"
	playbookItemStateNoNode    = "no_node"
	playbookItemKindCapability = "capability"
)

// playbookSourceStatus 是 status.sources（§6.1 的四态计数）。
// 只报两组能派生的数：total（历史上装出来的源个数）与 unapplied（最近回执里 targets 未生效的源数）。enabled / blocked / disabled 需要读源行本身，本域不查库，所以不出现这些键——比回 0 更诚实（0 会被前端当成"全都停用了"）。
type playbookSourceStatus struct {
	Total     int `json:"total"`
	Unapplied int `json:"unapplied"`
}

// playbookSpec 是 `?includeBody=true` 时的 spec 投影（原始未渲染包体）。
type playbookSpec struct {
	Files map[string]string `json:"files"`
}

func (a *playbookAPI) envelope(ctx context.Context, ns string, row *store.PlaybookRow, includeBody bool) (apiEnvelope, error) {
	if row == nil {
		return apiEnvelope{}, errStatus(http.StatusInternalServerError, reasonInternal, "playbook row is nil")
	}
	st, err := a.statusFor(ctx, ns, row)
	if err != nil {
		return apiEnvelope{}, err
	}
	return a.envelopeWithStatus(ctx, ns, row, includeBody, st), nil
}

func (a *playbookAPI) envelopeWithStatus(ctx context.Context, ns string, row *store.PlaybookRow, includeBody bool, st playbookStatus) apiEnvelope {
	meta := objectMeta{
		Name:      row.Slug,
		Namespace: a.d.namespaceDisplay(ctx, ns),
		UID:       row.ID,
		Version:   metaVersion(row.Version),
		// resourceVersion = rv1:<uid>:<rev>（store 已有实现；HTTP 只透传与比较）。
		ResourceVersion:   store.ResourceVersion(row.ID, row.ResourceVersion),
		CreationTimestamp: time.Unix(row.CreatedAt, 0).UTC().Format(time.RFC3339),
		DisplayName:       row.DisplayName,
	}
	var spec any = struct{}{} // 默认空投影：不泄露包体全文（W3）
	if includeBody {
		files := row.Files
		if files == nil {
			files = map[string]string{}
		}
		spec = playbookSpec{Files: files}
	}
	return newEnvelope(kindPlaybook, meta, spec, st)
}

func (a *playbookAPI) statusFor(ctx context.Context, ns string, row *store.PlaybookRow) (playbookStatus, error) {
	list, err := a.d.DB.ListPlaybookInstalls(ctx, ns, row.ID)
	if err != nil {
		return playbookStatus{}, err
	}
	members := a.memberFactsDegraded(ctx, ns, [][]store.PlaybookInstallGroup{list.Installs})
	return a.statusForWith(ctx, ns, row, list, members.caps, members.rows[0])
}

// statusForWith 是 status 派生的唯一实现：list / 成员事实由调用方给定（nil = 逐项现读）。
func (a *playbookAPI) statusForWith(ctx context.Context, ns string, row *store.PlaybookRow,
	list *store.PlaybookInstallList, memberFacts *capabilityFacts, memberRows []*store.CapabilityVersion) (playbookStatus, error) {
	var capStates map[string]string
	st := playbookStatus{
		Unapplied:  []playbook.UnappliedEntry{},
		Conditions: []playbookCondition{},
		Items:      []playbookItem{},
	}
	if row.Source != "" {
		source := row.Source
		st.Source = &source
	}
	if list == nil {
		var err error
		if list, err = a.d.DB.ListPlaybookInstalls(ctx, ns, row.ID); err != nil {
			return st, err
		}
	}
	if list != nil && len(list.Installs) > 0 {
		// 组按 lastAt 降序（store 保证）：第一组的最新回执 = 全包最近一次安装。
		st.LastInstall = list.Installs[0].LastInstallID
		st.Items = playbookItemsFromInstalls(list.Installs)
		st.Conditions, capStates = a.memberConditions(ctx, memberFacts, memberRows)
		for i := range st.Items {
			if st.Items[i].Kind != playbookItemKindCapability {
				continue
			}
			if state := capStates[st.Items[i].Name]; state != "" {
				st.Items[i].State = state
			}
		}
	}
	if st.LastInstall != "" {
		rcpt, err := a.d.DB.GetPlaybookInstall(ctx, ns, row.Slug, st.LastInstall)
		switch {
		case err == nil && rcpt != nil:
			if len(rcpt.Unapplied) > 0 {
				st.Unapplied = append(st.Unapplied, rcpt.Unapplied...)
			}
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return st, err
		}
	}
	st.Total = len(st.Items)
	for _, it := range st.Items {
		if it.Kind == "source" {
			st.Sources.Total++
		}
	}
	for _, u := range st.Unapplied {
		if u.Kind == "source" {
			st.Sources.Unapplied++
		}
	}
	st.Ready = playbookReady(st.Conditions, st.Unapplied)
	return st, nil
}

// playbookConditionOrder 是聚合顺序（capability.md §2.4 的四条，playbook.md §6.1 也按它列）。
var playbookConditionOrder = []string{
	protocol.ConditionImplemented,
	protocol.ConditionNodesAvailable,
	protocol.ConditionDownstreamResolved,
	protocol.ConditionDeployed,
}

// playbookMemberFacts 是一页共用的成员能力事实（#962）：整页 refs 只解析一次、派生事实只读一次。
type playbookMemberFacts struct {
	caps *capabilityFacts
	rows [][]*store.CapabilityVersion
}

// memberFactsDegraded 读一页成员能力事实；读失败降级成空条件（与逐包版一致，不让一页 500）。
func (a *playbookAPI) memberFactsDegraded(ctx context.Context, ns string, groups [][]store.PlaybookInstallGroup) *playbookMemberFacts {
	members, err := a.memberFacts(ctx, ns, groups)
	if err != nil {
		a.d.logger().Warn("playbook status: member facts degraded to empty conditions",
			"event", "api.playbooks.status.members_failed",
			"namespace_id", ns, "error", err.Error())
		return &playbookMemberFacts{rows: make([][]*store.CapabilityVersion, len(groups))}
	}
	return members
}

func (a *playbookAPI) memberFacts(ctx context.Context, ns string, groups [][]store.PlaybookInstallGroup) (*playbookMemberFacts, error) {
	latest := make([]map[string]int, len(groups))
	refs := make([]string, 0, len(groups))
	seen := make(map[string]bool, len(groups))
	for i, group := range groups {
		latest[i] = capabilityLatestVersionByName(group)
		for name, version := range latest[i] {
			ref := store.FormatRef(name, version)
			if seen[ref] {
				continue
			}
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	resolved, err := a.d.DB.ResolveRefs(ctx, ns, refs)
	if err != nil {
		return nil, err
	}
	rows := make([]*store.CapabilityVersion, 0, len(resolved))
	for _, ref := range refs {
		if row := resolved[ref]; row != nil {
			rows = append(rows, row)
		}
	}
	caps, err := newCapabilityAPI(a.d).pageFacts(ctx, ns, rows)
	if err != nil {
		return nil, err
	}
	out := &playbookMemberFacts{caps: caps, rows: make([][]*store.CapabilityVersion, len(groups))}
	for i := range latest {
		names := make([]string, 0, len(latest[i]))
		for name := range latest[i] {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if row := resolved[store.FormatRef(name, latest[i][name])]; row != nil {
				out.rows[i] = append(out.rows[i], row)
			}
		}
	}
	return out, nil
}

// memberConditions 把成员能力的四条 condition 聚合成包级的四条（playbook.md §6.1）。
//
// 输入是反查出来的成员行（groups[].capabilities = "name@version"）；同名能力取最高版本那一行（更早的行是安装历史，不是当前成员）。逐行调用能力自己的 status 派生（与 GET capability 同源，不另写一套判定），再按 type 归并：
// 任一成员 False ⇒ 该 type False；reason/message 取第一个失败成员；members = 失败成员名；同时给出
// items[].state 需要的 "no_node"（该能力的 NodesAvailable 不为 True）—— 词表沿用 playbook.md §6.1（ok / no_node），不新造第三套。
func (a *playbookAPI) memberConditions(ctx context.Context, facts *capabilityFacts,
	rows []*store.CapabilityVersion) ([]playbookCondition, map[string]string) {
	type tally struct {
		total, failed   int
		reason, message string
		members         []string
	}
	tallies := map[string]*tally{}
	capStates := map[string]string{}
	caps := newCapabilityAPI(a.d)
	for _, row := range rows {
		view, err := caps.statusForFacts(ctx, facts, row)
		if err != nil {
			continue
		}
		for _, c := range view.Conditions {
			slot := tallies[c.Type]
			if slot == nil {
				slot = &tally{}
				tallies[c.Type] = slot
			}
			slot.total++
			if c.Type == protocol.ConditionNodesAvailable && c.Status != protocol.ConditionStatusTrue {
				capStates[row.Name] = playbookItemStateNoNode
			}
			if c.Status == protocol.ConditionStatusTrue {
				continue
			}
			slot.failed++
			if slot.failed == 1 {
				slot.reason, slot.message = c.Reason, c.Message
			}
			slot.members = append(slot.members, row.Name)
		}
	}
	out := make([]playbookCondition, 0, len(playbookConditionOrder))
	for _, typ := range playbookConditionOrder {
		slot := tallies[typ]
		if slot == nil || slot.total == 0 {
			continue
		}
		condition := playbookCondition{Type: typ, Status: protocol.ConditionStatusTrue}
		if slot.failed > 0 {
			condition.Status = protocol.ConditionStatusFalse
			condition.Reason = slot.reason
			condition.Message = slot.message
			condition.Members = slot.members
		}
		out = append(out, condition)
	}
	return out, capStates
}

func capabilityLatestVersionByName(groups []store.PlaybookInstallGroup) map[string]int {
	latest := map[string]int{}
	for _, group := range groups {
		for _, ref := range group.Capabilities {
			name, version, _ := store.SplitRef(ref)
			if name == "" {
				continue
			}
			if have, ok := latest[name]; !ok || version > have {
				latest[name] = version
			}
		}
	}
	return latest
}

// playbookItemsFromInstalls 把折叠组反查出来的能力 / 源名字并成 items（去重 + 稳定排序；同一行可能出现在多个组里，
// 所以先按身份去重：能力是名字、只留最高版本（同名旧行是安装历史，#910），源只有名字）。
func playbookItemsFromInstalls(groups []store.PlaybookInstallGroup) []playbookItem {
	const (
		kindCapability = "capability"
		kindSource     = "source"
	)
	seen := map[string]playbookItem{}
	for name, version := range capabilityLatestVersionByName(groups) {
		seen[kindCapability+"\x00"+name] = playbookItem{
			Kind: kindCapability, Name: name, Version: version, State: playbookItemOK,
		}
	}
	for _, g := range groups {
		for _, name := range g.Sources {
			if name == "" {
				continue
			}
			seen[kindSource+"\x00"+name] = playbookItem{Kind: kindSource, Name: name, State: playbookItemOK}
		}
	}
	items := make([]playbookItem, 0, len(seen))
	for _, it := range seen {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Kind != items[j].Kind {
			return items[i].Kind < items[j].Kind // capability 在 source 前
		}
		if items[i].Name != items[j].Name {
			return items[i].Name < items[j].Name
		}
		return items[i].Version < items[j].Version
	})
	return items
}

// playbookReady 是对「四条 condition 全 True 且 unapplied 为空」的唯一实现（§6.2）。
//
// 拿不到四条 condition（成员能力读模型缺失）时 ready 必须是 false：把「不知道」 报成「就绪」会让前端把没部署的包显示成全绿。
func playbookReady(conditions []playbookCondition, unapplied []playbook.UnappliedEntry) bool {
	if len(unapplied) > 0 || len(conditions) != 4 {
		return false
	}
	for _, c := range conditions {
		if c.Status != "True" {
			return false
		}
	}
	return true
}

// row 取 URL 里的 {slug} 对应清单行。
func (a *playbookAPI) row(r *http.Request, ns string) (*store.PlaybookRow, error) {
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		return nil, errStatus(http.StatusBadRequest, reasonBadRequest, "playbook slug is required")
	}
	return a.d.DB.GetPlaybook(r.Context(), ns, slug)
}

// ---------- 错误映射 ----------

// playbookConflictDetails 是 400 冲突响应的 details（W3 冻结形状）。
//
// 为什么不用 statusDetails：它只有 causes / current / retryAfterSeconds 三个槽，装不下 12 格矩阵的 conflicts[]。把 conflicts 压成 causes 人话会丢掉 declaredDigest / actualDigest / fields —— 而客户端判「能不能改包解决」正是靠这些结构化字段。
type playbookConflictDetails struct {
	ValuesDigest string              `json:"valuesDigest"`
	Conflicts    []playbook.Conflict `json:"conflicts"`
	Hint         string              `json:"hint,omitempty"`
}

// playbookStatusDoc 是带自定义 details 的 Status 响应体（结构与 statusDoc 相同）。
type playbookStatusDoc struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Code       int    `json:"code"`
	Reason     string `json:"reason"`
	Message    string `json:"message,omitempty"`
	Details    any    `json:"details,omitempty"`
}

func statusCausesOf(e *playbook.Error) []statusCause {
	if e == nil || len(e.Causes) == 0 {
		return nil
	}
	out := make([]statusCause, 0, len(e.Causes))
	for _, c := range e.Causes {
		out = append(out, statusCause{Reason: c.Reason, Message: c.Message, Field: c.Field})
	}
	return out
}

func statusDetailsOf(e *playbook.Error) *statusDetails {
	causes := statusCausesOf(e)
	if len(causes) == 0 {
		return nil
	}
	return &statusDetails{Causes: causes}
}

// writePlaybookAPIError 是 Playbook 端点错误映射的唯一实现。
// 顺序：领域冲突（要带结构化 details）→ 依赖类 409（requires 未满足 / 能力被锁）→ 其它 playbook.Error（封闭码表 → 400/404） → store 哨兵（slug_mismatch）→ 通用 writeAPIError（含 CAS 家族与 404）。
func writePlaybookAPIError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	var pbErr *playbook.Error
	if errors.As(err, &pbErr) {
		// #534 D5：requires 的两种结论是「声明与现状不符」（409），不是「你输入写错了」（400）。
		if pbErr.Code == playbook.CodeDependencyMissing || pbErr.Code == playbook.CodeDependencyLocked {
			writeStatus(w, http.StatusConflict, pbErr.Code, pbErr.Message, statusDetailsOf(pbErr))
			return
		}
		if pbErr.Code == playbook.CodeReleaseConflict {
			// 409（不是 400）：这不是「你输入的内容有问题」，而是「这个对象已经有主人」。
			// details 指认到 owner（release + 回执 id），两条出路在 hint 里。
			writeJSON(w, http.StatusConflict, playbookStatusDoc{
				APIVersion: apiVersionV1,
				Kind:       kindStatus,
				Status:     "Failure",
				Code:       http.StatusConflict,
				Reason:     pbErr.Code,
				Message:    pbErr.Message,
				Details:    playbookReleaseConflictDetailsOf(pbErr),
			})
			return
		}
		if pbErr.Code == playbook.CodePlaybookConflict || pbErr.Code == playbook.CodeVersionContentImmutable {
			writeJSON(w, http.StatusBadRequest, playbookStatusDoc{
				APIVersion: apiVersionV1,
				Kind:       kindStatus,
				Status:     "Failure",
				Code:       http.StatusBadRequest,
				Reason:     pbErr.Code,
				Message:    pbErr.Message,
				Details:    playbookConflictDetailsOf(pbErr),
			})
			return
		}
		code := http.StatusBadRequest
		if pbErr.Code == playbook.CodeNotFound {
			code = http.StatusNotFound
		}
		writeStatus(w, code, pbErr.Code, pbErr.Message, statusDetailsOf(pbErr))
		return
	}
	if errors.Is(err, store.ErrPlaybookSlugMismatch) {
		// 路径 slug 与包内 metadata.name 不一致：这是调用方把包和 URL 拼错了，不是服务端故障（api_status.go 未注册该哨兵，默认会落 500）。
		writeStatus(w, http.StatusBadRequest, playbook.CodeInvalidPlaybook, err.Error(), nil)
		return
	}
	writeAPIError(w, err)
}

// playbookReleaseConflictDetails 是 409 release_conflict 的 details 形状。
//
// 与 400 的 playbook_conflict 分开：那是「内容覆盖」被拒（改版本号/改名字），这是 「认领」被拒（换 release / 把 release 写进名字模板）——状态码和处置都不一样。
type playbookReleaseConflictDetails struct {
	Name           string                     `json:"name"`
	Kind           string                     `json:"kind"`
	OwnerRelease   string                     `json:"ownerRelease"`
	OwnerInstallID string                     `json:"ownerInstallId"`
	Conflicts      []playbook.ReleaseConflict `json:"conflicts"`
	Hint           string                     `json:"hint,omitempty"`
}

// playbookReleaseConflictDetailsOf 从 *playbook.Error.Details 里取出认领冲突的形状。
//
// 取不到结构化字段时**不编造**：name/kind/owner 留空、conflicts 是 []（空列表纪律），至少 message 还在（调用方仍能看到人话）。
func playbookReleaseConflictDetailsOf(e *playbook.Error) playbookReleaseConflictDetails {
	d := playbookReleaseConflictDetails{Conflicts: []playbook.ReleaseConflict{}}
	if e == nil {
		return d
	}
	if v, ok := e.Details["name"].(string); ok {
		d.Name = v
	}
	if v, ok := e.Details["kind"].(string); ok {
		d.Kind = v
	}
	if v, ok := e.Details["ownerRelease"].(string); ok {
		d.OwnerRelease = v
	}
	if v, ok := e.Details["ownerInstallId"].(string); ok {
		d.OwnerInstallID = v
	}
	if v, ok := e.Details["hint"].(string); ok {
		d.Hint = v
	}
	switch raw := e.Details["conflicts"].(type) {
	case []playbook.ReleaseConflict:
		d.Conflicts = raw
	case nil:
		// 保持 []。
	default:
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &d.Conflicts)
		}
	}
	if d.Conflicts == nil {
		d.Conflicts = []playbook.ReleaseConflict{}
	}
	return d
}

// playbookConflictDetailsOf 从 *playbook.Error.Details 里取出 W3 要求的三个字段。
func playbookConflictDetailsOf(e *playbook.Error) playbookConflictDetails {
	d := playbookConflictDetails{Conflicts: []playbook.Conflict{}}
	if e == nil {
		return d
	}
	if v, ok := e.Details["valuesDigest"].(string); ok {
		d.ValuesDigest = v
	}
	if v, ok := e.Details["hint"].(string); ok {
		d.Hint = v
	}
	switch raw := e.Details["conflicts"].(type) {
	case []playbook.Conflict:
		d.Conflicts = raw
	case nil:
		// 没有明细就保持空数组（空列表纪律）。
	default:
		// 兜底：万一将来 Details 换成了 map/list 的泛型形态，仍然按 JSON 形状搬过来，而不是把结构化明细静默丢掉。
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &d.Conflicts)
		}
	}
	if d.Conflicts == nil {
		d.Conflicts = []playbook.Conflict{}
	}
	return d
}
