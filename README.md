# Anotify · Agent 完成即通知平台

**[中文](README.md)** | [English](README.en.md)

Agent 完成任务后上报一条事件，中枢按你定义的链路在节点上执行后续能力
（分析、留证、告警脚本……），全过程在控制台可查：事件 → 任务链 → 日志。
Passkey 无密码登录（也可选用密码登录）、单二进制易自托管。

> 本仓库由原型演进为完整实现。**Web Push 推送域已整体退役**（决策 V4-D7，见
> [`docs/contracts/v4/CONTRACT.md`](docs/contracts/v4/CONTRACT.md)）——本仓库不再把
> 通知推送到手机；「通知」的落点是事件流与任务链，接哪里由你自己的能力脚本决定。
> 行为的唯一权威是**代码 + 测试 + `docs/contracts/`**；文档入口见 [`docs/README.md`](docs/README.md)。

## 🚀 3 分钟跑起来

只要 Docker：不用装 Go / Node / cloudflared；镜像能拉到时连仓库都不用 clone。

```bash
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data \
  ghcr.io/zzjcool/anotify:latest
```

> 拉取报 `unauthorized`（GHCR 包目前还不是 public）时走本机构建：需要 clone 一次仓库，
> 但构建全在容器里完成，本机仍然不需要 Go / Node：
>
> ```bash
> git clone --depth 1 https://github.com/zzjcool/anotify.git && cd anotify
> docker build -t anotify .
> docker run -d --name anotify -p 8080:8080 -v anotify-data:/data anotify
> ```

打开 <http://localhost:8080>：

1. 注册第一个账号（**首个用户自动成为管理员**）——Passkey 或「用户名 + 密码」都可以
2. 按首页「从 0 到第一条事件」的三步走：**建一个源 → 建一个能力 → 登记一个节点**（节点见下方「节点（anode）」）
3. 想立刻看到数据：去「源」页点「立即运行」，用源里配置的载荷发一条事件；要让外部 Agent 上报，走下方「接入你的 Agent」

> 这一步只适合本机试用：容器里 `ANOTIFY_RP_ID` 默认 `localhost`，Passkey 也只对 `localhost` 有效。
> 要让手机或别人访问，先看下一节。
> 停止与清理：`docker stop anotify && docker rm anotify`；数据留在 `anotify-data` 卷里（`docker volume rm anotify-data` 才是清库）。

## 🌐 部署到公网（Passkey 需要 HTTPS 域名）

Passkey（WebAuthn）与域名绑定：`ANOTIFY_RP_ID` 必须**等于你访问中枢用的域名**
（不含协议/端口），`ANOTIFY_RP_ORIGIN` 含协议。换域名或换端口要一起改，否则注册和登录都会失败。

方式一：docker compose（推荐，首次配置好后一条命令部署）：

```bash
cp .env.compose.example .env   # 把 ANOTIFY_RP_ID / ANOTIFY_RP_ORIGIN 改成你自己的域名
make up                        # = docker compose up -d（从 GHCR 拉官方镜像）
make down                      # 停止并移除容器（SQLite 数据卷保留）
```

`.env.compose.example` 里的 `notify.example.com` 是**占位符**：`cp` 完不改，compose 的必填校验不会拦（变量非空），
但容器会以占位域名对外——Passkey 注册/登录一定失败。务必先把两个值改成你自己的域名。

方式二：直接 `docker run`，反向代理 / 隧道自己接：

```bash
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data \
  -e ANOTIFY_RP_ID=notify.example.com \
  -e ANOTIFY_RP_ORIGIN=https://notify.example.com \
  ghcr.io/zzjcool/anotify:latest
```

镜像托管在 GHCR：`ghcr.io/zzjcool/anotify`。推送 main 自动构建 `latest` + `sha-<短hash>`，打 `v*` tag 额外出版本号 tag（CI 见 `.github/workflows/docker.yml`）。拉取受限时把 compose 的 `image:` 换成 `build: .` 就地构建（`make docker` 是本机构建 `anotify` 镜像的入口）。

## 📮 接入你的 Agent

在控制台建一个源（事件的入口：定时 / Webhook / 手动触发），再到 API Keys 页新建一把
`notify:send` 的 Key（前缀 `ant_send_`，明文只显示一次），然后把事件 POST 进中枢：

```bash
curl -X POST https://你的域名/v1/namespaces/{namespace}/events \
  -H "Authorization: Bearer ant_send_..." \
  -H "Content-Type: application/json" \
  -d '{"source":"github","type":"pull_request.opened","id":"pr-1234-opened","payload":{"pr":1234,"repo":"acme/api"}}'
```

