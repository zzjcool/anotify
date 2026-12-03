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

const (
	stepUpTTL  = 5 * time.Minute
	maxStepUps = 4096
)

// stepUpStore 是一次性「刚验过身份」凭证表：只在进程内，不落库 ——
// 会话 Cookie 被盗也换不到它，这正是 #598⑤ 要堵的洞。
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

// mint 签发一张凭证，返回明文；表里只留它的 sha256（与会话/Key 同一口径）。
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

// consume 取出并作废一张凭证。用户不匹配与「不存在」同一句：调用方只回 ErrStepUpRequired。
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
func (s *Service) VerifyPasswordForStepUp(userID, password string) error {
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
	return nil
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
func (s *Service) FinishStepUpAssertion(userID string, r *http.Request) (string, error) {
	user, err := s.db.GetUserByID(userID)
	if err != nil {
		return "", ErrStepUpRequired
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

func stepUpKey(userID string) string { return "stepup:" + userID }
