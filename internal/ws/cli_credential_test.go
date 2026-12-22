package ws

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
)

func cliCredFeatures() []string {
	return []string{protocol.FeatureCLICredential, protocol.FeatureLeaseReject}
}

func testCLICredFrame(e *env, version int64, secret string) *protocol.CLICredentialFrame {
	return &protocol.CLICredentialFrame{
		Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateActive,
		Version: version, Credential: secret, APIBaseURL: "https://hub.example/base",
		Account: protocol.CLICredentialAccount{
			ID: "sa_" + e.node.ID, Name: "default", NodeID: e.node.ID, NodeName: e.node.Name,
		},
	}
}

func TestCLICredentialPushedOnHelloAndAcked(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	secret := "ansa_initial_secret_9f3a"
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, secret)); err != nil {
		t.Fatalf("离线发布凭证不应失败: %v", err)
	}
	if st, ok := e.hub.CLICredentialStatus(e.node.ID); !ok || st.State != protocol.CLICredentialStateActive ||
		st.Version != 1 || st.Acked || st.PreviousValid {
		t.Fatalf("发布后状态不对: %+v ok=%v", st, ok)
	}

	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn)
	cred, ok := frame.(*protocol.CLICredentialFrame)
	if !ok {
		t.Fatalf("welcome 后应自动收到 cli.credential，得到 %T", frame)
	}
	if cred.Type != protocol.FrameCLICredential || cred.State != protocol.CLICredentialStateActive ||
		cred.Version != 1 || cred.Credential != secret || cred.APIBaseURL != "https://hub.example/base" ||
		cred.Account.Name != "default" || cred.Account.NodeID != e.node.ID || cred.Account.NodeName != e.node.Name ||
		cred.Account.ID == "" {
		t.Fatalf("自动下发的凭证帧字段不对: %+v", cred)
	}
	if err := protocol.ValidateCLICredential(cred); err != nil {
		t.Fatalf("下发帧不满足协议校验: %v", err)
	}

	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked && st.AckedVersion == 1 && st.AckedState == protocol.CLICredentialStateActive
	}) {
		st, _ := e.hub.CLICredentialStatus(e.node.ID)
		t.Fatalf("合法 ack 未落账: %+v", st)
	}
	if strings.Contains(e.logs.String(), secret) {
		t.Fatalf("日志泄露了明文凭证: %s", e.logs.String())
	}
}

func TestCLICredentialFeatureNegotiationAndLateReconnect(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	secret := "ansa_feature_secret_71bc"
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, secret)); err != nil {
		t.Fatalf("发布凭证: %v", err)
	}

	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, []string{protocol.FeatureLeaseReject})
	e.handled(t, conn)
	if st, ok := e.hub.CLICredentialStatus(e.node.ID); !ok || st.Acked {
		t.Fatalf("未声明特性的节点不应 ack 凭证: %+v ok=%v", st, ok)
	}
	if strings.Contains(e.logs.String(), secret) {
		t.Fatalf("日志泄露了明文凭证: %s", e.logs.String())
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("关闭连接: %v", err)
	}
	if !waitFor(t, time.Second, func() bool { return !e.hub.Online(e.node.ID) }) {
		t.Fatal("节点未离线")
	}

	conn2 := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn2)
	cred, ok := frame.(*protocol.CLICredentialFrame)
	if !ok {
		t.Fatalf("声明特性的重连应收到凭证，得到 %T", frame)
	}
	if cred.Version != 1 || cred.Credential != secret {
		t.Fatalf("重连补发帧不对: %+v", cred)
	}
}

