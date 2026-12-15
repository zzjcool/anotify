package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/protocol"
)

const (
	DefaultJoinSweepLimit = 16
	// MaxJoinMembers 是参与屏障的成员条数上限（与载荷无关：载荷另有字节预算）。
	MaxJoinMembers = 64
	// MaxJoinPayloadBytes 是 params.join 的**总字节预算**（远小于 120KiB：聚合任务还有目标自己的参数）。
	// 占满就会挤成 params too large；结算失败即回滚 → 巡检每 2s 重试（#812 review r1 阻断 1）。
	MaxJoinPayloadBytes = 32 << 10
	// MaxJoinMemberSummaryRunes / MaxJoinMemberErrorRunes / MaxJoinMemberPathRunes 是单成员文本上限
	// （64 个 512 rune 的 summary 本身就≈98KiB）。
	MaxJoinMemberSummaryRunes = 256
	MaxJoinMemberErrorRunes   = 512
	MaxJoinMemberPathRunes    = 256
	MaxJoinMemberArtifacts    = 4
	MaxJoinCoarsenLevel       = 3
)

// ErrJoinNotOpen 是「屏障还没闭合」的具名拒绝（调用方据此 no-op，不当失败）。
var ErrJoinNotOpen = errors.New("store: 扇入屏障尚未闭合")

// EmitJoinFact 是一次 emit 计划里的扇入声明（来自父能力 spec.join），
// 由 EmitAuthorized 在**同一个事务**里写成 task_joins 行。
type EmitJoinFact struct {
	Policy string
	ToRef  string
	Scope  string
}

// JoinIntent 是一条已落库的扇入声明（一个父任务最多一条）。
type JoinIntent struct {
	ParentTaskID string
	NamespaceID  string
	TraceID      string
	Policy       string
	ToRef        string
	Scope        string
}

// JoinMember 是一个成员的结算事实（聚合任务 params.join.members 的元素）。
//
// Summary / Error / Artifacts 三个可变长字段在这里已按上限裁剪：载荷必须装得进
// params 预算，否则屏障结算会被传输层拒绝（#812 review r1 阻断 1）。
type JoinMember struct {
	TaskID     string                  `json:"taskId"`
	Capability string                  `json:"capability"`
	Version    int                     `json:"version,omitempty"`
	Phase      string                  `json:"phase"`
	Summary    string                  `json:"summary,omitempty"`
	Error      string                  `json:"error,omitempty"`
	Artifacts  []protocol.TaskArtifact `json:"artifacts,omitempty"`
}

type JoinDescendantCounts struct {
	Total     int
	Succeeded int
	Failed    int
	Cancelled int
	Abandoned int
}

// JoinSettlement 是一次屏障结算的输入：CAS + 下游动作同事务落库。
type JoinSettlement struct {
	ParentTaskID string
	Now          int64
	Dispatch     OutcomeDispatchInputs
}

const joinOpenCTE = `WITH RECURSIVE join_sub(parent_task_id, id) AS (
    SELECT m.parent_task_id, m.task_id FROM task_join_members m
    UNION
    SELECT s.parent_task_id, t.id FROM tasks t JOIN join_sub s ON t.parent_task_id = s.id
)
`

const joinOpenGate = `j.settled_at IS NULL
   AND EXISTS (SELECT 1 FROM task_join_members m WHERE m.parent_task_id = j.parent_task_id)
   AND (p.phase IN ('succeeded','failed','cancelled','abandoned') OR j.policy = 'first_succeeded')
   AND CASE
         WHEN j.scope = 'subtree' THEN CASE j.policy
           WHEN 'all_settled' THEN NOT EXISTS (
               SELECT 1 FROM join_sub s LEFT JOIN tasks c ON c.id = s.id
                WHERE s.parent_task_id = j.parent_task_id
                  AND COALESCE(c.phase, 'abandoned') NOT IN ('succeeded','failed','cancelled','abandoned'))
           WHEN 'all_succeeded' THEN NOT EXISTS (
               SELECT 1 FROM join_sub s LEFT JOIN tasks c ON c.id = s.id
                WHERE s.parent_task_id = j.parent_task_id
                  AND COALESCE(c.phase, '') <> 'succeeded')
           ELSE 0
         END
         ELSE CASE j.policy
           WHEN 'all_settled' THEN NOT EXISTS (
               SELECT 1 FROM task_join_members m LEFT JOIN tasks c ON c.id = m.task_id
                WHERE m.parent_task_id = j.parent_task_id
                  AND COALESCE(c.phase, 'abandoned') NOT IN ('succeeded','failed','cancelled','abandoned'))
           WHEN 'all_succeeded' THEN NOT EXISTS (
               SELECT 1 FROM task_join_members m LEFT JOIN tasks c ON c.id = m.task_id
                WHERE m.parent_task_id = j.parent_task_id
                  AND COALESCE(c.phase, '') <> 'succeeded')
           WHEN 'first_succeeded' THEN EXISTS (
               SELECT 1 FROM task_join_members m JOIN tasks c ON c.id = m.task_id
                WHERE m.parent_task_id = j.parent_task_id AND c.phase = 'succeeded')
           ELSE 0
         END
       END`

