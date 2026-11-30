package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	capability "github.com/zzjcool/anotify/cmd/anode/internal/capability"
	"github.com/zzjcool/anotify/cmd/anode/internal/config"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

func storeCacheArtifact(t *testing.T, cache *capability.Cache, name string, version int) string {
	t.Helper()
	a := &artifact.Artifact{
		APIVersion: "anotify/v1",
		Kind:       "Capability",
		Metadata:   artifact.Metadata{Name: name, Version: version},
		Spec: artifact.Spec{
			Params: json.RawMessage(`{}`),
			Next:   []string{},
			Run: artifact.Run{
				Entrypoint: "run.sh",
				Files:      map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"},
			},
			Concurrency: artifact.Concurrency{MaxPerNode: intPtr(1)},
		},
	}
	if err := artifact.Validate(a); err != nil {
		t.Fatalf("Validate(%s v%d): %v", name, version, err)
	}
	digest, err := artifact.Digest(a)
	if err != nil {
		t.Fatalf("Digest(%s v%d): %v", name, version, err)
	}
	if _, err := cache.Store(a, digest); err != nil {
		t.Fatalf("Store(%s v%d): %v", name, version, err)
	}
	return digest
}

func cacheEntryPath(roots, digest string) string {
	return filepath.Join(roots, strings.TrimPrefix(digest, artifact.DigestPrefix), "artifact.yaml")
}

// TestCollectGarbageWiresRunnerKeepSetAndLogs 钉住 app → node → cache 这条接线（#797 review）：
// CollectGarbage 必须把 runner.ActiveDigests() 当 keep 传下去、删除与跳过都要打日志，回收后
// 还要重报一次 hello（中枢靠它把仍标 applied 的部署打回 pending）。机器级配置未 applied 时
// HandleDispatch 会 reject stale_config，所以用例先 ApplyWelcome。
func TestCollectGarbageWiresRunnerKeepSetAndLogs(t *testing.T) {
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
	if _, err := nodeApp.Node().ApplyWelcome(protocol.WelcomeFrame{
		Type:           protocol.FrameWelcome,
		ConfigRevision: "rev-1",
		NodeLimits:     protocol.Limits{Total: 2},
		Namespaces:     []string{"*"},
	}); err != nil {
		t.Fatalf("ApplyWelcome: %v", err)
	}

	roots := filepath.Join(dataDir, "capabilities")
	cache := capability.NewCache(roots)
	reserved := storeCacheArtifact(t, cache, "greeter", 1)
	storeCacheArtifact(t, cache, "greeter", 2) // 当前版本：不按 TTL 回收
	unused := storeCacheArtifact(t, cache, "worker", 1)
	storeCacheArtifact(t, cache, "worker", 2)
	stale := time.Now().Add(-30 * 24 * time.Hour)
	for _, digest := range []string{reserved, unused} {
		if err := os.Chtimes(cacheEntryPath(roots, digest), stale, stale); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
	}
	corrupt := strings.Repeat("ab", 32)
	if err := os.MkdirAll(filepath.Join(roots, corrupt), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roots, corrupt, "artifact.yaml"), []byte("not: [valid"), 0o600); err != nil {
		t.Fatal(err)
	}

	nodeApp.Runner().HandleDispatch(&protocol.TaskDispatchFrame{
		Type:                protocol.FrameTaskDispatch,
		TaskID:              "task-keep",
		AssignmentID:        "asg-keep",
		ProposedAttempt:     1,
		Namespace:           "default",
		Capability:          protocol.CapabilityRef{Name: "greeter", Version: 1, Digest: reserved},
		Params:              json.RawMessage(`{}`),
		ConfigRevision:      "rev-1",
		AssignmentExpiresAt: time.Now().Add(time.Minute),
	})
	if keep := nodeApp.Runner().ActiveDigests(); !keep[reserved] {
		t.Fatalf("真实派发没有进 ActiveDigests（用例前置条件）：%v", keep)
	}

	nodeApp.CollectGarbage(time.Now())

	if !cache.Has(reserved) {
		t.Fatal("被预留钉住的陈旧历史版本必须留着：A.app.CollectGarbage 没把 ActiveDigests 当 keep 传下去")
	}
	if cache.Has(unused) {
		t.Fatal("没人引用的陈旧历史版本必须被回收（否则缓存还是会积历史版本）")
	}
	mu.Lock()
	logText := strings.Join(lines, "\n")
	mu.Unlock()
	if !strings.Contains(logText, "能力缓存 GC 删除历史版本: "+filepath.Dir(cacheEntryPath(roots, unused))) {
		t.Fatalf("删除必须留日志（诊断靠它）：\n%s", logText)
	}
	if !strings.Contains(logText, "能力缓存 GC 跳过/失败: ") {
		t.Fatalf("损坏条目的跳过/失败必须留日志：\n%s", logText)
	}
	if !strings.Contains(logText, "重报 hello") {
		t.Fatalf("回收后必须重报 hello（这里没有连接，所以应留下失败日志）：\n%s", logText)
	}
}
