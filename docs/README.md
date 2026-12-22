# docs · 文档入口

> 一句话：**行为的唯一权威是代码、测试与 `docs/contracts/`。**
> **我是用户，只想把中枢跑起来？** → [`../README.md`](../README.md) 的「3 分钟跑起来」：一条 `docker run`，不用 clone、不用 Go。
> 文档只解释「为什么」和「怎么用」，本身不是行为的判据。

## 1. 权威顺序

| 层 | 载体 | 说明 |
| --- | --- | --- |
| ① | **代码 + 测试** | 真实行为：读写语义、派生状态、校验规则、错误码 |
| ② | **`api/` 五份 OpenAPI** | HTTP 形状（path / 字段 / 信封）的正本 |
| ③ | **`docs/contracts/`** | 冻结契约：不变量、wire 字节、裁决记录、决策索引 |
| ④ | 本目录其余文档 | 面向使用者的操作与排障说明，**不是**判据 |

冲突时按上表从上往下读。代码与契约打架 ⇒ 先改代码、再同步契约（见 §4）。

## 2. 设计文档已移除（2026-11-19）

`docs/` 下的设计文档与仓库根的静态设计稿目录已**整套删除**。

理由：那些文档是**实施前的计划**，而计划已经全部落地。留着它们只会让「文档说 A、代码做 B」
变成常态——其中一份文件头的状态至今还写着「语义冻结；实现未开始」，而代码早已跑在生产上。
一个没有执行者的叙述会随时间只能变错，而读的人对它的信任度高于对代码的信任度。

要看历史：

```bash
git log --diff-filter=D --name-only -- docs/ | grep -i design   # 被删掉的那些文件
git show <sha>:<path>                                          # 具体某一份当时的内容
```

决策号（`V4-D1`～`V4-D7`）没有随之消失：索引的**代码侧落点**是 `internal/decisions/decisions.go`
（编号 → 执行者；无代码落点的决策登记在 `NoCodeLanding` 并写明理由，§0 双向对账由测试判红），
[`contracts/v4/CONTRACT.md`](contracts/v4/CONTRACT.md) 的 §0 是同一份索引的契约副本。

**历史别名**：代码与 `api/` 的描述里仍有 `api-conventions §4.1`、`capability.md §2` 这类
**按章节号的短名引用**——它们指的是已移除设计文档里的章节。章节号是历史坐标，不是可点的链接；
现行事实在 `api/` 的 schema 与代码里。要看「当时写了什么」，用上面的 `git log` 命令取原文。

## 3. 面向使用者的文档

| 文档 | 读者 | 用途 |
| --- | --- | --- |
| [`../README.md`](../README.md) | 使用者 | 产品定位、3 分钟跑起来（`docker run` 一条命令） |
| [`agent-install.md`](agent-install.md) · [`anode-install.md`](anode-install.md) | 运维 | 节点/agent 的安装、自升级、退出码与排查 |
| [`anode-cli.md`](anode-cli.md) | 运维 · 排障者 | `anode` 子命令与 flag 的手册（`make check-anode-skill` 机检它与真二进制的差） |
| [`anotifyctl-cli.md`](anotifyctl-cli.md) | 运维 · Agent | `anotifyctl` CLI 手册（`make check-anotifyctl-skill` 机检） |
| [`dev-docker.md`](dev-docker.md) | 开发者 | 用容器起一套本地服务 |
| [`backup-restore.md`](backup-restore.md) | 运维 | 备份/恢复/缩容与孤儿字节：停服拷贝、快照、自检、`db compact` |
| [`lint-guards.md`](lint-guards.md) | 贡献者 | 静态检查总账：哪条纪律由哪个检查负责 |
| [`agent-context.md`](agent-context.md) | Agent | 智能体上下文索引（**生成物**，`make agent-context`）：每个 area 的必读 / 门禁 / 3 条红线，≤8KB |
| [`glossary.md`](glossary.md) | 所有人 | 界面命名的词表本体：一概念一名、禁用旧写法（`check-ui-copy` 的 `BANNED_TERMS` 从这里取） |
| [`passkey-enroll.md`](passkey-enroll.md) | 贡献者 · 排障者 | 新设备补建 Passkey 的时序：属主校验、敲门 nonce 与批准页上下文 |
| [`cancellation.md`](cancellation.md) | 贡献者 · 排障者 | 取消归属判据表：谁能切断请求、切断后补偿写允许多久，以及关停链的等待点（#976） |
| [`contracts/`](contracts/) | 贡献者 | 冻结契约与不变量（**规范性**） |
| [`reports/`](reports/) | 排障者 | 事故与交付的历史取证记录，**只读快照** |
| [`history/`](history/) | 排障者 | 更早的档案与已迁移的协调者台账 |
| [`../CHANGELOG.md`](../CHANGELOG.md) | 所有人 | 版本 → 一句话 → 取证报告链接。它是**索引**，不是契约：行为与升级判据以代码、`api/`、`contracts/` 为准 |

