package store

// #597：「至少保留一个**启用的**超级管理员」守卫的 store 侧用例。
//
// 旧实现是 AdminCount() → UpdateUserRole() 两次池操作（池 = 8，store.go:38），
// 两条并发请求之间没有串行化。本文件的用例分两层：
//
//  1. 单元语义：条件写的口径（只数**启用的** admin）、放行/拒绝的边界；
//  2. 确定性并发：用一条独立连接持住写锁，把「两条写都读到写前状态、
//     再排队落库」这一交错固定下来（不靠调度器运气）。

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// mkGuardUser 建一个指定角色/禁用态的用户（守卫用例不关心命名空间）。
func mkGuardUser(t *testing.T, db *DB, name, role string, disabled bool) *User {
	t.Helper()
	u := &User{
		ID: NewUserID(), Username: name, DisplayName: name,
		Role: role, Disabled: disabled, CreatedAt: Now(),
	}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create user %s: %v", name, err)
	}
	return u
}

// enabledAdminCount 数「**启用的** admin」——#597 的不变量口径。
func enabledAdminCount(t *testing.T, db *DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM users WHERE role = ? AND disabled = 0`, RoleAdmin).Scan(&n); err != nil {
		t.Fatalf("count enabled admins: %v", err)
	}
	return n
}

// mustRole 读回用户的当前角色（断言「被拒绝的写真的没落库」）。
func mustRole(t *testing.T, db *DB, id string) string {
	t.Helper()
	u, err := db.GetUserByID(id)
	if err != nil {
		t.Fatalf("get user %s: %v", id, err)
	}
	return u.Role
}

// TestUpdateUserRoleGuarded 验证降权守卫的口径与边界（#597）。
func TestUpdateUserRoleGuarded(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	// 场景 A：唯一**启用的** admin 降权 → 拒绝。
	// c 是已禁用的 admin：它进不了后台，不能算成「还有别的 admin」（旧 AdminCount 就是这么错的）。
	a := mkGuardUser(t, db, "a", RoleAdmin, false)
	c := mkGuardUser(t, db, "c", RoleAdmin, true)
	m := mkGuardUser(t, db, "m", RoleMember, false)

	if err := db.UpdateUserRoleGuarded(ctx, a.ID, RoleMember); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("降权唯一启用的 admin 应 ErrLastAdmin, got %v", err)
	}
	if got := mustRole(t, db, a.ID); got != RoleAdmin {
		t.Errorf("被拒绝的降权不能落库, role=%q", got)
	}

	// 目标不是 admin：不需要守卫（幂等，不减少启用 admin 数）
	if err := db.UpdateUserRoleGuarded(ctx, m.ID, RoleMember); err != nil {
		t.Errorf("降权 member 应成功, got %v", err)
	}
	// 提权不加守卫（提权只增加启用 admin 数）
	if err := db.UpdateUserRoleGuarded(ctx, m.ID, RoleAdmin); err != nil {
		t.Fatalf("提权应成功, got %v", err)
	}
	if got := mustRole(t, db, m.ID); got != RoleAdmin {
		t.Errorf("提权后 role 应为 admin, got %q", got)
	}

	// 场景 B：两个启用的 admin → 降权其中一个允许，再降最后一个被拒。
	b := mkGuardUser(t, db, "b", RoleAdmin, false)
	if err := db.UpdateUserRoleGuarded(ctx, b.ID, RoleMember); err != nil {
		t.Fatalf("降权 b（还有 a、m 是启用 admin）应成功, got %v", err)
	}
	if err := db.UpdateUserRoleGuarded(ctx, m.ID, RoleMember); err != nil {
		t.Fatalf("降权 m（还有 a）应成功, got %v", err)
	}
	if err := db.UpdateUserRoleGuarded(ctx, a.ID, RoleMember); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("降权最后一个启用 admin 应 ErrLastAdmin, got %v", err)
	}
	if n := enabledAdminCount(t, db); n != 1 {
		t.Errorf("应仍有 1 个启用 admin, got %d", n)
	}

	// 目标是被禁用的 admin：降权它不减少启用 admin 数（a 仍启用）→ 允许
	if err := db.UpdateUserRoleGuarded(ctx, c.ID, RoleMember); err != nil {
		t.Errorf("降权已禁用的 admin（a 仍启用）应成功, got %v", err)
	}

	// 不存在
	if err := db.UpdateUserRoleGuarded(ctx, "usr_ghost", RoleMember); !errors.Is(err, ErrNotFound) {
		t.Errorf("不存在用户应 ErrNotFound, got %v", err)
	}
}

// TestUpdateUserDisabledGuarded 验证禁用守卫的口径与边界（#597）。
func TestUpdateUserDisabledGuarded(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	a := mkGuardUser(t, db, "a", RoleAdmin, false)  // 唯一启用的 admin
	c := mkGuardUser(t, db, "c", RoleAdmin, true)   // 已禁用的 admin：不算「还有别的」
	m := mkGuardUser(t, db, "m", RoleMember, false) // 普通用户

	// 禁用非 admin 与不变量无关
	if err := db.UpdateUserDisabledGuarded(ctx, m.ID, true); err != nil {
		t.Errorf("禁用 member 应成功, got %v", err)
	}
	// 唯一启用的 admin → 拒绝
	if err := db.UpdateUserDisabledGuarded(ctx, a.ID, true); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("禁用唯一启用的 admin 应 ErrLastAdmin, got %v", err)
	}
	// 重复禁用已禁用的 admin → 允许（幂等，不减少启用 admin 数）
	if err := db.UpdateUserDisabledGuarded(ctx, c.ID, true); err != nil {
		t.Errorf("重复禁用已禁用 admin 应成功, got %v", err)
	}
	// 再加一个启用的 admin 后，禁用 a 允许
	b := mkGuardUser(t, db, "b", RoleAdmin, false)
	if err := db.UpdateUserDisabledGuarded(ctx, a.ID, true); err != nil {
		t.Fatalf("还有 b 启用时禁用 a 应成功, got %v", err)
	}
	// 现在只剩 b 启用：禁用 b → 拒绝
	if err := db.UpdateUserDisabledGuarded(ctx, b.ID, true); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("禁用最后一个启用 admin 应 ErrLastAdmin, got %v", err)
	}
	if n := enabledAdminCount(t, db); n != 1 {
		t.Errorf("应仍有 1 个启用 admin, got %d", n)
	}
	// 启用不加守卫
	if err := db.UpdateUserDisabledGuarded(ctx, a.ID, false); err != nil {
		t.Fatalf("启用应成功, got %v", err)
	}
	// 不存在
	if err := db.UpdateUserDisabledGuarded(ctx, "usr_ghost", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("不存在用户应 ErrNotFound, got %v", err)
	}
}

// TestGuardedRoleChange_ConcurrentDemoteHeldWriteLock 是 #597 的确定性回归。
//
// 形状与 issue 里的复现一致：**文件库 + 生产同款连接池 8**，先用一条独立连接
// BEGIN IMMEDIATE 持住写锁（生产里 lease 巡检 / retention / 事件接收每 30s 都在做），
// 再让两条「互相降权」并发跑。WAL 下读不被写锁挡住，两条 UPDATE 都先在
// busy_timeout 里排队，放锁后依次落库 —— 这正是修复前 0 个 admin 的那条路径。
//
// 修复前：UPDATE 的 WHERE 只有 id，两条都生效 → 0 个 admin（本用例红）。
// 修复后：守卫与被守卫的写是同一条语句，后一条一定看到前一条的结果 → 恰好一条被拒。
func TestGuardedRoleChange_ConcurrentDemoteHeldWriteLock(t *testing.T) {
	db, err := OpenWithConns(filepath.Join(t.TempDir(), "lastadmin.db"), 8)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a := mkGuardUser(t, db, "a", RoleAdmin, false)
	b := mkGuardUser(t, db, "b", RoleAdmin, false)

	codes := concurrentHeldLock(t, db, func() error {
		return db.UpdateUserRoleGuarded(context.Background(), b.ID, RoleMember)
	}, func() error {
		return db.UpdateUserRoleGuarded(context.Background(), a.ID, RoleMember)
	})

	var ok, blocked int
	for _, err := range codes {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrLastAdmin):
			blocked++
		default:
			t.Fatalf("非预期错误: %v", err)
		}
	}
	if ok != 1 || blocked != 1 {
		t.Fatalf("两条互降应恰好一条成功、一条 ErrLastAdmin, got ok=%d blocked=%d", ok, blocked)
	}
	if n := enabledAdminCount(t, db); n != 1 {
		t.Fatalf("应有 1 个启用 admin, got %d", n)
	}
}

// TestGuardedDisabledChange_ConcurrentDisableHeldWriteLock 是降权版的禁用场景，
// 并覆盖 issue 里的 C 场景：{A 启用, B 启用, C 已禁用} 里 A、B 并发互禁 ——
// 已禁用的 C 不能被算成「还有别的 admin」，否则两个都放行 → 0 个启用 admin。
func TestGuardedDisabledChange_ConcurrentDisableHeldWriteLock(t *testing.T) {
	db, err := OpenWithConns(filepath.Join(t.TempDir(), "lastadmin-disable.db"), 8)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a := mkGuardUser(t, db, "a", RoleAdmin, false)
	b := mkGuardUser(t, db, "b", RoleAdmin, false)
	mkGuardUser(t, db, "c", RoleAdmin, true) // 已禁用的 admin（C 场景）

	errs := concurrentHeldLock(t, db, func() error {
		return db.UpdateUserDisabledGuarded(context.Background(), b.ID, true)
	}, func() error {
		return db.UpdateUserDisabledGuarded(context.Background(), a.ID, true)
	})

	var ok, blocked int
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrLastAdmin):
			blocked++
		default:
			t.Fatalf("非预期错误: %v", err)
		}
	}
	if ok != 1 || blocked != 1 {
		t.Fatalf("两条互禁应恰好一条成功、一条 ErrLastAdmin, got ok=%d blocked=%d", ok, blocked)
	}
	if n := enabledAdminCount(t, db); n != 1 {
		t.Fatalf("应有 1 个启用 admin（已禁用的 C 不算）, got %d", n)
	}
}

// concurrentHeldLock 在**持住写锁**的前提下跑 f1/f2，返回各自的错误。
//
// 交错是**按顺序摆出来的**，不靠调度器运气（issue 里「不持锁 50 轮 0 次撞上」那条观测）：
//
//  1. 先起 f1，等它借出连接 —— 也就是它已经越过「读前状态」那一步，写正排在写锁上；
//  2. 再起 f2 —— 此时 f1 的写仍被锁挡着、没有落库，f2 读到的必然是**写前**状态；
//  3. 等 f2 也借出连接，两条写都在写锁上排队，放锁后依次落库。
//
// 为什么必须先起 f1：若两条同时起，f1 完全可能在 f2 读之前就把写做完 —— 那就是
// 顺序执行，旧实现（check-then-act）也会给出「一条成功一条被拒」，用例就失去了牙。
func concurrentHeldLock(t *testing.T, db *DB, f1, f2 func() error) [2]error {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("grab lock conn: %v", err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil) // DSN _txlock=immediate → BEGIN IMMEDIATE
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	base := int(db.Stats().InUse) // 上面那条持锁连接已经借出
	var errs [2]error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = f1() }()
	waitConnInUse(t, db, base+1, "f1 进入写锁排队")
	go func() { defer wg.Done(); errs[1] = f2() }()
	waitConnInUse(t, db, base+2, "f2 也进入写锁排队")
	if err := tx.Rollback(); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	wg.Wait()
	return errs
}

// waitConnInUse 等到「同时借出的连接数 ≥ n」，超过上限就判红 —— 等的是**条件**，
// 不是「睡一会儿再看」。
//
// 为什么这个信号是确定的：驱动在 SQLite 的 busy handler 里等写锁时，语句还没开始
// 执行，但连接已经借出（db.Stats().InUse 数得到）。所以 InUse 达标 = 这些写都已经
// 越过「读前状态」、正排队等写锁；此时放锁，它们必然依次落库（SQLite 单写者），
// 交错由锁决定而不是调度器。
//
// 为什么不是 time.Sleep：测试纪律棘轮（scripts/check-test-discipline.mjs 的
// go/time.Sleep ≤ 37）禁止新增裸 sleep，而裸 sleep 在慢机器上要么假绿要么假红。
// 这里的 limit 只是轮询上限，必须远小于 DSN 的 busy_timeout(5000ms)——否则还没等
// 到条件，被挡住的写自己就先报 database is locked 了。
func waitConnInUse(t *testing.T, db *DB, n int, what string) {
	t.Helper()
	const limit = 2 * time.Second
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	expire := time.After(limit)
	for {
		if inUse := int(db.Stats().InUse); inUse >= n {
			return
		}
		select {
		case <-expire:
			t.Fatalf("等 %s 超时（%v）：同时借出的连接只有 %d 个（要 %d 个）",
				what, limit, db.Stats().InUse, n)
		case <-tick.C:
		}
	}
}
