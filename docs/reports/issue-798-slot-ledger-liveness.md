<!-- snapshot-doc: 2026-11-30 #798 交付时的定格（含第 1、2 轮 review 后的修订；判据、边界与九条变异输出的原样截取；数字只属于本文这一次交付） -->

# #798 · 槽位账本的两处反向缺陷（pending 自死锁 + 终态零宽限提前释槽）

分支 `pi-subagent/issue-798-r1`（base `origin/main` @ `389bba09`）。改动面只有 store 的槽位/预算/收敛逻辑 +
ws 的一条 memo 失效调用与一条结果回收接线；wire、OpenAPI、`schema.sql` 一字未动。

## 0. 第 1 轮 review 的处理

review 的三条 finding 都改在代码里（不是只改说法）。

| finding | 处理 |
| --- | --- |
| 问题 1（主要）：自死锁只被打破「节点 accept 的是同一个 slot」这一种形状；多槽节点上幽灵在别的格时 #798 原样复现（探针：2 槽 + `maxPerNode=1`，幽灵 slot 0、accept slot 1 → `slot_unavailable` 死循环） | 两条都做了：①**说法收窄**到「同一格」（§2.1 末尾写清哪些形状仍不收敛、为什么不能凭 accept 回收别的格），review 的探针形状钉成边界用例 `TestSupersededAttemptOnAnotherSlotNeedsItsOwnEvidence`；②另给一条**有证据的**收敛路径（§2.6）：节点为已换代的 attempt 报回 `task.result` 时，那条执行的子进程已经退出，按它自己的 lease 精确回收——不再依赖「accept 落在哪一格」，多槽/幽灵在别格的真实序列（旧进程跑完 → 结果被当成 stale 丢掉 → 下一次 accept 落到更低的空格）由此收敛 |
| 问题 2（需补）：`DispatchBudgetMemo.InvalidateNode` 的生产接线无覆盖（删掉 `hub.go` 那行，`go test ./internal/ws/ ./internal/server/` 全绿） | 巡检体抽成 `Hub.dispatchTasks`（`DispatchOnce` = 取列表 + 一次调用，loop 体一字未改），用例用**同一个 memo** 分两次走同一条路径，中间做一次真实 grant。删掉那行 → 红（§5 变异 5） |
| 问题 3（边界/建议）：去重回退键 `'slot:' \|\| slot` 不带任务限定；`with_attempt` 的四个边界分支无用例 | 回退键加 task（`TestBudgetKeepsUnidentifiedSlotsOfDifferentTasksApart`）；四个分支逐个钉住（`TestGrantNeedsSupersededAttemptEvidenceToFreeSlot` 的四个子用例），其中「已 reaped 但槽仍绑着」这条遗留行同时改成**补释槽**：reaped 是节点给过的回收事实，绑着不放就是 #660 说的永久满负荷 |

## 0.1 第 2 轮 review 的处理

| finding | 处理 |
| --- | --- |
| **major**：宽限锚点先取 `tasks.finished_at`，而结果路径恰好用它承载**节点时钟**——节点时钟超前则这一格在中枢追上之前不收敛，落后则 600s 宽限被整个绕掉 | 顺序改成 `COALESCE(cancel_requested_at, result_accepted_at, finished_at, 0)`（§2.2 重写）；新增 `TestConvergeTerminalLedgersAnchorsResultsOnHubClock`（`result_accepted_at=中枢 now`，`finished_at=now±86400` 两个方向）：宽限内都不得收敛，中枢时钟过宽限后都必须收敛。把顺序退回旧值，超前方向「宽限后 0/0」、落后方向「宽限内 1/1」双红（§5 变异 9） |
| minor：只收 `phase=requeued` 的换代 attempt；取消终局（attempt 相位是 cancelled/abandoned）自己报回结果时不回收，只能等 600s 宽限 | 有意保留并在 §2.6 写明不覆盖的形状与理由：取消终局的槽位权威释放事实是 `cancel.ack`（#660），结果帧只证明那次执行退出、不证明节点已把这一格记成空闲；不是本 PR 引入的回归，宽限有界 |
| minor：`slot_ledger_liveness_test.go` 的 `wantOK` 声明未使用；`ledger_terminal_converge_test.go` 用 `tc.cancelAgeSec <= terminalSlotGrace` 隐式决定是否断言「宽限内」 | 删掉 `wantOK`；表驱动改成显式 `wantHeld` 字段（四个终态逐行写明宽限内是否必须原样保留） |

