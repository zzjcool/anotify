# V4 全量实施冻结契约 · rev2 / A2

> 迁移自 .pi-orchestrator/v4/CONTRACT.md（2026-11-19，协调者工作区不再入库）
> snapshot-doc: 2026-11-19 迁移时的原件定格（文中数字是当时契约定格/实测，不是「现在是多少」的承诺）

A2（父会话正式执行细则补齐）：新增 `ANOTIFY_ARTIFACT_DIR` 作为每 attempt 独立系统导出目录的基础变量，替代不可重复运行的固定用户目录约定；原 D1～D6 产品方向不变，基础环境变量清单与脚本示例必须显式同步，不偷偷新增。

rev2（父会话实施编排修订）：在 T1 的纯协议/产物已稳定后拆出 T3 anode 并行，消除串行关键链，不减少功能或测试。T3 接收只读产物快照并成为 `internal/protocol` 唯一作者，T1 消费其冻结更新；新增传输接缝见 §7。

状态：用户已授权实施；父会话冻结分工与技术边界。设计基线 `368b489`。
语义权威：本文 §0 的 V4-D1～D9 决策索引 + `api/` 五份 OpenAPI + 代码与测试。原设计文档（含 `decisions.md`）已于 2026-11-19 整套移除（见 `docs/README.md`）；决策号只能锚定到本文。实现不得自行修改已冻结决策迁就旧代码/测试。

## 0. V4 已批准决策索引（唯一落点）

`@decision` 锚点解析到本表（`scripts/check-annotations.mjs` 的 `DECISION_DOC_CANDIDATES`）。原设计文档里的长文推导已移除，所以这里只留「决定了什么 + 实现在哪」；代码侧索引 `internal/decisions` 必须与本表双向一致 —— `Implementations` 的每个键都要在执行者文件里出现 `@decision <编号>`，确实没有代码落点的登记进 `NoCodeLanding` 并写明理由，两侧由该包的测试对账。

