package store

import (
	"context"
	"errors"
	"testing"
)

func newTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestUser_CreateGet(t *testing.T) {
	db := newTestDB(t)
	u := &User{ID: NewUserID(), Username: "alice", DisplayName: "Alice", CreatedAt: Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := db.GetUserByUsername("alice")
	if err != nil {
		t.Fatalf("get by username: %v", err)
	}
	if got.ID != u.ID || got.DisplayName != "Alice" {
		t.Errorf("got %+v", got)
	}
	got2, err := db.GetUserByID(u.ID)
	if err != nil {
		t.Fatalf("get by id: %v", err)
	}
	if got2.Username != "alice" {
		t.Errorf("got %+v", got2)
	}
	// 不存在。
	if _, err := db.GetUserByUsername("ghost"); !errors.Is(err, ErrNotFound) {
		t.Errorf("应返回 ErrNotFound, got %v", err)
	}
	// 用户名唯一约束。
	dup := &User{ID: NewUserID(), Username: "alice", CreatedAt: Now()}
	if err := db.CreateUser(dup); err == nil {
		t.Errorf("重复用户名应报错")
	}
}

func TestPasskey_CRUD(t *testing.T) {
	db := newTestDB(t)
	u := &User{ID: NewUserID(), Username: "bob", CreatedAt: Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	p := &Passkey{
		ID: "cred-1", UserID: u.ID, PublicKey: []byte{1, 2, 3},
		SignCount: 0, Name: "手机", Transports: []string{"internal", "hybrid"},
		CreatedAt: Now(),
	}
	if err := db.CreatePasskey(p); err != nil {
		t.Fatalf("create passkey: %v", err)
	}
	got, err := db.GetPasskeyByID("cred-1")
	if err != nil {
		t.Fatalf("get passkey: %v", err)
	}
	if got.Name != "手机" || len(got.Transports) != 2 || got.Transports[0] != "internal" {
		t.Errorf("got %+v transports=%v", got, got.Transports)
	}
	// 列表。
	list, err := db.ListPasskeysByUser(u.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("list len got %d want 1", len(list))
	}
	if err := db.UpdatePasskeySignCount("cred-1", 5, Now()); err != nil {
		t.Fatalf("update sign count: %v", err)
	}
	got2, _ := db.GetPasskeyByID("cred-1")
	if got2.SignCount != 5 || !got2.LastUsedAt.Valid {
		t.Errorf("sign count got %d lastUsed valid=%v", got2.SignCount, got2.LastUsedAt.Valid)
	}
}

func TestSession_CRUD(t *testing.T) {
	db := newTestDB(t)
	u := &User{ID: NewUserID(), Username: "carol", CreatedAt: Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	s := &Session{ID: NewSessionID(), UserID: u.ID, CreatedAt: Now(), ExpiresAt: Now() + 3600, LastSeen: Now()}
	if err := db.CreateSession(s); err != nil {
		t.Fatalf("create session: %v", err)
	}
	got, err := db.GetSession(context.Background(), s.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if got.UserID != u.ID {
		t.Errorf("got %+v", got)
	}
	// touch。
	if err := db.TouchSession(s.ID, Now()+10); err != nil {
		t.Fatalf("touch: %v", err)
	}
	// list。
	list, err := db.ListSessionsByUser(context.Background(), u.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("list len got %d want 1", len(list))
	}
	// delete。
	if err := db.DeleteSession(s.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := db.GetSession(context.Background(), s.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除后应 ErrNotFound, got %v", err)
	}
}

func TestSession_SourceAndRevokeOthers(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := &User{ID: NewUserID(), Username: "sess-source", CreatedAt: Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	otherUser := &User{ID: NewUserID(), Username: "sess-other", CreatedAt: Now()}
	if err := db.CreateUser(otherUser); err != nil {
		t.Fatalf("create other user: %v", err)
	}
	now := Now()
	keep := &Session{ID: NewSessionID(), UserID: u.ID, TokenHash: "keep-hash", DeviceName: "Chrome · macOS",
		IP: "203.0.113.7", UserAgent: "Mozilla/5.0 Chrome/126", CreatedAt: now - 30, ExpiresAt: now + 3600, LastSeen: now - 30}
	newer := &Session{ID: NewSessionID(), UserID: u.ID, TokenHash: "newer-hash", DeviceName: "Firefox · Linux",
		IP: "198.51.100.8", UserAgent: "Mozilla/5.0 Firefox/128", CreatedAt: now - 10, ExpiresAt: now + 3600, LastSeen: now - 10}
	expired := &Session{ID: NewSessionID(), UserID: u.ID, TokenHash: "expired-hash", DeviceName: "Browser · Unknown OS",
		IP: "192.0.2.9", UserAgent: "", CreatedAt: now - 5, ExpiresAt: now - 1, LastSeen: now - 20}
	foreign := &Session{ID: NewSessionID(), UserID: otherUser.ID, TokenHash: "foreign-hash", DeviceName: "Safari · iOS",
		IP: "203.0.113.99", UserAgent: "Mozilla/5.0 Safari/605", CreatedAt: now, ExpiresAt: now + 3600, LastSeen: now}
	for _, sess := range []*Session{keep, newer, expired, foreign} {
		if err := db.CreateSession(sess); err != nil {
			t.Fatalf("create session %s: %v", sess.ID, err)
		}
	}

	got, err := db.GetSession(ctx, keep.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if got.IP != keep.IP || got.UserAgent != keep.UserAgent {
		t.Fatalf("GetSession 来源字段丢失: ip=%q ua=%q", got.IP, got.UserAgent)
	}
	byTok, err := db.GetSessionByTokenHash(ctx, newer.TokenHash)
	if err != nil {
		t.Fatalf("get session by token hash: %v", err)
	}
	if byTok.IP != newer.IP || byTok.UserAgent != newer.UserAgent {
		t.Fatalf("GetSessionByTokenHash 来源字段丢失: ip=%q ua=%q", byTok.IP, byTok.UserAgent)
	}
	listed, err := db.ListSessionsByUser(ctx, u.ID)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	foundSource := false
	for _, sess := range listed {
		if sess.ID == keep.ID && sess.IP == keep.IP && sess.UserAgent == keep.UserAgent {
			foundSource = true
		}
	}
	if !foundSource {
		t.Fatalf("ListSessionsByUser 来源字段丢失: %+v", listed)
	}

	var ranked []string
	afterRank, afterAt, afterRowID := 1, int64(0), int64(0)
	for page := 0; page < 10; page++ {
		rows, err := db.ListSessionsByUserPage(ctx, u.ID, afterAt, afterRowID, 1,
			SessionPageOptions{CurrentTokenHash: keep.TokenHash, AfterRank: afterRank})
		if err != nil {
			t.Fatalf("ranked page %d: %v", page, err)
		}
		if len(rows) == 0 {
			break
		}
		last := rows[len(rows)-1]
		ranked = append(ranked, last.ID)
		if last.IP != "" && last.ID == keep.ID && last.IP != keep.IP {
			t.Fatalf("ranked 行来源字段丢失: %+v", last)
		}
		afterRank, afterAt, afterRowID = last.Rank, last.CreatedAt, last.RowID
	}
	if len(ranked) != 2 || ranked[0] != keep.ID || ranked[1] != newer.ID {
		t.Fatalf("当前会话应置顶且排除过期行: got %v", ranked)
	}

	n, err := db.DeleteSessionsByUserExceptTokenHash(ctx, u.ID, keep.TokenHash)
	if err != nil {
		t.Fatalf("delete other sessions: %v", err)
	}
	if n != 2 {
		t.Fatalf("应删除 2 条同用户其他会话，got %d", n)
	}
	if _, err := db.GetSessionByTokenHash(ctx, keep.TokenHash); err != nil {
		t.Fatalf("当前会话被误删: %v", err)
	}
	if _, err := db.GetSession(ctx, newer.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("其他会话未删除: %v", err)
	}
	if _, err := db.GetSessionByTokenHash(ctx, foreign.TokenHash); err != nil {
		t.Fatalf("其他用户会话被误删: %v", err)
	}
}

func TestAPIKey_CRUD(t *testing.T) {
	db := newTestDB(t)
	u := &User{ID: NewUserID(), Username: "dave", CreatedAt: Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	k := &APIKey{
		ID: NewEventID(), UserID: u.ID, Name: "ci", KeyHash: "$argon2id$fake",
		Prefix: "ant_send_abcdef", Scopes: []string{"notify:send"}, Enabled: true, CreatedAt: Now(),
	}
	if err := db.CreateAPIKey(k); err != nil {
		t.Fatalf("create key: %v", err)
	}
	got, err := db.GetAPIKeyByPrefix("ant_send_abcdef")
	if err != nil {
		t.Fatalf("get by prefix: %v", err)
	}
	if !got.Enabled || got.Name != "ci" || len(got.Scopes) != 1 || got.Scopes[0] != "notify:send" {
		t.Errorf("got %+v scopes=%v", got, got.Scopes)
	}
	// touch。
	if err := db.TouchAPIKey(k.ID, Now()); err != nil {
		t.Fatalf("touch: %v", err)
	}
	// list。
	list, err := db.ListAPIKeysByUser(u.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("list len got %d want 1", len(list))
	}
	// revoke（归属写进 WHERE：只有 key 的属主能吊销）。
	ok, err := db.RevokeAPIKeyForUser(u.ID, k.ID)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if !ok {
		t.Fatalf("属主吊销自己的 key 应命中, got ok=false")
	}
	got2, _ := db.GetAPIKeyByPrefix("ant_send_abcdef")
	if got2.Enabled {
		t.Errorf("revoke 后应 enabled=false")
	}
	// 不存在前缀。
	if _, err := db.GetAPIKeyByPrefix("ant_send_zzzzzz"); !errors.Is(err, ErrNotFound) {
		t.Errorf("应 ErrNotFound, got %v", err)
	}
}

// TestRevokeAPIKeyForUser_Ownership 锁住 #608 的 store 半：归属判断在 SQL 里，
// 别人的 key 与不存在的 id 都**不命中**（handler 据此回 404）。
//
// 为什么是 (bool, error) 而不是 error：`UPDATE … WHERE id=? AND user_id=?` 的
// RowsAffected 同时回答「存在吗」与「是我的吗」，两者都不成立都返 false ——
// 调用方**无法**从库层面绕过归属，也不需要「先读后写」的 TOCTOU 版本。
func TestRevokeAPIKeyForUser_Ownership(t *testing.T) {
	db := newTestDB(t)
	owner := &User{ID: NewUserID(), Username: "key-owner", CreatedAt: Now()}
	other := &User{ID: NewUserID(), Username: "key-other", CreatedAt: Now()}
	for _, u := range []*User{owner, other} {
		if err := db.CreateUser(u); err != nil {
			t.Fatalf("create user %s: %v", u.Username, err)
		}
	}
	k := &APIKey{
		ID: NewEventID(), UserID: owner.ID, Name: "ci", KeyHash: "$argon2id$fake",
		Prefix: "ant_send_owner", Scopes: []string{"notify:send"}, Enabled: true, CreatedAt: Now(),
	}
	if err := db.CreateAPIKey(k); err != nil {
		t.Fatalf("create key: %v", err)
	}
	enabled := func() bool {
		t.Helper()
		got, err := db.GetAPIKeyByPrefix(k.Prefix)
		if err != nil {
			t.Fatalf("get key: %v", err)
		}
		return got.Enabled
	}

	// 1) 别人来吊销：不命中，库里一个字节都不变。
	if ok, err := db.RevokeAPIKeyForUser(other.ID, k.ID); err != nil || ok {
		t.Fatalf("别人吊销应 (false, nil), got ok=%v err=%v", ok, err)
	}
	if !enabled() {
		t.Fatalf("别人吊销后 key 必须仍然 enabled")
	}

	// 2) 不存在的 id：同样不命中（不存在的 id 与别人的 id 走同一条路径）。
	if ok, err := db.RevokeAPIKeyForUser(owner.ID, NewEventID()); err != nil || ok {
		t.Fatalf("不存在的 id 应 (false, nil), got ok=%v err=%v", ok, err)
	}

	// 3) 属主自己来：命中，enabled=0。
	if ok, err := db.RevokeAPIKeyForUser(owner.ID, k.ID); err != nil || !ok {
		t.Fatalf("属主吊销应 (true, nil), got ok=%v err=%v", ok, err)
	}
	if enabled() {
		t.Fatalf("属主吊销后 key 应 enabled=false")
	}

	// 4) 幂等：已停用的自己的 key 再吊销仍然命中（RowsAffected 数的是**匹配**行，
	//    SQLite 不会因为「新值等于旧值」就报 0），所以重复吊销回 200 而不是 404。
	if ok, err := db.RevokeAPIKeyForUser(owner.ID, k.ID); err != nil || !ok {
		t.Fatalf("重复吊销自己的 key 应 (true, nil), got ok=%v err=%v", ok, err)
	}
}

// TestUser_BootstrapOnlyRoundTrip 锁死迁移 34 的列：写什么读什么，且默认是「没标记」（#890）。
func TestUser_BootstrapOnlyRoundTrip(t *testing.T) {
	db := newTestDB(t)
	u := &User{ID: NewUserID(), Username: "boot", DisplayName: "Boot", CreatedAt: Now()}
	if err := db.CreateUser(u); err != nil {
		t.Fatalf("create: %v", err)
	}
	if on, err := db.UserBootstrapOnly(u.ID); err != nil || on {
		t.Fatalf("新建用户默认不带标记: on=%v err=%v", on, err)
	}
	if err := db.SetUserBootstrapOnly(u.ID, true); err != nil {
		t.Fatalf("set true: %v", err)
	}
	if on, err := db.UserBootstrapOnly(u.ID); err != nil || !on {
		t.Fatalf("置位后应为 true: on=%v err=%v", on, err)
	}
	if err := db.SetUserBootstrapOnly(u.ID, false); err != nil {
		t.Fatalf("set false: %v", err)
	}
	if on, err := db.UserBootstrapOnly(u.ID); err != nil || on {
		t.Fatalf("清掉后应为 false: on=%v err=%v", on, err)
	}
	if err := db.SetUserBootstrapOnly("nope", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的用户应 ErrNotFound, got %v", err)
	}
	if _, err := db.UserBootstrapOnly("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的用户应 ErrNotFound, got %v", err)
	}
}

func TestAuthEntrypointsHonorCallerContext(t *testing.T) {
	db := newTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := db.GetSessionByTokenHash(ctx, "hash"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetSessionByTokenHash 必须按调用方 ctx 取消, got %v", err)
	}
	if _, err := db.GetSession(ctx, "sess_missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetSession 必须按调用方 ctx 取消, got %v", err)
	}
	if _, err := db.ListSessionsByUser(ctx, "usr_missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListSessionsByUser 必须按调用方 ctx 取消, got %v", err)
	}
	if err := db.ClearUserPasswordGuarded(ctx, "usr_missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClearUserPasswordGuarded 必须按调用方 ctx 取消, got %v", err)
	}
	if err := db.DeletePasskeyGuarded(ctx, "pk_missing", "usr_missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("DeletePasskeyGuarded 必须按调用方 ctx 取消, got %v", err)
	}
	if err := db.CreateRecoveryCodes(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateRecoveryCodes 必须按调用方 ctx 取消, got %v", err)
	}
	if _, err := db.ReplaceUnusedRecoveryCodes(ctx, "usr_missing", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReplaceUnusedRecoveryCodes 必须按调用方 ctx 取消, got %v", err)
	}
}