试过的另一条路（已回退，记录在此）：把 accept 的结论放大成「本节点没有本任务的活执行」，据此在
grant 事务里回收**本节点任意格**上的更小 attempt。它要求「节点不会把同一个任务领两次」这条只存在于
`cmd/anode` 实现里的不变量（`r.running` 甚至还不覆盖重启恢复出来的活执行），并且与 store 自己的一组
现场夹具冲突——`TestConvergeTerminalLedgersRecoversSlotLeakedByRetry`、`TestAckCancelAuthorizedHistoricalBinding`、
`TestTaskOldAckCannotReleaseNewAttemptSlot` 等 7 个用例都刻意构造「旧 attempt 仍压着一格 + 新 attempt 在另一格」，
store 的口径是**只认节点事实**（#660），不认中枢对节点实现的推断。所以那条路被放下，改用 §2.6。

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
（`cmd/anode/internal/runner/runner.go:949` `acquireSlotLocked`）真的拿到了这一格并登了任务——
**这一格上不可能还有本任务旧一代的进程**。判据收得很紧：

```
node_instances(node_id, slot = 节点刚 accept 的那一格, alive=1) 的 busy_task == 本任务
  且 busy_lease_id <> ''
  且 0 < busy_attempt < nextAttempt
  且 task_attempts 那一行是 requeued、node/lease/instance 三项都对得上
```

命中就 `reapAttemptOn(..., ReclaimReasonSlotAccept)`（`reclaim_reason='node_slot_accept'`）：写 `reaped_at`、
按 `(busy_task, busy_attempt)` 精确释槽，然后照常走预算 → `bindSlotOn`。同一行如果**已经** reaped、却还绑着
（历史遗留：回收只写了一处），就只补一次精确释槽——reaped 是节点给过的回收事实，绑着不放就是 #660 的
永久满负荷（`TestGrantNeedsSupersededAttemptEvidenceToFreeSlot` 的第一条子用例）。

**说法的边界（第 1 轮 review 要求写清）**：本函数**只证明这一格**。下面这些形状它**不**收敛，也不该收敛：

- 幽灵在**别的格**上：节点 accept 的是 A 格，旧 attempt 的绑定在 B 格 —— 那说明节点可能还在 B 格跑旧一代
  （节点自己的最低空格分配让它拿到 A，只说明 A 空着），凭「被派了新活」回收 B 就是替节点宣布它没做过的事。
  边界用例：`TestSupersededAttemptOnAnotherSlotNeedsItsOwnEvidence`。
- 别的任务挂在同一格上的绑定：留给那台节点自己的 idle 事实（`node_lost_execution`）。
  边界用例：`TestGrantDoesNotReapAnotherTasksSlotBinding`。
- **跨节点**：别的节点上的幽灵只有那台节点自己的物理事实能收，预算在那台节点上也本来就该算满。
- 4 条「没有换代证据」的分支（attempt 仍是 running、槽上绑着更新的 attempt、attempt 行缺失、别的任务的
  reaped 遗留）：一律不动，`TestGrantNeedsSupersededAttemptEvidenceToFreeSlot` 逐条钉住。

上面第一条（多槽/幽灵在别格）**不是死锁**：它由 §2.6 的第二条证据路径收敛——那条执行自己报回结果时把它
回收掉。两条路径都不依赖「中枢对节点实现的推断」，只依赖节点报回来的事实。

**为什么不写错的另一个方向**：不放宽预算（不把本任务旧 attempt 从 `countUnreaped` 里减掉）。
减掉它是「用一个计数上的宽容换活性」，代价是 `maxPerNode` / `limits.total` 对 Retry 幽灵失效；
而 accept 是**物理事实**：节点锁到了这一格，本来就该按这一格记账。所以预算口径一个字没改。