`reports/` 与 `history/` 里出现的数字、路径、行号都是**当时的定格**，不要当现行契约读。
它们的价值是回答「当时为什么会这么做」，不是回答「现在是什么」。

表的完整性有执行者：`scripts/check-doc-index.mjs`（`make check-doc-index`）。
顶层 `docs/*.md` 与 `CHANGELOG.md` 的每一份都必须在上面这张表里；归档目录（`reports/`、`history/`、
`contracts/`）按脚本里的 `unlisted: <理由>` 登记，条目过期（一份都没豁免）同样判红。
@count node scripts/check-doc-index.mjs

## 4. 改行为的规矩

1. **先改代码与测试**：新增或修改行为时，先落实现与断言。
2. **再同步契约**：把行为写进 `docs/contracts/` 的对应条目（不变量、wire 字段、决策号）。
   `@decision` 锚点解析到决策索引：`internal/decisions/decisions.go` 与 `docs/contracts/`
   （探测顺序见 `scripts/check-annotations.mjs`）。
3. **不要写「愿景文档」**：没有执行者的计划不入库。要做的事进 issue/PR；已经定的事进契约并挂锚点。
4. **文档里的路径 / 命令 / 端点都必须是可解析的外键**：`make ci` 会跑
   `check-annotations`（引用与锚点）、`check-doc-endpoints`（端点）、`check-doc-links`
   （协调者工作区引用）、`check-doc-index`（§3 入口表必须是 docs 目录的机器投影），写错的路径当场红。

## 5. 注释与文档只留「代码无法自述」的部分（#495）

- **注释**只写：非显然的取舍、外部约束（内核/浏览器/协议怪癖）、危险操作警告。复述函数名、
  解释显而易见的 `if`、历史流水账、TODO 式吐槽 —— 一律删。
- 两道棘轮各管一段：`check-annotations`（L5）管**留下的**注释不许说谎（引用/锚点必须解析）；
  `check-comment-density`（L12）管**实现注释**总量只许降 —— 目录与仓库实现注释行冻结在基线，
  单文件上限 = max(12, 代码行 × 0.5)。**导出符号的 doc 注释单列**（#767）：紧贴 `func`/`type`/`const`/`var`
  或 ESM `export` 声明上方的连续注释块只守下限、不设上限 —— `go doc` 看得见的 API 文档不会因为棘轮而删除。
- **文档**只留操作手册。`docs/design`、`docs/specs`、`docs/plans` 重建即判红（agents-ref-ignore）；
  `docs/v4`、`docs/research`、`docs/perf` 已删（重建即判红；agents-ref-ignore）；`docs/contracts` 的文件数进了棘轮，只许下调。
  容量与背压的测量快照留在 [`reports/capacity-and-backpressure.md`](reports/capacity-and-backpressure.md)。
- 删完同批下调基线：`node scripts/check-comment-density.mjs --update`（实现注释只降不升，抬高直接拒；doc 下限同批跟着降）。
- 逐目录判据与分批计划见 [reports/comment-and-doc-ratchet.md](reports/comment-and-doc-ratchet.md)。