| 决策 | 内容 | 实现位置 |
|---|---|---|
| V4-D1 | 轻量资源 API：保留 spec/status 信封，`status` 只读、读时派生；不引完整 Kubernetes 框架 | `internal/store` 的 spec 结构体 + `internal/server/resource_capability.go`；`api/resource.yaml` |
| V4-D2 | 三层 `vars` 作用域（本机 / 中枢节点 / 中枢命名空间），逐键合并 + `configRevision` / `namespaceVarsRevision` | `internal/store/config.go`；`internal/protocol/hash.go` |
| V4-D3 | 安装只加不改：真冲突原子拒绝，整包零写 | `internal/pkgspec/plan.go`（动作矩阵）+ store 单事务写入 |
| V4-D4 | 安全执行：重试 / 租约 / 尝试 / emit 幂等 | `cmd/anode/internal/runner/runner.go`（`@decision V4-D4` 锚点）、`internal/lease/lease.go`、`internal/route`、`internal/protocol/emit.go` |
| V4-D5 | 运行环境与凭证：中枢只下发变量名，值留本机 | `cmd/anode/internal/execenv/execenv.go`；`internal/protocol/env.go` |
| V4-D6 | 有限保留与引用完整性：tombstone 物理回收 + 保留窗口 | `internal/server/capability_gc.go`；`internal/store` 的 prune 路径 |
| V4-D7 | **推送域整体退役**（用户决定，2026-11-25）：不再做「中枢把结果推送到手机」这件事。删除 `internal/push` 包、`devices` 表、`/v1/devices*`、`/v1/vapid-public-key`、`ANOTIFY_VAPID_*`、`notify:receive` / `devices:read` 两个 scope、`web-src/pages/receivers.html` 与其文案，以及所有把「推送到所有设备」当作产品承诺的文档与测试。**不保留 dormant 形态**：没有 `PUSH_UI_ENABLED` 开关、没有死代码 Sender、没有「以后翻成 true 即可」的注释 | 见 `docs/reports/retire-push.md`（删除清单 + 验证方式）；唯一残留 scope 是 `notify:send`（它护的是事件入口 `POST /v1/namespaces/{ns}/events`，与推送无关） |
| V4-D8 | **受控自动放置**：允许节点 tags 与能力级 placement 规则（`manual` 默认；`auto` 用扁平 `matchTags` 全部命中，空数组 = 所有已授权且未排空节点）；允许一个窄同步器只对账 `deployments` 意图行。明确不做 K8s labels/operators/taints、不做通用 reconciler、不加 `observedGeneration`、不改任务派发资格算法；标签不是权限（授权仍是节点申报 ∩ 中枢授权）；P1 不改节点协议。冻结 HTTP 面：`GET`/`PUT /v1/namespaces/{namespace}/capabilities/{name}/placement`（kind `CapabilityPlacement`，PUT 严格信封解码、`status` 不可写、未知字段 400、创建可省略 `metadata.resourceVersion`、更新必须 CAS 缺失 400 / 旧值 409 带 `details.current`，保存规则不改能力行 digest/版本/`updated_at`；`spec.mode` ∈ `manual`/`auto`，`spec.matchTags` 写入按 trim 后值归一/去重、最多 16 个、长度 1–32、匹配 `^[a-z0-9][a-z0-9._-]*$`，`manual` 必须为 `[]`；`status` 读时派生 `matchedNodes{name,online,tags,state}` 与 `excludedNodes{name,reason,missingTags}`，`state` 沿用能力 `status.nodes` 三态口径（`deployed`/`stale`/`missing`：当前 digest 的 applied 行为 `deployed`，其它 digest 的 applied 行为 `stale`，其余含 `pending`/`failed` 部署行均投影为 `missing`），`reason` 封闭集 `draining`/`namespace_not_declared`/`namespace_unauthorized`/`tag_mismatch`、判定优先级固定为 `draining` → `namespace_not_declared` → `namespace_unauthorized` → `tag_mismatch` 且单节点只报首个命中、`missingTags` 仅在 `tag_mismatch` 时非空并按字典序升序，`matchedNodes`/`excludedNodes` 均按节点名升序稳定排序（同名按节点 ID 升序），离线节点仍可匹配、`draining` 排除，`manual` 两个数组皆 `[]`）；`auto` 模式下 `POST …/deploy` 无论是否带 `nodes` 一律 409 `placement_auto`；Node tags 在 `POST /v1/nodes`、`PATCH /v1/nodes/{name}`、`PUT /v1/nodes/{name}/yaml` 三个写入口用同一校验（最多 16 个、不重复、原始字符串不做 trim 归一、长度 1–32 且匹配 `^[a-z0-9][a-z0-9._-]*$`；400 `value_invalid`，`details.causes[].field` 指向 `spec.tags` 或数组下标），旧库历史 tags 读取不受影响；不新增 `capability_audit` action，写成功打结构化日志 `capability.placement.updated` | `internal/server/resource_capability.go`（`@decision V4-D8`）；`internal/store` 的 placement 路径；`api/resource.yaml` |
| V4-D9 | **统一 Principal 与 AuthZ**（扩展 V4-D7 的 scope 口径：V4-D7 的推送域退役结论与历史文本保持不变，scope 不再只有 `notify:send`）：唯一真源在 `internal/auth`。**Scope 闭集**仅 `notify:send`（现有事件投递不变）、`console:read`、`console:write`、`admin`（内部/管理员），签发策略按凭证类型分开：现有 `api_keys` 与 `POST /v1/cli-auth/sessions` 签发仍只允许 `notify:send`；远端设备管理凭证本期不实现、不开放申请 `console:*`；Node CLI ServiceAccount 只允许 `console:read` / `console:write`，服务端拒绝 `admin`；本地 principal（Unix socket 对端身份）内置 `console:read` + `console:write` + `admin`；浏览器 session 现有角色语义保持不变（`member` 具备 `console:read` + `console:write`，`admin` 另有 `admin`）。**统一 Principal**：kind 闭集 `local` / `session` / `node_service_account`，预留 `external`；身份字段含 `userID` / `nodeID` / `serviceAccountID` / `localUID` / `scopes` / `allowedNamespaces`；请求 context 只由认证中间件注入，handler 统一走 `auth` / `server` 鉴权入口；认证解析链统一 session Cookie、Bearer（现有 API Key / Node SA，未来外部位 `CredentialProvider`）与本地 Unix socket 连接上下文注入 `local` principal，单个 handler 不再自读 `Authorization` 或只包 session 中间件。**授权矩阵**覆盖全部控制面 operation 且机械可检：读操作 → `console:read`；写/动作 → `console:write`；admin-only 必须 `admin`（本地 admin 或浏览器管理员会话）；现有匿名/限流/公开路由表不扩大。Node SA 仅能在显式 `namespaces` 白名单内操作命名空间级资源与动作，禁止节点写操作（drain/undrain/upgrade/reclaim/token 等）、系统配置、用户/角色/管理后台、API Key/会话管理、命名空间创建/修改/删除、命名空间凭据写（secret admin）；可读节点/部署等只读诊断信息，具体允许项在授权矩阵冻结；空 `namespaces` = 拒绝（fail closed），不得把 `*` 当默认通配。namespace 约束统一复用 `store.AuthorizeNamespace` / 现有 namespace scope 收口，不另写第二套解析。`RequireAdmin` / `adminSession` 语义适配多 principal：本地 admin 可通过 admin 检查，Node SA 永不通过，浏览器 session 行为不变；OpenAPI parity 测试必须继续证明每个 admin 路由有校验，不得放宽测试掩盖缺失。**OpenAPI 与审计**：Node SA Bearer 使用独立 scheme `nodeServiceAccount`，本地 Unix socket 在契约/文档说明（独立 scheme `localTransport`）；所有受保护 operation 显式声明可接受的 principal/scope，`openapi_parity_test.go` 双向对账同步更新。统一审计身份 helper `auth.AuditActor(ctx)`：session 保持用户名兼容，local 记为 `local:<uid>`，Node SA 记为 `node:<name>/<account>`；现有 capability/source/secret/playbook 审计 writer 与结构化日志使用同一 helper；不修改审计表封闭 action 词表、不记录凭据。**预留远端**：保留 scope 语义 / principal kind / 凭证解析器扩展点，不新增未实现端点、UI、空表或 dormant 开关。**非目标**：RBAC、命名空间成员表、多租户、第六份 OpenAPI | `internal/decisions/decisions.go`（`@decision V4-D9`）；执行面 `internal/auth` / `internal/server` / `api/*.yaml` |

