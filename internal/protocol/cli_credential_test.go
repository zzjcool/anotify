package protocol

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestCLICredentialFrameNamesAndDirections(t *testing.T) {
	if FrameCLICredential != "cli.credential" || FrameCLICredentialAck != "cli.credential.ack" {
		t.Fatalf("帧名漂移：%q / %q", FrameCLICredential, FrameCLICredentialAck)
	}
	if FeatureCLICredential != "cli.credential" {
		t.Fatalf("特性名漂移：%q", FeatureCLICredential)
	}
	if !IsDownstream(FrameCLICredential) || IsUpstream(FrameCLICredential) {
		t.Fatalf("%s 必须是纯下行帧", FrameCLICredential)
	}
	if !IsUpstream(FrameCLICredentialAck) || IsDownstream(FrameCLICredentialAck) {
		t.Fatalf("%s 必须是纯上行帧", FrameCLICredentialAck)
	}
	if !containsString(DownstreamFrames(), FrameCLICredential) || !containsString(UpstreamFrames(), FrameCLICredentialAck) {
		t.Fatal("方向表缺少 cli.credential / cli.credential.ack")
	}
}

func TestCLICredentialDecodeRoundTrip(t *testing.T) {
	active := &CLICredentialFrame{
		Type: FrameCLICredential, State: CLICredentialStateActive, Version: 4,
		Credential: "ansa_token", APIBaseURL: "https://hub.example/base",
		Account: CLICredentialAccount{ID: "sa_1", Name: "default", NodeID: "node_1", NodeName: "node-a"},
	}
	raw, err := Encode(active)
	if err != nil {
		t.Fatalf("Encode active: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("解码键: %v", err)
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"account", "apiBaseUrl", "credential", "state", "type", "version"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("active wire 键 = %v，期望 %v", keys, want)
	}
	var account map[string]json.RawMessage
	if err := json.Unmarshal(obj["account"], &account); err != nil {
		t.Fatalf("account 不是对象: %v", err)
	}
	accountKeys := make([]string, 0, len(account))
	for k := range account {
		accountKeys = append(accountKeys, k)
	}
	sort.Strings(accountKeys)
	if !reflect.DeepEqual(accountKeys, []string{"id", "name", "nodeId", "nodeName"}) {
		t.Fatalf("account 键 = %v", accountKeys)
	}
	decoded, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode active: %v", err)
	}
	got, ok := decoded.(*CLICredentialFrame)
	if !ok {
		t.Fatalf("Decode 返回 %T", decoded)
	}
	if got.State != active.State || got.Version != active.Version || got.Credential != active.Credential ||
		got.APIBaseURL != active.APIBaseURL || got.Account != active.Account {
		t.Fatalf("active 往返丢字段：%+v", got)
	}
	if err := ValidateCLICredential(got); err != nil {
		t.Fatalf("合法 active 帧被拒: %v", err)
	}

	revoked := &CLICredentialFrame{
		Type: FrameCLICredential, State: CLICredentialStateRevoked, Version: 4,
		APIBaseURL: "https://hub.example/base",
		Account:    CLICredentialAccount{ID: "sa_1", Name: "default", NodeID: "node_1", NodeName: "node-a"},
		Reason:     CLICredentialRevokeDisabled,
	}
	rawRevoked, err := Encode(revoked)
	if err != nil {
		t.Fatalf("Encode revoked: %v", err)
	}
	if strings.Contains(string(rawRevoked), `"credential"`) {
		t.Fatalf("撤销帧不得携带 credential 键：%s", rawRevoked)
	}
	if !strings.Contains(string(rawRevoked), `"reason":"disabled"`) {
		t.Fatalf("撤销帧必须带封闭 reason：%s", rawRevoked)
	}
	decRevoked, err := Decode(rawRevoked)
	if err != nil {
		t.Fatalf("Decode revoked: %v", err)
	}
	gotRevoked, ok := decRevoked.(*CLICredentialFrame)
	if !ok || gotRevoked.Credential != "" || gotRevoked.Reason != CLICredentialRevokeDisabled {
		t.Fatalf("撤销帧往返丢失：%+v (%T)", decRevoked, decRevoked)
	}
	if err := ValidateCLICredential(gotRevoked); err != nil {
		t.Fatalf("合法 revoked 帧被拒: %v", err)
	}
}

func TestCLICredentialAckRoundTrip(t *testing.T) {
	ack := &CLICredentialAckFrame{
		Type: FrameCLICredentialAck, Version: 4, State: CLICredentialStateActive,
		Accepted: false, Error: CLICredentialErrPersistFailed,
	}
	raw, err := Encode(ack)
	if err != nil {
		t.Fatalf("Encode ack: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("解码键: %v", err)
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"accepted", "error", "state", "type", "version"}) {
		t.Fatalf("ack wire 键 = %v", keys)
	}
	decoded, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode ack: %v", err)
	}
	got, ok := decoded.(*CLICredentialAckFrame)
	if !ok {
		t.Fatalf("Decode 返回 %T", decoded)
	}
	if *got != *ack {
		t.Fatalf("ack 往返丢字段：%+v", got)
	}
	if err := ValidateCLICredentialAck(got); err != nil {
		t.Fatalf("合法拒绝 ack 被拒: %v", err)
	}
}

