package sourcespec

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func pollConfigOf(t *testing.T, raw string) json.RawMessage {
	t.Helper()
	out, err := NormalizeConfig(KindPoll, json.RawMessage(raw))
	if err != nil {
		t.Fatalf("归一化应通过：%v", err)
	}
	return out
}

func TestPollConfigDefaults(t *testing.T) {
	got := pollConfigOf(t, `{"url":"https://example.com/a","schedule":{"expr":"*/5 * * * *"}}`)
	want := `{"url":"https://example.com/a","schedule":{"expr":"*/5 * * * *","tz":"Local"},"timeoutMs":10000,"maxItems":100}`
	if string(got) != want {
		t.Fatalf("归一化字节\n得到 %s\n期望 %s", got, want)
	}
	again, err := NormalizeConfig(KindPoll, got)
	if err != nil || string(again) != string(got) {
		t.Fatalf("归一化必须幂等：%v / %s", err, again)
	}
	cfg := ParseConfig(KindPoll, got)
	if cfg.TimeoutMs != DefaultPollTimeoutMs || cfg.MaxItems != DefaultPollMaxItems {
		t.Fatalf("读侧默认值：%+v", cfg)
	}
	if cfg.URL != "https://example.com/a" || cfg.Schedule.Expr != "*/5 * * * *" {
		t.Fatalf("读侧字段：%+v", cfg)
	}
}