func TestCLICredentialRehelloResendsOnlyWhenUnacked(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_rehello_secret_5d2e")); err != nil {
		t.Fatalf("发布凭证: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn)
	if _, ok := frame.(*protocol.CLICredentialFrame); !ok {
		t.Fatalf("首次 hello 应收到凭证，得到 %T", frame)
	}

	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces:       []string{"default"},
		Instances:        []protocol.HelloInstance{{Slot: intPtr(0)}},
		ProtocolFeatures: cliCredFeatures(),
	})
	frame = e.read(t, conn)
	if _, ok := frame.(*protocol.WelcomeFrame); !ok {
		t.Fatalf("rehello 后应先收到 welcome，得到 %T", frame)
	}
	frame = e.read(t, conn)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 {
		t.Fatalf("未 ack 时 rehello 必须重发当前凭证，得到 %T %+v", frame, frame)
	}

	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked
	}) {
		t.Fatal("ack 未落账")
	}

	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces:       []string{"default"},
		Instances:        []protocol.HelloInstance{{Slot: intPtr(0)}},
		ProtocolFeatures: cliCredFeatures(),
	})
	frame = e.read(t, conn)
	if _, ok := frame.(*protocol.WelcomeFrame); !ok {
		t.Fatalf("rehello(welcome) 期望 welcome，得到 %T", frame)
	}
	e.handled(t, conn)
}

func TestCLICredentialRotateWaitsForAckThenRetiresPrevious(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	secret1 := "ansa_rotate_v1_secret_f4b1"
	secret2 := "ansa_rotate_v2_secret_a8d7"
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, secret1)); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 || cred.Credential != secret1 {
		t.Fatalf("期望 v1 凭证，得到 %T %+v", frame, frame)
	}
	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked && st.AckedVersion == 1
	}) {
		t.Fatal("v1 ack 未落账")
	}

	if err := e.hub.RotateCLICredential(ctx, e.node.ID, testCLICredFrame(e, 2, secret2)); err != nil {
		t.Fatalf("轮换 v2: %v", err)
	}
	frame = e.read(t, conn)
	cred, ok := frame.(*protocol.CLICredentialFrame)
	if !ok || cred.Version != 2 || cred.Credential != secret2 || cred.State != protocol.CLICredentialStateActive {
		t.Fatalf("轮换后应收到 v2 凭证，得到 %T %+v", frame, frame)
	}
	st, _ := e.hub.CLICredentialStatus(e.node.ID)
	if st.Version != 2 || st.PreviousVersion != 1 || !st.PreviousValid || st.Acked {
		t.Fatalf("ack 前旧版本必须仍在重叠窗口且新版本未确认: %+v", st)
	}

	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 2, State: protocol.CLICredentialStateActive,
		Accepted: false, Error: protocol.CLICredentialErrPersistFailed,
	})
	e.handled(t, conn)
	st, _ = e.hub.CLICredentialStatus(e.node.ID)
	if st.Acked || !st.PreviousValid || st.PreviousVersion != 1 {
		t.Fatalf("节点拒绝 ack 时不得退休旧版本或标记已确认: %+v", st)
	}

	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	frame = e.read(t, conn)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 2 {
		t.Fatalf("版本不匹配的 ack 必须触发重发当前版本，得到 %T %+v", frame, frame)
	}
	st, _ = e.hub.CLICredentialStatus(e.node.ID)
	if !st.PreviousValid || st.Acked {
		t.Fatalf("不匹配 ack 不得确认或退休: %+v", st)
	}

	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 2, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked && st.AckedVersion == 2 && !st.PreviousValid && st.PreviousVersion == 0
	}) {
		st, _ := e.hub.CLICredentialStatus(e.node.ID)
		t.Fatalf("v2 ack 后旧版本必须退休: %+v", st)
	}
	if logs := e.logs.String(); strings.Contains(logs, secret1) || strings.Contains(logs, secret2) {
		t.Fatalf("日志泄露了明文凭证: %s", logs)
	}
}

