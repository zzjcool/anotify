# edge · 模块约定

as_of: 2026-11-30 · area: edge · 门禁: `go test ./internal/protocol/... ./internal/ws/... -count=1`

## 1. 边界

- **负责**：`internal/protocol/`（中枢与节点共享的 wire 帧、封闭状态/原因码词表、凭据头解析 `BearerToken`）与 `internal/ws/`（节点 WS 会话管理、派发循环、执行帧转发、emit 通道、日志与部署推送）。
- **不负责**：SQL 持久化（`internal/store`）、子进程执行（`cmd/anode`）。
- **依赖边界**：真源是 `.anotify/modules.json` 的 edge `importAllow`（`internal/archtest` 双向对账，覆盖非测试 import）：
  `ws` 只 import `store`/`route`/`logging`/`inflight`。`ws -> server` 是分层倒挂，加上就红。

## 2. 改之前必读

1. `internal/protocol/enums.go:1`（相位、等待原因、剪枝与观察码封闭集合）
2. `internal/protocol/exec_frames.go:1`（执行子协议帧结构）
3. `internal/ws/hub.go:1`（Hub 会话边界与派发主循环）

## 3. 硬红线

1. **单一 wire 真源**：所有帧结构体与封闭原因码只定义在 `internal/protocol`，`internal/ws` 与 `cmd/anode` 不得复制镜像类型。
2. **授权写必走 `*Authorized`**：`ws` 层只在 hello 时绑定节点凭证，所有 grant / renew / result / cancel-ack / emit 写入必须交给 `store` 的同事务认证入口（`internal/store/execution_auth.go:15`）。
3. **新增协议语义必须向后兼容协商**：涉及老节点语义变化时走 `hello.protocolFeatures` 特性门（如 `lease.ack.reject`），不靠猜版本号。
4. **同步 OpenAPI**：增改帧字段或枚举码必须同步 `api/agent.yaml`（及 `api/events.yaml`），并过 `make contract`。
5. **不持锁发送 WS 帧**：调用 `sess.Send` 前先释放 `Hub` 锁，避免写阻塞导致死锁。
6. **会话收尾只走 `Hub.WaitSessions`**：封盘后升级一律 503，现存连接（含还在握手的）被切断，
   返回即“每条会话的 detach 库写已落”（#948）。
7. **panic 隔离与收尾归属分开判**：`go` 必须经 `logging.RunGuarded` 起 —— 那只是不崩进程，
   不等于有主；另外要能指出谁在 `WaitSessions` / `WaitBackground` 里等它。已知未收尾：
   `ws.config_nudge`（`internal/ws/config_notify.go:55`，per-node 在飞闸门 + 只读库 + 发帧，后果可接受；#952 起一个节点一条，互不阻塞）；`sessionGate` 是计数闸门，不起 goroutine。

## 4. 门禁

```bash
go test ./internal/protocol/... ./internal/ws/... -count=1
make contract
```

## 5. 上下游契约

- 与 `store`：所有调度与锁判定事实在 `store` 事务内落账，`ws` 只做会话编排与帧投递。
- 与 `routing`：emit 与终态后置动作统一调用 `internal/route.Router`。
