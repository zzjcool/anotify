package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzjcool/anotify/internal/store"
)

// SessionCookieName 是会话 Cookie 名。
const SessionCookieName = "anotify_session"

func writeAuthError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	body, err := json.Marshal(struct {
		Error string `json:"error"`
	}{Error: message})
	if err != nil {
		slog.Warn("auth: marshal error body failed",
			"event", "auth.error_body.marshal_failed",
			"error", err.Error(),
		)
		return
	}
	if _, err := w.Write(body); err != nil {
		slog.Warn("auth: write error body failed",
			"event", "auth.error_body.write_failed",
			"error", err.Error(),
		)
	}
}

// ctxKey 是 request context 的私有键类型。
type ctxKey string

// ctxUserID 是注入 context 的 userID 键。
const ctxUserID ctxKey = "anotify.userID"

const ctxSessionStart ctxKey = "anotify.sessionStart"

const ctxClientIP ctxKey = "anotify.clientIP"

// UserIDFromContext 从 context 取 userID（未登录返回空串）。
func UserIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(ctxUserID).(string); ok && v != "" {
		return v
	}
	if p, ok := ctx.Value(ctxPrincipal).(*Principal); ok && p != nil && p.Kind == PrincipalSession {
		return p.UserID
	}
	return ""
}

// WithUserID 把 userID 注入 context 并返回新 context。
// 供会话中间件注入登录身份；也可在测试中直接构造已鉴权 context。
func WithUserID(ctx context.Context, userID string) context.Context {
	return withUserID(ctx, userID)
}

func WithClientIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, ctxClientIP, ip)
}

func clientIPFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(ctxClientIP).(string); ok {
		return v
	}
	return ""
}

// withUserID 把 userID 注入 context。
func withUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, ctxUserID, userID)
}

// SessionStartFromContext 返回当前请求所用会话的创建时间（Unix 秒）；0 表示没有会话
// （API Key 入口）或无从得知。危险操作的复核判定用它区分「会话之前就有的凭据」与
// 「本会话里新造的凭据」（#598⑤ review：后者可被偷 Cookie 的人自己造出来）。
func SessionStartFromContext(ctx context.Context) int64 {
	if v, ok := ctx.Value(ctxSessionStart).(int64); ok {
		return v
	}
	if p, ok := ctx.Value(ctxPrincipal).(*Principal); ok && p != nil && p.Kind == PrincipalSession {
		return p.SessionStart
	}
	return 0
}

func withSession(ctx context.Context, p *Principal) context.Context {
	ctx = WithPrincipal(ctx, p)
	ctx = context.WithValue(ctx, ctxUserID, p.UserID)
	return context.WithValue(ctx, ctxSessionStart, p.SessionStart)
}

// 会话鉴权链的三种失败（文案与改造前逐字一致，e2e 可能锁着它们）。
var (
	// errSessionInvalid：会话不存在 / DB 查询失败 / 用户查不到（一律按未登录处理，不泄露细节）。
	errSessionInvalid = errors.New("auth: 会话无效")
	// errSessionExpired：会话本身已过期。
	errSessionExpired = errors.New("auth: 会话已过期")
	// errSessionDisabled：会话有效但账户已被禁用（需额外清 Cookie，文案与其它 401 不同）。
	errSessionDisabled = errors.New("账户已被禁用")
)

// SessionManager 管理登录会话（签发/校验/吊销）。
//
// 鉴权热路径上还带一层进程内会话缓存 + last_seen 写入节流（#241），
// 设计与取舍见 session_cache.go。
type SessionManager struct {
	db     *store.DB
	ttl    time.Duration
	secure bool

	// cacheTTL 是会话缓存有效期。<= 0 表示缓存关闭（每个请求都查库）。
	cacheTTL time.Duration
	// touchInterval 是 last_seen 的最小落库间隔。
	touchInterval time.Duration

	mu     sync.RWMutex
	cache  map[string]*sessEntry // key: sessionID；nil 表示缓存关闭
	hits   atomic.Uint64
	misses atomic.Uint64

	// touchWrites 统计「节流放行了多少次 last_seen 写库」（观测 + 测试用，见 TouchWriteCount）。
	touchWrites atomic.Uint64
}

// NewSessionManager 构造会话管理器（缓存 TTL / 节流间隔用默认值）。
func NewSessionManager(db *store.DB, ttl time.Duration, secure bool) *SessionManager {
	return NewSessionManagerTuned(db, ttl, secure, defaultSessionCacheTTL)
}

