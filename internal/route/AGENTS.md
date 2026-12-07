# routing · 模块约定

as_of: 2026-11-30 · area: routing · 门禁: `go test ./internal/route/... ./internal/source/... ./internal/sourcespec/... ./internal/trigger/... ./internal/schema/... ./internal/lease/... -count=1`

## 1. 边界

- **负责**：事件接收与路由投影（`internal/route`、`internal/source`、`internal/sourcespec`）、参数校验与模板求值（`internal/schema`）、cron 调度（`internal/trigger`）、租约与终态补偿巡检（`internal/lease`）。
- **不负责**：HTTP/WS 传输封装（`internal/server`、`internal/ws`）、SQL 事务实现（`internal/store`）。

## 2. 改之前必读

1. `internal/route/route.go:1`（纯路由投影顺序 `match → resolve → params → 开关 → ready` 与预算闸）
2. `internal/source/source.go:1`（手动 / webhook / cron / poll 统一接收与原子 `AcceptSourceEvent`）
3. `internal/sourcespec/sourcespec.go:1`（源配置、target `match`/`outcomes`/`concurrency` 纯校验）

## 3. 硬红线

1. **只做纯投影，不越层写库**：`internal/sourcespec` 与 `internal/schema` 保持无 IO 纯函数；原子落账（事件、去重窗、任务、剪枝、并发防重）统一交给 `store` 单事务完成。
2. **剪枝永远留痕**：参数不符、match 未命中、能力停用、预算超限、并发键冲突都不是 4xx 错误——事件照常接收，并落明确的封闭剪枝码。
3. **终态后置动作唯一入口**：成功走 `DispatchOutcome`、失败/放弃/取消走 `DispatchFailure`，统一经 `DispatchTerminal` 落幂等账并受 `lease.Sweeper` 补偿。
4. **预算兜底不破环**：普通派发严守 `MaxHops` / `TraceTaskBudget`；`onFailure` 收尾配额只给一跳（`FallbackDispatched` 判定，判据是失败事实 `payload.fallbackTasks`）。自动续跑是常规派发：不吃收尾配额，任务 id 只进 `payload.resumeTasks`。
5. **轮次有主（#948）**：poll 的每轮 goroutine 由 `Poller.Run` 收尾（`drainRounds` 等在飞轮次），
   panic 统一走 `logging.RunGuarded`。新增 `go` 语句必须能指出归属者（`Run` / `trackBackground`）。

## 4. 门禁

```bash
go test ./internal/route/... ./internal/source/... ./internal/sourcespec/... ./internal/trigger/... ./internal/schema/... ./internal/lease/... -count=1
make contract
```

## 5. 上下游契约

- 与 `store`：`AcceptSourceEvent`、`EmitAuthorized`、`SettleJoin` 的写事务契约以 `internal/store` 为准。
- 与 `api`：新增 `Target` 字段或剪枝码必须同步 `api/resource.yaml` / `api/events.yaml`。