## 1. 交付范围与非目标

- 全量切到 v4，不提供 v3 API/字段/端口/WS 帧/旧数据库迁移兼容分支。`schema.sql` 直建 v4 baseline，旧库明确拒绝，绝不自动删用户库。
- 能力只有脚本实现；删旧 handler/outputs/ports/priority/sticky/中枢能力 executor/notify-phone。认证、passkey、**设备授权（CLI / Passkey 补建）**等未被设计退役的独立域不得误删；推送域（VAPID / `devices` 订阅 / `receivers` 页）已由 V4-D7 整体退役，不得以「恢复误删」为名加回来——要重启必须新开决策。
- 保留 spec/status 信封与统一错误，status 读取时从事实派生，保留 resolved/observed 明细。不造持久化派生 status、通用 reconciler、generation/独立 CapabilityRevision、K8s labels/operators/taints、finalizer/级联卸载；受控自动放置（V4-D8）的例外边界仅限于节点 tags、能力级 placement 规则与只对账 `deployments` 意图行的窄同步器，不改任务派发资格算法、不加 `observedGeneration`、不改节点协议。
- 不加多中枢、RBAC、sandbox、中枢凭证模型、replay API，不擅自扩大功能。
- `.pi/settings.json` 是用户既有改动；禁止修改、暂存或提交它。禁止改 `.env*`、`.git`、`node_modules`。没有自动重置用户修改、删除用户目录的权限。

## 2. 团队与文件所有权（唯一 writer）