const joinIntentColumns = `j.parent_task_id, j.namespace_id, j.trace_id, j.policy, j.to_ref, j.scope`

// OpenJoinIntents 返回**屏障已闭合**的扇入意图（最老的在前）。
//
// 纯读：不开事务（读事务会先拿写锁，把并发派发串行化，见 store AGENTS §3.6）。
func (d *DB) OpenJoinIntents(ctx context.Context, limit int) ([]JoinIntent, error) {
	if limit <= 0 {
		limit = DefaultJoinSweepLimit
	}
	rows, err := d.QueryContext(ctx,
		joinOpenCTE+`SELECT `+joinIntentColumns+`
		   FROM task_joins j JOIN tasks p ON p.id = j.parent_task_id
		  WHERE `+joinOpenGate+`
		  ORDER BY j.created_at, j.parent_task_id
		  LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("open join intents: %w", err)
	}
	defer rows.Close()
	out := []JoinIntent{}
	for rows.Next() {
		var in JoinIntent
		if err := rows.Scan(&in.ParentTaskID, &in.NamespaceID, &in.TraceID, &in.Policy, &in.ToRef, &in.Scope); err != nil {
			return nil, fmt.Errorf("open join intents: scan: %w", err)
		}
		out = append(out, in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("open join intents: %w", err)
	}
	return out, nil
}

// JoinIntentFor 读一个父任务的扇入意图；没有声明时返回 ErrNotFound。
func (d *DB) JoinIntentFor(ctx context.Context, parentTaskID string) (*JoinIntent, error) {
	if parentTaskID == "" {
		return nil, fmt.Errorf("join intent: empty parent task id")
	}
	var in JoinIntent
	err := d.QueryRowContext(ctx,
		`SELECT `+joinIntentColumns+` FROM task_joins j WHERE j.parent_task_id = ?`, parentTaskID).
		Scan(&in.ParentTaskID, &in.NamespaceID, &in.TraceID, &in.Policy, &in.ToRef, &in.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("join intent %s: %w", parentTaskID, err)
	}
	return &in, nil
}

// JoinOpen 报告屏障是否已闭合（未闭合 → ErrJoinNotOpen；没有声明 → ErrNotFound）。
func (d *DB) JoinOpen(ctx context.Context, parentTaskID string) (bool, error) {
	if parentTaskID == "" {
		return false, fmt.Errorf("join open: empty parent task id")
	}
	var open bool
	err := d.QueryRowContext(ctx,
		joinOpenCTE+`SELECT EXISTS (SELECT 1 FROM task_joins j JOIN tasks p ON p.id = j.parent_task_id
		                 WHERE j.parent_task_id = ? AND `+joinOpenGate+`)`, parentTaskID).Scan(&open)
	if err != nil {
		return false, fmt.Errorf("join open %s: %w", parentTaskID, err)
	}
	if !open {
		if _, ierr := d.JoinIntentFor(ctx, parentTaskID); ierr != nil {
			return false, ierr
		}
		return false, ErrJoinNotOpen
	}
	return true, nil
}

// JoinMembers 读屏障成员的事实（按建行顺序），最多 limit 条。
func (d *DB) JoinMembers(ctx context.Context, parentTaskID string, limit int) ([]JoinMember, error) {
	if parentTaskID == "" {
		return nil, fmt.Errorf("join members: empty parent task id")
	}
	if limit <= 0 || limit > MaxJoinMembers {
		limit = MaxJoinMembers
	}
	rows, err := d.QueryContext(ctx,
		`SELECT m.task_id, COALESCE(c.capability, ''), COALESCE(c.version, 0), COALESCE(c.phase, ''),
		        COALESCE(c.summary, ''), COALESCE(c.error, ''), COALESCE(c.artifacts, '[]')
		   FROM task_join_members m LEFT JOIN tasks c ON c.id = m.task_id
		  WHERE m.parent_task_id = ?
		  ORDER BY m.rowid
		  LIMIT ?`, parentTaskID, limit)
	if err != nil {
		return nil, fmt.Errorf("join members %s: %w", parentTaskID, err)
	}
	defer rows.Close()
	out := []JoinMember{}
	for rows.Next() {
		var (
			m       JoinMember
			summary string
			raw     string
		)
		if err := rows.Scan(&m.TaskID, &m.Capability, &m.Version, &m.Phase, &summary, &m.Error, &raw); err != nil {
			return nil, fmt.Errorf("join members %s: scan: %w", parentTaskID, err)
		}
		m.Summary = truncateRunes(summary, MaxJoinMemberSummaryRunes)
		m.Error = truncateRunes(m.Error, MaxJoinMemberErrorRunes)
		if raw != "" && raw != "[]" {
			if err := json.Unmarshal([]byte(raw), &m.Artifacts); err != nil {
				return nil, fmt.Errorf("join members %s: 解析 artifacts: %w", parentTaskID, err)
			}
			m.Artifacts = trimJoinArtifacts(m.Artifacts)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("join members %s: %w", parentTaskID, err)
	}
	return out, nil
}

// JoinMemberCount 返回屏障的成员总数（载荷里的 count；成员可能被 MaxJoinMembers 截断）。
func (d *DB) JoinMemberCount(ctx context.Context, parentTaskID string) (int, error) {
	if parentTaskID == "" {
		return 0, fmt.Errorf("join member count: empty parent task id")
	}
	var total int
	if err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM task_join_members WHERE parent_task_id = ?`, parentTaskID).Scan(&total); err != nil {
		return 0, fmt.Errorf("join member count %s: %w", parentTaskID, err)
	}
	return total, nil
}

