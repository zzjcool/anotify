package server

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/zzjcool/anotify/internal/playbook"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

// 统一错误体 Status（api-conventions §4.1 / §4.2）：v3 各 handler 各自写 `{"error": "..."}`，
// 客户端无法按码分支。机器可读 reason 的封闭集合与 CAS 的 details.current.resourceVersion
// 必须只有一份实现，否则每个 handler 抄一遍迟早分叉。
const (
	apiVersionV1 = "anotify/v1"
	kindStatus   = "Status"

	// 通用 reason（api-conventions §4.2 通用段）。
	reasonBadRequest              = "BadRequest"
	reasonUnauthorized            = "Unauthorized"
	reasonForbidden               = "Forbidden"
	reasonNotFound                = "NotFound"
	reasonAlreadyExists           = "AlreadyExists"
	reasonConflict                = "Conflict"
	reasonMethodNotAllowed        = "MethodNotAllowed"
	reasonInternal                = "InternalError"
	reasonResourceVersionRequired = "resource_version_required"
	reasonResourceVersionInvalid  = "resource_version_invalid"
	reasonResourceVersionConflict = "resource_version_conflict"
	reasonKindMismatch            = "kind_mismatch"
	reasonNamespaceMismatch       = "namespace_mismatch"
	reasonNameImmutable           = "name_immutable"
	reasonUnknownField            = "unknown_field"
	reasonStatusNotWritable       = "status_not_writable"
	reasonImmutableField          = "immutable_field"
	reasonRoutingDiffers          = "routing_differs"
	reasonTooManyRequests         = "TooManyRequests"
	reasonValueInvalid            = "value_invalid"
	reasonInvalidJSON             = "invalid_json"
)

type statusDoc struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Code       int    `json:"code"`
	Reason     string `json:"reason"`
	Message    string `json:"message,omitempty"`
	Details    any    `json:"details,omitempty"`
}

type statusDetails struct {
	Causes            []statusCause  `json:"causes,omitempty"`
	Current           map[string]any `json:"current,omitempty"`
	RetryAfterSeconds int            `json:"retryAfterSeconds,omitempty"`
}

type statusCause struct {
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Field   string `json:"field,omitempty"`
}

// apiError 是领域 handler 直接构造的 Status 错误：`errStatus(400, "slug_taken", "…")` 交给
// writeAPIError 落成响应体，reason 字面只在构造点出现一次。
type apiError struct {
	Code    int
	Reason  string
	Message string
	// Details 是可选的结构化细节（YAML 文档与 #519 的组合子校验用它）；nil 时不出现。
	Details *statusDetails
}

func (e *apiError) Error() string { return e.Message }

// errStatus 构造一个 apiError。
func errStatus(code int, reason, message string) error {
	return &apiError{Code: code, Reason: reason, Message: message}
}

func newStatusDoc(code int, reason, message string, details *statusDetails) *statusDoc {
	doc := &statusDoc{
		APIVersion: apiVersionV1,
		Kind:       kindStatus,
		Status:     "Failure",
		Code:       code,
		Reason:     reason,
		Message:    message,
	}
	if details != nil {
		doc.Details = details
	}
	return doc
}

func newStatusDocWithDetails(code int, reason, message string, details any) *statusDoc {
	doc := newStatusDoc(code, reason, message, nil)
	doc.Details = details
	return doc
}

func writeStatusDoc(w http.ResponseWriter, doc *statusDoc) {
	writeJSON(w, doc.Code, doc)
}

func writeStatus(w http.ResponseWriter, code int, reason, message string, details *statusDetails) {
	writeStatusDoc(w, newStatusDoc(code, reason, message, details))
}

// apiFallbackPattern 是 /v1 前缀兜底自身的 pattern（mux.go 注册，也是 probing 的排除项）。
const apiFallbackPattern = "/v1/"

var apiFallbackMethods = [...]string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// apiFallback 是 /v1 下未注册路径/方法的兜底（mux.go 末尾挂在 `/v1/` 前缀上）。
//
// 路径存在、只是方法没注册 → 405 + Allow（与 deployments / edges 的手写 405 同形）；
// 路径也不存在 → 404。两种都是 Status 信封，#576/#600。方法是否存在靠问 mux 自己：
// 第二张「路径 → 方法」表迟早与注册点分叉。
type apiFallback struct{ mux *http.ServeMux }

