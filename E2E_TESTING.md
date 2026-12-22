# Anotify 端到端测试体系（固化方案）

> **规则：每次开发完成后，必须跑 `make e2e` 全绿才算完成。** 这是固化的质量门禁。
> **所有环节全自动，无需人工**（Passkey 用 CDP 虚拟认证器；真机推送已随推送域退役）。

## 技术选型

| 层 | 技术 | 覆盖 |
| --- | --- | --- |
| 单元 | `go test ./...` | store/auth/api/route/ws/server/lease/source + 节点 runner/ops/resultstore 包级逻辑 |
| API 契约 | Node fetch（`scripts/e2e/suites/api_contract.mjs`） | 全端点的状态码/鉴权/参数校验 |
| **Passkey 认证** | **Playwright CDP 虚拟认证器** | 真实 WebAuthn 注册/登录/登出/会话（无头，无需真人） |
| WS 协议 | Node WebSocket 客户端 | v4 帧：hello/welcome、config.get/applied/changed、task.dispatch/accept/reject、lease.grant/renew/ack、task.result/result.ack、task.emit/ack、task.cancel/cancel.ack、upgrade/logs |
| 路由与剪枝 | Node fetch（`routing.mjs`） | `spec.next` / `spec.targets` 解析 + `no_target`/`param_missing`/`param_type`/`event_schema` 四类剪枝 + 未触发原因 |
| 持久化 | 重启服务验证（`persistence.mjs`） | 资源 uid/version + 任务相位 + 事件 trace + 会话/Key 重启后仍在 |
| 安全 | Node fetch + DB 检查 | scope 越权/Key 篡改/哈希格式/会话属性 |
| 前端 | Playwright | 6 页渲染 + 未登录跳登录 + 已登录真实数据 |
| 边界 | Node fetch | 畸形输入/超大体/并发/Unicode |
| Docker | docker build/run | 单二进制镜像端到端（中枢 + 节点镜像） |

## 唯一人工环节

无。真机推送（原 iOS APNs 清单）已随推送域退役（V4-D7）。

## 目录结构

```
scripts/e2e/
  run_all.sh            # 总编排：构建→逐套件运行→汇总报告
  lib/harness.mjs       # 服务生命周期 / HTTP 客户端 / 断言 / 播种
  suites/
    api_contract.mjs    # API 契约矩阵
    auth_flow.mjs       # Passkey 全流程（虚拟认证器）
    ws_protocol.mjs     # 节点协议（v4 帧集：config / dispatch / lease / result / emit / cancel）
    routing.mjs         # 派发四步 + 六种剪枝
    persistence.mjs     # 重启后 events/tasks 存活
    security.mjs        # 安全矩阵
    edge_cases.mjs      # 边界/并发/Unicode
    frontend.mjs        # 前端渲染 + 路由守卫
    ui_shift.mjs        # 开页抖动回归（几何采样去重）
    p2_guards.mjs       # P2 工程守卫：字体自托管 / 抽屉 a11y / reduce 语义 / View Transitions
```

新增套件要在下面几处登记，否则会被静默丢弃 / 抢端口 / 跑错 authority：

1. `scripts/e2e/parallel_runner.mjs` 的 `CHROME_SUITES`（或 `HTTP_SUITES`）
2. `scripts/e2e/lib/harness.mjs` 的 `SUITE_PORTS`（每套件独占 50 个端口段）
3. 只有需要跑在 **explicit-mock** 验收下的套件才进 `EXPLICIT_MOCK_SUITES`（默认 real）。
   `E2E_MOCK_ONLY` 是执行器**注入**的，不从外部环境继承：清单外的套件（含 `frontend`）
   会被剥掉。authority 裁决与分工见 `scripts/e2e/parallel_runner.mjs` 的 AUTHORITY 清单，离线核对用
   `node scripts/e2e/parallel_runner.mjs --authority-plan`。

另外：**临时目录一律用 `H.mkdtempTmp()` 创建、`finally` 里 `H.removeTmpDir()` 删除**，
不要裸写 `mkdtempSync(tmpdir(), ...)`（见下节；`make ci` 的静态守卫会拦）。

## 临时目录与 /tmp 卫生（#326）

