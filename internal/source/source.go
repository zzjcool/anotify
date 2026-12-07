// Package source 是源触发的唯一运行期入口：手动 / webhook / cron / poll 共用同一份归一化配置、
// 同一份载荷装配、同一份接收回执。一次触发做四件事：
//
//  1. 装配载荷：`config.payload` 打底、入站载荷一层覆盖（可由 `config.envelope` 指定取哪一段）。
//  2. 投递幂等：`(namespace, 源稳定 id, deliveryId)` 在保留窗口内只算一条事件，重复投递返回
//     原 event/trace 且不重复派发；窗口外同 id 按新事件接收。
//  3. 载荷契约：不符合 `config.payloadSchema` → 入库 + `event_schema` 剪枝，不派发。
//  4. 路由投影：逐行求值 targets（含 `match.types`），成功的建任务、其余留剪枝事件；dry-run 不落库。
package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

// ErrBadPayload 表示投递体里的 `payload` 不是 JSON 对象（HTTP 400，不产生事件）。
var ErrBadPayload = errors.New("source: payload 必须是 JSON 对象")

// Clock 是秒级时钟（测试注入）。
type Clock func() int64

// Service 是源运行期的入口。
type Service struct {
	db     *store.DB
	router *route.Router
	now    Clock
	log    *slog.Logger

	configFallbacks configFallbackLog
}

// New 用真实时钟构造源服务。
func New(db *store.DB, router *route.Router) *Service {
	return NewWithClock(db, router, nil)
}

// NewWithClock 是显式时钟版。
func NewWithClock(db *store.DB, router *route.Router, now Clock) *Service {
	if now == nil {
		now = func() int64 { return store.Now() }
	}
	return &Service{db: db, router: router, now: now, log: slog.Default()}
}

// WithLogger 覆写源服务的日志出口（缺省 slog.Default）：回落告警只走这一个 slog。
func (s *Service) WithLogger(log *slog.Logger) *Service {
	if log != nil {
		s.log = log
	}
	return s
}

// ConfigOf 是一次投递要用的配置视图：上限 / 签名口径 / secret 一次解析，调用方不再逐字段重解。
func (s *Service) ConfigOf(src *store.Source) sourcespec.Config {
	if src == nil {
		return sourcespec.Config{}
	}
	return s.configOf(src)
}

// Router 返回共享的路由器（编排层复用同一份解析）。
func (s *Service) Router() *route.Router { return s.router }

func (s *Service) Now() int64 {
	if s.now == nil {
		return store.Now()
	}
	return s.now()
}

// Input 是一次源触发的事实。Type 空 → 回落源名（§5）；DeliveryID 是可选的外部幂等键；
// Payload 空 → 只用配置打底。三者都可以由 `config.envelope` 指定来源（见 envelope.go）。
type Input struct {
	Source     *store.Source
	Type       string
	DeliveryID string
	Payload    json.RawMessage
}

// TaskRef 是回执里的一条已建任务（含未解析失败任务：真实请求名 + 明确声明的 version）。
type TaskRef struct {
	TaskID     string `json:"taskId"`
	Capability string `json:"capability"`
	// Version 只在真实解析/明确声明时出现（0 省略，不公开“没有事实”的 0）。
	Version int `json:"version,omitempty"`
}

// Receipt 是三个入口共用的接收回执（§5.1，不是资源信封）；空列表一律 `[]`（不是 null）。
type Receipt struct {
	EventID   string        `json:"eventId"`
	TraceID   string        `json:"traceId"`
	Duplicate bool          `json:"duplicate"`
	Tasks     []TaskRef     `json:"tasks"`
	Pruned    []route.Prune `json:"pruned"`
}

// Ingest 接收一次事件：单次 store.AcceptSourceEvent 原子落「事件 + 投递窗 + 任务 + 剪枝留痕 + 回执 + 源的 last_fired_at（#606）」。
// 预编译事实与「源 resource_version CAS + varsRevision pin」同事务校验；窗口内重复投递返回
// 第一次持久化的**同一份** receipt 字节，不建任务、不重算。
func (s *Service) Ingest(ctx context.Context, in Input) (*Receipt, error) {
	if in.Source == nil {
		return nil, fmt.Errorf("source: 缺少源行")
	}
	return s.ingest(ctx, in, s.ConfigOf(in.Source))
}

