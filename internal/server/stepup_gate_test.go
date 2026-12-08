package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// stepUpGateEnv 装配「高危操作」的完整 HTTP 面（#957）：有密码的账号、只有 Passkey 的账号。
// 每个用例一套限速器 —— 共享实例会让「第 11 次」从上个用例开始计数。
type stepUpGateEnv struct {
	mux         http.Handler
	db          *store.DB
	svc         *auth.Service
	owner       *http.Cookie
	ownerID     string
	passkeyOnly *http.Cookie
	enrollPath  string
}

func newStepUpGateEnv(t *testing.T) *stepUpGateEnv {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	svc, err := auth.NewService(db, auth.Config{
		RPDisplayName: "Anotify Test",
		RPID:          "localhost",
		RPOrigins:     []string{"http://localhost"},
		SessionTTL:    time.Hour,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	env := &stepUpGateEnv{db: db, svc: svc}
	env.owner, env.ownerID = env.addUser(t, "gate-owner", true)
	env.passkeyOnly, _ = env.addUser(t, "gate-passkey", false)

	mgr := auth.NewPasskeyEnrollManager(db, svc, 0)
	created, err := mgr.CreateSession(env.ownerID, "gate · Linux")
	if err != nil {
		t.Fatalf("create enroll session: %v", err)
	}
	if _, err := mgr.RequestKnock(created.SessionID, "Chrome · macOS", created.KnockNonce, "192.0.2.1", "Anotify-Test/1.0"); err != nil {
		t.Fatalf("knock: %v", err)
	}
	env.enrollPath = "/v1/passkey-enroll/sessions/" + created.SessionID + "/approve"

	lims := newRateLimiters(Config{})
	authH := &authHandler{svc: svc, db: db, rl: lims}
	enrollH := &passkeyEnrollHandler{mgr: mgr, db: db, rl: lims, svc: svc, throttle: newPollGuard(0)}
	sessMW := svc.Sessions().Middleware
	mux := http.NewServeMux()
	mux.Handle("/v1/auth/passkeys/register", noStore(sessMW(http.HandlerFunc(authH.addPasskeyFinish))))
	mux.Handle("/v1/auth/recovery/regenerate", noStore(sessMW(http.HandlerFunc(authH.recoveryRegenerate))))
	mux.Handle(passwordPath, noStore(sessMW(http.HandlerFunc(authH.password))))
	mux.Handle("POST /v1/passkey-enroll/sessions/{id}/approve", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.approve(w, r, r.PathValue("id"))
	}))))
	env.mux = mux
	return env
}

// addUser 建一个账号并登录；withPassword 决定它是「已有密码」还是「只有 Passkey」。
// 密码回填到会话之前：本会话新设的凭据本来就不该过复核（#598⑤ review），那会让「正例」变成负例。
func (env *stepUpGateEnv) addUser(t *testing.T, username string, withPassword bool) (*http.Cookie, string) {
	t.Helper()
	uid, err := env.db.InsertUser(context.Background(), "", username, username)
	if err != nil {
		t.Fatalf("insert user %s: %v", username, err)
	}
	sess, err := env.svc.Sessions().Create(uid, "Test · Linux")
	if err != nil {
		t.Fatalf("create session for %s: %v", username, err)
	}
	if withPassword {
		if _, err := env.svc.SetPassword(uid, "", gatePassword); err != nil {
			t.Fatalf("set password for %s: %v", username, err)
		}
		rec, err := env.db.GetUserPassword(uid)
		if err != nil {
			t.Fatalf("get password for %s: %v", username, err)
		}
		if err := env.db.SetUserPassword(uid, rec.Hash, sess.CreatedAt-3600); err != nil {
			t.Fatalf("backdate password for %s: %v", username, err)
		}
	} else if err := env.db.CreatePasskey(&store.Passkey{
		ID: "cred-" + username, UserID: uid, PublicKey: []byte{1, 2, 3},
		Name: "gate", Transports: []string{"internal"}, CreatedAt: sess.CreatedAt - 3600,
	}); err != nil {
		t.Fatalf("create passkey for %s: %v", username, err)
	}
	return &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}, uid
}

