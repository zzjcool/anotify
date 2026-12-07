# Anotify · 开发指南

> 新 Agent / 贡献者上手必读。本文档把架构决策、开发流程、测试方法、踩过的坑全部固化，确保任何人（或 AI Agent）接手都能快速进入开发状态。

## 0.5 v4 的形状（先读这一节，否则会拿 v3 的心智读代码）

v4 把「中枢」和「节点」做成**两个独立产品**；v3 的 `cmd/agent`（已删除）、`internal/broker`、
中央执行域（`internal/executor` / `internal/ws` 的 NodeHandler，均已删除）不保留兼容层。

| 进程 | 入口 | 职责 |
| --- | --- | --- |
| 中枢 `anotify` | `cmd/server` | HTTP/WS 资源面 + 派发；**不执行任何能力** |
| 节点 `anode` | `cmd/anode` | `serve`（连中枢、跑能力）/ `install`（落盘）/ `emit`（出口） |
| 播种 `devseed` | `cmd/devseed` | 开发/测试辅助：真实资源 + 真实事件链（见 `make dev-demo`） |

四条必须记住的：

- **四个资源对象**：`Namespace` / `Capability` / `Source` / `Node`。权威语义在代码
  （`internal/store` 的 spec 结构体、`internal/sourcespec`）与 `api/` 五份 spec；不再有单独的设计文档。
- **中枢不持有「怎么执行」**：`internal/*` 与 `cmd/server` 不得 import `os/exec`
  （`make contract` 的 A5 机检），执行只发生在节点（`cmd/anode/internal/runner`）。
- **产出只有一个通道：emit**：能力脚本调 `anode emit --to <name> --data <json>`；
  节点注入 `ANOTIFY_EMIT_ENDPOINT` / `ANOTIFY_TASK_TOKEN`（v3 的 `ANOTIFY_EMIT_SOCK`
  与 `result.out` 已退役，无兼容层）。0 次 emit = 到此为止（合法）；路由只看出口，不看 status。
- **版本必须同源**：中枢的 `internal/version.String()`（`<version>+<commit>`）就是节点的
  升级目标版本，`anode` 的 `main.version` 由 Makefile 注入**同一个串**（`VERSION_LABEL`）；
  两处不等 → 「已是最新」永远判不出来，节点会被反复升级。

CLI 手册：`docs/anode-cli.md`（被 `make check-anode-skill` 机检）。
v3 的 `skill.md` / `--skill` / `anotify-agent <sub>` 命令全部退役。

## 1. 项目是什么

Anotify 是「Agent 完成即通知」平台：Agent 任务结束后通过事件 Hook 上报，中枢按你定义的链路在节点上执行后续能力（分析、留证、告警脚本……），全过程在控制台可查（事件 → 任务链 → 日志）。Passkey 无密码登录（可选密码登录作为第二套模型），单 Go 二进制 + SQLite，易自托管。

> **推送域已整体退役**（决策 V4-D7，`docs/contracts/v4/CONTRACT.md`）：中枢不再向手机推送，
> `internal/push`、`devices` 表、`/v1/devices*`、`/v1/vapid-public-key`、`ANOTIFY_VAPID_*`、
> `notify:receive` / `devices:read` 两个 scope 与 `receivers` 页都已删除。不要把这条产品线当成
> 「暂时隐藏」再加回来；"设备"只剩**设备授权**（CLI 登录 / Passkey 补建）这一义。

完整设计见 `docs/contracts/CONTRACT.md`，文档入口见 `docs/README.md`，产品定位见 `README.md`。

## 2. 技术栈与关键决策

| 层 | 选型 | 决策理由 |
| --- | --- | --- |
| 后端 | **Go 单二进制** + `go:embed` 内嵌前端 | 自托管首要价值是「单文件分发」，不引入运行时依赖 |
| 存储 | **SQLite**（纯 Go `modernc.org/sqlite`，无 CGO） | 单库自托管；v4 的派发/结果由 store + lease + resultspool 表达（v3 的 Broker 抽象已退役） |
| 认证 | **Passkey (WebAuthn)** + 密码登录（可选） + API Key (argon2id) | Passkey 为主路径；密码是第二套模型（可移除）；Key 仅存哈希带 scope |
| 前端 | **纯静态 HTML + Tailwind CDN + tokens.css** | 无构建框架；用指纹脚本实现 content-hash（不引入 Vite 等重型链） |
| 测试 | Go 单测 + Node E2E（Playwright 虚拟认证器） | Passkey 全流程无头自动化；除 iOS 真机外全自动 |

### 核心架构（v4：中枢 / 节点两个产品）

```
外部系统 ─HTTP/WS─▶ 中枢 anotify（cmd/server）─▶ SQLite（namespace/capability/source/node/event/task/lease）
                         │
                         └─ 派发（lease + resultspool）──WS──▶ 节点 anode（cmd/anode）──▶ 执行能力脚本

能力脚本出口：anode emit（ANOTIFY_EMIT_ENDPOINT + ANOTIFY_TASK_TOKEN）→ 中枢生成下游任务
```

**中枢不执行，节点才是执行面**：中枢侧任何包不得 `os/exec`（`make contract` A5 机检），
执行器只在 `cmd/anode/internal/runner`；节点用同一条 WS 长连接上报 hello/心跳/结果，
中枢通过下行帧反向发起动作：`config.changed`（配置）/ `task.dispatch` + `lease.grant`（派发与授权）/
`task.cancel`（取消）/ `upgrade`（升级）/ `logs_request`（历史日志）/ `capability.deploy`（人工部署）；
帧方向表是 `internal/protocol/codec.go` 的 `upstreamFrames` / `downstreamFrames`。v3 的 `internal/broker`
（SQLite 队列 + WS/Push 两个消费者）与 NodeHandler 已删除，不保留兼容层。

### 派发规则（任务 → 节点 ⟺ 六条件全满足）

「投递」在 v4 有两段，别混：**事件 → 任务**是 `route.Router` 的纯投影（边来自能力 `spec.next`
与源 `spec.targets`，任务在**建行那一刻**钉住 name/version/digest/params；剪枝不算错误，回执
`taskId:null` + `pruned` 并留一条 `source='route'` 事件）。**任务 → 节点**才是下面这些条件。

判定只有一处：`store.nodeIneligibilityReason`（`internal/store/node.go:1533`），按「最具体的事实优先」
短路，最终汇总成能力的 `NodesAvailable` condition：

1. 节点在线（`nodes.status = online`）→ 否则 `NodeOffline`
2. 命名空间 ∈ 节点申报 ∩ 中枢授权（任一侧为 `*` 即全过）→ 否则 `NamespaceUnauthorized`
3. 机器级配置已 apply（`applied_revision == revision`）→ 否则 `ConfigPending`
4. 该 digest 的部署事实为 `applied`（`pending` 不算持有：派过去只会换来一次注定失败的执行）→ 否则 `NotDeployed`
5. 能力 `requires.commands` 都在节点探测结果里 `found` → 否则 `CommandMissing`
6. `requires.values` 的每个 vars 名字至少在 local / node / namespace 某一层有值（只匹配名字，值不下发）→ 否则 `ValueMissing`

汇总（`store.NodeAvailabilityReason`，`internal/store/node.go:1602`）只取**在线节点**里最具体的那个原因；
全部节点都离线才报 `NodeOffline`——它只对单台节点最具体，混进跨节点汇总会把「1 台离线 + 1 台在线待应用」
说成「没有在线节点」，把用户引去查网络（#569 审计 u3-infra / u2-automation）。

过了这六条还要过两道**派发闸**（不满足就不发帧，任务留 pending）：

- **真实空闲槽**：`node_instances` 里 `alive = 1 AND busy_task IS NULL` 的实例数 > 0（`FreeSlotsByNode`，`internal/store/node.go:757`）；
- **单一候选窗口**：同一任务同一时刻只有一个 30s 的 assignment（`AssignmentWindowSec`，`ProposeTaskAssignment`），未到期不换节点。

