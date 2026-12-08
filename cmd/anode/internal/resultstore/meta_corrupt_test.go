package resultstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCollectReportsUnreadableMetaAsManualIssue(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	expired, err := s.Begin(Record{
		TaskID: "expired", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 60, Phase: "succeeded", CreatedAt: now.Add(-2 * time.Hour), Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	empty, err := s.Begin(Record{
		TaskID: "power-loss", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 60, Phase: "running", CreatedAt: now.Add(-2 * time.Hour), Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(empty.Dir(), MetaFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	half, err := s.Begin(Record{
		TaskID: "half-write", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 60, Phase: "running", CreatedAt: now.Add(-2 * time.Hour), Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(half.Dir(), MetaFileName), []byte(`{"taskId":"half-wr`), 0o600); err != nil {
		t.Fatal(err)
	}
	residual := filepath.Join(half.Dir(), ".atomic-123")
	if err := os.WriteFile(residual, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	issues, err := s.UnreadableMetas()
	if err != nil {
		t.Fatalf("UnreadableMetas: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("两条坏 meta 都必须被点名（不静默跳过）：%+v", issues)
	}
	want := map[string]bool{empty.Dir(): true, half.Dir(): true}
	for _, issue := range issues {
		if !want[issue.Dir] {
			t.Fatalf("点名的目录不对：%s", issue.Dir)
		}
		var issueErr *MetaIssue
		if !errors.As(issue, &issueErr) {
			t.Fatalf("必须是 MetaIssue：%T", issue)
		}
		if !strings.Contains(issue.Error(), "需人工处理") {
			t.Fatalf("结论必须明确写「需人工处理」：%s", issue.Error())
		}
		delete(want, issue.Dir)
	}
	if len(want) != 0 {
		t.Fatalf("漏报坏 meta：%v", want)
	}

	removed, errs := s.Collect(now, map[string]bool{})
	if len(removed) != 1 || removed[0] != expired.Dir() {
		t.Fatalf("只有可判定过期的 attempt 能回收：%v", removed)
	}
	reported := 0
	for _, err := range errs {
		var issueErr *MetaIssue
		if errors.As(err, &issueErr) {
			reported++
		}
	}
	if reported != 2 {
		t.Fatalf("GC 必须把两条坏 meta 报成 MetaIssue（而不是普通错误/静默跳过）：%+v", errs)
	}
	for _, dir := range []string{empty.Dir(), half.Dir()} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("坏 meta 的目录不能被 GC 删掉：%s（%v）", dir, err)
		}
	}
	if _, err := os.Stat(expired.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("过期目录应被回收：%v", err)
	}
	if _, err := os.Stat(residual); err != nil {
		t.Fatalf("GC 不碰临时文件（由启动 Sweep 负责）：%v", err)
	}
	if issues, err = s.UnreadableMetas(); err != nil || len(issues) != 2 {
		t.Fatalf("回收一轮后坏 meta 仍然可数：%+v %v", issues, err)
	}
}

func TestUnreadableMetasIgnoresForeignDirectories(t *testing.T) {
	s := newStore(t)
	if err := os.MkdirAll(filepath.Join(s.Root, "user-notes", "1"), 0o700); err != nil {
		t.Fatal(err)
	}
	issues, err := s.UnreadableMetas()
	if err != nil {
		t.Fatalf("UnreadableMetas: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("名字不是 <hex> 的目录不是本节点建的，不该被点名：%+v", issues)
	}
	missing := New(filepath.Join(t.TempDir(), "absent"), "")
	if issues, err = missing.UnreadableMetas(); err != nil || len(issues) != 0 {
		t.Fatalf("结果根不存在应是无操作：%+v %v", issues, err)
	}
}

func TestMutateMetaSurvivesSyncAndRename(t *testing.T) {
	s := newStore(t)
	rec := beginAttempt(t, s, "ack", 1, 60)
	if err := s.MarkAckSent("ack", 1, true); err != nil {
		t.Fatalf("MarkAckSent: %v", err)
	}
	if err := s.MarkResultAckSent("ack", 1, true); err != nil {
		t.Fatalf("MarkResultAckSent: %v", err)
	}
	got, err := readMeta(rec.Dir())
	if err != nil {
		t.Fatalf("readMeta: %v", err)
	}
	if !got.AckSent || !got.ResultAckSent {
		t.Fatalf("读-改-写没落盘：%+v", got)
	}
	entries, err := os.ReadDir(rec.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".atomic-") || strings.HasPrefix(e.Name(), ".meta-") {
			t.Fatalf("原子写不得留下临时文件：%s", e.Name())
		}
	}
}
