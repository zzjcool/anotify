package sourcespec

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// timeAt 解析 RFC3339（用例里的固定时刻）。
func timeAt(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic("bad test time: " + s)
	}
	return t
}

// TestKindsRegistry 验 kind 注册表只有四个内置项（#532 加入 poll），判定走查表。
func TestKindsRegistry(t *testing.T) {
	t.Parallel()
	got := Kinds()
	want := []string{"cron", "webhook", "manual", "poll"}
	if len(got) != len(want) {
		t.Fatalf("Kinds() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Kinds()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// 返回的是拷贝：调用方改了不影响注册表。
	got[0] = "hacked"
	if !IsKind("cron") {
		t.Fatalf("Kinds() 必须返回拷贝")
	}
	if IsKind("github") {
		t.Fatalf("github 不在注册表里（v4 删除该 kind）")
	}
	err := ValidateSpec(Spec{Kind: "github"}, true)
	if !errors.Is(err, ErrInvalidKind) {
		t.Fatalf("未知 kind 应 ErrInvalidKind，得到 %v", err)
	}
}

// TestNormalizeCron 验 cron 归一化：expr 必须解析、tz 默认 Local、丢弃未知字段。
func TestNormalizeCron(t *testing.T) {
	t.Parallel()
	cfg, err := NormalizeConfig(KindCron, json.RawMessage(`{"expr":"0 3 * * *"}`))
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	parsed := ParseConfig(KindCron, cfg)
	if parsed.TZ != "Local" {
		t.Fatalf("tz 默认应为 Local，得到 %q", parsed.TZ)
	}
	// 归一化是幂等的（落库字节稳定）。
	again, err := NormalizeConfig(KindCron, cfg)
	if err != nil {
		t.Fatalf("renormalize: %v", err)
	}
	if string(again) != string(cfg) {
		t.Fatalf("归一化应幂等：%s vs %s", again, cfg)
	}
	// 永不触发的表达式当场拒。
	if _, err := NormalizeConfig(KindCron, json.RawMessage(`{"expr":"61 * * * *"}`)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("非法表达式应 ErrInvalidConfig，得到 %v", err)
	}
	// 缺 expr / 未知时区 / 未知字段都拒。
	for _, raw := range []string{
		`{"tz":"UTC"}`,
		`{"expr":"0 3 * * *","tz":"Mars/Olympus"}`,
		`{"expr":"0 3 * * *","token":"x"}`,
		`{"expr":"0 3 * * *","payload":[]}`,
		`[]`,
	} {
		if _, err := NormalizeConfig(KindCron, json.RawMessage(raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("config %s 应被拒，得到 %v", raw, err)
		}
	}
	// payload / payloadSchema / sample 保留。
	cfg, err = NormalizeConfig(KindCron, json.RawMessage(
		`{"expr":"0 3 * * *","payload":{"a":1},"payloadSchema":{"type":"object"},"sample":{"a":2}}`))
	if err != nil {
		t.Fatalf("normalize with payload: %v", err)
	}
	parsed = ParseConfig(KindCron, cfg)
	if parsed.Payload["a"] == nil || len(parsed.PayloadSchema) == 0 || parsed.Sample["a"] == nil {
		t.Fatalf("三个通用字段应保留：%+v", parsed)
	}
}

// TestNormalizeWebhook 验 webhook：token 空保留（由 store 生成）、payload **真保留**、secret 保留。
//
// payload 曾经是被接受但丢弃的（#513 修掉了）：写进 config 的人以为它生效了，
// 而实际永远不会进投递载荷——静默不生效比拒掉坏得多。
func TestNormalizeWebhook(t *testing.T) {
	t.Parallel()
	cfg, err := NormalizeConfig(KindWebhook, json.RawMessage(
		`{"payload":{"tenant":"acme"},"sample":{"environment":"prod"},"secret":"s3cr3t"}`))
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	parsed := ParseConfig(KindWebhook, cfg)
	if parsed.Token != "" {
		t.Fatalf("空 token 应原样保留（生成是 store 的事）：%q", parsed.Token)
	}
	if parsed.Payload["tenant"] != "acme" {
		t.Fatalf("webhook 的 config.payload 应原样保留：%v", parsed.Payload)
	}
	if parsed.Secret != "s3cr3t" || parsed.Sample["environment"] != "prod" {
		t.Fatalf("secret/sample 应保留：%+v", parsed)
	}
	// 写路径允许空 token；读路径要求已有 token。
	if err := ValidateSpec(Spec{Kind: KindWebhook, Config: cfg}, true); err != nil {
		t.Fatalf("写路径空 token 应允许：%v", err)
	}
	if err := ValidateSpec(Spec{Kind: KindWebhook, Config: cfg}, false); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("读路径空 token 应被拒，得到 %v", err)
	}
	withToken, err := NormalizeConfig(KindWebhook, json.RawMessage(`{"token":"src_x"}`))
	if err != nil {
		t.Fatalf("normalize token: %v", err)
	}
	if err := ValidateSpec(Spec{Kind: KindWebhook, Config: withToken}, false); err != nil {
		t.Fatalf("读路径有 token 应通过：%v", err)
	}
	// cron 专属字段在 webhook 上被拒。
	if _, err := NormalizeConfig(KindWebhook, json.RawMessage(`{"expr":"0 3 * * *"}`)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("webhook 上的 expr 应被拒，得到 %v", err)
	}
}

// TestNormalizeManual 验 manual 只有通用字段。
func TestNormalizeManual(t *testing.T) {
	t.Parallel()
	cfg, err := NormalizeConfig(KindManual, json.RawMessage(`{"payload":{"a":1}}`))
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if string(cfg) != `{"payload":{"a":1}}` {
		t.Fatalf("manual config = %s", cfg)
	}
	if _, err := NormalizeConfig(KindManual, json.RawMessage(`{"token":"x"}`)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("manual 上的 token 应被拒，得到 %v", err)
	}
}

// TestMergeConfigKeepsCredentials 验 PATCH 语义：省略 token/secret 保留已有。
func TestMergeConfigKeepsCredentials(t *testing.T) {
	t.Parallel()
	cur := json.RawMessage(`{"token":"src_old","secret":"s3cr3t","sample":{"a":1}}`)
	patch := json.RawMessage(`{"payloadSchema":{"type":"object"}}`)
	merged, err := MergeConfig(KindWebhook, cur, patch)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	got := ParseConfig(KindWebhook, merged)
	if got.Token != "src_old" || got.Secret != "s3cr3t" {
		t.Fatalf("省略凭证的 PATCH 必须保留：%+v", got)
	}
	if got.Sample != nil {
		t.Fatalf("未提及的普通字段应缺省（省略=清空）：%v", got.Sample)
	}
	// 显式给 token = 轮换。
	rotated, err := MergeConfig(KindWebhook, cur, json.RawMessage(`{"token":"src_new"}`))
	if err != nil {
		t.Fatalf("merge rotate: %v", err)
	}
	if got := ParseConfig(KindWebhook, rotated).Token; got != "src_new" {
		t.Fatalf("显式 token 应替换，得到 %q", got)
	}
	// 非 webhook 的 merge 就是纯归一化。
	merged, err = MergeConfig(KindCron, json.RawMessage(`{"expr":"0 1 * * *"}`), json.RawMessage(`{"expr":"0 2 * * *"}`))
	if err != nil {
		t.Fatalf("merge cron: %v", err)
	}
	if got := ParseConfig(KindCron, merged).Expr; got != "0 2 * * *" {
		t.Fatalf("cron merge 应取 PATCH 值，得到 %q", got)
	}
}

// TestSameConfig 验归一化后比较：缺省 tz 与显式 Local 是同一份配置。
func TestSameConfig(t *testing.T) {
	t.Parallel()
	if !SameConfig(KindCron, json.RawMessage(`{"expr":"0 3 * * *"}`), json.RawMessage(`{"expr":"0 3 * * *","tz":"Local"}`)) {
		t.Fatalf("缺省 tz 与显式 Local 应等价")
	}
	if SameConfig(KindCron, json.RawMessage(`{"expr":"0 3 * * *"}`), json.RawMessage(`{"expr":"0 4 * * *"}`)) {
		t.Fatalf("不同表达式不该等价")
	}
	// token 显式参与比较。
	if SameConfig(KindWebhook, json.RawMessage(`{"token":"a"}`), json.RawMessage(`{"token":"b"}`)) {
		t.Fatalf("不同 token 不该等价")
	}
}

// TestSameTargets 验 targets 比较顺序无关、参数语义相同即可。
func TestSameTargets(t *testing.T) {
	t.Parallel()
	a := []Target{
		{Capability: "analyze", Params: map[string]any{"env": "$(payload.environment)"}},
		{Capability: "notify"},
	}
	b := []Target{
		{Capability: "notify"},
		{Capability: "analyze", Params: map[string]any{"env": "$(payload.environment)"}},
	}
	if !SameTargets(a, b) {
		t.Fatalf("顺序不同但内容相同应等价（扇出顺序不是语义）")
	}
	c := []Target{{Capability: "analyze", Params: map[string]any{"env": "$(payload.other)"}}, {Capability: "notify"}}
	if SameTargets(a, c) {
		t.Fatalf("参数模板不同不该等价")
	}
}

// TestSameTargetsNilAndEmptyParams 钉住「省略 params」与「params: {}」是同一件事（否则
// 同一份 targets 被判成 targets_unapplied，而回执里 declared 与 actual 一模一样）。
func TestSameTargetsNilAndEmptyParams(t *testing.T) {
	t.Parallel()
	none := []Target{{Capability: "hello-node"}}
	empty := []Target{{Capability: "hello-node", Params: map[string]any{}}}
	if !SameTargets(none, empty) {
		t.Fatal("省略 params 与 params: {} 必须等价（否则产生假 targets_unapplied）")
	}
	if !SameTargets(empty, none) {
		t.Fatal("比较必须对称")
	}
	// 真的有参数时仍然是差异。
	withParams := []Target{{Capability: "hello-node", Params: map[string]any{"name": "x"}}}
	if SameTargets(none, withParams) {
		t.Fatal("带参数与不带参数必须不同")
	}
}

// TestValidateParamsTemplate 验模板语法校验（只校形状，不校路径取不取得到）。
func TestValidateParamsTemplate(t *testing.T) {
	t.Parallel()
	ok := []map[string]any{
		{},
		{"env": "$(payload.environment)"},
		{"payload": "$(payload)"},
		{"path": "reports/$(payload.environment)/$(payload.commit.sha).json"},
		{"nested": map[string]any{"items": []any{"$(payload.list.0)"}}},
		{"literal": "$(event.type)"},  // 别的根名 = 字面文本
		{"braces": "{{values.name}}"}, // 包层模板，源参数里就是字面
		{"const": 42},
	}
	for i, params := range ok {
		if err := ValidateParamsTemplate(params); err != nil {
			t.Fatalf("合法模板 #%d %v 被拒：%v", i, params, err)
		}
	}
	bad := []map[string]any{
		{"env": "$(vars.environment)"},
		{"env": "$(params.environment)"},
		{"path": "$(payload.a-b)"},
		{"path": "$(payload..x)"},
		{"path": "$(payload.)"},
		{"path": "$(payload"},
		{"path": "$(payloadx.a)"},
		{"r": "$(decision.reason)"},
	}
	for i, params := range bad {
		if err := ValidateParamsTemplate(params); err == nil {
			t.Fatalf("非法模板 #%d %v 应被拒", i, params)
		}
	}
}

// TestTargetConcurrencyKey 钉住 #807：key 只接受 payload 引用、策略是封闭集合、
// 展开结果按当次载荷求值，引用取不到或展开为空都按缺失处理。
func TestTargetConcurrencyKey(t *testing.T) {
	t.Parallel()
	ok := &TargetConcurrency{Key: "issue-$(payload.issue)"}
	if causes := validateTargetConcurrency(ok, "targets[0].concurrency"); len(causes) != 0 {
		t.Fatalf("合法声明被拒：%+v", causes)
	}
	if ok.EffectivePolicy() != PolicySkip {
		t.Fatalf("省略 policy 必须是 skip，得到 %q", ok.EffectivePolicy())
	}
	key, declared, missing := RenderConcurrencyKey(ok, map[string]any{"issue": 7})
	if !declared || len(missing) != 0 || key != "issue-7" {
		t.Fatalf("展开 = %q declared=%v missing=%v", key, declared, missing)
	}
	if _, _, missing = RenderConcurrencyKey(ok, map[string]any{}); len(missing) != 1 {
		t.Fatalf("引用取不到必须报缺失：%v", missing)
	}
	if _, declared, _ = RenderConcurrencyKey(nil, nil); declared {
		t.Fatal("没声明并发不能报 declared")
	}

	cases := []struct {
		c    *TargetConcurrency
		want string
	}{
		{&TargetConcurrency{Key: ""}, "key"},
		{&TargetConcurrency{Key: "$(vars.ISSUE)"}, "key"},
		{&TargetConcurrency{Key: "$(payload.a-b)"}, "key"},
		{&TargetConcurrency{Key: "k", Policy: "parallel"}, "policy"},
	}
	for _, tc := range cases {
		causes := validateTargetConcurrency(tc.c, "targets[0].concurrency")
		if len(causes) != 1 || !strings.HasSuffix(causes[0].Field, tc.want) {
			t.Fatalf("%+v 应拒在 %s，得到 %+v", tc.c, tc.want, causes)
		}
	}

	a := []Target{{Capability: "fix", Concurrency: &TargetConcurrency{Key: "issue-$(payload.issue)", Policy: PolicyQueue}}}
	b := []Target{{Capability: "fix", Concurrency: &TargetConcurrency{Key: "issue-$(payload.issue)"}}}
	if SameTargets(a, b) {
		t.Fatal("策略不同必须算差异（否则安装比对会漏掉 concurrency 改动）")
	}
	same := []Target{{Capability: "fix", Concurrency: &TargetConcurrency{Key: "issue-$(payload.issue)", Policy: PolicySkip}}}
	if !SameTargets(b, same) {
		t.Fatal("省略 policy 与显式 skip 必须等价")
	}
}

// TestRenderParams 验求值：整值引用保类型、混写拼字符串、取不到进 missing。
func TestRenderParams(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"environment": "prod",
		"number":      json.Number("12"),
		"reviewed":    true,
		"commit":      map[string]any{"sha": "abc123"},
		"list":        []any{"a", "b"},
		"nil":         nil,
	}
	target := Target{Capability: "analyze", Params: map[string]any{
		"env":      "$(payload.environment)",
		"flag":     "$(payload.reviewed)",
		"count":    "$(payload.number)",
		"path":     "reports/$(payload.environment)/$(payload.commit.sha).json",
		"padded":   " $(payload.environment)",
		"whole":    "$(payload)",
		"second":   "$(payload.list.1)",
		"literal":  "$(event.type)",
		"constant": 7,
		"nilly":    "$(payload.nil)",
	}}
	got, missing := RenderParams(target, payload)
	if len(missing) != 0 {
		t.Fatalf("不该有 missing：%v", missing)
	}
	if got["env"] != "prod" {
		t.Fatalf("整值引用应保原类型（string）：%#v", got["env"])
	}
	if got["flag"] != true {
		t.Fatalf("整值引用应保 boolean：%#v", got["flag"])
	}
	if got["count"] != json.Number("12") {
		t.Fatalf("整值引用应保数字原写法：%#v", got["count"])
	}
	if got["path"] != "reports/prod/abc123.json" {
		t.Fatalf("混写应拼字符串：%#v", got["path"])
	}
	if got["padded"] != " prod" {
		t.Fatalf("哪怕只多一个空格也是字符串拼接：%#v", got["padded"])
	}
	if _, ok := got["whole"].(map[string]any); !ok {
		t.Fatalf("$(payload) 应回整个对象：%#v", got["whole"])
	}
	if got["second"] != "b" {
		t.Fatalf("数字段应作为数组下标：%#v", got["second"])
	}
	if got["literal"] != "$(event.type)" {
		t.Fatalf("别的根名应保持字面：%#v", got["literal"])
	}
	if got["constant"] != 7 {
		t.Fatalf("常量原样：%#v", got["constant"])
	}
	if got["nilly"] != nil {
		t.Fatalf("整值引用取到 null 应是 nil：%#v", got["nilly"])
	}

	// 取不到的路径 → 该参数整条进 missing（不静默给空）。
	_, missing = RenderParams(Target{Capability: "x", Params: map[string]any{
		"ok":   "$(payload.environment)",
		"bad":  "$(payload.missing.path)",
		"deep": map[string]any{"x": "$(payload.missing)"},
	}}, payload)
	if len(missing) != 2 || missing[0] != "bad" || missing[1] != "deep" {
		t.Fatalf("missing 应含取不到的参数名（升序）：%v", missing)
	}
}

// TestNextCronTime 验 cron 下次触发计算（含 tz）。
func TestNextCronTime(t *testing.T) {
	t.Parallel()
	cfg := json.RawMessage(`{"expr":"0 3 * * *","tz":"Local"}`)
	next, err := NextCronTime(cfg, timeAt("2026-11-10T04:00:00Z"))
	if err != nil {
		t.Fatalf("next cron: %v", err)
	}
	if next.Hour() != 3 || next.Minute() != 0 {
		t.Fatalf("下次触发应是次日 03:00，得到 %s", next)
	}
	if _, err := NextCronTime(json.RawMessage(`{"expr":"0 3 * * *","tz":"Mars/Olympus"}`), timeAt("2026-11-10T04:00:00Z")); err == nil {
		t.Fatalf("未知时区应报错")
	}
}

func TestNormalizeWebhookMaxBodyBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range webhookBodyLimitTable {
		cfg, err := NormalizeConfig(KindWebhook, json.RawMessage(tc.raw))
		if !tc.ok {
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("%s（%s）应被拒（ErrInvalidConfig），得到 %v", tc.name, tc.raw, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s（%s）应被接受：%v", tc.name, tc.raw, err)
		}
		if got := ParseConfig(KindWebhook, cfg).HookBodyLimit(); got != tc.limit {
			t.Fatalf("%s：maxBodyBytes 往返不一致，得到 %d（config=%s）", tc.name, got, cfg)
		}
	}

	cfg, err := NormalizeConfig(KindWebhook, json.RawMessage(`{"token":"src_x"}`))
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if strings.Contains(string(cfg), "maxBodyBytes") {
		t.Fatalf("未配置时不该落 maxBodyBytes：%s", cfg)
	}
}

var webhookBodyLimitTable = []struct {
	name  string
	raw   string
	ok    bool
	limit int64
}{
	{"缺省", `{"token":"src_x"}`, true, DefaultWebhookMaxBodyBytes},
	{"显式 null", `{"token":"src_x","maxBodyBytes":null}`, true, DefaultWebhookMaxBodyBytes},
	{"64 KiB", `{"token":"src_x","maxBodyBytes":65536}`, true, 65536},
	{"低于下限", `{"token":"src_x","maxBodyBytes":512}`, false, DefaultWebhookMaxBodyBytes},
	{"零值", `{"token":"src_x","maxBodyBytes":0}`, false, DefaultWebhookMaxBodyBytes},
	{"负数", `{"token":"src_x","maxBodyBytes":-1}`, false, DefaultWebhookMaxBodyBytes},
	{"超上限", `{"token":"src_x","maxBodyBytes":` + fmt.Sprint(DefaultWebhookMaxBodyBytes+1) + `}`, false, DefaultWebhookMaxBodyBytes},
	{"不是整数", `{"token":"src_x","maxBodyBytes":"64k"}`, false, DefaultWebhookMaxBodyBytes},
}

func TestParseConfigSameRejections(t *testing.T) {
	t.Parallel()
	for _, tc := range webhookBodyLimitTable {
		raw := json.RawMessage(tc.raw)
		plain := ParseConfig(KindWebhook, raw)
		checked, warnings := ParseConfigChecked(KindWebhook, raw)
		if !reflect.DeepEqual(plain, checked) {
			t.Fatalf("%s：ParseConfigChecked 必须与 ParseConfig 逐字段一致，得到 %#v / %#v", tc.name, plain, checked)
		}
		if got := checked.HookBodyLimit(); got != tc.limit {
			t.Fatalf("%s：生效上限应是 %d，得到 %d", tc.name, tc.limit, got)
		}
		if tc.ok {
			if len(warnings) != 0 {
				t.Fatalf("%s：写侧接受的值不该有 warning，得到 %v", tc.name, warnings)
			}
			continue
		}
		if len(warnings) == 0 {
			t.Fatalf("%s：写侧拒绝（400）的值，读侧必须报 warning（%s）", tc.name, tc.raw)
		}
		if !strings.Contains(warnings[0], "maxBodyBytes") {
			t.Fatalf("%s：warning 要点名那个字段，得到 %q", tc.name, warnings[0])
		}
	}

	for _, raw := range []string{`{"token":"src_x","payloadScheme":{}}`, `{`, `[]`} {
		if _, warnings := ParseConfigChecked(KindWebhook, json.RawMessage(raw)); len(warnings) == 0 {
			t.Fatalf("%s：写侧拒绝的字节，读侧必须有 warning", raw)
		}
	}
	if _, warnings := ParseConfigChecked(KindWebhook, nil); len(warnings) != 0 {
		t.Fatalf("空 config = 缺省，不该有 warning：%v", warnings)
	}
	if _, warnings := ParseConfigChecked("v3-source", json.RawMessage(`{}`)); len(warnings) == 0 {
		t.Fatalf("不认识的 kind 读侧也要有 warning")
	}
}

var readPathCases = []struct {
	name      string
	kind      string
	raw       string
	field     string
	echoed    string
	effective string
	read      func(Config) string
}{
	{"webhook 越界 maxBodyBytes", KindWebhook, `{"token":"src_x","maxBodyBytes":8388608}`, "maxBodyBytes",
		"8388608", fmt.Sprint(DefaultWebhookMaxBodyBytes), func(c Config) string { return fmt.Sprint(c.HookBodyLimit()) }},
	{"poll 超长 timeoutMs", KindPoll, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *","tz":"UTC"},"timeoutMs":999999999}`, "timeoutMs",
		"999999999", "999999999", func(c Config) string { return fmt.Sprint(c.TimeoutMs) }},
	{"poll 超大 maxItems", KindPoll, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *","tz":"UTC"},"maxItems":999999}`, "maxItems",
		"999999", "999999", func(c Config) string { return fmt.Sprint(c.MaxItems) }},
	{"cron 坏表达式", KindCron, `{"expr":"61 * * * *"}`, "expr",
		"61 * * * *", "61 * * * *", func(c Config) string { return c.Expr }},
}

func TestParseConfigCheckedClaimsMatchReadPath(t *testing.T) {
	t.Parallel()
	for _, tc := range readPathCases {
		cfg, warnings := ParseConfigChecked(tc.kind, json.RawMessage(tc.raw))
		if len(warnings) != 1 {
			t.Fatalf("%s：写侧拒绝的 config 读侧必须恰好一条 warning，得到 %v", tc.name, warnings)
		}
		text := warnings[0]
		if !strings.Contains(text, tc.field) {
			t.Fatalf("%s：warning 要点名写侧 400 的那个字段，得到 %q", tc.name, text)
		}
		if got := tc.read(cfg); got != tc.effective {
			t.Fatalf("%s：读路径生效值应是 %s，得到 %s", tc.name, tc.effective, got)
		}
		claim := strings.Contains(text, "已按缺省回落")
		if claim && tc.effective == tc.echoed {
			t.Fatalf("%s：读路径原样保留 %s，warning 不能声称已回落：%q", tc.name, tc.echoed, text)
		}
		if claim && !strings.Contains(text, tc.effective) {
			t.Fatalf("%s：声明回落时要点明生效值 %s，得到 %q", tc.name, tc.effective, text)
		}
		if !reflect.DeepEqual(cfg, ParseConfig(tc.kind, json.RawMessage(tc.raw))) {
			t.Fatalf("%s：ParseConfigChecked 必须与 ParseConfig 逐字段一致", tc.name)
		}
	}
}

func TestParseConfigCheckedFallbackOnlyWhereVerified(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, raw string
	}{
		{"webhook 未知字段", KindWebhook, `{"token":"src_x","maxBodySize":1024}`},
		{"webhook 无关错误带 null maxBodyBytes", KindWebhook, `{"token":"src_x","maxBodyBytes":null,"bogus":1}`},
		{"manual 坏 payload", KindManual, `{"payload":[]}`},
		{"poll 坏 headers", KindPoll, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"},"headers":{"a":1}}`},
	} {
		_, warnings := ParseConfigChecked(tc.kind, json.RawMessage(tc.raw))
		if len(warnings) != 1 {
			t.Fatalf("%s：写侧拒绝必须有 warning，得到 %v", tc.name, warnings)
		}
		if strings.Contains(warnings[0], "已按缺省回落") {
			t.Fatalf("%s：这些字段读路径并不回落缺省，不能这么声明：%q", tc.name, warnings[0])
		}
	}
}

func TestParseConfigCheckedFallbackNeedsWriteSideReason(t *testing.T) {
	t.Parallel()
	cfg, warnings := ParseConfigChecked(KindWebhook, json.RawMessage(`{"token":"src_x","maxBodyBytes":null,"bogus":1}`))
	if len(warnings) != 1 {
		t.Fatalf("写侧拒绝必须有 warning，得到 %v", warnings)
	}
	if strings.Contains(warnings[0], "已按缺省回落") {
		t.Fatalf("写侧 400 的理由没点名 maxBodyBytes，不能声称回落：%q", warnings[0])
	}
	if got := cfg.HookBodyLimit(); got != DefaultWebhookMaxBodyBytes {
		t.Fatalf("maxBodyBytes=null 读路径按缺省，得到 %d", got)
	}
}

func TestParseConfigCheckedReasonHasNoNestedDomainPrefix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, kind, raw string }{
		{"webhook envelope 指针", KindWebhook, `{"token":"src_x","envelope":{"type":{"pointer":"$."}}}`},
		{"poll envelope 指针", KindPoll, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"},"envelope":{"type":{"pointer":"$."}}}`},
	} {
		_, warnings := ParseConfigChecked(tc.kind, json.RawMessage(tc.raw))
		if len(warnings) != 1 {
			t.Fatalf("%s：写侧拒绝必须有 warning，得到 %v", tc.name, warnings)
		}
		if strings.Contains(warnings[0], "invalid source config") {
			t.Fatalf("%s：reason 只该带一次错误域前缀，得到 %q", tc.name, warnings[0])
		}
	}
}

