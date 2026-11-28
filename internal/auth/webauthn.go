// Package auth 提供 Anotify 的认证能力：
// Passkey(WebAuthn) 注册/登录、会话管理、API Key 签发与校验（argon2id + scope）。
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/zzjcool/anotify/internal/store"
)

// ErrLoginUserUnavailable 是「按用户名登录 Passkey」对外的**唯一**失败说法。
//
// 为什么不区分原因（#618）：旧实现把三种情况分成了三种可见回答 ——
//   - 查无用户  → "auth: 用户不存在"
//   - 有用户但没凭证 → 库的原始错误 "begin login: Found no credentials for user"
//   - 有凭证 → 200 + options
//
// 前两条都是 400，于是把用户名喂给 login/options 就能逐个确认「这个账号在不在」。
// 现在「查无用户 / 没凭证 / 库故障」统一回这一句（状态码、文案、响应形状都相同），
// 具体的库错误只进日志。它的字面含义对两种情况都成立，不泄露存在性。
var ErrLoginUserUnavailable = errors.New("auth: 该用户名没有可用的 Passkey，登录失败")

// webAuthnUser 适配 store.User + 其凭证到 webauthn.User 接口。
type webAuthnUser struct {
	user        *store.User
	credentials []webauthn.Credential
}

func (u *webAuthnUser) WebAuthnID() []byte   { return []byte(u.user.ID) }
func (u *webAuthnUser) WebAuthnName() string { return u.user.Username }
func (u *webAuthnUser) WebAuthnDisplayName() string {
	if u.user.DisplayName != "" {
		return u.user.DisplayName
	}
	return u.user.Username
}
func (u *webAuthnUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

// Service 是认证服务，聚合 WebAuthn、会话、API Key。
type Service struct {
	wa   *webauthn.WebAuthn
	db   *store.DB
	sess *SessionManager
	keys *KeyManager

	// challenges 是匿名可写的一次性 challenge 表（容量 / 清扫见 challenge.go）。
	challenges *challengeStore
}

// Config 是 Relying Party 配置。
type Config struct {
	RPDisplayName string   // 如 "Anotify"
	RPID          string   // 如 "localhost" 或 "api.anotify.dev"
	RPOrigins     []string // 如 ["http://localhost:5699"]
	SessionTTL    time.Duration
	SecureCookie  bool

	// SessionCacheTTL 是会话验证结果的进程内缓存存活时间（#241）。
	//   >0 → 原值；0 → 用 auth 包的默认值（10s）；<0 → 关闭缓存（全走 DB）。
	// 为什么缓存 TTL 要能从外面调：它直接等价于「超管禁用用户后多久真正生效」
	// （并且所有失效钩子都在本进程内），部署方需要能根据合规要求自己选。
	SessionCacheTTL time.Duration

	// KeyCacheTTL 是 API Key 验证结果的进程内缓存存活时间（#227）。
	// 语义同上。revoke 由 KeyManager.RevokeKey 同步失效，TTL 只兜「绕过本进程的写路径」。
	KeyCacheTTL time.Duration
}

// NewService 构造认证服务。
func NewService(db *store.DB, cfg Config) (*Service, error) {
	wa, err := webauthn.New(&webauthn.Config{
		RPDisplayName: cfg.RPDisplayName,
		RPID:          cfg.RPID,
		RPOrigins:     cfg.RPOrigins,
	})
	if err != nil {
		return nil, fmt.Errorf("webauthn new: %w", err)
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 7 * 24 * time.Hour
	}
	s := &Service{
		wa:         wa,
		db:         db,
		sess:       NewSessionManagerTuned(db, cfg.SessionTTL, cfg.SecureCookie, cfg.SessionCacheTTL),
		keys:       NewKeyManagerTuned(db, cfg.KeyCacheTTL),
		challenges: newChallengeStore(maxChallenges),
	}
	return s, nil
}

// Sessions 暴露会话管理器。
func (s *Service) Sessions() *SessionManager { return s.sess }

// Keys 暴露 API Key 管理器。
func (s *Service) Keys() *KeyManager { return s.keys }

// GetUser 按 ID 取用户（/v1/auth/me 用）。
func (s *Service) GetUser(id string) (*store.User, error) { return s.db.GetUserByID(id) }

// storeChallenge 暂存 challenge。
func (s *Service) storeChallenge(key string, data webauthn.SessionData) {
	s.challenges.store(key, data)
}

// takeChallenge 取出并删除 challenge（一次性）。
func (s *Service) takeChallenge(key string) (webauthn.SessionData, error) {
	return s.challenges.take(key)
}

// loadWebAuthnUser 加载用户及其所有凭证，组装成 webauthn.User。
func (s *Service) loadWebAuthnUser(u *store.User) (*webAuthnUser, error) {
	pks, err := s.db.ListPasskeysByUser(u.ID)
	if err != nil {
		return nil, fmt.Errorf("load passkeys: %w", err)
	}
	creds := make([]webauthn.Credential, 0, len(pks))
	for _, p := range pks {
		cred, err := credentialFromStore(p)
		if err != nil {
			return nil, err
		}
		creds = append(creds, cred)
	}
	return &webAuthnUser{user: u, credentials: creds}, nil
}

// credentialFromStore 把 store.Passkey 还原成 webauthn.Credential。
// 我们只持久化 PublicKey / SignCount / Transports，其余按 webauthn 库要求最小填充。
func credentialFromStore(p *store.Passkey) (webauthn.Credential, error) {
	idBytes, err := decodeCredID(p.ID)
	if err != nil {
		return webauthn.Credential{}, fmt.Errorf("decode credential id: %w", err)
	}
	transports := make([]protocol.AuthenticatorTransport, 0, len(p.Transports))
	for _, t := range p.Transports {
		transports = append(transports, protocol.AuthenticatorTransport(t))
	}
	return webauthn.Credential{
		ID:        idBytes,
		PublicKey: p.PublicKey,
		Transport: transports,
		Flags:     webauthn.CredentialFlags{BackupEligible: p.BackupEligible},
		Authenticator: webauthn.Authenticator{
			SignCount: uint32(p.SignCount),
		},
	}, nil
}

// ---------- 注册 ----------

// BeginRegister 开始 Passkey 注册，返回 creation options（直接 JSON 给前端）。
// 若用户名已存在则报错（注册新用户）。
func (s *Service) BeginRegister(username, displayName string) (*protocol.CredentialCreation, error) {
	if _, err := s.db.GetUserByUsername(username); err == nil {
		return nil, errors.New("auth: 用户名已存在")
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// 用一个临时 user（尚未入库）生成 options；WebAuthnID 用即将创建的用户 ID。
	tmp := &store.User{ID: store.NewUserID(), Username: username, DisplayName: displayName}
	waUser := &webAuthnUser{user: tmp, credentials: nil}
	// 强制 resident key（可发现凭据）：免用户名登录（discoverable login）依赖它——
	// 认证器里存有 resident 凭据，登录时才能不输入用户名直接选择。
	creation, session, err := s.wa.BeginRegistration(waUser, webauthn.WithAuthenticatorSelection(
		protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationPreferred,
		},
	))
	if err != nil {
		return nil, fmt.Errorf("begin registration: %w", err)
	}
	// 暂存 challenge，key 用 username；tmp user id 也存进 session 的 UserID（库已做）。
	s.storeChallenge(regKey(username), *session)
	return creation, nil
}

// FinishRegister 完成注册：校验 attestation → 建 user + passkey + 会话 + 恢复码。
// 返回新会话 ID 与明文恢复码（仅此一次；调用方负责种 Cookie 并展示 codes）。
func (s *Service) FinishRegister(username string, r *http.Request) (sessionID string, recoveryCodes []string, err error) {
	session, err := s.takeChallenge(regKey(username))
	if err != nil {
		return "", nil, err
	}
	// 重建与 BeginRegister 一致的临时 user（ID 取自 session.UserID）。
	tmp := &store.User{ID: string(session.UserID), Username: username}
	waUser := &webAuthnUser{user: tmp, credentials: nil}
	cred, err := s.wa.FinishRegistration(waUser, session, r)
	if err != nil {
		return "", nil, fmt.Errorf("finish registration: %w", err)
	}
	// 建用户（若并发下已被创建则复用）。
	user, err := s.ensureRegisteredUser(r.Context(), tmp)
	if err != nil {
		return "", nil, err
	}
	// 存凭证。
	if err := s.saveCredential(user.ID, cred, "新设备"); err != nil {
		return "", nil, err
	}
	// 建会话。
	sess, err := s.sess.Create(user.ID, DeviceNameFromUA(r.UserAgent()))
	if err != nil {
		return "", nil, err
	}
	// 签发恢复码（明文仅此一次返回）。
	codes, err := s.IssueRecoveryCodes(user.ID)
	if err != nil {
		return "", nil, fmt.Errorf("auth: 签发恢复码失败: %w", err)
	}
	return sess.ID, codes, nil
}

// ensureRegisteredUser 把「刚校验完 attestation 的用户」落库：
// 已存在（同 ID 重复提交 / 并发注册同一条）则复用已有的行，否则建用户。
//
// 抽成独立方法是为了让「首用户 → admin」这条判定能在单测里被直接驱动：
// 真正的 FinishRegister 需要构造一份可验证的 attestation，成本高到没人会写并发用例。
func (s *Service) ensureRegisteredUser(ctx context.Context, u *store.User) (*store.User, error) {
	existing, err := s.db.GetUserByID(u.ID)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	u.CreatedAt = store.Now()
	// 首个注册的用户自动成为超级管理员：这条判定交给 RegisterUser，在它建用户的
	// **同一个事务**里完成（store.RoleAuto → 事务内 `SELECT COUNT(*)`，0 ⇒ admin）。
	//
	// 为什么不能让这里先查后写（旧实现就是那样）：UserCount() 与 RegisterUser() 是
	// 两次独立的**连接池操作**，中间没有事务。池只有 1 条连接时它们碰巧被串行化，
	// 于是写得像“对”的；#240 把池放开到 8（store.go defaultMaxOpenConns）之后这个
	// 不变量就不存在了 —— 两个并发首注册都读到 count=0，于是**双双拿到 admin**。
	// 造出两个互不知情的超管，是安全缺陷而不是排序问题。
	// （回归护栏：first_admin_test.go 的 TestConcurrentFirstRegister_ExactlyOneAdmin）
	u.Role = store.RoleAuto
	// 建用户 + `default` 命名空间 + 播种内置能力，**在同一个事务里**完成（#204 A1 / #207）。
	//
	// 与旧实现的语义差别（是加强，不是放宽）：旧路径是「CreateUser 先建好用户，
	// 再 EnsureOrgForUser 补救」，补救失败时用户已经落库，只能记日志、留一个没有
	// 命名空间的半成品（此后所有资源端点无处安放，而没人会发现）。RegisterUser 是
	// 原子的：建命名空间或播种失败会整体回滚，不会留下半成品用户 —— 所以这里把失败
	// 当成**致命错**返回给调用方让它重试注册，而不是继续往下签发一个空壳账号。
	ns, nerr := s.db.RegisterUser(ctx, u)
	if nerr != nil {
		slog.Error("register: register user with namespace failed",
			"event", "auth.register.namespace_failed",
			"user_id", u.ID,
			"error", nerr.Error(),
		)
		return nil, fmt.Errorf("auth: 注册失败（已回滚，未建用户）: %w", nerr)
	}
	slog.Info("register: namespace ready",
		"event", "auth.register.namespace_ready",
		"user_id", u.ID,
		"namespace_id", ns.ID,
	)
	if u.Role == store.RoleAdmin {
		slog.Info("first user promoted to admin",
			"event", "auth.register.first_admin",
			"user_id", u.ID,
			"username", u.Username,
		)
	}
	return u, nil
}

// ---------- 已登录用户补建凭证 ----------

// addCredKey 是「已登录用户补建凭证」的 challenge 暂存 key 命名空间，
// 与 reg:/login:/disc: 隔离，避免与注册新用户流程混淆。
func addCredKey(userID string) string { return "addcred:" + userID }

// BeginAddCredential 已登录用户补建一个 Passkey（不创建新用户，不新建会话）。
// userID 取自会话上下文。返回 creation options（直接 JSON 给前端）。
func (s *Service) BeginAddCredential(userID string) (*protocol.CredentialCreation, error) {
	user, err := s.db.GetUserByID(userID)
	if err != nil {
		return nil, fmt.Errorf("auth: 用户不存在: %w", err)
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil {
		return nil, err
	}
	creation, session, err := s.wa.BeginRegistration(waUser, webauthn.WithAuthenticatorSelection(
		protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationPreferred,
		},
	))
	if err != nil {
		return nil, fmt.Errorf("begin add credential: %w", err)
	}
	s.storeChallenge(addCredKey(userID), *session)
	return creation, nil
}

// FinishAddCredential 完成补建凭证：校验 attestation → 存凭证。不建会话（已登录）。
func (s *Service) FinishAddCredential(userID, name string, r *http.Request) error {
	session, err := s.takeChallenge(addCredKey(userID))
	if err != nil {
		return err
	}
	user, err := s.db.GetUserByID(userID)
	if err != nil {
		return fmt.Errorf("auth: 用户不存在: %w", err)
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil {
		return err
	}
	cred, err := s.wa.FinishRegistration(waUser, session, r)
	if err != nil {
		return fmt.Errorf("finish add credential: %w", err)
	}
	if name == "" {
		name = "新设备"
	}
	return s.saveCredential(userID, cred, name)
}

// ---------- 登录 ----------

// BeginLogin 开始 Passkey 登录（指定用户名）。返回 assertion options。
//
// 错误纪律（#618）：查无用户 / 有用户但没有凭证 / 库故障 一律 ErrLoginUserUnavailable，
// 文案与状态码完全相同 —— 否则 login/options 就是一个用户名枚举器。
// 原始原因只进日志（slog），不回给匿名调用方。
func (s *Service) BeginLogin(username string) (*protocol.CredentialAssertion, error) {
	user, err := s.db.GetUserByUsername(username)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Error("webauthn: begin login lookup failed",
				"event", "auth.login.lookup_failed",
				"error", err.Error(),
			)
		}
		return nil, ErrLoginUserUnavailable
	}
	if user.Disabled {
		return nil, errors.New("auth: 账户已被禁用")
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil {
		slog.Error("webauthn: begin login load credentials failed",
			"event", "auth.login.load_credentials_failed",
			"user_id", user.ID,
			"error", err.Error(),
		)
		return nil, ErrLoginUserUnavailable
	}
	if len(waUser.credentials) == 0 {
		// 没有凭证 = 这条登录路径对他不可用；与「查无用户」同一句（见 ErrLoginUserUnavailable）。
		return nil, ErrLoginUserUnavailable
	}
	assertion, session, err := s.wa.BeginLogin(waUser)
	if err != nil {
		slog.Error("webauthn: begin login failed",
			"event", "auth.login.begin_failed",
			"user_id", user.ID,
			"error", err.Error(),
		)
		return nil, ErrLoginUserUnavailable
	}
	s.storeChallenge(loginKey(username), *session)
	return assertion, nil
}

// FinishLogin 完成指定用户名的登录：校验 assertion → 建会话。
func (s *Service) FinishLogin(username string, r *http.Request) (sessionID string, err error) {
	user, err := s.db.GetUserByUsername(username)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Error("webauthn: finish login lookup failed",
				"event", "auth.login.lookup_failed",
				"error", err.Error(),
			)
		}
		return "", ErrLoginUserUnavailable
	}
	session, err := s.takeChallenge(loginKey(username))
	if err != nil {
		return "", err
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil {
		slog.Error("webauthn: finish login load credentials failed",
			"event", "auth.login.load_credentials_failed",
			"user_id", user.ID,
			"error", err.Error(),
		)
		return "", ErrLoginUserUnavailable
	}
	if len(waUser.credentials) == 0 {
		return "", ErrLoginUserUnavailable
	}
	cred, err := s.wa.FinishLogin(waUser, session, r)
	if err != nil {
		// 断言无效 / 认证器重放：文案是校验结果，不含账号存在性（login 是 401）。
		return "", fmt.Errorf("finish login: %w", err)
	}
	// 更新签名计数（防重放）。
	_ = s.db.UpdatePasskeySignCount(encodeCredID(cred.ID), int64(cred.Authenticator.SignCount), store.Now())
	sess, err := s.sess.Create(user.ID, DeviceNameFromUA(r.UserAgent()))
	if err != nil {
		return "", err
	}
	return sess.ID, nil
}