| 团队 | 独占文件 | 不得改 |
|---|---|---|
| T1 core-runtime | 全部 `internal/` **除 `internal/sitegen/`、`internal/protocol/`**；`cmd/` **除 `cmd/sitegen/`、`cmd/fe-preview/`、`cmd/anode/`**；`api/`；Go依赖文件（仅必要新增）、`Makefile`、Dockerfile(s) **除 `Dockerfile.anode`**、compose文件；`scripts/` **除下方 T2/T3 列出的文件**；`docs/contracts/CONTRACT.md`、安装/开发/测试/README/CHANGELOG说明 **除 `docs/anode-install.md`**；`.gitignore` 中新二进制忽略项 | `web/`、`web-src/`、T2/T3文件、已冻结的 v4 决策（本文件 §0，设计文档已移除）、根协调者工作区（不入库）的 `v4/PLAN.md`/`v4/STATUS.md`、`docs/contracts/v4/CONTRACT.md`、用户 settings/env/依赖目录 |
| T2 frontend | `web-src/**`；跟踪的 `web/**` 静态 JS/CSS/SW/assets（不提交生成HTML/hash dist）；`internal/sitegen/**`、`cmd/sitegen/**`、`cmd/fe-preview/**`；`scripts/v4-frontend.test.mjs`；`scripts/e2e/suites/frontend.mjs`、`i18n.mjs`、`i18n_coverage.mjs`、`ui_shift.mjs`、`ux_regression_19_23.mjs` | T1文件（尤其Makefile/api/schema/harness）、已冻结v4设计、根编排状态 |
| T3 anode | `internal/protocol/**`（接收 T1 已冻结代码后唯一作者）；新增 `cmd/anode/**`、`Dockerfile.anode`、`scripts/install-anode.sh`、`docs/anode-install.md`；自己的 `teams/anode/` 进度/接口 | store/artifact/ws/route/server/api/Makefile/其它scripts、T2文件、冻结v4设计、父状态；不得写T1旧worktree |
| 父会话 | 根编排契约/状态、集成决策、仅必要跨团队缝隙、最终合并及验收 | 不在团队写入中抢改其文件 |

三个 centurion 各一个隔离 worktree，团队成员 `worktree:false`。每个 worktree 同时只有一个 writer；可以并行只读 scout/review。成员不得自己再派写入 worker。centurion 负责按串行里程碑调度 writer，不在共享文件并发写。

## 3. T1 内部阶段与交付规则

T1 是一个 Go 原子交付单元，避免隔离的小模块因同 module 类型变更互相无法验收，且不靠兼容层恢复编译。

1. **G1 领域与存储**：artifact/spec/foldKey/digest；v4 baseline；cluster Node、配置三层、Task/attempt/lease事实、next/targets投影、目录 Playbook/render/回执/原子安装、去重与GC。先独立验证 artifact/store/protocol；允许中间旧依赖暂时编译失败，记录原因，不宣称整体通过，不合入父分支。
2. **G2 执行与节点接线**：route/trigger/source/ws/lease；消费 T3 冻结纯协议并实现中枢授权、emit派发、取消/结果及配置。`cmd/anode`、新安装入口和节点本机执行由 T3 并行实施；T1 负责 Makefile/旧 cmd/agent 与旧安装脚本退役、二进制分发和最终工具链接线，不另派 anode writer。
3. **G3 HTTP与系统装配**：namespace路径、spec/status DTO、CAS、派生状态、源/能力/包/任务/配置/部署、人工部署、auth/device未退役域；生成新的 OpenAPI 与契约门禁，删除旧生产兼容结构。
4. **G4 测试/工具链与整体验证**：devseed、E2E harness/WS fixtures及 T1 套件、命名/安装/构建/静态契约说明。全 Go 编译与相关单测、contract、E2E quick 通过后才能整队交付。

G1后产出可读的 `EXPORTED-INTERFACES.md`（团队自己的进度目录）记录实际 store/route/protocol 方法签名；后续成员按它实现，不再发明另一个公共类型。可变的内部实现接口不要求用户逐字段批准；与文档不一致则先上报父会话。

## 4. 跨团队接口冻结

### HTTP / UI

