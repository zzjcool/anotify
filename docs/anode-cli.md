# anode CLI 手册（v4 节点）

> 状态：**被机检**（`make check-anode-skill` / `scripts/check_anode_skill.py`）。
> 本文的 ```bash 代码块是**操作面契约**：块里出现的每个 `anode <sub>` 与 `--flag`
> 都必须能在真二进制的 `-h` 里找到；改 flag 忘了改这里 → CI 红。
> 这与 v3 的 `cmd/agent/skill.md`（已删除）是同一个防漂移思路（手册 ↔ 真二进制），
> 只是 v4 的节点产品换成 `anode`，手册从「内嵌进二进制」改为「随仓库发布」。

`anode` 是**节点**（执行者）唯一的产品二进制，只有四个子命令：

| 子命令 | 作用 | 谁在用 |
| --- | --- | --- |
| `install` | 把二进制/配置/服务单元**装到本机**（不做注册、不签 token、不 sudo） | 管理员 / 安装脚本 |
| `serve` | 常驻：连中枢、跑能力、开 emit 端点 | systemd / 容器 |
| `path` | 看/调**任务环境的 PATH 基线**（`Environment=PATH=` + `install.json`） | 管理员 |
| `emit` | 能力脚本的**唯一出口**（把产物交给下游能力） | 能力脚本 |

内置事实（配置、身份、变量）见 `cmd/anode/internal/config/config.go`；本文件只讲命令行。

---

## 1. 装一台节点：`anode install`

token 由中枢签发（`POST /v1/nodes` 建 Node → `POST /v1/nodes/{name}/tokens` 签 token，
明文只返回一次）。`install` 只**落盘**，不替你注册节点。

```bash
# 标准路径（/usr/local/bin + /etc/anode/anode.yaml + systemd unit）
anode install --name node-a --server wss://anotify.example.com --token-file /root/anode.token

# 全部落到一个非 root 前缀下（沙箱 / 打包 / 容器）
anode install --prefix /opt/anode --name node-a --server ws://127.0.0.1:8080 --token nt_xxxxx

# 逐项指定路径（覆盖 --prefix 推导出来的默认值）
anode install --name node-a --server wss://anotify.example.com --token-file /root/anode.token \
  --config /etc/anode/anode.yaml --bin /usr/local/bin/anode --unit /etc/systemd/system/anode.service --data /var/lib/anode

# 系统服务：unit 里写 User=<安装者>，并显式给出 HOME/PATH
anode install --name node-a --server wss://anotify.example.com --token-file /root/anode.token \
  --unit-user anotify --unit-home /var/lib/anotify --unit-path /usr/local/bin --unit-path /usr/bin

# 只轮换令牌：保留本机配置与数据
anode install --name node-a --server wss://anotify.example.com --token-file /root/anode.token --update-token
```

- `--token` 与 `--token-file` **二选一**（前者会落进 shell history，只适合临时排查）。
- 已存在的配置不会被默认覆盖；换 token 必须显式 `--update-token`。
- `--unit-user` / `--unit-home` / `--unit-path` 只影响**写出来的 unit**：
  - `--unit-user` → `User=`（服务以谁的身份跑；不写就是启动者，root 装就是 root 跑，
    能力脚本的权限等于整台机器）；
  - `--unit-home` → `Environment=HOME=`（必须是绝对路径；这是能力脚本的 `HOME` 基线）；
  - `--unit-path` → `Environment=PATH=`，**可重复**，按给出顺序用 `:` 拼成一条。
  三者留空就不输出那一行（unit 继承 systemd 的默认），形状不合法（相对路径/越界/非法用户名）直接拒绝。
- `--path-source` / `--path-shell` 只进 `install.json`（记录这条 PATH 是 `login-shell` /
  `flags` / `fallback` 里的哪一种、由哪个 shell 抓的）：事后回答「为什么任务里没有某个命令」
  全靠它。`install.json` 与 `anode.yaml` 同目录，`0644`（PATH 不是秘密）。
- 给了 `--unit-path` 就**写记录**；不给且记录已存在就**沿用记录**（同一套安装重跑 → unit
  逐字节一致，`existing unit is unknown/modified` 不会挡住升级）；`--refresh-path`
  （安装脚本的参数）走「重抓登录 shell」。
- **不做**：自动注册节点、自动签 token、`sudo`、`systemctl`、联网下载。
  这些属于完整安装器 `scripts/install-anode.sh`（下载 → 校 sha256 → 停旧实例 →
  `anode serve --check` 预检 → 调 `anode install` 落盘 → 装服务 → 轮询 `is-active` → 打摘要）；
  `anode install` 自己永远只落盘，不碰服务生命周期。

## 2. 任务环境的 PATH：`anode path`

任务的环境是**白名单**，`PATH` 固定等于守护进程启动基线（`execenv` 里是 builtin：
`run.env` / `envPassthrough` 都不允许覆盖 PATH），基线就是 unit 的 `Environment=PATH=`。
守护进程没有 shell 启动过程，所以基线来自**安装那一刻服务用户的登录 shell**（安装器抓一次，
写进 `install.json`），之后重跑一律复用。

```bash
# 看这台节点的任务能看见哪些目录（--raw 只打 PATH 一行，给脚本用）
anode path show --config /etc/anode/anode.yaml
anode path show --config /etc/anode/anode.yaml --raw          # 只打 PATH 一行（给脚本用）
anode path show --config /etc/anode/anode.yaml --raw-source   # 只打来源（login-shell|flags|fallback）