- `source` 必填，是命名空间里的**源名**（不是 id、不是 token）；`type` 省略时回落成源名
- `id` 是外部投递幂等键：**同一源内**、保留窗口内同 `id` 只算一条事件（去重键 = 命名空间 + 源的稳定 id + `id`，跨源不互相去重；回执 `duplicate: true`、不重复派发），窗口外同 `id` 按新事件收
- `payload` 是任意 JSON 对象（一层覆盖源配置里的打底载荷，不做深合并）
- API Key 只存 argon2id 哈希，scope 目前只有 `notify:send`（它护的就是这个入口）

控制台首页「接入你的 Agent」给出 pi 插件的安装命令：`pi install npm:pi-anotify`；
`/docs.html` 页有同一份可复制片段，字段与错误码的正本是 `api/ingress.yaml`。

## 🖥 节点（anode）

中枢只负责派发，**真正执行能力的是节点** `anode`（独立二进制，跑在你自己的机器上；
它连中枢、拉能力、执行脚本、回报结果/emit）。默认走**一条命令**——中枢「节点」页注册节点后
给出的就是它（页面给的是 `--token <令牌>`，令牌明文只显示一次）：

```bash
curl -fsSL https://<hub-domain>/install-anode.sh | sh -s -- \
  --name node-a --server https://<hub-domain> --token <node-token>
```

`--token` 会留在 shell 历史里，长期使用建议换成 0600 文件：`--token-file /root/anode.token`
（两者只能给一个；升级/轮换令牌时同样会自动生效）。

脚本会下载并校验 sha256、用 `anode serve --check` 预检令牌、`anode install` 落盘、
装 systemd 服务（`system` / `user` / `none`）、轮询到 `active`，最后打印摘要；
跑完去控制台「节点」页应该看到它在线。**命令里不用写 `sudo`**（脚本自己从终端提权）。

- 升级 = **重跑同一条命令**（沿用现有 `anode.yaml`，只换二进制 + restart）
- 卸载 = `sh install-anode.sh --uninstall`（默认连配置一起删；`--keep-config` 保留，`--purge` 连数据目录）
- 完整走查（下载优先级、服务模式与提权、预检诊断、安全）见 `docs/anode-install.md`

不用脚本时（自己控制二进制/unit/服务）：

```bash
make anode                                  # 构建 ./anode（带版本信息）
./anode install --name node-a --server wss://<hub-domain> --token-file /root/anode.token
./anode serve --config /etc/anode/anode.yaml --data /var/lib/anode
./anode --version                           # {"version":"<version>+<commit>","commit":"<sha>"}

make docker-anode                           # 节点镜像（容器即一台节点）
```

token 在中枢登记节点后签发（`POST /v1/nodes` → `POST /v1/nodes/{name}/tokens`，明文只返回一次）。
`anode install` 只落盘（不 `sudo`、不 `systemctl`）；完整的三个子命令与 flag 见 `docs/anode-cli.md`。

## 🧑‍💻 参与开发

> 下面出现的域名都是**示例**：`<your-domain>` 是占位符，`dev.openaaas.org` 是维护者的开发域名——
> 一律换成你自己的；只想在本机开发可以全程用 `localhost`。

### 首次准备（每台机器一次）

```bash
# 1. 安装依赖（Go ≥1.25、Node 22、cloudflared、Chrome）
brew install go node@22 cloudflared

# 2. 克隆（HTTPS，不需要配 GitHub SSH key）
git clone https://github.com/zzjcool/anotify.git && cd anotify

# 3. 配置本地环境（.env.local 不入库）
cp .env.example .env.local
# 模板默认指向本机（localhost）；要在自己的域名上跑，改 ANOTIFY_RP_ID / ANOTIFY_RP_ORIGIN
```

`.env.local` 关键字段（模板默认值 = 本机 localhost）：

```
ANOTIFY_ADDR=:8080
ANOTIFY_STATIC=./web
ANOTIFY_RP_ID=localhost                   # 换成你访问中枢用的域名（不含协议/端口）
ANOTIFY_RP_ORIGIN=http://localhost:8080   # 换成 https://<你访问中枢用的域名>
```

Passkey 的 RP 必须等于访问域名：`ANOTIFY_RP_ID=localhost` 只在 <http://localhost:8080> 上有效。

### 日常启动

```bash
make dev          # 起 server + cloudflared quick tunnel（随机 trycloudflare 域名），Ctrl-C 一起停
make dev-local    # 只起本地 server，不起 tunnel
```

