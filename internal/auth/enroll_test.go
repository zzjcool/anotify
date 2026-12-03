package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/zzjcool/anotify/internal/store"
)

// newEnrollTestDB 打开内存 DB 并建用户。
func newEnrollTestDB(t *testing.T) (*store.DB, *Service, string) {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	svc, err := NewService(db, Config{
		RPDisplayName: "Anotify Test",
		RPID:          "localhost",
		RPOrigins:     []string{"http://localhost"},
		SessionTTL:    time.Hour,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	u := &store.User{ID: store.NewUserID(), Username: "enrolluser", DisplayName: "Enroll User", CreatedAt: store.Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return db, svc, u.ID
}

func newEnrollMgrWithClock(db *store.DB, svc *Service, clock *fakeClock) *PasskeyEnrollManager {
	m := NewPasskeyEnrollManager(db, svc, 10*time.Minute)
	m.SetClock(clock.now)
	return m
}

// TestEnroll_CreateSession_Success 建会话成功。
func TestEnroll_CreateSession_Success(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Unix(1000000, 0)}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, err := m.CreateSession(uid, "my-iphone")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if !startsWith(created.SessionID, "cas_") {
		t.Errorf("SessionID 前缀错误: %q", created.SessionID)
	}
	if created.Secret == "" {
		t.Error("Secret 不应为空")
	}
	if len(created.UserCode) != userCodeLen {
		t.Errorf("UserCode 长度 got %d want %d", len(created.UserCode), userCodeLen)
	}
	if created.ExpiresAt != 1000000+600 {
		t.Errorf("ExpiresAt got %d want %d", created.ExpiresAt, 1000000+600)
	}

	// 库中 kind=passkey
	got, _ := db.GetCliAuthSession(created.SessionID)
	if got.Kind != store.CliAuthKindPasskey {
		t.Errorf("Kind got %q want %q", got.Kind, store.CliAuthKindPasskey)
	}
	if got.Status != store.CliAuthPending {
		t.Errorf("status got %q want pending", got.Status)
	}
	// 库中不存明文 secret
	if got.SecretHash == created.Secret {
		t.Error("库中不应存明文 secret")
	}
}

func startsWith(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// TestEnroll_CreateSession_InvalidParams 参数校验。
func TestEnroll_CreateSession_InvalidParams(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	cases := []struct {
		name       string
		deviceName string
	}{
		{"空设备名", ""},
		{"超长设备名", string(make([]byte, 65))},
	}
	for _, c := range cases {
		_, err := m.CreateSession(uid, c.deviceName)
		if err == nil {
			t.Errorf("%s: 应报错", c.name)
		}
	}
}

// TestEnroll_RequestKnock_Success 敲门 pending→requested。
func TestEnroll_RequestKnock_Success(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")

	secret, err := m.RequestKnock(created.SessionID, "Chrome · macOS", created.KnockNonce, "203.0.113.9", "UA-test")
	if err != nil {
		t.Fatalf("request knock: %v", err)
	}
	if secret == "" {
		t.Error("敲门应返回 secret")
	}
	// 敲门后的 secret 应与建会话时的不同
	if secret == created.Secret {
		t.Error("敲门 secret 不应与建会话 secret 相同")
	}

	// 验证状态
	got, _ := db.GetCliAuthSession(created.SessionID)
	if got.Status != store.CliAuthRequested {
		t.Errorf("status got %q want requested", got.Status)
	}
	if got.DeviceHint != "Chrome · macOS" {
		t.Errorf("deviceHint got %q want %q", got.DeviceHint, "Chrome · macOS")
	}
}

// TestEnroll_RequestKnock_RequiresNonce 没有建会话时登记的 nonce 就敲不动门（#625）。
func TestEnroll_RequestKnock_RequiresNonce(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	before, _ := db.GetCliAuthSession(created.SessionID)

	for name, nonce := range map[string]string{
		"缺失":  "",
		"错值":  "not-the-nonce",
		"别人的": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		if _, err := m.RequestKnock(created.SessionID, "Chrome", nonce, "203.0.113.9", "UA"); !errors.Is(err, ErrKnockNonce) {
			t.Fatalf("%s: 应 ErrKnockNonce, got %v", name, err)
		}
	}

	after, _ := db.GetCliAuthSession(created.SessionID)
	if after.Status != store.CliAuthPending {
		t.Errorf("失败敲门不应推进状态机: %q", after.Status)
	}
	if after.SecretHash != before.SecretHash {
		t.Error("失败敲门不应改写 secret_hash（否则第三方能抢走轮询凭证）")
	}
	if after.DeviceHint != "" {
		t.Errorf("失败敲门不应写 deviceHint: %q", after.DeviceHint)
	}
}

// TestEnroll_RequestKnock_RecordsRequesterContext 敲门来源（IP / UA）落库并裁剪，只回给发起者。
func TestEnroll_RequestKnock_RecordsRequesterContext(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	ua := "Mozilla/5.0\n(evil)\r\u2028" + strings.Repeat("x", 400)
	if _, err := m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, " 198.51.100.9 ", ua); err != nil {
		t.Fatalf("request knock: %v", err)
	}
	got, _ := db.GetCliAuthSession(created.SessionID)
	if got.RequesterIP != "198.51.100.9" {
		t.Errorf("requesterIp got %q", got.RequesterIP)
	}
	if strings.ContainsAny(got.RequesterUA, "\n\r") || len([]rune(got.RequesterUA)) > requesterUAMaxLen {
		t.Errorf("requesterUA 未裁剪: %q", got.RequesterUA)
	}
	if !strings.HasPrefix(got.RequesterUA, "Mozilla/5.0(evil)") {
		t.Errorf("requesterUA 前缀 got %q", got.RequesterUA)
	}
}

// TestEnroll_RequestKnock_EmptyUserCodeNotCredential 短码为空时，归一化后的空串不能当敲门凭证
// （空/仅连字符的 knockNonce 也能通过的空值旁路，#625 review）。
func TestEnroll_RequestKnock_EmptyUserCodeNotCredential(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	nonce, nonceHash, err := generateSecret()
	if err != nil {
		t.Fatalf("generate nonce: %v", err)
	}
	sess := &store.CliAuthSession{
		ID:             store.NewCliAuthID(),
		SecretHash:     strings.Repeat("0", 64),
		UserCode:       "", // 损坏/历史库里的空短码
		DeviceName:     "empty-code",
		Kind:           store.CliAuthKindPasskey,
		KnockNonceHash: nonceHash,
		UserID:         uid,
		Status:         store.CliAuthPending,
		CreatedAt:      clock.now().Unix(),
		ExpiresAt:      clock.now().Add(10 * time.Minute).Unix(),
	}
	if err := db.CreateCliAuthSession(sess); err != nil {
		t.Fatalf("insert session with empty user code: %v", err)
	}

	for name, cred := range map[string]string{"空串": "", "仅连字符": "----", "仅空格": "   "} {
		if _, err := m.RequestKnock(sess.ID, "Chrome", cred, "203.0.113.9", "UA"); !errors.Is(err, ErrKnockNonce) {
			t.Fatalf("%s: 应 ErrKnockNonce, got %v", name, err)
		}
	}

	// 对照：带对 nonce 仍能敲，证明上面的失败不是别的校验挡住的。
	if _, err := m.RequestKnock(sess.ID, "Chrome", nonce, "203.0.113.9", "UA"); err != nil {
		t.Fatalf("带对 nonce 应能敲门: %v", err)
	}
}

// TestEnroll_RequestKnock_WrongState 非 pending 态敲门失败。
func TestEnroll_RequestKnock_WrongState(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	// 先敲门
	_, _ = m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")
	// 再敲门 → 应失败
	_, err := m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")
	if err == nil {
		t.Error("requested 态敲门应失败")
	}
}

// TestEnroll_Approve_Success 批准 requested→approved。
func TestEnroll_Approve_Success(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	_, _ = m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")

	err := m.Approve(created.SessionID, uid)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}

	got, _ := db.GetCliAuthSession(created.SessionID)
	if got.Status != store.CliAuthApproved {
		t.Errorf("status got %q want approved", got.Status)
	}
	if got.UserID != uid {
		t.Errorf("UserID got %q want %q", got.UserID, uid)
	}
}

// TestEnroll_Approve_WrongState 非 requested 态批准失败。
func TestEnroll_Approve_WrongState(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	// 未敲门直接批准 → 应失败
	err := m.Approve(created.SessionID, uid)
	if err == nil {
		t.Error("pending 态批准应失败")
	}
}

// TestEnroll_Deny_Success 拒绝 requested→denied。
func TestEnroll_Deny_Success(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	_, _ = m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")

	err := m.Deny(created.SessionID, uid)
	if err != nil {
		t.Fatalf("deny: %v", err)
	}

	got, _ := db.GetCliAuthSession(created.SessionID)
	if got.Status != store.CliAuthDenied {
		t.Errorf("status got %q want denied", got.Status)
	}
}

// TestEnroll_Poll_StatusFlow 轮询状态流转。
func TestEnroll_Poll_StatusFlow(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")

	// 敲门前 poll → 用建会话的 secret（敲门前 secret_hash 还是建会话时的）
	// 注意：敲门前 poll 用的是建会话时返回的 secret
	res, err := m.Poll(created.SessionID, created.Secret)
	if err != nil {
		t.Fatalf("poll pending: %v", err)
	}
	if res.Status != store.CliAuthPending {
		t.Errorf("poll pending: status got %q want pending", res.Status)
	}

	// 敲门后用新 secret poll
	knockSecret, _ := m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")
	res2, err := m.Poll(created.SessionID, knockSecret)
	if err != nil {
		t.Fatalf("poll requested: %v", err)
	}
	if res2.Status != store.CliAuthRequested {
		t.Errorf("poll requested: status got %q want requested", res2.Status)
	}
}

// TestEnroll_Poll_WrongSecret 错 secret → 401。
func TestEnroll_Poll_WrongSecret(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")

	_, err := m.Poll(created.SessionID, "wrong-secret")
	if err != ErrUnauthorized {
		t.Errorf("错 secret 应返回 ErrUnauthorized, got %v", err)
	}
}

// TestEnroll_Expired 过期迁移。
func TestEnroll_Expired(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Unix(1000000, 0)}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	// 推进时间超过 TTL
	clock.advance(11 * time.Minute)

	// GetByID 应触发惰性过期
	s, err := m.GetByID(created.SessionID)
	if err != nil {
		t.Fatalf("get by id: %v", err)
	}
	if s.Status != store.CliAuthExpired {
		t.Errorf("status got %q want expired", s.Status)
	}
}