func (d *DB) JoinDescendantCounts(ctx context.Context, parentTaskID string) (JoinDescendantCounts, error) {
	var out JoinDescendantCounts
	if parentTaskID == "" {
		return out, fmt.Errorf("join descendant counts: empty parent task id")
	}
	err := d.QueryRowContext(ctx,
		`WITH RECURSIVE sub(id) AS (
		    SELECT m.task_id FROM task_join_members m WHERE m.parent_task_id = ?
		    UNION
		    SELECT t.id FROM tasks t JOIN sub ON t.parent_task_id = sub.id
		  )
		  SELECT COUNT(*),
		         COALESCE(SUM(CASE WHEN c.phase = 'succeeded' THEN 1 ELSE 0 END), 0),
		         COALESCE(SUM(CASE WHEN c.phase = 'failed' THEN 1 ELSE 0 END), 0),
		         COALESCE(SUM(CASE WHEN c.phase = 'cancelled' THEN 1 ELSE 0 END), 0),
		         COALESCE(SUM(CASE WHEN c.phase = 'abandoned' THEN 1 ELSE 0 END), 0)
		    FROM sub LEFT JOIN tasks c ON c.id = sub.id`, parentTaskID).
		Scan(&out.Total, &out.Succeeded, &out.Failed, &out.Cancelled, &out.Abandoned)
	if err != nil {
		return out, fmt.Errorf("join descendant counts %s: %w", parentTaskID, err)
	}
	return out, nil
}

