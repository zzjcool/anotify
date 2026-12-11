package route

import (
	"encoding/json"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// 派发预算（CONTRACT.md A7）：环合法，兜底是 depth >= max_hops 与 trace 任务数 >= budget。
func chain(t *testing.T, db *store.DB, ns *store.Namespace, traceID string, capability *store.CapabilityVersion, depth int) *store.Task {
	t.Helper()
	parent := ""
	var leaf *store.Task
	for i := 1; i <= depth; i++ {
		task := &store.Task{
			NamespaceID: ns.ID, TraceID: traceID,
			CapabilityID: capability.ID, Capability: capability.Name,
			Version: capability.Version, Digest: capability.Digest,
			Params: json.RawMessage(`{}`),
		}
		if parent != "" {
			p := parent
			task.ParentTaskID = &p
		}
		if err := db.CreateTasks(testCtx(), []*store.Task{task}); err != nil {
			t.Fatalf("建链第 %d 层: %v", i, err)
		}
		parent = task.ID
		leaf = task
	}
	return leaf
}

func declareSlots(t *testing.T, db *store.DB, node *store.Node, count int) {
	t.Helper()
	cfg, err := db.GetNodeConfig(testCtx(), node.ID)
	if err != nil {
		t.Fatalf("读节点配置: %v", err)
	}
	cfg.Limits = map[string]any{"total": count, "perCapability": map[string]any{"*": count}}
	if err := db.PutNodeConfig(testCtx(), cfg); err != nil {
		t.Fatalf("抬机器总量预算: %v", err)
	}
	typed, err := store.TypedMachineLimits(cfg.Limits)
	if err != nil {
		t.Fatalf("typed limits: %v", err)
	}
	hash, err := protocol.MachineConfigHash(cfg.Vars, typed)
	if err != nil {
		t.Fatalf("machine config hash: %v", err)
	}
	if err := db.RecordApplied(testCtx(), node.ID, cfg.Revision, hash); err != nil {
		t.Fatalf("record applied: %v", err)
	}
	specs := make([]store.InstanceSpec, 0, count)
	for i := 0; i < count; i++ {
		specs = append(specs, store.InstanceSpec{Slot: i})
	}
	if _, err := db.UpsertInstances(testCtx(), node.ID, specs); err != nil {
		t.Fatalf("申报槽位: %v", err)
	}
}

func runTask(t *testing.T, db *store.DB, task *store.Task, node *store.Node, tokenHash string, slot int) store.EmitAuth {
	t.Helper()
	assignmentID := "asg_" + task.ID
	if err := db.AssignTaskAt(testCtx(), task.ID, node.ID, assignmentID, 1, store.Now()); err != nil {
		t.Fatalf("记派发候选: %v", err)
	}
	leaseID, attemptToken, _, _, _, err := db.GrantLeaseAuthorized(testCtx(),
		store.NodeAuthorization{NodeID: node.ID, NodeTokenHash: tokenHash},
		task.ID, assignmentID, 1, slot, store.Now())
	if err != nil {
		t.Fatalf("授予租约: %v", err)
	}
	return store.EmitAuth{
		TaskID: task.ID, NodeID: node.ID, NodeTokenHash: tokenHash,
		Attempt: 1, LeaseID: leaseID, AttemptToken: attemptToken, Now: store.Now(),
	}
}

// TestEmitCycleSecondLapWithinBudget ①：a → b → a 能建，第二圈真的跑（预算内）。
func TestEmitCycleSecondLapWithinBudget(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "a-cap", 1, capOpts{Next: []string{"b-cap"}, MaxPerNode: 4})
	testCapability(t, db, ns.ID, "b-cap", 1, capOpts{Next: []string{"a-cap"}, MaxPerNode: 4})
	node, token := testNode(t, db)
	tokenHash := store.HashNodeToken(token)
	declareSlots(t, db, node, 2)
	router := New(db)

	root := chain(t, db, ns, "trace-cycle", mustCapability(t, db, ns.ID, "a-cap"), 1)
	first, err := router.Emit(testCtx(), EmitInput{
		Auth: runTask(t, db, root, node, tokenHash, 0), To: "b-cap", Data: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("第一圈 emit: %v", err)
	}
	if first.Response.TaskID == nil || first.Response.Pruned != nil {
		t.Fatalf("第一圈必须建任务: %+v", first.Response)
	}
	child, err := db.GetTask(testCtx(), ns.ID, *first.Response.TaskID)
	if err != nil {
		t.Fatalf("读子任务: %v", err)
	}

	second, err := router.Emit(testCtx(), EmitInput{
		Auth: runTask(t, db, child, node, tokenHash, 1), To: "a-cap", Data: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("第二圈 emit（回到 a-cap）: %v", err)
	}
	if second.Response.TaskID == nil || second.Response.Pruned != nil {
		t.Fatalf("第二圈必须也建任务（环合法）: %+v", second.Response)
	}
	if second.Response.To != "a-cap" {
		t.Fatalf("第二圈目标 = %q，want a-cap", second.Response.To)
	}
	depth, err := db.AncestorDepth(testCtx(), ns.ID, *second.Response.TaskID)
	if err != nil || depth != 3 {
		t.Fatalf("第二圈任务的深度 = %d（err=%v），want 3", depth, err)
	}
}

// TestEmitMaxHopsPrunesAtBoundary ②：depth >= max_hops 剪 max_hops，且差一格仍放行。
func TestEmitMaxHopsPrunesAtBoundary(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "loop", 1, capOpts{Next: []string{"loop"}, MaxPerNode: 4})
	node, token := testNode(t, db)
	tokenHash := store.HashNodeToken(token)
	declareSlots(t, db, node, 2)
	router := New(db).WithBudget(Budget{MaxHops: 3, TraceTaskBudget: 100})
	loop := mustCapability(t, db, ns.ID, "loop")

	shallow := chain(t, db, ns, "trace-hop-ok", loop, 1)
	ok, err := router.Emit(testCtx(), EmitInput{
		Auth: runTask(t, db, shallow, node, tokenHash, 0), To: "loop", Data: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	if ok.Response.TaskID == nil || ok.Response.Pruned != nil {
		t.Fatalf("depth 2 < max_hops 3 必须放行: %+v", ok.Response)
	}

	deep := chain(t, db, ns, "trace-hop-prune", loop, 2)
	before, err := db.CountTasksByTrace(testCtx(), ns.ID, "trace-hop-prune")
	if err != nil || before != 2 {
		t.Fatalf("剪枝前 trace 任务数 = %d（err=%v），want 2", before, err)
	}
	pruned, err := router.Emit(testCtx(), EmitInput{
		Auth: runTask(t, db, deep, node, tokenHash, 1), To: "loop", Data: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("超预算的 emit 不是 4xx: %v", err)
	}
	if pruned.Response.Pruned == nil || pruned.Response.Pruned.Reason != protocol.ReasonMaxHops {
		t.Fatalf("剪枝原因 = %+v，want max_hops", pruned.Response.Pruned)
	}
	if pruned.Response.TaskID != nil {
		t.Fatalf("剪枝回执不许带 taskId: %q", *pruned.Response.TaskID)
	}
	if pruned.Response.EventID == "" {
		t.Fatal("剪枝回执必须带真实 eventId")
	}
	after, err := db.CountTasksByTrace(testCtx(), ns.ID, "trace-hop-prune")
	if err != nil || after != before {
		t.Fatalf("剪枝后 trace 任务数 = %d（err=%v），want 仍 %d", after, err, before)
	}
	var traced int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE trace_id = ? AND source = 'route' AND type = ?`,
		"trace-hop-prune", protocol.ReasonMaxHops).Scan(&traced); err != nil {
		t.Fatalf("统计剪枝事件: %v", err)
	}
	if traced != 1 {
		t.Fatalf("max_hops 留痕行数 = %d，want 1", traced)
	}
}

// TestEmitTraceBudgetPrunes ③：同 trace 任务数 >= budget 剪 budget。
func TestEmitTraceBudgetPrunes(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "loop", 1, capOpts{Next: []string{"loop"}, MaxPerNode: 4})
	node, token := testNode(t, db)
	tokenHash := store.HashNodeToken(token)
	declareSlots(t, db, node, 2)
	router := New(db).WithBudget(Budget{MaxHops: 100, TraceTaskBudget: 3})
	loop := mustCapability(t, db, ns.ID, "loop")

	room := chain(t, db, ns, "trace-budget-ok", loop, 2)
	ok, err := router.Emit(testCtx(), EmitInput{
		Auth: runTask(t, db, room, node, tokenHash, 0), To: "loop", Data: json.RawMessage(`{}`),
	})
	if err != nil || ok.Response.TaskID == nil {
		t.Fatalf("2 < budget 3 必须放行: %+v err=%v", ok.Response, err)
	}

	full := chain(t, db, ns, "trace-budget-prune", loop, 3)
	pruned, err := router.Emit(testCtx(), EmitInput{
		Auth: runTask(t, db, full, node, tokenHash, 1), To: "loop", Data: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("超预算的 emit 不是 4xx: %v", err)
	}
	if pruned.Response.Pruned == nil || pruned.Response.Pruned.Reason != protocol.ReasonBudget {
		t.Fatalf("剪枝原因 = %+v，want budget", pruned.Response.Pruned)
	}
	if pruned.Response.TaskID != nil {
		t.Fatalf("剪枝回执不许带 taskId: %q", *pruned.Response.TaskID)
	}
}

// TestBudgetHopWinsAndOnlyOneReason 两者都命中时只留 hop（一次派发一条原因）。
func TestBudgetHopWinsAndOnlyOneReason(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "loop", 1, capOpts{Next: []string{"loop"}, MaxPerNode: 4})
	loop := mustCapability(t, db, ns.ID, "loop")
	parent := chain(t, db, ns, "trace-both", loop, 2)
	router := New(db).WithBudget(Budget{MaxHops: 2, TraceTaskBudget: 1})

	plan, err := router.PlanFromEmit(testCtx(), parent, "loop", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("PlanFromEmit: %v", err)
	}
	if len(plan.Pruned) != 1 || plan.Pruned[0].Reason != protocol.ReasonMaxHops {
		t.Fatalf("两个预算都命中时只留 hop，得到 %+v", plan.Pruned)
	}
	if len(plan.Ready()) != 0 || len(plan.Targets) != 0 {
		t.Fatalf("剪枝计划不许留 target: ready=%d targets=%d", len(plan.Ready()), len(plan.Targets))
	}
}

// TestBudgetDoesNotPruneLegalChain ④ 反例：只走一圈、深度远小于预算的链不许被剪（防「同名就剪」复活）。
func TestBudgetDoesNotPruneLegalChain(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "review", 1, capOpts{Next: []string{"fix"}, MaxPerNode: 4})
	testCapability(t, db, ns.ID, "fix", 1, capOpts{Next: []string{"review"}, MaxPerNode: 4})
	node, token := testNode(t, db)
	tokenHash := store.HashNodeToken(token)
	declareSlots(t, db, node, 2)
	router := New(db)

	root := chain(t, db, ns, "trace-once", mustCapability(t, db, ns.ID, "review"), 1)
	first, err := router.Emit(testCtx(), EmitInput{
		Auth: runTask(t, db, root, node, tokenHash, 0), To: "fix", Data: json.RawMessage(`{}`),
	})
	if err != nil || first.Response.TaskID == nil {
		t.Fatalf("第一跳必须建任务: %+v err=%v", first.Response, err)
	}
	child, err := db.GetTask(testCtx(), ns.ID, *first.Response.TaskID)
	if err != nil {
		t.Fatalf("读子任务: %v", err)
	}
	// 环回到 review（第二圈）默认预算下必放行。
	second, err := router.Emit(testCtx(), EmitInput{
		Auth: runTask(t, db, child, node, tokenHash, 1), To: "review", Data: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("回到 review 的 emit: %v", err)
	}
	if second.Response.Pruned != nil || second.Response.TaskID == nil {
		t.Fatalf("合法环不许被剪: %+v", second.Response)
	}
}

// TestPlanFromOutcomeUsesSameBudget 判决结局是第三条建任务路径，也走同一份判定。
func TestPlanFromOutcomeUsesSameBudget(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "loop", 1, capOpts{Next: []string{"loop"}, MaxPerNode: 4})
	loop := mustCapability(t, db, ns.ID, "loop")
	parent := chain(t, db, ns, "trace-outcome-budget", loop, 2)
	parent.Outcomes = json.RawMessage(`{"done":[{"capability":"loop"}]}`)
	router := New(db).WithBudget(Budget{MaxHops: 2, TraceTaskBudget: 100})

	plan, err := router.PlanFromOutcome(testCtx(), parent, &store.Decision{Outcome: "done"})
	if err != nil {
		t.Fatalf("PlanFromOutcome: %v", err)
	}
	if len(plan.Pruned) != 1 || plan.Pruned[0].Reason != protocol.ReasonMaxHops {
		t.Fatalf("结局派发也要判预算，得到 %+v", plan.Pruned)
	}
}

func mustCapability(t *testing.T, db *store.DB, namespaceID, name string) *store.CapabilityVersion {
	t.Helper()
	c, err := db.GetCapability(testCtx(), namespaceID, name, 1)
	if err != nil {
		t.Fatalf("读能力 %s: %v", name, err)
	}
	return c
}

// TestPlanFromFallbackSpendsClosingQuotaOnMaxHops：深度刚好等于 max_hops 的失败兜底要多一档收尾配额。
func TestPlanFromFallbackSpendsClosingQuotaOnMaxHops(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "loop", 1, capOpts{Next: []string{"loop"}, MaxPerNode: 4})
	loop := mustCapability(t, db, ns.ID, "loop")
	router := New(db).WithBudget(Budget{MaxHops: 3, TraceTaskBudget: 100})
	parent := chain(t, db, ns, "trace-fb-hop", loop, 2)

	plain, err := router.PlanFromEmit(testCtx(), parent, "loop", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("PlanFromEmit: %v", err)
	}
	if len(plain.Pruned) != 1 || plain.Pruned[0].Reason != protocol.ReasonMaxHops {
		t.Fatalf("普通 emit 在 depth == max_hops 时必须剪成 max_hops，得到 %+v", plain.Pruned)
	}

	fallback, err := router.PlanFromFallback(testCtx(), parent, "loop", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("PlanFromFallback: %v", err)
	}
	if len(fallback.Pruned) != 0 || len(fallback.Ready()) != 1 {
		t.Fatalf("兜底必须拿到收尾配额建出收尾任务，得到 pruned=%+v ready=%d", fallback.Pruned, len(fallback.Ready()))
	}
}

// TestPlanFromFallbackSpendsClosingQuotaOnTraceBudget：trace 任务数到顶时兜底仍派一次，配额用完即收。
func TestPlanFromFallbackSpendsClosingQuotaOnTraceBudget(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "loop", 1, capOpts{Next: []string{"loop"}, MaxPerNode: 4})
	loop := mustCapability(t, db, ns.ID, "loop")
	router := New(db).WithBudget(Budget{MaxHops: 100, TraceTaskBudget: 3})
	parent := chain(t, db, ns, "trace-fb-budget", loop, 3)

	plain, err := router.PlanFromEmit(testCtx(), parent, "loop", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("PlanFromEmit: %v", err)
	}
	if len(plain.Pruned) != 1 || plain.Pruned[0].Reason != protocol.ReasonBudget {
		t.Fatalf("普通 emit 在任务数 == budget 时必须剪成 budget，得到 %+v", plain.Pruned)
	}

	fallback, err := router.PlanFromFallback(testCtx(), parent, "loop", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("PlanFromFallback: %v", err)
	}
	if len(fallback.Pruned) != 0 || len(fallback.Ready()) != 1 {
		t.Fatalf("兜底必须拿到收尾配额，得到 pruned=%+v ready=%d", fallback.Pruned, len(fallback.Ready()))
	}
	if err := db.CreateTasks(testCtx(), fallback.Tasks(parent.ID)); err != nil {
		t.Fatalf("落兜底任务: %v", err)
	}

	spent, err := router.PlanFromFallback(testCtx(), parent, "loop", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("PlanFromFallback: %v", err)
	}
	if len(spent.Pruned) != 1 || spent.Pruned[0].Reason != protocol.ReasonBudget {
		t.Fatalf("配额用过之后必须重新被 budget 剪，得到 %+v", spent.Pruned)
	}
}

func TestAncestorDepthTerminatesOnCyclicAndDeepChains(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "loop", 1, capOpts{Next: []string{"loop"}, MaxPerNode: 4})
	loop := mustCapability(t, db, ns.ID, "loop")
	const ancestorDepthCap = 64

	cyclic := func(t *testing.T) *store.Task {
		t.Helper()
		a := chain(t, db, ns, "trace-depth-cycle", loop, 1)
		b := chain(t, db, ns, "trace-depth-cycle", loop, 1)
		if _, err := db.Exec(`UPDATE tasks SET parent_task_id = ? WHERE id = ?`, b.ID, a.ID); err != nil {
			t.Fatalf("造环 a→b: %v", err)
		}
		if _, err := db.Exec(`UPDATE tasks SET parent_task_id = ? WHERE id = ?`, a.ID, b.ID); err != nil {
			t.Fatalf("造环 b→a: %v", err)
		}
		return a
	}

	t.Run("cycle", func(t *testing.T) {
		head := cyclic(t)
		depth, err := db.AncestorDepth(testCtx(), ns.ID, head.ID)
		if err != nil {
			t.Fatalf("环上的祖先深度: %v", err)
		}
		if depth <= DefaultMaxHops || depth > ancestorDepthCap {
			t.Fatalf("环上的祖先深度 = %d，want %d < depth ≤ %d（递归真的走进环里，且必须被上限截住并返回）",
				depth, DefaultMaxHops, ancestorDepthCap)
		}
	})

	t.Run("deep-chain", func(t *testing.T) {
		leaf := chain(t, db, ns, "trace-depth-deep", loop, 70)
		if leaf.ID == "" {
			t.Fatal("深链没有建出叶子")
		}
		depth, err := db.AncestorDepth(testCtx(), ns.ID, leaf.ID)
		if err != nil {
			t.Fatalf("深链的祖先深度: %v", err)
		}
		if depth <= DefaultMaxHops || depth > ancestorDepthCap {
			t.Fatalf("70 层深链的祖先深度 = %d，want %d < depth ≤ %d", depth, DefaultMaxHops, ancestorDepthCap)
		}
	})

	t.Run("router-prunes", func(t *testing.T) {
		head := cyclic(t)
		router := New(db).WithBudget(Budget{MaxHops: DefaultMaxHops, TraceTaskBudget: DefaultTraceTaskBudget})
		plan, err := router.PlanFromEmit(testCtx(), head, "loop", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("环上的 PlanFromEmit: %v", err)
		}
		if len(plan.Pruned) != 1 || plan.Pruned[0].Reason != protocol.ReasonMaxHops {
			t.Fatalf("环上的派发必须以 max_hops 剪掉，得到 %+v", plan.Pruned)
		}
		if len(plan.Ready()) != 0 || len(plan.Targets) != 0 {
			t.Fatalf("剪掉的派发不许留 target: ready=%d targets=%d", len(plan.Ready()), len(plan.Targets))
		}
	})
}
