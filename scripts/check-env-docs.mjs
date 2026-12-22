#!/usr/bin/env node
import { promises as fs } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { runsAsMain } from "./lib/direct-run.mjs";

/** 环境变量清单核对（#943）
 *
 * 拦的事故
 *   `ANOTIFY_*` 没有单一清单：README 一张表、DEVELOPMENT.md 「见 README」之后又给一张
 *   只列容量变量的表、`.env.example` / `.env.compose.example` 各是一份独立清单，四份
 *   成员两两不相等。实测 `ANOTIFY_DB_MAX_CONNS` / `ANOTIFY_LEASE_TTL` / `ANOTIFY_LOG_LEVEL`
 *   / `ANOTIFY_SESSION_CACHE_TTL` / `ANOTIFY_ARTIFACT_GC_INTERVAL_SEC` 等在四份文档里
 *   一次都没出现 —— 想调租约时长只能在 docs/reports/ 的历史叙述里考古；调反方向就是
 *   #849 那种「长任务被回收」的现场。反方向同样在坏：`.env.compose.example` 教用户
 *   `ANOTIFY_PORT=9090`，而服务端根本不读它（只有 docker-compose.yml 拿它做宿主端口
 *   映射），于是容器内仍是 8080、RP_ORIGIN 与实际访问地址对不上、Passkey 注册直接失败；
 *   DEVELOPMENT.md 还写着 `ANOTIFY_RUNS_RETENTION_DAYS` / `ANOTIFY_RUNS_MAX_COUNT` 两个
 *   v4 代码里已经不存在的变量（v4 的 resultstore 没有按天数/条数的保留期配置）。
 *   这些都不是「写错了一个字」，而是**同一份事实有四个没有执行者的副本**。
 *
 * 判据（两个方向都判，白名单带理由、过期即红）
 *   ① CODE_UNDOCUMENTED：`internal/**`、`cmd/server/**`、`cmd/anode/**` 里作为**完整
 *      字符串字面量**出现的 `ANOTIFY_<名字>` 必须落在 `ENV_DOCS`（进 README 表）或
 *      `INJECTED`（节点执行期由中枢注入、不是部署配置，每条带 why）里。
 *      名字末尾是 `_` 的字面量（`"ANOTIFY_"`、`"ANOTIFY_PARAM_"`）是拼接前缀，不是变量名，跳过。
 *   ② DOC_STALE：`ENV_DOCS` / `INJECTED` 的每一条都必须在它声明的出处真的被读：
 *      `hub` → 上面的 Go 面；`compose` → `docker-compose*.yml`；`dev` → `scripts/dev.sh`
 *      与 `scripts/mock.sh`。白名单与表格条目过期（读的代码删了、变量改名了）就红 ——
 *      否则表里会继续长「文档上能配、实际没人读」的幽灵变量。
 *   ③ TEMPLATE_UNDOCUMENTED：三份 `.env*.example` 里**未注释的赋值**必须是 README 表的
 *      一行。模板是用户 `cp` 之后直接信的东西，少一行就等于教人配一个查不到的名字。
 *   ④ README_DRIFT：README 的 `<!-- env-docs:start -->` … `<!-- env-docs:end -->` 块
 *      必须与 `renderTable(ENV_DOCS)` 逐字节一致（`--update` 重写它，见 `make env-docs`）。
 *      手改表格会立刻被这条挡回，从而保证「README 的表格 = 本文件的数据」只有一条写路径。
 *   ⑤ DEFAULT_DRIFT：`config.go` 里 `get("NAME", "字面量")` 形式的默认值必须与表格的
 *      「默认」列一致（字面量为空串时表格写「空…」开头）。常量形式（`defaultEventRetentionDays`
 *      这类）落在 #943 的后续范围：静态解析一层常量会引入「解析失败 = 静默通过」，
 *      宁可少判一类，也要让判据每次都真的执行。
 *   ⑥ 反假绿：Go 扫面少于 `FLOORS.hub` 个名字、表格少于 `FLOORS.rows` 行、模板少于
 *      `FLOORS.templates` 份、README 找不到标记块 —— 一律 exit 2（「绿」与「没检查」不能同形）。
 *   ⑦ SCRIPT_UNDOCUMENTED（反方向）：`scripts/dev.sh` / `scripts/mock.sh` / `Makefile` /
 *      `docker-compose*.yml` 里出现的 `ANOTIFY_<名字>` 必须落在 `ENV_DOCS`、`INJECTED`、
 *      `RETIRED` 或 `TOOLING`（打包管道，每条带 why）里。只做「表 → 出处有人读」会漏掉
 *      新增的旋钮：它确实被 dev 脚本 / compose 读，但没进表（`ANOTIFY_DEV_PPROF_PORT` 即此类）。
 *   ⑧ RETIRED_LIVE：`RETIRED` 登记的是已退役的旧名字（改名/删除，每条带 why）。它们
 *      **不许**再被代码读、也不许回到表里 —— 否则退役台账就变成了第二份配置说明。
 *
 * 用法
 *   node scripts/check-env-docs.mjs               # 体检（make ci 用）；有 findings ⇒ exit 1
 *   node scripts/check-env-docs.mjs --update      # 按 ENV_DOCS 重写 README 的表格块
 *   node scripts/check-env-docs.mjs --self-test   # 判据自身的红/绿双侧自证（内存 fixture）
 *   node scripts/check-env-docs.mjs --report      # 只列 findings，不判红，exit 0
 *   退出码：0 = 通过 / 1 = 有 findings / 2 = 用法或环境问题（含检查面不足）
 *
 * 边界（明确不做）
 *   · `ENV_DOCS` 的「说明」列是散文：本脚本保证**名字集合**与出处，不保它说得对。
 *   · `Makefile` 里的构建期变量（`ANOTIFY_VERSION` / `ANOTIFY_GIT_SHA` / `ANOTIFY_BUILT_AT`
 *     / `ANOTIFY_BIN`）是打包管道，不是自托管配置：它们落在 `TOOLING` 白名单里，不进 README。
 *   · 节点（`cmd/anode`）目前没有任何 `ANOTIFY_*` 部署变量（v4 的 resultstore 不按 env 配
 *     保留期）；扫面里留着这条路径，是为了它将来加变量时同一份判据就生效。
 */
