package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/logging"
	"github.com/zzjcool/anotify/internal/store"
)

// authHandler 包装 auth.Service，提供 /v1/auth/* HTTP 端点。
// db 只给「列表分页」这类只读查询用（#377），写入仍全走 Service，认证逻辑不搬进 handler。
type authHandler struct {
	svc *auth.Service
	db  *store.DB
	rl  *rateLimiters
}

type usernameReq struct {
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	Token       string `json:"token"` // discoverable login 的会话 token
}

// ServeHTTP 路由 /v1/auth/*。
func (h *authHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sub := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/auth"), "/")
	switch sub {
	case "register/options":
		h.registerOptions(w, r)
	case "register":
		h.register(w, r)
	case "login/options":
		h.loginOptions(w, r)
	case "login":
		h.login(w, r)
	case "logout":
		h.logout(w, r)
	case "sessions":
		h.sessions(w, r)
	case "me":
		h.me(w, r)
	case "recovery/login":
		h.recoveryLogin(w, r)
	case "password/login":
		// 显式路由在 mux.go（契约 §2）；这里再留一条兜底：哪怕只挂了 /v1/auth/，
		// 也不会退化成 404——匿名登录端点必须总是可达。
		h.passwordLogin(w, r)
	case "password":
		h.password(w, r)
	default:
		// 回固定文案，不拼 sub：路径里可能带着客户端的凭据（#589 实测：旧版前端把会话令牌
		// 拼进 DELETE /v1/auth/sessions/<令牌>，这里原样回显给调用方，等于再泄一次）。
		writeErr(w, 404, "unknown auth endpoint")
	}
}

func (h *authHandler) registerOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	// 注册两跳共用 IP 维（分钟 + 小时）：只挂分钟档时慢速刷永远打不到上限（#618）。
	if h.rateLimitedWebAuthnRegister(w, r) {
		return
	}
	if !h.registrationGate(w, r) {
		return
	}
	var req usernameReq
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "缺少 username")
		return
	}
	if req.Username == "" {
		writeErr(w, 400, "缺少 username")
		return
	}
	if err := auth.ValidateUsername(req.Username); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	opts, err := h.svc.BeginRegister(req.Username, req.DisplayName)
	if err != nil {
		writeErr(w, 400, auth.UserMessage(err))
		return
	}
	writeJSON(w, 200, opts)
}

func (h *authHandler) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	// 注册两跳共用 IP 维（分钟 + 小时）：只挂分钟档时慢速刷永远打不到上限（#618）。
	if h.rateLimitedWebAuthnRegister(w, r) {
		return
	}
	if !h.registrationGate(w, r) {
		return
	}
	username := r.URL.Query().Get("username")
	if username == "" {
		writeErr(w, 400, "缺少 username（query）")
		return
	}
	sessID, codes, err := h.svc.FinishRegister(username, r)
	if err != nil {
		if errors.Is(err, store.ErrRegistrationClosed) {
			writeRegistrationClosed(w, r)
			return
		}
		slog.Warn("register failed",
			"event", "auth.register.fail",
			"ip", clientIP(r),
			"error", err.Error(),
		)
		writeErr(w, 400, auth.UserMessage(err))
		return
	}
	h.svc.Sessions().SetCookie(w, sessID)
	slog.Info("register success",
		"event", "auth.register.success",
		"ip", clientIP(r),
	)
	// recoveryCodes 为可选兼容字段：明文仅此一次；前端未接时忽略即可。
	if codes == nil {
		codes = []string{}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "recoveryCodes": codes})
}

