# issue-fix · PI 当执行者：判断成立 → 修 → review → 有环再修

投一个 issue 号，让 agent 把这件事推到「PR 通过 review」。和 `issue-solve` 的区别：
那条只**判断该不该动手**，这条**真的动手**。

```
POST /v1/hooks/<token>  {"payload":{"issue":649}}
        │  安装时填的 values.repo；仓库目录来自节点变量 REPO_DIR
        ▼
   triage ──不成立──► gh issue close + record(closed)   ← 结束
        │成立，且只落在一个模块
        ▼                       ┌── 落在多个模块 / 动到 sharedHotspots ──┐
   implement（该模块的约定与门禁）│                                       │
        │                        └──► implement（全局：AGENTS.md + 各模块约定的并集）
        │ 提 PR
        │ 提 PR
        ▼
   review ──通过──► record(approved) ──► 打 merge-ready 标签  ← 修 issue 链结束
        │ 有问题
        ▼
     fix ──做不成──► record(stuck)                       ← 结束
        │ 改完推送
        ▼
   review ──第二轮通过──► record(approved) ──► 打 merge-ready 标签
        │ 仍不通过
        ▼
     record(escalate)                                    ← 交回人
```

独立一路：`merge-cron` 源（每 5 分钟）→ `merge` 能力按 FIFO 处理所有 `merge-ready` 的 open PR：
同步基线（冲突交给 agent）→ 等门禁 → `gh pr merge --squash --delete-branch`；解不了/门禁红就
摘掉标签并带 findings 回 `fix`，超轮数或非冲突失败则评论交回人。

装一次 = 一条仓库的修复线（`repo` 是安装参数），触发时只给 issue 号。

**已有覆盖 PR 时不重开工**，按那条 PR 的 `pr-ready` 三态收尾（#1213）：

* 已红 → 带 findings 重入 `fix`（第 1 轮）
* 已绿且未合并 → 直接 `gh pr merge --squash`，再按 `record(covered)` 收尾（门禁绿了却没人回来合，
  PR 会一直开着——重跑把 CI 跑绿之后没有任何一跳会回来看它）
* 仍 pending → `record(covered)` 交回人，不碰 PR；已合并则直接收尾，不再合一次（否则变成重投环）
* 合并被拒（冲突 / 分支保护）或状态读不到 → 显式红：`record(failure)` + 非零退出，不静默放过

**仓库目录不是安装参数**：它走节点变量 `spec.vars.REPO_DIR`，每台节点配自己的路径。

## 装包不会覆盖已存在的对象

install 只**新建**缺失的能力/源；同名的已存在对象一律复用（`skipped`），**包里的新定义不会写回去**。
差异不是悄悄丢掉，而是落在回执里：

```json
{"skipped": {...}, "unapplied": [{"kind":"source","ref":"anotify-issue-fix-hook","field":"targets",
  "declared":[...],"actual":[...],"reason":"targets_unapplied"}],
 "notes": [{"code":"targets_unapplied","ref":"anotify-issue-fix-hook",
  "message":"源 … 复用了，但事件去向没有改：包里要 …，库里是 …"}]}
```

看到 `unapplied` / `notes` 就说明**这次装包没有把包里那部分配置落到实例上**，两种处理：

- 只想改这一处：`PATCH /v1/namespaces/{ns}/sources/{name}`（源没有 PUT，PUT 一律 404）
- 想整份对齐：先 `uninstall` 再 `install`（会重建该 release 拥有的对象）

这条也适用于调超时 value（见下一节）：改了 `implementTimeoutSec` / `fixTimeoutSec` 后重装，
能力正文（`timeoutSec`）变了，回执是 `upgraded`（同名新版本 `max+1`，旧版本保留、裸名引用
自动跟到新版本），**不是** `skipped`；只有同名同内容才是 `skipped`。改 `timeoutSec` 不能走
能力 PATCH：`PATCH /v1/namespaces/{ns}/capabilities/{name}` 只放行 `spec.next` / `spec.join` /
`metadata.displayName`，带 `spec.lifecycle.timeoutSec` 会返回 400 `immutable_field`；
调整超时必须改 values 后重装生成新版本（或提交新版本），不能原地改。

