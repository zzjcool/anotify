package sourcespec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zzjcool/anotify/internal/schema"
)

// knownFields 是各 kind 认得的 config 字段（source.md §3）。
//
// 未知字段一律拒：拼错的键（`payloadScheme`）静默保留只会让人以为契约生效了。
var knownFields = map[string]map[string]bool{
	KindCron:    {"expr": true, "tz": true, "payload": true, "payloadSchema": true, "sample": true},
	KindWebhook: {"token": true, "secret": true, "payload": true, "payloadSchema": true, "sample": true, "envelope": true, "signature": true, "maxBodyBytes": true},
	KindManual:  {"payload": true, "payloadSchema": true, "sample": true},
	KindPoll: {
		"url": true, "headers": true, "secretRef": true, "secret": true, "schedule": true,
		"timeoutMs": true, "maxItems": true, "allowInsecure": true, "envelope": true,
		"secretAllowedHosts": true,
		"payload":            true, "payloadSchema": true, "sample": true,
	},
}

// cronConfig 是归一化后的 kind=cron 配置形状（字段顺序即输出顺序）。
type cronConfig struct {
	Expr          string          `json:"expr"`
	TZ            string          `json:"tz"`
	Payload       map[string]any  `json:"payload,omitempty"`
	PayloadSchema json.RawMessage `json:"payloadSchema,omitempty"`
	Sample        map[string]any  `json:"sample,omitempty"`
}

// webhookConfig 是归一化后的 kind=webhook 配置形状。
//
// `payload` 与 cron/manual 同语义（静态打底 + 入站覆盖，#513）：以前它被接受但丢弃，
// 写进 config 的人会以为它生效了——那是静默不生效，不是「没意义」。
type webhookConfig struct {
	Token         string          `json:"token"`
	Secret        string          `json:"secret,omitempty"`
	Payload       map[string]any  `json:"payload,omitempty"`
	PayloadSchema json.RawMessage `json:"payloadSchema,omitempty"`
	Sample        map[string]any  `json:"sample,omitempty"`
	Envelope      *Envelope       `json:"envelope,omitempty"`
	Signature     *Signature      `json:"signature,omitempty"`
	MaxBodyBytes  int             `json:"maxBodyBytes,omitempty"`
}

const (
	DefaultWebhookMaxBodyBytes = 4 << 20
	MinWebhookMaxBodyBytes     = 1 << 10
)

// webhookMaxBodyBytes 是 config.maxBodyBytes 的**唯一**判据：写路径报 400、读路径按缺省回落，
// 两边同一段文字同一张边界（#964：两份实现迟早给出两个答案）。
func webhookMaxBodyBytes(fields map[string]json.RawMessage) (int, error) {
	raw, ok := fields["maxBodyBytes"]
	if !ok || isNull(raw) {
		return 0, nil
	}
	var limit int
	if err := json.Unmarshal(raw, &limit); err != nil {
		return 0, errf("config.maxBodyBytes 必须是整数（字节数）")
	}
	if limit < MinWebhookMaxBodyBytes || limit > DefaultWebhookMaxBodyBytes {
		return 0, errf("config.maxBodyBytes 必须在 %d..%d 之间（缺省 %d）",
			MinWebhookMaxBodyBytes, DefaultWebhookMaxBodyBytes, DefaultWebhookMaxBodyBytes)
	}
	return limit, nil
}

// manualConfig 是归一化后的 kind=manual 配置形状。
type manualConfig struct {
	Payload       map[string]any  `json:"payload,omitempty"`
	PayloadSchema json.RawMessage `json:"payloadSchema,omitempty"`
	Sample        map[string]any  `json:"sample,omitempty"`
}