派不出去**不会自动放弃**：pending 留在库里当事故证据，用 `GET /v1/orphans` 看病因
（`no_capability` / `no_online_node`），要清场就 `POST /v1/namespaces/{ns}/tasks/{id}/abandon` 显式处置。

### 登录模型（两套并存）

登录是**两种可选方式**，不是二选一的产品分支：

- **Passkey（主路径）**：可发现凭据（resident key）支持免用户名登录。
- **密码（可选）**：两种设置时机——注册时直接选「用户名 + 密码」，或登录后在
  「安全与登录」页设置。只存 argon2id PHC 哈希
  （`users.password_hash`，迁移 8），明文不进库、不进日志；登录接口对
  username / password 双维度限速 10/min。
- **注册也有两条路**：Passkey ceremony（`/v1/auth/register[/options]`）或
  `POST /v1/auth/password/login/register`（用户名 + 密码，IP 10/min）。密码路径在
  **同一个事务**里写用户行、默认命名空间（首个注册才建）、内置能力与密码哈希（失败不留半成品），
  成功后同样一次性展示 8 个恢复码。首用户自动 admin 的判定仍由
  `store.RegisterUser*` 在事务内完成（`RoleAuto`），两条路语义一致。
- **不变量：每个账号至少保留一种登录方式**（≥1 Passkey 或已设置密码）。
  - 删除最后一个 Passkey：已设置密码才允许，否则 409。
  - 移除密码：有 ≥1 Passkey 才允许，否则 409。
- 端点：`POST /v1/auth/password/login`（匿名）与 `GET|POST|DELETE /v1/auth/password`
  （需会话；首次设置忽略 `currentPassword`，修改 / 移除必须校验当前密码）。
- 两套模型共用同一会话层（`sessions` 表 + httpOnly Cookie）；改密码**不吊销**已有会话
  （当前契约，改密码 ≠ 踢其它设备下线）。

## 3. 环境准备

```bash
# Go（自动补 go1.25 工具链）
export GOPROXY=direct GOSUMDB=sum.golang.org GOTOOLCHAIN=auto

# 依赖（前端测试用）
npm install  # playwright-core + web-push

# Docker（可选，构建镜像用）
docker info  # 确认 daemon 在跑
```

## 4. 开发流程

### 前端站点生成（sitegen · 构建期）

前端已框架化为「构建期 Go template 静态站点生成」（借鉴 rssyes 布局/i18n 与 Hugo 思想），**产物仍是纯静态 + embed + 指纹**，未引入任何运行时模板引擎。

- **唯一的页面源**：`web-src/`（人工只编辑这里）
  - `layouts/base.html`：公共外壳（`<head>` 图标/字体/css + `#page-main` 骨架 + partials.js/i18n.js 引入）
  - `layouts/login.html`：login 独立布局（无 sidebar）
  - `pages/*.html`：每页 `{{define "content"}}` / `{{define "title"}}` / 可选 `style`/`script`/`fonts-extra`。首行 `<!-- layout: login -->` 指定非默认布局
  - `locales/{zh-CN,en}.yaml`：i18n 翻译（嵌套 YAML，扁平化为 `page.key`）
- **生成产物（勿手改，已 gitignore）**：`web/*.html`（zh 根路径）、`web/en/*.html`、`web/i18n.{lang}.js`
- **静态资源（保持跟踪）**：`web/ui.css` `tokens.css` `tailwind.css` `partials.js` `fonts/` `assets/` `manifest.webmanifest`

### Tailwind（构建期 CSS，不用 Play CDN）

线上和 embed 的页面（`web-src/layouts/`）引用 `/tailwind.css`，即提交在仓库里的 `web/tailwind.css`。**不要**在这些页面加载 `cdn.tailwindcss.com`：Play CDN 会在控制台打出 “should not be used in production”。

改了 `web-src/` 或 `web/partials.js` 里的 Tailwind 工具类之后：

```bash
npm install          # 首次需要 devDependency tailwindcss
npm run tailwind     # 或 node scripts/build-tailwind.mjs，重写 web/tailwind.css
```

`make fe` / `make ci` **不**安装 npm 依赖、也不跑 Tailwind CLI。它们只跑 `scripts/check-tailwind-css.mjs`：源码里的工具类必须已经出现在提交的 `web/tailwind.css` 里。

```bash
make sitegen  # go run ./cmd/sitegen -src web-src -out web -langs zh-CN,en
make fe       # sitegen + hash（指纹化到 internal/server/dist）
```

**改页面/i18n 后**：编辑 `web-src/`，跑 `make build`（自动 sitegen+hash+go build）。

**i18n 两类文案**：

- HTML 静态文本 → 构建期 `{{t "page.key"}}`（在 pages/layouts 里用，locales 填值）
- JS 字符串 → 运行时 `Anotify.t('key', '默认中文')`（locales 生成 `i18n.{lang}.js`，partials.js 导航/页脚已接入）

### 本地开发

```bash
make mock   # 纯前端预览（mock 数据，不连后端），:7788
make dev    # sitegen 生成 web/*.html → 起 server + tunnel + devseed（anode 二进制也会编好）
make build  # 产出两个产品二进制：anotify（sitegen + 指纹 + embed）与 anode（节点）
```

#### 只想看前端？`make mock`

调 UI 时不需要把整条后端链路拉起来（server + tunnel + devseed + WS worker）。
任何一步出问题，看到的都是"页面空着"，很难判断是前端坏了还是后端没起来。

```
make mock                  # 本地 + trycloudflare 公网地址，→ :7788
make mock-local            # 只本机，不起隧道
make mock MOCK_PORT=7789   # 换端口
make mock MOCK_BIND=0.0.0.0  # 同时暴露到局域网（手机/同 WiFi 的人能开）
```

和 `make dev` 一样默认带 **trycloudflare 隧道**，所以可以直接把这个地址发给别人看
（不需要数据库、后端、节点，对方打开就能点）。

#### 内网地址为什么默认不可用（`MOCK_BIND`）

mock 服务器默认**只绑 `127.0.0.1`**，不暴露到局域网。这是刻意的：

> `cmd/fe-preview` 的 `-addr` 默认值就是 `localhost:7788`，而 `-port`
> 只替换端口的数字部分、**保留 host**。所以光传 `-port` 得到的监听地址
> 还是 `127.0.0.1:7788`。这时局域网主机收到的 SYN 会被内核**直接 RST
> （Connection refused）**，数据包根本没进 ufw 的 INPUT 链——
> **防火墙怎么配都不会生效**。
>
> 所以脚本显式传 `-addr "$MOCK_BIND:$MOCK_PORT"`，把「host」和「port」
> 当成同一件事处理。

要给同一 WiFi 的手机或同事看：

```bash
make mock MOCK_BIND=0.0.0.0 MOCK_PORT=7788
# 如果提示「被 ufw 拦着」，放行一次即可（一直有效）：
#   sudo ufw allow 7788/tcp
```

脚本会自己分辨三种状态，不会误导人：

| 输出 | 含义 | 怎么办 |
|---|---|---|
| `✖ 不可用（当前只绑 127.0.0.1）` | 没绑 0.0.0.0，内核回 RST | 加 `MOCK_BIND=0.0.0.0` |
| `⚠️ 被 ufw 拦着（连上去要等超时）` | 绑对了但 ufw 默认 DROP 且未放行端口 | `sudo ufw allow <端口>/tcp` |
| `（手机连同一 WiFi 可用）` | 已绑非回环 + ufw 已放行或未启用 | 直接用 |

对比 `make dev`：`dev.sh` 用的是 `ANOTIFY_ADDR=:8080`（空 host = 全部接口），
所以它天然对内网可见；mock 的 `fe-preview` 默认不是，两边不要混为一谈。

`make fe-preview` 是 `make mock` 的同义词（旧写法仍可用）。