func (env *stepUpGateEnv) do(t *testing.T, method, path string, cookie *http.Cookie, body any) *httptest.ResponseRecorder {
	t.Helper()
	return env.doFrom(t, "192.0.2.1:1234", method, path, cookie, body)
}

func (env *stepUpGateEnv) doFrom(t *testing.T, remoteAddr, method, path string, cookie *http.Cookie, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = remoteAddr
	req.Header.Set("User-Agent", "Anotify-Test/1.0")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

const gatePassword = "gate-probe-not-secret"

// stepUpGateRow 登记一个「会跑复核（argon2 / 一次性凭证）的高危入口」。
// handler 是源码里的函数名，TestStepUpGate_AllCallSitesRegistered 拿它和调用点对账。
type stepUpGateRow struct {
	name    string
	handler string
	method  string
	path    func(*stepUpGateEnv) string
	cookie  func(*stepUpGateEnv) *http.Cookie
	body    func(*stepUpGateEnv) any
	// reject 是不带 proof 时的状态码：复核类入口 403，改/移除密码这类「当前密码即证明」的入口 400。
	reject int
}

var stepUpGateRows = []stepUpGateRow{
	{
		name: "recovery/regenerate", handler: "recoveryRegenerate",
		method: http.MethodPost, path: func(*stepUpGateEnv) string { return "/v1/auth/recovery/regenerate" },
		cookie: func(env *stepUpGateEnv) *http.Cookie { return env.owner },
		body:   func(*stepUpGateEnv) any { return nil }, reject: http.StatusForbidden,
	},
	{
		name: "passkeys/register", handler: "addPasskeyFinish",
		method: http.MethodPost, path: func(*stepUpGateEnv) string { return "/v1/auth/passkeys/register" },
		cookie: func(env *stepUpGateEnv) *http.Cookie { return env.owner },
		body:   func(*stepUpGateEnv) any { return nil }, reject: http.StatusForbidden,
	},
	{
		name: "passkey-enroll/approve", handler: "approve",
		method: http.MethodPost, path: func(env *stepUpGateEnv) string { return env.enrollPath },
		cookie: func(env *stepUpGateEnv) *http.Cookie { return env.owner },
		body:   func(*stepUpGateEnv) any { return nil }, reject: http.StatusForbidden,
	},
	{
		name: "password/set", handler: "passwordSet",
		method: http.MethodPost, path: func(*stepUpGateEnv) string { return passwordPath },
		cookie: func(env *stepUpGateEnv) *http.Cookie { return env.passkeyOnly },
		body:   func(*stepUpGateEnv) any { return map[string]any{"newPassword": gatePassword} }, reject: http.StatusForbidden,
	},
	{
		name: "password/change", handler: "passwordSet",
		method: http.MethodPost, path: func(*stepUpGateEnv) string { return passwordPath },
		cookie: func(env *stepUpGateEnv) *http.Cookie { return env.owner },
		body:   func(*stepUpGateEnv) any { return map[string]any{"newPassword": gatePassword} }, reject: http.StatusBadRequest,
	},
	{
		name: "password/remove", handler: "passwordRemove",
		method: http.MethodDelete, path: func(*stepUpGateEnv) string { return passwordPath },
		cookie: func(env *stepUpGateEnv) *http.Cookie { return env.owner },
		body:   func(*stepUpGateEnv) any { return nil }, reject: http.StatusBadRequest,
	},
}

// TestStepUpGate_RateLimitedAndRejectsWithoutProof 是 #957 的防回退表：每个登记在案的入口
// ①不带 proof 一律拒绝（不是 2xx），②第 11 次回 429 —— 限速先于复核，所以拿不出 proof 的
// 请求也在计数（否则「先猜 10 次密码」之后仍能用正确密码继续试）。
func TestStepUpGate_RateLimitedAndRejectsWithoutProof(t *testing.T) {
	for _, row := range stepUpGateRows {
		t.Run(row.name, func(t *testing.T) {
			env := newStepUpGateEnv(t)
			assertStepUpQuotaTrips(t, func() *httptest.ResponseRecorder {
				return env.do(t, row.method, row.path(env), row.cookie(env), row.body(env))
			}, row.reject)
		})
	}
}

// assertStepUpQuotaTrips 断言前 N 次都是 reject、第 N+1 次是 429（带 Retry-After），N 取 user 维额度。
func assertStepUpQuotaTrips(t *testing.T, do func() *httptest.ResponseRecorder, reject int) {
	t.Helper()
	for i := 1; i <= rlStepUpPasswordUserPerMin; i++ {
		rr := do()
		if rr.Code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次就 429 了（额度 %d/min）", i, rlStepUpPasswordUserPerMin)
		}
		if rr.Code != reject {
			t.Fatalf("第 %d 次 = %d, want %d（body=%s）", i, rr.Code, reject, rr.Body.String())
		}
	}
	rr := do()
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("第 %d 次 = %d, want 429（body=%s）",
			rlStepUpPasswordUserPerMin+1, rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Retry-After") == "" {
		t.Error("429 必须带 Retry-After")
	}
}

