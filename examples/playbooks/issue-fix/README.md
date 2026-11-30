# issue-fix · PI 当执行者：判断成立 → 修 → review → 有环再修

投一个 issue 号，让 agent 把这件事推到「PR 通过 review」。和 `issue-solve` 的区别：
那条只**判断该不该动手**，这条**真的动手**。

```
POST /v1/hooks/<token>  {"payload":{"issue":649}}
        │  安装时填的 values.repo；仓库目录来自节点变量 REPO_DIR
        ▼
   triage ──不成立──► gh issue close + record(closed)   ← 结束
        │成立
        ▼
   implement ──做不成──► record(stuck)                   ← 结束
        │ 提 PR
        ▼
   review ──通过──► record(approved)                     ← 结束
        │ 有问题
        ▼
     fix ──做不成──► record(stuck)                       ← 结束
        │ 改完推送
        ▼
   review ──第二轮通过──► record(approved)                    ← 结束
        │ 仍不通过
        ▼
     record(escalate)                                    ← 交回人
```

装一次 = 一条仓库的修复线（`repo` 是安装参数），触发时只给 issue 号。

**仓库目录不是安装参数**：它走节点变量 `spec.vars.REPO_DIR`，每台节点配自己的路径。
理由在下一节——同一份 values 对所有节点生效，而各机器的路径本来就不同。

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
triage     {"valid": true|false, "reason": "..."}
implement  {"ok": true|false, "pr": "...", "branch": "...", "reason": "..."}
review     {"approved": true|false, "findings": "逐条；通过写空串"}
fix        {"ok": true|false, "reason": "..."}
```

三条硬规则：

1. **没有裁决文件 = 任务失败**。脚本不猜、不把屏幕上的话当结论（`no parser on screen`）。
2. **agent 的完整输出同时进 `agent.log` 和任务 stdout**（`tee`），作为证据，不参与判断。
3. **不自动合并**：`review` 通过只是"这一环过了"，合并要人看（这条链到 `record(approved)` 就停）。

## 装之前，节点上要有什么

| 依赖 | 为什么 |
| --- | --- |
| `pi`（或你填进 `agentCmd` 的任何 agent） | 干活的是它；`values.agentArgs` 默认 `-p --no-extensions --mode json`：非交互 + **不加载用户装的全局扩展**（`pi-async` 续跑会换会话，`anotify` 扩展的旧 ctx 随即 stale 抛错，整跳变 `script_failed`；要留就写 `-e <path>` 白名单）+ **逐行流式输出**（否则日志攒到退出才写，`no_progress` 会把在干活的任务判成挂死） |
| `git` + 已登录的 `gh` | 建分支、开 PR、`gh issue close/comment` |
| `jq` | 解析 `gh --json` 与裁决文件，并把 emit 的 payload 编码成严格 JSON（手拼字符串会被引号/换行打爆） |
| `awk` | 只有 `record` 用：把 `record.json` 的自由文本转义成合法 JSON（POSIX 自带；缺了会在预检 `missing_requirement`） |
| 节点变量 `REPO_DIR` 指到的检出（见下节） | agent 在里面改；脚本 `cd` 进去，不自己 clone |
| 模型凭据（pi 自己的配置） | 否则 agent 起不来，`agent.log` 里会有真原因 |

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

## 失败语义（重要）

```
agent 没写裁决文件          → 任务失败（不猜结果）
gh issue close 失败         → triage 仍是成功、但错误写进任务日志（不吞）
emit 到不存在的下游         → 包校验期就会红（渲染后查 unreachable）
同一 issue 重复投递         → 会真的再跑一遍：这是"重投"不是"重试"，由人决定要不要投
```

## 重跑语义（#669）

租约失联（节点崩溃 / 网络分区 / 中枢重启）后**是否重跑**，判据是 `lifecycle.maxAttempts`
（总尝试次数，含第一次；省略 = 3），**不是** `idempotent`：那个标记从 #661 起只作为
「这次执行是否幂等」的事实投影，不再一票否决重试。**声明「绝不重跑」的写法是
`maxAttempts: 1`**。重跑会换新 attempt token（旧 attempt 的 emit/result 被中枢拒），
但沿用**同一份 params**，所以：

```
implement / fix   maxAttempts: 1   重跑会复用固定分支 pi-subagent/issue-<n>-r<round>
                                   （implement 每次 reset 到基线再建同名分支、fix 在既定分支上追加提交，
                                   第二轮会与上一轮的推送撞车）所以显式写 1