`make dev` 做的事：读 `.env.local` → 确保 `web/*.html` → 检查端口 → 后台起 tunnel →
前台起 `go run ./cmd/server`（用 `web/` 源文件，改前端即时生效）。它默认走 **quick tunnel**
（随机域名，每次都会变，所以此时 Passkey 用不了，脚本会给出自动登录页）；要固定域名请配命名隧道，见下。

启动后：

- **本地**：<http://localhost:8080>
- 首页跳登录页 → 注册首个账号（首个用户自动成管理员）
- 想用密码登录？注册时直接选密码注册，或登录后在「安全与登录」页设置（Passkey 与密码两套模型并存）
- server 日志：`tail -f /tmp/anotify-dev.log`；tunnel 日志：`tail -f /tmp/anotify-tunnel.log`

| 命令 | 用途 |
| --- | --- |
| `make dev` | 开发：server + quick tunnel（随机域名） |
| `make dev-local` | 开发：只起本地，不起 tunnel |
| `make build` | 构建两个产品二进制：`anotify`（内嵌指纹前端）+ `anode`（节点） |
| `make test` | Go 单元测试 |
| `make ci` | PR 快门禁：契约 / 棘轮 / lint / 单测（不含 e2e） |
| `make pr-ready` | 推送前放行：`make ci` + 按改动选择的 e2e（与 GitHub PR 相同） |
| `make e2e` | 全量端到端测试（~57s，968 断言） |
| `make e2e-one S=auth_flow` | 只跑某个套件 |

### Cloudflare 命名隧道（用固定域名做 RP_ID）

用一个固定域名（而不是每次变的 trycloudflare URL）作 WebAuthn RP_ID，Passkey 就能重复使用。

```bash
cloudflared tunnel login                       # 浏览器授权（生成 ~/.cloudflared/cert.pem）
cloudflared tunnel create anotify              # 记住返回的 UUID
```

创建 `~/.cloudflared/config.yml`（替换 `<UUID>` 和 `<your-domain>`）：

```yaml
tunnel: <UUID>
credentials-file: /Users/<you>/.cloudflared/<UUID>.json

ingress:
  - hostname: <your-domain>
    service: http://localhost:8080
  - service: http_status:404
```

绑定 DNS，然后把 `.env.local` 的 RP 换成这个域名，用命名隧道启动：

```bash
cloudflared tunnel route dns anotify <your-domain>

ANOTIFY_TUNNEL=named ANOTIFY_TUNNEL_NAME=anotify make dev   # 改走命名隧道，而不是 quick tunnel
```

`ANOTIFY_TUNNEL=named` 会让 `scripts/dev.sh` 起 `cloudflared tunnel run anotify`（读上面的 `config.yml`），
并以 `ANOTIFY_RP_ORIGIN` 作为打印出来的访问地址（该变量没设时回退打印 `https://dev.openaaas.org`，
所以命名隧道要显式设它）。临时隧道（`cloudflared tunnel --url`）只适合一次性真机验证：
URL 每次都变，Passkey 随即失效。

### 测试

```bash
make ci                  # PR 快门禁：契约 + 棘轮 + lint + 前端 embed 产物 + 单测
make pr-ready            # 推送前放行：上面那条再加按改动选择的 e2e
make test                # Go 单元测试（独立于 e2e；默认不嵌入 dist）
make e2e                 # 全量端到端测试（~57s，并行，968 断言）
make e2e-one S=auth_flow # 只跑某个套件
make fe-clean            # 清掉 web/*.html 与 internal/server/dist（下次 make fe 从零重建）
make integration         # 集成测试（健康/缓存分级/鉴权矩阵）
node scripts/ws_test.mjs # WS 接收端（需 SEND_KEY）
go run ./cmd/devseed     # 播种测试用户 + Key + 会话
```

> e2e 体系详见 `E2E_TESTING.md`（17 套件、并行执行器、结构化 JSON 结果）。

#### 删掉/改名页面之后

`web/` 与 `internal/server/dist/` 都是 gitignore 的生成物，但**不能再靠手工清理**：

- `make fe` 会 prune 掉 `web/*.html` 与 `dist/` 里「本轮没有产出」的文件，并逐个打印删了什么；
- `make check-dist-fresh` 会点名 `dist/` 里任何「源已不存在」的残留并判红（不静默删除）；
- 要整份重置就 `make fe-clean`，然后 `make fe`。

### 架构

