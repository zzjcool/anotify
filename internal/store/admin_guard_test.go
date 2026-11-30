package store

// #597 的 store 侧用例：口径/边界 + 持写锁的确定性并发回归。

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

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

func enabledAdminCount(t *testing.T, db *DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM users WHERE role = ? AND disabled = 0`, RoleAdmin).Scan(&n); err != nil {
		t.Fatalf("count enabled admins: %v", err)
	}
	return n
}

func mustRole(t *testing.T, db *DB, id string) string {
	t.Helper()
	u, err := db.GetUserByID(id)
	if err != nil {
		t.Fatalf("get user %s: %v", id, err)
	}
	return u.Role
}

func TestUpdateUserRoleGuarded(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	a := mkGuardUser(t, db, "a", RoleAdmin, false)
	c := mkGuardUser(t, db, "c", RoleAdmin, true)
	m := mkGuardUser(t, db, "m", RoleMember, false)

	if err := db.UpdateUserRoleGuarded(ctx, a.ID, RoleMember); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("降权唯一启用的 admin 应 ErrLastAdmin, got %v", err)
	}
	if got := mustRole(t, db, a.ID); got != RoleAdmin {
		t.Errorf("被拒绝的降权不能落库, role=%q", got)
	}

	if err := db.UpdateUserRoleGuarded(ctx, m.ID, RoleMember); err != nil {
		t.Errorf("降权 member 应成功, got %v", err)
	}
	if err := db.UpdateUserRoleGuarded(ctx, m.ID, RoleAdmin); err != nil {
		t.Fatalf("提权应成功, got %v", err)
	}
	if got := mustRole(t, db, m.ID); got != RoleAdmin {
		t.Errorf("提权后 role 应为 admin, got %q", got)
	}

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

	if err := db.UpdateUserRoleGuarded(ctx, c.ID, RoleMember); err != nil {
		t.Errorf("降权已禁用的 admin（a 仍启用）应成功, got %v", err)
	}

	if err := db.UpdateUserRoleGuarded(ctx, "usr_ghost", RoleMember); !errors.Is(err, ErrNotFound) {
		t.Errorf("不存在用户应 ErrNotFound, got %v", err)
	}
}

func TestUpdateUserDisabledGuarded(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	a := mkGuardUser(t, db, "a", RoleAdmin, false)  // 唯一启用的 admin
	c := mkGuardUser(t, db, "c", RoleAdmin, true)   // 已禁用的 admin：不算「还有别的」
	m := mkGuardUser(t, db, "m", RoleMember, false) // 普通用户

	if err := db.UpdateUserDisabledGuarded(ctx, m.ID, true); err != nil {
		t.Errorf("禁用 member 应成功, got %v", err)
	}
	if err := db.UpdateUserDisabledGuarded(ctx, a.ID, true); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("禁用唯一启用的 admin 应 ErrLastAdmin, got %v", err)
	}
	if err := db.UpdateUserDisabledGuarded(ctx, c.ID, true); err != nil {
		t.Errorf("重复禁用已禁用 admin 应成功, got %v", err)
	}
	b := mkGuardUser(t, db, "b", RoleAdmin, false)
	if err := db.UpdateUserDisabledGuarded(ctx, a.ID, true); err != nil {
		t.Fatalf("还有 b 启用时禁用 a 应成功, got %v", err)
	}
	if err := db.UpdateUserDisabledGuarded(ctx, b.ID, true); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("禁用最后一个启用 admin 应 ErrLastAdmin, got %v", err)
	}
	if n := enabledAdminCount(t, db); n != 1 {
		t.Errorf("应仍有 1 个启用 admin, got %d", n)
	}
	if err := db.UpdateUserDisabledGuarded(ctx, a.ID, false); err != nil {
		t.Fatalf("启用应成功, got %v", err)
	}
	if err := db.UpdateUserDisabledGuarded(ctx, "usr_ghost", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("不存在用户应 ErrNotFound, got %v", err)
	}
}

// TestGuardedRoleChange_ConcurrentDemoteHeldWriteLock 是 #597 的确定性回归（修复前两条都落库 → 0 个 admin）。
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

// TestGuardedDisabledChange_ConcurrentDisableHeldWriteLock 是禁用版，并覆盖 issue 的 C 场景。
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

// concurrentHeldLock 持住写锁、按顺序摆出交错（先起 f1 等它就位再起 f2），不靠调度器运气。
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

// waitConnInUse 等「同时借出的连接 ≥ n」连续 20 个 tick：等锁时连接已借出是确定性信号，连续命中才排除旧实现条件读的瞬时借出。
func waitConnInUse(t *testing.T, db *DB, n int, what string) {
	t.Helper()
	const (
		limit  = 2 * time.Second
		stable = 20 // 连续 20 个 1ms tick
	)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	expire := time.After(limit)
	held := 0
	for {
		if inUse := int(db.Stats().InUse); inUse >= n {
			if held++; held >= stable {
				return
			}
		} else {
			held = 0
		}
		select {
		case <-expire:
			t.Fatalf("等 %s 超时（%v）：同时借出的连接只有 %d 个（要 %d 个且稳定 %dms）",
				what, limit, db.Stats().InUse, n, stable)
		case <-tick.C:
		}
	}
}
