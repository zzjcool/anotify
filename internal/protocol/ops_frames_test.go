package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// A1 日志 attempt 补丁的具名回归。
//
// 语义（父 ARTIFACT-HANDOFF §1）：
//   - logs_request.attempt 可选，整数 ≥1；省略 = 该逻辑 task 最近一次有档案的 attempt；
//   - logs_response.attempt 是**实际**读到的 attempt：成功必填，错误/无档案为空；
//   - requestId 仍然只做请求配对，不承担 attempt 选择。

// TestLogsRequestAttemptOmittedMeansLatest 钉「省略」的 wire 形状：键不出现（不是 0）。
func TestLogsRequestAttemptOmittedMeansLatest(t *testing.T) {
	t.Parallel()
	raw, err := Encode(&LogsRequestFrame{Type: FrameLogsRequest, TaskID: "tsk_1", RequestID: "r1"})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := m["attempt"]; ok {
		t.Fatalf("省略 attempt 时不应出现 wire 键：%s", raw)
	}
	decoded, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	req, ok := decoded.(*LogsRequestFrame)
	if !ok {
		t.Fatalf("Decode 返回 %T", decoded)
	}
	if req.Attempt != 0 {
		t.Fatalf("省略 attempt 应解码为 0（= 最新），实际 %d", req.Attempt)
	}
}

// TestLogsRequestAttemptExplicit 钉显式 attempt 的 wire 值与往返。
func TestLogsRequestAttemptExplicit(t *testing.T) {
	t.Parallel()
	raw, err := Encode(&LogsRequestFrame{Type: FrameLogsRequest, TaskID: "tsk_1", RequestID: "r1", Attempt: 3})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !strings.Contains(string(raw), `"attempt":3`) {
		t.Fatalf("显式 attempt 必须是整数键：%s", raw)
	}
	decoded, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got := decoded.(*LogsRequestFrame).Attempt; got != 3 {
		t.Fatalf("attempt 往返丢了：%d", got)
	}
}

