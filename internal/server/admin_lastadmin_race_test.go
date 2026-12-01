package server

// #597 的 HTTP 层确定性回归：两个超管并发互降/互禁，必须恰好一条 409（修复前两条都落库）。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

type adminRaceEnv struct {
	t    *testing.T
	mux  http.Handler
	db   *store.DB
	sm   *auth.SessionManager
	gate chan struct{} // 「已越过会话 + 超管中间件」的到达通知，见 awaitGate
}

func newAdminRaceEnv(t *testing.T) *adminRaceEnv {
	t.Helper()
	db, err := store.OpenWithConns(filepath.Join(t.TempDir(), "lastadmin.db"), 8)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	sm := auth.NewSessionManager(db, 0, false)
	svc, err := auth.NewService(db, auth.Config{
		RPDisplayName: "Anotify Test", RPID: "localhost", RPOrigins: []string{"http://localhost"},
	})
	if err != nil {
		t.Fatalf("new auth svc: %v", err)
	}
	adminH := &adminHandler{db: db, svc: svc}
	// gate：中间件的角色检查也是库读，放锁前须确认两条都已越过它（否则另一条在中间件就 403）。
	gate := make(chan struct{}, 8)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gate <- struct{}{}
		adminH.ServeHTTP(w, r)
	})
	adminMW := sm.Middleware(svc.AdminMiddleware(inner))
	mux := http.NewServeMux()
	mux.Handle("/v1/admin", noStore(adminMW))
	mux.Handle("/v1/admin/", noStore(adminMW))
	return &adminRaceEnv{t: t, mux: mux, db: db, sm: sm, gate: gate}
}

func (e *adminRaceEnv) awaitGate(what string) {
	e.t.Helper()
	select {
	case <-e.gate:
	case <-time.After(queueLimit):
		e.t.Fatalf("等 %s 超时（%v）：请求没有越过中间件", what, queueLimit)
	}
}

func (e *adminRaceEnv) addAdmin(name string, disabled bool) (*store.User, *http.Cookie) {
	e.t.Helper()
	u := &store.User{
		ID: store.NewUserID(), Username: name, DisplayName: name,
		Role: store.RoleAdmin, Disabled: disabled, CreatedAt: store.Now(),
	}
	if err := e.db.CreateUser(u); err != nil {
		e.t.Fatalf("create %s: %v", name, err)
	}
	sess, err := e.sm.Create(u.ID, name+" · test")
	if err != nil {
		e.t.Fatalf("session %s: %v", name, err)
	}
	return u, &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}
}

func (e *adminRaceEnv) do(method, path string, body any, cookie *http.Cookie) (int, string) {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (e *adminRaceEnv) enabledAdmins() int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(
		`SELECT COUNT(*) FROM users WHERE role = ? AND disabled = 0`, store.RoleAdmin).Scan(&n); err != nil {
		e.t.Fatalf("count enabled admins: %v", err)
	}
	return n
}

func (e *adminRaceEnv) warm(cookie *http.Cookie) {
	e.t.Helper()
	if code, body := e.do("GET", "/v1/admin", nil, cookie); code != http.StatusOK {
		e.t.Fatalf("预热会话失败: %d %s", code, body)
	}
	<-e.gate // 预热那次请求也越过了中间件，消耗掉它的到达通知
}

// race 持写锁跑两个请求：起 f1 → 等它越过中间件 → 起 f2 → 等两条都借出连接并稳定 20ms → 放锁。
func (e *adminRaceEnv) race(f1, f2 func() (int, string)) (int, int) {
	e.t.Helper()
	ctx := context.Background()
	conn, err := e.db.Conn(ctx)
	if err != nil {
		e.t.Fatalf("grab lock conn: %v", err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil) // DSN _txlock=immediate → BEGIN IMMEDIATE
	if err != nil {
		e.t.Fatalf("begin lock tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	base := int(e.db.Stats().InUse) // 上面那条持锁连接已经借出
	var c1, c2 int
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); c1, _ = f1() }()
	e.awaitGate("第一条请求越过中间件")
	go func() { defer wg.Done(); c2, _ = f2() }()
	e.awaitGate("第二条请求越过中间件")
	held := 0                                // 连续命中计数：瞬时命中可能是旧实现的条件读（微秒级），不是等写锁
	tick := time.NewTicker(time.Millisecond) // 「卡在写锁上」会一直保持到我放锁，20ms 远小于 busy_timeout(5000ms)
	defer tick.Stop()
	expire := time.After(queueLimit)
	for held < 20 {
		if int(e.db.Stats().InUse) >= base+2 {
			held++
		} else {
			held = 0
		}
		select {
		case <-expire:
			e.t.Fatalf("等两条请求在写锁上排队超时（%v）：同时借出的连接只有 %d 个（要 %d 个且稳定 20ms）",
				queueLimit, e.db.Stats().InUse, base+2)
		case <-tick.C:
		}
	}
	if err := tx.Rollback(); err != nil {
		e.t.Fatalf("release lock: %v", err)
	}
	wg.Wait()
	return c1, c2
}

// queueLimit 是轮询上限（判据 db.Stats().InUse），必须远小于 DSN 的 busy_timeout(5000ms)。
const queueLimit = 2 * time.Second

func assertOneAcceptedOneRejected(t *testing.T, what string, a, b int) {
	t.Helper()
	ok, rejected := 0, 0
	for _, code := range []int{a, b} {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			rejected++
		}
	}
	if ok != 1 || rejected != 1 {
		t.Fatalf("%s：两条并发请求应恰好一条 200、一条 409, got %d/%d", what, a, b)
	}
}