// NormalizeConfig 归一化 config：只保留该 kind 认得的字段、补默认值——「库里存的就是规范形态」，同语义
// 两份 config 落库字节一致，坏形状在写路径当场拒。**不做**：不生成 token（空 = 待 store 补）、不校验
// targets（那是 ValidateTargets 的事）。
func NormalizeConfig(kind string, raw json.RawMessage) (json.RawMessage, error) {
	if !IsKind(kind) {
		return nil, errKind(kind)
	}
	fields, err := decodeFields(raw)
	if err != nil {
		return nil, err
	}
	for _, key := range sortedFieldKeys(fields) {
		if knownFields[kind][key] {
			continue
		}
		return nil, errf("%s 不认字段 %q（允许：%v）", kind, key, sortedKnown(kind))
	}

	switch kind {
	case KindCron:
		out := cronConfig{}
		if err := json.Unmarshal(nonNull(fields["expr"], "null"), &out.Expr); err != nil {
			return nil, errf("config.expr 必须是字符串")
		}
		out.Expr = strings.TrimSpace(out.Expr)
		if out.Expr == "" {
			return nil, errf("cron 需要 expr（五段表达式，如 0 3 * * *）")
		}
		// 创建时**真的解析一遍**：只查非空会放过 `61 * * * *` 这种永不触发的配置。
		if _, err := ParseCron(out.Expr); err != nil {
			return nil, errf("config.expr 不合法：%v", err)
		}
		if err := json.Unmarshal(nonNull(fields["tz"], `""`), &out.TZ); err != nil {
			return nil, errf("config.tz 必须是字符串")
		}
		out.TZ = strings.TrimSpace(out.TZ)
		if out.TZ == "" {
			out.TZ = "Local"
		}
		if out.TZ != "Local" {
			if _, err := time.LoadLocation(out.TZ); err != nil {
				return nil, errf("未知时区 %q", out.TZ)
			}
		}
		if out.Payload, err = objectField(fields, "payload"); err != nil {
			return nil, err
		}
		if out.Sample, err = objectField(fields, "sample"); err != nil {
			return nil, err
		}
		if out.PayloadSchema, err = schemaField(fields); err != nil {
			return nil, err
		}
		return marshal(out)

	case KindWebhook:
		out := webhookConfig{}
		if err := json.Unmarshal(nonNull(fields["token"], `""`), &out.Token); err != nil {
			return nil, errf("config.token 必须是字符串")
		}
		if err := json.Unmarshal(nonNull(fields["secret"], `""`), &out.Secret); err != nil {
			return nil, errf("config.secret 必须是字符串")
		}
		if out.Sample, err = objectField(fields, "sample"); err != nil {
			return nil, err
		}
		if out.Payload, err = objectField(fields, "payload"); err != nil {
			return nil, err
		}
		if out.PayloadSchema, err = schemaField(fields); err != nil {
			return nil, err
		}
		if out.Envelope, err = normalizeEnvelope(fields, false); err != nil {
			return nil, err
		}
		if out.Signature, err = normalizeSignature(fields); err != nil {
			return nil, err
		}
		if out.MaxBodyBytes, err = webhookMaxBodyBytes(fields); err != nil {
			return nil, err
		}
		return marshal(out)

	case KindPoll:
		return normalizePollConfig(fields)

	case KindManual:
		out := manualConfig{}
		if out.Payload, err = objectField(fields, "payload"); err != nil {
			return nil, err
		}
		if out.Sample, err = objectField(fields, "sample"); err != nil {
			return nil, err
		}
		if out.PayloadSchema, err = schemaField(fields); err != nil {
			return nil, err
		}
		return marshal(out)
	}
	// IsKind 已经挡住了不可能的分支；留一句明确的错误而不是 nil,nil。
	return nil, errKind(kind)
}

// MergeConfig 把 PATCH 语义应用到已有 config 上：**凭证字段「省略 = 保留已有」**。GET 永不回显
// token/secret 原文（§3.1），按「省略 = 清空」处理会让一次「只改 payloadSchema」的 PATCH 顺手换掉
// webhook 的 URL——那是数据丢失。其它字段省略即清空/缺省（poll 的凭据不在 config 里，所以它的 PATCH
// 天然「省略 = 保留」，见 normalizePollConfig）。
func MergeConfig(kind string, existing, patch json.RawMessage) (json.RawMessage, error) {
	if !IsKind(kind) {
		return nil, errKind(kind)
	}
	if kind != KindWebhook {
		return NormalizeConfig(kind, patch)
	}
	fields, err := decodeFields(patch)
	if err != nil {
		return nil, err
	}
	cur, err := decodeFields(existing)
	if err != nil {
		// 老行坏掉不该让一次 PATCH 永远失败：当作空 config，由下面按「缺 = 生成」处理。
		cur = map[string]json.RawMessage{}
	}
	for _, key := range []string{"token", "secret"} {
		if _, ok := fields[key]; ok {
			continue
		}
		if v, ok := cur[key]; ok {
			fields[key] = v
		}
	}
	merged, err := marshal(fields)
	if err != nil {
		return nil, err
	}
	return NormalizeConfig(kind, merged)
}

