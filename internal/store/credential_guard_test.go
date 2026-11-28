package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// 本文件守着两条跨表/跨语句的不变量（#609）：
//
//  1. 每个账号至少保留一种登录方式：≥1 Passkey **或** 已设置password。
//  2. 「重新生成恢复码」之后，账号恰好持有**一批**未用码（旧码全部作废）。
//
// 两条都必须在一个 BEGIN IMMEDIATE 事务里完成——池是 8 条连接，"先查后写"的两个请求
// 各自看到对方变更前的快照，双双放行（就是 issue 里的复现）。

// holdWriteLock 在另一条连接上拿住写锁（`_txlock=immediate` → BEGIN IMMEDIATE），
// 并把请求它的写者挂到 busy handler 上排队。
//
// 这是 issue #609 复现里的时序工具：不用“碰运气”的并发窗口，而是一个确定的交错点。
// 返回 release 放锁（可重入；t.Cleanup 兼底）。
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

// guardTestUser 建一个用户（无password），返回 ID。
func guardTestUser(t *testing.T, db *DB, username string) string {
	t.Helper()
	u := &User{ID: NewUserID(), Username: username, DisplayName: username, CreatedAt: Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u.ID
}

// guardTestPasskey 建一个凭证。
func guardTestPasskey(t *testing.T, db *DB, userID, id string) {
	t.Helper()
	if err := db.CreatePasskey(&Passkey{
		ID: id, UserID: userID, PublicKey: []byte{1}, Name: id,
		Transports: []string{}, CreatedAt: Now(),
	}); err != nil {
		t.Fatalf("create passkey %s: %v", id, err)
	}
}

// TestDeletePasskeyGuarded_KeepsLastMethod 单线程语义：最后一个凭证且没password → 拒绝。
func TestDeletePasskeyGuarded_KeepsLastMethod(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "guard1")
	guardTestPasskey(t, db, uid, "pk-a")
	guardTestPasskey(t, db, uid, "pk-b")

	// 还有两个：删哪个都行。
	if err := db.DeletePasskeyGuarded("pk-a", uid); err != nil {
		t.Fatalf("删第一个凭证应成功: %v", err)
	}
	// 剩最后一个且没密码：拒绝，且**一行都不删**。
	if err := db.DeletePasskeyGuarded("pk-b", uid); !errors.Is(err, ErrLastAuthMethod) {
		t.Fatalf("删最后一个凭证 err = %v, 期望 ErrLastAuthMethod", err)
	}
	left, err := db.ListPasskeysByUser(uid)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(left) != 1 || left[0].ID != "pk-b" {
		t.Fatalf("被拒绝的删除不该动数据: %+v", left)
	}
}

// TestDeletePasskeyGuarded_PasswordAllowsLastDelete 有password时允许删掉最后一个 Passkey。
func TestDeletePasskeyGuarded_PasswordAllowsLastDelete(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "guard2")
	guardTestPasskey(t, db, uid, "pk-only")
	if err := db.SetUserPassword(uid, "argon2-hash", Now()); err != nil {
		t.Fatalf("set password: %v", err)
	}
	if err := db.DeletePasskeyGuarded("pk-only", uid); err != nil {
		t.Fatalf("有密码时应允许删最后一个 Passkey: %v", err)
	}
	left, _ := db.ListPasskeysByUser(uid)
	if len(left) != 0 {
		t.Fatalf("凭证应已删光, got %d", len(left))
	}
}

// TestDeletePasskeyGuarded_NotFoundAndForeign 未知凭证与别人的凭证都是 ErrNotFound，且不动数据。
func TestDeletePasskeyGuarded_NotFoundAndForeign(t *testing.T) {
	db := newTestDB(t)
	alice := guardTestUser(t, db, "alice")
	bob := guardTestUser(t, db, "bob")
	guardTestPasskey(t, db, alice, "pk-alice")

	if err := db.DeletePasskeyGuarded("pk-nope", alice); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知凭证 err = %v, 期望 ErrNotFound", err)
	}
	if err := db.DeletePasskeyGuarded("pk-alice", bob); !errors.Is(err, ErrNotFound) {
		t.Fatalf("别人的凭证 err = %v, 期望 ErrNotFound", err)
	}
	if _, err := db.GetPasskeyByID("pk-alice"); err != nil {
		t.Fatalf("越权删除不该真的删掉: %v", err)
	}
}