export const TABLE_START = "<!-- env-docs:start -->";
export const TABLE_END = "<!-- env-docs:end -->";
export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

export const CODES = {
	CODE_UNDOCUMENTED: "CODE_UNDOCUMENTED",
	DOC_STALE: "DOC_STALE",
	TEMPLATE_UNDOCUMENTED: "TEMPLATE_UNDOCUMENTED",
	README_DRIFT: "README_DRIFT",
	DEFAULT_DRIFT: "DEFAULT_DRIFT",
	SCRIPT_UNDOCUMENTED: "SCRIPT_UNDOCUMENTED",
	RETIRED_LIVE: "RETIRED_LIVE",
	SURFACE_EMPTY: "SURFACE_EMPTY",
};

export const GO_SURFACES = { hub: ["internal", "cmd/server"], node: ["cmd/anode"] };
export const TEMPLATES = [".env.example", ".env.compose.example", ".env.dev.example"];
export const COMPOSE_FILES = ["docker-compose.yml", "docker-compose.dev.yml"];
export const DEV_SCRIPTS = ["scripts/dev.sh", "scripts/mock.sh"];
export const MAKEFILE = "Makefile";
export const FLOORS = { hub: 20, rows: 20, templates: 2, dev: 3, makefile: 3, compose: 8 };

