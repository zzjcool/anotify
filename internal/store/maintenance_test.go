package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func insertArtifactObjects(t *testing.T, db *DB, prefix string, n int) []string {
	t.Helper()
	ctx := context.Background()
	ids := make([]string, 0, n)
	const chunk = 200
	for start := 0; start < n; start += chunk {
		end := start + chunk
		if end > n {
			end = n
		}
		var sb strings.Builder
		sb.WriteString(`INSERT INTO task_artifact_objects (id, created_at) VALUES `)
		args := make([]any, 0, (end-start)*2)
		for i := start; i < end; i++ {
			id := fmt.Sprintf("%s_%06d", prefix, i)
			ids = append(ids, id)
			if i > start {
				sb.WriteString(`,`)
			}
			sb.WriteString(`(?,?)`)
			args = append(args, id, Now())
		}
		if _, err := db.ExecContext(ctx, sb.String(), args...); err != nil {
			t.Fatalf("insert artifact objects: %v", err)
		}
	}
	return ids
}

func TestFileStatsReportsPagesAndFreelist(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)

	before, err := db.FileStats(ctx)
	if err != nil {
		t.Fatalf("FileStats: %v", err)
	}
	if before.PageSize <= 0 || before.PageCount <= 0 || before.FileBytes <= 0 {
		t.Fatalf("空库的页与文件字节必须为正，得到 %+v", before)
	}
	if before.DataBytes != before.PageCount*before.PageSize {
		t.Fatalf("DataBytes 必须是 page_count*page_size，得到 %+v", before)
	}
	if before.FreeBytes != before.FreelistCount*before.PageSize {
		t.Fatalf("FreeBytes 必须是 freelist*page_size，得到 %+v", before)
	}

	insertArtifactObjects(t, db, "obj", 4000)
	grown, err := db.FileStats(ctx)
	if err != nil {
		t.Fatalf("FileStats(grown): %v", err)
	}
	if grown.PageCount <= before.PageCount {
		t.Fatalf("写入后 page_count 应变大：before=%d after=%d", before.PageCount, grown.PageCount)
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM task_artifact_objects`); err != nil {
		t.Fatalf("delete artifact objects: %v", err)
	}
	shrunk, err := db.FileStats(ctx)
	if err != nil {
		t.Fatalf("FileStats(shrunk): %v", err)
	}
	if shrunk.DataBytes != shrunk.PageCount*shrunk.PageSize || shrunk.FreeBytes != shrunk.FreelistCount*shrunk.PageSize {
		t.Fatalf("派生字节必须与页数一致，得到 %+v", shrunk)
	}
	if shrunk.FreelistCount == 0 {
		t.Fatalf("删空后 freelist 必须非 0（auto_vacuum=0），得到 %+v", shrunk)
	}
	if shrunk.PageCount != grown.PageCount {
		t.Fatalf("auto_vacuum=0 下删行不应让逻辑页数变小：%d → %d", grown.PageCount, shrunk.PageCount)
	}
}

func TestCompactReclaimsFreelist(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)

	insertArtifactObjects(t, db, "obj", 4000)
	if _, err := db.ExecContext(ctx, `DELETE FROM task_artifact_objects`); err != nil {
		t.Fatalf("delete artifact objects: %v", err)
	}

	rep, err := db.Compact(ctx)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if rep.Before.FreelistCount == 0 {
		t.Fatalf("checkpoint 后应看到 freelist（auto_vacuum=0 的证据），得到 %+v", rep.Before)
	}
	if rep.After.FreelistCount != 0 {
		t.Fatalf("VACUUM 后 freelist 必须是 0，得到 %+v", rep.After)
	}
	if rep.After.DataBytes >= rep.Before.DataBytes {
		t.Fatalf("VACUUM 应收掉 freelist 占的页：%+v → %+v", rep.Before, rep.After)
	}
	if rep.ReclaimedBytes != rep.Before.FileBytes-rep.After.FileBytes {
		t.Fatalf("ReclaimedBytes 口径必须是 before-after：%+v", rep)
	}
	if rep.ReclaimedBytes <= 0 {
		t.Fatalf("删空后 VACUUM 必须真的还盘：%+v", rep)
	}
	if rep.After.PageCount == 0 {
		t.Fatalf("VACUUM 后仍应有页（schema 还在），得到 %+v", rep.After)
	}
}

func TestIntegrityCheckOnFreshDatabase(t *testing.T) {
	db, _ := newTestDBFile(t)
	rep, err := db.IntegrityCheck(context.Background())
	if err != nil {
		t.Fatalf("IntegrityCheck: %v", err)
	}
	if !rep.OK || len(rep.IntegrityIssues) != 0 || rep.ForeignKeyIssues != 0 {
		t.Fatalf("新库自检必须干净，得到 %+v", rep)
	}
}

func TestQuickCheckOnFreshDatabase(t *testing.T) {
	db, _ := newTestDBFile(t)
	rep, err := db.QuickCheck(context.Background())
	if err != nil {
		t.Fatalf("QuickCheck: %v", err)
	}
	if !rep.OK || len(rep.IntegrityIssues) != 0 || rep.ForeignKeyIssues != 0 {
		t.Fatalf("新库 quick_check 必须干净，得到 %+v", rep)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := db.QuickCheck(context.Background()); err == nil {
		t.Fatal("关库后 QuickCheck 必须报错")
	}
}

func TestQuickCheckSkipsForeignKeyScan(t *testing.T) {
	db, _ := newTestDBFile(t)
	if _, err := db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatalf("foreign_keys=OFF: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO task_artifact_uploads
	   (id,task_id,attempt,path,sha256,size,object_id,expires_at)
	   VALUES (?,?,?,?,?,?,?,?)`,
		"upl_orphan", "tsk_missing", 1, "reports/a.md", strings.Repeat("b", 64), 3, "obj_missing", Now()); err != nil {
		t.Fatalf("insert violating row: %v", err)
	}
	quick, err := db.QuickCheck(context.Background())
	if err != nil {
		t.Fatalf("QuickCheck: %v", err)
	}
	if !quick.OK || quick.ForeignKeyIssues != 0 {
		t.Fatalf("quick_check 不跑外键全表扫描，外键违规不计入：%+v", quick)
	}
	full, err := db.IntegrityCheck(context.Background())
	if err != nil {
		t.Fatalf("IntegrityCheck: %v", err)
	}
	if full.OK || full.ForeignKeyIssues == 0 {
		t.Fatalf("IntegrityCheck 必须仍然报出外键违规：%+v", full)
	}
}

