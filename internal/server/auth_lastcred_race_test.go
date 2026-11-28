package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// 本文件是 issue #609 的 HTTP 层回归：
//
//	A. 并发删两个 Passkey（两个标签页 / 双击）不能再把账号删到 0 个登录方式；
//	B. 「重新生成恢复码」双击之后，账号恰好留下**一批**（8 个）未用码，而不是 16 个。
//
// 两条的根因都是跨池 check-then-act：连接池是 8（store.go:38），"先查后写"的两个请求
// 各自看到对方变更前的状态，双双放行。修法是把守卫与写入放进 store 的同一个
// BEGIN IMMEDIATE 事务（store.DeletePasskeyGuarded / store.ReplaceUnusedRecoveryCodes）。
//
// **必须用文件库**：`:memory:` 在 store.Open 里被强制成单连接（每连接一份内存库），
// 那条路径天然串行，测不出这类 bug。

type lastCredEnv struct {
	mux    http.Handler
	db     *store.DB
	svc    *auth.Service
	userID string
	cookie *http.Cookie
}

func newLastCredEnv(t *testing.T) *lastCredEnv {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "lastcred.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	svc, err := auth.NewService(db, auth.Config{
		RPDisplayName: "Anotify Test",
		RPID:          "localhost",
		RPOrigins:     []string{"http://localhost"},
		SessionTTL:    time.Hour,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	// 无密码账号：只剩 Passkey 这一种登录方式。
	uid, err := db.InsertUser(context.Background(), "", "lastcred", "Last Cred")
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	sess, err := svc.Sessions().Create(uid, "Test · Linux")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	authH := &authHandler{svc: svc, db: db}
	sessMW := svc.Sessions().Middleware
	mux := http.NewServeMux()
	mux.Handle("/v1/auth/passkeys/", noStore(sessMW(http.HandlerFunc(authH.passkeysItem))))
	mux.Handle("/v1/auth/recovery/regenerate", noStore(sessMW(http.HandlerFunc(authH.recoveryRegenerate))))
	mux.Handle("/v1/auth/", noStore(http.HandlerFunc(authH.ServeHTTP)))

	return &lastCredEnv{
		mux:    mux,
		db:     db,
		svc:    svc,
		userID: uid,
		cookie: &http.Cookie{Name: auth.SessionCookieName, Value: sess.ID},
	}
}