export const ENV_DOCS = [
	{
		name: "ANOTIFY_ADDR",
		def: ":8080",
		desc: "中枢监听地址。容器内固定 8080，改它不会改宿主端口映射（那是 `ANOTIFY_HOST_PORT`）",
		origin: "hub",
	},
	{
		name: "ANOTIFY_LOCAL_SOCKET",
		def: "空（`<ANOTIFY_DB 目录>/anotify.sock`）",
		desc: "本地 Unix socket 路径（0660，访问者等同管理员）；`-`/空禁用；不得是网络地址",
		origin: "hub",
	},
	{
		name: "ANOTIFY_DB",
		def: "./anotify.db",
		desc: "SQLite 文件路径；同目录下的 artifacts/ 是产物托管根（见 `ANOTIFY_ARTIFACT_SPOOL_DIR`）",
		origin: "hub",
	},
	{
		name: "ANOTIFY_DB_MAX_CONNS",
		def: "8",
		desc: "SQLite 连接池上限；`:memory:` 恒为 1，非法值回落到 8（不静默改成「不限」）",
		origin: "hub",
	},
	{
		name: "ANOTIFY_STATIC",
		def: "空（用内嵌前端）",
		desc: "开发时设为 `./web`，改页面不用重新打包",
		origin: "hub",
	},
	{
		name: "ANOTIFY_CDN_PREFIX",
		def: "空",
		desc: "静态资源的 CDN 前缀",
		origin: "hub",
	},
	{
		name: "ANOTIFY_RP_ID",
		def: "localhost",
		desc: "WebAuthn 的 RP 域名（不含协议/端口），必须等于访问用的域名",
		origin: "hub",
	},
	{
		name: "ANOTIFY_RP_ORIGIN",
		def: "http://localhost:8080",
		desc: "WebAuthn 的 Origin（含协议）；与真实访问地址不一致时 Passkey 注册直接失败",
		origin: "hub",
	},
	{
		name: "ANOTIFY_RP_DISPLAY",
		def: "Anotify",
		desc: "登录对话框显示的服务名",
		origin: "hub",
	},
	{
		name: "ANOTIFY_REGISTRATION",
		def: "first-user-only",
		desc: "自助注册。`first-user-only`：仅空库首个用户可注册（之后 403 `registration_closed`）；`open`：任何人可注册（公网勿用）；`invite` 未实现",
		origin: "hub",
	},
	{
		name: "ANOTIFY_TRUST_PROXY",
		def: "空（不信任）",
		desc: "非空即信任 `X-Forwarded-For` / `X-Forwarded-Proto`；只有部署在反向代理之后才该开",
		origin: "hub",
	},
	{
		name: "ANOTIFY_POLL_ALLOW_PRIVATE",
		def: "空（不放开）",
		desc: "poll 源的回环逃生口（#620）：只认 `1`/`true`/`on`/`yes`，其它取值启动即拒；开了才允许 `kind: poll` 请求 `127.0.0.0/8` 与 `::1`（启动打 WARN）。`https://` 的私网目标与其它内网段永远拒",
		origin: "hub",
	},
	{
		name: "ANOTIFY_LOG_LEVEL",
		def: "info",
		desc: "日志级别（`debug`/`info`/`warn`/`error`）；非法值回退 `info` 并打 WARN",
		origin: "hub",
	},
	{
		name: "ANOTIFY_LOG_FORMAT",
		def: "json",
		desc: "日志格式（`json`/`text`）；非法值回退 `json` 并打 WARN",
		origin: "hub",
	},
	{
		name: "ANOTIFY_PPROF",
		def: "空（关）",
		desc: "pprof 端点（#624）：`1`/`true`/`on`/`yes` = 开；`0`/`false`/`no`/`off`/空 = 关；其它取值启动即拒（拼错不静默当关）",
		origin: "hub",
	},
	{
		name: "ANOTIFY_PPROF_ADDR",
		def: "127.0.0.1:6060",
		desc: "pprof 监听地址；不要挂公网",
		origin: "hub",
	},
	{
		name: "ANOTIFY_METRICS_TOKEN",
		def: "空（只放行回环来源）",
		desc: "`/metrics` 的 Bearer token（#1173）：默认只允许回环来源读取（正文含节点标识）；跨机/容器外剪取时设它，并在 scraper 上带 `Authorization: Bearer <token>`",
		origin: "hub",
	},
	{
		name: "ANOTIFY_BOOT_ID",
		def: "空（启动时随机 16 位十六进制）",
		desc: "本次启动的身份标识（内部用）；只有需要跨重启保持同一身份时才固定它",
		origin: "hub",
	},
	{
		name: "ANOTIFY_SESSION_CACHE_TTL",
		def: "空（10s）",
		desc: "会话校验结果的进程内缓存（#241）：`off`/`false`/`disable`/`-1` = 关缓存，纯数字按秒，非法值回落默认",
		origin: "hub",
	},
	{
		name: "ANOTIFY_APIKEY_CACHE_TTL",
		def: "空（60s）",
		desc: "API Key 校验缓存（#227）：取值语义同 `ANOTIFY_SESSION_CACHE_TTL`；关掉之后每个请求都走完整校验并写 last_used_at",
		origin: "hub",
	},
	{
		name: "ANOTIFY_LEASE_TTL",
		def: "180s",
		desc: "租约时长（#661）：接受 `180s`/`3m`/`180`（纯数字按秒）；低于协议下限或与续租间隔（20s）不成比例启动即拒。调小会让抽一下的隧道直接判失联",
		origin: "hub",
	},
	{
		name: "ANOTIFY_MAX_HOPS",
		def: "16",
		desc: "派发跳数上限（CONTRACT.md A7）：本次要建的任务深度（`tasks.parent_task_id` 祖先链长，根 = 1）≥ 它就剪成 `pruned/max_hops`；非正整数启动即拒",
		origin: "hub",
	},
	{
		name: "ANOTIFY_TRACE_TASK_BUDGET",
		def: "512",
		desc: "单 trace 任务总数上限（A7）：同 trace **已存在**任务数 ≥ 它就剪成 `pruned/budget`（与 hop 同时命中只记 hop）；非正整数启动即拒",
		origin: "hub",
	},
	{
		name: "ANOTIFY_EVENT_RETENTION_DAYS",
		def: "30",
		desc: "events 保留天数（#229）：`0` = 永久保留（磁盘随写入线性增长，启动打 WARN）；只在空库首次启动播种，之后改保留期走 `PUT /v1/system/config`，env 已被忽略时启动打 WARN",
		origin: "hub",
	},
	{
		name: "ANOTIFY_PENDING_MAX_AGE_SEC",
		def: "120",
		desc: "派发背压（#228）：最老的 pending 任务等待超过它就对新事件入口回 `503` + `Retry-After`；`0` = 不启用",
		origin: "hub",
	},
	{
		name: "ANOTIFY_STATS_INTERVAL_SEC",
		def: "空（6h）",
		desc: "SQLite 统计维护周期（#265）：`0`/负数 = 禁用周期维护（启动时仍会补一次缺失统计），不设/非数字 = 6h；上限 7 天",
		origin: "hub",
	},
	{
		name: "ANOTIFY_ARTIFACT_SPOOL_DIR",
		def: "空（DB 同目录 artifacts/）",
		desc: "产物字节托管根；指到一个会被清理的目录等于丢运行产物",
		origin: "hub",
	},
	{
		name: "ANOTIFY_ARTIFACT_GC_INTERVAL_SEC",
		def: "300",
		desc: "产物字节 GC 周期：`0`/负数 = 禁用",
		origin: "hub",
	},
	{
		name: "ANOTIFY_CAPABILITY_GC_INTERVAL_SEC",
		def: "3600",
		desc: "已删能力（tombstone）的物理回收周期（issue 003）：`0`/负数 = 禁用（只增不减，禁用后重启也不补扫）",
		origin: "hub",
	},
	{
		name: "ANOTIFY_UPGRADE_STUCK_SEC",
		def: "60",
		desc: "节点升级宽限期（#863）：`1..3600` 秒，超时判「替换完没重启」，非法值启动即拒",
		origin: "hub",
	},
	{
		name: "ANOTIFY_HOOK_RATE_PER_MIN",
		def: "600",
		desc: "hooks 入口每 token 每分钟限额（#245）：负数或 `off`/`false`/`disable` = 关闭该维度，非法值回落默认",
		origin: "hub",
	},
	{
		name: "ANOTIFY_HOOK_RATE_PER_IP_PER_MIN",
		def: "1200",
		desc: "hooks 入口每 IP 每分钟限额：取值语义同 `ANOTIFY_HOOK_RATE_PER_MIN`",
		origin: "hub",
	},
	{
		name: "ANOTIFY_AGENT_BIN",
		def: "/app/anode",
		desc: "镜像内自带的 anode 二进制路径（节点升级源就分发它）；指向不存在/不可读的文件时下载端点回 501",
		origin: "hub",
	},
	{
		name: "ANOTIFY_HOST_PORT",
		def: "8080",
		desc: "只影响 `docker-compose.yml` 的宿主端口映射；容器内固定 8080，服务端不读它",
		origin: "compose",
	},
	{
		name: "ANOTIFY_DEV_PORT",
		def: "8080",
		desc: "只影响 `docker-compose.dev.yml` 的开发容器端口映射，服务端不读它",
		origin: "compose",
	},
	{
		name: "ANOTIFY_DEV_BIND",
		def: "127.0.0.1",
		desc: "开发容器的绑定地址（`0.0.0.0` 可局域网直连），服务端不读它",
		origin: "compose",
	},
	{
		name: "ANOTIFY_DEV_PPROF_PORT",
		def: "6060",
		desc: "只影响 `docker-compose.dev.yml` 里 pprof 的**宿主**端口映射（容器内固定 6060）；服务端不读它，改服务端监听地址用 `ANOTIFY_PPROF_ADDR`",
		origin: "compose",
	},
	{
		name: "ANOTIFY_DEV_USER",
		def: "demo",
		desc: "`make dev-seed` / `make dev-demo` 播种的开发账号用户名",
		origin: "dev",
	},
	{
		name: "ANOTIFY_DEMO_SEC",
		def: "30",
		desc: "`make dev` 示例节点保持在线的秒数上限（链跑完会提前退出）",
		origin: "dev",
	},
	{
		name: "ANOTIFY_TUNNEL",
		def: "quick",
		desc: "`make dev` / `make mock` 隧道模式：`quick` = trycloudflare 随机域名；`named` = 命名 tunnel（需 `ANOTIFY_TUNNEL_NAME`）；`NO_TUNNEL=1` 不起隧道，其它按 `quick`",
		origin: "dev",
	},
	{
		name: "ANOTIFY_TUNNEL_NAME",
		def: "anotify",
		desc: "`ANOTIFY_TUNNEL=named` 时跑的命名 tunnel（`cloudflared tunnel run <name>`）",
		origin: "dev",
	},
];

