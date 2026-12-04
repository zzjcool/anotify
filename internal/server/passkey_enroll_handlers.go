package server

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

const enrollNonceHeader = "X-Enroll-Nonce"

// passkeyEnrollHandler 处理 /v1/passkey-enroll/sessions/* 端点族。
type passkeyEnrollHandler struct {
	mgr *auth.PasskeyEnrollManager
	db  *store.DB
	rl  *rateLimiters
	svc *auth.Service
}

type enrollCreateReq struct {
	DeviceName string `json:"deviceName"`
}

type enrollCreateResp struct {
	SessionID    string `json:"sessionId"`
	Secret       string `json:"secret"`     // 仅供旧设备持有，不进二维码/链接
	KnockNonce   string `json:"knockNonce"` // 敲门凭证：只应进授权链接的 fragment（#625）
	UserCode     string `json:"userCode"`
	AuthURL      string `json:"authUrl"`
	PollInterval int    `json:"pollInterval"`
	ExpiresAt    int64  `json:"expiresAt"`
	Kind         string `json:"kind"`
}

// enrollAnonView 是匿名 lookup 返回的最小视图（不含密钥/用户ID）。
type enrollAnonView struct {
	SessionID     string `json:"sessionId"`
	Status        string `json:"status"`
	InitiatorName string `json:"initiatorName,omitempty"` // 所有状态都回（建会话时已存发起者）
	DeviceHint    string `json:"deviceHint,omitempty"`    // 仅 requested/approved/consumed
	UserCode      string `json:"userCode,omitempty"`
	ExpiresAt     int64  `json:"expiresAt"`
}

type enrollWatchResp struct {
	Status             string `json:"status"`
	DeviceHint         string `json:"deviceHint,omitempty"`
	UserCode           string `json:"userCode,omitempty"`
	CreatedAt          int64  `json:"createdAt"`
	RequesterIP        string `json:"requesterIp,omitempty"`
	RequesterUserAgent string `json:"requesterUserAgent,omitempty"`
	ExpiresAt          int64  `json:"expiresAt"`
}

type enrollPollResp struct {
	Status             string `json:"status"`
	AttestationOptions any    `json:"attestationOptions,omitempty"`
	RegistrationToken  string `json:"registrationToken,omitempty"`
	InitiatorName      string `json:"initiatorName,omitempty"`
}

type enrollRequestReq struct {
	DeviceHint string `json:"deviceHint"`
	KnockNonce string `json:"knockNonce"`
}

type enrollRequestResp struct {
	Secret   string `json:"secret"`
	UserCode string `json:"userCode,omitempty"`
}

type enrollApproveReq struct {
	CurrentPassword string `json:"currentPassword"`
	StepUpToken     string `json:"stepUpToken"`
}

// ServeHTTP 路由 /v1/passkey-enroll/sessions*。
// mux 已按 method+path 注册到具体方法，此处兜底。
func (h *passkeyEnrollHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	writeErr(w, 405, "method not allowed")
}

// create 旧设备发起授权会话（需登录 Cookie）。
func (h *passkeyEnrollHandler) create(w http.ResponseWriter, r *http.Request) {
	var req enrollCreateReq
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "请求体解析失败")
		return
	}
	uid := auth.UserIDFromContext(r.Context())
	created, err := h.mgr.CreateSession(uid, req.DeviceName)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidParam) {
			writeErr(w, 400, err.Error())
			return
		}
		writeInternal(w, err)
		return
	}
	writeJSON(w, 200, enrollCreateResp{
		SessionID:    created.SessionID,
		Secret:       created.Secret,
		KnockNonce:   created.KnockNonce,
		UserCode:     auth.FormatUserCode(created.UserCode),
		AuthURL:      enrollAuthURL(r, created.SessionID, created.KnockNonce),
		PollInterval: created.PollInterval,
		ExpiresAt:    created.ExpiresAt,
		Kind:         store.CliAuthKindPasskey,
	})
	slog.Info("enroll session created",
		"event", "enroll.session.created",
		"session_id", created.SessionID,
		"user_id", auth.UserIDFromContext(r.Context()),
	)
}

