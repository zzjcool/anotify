package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloseAfterCanceledQueryLeavesNoWAL(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx, `WITH RECURSIVE cnt(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM cnt WHERE x<1000000000) SELECT count(*) FROM cnt`)
		done <- err
	}()
	waitConnInUse(t, db, 1, "取消查询进入执行")
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("取消查询返回 %v，期望 context.Canceled", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".db-wal") || strings.HasSuffix(e.Name(), ".db-shm") {
			t.Fatalf("Close 后残留 WAL 文件 %s", e.Name())
		}
	}
}
