# 智能体上下文索引（生成物 · 勿手改）

真源：`.anotify/modules.json` 的 area / paths / verify / redlines，加各 area 的模块约定。重新生成：`make agent-context`。

默认 area：`cross`

## 全局门禁（`make ci` 已含）
`make agent-gate` · `scripts/check-agents.mjs` · `scripts/check-comment-density.mjs` · `scripts/check-pr-comments.mjs` · `scripts/check-dom-contract.mjs` · `scripts/check-annotations.mjs` · `scripts/check-test-discipline.mjs` · `scripts/check-fuzz.mjs` · `scripts/check-mutation.mjs` · `scripts/check-makefile.mjs` · `scripts/check-globals.mjs` · `scripts/check-error-envelopes.mjs` · `scripts/check-errcheck.mjs` · `scripts/check-retired.mjs` · `scripts/check-env-docs.mjs` · `scripts/check-doc-index.mjs`

## 共享热点（改前确认没有别人的 PR 在同一处）
`internal/store/schema.sql` · `internal/store/migrate.go` · `internal/server/mux.go` · `internal/server/api_deps.go` · `api/*.yaml` · `scripts/e2e/affected-map.mjs` · `scripts/check-comment-density.mjs` · `AGENTS.md` · `CHANGELOG.md` · `docs/README.md` · `.anotify/mutation-baseline.json` · `.anotify/modules.json` · `.anotify/retired.json` · `go.mod` · `go.sum`

## store
必读 `internal/store/AGENTS.md` · 路径 `internal/store/**` · 门禁 `go test ./internal/store/... -count=1` · `go test ./internal/archtest/... -count=1`
- schema 只追加 `-- +migration N` 块，`headVersion` 同步 +1，禁止原地改 baseline
- 事务内读必须走 `tx`；写事务只从 `writeTx` 进
- 空列表返 `[]`；新增字段必测往返一致性

## server
必读 `internal/server/AGENTS.md` · 路径 `internal/server/**` · `cmd/server/**` · `internal/resultspool/**` · `internal/logging/**` · `internal/version/**` · 门禁 `go test ./internal/server/... ./cmd/server/... ./internal/resultspool/... -count=1`
- `mux.go` 是唯一 mux 写入者，装配顺序不得重排
- 鉴权只有 `serverDeps.Session` 一份；中枢不 import `os/exec`
- 信封/解码只走 `writeErr`/`writeStatus`/`readJSON`，不手拼

## routing
必读 `internal/route/AGENTS.md` · 路径 `internal/route/**` · `internal/source/**` · `internal/sourcespec/**` · `internal/trigger/**` · `internal/schema/**` · `internal/lease/**` · 门禁 `go test ./internal/route/... ./internal/source/... ./internal/sourcespec/... ./internal/trigger/... ./internal/schema/... ./internal/lease/... -count=1`
- `sourcespec`/`schema` 保持无 IO 纯函数
- 剪枝永远留痕：落封闭剪枝码，不返 4xx
- 终态后置动作只走 `DispatchTerminal`；每个 `go` 要能说出收尾者

## playbook
必读 `internal/pkgspec/AGENTS.md` · 路径 `internal/pkgspec/**` · `internal/artifact/**` · `examples/playbooks/**` · `examples/capabilities/**` · 门禁 `go test ./internal/pkgspec/... ./internal/artifact/... -count=1` · `node scripts/check-examples.mjs` · `node scripts/gen-module-capabilities.mjs --check` · `make check-guard-selftest` · `go test ./internal/archtest/... -count=1`
- 新增可选字段不得改变 `artifact.Spec` 的 digest
- 新能力必须登记 `gen-module-capabilities.mjs` 的 `handwritten`
- 模板只做纯渲染；改示例包必须补单测

## node
必读 `cmd/anode/AGENTS.md` · 路径 `cmd/anode/**` · `scripts/install-anode.sh` · `web/install-anode.sh` · 门禁 `go test ./cmd/anode/... -count=1` · `make check-anode-skill`
- `task.dispatch` 只预检，`lease.grant` 才 exec
- 禁止覆盖 `ANOTIFY_*` 与 `PATH`
- 出站 HTTP / 退避 / 原子写各只有一份实现

## edge
必读 `internal/protocol/AGENTS.md` · 路径 `internal/protocol/**` · `internal/ws/**` · 门禁 `go test ./internal/protocol/... ./internal/ws/... -count=1`
- wire 类型只在 `internal/protocol`，不得复制镜像
- 授权写必走 `*Authorized` 同事务入口
- 不持锁发 WS 帧；会话收尾只走 `Hub.WaitSessions`

## auth
必读 `internal/auth/AGENTS.md` · 路径 `internal/auth/**` · `internal/authn/**` · 门禁 `go test ./internal/auth/... ./internal/authn/... -count=1`
- 登录失败不区分原因；令牌只存哈希
- Cookie 属性单一来源 `sessionCookie`
- `BackupEligible` 必须持久化

## api
必读 `api/AGENTS.md` · 路径 `api/**` · `internal/yamldoc/**` · 门禁 `make contract` · `go test ./internal/yamldoc/... -count=1`
- 真源只有五份 OpenAPI，不加第六份
- 字段 camelCase；空列表 `[]`，无事实 `status` 为 `{}`
- 改契约必跑 `make contract`，含 `adminSession` 双向对账

## web
必读 `web-src/AGENTS.md` · 路径 `web-src/**` · `web/**` · `internal/sitegen/**` · `cmd/sitegen/**` · `cmd/fe-preview/**` · 门禁 `make fe` · `make check-dist-fresh` · `make test-frontend` · `make test-frontend-v4`
- class 只能来自 `ui.css`/`tokens.css`/内联 style/Tailwind
- 颜色只用 tokens，不硬编码色值
- DOM 钩子是契约，改完必跑 `make fe`

## e2e
必读 `scripts/e2e/AGENTS.md` · 路径 `scripts/e2e/**` · `cmd/devseed/**` · 门禁 `make check-affected-map` · `make check-e2e-lock` · `node scripts/check-dom-contract.mjs`
- 新套件/新跳转必须同步 `affected-map.mjs`
- 禁止 `waitForTimeout` 当就绪，禁止吞断言
- 所有等待有界；不遗留临时目录

## cross
必读 `AGENTS.md` · 路径 `cmd/mutate/**` · `internal/store/schema.sql` · `internal/store/migrate.go` · `internal/server/mux.go` · `internal/server/api_deps.go` · `api/*.yaml` · `scripts/e2e/affected-map.mjs` · `scripts/check-comment-density.mjs` · `internal/archtest/**` · `AGENTS.md` · `.anotify/modules.json` · `go.mod` · `go.sum` · 门禁 `go build ./...` · `go test ./internal/archtest/... -count=1`
- `sharedHotspots` 文件改动必须跑 `make ci` + `make e2e-affected`
- `schema.sql` 只追加迁移块，`headVersion` 同步 +1
- 注释净新增 = 0（`check-pr-comments`）
