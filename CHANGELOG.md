# Changelog

本项目遵循 [Semantic Versioning](https://semver.org/lang/zh-CN/)。

## 未发布

### 中枢（anotify）

- **环境变量收成一张生成表**（#943）。README 的「环境变量」表是自托管配置的唯一清单，由
  `scripts/check-env-docs.mjs` 的数据渲染（`make env-docs`），双向核对：代码读到的、`scripts/dev.sh` /
  `Makefile` / `docker-compose*.yml` 用到的、三份 `.env*.example` 教用户配的，都要在表里；表里每行
  登记的出处也得真有人读（含 `docker-compose.dev.yml` 的 `ANOTIFY_DEV_PPROF_PORT`）。
  同时结了三个「文档与代码相反」的旧账：
  - **升级注意（示例）**：`.env` 里的 `ANOTIFY_PORT` 改名为 `ANOTIFY_HOST_PORT`（只影响
    `docker-compose.yml` 的宿主端口映射，服务端从来不读）。继续用旧名会回落到 8080：原来对外
    9090 的实例会换端口，可能撞端口或与 `ANOTIFY_RP_ORIGIN` 对不上。改名不改值即可。
  - README 曾把 `ANOTIFY_MAX_HOPS` / `ANOTIFY_TRACE_TASK_BUDGET` 写成「v4 不再消费」，实际它们
    是 A7 的生效刹车（默认 16 / 512，非正整数启动即拒）—— 误信会把「能调」当成「调了没用」。
  - `ANOTIFY_STATS_INTERVAL_SEC` 重新接线：v4 装配丢掉了周期判断，统计维护退化成每次 30s 巡检
    都跑；现在恢复 `0`/负数 = 禁用周期维护、不设/非数字 = 6h。

- **安全：高危操作的身份复核收成一道闸门**（#957）。补建 Passkey、批准新设备、重签恢复码、
  首次设置密码四跳改为调用同一个复核入口（`internal/server/stepup.go`）：限速 → 共享判据 → `403`
  只有一份。重签恢复码此前手写的「有密码只认密码 / 没密码才查 Passkey」两支随之消失
  （其中一支不查 passkey、也绕开了自举标记）。
  - **用户可见：改密码、移除密码新增 `429`**。两者与复核入口共用 10/min/IP + 10/min/user，
    限速先于校验；此前只要能跑 argon2 就能无限次对着会话猜当前密码。
  - **用户可见：重签恢复码对已设置密码的账户也接受 `stepUpToken`**（Passkey 断言换得的一次性凭据）。
    两种材料同时给出时以 `currentPassword` 为准：密码错即 `403`，不会退到 token 放行。
  - 改密码本身仍只验当前密码、不套共享复核判据：套上去会让 `users.bootstrap_only` 的账户被
    自己的密码永久锁死。契约见 `api/auth.yaml` 的 `POST /v1/auth/password` 与
    `POST /v1/auth/recovery/regenerate`。

- **安全：poll 源的 SSRF 防护收口成一份策略**（#620）。以前 `allowInsecure` 是普通配置字段，
  一开就把「目标必须是公网」整体关掉（连 `https://169.254.169.254` 都能建成功），凭据也能被发往
  任意主机：
  - `allowInsecure` 只放宽 `scheme=http` 的测试目标（host 限 localhost / `*.test` / 回环字面量）；
    `https://` **永远**走公网判据 + 解析预检 + dial 守卫。回环目标的 http 拉取改由部署开关
    `ANOTIFY_POLL_ALLOW_PRIVATE=1` 控制（默认关，只给测试 / e2e，开了启动打 WARN）。
    该开关 `1` / `true` / `on` / `yes` = 开，`0` / `false` / `no` / `off` / 空 = 关；其它取值
    （含拼错）启动即拒，不会被当成开。
  - 凭据的主机授权改成**凭据记录上的事实**：`PUT …/secrets/{name}` 的 `allowedHosts`（只给
    admin）声明这份凭据能发往哪些主机；源的 `config.secretAllowedHosts` 降级为**收窄**
    （最终放行 = 两者交集，任一侧为空 = 一把也不发，该轮失败 `poll_secret_host_blocked`，
    原文进 `status.lastError`）。判据与目标必须由不同的人声明 —— 源里写大没有用，交集已经封顶。
    poll 源引用凭据（`config.secretRef` 或 `config.secret`）同属 admin 特权：非 admin → 403
    `credential_reference_requires_admin`（两种写法都会带凭据出网；只改 metadata 或解除引用不受限）。
    **升级注意**：迁移把存量凭据的 `allowed_hosts` 回填成 `[]`（fail closed），所以存量
    「poll + secretRef」的源下一轮会失败、不会外发凭据；admin 用
    `PUT …/secrets/{name}` 带上 `allowedHosts` 显式声明后才恢复。用 `config.secret` 一次
    建源那一路只落值：**新建**的凭据同样从不放行，要出网先由 admin 声明 `allowedHosts`
    （轮换既有凭据则保留原集合）。删凭据同属 admin 操作：`DELETE …/secrets/{name}` 非 admin →
    403 `credential_delete_requires_admin`。审计在 `created` / `rotated` 之外新增
    `allowed_hosts_changed`（PUT 显式给出 `allowedHosts` 且集合真的变了才另记一条），
    让「改安全判据」与「只轮换值」可区分。
  - IP 分类器改成反向判断（只有全局单播公网才放行），并取出 NAT64 / 6to4 / Teredo 里嵌的 IPv4
    递归判一次；补齐 `0.0.0.0/8`、`198.18.0.0/15`、`192.0.0.0/24`、`240.0.0.0/4`、
    `255.255.255.255` 等段。
  - `POST …/sources/{name}/poll` 的 502 只回分类码（`poll_dns_blocked` / `poll_connect_failed` / …），
    错误原文不再回给调用方（以前等于一个内网端口/协议探测器）。
  - 重定向必须同主机**且同 scheme**（http 目标跟到 https 会绕过解析预检）；响应读到一半断开归
    `poll_failed`，`poll_body_too_large` 只表示真超 4 MiB。

- **任务重跑继承原 trace**（#880）：`POST …/tasks/{id}/rerun` 建的新任务改用原任务的 `traceUID`，
  一条 issue 的多轮尝试落在同一条 trace 里（此前每轮新开一条，历史散在 N 条 trace 里要手工回溯）。
  新增任务 `status.attemptIndex`（这条重跑链上的第几轮，1-based：原始任务 = 1；同一任务被重跑两次
  时分叉并列，不保证唯一）与 `GET …/traces/{id}` 的 `relatedTraces`（沿 `rerunOf` 反查旧数据里散开的
  trace；历史行不迁移）。控制台同步可见：链路图把同一能力的多次尝试**各画一个节点**（不再折叠成
  「最坏相位」——最后一次成功也显示失败），任务行标「第 N 次尝试」与重跑来源，旧数据散开的 trace
  在 trace 页的「相关链路」里列出入口。
  原任务行仍然一个字段都不改，事件流仍然只有源事件。
- **安全：自助注册默认关闭**（#574）。新增 `ANOTIFY_REGISTRATION`：
  - `first-user-only`（**默认**）：只有空库的首个注册者可以建号（成为管理员），之后三条注册入口
    （Passkey `register/options` + `register`、密码注册）一律 `403 registration_closed`；
  - `open`：旧的「谁都能注册」行为，启动时打一条 WARN（公网部署不要用）。
    显式配 `invite` 会拒绝启动——邀请表随第 2 步落地。
  - **升级注意**：这是行为变更。已有用户的部署升级后注册会立刻关闭；要保留旧习惯请设
    `ANOTIFY_REGISTRATION=open`。启动日志新增 `server.registration.configured`（含 `policy` /
    `users_existing` / `accepting_registration`），`open` 额外打 `server.registration.open` WARN。
- 新增匿名只读 `GET /v1/auth/registration` → `{"registration":"open"|"closed"}`（空库 + `first-user-only`
  折算为 `open`），供登录页判断是否展示注册入口；限流 120/min/IP。
- **安全：重新生成恢复码要求「刚刚验过身份」**（#598⑤）。有密码的账户要再输一次当前密码
  （argon2 复核，IP + 用户双维限速 10/min），没密码的账户要用一次 Passkey 断言换 5 分钟一次性凭证
  （`POST /v1/auth/stepup/passkey/options` + `/stepup/passkey`）。**已有任一因子（密码或 Passkey）的
  账户**，只凭会话 Cookie 换不到复核材料，`403`；复核失败/成功都进审计日志。
  `POST /v1/auth/recovery/regenerate` 的请求体因此新增 `currentPassword` / `stepUpToken`
  （契约见 `api/auth.yaml`）。零因子账户的处理见下面的「零因子账户（#890）」。
  - **改登录因子本身也要复核**：首次设密码（`POST /v1/auth/password`）、补建 Passkey
    （`/v1/auth/passkeys/register*`）与**批准新设备**（`POST /v1/passkey-enroll/sessions/{id}/approve`）
    同样要求一个已有因子——有密码给密码，没密码给 Passkey 断言换的 `stepUpToken`，否则 `403`。
    少了这一环，被偷的会话 Cookie 可以先造一把自己的密码/Passkey，退出后再用它登录成新会话，
    复核的「凭据早于会话」判据就被绕开了（#886 review：approve 曾是同一能力的旁路）。
  - 复核材料必须**严格早于**本次会话：本次登录后新设的密码、新登记的 Passkey 都会被拒
    （`403`，提示重新登录）。两列都是秒精度，相等时只有「注册把账户、凭据、会话写进同一秒」
    这种放行（否则新用户第一次重签就被自己的注册拦下）。
  - **零因子账户（#890）**：既没有密码、也没有 Passkey 的账户（只能用恢复码登录的那种；正常
    注册不会产出这种状态）没有可复核的因子，第一个凭据只能「自举」——仅凭会话 Cookie。
    因此自举会把**账号**标记成 `users.bootstrap_only`（迁移 34）：此后它的密码/Passkey 断言都
    不再算复核材料，也就过不了重签。少了这个标记，「自举 → 退出 → 用新凭据登录成新会话」
    会让自举出来的凭据变成「会话之前的凭据」，仅凭会话无法区分机主与拿到 Cookie 的人。
  - **标记的副作用范围（有意的 fail-closed）**：置位后三跳一律 `403` —— 重签恢复码、补建 Passkey
    （`POST /v1/auth/passkeys/register`）、批准新设备（`POST /v1/passkey-enroll/sessions/{id}/approve`）。
    后两条不再给这个账号留「经会话 Cookie 再加一枚凭据」的自助路径：若放行，拿到 Cookie 的人就能
    永久加一枚自己的凭据（就是 #598⑤ 堵的那个面）。代价是这类账号补不了 Passkey、也删不掉最后
    一个密码（`DELETE /v1/auth/password` 回 `409`），只能先用密码登录；改密码不受影响。
    `GET /v1/auth/password` 新增 `bootstrapOnly`，安全页据此显示第三态提示（重签不可用 +
    由谁清标记），不再建议「先设置密码再重签」——那条建议会把零因子账号带进永久不可重签的状态。
  - **升级注意（零因子账户）**：产品内没有自助清标记的入口，标记与库同源（不需要重启），清与置都
    是运维动作。对服务的 SQLite 库（`ANOTIFY_DB`，缺省 `./anotify.db`）：
    - 清标记（恢复重签/补建 Passkey 的能力）：`UPDATE users SET bootstrap_only = 0 WHERE id = '<user id>';`
      —— 清之前先走带外渠道确认是机主本人；
    - 置标记（**升级前就已经自举过的存量账号**，见下一条）：`UPDATE users SET bootstrap_only = 1 WHERE id = '<user id>';`
  - **升级注意（存量账号不自动补标记）**：迁移 34 只给新列默认 `0`，本次修复只能拦住升级之后的
    自举。升级前就已经「无密码无 Passkey → 仅凭会话设了密码」的账号（正是 #890 描述的那批）
    仍能过重签，需用上一条的 SQL 手动置位；不置位等于旧行为照旧存在。
  - **升级注意（行为变更）**：没有密码但有 Passkey 的账户，第一次设密码/再加 Passkey/批准新
    设备时会要求先做一次 Passkey 复核（安全页已经内置该流程）。
- CLI 设备名按**字节**截断（服务端判据是 `len(deviceName) > 64`）：多字节主机名 / `$USER`
  不会因为「≤64 字符但 >64 字节」在 `agent-login.sh` 建会话时 400（#598⑥）。
- 新设备授权页的「本次短码」不再永远是空标签（#598⑧）：敲门响应、匿名 lookup 与旧设备侧的
  watch 都带同一个短码，两边对一遍再批准；拿不到码（迁移前的老会话）时整行隐藏。完成态
  隐藏「旧设备批准后才会创建凭证」的脚注（#598⑨）。**副作用**：短码对匿名 lookup 可见，
  从「只存在于旧设备屏幕」变成「知道 sessionId 就能读到」（增量有限：授权链接本来就有
  sessionId，敲门仍需 nonce 或这串短码）——`api/auth.yaml` 已写明（#886 review #5）。
- API Key 名称在服务端必填（#598②）：`POST /v1/keys` 对空/全空白名称回 `400`，并 `TrimSpace`
  后落库；以前只有 `keys.html` 拦，脚本/CLI 仍能造出一串无法区分的「未命名 Key」。
- Passkey 注册两跳（`register/options`、`register`）补 IP 限流 10/min/IP（#574：此前只有密码注册有限流）。
- 注册闸门在 store 的注册事务内判定（`BEGIN IMMEDIATE` 里数 `users`，与 INSERT 同事务），
  所以并发首注册仍然恰好一个账号成功。

### 节点（anode）

- 任务环境的 `PATH` 改为「**跟着服务用户的登录 shell 走，但只抓一次**」：安装脚本用
  `env -i HOME=<服务用户> "$SHELL" -lc` 抓一次，写进 `install.json`（与 anode.yaml 同目录），
  重跑一律复用记录 → 换终端/换 ssh 会话重跑仍然是同一份 unit（`重跑=升级` 不被打断）。
  新增 `--refresh-path`（重抓）/ `--no-capture-path`（退回老的固定集合）。
  修复：mise / nvm / asdf 装的 node 在任务里不可见，`pi` 这类 `#!/usr/bin/env node` 的 CLI
  会以 `env: 'node': No such file or directory` 失败（还被能力脚本误报成"没登录"）。
- 新增 `anode path show|add`：`show [--raw]` 看任务 PATH 基线（`--raw` 给脚本用），
  `add DIR...` 往记录里追加目录并只重写 unit 的 `Environment=PATH=` 行 —— 存量节点补工具链
  目录不再需要 `--uninstall` 重装（升级窗口不掉线）。守卫：unit 的 PATH 与记录不一致
  （手改过）就拒绝。
- `anode install` 的 unit 守卫放行"同一套安装只改 PATH"（`--refresh-path` / `anode path add`），
  身份/落点（`User=`/`HOME=`/`ExecStart`）改动仍然拒绝；老版本固定集合的 unit 可一次性迁移。

## v0.2.0 — 2026-11-03

UI v2、动效/加载态、字体自托管与时区修复的合并发布节点。

### UI

- 双主题（dark / light / auto）与可折叠侧栏（264px / 76px），主题与折叠状态持久化。
- 统一 token / 组件层：`.card`、`.btn`、`.stat`、`.list-row`、`.page-title`、`.tab` 等；亮色主题全站可读。
- 首页工作台改为「KPI + 热力图 + 事件流」：事件流升为主列表，KPI 改为事件口径。
- 全站 20 页面逐页迁移；docs 文档页重排（标题层级、目录、代码块、窄屏 TOC）。
- 品牌恢复旧版字标：`An` 方块 + Sacramento 手写体，不再裁切 `f/y` 下伸部。

### 动效与加载态

- 基础动效词汇：`--dur-fast/mid/toast/drawer/modal-out`、`--ease/--ease-out`；全部遵守 `prefers-reduced-motion`。
- 按压反馈、toast 入/退场、弹层入场与 140ms 退场、移动抽屉 240ms + 遮罩、主题翻转旧色遮罩、KPI 数值更新、列表 stagger、skeleton 合成层 shimmer。
- 七页加载态与错误态：events、admin、security、node、source、playbook、trace；骨架高度对齐内容，`aria-busy` 与数据/错误在同一同步块落地。
- CLS：node 0.285→0、source 0.133→0、playbook 0.178→0.0007、index 0.0038→0.0002；admin/security 错误态不再永久闪骨架或吞成空态。
- 跨文档 View Transitions：opt-in 内联进 layout `<head>`，200ms 根快照淡入；reduced-motion 下退回硬切。

### 可访问性

- 移动抽屉：`role="dialog"`、`aria-modal`、Tab/Shift+Tab 焦点陷阱、Esc 关闭、焦点回到菜单按钮；桌面侧栏不挂 dialog 角色。
- 统一弹层 `openModal/closeModal`，关闭先淡出再 `hidden`，重开清除退场态。
- 亮色执行状态色对比度抬到 ≥4.5:1（running/abandoned/lease_expired 实测 4.83–4.87）。
- 焦点环、toast 无障碍镜像、`lang` 提示条首帧即终态。

### 字体与私有化部署

- Inter（300–700）、Fraunces（340–420 + italic 400）、JetBrains Mono（400–500）自托管 woff2（latin / latin-ext）；删除 Google Fonts CDN。
- 首页首屏只拉 Inter（约 46.9 KiB），断网/私有化部署字体照常生效。

### 数据与 mock

- mock 对齐真后端：`POST /v1/auth/recovery/regenerate → { ok, recoveryCodes }`；种子 Key 均带 `enabled`；revoke 置 `enabled:false` 并返回 `{ ok: true }`。
- mock task id 改为确定性 `tsk_mock_N`：首页 → 任务详情跨刷新不再 404。
- `/v1/stats` 的「今日」与热力图日桶改用服务端本地时区；`/v1/admin/stats` 同步。
- Docker runtime 安装 `tzdata`，compose / `.env.compose.example` 支持 `TZ`（默认 `Etc/UTC`，例 `Asia/Shanghai`）；openapi 口径同步。

### 工程守卫

- `check-classes` 扩展扫描 `web/partials.js` 与页面内联脚本的 `class:` 字面量：625 HTML + 154 JS = 779 类；新增 `--self-test`（11/11）。
- 新增 `p2_guards` e2e（30 断言）：0 外部字体请求、`document.fonts.check`、抽屉 a11y、reduce token 归零、VT opt-in 与 `pagereveal`。
- 全量 e2e：**1866 断言 / 0 失败**；`go test ./...` 15 包全绿。

### 升级提示

- 默认镜像时区为 `Etc/UTC`；需要本地「今日」统计时在 compose `.env` 设置 `TZ`（如 `Asia/Shanghai`）并重启。
- 字体已随二进制/静态资源发布，不再需要访问外部字体 CDN。
- 旧深链 `index?msg=` 仍可用；VT 已启用，脚本跳转竞态由内联 opt-in 规避。

### 已知取舍

- stats 使用「服务端时区」；多时区用户需未来增加用户级时区。
- DST 切换日附近热力图日桶可能有 ±1h 边界偏差（代码注释已说明）。
- `check-classes` 尚未覆盖 `className =` / `setAttribute("class")` / `classList.*` 的完整字面量；`class:` 字面量已覆盖。
