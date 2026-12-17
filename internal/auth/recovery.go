package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/zzjcool/anotify/internal/store"
)

// 恢复码格式：XXXX-XXXX-XXXX-XXXX（16 字符，去歧义字符集），一批 8 个。
const (
	recoveryCodeCount    = 8
	recoveryCodeRawLen   = 16 // 不含连字符
	recoveryCodeGroupLen = 4
	recoveryAlphabet     = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 无 0/O/1/I
	recoveryPrefixLen    = 8                                  // 规范化明文前缀长度（定位候选）
)

var errRecoveryCodeInvalid = errors.New("auth: 恢复码无效")

// IssueRecoveryCodes 为用户签发一批恢复码。
// 返回明文 codes（仅此一次）；库内只存 argon2id 哈希。
// 不自动作废旧码——调用方（Regenerate）应先 DeleteUnused。
func (s *Service) IssueRecoveryCodes(ctx context.Context, userID string) ([]string, error) {
	plaintexts, recs, err := recoveryBatch(userID)
	if err != nil {
		return nil, err
	}
	if err := s.db.CreateRecoveryCodes(ctx, recs); err != nil {
		return nil, err
	}
	return plaintexts, nil
}

// recoveryBatch 生成一批恢复码的明文与库行（不写库）；argon2id 哈希在写事务**之外**算完，否则写锁会被按住数百 ms。
func recoveryBatch(userID string) ([]string, []*store.RecoveryCode, error) {
	if userID == "" {
		return nil, nil, errors.New("auth: 缺少 userID")
	}
	plaintexts := make([]string, 0, recoveryCodeCount)
	recs := make([]*store.RecoveryCode, 0, recoveryCodeCount)
	now := store.Now()
	for i := 0; i < recoveryCodeCount; i++ {
		raw, err := randomRecoveryRaw()
		if err != nil {
			return nil, nil, err
		}
		display := formatRecoveryCode(raw)
		norm := normalizeRecoveryCode(display)
		hash, err := hashKey(norm)
		if err != nil {
			return nil, nil, err
		}
		prefix := norm
		if len(prefix) > recoveryPrefixLen {
			prefix = prefix[:recoveryPrefixLen]
		}
		recs = append(recs, &store.RecoveryCode{
			ID:        store.NewRecoveryCodeID(),
			UserID:    userID,
			CodeHash:  hash,
			Prefix:    prefix,
			CreatedAt: now,
		})
		plaintexts = append(plaintexts, display)
	}
	return plaintexts, recs, nil
}

// RegenerateRecoveryCodes 作废该用户全部未用旧码再签发新一批：两步在**一个**写事务里（#609 B），否则双击会留下 16 个有效码。
func (s *Service) RegenerateRecoveryCodes(ctx context.Context, userID string) ([]string, error) {
	if _, err := s.db.GetUserByID(userID); err != nil {
		return nil, errors.New("auth: 用户不存在")
	}
	plaintexts, recs, err := recoveryBatch(userID)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ReplaceUnusedRecoveryCodes(ctx, userID, recs); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, errors.New("auth: 用户不存在")
		}
		return nil, err
	}
	slog.Info("recovery codes regenerated",
		"event", "auth.recovery.regenerated",
		"user_id", userID,
		"count", len(plaintexts),
	)
	return plaintexts, nil
}

// LoginWithRecoveryCode 用 username + 恢复码登录；错误不区分「用户不存在 / 码错误」以防枚举。
func (s *Service) LoginWithRecoveryCode(username, code, deviceName string, source ...string) (sessionID string, err error) {
	ip, userAgent := "", ""
	if len(source) > 0 {
		ip = source[0]
	}
	if len(source) > 1 {
		userAgent = source[1]
	}
	if username == "" || code == "" {
		return "", errors.New("auth: 缺少 username 或 code")
	}
	if err := ValidateUsername(username); err != nil {
		return "", err
	}
	user, err := s.db.GetUserByUsername(username)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", errRecoveryCodeInvalid
		}
		return "", fmt.Errorf("%w: %w", errLoginUnavailable, err)
	}
	if user.Disabled {
		return "", ErrAccountDisabled
	}
	norm := normalizeRecoveryCode(code)
	if len(norm) != recoveryCodeRawLen {
		return "", errRecoveryCodeInvalid
	}
	prefix := norm
	if len(prefix) > recoveryPrefixLen {
		prefix = prefix[:recoveryPrefixLen]
	}
	cands, err := s.db.ListUnusedRecoveryCodesByPrefix(prefix)
	if err != nil {
		return "", err
	}
	var matched *store.RecoveryCode
	for _, c := range cands {
		if c.UserID != user.ID {
			continue
		}
		ok, verr := verifyKey(norm, c.CodeHash)
		if verr != nil || !ok {
			continue
		}
		matched = c
		break
	}
	if matched == nil {
		slog.Warn("recovery login failed",
			"event", "auth.recovery.login_fail",
			"username", username,
		)
		return "", errRecoveryCodeInvalid
	}
	// 一次性：先作废再发会话（防并发双兑）。
	ok, err := s.db.MarkRecoveryCodeUsed(matched.ID, store.Now())
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errRecoveryCodeInvalid
	}
	if deviceName == "" {
		deviceName = "Recovery · Unknown"
	}
	sess, err := s.sess.CreateWithSource(user.ID, deviceName, ip, userAgent)
	if err != nil {
		return "", err
	}
	slog.Info("recovery login success",
		"event", "auth.recovery.login_success",
		"user_id", user.ID,
		"recovery_code_id", matched.ID,
	)
	return sess.Token, nil // 交给 handler 写 Cookie 的必须是**令牌原文**（id 只是公开标识）
}

// RecoveryStatus 返回未用恢复码数量（不含明文）。
func (s *Service) RecoveryStatus(userID string) (unused int, err error) {
	return s.db.CountUnusedRecoveryCodes(userID)
}

// randomRecoveryRaw 生成 recoveryCodeRawLen 个字母表字符（不含连字符）。
func randomRecoveryRaw() (string, error) {
	out := make([]byte, recoveryCodeRawLen)
	alphabet := []byte(recoveryAlphabet)
	// 拒绝采样，避免模偏差。
	max := 256 - (256 % len(alphabet))
	for i := 0; i < recoveryCodeRawLen; {
		var b [1]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", errors.New("auth: 随机数生成失败")
		}
		if int(b[0]) >= max {
			continue
		}
		out[i] = alphabet[int(b[0])%len(alphabet)]
		i++
	}
	return string(out), nil
}

// formatRecoveryCode 把 16 字符 raw 格式化为 XXXX-XXXX-XXXX-XXXX。
func formatRecoveryCode(raw string) string {
	var parts []string
	for i := 0; i < len(raw); i += recoveryCodeGroupLen {
		end := i + recoveryCodeGroupLen
		if end > len(raw) {
			end = len(raw)
		}
		parts = append(parts, raw[i:end])
	}
	return strings.Join(parts, "-")
}

// normalizeRecoveryCode 去空白/连字符并大写，便于哈希与比对。
func normalizeRecoveryCode(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	var b strings.Builder
	b.Grow(len(code))
	for _, r := range code {
		if r == '-' || r == ' ' || r == '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
