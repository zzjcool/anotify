package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/resultspool"
	"github.com/zzjcool/anotify/internal/store"
)

func newMaintDB(t *testing.T, ids ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "anotify.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	for _, id := range ids {
		if _, err := db.ExecContext(context.Background(),
			`INSERT INTO task_artifact_objects (id, created_at) VALUES (?, ?)`, id, store.Now()); err != nil {
			t.Fatalf("insert artifact object %s: %v", id, err)
		}
	}
	return path
}

func writeSpoolObject(t *testing.T, root, id string, content []byte) {
	t.Helper()
	s, err := resultspool.New(root)
	if err != nil {
		t.Fatalf("resultspool.New: %v", err)
	}
	d, err := s.CreateDraft(int64(len(content)) + 16)
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if _, err := d.Write(content); err != nil {
		t.Fatalf("draft write: %v", err)
	}
	if err := d.Finalize(id); err != nil {
		t.Fatalf("draft finalize: %v", err)
	}
}

func runMaint(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runMaintenance(&stdout, &stderr, args)
	return code, stdout.String(), stderr.String()
}

func TestMaintUsageAndUnknownCommand(t *testing.T) {
	code, out, _ := runMaint(t, "help")
	if code != 0 || !strings.Contains(out, "anotify db compact") {
		t.Fatalf("help 必须列出运维子命令，得到 code=%d out=%q", code, out)
	}
	code, _, errOut := runMaint(t, "nope")
	if code != 2 || !strings.Contains(errOut, "未知命令") {
		t.Fatalf("未知命令必须 exit 2 并说明原因，得到 code=%d err=%q", code, errOut)
	}
	code, _, _ = runMaint(t, "db", "nope")
	if code != 2 {
		t.Fatalf("未知 db 子命令必须 exit 2，得到 %d", code)
	}
}

func TestDBStatsReportsFileAndPages(t *testing.T) {
	path := newMaintDB(t)
	code, out, errOut := runMaint(t, "db", "stats", "--db", path)
	if code != 0 {
		t.Fatalf("db stats 失败：code=%d err=%s", code, errOut)
	}
	for _, needle := range []string{"page_size=", "page_count=", "freelist=", "data_bytes=", "file_bytes="} {
		if !strings.Contains(out, needle) {
			t.Fatalf("db stats 输出缺 %q：%s", needle, out)
		}
	}
}

func TestDBStatsRefusesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nope.db")
	code, _, errOut := runMaint(t, "db", "stats", "--db", path)
	if code != 1 || !strings.Contains(errOut, "不可用") {
		t.Fatalf("库不存在必须报错（不得静默新建空库），得到 code=%d err=%q", code, errOut)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("不得创建一个空库文件：err=%v", err)
	}
}

func TestDBVerifyReportsHealthyDatabase(t *testing.T) {
	path := newMaintDB(t)
	code, out, errOut := runMaint(t, "db", "verify", "--db", path)
	if code != 0 {
		t.Fatalf("db verify 失败：code=%d err=%s", code, errOut)
	}
	if !strings.Contains(out, "integrity=ok") || !strings.Contains(out, "foreign_key_issues=0") {
		t.Fatalf("自检报告形状不对：%s", out)
	}
}

func TestDBCompactRequiresExplicitYes(t *testing.T) {
	path := newMaintDB(t)
	code, _, errOut := runMaint(t, "db", "compact", "--db", path)
	if code != 2 || !strings.Contains(errOut, "--yes") {
		t.Fatalf("没有 --yes 必须拒绝（VACUUM 要停机与 2× 空间），得到 code=%d err=%q", code, errOut)
	}
}

func TestDBCompactReclaimsFreelist(t *testing.T) {
	path := newMaintDB(t)
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	ctx := context.Background()
	for i := 0; i < 4000; i++ {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO task_artifact_objects (id, created_at) VALUES (?, ?)`,
			fmt.Sprintf("obj_%06d", i), store.Now()); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM task_artifact_objects`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	db.Close()

	code, out, errOut := runMaint(t, "db", "compact", "--db", path, "--yes")
	if code != 0 {
		t.Fatalf("db compact 失败：code=%d err=%s", code, errOut)
	}
	if !strings.Contains(out, "before ") || !strings.Contains(out, "after  ") || !strings.Contains(out, "reclaimed_bytes=") {
		t.Fatalf("compact 必须报 before/after 与还盘字节：%s", out)
	}
	if !strings.Contains(out, "freelist=0") {
		t.Fatalf("VACUUM 后 freelist 必须归零：%s", out)
	}
}

func TestSpoolOrphansReportsAndDeletesOnlyOrphans(t *testing.T) {
	root := t.TempDir()
	path := newMaintDB(t, "obj_known01")
	writeSpoolObject(t, root, "obj_known01", []byte("keep"))
	writeSpoolObject(t, root, "obj_orphan1", []byte("drop"))

	code, out, errOut := runMaint(t, "spool", "orphans", "--db", path, "--root", root)
	if code != 0 {
		t.Fatalf("spool orphans 失败：code=%d err=%s out=%s", code, errOut, out)
	}
	if !strings.Contains(out, "orphans=1") || !strings.Contains(out, "orphan_bytes=") || !strings.Contains(out, "missing=0") {
		t.Fatalf("报告形状不对：%s", out)
	}
	if !strings.Contains(out, "orphan id=obj_orphan1") {
		t.Fatalf("必须点名孤儿 id：%s", out)
	}

	code, out, errOut = runMaint(t, "spool", "orphans", "--db", path, "--root", root, "--delete")
	if code != 0 || !strings.Contains(out, "deleted=1") {
		t.Fatalf("--delete 必须删掉孤儿：code=%d out=%s err=%s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(root, "objects", "obj_orphan1")); !os.IsNotExist(err) {
		t.Fatalf("孤儿字节必须被删掉：err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "objects", "obj_known01")); err != nil {
		t.Fatalf("库里的对象不得被删：%v", err)
	}
}

func TestSpoolOrphansReportsMissingBytes(t *testing.T) {
	root := t.TempDir()
	path := newMaintDB(t, "obj_missing9")
	code, out, errOut := runMaint(t, "spool", "orphans", "--db", path, "--root", root)
	if code != 1 {
		t.Fatalf("库里有的对象盘上没有必须 exit 1（数据丢失信号），得到 code=%d out=%s", code, out)
	}
	if !strings.Contains(out, "missing=1") || !strings.Contains(out, "missing id=obj_missing9") {
		t.Fatalf("必须点名缺字节的对象：%s", out)
	}
	if !strings.Contains(errOut, "docs/backup-restore.md") {
		t.Fatalf("必须指向恢复剧本：%s", errOut)
	}
}

func TestSpoolOrphansRequiresExistingRoot(t *testing.T) {
	path := newMaintDB(t)
	code, _, errOut := runMaint(t, "spool", "orphans", "--db", path, "--root", filepath.Join(t.TempDir(), "nope"))
	if code != 1 || !strings.Contains(errOut, "不可用") {
		t.Fatalf("产物根不存在必须报错（不得静默新建），得到 code=%d err=%q", code, errOut)
	}
}
