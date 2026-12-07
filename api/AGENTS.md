# api · 模块约定

as_of: 2026-11-30 · area: api · 门禁: `make contract`

## 1. 边界

- **负责**：`api/` 下五份 OpenAPI 真源（`resource.yaml` / `agent.yaml` / `auth.yaml` / `events.yaml` / `ingress.yaml`）与 `internal/yamldoc/`（文档规范序列化与字段序）。
- **不负责**：运行时 handler 实现（`internal/server`）与 SQL 读写（`internal/store`）。

## 2. 改之前必读

1. `api/resource.yaml:1`（资源信封、能力/源/预案/节点/命名空间/任务 schema）
2. `api/agent.yaml:1`（节点 WS 帧与内容/产物通道契约）
3. `internal/server/openapi_parity_test.go:1`（OpenAPI ↔ Go struct / mux 双向对账规则）

## 3. 硬红线

1. **真源只有五份**：不新增第六份 OpenAPI 文件，也不建旧版兼容 spec。
2. **字段名统一 camelCase**：所有 JSON 字段用 camelCase，空列表恒为 `[]`、无事实 `status` 恒为 `{}`。
3. **改契约必跑双向对账**：任何字段增删或枚举调整必须同时更新对应 Go 结构体与前端 `web/yamldoc.js` kind 表，并跑通 `make contract` 与 `make check-yaml-doc`。
4. **文档端点即外键**：README 与接入文档中出现的 `/v1/...` 路径必须在本目录真实存在（由 `make check-doc-endpoints` 校验）。
5. **`adminSession` 是 spec 与 handler 的共同承诺**：声明它的资源域 operation 必须在 handler 里真的过超管判据
   （`internal/auth.RequireAdmin`，server 侧唯一适配器 `requireAdminRole`）；反过来 handler 里做了判据就必须声明
   `adminSession`。双向由 `TestOpenAPIParityAdminSession` 对账（`make contract`），删掉任一侧的判据即红。

## 4. 门禁

```bash
make contract
make check-yaml-doc
make check-doc-endpoints
go test ./internal/yamldoc/... -count=1
```

## 5. 上下游契约

- `api/*.yaml` 是跨 area 共享热点：跨模块改动需同步通知受影响的 `server` / `edge` / `web` 区域。
