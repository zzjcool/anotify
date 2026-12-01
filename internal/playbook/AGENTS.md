# playbook · 模块约定

as_of: 2026-11-30 · area: playbook · 门禁: `go test ./internal/playbook/... ./internal/artifact/... -count=1 && node scripts/check-examples.mjs`

## 1. 边界

- **负责**：能力产物解析/校验/内容寻址（`internal/artifact`）、目录安装包渲染与安装计划（`internal/playbook`）、以及仓库内置示例包（`examples/playbooks/`、`examples/capabilities/`）。
- **不负责**：运行时任务调度（`internal/ws`）、数据库持久化（`internal/store`）。

## 2. 改之前必读

1. `internal/artifact/artifact.go:1`（能力产物格式、两级内容身份 `foldKey`/`digest`、并发锁与 `#737` 隔离校验）
2. `internal/playbook/playbook.go:1`（目录包结构、封闭错误码与回执形状）
3. `examples/playbooks/issue-fix/playbook.yaml:1`（示例修复链入口与参数 schema）

## 3. 硬红线

1. **内容身份稳定**：`artifact.Spec` 字段顺序与默认归一化参与 `digest`，新增可选字段必须保持省略与显式默认同 digest（不破坏存量产物）。
2. **并发与隔离一致**：`maxPerNode > 1` 时必须保证每任务独立执行目录（`ValidateConcurrencyIsolation`，#737）；跨能力/跨节点资源互斥通过 `concurrency.locks` 显式声明。
3. **包模板只做纯渲染**：模板仅支持 `{{values.*}}` 与 `{{release.name}}`，不读库；示例脚本禁止硬编码机器绝对路径、禁止在双引号 prompt 里写反引号、禁止手拼自由文本 JSON。
4. **示例包必须真跑可测**：修改 `examples/playbooks/` 或 `examples/capabilities/` 后必须有对应单测验证渲染与关键脚本分支。

## 4. 门禁

```bash
go test ./internal/playbook/... ./internal/artifact/... -count=1
node scripts/check-examples.mjs
```

## 5. 上下游契约

- 与 `node` / `store`：能力产物与资源锁展开/冲突判定共用 `internal/artifact` 单一实现。
- 与 `api`：`CapabilitySpec` 字段变更必须同步 `api/resource.yaml` 并通过 `make contract`。
