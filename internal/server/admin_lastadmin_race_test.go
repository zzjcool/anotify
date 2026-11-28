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
	// gate 插在「中间件之后、handler 之前」：请求越过会话 + 超管中间件时登记一次。
	//
	// 为什么需要它：中间件里的角色/禁用态检查也是**库读**。若放锁前不确认两条请求都
	// 已越过中间件，先落库的那条会让另一条在中间件就被 403/401——那是顺序执行，
	// 不是 #597 的「两条都读到写前状态」，断言 200/409 就退化成假红。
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

// awaitGate 等一条请求越过中间件（上限 queueLimit，超时判红而不是挂到 go test 总超时）。
func (e *adminRaceEnv) awaitGate(what string) {
	e.t.Helper()
	select {
	case <-e.gate:
	case <-time.After(queueLimit):
		e.t.Fatalf("等 %s 超时（%v）：请求没有越过中间件", what, queueLimit)
	}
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
	<-e.gate // 预热那次请求也越过了中间件，消耗掉它的到达通知
}

// race 持写锁并发跑两个请求，返回各自的状态码。
//
// 持锁的目的不是「制造竞争」，而是把交错**固定**下来；顺序是构造出来的：
//
//  1. 起 f1，等它越过中间件（gate）——中间件的会话/角色检查已经读完、不会再变；
//  2. 起 f2，等它也越过中间件；
//  3. 等两条都借出连接（= handler 里的库调用已经开始，写正排在写锁上）；
//  4. 放锁，两条写在 SQLite 里依次落库。
//
// ①②④ 保证「两条都读到写前状态」，③ 保证放锁时它们已经在写路径上。issue 里
// 「不持锁 50 轮 0 次撞上」正是因为窗口只有几百微秒；这里把窗口换成锁的持有时长。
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
	waitUntil(e.t, "两条请求都在写路径上（写锁排队）", func() bool {
		return int(e.db.Stats().InUse) >= base+2
	}, queueLimit)
	if err := tx.Rollback(); err != nil {
		e.t.Fatalf("release lock: %v", err)
	}
	wg.Wait()
	return c1, c2
}

// queueLimit 是「等请求进入写锁排队」的轮询上限，**不是**「等一会儿」。
//
// 判据用的是 db.Stats().InUse：驱动在 SQLite 的 busy handler 里等写锁时，语句还没开始
// 执行但连接已经借出。所以 InUse 达标 = 请求已经越过中间件、正排在写锁上。
// issue 里的复现用 time.Sleep(500ms) 表达同一件事，但裸 sleep 在慢机器上要么假绿
// 要么假红，而且测试纪律棘轮（scripts/check-test-discipline.mjs 的 go/time.Sleep）
// 不允许新增。上限必须远小于 DSN 的 busy_timeout(5000ms)，否则写自己先报锁超时。
const queueLimit = 2 * time.Second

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