func TestCLICredentialRotateWhileOfflineKeepsPreviousUntilReconnectAck(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_offline_v1_secret_2c9e")); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 {
		t.Fatalf("期望 v1，得到 %T", frame)
	}
	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked
	}) {
		t.Fatal("v1 ack 未落账")
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("关闭连接: %v", err)
	}
	if !waitFor(t, time.Second, func() bool { return !e.hub.Online(e.node.ID) }) {
		t.Fatal("节点未在 1s 内离线")
	}

	if err := e.hub.RotateCLICredential(ctx, e.node.ID, testCLICredFrame(e, 2, "ansa_offline_v2_secret_8a11")); err != nil {
		t.Fatalf("离线轮换: %v", err)
	}
	e.advanceClock(24 * 3600)
	st, _ := e.hub.CLICredentialStatus(e.node.ID)
	if st.Version != 2 || st.PreviousVersion != 1 || !st.PreviousValid || st.Acked {
		t.Fatalf("离线轮换后旧版本必须保留到下次 ack，不能因超时锁死: %+v", st)
	}

	conn2 := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame = e.read(t, conn2)
	cred, ok := frame.(*protocol.CLICredentialFrame)
	if !ok || cred.Version != 2 || cred.Credential != "ansa_offline_v2_secret_8a11" {
		t.Fatalf("重连应补发 v2，得到 %T %+v", frame, frame)
	}
	st, _ = e.hub.CLICredentialStatus(e.node.ID)
	if !st.PreviousValid || st.PreviousVersion != 1 {
		t.Fatalf("重连未 ack 前旧版本仍须在重叠窗口: %+v", st)
	}
	e.send(t, conn2, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 2, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked && !st.PreviousValid && st.PreviousVersion == 0
	}) {
		st, _ := e.hub.CLICredentialStatus(e.node.ID)
		t.Fatalf("重连 ack 后旧版本必须退休: %+v", st)
	}
}

func TestCLICredentialRevokeClearsOverlapAndResendsOnReconnect(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	secret := "ansa_revoke_secret_e2d5"
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, secret)); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 {
		t.Fatalf("期望 v1，得到 %T", frame)
	}
	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked
	}) {
		t.Fatal("v1 ack 未落账")
	}
	if err := e.hub.RotateCLICredential(ctx, e.node.ID, testCLICredFrame(e, 2, "ansa_revoke_v2_secret_45f0")); err != nil {
		t.Fatalf("轮换 v2: %v", err)
	}
	frame = e.read(t, conn)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 2 {
		t.Fatalf("期望 v2，得到 %T", frame)
	}
	if err := e.hub.RevokeCLICredential(ctx, e.node.ID, protocol.CLICredentialRevokeDisabled); err != nil {
		t.Fatalf("撤销凭证: %v", err)
	}
	frame = e.read(t, conn)
	revoked, ok := frame.(*protocol.CLICredentialFrame)
	if !ok {
		t.Fatalf("撤销后应收到 cli.credential 撤销帧，得到 %T", frame)
	}
	if revoked.State != protocol.CLICredentialStateRevoked || revoked.Reason != protocol.CLICredentialRevokeDisabled ||
		revoked.Version != 2 || revoked.Credential != "" || revoked.Account.Name != "default" {
		t.Fatalf("撤销帧字段不对: %+v", revoked)
	}
	if err := protocol.ValidateCLICredential(revoked); err != nil {
		t.Fatalf("撤销帧不满足协议: %v", err)
	}
	st, _ := e.hub.CLICredentialStatus(e.node.ID)
	if st.State != protocol.CLICredentialStateRevoked || st.PreviousValid || st.PreviousVersion != 0 || st.Acked {
		t.Fatalf("撤销后旧版本必须立即失效并等待确认: %+v", st)
	}
	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 2, State: protocol.CLICredentialStateRevoked, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked && st.AckedState == protocol.CLICredentialStateRevoked
	}) {
		t.Fatal("撤销 ack 未落账")
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("关闭连接: %v", err)
	}
	if !waitFor(t, time.Second, func() bool { return !e.hub.Online(e.node.ID) }) {
		t.Fatal("节点未离线")
	}

	conn2 := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame = e.read(t, conn2)
	again, ok := frame.(*protocol.CLICredentialFrame)
	if !ok || again.State != protocol.CLICredentialStateRevoked || again.Reason != protocol.CLICredentialRevokeDisabled {
		t.Fatalf("重连后应再次收到撤销帧以清理本地凭证，得到 %T %+v", frame, frame)
	}
	if strings.Contains(e.logs.String(), secret) {
		t.Fatalf("日志泄露了明文凭证: %s", e.logs.String())
	}
}