## 超时调参（`values.implementTimeoutSec` / `values.fixTimeoutSec`）

`implement-*`（12 个）与 `fix` 的 `lifecycle.timeoutSec` 不再写死在能力 YAML 里（#1238）：

| value | 默认 | 作用能力 | 校验 |
| --- | --- | --- | --- |
| `implementTimeoutSec` | 7200（2h） | 12 个 `implement-*` | 整数 1..86400（平台 `MaxTimeoutSec`），非法值装包期 400 `values_invalid` |
| `fixTimeoutSec` | 7200（2h） | `fix` | 同上 |
| `mergeTimeoutSec` | 7200（2h） | `merge` | 同上；合并器按总预算循环，预算用完正常退出，剩下的下一轮再处理 |

`review` 固定 5400（90m），`record` 固定 5400（90m），`merge` 的 `idleTimeoutSec` 与 `fix`
一样是 1800。`idleTimeoutSec` 不随墙钟调大：`implement-*` / `fix` 仍是 1800
（无进展 30 min 判 `no_progress`），是挂死的唯一防线。`timeoutSec: 0` 的平台语义是
「不设本地执行超时」，本包 schema 的 minimum 是 1，装包期就会拒绝 0，不会静默降级。

## 派发：单模块走模块 agent，跨模块走全局 agent

triage 产出 `area`（主模块）与 `areas`（全部涉及），**路由由脚本决定**：

* `areas` 只有一个且没动 `sharedHotspots` → 派给该模块的 implement：
  prompt 只读它的 `AGENTS.md`，验收只跑它的 `verify`，PR 打 `area:<模块>` 标签
* 跨多个模块、或 `touchesShared: true` → 派给**全局 agent**（`area=cross`）：
  读根 `AGENTS.md` + 每个涉及模块的约定，验收跑这些模块 `verify` 的并集，一次改完只开一个 PR

为什么跨模块不拆开并行：拆开就是各开一个 PR，而共享热点（`schema.sql`、`api/*.yaml`、
mux 表）上的改动彼此看不见，review 也收敛不到一起。`cross` 与其它模块一样登记在
`modules.json` 与 `AGENTS.md` §0 索引表里，`defaultArea` 指向它。
理由在下一节——同一份 values 对所有节点生效，而各机器的路径本来就不同。

## 体量体检：`scope=single | split`（#1240）

triage 除了判断成立与模块，还判这条 issue **能不能一次做完**（判据是「有几处需要各写各的逻辑」，
不是文件数）：整层删除 / 全站机械铺开 → `single`（例 #1220：38 文件 21 页 4 locale 的 `.page-sub`
整层删除 40 分钟一次过）；点名 ≥2 个页面/组件且每处都有自己的 JS/CSS/守卫 → `split`（例 #1224：
4 页各有各的 JS/CSS/守卫跑满 90 分钟被杀，拆 3 条 53/14/12 分钟全部收完）。`scope` 缺省按 `single` 走。

* `scope=single`：照旧 `triage → implement-<area> → review ⇄ fix → record`。
* `scope=split`：triage 按每个 part 的 `key` 扇出 N 条 `implement-<area>`，各带 `scope` 与
  `findings`（这一支的范围说明）；分支名 `pi-subagent/issue-$issue-$area-<scope>-r$round`；
  triage 声明 `spec.join: {policy: all_settled, scope: subtree, to: record}`，
  等这 N 支的**整棵子树**终态后平台派聚合 `record`（`params.join`）。