# 存量节点补一个工具链目录（只改 unit 里的 PATH 行 + 记录，不动其余任何一行）
anode path add --config /etc/anode/anode.yaml --unit /etc/systemd/system/anode.service /home/node/.local/share/mise/shims
systemctl daemon-reload && systemctl restart anode.service
```

- `show` 只读；`--raw` / `--raw-source` 是给安装脚本用的两行机读输出（脚本据此判断记录是不是
  "抓自登录 shell"，`flags`/`fallback` 的记录会被重抓而不是沿用）。
- `add` 的守卫：unit 里的 PATH 必须与 `install.json` **完全一致**，不一致（手改过）就拒绝，
  不会把别人的改动静默覆盖掉。
- 目录只做形状校验（绝对 / clean / 非 `/` / 不含破坏 unit 行的字符），**不要求此刻存在**。
- 按目录切换的版本（direnv / `.nvmrc` / `mise.toml`）不会在任务里生效：要锁版本就在能力脚本里
  写绝对路径或 `mise exec`。

## 3. 起节点守护：`anode serve`

```bash
# 常驻（systemd unit 跑的就是这一行）
anode serve --config /etc/anode/anode.yaml --data /var/lib/anode

# 预检：只连一次中枢验证身份与可达，然后退出（不写盘、不监听、不跑能力）
anode serve --check --config /etc/anode/anode.yaml --data /var/lib/anode
```

- `--config` 是**严格**的 `anode.yaml`：未知字段启动失败，不热更（改配置就重启）。
  键清单与语义（含 `idleTimeoutSec` 这个无进展默认）见 `anode-install.md` §10 的完整样例：
  写错键名不会静默忽略，而是启动失败。
- `--data` 是私有数据目录（缓存的能力产物、执行档案、emit 端点信息）。
- `cliCredentialFile` 是可选的严格配置键（绝对规范非根路径）：Node CLI 凭据文件位置，缺省为 `<--data>/cli-credential.json`（0600，由中枢 `cli.credential` 帧写入、轮换与吊销，不写入 `anode.yaml`/hello/日志）。
- 启动是**全有或全无**：身份被拒 / 配置不合法就退出（exit 2），不存在「半在线」。
  **exit 2 的语义是「配置或身份」**：这两种错重试没用，需要人改配置/换 token；中枢
  自己的暂时性故障**不走这条路**（见下一条）。
- `--check` 是**一次性自检**：握手走到 `welcome` 就退出。成功时 stdout 只有一行
  `check ok: node=<name>`（不含 token）→ exit 0；失败时 stderr 打
  `anode check: <unauthorized|timeout|config>: …` → **exit 2**。上限**固定 10s**，
  不写盘、不监听、不启动 runner/emit，也不改配置——所以可以在落正式配置**之前**用它验令牌。
- `serve` 本体按**握手期的 close code** 分流（判据在 `internal/ws/handshakeClose`）：
  - `1008`（或 HTTP 401/403）= **身份拒绝**（token 未知 / name 不符 / 节点已被删）→
    直接退出、不退避：错误令牌重连只会把中枢日志刷成一片认证失败（#323）；
  - 其余 close code 一律**退避重连**（1s→30s）：
    - `1002` 握手协议错误（首帧不是 hello / 解码失败）：节点的 hello 自身有问题，
      重连会持续失败但日志里带原因（也不归入身份终态——版本错位/中枢回错码
      不该让运维去轮换 token）；
    - `1013` 稍后重试 / `1011` 内部错误 / `1006` 异常断开 = 中枢**暂时**不行，例如
      单写者 SQLite 的写锁等待超过 `busy_timeout` 报 `database is locked`：锁释放后
      自己回到 online，**不需要人工重启进程**。
    把这一类也回成 1008 会让一次 5s 的写锁把节点永久踢下线（#590）。

## 4. 能力脚本的出口：`anode emit`

节点在执行能力前注入 `ANOTIFY_EMIT_ENDPOINT` 与 `ANOTIFY_TASK_TOKEN`；
脚本用 `emit` 把本次产物交给下游能力（`--data` 就是下游的 params）。

```bash
# 显式 --to（推荐：可读）
anode emit --to deploy-preview --data '{"repo":"acme/x"}'

