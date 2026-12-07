package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
)

func upgradeServer(t *testing.T, binary []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/node/binary" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(binary)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func upgradeAgent(t *testing.T, target string, srv *httptest.Server) (*Agent, *fakeDrainer, *upgradeStatuses, *bool) {
	t.Helper()
	agent, drainer, acked, restarted := testAgent(t, target)
	agent.Upgrade.ServerURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	agent.Upgrade.NodeToken = "node-token"
	agent.Upgrade.HTTP = srv.Client()
	return agent, drainer, acked, restarted
}

func upgradeSend(t *testing.T, agent *Agent, statuses *upgradeStatuses, frame *protocol.UpgradeFrame) {
	t.Helper()
	agent.HandleUpgrade(context.Background(), frame, func(f any) error {
		st := f.(*protocol.UpgradeStatusFrame)
		*statuses = append(*statuses, *st)
		return nil
	})
}

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var upgradableBinary = []byte("#!/bin/sh\nprintf '%s\\n' '{\"version\":\"1.5.0\",\"commit\":\"c2\"}'\n")

func TestUpgradeDrainTimeoutRollsBackServing(t *testing.T) {
	srv := upgradeServer(t, upgradableBinary)
	target := filepath.Join(t.TempDir(), "anode")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent, drainer, acked, restarted := upgradeAgent(t, target, srv)
	drainer.block = true
	agent.Upgrade.DrainTimeout = 20 * time.Millisecond

	upgradeSend(t, agent, acked, &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: "1.5.0", SHA256: shaOf(upgradableBinary),
	})

	if last := acked.last(); last == nil || last.Error != protocol.UpgradeErrDrainUnconfirmed ||
		last.Phase != protocol.UpgradePhaseDrained {
		t.Fatalf("drain 超时必须停在 drained + drain_unconfirmed（与 download_failed 区分）：%+v", *acked)
	}
	if len(drainer.canceled) == 0 {
		t.Fatal("drain 失败后必须撤销 draining，否则节点「假在线真罢工」（#795）")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "old" {
		t.Fatalf("drain 未确认时不能替换旧二进制：%q err=%v", data, err)
	}
	if *restarted {
		t.Fatal("drain 失败不能重启")
	}
}

func TestUpgradeUnreapedSlotsRollsBackServing(t *testing.T) {
	srv := upgradeServer(t, upgradableBinary)
	target := filepath.Join(t.TempDir(), "anode")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent, drainer, acked, restarted := upgradeAgent(t, target, srv)
	drainer.busy = map[string]bool{"still-running": true}

	upgradeSend(t, agent, acked, &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: "1.5.0", SHA256: shaOf(upgradableBinary),
	})

	if last := acked.last(); last == nil || last.Error != protocol.UpgradeErrDrainUnconfirmed ||
		last.Phase != protocol.UpgradePhaseDrained {
		t.Fatalf("未回收槽位时的错误码必须是 drain_unconfirmed：%+v", *acked)
	}
	if len(drainer.canceled) == 0 {
		t.Fatal("未回收槽位放弃替换后必须恢复接单（#795）")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "old" {
		t.Fatalf("有未回收槽位时不能替换旧二进制：%q err=%v", data, err)
	}
	if *restarted {
		t.Fatal("放弃替换不能重启")
	}
}