// TestEnroll_KindGuard 非 passkey kind 会话操作被拒。
func TestEnroll_KindGuard(t *testing.T) {
	db, svc, _ := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	// 直接插入一个 apikey-kind 的会话
	sess := &store.CliAuthSession{
		ID:         store.NewCliAuthID(),
		SecretHash: "fakehash",
		UserCode:   "TESTCODE",
		DeviceName: "test",
		Kind:       store.CliAuthKindAPIKey,
		Status:     store.CliAuthPending,
		CreatedAt:  store.Now(),
		ExpiresAt:  store.Now() + 600,
	}
	if err := db.CreateCliAuthSession(sess); err != nil {
		t.Fatalf("create apikey session: %v", err)
	}

	// 敲门应失败
	_, err := m.RequestKnock(sess.ID, "Chrome", "", "203.0.113.9", "UA-test")
	if err == nil {
		t.Error("apikey-kind 会话敲门应失败")
	}
}

// TestEnroll_Delete 删除会话。
func TestEnroll_Delete(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	if err := m.Delete(created.SessionID, uid); err != nil {
		t.Fatalf("delete: %v", err)
	}

	// 确认已删除
	_, err := db.GetCliAuthSession(created.SessionID)
	if err != store.ErrNotFound {
		t.Errorf("删除后应返回 ErrNotFound, got %v", err)
	}
}

