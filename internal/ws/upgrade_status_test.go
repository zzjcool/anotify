package ws

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func (e *env) helloWith(t *testing.T, version, commit, supervisor string) *websocket.Conn {
	t.Helper()
	conn := e.dialRaw(t)
	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces:       []string{"default"},
		Instances:        []protocol.HelloInstance{{Slot: intPtr(0)}},
		AgentVersion:     version,
		AgentCommit:      commit,
		Supervisor:       supervisor,
		ProtocolFeatures: []string{protocol.FeatureLeaseReject},
	})
	if _, ok := e.read(t, conn).(*protocol.WelcomeFrame); !ok {
		t.Fatal("hello 后应收到 welcome")
	}
	if !waitFor(t, time.Second, func() bool { return e.hub.Online(e.node.ID) }) {
		t.Fatal("节点未注册到 hub")
	}
	return conn
}

func upgradeNode(t *testing.T, e *env) *store.Node {
	t.Helper()
	n, err := e.db.GetNode(context.Background(), e.node.ID)
	if err != nil {
		t.Fatalf("读节点: %v", err)
	}
	return n
}

func sendUpgradePhases(t *testing.T, e *env, conn *websocket.Conn, target string, phases ...string) {
	t.Helper()
	for _, phase := range phases {
		e.send(t, conn, &protocol.UpgradeStatusFrame{
			Type: protocol.FrameUpgradeStatus, Phase: phase, TargetVersion: target,
		})
	}
	e.handled(t, conn)
}