func TestUpgradeVerifiesBinaryBeforeDrain(t *testing.T) {
	cases := []struct {
		name    string
		body    []byte
		sha     string
		wantErr string
	}{
		{name: "bad-sha", body: upgradableBinary, sha: shaOf([]byte("something-else")), wantErr: protocol.UpgradeErrBadSHA},
		{name: "self-test-fails", body: []byte("not an executable"), wantErr: protocol.UpgradeErrDownloadFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := upgradeServer(t, tc.body)
			target := filepath.Join(t.TempDir(), "anode")
			if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
				t.Fatal(err)
			}
			agent, drainer, acked, restarted := upgradeAgent(t, target, srv)
			sha := tc.sha
			if sha == "" {
				sha = shaOf(tc.body)
			}
			upgradeSend(t, agent, acked, &protocol.UpgradeFrame{
				Type: protocol.FrameUpgrade, TargetVersion: "1.5.0", SHA256: sha,
			})

			last := acked.last()
			wantPhase := protocol.UpgradePhaseDownloaded
			if tc.name == "self-test-fails" {
				wantPhase = protocol.UpgradePhaseVerified
			}
			if last == nil || last.Error != tc.wantErr || last.Phase != wantPhase {
				t.Fatalf("失败阶段 = %+v, want %s + %s", last, wantPhase, tc.wantErr)
			}
			if drainer.called {
				t.Fatal("下载/校验/自检必须在 drain 之前：失败时节点根本不该进入 draining（#795）")
			}
			if data, err := os.ReadFile(target); err != nil || string(data) != "old" {
				t.Fatalf("校验失败不能碰旧二进制：%q err=%v", data, err)
			}
			if *restarted {
				t.Fatal("校验失败不能重启")
			}
		})
	}
}

func TestUpgradeStatusSendFailureStillRestarts(t *testing.T) {
	srv := upgradeServer(t, upgradableBinary)
	target := filepath.Join(t.TempDir(), "anode")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent, _, _, restarted := upgradeAgent(t, target, srv)

	agent.HandleUpgrade(context.Background(), &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: "1.5.0", SHA256: shaOf(upgradableBinary),
	}, func(any) error { return errors.New("hub offline") })

	if data, err := os.ReadFile(target); err != nil || string(data) != string(upgradableBinary) {
		t.Fatalf("替换已成功时目标必须已是新二进制：%q err=%v", data, err)
	}
	if !*restarted {
		t.Fatal("进度帧发不出去不影响重启：成功由新进程的 hello 确认，不是由帧送达确认")
	}
}

func TestUpgradeWithoutRestartHookResumesServing(t *testing.T) {
	srv := upgradeServer(t, upgradableBinary)
	target := filepath.Join(t.TempDir(), "anode")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent, drainer, acked, _ := upgradeAgent(t, target, srv)
	agent.Restart = nil

	upgradeSend(t, agent, acked, &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: "1.5.0", SHA256: shaOf(upgradableBinary),
	})

	if got := (*acked).phases(); len(got) == 0 || got[len(got)-1] != protocol.UpgradePhaseReplaced {
		t.Fatalf("没有重启钩子时时间线停到 replaced（不发 restarting）：%v", got)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != string(upgradableBinary) {
		t.Fatalf("目标必须已被替换：%q err=%v", data, err)
	}
	if len(drainer.canceled) == 0 {
		t.Fatal("缺少重启钩子时也必须恢复接单，否则永久 draining（#795 review）")
	}
}

func TestUpgradeRedirectRefusalDiagnostics(t *testing.T) {
	cases := []struct {
		name string
		next string
		want string
	}{
		{"cross-origin", "http://foreign.invalid/anode", "拒绝跨源重定向"},
		{"same-origin-hops", "/loop", "拒绝同源重定向"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var home *httptest.Server
			home = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := tc.next
				if target == "/loop" {
					target = home.URL + "/loop"
				}
				http.Redirect(w, r, target, http.StatusFound)
			}))
			t.Cleanup(home.Close)
			target := filepath.Join(t.TempDir(), "anode")
			if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
				t.Fatal(err)
			}
			agent, _, statuses, restarted := upgradeAgent(t, target, home)
			upgradeSend(t, agent, statuses, &protocol.UpgradeFrame{
				Type: protocol.FrameUpgrade, URLPath: "/v1/node/binary", SHA256: shaOf(upgradableBinary),
			})
			last := statuses.last()
			if last == nil || last.Phase != protocol.UpgradePhaseDownloaded || last.Error != protocol.UpgradeErrDownloadFailed {
				t.Fatalf("重定向被拒应停在 downloaded + download_failed：%+v", statuses)
			}
			if !strings.Contains(last.Message, tc.want) {
				t.Fatalf("重定向被拒的诊断丢了（期望含 %q）：%q", tc.want, last.Message)
			}
			if *restarted {
				t.Fatal("重定向被拒后不应重启")
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != "old" {
				t.Fatalf("旧二进制被改动：%q err=%v", got, err)
			}
		})
	}
}