// TestEnroll_Poll_DeniedStatus 拒绝后 poll 返回 denied。
func TestEnroll_Poll_DeniedStatus(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	knockSecret, _ := m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")
	_ = m.Deny(created.SessionID, uid)

	res, err := m.Poll(created.SessionID, knockSecret)
	if err != nil {
		t.Fatalf("poll denied: %v", err)
	}
	if res.Status != store.CliAuthDenied {
		t.Errorf("status got %q want denied", res.Status)
	}
}

// ---- issue #338 / F7：会话与 registrationToken 的**一次性**语义 ----
//
// 语义确认（enroll.go:330-370 + webauthn.go storeEnrollToken）：
//   - approved 态 poll **不** consume 会话，只下发 attestationOptions + registrationToken，
//     且**每轮 poll 重新生成** token 并覆盖库里那份 hash（旧 token 立刻失效）；
//   - consume（approved→consumed）发生在 Complete 成功路径的最后一步，是原子的；
//   - 已 consumed 的会话再 Complete → ErrAlreadyConsumed（不会建第二个凭证）。
// 下面两条把这两层一次性都钉死，不再靠「名字声称重放被拒、实际断言仍 approved」的空壳用例。

// TestEnroll_CompleteRejectedAfterConsumed 钉死会话一次性：approved→consumed 只成功一次，
// 同一个 registrationToken + 已 consumed 的会话再调 Complete 必须 ErrAlreadyConsumed。
func TestEnroll_CompleteRejectedAfterConsumed(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Unix(1000000, 0)}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, err := m.CreateSession(uid, "old-mac")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test"); err != nil {
		t.Fatalf("request knock: %v", err)
	}
	if err := m.Approve(created.SessionID, uid); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// 与 poll 下发同形的 registrationToken（明文只给调用方，库里只放 sha256）。
	token, tokenHash, err := generateSecret()
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	svc.storeEnrollToken(created.SessionID, tokenHash)

	// 第一次消费成功（complete 成功路径的最后一步就是这句）。
	already, err := db.ConsumeCliAuthSessionPasskey(created.SessionID, clock.now().Unix())
	if err != nil {
		t.Fatalf("第一次消费报错: %v", err)
	}
	if already {
		t.Fatalf("第一次消费不该是 alreadyConsumed（会话应在 approved 态）")
	}

	// 第二次：同一个 token 打同一个已 consumed 的会话 → ErrAlreadyConsumed。
	if _, err := m.Complete(created.SessionID, token, "new-device",
		httptest.NewRequest(http.MethodPost, "/", nil)); !errors.Is(err, ErrAlreadyConsumed) {
		t.Fatalf("已 consumed 的会话再 complete 应 ErrAlreadyConsumed, got %v", err)
	}

	// 终态保持 consumed，consumed_at 不被二次写入覆盖。
	got, err := db.GetCliAuthSession(created.SessionID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if got.Status != store.CliAuthConsumed {
		t.Errorf("status got %q want consumed", got.Status)
	}
	if !got.ConsumedAt.Valid || got.ConsumedAt.Int64 != clock.now().Unix() {
		t.Errorf("consumed_at got %+v want %d", got.ConsumedAt, clock.now().Unix())
	}
}