// 写入期 SSRF 判据（#532 验收 6 的前半）：私网/环回/链路本地字面量、localhost、.internal/.local。
func TestPollURLRejectsNonPublicHosts(t *testing.T) {
	bad := []string{
		`{"url":"http://127.0.0.1:9/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://127.1.2.3/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://169.254.169.254/latest/meta-data","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://10.0.0.5/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://172.16.3.4/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://192.168.1.1/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://[::1]/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://[fd00::1]/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://localhost/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://api.internal/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://printer.local/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://user:pass@example.com/x","schedule":{"expr":"* * * * *"}}`,
		`{"url":"ftp://example.com/x","schedule":{"expr":"* * * * *"}}`,
		`{"schedule":{"expr":"* * * * *"}}`,
		`{"url":"https://example.com/x"}`,
		`{"url":"https://example.com/x","schedule":{"expr":"61 * * * *"}}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *","tz":"Mars/Base"}}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"maxItems":501}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"timeoutMs":999}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"headers":{"X-A":"a\nb"}}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"secretRef":{"header":"Authorization"}}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"secretRef":{"name":"gh"}}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"envelop":{"items":"."}}`,
	}
	for _, raw := range bad {
		if _, err := NormalizeConfig(KindPoll, json.RawMessage(raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("应被拒（ErrInvalidConfig）：%s → %v", raw, err)
		}
	}
	// 私网地址必须带字段路径（前端红点定位 / e2e 断言 details.causes[].field）。
	var causes *CausesError
	_, err := NormalizeConfig(KindPoll, json.RawMessage(`{"url":"https://169.254.169.254/latest/meta-data","schedule":{"expr":"* * * * *"}}`))
	if !errors.As(err, &causes) || len(causes.Causes) == 0 || causes.Causes[0].Field != "config.url" {
		t.Fatalf("私网地址应给 config.url 的 cause，得到 %v", err)
	}
}

func TestPollURLAllowInsecure(t *testing.T) {
	ok := []string{
		`{"url":"http://poll.e2e.test/x","allowInsecure":true,"schedule":{"expr":"* * * * *"}}`,
	}
	for _, raw := range ok {
		pollConfigOf(t, raw)
	}
	bad := []string{
		`{"url":"http://localhost:18081/x","allowInsecure":true,"schedule":{"expr":"* * * * *"}}`,
		`{"url":"http://127.0.0.1:18081/x","allowInsecure":true,"schedule":{"expr":"* * * * *"}}`,
		`{"url":"http://example.com/x","allowInsecure":true,"schedule":{"expr":"* * * * *"}}`,
		`{"url":"http://localhost/x","schedule":{"expr":"* * * * *"}}`,
	}
	for _, raw := range bad {
		if _, err := NormalizeConfig(KindPoll, json.RawMessage(raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("应被拒：%s → %v", raw, err)
		}
	}

	t.Run("部署开关只放开 http 回环", func(t *testing.T) {
		SetPollAllowPrivateTargets(true)
		t.Cleanup(func() { SetPollAllowPrivateTargets(false) })
		for _, raw := range []string{
			`{"url":"http://127.0.0.1:18081/x","allowInsecure":true,"schedule":{"expr":"* * * * *"}}`,
			`{"url":"http://localhost:18081/x","allowInsecure":true,"schedule":{"expr":"* * * * *"}}`,
		} {
			pollConfigOf(t, raw)
		}
		for _, raw := range []string{
			`{"url":"https://127.0.0.1/x","schedule":{"expr":"* * * * *"}}`,
			`{"url":"https://169.254.169.254/latest/meta-data","schedule":{"expr":"* * * * *"},"allowInsecure":true}`,
			`{"url":"https://localhost/x","schedule":{"expr":"* * * * *"},"allowInsecure":true}`,
			`{"url":"https://10.0.0.5/x","schedule":{"expr":"* * * * *"}}`,
		} {
			if _, err := NormalizeConfig(KindPoll, json.RawMessage(raw)); !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("https 私网目标必须永远被拒：%s → %v", raw, err)
			}
		}
	})
}

func TestBlockedIPKind_Table(t *testing.T) {
	blocked := []string{
		"0.0.0.0", "0.1.2.3", "10.1.2.3", "100.64.0.1", "100.127.255.254", "127.0.0.1",
		"169.254.169.254", "172.16.3.4", "192.0.0.1", "192.0.2.1", "192.168.1.1",
		"198.18.0.1", "198.19.255.254", "198.51.100.1", "203.0.113.1", "224.0.0.1",
		"240.0.0.1", "255.255.255.255",
		"::", "::1", "fc00::1", "fd00::1", "fe80::1", "ff02::1", "2001:db8::1",
		"64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b:1::7f00:1",
		"2002:7f00:100::", "2002:a9fe:a9fe::",
		"2001:0:4136:e378:8000:63bf:80ff:fffe", "2001:0:4136:e378:8000:63bf:5601:5601",
		"64:ff9b::8.8.8.8", "2002:808:808::",
	}
	for _, text := range blocked {
		t.Run(text, func(t *testing.T) {
			if kind := BlockedIPKind(net.ParseIP(text)); kind == "" {
				t.Fatalf("%s 被判成公网（应拦）", text)
			}
		})
	}
	for _, text := range []string{"8.8.8.8", "93.184.216.34", "2606:4700:4700::1111", "::ffff:8.8.8.8"} {
		t.Run("放行 "+text, func(t *testing.T) {
			if kind := BlockedIPKind(net.ParseIP(text)); kind != "" {
				t.Fatalf("%s 是公网地址，不该拦：%s", text, kind)
			}
		})
	}
}

func TestSecretAllowedHosts(t *testing.T) {
	raw := `{"url":"https://api.github.com/x","schedule":{"expr":"* * * * *"},
		"secretRef":{"name":"gh","header":"Authorization"},
		"secretAllowedHosts":["API.GitHub.com.","api.github.com","10.0.0.5"]}`
	out := pollConfigOf(t, raw)
	if !strings.Contains(string(out), `"secretAllowedHosts":["10.0.0.5","api.github.com"]`) {
		t.Fatalf("白名单必须小写、去尾点、去重、排序：%s", out)
	}
	cfg := ParseConfig(KindPoll, out)
	credential := []string{"api.github.com"}
	if !SecretHostAllowed(credential, cfg.SecretAllowedHosts, "api.github.com") {
		t.Fatal("两边都列出的主机应放行")
	}
	if SecretHostAllowed(credential, cfg.SecretAllowedHosts, "evil.test") {
		t.Fatal("未列出的主机必须拒")
	}
	if SecretHostAllowed(nil, cfg.SecretAllowedHosts, "api.github.com") {
		t.Fatal("凭据没声明 allowedHosts = 一律不许出网（fail closed）")
	}
	if SecretHostAllowed(credential, nil, "api.github.com") {
		t.Fatal("源没收窄到这台主机时也不许发")
	}
	if SecretHostAllowed([]string{"a.com"}, []string{"a.com", "b.com"}, "b.com") {
		t.Fatal("源把白名单写大没有用：交集封顶")
	}
	for _, bad := range []string{
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"secretAllowedHosts":"api.github.com"}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"secretAllowedHosts":["https://api.github.com/x"]}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"secretAllowedHosts":["api.github.com:443"]}`,
		`{"url":"https://example.com/x","schedule":{"expr":"* * * * *"},"secretAllowedHosts":["*.github.com"]}`,
	} {
		if _, err := NormalizeConfig(KindPoll, json.RawMessage(bad)); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("应被拒：%s → %v", bad, err)
		}
	}
}

// TestPollSecretValueShapes 让 config.secret 与 PUT …/secrets 共用同一份值校验（#620）：
// CR/LF 会被 net/http 当成非法头值、超长绕过 /secrets 的上限，两者都必须在写入期拒。
func TestPollSecretValueShapes(t *testing.T) {
	cfg := func(secret string) string {
		raw, err := json.Marshal(map[string]any{
			"url":      "https://example.com/x",
			"schedule": map[string]any{"expr": "* * * * *"},
			"secret":   secret,
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return string(raw)
	}
	for _, bad := range []string{"a\r\nX-Evil: 1", "a\nb", strings.Repeat("x", SecretValueMaxBytes+1)} {
		if _, err := NormalizeConfig(KindPoll, json.RawMessage(cfg(bad))); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("非法凭据值应写入期拒绝：%q → %v", bad[:min(len(bad), 16)], err)
		}
	}
	if _, err := NormalizeConfig(KindPoll, json.RawMessage(cfg(strings.Repeat("x", SecretValueMaxBytes)))); err != nil {
		t.Fatalf("恰好 %d 字节必须放行：%v", SecretValueMaxBytes, err)
	}
}

// TestPollEnvelopeContentHashIsOptIn 钉住 #805 的开关口径：内容哈希去重默认关闭（不静默合并
// 同页相同内容），显式 contentHash:true 才开启；webhook 与 manual 不认这个键。
func TestPollEnvelopeContentHashIsOptIn(t *testing.T) {
	norm := pollConfigOf(t, `{"url":"https://example.com/a","schedule":{"expr":"* * * * *"}}`)
	if cfg := ParseConfig(KindPoll, norm); cfg.Envelope != nil {
		t.Fatalf("未配 envelope 时不该凭空开启去重：%+v", cfg.Envelope)
	}

	norm = pollConfigOf(t, `{"url":"https://example.com/a","schedule":{"expr":"* * * * *"},
		"envelope":{"contentHash":true}}`)
	cfg := ParseConfig(KindPoll, norm)
	if cfg.Envelope == nil || !cfg.Envelope.ContentHash || cfg.Envelope.Items != "." {
		t.Fatalf("contentHash:true 应被保留（items 仍归一成根）：%s → %+v", norm, cfg.Envelope)
	}
	if !contains(string(norm), `"contentHash":true`) {
		t.Fatalf("归一化后应写出 contentHash:true：%s", norm)
	}

	bad := []struct {
		kind string
		raw  string
	}{
		{KindPoll, `{"url":"https://example.com/a","schedule":{"expr":"* * * * *"},"envelope":{"contentHash":false}}`},
		{KindPoll, `{"url":"https://example.com/a","schedule":{"expr":"* * * * *"},"envelope":{"contentHash":"yes"}}`},
		{KindWebhook, `{"envelope":{"contentHash":true}}`},
		{KindPoll, `{"url":"https://example.com/a","schedule":{"expr":"* * * * *"},"envelope":{"contentHash":true,"typo":1}}`},
	}
	for _, tc := range bad {
		if _, err := NormalizeConfig(tc.kind, json.RawMessage(tc.raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s 应被拒（ErrInvalidConfig）：%v", tc.raw, err)
		}
	}
}

func TestPollEnvelopeItemsPointer(t *testing.T) {
	cfg := ParseConfig(KindPoll, pollConfigOf(t, `{"url":"https://example.com/a","schedule":{"expr":"* * * * *"},"envelope":{"items":"$.data","type":{"pointer":"type"}}}`))
	if cfg.Envelope == nil || cfg.Envelope.Items != "data" || cfg.Envelope.Type == nil || cfg.Envelope.Type.Pointer != "type" {
		t.Fatalf("items 指针与三指针应同套方言：%+v", cfg.Envelope)
	}
	// items 缺省 = 根；归一化后显式写出 "."（字节稳定）。
	got := pollConfigOf(t, `{"url":"https://example.com/a","schedule":{"expr":"* * * * *"},"envelope":{"type":{"pointer":"t"}}}`)
	if !json.Valid(got) || !contains(string(got), `"items":"."`) {
		t.Fatalf("items 缺省应归一成根：%s", got)
	}
	// webhook 不认 items（那里的载荷是单条投递）。
	if _, err := NormalizeConfig(KindWebhook, json.RawMessage(`{"envelope":{"items":"."}}`)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("webhook 不认 items：%v", err)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}

func TestLookupItems(t *testing.T) {
	doc := map[string]any{"data": map[string]any{"items": []any{map[string]any{"id": "1"}}}}
	if items, ok := LookupItems(doc, "data.items"); !ok || len(items) != 1 {
		t.Fatalf("data.items：%v %v", items, ok)
	}
	root := []any{map[string]any{"id": "1"}, map[string]any{"id": "2"}}
	if items, ok := LookupItems(root, "."); !ok || len(items) != 2 {
		t.Fatalf("根数组：%v %v", items, ok)
	}
	if _, ok := LookupItems(map[string]any{"data": "x"}, "data"); ok {
		t.Fatal("非数组必须报 false（该轮失败，不是 0 条）")
	}
	if _, ok := LookupItems(doc, "data.missing"); ok {
		t.Fatal("取不到必须报 false")
	}
}

func TestNextPollTimeReusesCron(t *testing.T) {
	cfg := json.RawMessage(`{"url":"https://example.com/a","schedule":{"expr":"*/5 * * * *","tz":"UTC"},"timeoutMs":10000,"maxItems":100}`)
	after := time.Date(2026, 11, 22, 3, 2, 30, 0, time.UTC)
	got, err := NextPollTime(cfg, after)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 11, 22, 3, 5, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
	if _, err := NextPollTime(json.RawMessage(`{"url":"https://example.com/a","timeoutMs":10000,"maxItems":100}`), after); err == nil {
		t.Fatal("没有 schedule.expr 必须报错")
	}
}

func TestNormalizeSecretHostsCap(t *testing.T) {
	hosts := make([]string, 0, pollAllowedHostMax+1)
	for i := 0; i < pollAllowedHostMax; i++ {
		hosts = append(hosts, fmt.Sprintf("h%d.example.com", i))
	}
	got, err := NormalizeSecretHosts(hosts)
	if err != nil || len(got) != pollAllowedHostMax {
		t.Fatalf("上限 %d 项必须放行：len=%d %v", pollAllowedHostMax, len(got), err)
	}
	if _, err := NormalizeSecretHosts(append(hosts, "over.example.com")); err == nil {
		t.Fatalf("超过上限 %d 项必须写入期拒绝", pollAllowedHostMax)
	}
}
