package store

import (
	"context"
	"fmt"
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

func TestLiveArtifactObjectIDsExcludesRevoked(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ids := insertArtifactObjects(t, db, "obj", 3)

	if _, err := db.ExecContext(ctx,
		`UPDATE task_artifact_objects SET expired_at = ? WHERE id = ?`, Now(), ids[1]); err != nil {
		t.Fatalf("expire object: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE task_artifact_objects SET expired_at = ?, purged_at = ? WHERE id = ?`, Now(), Now(), ids[2]); err != nil {
		t.Fatalf("purge object: %v", err)
	}

	live, err := db.LiveArtifactObjectIDs(ctx)
	if err != nil {
		t.Fatalf("LiveArtifactObjectIDs: %v", err)
	}
	if len(live) != 1 || live[0] != ids[0] {
		t.Fatalf("只有未撤销的对象算 live，得到 %v（want [%s]）", live, ids[0])
	}
}
