<!-- snapshot-doc: 2026-12-15 #798 交付时的定格（判据、边界与四条变异输出的原样截取；数字只属于本文这一次交付） -->

# #798 · 槽位账本的两处反向缺陷（pending 自死锁 + 终态零宽限提前释槽）

分支 `pi-subagent/issue-798-r1`（base `origin/main` @ `389bba09`）。改动面只有 store 的槽位/预算/收敛逻辑 +
ws 的一条 memo 失效调用；wire、OpenAPI、`schema.sql` 一字未动。

## 1. issue 的两处缺陷（核对后确认）

### 1.1 单节点 pending 任务被自己的旧 attempt 卡死

`recoverOne` 的重排分支（`internal/store/task.go:1230-1237`）刻意**不写** `reaped_at`：旧进程可能还在跑。
代价是这一格保持占用，只能等节点的事实（`ReclaimStaleSlots` 的 idle 观测），或终态收敛（`ConvergeTerminalLedgers`）。

`pending`（重排后的任务）三者都不覆盖：

- `ConvergeTerminalLedgers` 只认终态（`internal/store/ledger_converge.go`）；
- `DeleteExpiredTasks` 只删终态（`internal/store/retention.go:186-198`）；
- 节点侧 `ReclaimStaleSlots` / `ReclaimLostExecutions` 要等节点报「这一格空闲」——观测在重排之前到达、
  或 `updated_at` 比观测新、或节点换了槽，这一格就永远留在中枢账本里。

于是 `GrantLeaseAuthorized` 每次都撞在自己那条旧 attempt 上：

- 预算层：`budgetBusyOn` 的 `countUnreaped` 把**本任务自己的** `reaped_at IS NULL` attempt 也算成占用，
  单槽节点（`limits.total=1`）或 `maxPerNode=1` 的能力下 `used+1 > limit` 恒成立；
- 槽层：就算预算过关，`bindSlotOn` 的 CAS 也不许节点回报的那一格被「未回收的占用」抢。

两条一起 = 每 5~60s 退避重派一次、永远 `slot_unavailable`。issue 的「`reaped_at IS NULL` 旧 attempt
永久死锁」在单槽现场是**槽层 + 预算层双重**卡死，只放宽预算不够。

### 1.2 终态任务零宽限释槽

`ConvergeTerminalLedgers` 的旧判据 `(cancel_requested_at IS NULL OR cancel_requested_at <= now - 600)`
对「没有取消请求的终态」（`max_attempts_exceeded` / `dispatch_unreachable` / 节点直接报结果）**零宽限**：
下一轮巡检（≤30s）就补 `reaped_at` + 清 `busy_*`，而没有任何事实证明旧进程已退出。

## 2. 改动

### 2.1 打破自死锁：`replaceSupersededSlotOn`（`internal/store/node.go`）

grant 事务在算预算**之前**先做一次收敛：节点刚发来 `task.accept`，而 accept 的前提是它自己的槽账本
（`cmd/anode/internal/runner/runner.go:941` `acquireSlotLocked`）真的拿到了这一格并登了任务——
**这一格上不可能还有本任务旧一代的进程**。判据收得很紧：

```
node_instances(node_id, slot, alive=1) 的 busy_task == 本任务
  且 busy_lease_id <> ''
  且 0 < busy_attempt < nextAttempt
  且 task_attempts 那一行是 requeued、reaped_at IS NULL、node/lease/instance 三项都对得上
```

命中就 `reapAttemptOn(..., ReclaimReasonSlotAccept)`（`reclaim_reason='node_slot_accept'`）：写 `reaped_at`、
按 `(busy_task, busy_attempt)` 精确释槽，然后照常走预算 → `bindSlotOn`。

**只碰同一个 task 的更小 attempt**：别的任务挂在同一格上的绑定一律留给节点 idle 事实
（`node_lost_execution`）——那需要节点明确申报这一格空闲，不是「它被派了新活」能推出的。
`TestGrantDoesNotReapAnotherTasksSlotBinding` 钉住这条边界（被拒 + 占用者 attempt 一字不动）。

**为什么不写错的另一个方向**：不放宽预算（不把本任务旧 attempt 从 `countUnreaped` 里减掉）。
减掉它是「用一个计数上的宽容换活性」，代价是 `maxPerNode` / `limits.total` 对 Retry 幽灵失效；
而 accept 是**物理事实**：节点锁到了这一格，本来就该按这一格记账。所以预算口径一个字没改。

### 2.2 终态收敛宽限统一（`internal/store/ledger_converge.go`）

```
COALESCE(cancel_requested_at, finished_at, result_accepted_at, 0) <= now - terminalSlotGrace
```

锚点是「中枢知道它终态了」的最早可信时刻，三级回退都对得上一条真实写路径：

| 终态来源 | 锚点 | 写在哪 |
| --- | --- | --- |
| 取消在飞（等 `cancel.ack`） | `cancel_requested_at` | `RequestCancel` |
| `max_attempts_exceeded` / 租约用尽 / 取消终局 | `finished_at` | `finishTxGuarded`（`task.go:1375`） |
| 节点报结果（`succeeded` / `failed`） | `result_accepted_at` | `completeTaskAuthorized`（`execution_auth.go:1109`） |