// TestEnroll_RegistrationTokenSupersededByNextPoll 钉死 registrationToken 一次性：每轮
// approved 态 poll 都重新生成 token（覆盖旧 hash），旧 token 立刻失效（Complete → 401），
// 且这个失败不消耗会话（仍 approved，可用最新 token 重试）。
func TestEnroll_RegistrationTokenSupersededByNextPoll(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Unix(1000000, 0)}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, err := m.CreateSession(uid, "old-mac")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	knockSecret, err := m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")
	if err != nil {
		t.Fatalf("request knock: %v", err)
	}
	if err := m.Approve(created.SessionID, uid); err != nil {
		t.Fatalf("approve: %v", err)
	}

	first, err := m.Poll(created.SessionID, knockSecret)
	if err != nil {
		t.Fatalf("第一次 poll: %v", err)
	}
	if first.Status != store.CliAuthApproved || first.RegistrationToken == "" {
		t.Fatalf("第一次 poll 应 approved + 带 registrationToken: %+v", first)
	}

	second, err := m.Poll(created.SessionID, knockSecret)
	if err != nil {
		t.Fatalf("第二次 poll: %v", err)
	}
	if second.RegistrationToken == "" {
		t.Fatal("第二次 poll 也应下发 registrationToken")
	}
	if second.RegistrationToken == first.RegistrationToken {
		t.Fatal("第二次 poll 应重新生成 registrationToken（否则 token 永远可重放）")
	}

	// 旧 token 失效：Complete 在 token 校验这一步就拒（ErrUnauthorized）。
	if _, err := m.Complete(created.SessionID, first.RegistrationToken, "new-device",
		httptest.NewRequest(http.MethodPost, "/", nil)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("被覆盖的旧 registrationToken 应 ErrUnauthorized, got %v", err)
	}
	// 失败不消耗会话。
	if got, err := db.GetCliAuthSession(created.SessionID); err != nil || got.Status != store.CliAuthApproved {
		t.Fatalf("token 校验失败不应消耗会话: status=%v err=%v", got, err)
	}

	// 最新 token 能过 token 校验（继续走到 WebAuthn attestation 校验才失败）：
	// 空 body 必然解析失败，但错误**不再是** ErrUnauthorized——一次性只对旧 token 生效。
	_, err = m.Complete(created.SessionID, second.RegistrationToken, "new-device",
		httptest.NewRequest(http.MethodPost, "/", nil))
	if errors.Is(err, ErrUnauthorized) {
		t.Fatalf("最新 registrationToken 不该被判 unauthorized: %v", err)
	}
	if err == nil {
		t.Fatal("伪造/缺失 attestation 不应 complete 成功")
	}
}

