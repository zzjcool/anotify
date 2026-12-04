package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/zzjcool/anotify/internal/store"
)

// ErrStepUpRequired 是「这个动作要求刚刚重新验证过身份」的对外说法（#598⑤）。
// 提示语是给用户看的动作指引，不含任何凭据细节。
var ErrStepUpRequired = errors.New("auth: 需要重新验证身份")

// ErrStepUpFreshCredential 是「你用的这个凭据是本次登录之后才设的」：它只能证明动作发起人
// 手上握着这个会话，不能证明他是机主 —— 偷到 Cookie 的人可以先设一把密码/加一枚自己的
// Passkey，再拿它过复核（#598⑤ review）。
var ErrStepUpFreshCredential = errors.New("auth: 这个凭据是本次登录后新设的，请退出后重新登录再试")

// ErrStepUpBootstrapOnly 是「这个账号的凭据是零因子自举出来的」：它背后只会有会话，没有任何
// 带外因子。自举后退出、用它登成新会话会把它伪装成「会话之前的凭据」，所以这个标记不看会话，
// 落在账号上（#890）。
var ErrStepUpBootstrapOnly = errors.New("auth: 这个账号的登录凭据是仅凭会话自举的，不能用于身份复核")

// ErrBootstrapMarkFailed 是「零因子自举的账号标记没落库」：它比作成功能更要紧，对外的
// 说法是 500（不是 400 —— 请求本身没错，是服务端没能记住），也不会写出未标记的凭据（#890）。
var ErrBootstrapMarkFailed = errors.New("auth: 标记自举账户失败")

const (
	stepUpTTL  = 5 * time.Minute
	maxStepUps = 4096
)

type stepUpStore struct {
	mu      sync.Mutex
	entries map[string]stepUpEntry
	ttl     time.Duration
	now     func() time.Time
}

type stepUpEntry struct {
	userID    string
	expiresAt time.Time
}

func newStepUpStore() *stepUpStore {
	return &stepUpStore{
		entries: make(map[string]stepUpEntry, 16),
		ttl:     stepUpTTL,
		now:     time.Now,
	}
}

func (s *stepUpStore) mint(userID string) (string, error) {
	plaintext, hash, err := generateSecret()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, e := range s.entries {
		if now.After(e.expiresAt) {
			delete(s.entries, k)
		}
	}
	if len(s.entries) >= maxStepUps {
		oldestKey, oldest := "", time.Time{}
		for k, e := range s.entries {
			if oldestKey == "" || e.expiresAt.Before(oldest) {
				oldestKey, oldest = k, e.expiresAt
			}
		}
		delete(s.entries, oldestKey)
	}
	s.entries[hash] = stepUpEntry{userID: userID, expiresAt: now.Add(s.ttl)}
	return plaintext, nil
}