隧道域名每次启动都会变；拿到域名后脚本会真探测一次可达性再宣布可用。
quick tunnel 的新域名要下发到边缘节点，实测 60~90 秒才稳定，所以探测窗口
给到约 120 秒（先静等 15 秒再开始探）。如果本机始终探不通但隧道已注册成功，
脚本仍然把地址打印出来——那种情况通常只是本机代理拦了 `*.trycloudflare.com`，
换手机或换网络就能访问。

它只做一件事：起一个静态服务器托管 `web/`，并给每个 HTML 注入 `web/mock.js`。
于是**所有 `/v1/*` 请求都在浏览器里被拦下**，由 mock 直接应答，一个请求都不会
真正发出。页面底部有个黄色提示条，避免误以为是真数据。

- 数据是内存里的可变状态：新建源、立即运行、删边都会真的改变它，能点着试完整流程
- 刷新页面回到初始状态
- 任意接口加 `?mockFail=1` 可以看错误态长什么样
- `window.MockApi.state` 可以在控制台里改数据
- 换端口：`make mock MOCK_PORT=7789`

**为什么 mock 在浏览器侧而不是 Go 侧假装后端**：Go 侧等于维护第二套后端，
会跟真后端漂移，看到的"效果"就不可信；而且 mock 里要做状态（新建/触发/任务
跑完），Go 侧等于重写一遍。浏览器侧改一行就生效，不用重新编译。

`web/mock.js` **不会**进 `internal/server/dist/`（指纹脚本只处理
`FINGERPRINT_EXT` 里列出的扩展名），所以生产二进制里没有它。

#### 免 passkey 登录（换域名时很省事）

`make dev` 会顺手播种一个开发账号，并在 `web/__dev_login.html` 生成一个
**自动登录页**：

```
▶ 播种开发账号 demo…
  ✅ 自动登录页：http://localhost:8080/__dev_login.html
     公网版本：https://dev.openaaas.org/__dev_login.html
```

打开它 → 写入会话 cookie → 跳工作台。为什么需要这个：**WebAuthn 的 RP_ID
必须与访问域名严格一致**，换成 trycloudflare 随机域名 / 局域网 IP / 手机访问时
就注册不了 passkey，否则每次都要手工造会话、手工往浏览器粘 cookie。

#### 示例数据（默认造，`NO_DEMO_DATA=1` 起空实例）

`make dev` 默认把一份示例数据摆好，打开就能看到完整效果：

```
▶ 造示例数据（能力图 + 节点 + 事件链）…
     节点已上线（3 个能力，真实 WS 握手）
     已投递 7 条事件，等待任务链执行…
     节点执行了 4 个任务，链路已全部跑完，断开
```

**它不是往库里插假状态**。`devseed -demo` 做的是真事：

1. 建能力图（`analyze-pr` / `apply-fix` / `deploy-preview` + 8 条边）
2. 注册一个节点并**用真实 WS 握手上线**
3. 通过 `POST /v1/events` 投 7 条事件（等同于外部系统发 webhook）
4. 节点接单、`ack`、回报 `result`，链路自己长出来

所以界面上的事件流、任务链、`out` 三态都是**真跑出来的**：

```
github -opened------> analyze-pr ─needs-fix─> apply-fix ─ok─> deploy-preview
cron   -nightly----->               └─approved──────────────────────┘
http   -webhook-----> deploy-preview
manual -manual.run--> deploy-preview
```

`analyze-pr` 按 `payload.changedLines` 分叉（>200 走 `needs-fix`），
所以同一个图能演「小改直接过」和「大改要返工」两种走向。

起一个**完全空**的实例：

```bash
NO_DEMO_DATA=1 make dev      # 只有账号和内置起点能力，0 事件 0 边 0 任务
```

| 变量 | 作用 |
|---|---|
| `NO_DEMO_DATA=1` | 不造示例数据（要自己从零配图时用） |
| `ANOTIFY_DEMO_SEC=60` | 示例节点保持在线的秒数上限（默认 30；跑完会提前退出） |

> 实现细节：`-demo` 必须**在 server 起来之后**跑（它要 POST 事件、还要 WS
> 上线节点）。`dev.sh` 第 5 步只造账号和登录页，示例数据在第 8 步。
> 同名节点会被复用并轮换 token，重复跑不会攒出一堆离线死节点。

#### tunnel 模式

`make dev` 默认起 **quick tunnel**（trycloudflare 随机域名），零配置，
**不会碰你已登录的命名 tunnel**：

```
▶ 启动 quick tunnel（trycloudflare 随机域名 → localhost:8080）…
  ✅ tunnel 就绪（https://<随机>.trycloudflare.com）
```

| 变量 | 行为 |
|---|---|
| （默认） | quick tunnel，随机域名每次变；域名从 cloudflared 日志解析 |
| `ANOTIFY_TUNNEL=named` | 用命名 tunnel（固定域名）；需事先 `cloudflared login` + `tunnel create` + 配 DNS。名字由 `ANOTIFY_TUNNEL_NAME`（默认 `anotify`）指定 |
| `NO_TUNNEL=1` | 只起本地，不起 tunnel |

quick tunnel 的域名**要等 Cloudflare 边缘传播**（实测几秒到几十秒），
所以 `make dev` 会在 server 起来之后才探测可达性，并打印**已验证可用**的地址：

```
▶ 检查公网可达性…
  ✅ 公网可达：https://<随机>.trycloudflare.com
     免 passkey 登录：https://<随机>.trycloudflare.com/__dev_login.html
     （此地址随进程退出失效，下次启动会变）
```

探测失败会明确说「tunnel 进程注册成功但域名不可达」，而不是给一个打不开的链接。

#### 三种访问地址

`make dev` 最后会打印一份地址汇总，三条路各有用途：

| 地址 | 用途 | 说明 |
|---|---|---|
| `http://localhost:8080` | 本机 | cookie 在这里最稳定 |
| `http://<内网IP>:8080` | 手机 / 同网段机器 | 同一 WiFi 下直接打开 |
| `https://<随机>.trycloudflare.com` | 外网 / 分享 | 每次启动都变，退出即失效 |

内网地址那块长这样：

```
▶ 内网访问（手机/同网段机器，同一 WiFi 下直接打开）：
   http://192.168.8.204:8080
   免 passkey 登录：http://192.168.8.204:8080/__dev_login.html
```

内网 IP 取的是**默认路由的出口 IP**（`ip route get 1.1.1.1`），不是
`hostname -I | awk '{print $1}'`——后者在有 docker0 / `br-*` 网桥的机器上
经常先返回 `172.17.0.1`，那个地址手机根本连不上。探测到非私有网段
（10/8、192.168/16、172.16/12）会直接丢弃，不拿出来误导人。

**如果内网地址打不开，先看是不是防火墙。** `dev.sh` 会检测 ufw 并直接说出来：

```
▶ 内网地址被 ufw 拦住了
   这台机器开了 ufw（默认策略 DROP），但没有放行 8080 端口。
   本机 curl 能通只是走了回环，手机/别的机器连不上，符合预期。

   放行（需要 sudo，执行一次即可，一直有效）：
     sudo ufw allow 8080/tcp
```

这点很容易误判：**本机 `curl http://<内网IP>:8080` 恒通**，因为回环流量不过
INPUT 链，ufw 的 `DEFAULT_INPUT_POLICY=DROP` 拦不到它。所以那个测试方法
没有诊断价值——只能用另一台设备试，或者直接看 ufw 规则。

> 手机访问时同样绕不开 WebAuthn 的 RP_ID 限制（默认绑 `localhost`），
> 所以走自动登录页那条路。要让手机用 passkey，把 `ANOTIFY_RP_ID`
> 设成内网 IP、`ANOTIFY_RP_ORIGIN` 设成 `http://<内网IP>:8080` 再启动。

> 排查提示：如果 `getent hosts <任意域名>` 返回 `198.18.x.x`，那是 clash
> 之类 **fake-ip 模式**的正常表现，不代表被劫持——域名仍然能通。
> 所以脚本只认真实 HTTP 请求，不看 DNS 结果。

可选环境变量：