func (h *authHandler) loginOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	// 匿名端点：IP 维限流先于读 body（#618：这一跳曾是零限流的用户名枚举面）。
	if rateLimited(w, h.rl.webAuthnLoginIP, clientIP(r)) {
		return
	}
	var req usernameReq
	// body 可缺（discoverable 登录），但「有 body 却不是 JSON」不静默吞掉（#615）。
	if err := readOptionalJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "请求体解析失败")
		return
	}
	var (
		opts any
		err  error
	)
	if req.Username != "" {
		if verr := auth.ValidateUsername(req.Username); verr != nil {
			writeErr(w, 400, verr.Error())
			return
		}
		// per-username 维：key 在 ValidateUsername 之后取；只取 username 维 —— IP 维上面已扣过，
		// 这里再走 rateLimitedWebAuthnLogin 会把同一请求算两票，等于把额度腰斩。
		if rateLimited(w, h.rl.webAuthnLoginUser, strings.ToLower(req.Username)) {
			return
		}
		opts, err = h.svc.BeginLogin(req.Username)
	} else {
		opts, err = h.svc.BeginDiscoverableLogin(req.Token)
	}
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrUserNotFound), errors.Is(err, auth.ErrNoPasskey),
			errors.Is(err, auth.ErrAccountDisabled), errors.Is(err, auth.ErrLoginUserUnavailable):
			writeErr(w, 400, auth.UserMessage(err))
		default:
			// 未预料到的错误（库层故障等）保持 500：降级成 4xx 会把产品 bug 藏起来。
			writeInternal(w, err)
		}
		return
	}
	writeJSON(w, 200, opts)
}