为什么需要第三级：结果路径会用**节点上报的** `finished_at` 覆盖 `tasks.finished_at`，节点没报就是 NULL
（实测：`CompleteTaskAuthorized` 之后 `finished_at IS NULL`、`result_accepted_at = 中枢 now`）。
只写 `COALESCE(cancel_requested_at, finished_at, 0)` 会让这类行回退成零宽限，等于这条修复对最常见的
成功路径不生效。三级都没有的存量行仍然立即收敛（旧行为，不制造新的永远不收）。

600s 的取法与理由沿用 #682（`docs/reports/issue-682-terminal-ledger-converge.md`）：巡检间隔 30s 的 20 倍，
远大于 TERM→KILL 的 5s 与结果上报窗口；它只影响「ack / idle 永远不会再来」的病态行。

### 2.3 `releaseSlotBindingOn` 收紧（`internal/store/node.go`）

`AND (busy_attempt = ? OR busy_attempt = 0)` → `AND busy_attempt = ?`。

那条兜底的本意是「没有 attempt 身份的遗留行」也能被带 attempt 的回收清掉，但它同时允许 attempt N 清掉
一条 `busy_attempt=0` 的行——即「谁都能放这一格」。v4 的 grant 不会产生这种行（每条占用都绑具体 attempt，
`bindSlotOn` 两个分支都写 attempt），所以收紧后**所有**调用点的 in-code 身份都仍然精确匹配：
`node.go` 的 idle / lost-execution 用槽行自己的 `busy_attempt`、`task_attempt.go` 的 reap/finish 用
attempt 行自己的 attempt。`TestReleaseSlotNeedsExactAttemptIdentity` 钉住新边界（attempt 对不上不动行，
`attempt=0` 的「不带身份」释放仍按 `(instance, task)` 生效）。

### 2.4 预算按物理槽去重（`internal/store/execution_auth.go`）

`countUnreaped` 从 `COUNT(*)` 改成按物理槽去重（`instance_id` → `slot` → `task:attempt` 回退）。
同一格上的多行未回收 attempt（A→B→A 弹回同一格、或记账残留）只算一格：一行 attempt 是「一条执行」，
同槽并存两行不是「两格容量用完」。终态任务仍然整体排除（#660）。

### 2.5 `DispatchBudgetMemo.InvalidateNode`（`execution_auth.go` + `internal/ws/hub.go`）

issue 的「memo.real 不随本轮 grant 增量更新」：一轮 `DispatchOnce` 里向某台节点派出一单之后，它随时可能
把这一单落成真实的未回收执行（accept → grant 在别的 goroutine），继续用旧计数就是向已满节点超发候选。
`InvalidateNode` 只丢掉该节点的 real 缓存条目——**不**做增量加一，因为在飞候选本来就由
`pendingProposalsOn` 按任务重算（`DispatchBudgetsMemoized`），加一会双算。
`hub.DispatchOnce` 在 `noteDispatched` 之后调用它；下一台节点同一个 key 的读照样命中缓存。

## 3. 有意不做

- **不**给非终态任务的陈旧 attempt 加「长超时自动写 reaped」。那是替节点宣布它没做过的事，`#660` 明令禁止；
  节点重连的对账（`ReclaimLostExecutions(reconnected=true)`）与本次的 accept 收敛已经覆盖两条真实事实来源。
- **不**让 grant 的预算把本任务旧 attempt 减掉（见 §2.1）。
- **不**收敛别的任务挂在同一格上的绑定（见 §2.1 的边界用例）。
- 选择侧的 `DispatchBudgets` 保持「所有未回收执行都算占用」的保守口径：单候选时它本来就不参与
  （`hub.go` 的 `len(nodes) > 1` 分支），多候选时保守只会绕开那台有幽灵的机器，不会死锁。

## 4. 验证（本机实跑）

```
$ go test ./internal/store/... -count=1
ok  	github.com/zzjcool/anotify/internal/store	44.038s
ok  	github.com/zzjcool/anotify/internal/store/v4test	92.369s
$ go test ./internal/lease/ ./internal/ws/ -count=1
ok  	github.com/zzjcool/anotify/internal/lease	5.343s
ok  	github.com/zzjcool/anotify/internal/ws	11.272s
$ gofmt -l internal/store internal/ws   # 空
$ go vet ./internal/store/ ./internal/ws/   # 空
```

三条仓库级守卫（与基线逐字节一致，未上调任何基线）：

```
$ node scripts/check-comment-density.mjs
   实现注释 34535 / 基线 34535（零余量，超与降都算不一致）
   doc 注释 8306 / 下限 8295（只守下限，不设上限）
   目录：80 个有基线，0 个与基线不一致
✅ 实现注释与基线完全一致

$ node scripts/check-annotations.mjs
   unbacked 291 / 基线 291    unmarked 209 / 基线 209
✅ 注解即外键守卫通过

$ node scripts/check-test-discipline.mjs
   e2e/waitForTimeout 19/19 · e2e/swallow-catch 34/34 · go/t.Skip 3/3
   go/time.Sleep 37/37 · e2e/bare-tag-first-nth 3/3
✅ 五项全部与基线一致
```