func TestAdmin_LastAdminDemoteRace(t *testing.T) {
	env := newAdminRaceEnv(t)
	a, aCookie := env.addAdmin("alice", false)
	b, bCookie := env.addAdmin("bob", false)
	env.warm(aCookie)
	env.warm(bCookie)

	c1, c2 := env.race(
		func() (int, string) {
			return env.do("PATCH", "/v1/admin/users/"+b.ID+"/role", map[string]string{"role": store.RoleMember}, aCookie)
		},
		func() (int, string) {
			return env.do("PATCH", "/v1/admin/users/"+a.ID+"/role", map[string]string{"role": store.RoleMember}, bCookie)
		},
	)
	assertOneAcceptedOneRejected(t, "互相降权", c1, c2)
	if n := env.enabledAdmins(); n != 1 {
		t.Fatalf("应有 1 个启用 admin（不是 0）, got %d", n)
	}
}

func TestAdmin_LastAdminDisableRace(t *testing.T) {
	env := newAdminRaceEnv(t)
	a, aCookie := env.addAdmin("alice", false)
	b, bCookie := env.addAdmin("bob", false)
	env.warm(aCookie)
	env.warm(bCookie)

	c1, c2 := env.race(
		func() (int, string) {
			return env.do("POST", "/v1/admin/users/"+b.ID+"/disable", nil, aCookie)
		},
		func() (int, string) {
			return env.do("POST", "/v1/admin/users/"+a.ID+"/disable", nil, bCookie)
		},
	)
	assertOneAcceptedOneRejected(t, "互相禁用", c1, c2)
	if n := env.enabledAdmins(); n != 1 {
		t.Fatalf("应有 1 个启用 admin（不是 0）, got %d", n)
	}
}

func TestAdmin_LastAdminDisableRace_DisabledAdminNotCounted(t *testing.T) {
	env := newAdminRaceEnv(t)
	a, aCookie := env.addAdmin("alice", false)
	b, bCookie := env.addAdmin("bob", false)
	env.addAdmin("carol", true) // 已禁用的 admin：不算「还有别的 admin」
	env.warm(aCookie)
	env.warm(bCookie)

	c1, c2 := env.race(
		func() (int, string) {
			return env.do("POST", "/v1/admin/users/"+b.ID+"/disable", nil, aCookie)
		},
		func() (int, string) {
			return env.do("POST", "/v1/admin/users/"+a.ID+"/disable", nil, bCookie)
		},
	)
	assertOneAcceptedOneRejected(t, "A、B 互禁（C 已禁用）", c1, c2)
	if n := env.enabledAdmins(); n != 1 {
		t.Fatalf("应有 1 个启用 admin（已禁用的 carol 不能顶替）, got %d", n)
	}
}

func TestAdmin_GuardedWriteNotFound(t *testing.T) {
	env := newAdminRaceEnv(t)
	_, aCookie := env.addAdmin("alice", false)

	code, body := env.do("PATCH", "/v1/admin/users/usr_ghost/role",
		map[string]string{"role": store.RoleMember}, aCookie)
	if code != http.StatusNotFound {
		t.Fatalf("改角色：不存在的用户应 404, got %d body=%s", code, body)
	}
	code, body = env.do("POST", "/v1/admin/users/usr_ghost/disable", nil, aCookie)
	if code != http.StatusNotFound {
		t.Fatalf("禁用：不存在的用户应 404, got %d body=%s", code, body)
	}
	code, body = env.do("POST", "/v1/admin/users/usr_ghost/enable", nil, aCookie)
	if code != http.StatusNotFound {
		t.Fatalf("启用：不存在的用户应 404, got %d body=%s", code, body)
	}
}
