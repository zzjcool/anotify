package runner

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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
	t.Cleanup(func() { signalGroup(pgid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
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

func readUptimeSeconds(t *testing.T) float64 {
	t.Helper()
	raw, err := os.ReadFile("/proc/uptime")
	if err != nil {
		t.Fatalf("读 /proc/uptime: %v", err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		t.Fatalf("/proc/uptime 形状不对：%q", raw)
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		t.Fatalf("解析 /proc/uptime: %v", err)
	}
	return secs
}

// TestStatSampleReadsRealProcStatFields 用真实进程钉住 /proc/<pid>/stat 的字段索引（#797）：
// 伪造 map 的用例守不住解析本身（索引写错时 cpuActivity 会静默变 0）；这里把 /proc 交给两个
// 用途各读一次，再与 /proc/uptime 对时 —— 刚 spawn 的进程「启动后多久」必然 ≈ 开机时长
// （USER_HZ 在 Linux 上固定 100）。
func TestStatSampleReadsRealProcStatFields(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc 采样只在 Linux 上存在")
	}
	cmd := exec.Command("sleep", "30")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { signalGroup(pid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })

	sample, ok := resultstore.ProcStat(pid)
	if !ok {
		t.Fatalf("ProcStat(%d) 读不到 /proc/<pid>/stat", pid)
	}
	start := sample.StartTime
	if sample.PGRP != pid {
		t.Fatalf("进程组号 = %d, want %d（Setpgid 后 leader 自己就是组长）", sample.PGRP, pid)
	}
	if want, ok := resultstore.ProcStartTime(pid); !ok || want != start {
		t.Fatalf("ProcStat 的 starttime = %d，ProcStartTime = %d/%v：同一事实必须同源", start, want, ok)
	}
	uptime := readUptimeSeconds(t)
	if diff := math.Abs(float64(start)/100 - uptime); diff > 10 {
		t.Fatalf("starttime=%d（%.1fs）与开机时长 %.1fs 差 %.1fs：字段索引读错了", start, float64(start)/100, uptime, diff)
	}
}

// TestCPUActivityKeepsCPUOfExitedChildren 用真实进程验证「已退出子进程的 CPU 留在累计量里」（#797）：
// 旧实现按活进程求和，子进程一退总和就下降、被当成新进展；这里先确认真进程的 CPU 被采到，
// 等它退出后总量必须仍 > 0 且不下降。
func TestCPUActivityKeepsCPUOfExitedChildren(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc 采样只在 Linux 上存在")
	}
	cmd := exec.Command("sh", "-c", "i=0; while [ $i -lt 500000 ]; do i=$((i+1)); done")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start busy loop: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { signalGroup(pgid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
	att := &Attempt{}
	att.mu.Lock()
	att.pgid = pgid
	att.mu.Unlock()

	var live int64
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if live = att.cpuActivity(); live > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if live <= 0 {
		t.Fatal("忙等子进程跑了 15s 仍采不到 CPU：/proc 解析或进程组判据坏了")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("等忙等子进程退出: %v", err)
	}
	after := att.cpuActivity()
	if after <= 0 {
		t.Fatal("子进程已退出，它消耗过的 CPU 必须留在累计量里（否则退出会被当成新进展）")
	}
	if after < live {
		t.Fatalf("累计 CPU 必须单调：退出前 %d，退出后 %d", live, after)
	}
	if again := att.cpuActivity(); again < after {
		t.Fatalf("再采样也不许下降：%d → %d", after, again)
	}
}

// TestReclaimGroupKillsAfterTermTakesDownLeader 钉住 #750 收割路径（#797 review）：TERM 之后
// 再核验身份会让「leader 被 TERM 打死、子进程忽略 TERM」的组永久残留（既不 KILL 也没日志）。
// 外层 sh 是 leader（默认处置）；后台 sh 与它拉起的 sleep 显式忽略 TERM，只有 SIGKILL 能收掉。
// leader 要立刻 reap：僵尸仍算在进程组里（kill(-pgid, 0) 成功），生产里它们早被 init 收走。
// 动手前先等「忽略 TERM」的成员装好处置，否则 fork 后立刻 TERM 会打死它（假通过）。
func TestReclaimGroupKillsAfterTermTakesDownLeader(t *testing.T) {
	h := newHarness(t)
	h.r.opts.TermGrace = 300 * time.Millisecond
	cmd := exec.Command("sh", "-c", `sh -c 'trap "" TERM; while :; do sleep 1; done' & sleep 60`)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start orphan group: %v", err)
	}
	pgid := cmd.Process.Pid
	go func() { _, _ = cmd.Process.Wait() }()
	t.Cleanup(func() { signalGroup(pgid, syscall.SIGKILL) })
	deadline := time.Now().Add(5 * time.Second)
	for !groupHasTermIgnoredMember(pgid) {
		if time.Now().After(deadline) {
			t.Fatal("5s 内没等到忽略 SIGTERM 的子进程：用例前置条件没成立")
		}
		time.Sleep(5 * time.Millisecond)
	}
	start, ok := resultstore.ProcStartTime(pgid)
	if !ok {
		t.Fatalf("ProcStartTime(%d) 读不到", pgid)
	}
	rec := resultstore.Record{PGID: pgid, BootID: resultstore.BootID(), LeaderStart: start, Slot: intPtr(0)}
	if !rec.GroupIdentity().Owned() {
		t.Fatal("TERM 前必须能认领自己启动的进程组（否则这条用例测不到收割路径）")
	}
	h.r.reclaimGroup(rec.PGID, rec.GroupIdentity())
	if !waitGroupGone(pgid, 10*time.Second, 20*time.Millisecond, nil, nil) {
		t.Fatal("leader 被 SIGTERM 打死、子进程忽略 TERM 时，回收必须接着 SIGKILL（否则进程组永久残留、槽位永久占用）")
	}
}

func groupHasTermIgnoredMember(pgid int) bool {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		i := bytes.LastIndexByte(raw, ')')
		if i < 0 {
			continue
		}
		fields := strings.Fields(string(raw[i+1:]))
		if len(fields) <= 30 {
			continue
		}
		if pgrp, err := strconv.Atoi(fields[2]); err != nil || pgrp != pgid || pid == pgid {
			continue
		}
		ignored, err := strconv.ParseUint(fields[30], 10, 64)
		if err != nil {
			continue
		}
		if ignored&(1<<(uint(syscall.SIGTERM)-1)) != 0 {
			return true
		}
	}
	return false
}