func TestCLICredentialValidationRejectsInvalidFrames(t *testing.T) {
	baseAccount := CLICredentialAccount{ID: "sa_1", Name: "default", NodeID: "node_1", NodeName: "node-a"}
	validActive := func() *CLICredentialFrame {
		return &CLICredentialFrame{
			Type: FrameCLICredential, State: CLICredentialStateActive, Version: 1,
			Credential: "ansa_secret", APIBaseURL: "https://hub.example", Account: baseAccount,
		}
	}
	if err := ValidateCLICredential(validActive()); err != nil {
		t.Fatalf("合法 active 被拒: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*CLICredentialFrame)
	}{
		{"wrong type", func(f *CLICredentialFrame) { f.Type = FrameCLICredentialAck }},
		{"zero version", func(f *CLICredentialFrame) { f.Version = 0 }},
		{"unknown state", func(f *CLICredentialFrame) { f.State = "pending" }},
		{"missing credential", func(f *CLICredentialFrame) { f.Credential = "" }},
		{"whitespace credential", func(f *CLICredentialFrame) { f.Credential = " \t" }},
		{"missing base url", func(f *CLICredentialFrame) { f.APIBaseURL = "" }},
		{"active with reason", func(f *CLICredentialFrame) { f.Reason = CLICredentialRevokeDisabled }},
		{"missing account id", func(f *CLICredentialFrame) { f.Account.ID = "" }},
		{"missing account name", func(f *CLICredentialFrame) { f.Account.Name = "" }},
		{"missing node id", func(f *CLICredentialFrame) { f.Account.NodeID = "" }},
		{"missing node name", func(f *CLICredentialFrame) { f.Account.NodeName = "" }},
	}
	for _, tc := range cases {
		f := validActive()
		tc.mutate(f)
		if err := ValidateCLICredential(f); err == nil {
			t.Errorf("%s: 非法帧被接受: %+v", tc.name, f)
		}
	}
	if err := ValidateCLICredential(nil); err == nil {
		t.Error("nil active 帧必须被拒")
	}

	revoked := &CLICredentialFrame{
		Type: FrameCLICredential, State: CLICredentialStateRevoked, Version: 1,
		APIBaseURL: "https://hub.example", Account: baseAccount, Reason: CLICredentialRevokeDeleted,
	}
	if err := ValidateCLICredential(revoked); err != nil {
		t.Fatalf("合法 revoked 被拒: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*CLICredentialFrame)
	}{
		{"revoked with credential", func(f *CLICredentialFrame) { f.Credential = "ansa_secret" }},
		{"revoked empty reason", func(f *CLICredentialFrame) { f.Reason = "" }},
		{"revoked unknown reason", func(f *CLICredentialFrame) { f.Reason = "because" }},
	} {
		f := *revoked
		tc.mutate(&f)
		if err := ValidateCLICredential(&f); err == nil {
			t.Errorf("%s: 非法撤销帧被接受: %+v", tc.name, f)
		}
	}
	for reason, want := range map[string]bool{
		CLICredentialRevokeDisabled: true,
		CLICredentialRevokeDeleted:  true,
		CLICredentialRevokeRotated:  true,
		CLICredentialRevokeRevoked:  true,
		"":                          false,
		"deleted ":                  false,
		"disabled_by_admin":         false,
	} {
		if got := ValidCLICredentialRevokeReason(reason); got != want {
			t.Errorf("ValidCLICredentialRevokeReason(%q) = %v, want %v", reason, got, want)
		}
	}
	for state, want := range map[string]bool{
		CLICredentialStateActive: true, CLICredentialStateRevoked: true,
		"": false, "Active": false, "revoke": false,
	} {
		if got := ValidCLICredentialState(state); got != want {
			t.Errorf("ValidCLICredentialState(%q) = %v, want %v", state, got, want)
		}
	}
}

func TestCLICredentialAckValidationRejectsInvalidFrames(t *testing.T) {
	validAccepted := func() *CLICredentialAckFrame {
		return &CLICredentialAckFrame{
			Type: FrameCLICredentialAck, Version: 2, State: CLICredentialStateActive, Accepted: true,
		}
	}
	if err := ValidateCLICredentialAck(validAccepted()); err != nil {
		t.Fatalf("合法 accepted ack 被拒: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*CLICredentialAckFrame)
	}{
		{"wrong type", func(f *CLICredentialAckFrame) { f.Type = FrameCLICredential }},
		{"zero version", func(f *CLICredentialAckFrame) { f.Version = 0 }},
		{"unknown state", func(f *CLICredentialAckFrame) { f.State = "applied" }},
		{"accepted with error", func(f *CLICredentialAckFrame) { f.Error = CLICredentialErrUnsupported }},
	}
	for _, tc := range cases {
		f := validAccepted()
		tc.mutate(f)
		if err := ValidateCLICredentialAck(f); err == nil {
			t.Errorf("%s: 非法 ack 被接受: %+v", tc.name, f)
		}
	}
	if err := ValidateCLICredentialAck(nil); err == nil {
		t.Error("nil ack 必须被拒")
	}
	for _, code := range []string{CLICredentialErrPersistFailed, CLICredentialErrVersion, CLICredentialErrUnsupported} {
		rejected := &CLICredentialAckFrame{
			Type: FrameCLICredentialAck, Version: 2, State: CLICredentialStateActive,
			Accepted: false, Error: code,
		}
		if err := ValidateCLICredentialAck(rejected); err != nil {
			t.Errorf("合法拒绝码 %q 被拒: %v", code, err)
		}
	}
	for _, bad := range []*CLICredentialAckFrame{
		{Type: FrameCLICredentialAck, Version: 2, State: CLICredentialStateActive, Accepted: false},
		{Type: FrameCLICredentialAck, Version: 2, State: CLICredentialStateActive, Accepted: false, Error: "nope"},
		{Type: FrameCLICredentialAck, Version: 2, State: CLICredentialStateActive, Accepted: false, Error: strings.Repeat("x", CLICredentialErrorMax+1)},
	} {
		if err := ValidateCLICredentialAck(bad); err == nil {
			t.Errorf("非法 ack 被接受: %+v", bad)
		}
	}
}