> v4 的权威定义是 `api/` 下五份 spec（agent / auth / events / ingress / resource），
> 文档页由 `make sitegen` 生成（访问 `/docs`）。下表是 v3 的扁平端点，部分已随 v4 资源面
> 退役（`/v1/notify`、`/v1/stream`、`/v1/notifications`），仅作历史对照。

| 端点 | 说明 |
| --- | --- |
| `POST /v1/auth/register[/options]` | Passkey 注册 |
| `POST /v1/auth/password/register` | 密码注册（用户名 + 密码） |
| `POST /v1/auth/login[/options]` | Passkey 登录 |
| `POST /v1/auth/password/login` | 密码登录（用户名 + 密码） |
| `GET/POST/DELETE /v1/auth/password` | 密码状态 / 设置 / 修改 / 移除（需会话） |
| `POST /v1/notify` | **已删除** —— v4 用 `POST /v1/namespaces/{namespace}/events`（Bearer Key，scope=notify:send） |
| `GET /v1/stream` | **已删除** —— v4 长连接见 `api/agent.yaml` 的节点流；控制台读事件流走 `GET /v1/console/events` |
| `GET/POST /v1/keys` | API Key 管理 |
| `GET /v1/notifications` | **已删除** —— v4 的事件流就是通知历史：`GET /v1/console/events` |

### Agent 上报示例（v4 事件入口）

`source` 必须是**已存在的源名**：先在控制台「源」页新建一个手动源（示例用 `agent`，
与 `docs.html#agent` 第 1 步一致），否则照抄下面的请求会得到 `404 source not found`。

```bash
curl -X POST https://你的域名/v1/namespaces/{namespace}/events \
  -H "Authorization: Bearer ant_live_..." \
  -H "Content-Type: application/json" \
  -d '{"source":"agent","type":"agent_done","id":"delivery-1","payload":{"repo":"acme/api"}}'
```

- **两个产品**：中枢 `anotify`（`cmd/server`：资源面 + 派发，**不执行能力**）
  与节点 `anode`（`cmd/anode`：`serve` / `install` / `emit`，真正跑能力的机器）
- **单二进制**：Go + `go:embed` 内嵌前端 + SQLite（纯 Go，无 CGO）
- **中枢不执行**：执行只发生在节点（契约机检：中枢侧不得 `os/exec`）
- **路径分离**：`/v1/*` 动态 API（no-store），静态资源走 CDN 缓存分级（哈希文件 immutable）

> v4 的行为与 API 以代码与 `api/` 下五份 spec 为准；v3 的 `cmd/agent` 与 Broker 抽象已退役（不保留兼容层）。

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `ANOTIFY_ADDR` | `:8080` | 监听地址 |
| `ANOTIFY_DB` | `./anotify.db` | SQLite 路径 |
| `ANOTIFY_STATIC` | 空(embed) | 本地静态目录（开发用 `./web`） |
| `ANOTIFY_RP_ID` | `localhost` | WebAuthn RP 域名（=访问域名） |
| `ANOTIFY_RP_ORIGIN` | `http://localhost:8080` | WebAuthn Origin（含协议）。**只有显式 `https://…` 时会话 Cookie 才带 `Secure`**；反代终止 TLS 时请把它写成 `https://…`，否则 Cookie 无 Secure（启动日志会有一条 `server.cookie.insecure` WARN） |
| `ANOTIFY_CDN_PREFIX` | 空 | CDN 前缀（生产静态加速） |
| `ANOTIFY_REGISTRATION` | `first-user-only` | 自助注册策略（#574）：`first-user-only` = 仅空库首个用户可注册（之后 403 `registration_closed`）；`open` = 任何人可注册（启动打 WARN，**公网部署勿用**）。`invite` 尚未实现，配了会拒绝启动 |

> 升级注意：默认值从「开放注册」变成 `first-user-only`，**已有用户的部署升级后注册会立刻关闭**。
> 想保持旧行为：`ANOTIFY_REGISTRATION=open`。当前状态可查 `GET /v1/auth/registration`。

## 文件结构

```
cmd/server/         单二进制入口
cmd/devseed/        测试播种工具
internal/
  store/            SQLite 数据访问 + schema
  auth/             Passkey(WebAuthn)/密码注册 + 密码(argon2id) + API Key(argon2id) + 会话
  api/              事件入口 + 资源路由（见 api/*.yaml）
  ws/               节点长连接与派发
  route/            事件 → 任务的路由与剪枝（共享纯逻辑）
  protocol/         中枢与节点之间的 wire 协议
  playbook/         预案解析/渲染/安装
  yamldoc/          YAML 文档层（单文档约束）
  server/           路由装配 + 静态资源(CDN 缓存分级) + embed
web/                前端（纯静态 HTML+Tailwind CDN+tokens.css）
scripts/hash.mjs    指纹脚本（content-hash + 引用改写 + manifest）
scripts/integration.sh / ws_test.mjs                 测试脚本
```

