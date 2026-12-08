package source

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/store"
)

// ErrEventNotReplayable 表示这条事件行不是一次源投递（中枢自己的观察留痕没有可重放的载荷）。
var ErrEventNotReplayable = errors.New("source: event_not_replayable")

// ErrSourceMissing 表示原事件所属的源已经不存在，无法按当前路由重放。
var ErrSourceMissing = errors.New("source: source_missing")

// ReplayResult 是一次重放（或 dryRun 预览）的结果。
//
// DryRun=true 时 Receipt 为 nil、Preview 非 nil；真实重放相反。
type ReplayResult struct {
	DryRun              bool     `json:"dryRun"`
	ReplayedFromEventID string   `json:"replayedFromEventId"`
	Receipt             *Receipt `json:"-"`
	Preview             *Preview `json:"-"`
}

// Replay 把一条历史事件按当前源配置重新走一遍 PlanFromSource → AcceptSourceEvent（#811）。
//
// 载荷**原样**使用事件行上的字节：不重新合并源配置的 config.payload 打底值——那会让
// 「重放」变成「用今天的配置再造一条事件」，而运维要的正是「同一条输入再跑一次」。
// 幂等键不沿用（deliveryId 为空）：重放按定义就是第二次接收，不能命中自己的去重窗。
func (s *Service) Replay(ctx context.Context, namespaceID, eventID string, dryRun bool) (*ReplayResult, error) {
	orig, err := s.db.GetEvent(ctx, namespaceID, eventID)
	if err != nil {
		return nil, err
	}
	if orig.Source == store.EventPruneSource || orig.Reason != store.EventReasonIngested {
		return nil, fmt.Errorf("%w: %s", ErrEventNotReplayable, orig.ID)
	}
	src, err := s.db.GetSourceByName(ctx, namespaceID, orig.Source)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrSourceNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrSourceMissing, orig.Source)
		}
		return nil, err
	}
	if !src.Enabled {
		return nil, ErrSourceDisabled
	}
	payload, ok := route.DecodePayload(orig.Payload)
	if !ok {
		return nil, ErrBadPayload
	}
	eventType := strings.TrimSpace(orig.Type)
	if eventType == "" {
		eventType = src.Name
	}
	out := &ReplayResult{DryRun: dryRun, ReplayedFromEventID: orig.ID}

	cfg := s.ConfigOf(src)
	if dryRun {
		preview, perr := s.planPreview(ctx, src, eventType, payload, cfg.PayloadSchema)
		if perr != nil {
			return nil, perr
		}
		out.Preview = preview
		return out, nil
	}

	traceID := store.NewEventID()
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
		plan, perr := s.router.PlanFromSource(ctx, src, traceID, eventType, payload)
		if perr != nil {
			return nil, perr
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
		Origin:                        orig.Origin,
		Payload:                       orig.Payload,
		WindowSec:                     s.eventWindow(ctx),
		Now:                           s.Now(),
		ReplayedFromEventID:           orig.ID,
		Tasks:                         tasks,
		Failures:                      failures,
		Prunes:                        prunes,
	})
	if err != nil {
		return nil, fmt.Errorf("source: 重放事件: %w", err)
	}
	receipt, err := receiptFromStore(receiptJSON, first)
	if err != nil {
		return nil, err
	}
	out.Receipt = receipt
	return out, nil
}