- 私有资源只使用 `/v1/namespaces/{namespace}/...`：capabilities/sources/playbooks/tasks/events/traces/edges/deployments。namespace和node管理为 `/v1/namespaces`、`/v1/nodes`；hooks为 `/v1/hooks/{token}`（token定位ns）。不提供旧扁平资源接口供新UI兜底。
- 资源读写按 `api-conventions.md`：`apiVersion/kind/metadata/spec/status`（列表为 KindList.items）；响应可选顶层 `warnings[]`（元素是 string 的写入期提示，空则整键省略；同名键在试跑回执 `CapabilityTestReceipt` 里是 `{reason,detail}` 对象数组，消费方按端点 schema 取元素，不要跨端点复用解析）。Source 的信封额外在**读侧**发 `warnings[]`：库里 config 过不了写侧校验时每条一句「写侧 400 的理由 + 读路径的生效口径」，确实回落的字段写明生效值，其余只说「可能与回显值不同」（#964）。camelCase，空数组为 `[]`，错误是 Status。不可用旧命名数组/key作为兜底。
- `metadata.name` 沿四主命名正则，`metadata.version`/`name@version` 保留；省略namespace由明确path/CLI补齐，显式与path不符400。
- API直接写status400，CLI/UI导入剥离status后提交。配置CAS必须传 `metadata.resourceVersion`，缺400、旧409；`resourceVersion`不是 `configRevision/namespaceVarsRevision`。
- 包POST创建同slug409、PUT整体换模板；GET `?includeBody=true` 给未渲染 files；render只读模板不读安装冲突库；install.body.dryRun 0持久写入，不落回执；普通install每次新回执；installs按 valuesDigest折叠，单回执通过installId读取。
- 源读取 `hookUrl`（授权读）/`secretSet`，不回显token/secret字段；写/读示例分开。源PATCH targets同事务重建入口投影。
- task.phase小写，waitingReason/nextAttemptAt/attempt/maxAttempts，envDiagnostics只名字+来源。Playbook未生效项不能伪装全绿。
- 认证/通知等未退役域原表达保持，但不在资源UI里保留旧资源compat adapter。

### 域模型 / 存储

- foldKey取 name+执行正文，排除 version/next/displayName；省略version先判等/分配再算含version的digest。显式同版内容不可变；next/displayName按既定例外原地更新、digest不变、不推节点。
- Edge是投影：能力 `spec.next` 和源 `spec.targets`；无port/priority/mapping/literals。无直接写Edge API。
- vars `local > node > namespace`，limits仅local/node两层并递归逐叶合并；Node cluster、授权=申报∩中枢授权；applied只机器层，namespace默认随任务内存使用。
- 同逻辑 Task 一行，attempt计数器；grant后attempt生效；重试钉版/params/ns输入，新执行节点重解析机器值；每attempt运行期间值固定。非幂等默认false，maxAttempts总尝试默认3，失联是否重排只看maxAttempts预算（idempotent仅为事实投影，见V4-D4）。
- 安装只INSERT新对象，不改已有路由，不删资源；能力next/源targets差异unapplied；kind/config/显式版本真conflict单事务整包0写。归一化defaults，省略自动token保留已有，显式token参与比较且差异脱敏。
- 用户显式删除可留下逻辑缺失引用，引用方状态报告，不新增in_use/finalizer。已被task钉住执行事实保留到引用安全GC。install不自动部署，部署默认是人工动作（placement `manual`）；placement `auto` 时由受控放置同步器（V4-D8）按扁平 `matchTags` 全部命中（空数组 = 所有已授权且未排空节点）对账 `deployments` 意图行，标签不绕过授权（节点申报 ∩ 中枢授权），不改节点协议。

### Node协议 / 执行

