package server

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// adminHandler 包装管理后台的 /v1/admin/* 端点：登录会话（sessMW）+ 超管权限（AdminMiddleware），
// 由 mux 装配时统一套上（见 mux.go）。
type adminHandler struct {
	db  *store.DB
	svc *auth.Service
}

// adminUserOut 是管理后台用户列表的安全公开视图（不含密钥材料）。
type adminUserOut struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
	Disabled    bool   `json:"disabled"`
	CreatedAt   int64  `json:"createdAt"`
	// #204 / #205：per-user 的 messageCount 随组织层一起删除 —— 组织没了之后
	// 「这个用户有多少事件」没有对应关系（事件属于命名空间，而用户与命名空间之间
	// 不再有归属关系）。留着只能造假数，所以字段整个去掉而不是填 0。
	KeyCount     int64 `json:"keyCount"`
	SessionCount int64 `json:"sessionCount"`
}

func toAdminUserOut(u *store.UserWithStats) adminUserOut {
	return adminUserOut{
		ID: u.ID, Username: u.Username, DisplayName: u.DisplayName,
		Role: u.Role, Disabled: u.Disabled, CreatedAt: u.CreatedAt,
		KeyCount: u.KeyCount, SessionCount: u.SessionCount,
	}
}

// ServeHTTP 路由 /v1/admin/*。
func (h *adminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/admin"), "/")

	if strings.HasPrefix(rest, "users/") {
		sub := strings.TrimPrefix(rest, "users/")
		parts := strings.SplitN(sub, "/", 2)
		id := parts[0]
		if id == "" {
			writeErr(w, 404, "unknown admin endpoint: "+rest)
			return
		}
		if len(parts) == 1 || parts[1] == "" {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				h.getUser(w, r, id)
			case http.MethodPatch:
				h.patchUser(w, r, id)
			default:
				w.Header().Set("Allow", "GET, HEAD, PATCH")
				writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}
		action := parts[1]
		switch {
		case action == "role" && r.Method == http.MethodPatch:
			h.changeRole(w, r, id)
		case action == "disable" && r.Method == http.MethodPost:
			h.setDisabled(w, r, id, true)
		case action == "enable" && r.Method == http.MethodPost:
			h.setDisabled(w, r, id, false)
		default:
			writeErr(w, 404, "unknown admin endpoint: "+rest)
		}
		return
	}

	switch rest {
	case "stats":
		if !allowOnly(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		h.stats(w, r)
	case "users":
		if !allowOnly(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		h.listUsers(w, r)
	case "messages":
		if !allowOnly(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		h.listMessages(w, r)
	case "sessions":
		if !allowOnly(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		h.listSessions(w, r)
	case "":
		if !allowOnly(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		writeJSON(w, 200, map[string]any{
			"endpoints": []string{"/v1/admin/stats", "/v1/admin/users", "/v1/admin/messages", "/v1/admin/sessions"},
		})
	default:
		writeErr(w, 404, "unknown admin endpoint: "+rest)
	}
}

// allowOnly 是裸挂载端点的 405 出口：405 必带 `Allow`（RFC 9110 §15.5.6），且声明在
// `Allow` 里的方法必须真的被放行——只把 HEAD 写进 `Allow` 却按 405 拒它就是自相矛盾（#600 review）。
func allowOnly(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, method := range methods {
		if r.Method == method {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

// GET /v1/admin/stats —— 系统总览统计。
func (h *adminHandler) stats(w http.ResponseWriter, r *http.Request) {
	// 热力图取近 371 天（53 周，与用户工作台一致）
	since := store.Now() - 371*86400
	s, err := h.db.SystemStats(r.Context(), since)
	if err != nil {
		writeInternal(w, err)
		return
	}
	writeJSON(w, 200, s)
}

// GET /v1/admin/users —— 用户列表（附各用户实体计数；`limit`/`continue` keyset 分页）。
func (h *adminHandler) listUsers(w http.ResponseWriter, r *http.Request) {
	if msg := plainUnknownQuery(r, "limit", "continue"); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	limit, msg := pageLimitPlain(r)
	if msg != "" {
		writeErr(w, 400, msg)
		return
	}
	binding := "adminUsers|"
	keys, err := decodePageCursor(r.URL.Query().Get("continue"), binding, 2)
	if err != nil {
		writeErr(w, 400, pageCursorMessage(err))
		return
	}
	afterAt, afterID := int64(0), ""
	if len(keys) == 2 {
		if afterAt, err = pageCursorInt64(keys[0]); err != nil {
			writeErr(w, 400, pageCursorMessage(err))
			return
		}
		afterID = keys[1]
	}
	users, err := h.db.ListUsersWithStatsPage(r.Context(), afterAt, afterID, limit+1)
	if err != nil {
		writeInternal(w, err)
		return
	}
	users, cont := pageCut(users, limit, binding, func(u *store.UserWithStats) []string {
		return []string{pageKeyInt64(u.CreatedAt), u.ID}
	})
	out := make([]adminUserOut, 0, len(users))
	for _, u := range users {
		out = append(out, toAdminUserOut(u))
	}
	// count 是**本页**条数；`continue` 非空表示还有下一页（末页回 ""）。
	writeJSON(w, 200, map[string]any{"users": out, "count": len(out), "continue": cont})
}

// GET /v1/admin/users/{id} —— 单用户详情（含实体计数）。
func (h *adminHandler) getUser(w http.ResponseWriter, r *http.Request, id string) {
	u, err := h.db.UserWithStatsByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "用户不存在")
		return
	}
	if err != nil {
		writeInternal(w, err)
		return
	}
	writeJSON(w, 200, toAdminUserOut(u))
}

// PATCH /v1/admin/users/{id} —— 改用户角色或禁用状态（body: {role?, disabled?}）。
func (h *adminHandler) patchUser(w http.ResponseWriter, r *http.Request, id string) {
	uid := auth.UserIDFromContext(r.Context())
	var req struct {
		Role     *string `json:"role"`
		Disabled *bool   `json:"disabled"`
	}
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "请求体解析失败")
		return
	}
	if req.Role != nil {
		if err := h.applyRoleChange(r, id, *req.Role, uid); err != nil {
			writeAdminErr(w, err)
			return
		}
	}
	if req.Disabled != nil {
		if err := h.applyDisabledChange(r, id, *req.Disabled, uid); err != nil {
			writeAdminErr(w, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// changeRole PATCH /v1/admin/users/{id}/role —— 改角色（body: {role}）。
func (h *adminHandler) changeRole(w http.ResponseWriter, r *http.Request, id string) {
	uid := auth.UserIDFromContext(r.Context())
	var req struct {
		Role string `json:"role"`
	}
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "缺少 role")
		return
	}
	if req.Role == "" {
		writeErr(w, 400, "缺少 role")
		return
	}
	if err := h.applyRoleChange(r, id, req.Role, uid); err != nil {
		writeAdminErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

type adminErr struct {
	code  int
	msg   string
	cause error
}

func (e adminErr) Error() string { return e.msg }

func adminInternalErr(err error) *adminErr {
	return &adminErr{code: http.StatusInternalServerError, msg: internalErrMsg, cause: err}
}

func writeAdminErr(w http.ResponseWriter, err *adminErr) {
	if err.cause != nil {
		logInternal(w, err.cause)
		writeErr(w, http.StatusInternalServerError, internalErrMsg)
		return
	}
	if err.code == http.StatusInternalServerError {
		writeErr(w, err.code, internalErrMsg)
		return
	}
	writeErr(w, err.code, err.msg)
}

// applyRoleChange 执行角色变更校验与持久化。
// - 角色必须是 admin/member
// - 不能改自己的角色（防误操作把自己降权锁死）
// - 降权会留下 0 个**启用的** admin → 409
// #597：防降权到 0 个超管的判定必须与写在同一条 UPDATE（store.UpdateUserRoleGuarded），否则两个 admin
// 并发互降时两边都读到旧计数、两条 UPDATE 都落库 → 0 个 admin。
func (h *adminHandler) applyRoleChange(r *http.Request, id, role string, actorID string) *adminErr {
	switch role {
	case store.RoleAdmin, store.RoleMember:
	default:
		return &adminErr{code: 400, msg: "role 仅支持 admin|member"}
	}
	if id == actorID {
		return &adminErr{code: 409, msg: "不能修改自己的角色"}
	}
	// 降权最后一个 admin 需拦截
	if role == store.RoleMember {
		target, err := h.db.GetUserByID(id)
		if err != nil {
			return &adminErr{code: 404, msg: "用户不存在"}
		}
		if target.Role == store.RoleAdmin {
			cnt, err := h.db.AdminCount(r.Context())
			if err != nil {
				return adminInternalErr(err)
			}
			if cnt <= 1 {
				return &adminErr{code: 409, msg: "至少保留一个超级管理员，无法降权最后一个 admin"}
			}
		}
	}
	// 判定与写必须同一条 UPDATE（store.UpdateUserRoleGuarded）：先读 AdminCount 再写时，
	// 两个 admin 并发互降时各自都看到「还剩别人」→ 都 200 → 超管清零（#597）。
	if err := h.db.UpdateUserRoleGuarded(r.Context(), id, role); err != nil {
		switch {
		case errors.Is(err, store.ErrLastAdmin):
			return &adminErr{code: 409, msg: "至少保留一个超级管理员，无法降权最后一个 admin"}
		case errors.Is(err, store.ErrNotFound):
			return &adminErr{code: 404, msg: "用户不存在"}
		}
		return adminInternalErr(err)
	}
	slog.Info("admin: user role changed",
		"event", "admin.user.role_changed",
		"actor_id", actorID,
		"target_id", id,
		"role", role,
	)
	return nil
}

// setDisabled POST /v1/admin/users/{id}/disable|enable —— 禁用/启用用户。
func (h *adminHandler) setDisabled(w http.ResponseWriter, r *http.Request, id string, disabled bool) {
	uid := auth.UserIDFromContext(r.Context())
	if err := h.applyDisabledChange(r, id, disabled, uid); err != nil {
		writeAdminErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// applyDisabledChange 执行禁用/启用校验与持久化。
// - 不能禁用自己
// - 禁用会留下 0 个**启用的** admin → 409
// #597：同 applyRoleChange（store.UpdateUserDisabledGuarded）。
func (h *adminHandler) applyDisabledChange(r *http.Request, id string, disabled bool, actorID string) *adminErr {
	if id == actorID {
		return &adminErr{code: 409, msg: "不能禁用自己的账户"}
	}
	if disabled {
		target, err := h.db.GetUserByID(id)
		if err != nil {
			return &adminErr{code: 404, msg: "用户不存在"}
		}
		if target.Role == store.RoleAdmin {
			cnt, err := h.db.AdminCount(r.Context())
			if err != nil {
				return adminInternalErr(err)
			}
			if cnt <= 1 {
				return &adminErr{code: 409, msg: "至少保留一个启用的超级管理员，无法禁用最后一个 admin"}
			}
		}
	}
	// 同 applyRoleChange：判定与写同一条 UPDATE，否则并发互禁会把启用超管清零（#597）。
	if err := h.db.UpdateUserDisabledGuarded(r.Context(), id, disabled); err != nil {
		switch {
		case errors.Is(err, store.ErrLastAdmin):
			return &adminErr{code: 409, msg: "至少保留一个启用的超级管理员，无法禁用最后一个 admin"}
		case errors.Is(err, store.ErrNotFound):
			return &adminErr{code: 404, msg: "用户不存在"}
		}
		return adminInternalErr(err)
	}
	// API Key 缓存也要失效（#254）：ValidateKey 的缓存命中路径不查库，
	// 不 bump 的话"禁用后 key 还能用"会一直持续到条目自然过期（**默认 60s**，
	// auth.defaultKeyCacheTTL；会话那条是 10s）。
	// 与会话缓存同样要求：**DB 写成功之后**才失效。
	h.svc.Keys().BumpGeneration()
	// 会话缓存失效（#241）：必须在 DB 写成功之后。
	// 不失效的话「禁用」要等一个 cacheTTL（默认 10s）才真正生效——虽然仍安全
	// （是有界的），但超管的预期是“点了就下”。反向（先失效后写库）更糟：写库失败时
	// 缓存已没，下一次请求重新缓存到的仍是「未禁用」，看起来像改了没生效。
	h.svc.Sessions().InvalidateUser(id)
	slog.Info("admin: user disabled changed",
		"event", "admin.user.disabled_changed",
		"actor_id", actorID,
		"target_id", id,
		"disabled", disabled,
	)
	return nil
}

// GET /v1/admin/messages —— 全站事件流（跨组织，?limit=）。
//
// 端点形状保留（path 与响应键名都不变），但数据源换成 events：
// 事件中心里没有"消息"这个实体，硬留着只能返回空列表。
// 管理后台前端因此无需改动，只是看到的内容从"推过的通知"变成"进来的事件"。
func (h *adminHandler) listMessages(w http.ResponseWriter, r *http.Request) {
	if msg := plainUnknownQuery(r, "limit"); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	limit, msg := pageLimitPlain(r)
	if msg != "" {
		writeErr(w, 400, msg)
		return
	}
	events, err := h.db.ListGlobalEvents(r.Context(), limit)
	if err != nil {
		writeInternal(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"messages": events, "count": len(events)})
}

// GET /v1/admin/sessions —— 全站活跃会话总览（硬顶 500 条，没有分页参数）。
func (h *adminHandler) listSessions(w http.ResponseWriter, r *http.Request) {
	if msg := plainUnknownQuery(r); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	sessions, err := h.db.ListAllSessions(r.Context())
	if err != nil {
		writeInternal(w, err)
		return
	}
	if sessions == nil {
		sessions = []*store.AdminSessionRow{}
	}
	writeJSON(w, 200, map[string]any{"sessions": sessions, "count": len(sessions)})
}