// lookup 匿名按 ID 查会话（IP 限速）。
func (h *passkeyEnrollHandler) lookup(w http.ResponseWriter, r *http.Request, id string) {
	if rateLimited(w, h.rl.enrollLookup, clientIP(r)) {
		return
	}
	s, err := h.mgr.GetByID(id)
	if err != nil {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	// 校验 kind=passkey（防 apikey-kind 会话调 enroll 端点）
	if s.Kind != store.CliAuthKindPasskey {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	writeJSON(w, 200, h.toEnrollAnonView(s))
}

// byCode 匿名按短码查会话（IP 限速 10/min）。
func (h *passkeyEnrollHandler) byCode(w http.ResponseWriter, r *http.Request) {
	if rateLimited(w, h.rl.enrollLookup, clientIP(r)) {
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		writeErr(w, 400, "缺少 code 参数")
		return
	}
	s, err := h.mgr.GetByCode(code)
	if err != nil {
		// 防枚举：统一错误文案
		writeErr(w, 404, "授权码无效或已过期")
		return
	}
	if s.Kind != store.CliAuthKindPasskey {
		writeErr(w, 404, "授权码无效或已过期")
		return
	}
	writeJSON(w, 200, h.toEnrollAnonView(s))
}

// knock 新设备敲门（匿名，IP 限速）：pending→requested，返回 secret。
func (h *passkeyEnrollHandler) knock(w http.ResponseWriter, r *http.Request, id string) {
	if rateLimited(w, h.rl.enrollKnock, clientIP(r)) {
		return
	}
	var req enrollRequestReq
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "请求体解析失败")
		return
	}
	secret, err := h.mgr.RequestKnock(id, req.DeviceHint, req.KnockNonce, clientIP(r), r.UserAgent())
	if err != nil {
		h.writeEnrollErr(w, r, id, err)
		return
	}
	// 只记录裁剪后的自报信息：deviceHint 来自匿名客户端，原样写日志等于允许伪造日志行
	slog.Info("enroll session requested",
		"event", "enroll.session.requested",
		"session_id", id,
		"ip", clientIP(r),
		"device_hint", auth.SanitizeDeviceHint(req.DeviceHint),
	)
	resp := enrollRequestResp{Secret: secret}
	if s, err := h.mgr.GetByID(id); err == nil {
		resp.UserCode = auth.FormatUserCode(s.UserCode)
	}
	writeJSON(w, 200, resp)
}

// watch 旧设备轮询（需登录 Cookie，属主校验）。
func (h *passkeyEnrollHandler) watch(w http.ResponseWriter, r *http.Request, id string) {
	uid := auth.UserIDFromContext(r.Context())
	// 属主校验先于惰性过期迁移：非发起者一律 404，且不会替别人的会话推进状态机。
	s, err := h.mgr.GetByIDAsOwner(id, uid)
	if err != nil {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	if s.Kind != store.CliAuthKindPasskey {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	writeJSON(w, 200, enrollWatchResp{
		Status:             s.Status,
		DeviceHint:         s.DeviceHint,
		UserCode:           auth.FormatUserCode(s.UserCode),
		CreatedAt:          s.CreatedAt,
		RequesterIP:        s.RequesterIP,
		RequesterUserAgent: s.RequesterUA,
		ExpiresAt:          s.ExpiresAt,
	})
}

// poll 新设备轮询（匿名，secret 门控，按 session 限速）。
func (h *passkeyEnrollHandler) poll(w http.ResponseWriter, r *http.Request, id string) {
	if !pollG.allow(id) {
		w.Header().Set("Retry-After", "2")
		writeErr(w, 429, "轮询过于频繁，请稍后再试")
		return
	}
	secret := r.URL.Query().Get("secret")
	res, err := h.mgr.Poll(id, secret)
	if err != nil {
		if errors.Is(err, auth.ErrUnauthorized) {
			slog.Warn("enroll poll secret invalid",
				"event", "enroll.poll.unauthorized",
				"session_id", id,
				"ip", clientIP(r),
			)
			writeErr(w, 401, "secret 无效")
			return
		}
		if errors.Is(err, auth.ErrInvalidParam) {
			// kind guard：apikey-kind 会话不得走 enroll poll
			writeErr(w, 403, "会话类型不匹配")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "授权会话不存在或已过期")
			return
		}
		writeInternal(w, err)
		return
	}
	resp := enrollPollResp{Status: res.Status}
	if res.Status == store.CliAuthApproved && res.RegistrationToken != "" {
		resp.AttestationOptions = res.AttestationOptions
		resp.RegistrationToken = res.RegistrationToken
		resp.InitiatorName = res.InitiatorName
	}
	writeJSON(w, 200, resp)
}

// approve 旧设备批准（requested→approved）。批准 = 用会话给账号加登录凭据，
// 所以和补建 Passkey 一样要先过复核（#598⑤ review）。
func (h *passkeyEnrollHandler) approve(w http.ResponseWriter, r *http.Request, id string) {
	uid := auth.UserIDFromContext(r.Context())
	if err := h.mgr.Approvable(id, uid); err != nil {
		h.writeEnrollErr(w, r, id, err)
		return
	}
	var req enrollApproveReq
	if err := readOptionalJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "请求体解析失败")
		return
	}
	if req.CurrentPassword != "" {
		if rateLimited(w, h.rl.stepUpPasswordIP, clientIP(r)) {
			return
		}
		if rateLimited(w, h.rl.stepUpPasswordUser, uid) {
			return
		}
	}
	proven, err := h.svc.VerifyCredentialChangeProof(uid, req.CurrentPassword, req.StepUpToken, auth.SessionStartFromContext(r.Context()))
	if err != nil {
		slog.Warn("enroll approve step-up rejected",
			"event", "enroll.session.approve_stepup_rejected",
			"session_id", id,
			"user_id", uid,
			"ip", clientIP(r),
		)
		writeErr(w, 403, auth.UserMessage(err))
		return
	}
	if !proven {
		// 标记必须先于状态迁移（fail-closed）：迁移后再标，一次写库失败就产出一个能在
		// 新会话里当复核材料的凭据。它前面的 Approvable 已经验过属主/kind/过期/状态，
		// 所以这里只剩「同一会话被别人抢先迁移」的竞争；那一刻 proven=false 说明账号确实
		// 没有任何因子，标记本身仍然属实（#890）。
		if err := h.svc.MarkBootstrapOnly(uid); err != nil {
			writeInternal(w, err)
			return
		}
	}
	if err := h.mgr.Approve(id, uid); err != nil {
		h.writeEnrollErr(w, r, id, err)
		return
	}
	slog.Info("enroll session approved",
		"event", "enroll.session.approved",
		"session_id", id,
		"user_id", uid,
	)
	writeJSON(w, 200, map[string]string{"status": store.CliAuthApproved})
}

