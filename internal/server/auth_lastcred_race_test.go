package server

import (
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

// #609 的 HTTP 层回归：A 并发删两个 Passkey；B 双击「重新生成恢复码」。都必须用文件库（:memory: 被压成单连接）。

type lastCredEnv struct {
	mux      http.Handler
	db       *store.DB
	svc      *auth.Service
	userID   string
	cookie   *http.Cookie
	password string // #598⑤：重签恢复码的当前密码复核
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

	uid, err := db.InsertUser(context.Background(), "", "lastcred", "Last Cred")
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	sess, err := svc.Sessions().Create(uid, "Test · Linux")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	authH := &authHandler{svc: svc, db: db, rl: newRateLimiters(Config{})}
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
		cookie: &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token},
	}
}

func (e *lastCredEnv) do(t *testing.T, method, path string) (int, []string) {
	t.Helper()
	// #598⑤：开了密码才带 currentPassword；删 Passkey 等端点用空 body。
	payload := ""
	if e.password != "" {
		payload = `{"currentPassword":"` + e.password + `"}`
	}
	req := httptest.NewRequest(method, path, strings.NewReader(payload))
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(e.cookie)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	var body struct {
		RecoveryCodes []string `json:"recoveryCodes"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body.RecoveryCodes
}

// enablePassword 给用例账户设密码（重签恢复码要重新验证身份，#598⑤）。
func (e *lastCredEnv) enablePassword(t *testing.T, password string) {
	t.Helper()
	if _, err := e.svc.SetPassword(e.userID, "", password); err != nil {
		t.Fatalf("set password: %v", err)
	}
	// 复核判据是「密码早于会话」（#598⑤ review）：会话已先建好，这里把 updated_at 回填到
	// 1 小时前，模拟「登录前就有的密码」，而不是本会话里刚设的那把。
	rec, err := e.db.GetUserPassword(e.userID)
	if err != nil {
		t.Fatalf("get password: %v", err)
	}
	if err := e.db.SetUserPassword(e.userID, rec.Hash, store.Now()-3600); err != nil {
		t.Fatalf("backdate password: %v", err)
	}
	e.password = password
}

// holdWriteLock 在另一条连接上拿住写锁（`_txlock=immediate` → BEGIN IMMEDIATE），返回 release。
func (e *lastCredEnv) holdWriteLock(t *testing.T) (release func()) {
	t.Helper()
	tx, err := e.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("持写锁: %v", err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback() }) }
	t.Cleanup(release)
	return release
}

// waitQueued 等到持锁者 + n 个请求都拿到连接（= 每个请求都已走进写事务），替代"睡一会儿再看"。
func (e *lastCredEnv) waitQueued(t *testing.T, n int) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for e.db.Stats().InUse < n {
		select {
		case <-deadline.C:
			t.Fatalf("等不到 %d 条连接进入写事务（当前 %d）", n, e.db.Stats().InUse)
		case <-tick.C:
		}
	}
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

// 是 #609 A 的端到端回归：两个并发 DELETE 至多一个 200、另一个 409，账号始终留着 ≥1 种登录方式。
func TestDeletePasskey_ConcurrentLastTwoKeepsOneMethod(t *testing.T) {
	for round := 0; round < 6; round++ {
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
		e.waitQueued(t, 3) // 两个请求都已推进到写锁之前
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

// 是 #609 B 的端到端回归：同时发两次 POST，修好之前每轮都留下 16 个未用码。
func TestRecoveryRegenerate_DoubleClickLeavesOneBatch(t *testing.T) {
	for round := 0; round < 5; round++ {
		e := newLastCredEnv(t)
		e.enablePassword(t, "test-only-not-secret")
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