func TestParseConfigTypeMismatchLeavesZero(t *testing.T) {
	cron := ParseConfig(KindCron, json.RawMessage(`{"expr":123,"tz":"UTC"}`))
	if cron.Expr != "" || cron.TZ != "UTC" {
		t.Fatalf("cron 类型不符的 expr 必须留零值且不影响邻字段，得到 %#v", cron)
	}
	webhook := ParseConfig(KindWebhook, json.RawMessage(`{"token":{"a":1},"secret":7}`))
	if webhook.Token != "" || webhook.Secret != "" {
		t.Fatalf("webhook token/secret 类型不符必须留零值，得到 %#v", webhook)
	}
	poll := ParseConfig(KindPoll, json.RawMessage(`{"url":42,"headers":"x","secretAllowedHosts":{},"schedule":"x","timeoutMs":"x","maxItems":[],"allowInsecure":"x"}`))
	if poll.URL != "" || len(poll.Headers) != 0 || len(poll.SecretAllowedHosts) != 0 || poll.Schedule != (PollSchedule{}) || poll.AllowInsecure {
		t.Fatalf("poll 字段类型不符必须留零值，得到 %#v", poll)
	}
	if poll.TimeoutMs != DefaultPollTimeoutMs || poll.MaxItems != DefaultPollMaxItems {
		t.Fatalf("poll 数值字段类型不符必须回落到缺省，得到 %d/%d", poll.TimeoutMs, poll.MaxItems)
	}
}
