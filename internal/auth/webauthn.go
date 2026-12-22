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

// ErrLoginUserUnavailable 是「按用户名登录 Passkey」对外的**唯一**失败说法（#618）：
// 原始原因只进 slog，不回显给调用方。
// ErrUserNotFound / ErrNoPasskey 是它的两个可区分情形（测试要求分开回文案）。
var (
	ErrLoginUserUnavailable = errors.New("auth: 该账户还没有 Passkey，请使用密码登录")
	// ErrUserNotFound：按用户名登录时查无此人（不复用 store.ErrNotFound，避免上层按库错误分类）。
	ErrUserNotFound = errors.New("auth: 用户不存在")
	// ErrNoPasskey：账号存在但没有可用的 Passkey，应改走密码登录。
	ErrNoPasskey = errors.New("auth: 该账户还没有 Passkey，请使用密码登录")
)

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
	wa      *webauthn.WebAuthn
	db      *store.DB
	sess    *SessionManager
	keys    *KeyManager
	nodeSAs *nodeServiceAccountVerifier

	// challenges 是匿名可写的一次性 challenge 表（容量 / 清扫见 challenge.go）。
	challenges *challengeStore

	// stepUps 是「刚刚重新验过身份」的一次性凭证表（#598⑤，无密码账户走 Passkey 断言）。
	stepUps *stepUpStore
}