export const RETIRED = [
	{
		name: "ANOTIFY_PORT",
		why: "改名成 ANOTIFY_HOST_PORT（#943）：旧名只有 docker-compose 的宿主端口映射读、服务端从来不读，叫 PORT 被当成服务端口改在容器内不生效",
	},
];

export const TOOLING = [
	{ name: "ANOTIFY_BIN", why: "`make ci` 里的 harness 自测（scripts/e2e/harness_selftest.mjs）与 e2e `run_all.sh` 用的中枢二进制路径，不是部署配置" },
	{ name: "ANOTIFY_VERSION", why: "打包管道注入的版本串（Makefile 的 export），不是部署配置" },
	{ name: "ANOTIFY_GIT_SHA", why: "打包管道注入的提交号（同上）" },
	{ name: "ANOTIFY_BUILT_AT", why: "打包管道注入的构建时间（同上）" },
];

export const INJECTED = [
	{ name: "ANOTIFY_TASK_ID", why: "节点执行期注入的当前 task id（internal/protocol/env.go），不是部署配置" },
	{ name: "ANOTIFY_TASK_TOKEN", why: "节点执行期注入的 attempt token，emit 网关据此归属任务" },
	{ name: "ANOTIFY_EMIT_ENDPOINT", why: "节点执行期注入的 emit 网关地址，由中枢下发" },
	{ name: "ANOTIFY_ARTIFACT_DIR", why: "节点执行期注入的本任务产物目录" },
	{ name: "ANOTIFY_DECISION_URL", why: "本任务有决策表时由节点注入的中枢根地址" },
	{ name: "ANOTIFY_DECISION_TOKEN", why: "本任务有决策表时由节点注入的一次性短 TTL 令牌" },
	{ name: "ANOTIFY_CLI_URL", why: "节点有已启用 CLI 凭据时注入的独立 API base URL（#1444）" },
	{ name: "ANOTIFY_CLI_CREDENTIAL_FILE", why: "节点有已启用 CLI 凭据时注入的凭据文件路径（#1444，不注入明文令牌）" },
];

export function defCell(row) {
	return row.def.startsWith("空") ? row.def : `\`${row.def}\``;
}

export function renderTable(rows = ENV_DOCS) {
	const lines = [`| 变量 | 默认 | 说明 |`, `| --- | --- | --- |`];
	for (const r of rows) lines.push(`| \`${r.name}\` | ${defCell(r)} | ${r.desc} |`);
	return lines.join("\n");
}

export function renderBlock(rows = ENV_DOCS) {
	return `${TABLE_START}\n${renderTable(rows)}\n${TABLE_END}`;
}

export function splitReadme(text) {
	const i = text.indexOf(TABLE_START);
	const j = text.indexOf(TABLE_END);
	if (i < 0 || j < i) return null;
	return { before: text.slice(0, i), block: text.slice(i, j + TABLE_END.length), after: text.slice(j + TABLE_END.length) };
}

export function rewriteReadme(text, rows = ENV_DOCS) {
	const parts = splitReadme(text);
	if (!parts) throw new Error(`README 找不到 ${TABLE_START} … ${TABLE_END} 标记块`);
	return `${parts.before}${renderBlock(rows)}${parts.after}`;
}

