package runner

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
)

// startTermIgnoringGroup 起一个忽略 TERM 的组：只有 SIGKILL 能收掉，用来逼出 TERM→KILL 的升级。
func startTermIgnoringGroup(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", `trap "" TERM; while :; do sleep 1; done & sleep 60`)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start term-ignoring group: %v", err)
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
	return pgid
}

// TestTerminateGroupEscalatesToKillAndConfirms：单一入口必须 TERM → 宽限 → KILL → 确认组消失（#927）。
// 组里有忽略 TERM 的成员时只发 TERM 会永远留着它，这正是五份抄写各自漏过的一步。
func TestTerminateGroupEscalatesToKillAndConfirms(t *testing.T) {
	pgid := startTermIgnoringGroup(t)
	if !terminateGroup(pgid, terminatePlan{Grace: 100 * time.Millisecond}) {
		t.Fatal("忽略 TERM 的组必须升级到 SIGKILL 并确认消失")
	}
	if groupAlive(pgid) {
		t.Fatal("terminateGroup 说收掉了，组却还活着：槽位会提前释放（#750）")
	}
}

// TestTerminateGroupUnconfirmedIsNotReaped：Stop 关闭 = 确认不了回收，必须返回 false 并回调，
// 调用方据此保留槽位（#750 的「终态进程组活 10 小时仍占槽」就是从假报回收开始的）。
func TestTerminateGroupUnconfirmedIsNotReaped(t *testing.T) {
	pgid := startTermIgnoringGroup(t)
	stop := make(chan struct{})
	close(stop)
	unreaped := 0
	if terminateGroup(pgid, terminatePlan{Grace: time.Second, Stop: stop, OnUnreaped: func() { unreaped++ }}) {
		t.Fatal("Stop 已关闭时不能声称组已消失")
	}
	if unreaped != 1 {
		t.Fatalf("未确认回收必须回调一次（实际 %d 次）", unreaped)
	}
	// Stop 只截断等待，不截断信号：SIGKILL 照发，组随后消失。
	if !waitGroupGone(pgid, 10*time.Second, 20*time.Millisecond, nil, nil) {
		t.Fatal("Stop 关闭也必须把 SIGKILL 发出去（否则组永久残留）")
	}
}

// TestTerminateGroupPollsGroupDeathOnRealTime：宽限可以吃注入时钟，但「组里还有没有进程」只能
// 真实观察（V4-10：假时钟推进不代表内核事实）。所以假时钟不动时，响应 TERM 的组仍须被确认消失。
func TestTerminateGroupPollsGroupDeathOnRealTime(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	go func() { _, _ = cmd.Process.Wait() }()
	t.Cleanup(func() { signalGroup(pgid, syscall.SIGKILL) })
	fake := clock.NewFake(time.Now())
	if !terminateGroup(pgid, terminatePlan{Grace: time.Minute, Clk: fake}) {
		t.Fatal("响应 TERM 的组必须被真实轮询确认消失，不能等注入时钟推进")
	}
}
