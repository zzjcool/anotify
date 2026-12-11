# AGENTS.md · Anotify 子 Agent 专属约定（必读）

> 你是 Anotify 实施团队的一个子 Agent，在协调者（主 pi Agent）编排下工作。
> 开工前必读：本文件（仓库级红线）+ `DEVELOPMENT.md`（开发总纲）+ **你所改 area 的模块约定**（见 §0）+ 相关包的 `*_test.go`。
>
> **编排层事实**（2026-11-16 校准）：本仓库可用的子 agent 角色是
> **scout（只读侦察）/ worker（实现）/ centurion（带队的隔离交付单元）**。
> 旧文档提到的 pm / designer / frontend / tester / reviewer、workspace `.pi/agents/`、
> workspace 级 `AGENTS.md` **都不存在**（仓库上级目录没有这个文件）。不要按它们安排职责，也不要引用。
>
> **为什么需要 §0 这张表**：pi 只从「工作目录 + 祖先目录」加载 `AGENTS.md`，子目录里的模块约定必须显式读。

## 0. 模块索引（改哪块就读哪份 AGENTS.md）

机器可读真源见 [`.anotify/modules.json`](.anotify/modules.json)（与下表由 `make check-agents` 双向对账，供 `issue-fix` 等自动流程按模块分发与跑门禁）。

| area | 目录 | 模块约定 | 状态 |
| --- | --- | --- | --- |
| `store` | `internal/store/` | [`internal/store/AGENTS.md`](internal/store/AGENTS.md) | ✅ 已写 |
| `server` | `internal/server/`、`cmd/server/`、`internal/resultspool/` | [`internal/server/AGENTS.md`](internal/server/AGENTS.md) | ✅ 已写 |
| `routing` | `internal/route/`、`internal/source/`、`internal/sourcespec/`、`internal/trigger/`、`internal/schema/`、`internal/lease/` | [`internal/route/AGENTS.md`](internal/route/AGENTS.md) | ✅ 已写 |
| `playbook` | `internal/pkgspec/`、`internal/artifact/`、`examples/playbooks/` | [`internal/pkgspec/AGENTS.md`](internal/pkgspec/AGENTS.md) | ✅ 已写 |
| `node` | `cmd/anode/` | [`cmd/anode/AGENTS.md`](cmd/anode/AGENTS.md) | ✅ 已写 |
| `edge` | `internal/protocol/`、`internal/ws/` | [`internal/protocol/AGENTS.md`](internal/protocol/AGENTS.md) | ✅ 已写 |
| `auth` | `internal/auth/`、`internal/authn/` | [`internal/auth/AGENTS.md`](internal/auth/AGENTS.md) | ✅ 已写 |
| `api` | `api/`、`internal/yamldoc/` | [`api/AGENTS.md`](api/AGENTS.md) | ✅ 已写 |
| `web` | `web-src/`、`web/`、`internal/sitegen/`、`cmd/sitegen/` | [`web-src/AGENTS.md`](web-src/AGENTS.md) | ✅ 已写 |
| `e2e` | `scripts/e2e/`、`cmd/devseed/` | [`scripts/e2e/AGENTS.md`](scripts/e2e/AGENTS.md) | ✅ 已写 |
| `cross` | 跨模块改动与 `sharedHotspots` | [`AGENTS.md`](AGENTS.md)（本文件） | ✅ 已写 |

**硬规则（写成可检查的动作，因为宽泛说法会被窄任务绕过）**：

1. **本次会话的第一条工具调用**必须是「读本 area 的模块约定」；若该 area 还没有模块约定，就读本文件 §0 这一行并明确声明「该 area 暂无约定」。这条**没有执行者**（没有脚本解析 session JSONL），别把它当成已被门禁覆盖。
2. 模块约定与本文件冲突时**模块约定优先**（它更具体）；两者都不能覆盖 `docs/contracts/` 下的契约与 `api/` 五份 OpenAPI（语义/接口判据）。
3. 派发卡的第一行固定写：`0. 第一步读 <area>/AGENTS.md`。