| 变量 | 作用 |
|---|---|
| `NO_AUTOLOGIN=1` | 不播种开发账号、不生成登录页（只用 passkey） |
| `ANOTIFY_DEV_USER=alice` | 开发账号用户名（默认 `demo`） |
| `NO_TUNNEL=1` | 只起 server，不起 cloudflared |

两点注意：

- 页面里**内嵌着有效会话**，所以 `dev.sh` 退出时会删掉它；文件权限 0600，
  且 `web/*.html` 已被 `.gitignore` 覆盖，不会入库
- 它写的是普通 cookie（JS 无法设 `HttpOnly`），比正常登录的会话更容易被页面
  脚本读到。**仅限开发**，别把这个机制带到生产

### 指纹脚本（content-hash + CDN 缓存）

`scripts/hash.mjs` 在构建期把 `web/` → `internal/server/dist/`：

- JS/CSS/字体/图片加内容哈希（`app.a1b2c3.js`）→ CDN 可 immutable 长缓存
- HTML 引用改写为哈希文件名
- `manifest.webmanifest` 不指纹（路径必须固定）
- **CSS 内 url() 引用也会改写**（fonts.css 引用的 .woff2）
- 生成 `manifest.json`（原始名 → 哈希名映射）

缓存分级（`internal/server/static.go` classify）：

- 哈希文件 → `Cache-Control: public, max-age=31536000, immutable`
- index.html / manifest → `public, max-age=60`
- `/v1/*` → `no-store`

### 改前端后必须重新指纹 + 重建

```bash
make build  # 自动跑指纹 + go build（anotify + anode）
```

### 升级节点上的 anode（自升级）

中枢镜像自带节点二进制（`ANOTIFY_AGENT_BIN`，v4 指向镜像里的 `/app/anode`；环境变量名是
server 侧的历史命名，见 `internal/server/config.go`），所以升级不依赖 GitHub raw + sudo：

```bash
# 控制台「节点」页点「升级」（二次确认），或直接调 API（会话鉴权）：
curl -X POST -b "$SESSION" https://<中枢>/v1/nodes/node-a/upgrade
# 已是最新 → {"status":"up_to_date"}；脏构建（dev / 含 dirty）永不判最新
```

节点收到 `upgrade` 帧后用自己的 **node token** 走 `GET /v1/node/binary` 下载、校验 sha256、
原子替换并重启自己（`cmd/anode/internal/ops`）。正在跑的任务会被等完（grace 20s）。
服务端没带二进制时接口回 `501 agent_binary_unavailable`，控制台按钮会提示「服务端没带二进制」。

> v3 的 `anotify-agent upgrade --check/--restart` 已随节点产品退役：v4 的节点没有 CLI 升级
> 子命令，升级是**中枢发起**的运维动作。首次安装见 `docs/anode-cli.md` 的
> `anode install`（下载/校验在 `scripts/install-anode.sh`）。

### 节点本地的执行档案（resultstore）：只在跑它的那台机器上

v4 的节点把每次执行落在 `<data-dir>/results/<hex(taskId)>/<attempt>/`
（`cmd/anode/internal/resultstore`；目录 0700、文件 0600）：双流日志（stdout / stderr）、
`meta.json`（相位/退出码/摘要/字节数）、以及本 attempt 的托管产物副本
（脚本写到 `ANOTIFY_ARTIFACT_DIR` 的文件）。

- **params 与输出不传中枢**（用户输入只存在节点上）。中枢要历史日志时发 WebSocket 运维帧
  `logs_request` / `logs_response`（`api/agent.yaml`，按 `requestId` 配对、默认 15s 超时），
  不是整份档案同步。
- 保留：默认 7 天 + 最多 2000 个 attempt 目录；只清系统自有的 export/staging 副本，
  **用户 `workDir` 里的原文件不动**。
- v3 的 `anotify-agent runs` / `show` 子命令已退役：v4 没有「在节点上用 CLI 翻执行历史」
  这条路径，排障走中枢的日志运维帧 + 节点数据目录。

### 节点 CLI 的可发现面：`-h` / `--version` / `docs/anode-cli.md`

`anode` 是**用户机器上**的二进制：拿到它的人可能没有仓库、没有文档、也没有网络，
所以「它有什么命令」必须自己答得出来：

```bash
anode -h          # Usage: anode {serve|install|emit} [flags]
anode serve -h    # 子命令的 flag（install / emit 同理）
anode --version   # 单行 JSON：{"version":"<version>+<commit>","commit":"<sha>"}
```

三道纪律（#334）：

- `-h` 与 `--version` **不读 anode.yaml、不连网、不落盘**：空目录、没有令牌、断网都退 0。
- 手册在 `docs/anode-cli.md`（v4 没有内嵌 skill.md），flag 的**事实源**是子命令的 `-h`。
  改子命令或 flag 必须同步手册与 `scripts/install-anode.sh`：`make ci` 跑
  `scripts/check_anode_skill.py`，拿真二进制的 `-h` / `--version` 对账手册代码块里的每个
  `anode <sub>` 与 `-flag`（写错一个 flag 就红），并守住边界（anode 只依赖
  `internal/protocol` + `internal/artifact` + `internal/schema`，不 import 中枢包、不直连数据库）。
- `--version` 的第一行 JSON 不能改形状：`scripts/install-anode.sh` 靠
  `"version":"<release>"` **前缀**核对下载到的二进制（允许 `+<commit>` 后缀，与中枢的
  `internal/version.String()` 同一个串）。

单独跑这道门禁：`make check-anode-skill`。

### 能力定义写在哪（v3 的 `check` / `schema` 已退役）

v4 的能力是**中枢资源**（`POST/PUT /v1/namespaces/{ns}/capabilities`，字段见
`api/resource.yaml`）：校验发生在**写入期**，错误是带 `code` 的 400
（`invalid_name` / `entrypoint_missing` / `invalid_output` …），不再是节点上的离线子命令。
节点只消费中枢下发的产物（内容寻址，按 digest 缓存）。

- v3 的 `anotify-agent check` / `schema` / `run` 随节点产品退役；v4 的 `anode` 只有
  `serve` / `install` / `emit`（`docs/anode-cli.md`）。
- 「拷到别的机器直接跑」的逃生舱在 v4 由 `anode install --prefix` + 产物缓存承担：
  校验器只有中枢一份，不在节点上再造第二份真相。

## 5. 测试体系（固化门禁）

> **规则：每次开发完成后，必须跑 `make e2e` 全绿才算完成。** 见 `E2E_TESTING.md`。

```bash
make e2e              # 全量：构建三个二进制 + 28 个 E2E 套件（不含 Go 单测，单测是 make test）
make e2e-quick        # 合并前快检（~25s）：真机执行 + 派发 + 部署 + 契约
make e2e-one S=auth_flow  # 只跑某个套件
make ci               # PR 快门禁（契约、棘轮、lint、fe、单测、基准冒烟；不含 e2e / integration）
make pr-ready         # 推送前放行：上面那条再加按改动选择的 e2e（与 GitHub PR 相同）
make test-repeat      # 合并前/夜间：go test ./... -shuffle=on -count=2（专治顺序相关 flake）
make test-race        # 夜间：-race 只跑 goroutine 密集的四个包（ws / anode runner / resultpool / source）
```

### Go 单测：`-shuffle`、重复跑与 flaky 处置

`-shuffle=on` 是**默认**：`make test` = `go test ./... -count=1 -shuffle=on`，
`make test-repeat` = `go test ./... -shuffle=on -count=2`（合并前 / 夜间）。理由：

- Go **默认固定**测试顺序，于是「用例 A 留下的全局状态只有 B 看得见」这类顺序耦合在
  固定顺序下永远不会暴露 —— 所以必须有一条带 shuffle 的固定入口；
