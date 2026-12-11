# Anotify

**[中文](README.md)** | [English](README.en.md)

Anotify 是自托管的工作编排。外部事件从**源**进来，中枢按你装好的链路生成任务，派到你自己的机器（**节点**）上执行**能力**。能力脚本做完，用 `anode emit` 把结果交给下一跳。全过程留在控制台：哪条事件、派了哪些任务、节点上的日志。

中枢是一个 Go 二进制加一份 SQLite。它接收、派发、留证，不在自己的进程里跑你的脚本。

## 一条链路长什么样

```
源（webhook / 定时 / 手动）
        │  事件
        ▼
     中枢 anotify
        │  按源的 targets、能力的 next 生成任务
        ▼
   节点 anode ── 跑这一跳的脚本
        │
        ├─ 不 emit ──► 链路到此结束
        └─ anode emit --to <下一跳> ──► 中枢再派下一跳
```

四个会反复出现的对象：

| 对象 | 是什么 |
| --- | --- |
| **命名空间** | 隔离边界。能力、源、任务都落在某一个命名空间里。 |
| **能力** | 一跳工作：参数、要跑的脚本、做完可以交给谁（`next`）。 |
| **源** | 事件入口。Webhook、定时或手动触发，并声明打到哪些能力。 |
| **节点** | 跑脚本的机器。中枢「节点」页登记后，用令牌把 `anode` 装上去。 |

**Playbook** 把一条链打包：若干能力、一个源、安装时要填的值。装一次得到一套可触发的实例；同一个包装多次，用不同的值，得到互不影响的几套。仓库里能直接装的例子在 [`examples/playbooks/`](examples/playbooks/)。

| 示例 | 做什么 |
| --- | --- |
| [`issue-fix`](examples/playbooks/issue-fix/README.md) | 投一个 issue 号：判断是否成立，成立则修改、提 PR、review，有问题再修。 |
| [`issue-solve`](examples/playbooks/issue-solve/README.md) | 只判断该不该动手，把可做的整理成交给执行体的工单。 |
| [`pr-triage-notify`](examples/playbooks/pr-triage-notify/README.md) | Webhook 进来后按改动量判定，高危告警，其余留证。 |

## 3 分钟跑起来

本机有 Docker 即可。镜像拉得到时不用 clone，也不用装 Go 或 Node。

```bash
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data \
  ghcr.io/zzjcool/anotify:latest
```

GHCR 包若还不是 public，拉取会 `unauthorized`。这时 clone 一次，在容器里构建（本机仍不需要 Go / Node）：

```bash
git clone --depth 1 https://github.com/zzjcool/anotify.git && cd anotify
docker build -t anotify .
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data anotify
```

打开 <http://localhost:8080>：

1. 注册第一个账号。**第一个用户自动成为管理员。** 用 Passkey，或用户名加密码。
2. 首页「从 0 到第一条事件」：**建一个源 → 建一个能力 → 登记一个节点。** 要跑现成的链，去 Playbook 页安装 [`examples/playbooks/`](examples/playbooks/) 里的包。
3. 在「源」页点「立即运行」，用该源配置的载荷发一条事件。

容器里 `ANOTIFY_RP_ID` 默认是 `localhost`，Passkey 只对 `localhost` 有效。手机或别人要访问，先做下一节。

停掉容器：`docker stop anotify && docker rm anotify`。数据在卷 `anotify-data` 里，`docker volume rm anotify-data` 才是清库。

备份/恢复/缩容有完整剧本：[`docs/backup-restore.md`](docs/backup-restore.md)——**停服整目录拷贝**是基线（只拷 `anotify.db` 会丢 `-wal` 里已提交的事务），恢复后用 `anotify db verify` 自检，盘满不变小则用 `anotify db compact`（需要 2× 空间 + 停机）。

## 部署到公网

Passkey 绑在域名上。`ANOTIFY_RP_ID` 必须等于你访问中枢用的域名（不含协议和端口），`ANOTIFY_RP_ORIGIN` 含协议。两个要一起改，否则注册和登录都会失败。

docker compose（配置好之后一条命令）：