func (f *apiFallback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if allow := f.allowedMethods(r); len(allow) > 0 {
		w.Header().Set("Allow", strings.Join(allow, ", "))
		writeStatus(w, http.StatusMethodNotAllowed, reasonMethodNotAllowed, "method not allowed", nil)
		return
	}
	writeStatus(w, http.StatusNotFound, reasonNotFound, "no route for "+r.Method+" "+redactLogPath(r.URL.Path), nil)
}

// allowedMethods 返回该路径在别的方法下真实注册过的方法（空 = 路径不存在）。
// pattern 等于兜底自身（`/v1/`）说明那条请求落到的就是兜底；排序与 ServeMux 的 405 一致（#600）。
func (f *apiFallback) allowedMethods(r *http.Request) []string {
	if f == nil || f.mux == nil {
		return nil
	}
	var allow []string
	for _, method := range apiFallbackMethods {
		if method == r.Method {
			continue
		}
		probe := &http.Request{Method: method, URL: r.URL, Host: r.Host}
		if _, pattern := f.mux.Handler(probe); pattern != "" && pattern != apiFallbackPattern {
			allow = append(allow, method)
		}
	}
	if len(allow) == 0 {
		return nil
	}
	if slices.Contains(allow, http.MethodGet) {
		allow = append(allow, http.MethodHead)
	}
	sort.Strings(allow)
	return allow
}

