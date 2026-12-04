package auth

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/store"
)

// TestStepUpPassword_RejectsBootstrappedAccount 守住 #890 的另一半：标记落在账号上，
// 所以「自举 → 退出 → 用新密码登成新会话」也过不了复核；未置位时 proven 路径不回归。
func TestStepUpPassword_RejectsBootstrappedAccount(t *testing.T) {
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "boot-pw-" + store.NewUserID(), CreatedAt: store.Now() - 3600}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	const pw = "test-only-not-secret"
	if _, err := svc.SetPassword(user.ID, "", pw); err != nil {
		t.Fatalf("set password: %v", err)
	}
	rec, err := svc.db.GetUserPassword(user.ID)
	if err != nil {
		t.Fatalf("get password: %v", err)
	}

	if err := svc.VerifyPasswordForStepUp(user.ID, pw, rec.UpdatedAt+1); err != nil {
		t.Fatalf("未置位时会话之前的密码应放行: %v", err)
	}
	if err := svc.MarkBootstrapOnly(user.ID); err != nil {
		t.Fatalf("MarkBootstrapOnly: %v", err)
	}
	if st, err := svc.PasswordStatus(user.ID); err != nil || !st.BootstrapOnly {
		t.Fatalf("PasswordStatus 必须报出自举标记: st=%+v err=%v", st, err)
	}
	if err := svc.VerifyPasswordForStepUp(user.ID, pw, rec.UpdatedAt+1); !errors.Is(err, ErrStepUpBootstrapOnly) {
		t.Fatalf("置位后正确的旧密码也应被拒为 ErrStepUpBootstrapOnly, got %v", err)
	}
	if err := svc.VerifyPasswordForStepUp(user.ID, "wrong-password", rec.UpdatedAt+1); !errors.Is(err, errCurrentPasswordWrong) {
		t.Fatalf("密码本身错时仍要报 ErrCurrentPasswordWrong（文案指向输错而不是标记）, got %v", err)
	}
}

// TestStepUpPasskey_RejectsBootstrappedAccount 是零因子账户唯一的复核路径（Passkey 断言）：
// 置位后必须拒，而不是给它签一张一次性凭证（#890）。
func TestStepUpPasskey_RejectsBootstrappedAccount(t *testing.T) {
	svc, uid, sessionStart, authn := passkeyStepUpFixture(t, 10*time.Minute)
	if _, err := svc.FinishStepUpAssertion(uid, httptest.NewRequest(http.MethodPost, "/v1/auth/stepup/passkey", bytes.NewReader([]byte(`{}`))), sessionStart); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("前置：没有 challenge 时应回 ErrStepUpRequired, got %v", err)
	}
	if err := svc.MarkBootstrapOnly(uid); err != nil {
		t.Fatalf("MarkBootstrapOnly: %v", err)
	}
	opts, err := svc.BeginStepUpAssertion(uid)
	if err != nil {
		t.Fatalf("BeginStepUpAssertion: %v", err)
	}
	if _, err := svc.FinishStepUpAssertion(uid, assertionRequest(t, authn, opts), sessionStart); !errors.Is(err, ErrStepUpBootstrapOnly) {
		t.Fatalf("置位后合法的 Passkey 断言也应被拒为 ErrStepUpBootstrapOnly, got %v", err)
	}
}

// TestFinishAddCredential_InvalidAttestationDoesNotMark 守住 #890 review 第 4 条：
// 标记必须落在 attestation 校验之后、凭证写入之前 —— 校验不过的请求不留永久标记。
func TestFinishAddCredential_InvalidAttestationDoesNotMark(t *testing.T) {
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "boot-add-" + store.NewUserID(), CreatedAt: store.Now() - 3600}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if _, err := svc.BeginAddCredential(user.ID); err != nil {
		t.Fatalf("BeginAddCredential: %v", err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/auth/passkeys/register",
		bytes.NewReader([]byte(`{"id":"bad","rawId":"bad","type":"public-key","response":{"clientDataJSON":"e30","attestationObject":"e30"}}`)))
	r.Header.Set("Content-Type", "application/json")
	if err := svc.FinishAddCredential(user.ID, "bad", r, true); err == nil {
		t.Fatal("坏 attestation 应失败")
	}
	if only, err := svc.db.UserBootstrapOnly(user.ID); err != nil || only {
		t.Fatalf("校验不过的补建不得留下自举标记: only=%v err=%v", only, err)
	}
	if pks, err := svc.db.ListPasskeysByUser(user.ID); err != nil || len(pks) != 0 {
		t.Fatalf("坏 attestation 不得落库: n=%d err=%v", len(pks), err)
	}
}
