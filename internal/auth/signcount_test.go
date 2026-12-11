package auth

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth/authtest"
	"github.com/zzjcool/anotify/internal/store"
)

func passkeyCredForSignCount(t *testing.T) (*Service, *store.Passkey, int64) {
	t.Helper()
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "pk-signcount-" + store.NewUserID(), CreatedAt: store.Now()}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	pk, err := authn.Passkey(user.ID, "signcount-passkey", store.Now()-int64((10*time.Minute).Seconds()))
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := svc.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}
	return svc, pk, int64(pk.SignCount)
}

func TestRecordSignCountPersistsCounter(t *testing.T) {
	svc, pk, _ := passkeyCredForSignCount(t)
	cred, err := credentialFromStore(pk)
	if err != nil {
		t.Fatalf("credentialFromStore: %v", err)
	}
	cred.Authenticator.SignCount = 7

	svc.recordSignCount(&cred)

	got, err := svc.db.GetPasskeyByID(pk.ID)
	if err != nil {
		t.Fatalf("GetPasskeyByID: %v", err)
	}
	if got.SignCount != 7 {
		t.Fatalf("sign_count = %d, 期望 7（写库失败被吞掉时这里会停在旧值）", got.SignCount)
	}
}

func TestFinishLoginAdvancesSignCounter(t *testing.T) {
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "pk-login-" + store.NewUserID(), CreatedAt: store.Now()}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	pk, err := authn.Passkey(user.ID, "login-passkey", store.Now()-int64((10*time.Minute).Seconds()))
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := svc.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}
	opts, err := svc.BeginLogin(user.Username)
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	authn.SignCount = 7
	if _, err := svc.FinishLogin(user.Username, assertionRequest(t, authn, opts)); err != nil {
		t.Fatalf("FinishLogin: %v", err)
	}
	got, err := svc.db.GetPasskeyByID(pk.ID)
	if err != nil {
		t.Fatalf("GetPasskeyByID: %v", err)
	}
	if got.SignCount != 7 {
		t.Fatalf("sign_count = %d, 期望 7（登录路径上计数器不前进 = clone detection 静默降级）", got.SignCount)
	}
}

func TestFinishDiscoverableLoginAdvancesSignCounter(t *testing.T) {
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "pk-disc-" + store.NewUserID(), CreatedAt: store.Now()}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	pk, err := authn.Passkey(user.ID, "disc-passkey", store.Now()-int64((10*time.Minute).Seconds()))
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := svc.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}
	token := "disc-" + store.NewUserID()
	opts, err := svc.BeginDiscoverableLogin(token)
	if err != nil {
		t.Fatalf("BeginDiscoverableLogin: %v", err)
	}
	authn.UserHandle = []byte(user.ID)
	authn.SignCount = 7
	if _, err := svc.FinishDiscoverableLogin(token, assertionRequest(t, authn, opts)); err != nil {
		t.Fatalf("FinishDiscoverableLogin: %v", err)
	}
	got, err := svc.db.GetPasskeyByID(pk.ID)
	if err != nil {
		t.Fatalf("GetPasskeyByID: %v", err)
	}
	if got.SignCount != 7 {
		t.Fatalf("sign_count = %d, 期望 7（可发现登录路径上计数器不前进）", got.SignCount)
	}
}

func TestRecordSignCountWarnsWhenWriteFails(t *testing.T) {
	svc, pk, _ := passkeyCredForSignCount(t)
	cred, err := credentialFromStore(pk)
	if err != nil {
		t.Fatalf("credentialFromStore: %v", err)
	}
	cred.Authenticator.SignCount = 9

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	if _, err := svc.db.Exec("DROP TABLE passkeys"); err != nil {
		t.Fatalf("drop passkeys: %v", err)
	}
	svc.recordSignCount(&cred)

	logs := buf.String()
	if !strings.Contains(logs, "auth.passkey.sign_count_failed") {
		t.Fatalf("签名计数写库失败必须留下 event=auth.passkey.sign_count_failed 的 WARN，实际日志：%q", logs)
	}
	if !strings.Contains(logs, pk.ID) {
		t.Fatalf("WARN 必须带 cred_id=%s，实际日志：%q", pk.ID, logs)
	}
}
