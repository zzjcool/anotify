package store

// node_agent_version_test.go 覆盖节点版本与升级状态（anode.md §升级）：hello 自报版本、
// sent / failed / ok / stuck 与阶段时间线（#863）、以及写入口对未知 id 的 ErrNotFound。

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// agentColumns 是节点升级事实的三列（少一列就意味着某个消费方拿到空值）。
var agentColumns = []string{"agent_version", "agent_commit", "agent_upgrade"}

// TestAgentColumnsInBaseline v4 baseline 自带三列（注册即存在，默认零值）。
func TestAgentColumnsInBaseline(t *testing.T) {
	db := newTestDB(t)
	cols := columnNames(t, db, "nodes")
	for _, col := range agentColumns {
		if !cols[col] {
			t.Fatalf("v4 baseline 缺列 %q", col)
		}
	}
	n := newTestNode(t, db, "baseline-agent")
	got, err := db.GetNode(context.Background(), n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentVersion != "" || got.AgentCommit != "" {
		t.Fatalf("新节点 agent 版本默认值 = (%q, %q), want 空串", got.AgentVersion, got.AgentCommit)
	}
	if !reflect.DeepEqual(got.AgentUpgrade, AgentUpgrade{}) {
		t.Fatalf("新节点 agent_upgrade 默认值 = %+v, want 零值（从未尝试）", got.AgentUpgrade)
	}
}

// TestNodeAgentVersionRoundTrip hello 自报的版本存什么读什么（GetNode + ListNodes）。
func TestNodeAgentVersionRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "roundtrip")

	const version = "1.5.0+3fd5a59"
	if err := db.UpdateNodeAgentVersion(ctx, n.ID, version); err != nil {
		t.Fatalf("update agent version: %v", err)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentVersion != version {
		t.Fatalf("GetNode.AgentVersion = %q, want %q", got.AgentVersion, version)
	}
	if got.AgentCommit != "" {
		t.Fatalf("hello 只该写版本列，agent_commit 被改成 %q", got.AgentCommit)
	}
	nodes, err := db.ListNodes(ctx)
	if err != nil {
		t.Fatalf("list nodes: %v", err)
	}
	var listed *Node
	for _, x := range nodes {
		if x.ID == n.ID {
			listed = x
		}
	}
	if listed == nil || listed.AgentVersion != version {
		t.Fatalf("ListNodes AgentVersion = %v, want %q", listed, version)
	}
	if err := db.UpdateNodeAgentVersion(ctx, n.ID, ""); err != nil {
		t.Fatalf("update agent version to empty: %v", err)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentVersion != "" {
		t.Fatalf("AgentVersion = %q, want 空串（未知）", got.AgentVersion)
	}
}

// TestNodeAgentUpgradeStatusRoundTrip 升级状态机在库里的三种落点（sent / failed / 旧 ack 的 replaced）。
func TestNodeAgentUpgradeStatusRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "upgrade-status")

	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.5.0+aaa", 111); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	want := AgentUpgrade{Status: AgentUpgradeSent, TargetVersion: "1.5.0+aaa", StartedAt: 111, At: 111}
	if !reflect.DeepEqual(got.AgentUpgrade, want) {
		t.Fatalf("sent 状态 = %+v, want %+v", got.AgentUpgrade, want)
	}
	if got.AgentVersion != "" {
		t.Fatalf("sent 之后 AgentVersion = %q, want 空串（节点还没换）", got.AgentVersion)
	}

	if err := db.FailAgentUpgrade(ctx, n.ID, "need_root", 222); err != nil {
		t.Fatalf("fail upgrade: %v", err)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	want = AgentUpgrade{Status: AgentUpgradeFailed, TargetVersion: "1.5.0+aaa", Error: "need_root",
		StartedAt: 111, At: 222}
	if !reflect.DeepEqual(got.AgentUpgrade, want) {
		t.Fatalf("failed 状态 = %+v, want %+v", got.AgentUpgrade, want)
	}
	if got.AgentVersion != "" || got.AgentCommit != "" {
		t.Fatalf("失败的升级改了版本列: version=%q commit=%q（会让控制台谎报成功）",
			got.AgentVersion, got.AgentCommit)
	}

	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.5.0+bbb", 300); err != nil {
		t.Fatalf("mark sent again: %v", err)
	}
	// 旧节点的 upgrade_ack ok=true 只证明二进制替换过（进程还没换）：status 必须留在
	// sent 等 hello 确认，版本列也不能提前写成新版本（#863 review）。
	if marked, err := db.RecordAgentUpgradeReplaced(ctx, n.ID, 333); err != nil || !marked {
		t.Fatalf("record legacy ack: marked=%v err=%v", marked, err)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	want = AgentUpgrade{
		Status: AgentUpgradeSent, Phase: "replaced", TargetVersion: "1.5.0+bbb",
		Phases:    []AgentUpgradePhase{{Phase: "replaced", At: 333}},
		StartedAt: 300, At: 333,
	}
	if !reflect.DeepEqual(got.AgentUpgrade, want) {
		t.Fatalf("旧 ack 之后 = %+v, want %+v", got.AgentUpgrade, want)
	}
	if got.AgentVersion != "" || got.AgentCommit != "" {
		t.Fatalf("旧 ack 之后版本列 = (%q, %q), want 空串（进程可能还在跑旧代码）", got.AgentVersion, got.AgentCommit)
	}
	// 没有在飞尝试时旧 ack 不制造记录（已 failed 的尝试不能被一条迟到 ack 改回 sent）。
	if err := db.FailAgentUpgrade(ctx, n.ID, "bad_sha", 400); err != nil {
		t.Fatalf("fail upgrade: %v", err)
	}
	if marked, err := db.RecordAgentUpgradeReplaced(ctx, n.ID, 500); err != nil || marked {
		t.Fatalf("迟到的旧 ack 改写了已失败的尝试: marked=%v err=%v", marked, err)
	}
}

