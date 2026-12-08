package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
)

func TestRecoverReportsUnreadableMetaAsManualWork(t *testing.T) {
	h := newHarness(t)
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: "power-loss", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 0, Phase: "running",
		Slot: intPtr(0), LeaseID: "lease-lost", CreatedAt: h.clk.Now(),
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rec.Dir(), resultstore.MetaFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover 不能因为坏 meta 失败：%v", err)
	}
	log := h.logText()
	if !strings.Contains(log, "1 个 attempt 的 meta 读不懂") {
		t.Fatalf("坏 meta 必须有可见的计数与结论：\n%s", log)
	}
	if !strings.Contains(log, "需人工处理") || !strings.Contains(log, rec.Dir()) {
		t.Fatalf("坏 meta 必须点名目录并写「需人工处理」：\n%s", log)
	}
	if _, err := os.Stat(rec.Dir()); err != nil {
		t.Fatalf("Recover 不得删坏 meta 的目录：%v", err)
	}
	if issues, err := h.results.UnreadableMetas(); err != nil || len(issues) != 1 {
		t.Fatalf("坏 meta 仍可数：%+v %v", issues, err)
	}
}

func TestRecoverIsQuietWithoutUnreadableMeta(t *testing.T) {
	h := newHarness(t)
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: "done", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 0, Phase: "succeeded",
		Slot: intPtr(0), FinishedAt: h.clk.Now(), CreatedAt: h.clk.Now(), Manifest: []resultstore.Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := h.results.MarkReaped(rec.Record().TaskID, 1, true); err != nil {
		t.Fatalf("MarkReaped: %v", err)
	}
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if strings.Contains(h.logText(), "读不懂") {
		t.Fatalf("健康的 meta 不该被报成坏 meta：\n%s", h.logText())
	}
}
