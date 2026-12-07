package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zzjcool/anotify/cmd/anode/internal/config"
)

func TestSweepAtomicResidueCleansDataDirResiduals(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := config.Parse([]byte("name: node-a\nserver: ws://127.0.0.1:1\ntoken: node-token\nnamespaces: [default]\n"))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	var mu sync.Mutex
	var lines []string
	nodeApp, err := Assemble(Options{
		Config: cfg, DataDir: dataDir, Version: "test", Commit: "c0ffee",
		Logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	t.Cleanup(func() {
		_ = nodeApp.listener.Close()
		_ = nodeApp.httpSrv.Close()
	})

	attemptDir := filepath.Join(dataDir, "results", "deadbeef", "1")
	if err := os.MkdirAll(attemptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	residuals := []string{
		filepath.Join(attemptDir, ".atomic-1234"),
		filepath.Join(attemptDir, ".meta-5678"),
		filepath.Join(dataDir, "applied.yaml"),
	}
	for _, p := range residuals {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	metaPath := filepath.Join(attemptDir, "meta.json")
	if err := os.WriteFile(metaPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	nodeApp.sweepAtomicResidue()

	for _, p := range residuals[:2] {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("启动必须清掉原子写残留：%s（%v）", p, err)
		}
	}
	for _, p := range []string{metaPath, filepath.Join(dataDir, "applied.yaml")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("判据文件不能被当成残留：%s（%v）", p, err)
		}
	}
	mu.Lock()
	logText := strings.Join(lines, "\n")
	mu.Unlock()
	if !strings.Contains(logText, "启动清理原子写残留 2 个") {
		t.Fatalf("清理必须留日志（数量可见）：\n%s", logText)
	}
}
