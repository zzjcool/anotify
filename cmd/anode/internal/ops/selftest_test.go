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
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
)

func TestUpgradeReportsExecutableVersionNotRequestedVersion(t *testing.T) {
	testSelfCheck(t, "#!/bin/sh\nprintf '%s\\n' '{\"version\":\"actual-v2\",\"commit\":\"actual-commit\"}'\n", true)
}

func TestUpgradeInvalidExecutablePreservesOldBinary(t *testing.T) {
	testSelfCheck(t, "this is not an executable", false)
}

func testSelfCheck(t *testing.T, binary string, valid bool) {
	t.Helper()
	sum := sha256.Sum256([]byte(binary))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer node-token" {
			t.Error("missing Node Bearer")
		}
		_, _ = w.Write([]byte(binary))
	}))
	defer srv.Close()
	target := filepath.Join(t.TempDir(), "anode")
	if err := os.WriteFile(target, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	a, _, _, restarted := testAgent(t, target)
	a.Upgrade.ServerURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	a.Upgrade.NodeToken = "node-token"
	var statuses upgradeStatuses
	a.HandleUpgrade(context.Background(), &protocol.UpgradeFrame{Type: protocol.FrameUpgrade, TargetVersion: "untrusted-requested-version", SHA256: hex.EncodeToString(sum[:])}, func(f any) error {
		statuses = append(statuses, *f.(*protocol.UpgradeStatusFrame))
		return nil
	})
	if len(statuses) == 0 {
		t.Fatal("missing upgrade_status")
	}
	if valid {
		if got := statuses.phases(); len(got) == 0 || got[len(got)-1] != protocol.UpgradePhaseRestarting || !*restarted {
			t.Fatalf("自检通过应走到 restarting: %v restarted=%v", got, *restarted)
		}
		if after, err := os.ReadFile(target); err != nil || string(after) != binary {
			t.Fatalf("自检通过后目标应已是新二进制: %q err=%v", after, err)
		}
	} else {
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "old" || *restarted {
			t.Fatalf("invalid executable replaced target: %q, %v restarted=%v", got, err, *restarted)
		}
		if last := statuses.last(); last == nil || last.Error == "" || last.Phase != protocol.UpgradePhaseVerified {
			t.Fatalf("自检失败应停在 verified: %+v", statuses)
		}
	}
}

// TestUpgradeBudgetCoversSlowLink：8 MB 二进制在 64 KiB/s 链路上要约 2 分钟，整包 30s 必败
// （#600 实测 download_failed）；预算按最低速率推导，且不低于建连上限。
func TestUpgradeBudgetCoversSlowLink(t *testing.T) {
	if b := upgradeBudget(); b < time.Duration(8<<20/protocol.MinArtifactTransferRate)*time.Second {
		t.Fatalf("upgradeBudget = %v，不够 8 MB 在最低速率下传完", b)
	}
	if b := upgradeBudget(); b < UpgradeTimeout {
		t.Fatalf("upgradeBudget = %v，低于建连上限 %v", b, UpgradeTimeout)
	}
}