> **防漂移守卫**：`make check-agents`（已接进 `make ci`）校验——本表「已写/待写」与真实文件是否一致、
> 模块约定里的 `path:line` 引用是否还落在真实行范围内、模块文件是否超 80 行、
> 入口必读文档（`DEVELOPMENT.md` 等）里的代码指路只能是 `path#Symbol`；外加 #1176 的三条：
> ①入口文档里反引号包住的仓库路径必须真实存在（点名已删/已退役路径时，该行加 `agents-ref-ignore`）；
> ②必读面有字节预算（`.anotify/doc-budget.json`，硬上限根 16KB / 模块 8KB，其余只许降 —— `--update-doc-budget` 只降不升）；
> ③`docs/agent-context.md` 必须等于 `make agent-context` 的生成结果且 ≤8KB。
> 它红了就是文档过期了：**改文档，不要改守卫**。

> **必读面有多长**：`docs/agent-context.md`（≤8KB，`make agent-context` 生成）是 189KB 入口文档的索引：
> 每个 area 一行「必读哪份、跑什么门禁、绕开哪 3 条红线」；红线与门禁的真源在 `.anotify/modules.json`。

## 1. 环境与工具链

- Go 拉依赖统一用：`GOPROXY=direct GOSUMDB=sum.golang.org GOTOOLCHAIN=auto`
  （直连不经过镜像代理；官方校验和；需要时自动补 go1.25 工具链）
- Node 22 可用；系统 Chrome 可供 `web_verify` / Playwright 无头验证
- Docker 可用（仅用于最终镜像构建，开发期用 git worktree 隔离）

## 2. 工作方式

- 你在协调者分配的 **git worktree**（如 `wt-store`）里工作，对应独立分支
- **不要**改动你任务范围之外的文件；不要动别人的 worktree
- 代码遵循各包契约（`api/` 五份 OpenAPI 真源 + `internal/store/schema.sql` + `internal/protocol/doc.go`）
- 模块级红线见 §0 表里各 area 的 `AGENTS.md`；本文件是仓库级约定

## 3. 代码规范

- **Go**：gofmt；包注释；错误用 `fmt.Errorf("...: %w", err)` 包装；表名/字段严格按 `internal/store/schema.sql`
- **前端**：纯静态 HTML + Tailwind CDN + `tokens.css`（颜色只用 tokens 变量，不硬编码色值）；无构建框架
  - **class 纪律（硬红线）**：HTML 里的类只允许三种来源——① `ui.css`/`tokens.css` 组件类、② `ui.css`/页面内联 `<style>` 里定义的类、③ Tailwind 工具类。**禁止自造无定义的类**（如 `input-field` 这种不在任何 CSS 里的类，Tailwind CDN 会静默不生效，导致风格脱节）。`make fe`/`make sitegen`/`make dev` 已接入 `scripts/check-classes.mjs` 死类守卫，会拦住这种类；手写新类前先确认它落在上述三个来源内（若想要新组件类，就加进 `ui.css`）。
- **API 契约**：JSON 字段统一 camelCase（给结构体加 `json` tag）；空列表返回 `[]` 而非 `null`

- **在飞去重表只有一份**：`internal/inflight.Table`（`TryAcquire`/`Release`，可选 `Max`/`TTL`；
  超限、过期与「满了挤掉最旧」各打一条带计数的 WARN）。手写 `map[...]` + `TryLock` 的形态由
  `internal/inflight` 的 `TestNoHandRolledInFlightTables` 判红（#952）；它只用标准库，节点侧也放行。