### 2.2 终态收敛宽限统一（`internal/store/ledger_converge.go`）

```
COALESCE(cancel_requested_at, result_accepted_at, finished_at, 0) <= now - terminalSlotGrace
```

锚点是「**中枢**知道它终态了」的最早中枢时刻，三级回退都对得上一条真实写路径：

| 终态来源 | 锚点 | 写在哪 |
| --- | --- | --- |
| 取消在飞（等 `cancel.ack`） | `cancel_requested_at` | `RequestCancel`（中枢 now） |
| 节点报结果（`succeeded` / `failed`） | `result_accepted_at` | `completeTaskAuthorized`（`execution_auth.go:1109`，中枢 now） |
| `max_attempts_exceeded` / 租约用尽 / 取消终局 | `finished_at` | `finishTxGuarded`（`task.go:1375`，中枢 now） |

为什么 `result_accepted_at` 必须排在 `finished_at` 前面：结果路径会用**节点上报的** `finished_at` 覆盖
`tasks.finished_at`（`execution_auth.go:1092`），节点没报就是 NULL——那是**节点时钟**，可以很旧或很未来。
`retention.go` 的 `taskRetainFromSQL` 早已写明同一口径（收到 Node 结果用 `result_accepted_at`，节点报告的
进程 finish 不驱动保留期）。顺序反了就会两头出错：节点时钟超前 → 这一格在中枢追上之前永不收敛（偏差多大
就拖多久，无上界）；节点时钟落后 → 同一轮巡检立即 1/1，600s 宽限被整个绕掉，等于 #798 要修的提前释槽
原样存在（`TestConvergeTerminalLedgersAnchorsResultsOnHubClock` 两个方向各钉住一条）。`result_accepted_at`
为空（`reported=0`）时回退到中枢写的 `finished_at`；三级都没有的存量行仍然立即收敛（旧行为，不制造新的
永远不收）。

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

`countUnreaped` 从 `COUNT(*)` 改成按物理槽去重（`instance_id` → `task+slot` → `task:attempt` 回退）。
同一格上的多行未回收 attempt（A→B→A 弹回同一格、或记账残留）只算一格：一行 attempt 是「一条执行」，
同槽并存两行不是「两格容量用完」。终态任务仍然整体排除（#660）。回退键带 task 是第 1 轮 review 的
finding：两行 `instance_id=''` 的同号槽若不看任务就会被并成一格（预算少算 → 反向超发），而计数本身
已经按 `a.node_id = ?` 过滤过节点，不需要再带 node（`TestBudgetKeepsUnidentifiedSlotsOfDifferentTasksApart`）。

### 2.5 `DispatchBudgetMemo.InvalidateNode`（`execution_auth.go` + `internal/ws/hub.go`）

issue 的「memo.real 不随本轮 grant 增量更新」：一轮 `DispatchOnce` 里向某台节点派出一单之后，它随时可能
把这一单落成真实的未回收执行（accept → grant 在别的 goroutine），继续用旧计数就是向已满节点超发候选。
`InvalidateNode` 只丢掉该节点的 real 缓存条目——**不**做增量加一，因为在飞候选本来就由
`pendingProposalsOn` 按任务重算（`DispatchBudgetsMemoized`），加一会双算。
`hub.DispatchOnce` 在 `noteDispatched` 之后调用它；下一台节点同一个 key 的读照样命中缓存。

### 2.6 第二条证据：旧一代报回的结果（`internal/store/task_attempt.go` + `internal/ws/handlers.go`）

`ReapSupersededResultAuthorized`：节点为一条**已换代**的 attempt 报回 `task.result` 时，那条执行的子进程
已经退出——结果到达即退出这件事，store 对当前 attempt 早就这么认定（`ReclaimReasonResult`），本轮把同一
口径用在重排后那一代上（`reclaim_reason='superseded_result'`）。判据（全部在同一个 `BEGIN IMMEDIATE` 里
重做，fail closed）：

```
attempt 行存在、node == 报结果的节点、lease == 帧里的 leaseId、reaped_at IS NULL、phase == requeued
```