- 一个零依赖共享协议类型源（建议新增 `internal/protocol/` 或移出原 ws 的纯协议子包）。server/anode直接使用同一份Go定义，禁止各写snake/camel镜像；节点二进制不引SQLite/server依赖。不提供旧frame aliases。
- 配置子协议：hello/welcome/config.changed/config.get/config.applied，具体字段按config文档，只有机器值快照+revision/hash，未回传凭证值/完整白名单。
- 执行10帧按capability §8.5：task.dispatch/accept/reject、lease.grant/renew/ack、task.result/result.ack、task.cancel/cancel.ack。dispatch只assignmentId/proposedAttempt、不授lease/token；stale_config仅accept前reject不计attempt；grant由中枢生成leaseId/attemptToken并计attempt。固定默认TTL60s/续租20s/TERM宽限5s后KILL进程组；节点本地ACK deadline失效自行停，旧attempt结果/emit中枢权威拒绝。cancel槽位等processGroupReaped再释放；超过600s宽限仍无该事实时，按「中枢不再等这条执行」补reaped_at并释槽（#682，语义是放弃等待而不是进程已回收）。
- grant后启动前 missing_requirement/workdir_unavailable/home_unavailable 等确定性错误failed已计attempt，不重试；stale_config回pending/waiting_for_config不耗执行预算，不热循环。可靠infra事实/失联允许自动重试，判据是maxAttempts预算而非幂等标记（绝不重跑请写maxAttempts:1），普通script非零/timeout/cancel不自动重试。
- 本机一个HTTP emit网关默认loopback内核端口，可按文档unix形态；转中枢权威派发。请求 `{to,id?,data}`，Bearer attemptToken；无to missing_target400/CLI2；no_target仅Source.targets为空剪枝。可选id以逻辑(taskId,id)跨attempt去重，异to/data409；无id每次不同，不按旧seq自动业务去重；剪枝200 taskId:null/eventId/pruned，exit0。exit5只表示结果未知，可能已派发，不能凭shell退出码推断infra自动整任务重跑。
- 只有serve/install/emit三个公开子命令；改二进制与服务/config名为anode/anode.yaml/anode.service，不加旧命名alias。curl安装脚本只负责下载并调用anode install（或与它保持单源的最小引导），不能存在两套不同初始化语义。
- PATH=守护进程启动基线且探测/执行同源，本轮run.env不能覆盖PATH；HOME可显式绝对目录；envPassthrough完整名单仅本机、禁PATH/HOME/ANOTIFY_、只按显式变量名透传且run.env同名优先。值不进vars/中枢/诊断快照，实际用到名字可诊断。files静态路径与限额写入校验；真实symlink边界执行前files_escape。0600/入口0700，告知用户目录同名覆盖副作用。

### 保留与物理清理

- 系统配置 `retention.resultTtlSec`默认604800、eventTtlSec/taskTtlSec默认2592000；0永久。task行终态计时，活动task不GC；事件/trace/id窗各自计时及引用组安全保留。
- 默认system创建任务/结果目录7天；artifact复制到独立托管结果目录，API指托管副本；不删除用户workDir内任何原文件/产物，拒绝其与系统GC根重叠。回执/installedFrom引用不随30天事件窗口破坏。
- deliveryId业务去重窗与内部eventId不同；为引用延长实体保留不延长既定业务去重窗。observed最近一个逻辑task，清理后如实空数组，不杜撰历史。

## 5. 测试/验收与防伪绿灯

- 每个 writer 必带verify数组。阶段验收只跑该阶段闭包，但整体交付必须 `go test ./... -count=1`、`make contract`、E2E quick（T1）及 `make fe`、sitegen测试、新前端单测、页面检查（T2）。
- 可删除纯旧语义专属ports/priority/迁移测试，但必须在团队测试映射表列旧用例→新契约用例；不全删测试、不skip、不弱化断言迁就产品bug。认证/passkey/设备授权等保留功能回归不得丢（推送域已退役，见 V4-D7）。
- 必测：digest/next不出版本；字段往返；ns授权+三层配置+CAS；12格安装+dryRun+源targets差异+token省略；重复delivery/id不同payload/过窗；emit跨attempt幂等和剪枝；stale无attempt/grant唯一授权/旧attempt拒绝；取消回收；非幂等按预算重跑且同执行不并跑；干净环境/凭证白名单；files_escape/用户目录GC安全；raw包体/实例溯源/派生status。
- 父会话交叉集成后重建 `make fe` 和 `make build`，跑全量 `make e2e`、`make ci`、目标页面dark/light及桌面/手机 `web_verify`。全量E2E只在最终集成门禁跑，不让每个小阶段重复全量。
- 中间Go依赖编译失败是阶段状态，不是完成；不得用legacy structs/stubs/fallback接口掩盖。团队交付须真实v4闭环，不得自行缩减核心范围/以时间不足宣布全量完成。