* 分支 PR 只写 `Refs #N`（不写 `Fixes`，否则第一支合并就把 issue 关了）；聚合 `record` 从
  join 成员的产物（`00-issue-*.txt` / `01-pr-*.txt`）汇总各 PR 状态。全部分支成功时还要等
  **所有 PR 的 state 都变成 MERGED**（由合并器串行合并）才评论并 `gh issue close`；有 PR 仍
  OPEN/已关闭未合并时只评论不关单（`JOIN_MERGE_POLL_SEC` / `JOIN_MERGE_MAX_POLLS` 控制等待，
  默认 30s × 40）。有分支未成功同样只评论不关单。`join.count=1`（single 路径的静态屏障）安静跳过。

## 环是真的，就在图上

`review → fix → review` 是一条**真的回边**，平台允许（环是合法编排，由派发预算兜底：
深度或同 trace 任务数超限就 `pruned/max_hops` / `pruned/budget`，不是失败）。

但平台预算是最后一道闸（默认可跑很深），所以这条链自己带业务上限：`review` 看到
`round >= values.roundLimit`（默认 3）就不再回 `fix`，直接 `record(escalate)` 交回人。
上限定在 3 而不再是 2，
是因为实测中 escalate 后的第 3 轮修还在**人手里**做（读 findings、开 worktree、改、推），
那一段既不进 trace 也没有分支归属约定 —— 出过一次「人推的补丁被链上 fix 跳覆盖」的事故。
把第 3 轮收回环里，人和链不再抢同一条分支。

## agent 的契约：只认文件，不解析屏幕

每个能力都做三件事：把 prompt 交给 agent（`values.agentCmd` + `values.agentArgs`，默认 `pi -p --no-extensions --mode json`）、
等它退出、读它写的裁决文件。

```
$ANOTIFY_ARTIFACT_DIR/agent-verdict.json
triage     {"valid": true|false, "reason": "...", "scope": "single|split", "split": [{"key": "...", "title": "...", "files": ["..."], "why": "..."}]}
implement  {"ok": true|false, "pr": "...", "branch": "...", "reason": "..."}
review     {"approved": true|false, "findings": "逐条；通过写空串"}
fix        {"ok": true|false, "reason": "..."}
```

三条硬规则：

1. **没有裁决文件 = 任务失败**。脚本不猜、不把屏幕上的话当结论（`no parser on screen`）。
2. **agent 的完整输出同时进 `agent.log` 和任务 stdout**（`tee`），作为证据，不参与判断。
3. **修与合分两条链**：`review` 通过后 `record(approved)` 只给 PR 打 `merge-ready` 标签并留评论
   （`round` 写在 PR 评论的 `anotify:review-approved round=N` 标记里供合并器读），不再自己合并、
   不再轮询门禁，修 issue 的链到此结束；合并由独立的 `merge-cron` 源触发的 `merge` 能力按 FIFO
   串行完成，同一仓库用 `concurrency.key: merge-$(payload.repo)` + `policy: skip` 单飞。

## 装之前，节点上要有什么

