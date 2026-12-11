# #805 review 第 2 轮返工记录（PR #827）

> frozen-doc: #1164 把 `internal/playbook` 更名为 `internal/pkgspec`（安装包纯逻辑下沉），下面记的命令与输出是当时那一跳的原件

对象：`pi-subagent/issue-805-r1` 上的追加提交（不 force push、不重开 PR）。本文件只记「review 每条
怎么裁决 + 为什么」，实现细节看代码与用例；第 1 轮的账在 `docs/reports/805-review-r1-fixes.md`。

## 0. 先说清载体：第 2 轮评论在 GitHub 上是截断的

- `gh api repos/zzjcool/anotify/issues/comments/7266205017` 的 `body` 只有 487 字，结尾是一个孤立的
  `\`，断在「【阻塞 1 · 本 PR 引入的行为回归】schema.MissingRequired 用子串嗅探 \」；`created_at ==
  updated_at`，说明发布时就是断的，不是被后来编辑掉。
- 截断不是 GitHub 干的：review 能力的发布脚本用单行 sed 抽 findings ——
  `/var/lib/anode/capabilities/328cf752a4bf5e4d4cd8903b3d07ec589a7ff65b2fee6c3fe35f4f8397665dcd/artifact.yaml:123`
  的 `s/.*"findings": *"\([^"]*\)".*/\1/p` 遇到第一个转义引号就停，`:125` 把它贴成评论正文。
  第 1 轮同一条路径断在 `doc[\`（完整版 5334 字，GitHub 上 1843 字）。
- 完整 findings 的唯一载体是发那条评论的第 2 轮 review 任务的 `agent-verdict.json`（本地任务记录里
  只有 emit 行，任务 id 以 `tsk_BCxTPRS` 开头）；
  本机没有它的结果目录（`/var/lib/anode/results/74736b5f4243785450525374704869317a506a544f6f` 不存在），
  全盘检索 `阻塞 1` / `主体方向对` / `7266205017` 只命中我自己抓下来的截断 dump。也就是说
  **「阻塞 2」的正文一个字都读不到**（不是我不认，是没有原文）。

所以本文件按「可读的逐条处理 + 不可读的按同一类风险自查」记账，**没有静默跳过**：§1 是能读到的
那条；§2 列这一轮 delta 里自查出的、与本轮同类（本 PR 引入的行为/描述与实现不一致）的全部改动，
请以完整原文复核，缺哪条我补。

## 1. 阻塞 1（可读）：`MissingRequired` 用子串嗅探 → 改成结构化 `Missing`

**问题**：`schema.MissingRequired(msg)` 对 `schema.Value` 返回的整句话做
`strings.Contains(": missing required field ")`，而那句话里嵌着路径与**用户值**
（enum 分支是 `%s: value %v not in enum %v`）。于是一个枚举不符只要值里带了
`x: missing required field "dir"`，就被判成「缺必填」。

**实测（旧提交 26f75c1a，把新用例贴过去跑）**：

    --- FAIL: TestPrepareParamsReasonCodeCannotBeForgedByValue
        params_test.go:549: 枚举不符应为 param_type，得到
        prune=&{Reason:param_missing Detail:meta.kind: value x: missing required field "dir" not in enum [ok]
        Field:params.meta}

**改法**：新增 `schema.Violation{Msg, Missing}`，由产生错误的那一处（`internal/schema/schema.go`
`valueObject` 的 required 分支）直接置位；`Value` 保持字符串 API（只交 `Msg`），新增
`ValueViolation` 给要分类的调用方；`schema.MissingRequired` 与那个 marker 常量一并删除
（全仓唯一调用点是 `ParamProperty.CheckKeywords`，现在直接取 `vio.Missing`）。

**用例（会咬住旧代码）**：

- `internal/schema/schema_test.go` `TestValueViolationMissingIsStructural`：缺必填 → `Missing=true`；
  值里含那句提示的枚举错误 → `Missing=false`，且 `Value` 与 `ValueViolation.Msg` 同一句话。
- `internal/route/params_test.go` `TestPrepareParamsReasonCodeCannotBeForgedByValue`：同一输入在本
  提交上报 `param_type`/`params.meta`，在 26f75c1a 上报 `param_missing`。

**口径不变**：嵌套缺必填的三种形状仍是 `param_missing`（用例
`TestNestedRequiredMissingOutsideDeclaredProperties`、`TestPrepareParamsNestedRequiredWithoutProperties`
未改断言）；`param_type` 的文案一字未动（仍是 `<path>: missing required field "<name>"` 之外那几句）。

## 2. 阻塞 2（读不到）：本轮自查后改掉的四处

按「本 PR 引入的行为/描述与实现不一致」这一轮审的重点，我把 26f75c1a 改到的文件逐个过了一遍，
下面四处是真的不一致，一并改掉：

### 2.1 轮内续租按 item 条数而不是按耗时

第 1 轮阻塞一 b 的修法是「ingest 每二十条续租一次」，而轮内一条 `Ingest` 的耗时不可预估：
这些 item 慢到超过 `timeoutMs + 60s` 就丢锁，第二个实例合法进来——这正是 PR 描述里
「慢轮不会因为 ingest 超过超时就丢锁」的反例。改成 `PollLease.renewIfDue`：**过半租期就续租**，
每条 item 之前判一次（判据是耗时，不是条数）。用例 `internal/source/poll_test.go`
`TestPollLeaseRenewIsTimeBased`（不到半租期不续、过半租期必续、丢锁后不再续）。
`store.RenewSourcePollLease` 的 doc 写明「调用方要按耗时续租，不能按每 N 条」。

### 2.2 `contentHash` 在 webhook/manual 上的报错文案是错的

`internal/sourcespec/envelope.go` 对 `withItems=false` 的 `contentHash` 报
「config.envelope 不认字段 "contentHash"（允许：deliveryId / payload / type）」——它其实是认的键，
只是 poll 的 items 形态才有去重退路。改成点名口径：
「config.envelope.contentHash 只在 kind=poll 的 items 上有意义（webhook/manual 不认去重退路）」。
（错在两点：说「不认这个字段」、且把 `contentHash` 从允许清单里漏掉，用户会以为键写错了。）

### 2.3 `PassThrough` 的用例名与断言矛盾

`properties: {}`（显式声明空 properties、也没设 `additionalProperties:false`）在 JSON Schema 语义下
等于「没有字段约束、多余键允许」，本 PR 让它原样透传；但用例名还叫
`TestPassThroughOnlyWhenPropertiesAreAbsent`，而它的表里 `{"type":"object","properties":{}}` 的
`want` 是 `true` —— 名字在说「只有不写 properties 才透传」，断言说「写了空的也透传」。
改名 `TestPassThroughWhenNoPropertiesDeclared`，断言与表一字未动。
口径记在这里：**没声明任何字段就把入参原样进 params；要拒绝多余键必须显式写
`additionalProperties:false`**（那种情况报 `param_type`，行为与 #580 一致）。

### 2.4 不变量 ④「双进程只一家跑」在租约写失败时不成立

`internal/source/poll.go` 的 `Poller` doc 写「每轮先抢 `sources.poll_lease_until` 的租约……
双进程/误启双实例时只一家跑」，但 `claim` 在 DB 写失败时按「照旧跑」返回空租约（第 1 轮阻塞一 a
要求的行为），那一刻只有进程内 in-flight 在兜。把这句话补进 doc —— 注释不该替实现许下做不到的承诺。

## 3. 第 1 轮八条的复核

一～八 已由 26f75c1a 处理（逐条见 `docs/reports/805-review-r1-fixes.md`），本轮重跑对应用例无回归。
唯一的行为调整是 §2.1 的续租判据——它只让不变量 ④ 更强，接口与库结构没动（`poll_lease_until`
列、migration 19、`headVersion 19` 都不变）。

## 4. 验证

    go build ./...
    go test ./internal/schema/ ./internal/route/ ./internal/sourcespec/ ./internal/source/ -count=1
    go test ./internal/store/ ./internal/store/v4test/ ./internal/artifact/ ./internal/playbook/ -count=1
    go test ./internal/server/ -count=1
    make contract
    node scripts/check-comment-density.mjs
    node scripts/check-annotations.mjs
    node scripts/check-test-discipline.mjs
    node scripts/check-agents.mjs

结果见本次 `agent.log`（全绿；实现注释 34534/34534，零余量未动）。