// deny 旧设备拒绝（需登录 Cookie，只有发起者可拒绝，requested→denied）。
func (h *passkeyEnrollHandler) deny(w http.ResponseWriter, r *http.Request, id string) {
	uid := auth.UserIDFromContext(r.Context())
	err := h.mgr.Deny(id, uid)
	if err != nil {
		h.writeEnrollErr(w, r, id, err)
		return
	}
	slog.Info("enroll session denied",
		"event", "enroll.session.denied",
		"session_id", id,
		"user_id", uid,
	)
	writeJSON(w, 200, map[string]string{"status": store.CliAuthDenied})
}

// complete 新设备提交 attestation（匿名，registrationToken 门控）。
// 注意：不能预读 body，go-webauthn 的 FinishRegistration 直接从 r.Body 解析。
// 因此先从 query/单独 body 取 registrationToken 和 name，然后让 FinishRegistration 读 body。
// 实际上 complete 的 body 就是裸 attestation JSON，registrationToken 和 name 从 query 取。
func (h *passkeyEnrollHandler) complete(w http.ResponseWriter, r *http.Request, id string) {
	if rateLimited(w, h.rl.enrollComplete, clientIP(r)) {
		return
	}
	regToken := r.URL.Query().Get("registrationToken")
	if regToken == "" {
		writeErr(w, 400, "缺少 registrationToken")
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = "新设备"
	}
	result, err := h.mgr.Complete(id, regToken, name, r)
	if err != nil {
		if errors.Is(err, auth.ErrUnauthorized) {
			slog.Warn("enroll complete token invalid",
				"event", "enroll.complete.fail",
				"session_id", id,
				"ip", clientIP(r),
				"reason", "registrationToken invalid",
			)
			writeErr(w, 401, "registrationToken 无效")
			return
		}
		if errors.Is(err, auth.ErrAlreadyConsumed) {
			writeErr(w, 409, "会话已完成，不可重复提交")
			return
		}
		if errors.Is(err, auth.ErrAlreadyTerminal) {
			// 状态不对（expired/denied 等）→ 409 带当前 status
			h.writeEnrollErr(w, r, id, err)
			return
		}
		// FinishEnrollCredential 失败（attestation 无效/无法解析）→ 400
		slog.Warn("enroll complete failed",
			"event", "enroll.complete.fail",
			"session_id", id,
			"ip", clientIP(r),
			"error", err.Error(),
		)
		writeErr(w, 400, "凭证创建失败："+err.Error())
		return
	}
	slog.Info("enroll session consumed",
		"event", "enroll.session.consumed",
		"session_id", id,
		"passkey_id", result.PasskeyID,
	)
	writeJSON(w, 200, map[string]any{"ok": true, "passkeyId": result.PasskeyID})
}