// BeginDiscoverableLogin 开始可发现（conditional / passkey）登录，无需用户名。
func (s *Service) BeginDiscoverableLogin(token string) (*protocol.CredentialAssertion, error) {
	assertion, session, err := s.wa.BeginDiscoverableLogin()
	if err != nil {
		return nil, fmt.Errorf("begin discoverable login: %w", err)
	}
	s.storeChallenge(discKey(token), *session)
	return assertion, nil
}

// lookupUserByHandle 是 FinishDiscoverableLogin 的 userHandle 定位逻辑，
// 抽出为独立方法以便单测（构造真实 WebAuthn assertion 成本高）。
// userHandle 失配（=认证器里残留过期/孤儿 Passkey）时打诊断日志并返回中性文案。
func (s *Service) lookupUserByHandle(userHandle []byte) (webauthn.User, error) {
	user, err := s.db.GetUserByID(string(userHandle))
	if err != nil {
		slog.Warn("discoverable login: stale user handle (orphan passkey)",
			"event", "auth.login.stale_user_handle",
			"user_handle_prefix", userHandlePrefix(userHandle),
		)
		return nil, errors.New("auth: 该 Passkey 未关联到任何账户，可能已失效，请尝试其他 Passkey 或重新注册")
	}
	return s.loadWebAuthnUser(user)
}