// NewSessionManagerTuned 构造会话管理器并显式指定会话缓存 TTL（env 接线的注入点）。
//
// cacheTTL < 0 表示关闭缓存：所有请求走完整 DB 校验（排障/对齐旧行为用）。
// cacheTTL == 0 按契约「0 = 用默认」处理，等价于 NewSessionManager。
func NewSessionManagerTuned(db *store.DB, ttl time.Duration, secure bool, cacheTTL time.Duration) *SessionManager {
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}
	if cacheTTL == 0 {
		cacheTTL = defaultSessionCacheTTL
	}
	m := &SessionManager{
		db:            db,
		ttl:           ttl,
		secure:        secure,
		cacheTTL:      cacheTTL,
		touchInterval: defaultTouchInterval,
	}
	if cacheTTL > 0 {
		m.cache = make(map[string]*sessEntry)
	}
	return m
}

// HashSessionToken 返回会话令牌的十六进制 sha256。
//
// 这是库里保存、缓存里当 key、日志里允许出现前缀的**唯一**形式（#589）：
// 32 字节随机令牌不需要慢哈希（没有可被枚举的候选集），sha256 足够；
// 反过来，只要把明文写进数据库/缓存/日志，就等于多一份可用凭据。
func HashSessionToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Create 为某用户签发一个新会话。deviceName 从 UA 推断（如「Chrome · macOS」）。
//
// 返回值里有两件不同的东西：
//   - s.Token 是**凭据原文**，只应进 Set-Cookie（不落库、不记日志、不出 JSON）；
//   - s.ID 是可公开的会话标识（sess_…），列表接口/吊销路径/日志都可以出现。
//
// 两者拆开是 #589 的核心：会话 id 不再是令牌，于是「把列表 id 当 Cookie」不再能用。
func (m *SessionManager) Create(userID, deviceName string) (*store.Session, error) {
	return m.CreateWithSource(userID, deviceName, "", "")
}

func (m *SessionManager) CreateWithSource(userID, deviceName, ip, userAgent string) (*store.Session, error) {
	tok, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	s := &store.Session{
		ID:         store.NewSessionID(),  // 不透明公开 id；与令牌无关，猜不出也推算不出令牌
		Token:      tok,                   // 明文：仅用于 SetCookie
		TokenHash:  HashSessionToken(tok), // 落库的只有它
		UserID:     userID,
		DeviceName: deviceName,
		IP:         SanitizeRequesterIP(ip),
		UserAgent:  SanitizeUserAgent(userAgent),
		CreatedAt:  now.Unix(),
		ExpiresAt:  now.Add(m.ttl).Unix(),
		LastSeen:   now.Unix(),
	}
	if err := m.db.CreateSession(s); err != nil {
		return nil, err
	}
	return s, nil
}

func (m *SessionManager) ListByUser(ctx context.Context, userID string) ([]*store.Session, error) {
	return m.db.ListSessionsByUser(ctx, userID)
}

// Validate 校验会话令牌，返回会话（过期视为无效）。
//
// 参数是 Cookie 原文（不是公开 id）：先算哈希再按 token_hash 查行，库里没有明文可比。
//
// 注意：Validate 直接查库、不走会话缓存——它要返回完整 Session，而缓存只存 userID/expiresAt。
// 需要缓存加速的是中间件热路径（见 Middleware/authSession）。
func (m *SessionManager) Validate(ctx context.Context, token string) (*store.Session, error) {
	s, err := m.db.GetSessionByTokenHash(ctx, HashSessionToken(token))
	if err != nil {
		return nil, errSessionInvalid
	}
	if time.Now().Unix() > s.ExpiresAt {
		return nil, errSessionExpired
	}
	return s, nil
}

// Revoke 吊销一个会话（参数是 Cookie 原文），并同步失效其缓存条目。
//
// 顺序有讲究：必须 DB 删除成功之后才删缓存。DB 删除失败时会话仍然有效，
// 此时清缓存只会白丢性能（下一次请求照样能查回这个会话）。
// Revoke 按公开 id 吊销一条会话（列表里的那条）。
func (m *SessionManager) Revoke(ctx context.Context, id string) error {
	s, err := m.db.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if err := m.db.DeleteSession(id); err != nil {
		return err
	}
	m.InvalidateSession(s.TokenHash)
	return nil
}

func (m *SessionManager) RevokeOthers(ctx context.Context, userID, token string) (int64, error) {
	if token == "" {
		return 0, errSessionInvalid
	}
	n, err := m.db.DeleteSessionsByUserExceptTokenHash(ctx, userID, HashSessionToken(token))
	if err != nil {
		return 0, err
	}
	m.InvalidateUser(userID)
	return n, nil
}

// RevokeToken 按 Cookie 原文登出（手上没有公开 id）。
func (m *SessionManager) RevokeToken(token string) error {
	key := HashSessionToken(token)
	if err := m.db.DeleteSessionByTokenHash(key); err != nil {
		return err
	}
	m.InvalidateSession(key)
	return nil
}