func TestEnroll_Approve_NonInitiator(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	_, _ = m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")

	err := m.Approve(created.SessionID, "usr_attacker")
	if !errors.Is(err, ErrNotOwner) {
		t.Fatalf("非发起者批准应 ErrNotOwner, got %v", err)
	}

	got, _ := db.GetCliAuthSession(created.SessionID)
	if got.Status != store.CliAuthRequested {
		t.Errorf("status got %q want %q（越权批准不得推进状态机）", got.Status, store.CliAuthRequested)
	}
	if got.UserID != uid {
		t.Errorf("userID got %q want %q（发起者不得被覆盖）", got.UserID, uid)
	}
}

func TestEnroll_Deny_NonInitiator(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	_, _ = m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test")

	if err := m.Deny(created.SessionID, "usr_attacker"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("非发起者拒绝应 ErrNotOwner, got %v", err)
	}
	got, _ := db.GetCliAuthSession(created.SessionID)
	if got.Status != store.CliAuthRequested {
		t.Errorf("status got %q want %q（越权拒绝不得推进状态机）", got.Status, store.CliAuthRequested)
	}
}

func TestEnroll_Delete_NonInitiator(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	if err := m.Delete(created.SessionID, "usr_attacker"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("非发起者取消应 ErrNotOwner, got %v", err)
	}
	if _, err := db.GetCliAuthSession(created.SessionID); err != nil {
		t.Fatalf("越权取消不应删掉会话: %v", err)
	}
}

func TestEnroll_NonInitiator_ExpiredSession_StillNotOwner(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Unix(1000000, 0)}
	m := newEnrollMgrWithClock(db, svc, clock)

	cases := []struct {
		name    string
		byUser  func(id string) error
		byOwner func(id string) error
	}{
		{"approve", func(id string) error { return m.Approve(id, "usr_attacker") }, func(id string) error { return m.Approve(id, uid) }},
		{"deny", func(id string) error { return m.Deny(id, "usr_attacker") }, func(id string) error { return m.Deny(id, uid) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			created, err := m.CreateSession(uid, "old-mac")
			if err != nil {
				t.Fatalf("create session: %v", err)
			}
			if _, err := m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test"); err != nil {
				t.Fatalf("request knock: %v", err)
			}

			clock.advance(11 * time.Minute)
			if err := tc.byUser(created.SessionID); !errors.Is(err, ErrNotOwner) {
				t.Fatalf("非发起者操作未迁移的过期会话应 ErrNotOwner, got %v", err)
			}

			if _, err := m.GetByID(created.SessionID); err != nil {
				t.Fatalf("owner get: %v", err)
			}
			if err := tc.byUser(created.SessionID); !errors.Is(err, ErrNotOwner) {
				t.Fatalf("会话已被惰性过期后，非发起者仍应 ErrNotOwner, got %v", err)
			}

			if ownerErr := tc.byOwner(created.SessionID); !errors.Is(ownerErr, ErrAlreadyTerminal) {
				t.Fatalf("属主操作过期会话应 ErrAlreadyTerminal, got %v", ownerErr)
			}
		})
	}
}