| 依赖 | 为什么 |
| --- | --- |
| `pi`（或你填进 `agentCmd` 的任何 agent） | 干活的是它；`values.agentArgs` 默认 `-p --no-extensions --mode json`：非交互 + **不加载用户装的全局扩展**（`pi-async` 续跑会换会话，`anotify` 扩展的旧 ctx 随即 stale 抛错，整跳变 `script_failed`；要留就写 `-e <path>` 白名单）+ **逐行流式输出**（否则日志攒到退出才写，`no_progress` 会把在干活的任务判成挂死） |
| `git` + 已登录的 `gh` | 建分支、开 PR、`gh issue close/comment` |
| `jq` | 解析 `gh --json` 与裁决文件，并把 emit 的 payload 编码成严格 JSON（手拼字符串会被引号/换行打爆） |
| `awk` | 只有 `merge` 用：从 PR 正文兜底解析 `Fixes/Refs #N`（POSIX 自带；缺了会在预检 `missing_requirement`） |
| 节点变量 `REPO_DIR` 指到的检出（见下节） | agent 在里面改；脚本 `cd` 进去，不自己 clone |
| 模型凭据（pi 自己的配置） | 否则 agent 起不来，`agent.log` 里会有真原因 |
| `anode path` 里有 `git`/`gh`/`jq`/`pi` 所在目录 | `requires.commands` 探测与任务 PATH 都取**节点启动快照**（`/etc/anode/install.json`），不从服务用户的 shell 继承。装了 go 却 `command not found` 就是这里漏了：`anode path add <dir>` |
| `git` 走 HTTPS | `gh auth setup-git` + `git config --global url."https://github.com/".insteadOf "git@github.com:"`。`gh` 走 HTTPS、`git` 走 SSH 22，网络抖动时两者表现不一致（#866）；统一到 HTTPS 后凭据复用 `gh` 的 token |
| pi 的重试窗口够长 | `~/.pi/agent/settings.json` 的 `retry.maxRetries` 默认 3（共 14 秒）：到模型服务商的链路抖 1–3 分钟时整跳必败，只能 `rerun`。建议 `{"maxRetries":10,"baseDelayMs":5000,"maxAgentDelayMs":60000}`（约 5 分钟），大部分抖动在一跳内消化 |

## 每台节点自己配 `REPO_DIR`

机器路径不能进安装 values，根本原因是**两台机器的路径本来就不同**：服务用户是普通用户时
仓库在 `/home/<user>/…` 下，服务用户是 root 时在 `/root/…` 下。一个安装 values 对所有节点
生效，所以它要么逼你把两台机器的目录抄成一模一样（换用户 / 换 home 就崩），要么就写错一半。
写成节点变量之后，中枢在派发时按 (node, ns) 解析 local > node > namespace，各用各的：

| 节点 | 服务用户 | `spec.vars.REPO_DIR` |
| --- | --- | --- |
| `hw` | 普通用户（home `/home/zzjcool`） | `/home/zzjcool/code/anotify-agent` |
| `host-ws` | `root`（home `/root`） | `/root/code/anotify-agent` |

两行**不同**是常态，不是要抹平的差异。设置方法（`PATCH` 是 merge-patch + CAS，
`resourceVersion` 必填；省略的字段 = 不动）：

```bash
SERVER=https://anotify.example.com   # 换成你的中枢
COOKIE='<控制台会话 cookie>'        # 浏览器里那份，别写成脚本里的明文

# hw：普通用户，路径在它的 home 下
RV=$(curl -fsS -b "$COOKIE" "$SERVER/v1/nodes/hw" | jq -r .metadata.resourceVersion)
curl -fsS -X PATCH "$SERVER/v1/nodes/hw" -b "$COOKIE" \
  -H 'content-type: application/json' \
  -d "{\"apiVersion\":\"anotify/v1\",\"kind\":\"Node\",
       \"metadata\":{\"name\":\"hw\",\"resourceVersion\":\"$RV\"},
       \"spec\":{\"vars\":{\"REPO_DIR\":\"/home/zzjcool/code/anotify-agent\"}}}"

# host-ws：服务用户是 root，路径在 /root 下——**换一个值**，不要抄上面那条
RV=$(curl -fsS -b "$COOKIE" "$SERVER/v1/nodes/host-ws" | jq -r .metadata.resourceVersion)
curl -fsS -X PATCH "$SERVER/v1/nodes/host-ws" -b "$COOKIE" \
  -H 'content-type: application/json' \
  -d "{\"apiVersion\":\"anotify/v1\",\"kind\":\"Node\",
       \"metadata\":{\"name\":\"host-ws\",\"resourceVersion\":\"$RV\"},
       \"spec\":{\"vars\":{\"REPO_DIR\":\"/root/code/anotify-agent\"}}}"
```