```bash
cp .env.compose.example .env   # 把 ANOTIFY_RP_ID / ANOTIFY_RP_ORIGIN 改成你的域名
make up                        # docker compose up -d，从 GHCR 拉镜像
make down                      # 停掉并移除容器；SQLite 卷还在
```

`.env.compose.example` 里的 `notify.example.com` 是占位符。原样复制时 compose 不会拦你（变量不是空的），但中枢会以这个占位域名对外，Passkey 一定失败。先改成你自己的域名。

放在反向代理或 CDN 后面时：

- 不要改写或删掉中枢自己下发的响应头：`Content-Security-Policy`、`X-Frame-Options`、`X-Content-Type-Options`、`Referrer-Policy`、`Permissions-Policy`。HTTPS 部署还会多一个 `Strict-Transport-Security`。在 nginx 或 CDN 上再写一份，两份会漂移。
- `ANOTIFY_RP_ORIGIN` 必须写成公网实际访问的地址。TLS 在反代上终结，进程看不到 `r.TLS`。这个变量同时决定会话 Cookie 是否带 `Secure`，以及要不要下发 HSTS。只有值是显式的 `https://…` 时 Cookie 才带 `Secure`；写成 `http://` 时启动日志会有一条 `server.cookie.insecure`。

自己接反向代理或隧道时：

```bash
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data \
  -e ANOTIFY_RP_ID=notify.example.com \
  -e ANOTIFY_RP_ORIGIN=https://notify.example.com \
  ghcr.io/zzjcool/anotify:latest
```

镜像是 `ghcr.io/zzjcool/anotify`。推送 `main` 会构建 `latest` 和 `sha-<短哈希>`；打 `v*` tag 再出版本号 tag（`.github/workflows/docker.yml`）。拉取受限时把 compose 的 `image:` 换成 `build: .`，或在本机 `make docker`。

## 把事件送进来

两种入口，回执同一形状。

**Webhook。** 建源时拿到的 URL 里带 token，token 就是凭据，请求本身不再带登录：

```bash
curl -X POST https://你的域名/v1/hooks/<token> \
  -H "Content-Type: application/json" \
  -d '{"payload":{"issue":649}}'
```

**API Key。** 在「API Keys」页新建一把 `notify:send` 的 Key（前缀 `ant_send_`，明文只显示一次）：

```bash
curl -X POST https://你的域名/v1/namespaces/{namespace}/events \
  -H "Authorization: Bearer ant_send_..." \
  -H "Content-Type: application/json" \
  -d '{"source":"github","type":"pull_request.opened","id":"pr-1234-opened","payload":{"pr":1234,"repo":"acme/api"}}'
```

- `source` 是命名空间里的源名。`type` 省略时用源名。
- `id` 是这条投递的幂等键：同一源、保留窗口内，相同 `id` 只收一次（回执 `duplicate: true`，不再派发）。窗口外的同名 `id` 按新事件收。去重范围是命名空间 + 源 + `id`，跨源不去重。
- `payload` 是任意 JSON 对象，盖住源配置里的打底载荷，不做深合并。

字段和错误码的正本是 [`api/ingress.yaml`](api/ingress.yaml)。控制台 `/docs.html` 是同一份契约生成的阅读页。

## 节点

真正执行能力的是 `anode`。在控制台登记节点后，页面给出这一条（令牌明文只显示一次）：

```bash
curl -fsSL https://<hub-domain>/install-anode.sh | sh -s -- \
  --name node-a --server https://<hub-domain> --token <node-token>
```

`--token` 会留在 shell 历史里。长期使用换成 0600 文件：`--token-file /root/anode.token`。两个只能给一个。

脚本下载二进制并校验 sha256，用 `anode serve --check` 预检令牌，再 `anode install` 落盘、安装 systemd 服务。命令里不用写 `sudo`，脚本自己从终端提权。装完后控制台「节点」页应显示在线。

- 升级：重跑同一条命令（沿用现有 `anode.yaml`，换二进制并重启）。
- 卸载：`sh install-anode.sh --uninstall`（默认连配置一起删；`--keep-config` 保留配置，`--purge` 连数据目录）。
- 下载顺序、服务模式、预检失败怎么看：[`docs/anode-install.md`](docs/anode-install.md)。

不用安装脚本、自己管二进制时：