func TestKnownArtifactObjectIDs(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ids := insertArtifactObjects(t, db, "obj", 450)

	known, err := db.KnownArtifactObjectIDs(ctx, ids)
	if err != nil {
		t.Fatalf("KnownArtifactObjectIDs: %v", err)
	}
	if len(known) != len(ids) {
		t.Fatalf("known 应覆盖 %d 个 id（跨 chunk），得到 %d", len(ids), len(known))
	}
	extra, err := db.KnownArtifactObjectIDs(ctx, append(ids[:1], "nope_000001"))
	if err != nil {
		t.Fatalf("KnownArtifactObjectIDs(mixed): %v", err)
	}
	if len(extra) != 1 || !extra[ids[0]] {
		t.Fatalf("只应有库里的那一个，得到 %v", extra)
	}
	empty, err := db.KnownArtifactObjectIDs(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("空输入应返回空集合，得到 %v / %v", empty, err)
	}
}

func TestLiveManifestObjectIDsCountsOnlyLiveManifests(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "artifact-live", 1)
	now := Now()
	ids := insertArtifactObjects(t, db, "obj", 4)

	taskID := NewTaskID()
	mustExec(t, db, `INSERT INTO tasks
	   (id, namespace_id, trace_id, capability_id, capability, version, digest, phase, created_at)
	   VALUES (?,?,?,?,?,?,?,?,?)`,
		taskID, nsID, "tr-live-manifest", c.ID, c.Name, 1, c.Digest, TaskSucceeded, now)
	mustExec(t, db, `INSERT INTO task_attempts(task_id,attempt,node_id) VALUES (?,?,?)`, taskID, 1, "node-live")

	insertManifest := func(objectID, path string, expiresAt int64, expiredAt *int64) {
		mustExec(t, db, `INSERT INTO task_artifact_manifests
		   (task_id,attempt,namespace_id,capability_id,path,sha256,size,object_id,published_at,expires_at,expired_at)
		   VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			taskID, 1, nsID, c.ID, path, strings.Repeat("a", 64), 12, objectID, now, expiresAt, expiredAt)
	}
	insertManifest(ids[0], "reports/live.md", now+600, nil)
	insertManifest(ids[1], "reports/expired.md", now+600, ptrInt64(now))
	insertManifest(ids[2], "reports/timedout.md", now-600, nil)

	got, err := db.LiveManifestObjectIDs(ctx, now)
	if err != nil {
		t.Fatalf("LiveManifestObjectIDs: %v", err)
	}
	if len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("只有活动 manifest 指向的对象才算 live（无 manifest 的 %s 不得计入），得到 %v（want [%s]）", ids[3], got, ids[0])
	}
}

func ptrInt64(v int64) *int64 { return &v }

func TestIntegrityCheckReportsForeignKeyViolation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fk.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(OFF)")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO task_artifact_uploads
	   (id,task_id,attempt,path,sha256,size,object_id,expires_at)
	   VALUES (?,?,?,?,?,?,?,?)`,
		"upl_orphan", "tsk_missing", 1, "reports/a.md", strings.Repeat("b", 64), 3, "obj_missing", Now()); err != nil {
		t.Fatalf("insert violating row: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer reopened.Close()
	rep, err := reopened.IntegrityCheck(ctx)
	if err != nil {
		t.Fatalf("IntegrityCheck: %v", err)
	}
	if rep.OK {
		t.Fatalf("外键违规的库不得报 OK：%+v", rep)
	}
	if len(rep.IntegrityIssues) != 0 {
		t.Fatalf("外键违规不是 btree 损坏，integrity 维度必须干净：%+v", rep.IntegrityIssues)
	}
	if rep.ForeignKeyIssues == 0 || len(rep.ForeignKeyDetails) != rep.ForeignKeyIssues {
		t.Fatalf("外键违规必须逐条计数并给出来源行：%+v", rep)
	}
	if !strings.Contains(rep.ForeignKeyDetails[0], "table=task_artifact_uploads") {
		t.Fatalf("外键违规必须点名表：%v", rep.ForeignKeyDetails)
	}
}

func TestIntegrityCheckReportsCorruption(t *testing.T) {
	ctx := context.Background()
	db, path := newTestDBFile(t)
	insertArtifactObjects(t, db, "obj", 600)

	var pageSize, root int64
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatalf("page_size: %v", err)
	}
	if err := db.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name='task_artifact_objects'`).Scan(&root); err != nil {
		t.Fatalf("rootpage: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open db file: %v", err)
	}
	junk := make([]byte, pageSize)
	for i := range junk {
		junk[i] = 0xff
	}
	if _, err := f.WriteAt(junk, (root-1)*pageSize); err != nil {
		t.Fatalf("corrupt page: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close db file: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("坏页不得让 Open 失败（Open 只校验布局）：%v", err)
	}
	defer reopened.Close()
	rep, err := reopened.IntegrityCheck(ctx)
	if rep.OK {
		t.Fatalf("坏页的库不得报 OK（err=%v）", err)
	}
	if err == nil && len(rep.IntegrityIssues) == 0 {
		t.Fatalf("损坏必须留下原文行或错误：%+v", rep)
	}
	if len(rep.IntegrityIssues) != 0 && !strings.Contains(strings.Join(rep.IntegrityIssues, "\n"), "btreeInitPage") {
		t.Fatalf("integrity 原文行必须来自 PRAGMA，得到 %v", rep.IntegrityIssues)
	}
}

func TestCompactReportsBusyCheckpoint(t *testing.T) {
	ctx := context.Background()
	db, path := newTestDBFile(t)
	insertArtifactObjects(t, db, "obj", 100)

	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer raw.Close()
	tx, err := raw.Begin()
	if err != nil {
		t.Fatalf("begin reader: %v", err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM task_artifact_objects`).Scan(&n); err != nil {
		t.Fatalf("read snapshot: %v", err)
	}

	insertArtifactObjects(t, db, "obj2", 100)
	rep, err := db.Compact(ctx)
	if err == nil {
		t.Fatalf("有读者持快照时 wal_checkpoint(TRUNCATE) 必须报 busy，得到 %+v", rep)
	}
	if !strings.Contains(err.Error(), "busy=1") {
		t.Fatalf("busy 必须点名 WAL 被占用，得到 %v", err)
	}
}