// ValidateSpec 校验一份源 spec（kind / config / targets）。
// forWrite 区分时机：true = 创建/更新（webhook 的 token **可以**为空，服务端随后生成）；
// false = 读/比对（webhook 的 token 必须已存在——没有 token 的源在外面对不上任何 URL）。**空 targets 合法**（§5：先建入口再接能力是正常顺序，触发时留一条 no_target 剪枝痕）。
func ValidateSpec(spec Spec, forWrite bool) error {
	if !IsKind(spec.Kind) {
		return errKind(spec.Kind)
	}
	if _, err := NormalizeConfig(spec.Kind, spec.Config); err != nil {
		return err
	}
	if !forWrite && spec.Kind == KindWebhook {
		if ParseConfig(spec.Kind, spec.Config).Token == "" {
			return errf("webhook 源必须有 token（空 = 建源时由服务端生成）")
		}
	}
	return ValidateTargets(spec.Targets)
}

// ValidateTargets 校验出口声明（引用非空、match 合法、参数模板、outcomes）。
func ValidateTargets(targets []Target) error {
	causes := []Cause{}
	for i, t := range targets {
		if strings.TrimSpace(t.Capability) == "" {
			causes = append(causes, Cause{
				Field: fmt.Sprintf("targets[%d].capability", i), Reason: CauseReasonValueInvalid, Message: "不能为空",
			})
		}
		if err := normalizeMatch(t.Match, fmt.Sprintf("targets[%d].match", i)); err != nil {
			var collected *CausesError
			if errors.As(err, &collected) {
				causes = append(causes, collected.Causes...)
			} else {
				causes = append(causes, Cause{
					Field: fmt.Sprintf("targets[%d].match", i), Reason: CauseReasonValueInvalid, Message: err.Error(),
				})
			}
		}
		if err := ValidateParamsTemplate(t.Params); err != nil {
			return errf("targets[%d]（%s）：%v", i, t.Capability, err)
		}
		causes = append(causes, validateTargetConcurrency(t.Concurrency, fmt.Sprintf("targets[%d].concurrency", i))...)
		causes = append(causes, ValidateOutcomes(t.Outcomes, fmt.Sprintf("targets[%d]", i))...)
	}
	if len(causes) > 0 {
		return &CausesError{Causes: causes}
	}
	return nil
}

// MaskConfig 是 config 回显的**兜底**脱敏（真读投影在 handler）：保留后 4 位便于分辨
// 「正在轮换的是哪一把」，长度 ≤ 4 整体打码。
func MaskConfig(kind string, raw json.RawMessage) json.RawMessage {
	fields, err := decodeFields(raw)
	if err != nil {
		// 坏 config 也不该把原文字节漏出去：整个打码（调用方拿到的至少是合法 JSON）。
		return json.RawMessage(`{}`)
	}
	for _, key := range []string{"token", "secret"} {
		v, ok := fields[key]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			continue
		}
		masked, _ := marshal(maskSecret(s))
		fields[key] = masked
	}
	out, err := marshal(fields)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return out
}

func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 4 {
		return "***"
	}
	return "***" + s[len(s)-4:]
}

// SameConfig 比较两份 config 是否**语义相同**（归一化后逐字节比）：`{expr: X}` 与
// `{expr: X, tz: "Local"}` 是同一份配置，不归一会让安装包误判成「内容不同」。
func SameConfig(kind string, a, b json.RawMessage) bool {
	na, err := NormalizeConfig(kind, a)
	if err != nil {
		return false
	}
	nb, err := NormalizeConfig(kind, b)
	if err != nil {
		return false
	}
	return canonicalEqual(na, nb)
}

// SameTargets 比较两份 targets 是否语义相同。顺序无关：每条 target 独立求值、独立剪枝
// （§4.2），所以 `[a,b]` 与 `[b,a]` 是同一份声明；参数按 canonical JSON 比（键序无关）。
func SameTargets(a, b []Target) bool {
	ka, ok := targetKeySet(a)
	if !ok {
		return false
	}
	kb, ok := targetKeySet(b)
	if !ok {
		return false
	}
	if len(ka) != len(kb) {
		return false
	}
	for i := range ka {
		if ka[i] != kb[i] {
			return false
		}
	}
	return true
}