// do 发一个已登录请求，返回 (状态码, 解码后的 body 里 recoveryCodes)。
func (e *lastCredEnv) do(t *testing.T, method, path string) (int, []string) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(nil))
	req.AddCookie(e.cookie)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	var body struct {
		RecoveryCodes []string `json:"recoveryCodes"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body.RecoveryCodes
}

// holdWriteLock 在另一条连接上拿住写锁，返回 release。
//
// 这是把"并发窗口"变成确定交错点的工具（与 issue 复现同法）：写者会排在
// busy_timeout 里，等 release 之后才开事务。
func (e *lastCredEnv) holdWriteLock(t *testing.T) (release func()) {
	t.Helper()
	tx, err := e.db.BeginTx(context.Background(), nil) // _txlock=immediate → BEGIN IMMEDIATE
	if err != nil {
		t.Fatalf("持写锁: %v", err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback() }) }
	t.Cleanup(release)
	return release
}

func (e *lastCredEnv) addPasskey(t *testing.T, id string) {
	t.Helper()
	if err := e.db.CreatePasskey(&store.Passkey{
		ID: id, UserID: e.userID, PublicKey: []byte{1}, Name: id,
		Transports: []string{}, CreatedAt: store.Now(),
	}); err != nil {
		t.Fatalf("create passkey %s: %v", id, err)
	}
}

// TestDeletePasskey_ConcurrentLastTwoKeepsOneMethod 是 #609 A 的回归。
//
// 两个并发 DELETE 至多一个 200，另一个 409；账号始终留着 ≥1 种登录方式。
// 修好之前这里是两个 200 + 0 Passkey + 0 密码（账号只能靠恢复码进）。
func TestDeletePasskey_ConcurrentLastTwoKeepsOneMethod(t *testing.T) {
	const rounds = 3
	for round := 0; round < rounds; round++ {
		e := newLastCredEnv(t)
		e.addPasskey(t, "pk-a")
		e.addPasskey(t, "pk-b")

		release := e.holdWriteLock(t)
		var (
			wg     sync.WaitGroup
			start  = make(chan struct{})
			codes  = make([]int, 2)
			bodies = make([]string, 2)
		)
		wg.Add(2)
		for i, id := range []string{"pk-a", "pk-b"} {
			go func(i int, id string) {
				defer wg.Done()
				<-start
				req := httptest.NewRequest(http.MethodDelete, "/v1/auth/passkeys/"+id, nil)
				req.AddCookie(e.cookie)
				rec := httptest.NewRecorder()
				e.mux.ServeHTTP(rec, req)
				codes[i], bodies[i] = rec.Code, rec.Body.String()
			}(i, id)
		}
		close(start)
		time.Sleep(300 * time.Millisecond) // 两个请求都已推进到写锁之前
		release()
		wg.Wait()

		left, err := e.db.ListPasskeysByUser(e.userID)
		if err != nil {
			t.Fatalf("round %d: list passkeys: %v", round, err)
		}
		pw, err := e.db.GetUserPassword(e.userID)
		if err != nil {
			t.Fatalf("round %d: password: %v", round, err)
		}
		if len(left) == 0 && pw.Hash == "" {
			t.Fatalf("round %d: 账号 0 Passkey + 0 password（两个删除都返回 %d/%d）", round, codes[0], codes[1])
		}
		okRun, blocked := 0, 0
		for i, c := range codes {
			switch c {
			case 200:
				okRun++
			case 409:
				blocked++
				if !strings.Contains(bodies[i], "至少保留一种登录方式") {
					t.Fatalf("round %d: 409 文案不对: %s", round, bodies[i])
				}
			default:
				t.Fatalf("round %d: 意外状态码 %d: %s", round, c, bodies[i])
			}
		}
		if okRun != 1 || blocked != 1 || len(left) != 1 {
			t.Fatalf("round %d: 成功=%d 拒绝=%d 剩余=%d, 期望 1/1/1", round, okRun, blocked, len(left))
		}
	}
}

// recoveryPrefix 是服务端的定位前缀（normalize 后前 8 个字符）。
func recoveryPrefix(code string) string {
	n := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
	if len(n) > 8 {
		n = n[:8]
	}
	return n
}

// TestRecoveryRegenerate_DoubleClickLeavesOneBatch 是 #609 B 的回归。
//
// 双击「重新生成恢复码」= 同时发两次 POST。修好之前 10/10 轮都留下 16 个未用码，
// 而用户只看得到其中一批——另一批明文已经下发过、用户却以为它作废了。
// 修好后账号恰好持有**最后一次返回的那 8 个**码（页面确认框的原话）。
func TestRecoveryRegenerate_DoubleClickLeavesOneBatch(t *testing.T) {
	const rounds = 5
	for round := 0; round < rounds; round++ {
		e := newLastCredEnv(t)
		var (
			wg      sync.WaitGroup
			start   = make(chan struct{})
			codes   = make([]int, 2)
			batches = make([][]string, 2)
		)
		wg.Add(2)
		for i := 0; i < 2; i++ {
			go func(i int) {
				defer wg.Done()
				<-start
				codes[i], batches[i] = e.do(t, http.MethodPost, "/v1/auth/recovery/regenerate")
			}(i)
		}
		close(start)
		wg.Wait()

		for i, c := range codes {
			if c != 200 {
				t.Fatalf("round %d: 第 %d 次重签返回 %d", round, i+1, c)
			}
			if len(batches[i]) != 8 {
				t.Fatalf("round %d: 第 %d 次重签返回 %d 个码, 期望 8", round, i+1, len(batches[i]))
			}
		}
		n, err := e.db.CountUnusedRecoveryCodes(e.userID)
		if err != nil {
			t.Fatalf("round %d: count: %v", round, err)
		}
		if n != 8 {
			t.Fatalf("round %d: 未用恢复码 = %d, 期望恰好 8（并发两次重签不能留两批）", round, n)
		}
		// 更进一步：留下的必须是**同一批**的 8 个，不能是两批混在一起。
		live, err := e.db.ListUnusedRecoveryCodesByUser(e.userID)
		if err != nil {
			t.Fatalf("round %d: list: %v", round, err)
		}
		liveSet := map[string]bool{}
		for _, r := range live {
			liveSet[r.Prefix] = true
		}
		matched := false
		for _, b := range batches {
			set := map[string]bool{}
			for _, c := range b {
				set[recoveryPrefix(c)] = true
			}
			if len(set) != len(liveSet) {
				continue
			}
			same := true
			for p := range set {
				if !liveSet[p] {
					same = false
					break
				}
			}
			if same {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("round %d: 存活码不属于任何一次返回的批次（两批混在一起了）", round)
		}
	}
}
