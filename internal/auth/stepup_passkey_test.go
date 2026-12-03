package auth

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/zzjcool/anotify/internal/auth/authtest"
	"github.com/zzjcool/anotify/internal/store"
)

func passkeyStepUpFixture(t *testing.T, credentialAge time.Duration) (*Service, string, int64, *authtest.Authenticator) {
	t.Helper()
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "pk-stepup-" + store.NewUserID(), CreatedAt: store.Now()}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	createdAt := store.Now() - int64(credentialAge.Seconds())
	pk, err := authn.Passkey(user.ID, "test-passkey", createdAt)
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := svc.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}
	sess, err := svc.Sessions().Create(user.ID, "Test · Linux")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return svc, user.ID, sess.CreatedAt, authn
}

func assertionRequest(t *testing.T, authn *authtest.Authenticator, opts *protocol.CredentialAssertion) *http.Request {
	t.Helper()
	body, err := authn.Assertion(opts)
	if err != nil {
		t.Fatalf("sign assertion: %v", err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/auth/stepup/passkey", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestStepUpPasskey_PipelineMintsConsumableToken(t *testing.T) {
	svc, uid, sessionStart, authn := passkeyStepUpFixture(t, 10*time.Minute)
	opts, err := svc.BeginStepUpAssertion(uid)
	if err != nil {
		t.Fatalf("BeginStepUpAssertion: %v", err)
	}

	token, err := svc.FinishStepUpAssertion(uid, assertionRequest(t, authn, opts), sessionStart)
	if err != nil {
		t.Fatalf("FinishStepUpAssertion: %v", err)
	}
	if token == "" {
		t.Fatal("断言通过但没有签发一次性凭证")
	}
	if err := svc.ConsumeStepUp(uid, token); err != nil {
		t.Fatalf("签发的凭证必须能消费: %v", err)
	}
	if err := svc.ConsumeStepUp(uid, token); err == nil {
		t.Fatal("一次性凭证被消费两次仍然放行")
	}
}

func TestStepUpPasskey_ChallengeIsSingleUse(t *testing.T) {
	svc, uid, sessionStart, authn := passkeyStepUpFixture(t, 10*time.Minute)
	opts, err := svc.BeginStepUpAssertion(uid)
	if err != nil {
		t.Fatalf("BeginStepUpAssertion: %v", err)
	}
	if _, err := svc.FinishStepUpAssertion(uid, assertionRequest(t, authn, opts), sessionStart); err != nil {
		t.Fatalf("首次 Finish: %v", err)
	}
	// 同一份 challenge 再签一次（签名有效）也必须被拒：challenge 是一次性的。
	if _, err := svc.FinishStepUpAssertion(uid, assertionRequest(t, authn, opts), sessionStart); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("challenge 已用掉时应回 ErrStepUpRequired, got %v", err)
	}
	// 空 body 同样只回 403 语义，不能 panic。
	empty := httptest.NewRequest(http.MethodPost, "/v1/auth/stepup/passkey", bytes.NewReader([]byte(`{}`)))
	if _, err := svc.FinishStepUpAssertion(uid, empty, sessionStart); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("空 body 应回 ErrStepUpRequired, got %v", err)
	}
}

func TestStepUpPasskey_RejectsCredentialRegisteredInThisSession(t *testing.T) {
	// createdAt 在会话之后 = 偷到 Cookie 的人自己加的 Passkey，不能当复核材料。
	svc, uid, sessionStart, authn := passkeyStepUpFixture(t, -time.Minute)
	opts, err := svc.BeginStepUpAssertion(uid)
	if err != nil {
		t.Fatalf("BeginStepUpAssertion: %v", err)
	}
	if _, err := svc.FinishStepUpAssertion(uid, assertionRequest(t, authn, opts), sessionStart); !errors.Is(err, ErrStepUpFreshCredential) {
		t.Fatalf("本会话内登记的 Passkey 应被拒为 ErrStepUpFreshCredential, got %v", err)
	}
}

func TestStepUpPasskey_RejectsUnknownSession(t *testing.T) {
	svc, uid, _, authn := passkeyStepUpFixture(t, 10*time.Minute)
	opts, err := svc.BeginStepUpAssertion(uid)
	if err != nil {
		t.Fatalf("BeginStepUpAssertion: %v", err)
	}
	if _, err := svc.FinishStepUpAssertion(uid, assertionRequest(t, authn, opts), 0); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("没有会话起点时必须 fail-closed, got %v", err)
	}
}

func TestStepUpPassword_RejectsPasswordSetInThisSession(t *testing.T) {
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "pw-stepup-" + store.NewUserID(), CreatedAt: store.Now()}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	const pw = "test-only-not-secret"
	if _, err := svc.SetPassword(user.ID, "", pw); err != nil {
		t.Fatalf("set password: %v", err)
	}
	// 判据用密码行的 updated_at 作基准，不赌墙钟秒边界。
	rec, err := svc.db.GetUserPassword(user.ID)
	if err != nil {
		t.Fatalf("get password: %v", err)
	}
	// 密码是会话里刚设的：能通过 verifyKey，但不是复核材料（#598⑤ review 的复现链）。
	if err := svc.VerifyPasswordForStepUp(user.ID, pw, rec.UpdatedAt-1); !errors.Is(err, ErrStepUpFreshCredential) {
		t.Fatalf("本会话内设置的密码应被拒为 ErrStepUpFreshCredential, got %v", err)
	}
	// 密码严格早于会话（正常登录后再复核）：放行。
	if err := svc.VerifyPasswordForStepUp(user.ID, pw, rec.UpdatedAt+1); err != nil {
		t.Fatalf("会话之前的密码应放行: %v", err)
	}
	if err := svc.VerifyPasswordForStepUp(user.ID, "wrong-password", rec.UpdatedAt+1); err == nil {
		t.Fatal("错密码被放行")
	}
	if err := svc.VerifyPasswordForStepUp(user.ID, pw, 0); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("没有会话起点时必须 fail-closed, got %v", err)
	}
}