**本机 `/tmp` 是 tmpfs（7.5G）——测试漏下的临时目录吃的是内存，不是磁盘。**
2026-11 一次清理就回收了 4.5G：281 个 `anotify-agent-bin`（v3 时代 `go test ./cmd/agent`（已删除）
每次编一份真二进制；v4 的等价物是 `cmd/anode` 的 `anode-n3-binaries-*`，已由 `TestMain` 自清）、
1424 个 `anotify-e2e-*`（端口重试失败的那些尝试从不删）、
214 个 `anotify-script-*`（cli_auth 的假 HOME）。泄漏还会放大并行 e2e 的
"环境型失败"：tmpfs 余量越小 → Chrome 越容易崩；端口越抢不到 → 漏得越多。

规矩只有一条：**测试创建的临时目录，测试自己必须删干净。**

### e2e 侧（`scripts/e2e/`）

统一用 harness 的 helper，不要裸写 `mkdtempSync(tmpdir(), ...)`：

```js
import * as H from "../lib/harness.mjs";

const tmp = H.mkdtempTmp("anotify-xxx-"); // 创建即登记
try {
	// ... 用例 ...
} finally {
	H.removeTmpDir(tmp); // 正常路径：立刻删并注销
}
```

- `mkdtempTmp(prefix, parentDir?)`：`parentDir` 只用于「在已登记的套件目录下再建子目录」。
- 进程退出（断言崩溃 / `process.exit` / 未捕获异常）时 harness 的 `process.on("exit")`
  兜底删除所有仍登记的目录；**但这只是保险丝**，正常路径仍应在 `finally` 里删。
- 端口重试循环（`startServer`）里每次尝试的临时目录必须在 `continue` 之前删掉 ——
  失败尝试最容易被忘掉，而它正是历史上泄漏的大头。

### Go 侧（`cmd/anode`）

跨用例共享、不属于任何单个用例的目录（例如 `TestMain` 编出来的两个真 anode 二进制，
`anode-n3-binaries-*`）在 `TestMain` 里用 `os.MkdirTemp` 创建、`m.Run()` 之后统一
`os.RemoveAll`（`cmd/anode/main_test.go`）。单个用例自己的目录继续用 `t.TempDir()`
（testing 会删，且 `-run` 子集下也能工作）。

覆盖「没有 `--data-dir` → 工作目录/数据目录兜底到系统临时目录」的用例（standalone
的 `run`、真进程 `emit` 等）用 `isolateSystemTemp(t)`：`t.Setenv("TMPDIR", t.TempDir())`
把兜底行为指到 testing 自己会删的目录里。兜底逻辑仍被真实验证，但超时/失败路径
（故意保留现场）不会再往真实 `/tmp` 里写。

### 守卫（防回归）

```bash
# 包住一条命令：给被包命令一个私有 TMPDIR，跑完只断言「本次运行自己的新增 = 0」
node scripts/check-tmp-leaks.mjs -- go test ./cmd/anode -count=3

node scripts/check-tmp-leaks.mjs --lint        # 静态：e2e 里不许有裸 mkdtempSync
node scripts/check-tmp-leaks.mjs --self-test   # 守卫自己的红/绿/不误报/透传自测
```

- **为什么是「私有 TMPDIR + 新增比对」而不是直接比对 `/tmp` 总量或集合差**：
  本机经常**同时**有别的 e2e / 测试在跑（并行子 agent、另一个 worktree 的
  `make ci`）。它们用的也是 `/tmp/anotify-*`，直接看总量必然误报；只看
  "运行期间新增"也不行 —— 实测就撞过：本分支最后一次全量 e2e 时另一个
  worktree 正在跑旧代码的 `make e2e`，它漏的 4 个目录全记到了本次头上。
  所以守卫给被包命令一个私有的 `TMPDIR`（`/tmp/.tXXXXXX`）。
  Go 的 `os.MkdirTemp` / `t.TempDir` 与 Node 的 `os.tmpdir()` 都跟随
  `TMPDIR`，因此「我们的泄漏」全部落在这个私有目录里、与别的进程天然分开；
  跑完只断言私有目录里 `anotify-*` 为 0（有就逐个列出路径并 `exit 1`，
  同时把私有目录连同残留清掉）。`/tmp` 顶层的新增只作为 ⚠️ 提示打印
  （按定义不归因于本次运行），不算失败。