// TestStepUpGate_QuotaIsPerDimension 分别钉住两维额度：同 IP 换用户只剩 IP 维，同用户换 IP
// 只剩 user 维。两维额度相同时，只删掉任一维也不会让上面的表驱动用例变红（#957 review）。
func TestStepUpGate_QuotaIsPerDimension(t *testing.T) {
	t.Run("同 IP 换用户 → IP 维到顶", func(t *testing.T) {
		env := newStepUpGateEnv(t)
		i := 0
		assertStepUpQuotaTrips(t, func() *httptest.ResponseRecorder {
			i++
			cookie, _ := env.addUser(t, fmt.Sprintf("gate-ip-%d", i), false)
			return env.do(t, http.MethodPost, "/v1/auth/recovery/regenerate", cookie, nil)
		}, http.StatusForbidden)
	})
	t.Run("同用户换 IP → user 维到顶", func(t *testing.T) {
		env := newStepUpGateEnv(t)
		i := 0
		assertStepUpQuotaTrips(t, func() *httptest.ResponseRecorder {
			i++
			return env.doFrom(t, fmt.Sprintf("198.51.100.%d:%d", i, 1000+i),
				http.MethodPost, "/v1/auth/recovery/regenerate", env.owner, nil)
		}, http.StatusForbidden)
	})
}

// TestStepUpGate_AllCallSitesRegistered 把「新增高危端点必须登记进表」变成机检：源码里每一个
// 复核闸门调用点都必须有对应的 stepUpGateRows.handler，未登记的新入口直接红（#957）。
func TestStepUpGate_AllCallSitesRegistered(t *testing.T) {
	gateFuncs := map[string]bool{"verifyStepUpOrReject": true, "guardStepUpRate": true}
	registered := map[string]bool{}
	for _, row := range stepUpGateRows {
		registered[row.handler] = true
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	fset := token.NewFileSet()
	seen := map[string]string{}
	scanned := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "stepup.go" {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		scanned++
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var callee string
				switch f := call.Fun.(type) {
				case *ast.Ident:
					callee = f.Name
				case *ast.SelectorExpr:
					callee = f.Sel.Name
				}
				if gateFuncs[callee] {
					seen[fn.Name.Name] = name
				}
				return true
			})
		}
	}
	if scanned == 0 {
		t.Fatal("扫了 0 个文件 —— 目录不对，这条用例会静默变绿")
	}
	if len(seen) == 0 {
		t.Fatal("源码里找不到任何复核闸门调用点 —— 判据坏了")
	}

	got := make([]string, 0, len(seen))
	for fn := range seen {
		got = append(got, fn)
	}
	sort.Strings(got)
	want := make([]string, 0, len(registered))
	for fn := range registered {
		want = append(want, fn)
	}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("闸门调用点 %v 与登记的 handler %v 对不上：新增/删除了高危入口却没改 stepUpGateRows", got, want)
	}
}