注意判据是「那行 attempt 已换代」而不是「它不是当前 attempt」：重排后的任务仍记着 `attempt=1`（下一次
授权才变 2），只有行相位 `requeued` 能把它和正在跑的那一次分开。当前 attempt 的行是 `running`，它的租约
过期仍可能是活进程，归 cancel / 租约路径裁定（`TestSupersededResultReapsOnlyTheSupersededBinding` 的
「当前 attempt」「lease 对不上」两条子用例）。

为什么这条路径必要：多槽节点上 `maxPerNode=1` 的真实序列是「旧 attempt 的进程仍在跑 → 结果/取消都没到达
中枢 → 节点把新单 accept 到更低的空格」——accept 收敛（§2.1）只认得幽灵原来那一格，收不到它。而旧一代自己
把结果报回来是**必然发生**的事实（runner 的终态一律发 `task.result`），过去被 `result rejected` 的日志丢掉。
现在在 `handleResult` 的拒绝分支里接上：`ErrLeaseMismatch` / `ErrInvalidTransition` / `ErrTaskNotRunning`
时报一次（不匹配就是 0 写，不影响对伪造帧的拒绝），回收后按 `(busy_task, busy_attempt)` 精确释槽，预算随之
退一格。用例：`TestStaleResultReapsItsOwnSupersededAttempt`（过 websocket 走真实接线）。

仍然不收敛、留给节点事实的形状：旧一代的进程**被杀掉但没有结果帧、也没有 cancel.ack**（例如节点掉电）。
那种形状只在 hello / `config.applied` 的槽位快照里才有证据（`node_instance_idle`），中枢不替它猜。

**本函数有意不覆盖的第二种形状（第 2 轮 review）**：取消终局时 `recoverOne` 的 cancel 分支用
`finishAttemptOn(..., finalPhase, ..., reaped=false)` 保留槽（`task.go:1210-1216`），attempt 行相位因此是
`cancelled` / `abandoned` 而不是 `requeued`；旧进程随后自己报回 `task.result` 时，`handleResult` 的
`ErrInvalidTransition` 分支虽然会调用本入口，但判据按「已换代」拒绝，这一格只能等 `cancel.ack` / 节点 idle /
600s 宽限。有意如此：取消终局的槽位权威释放事实是 **`cancel.ack`**（节点对「这一格已回收」的确认，#660），
结果帧只证明那次执行退出、不证明节点已把这一格记成空闲；用结果帧提前放格会越过 cancel 的裁定顺序。
这不是本 PR 引入的回归（旧行为同样等宽限），且宽限有界（600s）；若未来要收这条形状，需要单独判据
（取消终局的 attempt + 本 attempt 自己的结果帧）与「cancel.ack 缺失」的现场夹具，不能把本入口的
`requeued` 判据直接放宽到所有非 running 相位。

## 3. 有意不做

- **不**给非终态任务的陈旧 attempt 加「长超时自动写 reaped」。那是替节点宣布它没做过的事，`#660` 明令禁止；
  节点重连的对账（`ReclaimLostExecutions(reconnected=true)`）与本次的两条事实来源（accept 这一格、旧一代
  自己报回结果）已经覆盖真实路径。
- **不**让 grant 的预算把本任务旧 attempt 减掉（见 §2.1）。
- **不**收敛别的任务挂在同一格上的绑定、也不跨格/跨节点收敛本任务的幽灵（见 §2.1 与 §2.6 的边界）。
- **不**把 accept 放大成「节点没有本任务的活执行」再去回收别的格：那条结论只成立于 `cmd/anode` 的实现
  细节（而且重启恢复出来的活执行连那道栅栏都绕过了），store 的口径只认节点事实（试过的版本与它撞红的
  7 个现场夹具记在 §0 末尾）。
- 选择侧的 `DispatchBudgets` 保持「所有未回收执行都算占用」的保守口径：单候选时它本来就不参与
  （`hub.go` 的 `len(nodes) > 1` 分支），多候选时保守只会绕开那台有幽灵的机器，不会死锁。

## 4. 验证（本机实跑，第 2 轮 review 后重跑）