// errorToStatusDoc 把任意 error 翻成 Status 文档：apiError（handler 显式语义）优先，其次 store
// 的封闭 sentinel，最后 500——把「我们没预料到」报成 400 会掩盖产品 bug。
func errorToStatusDoc(err error) *statusDoc {
	var ae *apiError
	if errors.As(err, &ae) {
		return newStatusDoc(ae.Code, ae.Reason, ae.Message, ae.Details)
	}

	if errors.Is(err, errUnsupportedMediaType) {
		return newStatusDoc(http.StatusUnsupportedMediaType, reasonBadRequest,
			"请求体必须是 application/json", nil)
	}

	// CAS 冲突要带 details.current.resourceVersion（W1：客户端据此重建令牌）。
	var conflict *store.ResourceVersionConflictError
	if errors.As(err, &conflict) {
		return newStatusDoc(http.StatusConflict, reasonResourceVersionConflict, "resourceVersion is stale", &statusDetails{
			Current: map[string]any{"resourceVersion": conflict.CurrentResourceVersion},
		})
	}

	var cross *store.CrossNamespaceError
	if errors.As(err, &cross) {
		return newStatusDoc(http.StatusBadRequest, reasonNamespaceMismatch, cross.Error(), nil)
	}

	var vc *store.VersionConflictError
	if errors.As(err, &vc) {
		return newStatusDoc(http.StatusBadRequest, "version_content_immutable", vc.Error(), nil)
	}

	var routing *store.RoutingDiffersError
	if errors.As(err, &routing) {
		return newStatusDoc(http.StatusBadRequest, reasonRoutingDiffers, routing.Error(), &statusDetails{
			Causes: []statusCause{{Reason: reasonRoutingDiffers, Field: "spec.join", Message: routing.Error()}},
		})
	}

	var blocked *store.NamespaceBlockedError
	if errors.As(err, &blocked) {
		causes := make([]statusCause, 0, len(blocked.Blocking))
		for _, item := range blocked.Blocking {
			causes = append(causes, statusCause{Reason: reasonConflict, Field: "blocking", Message: item})
		}
		return newStatusDoc(http.StatusConflict, reasonConflict, "namespace is not empty", &statusDetails{Causes: causes})
	}

	var locked *store.CapabilityLockedError
	if errors.As(err, &locked) {
		return newStatusDoc(http.StatusConflict, playbook.CodeDependencyLocked, locked.Error(), capabilityLockDetails(locked))
	}

	// #554：被源引用的凭据不删；causes 逐条列引用者（源名），客户端据此改 secretRef。
	var secretInUse *store.NamespaceSecretInUseError
	if errors.As(err, &secretInUse) {
		causes := make([]statusCause, 0, len(secretInUse.Sources))
		for _, src := range secretInUse.Sources {
			causes = append(causes, statusCause{
				Reason:  reasonSecretInUse,
				Field:   "source",
				Message: fmt.Sprintf("源 %q 引用它（先改该源的 secretRef 再删）", src),
			})
		}
		return newStatusDoc(http.StatusConflict, reasonSecretInUse, secretInUse.Error(), &statusDetails{Causes: causes})
	}

	switch {
	case errors.Is(err, store.ErrAuthRequired):
		return newStatusDoc(http.StatusUnauthorized, reasonUnauthorized, "authentication required", nil)
	case errors.Is(err, store.ErrNamespaceRequired):
		return newStatusDoc(http.StatusBadRequest, reasonBadRequest, "namespace is required", nil)
	case errors.Is(err, store.ErrNamespaceNotFound):
		return newStatusDoc(http.StatusNotFound, reasonNotFound, "namespace not found", nil)
	case errors.Is(err, store.ErrNamespaceExists):
		return newStatusDoc(http.StatusConflict, reasonAlreadyExists, "namespace already exists", nil)
	case errors.Is(err, store.ErrLastNamespace):
		return newStatusDoc(http.StatusBadRequest, reasonBadRequest, "不允许删除最后一个命名空间", nil)
	case errors.Is(err, store.ErrResourceVersionRequired):
		return newStatusDoc(http.StatusBadRequest, reasonResourceVersionRequired,
			"resourceVersion is required (PATCH/PUT via metadata.resourceVersion, DELETE via ?resourceVersion=)", nil)
	case errors.Is(err, store.ErrResourceVersionInvalid):
		return newStatusDoc(http.StatusBadRequest, reasonResourceVersionInvalid, "resourceVersion is malformed", nil)
	case errors.Is(err, store.ErrResourceVersionConflict):
		// 没有具体 current 的兜底：仍是 409，客户端可重新 GET 取令牌。
		return newStatusDoc(http.StatusConflict, reasonResourceVersionConflict, "resourceVersion is stale", nil)
	case errors.Is(err, store.ErrConfigInvalid):
		return newStatusDoc(http.StatusBadRequest, reasonValueInvalid, err.Error(), nil)
	case errors.Is(err, store.ErrNotFound):
		return newStatusDoc(http.StatusNotFound, reasonNotFound, "not found", nil)
	case errors.Is(err, store.ErrSourceNotFound):
		return newStatusDoc(http.StatusNotFound, reasonNotFound, "source not found", nil)
	case errors.Is(err, store.ErrNamespaceSecretNotFound):
		return newStatusDoc(http.StatusNotFound, reasonSecretAbsent, "namespace secret not found", nil)
	case errors.Is(err, store.ErrSourceNameTaken):
		return newStatusDoc(http.StatusConflict, "source_name_used", "source name already used", nil)
	case errors.Is(err, store.ErrSourceKindImmutable):
		return newStatusDoc(http.StatusBadRequest, "source_kind_immutable", "spec.kind is immutable", nil)
	case errors.Is(err, store.ErrInvalidSourceKind):
		// #644：以前直接 `err.Error()`，把 store 的 `create source: ` 一起吐给用户。只剪写操作前缀，
		// **保留** `invalid source kind: "pollz"（可选：…）`：可选值清单是用户改对的唯一线索。
		return newStatusDoc(http.StatusBadRequest, "invalid_source_kind", sourceConfigMessage(err), nil)
	case errors.Is(err, store.ErrInvalidSourceConfig):
		// #519：带路径校验失败逐条落进 details.causes[]（红点点到具体那行配置）。
		// #644：message 只留最后一段原因（前缀进 error chain / 日志，不进 message）。
		return newStatusDoc(http.StatusBadRequest, sourceConfigReason(err), sourceConfigMessage(err), sourceConfigCauses(err))
	case errors.Is(err, store.ErrSourceTargetInvalid):
		// 指向不存在的出口能力是**调用方输入错误**（改引用就好）：不加这条会落 500，被当成瞬时故障重试。
		return newStatusDoc(http.StatusBadRequest, "invalid_source_config", sourceConfigMessage(err), nil)
	case errors.Is(err, store.ErrReservedEventSource):
		// 保留来源名（`route`）是**调用方输入错误**：v3 钉死它必须 400，不加这条会落 500。
		return newStatusDoc(http.StatusBadRequest, "invalid_source_config", sourceConfigMessage(err), nil)
	case errors.Is(err, store.ErrCapabilityInvalid):
		// store 只包一层「400」；把 artifact 的短码与 causes[].field 透出来（见 capabilitySpecError）。
		return errorToStatusDoc(capabilitySpecError(err))
	case errors.Is(err, store.ErrVersionConflict):
		return newStatusDoc(http.StatusBadRequest, "version_content_immutable", err.Error(), nil)
	case errors.Is(err, store.ErrSlugTaken):
		return newStatusDoc(http.StatusConflict, "slug_taken", "playbook slug already exists", nil)
	// release 不在这个包名下（含已卸载）→ 404；installId 对不上 ⇒ 视图过期（409，不删不猜）。
	case errors.Is(err, store.ErrPlaybookReleaseNotFound):
		return newStatusDoc(http.StatusNotFound, "release_not_found", err.Error(), nil)
	// 钉住的包版本不在历史里也不是当前版本 → 404（不回退成「装当前版」= 静默装错）。
	case errors.Is(err, store.ErrPlaybookVersionNotFound):
		return newStatusDoc(http.StatusNotFound, "version_not_found", err.Error(), nil)
	case errors.Is(err, store.ErrPlaybookInstallMismatch):
		return newStatusDoc(http.StatusConflict, "install_conflict", err.Error(), nil)
	case errors.Is(err, store.ErrPlaybookTasksInFlight):
		return newStatusDoc(http.StatusConflict, "in_flight_tasks", err.Error(), nil)
	// #551：回执早于「安装时快照」（没有 pinned 行）→ 409 而不是 404：release 存在，只是装得更早。
	case errors.Is(err, store.ErrPlaybookSnapshotMissing):
		return newStatusDoc(http.StatusConflict, "no_snapshot",
			"该实例安装于未记录快照的版本，没有安装时快照可导出（可改用 as=current 导出当前生效版本）",
			&statusDetails{Causes: []statusCause{{
				Reason:  "no_snapshot",
				Message: "该实例的安装回执没有记录对象版本（安装发生在记录安装时快照之前）",
				Field:   "release",
			}}})
	case errors.Is(err, store.ErrEmitIDConflict):
		return newStatusDoc(http.StatusConflict, "emit_id_conflict", err.Error(), nil)
	case errors.Is(err, store.ErrEmitNamespaceDenied):
		return newStatusDoc(http.StatusForbidden, reasonForbidden, err.Error(), nil)
	case errors.Is(err, store.ErrNodeIdentityMismatch):
		return newStatusDoc(http.StatusUnauthorized, reasonUnauthorized, "node identity mismatch", nil)
	case errors.Is(err, store.ErrNodeExists):
		return newStatusDoc(http.StatusConflict, reasonAlreadyExists, "node already exists", nil)
	case errors.Is(err, store.ErrNodeDraining):
		return newStatusDoc(http.StatusConflict, reasonConflict, "node is draining", nil)
	// A1/#332 产物域的封闭错误码：落 default 500 会把「副本已过期」报成「服务器坏了」。
	case errors.Is(err, store.ErrArtifactExpired):
		return newStatusDoc(http.StatusGone, reasonArtifactExpired, "artifact copy expired", nil)
	case errors.Is(err, store.ErrArtifactConflict):
		return newStatusDoc(http.StatusConflict, protocol.ArtifactErrConflict, err.Error(), nil)
	case errors.Is(err, store.ErrArtifactTooLarge):
		return newStatusDoc(http.StatusRequestEntityTooLarge, protocol.ArtifactErrTooLarge, err.Error(), nil)
	case errors.Is(err, store.ErrArtifactPathInvalid):
		return newStatusDoc(http.StatusBadRequest, protocol.ArtifactErrPathInvalid, err.Error(), nil)
	case errors.Is(err, store.ErrArtifactHashMismatch):
		return newStatusDoc(http.StatusBadRequest, protocol.ArtifactErrHashMismatch, err.Error(), nil)
	case errors.Is(err, store.ErrArtifactUploadExpired):
		return newStatusDoc(http.StatusConflict, reasonConflict, "artifact upload ticket expired", nil)
	case errors.Is(err, store.ErrArtifactReference):
		return newStatusDoc(http.StatusBadRequest, reasonBadRequest, err.Error(), nil)
	case errors.Is(err, store.ErrNoCapacity), errors.Is(err, store.ErrSlotUnavailable):
		return newStatusDoc(http.StatusConflict, reasonConflict, err.Error(), nil)
	case errors.Is(err, store.ErrTooManyInstances):
		return newStatusDoc(http.StatusBadRequest, reasonBadRequest, err.Error(), nil)
	case errors.Is(err, store.ErrNamespaceInputsChanged):
		return newStatusDoc(http.StatusConflict, reasonConflict, err.Error(), nil)
	case errors.Is(err, store.ErrSourceEventReceiptMissing):
		return newStatusDoc(http.StatusInternalServerError, reasonInternal, internalErrMsg, nil)
	default:
		return newStatusDoc(http.StatusInternalServerError, reasonInternal, internalErrMsg, nil)
	}
}