// cancel 旧设备取消会话（需登录 Cookie，属主校验）。
func (h *passkeyEnrollHandler) cancel(w http.ResponseWriter, r *http.Request, id string) {
	uid := auth.UserIDFromContext(r.Context())
	s, err := h.mgr.GetByIDAsOwner(id, uid)
	if err != nil {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	if s.Kind != store.CliAuthKindPasskey {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	if err := h.mgr.Delete(id, uid); err != nil {
		writeInternal(w, err)
		return
	}
	slog.Info("enroll session cancelled",
		"event", "enroll.session.cancelled",
		"session_id", id,
		"user_id", uid,
	)
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// qr 渲染 ASCII 二维码（匿名，IP 限速 + 敲门 nonce 门控）。
func (h *passkeyEnrollHandler) qr(w http.ResponseWriter, r *http.Request, id string) {
	if rateLimited(w, h.rl.qr, clientIP(r)) {
		return
	}
	s, err := h.mgr.GetByID(id)
	if err != nil {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	if s.Kind != store.CliAuthKindPasskey {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	knockNonce := r.Header.Get(enrollNonceHeader)
	if !auth.VerifyKnockNonce(knockNonce, s.KnockNonceHash) {
		writeErr(w, 403, "配对码无效，请重新发起")
		return
	}
	url := enrollAuthURL(r, s.ID, knockNonce)
	ascii, err := renderQRASCII(url)
	if err != nil {
		writeErr(w, 500, "二维码生成失败")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	_, _ = w.Write([]byte(ascii))
}

// toEnrollAnonView 构造匿名视图（不含密钥、user_id）。
// initiatorName 在所有状态都返回（建会话时已存 user_id），
// 使新设备在 pending 态就能看到「给哪个账号加设备」。
func (h *passkeyEnrollHandler) toEnrollAnonView(s *store.CliAuthSession) enrollAnonView {
	v := enrollAnonView{
		SessionID:     s.ID,
		Status:        s.Status,
		UserCode:      auth.FormatUserCode(s.UserCode),
		ExpiresAt:     s.ExpiresAt,
		InitiatorName: h.initiatorName(s),
	}
	// requested 后才有 deviceHint
	if s.Status == store.CliAuthRequested || s.Status == store.CliAuthApproved || s.Status == store.CliAuthConsumed {
		v.DeviceHint = s.DeviceHint
	}
	return v
}

// initiatorName 查发起者显示名（建会话时写入的 s.UserID，批准不会改写）。
// 匿名视图不返回 user_id，仅返回 displayName/username 供新设备核对「给哪个账号加 Passkey」。
func (h *passkeyEnrollHandler) initiatorName(s *store.CliAuthSession) string {
	if s.UserID == "" {
		return ""
	}
	u, err := h.db.GetUserByID(s.UserID)
	if err != nil {
		return ""
	}
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

func (h *passkeyEnrollHandler) writeEnrollErr(w http.ResponseWriter, r *http.Request, id string, err error) {
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, auth.ErrNotOwner) {
		writeErr(w, 404, "授权会话不存在或已过期")
		return
	}
	if errors.Is(err, auth.ErrKnockNonce) {
		writeErr(w, 403, "配对码无效：请用旧设备上的二维码或完整链接重新打开")
		return
	}
	if errors.Is(err, auth.ErrInvalidParam) {
		writeErr(w, 400, err.Error())
		return
	}
	if errors.Is(err, auth.ErrAlreadyTerminal) {
		s, fetchErr := h.mgr.GetByID(id)
		if fetchErr != nil {
			writeErr(w, 404, "授权会话不存在或已过期")
			return
		}
		writeJSON(w, 409, map[string]string{"status": s.Status})
		return
	}
	writeInternal(w, err)
}

// enrollAuthURL 构造授权链接：<scheme>://<host>/passkey-enroll.html?s=<sessionId>#n=<knockNonce>
func enrollAuthURL(r *http.Request, sessionID, knockNonce string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if xfp := r.Header.Get("X-Forwarded-Proto"); xfp != "" {
		if i := strings.Index(xfp, ","); i >= 0 {
			xfp = strings.TrimSpace(xfp[:i])
		}
		if xfp == "https" || xfp == "http" {
			scheme = xfp
		}
	}
	u := scheme + "://" + r.Host + "/passkey-enroll.html?s=" + sessionID
	if knockNonce != "" {
		u += "#n=" + knockNonce
	}
	return u
}
