package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// #609 的两条不变量：账号至少留一种登录方式；「重签恢复码」后恰好一批未用码。
// 都必须在 BEGIN IMMEDIATE 单事务里成立——池是 8 条连接（store.go:38），先查后写的两个请求互相看不见。

// holdWriteLock 在另一条连接上拿住写锁（`_txlock=immediate` → BEGIN IMMEDIATE），返回 release（可重入）。
func holdWriteLock(t *testing.T, db *DB) (release func()) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("持写锁: %v", err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback() }) }
	t.Cleanup(release)
	return release
}

// waitWritersQueued 等持锁者 + n 个写者都拿到连接（= 都已走进 BEGIN IMMEDIATE），条件成立就继续。
func waitWritersQueued(t *testing.T, db *DB, n int) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for db.Stats().InUse < n {
		select {
		case <-deadline.C:
			t.Fatalf("等不到 %d 条连接进入写事务（当前 %d）", n, db.Stats().InUse)
		case <-tick.C:
		}
	}
}

func guardTestUser(t *testing.T, db *DB, username string) string {
	t.Helper()
	u := &User{ID: NewUserID(), Username: username, DisplayName: username, CreatedAt: Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u.ID
}

func guardTestPasskey(t *testing.T, db *DB, userID, id string) {
	t.Helper()
	if err := db.CreatePasskey(&Passkey{
		ID: id, UserID: userID, PublicKey: []byte{1}, Name: id,
		Transports: []string{}, CreatedAt: Now(),
	}); err != nil {
		t.Fatalf("create passkey %s: %v", id, err)
	}
}

// 最后一个凭证且没password → 拒绝，且一行都不删。
func TestDeletePasskeyGuarded_KeepsLastMethod(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "guard1")
	guardTestPasskey(t, db, uid, "pk-a")
	guardTestPasskey(t, db, uid, "pk-b")

	if err := db.DeletePasskeyGuarded(context.Background(), "pk-a", uid); err != nil {
		t.Fatalf("删第一个凭证应成功: %v", err)
	}
	if err := db.DeletePasskeyGuarded(context.Background(), "pk-b", uid); !errors.Is(err, ErrLastCredential) {
		t.Fatalf("删最后一个凭证 err = %v, 期望 ErrLastCredential", err)
	}
	left, err := db.ListPasskeysByUser(uid)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(left) != 1 || left[0].ID != "pk-b" {
		t.Fatalf("被拒绝的删除不该动数据: %+v", left)
	}
}

func TestDeletePasskeyGuarded_PasswordAllowsLastDelete(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "guard2")
	guardTestPasskey(t, db, uid, "pk-only")
	if err := db.SetUserPassword(uid, "argon2-hash", Now()); err != nil {
		t.Fatalf("set password: %v", err)
	}
	if err := db.DeletePasskeyGuarded(context.Background(), "pk-only", uid); err != nil {
		t.Fatalf("有密码时应允许删最后一个 Passkey: %v", err)
	}
	left, _ := db.ListPasskeysByUser(uid)
	if len(left) != 0 {
		t.Fatalf("凭证应已删光, got %d", len(left))
	}
}

func TestDeletePasskeyGuarded_NotFoundAndForeign(t *testing.T) {
	db := newTestDB(t)
	alice := guardTestUser(t, db, "alice")
	bob := guardTestUser(t, db, "bob")
	guardTestPasskey(t, db, alice, "pk-alice")

	if err := db.DeletePasskeyGuarded(context.Background(), "pk-nope", alice); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知凭证 err = %v, 期望 ErrNotFound", err)
	}
	if err := db.DeletePasskeyGuarded(context.Background(), "pk-alice", bob); !errors.Is(err, ErrNotFound) {
		t.Fatalf("别人的凭证 err = %v, 期望 ErrNotFound", err)
	}
	if _, err := db.GetPasskeyByID("pk-alice"); err != nil {
		t.Fatalf("越权删除不该真的删掉: %v", err)
	}
}

// 必须用文件库：:memory: 在 Open 里被压成单连接，那条路径天然串行，测不出 check-then-act。
func TestDeletePasskeyGuarded_ConcurrentLastTwo(t *testing.T) {
	for round := 0; round < 6; round++ {
		db, _ := newTestDBFile(t)
		uid := guardTestUser(t, db, "racer")
		guardTestPasskey(t, db, uid, "pk-a")
		guardTestPasskey(t, db, uid, "pk-b")

		var (
			wg    sync.WaitGroup
			start = make(chan struct{})
			errs  = make([]error, 2)
		)
		// 持锁期间两个删除都进不来：守卫的读若不在写事务里，就会读到放锁前的快照（"还有 2 个"），双双放行。
		release := holdWriteLock(t, db)
		wg.Add(2)
		for i, id := range []string{"pk-a", "pk-b"} {
			go func(i int, id string) {
				defer wg.Done()
				<-start
				errs[i] = db.DeletePasskeyGuarded(context.Background(), id, uid)
			}(i, id)
		}
		close(start)
		waitWritersQueued(t, db, 3)
		release()
		wg.Wait()

		ok, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrLastCredential):
				refused++
			default:
				t.Fatalf("round %d: 意外错误 %v", round, err)
			}
		}
		left, _ := db.ListPasskeysByUser(uid)
		if ok != 1 || refused != 1 || len(left) != 1 {
			t.Fatalf("round %d: 成功=%d 拒绝=%d 剩余=%d, 期望 1/1/1", round, ok, refused, len(left))
		}
	}
}