// FinishDiscoverableLogin 完成可发现登录：按 userHandle 定位用户并校验。
func (s *Service) FinishDiscoverableLogin(token string, r *http.Request) (sessionID string, err error) {
	session, err := s.takeChallenge(discKey(token))
	if err != nil {
		return "", err
	}
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		return s.lookupUserByHandle(userHandle)
	}
	waUser, cred, err := s.wa.FinishPasskeyLogin(handler, session, r)
	if err != nil {
		return "", fmt.Errorf("finish discoverable login: %w", err)
	}
	_ = s.db.UpdatePasskeySignCount(encodeCredID(cred.ID), int64(cred.Authenticator.SignCount), store.Now())
	sess, err := s.sess.Create(string(waUser.WebAuthnID()), DeviceNameFromUA(r.UserAgent()))
	if err != nil {
		return "", err
	}
	return sess.ID, nil
}

// ---------- Passkey 设备授权补建凭证（匿名） ----------

// enrollCredKey 是「Passkey 设备授权补建凭证」的 challenge 暂存 key 命名空间，
// 以 sessionId 为维度（不撞 addcred:<userID>），支持同一 user 并发 enroll。
func enrollCredKey(sessionID string) string { return "enroll:" + sessionID }

// BeginEnrollCredential 为已批准的 passkey-enroll 会话生成 WebAuthn creation options。
// target userID 取自 session.user_id（approve 时回填）。challenge key 绑 sessionId。
// 调用方负责校验 session 状态为 approved 且 kind=passkey。
func (s *Service) BeginEnrollCredential(sessionID, userID string) (*protocol.CredentialCreation, error) {
	user, err := s.db.GetUserByID(userID)
	if err != nil {
		return nil, fmt.Errorf("auth: 用户不存在: %w", err)
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil {
		return nil, err
	}
	creation, session, err := s.wa.BeginRegistration(waUser, webauthn.WithAuthenticatorSelection(
		protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationPreferred,
		},
	))
	if err != nil {
		return nil, fmt.Errorf("begin enroll credential: %w", err)
	}
	s.storeChallenge(enrollCredKey(sessionID), *session)
	return creation, nil
}