// TestDeletePasskeyGuarded_ConcurrentLastTwo 是 issue #609 A 的库层回归：
// 两个并发 DELETE 至多一个成功，账号始终留着 ≥1 种登录方式。
//
// 必须用**文件库**（生产同款池 8）：:memory: 在 store.Open 里被强制成单连接，
// 那条路径本来就被 SQLite 串行化了，测不出 check-then-act。
func TestDeletePasskeyGuarded_ConcurrentLastTwo(t *testing.T) {
	const rounds = 5
	for round := 0; round < rounds; round++ {
		db, _ := newTestDBFile(t)
		uid := guardTestUser(t, db, "racer")
		guardTestPasskey(t, db, uid, "pk-a")
		guardTestPasskey(t, db, uid, "pk-b")

		var (
			wg    sync.WaitGroup
			start = make(chan struct{})
			errs  = make([]error, 2)
		)
		// 先拿住写锁，让两个删除都在锁上排队：放锁后它们才会依次开事务。
		// 守卫的读若没走 tx（比如 d.QueryRowContext），就会读到放锁前的快照（“还有 2 个”），
		// 两个都放行 —— 本用例就是这条红线的回归网。
		release := holdWriteLock(t, db)
		wg.Add(2)
		for i, id := range []string{"pk-a", "pk-b"} {
			go func(i int, id string) {
				defer wg.Done()
				<-start
				errs[i] = db.DeletePasskeyGuarded(id, uid)
			}(i, id)
		}
		close(start)
		time.Sleep(300 * time.Millisecond) // 两个写者都已进入 busy handler
		release()
		wg.Wait()

		ok, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrLastAuthMethod):
				refused++
			default:
				t.Fatalf("round %d: 意外错误 %v", round, err)
			}
		}
		left, _ := db.ListPasskeysByUser(uid)
		pw, _ := db.GetUserPassword(uid)
		if len(left) == 0 && pw.Hash == "" {
			t.Fatalf("round %d: 账号 0 Passkey + 0 password（两个删除都被接受）", round)
		}
		if ok != 1 || refused != 1 || len(left) != 1 {
			t.Fatalf("round %d: 成功=%d 拒绝=%d 剩余=%d, 期望 1/1/1", round, ok, refused, len(left))
		}
	}
}

// TestClearUserPasswordGuarded 移除password的护栏语义。
func TestClearUserPasswordGuarded(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "pwguard")
	if err := db.SetUserPassword(uid, "argon2-hash", Now()); err != nil {
		t.Fatalf("set: %v", err)
	}

	// 没有 Passkey：拒绝，密码必须还在。
	if err := db.ClearUserPasswordGuarded(uid); !errors.Is(err, ErrLastAuthMethod) {
		t.Fatalf("无 Passkey 清密码 err = %v, 期望 ErrLastAuthMethod", err)
	}
	if pw, _ := db.GetUserPassword(uid); pw.Hash != "argon2-hash" {
		t.Fatalf("被拒绝的清空不该动数据, hash=%q", pw.Hash)
	}

	// 有 Passkey：放行。
	guardTestPasskey(t, db, uid, "pk-1")
	if err := db.ClearUserPasswordGuarded(uid); err != nil {
		t.Fatalf("有 Passkey 清密码应成功: %v", err)
	}
	pw, err := db.GetUserPassword(uid)
	if err != nil {
		t.Fatalf("get password: %v", err)
	}
	if pw.Hash != "" || pw.UpdatedAt != 0 {
		t.Fatalf("清空后 = %+v, 期望 {'' 0}", pw)
	}

	// 不存在的用户：幂等成功（与 ClearUserPassword 同语义）。
	if err := db.ClearUserPasswordGuarded("user-does-not-exist"); err != nil {
		t.Fatalf("不存在的用户应幂等成功: %v", err)
	}
}