// TestLogsResponseAttemptActual 钉「成功回实际 attempt」的形状：错误响应可以没有 attempt。
func TestLogsResponseAttemptActual(t *testing.T) {
	t.Parallel()
	okRaw, err := Encode(&LogsResponseFrame{
		Type: FrameLogsResponse, TaskID: "tsk_1", RequestID: "r1", Attempt: 2,
		Stdout: "o", Stderr: "e", Bytes: 2,
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(okRaw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if string(m["attempt"]) != "2" {
		t.Fatalf("成功响应必须回实际 attempt：%s", okRaw)
	}
	decoded, err := Decode(okRaw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got := decoded.(*LogsResponseFrame).Attempt; got != 2 {
		t.Fatalf("响应 attempt 往返丢了：%d", got)
	}

	errRaw, err := Encode(&LogsResponseFrame{
		Type: FrameLogsResponse, TaskID: "tsk_1", RequestID: "r1", Error: LogsErrNoLocalArchive,
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if strings.Contains(string(errRaw), `"attempt"`) {
		t.Fatalf("无档案的错误响应不能伪造 attempt：%s", errRaw)
	}
}

// TestLogsAttemptDoesNotChangeOtherFrames 确认 A1 补丁只动日志两帧。
func TestLogsAttemptDoesNotChangeOtherFrames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{FrameUpgradeAck, FrameCancelAck, FrameLeaseAck} {
		if strings.Contains(name, "logs") {
			t.Fatalf("测试自身写错了：%s", name)
		}
	}
	if got := len(UpstreamFrames()) + len(DownstreamFrames()); got != 24 {
		t.Fatalf("帧总数必须仍是 24，实际 %d", got)
	}
}

func TestUpgradeStatusValidation(t *testing.T) {
	t.Parallel()
	base := &UpgradeStatusFrame{Type: FrameUpgradeStatus, Phase: UpgradePhaseDownloaded}
	if err := ValidateUpgradeStatus(base); err != nil {
		t.Fatalf("合法阶段被拒: %v", err)
	}
	cases := []struct {
		name  string
		frame *UpgradeStatusFrame
	}{
		{"nil", nil},
		{"wrong type", &UpgradeStatusFrame{Type: FrameUpgradeAck, Phase: UpgradePhaseDownloaded}},
		{"empty phase", &UpgradeStatusFrame{Type: FrameUpgradeStatus}},
		{"unknown phase", &UpgradeStatusFrame{Type: FrameUpgradeStatus, Phase: "uploaded"}},
		{"reconnected", &UpgradeStatusFrame{Type: FrameUpgradeStatus, Phase: UpgradePhaseReconnected}},
		{"unknown error", &UpgradeStatusFrame{Type: FrameUpgradeStatus, Phase: UpgradePhaseDownloaded, Error: "restart_failed"}},
		{"hub derived error", &UpgradeStatusFrame{Type: FrameUpgradeStatus, Phase: UpgradePhaseDownloaded, Error: UpgradeErrRestartStuck}},
		{"message on success", &UpgradeStatusFrame{Type: FrameUpgradeStatus, Phase: UpgradePhaseDownloaded, Message: "done"}},
		{"message too long", &UpgradeStatusFrame{Type: FrameUpgradeStatus, Phase: UpgradePhaseDownloaded,
			Error: UpgradeErrBadSHA, Message: strings.Repeat("x", UpgradeStatusMessageMax+1)}},
	}
	for _, tc := range cases {
		if err := ValidateUpgradeStatus(tc.frame); err == nil {
			t.Errorf("%s: ValidateUpgradeStatus 接受了非法帧 %+v", tc.name, tc.frame)
		}
	}
	if err := ValidateUpgradeStatus(&UpgradeStatusFrame{Type: FrameUpgradeStatus, Phase: UpgradePhaseReplaced,
		Error: UpgradeErrNeedRoot, Message: "需要 root"}); err != nil {
		t.Fatalf("失败阶段带原因被拒: %v", err)
	}
}

func TestClampUpgradeMessageKeepsUTF8AndValidFrame(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("错", 300) // 900 字节，必然超过上限
	got := ClampUpgradeMessage(long)
	if len(got) > UpgradeStatusMessageMax {
		t.Fatalf("截断后 %d 字节，超过上限 %d", len(got), UpgradeStatusMessageMax)
	}
	if !utf8.ValidString(got) {
		t.Fatal("截断必须落在 UTF-8 边界上")
	}
	if len(got) == 0 {
		t.Fatal("截断不能丢掉整条原因")
	}
	if short := "drain 超时"; ClampUpgradeMessage(short) != short {
		t.Fatalf("短消息被改动: %q", ClampUpgradeMessage(short))
	}
	// 截断后的帧必须仍能通过中枢的校验：否则「无害的失败」还是会断开连接。
	if err := ValidateUpgradeStatus(&UpgradeStatusFrame{Type: FrameUpgradeStatus,
		Phase: UpgradePhaseDownloaded, Error: UpgradeErrBadSHA, Message: got}); err != nil {
		t.Fatalf("截断后的帧被判协议违例: %v", err)
	}
}

func TestUpgradePhaseRankAndSupervisorNormalization(t *testing.T) {
	t.Parallel()
	phases := []string{UpgradePhaseDownloaded, UpgradePhaseVerified, UpgradePhaseDrained,
		UpgradePhaseReplaced, UpgradePhaseRestarting, UpgradePhaseReconnected}
	for i, phase := range phases {
		if got := UpgradePhaseRank(phase); got != i {
			t.Errorf("UpgradePhaseRank(%q) = %d, want %d", phase, got, i)
		}
		if !ValidUpgradePhase(phase) {
			t.Errorf("ValidUpgradePhase(%q) = false", phase)
		}
	}
	if UpgradePhaseRank("unknown") != -1 || ValidUpgradePhase("unknown") {
		t.Error("未知阶段必须落在封闭集合之外")
	}
	if !ValidUpgradePhase("") {
		t.Error("空阶段合法（从未尝试）")
	}
	for raw, want := range map[string]string{
		"systemd": SupervisorSystemd, " SystemD ": SupervisorSystemd,
		"none": SupervisorNone, "": "", "kubernetes": "",
	} {
		if got := NormalizeSupervisor(raw); got != want {
			t.Errorf("NormalizeSupervisor(%q) = %q, want %q", raw, got, want)
		}
	}
	for code, want := range map[string]string{
		UpgradeErrNeedRoot: UpgradeErrNeedRoot, UpgradeErrBadSHA: UpgradeErrBadSHA,
		UpgradeErrDownloadFailed: UpgradeErrDownloadFailed, UpgradeErrNotSupported: UpgradeErrNotSupported,
		UpgradeErrDrainUnconfirmed: UpgradeErrDrainUnconfirmed,
		"restart_failed":           "", UpgradeErrRestartStuck: "", "mystery": "",
	} {
		if got := NormalizeUpgradeError(code); got != want {
			t.Errorf("NormalizeUpgradeError(%q) = %q, want %q", code, got, want)
		}
	}
}

// TestLogsRequestAfterSequenceIncrement 钉 #810 review 7 的增量键：省略 = 0（从头），
// 显式值原样往返，负数按非法请求拒绝（不归一化）。
func TestLogsRequestAfterSequenceIncrement(t *testing.T) {
	t.Parallel()
	base := &LogsRequestFrame{Type: FrameLogsRequest, TaskID: "tsk_1", RequestID: "r1", AfterSequence: 0}
	raw, err := Encode(base)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if strings.Contains(string(raw), "afterSequence") {
		t.Fatalf("0 必须省略（0 = 从头）：%s", raw)
	}

	raw, err = Encode(&LogsRequestFrame{Type: FrameLogsRequest, TaskID: "tsk_1", RequestID: "r1", AfterSequence: 42})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	req := decoded.(*LogsRequestFrame)
	if req.AfterSequence != 42 {
		t.Fatalf("afterSequence 往返丢了：%d", req.AfterSequence)
	}
	if err := ValidateLogsRequest(req); err != nil {
		t.Fatalf("合法请求被拒：%v", err)
	}

	negative := &LogsRequestFrame{Type: FrameLogsRequest, TaskID: "tsk_1", RequestID: "r1", AfterSequence: -1}
	if err := ValidateLogsRequest(negative); err == nil {
		t.Fatal("负数 afterSequence 必须拒绝（不归一化成 0）")
	}
}