func TestCLICredentialInvalidTransitionsKeepState(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.hub.RotateCLICredential(ctx, e.node.ID, testCLICredFrame(e, 2, "ansa_missing_secret")); err == nil {
		t.Fatal("没有 active 凭证时轮换必须报错")
	}
	if _, ok := e.hub.CLICredentialStatus(e.node.ID); ok {
		t.Fatal("失败路径不得创建状态")
	}
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_keep_secret")); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_other_secret")); err == nil {
		t.Fatal("同版本不同凭证必须报错")
	}
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 0, "ansa_zero_secret")); err == nil {
		t.Fatal("非法版本必须报错")
	}
	if err := e.hub.RotateCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_same_version")); err == nil {
		t.Fatal("同版本轮换必须报错")
	}
	if err := e.hub.RevokeCLICredential(ctx, e.node.ID, "not_a_reason"); err == nil {
		t.Fatal("未知撤销原因必须报错")
	}
	st, ok := e.hub.CLICredentialStatus(e.node.ID)
	if !ok || st.State != protocol.CLICredentialStateActive || st.Version != 1 || st.Reason != "" || st.Acked {
		t.Fatalf("失败路径改坏了已有状态: %+v ok=%v", st, ok)
	}
	if err := e.hub.RevokeCLICredential(ctx, "node_missing", protocol.CLICredentialRevokeDeleted); err != nil {
		t.Fatalf("未知节点撤销应为 no-op: %v", err)
	}
}

func TestCLICredentialInvalidAckClosesConnection(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_bad_ack_secret")); err != nil {
		t.Fatalf("发布凭证: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn)
	if _, ok := frame.(*protocol.CLICredentialFrame); !ok {
		t.Fatalf("期望凭证帧，得到 %T", frame)
	}
	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 0, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if _, _, err := e.readRaw(t, conn, time.Second); err == nil {
		t.Fatal("非法 ack 必须触发协议违例断连")
	}
	st, _ := e.hub.CLICredentialStatus(e.node.ID)
	if st.Acked {
		t.Fatalf("非法 ack 不得被确认: %+v", st)
	}
}

func TestCLICredentialPublishSameVersionPayloadIdempotent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	secret := "ansa_idem_secret_1a2b"
	frame := testCLICredFrame(e, 1, secret)
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, frame); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, frame); err != nil {
		t.Fatalf("未 ack 时同版本同载荷重复发布不应失败: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	got := e.read(t, conn)
	if cred, ok := got.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 || cred.Credential != secret {
		t.Fatalf("期望 v1 凭证，得到 %T %+v", got, got)
	}
	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked
	}) {
		t.Fatal("v1 ack 未落账")
	}
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, frame); err != nil {
		t.Fatalf("已 ack 后同版本同载荷重复发布不应失败: %v", err)
	}
	e.handled(t, conn)
	st, _ := e.hub.CLICredentialStatus(e.node.ID)
	if !st.Acked || st.Version != 1 || st.PreviousValid || st.PreviousVersion != 0 {
		t.Fatalf("幂等发布改坏了状态: %+v", st)
	}
}

func TestCLICredentialReissueAfterRevokeRequiresHigherVersion(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_reissue_v1_secret")); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	got := e.read(t, conn)
	if cred, ok := got.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 {
		t.Fatalf("期望 v1，得到 %T", got)
	}
	if err := e.hub.RevokeCLICredential(ctx, e.node.ID, protocol.CLICredentialRevokeDisabled); err != nil {
		t.Fatalf("撤销 v1: %v", err)
	}
	got = e.read(t, conn)
	revoked, ok := got.(*protocol.CLICredentialFrame)
	if !ok || revoked.State != protocol.CLICredentialStateRevoked || revoked.Version != 1 {
		t.Fatalf("期望 v1 撤销帧，得到 %T %+v", got, got)
	}
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_reissue_v1_again")); err == nil {
		t.Fatal("撤销后同版本重新签发必须报错")
	}
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 2, "ansa_reissue_v2_secret")); err != nil {
		t.Fatalf("撤销后更高版本重新签发应成功: %v", err)
	}
	got = e.read(t, conn)
	active, ok := got.(*protocol.CLICredentialFrame)
	if !ok || active.State != protocol.CLICredentialStateActive || active.Version != 2 ||
		active.Credential != "ansa_reissue_v2_secret" || active.Reason != "" {
		t.Fatalf("重新签发帧不对: %T %+v", got, got)
	}
	st, _ := e.hub.CLICredentialStatus(e.node.ID)
	if st.State != protocol.CLICredentialStateActive || st.Version != 2 || st.PreviousValid || st.Acked {
		t.Fatalf("重新签发后状态不对: %+v", st)
	}
}