// SettleJoin 结算一个屏障：CAS 抢到 settled_at 的那个调用方才建下游（恰好一次）。
//
// 返回 (false, nil) = 别人已经结算过（幂等回放，不报错）；聚合任务的 id 由调用方在
// Dispatch.Tasks 里给好，这里把它记进 join_task_id 供排障。
func (d *DB) SettleJoin(ctx context.Context, in JoinSettlement) (bool, error) {
	if in.ParentTaskID == "" {
		return false, fmt.Errorf("join settle: empty parent task id")
	}
	if in.Now == 0 {
		in.Now = d.now()
	}
	if in.Dispatch.hasActions() {
		if in.Dispatch.ParentTaskID == "" {
			in.Dispatch.ParentTaskID = in.ParentTaskID
		}
		if err := prepareOutcomeDispatch(&in.Dispatch); err != nil {
			return false, err
		}
	}
	joinTaskID := sql.NullString{}
	if len(in.Dispatch.Tasks) > 0 && in.Dispatch.Tasks[0] != nil {
		joinTaskID = sql.NullString{String: in.Dispatch.Tasks[0].ID, Valid: true}
	}
	var retv0 bool
	if err := d.writeTx(ctx, "join settle", func(ex txExec) error {
		res, err := ex.execContext(ctx,
			`UPDATE task_joins SET settled_at = ?, join_task_id = ?
		  WHERE parent_task_id = ? AND settled_at IS NULL`,
			in.Now, joinTaskID, in.ParentTaskID)
		if err != nil {
			return fmt.Errorf("join settle %s: cas: %w", in.ParentTaskID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("join settle %s: rows: %w", in.ParentTaskID, err)
		}
		if n == 0 {
			retv0 = false
			return nil
		}
		if err := d.createOutcomeDispatchTx(ctx, ex.tx, in.Dispatch); err != nil {
			return err
		}
		retv0 = true
		return nil
	}); err != nil {
		return false, err
	}
	return retv0, nil
}

func (d *DB) recordJoinIntentTx(ctx context.Context, ex txExec, rec *EmitRecord, tasks []*Task, now int64) error {
	if rec.PlannedJoin == nil || len(tasks) == 0 {
		return nil
	}
	policy, toRef, scope := rec.PlannedJoin.Policy, rec.PlannedJoin.ToRef, rec.PlannedJoin.Scope
	if !protocol.IsJoinPolicy(policy) {
		return fmt.Errorf("emit %s: 扇入策略 %q 不在 %v 里", rec.TaskID, policy, protocol.JoinPolicies())
	}
	if toRef == "" {
		return fmt.Errorf("emit %s: 扇入目标为空", rec.TaskID)
	}
	if scope == "" {
		scope = "direct"
	}
	if scope != "direct" && scope != "subtree" {
		return fmt.Errorf("emit %s: 扇入范围 %q 不合法", rec.TaskID, scope)
	}
	if policy == protocol.JoinPolicyFirstSucceeded && scope == "subtree" {
		return fmt.Errorf("emit %s: first_succeeded 不支持 subtree", rec.TaskID)
	}
	parent := tasks[0]
	if _, err := ex.execContext(ctx,
		`INSERT INTO task_joins (parent_task_id, namespace_id, trace_id, policy, to_ref, scope, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(parent_task_id) DO UPDATE SET
		     policy = excluded.policy,
		     to_ref = excluded.to_ref,
		     scope = excluded.scope
		 WHERE task_joins.settled_at IS NULL`,
		rec.TaskID, parent.NamespaceID, parent.TraceID, policy, toRef, scope, now); err != nil {
		return fmt.Errorf("emit %s: 写扇入意图: %w", rec.TaskID, err)
	}
	for _, task := range tasks {
		if _, err := ex.execContext(ctx,
			`INSERT INTO task_join_members (parent_task_id, task_id) VALUES (?, ?)
			 ON CONFLICT(parent_task_id, task_id) DO NOTHING`, rec.TaskID, task.ID); err != nil {
			return fmt.Errorf("emit %s: 写扇入成员 %s: %w", rec.TaskID, task.ID, err)
		}
	}
	return nil
}

// CoarsenJoinMember 按 level 逐级去掉成员细节（0 = 全量，MaxJoinCoarsenLevel = 只留身份与相位）。
//
// 阶梯顺序就是「对汇总方最不重要的先丢」：产物引用 → 原始错误 → 摘要。
// 调用方（route.joinPayload）按总字节预算选档，所以屏障永远派得出去。
func CoarsenJoinMember(m JoinMember, level int) JoinMember {
	out := m
	if level >= 1 {
		out.Artifacts = nil
	}
	if level >= 2 {
		out.Error = ""
	}
	if level >= 3 {
		out.Summary = ""
	}
	return out
}

func trimJoinArtifacts(artifacts []protocol.TaskArtifact) []protocol.TaskArtifact {
	if len(artifacts) == 0 {
		return nil
	}
	if len(artifacts) > MaxJoinMemberArtifacts {
		artifacts = artifacts[:MaxJoinMemberArtifacts]
	}
	out := make([]protocol.TaskArtifact, len(artifacts))
	for i, a := range artifacts {
		out[i] = protocol.TaskArtifact{Path: truncateRunes(a.Path, MaxJoinMemberPathRunes), SHA256: a.SHA256}
	}
	return out
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}