## 6. 上报与集成

- 团队自己的进度、接口清单、测试映射、问题写入协调者工作区的团队目录（`v4/teams/{core-runtime|frontend}/`，不入库），不要改父STATUS/PLAN/CONTRACT。
- 父会话先fresh review（正确性/覆盖/简洁性），重大项返修；在当前 `feat/p9-capability-v4` 集成分支按 T1→T3→T2 合并；团队不得自行 merge 其他团队。T1/T3 间的纯协议/产物快照交换仅为父授权依赖同步，不是合并其它团队产品工作。中间代码提交仅留各自交付分支。
- 契约矛盾必须上报父会话决定，不擅自改冻结v4设计。文档在另一分支看不到时要任务卡内容，不另建同名权威。
- 实施交付可能由harness生成隔离分支/MR，只有父会话决定最终合入；不推当前集成分支或用户settings。

## 7. rev2 · T3 接缝与依赖快照

侦察核实基线：T1 `ba21a89` 的 protocol/artifact（已含 `38cc153` hello扩展）两目录无未提交改动。T3 先接收父保存的纯依赖补丁，仅在自己的隔离 worktree 应用；artifact 为只读支持快照，protocol 从此归 T3 单一作者。T1 后续不得自行修改 protocol，而是接收 T3 的冻结快照；应用他队权威支持快照不算自行创作双版本。

### N1 最先冻结（先向父交快照，再做完整节点）

- 导出环境常量：`EnvEmitEndpoint`、`EnvTaskToken`、`EnvTaskID`、`EnvParamPrefix` 及 A2 正式补充的 `EnvArtifactDir`（`ANOTIFY_ARTIFACT_DIR`），值沿批准契约；统一参数环境名函数（例如 `ParamEnvName(string) string`），行为必须与现有 artifact 归一化/碰撞规则相同，测试大写/数字/符号/碰撞。T1 artifact 校验在后续闭包直接调用共享函数，避免两套。
- 导出机器配置hash函数（例如 `MachineConfigHash(map[string]string, Limits) (string,error)`）：默认值归一化后，以字段 `vars`、`limits` 的 canonical JSON（map按键排序）算 SHA-256、输出 `sha256:<hex>`；空map与nil归一为 `{}`，limits中的perCapability同理。不包含 revision、namespace默认、token、宿主凭证、envPassthrough；两侧只用同一实现。
- 能力投递是人工部署动作（及 V4-D8 受控放置同步器写入的部署意图）的传输接缝，不新增自收敛控制器（受控放置同步器只对账 `deployments` 意图行，不是通用 reconciler）：`capability.deploy` 中枢→node 只带 `requestId/namespace/name/version/digest`；节点按身份认证 `GET /v1/node/capabilities/{digest}` 获取不可变 Artifact 文档并校验digest/路径/规格后缓存；`capability.deployed` node→中枢回 `requestId/namespace/name/version/digest/status/error?`（applied/failed）。两帧进入统一Decode/方向表，不别造同名snake版本。
- T1 人工deploy动作写部署意图/事实，向目标在线节点发送通知；离线节点在重连时重放已明确请求的未完成部署，不运行通用reconciler（V4-D8 窄同步器只对账意图行，不在节点侧运行控制器）。artifact GET只允许有效Node身份且该digest在本节点允许ns的明确部署目标中，不能凭已知digest跨ns读私有代码。namespace交集/节点身份验证仍适用。
- 标准节点WS端点是 `/v1/node/stream`（protocol导出 `NodeStreamPath`），不新增 `/v1/node/ws`、`/v1/agent/ws` 或旧路径兼容alias。anode.server空path或仅`/`时补标准path；显式非根path保留用于反向代理映射，凭证不塞query。`GET /v1/node/capabilities/{digest}` 200直接返回完整 `artifact.Artifact` JSON（apiVersion/kind/metadata/spec和run.files，无data/artifact wrapper和派生status），客户端验证规范/digest与deployrefs后原子缓存；这是受Node鉴权的内容通道，不适用公开Resource四键status要求。
- T1负责新Node GET路由、部署通知producer及回执落事实；T3负责客户端获取/校验/cache/回执。不把整份脚本塞进受软上限约束的WS帧，不把安装包安装与部署合并。
- 已有配置/执行/升级/logs帧语义不变；shared协议更新必须包含实际Go字段、JSONtag、Decode、方向校验和具名测试，N1交 `PROTOCOL-HANDOFF.md` 后冻结，T1再接快照开始G2。必要修正经父协调，不双方私下改字段。
- 父批准补本地HTTP→中枢权威的 `task.emit` 上行（requestId/taskId/attempt/leaseId/attemptToken/to/id?/data）与 `task.emit.ack` 下行（requestId/taskId/attempt/httpStatus+互斥response或error，复用HTTP DTO）。requestId仅RPC关联不是业务seq；业务去重仍(taskId,id)。中枢当前授权验证与接受/派发同事务，旧attempt不能借已存在id绕过授权。node等待有界timeout、断连结果未知CLI5，不自动重发无id；迟到ack不得串另一个HTTP请求。protocol由T3统一定义并先交最终N1快照，T1消费，中枢和节点行为测试各自所有权；完整裁决记录 `/tmp/anotify-v4-emit-ws-approval.md`。