- 隔离目录名故意很短（`/tmp/.tXXXXXX`）：unix domain socket 的 `sun_path` 上限是
  108 字节，而测试的 socket 路径常拼在 `t.TempDir()` 下；长名字会把「本来刚好
  放得下」的用例挤爆（实测 `TestEmitJSONSuccessAndTextMode` 的 fake.sock
  因此 `bind: invalid argument`）。
- 前提：测试临时目录必须走 `os.tmpdir()` / `tmpdir()`（Go `os.MkdirTemp("", …)`、
  Node `H.mkdtempTmp()` 都满足）。**不要在测试里硬编码 `/tmp`** —— 那会绕过归因，
  而且不可移植。
- 已接线：`make ci` 跑 `--lint` + `--self-test`，并用它包住 `make test`（含
  `go test ./cmd/anode`）；`./scripts/e2e/run_all.sh` 在收尾前 `--lint` 并包住
  并行执行器。因此 `go test ./cmd/anode` 与全部 e2e 都受守卫覆盖，新增套件不用单独登记。

### 主机兜底（可选，不在仓库里跑）

`systemd-tmpfiles` 默认对 `/tmp` 是 10 天保留，对高频测试太慢。想加一道主机层兜底：

```ini
# /etc/tmpfiles.d/anotify-tests.conf
q /tmp/anotify-agent-bin* - - - 12h
q /tmp/anotify-e2e-*      - - - 12h
q /tmp/anotify-script-*   - - - 12h
```

`q`（cleanup only if exists）比默认 10d 激进得多，只清这些前缀，不影响别的程序。
这是**兜底**不是修复：守卫红的时候请修测试，不要靠它。

## 机器级互斥（#529）

同一台机器上**两份 e2e 矩阵并发**会互相打：`lib/harness.mjs` 的 `findFreePort` 是
「探测 → close → 稍后使用」，两个矩阵同时探测同一空闲端口时**都会通过探测**，随后其中一个
bind 失败或连到别人的 server；再叠加共享的 `/tmp`、浏览器 profile、以及 `make ci` 的 Go 测试
抢 CPU/IO，症状就是**随机套件红**（实测 routing 早退 `database is locked`、vars_ui 随机红，
两者单跑都全绿）。这类红最贵：人学会「红了就重跑」，直到某次真红也被当成抖动。

所以 `scripts/e2e/run_all.sh` 在入口加 **flock 机器级互斥**。所有入口都过它：
`make e2e` / `make e2e-parallel` / `make e2e-serial` / `make e2e-one` / `make e2e-quick` /
`make e2e-affected`（`affected.mjs --run-e2e` 也只是 spawn `run_all.sh`）/ CI 的每个分片
（`e2e-shard` job）—— 只有这一个落点，谁都不许自己另起一套。

| 项 | 口径 |
| --- | --- |
| 锁文件 | `${TMPDIR:-/tmp}/anotify-e2e-$(id -u).lock`（按 uid 隔离；常驻不删，删了会让已打开的等待者与新持有者指向不同 inode） |
| 等锁上限 | `E2E_LOCK_WAIT`，默认 **900s**（一份全量矩阵的量级） |
| 等不到 | 打印持锁者的 `pid / start / cwd / suites`，**exit 75**（EX_TEMPFAIL）——绝不静默降级成并发 |
| 逃生口 | `E2E_LOCK=0`（**必须显式**；跳过锁并打一句风险提示）。只在确认没有共享资源冲突时用 |
| 释放 | 内核在进程退出/崩溃（含 `kill -9`）时释放，不留死锁；子命令一律 `9>&-`，锁的生命周期严格等于矩阵进程 |
| 粒度 | **矩阵**，不是套件：矩阵内 `--parallel` 的 N 个套件照旧并发；`shard.mjs` 的每个分片各是一个矩阵 |

