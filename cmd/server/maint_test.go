package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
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
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}, {"db", "--help"}, {"db", "-h"}, {"spool", "--help"}, {"spool", "-h"}} {
		code, out, errOut := runMaint(t, args...)
		if code != 0 || !strings.Contains(out, "anotify db compact") {
			t.Fatalf("%v 必须打印运维子命令并 exit 0，得到 code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
	for _, args := range [][]string{{"db", "stats", "-h"}, {"db", "verify", "--help"}, {"db", "compact", "-h"}, {"spool", "orphans", "-h"}} {
		code, _, _ := runMaint(t, args...)
		if code != 0 {
			t.Fatalf("%v 必须 exit 0（flag.ErrHelp 不是错误），得到 %d", args, code)
		}
	}
	code, _, errOut := runMaint(t, "nope")
	if code != 2 || !strings.Contains(errOut, "未知命令") {
		t.Fatalf("未知命令必须 exit 2 并说明原因，得到 code=%d err=%q", code, errOut)
	}
	code, _, errOut = runMaint(t, "db", "nope")
	if code != 2 || !strings.Contains(errOut, "未知的 db 子命令") {
		t.Fatalf("未知 db 子命令必须 exit 2，得到 code=%d err=%q", code, errOut)
	}
	code, _, errOut = runMaint(t, "spool", "nope")
	if code != 2 || !strings.Contains(errOut, "未知的 spool 子命令") {
		t.Fatalf("未知 spool 子命令必须 exit 2，得到 code=%d err=%q", code, errOut)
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
	if !strings.Contains(out, "integrity=ok") || !strings.Contains(out, "foreign_key=ok") || !strings.Contains(out, "foreign_key_issues=0") {
		t.Fatalf("自检报告形状不对：%s", out)
	}
}

func TestDBVerifySeparatesForeignKeysFromIntegrity(t *testing.T) {
	path := newMaintDB(t)
	seedForeignKeyViolation(t, path)
	code, out, errOut := runMaint(t, "db", "verify", "--db", path)
	if code != 1 {
		t.Fatalf("外键违规必须 exit 1，得到 code=%d out=%s err=%s", code, out, errOut)
	}
	if !strings.Contains(out, "integrity=ok") {
		t.Fatalf("只有外键违规时 integrity 维度必须报 ok（不是 failed）：%s", out)
	}
	if !strings.Contains(out, "foreign_key=failed") || strings.Contains(out, "foreign_key_issues=0") {
		t.Fatalf("外键违规必须单独报 failed 与条数：%s", out)
	}
	if !strings.Contains(out, "foreign_key: table=task_artifact_uploads") {
		t.Fatalf("外键违规必须逐条列出原文行：%s", out)
	}
}

func TestDBVerifyReportsCorruption(t *testing.T) {
	path := newMaintDB(t)
	corruptUserTablePage(t, path)
	code, out, errOut := runMaint(t, "db", "verify", "--db", path)
	if code != 1 {
		t.Fatalf("坏库必须 exit 1，得到 code=%d out=%s err=%s", code, out, errOut)
	}
	if !strings.Contains(out, "integrity=failed") {
		t.Fatalf("坏库必须报 integrity=failed：%s", out)
	}
	if !strings.Contains(out, "  integrity: ") {
		t.Fatalf("integrity=failed 后面必须逐条列出 PRAGMA 原文：%s", out)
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
	path := newMaintDB(t)
	seedLiveManifest(t, path, "obj_missing9")
	code, out, errOut := runMaint(t, "spool", "orphans", "--db", path, "--root", root)
	if code != 1 {
		t.Fatalf("活动 manifest 的对象盘上没有必须 exit 1（数据丢失信号），得到 code=%d out=%s", code, out)
	}
	if !strings.Contains(out, "missing=1") || !strings.Contains(out, "missing id=obj_missing9") {
		t.Fatalf("必须点名缺字节的对象：%s", out)
	}
	if !strings.Contains(errOut, "docs/backup-restore.md") {
		t.Fatalf("必须指向恢复剧本：%s", errOut)
	}
}

func TestSpoolOrphansIgnoresNeverPublishedObjectRows(t *testing.T) {
	root := t.TempDir()
	path := newMaintDB(t, "obj_ticket01")
	code, out, errOut := runMaint(t, "spool", "orphans", "--db", path, "--root", root)
	if code != 0 {
		t.Fatalf("只被 ticket 引用/从未发布的对象行不是丢字节（下载不会 410），得到 code=%d out=%s err=%s", code, out, errOut)
	}
	if !strings.Contains(out, "missing=0") {
		t.Fatalf("healthy 库不得误报 missing：%s", out)
	}
	if strings.Contains(out, "missing id=obj_ticket01") {
		t.Fatalf("没有 manifest 的对象行不得进 missing：%s", out)
	}
}

func TestSpoolOrphansReportModeWritesNothing(t *testing.T) {
	root := t.TempDir()
	path := newMaintDB(t, "obj_known01")
	writeSpoolObject(t, root, "obj_known01", []byte("keep"))
	draft := filepath.Join(root, "tmp", "draft-0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(draft, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write draft: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(draft, old, old); err != nil {
		t.Fatalf("chtimes draft: %v", err)
	}
	before, err := os.Stat(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatalf("stat objects: %v", err)
	}

	code, out, errOut := runMaint(t, "spool", "orphans", "--db", path, "--root", root)
	if code != 0 {
		t.Fatalf("只报告模式失败：code=%d out=%s err=%s", code, out, errOut)
	}
	if _, err := os.Stat(draft); err != nil {
		t.Fatalf("只报告模式不得清理 tmp/ 草稿：%v", err)
	}
	after, err := os.Stat(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatalf("stat objects: %v", err)
	}
	if after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("只报告模式不得对 objects/ 动手：%v → %v", before.Mode(), after.Mode())
	}
}

func TestSpoolOrphansDeleteSkipsSymlinksAndDirs(t *testing.T) {
	root := t.TempDir()
	path := newMaintDB(t)
	writeSpoolObject(t, root, "obj_orphan1", []byte("drop"))
	objects := filepath.Join(root, "objects")
	target := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(target, []byte("outside"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(objects, "obj_link01")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Mkdir(filepath.Join(objects, "obj_dir01"), 0o700); err != nil {
		t.Fatalf("mkdir object dir: %v", err)
	}

	code, out, errOut := runMaint(t, "spool", "orphans", "--db", path, "--root", root, "--delete")
	if code != 0 || !strings.Contains(out, "deleted=1") {
		t.Fatalf("--delete 只删真孤儿：code=%d out=%s err=%s", code, out, errOut)
	}
	if !strings.Contains(out, "ignored=2") {
		t.Fatalf("符号链接与子目录必须进 ignored：%s", out)
	}
	if _, err := os.Lstat(filepath.Join(objects, "obj_link01")); err != nil {
		t.Fatalf("--delete 不得删符号链接：%v", err)
	}
	if _, err := os.Stat(filepath.Join(objects, "obj_dir01")); err != nil {
		t.Fatalf("--delete 不得删子目录：%v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("--delete 不得动符号链接目标：%v", err)
	}
}

func TestSpoolOrphansRequiresExistingRoot(t *testing.T) {
	path := newMaintDB(t)
	code, _, errOut := runMaint(t, "spool", "orphans", "--db", path, "--root", filepath.Join(t.TempDir(), "nope"))
	if code != 1 || !strings.Contains(errOut, "不可用") {
		t.Fatalf("产物根不存在必须报错（不得静默新建），得到 code=%d err=%q", code, errOut)
	}
}

func seedForeignKeyViolation(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(OFF)")
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO task_artifact_uploads
	   (id,task_id,attempt,path,sha256,size,object_id,expires_at)
	   VALUES (?,?,?,?,?,?,?,?)`,
		"upl_orphan", "tsk_missing", 1, "reports/a.md", strings.Repeat("b", 64), 3, "obj_missing", store.Now()); err != nil {
		t.Fatalf("insert violating row: %v", err)
	}
}

func corruptUserTablePage(t *testing.T, path string) {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	ctx := context.Background()
	for i := 0; i < 600; i++ {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO task_artifact_objects (id, created_at) VALUES (?, ?)`,
			fmt.Sprintf("obj_corrupt_%04d", i), store.Now()); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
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
}

func seedLiveManifest(t *testing.T, path, objectID string) {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	ns, err := db.RegisterUser(ctx, &store.User{
		ID: store.NewUserID(), Username: "ops-" + store.NewUserID(), DisplayName: "运维", CreatedAt: store.Now(),
	})
	if err != nil {
		t.Fatalf("register user: %v", err)
	}
	c := &store.CapabilityVersion{
		NamespaceID: ns.ID,
		Name:        "artifact-cli",
		Version:     1,
		Spec: artifact.Spec{
			Params: []byte(`{"type":"object"}`),
			Run: artifact.Run{
				Entrypoint: "run.sh",
				Files:      map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"},
			},
		},
	}
	if err := db.CreateCapability(ctx, c); err != nil {
		t.Fatalf("create capability: %v", err)
	}
	taskID := store.NewTaskID()
	now := store.Now()
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO tasks (id, namespace_id, trace_id, capability_id, capability, version, digest, phase, created_at)
		  VALUES (?,?,?,?,?,?,?,?,?)`,
			[]any{taskID, ns.ID, "tr-maint-orphans", c.ID, c.Name, 1, c.Digest, store.TaskSucceeded, now}},
		{`INSERT INTO task_attempts(task_id,attempt,node_id) VALUES (?,?,?)`, []any{taskID, 1, "node-maint"}},
		{`INSERT INTO task_artifact_objects (id, created_at) VALUES (?,?)`, []any{objectID, now}},
		{`INSERT INTO task_artifact_manifests
		   (task_id,attempt,namespace_id,capability_id,path,sha256,size,object_id,published_at,expires_at)
		   VALUES (?,?,?,?,?,?,?,?,?,?)`,
			[]any{taskID, 1, ns.ID, c.ID, "reports/a.md", strings.Repeat("a", 64), 12, objectID, now, now + 600}},
	} {
		if _, err := db.ExecContext(ctx, stmt.q, stmt.args...); err != nil {
			t.Fatalf("exec %q: %v", stmt.q, err)
		}
	}
}