func targetKeySet(targets []Target) ([]string, bool) {
	keys := make([]string, 0, len(targets))
	for _, t := range targets {
		// nil 与空 map 都是「没有 params」：省略 params 与写 `params: {}` 解出来一个是 nil、
		// 一个零长度 map，规范化后是 "null"/"{}" 两个键——判成差异的症状是「declared 与
		// actual 一模一样，体检却永远不绿」（真实故障）。
		raw := t.Params
		if len(raw) == 0 {
			raw = map[string]any{}
		}
		params, err := marshalCanonical(raw)
		if err != nil {
			return nil, false
		}
		concurrency := ""
		if t.Concurrency != nil {
			raw, merr := marshalCanonical(map[string]any{
				"key": t.Concurrency.Key, "policy": t.Concurrency.EffectivePolicy(),
			})
			if merr != nil {
				return nil, false
			}
			concurrency = string(raw)
		}
		keys = append(keys, strings.TrimSpace(t.Capability)+"\x00"+string(params)+"\x00"+concurrency)
	}
	sort.Strings(keys)
	return keys, true
}

// ---------- 内部工具 ----------

// errKind 造一个 kind 不合法错误（消息里带可选值清单，source.md §6）。
func errKind(kind string) error {
	return &kindError{kind: kind}
}

// kindError 带可选值清单（handler 可直接把它写进 400 的 message）。
type kindError struct{ kind string }

func (e *kindError) Error() string {
	return "invalid source kind: " + strconv.Quote(e.kind) + "（可选：" + strings.Join(Kinds(), " / ") + "）"
}

// Unwrap 让 errors.Is(err, ErrInvalidKind) 成立。
func (e *kindError) Unwrap() error { return ErrInvalidKind }

func sortedFieldKeys(fields map[string]json.RawMessage) []string {
	out := make([]string, 0, len(fields))
	for k := range fields {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sortedKnown 返回某 kind 认得的字段（升序，错误消息用）。
func sortedKnown(kind string) []string {
	out := make([]string, 0, len(knownFields[kind]))
	for k := range knownFields[kind] {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// decodeFields 把 config 解成键值表；空 / null → 空表，非对象 → 错误。
func decodeFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 || isNull(raw) {
		return map[string]json.RawMessage{}, nil
	}
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil || fields == nil {
		return nil, errf("config 必须是 JSON 对象")
	}
	return fields, nil
}

// objectField 取一个「必须是 JSON 对象」的字段（缺省 / null / 空 → nil）。
func objectField(fields map[string]json.RawMessage, key string) (map[string]any, error) {
	raw, ok := fields[key]
	if !ok || isNull(raw) {
		return nil, nil
	}
	obj, isObj := decodeObject(raw)
	if !isObj {
		return nil, errf("config.%s 必须是 JSON 对象", key)
	}
	return obj, nil
}

// schemaField 取 payloadSchema（缺省 / null → nil）。显式 null 合法（= 没有契约）。
// 对象的**内部**形状按运行期同一份判据检查（schema.ParseParams，#612）。
func schemaField(fields map[string]json.RawMessage) (json.RawMessage, error) {
	raw, ok := fields["payloadSchema"]
	if !ok || isNull(raw) {
		return nil, nil
	}
	if _, isObj := decodeObject(raw); !isObj {
		return nil, errf(`config.payloadSchema 必须是 JSON 对象（如 {"type":"object","required":["environment"]}）`)
	}
	if _, problems := schema.ParseParams(raw); len(problems) > 0 {
		causes := make([]Cause, 0, len(problems))
		for _, problem := range problems {
			field := "config.payloadSchema"
			if problem.Path != "" {
				field += "." + problem.Path
			}
			causes = append(causes, Cause{Field: field, Reason: CauseReasonValueInvalid, Message: problem.Msg})
		}
		return nil, &CausesError{Causes: causes}
	}
	return append(json.RawMessage(nil), raw...), nil
}

// nonNull 返回 raw，或在缺省时返回 fallback 字节（json.Unmarshal 的默认值来源）。
func nonNull(raw json.RawMessage, fallback string) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 || isNull(raw) {
		return json.RawMessage(fallback)
	}
	return raw
}