诊断两句话：等锁时会打印 `▶ 本机已有 e2e 矩阵在跑（holder: pid=… start=…）`；超时把同一行
再打一次并给出逃生口提示。锁文件里记的是 `pid=<pid> start=<ISO> cwd=<repo> suites=<请求>`，
`ps -o lstart= -p <pid>` 可续查；若那一行是崩溃残留（pid 已不存在），打印时会标注
「pid N 已不在：锁已由内核释放，这行只是残留文本」，不会被误读成「有人正在跑」。

CI 上分片互不干扰（不同的机器 = 不同的 `/tmp`）。**同一台机器上**跑多个分片会被串行化 ——
那正是想要的：那两个分片会抢同一批端口与同一个 `/tmp`。

这层锁有自己的自测：`make check-e2e-lock`（已进 `make ci`，约 6s）钉住八个方向 ——
无争用立即可取 / 争用后等待成功 / 超时 exit 75 且带 holder / `kill -9` 后立刻可再取 /
崩溃残留文本被标注且非 run_all 的持锁者也认 / `E2E_LOCK=0` 能跑但会吵 /
缺少 `flock` 硬失败不降级 / 锁没有落到执行器与套件层。它用**私有 TMPDIR**，
因此 `make ci` 与正在跑的真实 e2e 互不影响。

## 运行

```bash
make e2e          # 全量端到端（构建 + 所有套件）
make e2e-one S=auth_flow   # 只跑某个套件
```

### 按改动选择（affected）：什么时候可以不跑全量

全量 e2e 的自证成本很高，而「改一页 HTML」与「改一个协议帧」的风险面并不相同。
选择器把这件事算出来，并且**必须**把「跑哪些 / 跳过哪些 / 为什么跳过」打印出来 ——
静默少跑等于静默降低覆盖，那比慢更贵。

```bash
make plan-affected   # 只打印计划（Go 包 + e2e 套件 + 跳过清单），不执行任何东西
make test-affected   # 跑被选中的 Go 包测试 + 被选中的 e2e 套件
make e2e-affected    # 只跑被选中的 e2e 套件
PI_E2E_FULL=1 make test-affected   # 强制全量（任何时候都可回到全量）
```

判据（`scripts/e2e/affected.mjs` + `scripts/e2e/affected-map.mjs`）：

- **Go 侧**：`go list` 的 import 图反向闭包（谁依赖被改包 → 谁的测试要跑）；
  被改包是否进入 `cmd/server` / `cmd/anode` 的依赖闭包，决定 e2e 风险面
  （中枢变了 ⇒ 每个套件都起它 ⇒ 全量；只有 anode 变了 ⇒ 只跑真跑节点的套件）。
- **e2e 侧**：只有映射表显式登记的「页面 / 路径」才会选中套件。表里没登记的路径
  ⇒ **全量**（fail-closed）。所以表腐烂的代价是「多跑」，不会变成「漏跑」。
- 唯一的「可以不跑」白名单是 `NO_E2E_IMPACT`（`docs/**`、`*.md`、`.reports/**` …），
  每条都写了理由。

映射表不会静默腐烂：`make check-affected-map`（已进 `make ci`）钉住四件事 ——
已知耦合的改动必须选中、已知无关的不许选中、**删掉表里一行必须红**、
套件源码访问的页面必须登记（漏登记 = 漏跑），以及表里每条 glob 必须还匹配得到文件。

**全量永远有一个与选择逻辑无关的出口**：`make e2e`、CI 的 nightly 与 `full-ci` 标签。
没有全量跑的地方不许上线。

### CI 上的 e2e：判定与「已知环境性失败」

PR 上跑被选中的子集；nightly / `workflow_dispatch` / PR label `full-ci` 跑全量。
GitHub runner 比开发机慢，f3 的浏览器矩阵套件会偶发**环境性**失败，所以判定不是整块
`continue-on-error`（那等于"永久红着没人看"），而是一张**只许变小的已知失败清单**：

- 失败集 ⊆ `scripts/e2e/known-env-failures.json` → 容忍（job 绿，逐条 `::warning`）
- **清单之外的失败 → 红，拦合并**
- 清单项这次没失败 → 只提示删掉那一行（棘轮只许变小，最终目标是 `entries` 为空数组）

条目有两种粒度，按**实际观测到的**那一档登记（同一故障不并存两条）：

