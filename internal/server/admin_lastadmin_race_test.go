package server

// #597:「至少保留一个启用的超管」守卫的 HTTP 层确定性回归。
//
// 复现形状与 issue 一致：**文件库 + 生产同款连接池 8**，两条请求（两个超管
// 各自带着自己的会话，互相降权/互禁）在写锁被占住时都先穿过中间件、再在
// busy_timeout 里排队，放锁后依次落库。
//
// 修复前：applyRoleChange / applyDisabledChange 是「池上读计数 → 池上写」
// 两次独立操作，两个守卫都读到写前状态，两条 UPDATE 都落库 → 0 个 admin。
// 修复后：守卫与被守卫的写是同一条条件 UPDATE（store.UpdateUserRoleGuarded /
// UpdateUserDisabledGuarded），第二条一定看到第一条的结果 → 恰好一条 409。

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

// adminRaceEnv 是并发用例的环境：文件库（池 8）+ 共用的 mux + 会话管理器。
type adminRaceEnv struct {
	t   *testing.T
	mux http.Handler
	db  *store.DB
	sm  *auth.SessionManager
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
	adminMW := sm.Middleware(svc.AdminMiddleware(http.HandlerFunc(adminH.ServeHTTP)))
	mux := http.NewServeMux()
	mux.Handle("/v1/admin", noStore(adminMW))
	mux.Handle("/v1/admin/", noStore(adminMW))
	return &adminRaceEnv{t: t, mux: mux, db: db, sm: sm}
}

// addAdmin 建一个超管（可带禁用态）并给它一个已登录会话。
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
	return u, &http.Cookie{Name: auth.SessionCookieName, Value: sess.ID}
}

// do 发一个请求（并发用例里不能用 adminReq：它带 t.Helper，Fatal 只能在主 goroutine）。
func (e *adminRaceEnv) do(method, path string, body any, cookie *http.Cookie) (int, string) {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// enabledAdmins 数「启用的 admin」——#597 的不变量口径（已禁用的不算）。
func (e *adminRaceEnv) enabledAdmins() int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(
		`SELECT COUNT(*) FROM users WHERE role = ? AND disabled = 0`, store.RoleAdmin).Scan(&n); err != nil {
		e.t.Fatalf("count enabled admins: %v", err)
	}
	return n
}

// warm 预热一个会话，让它对 `/v1/admin` 的一次 GET 成功（= 会话缓存命中 + last_seen 已刷新）。
//
// 为什么必须先预热：会话中间件对**每个会话**每 60s 做一次 touchSession，
// 而它是**同步写**（session_cache.go:262-265）。那是一个与本次竞态无关的写者——
// 它同样要排在我持住的写锁上，于是「哪条请求先穿过中间件」变成靠调度器碰运气
// （实测：没预热时两条互禁的用例会退化成 401/200，因为第二条的中间件在第一条
// 提交之后才读到「账户已被禁用」）。预热后这条写不再发生，
// 竞态窗口里只剩「读用户 → 条件写」两步，交错由锁决定。
func (e *adminRaceEnv) warm(cookie *http.Cookie) {
	e.t.Helper()
	if code, body := e.do("GET", "/v1/admin", nil, cookie); code != http.StatusOK {
		e.t.Fatalf("预热会话失败: %d %s", code, body)
	}
}

// race 持写锁并发跑两个请求，返回各自的状态码。
//
// 持锁的目的不是制造竞争，而是把交错**固定**下来：WAL 下读不被写锁挡住，
// 两条请求都能穿过 AdminMiddleware（各自读到写前状态），随后两条条件写
// 在 busy_timeout 里排队等锁，放锁后依次落库。issue 里
// 「不持锁 50 轮 0 次撞上」正是因为窗口只有几百微秒。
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

	var c1, c2 int
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); c1, _ = f1() }()
	go func() { defer wg.Done(); c2, _ = f2() }()
	// 等两条请求都走到「条件写在等写锁」（远小于 busy_timeout 的 5000ms）
	time.Sleep(500 * time.Millisecond)
	if err := tx.Rollback(); err != nil {
		e.t.Fatalf("release lock: %v", err)
	}
	wg.Wait()
	return c1, c2
}

// assertOneAcceptedOneRejected 断言「恰好一条 200、一条 409」。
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

// TestAdmin_LastAdminDemoteRace 两个超管并发**互相降权**：恰好一条 409，库里仍有启用 admin。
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

// TestAdmin_LastAdminDisableRace 两个超管并发**互相禁用**：恰好一条 409，库里仍有启用 admin。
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

// TestAdmin_LastAdminDisableRace_DisabledAdminNotCounted 是 issue 的 C 场景：
// admin = {A 启用, B 启用, C **已禁用**}，A、B 并发互禁。
//
// 口径若沿用 AdminCount（把已禁用的 C 也算成「还有别的 admin」），两条都放行 →
// 0 个启用 admin。守卫必须只数启用的 admin。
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

// TestAdmin_GuardedWriteNotFound 条件写把「0 行」区分为 404/409 后，
// 不存在的目标仍必须是 404（旧实现靠预先 GetUserByID 判的，这里钉住回归）。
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