### 运行产物与日志 attempt（A1补充）

详见父 `ARTIFACT-HANDOFF.md`：既有 logs_request/response 增可选attempt/实际attempt，HTTPprevious定位历史attempt与node。运行产物只通过node出站流式PUT `/v1/node/tasks/{taskId}/artifacts/{sha256}` 到中枢（现Node身份+当前attempt授权，完成发布时再CAS验权），不新增node监听或Artifact大WS帧；Task下载使用namespace子路径、实际manifest授权、7天副本过期410，原用户文件不删除。共享header/路径常量T3唯一作者，T1中枢spool/引用/GC/下载，T2只用正确链接与过期状态。A2 正式登记入口采用每 attempt 独立系统 export 目录（0700、唯一后缀），以 `ANOTIFY_ARTIFACT_DIR` 提供给脚本显式写待导出文件；不增加 run 字段/第四 CLI，不扫描 stdout，不因用户目录中旧固定输出目录存在而拒绝。节点安全枚举/托管复制/上传，空目录才是真实空结果；运行期创建/枚举错误不可假空。结果 TTL 只动系统目录，两个共享工作目录任务与逻辑任务重试不混产物。

### 物理 slot / 历史回收（A3补充）

槽位不变量见 `internal/protocol` 的 slot 帧与 `cmd/anode/internal/runner` 文件头（`slots_test.go` 有具名回归）：Node accept前预留slot，grant echo相同slot和assignment；dispatch同一有界assignmentExpiresAt窗口但不授执行权；cancel/ack带历史leaseId/slot，旧reaped事实只回收旧occupancy不恢复执行授权。hello busy/slot显式presence，未知不idle，config.applied可附实例；不按phase/rehello假回收。原reject闭集正式扩stale_config|slot_unavailable，均启动前不计attempt，无真实容量回waiting_for_slot。wire每instance concurrency旧模型删除，limits预算不变。共享协议T3唯一作者、T1S阶段消费，当前各自单writer不并发抢写；不引bootId/occupancySeq框架或新帧。

### 并行验证边界

- T3只依赖protocol/artifact及纯schema工具，不导入store/ws/server/lease/executor，节点不得链接SQLite。T1不用等待完整anode即可按冻结protocol实现server，真实端到端仍等最终集成。
- 纯依赖快照可在团队分支记录support commit，交付时明确哪些来自T1、哪些T3原创。父最终T1→T3合并，相同权威代码只保留一份，不把support快照假装独立产品实现。
- 单writer规则不变：T1当前G1-4不停；T3新worktree独立作者不占其writer。T1旧cmd/agent退役/Makefile/安装器自测由T1接线；新脚本只按anode install单源初始化，禁止保留旧CLI alias兼容。