```
$ go test ./internal/store/... -count=1
ok  	github.com/zzjcool/anotify/internal/store	31.818s
ok  	github.com/zzjcool/anotify/internal/store/v4test	59.117s
$ go test ./internal/ws/ ./internal/lease/ ./internal/protocol/ -count=1
ok  	github.com/zzjcool/anotify/internal/ws	8.975s
ok  	github.com/zzjcool/anotify/internal/lease	5.072s
ok  	github.com/zzjcool/anotify/internal/protocol	0.047s
$ go test ./internal/server/ ./cmd/anode/internal/runner/ -count=1
ok  	github.com/zzjcool/anotify/internal/server	73.410s
ok  	github.com/zzjcool/anotify/cmd/anode/internal/runner	5.491s
$ gofmt -l internal/store internal/ws cmd/anode/internal/runner   # 空
$ go vet ./internal/store/ ./internal/ws/ ./cmd/anode/internal/runner/   # 空
```

`cmd/anode/internal/install` 那条是环境预存问题（第 1 轮 review 已在 base `389bba09` 的
`/tmp/rv-817-main` 上复现同样失败），本轮未重跑该包。

三条仓库级守卫（未上调任何基线）：

```
$ node scripts/check-comment-density.mjs
   实现注释 34535 / 基线 34535（零余量，超与降都算不一致）
   doc 注释 8321 / 下限 8295（只守下限，不设上限）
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

## 5. 变异自证（九条都必红，跑完还原）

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

# 变异 5「memo 不随本轮派发失效」：删掉 hub.go 的 memo.InvalidateNode(node.ID)
--- FAIL: TestDispatchSweepRereadsRealUsageAfterItsOwnDispatch (0.12s)
    dispatch_spread_test.go:328: 同一轮 sweep 里刚被 accept 的那台已满 1/1，第二单不得再派给它：nd_BCxBEmewhKOYlQskGa

# 变异 6「旧一代的结果不算回收事实」：删掉 handleResult 里的 ReapSupersededResultAuthorized 接线
--- FAIL: TestStaleResultReapsItsOwnSupersededAttempt (0.09s)
    superseded_result_test.go:42: 旧一代自己报回结果就是它已结束的事实（#798）：
      &{... Attempt:1 Slot:0 LeaseID:lse_BCxBkMC4yspUo5htIE ... Phase:requeued ... ReapedAt:<nil>}

# 变异 7「去重回退键不带任务」：'slot:' || task_id || ':' || slot 换回 'slot:' || slot
--- FAIL: TestBudgetKeepsUnidentifiedSlotsOfDifferentTasksApart (0.07s)
    slot_ledger_liveness_test.go:432: 没有 instance 身份时不能把不同任务的同号槽并成一格（#798）：
      {TotalUsed:1 TotalLimit:4 PinnedUsed:1 PinnedLimit:4}

# 变异 8「已 reaped 的遗留绑定不补释槽」：删掉 replaceSupersededSlotOn 的 att.ReapedAt != nil 分支
--- FAIL: TestGrantNeedsSupersededAttemptEvidenceToFreeSlot/attempt_已_reaped_而槽仍绑着：补释槽 (0.07s)
    slot_ledger_liveness_test.go:391: 已回收的绑定必须补释槽后照常授权: slot_unavailable:
      node nd_BCxBybwzzH6M5MLNgu slot 0 已有未回收的占用

# 变异 9「宽限锚点退回先取 finished_at」：COALESCE(cancel_requested_at, result_accepted_at, finished_at, 0)
#       换回 COALESCE(cancel_requested_at, finished_at, result_accepted_at, 0)
--- FAIL: TestConvergeTerminalLedgersAnchorsResultsOnHubClock (0.11s)
    --- FAIL: .../node_clock_ahead (0.07s)
        ledger_terminal_converge_test.go:160: 中枢时钟过了宽限就必须收敛，得到 {AttemptsReaped:0 SlotsReleased:0}
    --- FAIL: .../node_clock_behind (0.03s)
        ledger_terminal_converge_test.go:142: 中枢时钟仍在宽限内，节点时钟不得驱动收敛，得到 {AttemptsReaped:1 SlotsReleased:1}
```

## 6. 用例清单（`internal/store/slot_ledger_liveness_test.go` / `internal/ws/superseded_result_test.go` 为本次新增）

