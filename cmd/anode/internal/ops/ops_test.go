package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
	"github.com/zzjcool/anotify/internal/protocol"
)

func testStore(t *testing.T) *resultstore.Store {
	t.Helper()
	dir := t.TempDir()
	return resultstore.New(filepath.Join(dir, "results"), filepath.Join(dir, "work"))
}

// writeLogs 造一份**真实**档案：raw 逐字节 + 结构化记录索引（L1 起 raw-only 档案
// 明确不可结构化读取，成功用例必须来自真实 index.jsonl）。
func writeLogs(t *testing.T, s *resultstore.Store, taskID string, attempt int, stdout, stderr string) {
	t.Helper()
	rec, err := s.Begin(resultstore.Record{
		TaskID: taskID, Node: "node-a", Attempt: attempt, Capability: "echo",
		Digest: "sha256:aa", TTL: 0, Phase: "succeeded",
		CreatedAt: time.Now().UTC(), Manifest: []resultstore.Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	idx := rec.OpenLogIndex(nil)
	if err := idx.Err(); err != nil {
		t.Fatalf("OpenLogIndex: %v", err)
	}
	for _, pair := range []struct {
		stream string
		name   string
		text   string
	}{
		{protocol.LogStreamStdout, resultstore.StdoutFileName, stdout},
		{protocol.LogStreamStderr, resultstore.StderrFileName, stderr},
	} {
		f, err := rec.OpenLogFile(pair.name)
		if err != nil {
			t.Fatalf("OpenLogFile: %v", err)
		}
		if _, err := f.WriteString(pair.text); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		if _, err := idx.Writer(pair.stream).Write([]byte(pair.text)); err != nil {
			t.Fatal(err)
		}
		idx.CloseStream(pair.stream)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("关闭索引: %v", err)
	}
}

func TestLogsRequestReturnsExactAttempt(t *testing.T) {
	store := testStore(t)
	writeLogs(t, store, "t1", 1, "first-out", "first-err")
	writeLogs(t, store, "t1", 2, "second-out", "second-err")
	agent := &Agent{Results: store}

	resp := agent.HandleLogsRequest(context.Background(), &protocol.LogsRequestFrame{
		Type: protocol.FrameLogsRequest, TaskID: "t1", RequestID: "r1", Attempt: 1,
	})
	if resp == nil || resp.Error != "" || resp.Attempt != 1 ||
		resp.Stdout != "first-out" || resp.Stderr != "first-err" {
		t.Fatalf("精确 attempt 读档不对：%+v", resp)
	}
	// 省略 attempt = 最近一次有档案的 attempt。
	resp = agent.HandleLogsRequest(context.Background(), &protocol.LogsRequestFrame{
		Type: protocol.FrameLogsRequest, TaskID: "t1", RequestID: "r2",
	})
	if resp.Attempt != 2 || resp.Stdout != "second-out" {
		t.Fatalf("latest 读档不对：%+v", resp)
	}
	// 无档案：不能伪造 latest/空成功。
	resp = agent.HandleLogsRequest(context.Background(), &protocol.LogsRequestFrame{
		Type: protocol.FrameLogsRequest, TaskID: "missing", RequestID: "r3",
	})
	if resp.Error != protocol.LogsErrNoLocalArchive || resp.Attempt != 0 || resp.Stdout != "" {
		t.Fatalf("无档案必须是 no_local_archive：%+v", resp)
	}
}

func TestLogsResponseTruncatedWithinLimit(t *testing.T) {
	store := testStore(t)
	big := strings.Repeat("x", 2*protocol.LogsResponseMaxBytes)
	writeLogs(t, store, "t1", 1, big, "err-tail")
	agent := &Agent{Results: store}
	resp := agent.HandleLogsRequest(context.Background(), &protocol.LogsRequestFrame{
		Type: protocol.FrameLogsRequest, TaskID: "t1", RequestID: "r1", Attempt: 1,
	})
	if !resp.Truncated {
		t.Fatal("超过帧上限必须标记 truncated")
	}
	raw, err := protocol.Encode(resp)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if len(raw) > protocol.LogsResponseMaxBytes {
		t.Fatalf("回包必须 ≤ %d 字节，实际 %d", protocol.LogsResponseMaxBytes, len(raw))
	}
	lines := resp.LogLines()
	if len(lines) == 0 {
		t.Fatal("R4 记录优先：大档案也必须回最新能完整装下的记录")
	}
	var lastStdout string
	for _, line := range lines {
		if line.Stream == protocol.LogStreamStdout {
			lastStdout = line.Text
		}
	}
	// 记录按喂入顺序编号：stdout 先、stderr 后，所以帧内最后一条必须是 stderr 的
	// err-tail（它是全局最新记录），而 stdout 保留的必须是最新尾部片段。
	if last := lines[len(lines)-1]; last.Text != "err-tail" || last.Stream != protocol.LogStreamStderr {
		t.Fatalf("最新记录必须保留：%+v", last)
	}
	if !strings.HasSuffix(lastStdout, "x") {
		t.Fatalf("stdout 截断必须保留最新尾部片段：%q", lastStdout)
	}
	if resp.Stdout != "" && !strings.HasSuffix(resp.Stdout, "x") {
		t.Fatal("raw 尾部窗口若返回必须是最近的尾部")
	}
	if resp.Bytes != int64(len(resp.Stdout)+len(resp.Stderr)) {
		t.Fatalf("bytes 必须是实际返回的 raw 字节数：%d", resp.Bytes)
	}
	// 本机档案完整（截的只是回包）。
	_, stdout, _, found, err := store.Logs("t1", 1)
	if err != nil || !found || len(stdout) != len(big) {
		t.Fatalf("本机档案不能被截断：%d err=%v", len(stdout), err)
	}
}

type fakeDrainer struct {
	mu       sync.Mutex
	called   bool
	block    bool
	busy     map[string]bool
	canceled []string
}

func (f *fakeDrainer) Drain(ctx context.Context) {
	f.mu.Lock()
	f.called = true
	block := f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
	}
}

func (f *fakeDrainer) ActiveTasks() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.busy
}