func (s *Service) ingest(ctx context.Context, in Input, cfg sourcespec.Config) (*Receipt, error) {
	src := in.Source
	payload, perr := assemblePayload(cfg, in.Payload)
	if perr != nil {
		return nil, perr
	}
	traceID := store.NewEventID()
	eventType := strings.TrimSpace(in.Type)
	if eventType == "" {
		eventType = src.Name
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("source: 编码载荷: %w", err)
	}

	// 计划先于接收：store 需要 typed 事实与事件同事务写；计划阶段的读失败不落任何行。
	var (
		tasks    []*store.Task
		failures []store.DispatchFailureInputs
		prunes   []store.PruneInputs
	)
	if prune := route.ValidatePayload(cfg.PayloadSchema, payload); prune != nil {
		prunes = append(prunes, store.PruneInputs{
			Capability: prune.Capability, Reason: prune.Reason, Detail: prune.Detail,
		})
	} else {
		plan, err := s.router.PlanFromSource(ctx, src, traceID, eventType, payload)
		if err != nil {
			return nil, err
		}
		tasks = plan.Tasks("")
		failures = plan.FailureInputs()
		prunes = plan.PruneInputs()
	}

	nsCfg, err := s.db.GetNamespaceConfig(ctx, src.NamespaceID)
	if err != nil {
		return nil, fmt.Errorf("source: 读命名空间输入版本: %w", err)
	}
	receiptJSON, first, err := s.db.AcceptSourceEvent(ctx, store.SourceEventInputs{
		NamespaceID:                   src.NamespaceID,
		SourceID:                      src.ID,
		ExpectedSourceResourceVersion: src.ResourceVersion,
		ExpectedNamespaceVarsRevision: nsCfg.Revision,
		TraceID:                       traceID,
		Type:                          eventType,
		Payload:                       rawPayload,
		DeliveryID:                    in.DeliveryID,
		WindowSec:                     s.eventWindow(ctx),
		Now:                           s.Now(),
		Tasks:                         tasks,
		Failures:                      failures,
		Prunes:                        prunes,
	})
	if err != nil {
		return nil, fmt.Errorf("source: 接收事件: %w", err)
	}
	return receiptFromStore(receiptJSON, first)
}

// receiptFromStore 把 store 的持久 receipt 投影为公共回执（W6 原字段）；tasks 列全部真实建立的
// 任务（含未解析失败），pruned 只含真实纯剪枝。
func receiptFromStore(raw json.RawMessage, first bool) (*Receipt, error) {
	var stored store.SourceEventReceipt
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("source: 解码接收回执: %w", err)
	}
	receipt := &Receipt{
		EventID:   stored.EventID,
		TraceID:   stored.TraceID,
		Duplicate: !first,
		Tasks:     []TaskRef{},
		Pruned:    []route.Prune{},
	}
	for _, task := range stored.Tasks {
		receipt.Tasks = append(receipt.Tasks, TaskRef{
			TaskID: task.TaskID, Capability: task.Capability, Version: task.Version,
		})
	}
	for _, failure := range stored.FailedTasks {
		receipt.Tasks = append(receipt.Tasks, TaskRef{
			TaskID: failure.TaskID, Capability: failure.Capability, Version: failure.Version,
		})
	}
	for _, prune := range stored.Pruned {
		receipt.Pruned = append(receipt.Pruned, route.Prune{
			Capability: prune.Capability, Reason: prune.Reason, Detail: prune.Detail,
		})
	}
	return receipt, nil
}

// Fire 是手动触发（`POST …/sources/{name}/fire`）：省略 payload 时用源配置的打底值。
// 停用的源**不**触发（返 ErrSourceDisabled，避免把「已停用」记成一次真实事件）。
func (s *Service) Fire(ctx context.Context, namespaceID, name string, payload json.RawMessage) (*Receipt, error) {
	src, err := s.db.GetSourceByName(ctx, namespaceID, name)
	if err != nil {
		return nil, err
	}
	if !src.Enabled {
		return nil, ErrSourceDisabled
	}
	return s.Ingest(ctx, Input{Source: src, Type: src.Name, Payload: payload})
}

// ErrSourceDisabled 表示源已停用（webhook 对外 404，fire 拒绝触发）。
var ErrSourceDisabled = errors.New("source: 源已停用")

// HookBody 是 webhook 投递体（§3.3）。Raw / Header 是 handler 带进来的**原始事实**
// （`json:"-"`）：`payload: {whole: true}` 与 `header` 来源都无法从解完的三段里还原。
type HookBody struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Payload json.RawMessage `json:"payload"`
	// Raw 是原始投递体字节（验签也用它）。
	Raw json.RawMessage `json:"-"`
	// Header 是大小写不敏感的头读取（`r.Header.Get`）。
	Header func(string) string `json:"-"`
}

func (b HookBody) header(name string) string {
	if b.Header == nil {
		return ""
	}
	return b.Header(name)
}

// Hook 处理一次 webhook 投递：token 定位源（停用/不存在一律 404，不区分）。
func (s *Service) Hook(ctx context.Context, token string, body HookBody) (*Receipt, error) {
	src, err := s.LookupHook(ctx, token)
	if err != nil {
		return nil, err
	}
	return s.HookSource(ctx, src, body)
}

// LookupHook 按 token 定位源（停用 / 不存在都是 store.ErrSourceNotFound，不区分）；
// 单独暴露是因为 handler 必须**先知道 secret 再验签**，拆开后一次投递只查一次表。
func (s *Service) LookupHook(ctx context.Context, token string) (*store.Source, error) {
	return s.db.LookupHook(ctx, token)
}