func (m *SessionManager) sessionCookie(value string, expires time.Time) *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   m.secure,
		SameSite: http.SameSiteLaxMode,
		Expires:  expires,
	}
}

// SetCookie 把会话令牌原文写入 httpOnly Cookie。
//
// 这是令牌唯一离开服务端的地方（#589）：数据库只存哈希、列表接口只回公开 id、
// 日志只记公开 id 或哈希前缀。
func (m *SessionManager) SetCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, m.sessionCookie(token, time.Now().Add(m.ttl)))
}

// ClearCookie 清除会话 Cookie。
//
// 属性必须与 SetCookie **逐项一致**（同一个 sessionCookie），否则浏览器会认为是两个
// 不同的 cookie：值清不掉，但服务端 session 已经删了 → 用户卡在“已登录但天天 401”
// （#624）。清 Cookie 靠空 Value + MaxAge<0（Max-Age 优先于 Expires）。
func (m *SessionManager) ClearCookie(w http.ResponseWriter) {
	c := m.sessionCookie("", time.Now().Add(-time.Hour))
	c.MaxAge = -1
	http.SetCookie(w, c)
}

// Middleware 校验会话 Cookie，把 userID 注入 request context。
//
// 未登录/会话无效时返回 401，体是 AuthError 形状（`{"error":…}`）：api/auth.yaml 规定
// 中间件产生的 401 是 AuthError401，handler 产生的才是 Status401。writeAuthError 用
// json.Marshal 而不是 http.Error / json.Encoder：前者发 text/plain，后者补尾随换行（#806）。
func (m *SessionManager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(SessionCookieName)
		if err != nil || c.Value == "" {
			slog.Debug("session cookie missing",
				"event", "auth.session.invalid",
				"reason", "missing_cookie",
				"path", r.URL.Path,
			)
			writeAuthError(w, http.StatusUnauthorized, "未登录")
			return
		}
		// 会话校验走缓存热路径：命中时 0 次 DB 往返，未命中才 GetSession+GetUserByID。
		// 用户禁用判定在 authSession 里（DB 读错误必须 fail-closed，不再静默放行）。
		id, entry, err := m.authSession(r.Context(), c.Value)
		if err != nil {
			if errors.Is(err, errSessionDisabled) {
				slog.Warn("session user disabled",
					"event", "auth.session.disabled",
					"user_id", id.userID,
					"path", r.URL.Path,
				)
				m.ClearCookie(w)
				writeAuthError(w, http.StatusUnauthorized, "账户已被禁用，请联系管理员")
				return
			}
			slog.Warn("session invalid",
				"event", "auth.session.invalid",
				"reason", err.Error(),
				"path", r.URL.Path,
			)
			writeAuthError(w, http.StatusUnauthorized, err.Error())
			return
		}
		// 刷新活跃时间：touchInterval 内（默认 60s 窗口）最多落库一次，
		// 不再让每个请求都背一个同步 UPDATE 写事务。条件键是令牌的哈希（见 touchSession）。
		m.touchSession(HashSessionToken(c.Value), entry)
		p := &Principal{
			Kind:         PrincipalSession,
			UserID:       id.userID,
			Username:     id.username,
			SessionStart: id.sessionStart,
			Scopes:       ScopesForUserRole(id.role),
		}
		next.ServeHTTP(w, r.WithContext(withSession(r.Context(), p)))
	})
}

// randomToken 生成 URL 安全的随机串。
func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("auth: 随机数生成失败")
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// DeviceNameFromUA 从 User-Agent 推断设备名（如「Chrome · macOS」）。
// 用于登录会话、Passkey 凭证命名等，统一设备名格式。
func DeviceNameFromUA(ua string) string {
	ua = strings.ToLower(ua)

	// 浏览器
	browser := "Browser"
	switch {
	case strings.Contains(ua, "edg/"):
		browser = "Edge"
	case strings.Contains(ua, "chrome/") || strings.Contains(ua, "crios"):
		browser = "Chrome"
	case strings.Contains(ua, "firefox/") || strings.Contains(ua, "fxios"):
		browser = "Firefox"
	case strings.Contains(ua, "safari/") && !strings.Contains(ua, "chrome"):
		browser = "Safari"
	}

	// 操作系统
	osName := "Unknown OS"
	switch {
	case strings.Contains(ua, "iphone") || strings.Contains(ua, "ipad"):
		osName = "iOS"
	case strings.Contains(ua, "mac os") || strings.Contains(ua, "macintosh"):
		osName = "macOS"
	case strings.Contains(ua, "windows"):
		osName = "Windows"
	case strings.Contains(ua, "android"):
		osName = "Android"
	case strings.Contains(ua, "linux"):
		osName = "Linux"
	}

	return browser + " · " + osName
}