多台一起改用 `POST /v1/nodes/config/batch`（逐台 CAS、逐台给结论，失败只影响那一台）。

**变量名是 `REPO_DIR`，不是 `repoDir`**：`spec.vars` 的键必须匹配 `^[A-Z][A-Z0-9_]{0,63}$`
（`internal/store/config.go` 的 `ValidateVars`），小写键会被 400 `value_invalid` 拒绝。

**缺配不会退到任何默认目录**（没有默认值、没有兜底、没有"两处都试一遍"的探测）：

- 派发期：`spec.requires.values: [vars.REPO_DIR]` 解析不出来 → 该节点对这个能力是
  `ValueMissing`，任务不派给它（`EligibleNodes`）；所有节点都缺 → 任务挂着等人补配置。
- 执行期：`run.env.REPO_DIR` 只来自中枢解析出的节点变量，缺失就不会有 `$REPO_DIR`，
  脚本第一行 `${REPO_DIR:?该节点没配节点变量 REPO_DIR}` 立即失败并说明原因。

**为什么不顺手写成 `run.workDir: $(vars.REPO_DIR)`**：`run.files` 会展开进 workDir，
`run.sh` 就会落进用户的 git 检出、并参与 `git status`——而这条链的 agent 正是在这个仓库里
提 PR。所以保持"默认临时目录 + 脚本自己 `cd "$REPO_DIR"`"，目录来源还是一个值。

## 节点侧不互斥（`concurrency.locks` 已删，见 #1242）

`triage` / `implement-*` / `review` / `fix` 不再声明节点级资源锁：每个任务都在自己的
`mktemp` worktree 里干活、各自开分支与 PR（`scope=split` 时分支名带 `scope`，
同一 issue 的 N 支是 `pi-subagent/issue-$issue-$area-<scope>-r$round`）。不同 issue、
同一 issue 的不同 `scope` 都可以在同一节点同一 `REPO_DIR` 上直接并行，不会因为互斥
停在 `waiting_for_slot`；冲突留到合并时解（#1243）。并发 `git worktree add` / `worktree remove`
撞 `.git/*.lock` 时会退避重试一次，最终失败会把 git stderr 打出来。

`concurrency.maxPerNode: 4` 仍保留：那是按**能力名**限流（同名能力在单节点最多并发 4 个），
不是仓库级互斥；`triage` / `implement` / `review` / `fix` 是四个不同的能力名，各计各的额度。

防重复投递只有一条防线，在 `issue-fix-hook` 源的 target 上，**不要删**：

```yaml
concurrency:
  key: 'issue-$(payload.issue)'
  policy: skip
```

同一 issue 的投递只展开成同一个 `concurrency.key`（`issue-N`），在飞时再次投递按
`policy: skip` 剪掉、不建第二条任务。删掉它，重复投递就会真的再跑一遍整条链
（重复投递不是重试，没有这一层去重就会各开一条修复线）。

## 失败语义（重要）

```
agent 没写裁决文件          → 任务失败（不猜结果），同时 emit 一条 record（outcome=failure）
gh issue close 失败         → triage 仍是成功、但错误写进任务日志（不吞）
emit 到不存在的下游         → 包校验期就会红（渲染后查 unreachable）
同一 issue 重复投递         → 会真的再跑一遍：这是"重投"不是"重试"，由人决定要不要投
平台在脚本之外终结这一步    → 派 record（outcome=interrupted，带 failure_reason 真实失败码）
脚本自己判失败（状态读不到 / 没裁决 / 缺 valid / area 不可用）
                            → emit record（outcome=failure，幂等 id triage-failed）后 exit 1（#1040）
```