- **注释纪律（硬红线，2026-11-29 业主明确要求）**：
  - **禁止写「代码里的那种注释」**——解释这段代码在做什么、步骤说明、把函数名换个说法重写一遍。
    这类注释在代码改动后必然过时，而过时的注释比没有注释更有害（它会被当成事实）。
  - **新增注释一律不写：一个 PR 的净新增注释行 = 0（doc 也算）**——2026-12-07 业主明确要求。
    要解释就写进 commit message / PR body / `docs/`。判据是 `node scripts/check-pr-comments.mjs`
    （merge-base..HEAD 的净增量，含未跟踪文件），已接进 `make ci` 与 `.anotify/modules.json` 的
    `commonGuards`；例外只有锚点行（`@guard`/`@decision`/`@count`）与新增的守卫脚本本身。
    <!-- @guard scripts/check-pr-comments.mjs#PR_COMMENTS_ADDED -->
    **唯一窄口**：新增 `.go` 文件的首行单行包注释（`// Package <name>` 紧贴同名 `package`）——
    `make lint-go` 强制每个包有包注释，新包绕不开它；边界与红/绿自测见 `docs/lint-guards.md` §3.3。
  - 存量注释的判断标准：**删掉它，读者会不会做出错误决定？** 不会 → 删；会 → 留下并带锚点
    （`#issue` / `docs/` 路径 / `TestXxx` 用例名），见 `docs/lint-guards.md`。
  - 注释密度棘轮（`scripts/check-comment-density.mjs`）管**存量**：doc 注释只计量、不判红；实现注释为单向天花板（只拦增长，减少放行，定期 `--update` 锁定更低上限）。
    **棘轮红了的唯一合法动作是删注释**：改脚本里的基线数字、给新注释找「有锚点」「是真约束」的理由都不算 ——
    新注释自己付账，在**同一目录**删掉等量能自述的注释（先例 #700）。`--update` 只许把基线往下锁。
    被 review 抓到抬基线会被打回（#865 第 3 轮）。

- **v4 契约**：以 `docs/contracts/v4/CONTRACT.md`（含 V4-D1～D6 决策索引）为准；不保留 v3 API/协议/旧库迁移兼容层。v4 开发期的「重建 baseline」例外已随发布（tag）结束，现状是 baseline 冻结、只追加迁移块（见下一条）。
- **store 层**：新增字段必加"往返一致性"单测（存什么读什么）。schema 变更的当前规则见
  [`internal/store/AGENTS.md §3.2`](internal/store/AGENTS.md)：**baseline 冻结，只追加迁移块**——
  `schema.sql` 是 baseline 块 + 增量块（每块首行 `-- +migration N`），`internal/store/migrate.go#headVersion`
  必须等于最后一块；加表/加列 = 追加 `-- +migration N` 块（`ALTER TABLE … ADD COLUMN`
  + 回填 + 索引）并把 `headVersion` +1，**禁止原地改 baseline**（已记账到旧版本的库会缺列）。
  参照结构按「已记账到的版本」重放（`internal/store/migrate.go#schemaLayoutAt`），所以记着 1..k 的 v4 库
  在 `Open` 时会被**就地迁移**到 head，不需要删库；只有 v3/更旧、未知布局、或记账超过
  `headVersion` 的库报 `ErrUnsupportedFormat`（不改写、不删数据）。
- 提交信息：`type(scope): 中文描述`，`scope` 用 §0 的 area 名，如 `feat(store): 事件分页改 keyset`

## 4. 完成后上报（必须）

裁决只写成派发方指定的 `agent-verdict.json`：

```json
{"ok": true, "pr": "<PR 链接>", "branch": "<分支名>", "reason": "<一句话>"}
```

`ok: false` 时 `reason` 必须写清卡在哪一步。产物清单、自测命令与**真实输出**写进 commit message 或 PR 正文 ——
那是 review 的证据，不需要第二种固定格式。旧的 `DONE <任务ID>` 四段文本已删：全仓没有脚本解析它（#1176），
没有执行者的格式只会被各说各话地照抄。

## 5. 协调者验证（你不算完成）

你报 DONE ≠ 完成。协调者会**独立验证**（跑 `make e2e` / 契约 / web_verify）。通过才在协调者的本地任务台账（协调者工作区，不入库）标 ✅；不通过会退回并注明原因，你需返工。

**铁律**：

- 发现产品 bug 时**不要改测试断言迁就**，明确上报"发现产品 bug：xxx"，由协调者决定修产品还是调测试
- 不要为"让测试通过"而弱化断言

## 6. 关键陷阱（必读，避免重蹈）

详见 `DEVELOPMENT.md` 第 8 节。要点：