func (s *stepUpStore) consume(userID, plaintext string) error {
	if plaintext == "" {
		return ErrStepUpRequired
	}
	sum := sha256.Sum256([]byte(plaintext))
	hash := hex.EncodeToString(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[hash]
	if !ok {
		return ErrStepUpRequired
	}
	delete(s.entries, hash)
	if s.now().After(e.expiresAt) {
		return ErrStepUpRequired
	}
	if subtle.ConstantTimeCompare([]byte(e.userID), []byte(userID)) != 1 {
		return ErrStepUpRequired
	}
	return nil
}

// VerifyPasswordForStepUp 只回答「当前密码对不对」，既不签发会话也不改任何状态（#598⑤：
// 重签恢复码前的一次性校验，与「修改密码需要当前密码」同一口径）。
//
// sessionStart 是当前会话的创建时间（Unix 秒）：密码必须**早于**它才算复核材料。
// 会话里新设的密码同样能通过 verifyKey，但那正是攻击者自己刚造出来的东西。
// 两列都是秒精度，相等时按「账户是否也同秒」区分：只有注册（用户、密码、会话同秒）放行。
func (s *Service) VerifyPasswordForStepUp(userID, password string, sessionStart int64) error {
	if sessionStart <= 0 {
		return ErrStepUpRequired
	}
	rec, err := s.db.GetUserPassword(userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return errUserNotFound
		}
		return fmt.Errorf("auth: 读取密码状态失败: %w", err)
	}
	if rec.Hash == "" {
		return ErrStepUpRequired
	}
	ok, verr := verifyKey(password, rec.Hash)
	if verr != nil || !ok {
		return errCurrentPasswordWrong
	}
	if only, oerr := s.db.UserBootstrapOnly(userID); oerr != nil {
		return ErrStepUpRequired
	} else if only {
		slog.Warn("step-up rejected: bootstrapped account",
			"event", "auth.stepup.bootstrap_only",
			"user_id", userID,
		)
		return ErrStepUpBootstrapOnly
	}
	if rec.UpdatedAt > sessionStart || (rec.UpdatedAt == sessionStart && !s.accountCreatedWithSession(userID, sessionStart)) {
		slog.Warn("step-up rejected: password newer than session",
			"event", "auth.stepup.fresh_credential",
			"kind", "password",
			"user_id", userID,
		)
		return ErrStepUpFreshCredential
	}
	return nil
}

// accountCreatedWithSession 回答「账户与这次会话是同一秒建的吗」：注册在一个事务里写用户、
// 登录凭据、会话，三列同秒；会话里刚自举的凭据背后是一个更早的账户。#598⑤ review。
// 读不到用户就按「不是」处理，让相等落到拒绝侧（fail-closed）。
func (s *Service) accountCreatedWithSession(userID string, sessionStart int64) bool {
	u, err := s.db.GetUserByID(userID)
	return err == nil && u.CreatedAt >= sessionStart
}

// BeginStepUpAssertion 为当前登录用户发起一次 Passkey 断言 —— 未设置密码时的身份复核路径。
func (s *Service) BeginStepUpAssertion(userID string) (*protocol.CredentialAssertion, error) {
	user, err := s.db.GetUserByID(userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, errUserNotFound
		}
		return nil, fmt.Errorf("auth: 读取用户失败: %w", err)
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil {
		return nil, fmt.Errorf("auth: 读取凭据失败: %w", err)
	}
	if len(waUser.WebAuthnCredentials()) == 0 {
		return nil, ErrNoPasskey
	}
	assertion, session, err := s.wa.BeginLogin(waUser)
	if err != nil {
		slog.Error("webauthn: begin step-up failed",
			"event", "auth.stepup.begin_failed",
			"user_id", userID,
			"error", err.Error(),
		)
		return nil, fmt.Errorf("begin step-up: %w", err)
	}
	s.storeChallenge(stepUpKey(userID), *session)
	return assertion, nil
}