- 曾经因为 `internal/ws` 的一条时钟型 flake（`TestRehelloUnknownBusyDoesNotRelease`，
  实测 8/300）把 shuffle 收窄到 `test-repeat`：随机红的入口等于没有入口。根因是
  `hub.applyInstances` 把**同一条节点事实**采了两次时钟（upsert 写 `store.Now()`，回收
  判据用 hub 的 `now`），两次采样窗口内的合法 idle 被回收守卫当成旧快照静默丢弃。
  已修成**同一采样点**（`store.UpsertInstancesAt`，钉死用例
  `internal/ws/rehello_clock_test.go`）；`internal/ws` 在 `-shuffle=on -count=100` 下
  0 失败，于是把 shuffle 抬回 `make test`。

shuffle 失败时 `go test` 会把种子打在 `-test.shuffle <seed>` 那一行，用
`go test ./... -shuffle=<seed> -count=1` 可原样复现。`-count=2` 让同一用例在一次运
行里再跑一遍，专治「第一次跑时某个状态刚好没被初始化」。

**flaky 的处置口径（不许登记成已知失败）**：

1. **先量化**：`-count=N` 拿到「失败次数 / 总次数」（0/N 也要报，并说清在什么条件下才会
   出现）；不许拿「重跑一次就绿」当结论。
2. **定位到同步点**：是**测试脆弱**（“读下一帧并断言类型”、固定 `sleep`、把假时钟当真实
   时间）还是**产品缺陷**（次序 / 时钟 / 可见性）——去契约/代码里找依据（例如
   `docs/contracts/CONTRACT.md` §6.1 只规定帧的因果次序，没有规定“一条请求的下一帧就是它的
   应答”），不要凭直觉选。
3. **测试脆弱** → 改成「限时内读到期望帧 / 等条件成立」，但**保留原有语义**：穿插的帧
   要逐项核对（类型 + 载荷）而不是静默跳过，失败时打印真实帧序
   （参考 `internal/ws/ws_test.go` 的 `readUntil` / `frameSeq`，以及 fixture 里的有序屏障
   `e.handled`）。**产品缺陷** → 修产品并补能复现的用例。
4. **反假绿**：把期望帧类型临时改成永不出现的类型，用例必须红（超时 + 帧序）；还原必须
   绿。两次输出都要贴进交付报告——看不到红，就不知道检查还在不在承重。

### 竞态检测：`make test-race`（#946）

`-race` 在本仓曾经**没有任何执行入口**（`grep -rn '\-race' Makefile .github/workflows`
0 处），而 `internal/ws` / `cmd/anode/internal/runner` / `internal/resultspool` /
`internal/source` 全是 goroutine 代码。现在：

```bash
make test-race   # go test -race -count=1 上面四个包；接在 nightly（不进 PR：-race 让单测慢 5–10 倍）
```

* `scripts/check-test-discipline.mjs` 对它做三条**静态**断言（删掉目标 / recipe 里漏 `-race` /
  没有 workflow 跑它，三种形态分别判红），所以「竞态检测被摘掉」不会静默成功；
* 首次运行实测抓出 3 个真实数据竞争，**全部在本轮修掉**（不是登记成已知失败）：
  `internal/ws` 的夹具时钟 `e.now` 是裸 `int64`，用例在会话 goroutine 还在读它时写
  （`dispatch_stale_test.go` / `upgrade_status_test.go`）→ 改成 `env.nowMu` 保护的
  `clockNow/advance/setNow`；`cmd/anode/internal/runner` 的 `Attempt.exportDir` 在
  `prepare()` 里无锁发布、夹具按 `r.mu` 读 → 发布改到 `r.mu` 下（与 `leaseOK` 同一口径）；
* 判据自证：临时把 4 个包的某处共享状态改成无锁读写，`make test-race` 必须红——红过一次
  才知道这条入口还在承重（`docs/lint-guards.md` L3 的同一纪律）。

**`t.Parallel()` 的放开口径**：全仓 430 个测试文件串行是现状，老文件一律不动。新增文件
要在 `scripts/check-test-discipline.mjs` 的 `PARALLEL_ALLOWLIST` 登记理由（未登记即红，
登记表过期也红）。

**表内顺序耦合清单**（#946 要求记录）：按「表驱动循环里直接写包级 `var`」扫全仓
（`internal` + `cmd` 的 446 个 `_test.go`），实测 **0 处**——包级可变状态在用例之间已经
没被表循环直接改写。真正的耦合候选是另一类：**表循环里调 `t.Setenv` 而没抽成 `t.Run`**
（用例不自己设置时继承上一个用例留下的环境值），实测 10 处：
`internal/store/pool_test.go`、`internal/server/security_test.go`、
`internal/server/retention_seed_test.go`、`internal/server/registration_policy_test.go`、
`internal/server/hook_ratelimit_test.go`、`internal/server/dispatch_budget_test.go`、
`internal/server/config_test.go`、`internal/server/config_stats_test.go`、
`cmd/anode/main_test.go`、`cmd/anode/internal/hostenv/baseline_test.go`。把它们改成分
`t.Run` 子测试（环境作用域随子测试结束）是本条 issue 的下一段，与本轮的竞态入口正交。

### 某个套件变慢了怎么查

`frontend` 套件曾经从 299s 掉到 151s，靠的不是猜，是**给它插桩看耗时分布**：

```bash
E2E_PROFILE=1 make e2e-one S=frontend
```

会多打印几行 `[profile] …`（当前是「挑最长 trace」「图视图加载+绘制」「状态色扫描」三个
历史热点）。新加计时点就用同一个开关，**不要用无条件的 console.log**：正常跑的时候
输出要干净，否则读断言结果的人会被淹没。

查这类问题的通用姿势：

1. 先插一个「每条日志带相对时间」的临时包装（跑完就删），拿到 390 行时间戳；
2. 算**相邻两行的间隔**并排序 —— 慢在哪个 `await` 一目了然；
3. 修完再跑一遍确认总时长，而不是盯着某一行代码"感觉应该更快"。

三条已经踩过的坑（写在这里免得再犯）：

- **等错了对象**：`waitForFunction` 等的是「原始条数」，而断言比的是「可见条数」，
  于是每次都等满 15s 再被 `.catch()` 吞掉 —— 断言照样绿，时间白白流走。
  **等待条件必须和断言条件一致**，`catch` 里至少要在 profile 模式留一行。
- **为了"选一个 id"去整页加载 8 次**：选择只需要数据，不需要渲染。
  用接口（或页面内 fetch）选，选中后只加载一次页面。
- **无条件扫完整个集合**：断言只要「≥2 种」，找到就 `break`。

### PR CI（`.github/workflows/ci.yml`）

推送到 `main` 跑 `make ci`（`regression` job）。指向 `main` 的 pull request 跑两条，本地同一条命令是 `make pr-ready`：

```bash
git fetch origin main
git merge-base --is-ancestor origin/main HEAD   # 非 0 就先合入 main，不许跳过
make pr-ready                                    # = make ci && make e2e-affected
```

`make ci` 的真正清单在 `Makefile` 的 `ci` 目标，不要按这里的旧口径记。它在 `go test` 之前就跑完契约、模块约定、gofmt / vet / staticcheck、`make fe`、注释棘轮、注解外键、文档链接与端点、样例、`check-affected-map`、`test-frontend`、`test-frontend-v4`、秘密扫描；测试之后还有两个带版本注入的生产二进制、`check-anode-skill`、基准冒烟、harness 与 e2e 锁自测。`go test` 是 `./... -count=1 -shuffle=on`。

`make ci` 不跑 `make e2e`、`make integration`（要浏览器或已启动的服务）。PR 的第二条是 `make e2e-affected`：只跑这次改动选中的套件，不是全量。全量 `make e2e` 的出口是 nightly 与 PR 标签 `full-ci`，不经过选择器。名为 `*_e2e_test.go` 的 Go 测试走 `httptest`，不连外部服务，留在 `go test` 里。

分支保护只要求 `pr-ready（合并门禁）` 这一个检查名。docs-only 的 PR 会把 `quick` 和 `e2e（affected）` 标成 skipped，GitHub 把「必过但被跳过」一直当成未完成，所以不能直接要求这两个名字；四个分片 job 也不能要求，它们的步骤是 `continue-on-error`，分片绿、总判定红。收口 job 把 success 与 skipped 都算通过，failure / cancelled 才失败，并且要求 triage 成功。