func TestClearUserPasswordGuarded(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "pwguard")
	if err := db.SetUserPassword(uid, "argon2-hash", Now()); err != nil {
		t.Fatalf("set: %v", err)
	}

	if err := db.ClearUserPasswordGuarded(context.Background(), uid); !errors.Is(err, ErrLastCredential) {
		t.Fatalf("无 Passkey 清密码 err = %v, 期望 ErrLastCredential", err)
	}
	if pw, _ := db.GetUserPassword(uid); pw.Hash != "argon2-hash" {
		t.Fatalf("被拒绝的清空不该动数据, hash=%q", pw.Hash)
	}

	guardTestPasskey(t, db, uid, "pk-1")
	if err := db.ClearUserPasswordGuarded(context.Background(), uid); err != nil {
		t.Fatalf("有 Passkey 清密码应成功: %v", err)
	}
	pw, err := db.GetUserPassword(uid)
	if err != nil {
		t.Fatalf("get password: %v", err)
	}
	if pw.Hash != "" || pw.UpdatedAt != 0 {
		t.Fatalf("清空后 = %+v, 期望 {'' 0}", pw)
	}

	if err := db.ClearUserPasswordGuarded(context.Background(), "user-does-not-exist"); err != nil {
		t.Fatalf("不存在的用户应幂等成功: %v", err)
	}
}

// 是 A 的镜像路径：前提摆成「两个操作单独看都放行」（1 个 Passkey + 已设置密码），再让它们在写锁上排队；
// 判定若在事务外读，两个请求都会看到对方变更前的状态而双双放行（0 Passkey + 0 password）。
func TestCredentialGuards_ConcurrentRemovePasswordAndDeletePasskey(t *testing.T) {
	for round := 0; round < 10; round++ {
		db, _ := newTestDBFile(t)
		uid := guardTestUser(t, db, "mirror")
		guardTestPasskey(t, db, uid, "pk-only")
		if err := db.SetUserPassword(uid, "argon2-hash", Now()); err != nil {
			t.Fatalf("round %d: set: %v", round, err)
		}

		var (
			wg    sync.WaitGroup
			start = make(chan struct{})
			errs  = make([]error, 2)
		)
		release := holdWriteLock(t, db)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			errs[0] = db.ClearUserPasswordGuarded(context.Background(), uid)
		}()
		go func() {
			defer wg.Done()
			<-start
			errs[1] = db.DeletePasskeyGuarded(context.Background(), "pk-only", uid)
		}()
		close(start)
		waitWritersQueued(t, db, 3)
		release()
		wg.Wait()

		ok, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrLastCredential):
				refused++
			default:
				t.Fatalf("round %d: 意外错误 %v（errs=%v）", round, err, errs)
			}
		}
		left, _ := db.ListPasskeysByUser(uid)
		pw, _ := db.GetUserPassword(uid)
		if ok != 1 || refused != 1 {
			t.Fatalf("round %d: 成功=%d 拒绝=%d, 期望恰好 1/1（errs=%v）", round, ok, refused, errs)
		}
		if len(left) == 0 && pw.Hash == "" {
			t.Fatalf("round %d: 账号 0 Passkey + 0 password（errs=%v）", round, errs)
		}
	}
}

func recoveryBatchRows(t *testing.T, db *DB, uid, tag string) []*RecoveryCode {
	t.Helper()
	out := make([]*RecoveryCode, 0, 8)
	for i := 0; i < 8; i++ {
		out = append(out, &RecoveryCode{
			ID: fmt.Sprintf("%s-%d", tag, i), UserID: uid, CodeHash: "h-" + tag,
			Prefix: "PFX", CreatedAt: Now(),
		})
	}
	return out
}