func TestCLICredentialRehelloAddingFeaturePushesCurrent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	secret := "ansa_rehello_feature_secret"
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, secret)); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, []string{protocol.FeatureLeaseReject})
	e.handled(t, conn)
	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces:       []string{"default"},
		Instances:        []protocol.HelloInstance{{Slot: intPtr(0)}},
		ProtocolFeatures: cliCredFeatures(),
	})
	frame := e.read(t, conn)
	if _, ok := frame.(*protocol.WelcomeFrame); !ok {
		t.Fatalf("rehello 后应先收到 welcome，得到 %T", frame)
	}
	frame = e.read(t, conn)
	cred, ok := frame.(*protocol.CLICredentialFrame)
	if !ok || cred.Version != 1 || cred.State != protocol.CLICredentialStateActive || cred.Credential != secret {
		t.Fatalf("rehello 新增 cli.credential 特性后应补发当前凭证，得到 %T %+v", frame, frame)
	}
}

func TestCLICredentialNewSessionRejectionClearsAck(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	secret := "ansa_new_session_reject_secret"
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, secret)); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 {
		t.Fatalf("期望 v1，得到 %T", frame)
	}
	e.send(t, conn, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	if !waitFor(t, time.Second, func() bool {
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		return ok && st.Acked
	}) {
		t.Fatal("v1 ack 未落账")
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("关闭连接: %v", err)
	}
	if !waitFor(t, time.Second, func() bool { return !e.hub.Online(e.node.ID) }) {
		t.Fatal("节点未离线")
	}

	conn2 := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame = e.read(t, conn2)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 || cred.Credential != secret {
		t.Fatalf("重连应重新推送 v1，得到 %T %+v", frame, frame)
	}
	st, _ := e.hub.CLICredentialStatus(e.node.ID)
	if st.Acked {
		t.Fatalf("新会话推送后旧 acked 必须清零: %+v", st)
	}
	e.send(t, conn2, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive,
		Accepted: false, Error: protocol.CLICredentialErrPersistFailed,
	})
	e.handled(t, conn2)
	st, _ = e.hub.CLICredentialStatus(e.node.ID)
	if st.Acked || st.AckedVersion != 0 || st.AckedState != "" {
		t.Fatalf("拒绝 ack 不得保留旧 acked: %+v", st)
	}
	e.send(t, conn2, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces:       []string{"default"},
		Instances:        []protocol.HelloInstance{{Slot: intPtr(0)}},
		ProtocolFeatures: cliCredFeatures(),
	})
	frame = e.read(t, conn2)
	if _, ok := frame.(*protocol.WelcomeFrame); !ok {
		t.Fatalf("rehello 后应先收到 welcome，得到 %T", frame)
	}
	frame = e.read(t, conn2)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 || cred.Credential != secret {
		t.Fatalf("拒绝后同连接 rehello 应补发当前凭证，得到 %T %+v", frame, frame)
	}
}