export function scanGoNames(sources) {
	const found = new Map();
	for (const { path: file, text } of sources) {
		for (const m of text.matchAll(/"ANOTIFY_[A-Z0-9_]+"/g)) {
			const name = m[0].slice(1, -1);
			if (name.endsWith("_")) continue;
			if (!found.has(name)) found.set(name, []);
			const hits = found.get(name);
			if (!hits.includes(file)) hits.push(file);
		}
	}
	return found;
}

export function scanMentions(text) {
	const out = new Set();
	for (const m of text.matchAll(/\bANOTIFY_[A-Z0-9_]+\b/g)) out.add(m[0]);
	return out;
}

export function templateAssignments(text) {
	const out = new Set();
	for (const line of text.split("\n")) {
		const m = /^([A-Z][A-Z0-9_]*)=(.*)$/.exec(line.trim());
		if (m) out.add(m[1]);
	}
	return out;
}

export function parseGetDefaults(goText) {
	const out = new Map();
	for (const m of goText.matchAll(/\bget\("(ANOTIFY_[A-Z0-9_]+)",\s*"([^"]*)"\)/g)) out.set(m[1], m[2]);
	return out;
}

export function checkRun(input) {
	const findings = [];
	const add = (code, message) => findings.push({ code, message });
	const { hub, node, compose, dev, templates, readme, configGo } = input;
	const docs = input.docs ?? ENV_DOCS;
	const injectedList = input.injected ?? INJECTED;
	const retiredList = input.retired ?? RETIRED;
	const toolingList = input.tooling ?? TOOLING;
	const floors = input.floors ?? FLOORS;
	const rows = new Map(docs.map((r) => [r.name, r]));
	const injected = new Map(injectedList.map((r) => [r.name, r]));
	const retired = new Map(retiredList.map((r) => [r.name, r]));
	const tooling = new Map(toolingList.map((r) => [r.name, r]));
	const surfaces = { hub, node, compose, dev };

	if (hub.size < floors.hub) add(CODES.SURFACE_EMPTY, `Go 只扫到 ${hub.size} 个 ANOTIFY_* 名字（下限 ${floors.hub}）：扫面坏了，不是通过`);
	if (docs.length < floors.rows) add(CODES.SURFACE_EMPTY, `表格只有 ${docs.length} 行（下限 ${floors.rows}）：表格被裁了`);
	if (templates.length < floors.templates) add(CODES.SURFACE_EMPTY, `只扫到 ${templates.length} 份 .env*.example（下限 ${floors.templates}）`);
	if (dev.size < floors.dev) add(CODES.SURFACE_EMPTY, `dev 脚本只扫到 ${dev.size} 个 ANOTIFY_* 名字（下限 ${floors.dev}）：扫面坏了`);
	if (compose.size < floors.compose) add(CODES.SURFACE_EMPTY, `docker-compose*.yml 只扫到 ${compose.size} 个 ANOTIFY_* 名字（下限 ${floors.compose}）：扫面坏了`);
	if ((input.makefile ?? new Map()).size < floors.makefile) add(CODES.SURFACE_EMPTY, `Makefile 只扫到 ${(input.makefile ?? new Map()).size} 个 ANOTIFY_* 名字（下限 ${floors.makefile}）：扫面坏了`);
	if (!readme) add(CODES.SURFACE_EMPTY, "README 读不到");

	for (const [name, files] of hub) {
		if (rows.has(name) || injected.has(name)) continue;
		add(CODES.CODE_UNDOCUMENTED, `${name} 被代码读取（${files.join(" / ")}），但既不在 README 表里也不在 INJECTED 白名单里`);
	}
	for (const [name, files] of node) {
		if (rows.has(name) || injected.has(name)) continue;
		add(CODES.CODE_UNDOCUMENTED, `${name} 被节点代码读取（${files.join(" / ")}），但既不在 README 表里也不在 INJECTED 白名单里`);
	}
	for (const row of docs) {
		const surface = surfaces[row.origin];
		if (!surface) {
			add(CODES.DOC_STALE, `${row.name} 的 origin=${row.origin} 不是 hub/node/compose/dev`);
			continue;
		}
		if (!surface.has(row.name)) add(CODES.DOC_STALE, `${row.name} 登记为 ${row.origin}，但该出处已经没人读它 —— 表格条目过期`);
	}
	for (const item of injectedList) {
		if (!hub.has(item.name)) add(CODES.DOC_STALE, `INJECTED 白名单里的 ${item.name} 已经没有代码读它 —— 删掉这条登记：${item.why}`);
	}
	const makefile = input.makefile ?? new Map();
	for (const item of toolingList) {
		if (!item.why) add(CODES.DOC_STALE, `TOOLING 白名单里的 ${item.name} 缺 why`);
		if (!makefile.has(item.name) && !dev.has(item.name) && !compose.has(item.name)) {
			add(CODES.DOC_STALE, `TOOLING 白名单里的 ${item.name} 已经没有任何脚本读它 —— 删掉这条登记：${item.why}`);
		}
	}
	for (const [label, surface] of [
		["dev 脚本", dev],
		[COMPOSE_FILES.join(" / "), compose],
		[MAKEFILE, makefile],
	]) {
		for (const name of surface.keys()) {
			if (name.endsWith("_")) continue;
			if (rows.has(name) || injected.has(name) || retired.has(name) || tooling.has(name)) continue;
			add(CODES.SCRIPT_UNDOCUMENTED, `${label} 里出现 ${name}，但表里没有它 —— 表格不是唯一清单`);
		}
	}
	for (const item of retiredList) {
		if (rows.has(item.name)) add(CODES.RETIRED_LIVE, `${item.name} 已登记为退役，却又回到了 README 表里`);
		if (hub.has(item.name) || node.has(item.name)) add(CODES.RETIRED_LIVE, `${item.name} 已登记为退役，但代码还在读它`);
		if (!item.why) add(CODES.RETIRED_LIVE, `${item.name} 的退役登记缺 why`);
	}
	for (const t of templates) {
		for (const name of t.vars) {
			if (!name.startsWith("ANOTIFY_")) continue;
			if (rows.has(name) || injected.has(name)) continue;
			add(CODES.TEMPLATE_UNDOCUMENTED, `${t.path} 教用户配 ${name}，但 README 表里没有它`);
		}
	}
	if (readme) {
		const parts = splitReadme(readme);
		if (!parts) add(CODES.README_DRIFT, `README 缺 ${TABLE_START} … ${TABLE_END} 标记块`);
		else if (parts.block !== renderBlock(docs)) add(CODES.README_DRIFT, "README 的表格块与 ENV_DOCS 不一致（跑 node scripts/check-env-docs.mjs --update）");
	}
	for (const src of input.mentions ?? (readme ? [{ path: "README.md", text: readme }] : [])) {
		for (const name of scanMentions(src.text)) {
			if (rows.has(name) || injected.has(name)) continue;
			if (retired.has(name)) continue;
			add(CODES.CODE_UNDOCUMENTED, `${src.path} 提到 ${name}，但表里没有它 —— 要么补一行，要么删掉这句引用`);
		}
	}
	if (configGo) {
		const defaults = parseGetDefaults(configGo);
		for (const [name, literal] of defaults) {
			const row = rows.get(name);
			if (!row) continue;
			const want = literal === "" ? "空" : literal;
			if (!row.def.startsWith(want)) {
				add(CODES.DEFAULT_DRIFT, `${name} 的默认值：config.go 是 ${JSON.stringify(literal)}，表格写的是 ${JSON.stringify(row.def)}`);
			}
		}
	}
	return findings;
}

export function selfTestCases() {
	const rows = [
		{ name: "ANOTIFY_ADDR", def: ":8080", desc: "d", origin: "hub" },
		{ name: "ANOTIFY_DB", def: "./anotify.db", desc: "d", origin: "hub" },
		{ name: "ANOTIFY_HOST_PORT", def: "8080", desc: "d", origin: "compose" },
		{ name: "ANOTIFY_DEV_USER", def: "demo", desc: "d", origin: "dev" },
		{ name: "ANOTIFY_DEMO_SEC", def: "30", desc: "d", origin: "dev" },
		{ name: "ANOTIFY_TUNNEL", def: "quick", desc: "d", origin: "dev" },
	];
	const injected = [{ name: "ANOTIFY_TASK_ID", why: "fixture" }];
	const retired = [{ name: "ANOTIFY_PORT", why: "fixture" }];
	const tooling = [{ name: "ANOTIFY_VERSION", why: "fixture" }];
	const base = () => ({
		hub: new Map([
			["ANOTIFY_ADDR", ["a.go"]],
			["ANOTIFY_DB", ["a.go"]],
			["ANOTIFY_TASK_ID", ["a.go"]],
		]),
		node: new Map(),
		compose: new Set(["ANOTIFY_HOST_PORT"]),
		dev: new Map([
			["ANOTIFY_DEV_USER", ["scripts/dev.sh"]],
			["ANOTIFY_DEMO_SEC", ["scripts/dev.sh"]],
			["ANOTIFY_TUNNEL", ["scripts/dev.sh"]],
		]),
		makefile: new Map([
			["ANOTIFY_ADDR", ["Makefile"]],
			["ANOTIFY_HOST_PORT", ["Makefile"]],
			["ANOTIFY_DEV_USER", ["Makefile"]],
			["ANOTIFY_VERSION", ["Makefile"]],
		]),
		templates: [{ path: ".env.example", vars: new Set(["ANOTIFY_ADDR"]) }],
		configGo: 'get("ANOTIFY_ADDR", ":8080")',
		docs: rows,
		injected,
		retired,
		tooling,
		floors: { hub: 2, rows: 2, templates: 1, dev: 3, makefile: 3, compose: 1 },
	});
	const withReadme = (input) => ({ ...input, readme: `头\n${renderBlock(input.docs)}\n尾` });
	return [
		{ name: "green：名字集合 / 出处 / 模板 / README 全部对得上", input: withReadme(base()), want: [] },
		{
			name: "red（变异）：代码多读一个 ANOTIFY_LEASE_TTL 而表里没有",
			input: (() => {
				const i = base();
				i.hub.set("ANOTIFY_LEASE_TTL", ["a.go"]);
				return withReadme(i);
			})(),
			want: [CODES.CODE_UNDOCUMENTED],
		},
		{
			name: "red（变异）：表格登记了没人读的 ANOTIFY_GHOST（幽灵变量）",
			input: (() => {
				const i = base();
				i.docs = [...rows, { name: "ANOTIFY_GHOST", def: "8080", desc: "d", origin: "compose" }];
				return withReadme(i);
			})(),
			want: [CODES.DOC_STALE],
		},
		{
			name: "red（变异）：compose 新增一个表里没有的旋钮",
			input: (() => {
				const i = base();
				i.compose = new Set([...i.compose, "ANOTIFY_DEV_PPROF_PORT"]);
				return withReadme(i);
			})(),
			want: [CODES.SCRIPT_UNDOCUMENTED],
		},
		{
			name: "red（变异）：dev 脚本新增一个表里没有的旋钮",
			input: (() => {
				const i = base();
				i.dev.set("ANOTIFY_DEMO_FOLLOW_SEC", ["scripts/dev.sh"]);
				return withReadme(i);
			})(),
			want: [CODES.SCRIPT_UNDOCUMENTED],
		},
		{
			name: "red（变异）：Makefile 出现一个表里没有、也不是打包管道的名字",
			input: (() => {
				const i = base();
				i.makefile.set("ANOTIFY_TYPO", ["Makefile"]);
				return withReadme(i);
			})(),
			want: [CODES.SCRIPT_UNDOCUMENTED],
		},
		{
			name: "green：已退役的旧名出现在 README 与 Makefile（只作历史对照），代码不读它",
			input: (() => {
				const i = withReadme(base());
				i.readme = `${i.readme}\n升级注意：ANOTIFY_PORT 改名 ANOTIFY_HOST_PORT。`;
				i.makefile.set("ANOTIFY_PORT", ["Makefile"]);
				return i;
			})(),
			want: [],
		},
		{
			name: "red（变异）：已退役的旧名又被代码读回来了",
			input: (() => {
				const i = base();
				i.hub.set("ANOTIFY_PORT", ["a.go"]);
				return withReadme(i);
			})(),
			want: [CODES.RETIRED_LIVE, CODES.CODE_UNDOCUMENTED],
		},
		{
			name: "red（变异）：.env 模板教一个表里没有的变量",
			input: (() => {
				const i = base();
				i.templates = [{ path: ".env.compose.example", vars: new Set(["ANOTIFY_PORT"]) }];
				return withReadme(i);
			})(),
			want: [CODES.TEMPLATE_UNDOCUMENTED],
		},
		{
			name: "red（变异）：INJECTED 条目已无代码读取（白名单过期）",
			input: (() => {
				const i = base();
				i.hub.delete("ANOTIFY_TASK_ID");
				return withReadme(i);
			})(),
			want: [CODES.DOC_STALE],
		},
		{
			name: "red（变异）：TOOLING 条目已无脚本读（打包管道白名单过期）",
			input: (() => {
				const i = base();
				i.makefile.delete("ANOTIFY_VERSION");
				return withReadme(i);
			})(),
			want: [CODES.DOC_STALE],
		},
		{
			name: "red（变异）：README 表格被手改",
			input: (() => {
				const i = withReadme(base());
				i.readme = i.readme.replace("| `ANOTIFY_DB` |", "| `ANOTIFY_DB_OLD` |");
				return i;
			})(),
			want: [CODES.README_DRIFT, CODES.CODE_UNDOCUMENTED],
		},
		{
			name: "red（变异）：表格默认值与 config.go 的 get() 字面量不一致",
			input: (() => {
				const i = base();
				i.configGo = 'get("ANOTIFY_ADDR", ":9090")';
				return withReadme(i);
			})(),
			want: [CODES.DEFAULT_DRIFT],
		},
		{
			name: "red（变异）：检查面被裁掉（扫面归零）",
			input: (() => {
				const i = base();
				i.hub = new Map();
				return withReadme(i);
			})(),
			want: [CODES.SURFACE_EMPTY, CODES.DOC_STALE],
		},
	];
}

async function walkGo(dir, root, out) {
	let entries = [];
	try {
		entries = await fs.readdir(path.join(root, dir), { withFileTypes: true });
	} catch {
		return;
	}
	for (const e of entries) {
		const rel = path.join(dir, e.name);
		if (e.isDirectory()) {
			if (e.name === "testdata" || e.name === "node_modules") continue;
			await walkGo(rel, root, out);
			continue;
		}
		if (!e.name.endsWith(".go") || e.name.endsWith("_test.go")) continue;
		out.push({ path: rel, text: await fs.readFile(path.join(root, rel), "utf8") });
	}
}

async function loadSurfaces(root) {
	const sources = { hub: [], node: [] };
	for (const dir of GO_SURFACES.hub) await walkGo(dir, root, sources.hub);
	for (const dir of GO_SURFACES.node) await walkGo(dir, root, sources.node);
	const names = { hub: scanGoNames(sources.hub), node: scanGoNames(sources.node) };
	const compose = new Set();
	for (const f of COMPOSE_FILES) {
		try {
			for (const n of scanMentions(await fs.readFile(path.join(root, f), "utf8"))) compose.add(n);
		} catch {}
	}
	const dev = new Map();
	for (const f of DEV_SCRIPTS) {
		try {
			for (const n of scanMentions(await fs.readFile(path.join(root, f), "utf8"))) {
				if (!dev.has(n)) dev.set(n, []);
				dev.get(n).push(f);
			}
		} catch {}
	}
	const makefile = new Map();
	try {
		for (const n of scanMentions(await fs.readFile(path.join(root, MAKEFILE), "utf8"))) makefile.set(n, [MAKEFILE]);
	} catch {}
	const templates = [];
	for (const t of TEMPLATES) {
		try {
			templates.push({ path: t, vars: templateAssignments(await fs.readFile(path.join(root, t), "utf8")) });
		} catch {}
	}
	const readme = await fs.readFile(path.join(root, "README.md"), "utf8");
	const mentions = [{ path: "README.md", text: readme }];
	for (const f of ["README.en.md"]) {
		try {
			mentions.push({ path: f, text: await fs.readFile(path.join(root, f), "utf8") });
		} catch {}
	}
	let configGo = null;
	try {
		configGo = await fs.readFile(path.join(root, "internal/server/config.go"), "utf8");
	} catch {}
	return { hub: names.hub, node: names.node, compose, dev, makefile, templates, readme, mentions, configGo };
}

async function main() {
	const root = path.resolve(process.argv.find((a) => a.startsWith("--root="))?.slice(7) ?? ROOT);
	const update = process.argv.includes("--update");
	const reportOnly = process.argv.includes("--report");

	const input = await loadSurfaces(root);
	if (update) {
		const next = rewriteReadme(input.readme);
		if (next !== input.readme) {
			await fs.writeFile(path.join(root, "README.md"), next, "utf8");
			console.log("✅ 已按 ENV_DOCS 重写 README 的环境变量表");
		} else {
			console.log("✅ README 的环境变量表已是最新");
		}
		return;
	}

	const findings = checkRun(input);
	const head = `${ENV_DOCS.length} 行表格 · hub ${input.hub.size} 个变量（${GO_SURFACES.hub.join(" + ")}）· 节点 ${input.node.size} 个 · compose ${input.compose.size} 个 · 模板 ${input.templates.length} 份`;
	if (!findings.length) {
		console.log(`✅ 环境变量清单：${head} 三方一致`);
		return;
	}
	console.error(`❌ 环境变量清单：${findings.length} 条不成立（${head}）`);
	for (const f of findings) console.error(`  · [${f.code}] ${f.message}`);
	console.error("");
	console.error("   改法：① 代码新读的变量 → 在 scripts/check-env-docs.mjs 的 ENV_DOCS 加一行（默认值照 config.go），");
	console.error("          节点执行期注入的那类 → 加进 INJECTED 并写清 why；");
	console.error("        ② 变量已删 → 从 ENV_DOCS / INJECTED / .env*.example 一起删（白名单不许过期）；");
	console.error("        ③ 表格与 README 对齐 → node scripts/check-env-docs.mjs --update（#943）。");
	if (!reportOnly) process.exit(1);
}

async function selfTest() {
	let failed = 0;
	const check = (name, cond, detail = "") => {
		if (cond) console.log(`  ✅ ${name}`);
		else {
			failed += 1;
			console.error(`  ❌ ${name}${detail ? ` — ${detail}` : ""}`);
		}
	};

	for (const c of selfTestCases()) {
		const got = [...new Set(checkRun(c.input).map((f) => f.code))].sort();
		const want = [...new Set(c.want ?? [])].sort();
		check(c.name, JSON.stringify(got) === JSON.stringify(want), `want ${JSON.stringify(want)} got ${JSON.stringify(got)}`);
	}

	check("renderTable：行数 = 数据行 + 表头两行", renderTable(ENV_DOCS).split("\n").length === ENV_DOCS.length + 2);
	check("renderTable：默认值为「空…」时不加反引号", renderTable([{ name: "X", def: "空（关）", desc: "d" }]).includes("| 空（关） |"));
	const doc = "A\n<!-- env-docs:start -->\nold\n<!-- env-docs:end -->\nB";
	check(
		"rewriteReadme：只换标记块，前后文一字不动",
		rewriteReadme(doc).startsWith("A\n<!-- env-docs:start -->\n| 变量 |") && rewriteReadme(doc).endsWith("<!-- env-docs:end -->\nB"),
	);
	check("splitReadme：缺标记返回 null", splitReadme("没有标记") === null);
	check("parseGetDefaults：只认 get(\"NAME\", \"字面量\")", parseGetDefaults('get("ANOTIFY_ADDR", ":8080") get("ANOTIFY_DB", defConst)').size === 1);
	check("templateAssignments：注释掉的赋值不算", templateAssignments("# ANOTIFY_PORT=1\nANOTIFY_DB=x").size === 1);
	check("scanGoNames：拼接前缀不是变量名", scanGoNames([{ path: "a.go", text: '"ANOTIFY_" + n + "ANOTIFY_PARAM_"' }]).size === 0);

	const real = await loadSurfaces(ROOT);
	check("真实代码扫面能解析出变量（防 fixture 绿、真文件解析为空）", real.hub.size >= FLOORS.hub, `${real.hub.size} 个`);
	check("真实 .env*.example 全部读到", real.templates.length >= FLOORS.templates, `${real.templates.length} 份`);
	check("真实 dev 脚本 / Makefile 扫面都读到变量", real.dev.size >= FLOORS.dev && real.makefile.size >= FLOORS.makefile, `dev ${real.dev.size} 个 / Makefile ${real.makefile.size} 个`);
	check("真实 README 有表格标记块", splitReadme(real.readme) !== null);
	const live = checkRun(real);
	check("真实仓库当前通过", live.length === 0, live.map((f) => `${f.code}: ${f.message}`).join(" | "));

	if (failed) {
		console.error(`\n❌ 自测 ${failed} 组不通过 —— 判据本身坏了，先修判据`);
		return 1;
	}
	console.log("\n✅ 自测通过（双向集合 / 幽灵变量 / dev 与 compose 旋钮反方向 / 退役台账 / 模板 / INJECTED 与 TOOLING 过期 / README 手改 / 默认值 / 扫面归零 / 渲染与解析边界 / 真实仓库）");
	return 0;
}

if (runsAsMain(import.meta.url)) {
	if (process.argv.includes("--self-test")) {
		selfTest()
			.then((code) => process.exit(code))
			.catch((e) => {
				console.error(e);
				process.exit(2);
			});
	} else {
		main().catch((e) => {
			console.error(e);
			process.exit(2);
		});
	}
}