# 位置参数写法（与 --to 等价，二选一）
anode emit deploy-preview --data '{"repo":"acme/x"}'

# 幂等键：同一次任务里重复 emit 用同一个 id
anode emit --to deploy-preview --id apply-fix --data '{"ok":true}'

# 大 payload 从文件或 stdin 读（argv 有 ARG_MAX：单个参数约 128 KiB 就 E2BIG）
anode emit --to deploy-preview --data-file ./report.json
anode emit --to deploy-preview --data-file - < ./report.json
```

- 0 次 emit = 到此为止（合法）；失败**之前** emit 过就继续（路由只看出口，不看 status）。
- 不在任务里（没有 `ANOTIFY_EMIT_ENDPOINT` / `ANOTIFY_TASK_TOKEN`）会明确报错退出，
  不会静默成功。
- `--data` 必须是 JSON **对象**（`{}`）：坏 JSON、数组、`null`、字符串都在本地预检就失败，
  回 `param_type`（与节点网关对同类错误的判据一致，不是 `target_not_declared`）。
- `--data-file <path|->` 是 `--data` 的替代给法（**二选一**，都给是 `param_type`）：
  `-` 读 stdin。argv 装不下的大 payload 只能走这里。
- **params 硬上限是 120 KiB**（122880 字节）：中枢把整份 params 放进子进程环境变量（单个
  env 串的硬上限 131072），超限不是「未知」——中枢立刻回 `params_too_large`（413，退出码 2），
  一个子任务都不会建。要传更大的东西就传文件引用/摘要，别把整份内容塞进 params。

失败时 stdout 只写一行 `{"error":"<码>","message":"…"}`，stderr 写一行人话，退出码如下：

| `error` | 含义 | 退出码 |
| --- | --- | --- |
| `param_type` | `--data` 不是 JSON 对象 / 两个数据来源同时给了（本地预检，请求未发出） | 2 |
| `params_too_large` | `data` 超过中枢 params 硬上限 120 KiB（413）；**确定没派发**，重试同样失败 | 2 |
| `target_not_declared` | 目标不在本次 attempt 钉住的 `spec.next` 里 | 2 |
| `missing_target` | 没给目标，或给了互相冲突的多个目标 | 2 |
| `token_invalid` | 任务令牌缺失/无效/过期 | 3 |
| `task_not_running` | 任务已结束（终态后不要再 emit） | 4 |
| `emit_unreachable` | 端点不可达/结果未知——**可能已派发**，重发请带同一个 `--id` | 5 |
| `emit_id_conflict` | 同 `--id` 但 `to`/`data` 不同 | 6 |

被拒绝的 emit（`target_not_declared`）**不是静默的**：中枢会在同一个授权事务里留下
两样可查询的事实——一行 `emits`（`to` 是真实请求引用，不带 `emit_id`，所以修好 `next`
后可以带同一个 `--id` 重发）和一行 `source='route'` 的观察事件（`type=target_not_declared`，
在 trace 的「剪枝留痕」与任务详情的 emissions 里都能看到）。脚本吞掉退出码时，
用户仍然能回答「为什么下游没跑」。

## 5. 版本与帮助

```bash
anode -h          # 三个子命令
anode serve -h    # 子命令的 flag（install / emit 同理）
anode --version   # 单行 JSON：{"version":"<label>","commit":"<sha>"}
```

`--version` 的 `<label>` 与中枢的 `internal/version.String()` 是**同一个串**
（`<version>+<commit>`）：中枢拿它当升级目标版本，节点在 hello 里上报同一个值；
两处不等 → 「已是最新」永远判不出来，节点会被反复升级。`scripts/install-anode.sh`
因此按**前缀**核对发布版本（允许 `+<commit>` 后缀）。

## 6. 边界（踩了就错的几条）

- **不写中枢数据库**：`cmd/anode` 只依赖 `internal/protocol` / `internal/artifact` /
  `internal/schema` 三个中枢包（`make check-anode-skill` 会拦），不 import `internal/server` /
  `internal/store`，也不直接开 sqlite。
- **不注册自己**：节点是集群级对象，登记与授权都在中枢（`POST /v1/nodes`）。
- **不猜宿主环境**：`envPassthrough` 只写变量名，值留在本机；`run.env` 里禁止覆盖 `PATH`。
- **不做插件系统**：三个子命令之外没有第四个入口；新增能力走中枢的能力资源。

## 7. 一条命令装节点（终端用户的入口）

终端用户**不需要**自己拼 `anode install` + `systemctl`：中枢「节点」页注册完给出**一条命令**，
脚本自己完成下载、校验、预检、落盘、装服务、启停与校验：

`curl -fsSL <中枢 origin>/install-anode.sh | sh -s -- --name <节点名> --server <中枢 origin> --token-file <token 文件>`

- 命令里**不写 `sudo`**：脚本自己探测提权（root 直跑 / `sudo -n` / 从 `/dev/tty` 读一次密码）；
  `curl|sh` 下 stdin 是管道，`sudo` 只能从终端读密码，所以把 `sudo` 写在管道前面反而会卡住。
- 下发的 `install-anode.sh` 就是 `scripts/install-anode.sh` 的逐字节副本（`make check-anode-skill` 有 `cmp` 守卫）。
- 重跑同一条命令 = **升级**（沿用现有 `anode.yaml`，只换 `anode` 与 `anotifyctl` 两个二进制并 restart）；
  `--uninstall` 卸载（默认删配置，`--keep-config` 保留，`--purge` 连数据目录）。
- 完整走查（下载优先级、服务模式与提权、预检诊断、卸载/升级、安全）见 `docs/anode-install.md`。

## 8. 节点上的 `anotifyctl`（随节点同步安装）

`anotifyctl` 是与 `anode` **同版本**发布的独立二进制，安装/升级脚本会同步下载、校验 sha256、核对版本并安装到 `anode` 同目录：

| 安装布局 | `anotifyctl` 路径 |
| --- | --- |
| 系统服务 / 默认 | `/usr/local/bin/anotifyctl` |
| `--prefix DIR` | `<DIR>/usr/local/bin/anotifyctl` |
| 用户服务 | `$HOME/.anode/bin/anotifyctl` |

- 取法与 `anode` 同步：`--anotifyctl-download-url URL`（或 `ANOTIFYCTL_DOWNLOAD_URL`）优先，摘要默认 `<URL>.sha256`、可用 `--anotifyctl-checksum-url`（`ANOTIFYCTL_CHECKSUM_URL`）覆盖；否则加 `--version` 时取 Release 资产 `anotifyctl_linux_<arch>`（该版本缺资产 404/410 时告警跳过 CLI，`anode` 照常安装）；用 `--download-url URL` 时按同目录的 `anotifyctl*` 推导（文件名不以 `anode` 开头会直接报错并提示 `--anotifyctl-download-url`）。中枢默认路径（不给 `--download-url`/`--version`）只下发 `anode`，不会按 `X-Agent-Version` 去 GitHub 拉 `anotifyctl`：未显式给 CLI 来源时告警并跳过 CLI。
- 重跑同一条安装命令会把 `anode` 与 `anotifyctl` 一起升级（不会只升 `anode` 留下陈旧 CLI）；`--uninstall` 一并删除 `anotifyctl`。
- 节点收到中枢下发的 `cli.credential` 后原子写入数据目录下的 `/var/lib/anode/cli-credential.json`（`0600`；数据目录随 `--data` 变化），轮换/吊销自动生效；凭证不进 `anode.yaml`、hello、日志或进程参数，不需要用户在节点上登录或复制 token。
- **任务内**：启用 Node CLI 凭据时，节点作为 builtin 成对注入 `ANOTIFY_CLI_URL` 与 `ANOTIFY_CLI_CREDENTIAL_FILE`（独立于 `ANOTIFY_TASK_TOKEN` / emit / decision；`run.env` 与 `envPassthrough` 不可覆盖，未启用时不注入）。脚本直接调用 `anotifyctl` 即可；每次调用重新读凭证文件，长任务期间轮换仍有效。
- **节点宿主**（同一服务用户）：用 `--credential-file` 指向同一份 `/var/lib/anode/cli-credential.json`，或使用环境变量 `ANOTIFY_CLI_URL` / `ANOTIFY_CLI_CREDENTIAL_FILE`；`anotifyctl` 不回退到用户 `notify:send` 凭证。

```bash
anotifyctl whoami --json
anotifyctl --credential-file /var/lib/anode/cli-credential.json --server https://hub.example.com whoami --json
```