triage / review   maxAttempts: 3   重跑**不会**再建下游任务：两者的 emit 都带 `--id`，同 task
                                   同 id 跨 attempt 只派发一次（#669）。剩下的副作用是
                                   `gh issue comment` 会多一条评论、triage 判 invalid 时
                                   `gh issue close` 可能被 GitHub 拒（已关闭）—— 那是容忍的
                                   （不成立不会让整支白跑），失败写在任务日志里
```

判断口径就这一句：**重跑会不会重复那些用 `emit --id` 去不掉的副作用**。triage / review 会重复的只有
`gh issue comment`（多一条评论）与 `gh issue close`（已关闭被拒，容忍），下游派发已被 `--id` 锁住，
所以写 3；implement / fix 的固定分支、audit 的 append、page 的外部 POST 去不掉，所以写 1。

写入这类能力时，如果 `idempotent: false` 而 `maxAttempts > 1`（含省略），中枢会在
创建/更新的 201/200 回执里给一条 `warnings[]`：「重跑会重复副作用，确实不该重跑请写
`maxAttempts: 1`」。提示**不影响写入**，只是把静默的语义变化说出来。
本包的 triage / review 会命中这条提示（不是严格幂等：重跑会多一条评论）—— 那是**预期**的：
下游派发已被 `emit --id` 锁住，不必为了消掉提示去写 1；只有真想「跑一遍就够」时才写 1。

## 已知边界

1. **`timeoutSec` 是整任务上限**：triage 1800s、implement/review/fix 3600s。agent 跑太久会被杀，
   现场留在 `agent.log` —— 这时应当改小任务范围，而不是调大超时。
2. **同一分支上追加提交**：`fix` 不 force push；如果 agent 硬推了共享分支，那是它违约，
   review 里要抓（这也是 review 能力存在的理由之一）。
3. **不做并发保护**：同一 issue 同时投两次会并行改同一个仓库。要防就串行触发，或者等
   `values` 里加一把锁（当前没有）。不同能力共享同一个 `REPO_DIR` 的互踩与 worktree 泄漏
   是 #804 根因 5，已单独开 #828 跟踪（本包仍让每个能力 `cd "$REPO_DIR"`）。
4. **`roundLimit` 是活的配置**：`review` 里判 `round -lt $ROUND_LIMIT`，`record` 的 escalate 文案也用同一个值；
   改它等于改环的长度。默认 3（与上一节的口径一致——第 3 轮留在环里）。装包时按
   `pattern: '^[1-9][0-9]*$'` 校验：空串、0、负数、非数字直接 400 `values_invalid`；
   `review` 脚本里也留了同一道闸（环境变量被手工改坏时立即失败，不会静默降成「一轮即交回人」）。
   `record` 不跟着失败：它只是把结论写回去，轮数只影响文案 —— 值坏了就 warn 一声、
   文案不写轮数，结论照常落盘（兜底失败比数字错更难查）。
   放宽后环展开的代价是显式的，建议同时把 `docs/reports` 里的时长数据重新测一遍。
5. **失败码不进兜底参数**：`onFailure.params` 与父任务 params 合并（同名键声明侧胜出）后按
   record 的 schema 裁剪，那个静态 `findings` 还会覆盖父任务的同名字段；真实失败码只落在
   trace 的观测行，兜底任务读不到（`internal/route/failure.go` 的 `fallbackData` 不收 reason）。
   跟踪：#771。
6. **`record.json` 是证据文件，不是可选的日志**：自由文本（`line` / `pr` / `repo`）按 JSON 转义后落盘 ——
   引号、反斜杠由 `\\` / `\"` 处理，0x08/09/0a/0c/0d 用短转义，其余 0x00-0x1f 与 0x7f 写 `\u00XX`，
   所以 `findings` 里带 `"`、换行、ESC（agent 输出里的 ANSI 颜色码很常见）都不会产出坏 JSON。
   写完还会再扫一遍文件：万一哪天漏了一种转义，`record` 直接非零退出，不静默留坏证据。
   转义用的是 POSIX `awk`（`record` 是失败兜底，故意不引入 `jq`）；值走 `ENVIRON` 进 awk，
   不走命令替换 —— `$(…)` 会把结尾换行吃掉，证据文件就少一段。