| 用例 | 判据 |
| --- | --- |
| `TestPendingRetryEscapesOwnSupersededSlotDeadlock` | 单槽节点 + `maxPerNode=1`：重排后旧 attempt 仍占格且未回收，节点在**同一格**上 accept 第 2 次执行 → grant 成功、attempt=2、旧 attempt 补 `node_slot_accept` |
| `TestSupersededAttemptOnAnotherSlotNeedsItsOwnEvidence` | 幽灵在**另一格**、accept 落在别的格 → `ErrSlotUnavailable` 且不写 `reaped`（凭这一格推不出那条执行）；旧一代自己报回结果后才回收，回收后同一单能授权 |
| `TestSupersededResultReapsOnlyTheSupersededBinding`（两子用例） | 当前 attempt（行相位 `running`）的结果、lease 对不上的结果 → 都不回收、不写 `reaped`、槽不动 |
| `TestGrantNeedsSupersededAttemptEvidenceToFreeSlot`（四子用例） | 已 reaped 但槽仍绑着 → 补释槽后照常授权；attempt 仍 `running`／槽上绑着更新的 attempt／绑定没有 attempt 行 → 一律不动、`ErrSlotUnavailable` |
| `TestBudgetKeepsUnidentifiedSlotsOfDifferentTasksApart` | 两个任务、`instance_id=''`、同号槽 → 不能并成一格（`TotalUsed=2`） |
| `TestGrantDoesNotReapAnotherTasksSlotBinding` | 那一格属于别的任务 → `ErrSlotUnavailable`，别人的 attempt 不写 `reaped`、槽不动 |
| `TestBudgetCountsPhysicalSlotsNotUnreapedRows` | 同一 `instance_id` 上两代未回收 attempt → `TotalUsed=1`、`PinnedUsed=1` |
| `TestReleaseSlotNeedsExactAttemptIdentity` | `busy_attempt=0` 的遗留行不被带 attempt 的释放清掉；`attempt=0` 的释放仍生效 |
| `TestDispatchBudgetMemoInvalidateNodeRereadsReal` | invalidate 前读到旧计数、invalidate 后重读到 1 |
| `TestDispatchSweepRereadsRealUsageAfterItsOwnDispatch`（ws） | 同一个 memo 走两次 `dispatchTasks`，中间一次真实 grant：第二单不得再挤到刚满的节点（删掉 `InvalidateNode` 即红） |
| `TestStaleResultReapsItsOwnSupersededAttempt`（ws） | 过 websocket 报一条重排后 attempt 的结果：该 attempt 补 `superseded_result`、那一格空出来 |
| `TestConvergeTerminalLedgersReleasesTerminalSlots`（改） | 宽限内 `0/0` 且槽仍占 → 宽限后 `1/1` → 幂等 `0/0`（含无取消终态；每行显式 `wantHeld`） |
| `TestConvergeTerminalLedgersAnchorsResultsOnHubClock`（新） | `result_accepted_at` 是中枢 now、`finished_at` 是节点时钟 ±1 天：宽限内都 `0/0`，中枢时钟过宽限后都 `1/1`（顺序退回旧值即双红） |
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
- `superseded_result` 与 `ReclaimReasonResult` 共用同一条假设：**节点报回结果时那条执行的子进程已经退出**
  （runner 只在进程结束后发 `task.result`）。据此回收的是旧一代自己那一次绑定，不碰当前 attempt；
  当前 attempt 的租约过期仍走 cancel / 租约路径（`TestSupersededResultReapsOnlyTheSupersededBinding`）。
- 两条证据路径都不覆盖「旧一代被杀掉、既没有结果帧也没有 cancel.ack」（节点掉电）——那种形状只能等节点
  重连的 hello / `config.applied` 槽位快照；节点不回来的话它本来就派不了活，不会形成派发死循环。
- 结果帧被拒的那条路径现在会多一次写事务（仅在 `ErrLeaseMismatch` / `ErrInvalidTransition` /
  `ErrTaskNotRunning` 时）；身份不匹配时是 0 写，不会把「拒绝伪造帧」变成「放过伪造帧」。
