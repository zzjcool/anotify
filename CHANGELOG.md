# Changelog

本项目遵循 [Semantic Versioning](https://semver.org/lang/zh-CN/)。

本文件是**索引**，不是契约：每个版本一行（版本 → 一句话 → 取证快照）。行为与升级判据的权威依次是
代码与测试、`api/` 五份 OpenAPI、`docs/contracts/`（权威顺序见 [`docs/README.md`](docs/README.md) §1）。
写在这里的一句话不构成判据；要点都能顺着链接回到有执行者的那份文件或当时的取证报告。

## 未发布

环境变量收成一张生成表、高危操作的复核收成一道闸门、poll 源的 SSRF 与凭据主机授权、任务重跑继承
原 trace、自助注册默认关闭、节点任务 PATH 跟随服务用户的登录 shell。

升级前必读（各条的权威出处就是括号里那份文件）：

- **环境变量**：唯一清单是 [`README.md`](README.md) 的「环境变量」表（`make env-docs` 从
  `scripts/check-env-docs.mjs` 渲染）。`.env` 里的 `ANOTIFY_PORT` 改名为 `ANOTIFY_HOST_PORT`
  —— 它只影响 `docker-compose.yml` 的宿主端口映射，改名不改值即可。
- **认证与复核**：`api/auth.yaml` 是形状正本。重签恢复码、补建 Passkey、批准新设备三跳都要
  一个已有因子换来的复核材料；零因子账户的 `users.bootstrap_only` 与清标记 SQL 见
  [`docs/reports/upgrade-notes-unreleased.md`](docs/reports/upgrade-notes-unreleased.md)。
- **poll 源**：凭据能否出网由 `api/resource.yaml` 的 `allowedHosts` 决定（源的
  `config.secretAllowedHosts` 只能收窄）。迁移把存量凭据回填成空集合（fail closed），升级后要 admin
  显式声明才恢复外发。
- **自助注册**：`ANOTIFY_REGISTRATION` 默认 `first-user-only`；取值、默认值与启动日志见 README 表。
- **节点**：`anode install` 抓一次登录 shell 的 PATH 记进 `install.json`，重跑复用；换工具链用
  `anode path add` / `--refresh-path`（子命令与 flag 见 [`docs/anode-cli.md`](docs/anode-cli.md)）。
- **管理接口（破坏性 wire 变更）**：`GET /v1/admin/messages` 改名 `GET /v1/admin/events`
  （operationId `listAdminMessages` → `listAdminEvents`），响应体 `AdminEventList.messages` → `events`；
  `AdminSystemStats.messageCount` / `todayMessages` → `eventCount` / `todayEvents`。旧 JSON 键不再
  并存，直接读旧键的脚本要跟着改（形状正本见 [`api/auth.yaml`](api/auth.yaml)）；页面侧旧深链
  `message.html` 仍 301 到 `task.html`。

## v0.2.0 — 2026-11-03

UI v2、动效与加载态、可访问性、字体自托管与私有化部署时区修复的合并发布节点。
发布说明的取证快照：[`docs/reports/release-v0.2.0.md`](docs/reports/release-v0.2.0.md)。