兜底的作用域是 `[timeout, no_progress, max_attempts_exceeded, script_failed, resume_precheck_failed]`：
前两个是这一步跑太久，第三个是**节点中途掉线 → 租约被回收 → attempt 预算用尽**
（`internal/store/task.go` 里 `abandoned` + `max_attempts_exceeded`）。这三个也是
「这条 issue 再也不会被这条链处理」的时刻，所以同样落 record；否则人只看到一条
`task_failed` 观测行，issue 和 PR 上什么都没有。后两个属于 `review` 的自动续跑路径：
`script_failed` 在续跑轮数用尽后落到 record；`resume_precheck_failed` 是前置条件不满足、
不再续跑，直接交回 record 并带上被拦下的条件名。

`lease_expired` 故意留在作用域外：它是 `IsRetryableInfra` 的病因码，正常路径随即重派，
不是结论（只有 `maxAttempts<=0` 的存量行才会因它终局）。

兜底参数里，平台会注入 `failure_reason` = 真实失败码，优先级高于 `onFailure.params` 里
的同名声明（病因不许由静态文案写死）。`record` 在 `spec.params.properties` 里声明了它，
脚本按码分话术：`ANOTIFY_PARAM_FAILURE_REASON`。`resume_precheck_failed` 还会带
`resume_blocked` = 被拦下的前置条件与输出。目标能力没在 `params.properties` 里声明
这两个键（或声明成不相容的类型）时，平台**逐个撤掉它们**而不是让 `additionalProperties: false`
把整条兜底剪成一条 `param_type` 观测——拿不到病因可以退化，record 不能不跑。

`node_lost` 没有生产者，已从失败码闭集里删掉（此前只活在文档里）。

`review` 声明了自描述的恢复策略（`spec.lifecycle.resume`，#862）：

```yaml
resume:
  when: [script_failed, no_progress]
  mode: rerun
  maxRounds: 1
  preCheck:
    - name: pr-still-open
      run: 'test -z "$ANOTIFY_PARAM_PR" || [ "$(gh pr view "$ANOTIFY_PARAM_PR" --repo "$ANOTIFY_PARAM_REPO" --json state -q .state 2>/dev/null)" = OPEN ]'
```

链路遇到模型 API 502 / 网络抖动（`script_failed`）时，平台**自己**建一条同参数同版本的
重跑任务（`spec.rerunOf` 指向失败的那条，并落一条 `reason=auto_resumed` 事实），不再等人
点「重跑」；轮数到顶才走 `onFailure`。`implement` / `fix` 没有声明它 —— 那两步的副作用
（开 PR / 推分支）能不能重跑只有作者知道，写错了就是第二条 PR。声明的 `preCheck`
（shell 单行命令）在**节点**上、与 `run.entrypoint` 同一沙箱同一 `requires` 执行，
不满足时入口脚本不跑、整次 attempt 记 `resume_precheck_failed`，再交给 `record`；
示例里这条检查是「PR 还开着」：合并/关闭之后重跑 review 没有意义，前置条件把它拦下。
平台把失败消息注入 `resume_blocked`，`record` 把它写进 findings。人工点「重跑」也走
同一个标记，所以同样会先过这条前置条件。

## 合并器（`merge` 能力 + `merge-cron` 源）

`record(approved)` 只把 PR 标成可合并，真正合并由合并器完成：

- 源：`merge-cron`（cron，默认 `*/5 * * * *`，时区 `mergeCronTz`，payload `{repo}`），target
  `{{values.project}}-merge`，`concurrency: {key: 'merge-$(payload.repo)', policy: skip}` 保证同一仓库
  同一时刻只有一轮合并器在跑（串行 / 单飞）。
- 队列：`gh pr list --state open --label merge-ready`，按 `createdAt` 升序取最早一条（FIFO），
  一条处理完再取下一条；队列空了或总预算用完正常退出，剩下的下一轮再来。
- 同步基线：先 `gh pr update-branch`，失败走本地临时 worktree 的 `git merge origin/$BASE_BRANCH`；
  冲突时让 `agentCmd` 在当前目录解冲突并自检（不许 force / 不许丢掉任一方语义），解开后推回 PR 分支。