func TestUpgradeStatusTimelineAndHelloConfirmation(t *testing.T) {
	e := newEnv(t)
	conn := e.dial(t)
	if err := e.db.UpdateNodeAgentVersion(context.Background(), e.node.ID, "v1.0.0"); err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := e.hub.RequestUpgrade(context.Background(), e.node.ID, "v2.0.0",
		strings.Repeat("c", 64), protocol.NodeBinaryPath); err != nil {
		t.Fatalf("RequestUpgrade: %v", err)
	}
	if _, ok := e.read(t, conn).(*protocol.UpgradeFrame); !ok {
		t.Fatal("应先收到 upgrade 帧")
	}
	phases := []string{"downloaded", "verified", "drained", "replaced", "restarting"}
	sendUpgradePhases(t, e, conn, "v2.0.0", phases...)
	got := upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeSent || got.AgentUpgrade.Phase != "restarting" {
		t.Fatalf("阶段之后 = %+v", got.AgentUpgrade)
	}
	if len(got.AgentUpgrade.Phases) != len(phases) {
		t.Fatalf("时间线 = %+v, want %v", got.AgentUpgrade.Phases, phases)
	}
	if got.AgentVersion != "v1.0.0" {
		t.Fatalf("阶段帧不得改版本列: %q", got.AgentVersion)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	next := e.helloWith(t, "v2.0.0", "new-commit", "systemd")
	got = upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeOK || got.AgentUpgrade.Phase != "reconnected" {
		t.Fatalf("重连之后 = %+v", got.AgentUpgrade)
	}
	if got.AgentVersion != "v2.0.0" || got.AgentCommit != "new-commit" {
		t.Fatalf("版本事实 = (%q, %q)", got.AgentVersion, got.AgentCommit)
	}
	if got.Supervisor != "systemd" {
		t.Fatalf("hello.supervisor 未落库: %q", got.Supervisor)
	}
	if got.AgentUpgrade.Phases[len(got.AgentUpgrade.Phases)-1].Phase != "reconnected" {
		t.Fatalf("时间线缺 reconnected: %+v", got.AgentUpgrade.Phases)
	}
	next.Close(websocket.StatusNormalClosure, "")
}

// TestUpgradeSameVersionHelloAloneDoesNotConfirm 同版本目标（force 重装 / dev 构建）下
// 一次重连 hello 不能把升级标成 ok（#863 review 的 probe：下发时版本 == 目标版本 == 自报版本）。
func TestUpgradeSameVersionHelloAloneDoesNotConfirm(t *testing.T) {
	e := newEnv(t)
	conn := e.dial(t)
	if err := e.db.UpdateNodeAgentVersion(context.Background(), e.node.ID, "dev"); err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := e.hub.RequestUpgrade(context.Background(), e.node.ID, "dev",
		strings.Repeat("f", 64), protocol.NodeBinaryPath); err != nil {
		t.Fatalf("RequestUpgrade: %v", err)
	}
	if _, ok := e.read(t, conn).(*protocol.UpgradeFrame); !ok {
		t.Fatal("应先收到 upgrade 帧")
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	next := e.helloWith(t, "dev", "same", "systemd")
	got := upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeSent || got.AgentUpgrade.Phase != "" {
		t.Fatalf("同版本目标的裸重连不得确认升级: %+v", got.AgentUpgrade)
	}
	for _, phase := range got.AgentUpgrade.Phases {
		if phase.Phase == "reconnected" {
			t.Fatalf("裸重连写进了时间线: %+v", got.AgentUpgrade.Phases)
		}
	}

	e.send(t, next, &protocol.UpgradeStatusFrame{Type: protocol.FrameUpgradeStatus,
		Phase: protocol.UpgradePhaseReplaced, TargetVersion: "dev", FromVersion: "dev"})
	e.handled(t, next)
	e.send(t, next, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces:       []string{"default"},
		Instances:        []protocol.HelloInstance{{Slot: intPtr(0)}},
		AgentVersion:     "dev",
		AgentCommit:      "same",
		ProtocolFeatures: []string{protocol.FeatureLeaseReject},
	})
	if _, ok := e.read(t, next).(*protocol.WelcomeFrame); !ok {
		t.Fatal("同一连接上的 rehello 应收到 welcome")
	}
	got = upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeSent {
		t.Fatalf("同一连接上的 rehello 来自旧进程，不得确认升级: %+v", got.AgentUpgrade)
	}
	_ = next.Close(websocket.StatusNormalClosure, "")
	again := e.helloWith(t, "dev", "same", "systemd")
	defer again.Close(websocket.StatusNormalClosure, "")
	got = upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeOK || got.AgentUpgrade.Phase != "reconnected" {
		t.Fatalf("replaced 之后新会话的重连必须确认: %+v", got.AgentUpgrade)
	}
}

func TestUpgradeStuckThenLateHelloConfirms(t *testing.T) {
	e := newEnv(t)
	conn := e.dial(t)
	if err := e.db.UpdateNodeAgentVersion(context.Background(), e.node.ID, "v1.0.0"); err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := e.hub.RequestUpgrade(context.Background(), e.node.ID, "v2.0.0",
		strings.Repeat("d", 64), protocol.NodeBinaryPath); err != nil {
		t.Fatalf("RequestUpgrade: %v", err)
	}
	if _, ok := e.read(t, conn).(*protocol.UpgradeFrame); !ok {
		t.Fatal("应先收到 upgrade 帧")
	}
	sendUpgradePhases(t, e, conn, "v2.0.0", "replaced", "restarting")
	_ = conn.Close(websocket.StatusNormalClosure, "")

	e.advanceClock(int64((2 * time.Minute).Seconds()))
	if n, err := e.hub.SweepStuckUpgrades(context.Background()); err != nil || n != 1 {
		t.Fatalf("sweep = %d err=%v, want 1", n, err)
	}
	got := upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeStuck || got.AgentUpgrade.Error != protocol.UpgradeErrRestartStuck {
		t.Fatalf("超期未重连 = %+v", got.AgentUpgrade)
	}
	next := e.helloWith(t, "v2.0.0", "late", "none")
	defer next.Close(websocket.StatusNormalClosure, "")
	got = upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeOK {
		t.Fatalf("stuck 之后迟到的 hello 必须翻成 ok: %+v", got.AgentUpgrade)
	}
	if got.AgentUpgrade.Error != "" || got.AgentUpgrade.Message != "" {
		t.Fatalf("翻成 ok 之后必须清掉 stuck 结论: %+v", got.AgentUpgrade)
	}
	if got.AgentVersion != "v2.0.0" {
		t.Fatalf("迟到重连的版本事实 = %q", got.AgentVersion)
	}
	// 上一次 sweep 把 5s 节流窗口占着：不清掉的话这里 0 是「没查库」，证明不了任何事。
	resetUpgradeSweep(e.hub)
	if n, err := e.hub.SweepStuckUpgrades(context.Background()); err != nil || n != 0 {
		t.Fatalf("ok 之后 sweep = %d err=%v", n, err)
	}
	if got := upgradeNode(t, e); got.AgentUpgrade.Status != store.AgentUpgradeOK {
		t.Fatalf("已确认的升级被 sweep 再次判成 %q", got.AgentUpgrade.Status)
	}
}

func resetUpgradeSweep(h *Hub) {
	h.upgradeSweepMu.Lock()
	h.upgradeSweptAt = time.Time{}
	h.upgradeSweepMu.Unlock()
}

func TestUpgradeStuckSweepThrottled(t *testing.T) {
	e := newEnv(t)
	if err := e.db.MarkAgentUpgradeSent(context.Background(), e.node.ID, "v2.0.0", e.clock()-120); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	if ok, err := e.db.RecordAgentUpgradePhase(context.Background(), e.node.ID, "restarting", "v2.0.0", "", e.clock()-120); err != nil || !ok {
		t.Fatalf("record restarting: ok=%v err=%v", ok, err)
	}
	if n, err := e.hub.SweepStuckUpgrades(context.Background()); err != nil || n != 1 {
		t.Fatalf("首次 sweep = %d err=%v, want 1", n, err)
	}
	if err := e.db.MarkAgentUpgradeSent(context.Background(), e.node.ID, "v3.0.0", e.clock()-120); err != nil {
		t.Fatalf("mark sent again: %v", err)
	}
	if ok, err := e.db.RecordAgentUpgradePhase(context.Background(), e.node.ID, "restarting", "v3.0.0", "", e.clock()-120); err != nil || !ok {
		t.Fatalf("record restarting again: ok=%v err=%v", ok, err)
	}
	if n, err := e.hub.SweepStuckUpgrades(context.Background()); err != nil || n != 0 {
		t.Fatalf("5s 节流内的第二次 sweep = %d err=%v, want 0", n, err)
	}
	got := upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeSent {
		t.Fatalf("节流期间不得改状态: %+v", got.AgentUpgrade)
	}
}

func TestUpgradeStatusRejectsUnknownPhase(t *testing.T) {
	e := newEnv(t)
	conn := e.dial(t)
	e.send(t, conn, &protocol.UpgradeStatusFrame{Type: protocol.FrameUpgradeStatus, Phase: "uploaded"})
	if _, _, err := e.readRaw(t, conn, time.Second); err == nil {
		t.Fatal("非法阶段必须断开连接")
	}
}

func TestLegacyUpgradeAckDoesNotClaimReconnected(t *testing.T) {
	e := newEnv(t)
	conn := e.dial(t)
	if err := e.hub.RequestUpgrade(context.Background(), e.node.ID, "v9.0.0",
		strings.Repeat("e", 64), protocol.NodeBinaryPath); err != nil {
		t.Fatalf("RequestUpgrade: %v", err)
	}
	if _, ok := e.read(t, conn).(*protocol.UpgradeFrame); !ok {
		t.Fatal("应先收到 upgrade 帧")
	}
	e.send(t, conn, &protocol.UpgradeAckFrame{Type: protocol.FrameUpgradeAck, OK: true, Version: "v9.0.0", Commit: "legacy"})
	e.handled(t, conn)
	got := upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeSent || got.AgentUpgrade.Phase != "replaced" {
		t.Fatalf("旧 ack 之后 = %+v, want sent/replaced（进程还没换，不能报 ok）", got.AgentUpgrade)
	}
	if got.AgentVersion == "v9.0.0" {
		t.Fatal("旧 ack 不得写版本列：那正是 #863 的谎报")
	}
	for _, phase := range got.AgentUpgrade.Phases {
		if phase.Phase == "reconnected" {
			t.Fatalf("旧节点在重启前发 ack，不能记 reconnected: %+v", got.AgentUpgrade.Phases)
		}
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	next := e.helloWith(t, "v9.0.0", "legacy-restarted", "none")
	defer next.Close(websocket.StatusNormalClosure, "")
	got = upgradeNode(t, e)
	if got.AgentUpgrade.Status != store.AgentUpgradeOK || got.AgentUpgrade.Phase != "reconnected" {
		t.Fatalf("旧节点换版本重连后 = %+v, want ok/reconnected", got.AgentUpgrade)
	}
}

// TestUpgradeStatusFailureLandsPhaseAndMessage 节点上行带 error+message 的失败帧 → failed/phase/error/message。
// 中枢那几行参数顺序写错也编译得过，只能靠落库事实钉住（#863 验收 4）。
func TestUpgradeStatusFailureLandsPhaseAndMessage(t *testing.T) {
	e := newEnv(t)
	conn := e.dial(t)
	if err := e.db.UpdateNodeAgentVersion(context.Background(), e.node.ID, "v1.0.0"); err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := e.hub.RequestUpgrade(context.Background(), e.node.ID, "v2.0.0",
		strings.Repeat("a", 64), protocol.NodeBinaryPath); err != nil {
		t.Fatalf("RequestUpgrade: %v", err)
	}
	if _, ok := e.read(t, conn).(*protocol.UpgradeFrame); !ok {
		t.Fatal("应先收到 upgrade 帧")
	}
	sendUpgradePhases(t, e, conn, "v2.0.0", protocol.UpgradePhaseDownloaded)
	e.send(t, conn, &protocol.UpgradeStatusFrame{
		Type: protocol.FrameUpgradeStatus, Phase: protocol.UpgradePhaseVerified,
		TargetVersion: "v2.0.0", FromVersion: "v1.0.0",
		Error: protocol.UpgradeErrDrainUnconfirmed, Message: "drain timeout: 2 processes",
	})
	e.handled(t, conn)
	defer conn.Close(websocket.StatusNormalClosure, "")

	got := upgradeNode(t, e)
	up := got.AgentUpgrade
	if up.Status != store.AgentUpgradeFailed || up.Phase != protocol.UpgradePhaseVerified {
		t.Fatalf("失败帧之后 = %+v, want failed/verified", up)
	}
	if up.Error != protocol.UpgradeErrDrainUnconfirmed || up.Message != "drain timeout: 2 processes" {
		t.Fatalf("失败原因 = (%q, %q)", up.Error, up.Message)
	}
	if up.TargetVersion != "v2.0.0" || up.FromVersion != "v1.0.0" {
		t.Fatalf("版本 = from %q to %q", up.FromVersion, up.TargetVersion)
	}
	if got.AgentVersion != "v1.0.0" || got.AgentCommit != "" {
		t.Fatalf("失败不得改版本列: (%q, %q)", got.AgentVersion, got.AgentCommit)
	}
	if len(up.Phases) != 1 || up.Phases[0].Phase != protocol.UpgradePhaseDownloaded {
		t.Fatalf("时间线 = %+v（失败阶段只落在 phase，不追加到已完成时间线）", up.Phases)
	}
}

// TestUpgradeStatusFailureIgnoredWithoutInFlight 没有在飞尝试时失败帧不落库、不制造记录（#863 review）。
func TestUpgradeStatusFailureIgnoredWithoutInFlight(t *testing.T) {
	e := newEnv(t)
	conn := e.dial(t)
	e.send(t, conn, &protocol.UpgradeStatusFrame{
		Type: protocol.FrameUpgradeStatus, Phase: protocol.UpgradePhaseDownloaded,
		Error: protocol.UpgradeErrBadSHA, Message: "sha256 不符",
	})
	e.handled(t, conn)
	defer conn.Close(websocket.StatusNormalClosure, "")

	got := upgradeNode(t, e)
	if got.AgentUpgrade.Status != "" || got.AgentUpgrade.Error != "" || got.AgentUpgrade.At != 0 {
		t.Fatalf("无在飞尝试的失败帧造出了记录: %+v", got.AgentUpgrade)
	}
	if got.AgentUpgrade.Phases != nil {
		t.Fatalf("无在飞尝试的失败帧写进了时间线: %+v", got.AgentUpgrade.Phases)
	}
	if !e.hub.Online(e.node.ID) {
		t.Fatal("被忽略的失败帧不得断开节点连接")
	}
}