```bash
make anode
./anode install --name node-a --server wss://<hub-domain> --token-file /root/anode.token
./anode serve --config /etc/anode/anode.yaml --data /var/lib/anode
```

`anode install` 只落盘：不注册节点、不签发令牌、不调用 `systemctl`。令牌在中枢登记节点之后签发。三个子命令的 flag 见 [`docs/anode-cli.md`](docs/anode-cli.md)。

能力脚本里把这一跳的产物交给下游（0 次 emit 表示链路到此结束，这是合法结果）：

```bash
anode emit --to <下一跳能力名> --data '{"ok":true}'
```

## 参与开发

架构、测试和已经定过的坑在 [`DEVELOPMENT.md`](DEVELOPMENT.md)。文档从哪份读起见 [`docs/README.md`](docs/README.md)。

```bash
cp .env.example .env.local
make dev-local    # 只在本机起中枢，http://localhost:8080
make dev          # 同时按 .env.local 起 cloudflared
make pr-ready     # 推送前的放行：make ci，再加这次改动选中的 e2e
```

`.env.local` 里 Passkey 相关的两个值要和你打开页面的地址一致：`ANOTIFY_RP_ID=localhost` 只在 <http://localhost:8080> 上有效。

## 环境变量

中枢的全部配置变量都在下面这张表里 —— 表是唯一清单：代码 / `.env*.example` / dev 脚本 / `docker-compose*.yml` / README 正文里出现一个表里没有的 `ANOTIFY_*`，`make ci` 都会打回（退役的旧名另记在 `RETIRED` 台账里，只能出现在「升级注意」这类叙述里）。表格由 `scripts/check-env-docs.mjs` 的数据表渲染，改完跑 `make env-docs` 重新生成。