// Config 是 Relying Party 配置。
type Config struct {
	RPDisplayName string   // 如 "Anotify"
	RPID          string   // 如 "localhost" 或 "api.anotify.dev"
	RPOrigins     []string // 如 ["http://localhost:5699"]
	SessionTTL    time.Duration
	SecureCookie  bool

	// SessionCacheTTL 是会话验证结果的进程内缓存存活时间（#241）：>0 原值；0 用默认 10s；
	// <0 关闭。它能从外面调是因为它等价于「禁用用户后多久真正生效」的合规选择。
	SessionCacheTTL time.Duration

	// KeyCacheTTL 是 API Key 验证结果的进程内缓存存活时间（#227）。
	// 语义同上。revoke 由 KeyManager.RevokeKey 同步失效，TTL 只兜「绕过本进程的写路径」。
	KeyCacheTTL time.Duration

	NodeServiceAccountStore    NodeServiceAccountStore
	NodeServiceAccountCacheTTL time.Duration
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
		nodeSAs:    newNodeServiceAccountVerifier(cfg.NodeServiceAccountStore, cfg.NodeServiceAccountCacheTTL),
		challenges: newChallengeStore(maxChallenges),
		stepUps:    newStepUpStore(),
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

// BeginRegister 开始 Passkey 注册，返回 creation options（直接 JSON 给前端）。
// 若用户名已存在则报错（注册新用户）。
func (s *Service) BeginRegister(username, displayName string) (*protocol.CredentialCreation, error) {
	if _, err := s.db.GetUserByUsername(username); err == nil {
		return nil, errUsernameTaken
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// 用一个临时 user（尚未入库）生成 options；WebAuthnID 用即将创建的用户 ID。
	tmp := &store.User{ID: store.NewUserID(), Username: username, DisplayName: displayName}
	waUser := &webAuthnUser{user: tmp, credentials: nil}
	// 强制 resident key（可发现凭据）：免用户名登录（discoverable）依赖它。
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
	sess, err := s.sess.CreateWithSource(user.ID, DeviceNameFromUA(r.UserAgent()), clientIPFromContext(r.Context()), r.UserAgent())
	if err != nil {
		return "", nil, err
	}
	// 签发恢复码（明文仅此一次返回）。
	codes, err := s.IssueRecoveryCodes(r.Context(), user.ID)
	if err != nil {
		return "", nil, fmt.Errorf("auth: 签发恢复码失败: %w", err)
	}
	return sess.Token, codes, nil // 交给 handler 写 Cookie 的必须是**令牌原文**（id 只是公开标识）
}

// ensureRegisteredUser 把「刚校验完 attestation 的用户」落库：已存在则复用，否则建用户。
// 抽成独立方法是为了让「首用户 → admin」判定能在单测里被直接驱动（真 attestation 成本太高）。
func (s *Service) ensureRegisteredUser(ctx context.Context, u *store.User) (*store.User, error) {
	existing, err := s.db.GetUserByID(u.ID)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	u.CreatedAt = store.Now()
	// 首个注册的用户自动成为超级管理员：判定交给 RegisterUser，在它建用户的**同一个事务**
	// 里完成（store.RoleAuto → 事务内 COUNT(*)，0 ⇒ admin）。旧实现先查后写，两个并发首
	// 注册都读到 count=0、双双拿到 admin（#240 放开连接池后暴露）；护栏见
	// first_admin_test.go 的 TestConcurrentFirstRegister_ExactlyOneAdmin。
	u.Role = store.RoleAuto
	// 建用户 +（首个注册时）`default` 命名空间，**在同一个事务里**完成（#204 A1 / #207 / #621）。
	//
	// 与旧实现的语义差别（是加强，不是放宽）：旧路径「先建用户，再补救命名空间」在
	// 补救失败时只留一个没有命名空间的半成品（所有资源端点无处安放，没人会发现）。
	// RegisterUser 是原子的：建 user / namespace 失败会整体回滚 —— 所以这里把失败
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
	// #621：只有首个注册建出 default，其余返回 nil（正常值，不是失败）。
	if ns != nil {
		slog.Info("register: default namespace ready",
			"event", "auth.register.namespace_ready",
			"user_id", u.ID,
			"namespace_id", ns.ID,
		)
	}
	if u.Role == store.RoleAdmin {
		slog.Info("first user promoted to admin",
			"event", "auth.register.first_admin",
			"user_id", u.ID,
			"username", u.Username,
		)
	}
	return u, nil
}

// addCredKey 是「已登录用户补建凭证」的 challenge key 命名空间（与 reg:/login:/disc: 隔离）。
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
//
// bootstrapOnly（来自 VerifyCredentialChangeProof 的 proven=false）的标记落在本轮 attestation
// 通过之后、写凭证之前：校验不过的请求不会给账号留下永久标记（#890）。
func (s *Service) FinishAddCredential(userID, name string, r *http.Request, bootstrapOnly bool) error {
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
	if bootstrapOnly {
		if err := s.MarkBootstrapOnly(userID); err != nil {
			return err
		}
	}
	if name == "" {
		name = "新设备"
	}
	return s.saveCredential(userID, cred, name)
}

// BeginLogin 开始 Passkey 登录（指定用户名）。返回 assertion options。
// 错误纪律（#618）：查无用户 / 没有凭证 / 库故障一律 ErrLoginUserUnavailable，文案与状态码
// 相同（否则 login/options 就是用户名枚举器），原始原因只进 slog。
func (s *Service) BeginLogin(username string) (*protocol.CredentialAssertion, error) {
	user, err := s.db.GetUserByUsername(username)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// 与「没有 Passkey」同一句：分开回文案就是用户名枚举器（#618）。
			return nil, ErrLoginUserUnavailable
		}
		// 库层故障不是用户面错误：交回调用方变成 500（降级成 4xx 会把产品 bug 藏起来）。
		slog.Error("webauthn: begin login lookup failed",
			"event", "auth.login.lookup_failed",
			"error", err.Error(),
		)
		return nil, fmt.Errorf("begin login lookup: %w", err)
	}
	if user.Disabled {
		return nil, ErrAccountDisabled
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil {
		slog.Error("webauthn: begin login load credentials failed",
			"event", "auth.login.load_credentials_failed",
			"user_id", user.ID,
			"error", err.Error(),
		)
		return nil, fmt.Errorf("begin login load credentials: %w", err)
	}
	if len(waUser.credentials) == 0 {
		// 账号存在但没有凭证：对外文案与「查无用户」相同（防枚举 #618），
		// 但错误值分开，handler 据此走 400 而不是 500。
		return nil, ErrNoPasskey
	}
	if len(waUser.WebAuthnCredentials()) == 0 { // 空凭证让库回 ErrBadRequest（内部错误形状），映射不出用户面 4xx（#624）
		return nil, ErrNoPasskey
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

func (s *Service) recordSignCount(cred *webauthn.Credential) {
	credID := encodeCredID(cred.ID)
	if err := s.db.UpdatePasskeySignCount(credID, int64(cred.Authenticator.SignCount), store.Now()); err != nil {
		slog.Warn("webauthn: passkey sign count write failed (clone detection degraded)",
			"event", "auth.passkey.sign_count_failed",
			"cred_id", credID,
			"sign_count", cred.Authenticator.SignCount,
			"error", err.Error(),
		)
	}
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
	s.recordSignCount(cred)
	sess, err := s.sess.CreateWithSource(user.ID, DeviceNameFromUA(r.UserAgent()), clientIPFromContext(r.Context()), r.UserAgent())
	if err != nil {
		return "", err
	}
	return sess.Token, nil // 交给 handler 写 Cookie 的必须是**令牌原文**（id 只是公开标识）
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

// lookupUserByHandle 是 FinishDiscoverableLogin 的 userHandle 定位逻辑，抽出以便单测。
// userHandle 失配（认证器里残留过期/孤儿 Passkey）时打诊断日志并返回中性文案。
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
	s.recordSignCount(cred)
	sess, err := s.sess.CreateWithSource(string(waUser.WebAuthnID()), DeviceNameFromUA(r.UserAgent()), clientIPFromContext(r.Context()), r.UserAgent())
	if err != nil {
		return "", err
	}
	return sess.Token, nil // 交给 handler 写 Cookie 的必须是**令牌原文**（id 只是公开标识）
}

// ---------- Passkey 设备授权补建凭证（匿名） ----------

// enrollCredKey 是 Passkey 设备授权补建的 challenge key 命名空间（按 sessionId，支持并发）。
func enrollCredKey(sessionID string) string { return "enroll:" + sessionID }

// BeginEnrollCredential 为已批准的 passkey-enroll 会话生成 creation options（target userID 取自
// session.user_id）；调用方负责校验 session 状态为 approved 且 kind=passkey。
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

// FinishEnrollCredential 完成 Passkey 设备授权补建凭证：challenge 从 enrollCredKey 取（一次性），
// 不建会话；调用方负责校验 registrationToken 并执行原子 consume。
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

// GetPasskey 按 credential id 查凭证。
func (s *Service) GetPasskey(id string) (*store.Passkey, error) {
	return s.db.GetPasskeyByID(id)
}

// RenamePasskey 重命名凭证。
func (s *Service) RenamePasskey(id, name string) error {
	return s.db.RenamePasskey(id, name)
}

// DeletePasskey 删除凭证（不带护栏）。产品路径请用 DeletePasskeyGuarded。
func (s *Service) DeletePasskey(id string) error {
	return s.db.DeletePasskey(id)
}

// DeletePasskeyGuarded 删除凭证，并在同一个写事务里确认账号还留着别的登录方式：ErrNotFound → 404；ErrLastCredential → 409。
func (s *Service) DeletePasskeyGuarded(ctx context.Context, id, userID string) error {
	return s.db.DeletePasskeyGuarded(ctx, id, userID)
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

// registrationToken 是 complete 端点的凭证（替代登录 Cookie）：poll 在 approved 首次返回时
// 生成，库里只存 sha256 hash，complete 时常量时间校验后删除（一次性）。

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

// userHandlePrefix 返回 userHandle 的 hex 前 8 字符用于诊断日志（不含完整 handle / username），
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