相关包的 `go test`、`make fe`、`make test-affected`、`make e2e-quick` 只是改代码时的反馈，不是放行条件。退出码取 `make` 的：`make pr-ready 2>&1 | tail` 的 `$?` 是 `tail` 的，会把一次 `Error 2` 记成 0。

### 测试分层

| 层 | 位置 | 覆盖 |
| --- | --- | --- |
| Go 单测 | `internal/*_test.go` + `cmd/anode/**/*_test.go` | store/auth/api/route/ws/server/lease/source + 节点侧 runner/ops/resultstore 包级逻辑 |
| API 契约 | `scripts/e2e/suites/api_contract.mjs` | 全端点状态码/鉴权/校验 |
| Passkey 认证 | `scripts/e2e/suites/auth_flow.mjs` | **虚拟认证器无头跑注册/登录/登出/会话** |
| 密码登录 | `scripts/e2e/suites/password_login.mjs` | 用密码注册、设置/修改/移除密码、密码登录、两套模型并存、最后一种登录方式护栏 |
| 节点协议 | `scripts/e2e/suites/ws_protocol.mjs` | 九组帧边界：握手/配置/部署/派发不授权/accept→grant/结果绑定/日志转发/取消绑定/未知帧与超大帧 |
| 派发路由 | `scripts/e2e/suites/routing.mjs` | 源 targets → 校参 → 候选节点 → 派发四步；四类剪枝（`no_target`/`param_missing`/`param_type`/`event_schema`）；无节点不剪枝、留 pending；扇出 |
| 持久化 | `scripts/e2e/suites/persistence.mjs` | 重启后资源 uid、version、resourceVersion、任务相位、事件 trace、会话与 API Key 仍存活（终态不复活） |
| 安全 | `scripts/e2e/suites/security.mjs` | scope 越权/Key 篡改/哈希不可逆/SQL 注入/路径穿越 |
| 前端 | `scripts/e2e/suites/frontend.mjs` | 6 页渲染 + 路由守卫 + 真实数据 |
| 边界 | `scripts/e2e/suites/edge_cases.mjs` | 并发 seq/Unicode/超大体/畸形输入 |
| 容量与背压 | `scripts/e2e/suites/capacity.mjs` | #229 保留期（默认 30 天 / 0=永久）与 #228 背压：超阈 503 + `Retry-After` + 机器可读 body、任务不丢、读端点不受影响、积压清掉后自愈；过期事件被清、窗口内保留 |

### 测试底座

`scripts/e2e/lib/harness.mjs`：服务生命周期（自动分配端口/临时 DB/等健康）、HTTP 客户端（key/session 注入）、断言收集、devseed 播种。每个套件独立起服务，互不干扰。`run_all.sh` 套件间加 1.5s 间隔避免端口释放时序问题。

**e2e 的默认浏览器语言 = 站点默认语言（zh-CN）**：`harness.mjs` 给子进程设 `LANGUAGE=zh_CN.UTF-8`（Chrome 据此推导 `navigator.languages`），因为语言提示条（`.lang-hint`）全站按「浏览器首选语言 ≠ 当前页语言」出现，Playwright 默认的 en-US 会让每个中文页面凭空多出一条 45px 横幅，给布局类断言加噪声。需要别的语言时用 `browser.newContext({ locale })`（会覆盖默认值）；全局改：`E2E_BROWSER_LANG=en_US.UTF-8`。

### 关键技术：Passkey 自动化

Playwright CDP 虚拟认证器（`WebAuthn.addVirtualAuthenticator`）让 WebAuthn 注册/登录无头完成，**无需真人生物识别**。这是把 auth 全流程自动化的关键。注意：虚拟认证器 BackupEligible 默认 false，覆盖不到真实同步型 Passkey（true）的路径——该不变量由 store 单测 `TestPasskey_BackupEligibleRoundtrip` 覆盖。

### 唯一人工环节

无（Passkey 用 CDP 虚拟认证器全自动；真机推送已随推送域退役）。

### 视觉微调快速回路（2026-11 起）

纯 CSS/图形/配色改动不再每轮跑全量 e2e。日常回路：

1. `make fe`：check-classes → check-tailwind-css → sitegen → hash（约 10s）
2. `make mock-local MOCK_PORT=7799`，Playwright 同视口截 dark/light；或直接看 dev
3. 若改到 DOM/交互契约，单跑 `./scripts/e2e/run_all.sh --serial frontend`（约 4min）；纯 CSS 可跳过
4. 预览部署：`make dev-reset`（不要 `WIPE=1`，保留 `anotify-dev-data`）
5. **push / merge 前**再跑一次全量 `make e2e`（28 套件 = 13 HTTP + 15 Chrome；断言数每轮都在变，以执行器汇总行为准）

`make e2e` 现状（`scripts/e2e/run_all.sh`）：自己构建 `.e2e-bin/anotify` + `devseed` + `anode`
三个真实二进制，**节点侧只有 `cmd/anode`**（`cmd/agent` / `AGENT_BIN` 已随协议 v4 退役，
不再有第二套节点 CLI）；不跑 `go test`（单测在 `make test`），也不要求先 `make build`。

同机有两份 e2e 同时跑会抢端口/DB（随机假红的来源），所以入口有**机器级 flock**：等锁上限
`E2E_LOCK_WAIT`（默认 900s），超时 exit 75 并打印持锁者；`E2E_LOCK=0` 是显式逃生口。锁的粒度是
**矩阵**（`--parallel` 的套件照旧并发），口径见 `E2E_TESTING.md`「机器级互斥」。

红线不变：改 Go/API/schema/DOM 契约或新功能，仍按 §5 跑相关测试 + 全量。常见失败：check-classes 的死类（加到 ui.css 或换 Tailwind）；light 截图出现脏阴影（`sl-under` opacity、卡片 `backdrop-filter`、trigger 光晕）；`i18n_coverage` 偶发（单跑确认后再全量）。`real_backend` 已在 #338 删文件（既不在注册表也没有套件脚本），它「跑不起来」是预期，不是失败（退役理由见 `E2E_TESTING.md`）。

## 6. 目录结构

```
cmd/server/        单二进制入口（中枢）
cmd/anode/         节点二进制：serve / install / emit（含 internal/{runner,ops,resultstore,config,app}）
cmd/devseed/       测试播种工具（真实 v4 资源 + 真实事件链）
cmd/sitegen/       前端站点生成器 CLI（web-src → web 静态 HTML）
internal/
  sitegen/         站点生成核心（模板缓存/layout+content/i18n 合成）
  store/           SQLite 数据访问 + schema.sql（v4 baseline）+ 迁移 runner
  auth/            Passkey(WebAuthn)/密码注册 + 密码登录(argon2id) + API Key(argon2id) + 会话
  authn/           Key 校验接口（解耦 auth 与 api/ws）
  api/             HTTP handler（资源面 / 事件 / 认证）
  ws/              WebSocket hub（节点长连接 / 派发帧）
  lease/           任务租约（派发/回收的原子性）
  resultspool/     结果池（节点回报的产物/日志登记）
  source/          源（webhook / cron / manual）与触发
  route/           标签/status 投递过滤（共享纯逻辑）
  server/          路由装配 + 静态资源(CDN缓存) + embed
web-src/           前端页面源（layouts/pages/locales，人工编辑处）
web/               前端产物（*.html 由 sitegen 生成已 gitignore；css/js/fonts/assets 静态资源保留）
scripts/
  hash.mjs         指纹脚本（支持根绝对路径指纹化）
  gen-icons.mjs    图标生成器（Sacramento 字体 → 各尺寸 PNG）
  e2e/             E2E 测试体系（run_all.sh + lib/ + suites/）
```

## 7. 贡献规范

