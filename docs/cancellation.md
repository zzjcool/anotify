# 取消归属：谁可以切断，切断后允许写库多久

回答「取消 / 超时该不该切断一次写库」的**唯一**判据表（#976）。改动任何 `context.WithoutCancel` /
`context.Background()` 之前，先在这里找到自己那一行；找不到就说明这是新策略，要先补表。

两条总则：

1. **切断这件事只发生在 handler 层**。store 不自己造 ctx（`internal/store/auth.go` 里
   `context.Background()` 必须为 0），调用方传什么 ctx，它就用什么 ctx。
2. **切断之后的写必须有界**。`context.WithoutCancel` 只去掉取消信号、不带 deadline，
   所以每一处都要么自带 deadline，要么归属于关停链里的某个等待点（见 §2）。

## 1. 判据表

| 位置 | 谁可以切断 | 切断后允许写库多久 |
| --- | --- | --- |
| 会话 / 凭证 / 恢复码的读（`internal/store/auth.go#GetSessionByTokenHash`、`#GetSession`、`#ListSessionsByUser`） | 请求方（客户端断开、请求 ctx 取消） | **0**：读路径不补偿，切断即返回 `context.Canceled` |
| 会话 / 凭证 / 恢复码的写（`internal/store/auth.go#ClearUserPasswordGuarded`、`#DeletePasskeyGuarded`、`#CreateRecoveryCodes`、`#ReplaceUnusedRecoveryCodes`） | 请求方 | **0**：事务要么提交要么回滚，切断了就不写 |
| 上传失败补偿（`internal/server/artifact_upload.go#compensate`、重试撤旧 ticket） | 客户端断开 | `writeGrace` = 2s（`internal/server/cancel_policy.go#compensationContext`） |
| 节点配置推送（`internal/server/resource_node.go#notifyConfigChanged`） | 客户端断开 | `writeGrace` = 2s |
| 日志尾段快照（`internal/server/resource_task.go#rememberLogTail`） | 客户端断开 | `writeGrace` = 2s |
| 节点 WS 写（`internal/ws/session.go`） | WS 会话关闭 / 写超时 | `hub.writeTimeout` |
| 节点 detach 写（`internal/ws/hub.go`，`MarkNodeOffline` / `MarkInstancesDead`） | 关停（`cancel()`） | `App.WaitSessions(deadline)`：与 `Shutdown` 共用一个 deadline，超时记 WARN |
| 源轮询释放租约（`internal/source/poll.go`） | 关停（`cancel()`） | `App.WaitBackground()` 收尾，不在请求作用域里 |
| 节点侧写上限重写（`cmd/anode/internal/app/app.go`、`cmd/anode/internal/hub/client.go`） | 节点进程退出 | 局部的写 deadline（节点自己的写预算，不进中枢的关停链） |

新增一行时必须同时写上「多久」：只写「允许写」等于把 `WithoutCancel` 当成免死金牌。

## 2. 关停链（`cmd/server/main.go#serve`）

```
Shutdown(deadline)          → 关入口，等 HTTP handler（超时 WARN server.shutdown.timeout）
WaitSessions(deadline)      → 等被 hijack 的节点 WS 会话把 detach 写落库（#948）
cancel()                    → 通知后台循环
WaitInflight(inflightGrace) → 等请求作用域的 handler 退完（超时 WARN server.shutdown.inflight_pending，带 request id）
WaitBackground()            → 等 NewApp 起的后台循环（#259 / #340）
InUse 断言                  → 仍有连接在用就 WARN server.shutdown.db_in_use（带 request id），然后关
db.Close()
```

`inflightGrace` 是 **2s**（`cmd/server/main.go`）。这张表的实际含义是：
`Shutdown` 超时之后，仍在跑的 handler 还有这段时间把手上的补偿写做完；
再晚就会撞上 `sql: database is closed`，也就是 #976 描述的失效场景。

`server.shutdown.inflight_pending` 与 `server.shutdown.db_in_use` 都带 `request_ids`，
它们和 `accessLog` 的 `request_id` 是同一个值，可以直接和客户端报障的 `X-Request-Id` 对上。