func TestReplaceUnusedRecoveryCodes_ReplacesOldBatch(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "rec-replace")
	old := recoveryBatchRows(t, db, uid, "old")
	if err := db.CreateRecoveryCodes(context.Background(), old); err != nil {
		t.Fatalf("issue old batch: %v", err)
	}
	if n, _ := db.CountUnusedRecoveryCodes(uid); n != 8 {
		t.Fatalf("旧批次 unused = %d, 期望 8", n)
	}

	neu := recoveryBatchRows(t, db, uid, "new")
	deleted, err := db.ReplaceUnusedRecoveryCodes(context.Background(), uid, neu)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if deleted != 8 {
		t.Errorf("作废数量 = %d, 期望 8", deleted)
	}
	if n, _ := db.CountUnusedRecoveryCodes(uid); n != 8 {
		t.Fatalf("替换后 unused = %d, 期望恰好 8（不是 16）", n)
	}
	got, err := db.ListUnusedRecoveryCodesByUser(uid)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, r := range got {
		if r.CodeHash != "h-new" {
			t.Fatalf("替换后仍留着旧码: %+v", r)
		}
	}

	if _, err := db.ReplaceUnusedRecoveryCodes(context.Background(), "user-does-not-exist", recoveryBatchRows(t, db, "user-does-not-exist", "x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的用户 err = %v, 期望 ErrNotFound", err)
	}
	if n, _ := db.CountUnusedRecoveryCodes("user-does-not-exist"); n != 0 {
		t.Fatalf("不存在的用户不该留下恢复码, got %d", n)
	}
}

// 插入失败时旧批次必须原封不动：pre-fix 形状（DELETE 先提交、再批量 INSERT）会先把它抹掉（确定性判据）。
func TestReplaceUnusedRecoveryCodes_FailedInsertKeepsOldBatch(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "rec-half")
	if err := db.CreateRecoveryCodes(context.Background(), recoveryBatchRows(t, db, uid, "old")); err != nil {
		t.Fatalf("旧批次: %v", err)
	}
	spent := &RecoveryCode{ID: "spent-0", UserID: uid, CodeHash: "h-spent", Prefix: "PFX", CreatedAt: Now(),
		UsedAt: sql.NullInt64{Int64: Now(), Valid: true}}
	if err := db.CreateRecoveryCodes(context.Background(), []*RecoveryCode{spent}); err != nil {
		t.Fatalf("已兑换的码: %v", err)
	}
	bad := recoveryBatchRows(t, db, uid, "bad")
	bad[3].ID = "spent-0"
	if _, err := db.ReplaceUnusedRecoveryCodes(context.Background(), uid, bad); err == nil {
		t.Fatal("撞主键的批次应当失败")
	}
	n, err := db.CountUnusedRecoveryCodes(uid)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 8 {
		t.Fatalf("失败的替换抹掉了旧批次: unused = %d, 期望 8", n)
	}
	got, err := db.ListUnusedRecoveryCodesByUser(uid)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, r := range got {
		if r.CodeHash != "h-old" {
			t.Fatalf("旧批次被改动: %+v", r)
		}
	}
}

// 并发两次「重签」后恰好一批未用码；确定性判据在 FailedInsertKeepsOldBatch。
func TestReplaceUnusedRecoveryCodes_ConcurrentLeavesOneBatch(t *testing.T) {
	for round := 0; round < 3; round++ {
		db, _ := newTestDBFile(t)
		uid := guardTestUser(t, db, "rec-racer")
		batches := [][]*RecoveryCode{
			recoveryBatchRows(t, db, uid, "a"),
			recoveryBatchRows(t, db, uid, "b"),
		}
		var (
			wg    sync.WaitGroup
			start = make(chan struct{})
			errs  = make([]error, 2)
		)
		release := holdWriteLock(t, db)
		wg.Add(2)
		for i := 0; i < 2; i++ {
			go func(i int) {
				defer wg.Done()
				<-start
				_, errs[i] = db.ReplaceUnusedRecoveryCodes(context.Background(), uid, batches[i])
			}(i)
		}
		close(start)
		waitWritersQueued(t, db, 3)
		release()
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d: 批次 %d 失败: %v", round, i, err)
			}
		}
		n, err := db.CountUnusedRecoveryCodes(uid)
		if err != nil {
			t.Fatalf("round %d: count: %v", round, err)
		}
		if n != 8 {
			t.Fatalf("round %d: unused = %d, 期望恰好 8（并发两次重签不能留两批）", round, n)
		}
		got, _ := db.ListUnusedRecoveryCodesByUser(uid)
		tag := ""
		for _, r := range got {
			switch r.CodeHash {
			case "h-a", "h-b":
			default:
				t.Fatalf("round %d: 意外的码 %+v", round, r)
			}
			if tag == "" {
				tag = r.CodeHash
			} else if r.CodeHash != tag {
				t.Fatalf("round %d: 两批混在一起了: %s 与 %s", round, tag, r.CodeHash)
			}
		}
	}
}

func TestCreateRecoveryCodes_Atomic(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "rec-atomic")
	batch := recoveryBatchRows(t, db, uid, "batch")
	// 把第 5 条换成已存在的 ID，让最后几条注定失败。
	batch[4].ID = batch[0].ID
	if err := db.CreateRecoveryCodes(context.Background(), batch); err == nil {
		t.Fatal("重复 ID 的批次应当失败")
	}
	if n, _ := db.CountUnusedRecoveryCodes(uid); n != 0 {
		t.Fatalf("失败批次不该留下任何行, got %d", n)
	}
}