// FinishEnrollCredential 完成 Passkey 设备授权补建凭证：校验 attestation → 存凭证。
// challenge 从 enrollCredKey(sessionID) 取（一次性）。不建会话（匿名流程）。
// 调用方负责校验 registrationToken 并执行原子 consume。
func (s *Service) FinishEnrollCredential(sessionID, userID, name string, r *http.Request) error {
	session, err := s.takeChallenge(enrollCredKey(sessionID))
	if err != nil {
		return err
	}
	user, err := s.db.GetUserByID(userID)
	if err != nil {
		return fmt.Errorf("auth: 用户不存在: %w", err)
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil {
		return err
	}
	cred, err := s.wa.FinishRegistration(waUser, session, r)
	if err != nil {
		return fmt.Errorf("finish enroll credential: %w", err)
	}
	if name == "" {
		name = "新设备"
	}
	return s.saveCredential(userID, cred, name)
}

// ---------- Passkey 管理（已登录用户） ----------

// ListPasskeys 列出某用户的所有凭证。
func (s *Service) ListPasskeys(userID string) ([]*store.Passkey, error) {
	return s.db.ListPasskeysByUser(userID)
}

// GetPasskey 按 credential id 查凭证。
func (s *Service) GetPasskey(id string) (*store.Passkey, error) {
	return s.db.GetPasskeyByID(id)
}

// RenamePasskey 重命名凭证。
func (s *Service) RenamePasskey(id, name string) error {
	return s.db.RenamePasskey(id, name)
}

// DeletePasskey 删除凭证。
func (s *Service) DeletePasskey(id string) error {
	return s.db.DeletePasskey(id)
}

// saveCredential 持久化一个 webauthn.Credential。
func (s *Service) saveCredential(userID string, cred *webauthn.Credential, name string) error {
	transports := make([]string, 0, len(cred.Transport))
	for _, t := range cred.Transport {
		transports = append(transports, string(t))
	}
	p := &store.Passkey{
		ID:             encodeCredID(cred.ID),
		UserID:         userID,
		PublicKey:      cred.PublicKey,
		SignCount:      int64(cred.Authenticator.SignCount),
		Name:           name,
		Transports:     transports,
		BackupEligible: cred.Flags.BackupEligible,
		CreatedAt:      store.Now(),
	}
	if err := s.db.CreatePasskey(p); err != nil {
		return fmt.Errorf("save credential: %w", err)
	}
	return nil
}

// challenge 暂存 key 前缀，避免不同类型冲突。
func regKey(username string) string   { return "reg:" + username }
func loginKey(username string) string { return "login:" + username }
func discKey(token string) string     { return "disc:" + token }

// ---------- Passkey 设备授权 registrationToken 暂存 ----------
//
// registrationToken 是 complete 端点的凭证（替代登录 Cookie）。
// poll 在 approved 首次返回时生成，存储其 sha256 hash（明文不落库）。
// complete 时常量时间校验后删除（一次性）。

// storeEnrollToken 暂存 registrationToken 的 hash（key=sessionId）。
func (s *Service) storeEnrollToken(sessionID, tokenHash string) {
	s.storeChallenge("enrolltoken:"+sessionID, webauthn.SessionData{
		Challenge: tokenHash,
	})
}

// verifyEnrollToken 常量时间校验 registrationToken。校验后不删除（complete 成功时调 deleteEnrollToken）。
func (s *Service) verifyEnrollToken(sessionID, token string) bool {
	sess, err := s.takeChallenge("enrolltoken:" + sessionID)
	if err != nil {
		return false
	}
	// takeChallenge 已删除 entry，需重新存入供 complete 重试（registrationToken 在 complete 成功前可多次用）
	s.storeChallenge("enrolltoken:"+sessionID, sess)
	return subtle.ConstantTimeCompare([]byte(sess.Challenge), []byte(sha256Hex(token))) == 1
}

// deleteEnrollToken 删除 registrationToken（complete 成功后调用）。
func (s *Service) deleteEnrollToken(sessionID string) {
	s.challenges.drop("enrolltoken:" + sessionID)
}

// sha256Hex 计算字符串的 sha256 hex 摘要。
func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// userHandlePrefix 返回 userHandle 的 hex 前 8 字符，用于诊断日志。
// 仅含前缀（不含完整 handle、不含 username），避免日志泄露用户标识。
// 空输入返回空串。
func userHandlePrefix(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	full := hex.EncodeToString(b)
	if len(full) <= 8 {
		return full
	}
	return full[:8]
}