1. **改代码前**：读 `AGENTS.md`（子 Agent 约定）+ 相关包的 `*_test.go`
2. **改完必须**：`make e2e` 全绿才算完成
3. **提交信息**：`type(scope): 中文描述`，如 `feat(server): 资源面接入 lease` / `fix(push): 修双重 mailto 前缀`
4. **发现 bug**：先加能复现的测试，再修产品代码（测试驱动回归防护）
5. **新增 API**：同步更新 `api/` 下的对应 spec（五份 exact-five）+ 给响应 DTO 加 `json` tag（统一 camelCase）

## 8. 踩过的坑（避免重蹈）

### BackupEligible flag 未持久化

go-webauthn 登录校验"注册存的 BackupEligible"与"登录返回的"必须一致。saveCredential 漏存这个 flag → 读回恒 false → 真实同步型 Passkey（true）登录报错。**教训**：store 层必测"字段往返一致性"（存什么读什么），不只测 CRUD；虚拟认证器默认行为覆盖不到真实设备的 flag 组合。

### 空列表返回 null 被误判为未连接

Go nil slice 序列化成 `null`，前端 `Array.isArray(null)` 为 false → 误判"后端未连接"显示演示数据。修复：空列表返回 `[]`。**教训**：API 契约统一返回数组（哪怕空），别让前端据类型判断连接状态。

### store import 循环（v3 历史，文件已删除；教训保留）

`store/messages.go` 引用 `broker.Message`，而 `broker/sqlite.go` 引用 `store.DB` → 循环。修复：store 定义本地 `MessageRow`，broker 做适配。**教训**：store 是底层，不应依赖上层包的类型（v4 里 `internal/broker` 已删除，但「store 不反向依赖上层」仍是硬边界）。

### schema 变更：baseline 往后追加块（不再有增量迁移链）

> **本轮 v4 开发期例外（用户已批准）**：全量转向 v4（契约见 `docs/contracts/v4/CONTRACT.md`），不背旧版本数据/API/协议兼容包袱。允许直接重建 v4 baseline 并移除旧迁移链与 hooks，不追加 v3→v4 兼容迁移。旧库必须明确拒绝，程序不得自动删除数据。新库结构、字段往返、重新打开幂等和错误处理测试仍为硬门禁。具体分工见 `docs/contracts/v4/CONTRACT.md`；以下规则继续适用于已发布结构的后续变更。

`internal/store/schema.sql` 现在只有一块 `-- +migration 1 baseline`：squash 之后的**终态 DDL**。
迁移链上的「建表 → 加列 → 删列 → 重建表 → 删表」已经合并进这一块，所以这里描述的就是
**今天库里长什么样**，不再有「迁移 4 建表、迁移 28 再删列」这种历史包袱
（`tasks.out` / `source_targets` / `orgs` / `org_members` / `node_capabilities.run_spec` 都不在）。

规则：

- **baseline（版本 1）视为已发布，不再改**。加列 / 加表 / 加索引一律在 schema.sql 末尾追加
  `-- +migration 2 <name>` 块（`parseMigrations` 校验编号从 1 连续、不跳号、不重复）。
- SQLite 没有 `ALTER TABLE ... ADD COLUMN IF NOT EXISTS`，重复执行会报 duplicate column。
  这种变更把 SQL 块留空，逻辑写进 `migrate.go` 传给 `migrateWith` 的 hooks（按版本号索引）；
  hook 必须**幂等**（同一事务可能因重试跑多次），返回 error 时整个迁移回滚且不记账。
- **squash 之前建的库不支持升级**：`Open` 直接返回
  「这个库是 squash 之前的版本（vN）；本版本不再支持增量升级，请删除数据目录后重启（数据可先用 cmd/devseed 重建）」。
  判据是 `schema_version` 里出现过比 baseline 更高的版本。程序**不会**替你删数据。
- 新增列仍然必须有「往返一致性」单测（存什么读什么）。迁移机制本身（版本记账、一版本一事务、
  失败不吞错）见 `internal/store/migrate.go`；结构门禁见 `internal/store/schema_baseline_test.go`。

### 改了 web/ 源码后跑 make e2e 用的是旧产物（run_all.sh 脏检测）

`scripts/e2e/run_all.sh` 只在 `internal/server/dist` 不存在或 `web/partials.js` 缺失时才跑 `make fe`，否则直接用现有 dist 编译二进制。改了 `web/`（partials.js/tokens.css 等）或 `web-src/`（layouts/pages/locales，sitegen 会重新渲染进 `web/*.html` + i18n JS）后直接 `make e2e`，跑的是陈旧 embed，表现为“改的逻辑像没生效、新断言莫名挂、旧行为还在”。修复：跑门禁前先 `rm -rf internal/server/dist`（让 run_all.sh 强制重建），或先 `make fe` 再 `make e2e`。验证产物链路是否新：`grep -c <新特征字符串> internal/server/dist/*` 应 >0。**教训**：改任何会被 embed 的前端源后，跑门禁前必须确认 dist 产物是新的，别信 run_all.sh 的“已存在就跳过”；这是源→指纹→embed 三段链路里最易断的一环。

### `auto_vacuum=0`：删了不等于变小，且「开保留期」不等于「跟得上写入」

#229 两条一起踩过：

1. **删了不还盘**：`PRAGMA auto_vacuum = 0`（本仓 DSN 没设），DELETEd 的页只进 freelist。
   实测 26,000 行全删掉，文件字节一个不变（5,185,536 → 5,185,536），`freelist` 从 0 涨到 1178；
   再灌同样多的行只多花 1.6%（freelist 被复用）。**所以「稳态」是页数到顶不再涨，不是文件变小。**
   运维看「磁盘没变小」会以为保留期没生效，文档/告警里必须写清。
2. **单轮预算 × 轮次必须 ≥ 写入量**：旧配置 5 批×1000 行、每小时一轮 = 12 万行/天，
   而 30 ev/s 的写入（一条 ingest 落 **2 行** events：本体 + `pruned.*` 剪枝留痕）是 518 万行/天
   —— **差 43 倍，保留期开着也永远删不完**。修法：`DefaultRetentionBatches` 5→20 + 上一轮
   `truncated` 时把下一轮周期从 1 小时切成 30s（`lease.DefaultRetentionCatchUpInterval`）。
   注意每批仍是独立的 1000 行短事务，写锁持有量不变；放大的是「单轮几批」。
   **记住**：`LIMIT` 只限删除行数、不限扫描/排序行数，单批成本仍 ∝ 该范围已过期行数。
   实测单轮 20,000 行 / 242ms。测量与容量测算见 `docs/reports/capacity-and-backpressure.md`。

### 背压信号：不要用 pending 行数，也不要过滤 `not_before`

#228：pending 行数随命名空间数/能力数/流量口径漂移，跨部署不可比 → 用
`now - MIN(created_at) WHERE status='pending'`。**但别顺手加 `not_before` 过滤**：
`SetNotBefore` 是「重派退避」，写它的是**非槽位原因**的「派不出去」——集群里没有节点
声明该能力 / 节点故障（`internal/server/mux.go` 的 `Redispatch`）。注意 `ErrNoCapacity`
（有节点但槽位满）**不写退避**（#306）：槽位一空就有即时重派来领它，写退避等于把它
从候选里藏起来。不过在队列里的 pending 通常正是无节点那一档，所以不加过滤这个结论不变。
另：这条查询每采样周期都跑，必须配部分索引
`idx_tasks_pending_created_at ON tasks(created_at) WHERE status='pending'`（在 baseline 里），
否则积压越多它越贵 —— 正好在最需要它的时候最贵。
再另：判定要在**请求路径之外**（后台降采样 0.2 次/秒 + `atomic` 读），否则等于把 #242
刚优化掉的 per-request 开销又加回来。

### 保护必须有出口：孤儿 pending 会让背压永久拒绝

