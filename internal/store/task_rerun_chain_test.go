package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func seedChainTask(t *testing.T, db *DB, ns, capID, traceID, rerunOf string, createdAt int64) *Task {
	t.Helper()
	task := &Task{
		NamespaceID:  ns,
		TraceID:      traceID,
		CapabilityID: capID,
		Capability:   "pr-check",
		Version:      1,
		Digest:       "sha256:chain-v1",
		Params:       json.RawMessage(`{"number":99}`),
		Phase:        TaskPending,
		CreatedAt:    createdAt,
		RerunOf:      rerunOf,
	}
	if err := db.CreateTasks(context.Background(), []*Task{task}); err != nil {
		t.Fatalf("seed chain task: %v", err)
	}
	return task
}

func TestRerunAttemptIndexesWalkChain(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ns, _ := newTestNS(t, db)
	capID := seedRerunCapability(t, db, ns, "pr-check", 1, "sha256:chain-v1")

	base := Now()
	first := seedChainTask(t, db, ns, capID, "trace_chain", "", base)
	second := seedChainTask(t, db, ns, capID, "trace_chain", first.ID, base+1)
	third := seedChainTask(t, db, ns, capID, "trace_chain", second.ID, base+2)
	other := seedChainTask(t, db, ns, capID, "trace_other", "", base+3)

	got, err := db.RerunAttemptIndexes(ctx, ns, []string{first.ID, second.ID, third.ID, other.ID, "tsk_missing"})
	if err != nil {
		t.Fatalf("rerun attempt indexes: %v", err)
	}
	want := map[string]int{first.ID: 1, second.ID: 2, third.ID: 3, other.ID: 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("attempt 序号 = %v, want %v（同一批里原任务的序号不能被自己子任务的链长盖掉）", got, want)
	}

	chain, err := db.RerunAttemptIndexes(ctx, ns, []string{third.ID})
	if err != nil {
		t.Fatalf("rerun attempt indexes (single): %v", err)
	}
	if chain[third.ID] != 3 {
		t.Fatalf("单取第三条 = %d, want 3", chain[third.ID])
	}

	if _, err := db.RerunAttemptIndexes(ctx, AllNamespaces, []string{first.ID}); !errors.Is(err, ErrNamespaceRequired) {
		t.Fatalf("AllNamespaces err = %v, want ErrNamespaceRequired", err)
	}
	empty, err := db.RerunAttemptIndexes(ctx, ns, nil)
	if err != nil {
		t.Fatalf("rerun attempt indexes (empty): %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("空入参 = %v, want 空 map（不是 nil）", empty)
	}
}

// TestRelatedRerunTracesEdgeQueryPlan 钉住边表查询的计划（#880 review）：trace 页每开一次
// 就跑一遍 RelatedRerunTraces，而它的边表查询曾经是整表扫 tasks——代价跟命名空间任务
// 行数走（实测 100k 行、1 条边 = 33.4ms），跟注释声称的「跟边数走」不符。迁移块 28 的
// 部分索引 idx_tasks_rerun_of 让它回到 O(边数)。
//
// 为什么必须 ANALYZE（与 TestObservedCountsQueryPlan 同一个理由）：没有 sqlite_stat1 时
// 规划器对部分索引的估值可能退化成 `SCAN tasks`，那样的断言是假绿。
func TestRelatedRerunTracesEdgeQueryPlan(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ns, _ := newTestNS(t, db)
	capID := seedRerunCapability(t, db, ns, "pr-check", 1, "sha256:plan-chain-v1")

	// 真实形状：一个命名空间里任务行远多于重跑边（人工重跑是低频事实）。
	base := Now()
	seq := 0
	var lastChain *Task
	const rows = 600
	for i := 0; i < rows; i++ {
		seq++
		rerunOf := ""
		if lastChain != nil && i%200 == 0 {
			rerunOf = lastChain.ID
		}
		task := seedChainTask(t, db, ns, capID, fmt.Sprintf("trc_plan_%04d", seq), rerunOf, base+int64(i))
		lastChain = task
	}
	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	var stat string
	if err := db.QueryRow(`SELECT stat FROM sqlite_stat1 WHERE tbl = 'tasks' AND idx = 'idx_tasks_rerun_of'`).
		Scan(&stat); err != nil {
		t.Fatalf("sqlite_stat1 里没有 idx_tasks_rerun_of 的统计: %v", err)
	}
	t.Logf("sqlite_stat1[idx_tasks_rerun_of] = %s", stat)

	plan := strings.Join(explainQueryPlan(t, db, relatedRerunEdgesSQL, ns), "\n")
	t.Logf("EXPLAIN QUERY PLAN（rerun 边）:\n%s", plan)
	if strings.Contains(plan, "SCAN tasks") {
		t.Errorf("rerun 边表查询出现 `SCAN tasks`（代价跟任务行数走）:\n%s", plan)
	}
	if !strings.Contains(plan, "idx_tasks_rerun_of") {
		t.Errorf("rerun 边表查询没有走 idx_tasks_rerun_of:\n%s", plan)
	}

	// 族谱上其它路径也不能回退：种子按 (namespace_id, trace_id) 走 idx_tasks_trace，
	// 递归的两跳都是主键查找。
	chainPlan := strings.Join(explainQueryPlan(t, db, rerunAttemptIndexesSQL,
		ns, `["tsk_plan_missing"]`, ns, maxAncestorDepth), "\n")
	t.Logf("EXPLAIN QUERY PLAN（attempt 序号 CTE）:\n%s", chainPlan)
	if strings.Contains(chainPlan, "SCAN tasks") {
		t.Errorf("attempt 序号 CTE 出现 `SCAN tasks`:\n%s", chainPlan)
	}
	// 递归步必须按主键走（不带 namespace_id 的索引扇出）——每一次上溯只碰一行。
	if strings.Contains(chainPlan, "idx_tasks_rerun_of") {
		t.Errorf("attempt 序号 CTE 的上溯又按命名空间扫索引了（代价跟边数×跳数走）:\n%s", chainPlan)
	}

	got, err := db.RelatedRerunTraces(ctx, ns, "trc_plan_0200")
	if err != nil {
		t.Fatalf("related rerun traces: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("计划用例里的链条没接上：relatedTraces 为空")
	}
}

// #880 现场形状：同一次修复的 3 轮尝试落在 3 条 trace 里（旧数据不迁移，靠指针看全）。
func TestRelatedRerunTracesFollowsScatteredHistory(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ns, _ := newTestNS(t, db)
	capID := seedRerunCapability(t, db, ns, "pr-check", 1, "sha256:scatter-v1")

	base := Now()
	first := seedChainTask(t, db, ns, capID, "trace_old_1", "", base)
	second := seedChainTask(t, db, ns, capID, "trace_old_2", first.ID, base+1)
	seedChainTask(t, db, ns, capID, "trace_old_3", second.ID, base+2)
	seedChainTask(t, db, ns, capID, "trace_unrelated", "", base+3)

	cases := []struct {
		trace string
		want  []string
	}{
		{trace: "trace_old_1", want: []string{"trace_old_2", "trace_old_3"}},
		{trace: "trace_old_2", want: []string{"trace_old_1", "trace_old_3"}},
		{trace: "trace_old_3", want: []string{"trace_old_1", "trace_old_2"}},
		{trace: "trace_unrelated", want: []string{}},
		{trace: "trace_missing", want: []string{}},
	}
	for _, c := range cases {
		got, err := db.RelatedRerunTraces(ctx, ns, c.trace)
		if err != nil {
			t.Fatalf("related rerun traces(%s): %v", c.trace, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("related rerun traces(%s) = %v, want %v", c.trace, got, c.want)
		}
	}

	sameTrace := seedChainTask(t, db, ns, capID, "trace_new", "", base+4)
	seedChainTask(t, db, ns, capID, "trace_new", sameTrace.ID, base+5)
	got, err := db.RelatedRerunTraces(ctx, ns, "trace_new")
	if err != nil {
		t.Fatalf("related rerun traces(trace_new): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("同 trace 内重跑的关联 trace = %v, want []", got)
	}

	if _, err := db.RelatedRerunTraces(ctx, AllNamespaces, "trace_old_1"); !errors.Is(err, ErrNamespaceRequired) {
		t.Fatalf("AllNamespaces err = %v, want ErrNamespaceRequired", err)
	}
	if _, err := db.RelatedRerunTraces(ctx, ns, ""); err == nil {
		t.Fatal("空 trace id 却查出了关联 trace")
	}
	if _, err := db.RelatedRerunTraces(ctx, "ns_missing", "trace_old_1"); err != nil {
		t.Fatalf("未知命名空间 err = %v, want nil + 空列表", err)
	}
}

func TestRerunAttemptIndexesFork(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ns, _ := newTestNS(t, db)
	capID := seedRerunCapability(t, db, ns, "pr-check", 1, "sha256:fork-v1")

	base := Now()
	first := seedChainTask(t, db, ns, capID, "trace_fork", "", base)
	second := seedChainTask(t, db, ns, capID, "trace_fork", first.ID, base+1)
	fork := seedChainTask(t, db, ns, capID, "trace_fork", first.ID, base+2)
	third := seedChainTask(t, db, ns, capID, "trace_fork", second.ID, base+3)

	got, err := db.RerunAttemptIndexes(ctx, ns, []string{first.ID, second.ID, fork.ID, third.ID})
	if err != nil {
		t.Fatalf("rerun attempt indexes: %v", err)
	}
	want := map[string]int{first.ID: 1, second.ID: 2, fork.ID: 2, third.ID: 3}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("分叉序号 = %v, want %v（同父的两条重跑并列第 2 轮）", got, want)
	}
}

func TestRerunAttemptIndexesAfterAncestorReclaim(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ns, _ := newTestNS(t, db)
	capID := seedRerunCapability(t, db, ns, "pr-check", 1, "sha256:reclaim-v1")

	base := Now()
	first := seedChainTask(t, db, ns, capID, "trace_reclaim", "", base)
	second := seedChainTask(t, db, ns, capID, "trace_reclaim", first.ID, base+1)
	third := seedChainTask(t, db, ns, capID, "trace_reclaim", second.ID, base+2)
	fourth := seedChainTask(t, db, ns, capID, "trace_reclaim", third.ID, base+3)

	indexes := func(ids ...string) map[string]int {
		t.Helper()
		got, err := db.RerunAttemptIndexes(ctx, ns, ids)
		if err != nil {
			t.Fatalf("rerun attempt indexes: %v", err)
		}
		return got
	}

	mustExec(t, db, `DELETE FROM tasks WHERE id = ?`, second.ID)
	got := indexes(first.ID, third.ID, fourth.ID)
	want := map[string]int{first.ID: 1, third.ID: 1, fourth.ID: 2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("中间行回收后序号 = %v, want %v（悬空边不计入）", got, want)
	}

	mustExec(t, db, `DELETE FROM tasks WHERE id = ?`, first.ID)
	got = indexes(third.ID, fourth.ID)
	want = map[string]int{third.ID: 1, fourth.ID: 2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("根回收后序号 = %v, want %v", got, want)
	}

	mustExec(t, db, `DELETE FROM tasks WHERE id = ?`, third.ID)
	got = indexes(fourth.ID)
	if got[fourth.ID] != 1 {
		t.Fatalf("孤立尾行序号 = %d, want 1", got[fourth.ID])
	}
}