func (h *authHandler) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	username := r.URL.Query().Get("username")
	token := r.URL.Query().Get("token")
	// 匿名端点：IP 维 + username 维（带用户名时）。IP 维先于读 body。
	if h.rateLimitedWebAuthnLogin(w, r, username) {
		return
	}
	var (
		sessID string
		err    error
	)
	if username != "" {
		sessID, err = h.svc.FinishLogin(username, r)
	} else {
		sessID, err = h.svc.FinishDiscoverableLogin(token, r)
	}
	if err != nil {
		slog.Warn("login failed",
			"event", "auth.login.fail",
			"ip", clientIP(r),
			"request_id", logging.RequestID(r.Context()),
			"error", err.Error(),
		)
		writeErr(w, 401, auth.UserMessage(err))
		return
	}
	h.svc.Sessions().SetCookie(w, sessID)
	slog.Info("login success",
		"event", "auth.login.success",
		"ip", clientIP(r),
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (h *authHandler) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	if c, err := r.Cookie(auth.SessionCookieName); err == nil {
		if rerr := h.svc.Sessions().RevokeToken(c.Value); rerr != nil {
			// 不能把 500 抛给用户（Cookie 已经要清了，抛错只会让前端卡在“点了没反应”），
			// 但**绝不能静默吞**：会话行还在库里，谁拿到那个 Cookie 值谁就还能继续用。
			// 留 Error 级证据让运维能发现（#241 审查发现）。
			// 只记令牌**哈希**的前缀：原文是凭据（现在的会话 id 只是公开标识，拿不到原文），
			// 记哈希前缀既能定位是哪个会话，又不会把可用凭据写成日志。
			slog.Error("logout: 会话删除失败（Cookie 已清但会话行可能仍存在）",
				"event", "auth.logout.revoke_failed",
				"token_hash_prefix", sessionIDPrefix(auth.HashSessionToken(c.Value)),
				"error", rerr.Error(),
			)
		}
	}
	h.svc.Sessions().ClearCookie(w)
	slog.Info("logout",
		"event", "auth.logout",
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// me 返回当前登录用户（前端侧栏/顶栏显示真实用户名用）。
func (h *authHandler) me(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	u, err := h.svc.GetUser(uid)
	if err != nil {
		writeErr(w, 404, "用户不存在")
		return
	}
	writeJSON(w, 200, map[string]any{
		"id": u.ID, "username": u.Username, "displayName": u.DisplayName,
		"role": u.Role, "disabled": u.Disabled, "createdAt": u.CreatedAt,
	})
}

// sessionIDPrefix 取会话标识的前缀，用于日志。
//
// 调用方传入的必须是**公开 id 或令牌哈希**（两者都不是凭据）；明文令牌不得经过这里（#589）。
func sessionIDPrefix(id string) string {
	if len(id) > 12 {
		return id[:12] + "…"
	}
	return id
}

type sessionOut struct { // 会话列表的对外投影（#587）：id 是公开 id，不是 Cookie 原文
	ID         string `json:"id"`
	UserID     string `json:"userId"`
	DeviceName string `json:"deviceName"`
	CreatedAt  int64  `json:"createdAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	LastSeen   int64  `json:"lastSeen"`
	Current    bool   `json:"current"`
}

func toSessionOut(s *store.Session, cookieToken string) sessionOut {
	return sessionOut{
		ID:         s.ID,
		UserID:     s.UserID,
		DeviceName: s.DeviceName,
		CreatedAt:  s.CreatedAt,
		ExpiresAt:  s.ExpiresAt,
		LastSeen:   s.LastSeen,
		Current:    cookieToken != "" && s.TokenHash == auth.HashSessionToken(cookieToken),
	}
}

func sessionCookieID(r *http.Request) string {
	if c, err := r.Cookie(auth.SessionCookieName); err == nil {
		return c.Value
	}
	return ""
}

func (h *authHandler) sessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	if msg := plainUnknownQuery(r, "limit", "continue"); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	limit, msg := pageLimitPlain(r)
	if msg != "" {
		writeErr(w, 400, msg)
		return
	}
	binding := "sessions|" + uid
	keys, err := decodePageCursor(r.URL.Query().Get("continue"), binding, 2)
	if err != nil {
		writeErr(w, 400, pageCursorMessage(err))
		return
	}
	afterAt, afterRowID := int64(0), int64(0)
	if len(keys) == 2 {
		if afterAt, err = pageCursorInt64(keys[0]); err != nil {
			writeErr(w, 400, pageCursorMessage(err))
			return
		}
		if afterRowID, err = pageCursorInt64(keys[1]); err != nil {
			writeErr(w, 400, pageCursorMessage(err))
			return
		}
	}
	list, err := h.db.ListSessionsByUserPage(r.Context(), uid, afterAt, afterRowID, limit+1)
	if err != nil {
		writeInternal(w, err)
		return
	}
	list, cont := pageCut(list, limit, binding, func(row store.SessionPageRow) []string {
		return []string{pageKeyInt64(row.CreatedAt), pageKeyInt64(row.RowID)} // 破局键 rowid，理由见 store.SessionPageRow
	})
	cookieID := sessionCookieID(r)
	out := make([]sessionOut, 0, len(list))
	for i := range list {
		out = append(out, toSessionOut(&list[i].Session, cookieID))
	}
	// count 是**本页**条数；`continue` 非空表示还有下一页（末页回 ""）。
	writeJSON(w, 200, map[string]any{"sessions": out, "count": len(out), "continue": cont})
}

func (h *authHandler) sessionsItem(w http.ResponseWriter, r *http.Request) { // DELETE /v1/auth/sessions/{id}（#587）
	if r.Method != http.MethodDelete {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	pub := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/auth/sessions/"), "/")
	if pub == "" || strings.Contains(pub, "/") {
		writeErr(w, 404, "会话不存在")
		return
	}
	list, err := h.svc.Sessions().ListByUser(uid)
	if err != nil {
		writeInternal(w, err)
		return
	}
	var target *store.Session
	for _, s := range list {
		if s.ID == pub {
			target = s
			break
		}
	}
	if target == nil {
		writeErr(w, 404, "会话不存在")
		return
	}
	if err := h.svc.Sessions().Revoke(target.ID); err != nil {
		writeInternal(w, err)
		return
	}
	if tok := sessionCookieID(r); tok != "" && auth.HashSessionToken(tok) == target.TokenHash {
		h.svc.Sessions().ClearCookie(w)
	}
	slog.Info("session revoked",
		"event", "auth.session.revoked",
		"user_id", uid,
		"session_prefix", sessionIDPrefix(target.ID),
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// passkeysRoot 路由 /v1/auth/passkeys（无尾斜杠）；补建凭证的 options/finish 走 passkeysItem。
func (h *authHandler) passkeysRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.listPasskeys(w, r)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// passkeysItem 路由 /v1/auth/passkeys/*：补建凭证 options/finish、重命名、删除。
func (h *authHandler) passkeysItem(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/v1/auth/passkeys/")
	switch {
	case sub == "register/options" && r.Method == http.MethodPost:
		h.addPasskeyOptions(w, r)
	case sub == "register" && r.Method == http.MethodPost:
		h.addPasskeyFinish(w, r)
	case strings.Contains(sub, "/"):
		writeErr(w, 404, "unknown passkey endpoint: "+sub)
	case r.Method == http.MethodPatch:
		h.renamePasskey(w, r, sub)
	case r.Method == http.MethodDelete:
		h.deletePasskey(w, r, sub)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// ---------- Passkey 管理（已登录用户） ----------

// passkeyOut 是返回给前端的 Passkey 表示（不泄露 publicKey 原始字节）。
type passkeyOut struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Type           string   `json:"type"`
	Transports     []string `json:"transports"`
	BackupEligible bool     `json:"backupEligible"`
	CreatedAt      int64    `json:"createdAt"`
	LastUsedAt     int64    `json:"lastUsedAt"`
	Current        bool     `json:"current"`
}

func toPasskeyOut(p *store.Passkey) passkeyOut {
	tr := p.Transports
	if tr == nil {
		tr = []string{}
	}
	var lastUsed int64
	if p.LastUsedAt.Valid {
		lastUsed = p.LastUsedAt.Int64
	}
	return passkeyOut{
		ID:             p.ID,
		Name:           p.Name,
		Type:           "passkey",
		Transports:     tr,
		BackupEligible: p.BackupEligible,
		CreatedAt:      p.CreatedAt,
		LastUsedAt:     lastUsed,
	}
}

// listPasskeys GET /v1/auth/passkeys —— 列当前用户的凭证。
// 返回空数组 [] 而非 null，否则前端误判 demo 模式（AGENTS.md 第 3 节）。
func (h *authHandler) listPasskeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	if msg := plainUnknownQuery(r, "limit", "continue"); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	limit, msg := pageLimitPlain(r)
	if msg != "" {
		writeErr(w, 400, msg)
		return
	}
	binding := "passkeys|" + uid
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
	recs, err := h.db.ListPasskeysByUserPage(r.Context(), uid, afterAt, afterID, limit+1)
	if err != nil {
		writeInternal(w, err)
		return
	}
	recs, cont := pageCut(recs, limit, binding, func(p *store.Passkey) []string {
		return []string{pageKeyInt64(p.CreatedAt), p.ID}
	})
	out := make([]passkeyOut, 0, len(recs))
	for _, p := range recs {
		out = append(out, toPasskeyOut(p))
	}
	// count 是**本页**条数；`continue` 非空表示还有下一页（末页回 ""）。
	writeJSON(w, 200, map[string]any{"passkeys": out, "count": len(out), "continue": cont})
}

// addPasskeyOptions POST /v1/auth/passkeys/register/options —— 已登录用户补建凭证。
// 与注册新用户的 /register/options 区分：不传 username，从会话取 userID。
func (h *authHandler) addPasskeyOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	creation, err := h.svc.BeginAddCredential(uid)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, creation)
}

// addPasskeyFinish POST /v1/auth/passkeys/register —— 完成补建凭证（body 是裸 attestation JSON，
// name 从 ?name= 取）；复核材料与 attestation 平级（读完放回 r.Body），密码复核与重签同限速。
func (h *authHandler) addPasskeyFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = "新设备"
	}
	raw, err := readBody(r, jsonBodyLimit)
	if err != nil {
		code := http.StatusBadRequest
		var ae *apiError
		if errors.As(err, &ae) {
			code = ae.Code
		}
		writeErr(w, code, "请求体读取失败")
		return
	}
	var proof struct {
		CurrentPassword string `json:"currentPassword"`
		StepUpToken     string `json:"stepUpToken"`
	}
	_ = json.Unmarshal(raw, &proof)
	if proof.CurrentPassword != "" {
		if rateLimited(w, h.rl.stepUpPasswordIP, clientIP(r)) {
			return
		}
		if rateLimited(w, h.rl.stepUpPasswordUser, uid) {
			return
		}
	}
	proven, err := h.svc.VerifyCredentialChangeProof(uid, proof.CurrentPassword, proof.StepUpToken, auth.SessionStartFromContext(r.Context()))
	if err != nil {
		slog.Warn("passkey add step-up rejected",
			"event", "auth.passkey.add_stepup_rejected",
			"user_id", uid,
			"ip", clientIP(r),
		)
		writeErr(w, 403, auth.UserMessage(err))
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if err := h.svc.FinishAddCredential(uid, name, r, !proven); err != nil {
		if errors.Is(err, auth.ErrBootstrapMarkFailed) {
			writeInternal(w, err)
			return
		}
		slog.Warn("passkey add failed",
			"event", "auth.passkey.add_fail",
			"user_id", uid,
			"error", err.Error(),
		)
		writeErr(w, 400, err.Error())
		return
	}
	slog.Info("passkey created",
		"event", "auth.passkey.created",
		"user_id", uid,
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// renamePasskey PATCH /v1/auth/passkeys/{id} —— 重命名。
// 越权（改别人的凭证）应返回 404，不泄露存在性。
func (h *authHandler) renamePasskey(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPatch {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	p, err := h.svc.GetPasskey(id)
	if err != nil || p.UserID != uid {
		writeErr(w, 404, "凭证不存在")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "缺少 name")
		return
	}
	if req.Name == "" {
		writeErr(w, 400, "缺少 name")
		return
	}
	if err := h.svc.RenamePasskey(id, req.Name); err != nil {
		writeInternal(w, err)
		return
	}
	slog.Info("passkey renamed",
		"event", "auth.passkey.renamed",
		"user_id", uid,
		"passkey_id", id,
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// deletePasskey DELETE /v1/auth/passkeys/{id}：判定与删除在同一个写事务里（#609 A）；越权/不存在都转 404。
func (h *authHandler) deletePasskey(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodDelete {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	// 归属、最后一种登录方式与删除必须在**同一个**写事务里（#609 A）：拆开时两个并发
	// DELETE 各自都看到「还剩别人」→ 都 200 → 账号失去全部登录方式。store 里已有该护栏。
	err := h.svc.DeletePasskeyGuarded(id, uid)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "凭证不存在")
		return
	case errors.Is(err, store.ErrLastCredential):
		writeErr(w, 409, "至少保留一种登录方式：请先设置密码，再删除最后一个 Passkey。")
		return
	default:
		writeInternal(w, err)
		return
	}
	slog.Info("passkey deleted",
		"event", "auth.passkey.deleted",
		"user_id", uid,
		"passkey_id", id,
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// 密码登录（第二套登录模型，契约 §2/§3）。
// passwordLogin POST /v1/auth/password/login —— username + 密码 → 会话 Cookie。匿名端点，双维度限速
// （IP 维 + username 维，小写），日志不得包含明文或哈希。
func (h *authHandler) passwordLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	// IP 限速先于读 body：挡住空请求洪泛（不解析 JSON、不打 argon2）。
	if rateLimited(w, h.rl.passwordLoginIP, clientIP(r)) {
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "缺少 username 或 password")
		return
	}
	if req.Username == "" || req.Password == "" {
		writeErr(w, 400, "缺少 username 或 password")
		return
	}
	// per-username 限流：key 小写，大小写变体不能换额度。
	if rateLimited(w, h.rl.passwordLoginUser, strings.ToLower(req.Username)) {
		return
	}
	sessID, err := h.svc.LoginWithPassword(req.Username, req.Password, auth.DeviceNameFromUA(r.UserAgent()))
	if err != nil {
		// 文案不区分「用户不存在 / 密码错 / 未设置密码」；也不记 username/明文。
		// （未设置密码从 #618 起也走同一句 ErrInvalidCredentials，旧文案是个枚举信号。）
		slog.Warn("password login failed",
			"event", "auth.password.login_fail",
			"ip", clientIP(r),
			"request_id", logging.RequestID(r.Context()),
			"error", err.Error(),
		)
		writeErr(w, 401, auth.UserMessage(err))
		return
	}
	h.svc.Sessions().SetCookie(w, sessID)
	slog.Info("password login success",
		"event", "auth.password.login_success",
		"ip", clientIP(r),
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// passwordRegister POST <密码路径>/register —— 用用户名 + 密码注册（契约「追加：用密码注册」§A2）。
// 匿名端点，**显式路由**（mux.go）：/v1/auth/ 的兜底 handler 不覆盖这个前缀，不显式挂会掉进
// 静态资源（SPA 404）。限速只做 IP 维（注册不是秘密猜测接口），但它是会算 argon2 与签发 8 个
// 恢复码的匿名写入口；IP 维先于读 body，空请求洪泛连 JSON 都不解析。
func (h *authHandler) passwordRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	if rateLimited(w, h.rl.passwordRegister, clientIP(r)) {
		return
	}
	if !h.registrationGate(w, r) {
		return
	}
	var req struct {
		Username    string `json:"username"`
		Password    string `json:"password"`
		DisplayName string `json:"displayName"`
	}
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "缺少 username 或 password")
		return
	}
	if req.Username == "" || req.Password == "" {
		writeErr(w, 400, "缺少 username 或 password")
		return
	}
	sessID, codes, err := h.svc.RegisterWithPassword(
		r.Context(), req.Username, req.DisplayName, req.Password, auth.DeviceNameFromUA(r.UserAgent()))
	if err != nil {
		if errors.Is(err, store.ErrRegistrationClosed) {
			writeRegistrationClosed(w, r)
			return
		}
		// 文案原样回给前端（用户名已存在 / 密码太短 / 用户名不合法都由 auth 层给定）；
		// 不记 username、不记明文、不记哈希。
		slog.Warn("password register failed",
			"event", "auth.register.fail",
			"ip", clientIP(r),
			"error", err.Error(),
		)
		writeErr(w, 400, auth.UserMessage(err))
		return
	}
	h.svc.Sessions().SetCookie(w, sessID)
	slog.Info("password register success",
		"event", "auth.register.success",
		"ip", clientIP(r),
	)
	// recoveryCodes 明文仅此一次；空时回 [] 而不是 null（AGENTS.md 第 3 节）。
	if codes == nil {
		codes = []string{}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "recoveryCodes": codes})
}

// 密码管理 GET / POST / DELETE（需登录会话）：路由在 mux.go 里包了 sessMW，未登录到不了这里。
// 方法分发留在本方法内：三条语义共享同一个资源，拆成三个 handler 只会多两处拷贝。
func (h *authHandler) password(w http.ResponseWriter, r *http.Request) {
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.passwordStatus(w, uid)
	case http.MethodPost:
		h.passwordSet(w, r, uid)
	case http.MethodDelete:
		h.passwordRemove(w, r, uid)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// passwordStatus GET /v1/auth/password —— {hasPassword, updatedAt, bootstrapOnly}。
// 不返回哈希（也不返回前缀）：密码的存在性对前端已足够。
func (h *authHandler) passwordStatus(w http.ResponseWriter, uid string) {
	st, err := h.svc.PasswordStatus(uid)
	if err != nil {
		// 会话中间件已经验过用户存在，走到这里基本是库故障 → 500（不伪造“未设置”）。
		writeInternal(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"hasPassword":   st.HasPassword,
		"updatedAt":     st.UpdatedAt,
		"bootstrapOnly": st.BootstrapOnly,
	})
}

// passwordSet POST /v1/auth/password —— 设置/修改密码。
// body: {currentPassword, newPassword}；已设置密码时必须带对的 currentPassword。
func (h *authHandler) passwordSet(w http.ResponseWriter, r *http.Request, uid string) {
	var req struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
		StepUpToken     string `json:"stepUpToken"`
	}
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "缺少 newPassword")
		return
	}
	if req.NewPassword == "" {
		writeErr(w, 400, "缺少 newPassword")
		return
	}
	st, err := h.svc.PasswordStatus(uid)
	if err != nil {
		writeInternal(w, err)
		return
	}
	if !st.HasPassword {
		// 新密码先过自己的判据，再落账号标记：否则一个注定 400 的请求（太短/全空白）
		// 也会给账号打上永久标记（#890 review）。
		if verr := auth.ValidatePassword(req.NewPassword); verr != nil {
			writeErr(w, 400, verr.Error())
			return
		}
		proven, err := h.svc.VerifyCredentialChangeProof(uid, "", req.StepUpToken, auth.SessionStartFromContext(r.Context()))
		if err != nil {
			slog.Warn("password set step-up rejected",
				"event", "auth.password.set_stepup_rejected",
				"user_id", uid,
				"ip", clientIP(r),
			)
			writeErr(w, 403, auth.UserMessage(err))
			return
		}
		if !proven {
			if err := h.svc.MarkBootstrapOnly(uid); err != nil {
				writeInternal(w, err)
				return
			}
		}
	}
	st, err = h.svc.SetPassword(uid, req.CurrentPassword, req.NewPassword)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":          true,
		"hasPassword": st.HasPassword,
		"updatedAt":   st.UpdatedAt,
	})
}

// passwordRemove DELETE —— body: {currentPassword}；未设置密码时幂等成功，
// 没有 Passkey 时不得移除（否则账号再没有任何登录方式）→ 409。
func (h *authHandler) passwordRemove(w http.ResponseWriter, r *http.Request, uid string) {
	var req struct {
		CurrentPassword string `json:"currentPassword"`
	}
	// body 可缺：未设置密码时移除是幂等的，前端可能根本不带 body。
	// 但「有 body 却不是 JSON」要报错（不再 `_ =` 静默丢弃，#615）。
	if err := readOptionalJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "请求体解析失败")
		return
	}
	if err := h.svc.RemovePassword(uid, req.CurrentPassword); err != nil {
		if errors.Is(err, auth.ErrLastCredential) {
			writeErr(w, 409, err.Error())
			return
		}
		// 当前密码错 / 用户不存在 / 数据异常：统一 400（契约对 DELETE 只定义了 400/409）。
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "hasPassword": false})
}

// 恢复码：recoveryLogin POST /v1/auth/recovery/login —— username + code → 会话 Cookie，成功后
// 该码作废。限速 10/min/IP + 10/min/username（小写），超限 429 + Retry-After（见 ratelimit.go）。
func (h *authHandler) recoveryLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	// IP 限速先于读 body，挡住空请求洪泛。
	if rateLimited(w, h.rl.recoveryLoginIP, clientIP(r)) {
		return
	}
	var req struct {
		Username string `json:"username"`
		Code     string `json:"code"`
	}
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "缺少 username 或 code")
		return
	}
	if req.Username == "" || req.Code == "" {
		writeErr(w, 400, "缺少 username 或 code")
		return
	}
	// per-username 防分布式撞库；key 小写，避免大小写变体绕过。
	if rateLimited(w, h.rl.recoveryLoginUser, strings.ToLower(req.Username)) {
		return
	}
	sessID, err := h.svc.LoginWithRecoveryCode(req.Username, req.Code, auth.DeviceNameFromUA(r.UserAgent()))
	if err != nil {
		slog.Warn("recovery login failed",
			"event", "auth.recovery.login_fail",
			"ip", clientIP(r),
			"request_id", logging.RequestID(r.Context()),
			"error", err.Error(),
		)
		// 账户禁用用 401；其余统一 401（不区分用户/码错误）。
		writeErr(w, 401, auth.UserMessage(err))
		return
	}
	h.svc.Sessions().SetCookie(w, sessID)
	slog.Info("recovery login success",
		"event", "auth.recovery.login_success",
		"ip", clientIP(r),
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// recoveryRegenerate POST /v1/auth/recovery/regenerate —— 需登录 + 一次身份复核（#598⑤）：光有会话 Cookie 就能作废机主全部恢复码。
func (h *authHandler) recoveryRegenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	var req struct {
		CurrentPassword string `json:"currentPassword"`
		StepUpToken     string `json:"stepUpToken"`
	}
	if err := readOptionalJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "请求体解析失败")
		return
	}
	st, err := h.svc.PasswordStatus(uid)
	if err != nil {
		writeInternal(w, err)
		return
	}
	// 复核材料必须是本会话之前已存在的因子：本会话里新设的密码 / 新登记的 Passkey 只能证明握着会话（#598⑤ review）。
	sessionStart := auth.SessionStartFromContext(r.Context())
	if st.HasPassword {
		if rateLimited(w, h.rl.stepUpPasswordIP, clientIP(r)) {
			return
		}
		if rateLimited(w, h.rl.stepUpPasswordUser, uid) {
			return
		}
		if err := h.svc.VerifyPasswordForStepUp(uid, req.CurrentPassword, sessionStart); err != nil {
			slog.Warn("recovery regenerate step-up rejected",
				"event", "auth.recovery.regenerate.stepup_rejected",
				"method", "password",
				"user_id", uid,
				"ip", clientIP(r),
			)
			writeErr(w, 403, auth.UserMessage(err))
			return
		}
	} else if err := h.svc.ConsumeStepUp(uid, req.StepUpToken); err != nil {
		slog.Warn("recovery regenerate step-up rejected",
			"event", "auth.recovery.regenerate.stepup_rejected",
			"method", "passkey",
			"user_id", uid,
			"ip", clientIP(r),
		)
		writeErr(w, 403, auth.UserMessage(auth.ErrStepUpRequired))
		return
	}
	codes, err := h.svc.RegenerateRecoveryCodes(uid)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if codes == nil {
		codes = []string{}
	}
	slog.Info("recovery codes regenerated",
		"event", "auth.recovery.regenerated",
		"user_id", uid,
		"count", len(codes),
	)
	writeJSON(w, 200, map[string]any{"ok": true, "recoveryCodes": codes})
}

func (h *authHandler) stepUpOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	opts, err := h.svc.BeginStepUpAssertion(uid)
	if err != nil {
		if errors.Is(err, auth.ErrNoPasskey) || errors.Is(err, auth.ErrUserNotFound) {
			writeErr(w, 400, auth.UserMessage(err))
			return
		}
		writeInternal(w, err)
		return
	}
	writeJSON(w, 200, opts)
}

// stepUpAssertion POST /v1/auth/stepup/passkey —— 需登录；断言必须来自本会话之前的 Passkey（#598⑤ review）。
func (h *authHandler) stepUpAssertion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	token, err := h.svc.FinishStepUpAssertion(uid, r, auth.SessionStartFromContext(r.Context()))
	if err != nil {
		slog.Warn("stepup assertion rejected",
			"event", "auth.stepup.assertion_rejected",
			"user_id", uid,
			"ip", clientIP(r),
		)
		writeErr(w, 403, auth.UserMessage(err))
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "stepUpToken": token})
}

// recoveryStatus GET /v1/auth/recovery/status —— 需登录；返回未用码数量（不含明文）。
func (h *authHandler) recoveryStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	n, err := h.svc.RecoveryStatus(uid)
	if err != nil {
		writeInternal(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"unusedCount": n, "hasCodes": n > 0})
}