## 5. 变异自证（四条都必红，跑完 `git checkout --` 还原）

```
# 变异 1「grant 不收敛旧 attempt」：删掉 replaceSupersededSlotOn 调用
--- FAIL: TestPendingRetryEscapesOwnSupersededSlotDeadlock (0.14s)
    slot_ledger_liveness_test.go:40: 单槽节点上的重排不得被自己的旧 attempt 卡死（#798）: slot_unavailable:
      node nd_BCwzKRCLLMwsPJZZOY 机器总量预算已满（1/1）

# 变异 2「释槽退回宽放」：busy_attempt = ? 改回 (busy_attempt = ? OR busy_attempt = 0)
--- FAIL: TestReleaseSlotNeedsExactAttemptIdentity (0.11s)
    slot_ledger_liveness_test.go:144: attempt 对不上的释放不得清槽（#798）：
      &{... BusyTask:<nil> BusyAttempt:0 ...}

# 变异 3「收敛判据退回只认取消宽限」：COALESCE(...) 换回 (cancel_requested_at IS NULL OR cancel_requested_at <= ?)
--- FAIL: TestConvergeTerminalLedgersReleasesTerminalSlots/succeeded|failed|abandoned (0.05s)
    ledger_terminal_converge_test.go:63: 终态行在宽限内不得被收敛（#798），得到 {AttemptsReaped:1 SlotsReleased:1}
--- FAIL: TestConvergeTerminalLedgersRecoversSlotLeakedByRetry (0.05s)
    ledger_terminal_converge_test.go:193: 终态行在宽限内不得被收敛（#798），得到 {AttemptsReaped:1 SlotsReleased:1}

# 变异 4「预算退回按行计数」：COUNT(DISTINCT ...) 换回 COUNT(*)
--- FAIL: TestBudgetCountsPhysicalSlotsNotUnreapedRows (0.14s)
    slot_ledger_liveness_test.go:122: 同一物理槽上的多行未回收 attempt 只能算一格（#798），得到
      {TotalUsed:2 TotalLimit:4 PinnedUsed:2 PinnedLimit:4}
```

## 6. 用例清单（`internal/store/slot_ledger_liveness_test.go` 为本次新增）

| 用例 | 判据 |
| --- | --- |
| `TestPendingRetryEscapesOwnSupersededSlotDeadlock` | 单槽节点 + `maxPerNode=1`：重排后旧 attempt 仍占格且未回收，节点在**同一格**上 accept 第 2 次执行 → grant 成功、attempt=2、旧 attempt 补 `node_slot_accept` |
| `TestGrantDoesNotReapAnotherTasksSlotBinding` | 那一格属于别的任务 → `ErrSlotUnavailable`，别人的 attempt 不写 `reaped`、槽不动 |
| `TestBudgetCountsPhysicalSlotsNotUnreapedRows` | 同一 `instance_id` 上两代未回收 attempt → `TotalUsed=1`、`PinnedUsed=1` |
| `TestReleaseSlotNeedsExactAttemptIdentity` | `busy_attempt=0` 的遗留行不被带 attempt 的释放清掉；`attempt=0` 的释放仍生效 |
| `TestDispatchBudgetMemoInvalidateNodeRereadsReal` | invalidate 前读到旧计数、invalidate 后重读到 1 |
| `TestConvergeTerminalLedgersReleasesTerminalSlots`（改） | 宽限内 `0/0` 且槽仍占 → 宽限后 `1/1` → 幂等 `0/0`（含无取消终态） |
| `TestConvergeTerminalLedgersRecoversSlotLeakedByRetry`（改） | 重排泄露的那一格在宽限内不得被收，宽限后收回来 |
| `TestConvergeTerminalLedgersIsIdempotent`（改） | 遗留 `abandoned` 行的 `finished_at` 挪到宽限之外，取消在飞那一格仍留着 |
| `internal/lease` `TestRunOnceConvergesTerminalTaskSlots`（改） | 巡检接线不变：一小时前的终态行仍会在这一轮被收敛 |

## 7. 已知风险

- accept 收敛把 `reaped_at` 的含义降级为「中枢不再等这一条执行」——`node_slot_accept` 是它与
  `cancel_ack` / `node_instance_idle` 的区分标签。窗口是「节点已锁到这一格、但它自己的旧进程组还没死」
  （节点重启丢了 PGID 账本 + 旧进程成为孤儿）；此时中枢会让这一格跑新执行，与 #682 的宽限后收敛同类，
  节点侧槽锁是唯一硬门槛（节点账本清空后不再拦）。
- 单槽节点上第一次 accept 命中这条路径会多写一次 `reaped_at`（reason 从空变成 `node_slot_accept`），
  这不改变 `busy_*` 的观测量，控制台的占用数不变。