func TestCLICredentialConcurrentOperationsKeepSendOrder(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, 1, "ansa_concurrent_v1_secret")); err != nil {
		t.Fatalf("发布 v1: %v", err)
	}
	conn := e.dialNodeWithFeatures(t, e.node.Name, e.token, cliCredFeatures())
	frame := e.read(t, conn)
	if cred, ok := frame.(*protocol.CLICredentialFrame); !ok || cred.Version != 1 {
		t.Fatalf("期望 v1，得到 %T", frame)
	}
	ackActive := func(version int64) {
		t.Helper()
		e.send(t, conn, &protocol.CLICredentialAckFrame{
			Type: protocol.FrameCLICredentialAck, Version: version, State: protocol.CLICredentialStateActive, Accepted: true,
		})
		if !waitFor(t, time.Second, func() bool {
			st, ok := e.hub.CLICredentialStatus(e.node.ID)
			return ok && st.Acked && st.AckedVersion == version && st.State == protocol.CLICredentialStateActive
		}) {
			st, _ := e.hub.CLICredentialStatus(e.node.ID)
			t.Fatalf("v%d ack 未落账: %+v", version, st)
		}
	}
	ackActive(1)

	reArm := func() int64 {
		t.Helper()
		st, ok := e.hub.CLICredentialStatus(e.node.ID)
		if !ok {
			t.Fatal("凭证状态缺失")
		}
		next := st.Version + 1
		if err := e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, next, fmt.Sprintf("ansa_concurrent_%d", next))); err != nil {
			t.Fatalf("重新签发 v%d: %v", next, err)
		}
		f := e.read(t, conn)
		cred, ok := f.(*protocol.CLICredentialFrame)
		if !ok || cred.Version != next || cred.State != protocol.CLICredentialStateActive {
			t.Fatalf("重新签发应收到 v%d active，得到 %T %+v", next, f, f)
		}
		ackActive(next)
		return next
	}

	runPair := func(name string, ops ...func(cur int64) error) {
		t.Helper()
		cur := reArm()
		start := make(chan struct{})
		errs := make([]error, len(ops))
		var wg sync.WaitGroup
		for i, op := range ops {
			wg.Add(1)
			go func(i int, op func(cur int64) error) {
				defer wg.Done()
				<-start
				errs[i] = op(cur)
			}(i, op)
		}
		close(start)
		wg.Wait()
		want := 0
		for _, err := range errs {
			if err == nil {
				want++
			}
		}
		if want == 0 {
			t.Fatalf("%s: 并发操作全部失败: %v", name, errs)
		}
		frames := make([]*protocol.CLICredentialFrame, 0, want)
		for i := 0; i < want; i++ {
			f, _, err := e.readRaw(t, conn, 3*time.Second)
			if err != nil {
				t.Fatalf("%s: 读第 %d 帧: %v", name, i+1, err)
			}
			cred, ok := f.(*protocol.CLICredentialFrame)
			if !ok {
				t.Fatalf("%s: 期望 cli.credential，得到 %T", name, f)
			}
			frames = append(frames, cred)
		}
		st, _ := e.hub.CLICredentialStatus(e.node.ID)
		last := frames[len(frames)-1]
		if last.State != st.State || last.Version != st.Version || last.Reason != st.Reason ||
			last.APIBaseURL != st.APIBaseURL || last.Account != st.Account {
			t.Fatalf("%s: 最后一帧与 Hub 状态不一致：frame=%+v status=%+v errs=%v", name, last, st, errs)
		}
		for i := 1; i < len(frames); i++ {
			if frames[i].Version < frames[i-1].Version {
				t.Fatalf("%s: 发送顺序版本倒退：%+v 之后是 %+v", name, frames[i-1], frames[i])
			}
		}
		revoked := map[int64]bool{}
		for _, f := range frames {
			if f.State == protocol.CLICredentialStateRevoked {
				revoked[f.Version] = true
			}
			if f.State == protocol.CLICredentialStateActive && revoked[f.Version] {
				t.Fatalf("%s: 撤销帧之后又发出同版本 active：%+v", name, frames)
			}
		}
	}

	for i := 0; i < 5; i++ {
		runPair("rotate+revoke",
			func(cur int64) error {
				return e.hub.RotateCLICredential(ctx, e.node.ID, testCLICredFrame(e, cur+1, fmt.Sprintf("ansa_rot_%d", cur+1)))
			},
			func(cur int64) error {
				return e.hub.RevokeCLICredential(ctx, e.node.ID, protocol.CLICredentialRevokeDisabled)
			},
		)
		runPair("publish+revoke",
			func(cur int64) error {
				return e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, cur+1, fmt.Sprintf("ansa_pub_%d", cur+1)))
			},
			func(cur int64) error {
				return e.hub.RevokeCLICredential(ctx, e.node.ID, protocol.CLICredentialRevokeDisabled)
			},
		)
		runPair("rotate+publish",
			func(cur int64) error {
				return e.hub.RotateCLICredential(ctx, e.node.ID, testCLICredFrame(e, cur+1, fmt.Sprintf("ansa_rota_%d", cur+1)))
			},
			func(cur int64) error {
				return e.hub.PublishCLICredential(ctx, e.node.ID, testCLICredFrame(e, cur+2, fmt.Sprintf("ansa_puba_%d", cur+2)))
			},
		)
	}
}