// HookSource 用**已定位**的源接收一次投递（验签在 handler：签名要对着原始字节算）。
func (s *Service) HookSource(ctx context.Context, src *store.Source, body HookBody) (*Receipt, error) {
	if src == nil {
		return nil, fmt.Errorf("source: 缺少源行")
	}
	return s.HookSourceConfig(ctx, src, s.ConfigOf(src), body)
}

// HookSourceConfig 收**已解析**的 config：handler 读体前就要上限 / 口径 / secret，同一次投递不再重解。
func (s *Service) HookSourceConfig(ctx context.Context, src *store.Source, cfg sourcespec.Config, body HookBody) (*Receipt, error) {
	if src == nil {
		return nil, fmt.Errorf("source: 缺少源行")
	}
	in, err := hookInput(src, cfg, body)
	if err != nil {
		return nil, err
	}
	return s.ingest(ctx, in, cfg)
}

// PreviewTarget 是试运行预览里的一条目标（source.md §5.3）。
type PreviewTarget struct {
	Capability string          `json:"capability"`
	Version    int             `json:"version,omitempty"`
	Params     json.RawMessage `json:"params,omitempty"`
	State      string          `json:"state"`
	Reason     string          `json:"reason,omitempty"`
	Detail     string          `json:"detail,omitempty"`
}

// Preview 是试运行预览文档（不是资源、不可写；没有 eventId/taskId）。
type Preview struct {
	Targets []PreviewTarget `json:"targets"`
	Pruned  []route.Prune   `json:"pruned"`
}

// Preview 对一个**已保存**的源做试运行（0 持久写入；eventType 空 = 源名）。
func (s *Service) Preview(ctx context.Context, namespaceID, name, eventType string, payload json.RawMessage) (*Preview, error) {
	src, err := s.db.GetSourceByName(ctx, namespaceID, name)
	if err != nil {
		return nil, err
	}
	return s.PreviewSource(ctx, src, eventType, payload)
}

// PreviewSource 对任意源文档做试运行（未保存的源也能预览）。
//
// 完全不写库：事件、任务、去重记录、剪枝留痕、回执一个都不落（source.md §5.3）。
func (s *Service) PreviewSource(ctx context.Context, src *store.Source, eventType string, payload json.RawMessage) (*Preview, error) {
	if src == nil {
		return nil, fmt.Errorf("source: 缺少源行")
	}
	cfg := s.ConfigOf(src)
	assembled, perr := assemblePayload(cfg, payload)
	if perr != nil {
		return nil, perr
	}
	if strings.TrimSpace(eventType) == "" {
		eventType = src.Name
	}
	return s.planPreview(ctx, src, eventType, assembled, cfg.PayloadSchema)
}

func (s *Service) planPreview(ctx context.Context, src *store.Source, eventType string, payload map[string]any, schema json.RawMessage) (*Preview, error) {
	preview := &Preview{Targets: []PreviewTarget{}, Pruned: []route.Prune{}}
	if prune := route.ValidatePayload(schema, payload); prune != nil {
		preview.Pruned = append(preview.Pruned, *prune)
		return preview, nil
	}
	plan, err := s.router.PlanFromSource(ctx, src, "preview", eventType, payload)
	if err != nil {
		return nil, err
	}
	for _, target := range plan.Targets {
		preview.Targets = append(preview.Targets, PreviewTarget{
			Capability: target.Capability, Version: target.Version,
			Params: target.Params, State: target.State,
			Reason: target.Reason, Detail: target.Detail,
		})
	}
	preview.Pruned = append(preview.Pruned, plan.Pruned...)
	return preview, nil
}

// assemblePayload 装配载荷：以 `config.payload` 打底、入站载荷一层覆盖（不深合并，冲突时
// **入站覆盖静态**，source.md §5）；投递体不是 JSON 对象 → ErrBadPayload。
func assemblePayload(cfg sourcespec.Config, incoming json.RawMessage) (map[string]any, error) {
	base := map[string]any{}
	for name, value := range cfg.Payload {
		base[name] = value
	}
	overlay, ok := route.DecodePayload(incoming)
	if !ok {
		return nil, ErrBadPayload
	}
	for name, value := range overlay {
		base[name] = value
	}
	return base, nil
}

// eventWindow 是投递去重窗口（= events 保留期；0 = 永久）。
func (s *Service) eventWindow(ctx context.Context) int64 {
	cfg, err := s.db.GetSystemConfig(ctx)
	if err != nil || cfg == nil {
		return store.DefaultRetentionEventTTLSec
	}
	return cfg.RetentionEventTTLSec
}

// 编译期断言：回执 reason 必须是封闭剪枝词表（防止有人在这里新造一个词）。
var _ = func() bool {
	for _, reason := range []string{
		protocol.ReasonNoTarget, protocol.ReasonEventSchema, protocol.ReasonParamMissing,
		protocol.ReasonParamSchema, protocol.ReasonParamType, protocol.ReasonDownstreamMissing,
		protocol.ReasonNoMatch,
	} {
		if !protocol.IsPruneReason(reason) && reason != protocol.ReasonDownstreamMissing {
			panic("source: 非剪枝原因码 " + reason)
		}
	}
	return true
}