- **BackupEligible**：注册时必须持久化 `cred.Flags.BackupEligible`，否则登录校验不一致报错
- **推送域已退役（V4-D7）**：`internal/push`（agents-ref-ignore：已删除）、`devices` 表、`/v1/devices*`、VAPID、
  `notify:receive`/`devices:read` 都已删除，别再按旧记忆去改这些文件（它们不存在了）
- **依赖边界对每个 area 都生效（#1164）**：真源是 `.anotify/modules.json` 每个模块的 `importAllow`
  （`store` 另有 `importDeny` 做全量分类），执行者是 `internal/archtest`（`go test ./internal/archtest`），
  双向判红：白名单外的本项目 import 红、白名单条目过期也红。`store` 只允许
  `internal/artifact`/`internal/backoff`/`internal/jsonutil`/`internal/pkgspec`/`internal/protocol`/`internal/sourcespec`/`internal/timefmt` —— `internal/pkgspec` 是
  目录安装包的**纯逻辑下沉层**（store 存包体/装计划/回执都要它），它不是「另一个 area 的领域包」；
  `server`/`ws`/`lease`/`auth`/`api` 是分层倒挂；`route`/`source` 反过来 import store，
  写进白名单就是环 —— 别再照旧记忆把它们当「可依赖的叶子包」
- **空列表返回 `[]`**：别返回 `null`，否则前端误判"未连接"
- **schema 变更按 `internal/store/AGENTS.md` §3.2 走**：baseline 冻结，加列 = 追加 `-- +migration N` 块
  并把 `headVersion`（`internal/store/migrate.go#headVersion`）一起 +1；漏 +1 则新块永远不被应用（`schemaLayoutAt` 也拿不到参照结构）。
  原地改 baseline 会让「已记账到旧版本」的库缺列/多列 → `Open` 报 `ErrSchemaInvalid` 具名拒绝（不迁移、不删数据）；
  `CREATE TABLE IF NOT EXISTS` 不改已存在的表，这也是必须追加块的原因。

## 7. 测试要求

- **改 Go 代码**：相关包 `go test` 必须通过
- **改前端**：`web_verify` 逐页无 JS 错误/溢出；改完 `make build` 重新指纹
- **纯视觉/样式微调（不改 DOM 契约、Go、API）**：`make fe` + 目标页 dark/light 截图即可迭代；需要时单跑 `./scripts/e2e/run_all.sh --serial frontend`，**不必每轮全量**
- **push / 开 PR 前**：工作区必须已经包含 `origin/main`（`git merge-base --is-ancestor origin/main HEAD`），然后 `make pr-ready` 退出码为 0。这是唯一放行口：`make ci` 再加 `make e2e-affected`，与 GitHub PR 相同。相关包的 `go test`、`make fe`、`make test-affected`、`make e2e-quick` 都只是内环反馈，不能代替它（注释棘轮、`check-affected-map`、`test-frontend-v4` 都不在这些命令里）。退出码取 `make` 的，不要写 `make pr-ready 2>&1 | tail`。合入 main 之后又改了，再跑一遍。全量 `make e2e` 只在 nightly / `full-ci` 跑，不要每条 PR 都跑
- **同机并发**：e2e 矩阵入口有机器级 flock（`${TMPDIR:-/tmp}/anotify-e2e-<uid>.lock`），等锁上限 `E2E_LOCK_WAIT`（默认 900s）、超时 exit 75 并打印持锁者；`E2E_LOCK=0` 是**显式**逃生口（只在确认没有共享资源冲突时用）。锁在**矩阵**层，`--parallel` 的套件照旧并发；语义与自测见 `E2E_TESTING.md`「机器级互斥」
- **改 Go / API / DOM 契约 / 新功能**：仍跑相关包测试 + `make e2e-affected`（全量只在 nightly / `full-ci`）
- **同一事实只有一处规范句**：e2e「什么时候跑全量」以本节为准，其他文档只许链接，不许复述（复述会腐烂成相反口径）
- **新功能**：必须加对应 E2E 套件或单测覆盖
