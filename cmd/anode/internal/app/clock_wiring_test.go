package app

import (
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/cmd/anode/internal/config"
	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
)

func TestAssembleWiresOneClockIntoStoreHubAndOps(t *testing.T) {
	cfg, err := config.Parse([]byte("name: node-a\nserver: ws://127.0.0.1:1\ntoken: node-token\nnamespaces: [default]\n"))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	fake := clock.NewFake(time.Now().UTC().Add(24 * time.Hour))
	nodeApp, err := Assemble(Options{Config: cfg, DataDir: t.TempDir(), Clock: fake, Version: "test", Commit: "c0ffee"})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	t.Cleanup(func() {
		_ = nodeApp.listener.Close()
		_ = nodeApp.httpSrv.Close()
	})

	if nodeApp.Results().Clock != fake {
		t.Fatal("resultstore 必须拿到装配时的时钟")
	}
	if nodeApp.client.Clock != fake {
		t.Fatal("hub 客户端必须拿到装配时的时钟")
	}
	if nodeApp.ops.Clock != fake {
		t.Fatal("ops 必须拿到装配时的时钟")
	}

	rec, err := nodeApp.Results().Begin(resultstore.Record{TaskID: "wired", Node: "node-a", Attempt: 1,
		Capability: "echo", Digest: "sha256:aa", Phase: "running", Manifest: []resultstore.Manifest{}})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if got := rec.Record().CreatedAt; !got.Equal(fake.Now()) {
		t.Fatalf("落盘时间戳必须来自装配时的时钟：%s，期望 %s", got, fake.Now())
	}
}