### 文档地图

| 文档 | 读者 | 内容 |
| --- | --- | --- |
| **[DEVELOPMENT.md](DEVELOPMENT.md)** | 开发者 / Agent | 架构决策、开发流程、测试体系、踩坑记录（上手必读） |
| **[AGENTS.md](AGENTS.md)** | 子 Agent | 工作约定、规范、陷阱 |
| **[docs/README.md](docs/README.md)** | 所有人 | 文档入口：权威在哪、哪些文档是快照、改行为的规矩 |
| **[E2E_TESTING.md](E2E_TESTING.md)** | 开发者 | 端到端测试体系（`make e2e` 固化门禁） |
| **[examples/playbooks/](examples/playbooks/)** | 使用者 | 可直接安装的 playbook 示例（事件 → 判定 → 告警/留证），含空环境落地步骤 |

## API（/v1）

> v4 的权威定义是 `api/` 下五份 spec（agent / auth / events / ingress / resource），
> 文档页由 `make sitegen` 生成（访问 `/docs.html`）。下表是 v3 的扁平端点，部分已随 v4 资源面
> 退役（`/v1/notify`、`/v1/stream`、`/v1/notifications`），仅作历史对照。

| 端点 | 说明 |
| --- | --- |
| `POST /v1/auth/register[/options]` | Passkey 注册 |
| `POST /v1/auth/password/register` | 密码注册（用户名 + 密码） |
| `POST /v1/auth/login[/options]` | Passkey 登录 |
| `POST /v1/auth/password/login` | 密码登录（用户名 + 密码） |
| `GET/POST/DELETE /v1/auth/password` | 密码状态 / 设置 / 修改 / 移除（需会话） |
| `POST /v1/notify` | **已删除** —— v4 用 `POST /v1/namespaces/{namespace}/events`（Bearer Key，scope=notify:send） |
| `GET /v1/stream` | **已删除** —— v4 长连接见 `api/agent.yaml` 的节点流；控制台读事件流走 `GET /v1/console/events` |
| `GET/POST /v1/keys` | API Key 管理 |
| `GET /v1/notifications` | **已删除** —— v4 的事件流就是通知历史：`GET /v1/console/events` |

> v3 的 `/v1/notify`（`title` / `agentState` / `deviceTags` 载荷）**已删除**：打过去是 404，
> 不是「旧行为还在」。上表里标了「已删除」的扁平端点同理；v3 的标签/级别投递规则只是历史说明。

## 环境变量

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `ANOTIFY_ADDR` | `:8080` | 监听地址 |
| `ANOTIFY_DB` | `./anotify.db` | SQLite 路径 |
| `ANOTIFY_STATIC` | 空(embed) | 本地静态目录（开发用 `./web`） |
| `ANOTIFY_RP_ID` | `localhost` | WebAuthn RP 域名（=访问域名） |
| `ANOTIFY_RP_ORIGIN` | `http://localhost:8080` | WebAuthn Origin（含协议） |
| `ANOTIFY_CDN_PREFIX` | 空 | CDN 前缀（生产静态加速） |

## 安全

- API Key **只存 argon2id 哈希**，明文仅创建时显示一次，scope 目前只有 `notify:send`（它护的是事件入口 `POST /v1/namespaces/{ns}/events`）
- Passkey(WebAuthn) 无密码；也可注册时选密码，或登录后在安全页设置密码作为第二套登录方式；会话 httpOnly Cookie
- **每个账号至少保留一种登录方式**：删除最后一个 Passkey 需先设置密码，移除密码需先有 Passkey
- **自助注册默认关闭**（#574）：`ANOTIFY_REGISTRATION` 默认 `first-user-only` —— 空库时首个注册者
  成为管理员，之后三条注册入口（Passkey 两跳 + 密码注册）一律 `403 registration_closed`。
  「已登录」是几乎所有写操作的唯一授权条件（含能力部署/触发执行/签发节点令牌），所以
  「谁能注册」必须有闸门；把实例隧道挂到公网前请确认这一项是默认值。
  - `*.db` / `.env.local` / `.env.dev` 已 gitignore，勿提交