// TestNodeAgentWritesUnknownNodeRefused 四个写入口对未知节点 id 必须 ErrNotFound，
// 且不能误改任何真实节点（v4 节点是全局对象，收口靠 id 而不是 namespace）。
func TestNodeAgentWritesUnknownNodeRefused(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "scoped")

	calls := map[string]func() error{
		"update version": func() error {
			return db.UpdateNodeAgentVersion(ctx, "nod_missing", "1.5.0+xxx")
		},
		"mark sent": func() error {
			return db.MarkAgentUpgradeSent(ctx, "nod_missing", "1.5.0+xxx", 1)
		},
		"fail": func() error {
			return db.FailAgentUpgrade(ctx, "nod_missing", "need_root", 1)
		},
		"record legacy ack": func() error {
			_, err := db.RecordAgentUpgradeReplaced(ctx, "nod_missing", 1)
			return err
		},
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound（未知节点必须响）", name, err)
		}
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentVersion != "" || got.AgentCommit != "" || !reflect.DeepEqual(got.AgentUpgrade, AgentUpgrade{}) {
		t.Fatalf("未知节点的写泄漏到了真实节点: %+v", got)
	}
}

// TestNodeAgentUpgradeTimelineAndStuck 覆盖 #863 的阶段时间线与「替换成功但进程没换」。
func TestNodeAgentUpgradeTimelineAndStuck(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "upgrade-timeline")
	if err := db.UpdateNodeAgentVersion(ctx, n.ID, "1.4.0"); err != nil {
		t.Fatalf("update agent version: %v", err)
	}
	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.5.0", 100); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	phases := []string{"downloaded", "verified", "drained", "replaced", "restarting"}
	for i, phase := range phases {
		ok, err := db.RecordAgentUpgradePhase(ctx, n.ID, phase, "1.5.0", "1.4.0", int64(101+i))
		if err != nil || !ok {
			t.Fatalf("record phase %s: ok=%v err=%v", phase, ok, err)
		}
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Phase != "restarting" || len(got.AgentUpgrade.Phases) != len(phases) {
		t.Fatalf("时间线 = %+v, want %v", got.AgentUpgrade, phases)
	}
	for i, phase := range phases {
		if got.AgentUpgrade.Phases[i].Phase != phase || got.AgentUpgrade.Phases[i].At != int64(101+i) {
			t.Fatalf("时间线第 %d 项 = %+v, want %s@%d", i, got.AgentUpgrade.Phases[i], phase, 101+i)
		}
	}
	if got.AgentUpgrade.FromVersion != "1.4.0" {
		t.Fatalf("fromVersion = %q, want 1.4.0（下发时的实际版本）", got.AgentUpgrade.FromVersion)
	}
	if ok, err := db.RecordAgentUpgradePhase(ctx, n.ID, "downloaded", "1.5.0", "1.4.0", 120); err != nil || ok {
		t.Fatalf("回退阶段必须被忽略: ok=%v err=%v", ok, err)
	}
	if stuck, err := db.SweepStuckAgentUpgrades(ctx, 130, 60*time.Second); err != nil || len(stuck) != 0 {
		t.Fatalf("宽限期内不该标 stuck: %v err=%v", stuck, err)
	}
	stuck, err := db.SweepStuckAgentUpgrades(ctx, 200, 60*time.Second)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(stuck) != 1 || stuck[0] != n.ID {
		t.Fatalf("stuck = %v, want [%s]", stuck, n.ID)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeStuck || got.AgentUpgrade.Error != "restarting_stuck" {
		t.Fatalf("stuck 状态 = %+v", got.AgentUpgrade)
	}
	// 中枢结论只有短码，句子由控制台按码本地化（中文 message 会让 en/es/ja 整句变中文）。
	if got.AgentUpgrade.Message != "" {
		t.Fatalf("stuck 不该带服务端中文 message: %q", got.AgentUpgrade.Message)
	}
	if got.AgentVersion != "1.4.0" {
		t.Fatalf("stuck 不该改版本列: %q", got.AgentVersion)
	}
	if again, err := db.SweepStuckAgentUpgrades(ctx, 400, 60*time.Second); err != nil || len(again) != 0 {
		t.Fatalf("重复 sweep = %v err=%v, want 空", again, err)
	}

	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.5.0", 500); err != nil {
		t.Fatalf("mark sent again: %v", err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "1.4.0", true, 510); err != nil || ok {
		t.Fatalf("旧版本重连不该确认升级: ok=%v err=%v", ok, err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "1.5.0", true, 520); err != nil || !ok {
		t.Fatalf("新版本重连必须确认升级: ok=%v err=%v", ok, err)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeOK || got.AgentUpgrade.Phase != "reconnected" ||
		len(got.AgentUpgrade.Phases) != 1 || got.AgentUpgrade.FromVersion != "1.4.0" {
		t.Fatalf("reconnected 之后 = %+v", got.AgentUpgrade)
	}
}

// TestNodeSupervisorRoundTrip hello.supervisor 存什么读什么（#863）。
func TestNodeSupervisorRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	seeded := &Node{Name: "supervisor-seed-" + NewUserID(), Tags: []string{}, Supervisor: "systemd"}
	if _, err := db.CreateNode(ctx, seeded); err != nil {
		t.Fatalf("create node with supervisor: %v", err)
	}
	if got, err := db.GetNode(ctx, seeded.ID); err != nil {
		t.Fatalf("get node: %v", err)
	} else if got.Supervisor != "systemd" {
		t.Fatalf("CreateNode 丢了 Supervisor：%q", got.Supervisor)
	}
	n := newTestNode(t, db, "supervisor")
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.Supervisor != "" {
		t.Fatalf("新节点 supervisor = %q, want 空串（未知）", got.Supervisor)
	}
	for _, want := range []string{"none", "systemd", ""} {
		if err := db.RecordNodeSupervisor(ctx, n.ID, want); err != nil {
			t.Fatalf("record supervisor %q: %v", want, err)
		}
		got, err = db.GetNode(ctx, n.ID)
		if err != nil {
			t.Fatalf("get node: %v", err)
		}
		if got.Supervisor != want {
			t.Fatalf("supervisor = %q, want %q", got.Supervisor, want)
		}
	}
	if err := db.RecordNodeSupervisor(ctx, "nod_missing", "none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知节点 err = %v, want ErrNotFound", err)
	}
}

func TestNodeAgentUpgradeReconnectFromStuck(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "stuck-reconnect")
	if err := db.UpdateNodeAgentVersion(ctx, n.ID, "1.4.0"); err != nil {
		t.Fatalf("update agent version: %v", err)
	}
	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.5.0", 100); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	for i, phase := range []string{"replaced", "restarting"} {
		if ok, err := db.RecordAgentUpgradePhase(ctx, n.ID, phase, "1.5.0", "1.4.0", int64(101+i)); err != nil || !ok {
			t.Fatalf("record phase %s: ok=%v err=%v", phase, ok, err)
		}
	}
	if stuck, err := db.SweepStuckAgentUpgrades(ctx, 200, 60*time.Second); err != nil || len(stuck) != 1 {
		t.Fatalf("sweep = %v err=%v, want 1 stuck", stuck, err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "1.5.0", true, 260); err != nil || !ok {
		t.Fatalf("stuck 之后的迟到重连必须确认: ok=%v err=%v", ok, err)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeOK || got.AgentUpgrade.Error != "" || got.AgentUpgrade.Message != "" {
		t.Fatalf("迟到重连之后 = %+v, want ok 且清掉 stuck 结论", got.AgentUpgrade)
	}
	if got.AgentUpgrade.Phase != "reconnected" {
		t.Fatalf("迟到重连之后 = %+v", got.AgentUpgrade)
	}
	// 已确认的升级不能再被判 stuck：sweep 直接查库（没有 hub 的节流），过多久都不改。
	if stuck, err := db.SweepStuckAgentUpgrades(ctx, 600, 60*time.Second); err != nil || len(stuck) != 0 {
		t.Fatalf("ok 之后 sweep = %v err=%v, want 空", stuck, err)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeOK || got.AgentUpgrade.Error != "" {
		t.Fatalf("sweep 改写了已确认的升级: %+v", got.AgentUpgrade)
	}
}

func TestNodeAgentUpgradeCustomTargetVersion(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "custom-target")
	if err := db.UpdateNodeAgentVersion(ctx, n.ID, "1.5.0"); err != nil {
		t.Fatalf("update agent version: %v", err)
	}
	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.6.0", 100); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	for i, phase := range []string{"replaced", "restarting"} {
		if ok, err := db.RecordAgentUpgradePhase(ctx, n.ID, phase, "1.6.0", "1.5.0", int64(101+i)); err != nil || !ok {
			t.Fatalf("record phase %s: ok=%v err=%v", phase, ok, err)
		}
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "1.6.0+abc", true, 260); err != nil || !ok {
		t.Fatalf("产物真实版本与自定义目标版本不同也必须确认: ok=%v err=%v", ok, err)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeOK || got.AgentUpgrade.Phase != "reconnected" {
		t.Fatalf("重连之后 = %+v", got.AgentUpgrade)
	}

	other := newTestNode(t, db, "custom-target-stuck")
	if err := db.UpdateNodeAgentVersion(ctx, other.ID, "1.5.0"); err != nil {
		t.Fatalf("update agent version: %v", err)
	}
	if err := db.MarkAgentUpgradeSent(ctx, other.ID, "1.6.0", 100); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	if ok, err := db.RecordAgentUpgradePhase(ctx, other.ID, "restarting", "1.6.0", "1.5.0", 101); err != nil || !ok {
		t.Fatalf("record restarting: ok=%v err=%v", ok, err)
	}
	if stuck, err := db.SweepStuckAgentUpgrades(ctx, 200, 60*time.Second); err != nil || len(stuck) != 1 || stuck[0] != other.ID {
		t.Fatalf("没换版本的尝试必须仍然判 stuck: %v err=%v", stuck, err)
	}
}

// TestNodeAgentUpgradeSameVersionTargetNeedsReplaced 同版本目标（force 重装、dev/dirty
// 构建）下，一次重连 hello 证明不了「换过」：只有时间线已到 replaced 才认（#863 review）。
func TestNodeAgentUpgradeSameVersionTargetNeedsReplaced(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "same-version-target")
	if err := db.UpdateNodeAgentVersion(ctx, n.ID, "dev"); err != nil {
		t.Fatalf("update agent version: %v", err)
	}
	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "dev", 100); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "dev", true, 110); err != nil || ok {
		t.Fatalf("同版本目标的裸 hello 不该确认升级: ok=%v err=%v", ok, err)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeSent || got.AgentUpgrade.Phase != "" || len(got.AgentUpgrade.Phases) != 0 {
		t.Fatalf("裸 hello 之后 = %+v, want 仍在飞且时间线为空", got.AgentUpgrade)
	}

	if ok, err := db.RecordAgentUpgradePhase(ctx, n.ID, "replaced", "dev", "dev", 120); err != nil || !ok {
		t.Fatalf("record replaced: ok=%v err=%v", ok, err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "dev", false, 125); err != nil || ok {
		t.Fatalf("同一连接上的 rehello 仍是旧进程，不该确认升级: ok=%v err=%v", ok, err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "dev", true, 130); err != nil || !ok {
		t.Fatalf("replaced 之后新会话的重连必须确认: ok=%v err=%v", ok, err)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeOK || got.AgentUpgrade.Phase != "reconnected" {
		t.Fatalf("replaced 之后的重连 = %+v, want ok/reconnected", got.AgentUpgrade)
	}
}

// TestNodeAgentUpgradeFailureNeedsInFlight 失败帧只在有在飞尝试时落库（#863 review）。
func TestNodeAgentUpgradeFailureNeedsInFlight(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "failure-guard")

	if recorded, err := db.FailAgentUpgradePhase(ctx, n.ID, "downloaded", "bad_sha", "sha 不符", 100); err != nil || recorded {
		t.Fatalf("无在飞尝试的失败帧不该落库: recorded=%v err=%v", recorded, err)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if !reflect.DeepEqual(got.AgentUpgrade, AgentUpgrade{}) {
		t.Fatalf("无在飞尝试的失败帧造出了残缺记录: %+v", got.AgentUpgrade)
	}

	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.5.0", 200); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	if recorded, err := db.FailAgentUpgradePhase(ctx, n.ID, "downloaded", "bad_sha", "sha 不符", 210); err != nil || !recorded {
		t.Fatalf("在飞尝试的失败帧必须落库: recorded=%v err=%v", recorded, err)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeFailed || got.AgentUpgrade.Error != "bad_sha" ||
		got.AgentUpgrade.Message != "sha 不符" || got.AgentUpgrade.Phase != "downloaded" ||
		got.AgentUpgrade.TargetVersion != "1.5.0" || got.AgentUpgrade.StartedAt != 200 {
		t.Fatalf("failed 状态 = %+v", got.AgentUpgrade)
	}

	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.6.0", 300); err != nil {
		t.Fatalf("mark sent again: %v", err)
	}
	if ok, err := db.RecordAgentUpgradePhase(ctx, n.ID, "replaced", "1.6.0", "1.5.0", 310); err != nil || !ok {
		t.Fatalf("record replaced: ok=%v err=%v", ok, err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "1.6.0", true, 320); err != nil || !ok {
		t.Fatalf("confirm upgrade: ok=%v err=%v", ok, err)
	}
	if recorded, err := db.FailAgentUpgradePhase(ctx, n.ID, "drained", "drain_unconfirmed", "", 400); err != nil || recorded {
		t.Fatalf("迟到的失败帧改写了已完成的升级: recorded=%v err=%v", recorded, err)
	}
	got, err = db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeOK || got.AgentUpgrade.Error != "" {
		t.Fatalf("失败帧之后 = %+v, want 仍为 ok", got.AgentUpgrade)
	}

	stuck := newTestNode(t, db, "failure-stuck")
	if err := db.MarkAgentUpgradeSent(ctx, stuck.ID, "1.6.0", 500); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	if ok, err := db.RecordAgentUpgradePhase(ctx, stuck.ID, "restarting", "1.6.0", "", 510); err != nil || !ok {
		t.Fatalf("record restarting: ok=%v err=%v", ok, err)
	}
	if marked, err := db.SweepStuckAgentUpgrades(ctx, 600, 60*time.Second); err != nil || len(marked) != 1 || marked[0] != stuck.ID {
		t.Fatalf("sweep = %v err=%v, want [%s]", marked, err, stuck.ID)
	}
	if recorded, err := db.FailAgentUpgradePhase(ctx, stuck.ID, "replaced", "restart_failed", "", 700); err != nil || recorded {
		t.Fatalf("失败帧改写了 stuck 结论: recorded=%v err=%v", recorded, err)
	}
	got, err = db.GetNode(ctx, stuck.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeStuck {
		t.Fatalf("stuck 之后的状态 = %+v, want stuck", got.AgentUpgrade)
	}
}

// TestNodeAgentUpgradeReconnectedWithoutFromVersion 下发时版本未知（FromVersion 空）的真实结局。
func TestNodeAgentUpgradeReconnectedWithoutFromVersion(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "no-from-version")
	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.5.0", 100); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "1.5.0+abc", true, 110); err != nil || ok {
		t.Fatalf("FromVersion 为空时自报版本不同不能证明换过: ok=%v err=%v", ok, err)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "1.5.0", true, 120); err != nil || !ok {
		t.Fatalf("自报版本等于目标版本时必须确认: ok=%v err=%v", ok, err)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeOK || got.AgentUpgrade.FromVersion != "" {
		t.Fatalf("确认之后 = %+v, want ok 且 FromVersion 保持空（不补写 hello 里的新版本）", got.AgentUpgrade)
	}
}

// newTestNode 建一台节点（名字唯一）并返回那一行。
func newTestNode(t *testing.T, db *DB, name string) *Node {
	t.Helper()
	n := &Node{Name: name + "-" + NewUserID(), Tags: []string{}}
	if _, err := db.CreateNode(context.Background(), n); err != nil {
		t.Fatalf("create node: %v", err)
	}
	return n
}

// TestNodeAgentUpgradeLegacyAckSweepsToStuck 旧节点的 ack ok=true 只记 replaced；宽限期过后
// 没有新会话 hello 就必须判成 stuck（#863：替换完进程没换正是要报的那种现场）。
func TestNodeAgentUpgradeLegacyAckSweepsToStuck(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "legacy-ack-stuck")
	if err := db.UpdateNodeAgentVersion(ctx, n.ID, "1.4.0"); err != nil {
		t.Fatalf("update agent version: %v", err)
	}
	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "1.5.0", 100); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	if ok, err := db.MarkAgentUpgradeStuck(ctx, n.ID, 110); err != nil || ok {
		t.Fatalf("还没到 replaced 就判 stuck: ok=%v err=%v", ok, err)
	}
	recorded, err := db.RecordAgentUpgradeReplaced(ctx, n.ID, 120)
	if err != nil || !recorded {
		t.Fatalf("record replaced: recorded=%v err=%v", recorded, err)
	}
	if stuck, err := db.SweepStuckAgentUpgrades(ctx, 150, 60*time.Second); err != nil || len(stuck) != 0 {
		t.Fatalf("宽限期内不该标 stuck: %v err=%v", stuck, err)
	}
	stuck, err := db.SweepStuckAgentUpgrades(ctx, 200, 60*time.Second)
	if err != nil || len(stuck) != 1 || stuck[0] != n.ID {
		t.Fatalf("旧 ack 后超期未重连的 sweep = %v err=%v, want [%s]", stuck, err, n.ID)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeStuck || got.AgentUpgrade.Error != "restarting_stuck" {
		t.Fatalf("stuck 状态 = %+v", got.AgentUpgrade)
	}
	if got.AgentUpgrade.Phase != "replaced" {
		t.Fatalf("stuck 停在 %q, want replaced（节点没报过 restarting）", got.AgentUpgrade.Phase)
	}
	if got.AgentVersion != "1.4.0" {
		t.Fatalf("旧 ack 不得改版本列: %q", got.AgentVersion)
	}
	if ok, err := db.RecordAgentUpgradeReconnected(ctx, n.ID, "1.5.0", true, 260); err != nil || !ok {
		t.Fatalf("stuck 之后迟到的 hello 必须翻成 ok: ok=%v err=%v", ok, err)
	}
}

// TestNodeAgentUpgradeSameVersionTargetSweepsToStuck 同版本目标（force 重装 / dev / *-dirty）
// 下版本列恒等于目标，不能拿它当「已经换过」的证据：replaced 之后没有新会话 hello 就是 stuck（#863 review）。
func TestNodeAgentUpgradeSameVersionTargetSweepsToStuck(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n := newTestNode(t, db, "same-version-stuck")
	if err := db.UpdateNodeAgentVersion(ctx, n.ID, "dev"); err != nil {
		t.Fatalf("update agent version: %v", err)
	}
	if err := db.MarkAgentUpgradeSent(ctx, n.ID, "dev", 100); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	if ok, err := db.RecordAgentUpgradePhase(ctx, n.ID, "replaced", "dev", "dev", 120); err != nil || !ok {
		t.Fatalf("record replaced: ok=%v err=%v", ok, err)
	}
	if stuck, err := db.SweepStuckAgentUpgrades(ctx, 150, 60*time.Second); err != nil || len(stuck) != 0 {
		t.Fatalf("宽限期内不该标 stuck: %v err=%v", stuck, err)
	}
	stuck, err := db.SweepStuckAgentUpgrades(ctx, 200, 60*time.Second)
	if err != nil || len(stuck) != 1 || stuck[0] != n.ID {
		t.Fatalf("同版本目标超期未重连 = %v err=%v, want [%s]", stuck, err, n.ID)
	}
	got, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.AgentUpgrade.Status != AgentUpgradeStuck || got.AgentUpgrade.Error != "restarting_stuck" {
		t.Fatalf("同版本目标的 stuck 状态 = %+v", got.AgentUpgrade)
	}
	if ok, err := db.MarkAgentUpgradeStuck(ctx, n.ID, 210); err != nil || ok {
		t.Fatalf("已经 stuck 的尝试不该被再标一次: ok=%v err=%v", ok, err)
	}
}