#228 复审才发现的一条：信号是 `MIN(created_at) WHERE status='pending'`，而库里一旦有
**永远派不出去**的 pending（能力升级后无人声明该版本 / 节点下线后无人声明 / 任务建出来后
再没有能跑它的节点），`RedispatchTask` 只会一直返回 false 且**不会自动放弃**（当时全仓
没有 abandon 路径；#270 之后有了显式 `POST /v1/tasks/{id}/abandon`，但没人处置时仍一直在）——
于是一条孤儿任务就能把整个部署的新事件入口钉死在 503 上，永不恢复。
修法：连续超阈超过安全阀窗口（默认 30 分钟）就 **fail-open**（停止拒绝 + `ERROR
server.backpressure.stuck`），信号回落自动复位且**重新具备**拒绝能力。
**教训**：任何「长期生效的保护」都要有「保护本身坏掉时怎么退出去」的设计，
且退出方向要选**保持可用**那一侧（整站写不进来比队列继续涨更糟）。

### defer 图库 vs 页面脚本：别赌「fetch 比脚本慢」（TRACE/SOURCE-STARTUP）

图渲染四件套（dagre → flograph → graphs → traceview）是 layout `graph-libs` 槽位里的
**defer** 脚本，页面在 fetch 的续体里画图。两者谁也不等谁：

- Trace 真实现场：响应 132ms 解析返回、138ms 读 `taskChain` 抛 TypeError、DCL 152ms 才到；
- 源详情页同构：API 命中缓存或弱网时，图上直接印「图组件未加载，请重新加载。」
  （实测：页面 165ms 判「未加载」、图库 192ms 就绪——27ms 的窗口就能稳定复现）。

**不能**用 `document.readyState` 兜底：解析结束到 defer 执行之间 readyState 已是 `interactive`，
那时现挂 DCL 监听可能永远等不到；而「DCL 已过」才是真缺库。唯一安全的点是在**解析期**
挂监听（partials.js 在 base.html 里是解析期脚本，天然满足）。所以：

- 实现只有一份：`partials.js` 的 `expectGraphics()` / `graphLib()`；
- 页面解析期一行 `A.expectGraphics();`，画图处 `const G = await A.graphLib(文案);`；
- 页面**不得**直接读 `window.AnotifyGraphs` —— `scripts/check-graph-access.mjs`
  （挂在 `make sitegen` 上）会拦：@guard scripts/check-graph-access.mjs#no-direct-graph-lib
  / #missing-expect-graphics。
- 回归用例写在 `scripts/v4-frontend.test.mjs`（TRACE-STARTUP / SOURCE-STARTUP / 命名空间 CAS-ABA），
  已接进 `make ci`（`make test-frontend-v4`，全绿）。发现红就修（或改成断言语义），
  别把基线红加回来 —— 它上一次「未接线 + 带基线红」的代价是
  从一批基线红烂到更多，还长出静默假绿（`getElementById` 自动造节点让「不存在」断言恒真、
  探针盯着页面已不再调用的函数、假 DOM 缺 `lastChild` 把渲染异常吞成空列表）。

**教训**：「defer 一定在页面用到它之前跑完」是伪命题；只靠注释论证的时序假设，
迟早会在页面重构成 await 续体后失效。要么用结构保证（解析期挂门闩），要么用门禁拦住。

## 9. 常用命令速查

```bash
make build           # 构建两个产品二进制（anotify 指纹+embed；anode 节点）
make manifest        # 构建 + 打印对账信息（二进制 sha256 / git sha / spec hash / 前端指纹）
make anode           # 只编节点二进制（./anode）
make dev             # 开发模式：server + devseed +（有 .dev-anode/anode.yaml 时的）本机节点
make test            # Go 单测（go test ./... -shuffle=on -count=1；默认不嵌入 dist）
make test-repeat     # 合并前/夜间：-shuffle=on -count=2，专治顺序相关 flake
make test-race       # 夜间：-race 只跑 goroutine 密集的四个包（ws / anode runner / resultspool / source）
make ci              # PR 快门禁：契约 + 棘轮 + lint + fe + 单测 + 基准冒烟（不含 e2e）
make pr-ready        # 推送前放行：make ci + make e2e-affected（先合入 origin/main）
make contract        # 契约静态断言 + 五 spec 一致性 + anode 可编译
make e2e             # 全量端到端（固化门禁）
make e2e-one S=routing  # 单套件
make docker          # 构建中枢镜像（server + 内置 anode 升级源）
make docker-anode    # 构建节点镜像（anode）
make check-anode-skill  # 节点 CLI 防漂移门禁（手册/安装脚本 ↔ 真二进制）
make up              # compose 部署（先 cp .env.compose.example .env 填好密钥/域名）
make down            # compose 停止（数据卷保留）
make tunnel          # Cloudflare 临时隧道（公网暴露，iOS 验证用）

go run ./cmd/devseed -db ./anotify.db -username demo  # 播种测试用户
go run ./cmd/devseed -db ./anotify.db -username demo -demo -demo-url http://localhost:8080  # 播种 + 真事件链
./anode install --name node-a --server wss://<中枢> --token-file /root/anode.token  # 装一台节点
./anode serve --config /etc/anode/anode.yaml --data /var/lib/anode                  # 起节点守护
./anode -h && ./anode --version                                                     # CLI 事实源
```

## 10. 环境变量

见 `README.md` 的环境变量表。关键：`ANOTIFY_RP_ID`/`ANOTIFY_RP_ORIGIN`（Passkey，必须=访问域名）、`ANOTIFY_STATIC`（空=embed，`./web`=开发）。

容量相关（#229 / #228，详见 `docs/reports/capacity-and-backpressure.md`）：

| 变量 | 默认 | 语义 |
| --- | --- | --- |
| `ANOTIFY_EVENT_RETENTION_DAYS` | `30` | events 保留天数；**`0` = 永久保留**（启动日志 `server.retention.permanent` 会 WARN：磁盘随写入线性增长）。**只在首次启动且 `system_config` 无行时播种**；之后运行期改保留期用 `PUT /v1/system/config`（已有行时 env 被忽略，启动日志 `server.retention.env_ignored` 会 WARN）。生效值以启动日志的 `server.retention.configured` / `.permanent` 为准，`source` 字段说明它来自 `system_config` / `env_seed` / `default` |
| `ANOTIFY_PENDING_MAX_AGE_SEC` | `120` | 最老 pending 任务等待秒数**超过**它 → 三个新事件入口（`POST /v1/events`、`POST /v1/hooks/{token}`、`POST /v1/sources/{id}/fire`）返回 `503` + `Retry-After`。**`0` = 不启用**（小部署别被自己的保护坑到）。超阈持续 30 分钟会 fail-open（孤儿 pending，见 §8） |
| `ANOTIFY_RUNS_RETENTION_DAYS`（**节点**） | `7` | 节点本地执行档案（`<data-dir>/runs/`）的保留天数；`0` = 不按时间删（只按条数） |
| `ANOTIFY_RUNS_MAX_COUNT`（**节点**） | `2000` | 执行档案最多保留多少个 run 目录；超过就按最旧的删（`0` = 不限） |
| `ANOTIFY_STATS_INTERVAL_SEC` | 未设 = `6h` | SQLite 统计维护周期（#265）：到点先问 `PRAGMA optimize` 需不需要刷新，需要才执行它给出的 `ANALYZE`。**`0` = 禁用周期维护**（启动时仍会问一次）。不设就走默认 6h——统计随行数漂移会让规划器选错索引，症状是「索引建好了但慢查询」，且没有任何报错。 |
| `ANOTIFY_CAPABILITY_GC_INTERVAL_SEC` | `3600` | 已删能力（capability tombstone）的**物理回收**周期（issue 003）。**`0` / 负数 = 禁用**（tombstone 只增不减，禁用后重启也不补扫）。判据在 `store.PurgeDeletedCapabilities`：被任务 / attempt / 产物清单 / 部署 / 安装回执**任一**引用即不删，所以「已删能力」并不保证会被回收（尤其部署过或被 Playbook 安装回执钉住的那类）。单轮上限 `1000 × 20` 行，避免长写锁；非零删除会打 `server.capability.gc.deleted`（含 `deleted` 行数）。 |