// FinishStepUpAssertion 校验断言并签一张一次性凭证。不建会话：原来那个会话继续用。
// sessionStart 的含义同 VerifyPasswordForStepUp：本会话里新登记的 Passkey 不算复核材料。
func (s *Service) FinishStepUpAssertion(userID string, r *http.Request, sessionStart int64) (string, error) {
	if sessionStart <= 0 {
		return "", ErrStepUpRequired
	}
	user, err := s.db.GetUserByID(userID)
	if err != nil {
		return "", ErrStepUpRequired
	}
	if only, oerr := s.db.UserBootstrapOnly(userID); oerr != nil {
		return "", ErrStepUpRequired
	} else if only {
		return "", ErrStepUpBootstrapOnly
	}
	session, err := s.takeChallenge(stepUpKey(userID))
	if err != nil {
		return "", ErrStepUpRequired
	}
	waUser, err := s.loadWebAuthnUser(user)
	if err != nil || len(waUser.WebAuthnCredentials()) == 0 {
		return "", ErrStepUpRequired
	}
	cred, err := s.wa.FinishLogin(waUser, session, r)
	if err != nil {
		slog.Warn("webauthn: step-up assertion rejected",
			"event", "auth.stepup.assertion_failed",
			"user_id", userID,
			"error", err.Error(),
		)
		return "", ErrStepUpRequired
	}
	_ = s.db.UpdatePasskeySignCount(encodeCredID(cred.ID), int64(cred.Authenticator.SignCount), store.Now())
	// #598⑤ review：断言由哪枚凭证签的，就以那枚凭证的登记时间判断新鲜度；
	// 相等时与密码同口径——只有注册同秒的账户放行。
	row, err := s.db.GetPasskeyByID(encodeCredID(cred.ID))
	if err != nil {
		slog.Warn("webauthn: step-up credential lookup failed",
			"event", "auth.stepup.assertion_failed",
			"user_id", userID,
			"error", err.Error(),
		)
		return "", ErrStepUpRequired
	}
	if row.CreatedAt > sessionStart || (row.CreatedAt == sessionStart && user.CreatedAt < sessionStart) {
		slog.Warn("step-up rejected: passkey newer than session",
			"event", "auth.stepup.fresh_credential",
			"kind", "passkey",
			"user_id", userID,
		)
		return "", ErrStepUpFreshCredential
	}
	token, err := s.stepUps.mint(userID)
	if err != nil {
		return "", fmt.Errorf("auth: 签发一次性凭证失败: %w", err)
	}
	return token, nil
}

// ConsumeStepUp 作废并校验一张一次性凭证（危险操作入口调用）。
func (s *Service) ConsumeStepUp(userID, token string) error {
	return s.stepUps.consume(userID, token)
}

// VerifyCredentialChangeProof 复核「改登录因子」（首次设密码 / 补建 Passkey / 批准新设备）：
// 光靠会话 Cookie 造出凭据再退出登录成新会话，会绕开「凭据早于会话」判据（#598⑤ review）。
// 已有一枚凭据的账户必须出示它。
//
// proven=false 是「零因子自举」（账户没有任何可复核的因子）：调用方必须用 MarkBootstrapOnly
// 记住它，否则自举出来的凭据换个会话就成了复核材料（#890）。
func (s *Service) VerifyCredentialChangeProof(userID, password, stepUpToken string, sessionStart int64) (proven bool, err error) {
	if password != "" {
		return true, s.VerifyPasswordForStepUp(userID, password, sessionStart)
	}
	if stepUpToken != "" {
		return true, s.ConsumeStepUp(userID, stepUpToken)
	}
	st, err := s.PasswordStatus(userID)
	if err != nil {
		return false, err
	}
	if st.HasPassword {
		return false, ErrStepUpRequired
	}
	pks, err := s.db.ListPasskeysByUser(userID)
	if err != nil {
		return false, fmt.Errorf("auth: 读取 Passkey 失败: %w", err)
	}
	if len(pks) > 0 {
		return false, ErrStepUpRequired
	}
	return false, nil
}

// MarkBootstrapOnly 把「零因子自举」落在账号上：此后它的密码与 Passkey 断言都不再是复核
// 材料（#890）。写库失败就拒绝请求 —— 记住比作成功能更要紧。调用方必须在本轮凭据真正
// 通过校验之后、落库之前调它（`TestRecoveryRegenerate_BootstrapMarkFollowsValidation`）。
func (s *Service) MarkBootstrapOnly(userID string) error {
	if err := s.db.SetUserBootstrapOnly(userID, true); err != nil {
		return fmt.Errorf("%w: %v", ErrBootstrapMarkFailed, err)
	}
	slog.Warn("account bootstrapped from session only",
		"event", "auth.stepup.bootstrap_only_marked",
		"user_id", userID,
	)
	return nil
}

func stepUpKey(userID string) string { return "stepup:" + userID }