func TestEnroll_GetByIDAsOwner_ExpiredSession(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Unix(1000000, 0)}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, err := m.CreateSession(uid, "old-mac")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := m.RequestKnock(created.SessionID, "Chrome", created.KnockNonce, "203.0.113.9", "UA-test"); err != nil {
		t.Fatalf("request knock: %v", err)
	}
	clock.advance(11 * time.Minute)

	if _, err := m.GetByIDAsOwner(created.SessionID, "usr_attacker"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("非发起者读取过期会话应 ErrNotOwner, got %v", err)
	}
	if got, _ := db.GetCliAuthSession(created.SessionID); got.Status != store.CliAuthRequested {
		t.Fatalf("越权读取不得推进状态机: status=%q", got.Status)
	}

	s, err := m.GetByIDAsOwner(created.SessionID, uid)
	if err != nil {
		t.Fatalf("属主读取应成功: %v", err)
	}
	if s.Status != store.CliAuthExpired {
		t.Errorf("属主读取过期会话 status=%q want %q", s.Status, store.CliAuthExpired)
	}
}

func TestEnroll_RequestKnock_SanitizesDeviceHint(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	clock := &fakeClock{t: time.Now()}
	m := newEnrollMgrWithClock(db, svc, clock)

	created, _ := m.CreateSession(uid, "old-mac")
	hint := " Chrome\n\t· macOS\x7f\u0085 \u202e\u200f\u200e\u061c\u2028\u2029 "
	if _, err := m.RequestKnock(created.SessionID, hint, created.KnockNonce, "203.0.113.9", "UA-test"); err != nil {
		t.Fatalf("request knock: %v", err)
	}
	got, _ := db.GetCliAuthSession(created.SessionID)
	for _, r := range got.DeviceHint {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029' {
			t.Fatalf("deviceHint 含不该落库的字符 %U: %q", r, got.DeviceHint)
		}
	}
	if got.DeviceHint != "Chrome· macOS" {
		t.Errorf("deviceHint got %q", got.DeviceHint)
	}

	createdZWJ, _ := m.CreateSession(uid, "old-mac-zwj")
	zwj := "\U0001f468\u200d\U0001f469"
	if _, err := m.RequestKnock(createdZWJ.SessionID, zwj, createdZWJ.KnockNonce, "203.0.113.9", "UA-test"); err != nil {
		t.Fatalf("request knock zwj: %v", err)
	}
	gotZWJ, _ := db.GetCliAuthSession(createdZWJ.SessionID)
	if gotZWJ.DeviceHint != zwj {
		t.Errorf("ZWJ 不应被裁剪: got %q want %q", gotZWJ.DeviceHint, zwj)
	}

	created2, _ := m.CreateSession(uid, "old-mac-2")
	long := strings.Repeat("设", deviceHintMaxLen+10)
	if _, err := m.RequestKnock(created2.SessionID, long, created2.KnockNonce, "203.0.113.9", "UA-test"); err != nil {
		t.Fatalf("request knock long: %v", err)
	}
	got2, _ := db.GetCliAuthSession(created2.SessionID)
	if n := len([]rune(got2.DeviceHint)); n != deviceHintMaxLen {
		t.Errorf("deviceHint 字符数 got %d want %d", n, deviceHintMaxLen)
	}
}

// TestEnroll_RequestKnock_ShortCodeCredential 短码路径：短码即敲门凭证（#625）。
func TestEnroll_RequestKnock_ShortCodeCredential(t *testing.T) {
	db, svc, uid := newEnrollTestDB(t)
	m := newEnrollMgrWithClock(db, svc, &fakeClock{t: time.Now()})

	created, _ := m.CreateSession(uid, "old-mac")
	code := strings.ReplaceAll(FormatUserCode(created.UserCode), "-", "")
	if _, err := m.RequestKnock(created.SessionID, "Chrome", code, "203.0.113.9", "UA"); err != nil {
		t.Fatalf("用短码敲门应成功: %v", err)
	}
	got, _ := db.GetCliAuthSession(created.SessionID)
	if got.Status != store.CliAuthRequested {
		t.Errorf("status got %q want requested", got.Status)
	}
}