| 条目 | 覆盖什么 | 不覆盖什么 |
| --- | --- | --- |
| `{"suite": X, "case": "<case 名>"}` | 该 suite 里这个 case 的断言失败 | 其他 case、整套崩 |
| `{"suite": X, "case": "*"}` | 该 suite **整套没有 `results/<suite>.json`**（进程崩溃 / 被 SIGKILL，一条 case 名都拿不到） | **任何具体 case 的失败**（`*` 不是万能豁免） |

`"case": null` 与 `"*"` 等价（历史写法，新条目用 `"*"`）。分粒度的原因：#449 里
`ui_shift` 整个套件没产出 results，而清单只登记了 `interact-dialogs` —— 同一个环境故障
按 case 死被容忍、按套件死却被判「清单之外」。写错形状的条目（`case` 拼错、缺 reason/tracking）
会直接 `exit 2`，因为那种条目永远匹配不上 = 静默不生效。

判定器是 `scripts/e2e/ci-e2e-verdict.mjs`（自带变异自测：清单外必须 `exit 1`、
`*` 只在「整套没有 results」时生效），已挂进 `make check-affected-map`。

## 测试矩阵（全 case 清单）

见各 suite 文件顶部注释。当前注册 **34 套件**（real 30 + explicit-mock 4），断言总数以执行器 @count node scripts/e2e/parallel_runner.mjs --authority-plan
汇总行为准（每次运行现算；逐套件 kept/migrated/retired 台账在 `scripts/e2e/parallel_runner.mjs`
的注册表与 AUTHORITY 清单里，增删套件不同步即 exit 2），覆盖：

- 每个 API 端点的 成功/401/403/400/404 路径
- Passkey 注册→登录→登出→会话失效 全生命周期
- WS 全部帧类型 + 断线续传
- 路由与剪枝边界（`routing`：`source.spec.targets` / `capability.spec.next` 的解析；
  `no_target` / `param_missing` / `param_type` / `event_schema` 四类剪枝；无节点时任务照建、pending、
  不剪枝；`edges` 只是两者的只读派生投影）
- 并发 seq 单调性、畸形输入、SQL 注入安全性、Key 哈希不可逆
- **P2 工程守卫**（`p2_guards`，30 断言）：字体 0 外部请求 + `document.fonts.check`
  证明 Inter/Fraunces/JetBrains Mono 真的生效；390 视口抽屉的 role=dialog /
  aria-modal / Esc 关闭 / 焦点回归；reduce 下 `--dur`、`--dur-modal-out` 归零；
  跨文档 View Transitions 的 head 内联 opt-in + pagereveal 触发 + 导航 0 pageerror
- **真节点**：两个套件刻意分工，不重复 ——
  - `node_v4`（数据面）：真 `anode` 二进制 + 真后端，真 hello/配置对齐 → 真部署拉取 →
    真跑任务（事件 → task → `lease.grant` → 真执行 → `task.result`）→ 日志 / 产物上传与
    私有下载 / 两种取消。
  - `live_agent`（机器面 + 生命周期）：`anode` 的 CLI 契约（`--version` 形状 /
    `emit` 退出码映射）、`anode install --prefix` 的落盘权限与幂等、安装产物 → `serve`
    往返、SIGTERM 干净退出后中枢承认离线。验收读**进程退出码 / 文件权限 / 文件内容**，
    专抓「每层单独看都对、连起来才错」的一类 bug。
  - `node_cli_sa`（CLI 凭证生命周期）：真 hub + 真 `anode` + `anotifyctl`，覆盖 Node CLI
    ServiceAccount 凭证的自动下发与 0600 权限、任务内 CLI、离线重连、真实升级、轮换、
    停用/删除立即失效、跨命名空间与跨资源隔离。
  > 构建事实（#336/#338）：`run_all.sh` 只构建三个真实产物 —— `anotify`（`cmd/server`，带
  > `embeddist`）、`devseed`、`anode`（`cmd/anode`）；v3 的 `cmd/agent`（已退役；agents-ref-ignore）/ `AGENT_BIN`
  > 退役，已不存在「迁移中」的构建路径。
  > `real_backend` 已具名退役并删文件（理由：v3 扁平路由的端到端用例在 v4 全部由 `api_contract` 覆盖）。