<!-- env-docs:start -->
| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `ANOTIFY_ADDR` | `:8080` | 中枢监听地址。容器内固定 8080，改它不会改宿主端口映射（那是 `ANOTIFY_HOST_PORT`） |
| `ANOTIFY_DB` | `./anotify.db` | SQLite 文件路径；同目录下的 artifacts/ 是产物托管根（见 `ANOTIFY_ARTIFACT_SPOOL_DIR`） |
| `ANOTIFY_DB_MAX_CONNS` | `8` | SQLite 连接池上限；`:memory:` 恒为 1，非法值回落到 8（不静默改成「不限」） |
| `ANOTIFY_STATIC` | 空（用内嵌前端） | 开发时设为 `./web`，改页面不用重新打包 |
| `ANOTIFY_CDN_PREFIX` | 空 | 静态资源的 CDN 前缀 |
| `ANOTIFY_RP_ID` | `localhost` | WebAuthn 的 RP 域名（不含协议/端口），必须等于访问用的域名 |
| `ANOTIFY_RP_ORIGIN` | `http://localhost:8080` | WebAuthn 的 Origin（含协议）；与真实访问地址不一致时 Passkey 注册直接失败 |
| `ANOTIFY_RP_DISPLAY` | `Anotify` | 登录对话框显示的服务名 |
| `ANOTIFY_REGISTRATION` | `first-user-only` | 自助注册。`first-user-only`：只有空库的首个用户能注册（之后入口 403 `registration_closed`）；`open`：任何人可注册，启动打 WARN，公网不要用；`invite` 尚未实现，配了拒绝启动。当前策略看 `GET /v1/auth/registration` |
| `ANOTIFY_TRUST_PROXY` | 空（不信任） | 非空即信任 `X-Forwarded-For` / `X-Forwarded-Proto`；只有部署在反向代理之后才该开 |
| `ANOTIFY_POLL_ALLOW_PRIVATE` | 空（不放开） | poll 源的回环逃生口（#620）：只认 `1`/`true`/`on`/`yes`，其它取值启动即拒；开了才允许 `kind: poll` 请求 `127.0.0.0/8` 与 `::1`（启动打 WARN）。`https://` 的私网目标与其它内网段永远拒 |
| `ANOTIFY_LOG_LEVEL` | `info` | 日志级别（`debug`/`info`/`warn`/`error`）；非法值回退 `info` 并打 WARN |
| `ANOTIFY_LOG_FORMAT` | `json` | 日志格式（`json`/`text`）；非法值回退 `json` 并打 WARN |
| `ANOTIFY_PPROF` | 空（关） | pprof 端点（#624）：`1`/`true`/`on`/`yes` = 开；`0`/`false`/`no`/`off`/空 = 关；其它取值启动即拒（拼错不静默当关） |
| `ANOTIFY_PPROF_ADDR` | `127.0.0.1:6060` | pprof 监听地址；不要挂公网 |
| `ANOTIFY_METRICS_TOKEN` | 空（只放行回环来源） | `/metrics` 的 Bearer token（#1173）：默认只允许回环来源读取（正文含节点标识）；跨机/容器外剪取时设它，并在 scraper 上带 `Authorization: Bearer <token>` |
| `ANOTIFY_BOOT_ID` | 空（启动时随机 16 位十六进制） | 本次启动的身份标识（内部用）；只有需要跨重启保持同一身份时才固定它 |
| `ANOTIFY_SESSION_CACHE_TTL` | 空（10s） | 会话校验结果的进程内缓存（#241）：`off`/`false`/`disable`/`-1` = 关缓存，纯数字按秒，非法值回落默认 |
| `ANOTIFY_APIKEY_CACHE_TTL` | 空（60s） | API Key 校验缓存（#227）：取值语义同 `ANOTIFY_SESSION_CACHE_TTL`；关掉之后每个请求都走完整校验并写 last_used_at |
| `ANOTIFY_LEASE_TTL` | `180s` | 租约时长（#661）：接受 `180s`/`3m`/`180`（纯数字按秒）；低于协议下限或与续租间隔（20s）不成比例启动即拒。调小会让抽一下的隧道直接判失联 |
| `ANOTIFY_MAX_HOPS` | `16` | 派发跳数上限（CONTRACT.md A7）：本次要建的任务深度（`tasks.parent_task_id` 祖先链长，根 = 1）≥ 它就剪成 `pruned/max_hops`；非正整数启动即拒 |
| `ANOTIFY_TRACE_TASK_BUDGET` | `512` | 单 trace 任务总数上限（A7）：同 trace **已存在**任务数 ≥ 它就剪成 `pruned/budget`（与 hop 同时命中只记 hop）；非正整数启动即拒 |
| `ANOTIFY_EVENT_RETENTION_DAYS` | `30` | events 保留天数（#229）：`0` = 永久保留（磁盘随写入线性增长，启动打 WARN）；只在空库首次启动播种，之后改保留期走 `PUT /v1/system/config`，env 已被忽略时启动打 WARN |
| `ANOTIFY_PENDING_MAX_AGE_SEC` | `120` | 派发背压（#228）：最老的 pending 任务等待超过它就对新事件入口回 `503` + `Retry-After`；`0` = 不启用 |
| `ANOTIFY_STATS_INTERVAL_SEC` | 空（6h） | SQLite 统计维护周期（#265）：`0`/负数 = 禁用周期维护（启动时仍会补一次缺失统计），不设/非数字 = 6h；上限 7 天 |
| `ANOTIFY_ARTIFACT_SPOOL_DIR` | 空（DB 同目录 artifacts/） | 产物字节托管根；指到一个会被清理的目录等于丢运行产物 |
| `ANOTIFY_ARTIFACT_GC_INTERVAL_SEC` | `300` | 产物字节 GC 周期：`0`/负数 = 禁用 |
| `ANOTIFY_CAPABILITY_GC_INTERVAL_SEC` | `3600` | 已删能力（tombstone）的物理回收周期（issue 003）：`0`/负数 = 禁用（只增不减，禁用后重启也不补扫） |
| `ANOTIFY_UPGRADE_STUCK_SEC` | `60` | 节点升级宽限期（#863）：`1..3600` 秒，超时判「替换完没重启」，非法值启动即拒 |
| `ANOTIFY_HOOK_RATE_PER_MIN` | `600` | hooks 入口每 token 每分钟限额（#245）：负数或 `off`/`false`/`disable` = 关闭该维度，非法值回落默认 |
| `ANOTIFY_HOOK_RATE_PER_IP_PER_MIN` | `1200` | hooks 入口每 IP 每分钟限额：取值语义同 `ANOTIFY_HOOK_RATE_PER_MIN` |
| `ANOTIFY_AGENT_BIN` | `/app/anode` | 镜像内自带的 anode 二进制路径（节点升级源就分发它）；指向不存在/不可读的文件时下载端点回 501 |
| `ANOTIFY_HOST_PORT` | `8080` | 只影响 `docker-compose.yml` 的宿主端口映射；容器内固定 8080，服务端不读它 |
| `ANOTIFY_DEV_PORT` | `8080` | 只影响 `docker-compose.dev.yml` 的开发容器端口映射，服务端不读它 |
| `ANOTIFY_DEV_BIND` | `127.0.0.1` | 开发容器的绑定地址（`0.0.0.0` 可局域网直连），服务端不读它 |
| `ANOTIFY_DEV_PPROF_PORT` | `6060` | 只影响 `docker-compose.dev.yml` 里 pprof 的**宿主**端口映射（容器内固定 6060）；服务端不读它，改服务端监听地址用 `ANOTIFY_PPROF_ADDR` |
| `ANOTIFY_DEV_USER` | `demo` | `make dev-seed` / `make dev-demo` 播种的开发账号用户名 |
| `ANOTIFY_DEMO_SEC` | `30` | `make dev` 示例节点保持在线的秒数上限（链跑完会提前退出） |
| `ANOTIFY_TUNNEL` | `quick` | `make dev` / `make mock` 的隧道模式：`quick`（默认）= trycloudflare 随机域名；`named` = 命名 tunnel（需 `ANOTIFY_TUNNEL_NAME`，事先 `cloudflared login` + `tunnel create` + DNS）；`NO_TUNNEL=1` 覆盖成不起隧道，其它取值按 `quick` 处理 |
| `ANOTIFY_TUNNEL_NAME` | `anotify` | `ANOTIFY_TUNNEL=named` 时跑的命名 tunnel（`cloudflared tunnel run <name>`） |
<!-- env-docs:end -->