// TestCredentialGuards_ConcurrentRemovePasswordAndDeletePasskey 是 A 的镜像路径：
// 「移除password」与「删最后一个 Passkey」并发时，任何一方都不能只看自己那一半。
func TestCredentialGuards_ConcurrentRemovePasswordAndDeletePasskey(t *testing.T) {
	const rounds = 5
	for round := 0; round < rounds; round++ {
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
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			errs[0] = db.ClearUserPasswordGuarded(uid)
		}()
		go func() {
			defer wg.Done()
			<-start
			errs[1] = db.DeletePasskeyGuarded("pk-only", uid)
		}()
		close(start)
		wg.Wait()

		left, _ := db.ListPasskeysByUser(uid)
		pw, _ := db.GetUserPassword(uid)
		if len(left) == 0 && pw.Hash == "" {
			t.Fatalf("round %d: 账号 0 Passkey + 0 password（errs=%v）", round, errs)
		}
	}
}

// recoveryBatchRows 造一批恢复码行（哈希任意，store 不做格式校验）。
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

// TestReplaceUnusedRecoveryCodes_ReplacesOldBatch 作废旧码 + 插入新一批，一次事务内完成。
func TestReplaceUnusedRecoveryCodes_ReplacesOldBatch(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "rec-replace")
	old := recoveryBatchRows(t, db, uid, "old")
	if err := db.CreateRecoveryCodes(old); err != nil {
		t.Fatalf("issue old batch: %v", err)
	}
	if n, _ := db.CountUnusedRecoveryCodes(uid); n != 8 {
		t.Fatalf("旧批次 unused = %d, 期望 8", n)
	}

	neu := recoveryBatchRows(t, db, uid, "new")
	deleted, err := db.ReplaceUnusedRecoveryCodes(uid, neu)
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

	// 用户不存在 → ErrNotFound，且插不进任何行。
	if _, err := db.ReplaceUnusedRecoveryCodes("user-does-not-exist", recoveryBatchRows(t, db, "user-does-not-exist", "x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的用户 err = %v, 期望 ErrNotFound", err)
	}
	if n, _ := db.CountUnusedRecoveryCodes("user-does-not-exist"); n != 0 {
		t.Fatalf("不存在的用户不该留下恢复码, got %d", n)
	}
}

// TestReplaceUnusedRecoveryCodes_ConcurrentLeavesOneBatch 是 issue #609 B 的库层回归：
// 两个并发「重新生成」之后，账号恰好持有一批（8 个）未用码，而不是 16 个。
func TestReplaceUnusedRecoveryCodes_ConcurrentLeavesOneBatch(t *testing.T) {
	const rounds = 5
	for round := 0; round < rounds; round++ {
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
		// 同上：拿住写锁让两个「重签」在锁上排队，放锁后依次开事务。
		release := holdWriteLock(t, db)
		wg.Add(2)
		for i := 0; i < 2; i++ {
			go func(i int) {
				defer wg.Done()
				<-start
				_, errs[i] = db.ReplaceUnusedRecoveryCodes(uid, batches[i])
			}(i)
		}
		close(start)
		time.Sleep(300 * time.Millisecond)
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
		// 不变量：活下来的必须**整批**是同一个请求的，不能是两批混在一起。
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

// TestCreateRecoveryCodes_Atomic 整批插入要么全成、要么全不成（不留半批）。
func TestCreateRecoveryCodes_Atomic(t *testing.T) {
	db := newTestDB(t)
	uid := guardTestUser(t, db, "rec-atomic")
	batch := recoveryBatchRows(t, db, uid, "batch")
	// 把第 5 条换成已存在的 ID，让最后几条注定失败。
	batch[4].ID = batch[0].ID
	if err := db.CreateRecoveryCodes(batch); err == nil {
		t.Fatal("重复 ID 的批次应当失败")
	}
	if n, _ := db.CountUnusedRecoveryCodes(uid); n != 0 {
		t.Fatalf("失败批次不该留下任何行, got %d", n)
	}
}