func (f *fakeDrainer) CancelDrain(reason string) {
	f.mu.Lock()
	f.canceled = append(f.canceled, reason)
	f.mu.Unlock()
}

type upgradeStatuses []protocol.UpgradeStatusFrame

func (u upgradeStatuses) phases() []string {
	out := []string{}
	for _, f := range u {
		if f.Error == "" {
			out = append(out, f.Phase)
		}
	}
	return out
}

func (u upgradeStatuses) last() *protocol.UpgradeStatusFrame {
	if len(u) == 0 {
		return nil
	}
	return &u[len(u)-1]
}

func testAgent(t *testing.T, target string) (*Agent, *fakeDrainer, *upgradeStatuses, *bool) {
	t.Helper()
	drainer := &fakeDrainer{}
	var acked upgradeStatuses
	var restarted bool
	agent := &Agent{
		Results: testStore(t),
		Runner:  drainer,
		Upgrade: UpgradeConfig{TargetPath: target},
		Restart: func() { restarted = true },
	}
	return agent, drainer, &acked, &restarted
}

func TestUpgradeReplacesTargetAndRestarts(t *testing.T) {
	binary := []byte("#!/bin/sh\nprintf '%s\\n' '{\"version\":\"1.5.0\",\"commit\":\"c2\"}'\n")
	sum := sha256.Sum256(binary)
	sha := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/node/binary" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(binary)
	}))
	t.Cleanup(srv.Close)

	target := filepath.Join(t.TempDir(), "anode")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent, drainer, acked, restarted := testAgent(t, target)
	agent.Upgrade.ServerURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	agent.Upgrade.NodeToken = "node-token"
	agent.Upgrade.HTTP = srv.Client()

	agent.HandleUpgrade(context.Background(), &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: "1.5.0", SHA256: sha,
	}, func(frame any) error {
		st := frame.(*protocol.UpgradeStatusFrame)
		*acked = append(*acked, *st)
		return nil
	})
	want := []string{"downloaded", "verified", "drained", "replaced", "restarting"}
	if got := acked.phases(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("阶段时间线 = %v, want %v（成功不发 upgrade_ack，进度只有 upgrade_status）", got, want)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != string(binary) {
		t.Fatalf("目标二进制必须被原子替换：%q err=%v", data, err)
	}
	if !*restarted {
		t.Fatal("替换成功后必须触发重启钩子")
	}
	if !drainer.called {
		t.Fatal("升级前必须先 drain（停止授权/回收进程组）")
	}
	if len(drainer.canceled) != 0 {
		t.Fatalf("升级成功就不能撤销 drain（重启前重新开闸会接下马上被 exec 变成孤儿的新任务）：%v", drainer.canceled)
	}
}

