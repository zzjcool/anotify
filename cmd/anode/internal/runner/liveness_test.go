package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
)

func TestLivenessFingerprintSeesWorkDirAndKeepsExitedCPU(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	att := &Attempt{r: h.r, workDir: dir}
	base := att.livenessFingerprint()
	beat := filepath.Join(dir, "heartbeat")
	if err := os.WriteFile(beat, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := att.livenessFingerprint(); got == base {
		t.Fatalf("只写 workDir 也必须改变指纹（否则等外部 IO 的任务被判挂死）：%q", got)
	}
	if got := att.livenessFingerprint(); !strings.Contains(got, "work="+beat) {
		t.Fatalf("指纹必须采样 workDir：%q", got)
	}
	att.mu.Lock()
	att.pgid = 2147483646
	att.mu.Unlock()
	att.cpuSeen = map[string]int64{"4242:77": 5000}
	if got := att.cpuActivity(); got != 500 {
		t.Fatalf("已退出子进程的 CPU 必须留在累计量里（否则退出会被当成进展）：got %d want 500", got)
	}
	att.cpuSeen["9191:88"] = 5000
	if got := att.cpuActivity(); got != 1000 {
		t.Fatalf("多个已退出进程的 CPU 要累加：got %d want 1000", got)
	}
}

func TestRecoverLeavesForeignProcessGroupAlone(t *testing.T) {
	h := newHarness(t)
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: "foreign", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 0, Phase: "failed", Slot: intPtr(0), LeaseID: "lease-foreign", CreatedAt: h.clk.Now(),
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	cmd, err := startSleepGroup(t, 60)
	if err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
	if err := rec.SetPGID(pgid); err != nil {
		t.Fatalf("SetPGID: %v", err)
	}
	patchMetaField(t, rec.Dir(), "bootId", "11111111-2222-3333-4444-555555555555")

	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !groupAlive(pgid) {
		t.Fatal("boot_id 不符 = 上一次开机留下的号，组里跑的不是我们的进程，绝不能 kill(-pgid)")
	}
	if h.r.ActiveTasks()["foreign"] {
		t.Fatal("身份不符的历史执行必须按已回收处理，不占物理槽位")
	}
	unreaped, err := h.results.UnreapedRecords()
	if err != nil {
		t.Fatalf("UnreapedRecords: %v", err)
	}
	for _, got := range unreaped {
		if got.TaskID == "foreign" {
			t.Fatalf("回收事实必须落盘（重启后不再复查）：%+v", got)
		}
	}
	if hasAccept(h.sender.snapshot(), "foreign") {
		t.Fatal("历史回收不该产生 accept")
	}
}

func patchMetaField(t *testing.T, dir, key string, value any) {
	t.Helper()
	target := filepath.Join(dir, resultstore.MetaFileName)
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("读 meta: %v", err)
	}
	fields := map[string]any{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("解 meta: %v", err)
	}
	fields[key] = value
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("编 meta: %v", err)
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		t.Fatalf("写 meta: %v", err)
	}
}