func writeAPIError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	doc := errorToStatusDoc(err)
	if doc.Code >= http.StatusInternalServerError {
		logInternal(w, err)
	}
	writeStatusDoc(w, doc)
}

func capabilityLockDetails(e *store.CapabilityLockedError) *statusDetails {
	causes := make([]statusCause, 0, len(e.Consumers))
	for _, c := range e.Consumers {
		causes = append(causes, statusCause{
			Reason:  playbook.CodeDependencyLocked,
			Field:   "name",
			Message: fmt.Sprintf("预案 %q 的 release %q 依赖它（先卸载该 release）", c.Playbook, c.Release),
		})
	}
	if len(causes) == 0 {
		return nil
	}
	return &statusDetails{Causes: causes}
}

// sourceConfigReason 定顶层 reason（#519）：纯「一个未知键」沿用 `unknown_field`（与 YAML 写面同口径）。
func sourceConfigReason(err error) string {
	causes := sourceConfigCauseList(err)
	if len(causes) == 1 && causes[0].Reason == sourcespec.CauseReasonUnknownField {
		return reasonUnknownField
	}
	return "invalid_source_config"
}

// sourceConfigCauses 把校验失败翻成 details.causes[]（#519）：field 补 `spec.`（文档路径，前端据此定位）。
func sourceConfigCauses(err error) *statusDetails {
	causes := sourceConfigCauseList(err)
	if len(causes) == 0 {
		return nil
	}
	out := make([]statusCause, 0, len(causes))
	for _, cause := range causes {
		field := cause.Field
		if field != "" {
			field = "spec." + field
		}
		out = append(out, statusCause{Reason: cause.Reason, Message: cause.Message, Field: field})
	}
	return &statusDetails{Causes: out}
}

func sourceConfigCauseList(err error) []sourcespec.Cause {
	var causes *sourcespec.CausesError
	if !errors.As(err, &causes) {
		return nil
	}
	return causes.Causes
}

// sourceConfigMessage 只把「最后一段原因」交给用户（#644）：前缀是 store 的定位信息，`reason` 已把
// 分类说全，三层叠上去会把用户要改的那句推到一屏之外。只剪前缀、不重建文本：`CausesError` 的
// `field：原因` 拼接仍只有一处实现。层数不写死；前缀表引用 `store.SourceWritePrefixes`
// （手抄字面量时改一个空格就静默失配，见 #644 第 4 条）。
func sourceConfigMessage(err error) string {
	if err == nil {
		return ""
	}
	prefixes := append([]string{}, store.SourceWritePrefixes...)
	prefixes = append(prefixes,
		sourcespec.ErrInvalidConfig.Error()+": ",
		store.ErrSourceTargetInvalid.Error()+": ",
	)
	text := err.Error()
	for {
		rest := text
		for _, prefix := range prefixes {
			rest = strings.TrimPrefix(rest, prefix)
		}
		if rest == text {
			return text
		}
		text = rest
	}
}