func TestUpgradeBadSHADoesNotReplaceOrRestart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("evil"))
	}))
	t.Cleanup(srv.Close)
	target := filepath.Join(t.TempDir(), "anode")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent, _, acked, restarted := testAgent(t, target)
	agent.Upgrade.ServerURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	agent.Upgrade.HTTP = srv.Client()

	agent.HandleUpgrade(context.Background(), &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: "9.9.9",
		SHA256: strings.Repeat("ab", 32),
	}, func(frame any) error {
		st := frame.(*protocol.UpgradeStatusFrame)
		*acked = append(*acked, *st)
		return nil
	})
	if len(*acked) != 1 || (*acked)[0].Error != protocol.UpgradeErrBadSHA || (*acked)[0].Phase != protocol.UpgradePhaseDownloaded {
		t.Fatalf("sha 不符必须停在 downloaded + bad_sha：%+v", *acked)
	}
	if (*acked)[0].Message == "" {
		t.Fatal("失败帧必须带一句人话（控制台直接显示它，不该让人去 ssh 看日志）")
	}
	data, _ := os.ReadFile(target)
	if string(data) != "old" {
		t.Fatalf("校验失败不能替换旧二进制：%q", data)
	}
	if *restarted {
		t.Fatal("失败不能重启")
	}
}

func TestUpgradeRejectsForeignOrigin(t *testing.T) {
	target := filepath.Join(t.TempDir(), "anode")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent, _, acked, restarted := testAgent(t, target)
	agent.Upgrade.ServerURL = "ws://127.0.0.1:1"
	agent.HandleUpgrade(context.Background(), &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: "2",
		SHA256: strings.Repeat("ab", 32), URLPath: "https://evil.example.com/bin",
	}, func(frame any) error {
		st := frame.(*protocol.UpgradeStatusFrame)
		*acked = append(*acked, *st)
		return nil
	})
	if len(*acked) != 1 || (*acked)[0].Error != protocol.UpgradeErrDownloadFailed {
		t.Fatalf("跨源下载必须拒绝：%+v", *acked)
	}
	if *restarted {
		t.Fatal("拒绝升级不能重启")
	}
}

func TestUpgradeBadSHAMessageIsClampedBeforeSend(t *testing.T) {
	target := filepath.Join(t.TempDir(), strings.Repeat("x", 400))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not-the-declared-binary"))
	}))
	defer srv.Close()
	var sent []*protocol.UpgradeStatusFrame
	agent := &Agent{
		Upgrade: UpgradeConfig{TargetPath: target, ServerURL: "ws" + strings.TrimPrefix(srv.URL, "http")},
		Restart: func() { t.Fatal("sha 不符不得重启") },
	}
	agent.HandleUpgrade(context.Background(), &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: "v9.9.9",
		SHA256: strings.Repeat("a", 64), URLPath: "/binary",
	}, func(frame any) error {
		f, ok := frame.(*protocol.UpgradeStatusFrame)
		if !ok {
			t.Fatalf("上行帧类型 = %T", frame)
		}
		sent = append(sent, f)
		return nil
	})
	var bad *protocol.UpgradeStatusFrame
	for _, f := range sent {
		if f.Error == protocol.UpgradeErrBadSHA {
			bad = f
		}
	}
	if bad == nil {
		t.Fatalf("应上行一帧 bad_sha，实际 %d 帧", len(sent))
	}
	if len(bad.Message) == 0 || len(bad.Message) > protocol.UpgradeStatusMessageMax {
		t.Fatalf("message 长度 = %d, want 1..%d", len(bad.Message), protocol.UpgradeStatusMessageMax)
	}
	if !utf8.ValidString(bad.Message) {
		t.Fatal("截断必须落在 UTF-8 边界上")
	}
	if !strings.HasPrefix(bad.Message, "sha256 不符") {
		t.Fatalf("截断应保留句子开头（失败原因），实际 %q", bad.Message)
	}
	if err := protocol.ValidateUpgradeStatus(bad); err != nil {
		t.Fatalf("截断后的帧仍会断开连接: %v", err)
	}
}