升级注意：默认从「谁都能注册」收成 `first-user-only`。已经有用户的实例升级之后，注册会立刻关闭。要保持旧行为，设 `ANOTIFY_REGISTRATION=open`。

升级注意（端口）：`.env` 里的 `ANOTIFY_PORT` 改名为 `ANOTIFY_HOST_PORT`（#943）。旧名只有 `docker-compose.yml` 的宿主端口映射读、服务端从来不读；如果 `.env` 里继续留着旧名，映射会回落到 8080 —— 原来对外 9090 的实例会换端口（可能撞端口，也可能与 `ANOTIFY_RP_ORIGIN` 对不上）。升级时把旧名改成 `ANOTIFY_HOST_PORT`，值不用变。

## 安全

- API Key 只存 argon2id 哈希。明文在创建时出现一次。现在的 scope 是 `notify:send`，保护的是 `POST /v1/namespaces/{namespace}/events`。
- 登录可以是 Passkey，也可以是密码。会话在 httpOnly Cookie 里。每个账号至少留一种登录方式：删掉最后一把 Passkey 之前要先设密码，去掉密码之前要先有 Passkey。
- 自助注册默认只放行空库的第一个用户（`ANOTIFY_REGISTRATION=first-user-only`）。已登录几乎是所有写操作的门槛，包括部署能力、触发执行、签发节点令牌。把实例挂到公网之前确认这项仍是默认值。
- 运维面只有两条裸挂载（不在五份 spec 里）：`/readyz` 是就绪探针（DB / schema / 产物池 / 后台 `PRAGMA quick_check` 四项具名判据，任一项不过才 503），带 600/min/IP 限流 + 2 并发闸；`/metrics` 是 Prometheus 文本格式，正文含节点标识（`anotify_ws_session_total{node=…}`），所以默认**只放行回环来源**，跨机或容器外剪取要设 `ANOTIFY_METRICS_TOKEN` 并在 scraper 上带 `Authorization: Bearer <token>`（同 #624 对 pprof 的判定：`ANOTIFY_ADDR` 默认全接口，运维面不能裸挂）。`/health` 仍是零成本的静态 body，容器 healthcheck 打它不受影响；pprof 走独立监听 `ANOTIFY_PPROF_ADDR`。
- `*.db`、`.env.local`、`.env.dev` 不入库。

许可：MIT。