- 门禁：`gh pr checks` + `mergeStateStatus` 轮询（`WATCH_POLL_SEC` / `WATCH_MAX_POLLS`）；绿了执行
  `gh pr merge <n> --squash --delete-branch`。
- 退回：冲突解不了或门禁红（含 DIRTY/检查失败）→ 摘掉 `merge-ready` 标签，按当前轮次带 findings
  emit `anotify-fix`（round 取自 PR 评论标记 `anotify:review-approved round=N` 或分支名，仍受
  `roundLimit` 约束）；到上限/配置无效/非冲突同步失败（fork、缺 REPO_DIR、worktree 失败等）→ 评论
  交回人并摘标签；emit 被剪枝同样改交回人。
- 等待门禁超时：在 PR 留重投提示、保留标签，继续队列里下一条，下一轮 cron 再试。
- 解不了冲突/门禁红的 PR 被摘标签后不会在同一轮或下一轮被反复拾取；已经合并的 PR 不在 open 队列里，
  跨周期重复跑不会二次合并（幂等）。

## 已知边界

1. **`timeoutSec` 是整任务上限**：triage 1800s；`implement-*` / `fix` / `merge` 默认 7200s（可由
   `values.implementTimeoutSec` / `values.fixTimeoutSec` / `values.mergeTimeoutSec` 调整，范围 1..86400）；
   review 5400s；record 5400s。同链其它：`release-fix` 7200s、`nightly-check` 5400s、`nightly-fix` 3600s
   （本次不动）。`implement-*` / `fix` 另有 `idleTimeoutSec: 1800`（无进展判 `no_progress`），
   `review` 是 900；`timeoutSec: 0` 的平台语义是「不设本地超时」，平台硬上限 86400。
   这套数字是 2026-12-14 本批 8 次实测（#1237 / #1238）定的：implement 成功 12–53 min
   （另一次 90 min 超时）、review 6–38 min、fix 6–21 min；下次再调要有新的实测依据。
   agent 跑太久会被杀，现场留在 `agent.log` —— 这时应当改小任务范围，而不是调大超时。
   `record` 收到 `interrupted` + `timeout`/`no_progress` 时，issue 评论会带上这条「拆小范围再投」
   的下一步，但不附失败任务的最后动作：失败 attempt 的 `$ANOTIFY_ARTIFACT_DIR` 是每 attempt 独立
   的 0700 目录，兜底派发的 `record` 拿不到它（#1239）。
2. **同一分支上追加提交**：`fix` 不 force push；如果 agent 硬推了共享分支，那是它违约，
   review 里要抓（这也是 review 能力存在的理由之一）。
3. **同一 issue 的 split 分支按 `scope` 故意并行**：同一 issue 的 N 支各开各的分支/PR，
   节点侧不再有 `concurrency.locks` 排队（#1242），冲突留到合并时由串行合并器解（#1243/#1310）；
   两次投递的 `triage` 也可并发，各自开出一条修复线。防重复投递靠源上的
   `concurrency.key: issue-$(payload.issue)` + `policy: skip`（见上节），别删它；合并器的单飞靠
   `merge-cron` 源上的 `concurrency.key: merge-$(payload.repo)` + `policy: skip`。
4. **`roundLimit` 是保留字段**：当前固定三轮（`review` 里 `round -lt 3` 就回 `fix`）。要再放宽
   就改这一处常量并把 `docs/reports` 里的时长数据重新测一遍 —— 环展开的代价是显式的，
   写在包结构里而不是藏在一个参数后面。
5. **`outcome=interrupted` 不写 PR marker**：超时/掉线是平台侧终结，review 没给过结论，
   所以不留 `anotify:review-approved` / `anotify:review-rejected`；这条失败只在 issue 评论与
   `record.json` 里留痕（`record.json` 里带 `failureReason`）。
