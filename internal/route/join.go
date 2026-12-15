package route

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// JoinPayload 是聚合任务收到的成员事实（params.join）。
//
// 形状固定是**一个对象**：目标能力的参数 schema 只声明一次，不需要随扇出数 N 变化。
// 体积永远 ≤ store.MaxJoinPayloadBytes：超出预算的细节按 store.CoarsenJoinMember 的阶梯
// 降级，装不下的尾部成员直接不出现（Complete=false，Count 仍是总数）。
type JoinPayload struct {
	Group       string             `json:"group"`
	Policy      string             `json:"policy"`
	Count       int                `json:"count"`
	Complete    bool               `json:"complete"`
	Truncated   bool               `json:"truncated,omitempty"`
	Descendants *JoinDescendants   `json:"descendants,omitempty"`
	Members     []store.JoinMember `json:"members"`
}

type JoinDescendants struct {
	Total     int `json:"total"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
	Abandoned int `json:"abandoned"`
}

// DispatchJoins 结算**当前所有已闭合**的屏障（巡检入口）。
//
// 返回本轮真正结算了几个；单条失败只汇总成一条 error，不阻断其余屏障。
func (r *Router) DispatchJoins(ctx context.Context) (int, error) {
	intents, err := r.db.OpenJoinIntents(ctx, store.DefaultJoinSweepLimit)
	if err != nil {
		return 0, err
	}
	settled := 0
	var errs []error
	for _, intent := range intents {
		ok, serr := r.settleJoin(ctx, intent)
		if serr != nil {
			errs = append(errs, fmt.Errorf("扇入 %s: %w", intent.ParentTaskID, serr))
			continue
		}
		if ok {
			settled++
		}
	}
	return settled, errors.Join(errs...)
}

// DispatchJoin 结算一个父任务的屏障（终态触发入口）。
//
// 没有声明 → nil（绝大多数任务如此）；屏障未闭合 → nil；已结算过 → nil。三种
// 「不需要动作」都不当错误，否则每次任务结束都会在日志里留一条假故障。
//
// 装不进传输层上限的聚合派发不能靠重试自愈：结算与建任务同事务，回滚后
// 巡检会每 2s 重试同一行。所以 planJoin 把「装不下」结算成终态事实
// （router_failed 观察行，#812 review r1 阻断 1）。
func (r *Router) DispatchJoin(ctx context.Context, parentTaskID string) error {
	if parentTaskID == "" {
		return nil
	}
	intent, err := r.db.JoinIntentFor(ctx, parentTaskID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	open, err := r.db.JoinOpen(ctx, parentTaskID)
	if errors.Is(err, store.ErrJoinNotOpen) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !open {
		return nil
	}
	_, err = r.settleJoin(ctx, *intent)
	return err
}

const maxJoinAncestorHops = 64

// OnTaskTerminal 在一个任务进入终态后推进相关屏障。
//
// 两个方向都要推进：这条任务自己可能是父（它的最后一次 emit 之后屏障才可能闭合），
// 也可能是某个父的成员（屏障因为它的终态而闭合）。
func (r *Router) OnTaskTerminal(ctx context.Context, task *store.Task) error {
	if task == nil {
		return nil
	}
	var errs []error
	cur := task
	for hop := 0; cur != nil && hop <= maxJoinAncestorHops; hop++ {
		if err := r.DispatchJoin(ctx, cur.ID); err != nil {
			errs = append(errs, err)
		}
		if hop == maxJoinAncestorHops {
			break
		}
		parentID := ""
		if cur.ParentTaskID != nil {
			parentID = *cur.ParentTaskID
		}
		if parentID == "" {
			break
		}
		parent, err := r.db.GetTaskByID(ctx, parentID)
		if errors.Is(err, store.ErrNotFound) {
			break
		}
		if err != nil {
			errs = append(errs, err)
			break
		}
		cur = parent
	}
	return errors.Join(errs...)
}

func (r *Router) settleJoin(ctx context.Context, intent store.JoinIntent) (bool, error) {
	parent, err := r.db.GetTaskByID(ctx, intent.ParentTaskID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil // 父任务已被保留期清掉：屏障不会再有人等
	}
	if err != nil {
		return false, err
	}
	dispatch, err := r.planJoin(ctx, parent, intent)
	if err != nil {
		return false, err
	}
	return r.db.SettleJoin(ctx, store.JoinSettlement{
		ParentTaskID: parent.ID,
		Now:          r.Now(),
		Dispatch:     dispatch,
	})
}

func (r *Router) planJoin(ctx context.Context, parent *store.Task, intent store.JoinIntent) (store.OutcomeDispatchInputs, error) {
	dispatch := store.OutcomeDispatchInputs{
		NamespaceID:  parent.NamespaceID,
		TraceID:      parent.TraceID,
		ParentTaskID: parent.ID,
		Now:          r.Now(),
	}
	payload, err := r.joinPayload(ctx, parent, intent)
	if err != nil {
		return dispatch, err
	}
	plan, err := r.PlanFromEmit(ctx, parent, intent.ToRef, payload)
	if err != nil {
		if errors.Is(err, ErrNotDeclared) {
			dispatch.Failures = append(dispatch.Failures, store.DispatchFailureInputs{
				Capability: refName(intent.ToRef),
				Reason:     protocol.ReasonDownstreamMissing,
				Detail:     err.Error(),
			})
			return dispatch, nil
		}
		return dispatch, err
	}
	if pruned(plan) {
		if plan2, err2 := r.PlanFromEmit(ctx, parent, intent.ToRef, json.RawMessage(`{}`)); err2 == nil {
			plan = plan2
		}
	}
	dispatch.Tasks = plan.Tasks(parent.ID)
	dispatch.Failures = plan.FailureInputs()
	dispatch.Prunes = plan.PruneInputs()
	for _, task := range dispatch.Tasks {
		sizeErr := store.CheckTaskParamsSize(task.ID, task.Params)
		if sizeErr == nil {
			continue
		}
		dispatch.Tasks = nil
		dispatch.Prunes = nil
		dispatch.Failures = nil
		payload, perr := json.Marshal(map[string]any{
			"capability":    refName(intent.ToRef),
			"joinGroup":     parent.ID,
			"failureReason": protocol.ReasonParamsTooLarge,
			"error":         sizeErr.Error(),
		})
		if perr != nil {
			return dispatch, fmt.Errorf("扇入 %s: 编码参数超限事件: %w", parent.ID, perr)
		}
		dispatch.Observations = []store.Event{{
			NamespaceID: parent.NamespaceID, TraceID: parent.TraceID,
			Type: protocol.ReasonRouterFailed, Payload: payload, CreatedAt: r.Now(),
		}}
		break
	}
	return dispatch, nil
}

func (r *Router) joinPayload(ctx context.Context, parent *store.Task, intent store.JoinIntent) (json.RawMessage, error) {
	members, err := r.db.JoinMembers(ctx, intent.ParentTaskID, store.MaxJoinMembers)
	if err != nil {
		return nil, err
	}
	total, err := r.db.JoinMemberCount(ctx, intent.ParentTaskID)
	if err != nil {
		return nil, err
	}
	payload := JoinPayload{
		Group:    intent.ParentTaskID,
		Policy:   intent.Policy,
		Count:    total,
		Complete: total == len(members),
	}
	if intent.Scope == "subtree" {
		counts, err := r.db.JoinDescendantCounts(ctx, intent.ParentTaskID)
		if err != nil {
			return nil, err
		}
		payload.Descendants = &JoinDescendants{
			Total:     counts.Total,
			Succeeded: counts.Succeeded,
			Failed:    counts.Failed,
			Cancelled: counts.Cancelled,
			Abandoned: counts.Abandoned,
		}
	}
	for level := 0; level <= store.MaxJoinCoarsenLevel; level++ {
		payload.Truncated = level > 0
		payload.Members = make([]store.JoinMember, len(members))
		for i := range members {
			payload.Members[i] = store.CoarsenJoinMember(members[i], level)
		}
		if raw, ok := fitJoinPayload(payload); ok {
			return raw, nil
		}
	}
	for n := len(payload.Members) - 1; n >= 0; n-- {
		payload.Members = payload.Members[:n]
		payload.Complete = n == total
		if raw, ok := fitJoinPayload(payload); ok {
			return raw, nil
		}
	}
	return nil, fmt.Errorf("扇入 %s: 载荷（%d 个成员）装不进 %d 字节预算", parent.ID, len(members), store.MaxJoinPayloadBytes)
}

func fitJoinPayload(payload JoinPayload) (json.RawMessage, bool) {
	raw, err := json.Marshal(map[string]any{protocol.JoinParamName: payload})
	if err != nil || len(raw) > store.MaxJoinPayloadBytes {
		return nil, false
	}
	return raw, true
}

func pruned(plan *Plan) bool {
	if plan == nil || len(plan.Targets) == 0 {
		return false
	}
	for _, target := range plan.Targets {
		if target.State == StatePruned {
			return true
		}
	}
	return false
}
