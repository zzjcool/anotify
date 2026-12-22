/**
 * mock.js —— 纯前端预览用的 API 拦截层（**v4 形状**）。
 *
 * 为什么需要它：
 *   看前端效果不该先把 server、tunnel、devseed 示例数据、WS worker 全跑起来。
 *   那条链路对"我只想看看页面长什么样"来说太重了，而且任何一步失败
 *   （服务起不来、tunnel 不通、worker 掉线）看到的都是"页面空着"。
 *
 * 做法：在 <head> 里最早加载本脚本，包住 window.fetch。
 *   路径以 /v1/ 开头的请求**不发出网络请求**，直接返回这里构造的数据；
 *   其它请求（html/css/js/svg）照常走网络。
 *
 * 为什么包 fetch 而不是 Service Worker：
 *   SW 需要 https 或 localhost、还要注册/激活/刷新一次才生效，
 *   而预览场景常常是 file:// 或局域网 IP 直开。包 fetch 没有这些前置条件，
 *   打开就能用。代价是不能拦截 <img>/<link> 这类不走 fetch 的请求——
 *   而我们只需要拦 API。
 *
 * v4 口径（`api/*.yaml`）：
 *   · 资源端点一律 `{apiVersion,kind,metadata,spec,status}` 信封，列表是 `KindList.items`；
 *   · 命名空间私有资源走 `/v1/namespaces/{namespace}/{plural}[/{name}]`；
 *   · 写已有资源必须带 `metadata.resourceVersion`（CAS），`status` 只读；
 *   · 错误体统一 `Status`（`reason` 用封闭词表）；
 *   · **status 不落库**：能力/源/节点的 status 全部在**读时**从 mock 的事实
 *     （capabilities / sources / deployments / tasks / events / nodes）现算 —— 与真后端
 *     「status 从事实派生、不落库」同一口径。所以这份文件里没有一个 `row.status`
 *     被写过。
 *
 * **不做 v3 兼容**：v3 的扁平资源路径（`/v1/capabilities`）、`PUT .../downstreams`、
 * `POST/DELETE /v1/edges`、`POST/DELETE /v1/deployments`、`namespaceId` query 全部
 * 走 REMOVED 表回 404 `Status`。没实现的**新**接口才回 501（并保持既有的
 * `console.warn("mock 未实现：…")` 文案 —— 那是 e2e 门禁的一部分）。
 *
 * 数据是**内存里的可变状态**：新建/删除/触发都会真的改变它，
 * 所以能点着试完整流程。刷新页面回到初始状态。
 */
(function () {
	"use strict";

	// ---------- 基础工具 ----------
	const now = () => Math.floor(Date.now() / 1000);
	/** Unix 秒 → RFC3339（v4 wire 用字符串时间戳，不是数字）。 */
	const iso = (sec) =>
		new Date((sec == null ? now() : sec) * 1000)
			.toISOString()
			.replace(/\.\d{3}Z$/, "Z");
	const isoNow = () => iso(now());

	// clone 深拷贝演示数据，避免调用方改到 state 里的原对象。
	// JSON.parse 会抛（带 undefined/循环引用时），而这个函数在每个 mock
	// handler 里都用——一处抛错就整页白屏。降级成原值比整个页面挂掉好：
	// 数据是假的，能看就行。
	const clone = (v) => {
		try {
			return JSON.parse(JSON.stringify(v));
		} catch (e) {
			console.warn("[mock] clone 失败，返回原值", e);
			return v;
		}
	};

	// mock 的 digest：从正文算一个**稳定**的假 sha256。
	//
	// 同一份输入永远同一个值 —— 这样「改脚本 → digest 变了 → 节点上是旧 digest」
	// 这条派生链在演示里也讲得通；用随机值会让每次刷新都变成另一个 digest。
	function mockDigest(seed) {
		const s = String(seed || "");
		let h1 = 0x811c9dc5 >>> 0;
		let h2 = 0x1000193 >>> 0;
		for (let i = 0; i < s.length; i++) {
			const c = s.charCodeAt(i);
			h1 = ((h1 ^ c) * 0x01000193) >>> 0;
			h2 = (h2 + c * 31 + i * 7) >>> 0;
		}
		const hex = (n) => (n >>> 0).toString(16).padStart(8, "0");
		const parts = [
			h1,
			h2,
			h1 ^ h2,
			h1 + h2,
			h1 * 3,
			h2 * 7,
			h1 ^ 0x5bf03635,
			h2 ^ 0x9e3779b9,
		];
		return "sha256:" + parts.map(hex).join("");
	}

	// 资源 id / 资源名也要**确定性**：种子顺序在每次加载里固定，深链
	// （trace.html?traceUID=… / task.html?id=…）刷新后必须还能打开。
	// 运行期新建的资源用递增序号，不参与随机。
	const API_VERSION = "anotify/v1";
	const ME = {
		id: "usr_mock_demo",
		username: "demo",
		displayName: "demo",
		role: "admin",
		disabled: false,
		createdAt: now() - 86400 * 30,
	};
	const ORG = "org_mock_demo";

	// resourceVersion 是**写并发令牌**（不是 metadata.version，也不是 configRevision）。
	// 种子给固定值，运行期每次写 +1；seed 从 100 起，避免和种子的 "1".."20" 撞。
	const nextRV = () => String(++state.allocationCounters[0].rvSeq);
	// 独立的创建序号在删除/快照恢复后仍保留；只在成功创建/commit 时分配。
	const nextUID = (kind) => kind + "_mock_created_" + (++state.allocationCounters[0].uidSeq);

	const NS_DEFAULT = "default";

	// agent 自升级：中枢自己带的 agent 二进制版本（真环境来自 internal/version.String()）。
	const AGENT_VERSION = "1.5.0+3fd5a59";

	// ---------- 演示数据 ----------
	//
	// 刻意做得像真的：能力有扇出/终端/缺节点/旧 digest，源三种 kind 各一，
	// 任务覆盖六个 phase 与三个 waitingReason，事件四种 reason。
	// 这样看页面时能看出各种状态长什么样，而不是一排"成功"。

	/**
	 * state —— mock 的唯一事实源。
	 *
	 * 这里只存**事实**（能力定义的 spec、源的真实 token、任务行、事件行、
	 * 部署事实、节点上报），status 一概不存：读的时候按 v4 规则现算
	 * （见 deriveCapabilityStatus / deriveNodeStatus / edgeList …）。
	 */
	const state = {
		// Cluster-scoped 分配事实随整个快照恢复，不属于任何 namespace 的资源事实。
		// 两个内部 counter 都不从公共 resourceVersion 反算。
		allocationCounters: [{ ns: null, rvSeq: 100, uidSeq: 0 }],
		namespaces: [],
		// ns 默认值（`GET/PUT /v1/namespaces/{name}/config` 的事实）：F2c 用。
		nsVars: {},
		nsConfig: {},
		systemConfig: { rv: "system-1", retention: { resultTtlSec: 604800, eventTtlSec: 2592000, taskTtlSec: 2592000 } },
		capabilities: [],
		sources: [],
		playbooks: [],
		playbookInstalls: [],
		tasks: [],
		events: [],
		nodes: [],
		cliAccounts: {},
		// 部署事实：{ns, capability, version, digest, node, updatedAt}
		deployments: [],
		placements: [],
		// 派发事实：任务派出了什么 / 剪掉了什么
		emissions: [],
		prunes: [],
		taskLogs: [],
		traceOutcomes: {},
		keys: [],
		// passkey 设备注册会话（保留域；F2c 的 passkey-enroll 页消费）
		passkeyEnroll: [],
		auth: { passwordHash: mockDigest("mock-only-password"), passwordUpdatedAt: now() - 86400, loggedOut: typeof sessionStorage !== "undefined" && sessionStorage.getItem("anotify.mock.loggedOut") === "1" },
		// 中枢是否"带了 agent 二进制"（noAgentBinary() 演示开关；F2c 节点页消费）
		agentBinary: true,
		// 让下一次 upgrade_ack 失败（F2c 节点页消费）
		upgradeFailCode: "",
		taskActionFailures: {},
		// mock 响应延迟（毫秒）。120 ~ 300 让人看得见 loading 态；
		// 批量断言/截图时可 `MockApi.latency(0)` 关掉。
		latencyMs: 120,
	};

	function capByName(name, ns) {
		const list = state.capabilities.filter(
			(c) => c.name === name && (ns == null || c.ns === ns),
		);
		if (!list.length) return null;
		return list.reduce((a, b) => (b.version > a.version ? b : a));
	}

	// 从**最后一个** '@' 拆 `name@version`（与后端 SplitRef 同口径）：
	// 能力名里允许出现 '@'，而版本号一定是纯整数。
	function splitRef(ref) {
		const s = String(ref == null ? "" : ref).trim();
		const at = s.lastIndexOf("@");
		if (at <= 0 || at === s.length - 1) return { name: s, version: null };
		const v = Number(s.slice(at + 1));
		if (!Number.isInteger(v) || v <= 0) return { name: s, version: null };
		return { name: s.slice(0, at), version: v };
	}

	// 版本历史在 mock 里存于 `row.versions`（归档行），所以钉死旧版本也要能解析：
	// 归档行返回一个只含 `{ns,name,version,digest,archived}` 的视图 —— 它有
	// 部署身份（digest），但没有当前版本才有的 spec/status。
	function resolveCapRef(ref, ns) {
		const r = splitRef(ref);
		const list = state.capabilities.filter((c) => c.ns === ns && c.name === r.name);
		if (!list.length) return null;
		if (r.version == null) return list.reduce((a, b) => (b.version > a.version ? b : a));
		const row = list[0];
		if (row.version === r.version) return row;
		const old = (row.versions || []).find((v) => v.version === r.version);
		if (!old) return null;
		return {
			ns: row.ns,
			name: row.name,
			version: old.version,
			digest: old.digest,
			archived: true,
		};
	}

	// ---------- 种子：命名空间 ----------
	(function initNamespaces() {
		const seed = [
			{ name: "default", displayName: "默认命名空间" },
			{ name: "prod", displayName: "生产" },
			{ name: "team-a", displayName: "团队 A" },
		];
		state.namespaces = seed.map((n, i) => ({
			name: n.name,
			displayName: n.displayName,
			uid: "ns_mock_" + n.name,
			rv: String(i + 1),
			createdAt: iso(now() - 86400 * 60),
		}));
		state.nsVars = {
			default: { NOTIFY_URL: "https://hooks.example/notify/default", SLACK_CHANNEL: "#general" },
			prod: { NOTIFY_URL: "https://hooks.example/notify/prod", SLACK_CHANNEL: "#prod" },
			"team-a": { NOTIFY_URL: "https://hooks.example/notify/team-a" },
		};
	})();

	for (const n of state.namespaces) state.nsConfig[n.name] = { revision: "1" };

	// ---------- 种子：节点（cluster-scoped）----------
	//
	// `reports` 是**节点上报**的 mock 内部表示（真后端是 anode 的注册帧）：
	// 声明了哪些命令、能解析哪些值。它们不直接上 wire —— Node.status 只有
	// 契约里那些字段（见 deriveNodeStatus）。
	(function initNodes() {
		state.nodes = [
			{
				name: "anode-1",
				displayName: "构建机 1",
				connected: true,
				spec: {
					// 中枢**授权**（管理员的意愿）
					namespaces: ["default", "prod"],
					vars: { TOOLCHAIN: "/opt/go1.25" },
					limits: { total: 4, perCapability: { "*": 2, fixer: 1 } },
					tags: ["build", "prod"],
				},
				// 本机申报（anode.yaml.namespaces）；生效 = 与 spec.namespaces 取交集
				declared: ["default", "prod"],
				facts: {
					hostIP: "10.0.0.7",
					hostname: "anode-1",
					os: "linux",
					arch: "amd64",
					capacity: { cpu: "8" },
					workRoot: "/var/lib/anode/work",
					homeDir: "/home/anode",
					localVars: { SOURCE_ROOT: "/srv/src" },
					agentVersion: AGENT_VERSION,
					// v4 NodeInstanceRef：只有 {id, task, busy}（api/resource.yaml）。
					// id 是实例身份（nins_…），不是 wire 上的 slot；没有 taskId/attempt/leaseId。
					instances: [{ id: "nins_mock_1", task: "tsk_mock_2", busy: true }],
					lastSeenAt: iso(now() - 15),
				},
				configRevision: "7",
				appliedRevision: "7",
				rv: "1",
				reports: {
					commands: ["git", "bash", "curl"],
					values: ["vars.SOURCE_ROOT", "vars.TOOLCHAIN"],
				},
			},
			{
				name: "anode-2",
				displayName: "构建机 2",
				connected: true,
				spec: {
					namespaces: ["default"],
					vars: { TOOLCHAIN: "/opt/go1.25" },
					limits: { total: 2, perCapability: { "*": 1 } },
					tags: ["build"],
				},
				declared: ["default"],
				facts: {
					hostIP: "10.0.0.8",
					hostname: "anode-2",
					os: "linux",
					arch: "amd64",
					capacity: { cpu: "4" },
					workRoot: "/var/lib/anode/work",
					homeDir: "/home/anode2",
					localVars: { SOURCE_ROOT: "/srv/src" },
					agentVersion: "1.4.9",
					instances: [],
					lastSeenAt: iso(now() - 40),
				},
				// ConfigPending 的来源：configRevision 已经 +1，节点还没回报 applied
				configRevision: "8",
				appliedRevision: "7",
				rv: "2",
				reports: { commands: ["bash", "jq"], values: ["vars.SOURCE_ROOT"] },
			},
			{
				name: "anode-3",
				displayName: "团队 A 的机器",
				connected: true,
				spec: {
					// 授权 team-a，但本机只申报了 default → 生效命名空间为空
					namespaces: ["team-a"],
					vars: {},
					limits: { total: 2, perCapability: { "*": 1 } },
					tags: ["team-a"],
				},
				declared: ["default"],
				facts: {
					hostIP: "10.0.0.9",
					hostname: "anode-3",
					os: "linux",
					arch: "arm64",
					capacity: { cpu: "4" },
					workRoot: "/var/lib/anode/work",
					homeDir: "/home/anode3",
					localVars: { SOURCE_ROOT: "/srv/src" },
					agentVersion: "1.4.9",
					instances: [],
					lastSeenAt: iso(now() - 90),
				},
				configRevision: "5",
				appliedRevision: "5",
				rv: "3",
				reports: { commands: ["git", "bash"], values: ["vars.SOURCE_ROOT"] },
			},
			{
				name: "anode-laptop",
				displayName: "笔记本（旧配置机）",
				connected: true,
				spec: {
					namespaces: ["default"],
					vars: {},
					limits: { total: 1, perCapability: { "*": 1 } },
					tags: ["dev"],
				},
				declared: ["default"],
				facts: {
					hostIP: "10.0.0.10",
					hostname: "anode-laptop",
					os: "linux",
					arch: "amd64",
					capacity: { cpu: "4" },
					workRoot: "/home/anode/work",
					homeDir: "/home/anode",
					localVars: {},
					agentVersion: "1.4.9",
					instances: [],
					lastSeenAt: iso(now() - 120),
				},
				configRevision: "6",
				appliedRevision: "6",
				rv: "4",
				reports: { commands: ["git", "bash", "rsync"], values: ["vars.SOURCE_ROOT"] },
			},
			{
				name: "anode-offline",
				displayName: "生产机（离线）",
				connected: false,
				spec: {
					namespaces: ["prod"],
					vars: {},
					limits: { total: 4, perCapability: { "*": 2 } },
					tags: ["prod"],
				},
				declared: ["prod"],
				facts: {
					hostIP: "10.0.0.11",
					hostname: "anode-offline",
					os: "linux",
					arch: "amd64",
					capacity: { cpu: "8" },
					workRoot: "/var/lib/anode/work",
					homeDir: "/home/anode",
					localVars: { SOURCE_ROOT: "/srv/src" },
					agentVersion: "1.4.9",
					instances: [],
					// 3 小时没心跳 → NodeOffline
					lastSeenAt: iso(now() - 10800),
				},
				configRevision: "4",
				appliedRevision: "4",
				rv: "5",
				reports: { commands: ["git", "bash", "docker"], values: ["vars.SOURCE_ROOT"] },
			},
		];
	})();

	// ---------- 种子：能力 ----------
	//
	// 内部行只存**定义**（spec + 展示字段 + digest）；status 读时派生。
	// `spec` 就是 v4 Capability Spec（params / next / run / requires / lifecycle / concurrency）。
	(function initCapabilities() {
		const run = (entrypoint, files, extra) =>
			Object.assign(
				{
					entrypoint: entrypoint,
					files: files || {},
				},
				extra || {},
			);
		const sh = (body) =>
			[
				"#!/usr/bin/env bash",
				"set -euo pipefail",
				"",
				'echo "capability: $ANOTIFY_CAPABILITY"',
			]
				.concat(body)
				.join("\n");

		const seeds = [
			{
				ns: "default",
				name: "fixer",
				version: 1,
				displayName: "修复入口",
				spec: {
					params: {
						type: "object",
						required: ["repo"],
						properties: {
							repo: { type: "string" },
							environment: { type: "string", default: "prod" },
						},
					},
					// 多下游（扇出）：一次 emit 只交给一个下游，两条下游就 emit 两次
					next: ["analyze-pr", "lint-fix@1"],
					run: run("run.sh", {
						"run.sh": sh(['anode emit analyze-pr --data \'{"repo":"x"}\'']),
					}),
					requires: { commands: ["git"], values: [] },
					lifecycle: { idempotent: false, maxAttempts: 3, resultTtlSec: 604800, timeoutSec: 900 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "11",
			},
			{
				ns: "default",
				name: "analyze-pr",
				version: 2,
				displayName: "分析 PR",
				spec: {
					params: {
						type: "object",
						required: ["repo"],
						properties: {
							repo: { type: "string" },
							changedLines: { type: "integer", minimum: 0 },
						},
					},
					next: ["lint-fix", "run-tests"],
					run: run(
						"main.sh",
						{ "main.sh": sh(["./analyze --repo \"$ANOTIFY_PARAM_REPO\""]) },
						{
							env: {
								GIT_TERMINAL_PROMPT: "0",
								SOURCE_ROOT: { valueFrom: { fieldRef: { fieldPath: "vars.SOURCE_ROOT" } } },
							},
							workDir: "$(vars.SOURCE_ROOT)",
						},
					),
					requires: { commands: ["git"], values: ["vars.SOURCE_ROOT"] },
					lifecycle: { idempotent: false, maxAttempts: 3, resultTtlSec: 604800, timeoutSec: 1800 },
					concurrency: { maxPerNode: 2 },
				},
				rv: "12",
				// 安装来源：只记初次来源（复用/升级不覆写）；页面必须显示它
				installedFrom: "ins_mock_7f3a",
				// 版本历史：v1 的正文留在 versions 里（旧 digest 在节点上）
				versions: [
					{
						version: 1,
						digest: mockDigest("analyze-pr@1"),
						at: iso(now() - 86400 * 9),
						spec: { run: run("main.sh", { "main.sh": "#!/usr/bin/env bash\necho v1\n" }) },
					},
				],
			},
			{
				ns: "default",
				name: "lint-fix",
				version: 1,
				displayName: "应用修复",
				spec: {
					params: {
						type: "object",
						properties: { scope: { type: "string", enum: ["lint", "test", "all"] } },
					},
					next: ["run-tests"],
					run: run("main.sh", { "main.sh": sh(["./fix --scope \"${ANOTIFY_PARAM_SCOPE:-lint}\""]) }),
					// 只有 anode-2 装了 jq，而它配置待生效 → NodesAvailable=ConfigPending
					requires: { commands: ["jq"], values: [] },
					lifecycle: { idempotent: true, maxAttempts: 2, resultTtlSec: 604800, timeoutSec: 900 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "13",
			},
			{
				ns: "default",
				name: "run-tests",
				version: 3,
				displayName: "跑测试",
				spec: {
					params: {
						type: "object",
						properties: {
							suite: { type: "string", enum: ["unit", "integration", "e2e"], default: "unit" },
							shard: { type: "integer", minimum: 1 },
						},
					},
					next: ["deploy-preview"],
					run: run("main.sh", { "main.sh": sh(["make test"]) }),
					requires: { commands: ["curl"], values: [] },
					lifecycle: { idempotent: true, maxAttempts: 3, resultTtlSec: 604800, timeoutSec: 1800 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "14",
			},
			{
				ns: "default",
				name: "deploy-preview",
				version: 1,
				displayName: "部署预发",
				spec: {
					params: {
						type: "object",
						required: ["env"],
						properties: { env: { type: "string", enum: ["staging", "prod"] } },
					},
					// 终端能力：next 为空 = 跑完就结束
					next: [],
					run: run("main.sh", { "main.sh": sh(["./deploy \"$ANOTIFY_PARAM_ENV\""]) }),
					// ns 默认值里没有 SLACK_WEBHOOK → NodesAvailable=ValueMissing
					requires: { commands: [], values: ["vars.SLACK_WEBHOOK"] },
					lifecycle: { idempotent: false, maxAttempts: 1, resultTtlSec: 604800, timeoutSec: 600 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "15",
			},
			{
				ns: "default",
				name: "notify",
				version: 1,
				displayName: "通知",
				spec: {
					params: {
						type: "object",
						required: ["text"],
						properties: { text: { type: "string" }, channel: { type: "string" } },
					},
					next: [],
					run: run("main.sh", { "main.sh": sh(["curl -fsS -X POST --data '{}' \"$NOTIFY_URL\""]) }),
					requires: { commands: ["curl"], values: [] },
					lifecycle: { idempotent: true, maxAttempts: 3, resultTtlSec: 604800, timeoutSec: 120 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "16",
			},
			{
				ns: "default",
				name: "archive",
				version: 2,
				displayName: "归档产物",
				spec: {
					params: { type: "object", properties: {} },
					next: [],
					run: run("main.sh", { "main.sh": sh(["7z a out.7z artifacts/"]) }),
					// 没有节点同时装 rsync 与 7z → NodesAvailable=CommandMissing
					requires: { commands: ["rsync", "7z"], values: [] },
					lifecycle: { idempotent: true, maxAttempts: 1, resultTtlSec: 0, timeoutSec: 0 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "17",
			},
			{
				ns: "default",
				name: "sketch",
				version: 1,
				displayName: "草稿（还没写脚本）",
				spec: {
					params: {},
					next: [],
					// 没有 entrypoint → Implemented=False / Invalid
					run: {},
					requires: {},
					lifecycle: {},
					concurrency: {},
				},
				rv: "18",
			},
			{
				ns: "prod",
				name: "report.send",
				version: 1,
				displayName: "发告警",
				spec: {
					params: {
						type: "object",
						required: ["channel", "title"],
						properties: {
							channel: { type: "string", enum: ["slack", "email"] },
							title: { type: "string" },
						},
					},
					// 指向一个不存在的能力 → DownstreamResolved=False / NotFound
					next: ["ghost-cap"],
					run: run("main.sh", { "main.sh": sh(["./report"]) }),
					requires: { commands: [], values: [] },
					lifecycle: { idempotent: true, maxAttempts: 3, resultTtlSec: 604800, timeoutSec: 120 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "19",
			},
			{
				ns: "prod",
				name: "prod-deploy",
				version: 2,
				displayName: "生产部署",
				spec: {
					params: { type: "object", properties: { tag: { type: "string" } } },
					next: [],
					run: run("main.sh", { "main.sh": sh(["docker compose up -d"]) }),
					// prod 只有一台装了 docker 的节点，而它离线 → NodesAvailable=NodeOffline
					requires: { commands: ["docker"], values: [] },
					lifecycle: { idempotent: false, maxAttempts: 2, resultTtlSec: 604800, timeoutSec: 1800 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "20",
			},
			{
				ns: "team-a",
				name: "team-task",
				version: 1,
				displayName: "团队任务",
				spec: {
					params: { type: "object", properties: {} },
					next: [],
					run: run("main.sh", { "main.sh": sh(["echo team"]) }),
					requires: { commands: ["git"], values: [] },
					lifecycle: { idempotent: false, maxAttempts: 3, resultTtlSec: 604800, timeoutSec: 900 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "21",
			},
			{
				ns: "team-a",
				name: "team-missing",
				version: 1,
				displayName: "要一个没装的命令",
				spec: {
					params: { type: "object", properties: {} },
					next: [],
					run: run("main.sh", { "main.sh": sh(["terraform apply"]) }),
					// 没有任何节点装 terraform → NodesAvailable=NoMatchingNode
					requires: { commands: ["terraform"], values: [] },
					lifecycle: { idempotent: false, maxAttempts: 1, resultTtlSec: 604800, timeoutSec: 900 },
					concurrency: { maxPerNode: 1 },
				},
				rv: "22",
			},
		];

		const createdAt = iso(now() - 86400 * 30);
		state.capabilities = seeds.map((s) => ({
			ns: s.ns,
			name: s.name,
			displayName: s.displayName || "",
			version: s.version,
			spec: s.spec,
			digest: mockDigest(s.name + "@" + s.version),
			rv: s.rv,
			createdAt: createdAt,
			// versionAt = **当前版本**的创建时间（归档时写进行版本历史）
			versionAt: createdAt,
			versions: s.versions || [],
			installedFrom: s.installedFrom || null,
			uid: "cap_mock_" + s.ns + "_" + s.name,
		}));
	})();

	// ---------- 种子：部署事实 ----------
	//
	// 「某节点持有某 digest」—— 能力的 nodes[].state 与 Deployed 条件都从这里派生。
	// 刻意造三种：当前 digest（deployed）、旧 digest（stale）、没有行（missing）。
	(function initDeployments() {
		const dep = (ns, name, version, node, digestOverride) => {
			const cap = byVersion(ns, name, version);
			if (!cap) return;
			state.deployments.push({
				ns: ns,
				capability: name,
				version: version,
				digest: digestOverride || cap.digest,
				node: node,
				updatedAt: iso(now() - 3600),
			});
		};
		function byVersion(ns, name, version) {
			return state.capabilities.find(
				(c) => c.ns === ns && c.name === name && c.version === version,
			);
		}

		// fixer：anode-1 / anode-2 是当前 digest，anode-laptop 是旧 digest → Stale
		dep("default", "fixer", 1, "anode-1");
		dep("default", "fixer", 1, "anode-2");
		dep("default", "fixer", 1, "anode-laptop", mockDigest("fixer@1-old"));
		// analyze-pr：只有 anode-1 是当前版，anode-laptop 上还是 v1 → Stale
		dep("default", "analyze-pr", 2, "anode-1");
		const analyzeV1 = (byVersion("default", "analyze-pr", 2).versions || [])[0];
		dep(
			"default",
			"analyze-pr",
			2,
			"anode-laptop",
			analyzeV1 ? analyzeV1.digest : mockDigest("analyze-pr@1"),
		);
		// run-tests：三台候选节点都是当前 digest → Deployed=Valid
		dep("default", "run-tests", 3, "anode-1");
		dep("default", "run-tests", 3, "anode-2");
		dep("default", "run-tests", 3, "anode-laptop");
		// lint-fix / notify / archive / deploy-preview：只有部分节点
		dep("default", "lint-fix", 1, "anode-1");
		dep("default", "notify", 1, "anode-laptop");
		dep("default", "archive", 2, "anode-laptop", mockDigest("archive@1"));
		dep("default", "deploy-preview", 1, "anode-1");
		// prod
		dep("prod", "report.send", 1, "anode-1");
		dep("prod", "prod-deploy", 2, "anode-offline", mockDigest("prod-deploy@1"));
	})();

	// ---------- 种子：源 ----------
	//
	// 三种 kind 各一个（webhook 带 hookUrl/secretSet + targets 模板、cron 带表达式、
	// manual 带静态载荷）+ 一个停用的 + 一个没有 target 的（剪枝 no_target）。
	// token / secret 只在 mock 内部存：GET 投影只给 hookUrl + secretSet。
	(function initSources() {
		const src = (o) =>
			Object.assign(
				{
					ns: NS_DEFAULT,
					enabled: true,
					installedFrom: null,
					lastFiredAt: null,
					lastError: null,
					lastPollAt: null,
					consecutiveFailures: 0,
					skippedOverlaps: 0,
					cursor: null,
					unapplied: false,
					createdAt: iso(now() - 86400 * 20),
				},
				o,
			);

		state.sources = [
			src({
				ns: "default",
				name: "deploy-hook",
				displayName: "部署成功回调",
				kind: "webhook",
				rv: "31",
				config: {
					token: "src_mock_deploy_hook",
					secret: "hmac_mock_secret_deploy_hook",
					payloadSchema: {
						type: "object",
						required: ["repo"],
						properties: {
							repo: { type: "string" },
							environment: { type: "string", enum: ["staging", "prod"] },
							commit: { type: "string" },
						},
					},
					sample: { repo: "acme/api", environment: "prod", commit: "9f2a1b3" },
				},
				targets: [
					{
						capability: "fixer",
						params: {
							repo: "$(payload.repo)",
							environment: "$(payload.environment)",
						},
					},
				],
				lastFiredAt: iso(now() - 600),
			}),
			src({
				ns: "default",
				name: "nightly",
				displayName: "每晚回归",
				kind: "cron",
				rv: "32",
				config: {
					expr: "0 3 * * *",
					tz: "UTC",
					payloadSchema: { type: "object", properties: { suite: { type: "string" } } },
					payload: { suite: "e2e" },
				},
				targets: [{ capability: "run-tests", params: { suite: "$(payload.suite)" } }],
				nextFireAt: iso(now() + 3600),
				lastFiredAt: iso(now() - 86400),
			}),
			src({
				ns: "default",
				name: "manual-smoke",
				displayName: "手动冒烟",
				kind: "manual",
				rv: "33",
				config: { payload: { repo: "acme/api" } },
				targets: [{ capability: "analyze-pr", params: { repo: "$(payload.repo)" } }],
				lastFiredAt: iso(now() - 1800),
			}),
			src({
				ns: "default",
				name: "paused-hook",
				displayName: "已停用的入口",
				kind: "webhook",
				enabled: false,
				rv: "34",
				config: { token: "src_mock_paused_hook", payloadSchema: null, sample: null },
				targets: [{ capability: "notify", params: { text: "$(payload.text)" } }],
			}),
			src({
				ns: "prod",
				name: "prod-hook",
				displayName: "生产告警入口",
				kind: "manual",
				rv: "36",
				config: { payload: { channel: "slack", title: "生产告警" } },
				// 目标能力存在，而它的 next 指向一个不存在的能力 ——
				// 图上会多一个 unknown 节点（DownstreamResolved=False 的可视化）
				targets: [
					{ capability: "report.send", params: { channel: "$(payload.channel)", title: "$(payload.title)" } },
				],
				lastFiredAt: iso(now() - 3000),
			}),
			src({
				ns: "prod",
				name: "prod-noop",
				displayName: "占位入口（还没接能力）",
				kind: "manual",
				rv: "35",
				config: { payload: {} },
				// 没有 target：事件照常入库，留一条 no_target 的剪枝痕
				targets: [],
			}),
		];
	})();

	// ---------- 种子：任务 ----------
	//
	// 六个 phase 全覆盖（pending / running / succeeded / failed / cancelled / abandoned）
	// + 三个 waitingReason（waiting_for_slot / retry_backoff / waiting_for_config）
	// + attempt>1 与 attempts[] 历史 + envDiagnostics 五种来源（只有名字，没有值）。
	// 时间戳一律 RFC3339 字符串（v4 wire）。
	(function initTasks() {
		const T1 = "trace_mock_t1";
		const T2 = "trace_mock_t2";
		const T3 = "trace_mock_t3";
		const t = (sec) => iso(now() - sec);

		const add = (tk) =>
			state.tasks.push(
				Object.assign(
					{
						ns: "default",
						traceUID: T1,
						sequence: 1,
						sourceRef: null,
						parentRef: null,
						parentTaskId: null,
						attempt: 1,
						maxAttempts: 3,
						waitingReason: null,
						nextAttemptAt: null,
						nodeName: null,
						instanceId: null,
						leaseExpiresAt: null,
						configRevision: "7",
						namespaceVarsRevision: "12",
						envDiagnostics: [],
						result: { summary: null, artifacts: [], error: null },
						startedAt: null,
						finishedAt: null,
						attempts: [],
					},
					tk,
				),
			);

		// ---- trace 1：webhook → fixer 扇出 → analyze-pr / lint-fix → run-tests → deploy-preview ----
		add({
			name: "tsk_mock_1",
			sequence: 1,
			sourceRef: "deploy-hook",
			capability: "fixer",
			capabilityVersion: 1,
			params: { repo: "acme/api", environment: "prod" },
			phase: "succeeded",
			nodeName: "anode-1",
			instanceId: 1,
			startedAt: t(620),
			finishedAt: t(600),
			createdAt: t(630),
			// envDiagnostics：只记名字 + 来源（local / node / namespace / passthrough / builtin）
			envDiagnostics: [
				{ name: "SOURCE_ROOT", source: "local" },
				{ name: "TOOLCHAIN", source: "node" },
				{ name: "NOTIFY_URL", source: "namespace" },
				{ name: "GIT_SSH_KEY", source: "passthrough" },
				{ name: "PATH", source: "builtin" },
			],
			result: { summary: "已派发 2 条下游", artifacts: [], error: null },
		});
		add({
			name: "tsk_mock_2",
			sequence: 2,
			sourceRef: "deploy-hook",
			parentRef: "fixer",
			parentTaskId: "tsk_mock_1",
			capability: "analyze-pr",
			capabilityVersion: 2,
			params: { repo: "acme/api" },
			phase: "succeeded",
			nodeName: "anode-1",
			instanceId: 1,
			startedAt: t(598),
			finishedAt: t(560),
			createdAt: t(599),
			envDiagnostics: [
				{ name: "SOURCE_ROOT", source: "local" },
				{ name: "GIT_TERMINAL_PROMPT", source: "node" },
			],
			result: {
				summary: "发现 3 处问题",
				artifacts: [{ path: "artifacts/report.md", sha256: "fca851ec8492b3d9385bbc0b0c0ebc7583f456ae247b3a572a1c102dd16f2199" }],
				error: null,
			},
		});
		add({
			name: "tsk_mock_3",
			sequence: 2,
			sourceRef: "deploy-hook",
			parentRef: "fixer",
			parentTaskId: "tsk_mock_1",
			capability: "lint-fix",
			capabilityVersion: 1,
			params: { scope: "lint" },
			phase: "succeeded",
			nodeName: "anode-1",
			instanceId: 1,
			startedAt: t(598),
			finishedAt: t(570),
			createdAt: t(599),
			envDiagnostics: [{ name: "SOURCE_ROOT", source: "local" }],
			result: { summary: "已修 3 处", artifacts: [], error: null },
		});
		add({
			name: "tsk_mock_4",
			sequence: 3,
			sourceRef: "deploy-hook",
			parentRef: "analyze-pr@2",
			parentTaskId: "tsk_mock_2",
			capability: "run-tests",
			capabilityVersion: 3,
			params: { suite: "unit" },
			phase: "failed",
			attempt: 3,
			maxAttempts: 3,
			nodeName: "anode-1",
			instanceId: 1,
			startedAt: t(556),
			finishedAt: t(520),
			createdAt: t(558),
			envDiagnostics: [{ name: "SOURCE_ROOT", source: "local" }],
			result: {
				summary: "3 次尝试都失败",
				artifacts: [{ path: "artifacts/tests.txt", sha256: "c8fb72b784c34532bd3addcc67a6a78c0d6d47280ee3e9d23b70f40aa72635a6" }],
				error: { reason: "max_attempts_exceeded", message: "script_failed ×3" },
			},
			attempts: [
				{
					attempt: 1,
					nodeName: "anode-1",
					configRevision: "7",
					phase: "failed",
					startedAt: t(556),
					finishedAt: t(548),
					reason: "script_failed",
				},
				{
					attempt: 2,
					nodeName: "anode-1",
					configRevision: "7",
					phase: "failed",
					startedAt: t(540),
					finishedAt: t(530),
					reason: "script_failed",
				},
				{
					attempt: 3,
					nodeName: "anode-1",
					configRevision: "7",
					phase: "failed",
					startedAt: t(526),
					finishedAt: t(520),
					reason: "script_failed",
				},
			],
		});
		add({
			name: "tsk_mock_5",
			sequence: 3,
			sourceRef: "deploy-hook",
			parentRef: "analyze-pr@2",
			parentTaskId: "tsk_mock_2",
			capability: "run-tests",
			capabilityVersion: 3,
			params: { suite: "integration" },
			phase: "pending",
			attempt: 2,
			maxAttempts: 3,
			waitingReason: "retry_backoff",
			nextAttemptAt: iso(now() + 45),
			createdAt: t(500),
			envDiagnostics: [],
			attempts: [
				{
					attempt: 1,
					nodeName: "anode-1",
					configRevision: "7",
					phase: "failed",
					startedAt: t(498),
					finishedAt: t(490),
					reason: "infra_transient",
				},
			],
		});
		add({
			name: "tsk_mock_6",
			sequence: 4,
			sourceRef: "deploy-hook",
			parentRef: "lint-fix@1",
			parentTaskId: "tsk_mock_3",
			capability: "deploy-preview",
			capabilityVersion: 1,
			params: { env: "staging" },
			phase: "running",
			nodeName: "anode-1",
			instanceId: 1,
			leaseExpiresAt: iso(now() + 90),
			startedAt: t(480),
			createdAt: t(482),
			envDiagnostics: [{ name: "NOTIFY_URL", source: "namespace" }],
		});
		add({
			name: "tsk_mock_7",
			sequence: 5,
			sourceRef: "deploy-hook",
			parentRef: "deploy-preview@1",
			parentTaskId: "tsk_mock_6",
			capability: "notify",
			capabilityVersion: 1,
			params: { text: "部署完成", channel: "slack" },
			phase: "pending",
			waitingReason: "waiting_for_slot",
			nextAttemptAt: iso(now() + 10),
			createdAt: t(478),
			envDiagnostics: [],
		});

		// ---- trace 2：prod 夜间回归（succeeded / waiting_for_config / cancelled / abandoned）----
		add({
			name: "tsk_mock_8",
			ns: "prod",
			traceUID: T2,
			sequence: 1,
			sourceRef: "nightly",
			capability: "report.send",
			capabilityVersion: 1,
			params: { channel: "slack", title: "夜间回归" },
			phase: "succeeded",
			nodeName: "anode-1",
			instanceId: 1,
			startedAt: t(3600),
			finishedAt: t(3590),
			createdAt: t(3601),
			envDiagnostics: [{ name: "SLACK_CHANNEL", source: "namespace" }],
			result: { summary: "已发送", artifacts: [], error: null },
		});
		add({
			name: "tsk_mock_9",
			ns: "prod",
			traceUID: T2,
			sequence: 2,
			sourceRef: "nightly",
			parentRef: "report.send@1",
			parentTaskId: "tsk_mock_8",
			capability: "prod-deploy",
			capabilityVersion: 2,
			params: { tag: "v1.4.0" },
			phase: "pending",
			waitingReason: "waiting_for_config",
			nextAttemptAt: iso(now() + 120),
			configRevision: "8",
			createdAt: t(3588),
			envDiagnostics: [{ name: "SOURCE_ROOT", source: "local" }],
		});
		add({
			name: "tsk_mock_10",
			ns: "prod",
			traceUID: T2,
			sequence: 2,
			sourceRef: "nightly",
			parentRef: "report.send@1",
			parentTaskId: "tsk_mock_8",
			capability: "prod-deploy",
			capabilityVersion: 2,
			params: { tag: "v1.4.1" },
			phase: "cancelled",
			nodeName: "anode-offline",
			instanceId: 1,
			startedAt: t(3580),
			finishedAt: t(3560),
			createdAt: t(3581),
			envDiagnostics: [],
			result: {
				summary: "被用户取消",
				artifacts: [],
				error: { reason: "cancelled_by_user", message: "用户取消" },
			},
		});
		add({
			name: "tsk_mock_11",
			ns: "prod",
			traceUID: T2,
			sequence: 2,
			sourceRef: "nightly",
			parentRef: "report.send@1",
			parentTaskId: "tsk_mock_8",
			capability: "report.send",
			capabilityVersion: 1,
			params: { channel: "email", title: "补充说明" },
			phase: "abandoned",
			nodeName: "anode-1",
			instanceId: 1,
			startedAt: t(3550),
			finishedAt: t(3540),
			createdAt: t(3551),
			envDiagnostics: [],
			result: {
				summary: "已被放弃",
				artifacts: [],
				error: { reason: "abandoned_by_user", message: "用户放弃" },
			},
			attempts: [
				{
					attempt: 1,
					nodeName: "anode-1",
					configRevision: "7",
					phase: "abandoned",
					startedAt: t(3550),
					finishedAt: t(3540),
					reason: "abandoned_by_user",
				},
			],
		});

		add({
			name: "tsk_mock_20",
			ns: "prod",
			traceUID: T3,
			sequence: 1,
			sourceRef: "nightly",
			capability: "report.send",
			capabilityVersion: 1,
			params: { channel: "slack", title: "issue #1392 修复汇报" },
			phase: "succeeded",
			nodeName: "anode-1",
			instanceId: 1,
			startedAt: t(3910),
			finishedAt: t(3895),
			createdAt: t(3911),
			envDiagnostics: [{ name: "SLACK_CHANNEL", source: "namespace" }],
			result: {
				summary: "已发送修复汇报",
				artifacts: [{ path: "artifacts/nightly-report.txt", sha256: "989ce3c522ebc7bc74cb4c6c446cb68ab306ec45fa150e859dd4d36aee656a10" }],
				error: null,
			},
		});
		add({
			name: "tsk_mock_21",
			ns: "prod",
			traceUID: T3,
			sequence: 2,
			sourceRef: "nightly",
			parentRef: "report.send@1",
			parentTaskId: "tsk_mock_20",
			capability: "report.send",
			capabilityVersion: 1,
			params: {
				channel: "slack",
				title: "issue #1392",
				repo: "acme/api",
				issue: 1392,
				outcome: "merge_escalate",
				pr: "https://github.com/acme/api/pull/77",
				findings: "review 已通过，合并门禁红、轮数耗尽，需要人接手；详见 https://github.com/acme/api/pull/77，需人接手",
			},
			phase: "failed",
			attempt: 1,
			maxAttempts: 2,
			nodeName: "anode-1",
			instanceId: 1,
			startedAt: t(3893),
			finishedAt: t(3860),
			createdAt: t(3894),
			envDiagnostics: [],
			result: {
				summary: "脚本执行失败",
				artifacts: [],
				error: { reason: "script_failed", message: "脚本退出码 1" },
			},
			attempts: [
				{
					attempt: 1,
					nodeName: "anode-1",
					configRevision: "8",
					phase: "failed",
					startedAt: t(3893),
					finishedAt: t(3860),
					reason: "script_failed",
				},
			],
		});

		// Task result bytes are managed copies, not node/user workDir URLs.
		state.taskArtifacts = [
			{ ns: "default", task: "tsk_mock_2", sha256: "fca851ec8492b3d9385bbc0b0c0ebc7583f456ae247b3a572a1c102dd16f2199", content: "Report: 3 issues found\n", expired: false },
			{ ns: "default", task: "tsk_mock_4", sha256: "c8fb72b784c34532bd3addcc67a6a78c0d6d47280ee3e9d23b70f40aa72635a6", content: "Expired unit test report\n", expired: true },
			{ ns: "prod", task: "tsk_mock_20", sha256: "989ce3c522ebc7bc74cb4c6c446cb68ab306ec45fa150e859dd4d36aee656a10", content: "Nightly report: all checks passed\n", expired: false },
		];

		// W6 logs retain separate attempt archives. Waiting is not a new log run.
		state.taskLogs = [
			{
				task: "tsk_mock_2", attempt: 1, truncated: true,
				lines: [
					{ sequence: 1, stream: "stdout", text: "$ ./analyze --repo acme/api", at: t(598) },
					{ sequence: 2, stream: "stderr", text: "warning: shallow clone", at: t(590) },
					{ sequence: 3, stream: "stdout", text: "3 issues found", at: t(560) },
				],
			},
			{
				task: "tsk_mock_5", attempt: 1, truncated: true,
				lines: [
					{ sequence: 1, stream: "stdout", text: "integration attempt 1", at: t(498) },
					{ sequence: 2, stream: "stderr", text: "infra_transient: runner disconnected", at: t(490) },
				],
			},
			{ task: "tsk_mock_4", attempt: 2, truncated: false, lines: [
				{ sequence: 1, stream: "stderr", text: "attempt 2: script_failed", at: t(530) },
			] },
			{ task: "tsk_mock_4", attempt: 3, truncated: false, lines: [
				{ sequence: 1, stream: "stderr", text: "attempt 3: max_attempts_exceeded", at: t(520) },
			] },
			{ task: "tsk_mock_10", attempt: 1, unavailable: "node_offline" },
			{ task: "tsk_mock_21", attempt: 1, truncated: false, lines: [
				{ sequence: 1, stream: "stderr", text: "record: merge_escalate (exit 1)", at: t(3860) },
			] },
		];

		// Accepted emit facts: eventId identifies an independent call. fields
		// stays internal for Capability observed, never in W6 summary responses.
		state.emissions = [
			{ ns: "default", task: "tsk_mock_1", eventId: "evt_mock_2", to: "analyze-pr", version: 2, taskId: "tsk_mock_2", id: "review", pruned: null, fields: ["repo"], at: t(599) },
			{ ns: "default", task: "tsk_mock_1", eventId: "evt_emit_lint", to: "lint-fix", version: 1, taskId: "tsk_mock_3", pruned: null, fields: ["scope"], at: t(599) },
			{ ns: "default", task: "tsk_mock_2", eventId: "evt_emit_tests", to: "run-tests", version: 3, taskId: "tsk_mock_4", pruned: null, fields: ["suite"], at: t(558) },
			{ ns: "default", task: "tsk_mock_2", eventId: "evt_emit_integration", to: "run-tests", version: 3, taskId: "tsk_mock_5", id: "integration", pruned: null, fields: ["suite"], at: t(500) },
			{ ns: "default", task: "tsk_mock_2", eventId: "evt_mock_3", to: "run-tests", version: 3, taskId: null, pruned: { reason: "param_schema", detail: "run-tests@3 params.suite: expected unit|integration|e2e" }, fields: ["suite"], at: t(480) },
		];
		state.prunes = [
			{
				ns: "default",
				traceUID: T1,
				task: "tsk_mock_2",
				event: "evt_mock_3",
				to: "run-tests",
				reason: "param_schema",
				detail: "run-tests@3 params.suite: 期望 unit|integration|e2e",
			},
			{
				ns: "prod",
				traceUID: T2,
				// 挂在 prod-deploy 的**最新**任务上，这样 capability.status.observed.pruned
				// 也能看到它（observed 只看最近一个逻辑 task）
				task: "tsk_mock_10",
				event: "evt_mock_6",
				to: "prod-deploy",
				reason: "param_missing",
				detail: "需要 tag（payload 里没有这个字段）",
			},
		];
	})();

	const MOCK_EXTRA_TASKS_KEY = "anotify.mock.tasks";
	const extraTasks = [];
	function persistExtraTasks() {
		try {
			sessionStorage.setItem(MOCK_EXTRA_TASKS_KEY, JSON.stringify(extraTasks.slice(-20)));
		} catch (e) {
			return;
		}
	}
	function restoreExtraTasks() {
		let raw = null;
		try {
			raw = sessionStorage.getItem(MOCK_EXTRA_TASKS_KEY);
		} catch (e) {
			return;
		}
		if (!raw) return;
		let seen = null;
		try {
			seen = JSON.parse(raw);
		} catch (e) {
			return;
		}
		for (const row of Array.isArray(seen) ? seen : []) {
			if (!row || typeof row !== "object" || Array.isArray(row)) continue;
			if (typeof row.ns !== "string" || typeof row.name !== "string") continue;
			if (state.tasks.some((t) => t.ns === row.ns && t.name === row.name)) continue;
			state.tasks.push(row);
			extraTasks.push(row);
		}
	}
	restoreExtraTasks();

	// ---------- 种子：事件 ----------
	//
	// 四种 reason 全覆盖：Ingested / Emitted / Pruned / RoutingChanged（+ ConfigApplied）。
	// 事件是**只读事实**：spec 不可变，status 也是从派发事实汇总的。
	(function initEvents() {
		const T1 = "trace_mock_t1";
		const T2 = "trace_mock_t2";
		const T3 = "trace_mock_t3";
		const t = (sec) => iso(now() - sec);

		const ev = (o) =>
			Object.assign(
				{
					ns: "default",
					involvedObject: { kind: "Source", name: "deploy-hook", uid: "src_mock_deploy_hook" },
					traceUID: T1,
					deliveryId: null,
					payload: {},
					signature: null,
					prunedCount: 0,
					deliveredAt: null,
				},
				o,
			);

		state.events = [
			ev({
				name: "evt_mock_1",
				reason: "Ingested",
				eventType: "deploy.succeeded",
				deliveryId: "evt-9f2a1b3c",
				involvedObject: { kind: "Source", name: "deploy-hook", uid: "src_mock_deploy_hook" },
				payload: { repo: "acme/api", environment: "prod", commit: "9f2a1b3" },
				signature: { algorithm: "hmac-sha256", verified: true },
				deliveredAt: t(630),
				createdAt: t(630),
			}),
			ev({
				name: "evt_mock_2",
				reason: "Emitted",
				eventType: "capability.run",
				deliveryId: "emit-tsk_mock_1-1",
				involvedObject: { kind: "Task", name: "tsk_mock_1", uid: "tsk_mock_1" },
				payload: { to: "analyze-pr", fields: ["repo"] },
				deliveredAt: t(599),
				createdAt: t(599),
			}),
			ev({
				name: "evt_mock_3",
				reason: "Pruned",
				eventType: "capability.emit",
				deliveryId: "emit-tsk_mock_2-3",
				involvedObject: { kind: "Task", name: "tsk_mock_2", uid: "tsk_mock_2" },
				payload: { to: "run-tests", suite: "smoke" },
				prunedCount: 1,
				deliveredAt: t(560),
				createdAt: t(560),
			}),
			ev({
				name: "evt_mock_4",
				reason: "RoutingChanged",
				eventType: "source.targets",
				involvedObject: { kind: "Source", name: "deploy-hook", uid: "src_mock_deploy_hook" },
				traceUID: null,
				payload: { from: 1, to: 1, detail: "targets 重建入口边" },
				deliveredAt: t(4000),
				createdAt: t(4000),
			}),
			ev({
				name: "evt_mock_5",
				ns: "prod",
				reason: "Ingested",
				eventType: "nightly",
				traceUID: T2,
				deliveryId: "cron-nightly-1",
				involvedObject: { kind: "Source", name: "nightly", uid: "src_mock_nightly" },
				payload: { suite: "e2e" },
				deliveredAt: t(3601),
				createdAt: t(3601),
			}),
			ev({
				name: "evt_mock_6",
				ns: "prod",
				reason: "Pruned",
				eventType: "capability.emit",
				traceUID: T2,
				deliveryId: "emit-tsk_mock_10-1",
				involvedObject: { kind: "Task", name: "tsk_mock_10", uid: "tsk_mock_10" },
				payload: { to: "prod-deploy" },
				prunedCount: 1,
				deliveredAt: t(3588),
				createdAt: t(3588),
			}),
			ev({
				name: "evt_mock_7",
				ns: "prod",
				reason: "ConfigApplied",
				eventType: "namespace.config",
				involvedObject: { kind: "Namespace", name: "prod", uid: "ns_mock_prod" },
				traceUID: null,
				payload: { namespaceVarsRevision: "12" },
				deliveredAt: t(7200),
				createdAt: t(7200),
			}),
			ev({
				name: "evt_mock_8",
				ns: "prod",
				reason: "Ingested",
				eventType: "nightly",
				traceUID: T3,
				deliveryId: "cron-nightly-issue-fix",
				involvedObject: { kind: "Source", name: "nightly", uid: "src_mock_nightly" },
				payload: { suite: "issue-fix", issue: 1392 },
				deliveredAt: t(3911),
				createdAt: t(3911),
			}),
		];
	})();

	(function initTraceOutcomes() {
		state.traceOutcomes = {
			"default/trace_mock_t1": {
				kind: "failed",
				tone: "error",
				summary: {
					kind: "failed",
					value: "",
					reason: "max_attempts_exceeded",
					phase: "",
					artifacts: 0,
					attempt: 3,
					maxAttempts: 3,
					rootCount: 1,
					parts: [],
				},
				reasonCode: "max_attempts_exceeded",
				rawOutcome: "",
				phase: "failed",
				taskId: "tsk_mock_4",
				primaryTaskId: "tsk_mock_4",
				namespace: "default",
				capability: "run-tests",
				traceUID: "trace_mock_t1",
				attempt: 3,
				maxAttempts: 3,
				durationMs: 142000,
				findings: "",
				error: "script_failed ×3",
				resultSummary: "3 次尝试都失败",
				links: [],
				artifacts: [
					{
						path: "artifacts/report.md",
						sha256: "fca851ec8492b3d9385bbc0b0c0ebc7583f456ae247b3a572a1c102dd16f2199",
						taskId: "tsk_mock_2",
						namespace: "default",
					},
					{
						path: "artifacts/tests.txt",
						sha256: "c8fb72b784c34532bd3addcc67a6a78c0d6d47280ee3e9d23b70f40aa72635a6",
						taskId: "tsk_mock_4",
						namespace: "default",
					},
				],
				attention: [
					{
						taskId: "tsk_mock_4",
						namespace: "default",
						capability: "run-tests",
						phase: "failed",
						kind: "failed",
						reasonCode: "max_attempts_exceeded",
						rawOutcome: "",
					},
				],
				roots: [],
				rootCount: 1,
				counts: { total: 7, succeeded: 3, failed: 1, running: 1, pending: 2, stopped: 0 },
				eventsCount: 3,
				prunedCount: 1,
				prunedItems: [
					{
						code: "param_schema",
						detail: "run-tests@3 params.suite: 期望 unit|integration|e2e",
						target: "run-tests",
					},
				],
				prunedReasons: ["param_schema"],
				source: "deploy-hook",
				eventType: "deploy.succeeded",
				origin: "source",
				waitingReason: "",
				needsHuman: false,
				unknown: false,
			},
			"prod/trace_mock_t3": {
				kind: "needs_human",
				tone: "warn",
				summary: {
					kind: "value",
					value: "merge_escalate",
					reason: "",
					phase: "",
					artifacts: 0,
					attempt: 1,
					maxAttempts: 2,
					rootCount: 1,
					parts: [],
				},
				reasonCode: "script_failed",
				rawOutcome: "merge_escalate",
				phase: "failed",
				taskId: "tsk_mock_21",
				primaryTaskId: "tsk_mock_21",
				namespace: "prod",
				capability: "report.send",
				traceUID: "trace_mock_t3",
				attempt: 1,
				maxAttempts: 2,
				durationMs: 50000,
				findings:
					"review 已通过，合并门禁红、轮数耗尽，需要人接手；详见 https://github.com/acme/api/pull/77，需人接手",
				error: "脚本退出码 1",
				resultSummary: "脚本执行失败",
				links: [
					{ url: "https://github.com/acme/api/pull/77", kind: "pr" },
					{ url: "https://github.com/acme/api/issues/1392", kind: "issue" },
				],
				artifacts: [
					{
						path: "artifacts/nightly-report.txt",
						sha256: "989ce3c522ebc7bc74cb4c6c446cb68ab306ec45fa150e859dd4d36aee656a10",
						taskId: "tsk_mock_20",
						namespace: "prod",
					},
				],
				attention: [
					{
						taskId: "tsk_mock_21",
						namespace: "prod",
						capability: "report.send",
						phase: "failed",
						kind: "needs_human",
						reasonCode: "script_failed",
						rawOutcome: "merge_escalate",
					},
				],
				roots: [],
				rootCount: 1,
				counts: { total: 2, succeeded: 1, failed: 1, running: 0, pending: 0, stopped: 0 },
				eventsCount: 1,
				prunedCount: 0,
				prunedItems: [],
				prunedReasons: [],
				source: "nightly",
				eventType: "nightly",
				origin: "source",
				waitingReason: "",
				needsHuman: true,
				unknown: false,
			},
		};
	})();

	// ---------- 种子：API Keys / 设备（保留域，形状不动）----------
	//
	// 每条记录都必须带 `enabled: boolean`：真后端 keyPublic **总是**回这个字段，
	// 种子漏掉就是形状漂移（页面靠 `k.enabled !== false` 兜底会与缺失态混淆）。
	(function initKeys() {
		state.keys = [
			{
				id: "key_mock_send",
				orgId: ORG,
				name: "webhook 发送",
				scopes: ["notify:send"],
				prefix: "ant_send_mock",
				createdAt: now() - 86400,
				lastUsedAt: now() - 300,
				enabled: true,
				revoked: false,
			},
			{
				id: "key_mock_recv",
				orgId: ORG,
				name: "节点接收",
				scopes: ["notify:receive"],
				prefix: "ant_recv_mock",
				createdAt: now() - 86400 * 2,
				lastUsedAt: null,
				enabled: true,
				revoked: false,
			},
		];
	})();

	// ---------- 响应构造 ----------
	//
	// Response 在浏览器里恒有，但 node:vm 单测环境可能没有 —— 没有时降级成
	// 一个形状相同的最小对象（ok/status/headers/json/text）。页面只读这些。
	function json(body, status) {
		const code = status || 200;
		if (typeof Response === "function") {
			return new Response(JSON.stringify(body), {
				status: code,
				headers: { "Content-Type": "application/json; charset=utf-8" },
			});
		}
		return {
			ok: code >= 200 && code < 300,
			status: code,
			headers: { get: () => "application/json; charset=utf-8" },
			json: async () => body,
			text: async () => JSON.stringify(body),
		};
	}

	// 错误体统一 `Status`（api-conventions §4）。`details.current.resourceVersion`
	// 只在 409 冲突里出现 —— 前端 `api()` 靠它提示「别人改过了」。
	function statusErr(code, reason, message, details) {
		return json(
			{
				apiVersion: API_VERSION,
				kind: "Status",
				status: "Failure",
				code: code,
				reason: reason,
				message: message,
				details: Object.assign({ causes: [] }, details || {}),
			},
			code,
		);
	}

	// 204 无响应体（v4 的 DELETE 一律如此：resource_capability.go / resource_source.go /
	// resource_node.go 都是 `w.WriteHeader(http.StatusNoContent)`）。没有内容就没有
	// Content-Type，`res.json()` 在真 fetch 上会抛 —— 页面 `api()` 见到 204 直接给 null。
	function noContent() {
		if (typeof Response === "function") return new Response(null, { status: 204 });
		return {
			ok: true,
			status: 204,
			headers: { get: () => null },
			json: async () => {
				throw new SyntaxError("Unexpected end of JSON input");
			},
			text: async () => "",
		};
	}

	const notFound = (what) => statusErr(404, "NotFound", what + "不存在");
	const badRequest = (reason, message) => statusErr(400, reason || "BadRequest", message);
	const conflict = (message, row) =>
		statusErr(409, "resource_version_conflict", message || "resourceVersion 已过期，请刷新后重试", {
			current: { resourceVersion: row && row.rv != null ? String(row.rv) : null },
		});

	// 列表信封：`KindList.items` + 可选顶层 `warnings[]`（与四键并列）。
	function listOf(kind, items, warnings) {
		const out = { apiVersion: API_VERSION, kind: kind, metadata: {}, items: items };
		if (warnings && warnings.length) out.warnings = warnings;
		return out;
	}

	// 写请求的公共校验（v4 纪律）：
	// ① 顶层只认四个键（+ warnings），未知字段 → 400 unknown_field；
	// ② `status` 只读 → 400 status_not_writable；
	// ③ kind 必须匹配 → 400 kind_mismatch；
	// ④ metadata.namespace 与路径不符 → 400 namespace_mismatch。
	const ENVELOPE_KEYS = ["apiVersion", "kind", "metadata", "spec", "status"];
	function validateWriteBody(body, kind, ns) {
		if (!body || typeof body !== "object") return badRequest("BadRequest", "请求体必须是 JSON 对象");
		for (const k of Object.keys(body)) {
			if (ENVELOPE_KEYS.indexOf(k) < 0 && k !== "warnings") {
				return badRequest("unknown_field", "未知顶层字段 " + k);
			}
		}
		if (body.status != null) {
			return badRequest(
				"status_not_writable",
				"status 只读：它由服务端从事实派生，写请求必须省略",
			);
		}
		if (body.kind != null && body.kind !== kind) {
			return badRequest("kind_mismatch", "kind 必须是 " + kind + "（收到 " + body.kind + "）");
		}
		if (ns && body.metadata && body.metadata.namespace && body.metadata.namespace !== ns) {
			return badRequest(
				"namespace_mismatch",
				"metadata.namespace 与路径里的命名空间不一致",
			);
		}
		return null;
	}

	// PATCH/PUT 的 CAS：缺失 400 resource_version_required，旧值 409 + details.current。
	function checkCas(body, row) {
		const rv = body && body.metadata ? body.metadata.resourceVersion : null;
		if (rv == null || rv === "") {
			return badRequest(
				"resource_version_required",
				"写已有资源必须带 metadata.resourceVersion（先刷新再改）",
			);
		}
		if (String(rv) !== String(row.rv)) return conflict("resourceVersion 已过期，请刷新后重试", row);
		return null;
	}

	// DELETE 的 CAS 传输走 `?resourceVersion=`（契约 §2.8.2 假设）。
	function checkCasQuery(query, row) {
		const rv = query.get("resourceVersion");
		if (rv == null || rv === "") {
			return badRequest(
				"resource_version_required",
				"删除必须带 ?resourceVersion=（先刷新再删）",
			);
		}
		if (String(rv) !== String(row.rv)) return conflict("resourceVersion 已过期，请刷新后重试", row);
		return null;
	}

	// ---------- 派生：节点 ----------
	//
	// 生效命名空间 = 「本机申报」（anode.yaml）∩「中枢授权」（Node.spec.namespaces）；
	// 任一侧 `"*"` = 全部。授权只能收紧，不能放宽 —— 所以交集为空是**合法**结果
	// （这台机器对该 ns 就是不可用），不是数据错误。
	function nodeEffectiveNamespaces(row) {
		const all = state.namespaces.map((n) => n.name);
		const expand = (list) =>
			!Array.isArray(list) || !list.length
				? []
				: list.indexOf("*") >= 0
					? all.slice()
					: list.slice();
		const declared = expand(row.declared || []);
		const authorized = expand((row.spec && row.spec.namespaces) || ["*"]);
		return declared.filter((ns) => authorized.indexOf(ns) >= 0);
	}

	// 在线 = 这一刻有已认证的会话（NodeStatus.online），不是「lastSeenAt 很新」（#614）。
	function nodeOnline(row) {
		return row.connected === true;
	}

	// 配置是否已生效：appliedRevision 落后 configRevision 就是 ConfigPending。
	function nodeSynced(row) {
		return String(row.appliedRevision) === String(row.configRevision);
	}

	function deriveNodeStatus(row, nsContext) {
		const f = row.facts || {};
		const localVars = clone(f.localVars || {});
		const nodeVars = clone((row.spec && row.spec.vars) || {});
		const machineVars = clone(f.machineVars || Object.assign({}, nodeVars, localVars));
		const st = {
			hostIP: f.hostIP || "",
			hostname: f.hostname || row.name,
			os: f.os || "",
			arch: f.arch || "",
			capacity: clone(f.capacity || {}),
			workRoot: f.workRoot || "",
			homeDir: f.homeDir || "",
			online: nodeOnline(row),
			draining: row.draining === true,
			...(row.draining === true && row.drainedAt ? { drainedAt: row.drainedAt } : {}),
			...(row.draining === true && row.drainedBy ? { drainedBy: row.drainedBy } : {}),
			localLimits: clone(f.localLimits || {}),
			machineLimits: clone(f.machineLimits || { total: f.localLimits?.total ?? row.spec?.limits?.total ?? 1, perCapability: { ...(row.spec?.limits?.perCapability || {}), ...(f.localLimits?.perCapability || {}) } }),
			overrideStale: row.overrideStale === true,
			localVars: localVars,
			nodeVars: nodeVars,
			// 机器级合并结果：**没有**一份扁平 effectiveVars 假装覆盖全部 ns
			machineVars: machineVars,
			configRevision: String(row.configRevision),
			appliedRevision: String(row.appliedRevision),
			appliedHash: row.appliedRevision ? mockDigest("applied-" + row.name + "-" + row.appliedRevision) : "",
			effectiveNamespaces: nodeEffectiveNamespaces(row),
			agentVersion: f.agentVersion || "",
			...(state.agentBinary ? { targetVersion: AGENT_VERSION } : {}),
			...(row.supervisor ? { supervisor: String(row.supervisor) } : {}),
			...(row.upgrade ? { upgrade: clone(row.upgrade) } : {}),
			...(Array.isArray(f.instances) ? { instances: clone(f.instances) } : {}),
			lastSeenAt: f.lastSeenAt || null,
		};
		// `?namespace=` 才给 ns 上下文：三层配置的第三层与合并结果。
		if (nsContext) {
			const nsVars = clone(state.nsVars[nsContext] || {});
			st.namespaceVars = nsVars;
			// v4 的 effectiveVars 每项是 {value,source}（resource.yaml · NodeStatus）：
			// 来源由中枢逐键解析（local > node > namespace），不是页面自己猜的。
			const effectiveVars = {};
			for (const [key, value] of Object.entries(nsVars)) effectiveVars[key] = { value, source: "namespace" };
			for (const [key, value] of Object.entries(nodeVars)) effectiveVars[key] = { value, source: "node" };
			for (const [key, value] of Object.entries(localVars)) effectiveVars[key] = { value, source: "local" };
			st.effectiveVars = effectiveVars;
		}
		return st;
	}

	function nodeResource(row, nsContext) {
		return {
			apiVersion: API_VERSION,
			kind: "Node",
			metadata: {
				name: row.name,
				uid: row.uid || "node_mock_" + row.name,
				resourceVersion: String(row.rv),
				creationTimestamp: row.createdAt || iso(now() - 86400 * 45),
				displayName: row.displayName || "",
			},
			spec: {
				namespaces: clone((row.spec && row.spec.namespaces) || []),
				vars: clone((row.spec && row.spec.vars) || {}),
				limits: clone((row.spec && row.spec.limits) || {}),
				tags: clone((row.spec && row.spec.tags) || []),
			},
			status: deriveNodeStatus(row, nsContext),
			// v4：`?namespace=` 的读上下文是信封**顶层**键（Node.context），不在 status 里。
			...(nsContext ? { context: { namespace: nsContext } } : {}),
		};
	}

	/* v4 `NamespaceAggregate.tasksByPhase`（resource.yaml · NamespaceStatus，required
	 * [tasksByPhase, edges]）：按相位数这个 ns 的任务。以前 mock 根本没有 `stats`，
	 * 于是首页「全部命名空间」的在途/失败只能拿到 undefined —— 服务端派生量必须跟上，
	 * 否则那两张卡会退化成「该口径暂不支持」而不是真计数。 */
	function namespaceTasksByPhase(name) {
		const out = {};
		for (const t of state.tasks) {
			if (t.ns !== name) continue;
			out[t.phase] = (out[t.phase] || 0) + 1;
		}
		return out;
	}

	function namespaceResource(row) {
		const count = (list) => list.filter((x) => x.ns === row.name).length;
		return {
			apiVersion: API_VERSION,
			kind: "Namespace",
			metadata: {
				name: row.name,
				uid: row.uid,
				resourceVersion: String(row.rv),
				creationTimestamp: row.createdAt,
				displayName: row.displayName || "",
			},
			spec: {},
			status: {
				counts: {
					capabilities: count(state.capabilities),
					sources: count(state.sources),
					tasks: count(state.tasks),
					nodes: state.nodes.filter((n) => nodeEffectiveNamespaces(n).indexOf(row.name) >= 0)
						.length,
				},
				/* 服务端派生量（不落库）：相位计数 + 派生边数。 */
				stats: {
					tasksByPhase: namespaceTasksByPhase(row.name),
					edges: edgeItems(row.name).length,
				},
			},
		};
	}

	// ---------- 派生：能力 status ----------
	//
	// 四个 condition 的 reason 用 api-conventions §4.3 的封闭词表：
	// Implemented        Valid | Invalid
	// NodesAvailable     Valid | NoMatchingNode | CommandMissing | ValueMissing | ConfigPending | NodeOffline | NamespaceUnauthorized
	// DownstreamResolved Valid | NotFound
	// Deployed           Valid | NotDeployed | Stale
	//
	// 全部在**读时**从事实算：capabilities.spec / nodes 上报 / deployments / tasks / events。
	function capCandidates(ns) {
		return state.nodes.filter((n) => n.draining !== true && nodeEffectiveNamespaces(n).indexOf(ns) >= 0);
	}

	function deployExcludedNodes(ns) {
		const allows = (list, name) => Array.isArray(list) && (list.indexOf("*") >= 0 || list.indexOf(name) >= 0);
		const out = [];
		for (const n of state.nodes) {
			const declared = n.declared || [];
			const authorized = n.spec && Array.isArray(n.spec.namespaces) ? n.spec.namespaces : ["*"];
			if (n.draining === true) out.push({ name: n.name, reason: "draining" });
			else if (!allows(declared, ns)) out.push({ name: n.name, reason: "namespace_not_declared" });
			else if (!allows(authorized, ns)) out.push({ name: n.name, reason: "namespace_unauthorized" });
		}
		out.sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
		return out;
	}

	function nodeHas(node, required) {
		const have = (node.reports && node.reports.commands) || [];
		return required.every((c) => have.indexOf(c) >= 0);
	}
	function nodeHasValues(node, required) {
		const have = (node.reports && node.reports.values) || [];
		return required.every((v) => have.indexOf(v) >= 0);
	}
	function requiredParams(cap) {
		const params = (cap.spec && cap.spec.params) || {};
		return Array.isArray(params.required) ? params.required.slice() : [];
	}

	function deriveCapabilityStatus(row) {
		const ns = row.ns;
		const candidates = capCandidates(ns);
		const req = (row.spec && row.spec.requires) || {};
		const needCmds = Array.isArray(req.commands) ? req.commands : [];
		const needVals = Array.isArray(req.values) ? req.values : [];

		const conditions = [];

		// ① Implemented：有没有可执行入口（v4 的能力声明 spec.run.entrypoint）
		const entry = row.spec && row.spec.run ? row.spec.run.entrypoint : "";
		const implemented = !!(entry && String(entry).trim());
		conditions.push({
			type: "Implemented",
			status: implemented ? "True" : "False",
			reason: implemented ? "Valid" : "Invalid",
			message: implemented ? "" : "spec.run.entrypoint 未声明，节点上跑不起来",
		});

		// ② NodesAvailable：能不能找到**现在就能跑**的节点
		const missingCmds = (n) => needCmds.filter((c) => !nodeHas(n, [c]));
		const missingVals = (n) => needVals.filter((v) => !nodeHasValues(n, [v]));
		const usable = candidates.filter(
			(n) => missingCmds(n).length === 0 && missingVals(n).length === 0,
		);
		const ready = usable.filter((n) => nodeOnline(n) && nodeSynced(n));
		let nodesCond;
		if (ready.length) {
			nodesCond = { status: "True", reason: "Valid", message: "" };
		} else if (usable.length) {
			if (usable.every((n) => !nodeOnline(n))) {
				nodesCond = {
					status: "False",
					reason: "NodeOffline",
					message: "候选节点全部离线：" + usable.map((n) => n.name).join("、"),
				};
			} else {
				const pendingNodes = usable.filter((n) => !nodeSynced(n)).map((n) => n.name);
				nodesCond = {
					status: "False",
					reason: "ConfigPending",
					message: "配置还没生效（appliedRevision 落后）：" + pendingNodes.join("、"),
				};
			}
		} else if (!candidates.length) {
			const anyNodeFits = state.nodes.some(
				(n) => missingCmds(n).length === 0 && missingVals(n).length === 0,
			);
			nodesCond = anyNodeFits
				? {
						status: "False",
						reason: "NamespaceUnauthorized",
						message: "有节点能满足要求，但都没有授权到命名空间 " + ns,
					}
				: {
						status: "False",
						reason: "NoMatchingNode",
						message: "没有节点声明这些要求：" + needCmds.concat(needVals).join("、"),
					};
		} else if (candidates.some((n) => missingCmds(n).length)) {
			const miss = [];
			for (const n of candidates) for (const c of missingCmds(n)) if (miss.indexOf(c) < 0) miss.push(c);
			nodesCond = {
				status: "False",
				reason: "CommandMissing",
				message: "没有节点同时装了这些命令：" + miss.join("、"),
			};
		} else {
			const miss = [];
			for (const n of candidates) for (const v of missingVals(n)) if (miss.indexOf(v) < 0) miss.push(v);
			nodesCond = {
				status: "False",
				reason: "ValueMissing",
				message: "没有节点能解析这些值：" + miss.join("、"),
			};
		}
		const nodeReasonOf = (n) => {
			if (!nodeOnline(n) || n.draining === true) return "NodeOffline";
			if (nodeEffectiveNamespaces(n).indexOf(ns) < 0) return "NamespaceUnauthorized";
			if (!nodeSynced(n)) return "ConfigPending";
			if (missingCmds(n).length) return "CommandMissing";
			if (missingVals(n).length) return "ValueMissing";
			return "";
		};
		if (nodesCond.status === "False") {
			const nodeReasons = state.nodes
				.map((n) => ({ name: n.name, reason: nodeReasonOf(n) }))
				.filter((x) => x.reason)
				.sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
			if (nodeReasons.length) nodesCond.nodeReasons = nodeReasons;
		}
		conditions.push(
			Object.assign({ type: "NodesAvailable" }, nodesCond),
		);

		// ③ DownstreamResolved：spec.next 的每个引用能不能解析
		const next = Array.isArray(row.spec && row.spec.next) ? row.spec.next : [];
		const resolvedNext = next.map((ref) => {
			const cap = resolveCapRef(ref, ns);
			const parsed = splitRef(ref);
			if (!cap) {
				return {
					name: parsed.name,
					version: parsed.version,
					missing: true,
					reason: "NotFound",
					ref: ref,
				};
			}
			return {
				name: cap.name,
				version: cap.version,
				digest: cap.digest,
				ready: true,
				missing: false,
				params: { required: requiredParams(cap) },
				ref: ref,
			};
		});
		const missingNext = resolvedNext.filter((r) => r.missing);
		conditions.push({
			type: "DownstreamResolved",
			status: missingNext.length ? "False" : "True",
			reason: missingNext.length ? "NotFound" : "Valid",
			message: missingNext.length
				? "下游解析不到：" + missingNext.map((r) => r.name).join("、")
				: "",
		});

		// ④ Deployed：候选节点手上是不是**当前 digest**
		const deps = state.deployments.filter(
			(d) => d.ns === ns && d.capability === row.name,
		);
		const nodeStates = candidates.map((n) => {
			const d = deps.find((x) => x.node === n.name);
			const state = !d ? "missing" : d.digest === row.digest ? "deployed" : "stale";
			return { name: n.name, state: state };
		});
		const stale = nodeStates.filter((s) => s.state === "stale");
		const deployedN = nodeStates.filter((s) => s.state === "deployed").length;
		let depCond;
		if (!nodeStates.length) {
			depCond = { status: "False", reason: "NotDeployed", message: "没有候选节点" };
		} else if (stale.length) {
			depCond = {
				status: "False",
				reason: "Stale",
				message: stale.length + " 台节点持有旧 digest（" + stale.map((s) => s.name).join("、") + "）",
			};
		} else if (deployedN === nodeStates.length) {
			depCond = { status: "True", reason: "Valid", message: "" };
		} else {
			depCond = {
				status: "False",
				reason: "NotDeployed",
				message: nodeStates.length - deployedN + " 台节点还没有这个版本",
			};
		}
		conditions.push(Object.assign({ type: "Deployed" }, depCond));

		/* observed：最近一个逻辑 task 的 emits / pruned + **近 24h** 任务计数。形状与
		 * 真后端同一份（internal/server/resource_capability.go·capabilityObservedStatus），
		 * 预览里也要说同样的话：
		 *   · 没有最近任务（这个能力从没跑过）⇒ 服务端写 `{}`（四个键都不写）。mock 也
		 *     必须给空对象——给 `tasks:{total:0}` 会把「没数据」画成一条假计数；
		 *   · emits[].ok 由回执判定（store.observedEmitOK 的镜像）：剪枝回执（pruned 非空）
		 *     = 下游没建出任务 ⇒ false；点名了 taskId ⇒ true。写死 true 会让预览把一次
		 *     被剪掉的 emit 画成成功（❌ 该看见的失败看不见）；
		 *   · tasks.total/failed 只统计近 24h（store.ObservedWindow）内建的任务行。
		 */
		const OBSERVED_WINDOW_MS = 24 * 3600 * 1000;
		const tasks = state.tasks.filter((t) => t.ns === ns && t.capability === row.name);
		const latest = tasks
			.slice()
			.sort((a, b) => String(b.createdAt).localeCompare(String(a.createdAt)) || String(b.name).localeCompare(String(a.name)))[0];
		const emits = latest ? state.emissions.filter((e) => e.task === latest.name) : [];
		const prunes = latest ? state.prunes.filter((p) => p.task === latest.name) : [];
		const windowStart = Date.now() - OBSERVED_WINDOW_MS;
		const inWindow = tasks.filter((t) => Date.parse(t.createdAt) >= windowStart);
		const observed = latest
			? {
					taskId: latest.name,
					emits: emits.map((e) => ({ to: e.to, fields: clone(e.fields || []), ok: !e.pruned && Boolean(e.taskId) })),
					pruned: prunes.map((p) => ({ to: p.to, reason: p.reason, detail: p.detail })),
					tasks: {
						total: inWindow.length,
						failed: inWindow.filter((t) => t.phase === "failed").length,
					},
				}
			: {};

		return {
			ready: conditions.every((c) => c.status === "True"),
			version: row.version,
			digest: row.digest,
			/* #432：开关是**派生**投影（真后端从 capability_switches 读，无行 = 启用）。
			 * mock 把它存在行上，读面形状与真后端一致；停用不改能力行、不产生新版本。 */
			enabled: row.enabled !== false,
			conditions: conditions,
			nodes: nodeStates,
			deployCandidates: candidates.map((n) => ({ name: n.name, online: nodeOnline(n) })),
			deployExcluded: deployExcludedNodes(ns),
			// resolved 的每条都是「解析结果」，不是原始引用：`ref` 只是内部拼装字段
			resolved: {
				next: resolvedNext.map((r) => {
					const out = Object.assign({}, r);
					delete out.ref;
					return out;
				}),
			},
			observed: observed,
			installedFrom: row.installedFrom || null,
		};
	}

	function capabilityResource(row) {
		return {
			apiVersion: API_VERSION,
			kind: "Capability",
			metadata: {
				name: row.name,
				namespace: row.ns,
				uid: row.uid,
				version: row.version,
				resourceVersion: String(row.rv),
				creationTimestamp: row.createdAt,
				displayName: row.displayName || "",
			},
			spec: clone(row.spec || {}),
			status: deriveCapabilityStatus(row),
		};
	}

	// ---------- 派生：源 status ----------
	//
	// **GET 绝不回显 token / secret**：只给 `config.hookUrl`（授权读）与
	// `config.secretSet`（布尔）。投影是白名单式的（逐字段复制），不是
	// "删掉敏感字段" —— 后者漏一个键就泄漏。
	function sourceHookUrl(row) {
		if (row.kind !== "webhook") return null;
		const token = row.config && row.config.token;
		return token ? "/v1/hooks/" + token : null;
	}

	// v4 的源读模型**没有**“解析后的 targets”投影（那是 v3 的派生字段）：
	// 引用在不在库里由派发（pending[]/pruned）与任务事实回答。

	function deriveSourceStatus(row) {
		const declared = row.targets || [];
		// 与真实读模型逐字对齐（resource_source.go·srcEnvelopeOf / srcHealth）：
		// · health 只看 enabled 与“**声明**了出口没有”（ok / blocked / disabled）；
		// 引用解析不到**不降级**——“哪个引用不存在”是派发事实（pending[]/任务
		// 剪枝留痕）说的，不是读模型猜的；
		// · targetsResolved 是「声明了至少一个出口」（boolean），不是“全部能解析”。
		let health = "ok";
		if (!row.enabled) health = "disabled";
		else if (!declared.length) health = "blocked";
		return {
			hookUrl: sourceHookUrl(row),
			lastFiredAt: row.lastFiredAt || null,
			nextFireAt: row.nextFireAt || null,
			lastPollAt: row.lastPollAt || null,
			consecutiveFailures: row.consecutiveFailures || 0,
			skippedOverlaps: row.skippedOverlaps || 0,
			cursor: row.cursor || null,
			enabled: !!row.enabled,
			health: health,
			targetsResolved: declared.length > 0,
			lastError: row.lastError || null,
			installedFrom: row.installedFrom || null,
		};
	}

	function sourceWarnings(row) {
		const limit = row.config ? row.config.maxBodyBytes : undefined;
		if (row.kind !== "webhook" || limit === undefined) return [];
		if (Number.isInteger(limit) && limit >= 1024 && limit <= 4 * 1024 * 1024) return [];
		return [
			"config 未通过写入期校验（写侧 400）：config.maxBodyBytes 必须在 1024..4194304 之间（缺省 4194304）；运行期已按缺省回落：maxBodyBytes 生效 4194304",
		];
	}

	function sourceResource(row) {
		const c = row.config || {};
		const cfg = {};
		if (row.kind === "webhook") {
			cfg.hookUrl = sourceHookUrl(row);
			cfg.secretSet = !!(c.secret && String(c.secret).length);
			if (c.maxBodyBytes !== undefined) cfg.maxBodyBytes = c.maxBodyBytes;
		}
		if (row.kind === "cron") {
			cfg.expr = c.expr || "";
			cfg.tz = c.tz || "UTC";
		}
		if (row.kind === "poll") {
			for (const key of ["url", "headers", "secretRef", "secretAllowedHosts", "schedule", "timeoutMs", "maxItems", "envelope", "allowInsecure"]) {
				if (c[key] !== undefined) cfg[key] = clone(c[key]);
			}
		}
		if (c.payloadSchema != null) cfg.payloadSchema = clone(c.payloadSchema);
		if (c.sample != null) cfg.sample = clone(c.sample);
		if (c.payload != null) cfg.payload = clone(c.payload);
		if (c.envelope != null) cfg.envelope = clone(c.envelope);
		if (c.signature != null) cfg.signature = clone(c.signature);
		const warnings = sourceWarnings(row);
		return {
			apiVersion: API_VERSION,
			kind: "Source",
			metadata: {
				name: row.name,
				namespace: row.ns,
				uid: row.uid || "src_mock_" + row.name,
				resourceVersion: String(row.rv),
				creationTimestamp: row.createdAt,
				displayName: row.displayName || "",
			},
			spec: {
				kind: row.kind,
				enabled: !!row.enabled,
				config: cfg,
				targets: clone(row.targets || []),
			},
			status: deriveSourceStatus(row),
			...(warnings.length ? { warnings } : {}),
		};
	}

	// ---------- 派生：任务 / 事件 / trace / edges / deployments ----------
	function capRowOf(row) {
		return (
			state.capabilities.find((c) => c.ns === row.ns && c.name === row.capability) || null
		);
	}
	function capVersionOf(row) {
		const cap = capRowOf(row);
		if (!cap) return null;
		if (!row.capabilityVersion || row.capabilityVersion === cap.version) return null;
		return (cap.versions || []).find((v) => v.version === row.capabilityVersion) || null;
	}
	function capDigestOf(row) {
		const hist = capVersionOf(row);
		if (hist && hist.digest) return hist.digest;
		const cap = capRowOf(row);
		return cap ? cap.digest : null;
	}
	function taskIdempotent(row) {
		if (row.idempotent !== undefined) return row.idempotent === true;
		const hist = capVersionOf(row);
		const cap = capRowOf(row);
		const lifecycle =
			(hist && hist.spec && hist.spec.lifecycle) ||
			(cap && cap.spec && cap.spec.lifecycle) ||
			null;
		return !!(lifecycle && lifecycle.idempotent === true);
	}

	function taskStatus(row) {
		return {
			phase: String(row.phase || "pending").toLowerCase(),
			waitingReason: row.waitingReason || null,
			nextAttemptAt: row.nextAttemptAt || null,
			nodeName: row.nodeName || null,
			instanceId: row.instanceId == null ? null : row.instanceId,
			attempt: row.attempt == null ? 1 : row.attempt,
			attemptIndex: row.attemptIndex == null ? 1 : row.attemptIndex,
			maxAttempts: row.maxAttempts == null ? 3 : row.maxAttempts,
			idempotent: taskIdempotent(row),
			leaseExpiresAt: row.leaseExpiresAt || null,
			assignmentExpiresAt: row.assignmentExpiresAt || null,
			startedAt: row.startedAt || null,
			finishedAt: row.finishedAt || null,
			cancelRequestedAt: row.cancelRequestedAt || null,
			cancelReason: row.cancelReason || null,
			stopIntent: row.stopIntent || null,
			dispatchStaleRejects: row.dispatchStaleRejects == null ? 0 : row.dispatchStaleRejects,
			configRevision: row.configRevision == null ? null : String(row.configRevision),
			namespaceVarsRevision:
				row.namespaceVarsRevision == null ? null : String(row.namespaceVarsRevision),
			// 只记名字 + 来源：值只在本机，中枢拿不到（也不需要）
			envDiagnostics: (row.envDiagnostics || []).map((e) => ({
				name: e.name,
				source: e.source,
			})),
			result: {
				summary:
					row.result && row.result.summary != null ? row.result.summary : null,
				artifacts: clone((row.result && row.result.artifacts) || []),
				error: row.result && row.result.error ? clone(row.result.error) : null,
			},
			attempts: (row.attempts || []).map((a) => ({
				attempt: a.attempt,
				nodeName: a.nodeName || "",
				slot: a.slot == null ? -1 : a.slot,
				phase: a.phase || "",
				exitCode: a.exitCode == null ? null : a.exitCode,
				error: a.error || null,
				startedAt: a.startedAt || null,
				finishedAt: a.finishedAt || null,
				reapedAt: a.reapedAt || null,
				reclaimReason: a.reclaimReason || a.reason || null,
				durationSec:
					a.startedAt && a.finishedAt && Date.parse(a.finishedAt) >= Date.parse(a.startedAt)
						? Math.round((Date.parse(a.finishedAt) - Date.parse(a.startedAt)) / 1000)
						: null,
			})),
		};
	}

	function taskOutcomeFor(row) {
		const table = state.taskOutcomes && typeof state.taskOutcomes === "object" ? state.taskOutcomes : null;
		if (!table) return null;
		const key = row.ns + "/" + row.name;
		return Object.hasOwn(table, key) ? clone(table[key]) : null;
	}

	function taskResource(row) {
		const status = taskStatus(row);
		const outcome = taskOutcomeFor(row);
		if (outcome) status.outcome = outcome;
		return {
			apiVersion: API_VERSION,
			kind: "Task",
			metadata: {
				name: row.name,
				namespace: row.ns,
				uid: "tsk_mock_uid_" + row.name,
				resourceVersion: String(row.rv || "1"),
				creationTimestamp: row.createdAt,
			},
			spec: {
				traceUID: row.traceUID || null,
				sequence: row.sequence == null ? 1 : row.sequence,
				sourceRef: row.sourceRef || null,
				parentRef: row.parentRef || null,
				parentTaskId: row.parentTaskId || null,
				rerunOf: row.rerunOf || null,
				capability: {
					name: row.capability,
					version: row.capabilityVersion,
					digest: capDigestOf(row),
				},
				params: clone(row.params || {}),
			},
			status,
		};
	}

	function eventOutcomeFor(ev) {
		const table = state.eventOutcomes && typeof state.eventOutcomes === "object" ? state.eventOutcomes : null;
		if (!table) return null;
		const key = ev.ns + "/" + ev.name;
		return Object.hasOwn(table, key) ? clone(table[key]) : null;
	}

	function eventResource(ev, opts) {
		const status = (() => {
			const traceTasks = state.tasks.filter((t) => t.traceUID === ev.traceUID && t.ns === ev.ns);
			const tasks = traceTasks.length;
			const failedCount = traceTasks.filter((t) => t.phase === "failed").length;
			const facts = state.prunes.filter((p) => p.traceUID === ev.traceUID && p.ns === ev.ns);
			const own = facts.find((p) => p.event === ev.name) || facts[0];
			const show = facts.length > 0 && (!(opts && opts.ownPruneOnly) || ev.reason === "Pruned");
			return {
				dispatched: tasks,
				failedCount: failedCount,
				pruned: show ? { reason: own.reason, detail: own.detail } : null,
				prunedCount: facts.length,
				deliveredAt: ev.deliveredAt || null,
			};
		})();
		const outcome = eventOutcomeFor(ev);
		if (outcome) status.outcome = outcome;
		return {
			apiVersion: API_VERSION,
			kind: "Event",
			metadata: {
				name: ev.name,
				namespace: ev.ns,
				uid: "evt_mock_uid_" + ev.name,
				resourceVersion: "1",
				creationTimestamp: ev.createdAt,
			},
			spec: {
				reason: ev.reason,
				/* v4 的 EventSpec 没有 type（severity）：mock 原来硬塞 "Normal"，
				 * 把「真实数据里这个 chip 是空的」这个 bug 一路藏到现在。 */
				involvedObject: clone(ev.involvedObject || {}),
				traceUID: ev.traceUID || null,
				origin: ev.origin || "source",
				eventType: ev.eventType || null,
				deliveryId: ev.deliveryId || null,
				replayedFromEventId: ev.replayedFromEventId || null,
				payload: clone(ev.payload || {}),
				signature: ev.signature ? clone(ev.signature) : null,
			},
			status,
		};
	}

	function traceDoc(uid, ns) {
		const tasks = state.tasks.filter((t) => t.traceUID === uid && t.ns === ns);
		const events = state.events.filter((e) => e.traceUID === uid && e.ns === ns);
		if (!tasks.length && !events.length) return null;
		const pruned = state.prunes
			.filter((p) => p.traceUID === uid && p.ns === ns)
			.map((p) => ({
				to: p.to,
				reason: p.reason,
				detail: p.detail,
				event: p.event,
				task: p.task,
			}));
		// trace 读模型是装配体：api/events.yaml 明确「不是资源、没有 apiVersion/kind/metadata」，
		// mock 不能多给，否则页面在预览里拿到的形状与真后端不一致（`deletedCapabilities` 恒空）。
		return {
			events: events.map((e) => eventResource(e, { ownPruneOnly: true })),
			tasks: tasks.map(taskResource),
			pruned: pruned,
			deletedCapabilities: [],
			relatedTraces: relatedTracesOf(uid, ns),
		};
	}

	function defaultTraceOutcome(uid, ns, doc) {
		const counts = { total: doc.tasks.length, succeeded: 0, failed: 0, running: 0, pending: 0, stopped: 0 };
		for (const task of doc.tasks || []) {
			const phase = task && task.status ? task.status.phase : "";
			if (phase === "cancelled" || phase === "abandoned") counts.stopped += 1;
			else if (Object.hasOwn(counts, phase) && phase !== "total") counts[phase] += 1;
		}
		const prunedItems = (doc.pruned || [])
			.map((p) => ({
				code: p && p.reason ? String(p.reason) : "",
				detail: p && p.detail ? String(p.detail) : "",
				target: p && p.to ? String(p.to) : "",
			}))
			.filter((p) => p.code || p.detail);
		const sourceEvent = (doc.events || []).find(
			(e) =>
				e &&
				e.spec &&
				e.spec.involvedObject &&
				e.spec.involvedObject.kind === "Source" &&
				e.spec.involvedObject.name !== "route",
		);
		return {
			kind: "unknown",
			tone: "neutral",
			summary: {
				kind: "unknown",
				value: "",
				reason: "",
				phase: "",
				artifacts: 0,
				attempt: null,
				maxAttempts: null,
				rootCount: 0,
				parts: [],
			},
			reasonCode: "",
			rawOutcome: "",
			phase: "",
			taskId: "",
			primaryTaskId: "",
			namespace: ns,
			capability: "",
			traceUID: uid,
			attempt: null,
			maxAttempts: null,
			durationMs: null,
			findings: "",
			error: "",
			resultSummary: "",
			links: [],
			artifacts: [],
			attention: [],
			roots: [],
			rootCount: 0,
			counts,
			eventsCount: (doc.events || []).length,
			prunedCount: (doc.pruned || []).length,
			prunedItems,
			prunedReasons: prunedItems.map((p) => p.code).filter(Boolean),
			source: sourceEvent && sourceEvent.spec.involvedObject ? sourceEvent.spec.involvedObject.name : "",
			eventType: sourceEvent && sourceEvent.spec ? sourceEvent.spec.eventType || "" : "",
			origin: sourceEvent && sourceEvent.spec ? sourceEvent.spec.origin || "" : "",
			waitingReason: "",
			needsHuman: false,
			unknown: true,
		};
	}

	function traceOutcome(uid, ns, doc) {
		const key = ns + "/" + uid;
		if (state.traceOutcomes && Object.hasOwn(state.traceOutcomes, key)) {
			return state.traceOutcomes[key];
		}
		return defaultTraceOutcome(uid, ns, doc);
	}

	// 重跑链上的序号（1-based）：沿 rerunOf 上溯，父行不在库里就停（与 store.RerunAttemptIndexes 同口径）。
	function attemptIndexOf(row, ns) {
		const byName = new Map(state.tasks.filter((t) => t.ns === ns).map((t) => [t.name, t]));
		let depth = 1;
		let cur = row;
		while (depth < 64 && cur && cur.rerunOf) {
			const up = byName.get(cur.rerunOf);
			if (!up) break;
			cur = up;
			depth++;
		}
		return depth;
	}

	function relatedTracesOf(uid, ns) {
		const rows = state.tasks.filter((t) => t.ns === ns);
		const parent = new Map(rows.filter((t) => t.rerunOf).map((t) => [t.name, t.rerunOf]));
		const byName = new Map(rows.map((t) => [t.name, t]));
		const visited = new Set(rows.filter((t) => t.traceUID === uid).map((t) => t.name));
		const queue = [...visited];
		while (queue.length) {
			const id = queue.shift();
			const next = [];
			if (parent.get(id)) next.push(parent.get(id));
			for (const [child, up] of parent) if (up === id) next.push(child);
			for (const n of next) {
				if (visited.has(n) || !byName.has(n)) continue;
				visited.add(n);
				queue.push(n);
			}
		}
		const out = new Set();
		for (const t of rows) if (visited.has(t.name) && t.traceUID !== uid) out.add(t.traceUID);
		return [...out].sort();
	}

	// edges 只读投影：能力边来自 `spec.next`，源入口边来自 `source.spec.targets`。
	// **没有 port / priority / mapping**：v4 没有端口，也没有候选排序。
	function edgeItems(ns) {
		const items = [];
		for (const cap of state.capabilities.filter((c) => c.ns === ns)) {
			const next = Array.isArray(cap.spec && cap.spec.next) ? cap.spec.next : [];
			next.forEach((ref) => {
				items.push({ from: cap.name, to: ref, kind: "capability" });
			});
		}
		for (const src of state.sources.filter((s) => s.ns === ns)) {
			(src.targets || []).forEach((t) => {
				items.push({ from: src.name, to: t.capability, kind: "source" });
			});
		}
		return items;
	}

	// deployments 只读事实（resource.yaml · DeploymentList）：一行 = 「某节点持有某 digest」。
	//
	// 契约是**裸 `{deployments:[…]}`**，不是 `*List` 信封、也不是资源信封 —— 行字段严格按
	// Deployment schema：id / namespaceId / nodeId / capabilityId / capability / version /
	// digest / state / reason / createdAt / updatedAt（**没有** v3 的 spec/node/status）。
	// 以前这里发 DeploymentList 信封 + 展平的 `node`，页面对照契约写了 apiList 也能跑 ——
	// 真实服务一接就把「不是 *List 信封」变成整块 malformed_list（mock 不该替契约圆谎）。
	function deploymentItems(ns) {
		return state.deployments
			.filter((d) => d.ns === ns)
			.map((d) => {
				const cap = state.capabilities.find(
					(c) => c.ns === ns && c.name === d.capability && c.version === d.version,
				);
				const updatedAt = unixSeconds(d.updatedAt);
				return {
					id: "dep_mock_" + ns + "_" + d.capability + "_" + d.node,
					namespaceId: "ns_mock_" + ns,
					nodeId: mockNodeUID(d.node),
					capabilityId: cap ? cap.uid : "cap_mock_" + ns + "_" + d.capability,
					capability: d.capability,
					version: d.version,
					digest: d.digest,
					// state 是**节点回报**的状态（pending | applied | failed | local），
					// 不是「当前/过期」——stale 是「行的 digest ≠ 能力当前 digest」的派生结果，
					// 由 capability 的 status.nodes / Deployed 条件单独算。
					state: d.state || "applied",
					reason: "",
					createdAt: updatedAt,
					updatedAt: updatedAt,
				};
			});
	}

	// mock 里的节点 id = Node.metadata.uid（真实服务里 deployments.node_id 存的就是它，
	// 不是节点名：页面按 nodeId 过滤/对齐）。
	function mockNodeUID(name) {
		const row = state.nodes.find((n) => n.name === name);
		return row && row.uid ? row.uid : "node_mock_" + name;
	}

	// 事实里的时间戳是 ISO 串；Deployment schema 的 createdAt/updatedAt 是**整数**秒。
	function unixSeconds(value) {
		const ms = typeof value === "number" ? value : Date.parse(String(value));
		return Number.isFinite(ms) ? Math.floor(ms / 1000) : 0;
	}

	// ---------- Stats（现有读模型形状，namespace 显式过滤）----------
	function statsDoc(ns) {
		const inNs = (list) => list.filter((x) => ns === "*" || x.ns === ns);
		const evs = inNs(state.events);
		const tks = inNs(state.tasks);
		const dayKey = (d) => {
			const m = String(d.getMonth() + 1).padStart(2, "0");
			const dd = String(d.getDate()).padStart(2, "0");
			return d.getFullYear() + "-" + m + "-" + dd;
		};
		const today = dayKey(new Date());
		const byPhase = (p) => tks.filter((t) => t.phase === p).length;
		const daily = (() => {
			const counts = new Map();
			for (const e of evs) {
				const d = new Date(e.createdAt);
				if (Number.isNaN(d.getTime())) continue;
				const k = dayKey(d);
				counts.set(k, (counts.get(k) || 0) + 1);
			}
			const out = [];
			for (let i = 0; i < 7; i++) {
				const d = new Date();
				d.setDate(d.getDate() - (6 - i));
				const key = dayKey(d);
				const real = counts.get(key) || 0;
				out.push({
					day: key,
					count: real,
				});
			}
			return out;
		})();
		const nodesInScope =
			ns === "*"
				? state.nodes.slice()
				: state.nodes.filter((n) => nodeEffectiveNamespaces(n).indexOf(ns) >= 0);
		return {
			total: evs.length,
			today: evs.filter((e) => {
				const d = new Date(e.createdAt);
				return !Number.isNaN(d.getTime()) && dayKey(d) === today;
			}).length,
			// No device delivery facts in this preview, never count terminal tasks as push success.
			succeededTasks: 0,
			finishedTasks: 0,
			totalEvents: evs.length,
			succeeded: byPhase("succeeded"),
			failed: byPhase("failed"),
			running: byPhase("running"),
			pending: byPhase("pending"),
			nodesOnline: nodesInScope.filter((n) => nodeOnline(n)).length,
			nodesTotal: nodesInScope.length,
			daily: daily,
		};
	}

	// ---------- 源的模板求值 / 派发计划 ----------
	//
	// `targets[].params` 只认 `$(payload)` / `$(payload.a.b)`（source.md §4.1）：
	// · 整个值**恰好**是一个引用 → 保留原类型；
	// · 掺了任何常量（哪怕只是一个空格）→ 字符串拼接；
	// · 取不到 → 剪枝 `param_missing`（不静默给空）；
	// · `$(vars.…)` / `$(params.…)` 在源参数里是**配置错误**（400 invalid_source_config）。
	const REF_RE = /\$\(([^)]*)\)/g;

	function templateRefs(value) {
		const src = String(value == null ? "" : value);
		const out = [];
		REF_RE.lastIndex = 0;
		let m;
		while ((m = REF_RE.exec(src))) out.push(m[1]);
		return out;
	}

	// 配置期校验：引用写成什么样才算合法（§4.1 / §6）。
	function templateError(value) {
		if (value && typeof value === "object") {
			for (const v of Object.values(value)) { const err = templateError(v); if (err) return err; }
			return null;
		}
		if (typeof value !== "string") return null;
		if (/\$\((?:vars|params)(?:\.|\))/.test(value)) return "vars/params references are invalid in source params";
		for (const match of value.matchAll(/\$\(payload[^)]*(?:\)|$)/g)) {
			if (!/^\$\(payload(?:\.(?:[A-Za-z_][A-Za-z0-9_]*|[0-9]+))*\)$/.test(match[0])) return "Invalid payload reference: " + match[0];
		}
		return null;
	}

	function lookupPayload(payload, path) {
		const segs = path.split(".").slice(1); // 去掉根名 payload
		let cur = payload;
		for (const s of segs) {
			if (cur == null || typeof cur !== "object" || !(s in cur)) {
				return { found: false };
			}
			cur = cur[s];
		}
		return { found: true, value: cur };
	}

	// 求值一个模板值 → {value} 或 {missing:"payload.xxx"}。
	function evalTemplate(value, payload) {
		if (value && typeof value === "object") {
			const result = Array.isArray(value) ? [] : {};
			for (const key of Object.keys(value)) {
				const out = evalTemplate(value[key], payload);
				if (out.missing) return out;
				result[key] = out.value;
			}
			return {value: result};
		}
		if (typeof value !== "string") return {value};
		const pattern = /\$\((payload(?:\.(?:[A-Za-z_][A-Za-z0-9_]*|[0-9]+))*)\)/g;
		const refs = [...value.matchAll(pattern)];
		if (!refs.length) return {value};
		if (refs.length === 1 && refs[0][0] === value) {
			const hit = lookupPayload(payload, refs[0][1]);
			return hit.found ? {value: clone(hit.value)} : {missing: refs[0][1]};
		}
		let missing;
		const result = value.replace(pattern, (_, path) => {
			const hit = lookupPayload(payload, path);
			if (!hit.found) {missing = path; return "";}
			return hit.value && typeof hit.value === "object" ? JSON.stringify(hit.value) : String(hit.value);
		});
		return missing ? {missing} : {value: result};
	}

	// 极简 JSON Schema 校验（只覆盖 payloadSchema / params 的常用子集：
	// type / required / properties / items / enum）。返回错误消息或 null。
	function validateSchema(schema, value, path) {
		if (!schema || typeof schema !== "object") return null;
		const p = path || "payload";
		if (schema.type) {
			const t = schema.type;
			const ok =
				(t === "object" && value && typeof value === "object" && !Array.isArray(value)) ||
				(t === "array" && Array.isArray(value)) ||
				(t === "string" && typeof value === "string") ||
				(t === "integer" && Number.isInteger(value)) ||
				(t === "number" && typeof value === "number") ||
				(t === "boolean" && typeof value === "boolean") ||
				(t === "null" && value === null);
			if (!ok) return p + " 期望 " + t;
		}
		if (Array.isArray(schema.enum) && schema.enum.indexOf(value) < 0) {
			return p + " 只允许 " + schema.enum.join("|");
		}
		if (schema.type === "object" || (schema.properties && typeof value === "object" && value)) {
			for (const key of schema.required || []) {
				if (value == null || !(key in value)) return p + " 缺少必填字段 " + key;
			}
			const props = schema.properties || {};
			for (const key of Object.keys(value || {})) {
				if (props[key]) {
					const msg = validateSchema(props[key], value[key], p + "." + key);
					if (msg) return msg;
				}
			}
		}
		return null;
	}

	function schemaPropType(cap, field) {
		const props = (cap.spec && cap.spec.params && cap.spec.params.properties) || {};
		return props[field] && props[field].type ? props[field].type : null;
	}

	function coerceTo(v, type) {
		if (!type) return { ok: true, value: v };
		if (type === "integer") {
			const n = typeof v === "string" && v.trim() !== "" ? Number(v) : v;
			if (Number.isInteger(n)) return { ok: true, value: n };
			return { ok: false };
		}
		if (type === "number") {
			const n = typeof v === "string" && v.trim() !== "" ? Number(v) : v;
			if (typeof n === "number" && Number.isFinite(n)) return { ok: true, value: n };
			return { ok: false };
		}
		if (type === "string") {
			return { ok: true, value: v == null ? "" : String(v) };
		}
		if (type === "boolean") {
			if (typeof v === "boolean") return { ok: true, value: v };
			if (v === "true" || v === "false") return { ok: true, value: v === "true" };
			return { ok: false };
		}
		return { ok: true, value: v };
	}

	/**
	 * planDispatch —— 算出「这条配置会派发什么、会剪什么」，**不产生副作用**。
	 *
	 * fire 与 dry-run（集合 / 单源）共用它：两边必须给出**一致**的判定，
	 * 否则用户会看到"试运行说能跑、一点真跑却剪枝了"这种最伤信任的差异。
	 *
	 * 剪枝词表（source.md §6，封闭集合）：`no_target` / `event_schema` /
	 * `param_missing` / `param_schema` / `param_type`。
	 */
	function planDispatch(source, payload) {
		const tasks = [];
		const pruned = [];
		const targets = source.targets || [];

		// 没有 target：事件照常入库，留一条 no_target（合法状态，不是错误）
		if (!targets.length) {
			return {
				tasks: [],
				pruned: [{ to: null, reason: "no_target", detail: "源没有配置 targets" }],
			};
		}

		// 入口级：载荷不符合 payloadSchema 就一条都不派（不是逐 target 的事）
		const schema = source.config && source.config.payloadSchema;
		if (schema) {
			const msg = validateSchema(schema, payload || {}, "payload");
			if (msg) {
				return {
					tasks: [],
					pruned: [{ to: null, reason: "event_schema", detail: msg }],
				};
			}
		}

		for (const t of targets) {
			const cap = resolveCapRef(t.capability, source.ns);
			if (!cap) {
				// 目标解析不到 = 这条入口到不了任何地方；剪枝词表里没有专门的码，
				// 用 no_target 记录并把人话放进 detail（源体检同时会报 blocked）。
				pruned.push({
					to: t.capability,
					reason: "no_target",
					detail: "目标能力 " + t.capability + " 不存在（配置未生效）",
				});
				continue;
			}
			const params = {};
			let dropped = false;
			for (const key of Object.keys(t.params || {})) {
				const raw = t.params[key];
				const out = evalTemplate(raw, payload || {});
				if (out.missing) {
					pruned.push({
						to: t.capability,
						reason: "param_missing",
						field: key,
						detail: "参数 " + key + " 取不到 " + out.missing,
					});
					dropped = true;
					break;
				}
				const want = typeof raw === "string" && /\$\(payload/.test(raw) ? schemaPropType(cap, key) : null;
				const conv = coerceTo(out.value, want);
				if (!conv.ok) {
					pruned.push({
						to: t.capability,
						reason: "param_type",
						field: key,
						detail: "参数 " + key + " 期望 " + want + "，求值得到 " + JSON.stringify(out.value),
					});
					dropped = true;
					break;
				}
				params[key] = conv.value;
			}
			if (dropped) continue;

			for (const [key, prop] of Object.entries((cap.spec.params && cap.spec.params.properties) || {})) {
				if (!(key in params) && prop.default !== undefined) params[key] = clone(prop.default);
			}
			const msg = validateParams(cap, params);
			if (msg) {
				pruned.push({
					to: t.capability,
					reason: "param_schema",
					detail: cap.name + "@" + cap.version + " " + msg,
				});
				continue;
			}
			tasks.push({
				capability: cap.name,
				version: cap.version,
				digest: cap.digest,
				params: params,
			});
		}
		return { tasks: tasks, pruned: pruned };
	}

	function validateParams(cap, params) {
		const schema = (cap.spec && cap.spec.params) || {};
		for (const key of schema.required || []) {
			if (!(key in (params || {}))) return "params." + key + " 必填";
		}
		const props = schema.properties || {};
		for (const key of Object.keys(params || {})) {
			if (!props[key]) continue;
			const msg = validateSchema(props[key], params[key], "params." + key);
			if (msg) return msg;
		}
		return null;
	}

	// ===== 能力模板（保留域：`GET /v1/capability-templates` 的 cluster 读模型）=====
	//
	// 9 个内置模板：5 个 script + 4 个 agent。字段（key/label/type/required/
	// options/help）必须和真后端 `internal/artifact/templates.go` 一字不差 ——
	// 控制台要按字段**推导 paramsSchema**，字段错了演示出来的参数契约就是假的。
	//
	// v4 起模板不再有 `outputs`（没有端口这个概念），只剩 script / requires。
	// script 正文这里做了精简（真后端给的是完整正文）：模板脚本在控制台里
	// 是原样展示 + 允许改的东西，精简不影响页面行为，但保留 shebang 和
	// ANOTIFY_PARAM_* 的用法，好让「改脚本」演示出来的东西仍然像真的。
	// ===== 能力模板（CONTRACT-artifact §8）=====
	//
	// 9 个内置模板：5 个 script + 4 个 agent。字段（key/label/type/required/
	// options/help）必须和真后端 `internal/artifact/templates.go` 一字不差 ——
	// 控制台要按字段**推导 paramsSchema**，字段错了演示出来的参数契约就是假的。
	//
	// script 正文这里做了精简（真后端给的是完整正文）：模板脚本在控制台里
	// 是原样展示 + 允许改的东西，精简不影响页面行为，但保留 shebang 和
	// ANOTIFY_PARAM_* 的用法，好让「改脚本」演示出来的东西仍然像真的。
	function mockTemplates() {
		const agentPrompt = (label, help) => ({
			key: "prompt",
			label: label || "提示词",
			type: "text",
			required: true,
			default: "",
			help: help || "",
		});
		const sh = (body) => ["#!/bin/bash", "set -euo pipefail", 'cd "$ANOTIFY_WORKDIR"', ""]
			.concat(body)
			.concat([""])
			.join("\n");

		return [
			{
				id: "script.blank",
				displayName: "空白脚本",
				category: "script",
				description: "从零开始写一段 bash。参数通过 ANOTIFY_PARAM_* 环境变量读取。",
				fields: [],
				script: sh([
					'echo "capability: $ANOTIFY_CAPABILITY"',
					'echo "digest:     $ANOTIFY_DIGEST"',
					'echo "params:     $ANOTIFY_PARAMS"',
				]),
				requires: [],
				timeoutSec: 900,
			},
			{
				id: "script.http",
				displayName: "HTTP 请求",
				category: "script",
				description: "按参数发一个 HTTP 请求，输出响应体。",
				fields: [
					{ key: "url", label: "URL", type: "string", required: true, default: "", help: "完整地址，含 scheme" },
					{
						key: "method",
						label: "方法",
						type: "select",
						required: false,
						default: "POST",
						options: ["GET", "POST", "PUT", "PATCH", "DELETE"],
						help: "",
					},
					{ key: "body", label: "请求体", type: "text", required: false, default: "", help: "JSON 文本；留空发送 {}" },
				],
				script: sh([
					'curl -fsS -X "${ANOTIFY_PARAM_METHOD:-POST}" \\',
					"  -H 'content-type: application/json' \\",
					'  --data "${ANOTIFY_PARAM_BODY:-{}}" \\',
					'  "$ANOTIFY_PARAM_URL"',
				]),
				requires: ["curl"],
				timeoutSec: 120,
			},
			{
				id: "script.git",
				displayName: "拉取 Git 仓库",
				category: "script",
				description: "浅克隆一个仓库到工作目录并输出最近一次提交。",
				fields: [
					{ key: "repo", label: "仓库地址", type: "string", required: true, default: "", help: "https 或 ssh 地址" },
					{ key: "ref", label: "分支 / 标签", type: "string", required: false, default: "", help: "留空用默认分支" },
				],
				script: sh([
					"args=(--depth 1)",
					'if [ -n "${ANOTIFY_PARAM_REF:-}" ]; then',
					'  args+=(--branch "$ANOTIFY_PARAM_REF")',
					"fi",
					'git clone "${args[@]}" "$ANOTIFY_PARAM_REPO" work',
					"cd work",
					"git log -1 --stat",
				]),
				requires: ["git"],
				timeoutSec: 900,
			},
			{
				id: "script.test",
				displayName: "跑测试",
				category: "script",
				description: "在工作目录里执行一条测试命令。退出码非 0 视为任务失败。",
				fields: [
					{ key: "command", label: "测试命令", type: "string", required: true, default: "make test", help: "" },
				],
				script: sh(['bash -c "$ANOTIFY_PARAM_COMMAND"']),
				requires: [],
				timeoutSec: 1800,
			},
			{
				id: "script.notify",
				displayName: "回调 Webhook",
				category: "script",
				description: "把标题和正文 POST 到一个 webhook 地址。",
				fields: [
					{ key: "webhook_url", label: "Webhook 地址", type: "string", required: true, default: "", help: "" },
					{ key: "title", label: "标题", type: "string", required: false, default: "", help: "" },
					{ key: "body", label: "正文", type: "text", required: false, default: "", help: "" },
				],
				script: sh([
					"payload=$(jq -n \\",
					'  --arg t "${ANOTIFY_PARAM_TITLE:-}" \\',
					'  --arg b "${ANOTIFY_PARAM_BODY:-}" \\',
					"  '{title: \$t, body: \$b}')",
					'curl -fsS -X POST -H \'content-type: application/json\' --data "$payload" \\',
					'  "$ANOTIFY_PARAM_WEBHOOK_URL"',
				]),
				requires: ["curl", "jq"],
				timeoutSec: 120,
			},
			{
				id: "agent.tui",
				displayName: "hc 托管 TUI Agent",
				category: "agent",
				description: "把一个任务交给 hc 托管的 TUI agent（pi / claude / codex …），agent 自己按提示词里的 emit 契约上报。",
				fields: [
					{ key: "agent", label: "Agent", type: "select", required: false, default: "pi", options: ["pi", "claude", "codex", "gemini", "cursor", "opencode"], help: "必须是 hc 认得的 agent（它靠命令行认 agent）" },
					{ key: "agent_args", label: "Agent 参数", type: "string", required: false, default: "", help: "原样拼到命令行：--model gpt-6.1-sol --thinking medium" },
					{ key: "ports", label: "产出说明", type: "text", required: false, default: "", help: "每行一条：先写什么时候 emit，再写内容期望" },
					{ key: "space", label: "空间（标签）", type: "string", required: false, default: "default", help: "label anotify.space=<值>" },
					{ key: "worktree", label: "Worktree", type: "select", required: false, default: "off", options: ["off", "new", "existing"], help: "new = 节点自己 git worktree add 再交给 agent" },
					{ key: "branch", label: "分支", type: "string", required: false, default: "anotify/{{trace8}}-{{seq}}", help: "仅 worktree=new；由节点在任务期展开" },
					{ key: "base", label: "起点", type: "string", required: false, default: "HEAD", help: "仅 worktree=new" },
					{ key: "worktree_path", label: "Worktree 路径", type: "string", required: false, default: "", help: "existing 必填" },
					{ key: "worktree_cleanup", label: "结束后清理", type: "select", required: false, default: "remove", options: ["remove", "keep"], help: "仅 worktree=new 且任务成功时" },
					agentPrompt("任务正文", "交给 agent 的提示词"),
					{ key: "timeout_sec", label: "任务上限（秒）", type: "number", required: false, default: "3600", help: "整个任务的上限" },
				],
				script: sh([
					"hc server status >/dev/null || { echo \"hc_core_unreachable: hc core 不可用\" >&2; exit 1; }",
					'task_json=".anotify/task.json"; chmod 600 "$task_json"',
					'hc run --bg --outlive-parent --keep --no-notify \\',
					'  --name "anotify-${ANOTIFY_TRACE_ID:-local}" --label "anotify.space=${ANOTIFY_PARAM_SPACE:-default}" \\',
					'  --cwd "$PWD" -- "${ANOTIFY_PARAM_AGENT:-pi}" "$ANOTIFY_PARAM_PROMPT"',
				]),
				requires: ["hc", "git"],
				timeoutSec: 3600,
			},
			{
				id: "agent.claude",
				displayName: "Claude Code",
				category: "agent",
				description: "用 Claude Code 执行一段提示词。密钥留在机器上（机器需已装 llm 与登录态）。",
				fields: [
					agentPrompt(),
					{ key: "model", label: "模型", type: "string", required: false, default: "", help: "留空用默认" },
					{ key: "tools", label: "允许的工具", type: "string", required: false, default: "", help: "逗号分隔，留空用默认" },
				],
				script: sh([
					"args=(--print)",
					'if [ -n "${ANOTIFY_PARAM_MODEL:-}" ]; then',
					'  args+=(--model "$ANOTIFY_PARAM_MODEL")',
					"fi",
					'if [ -n "${ANOTIFY_PARAM_TOOLS:-}" ]; then',
					'  args+=(--allowedTools "$ANOTIFY_PARAM_TOOLS")',
					"fi",
					'claude "${args[@]}" "$ANOTIFY_PARAM_PROMPT"',
				]),
				requires: ["claude"],
				timeoutSec: 3600,
			},
			{
				id: "agent.codex",
				displayName: "Codex",
				category: "agent",
				description: "用 Codex CLI 执行一段提示词。密钥留在机器上。",
				fields: [agentPrompt()],
				script: sh(['codex exec "$ANOTIFY_PARAM_PROMPT"']),
				requires: ["codex"],
				timeoutSec: 3600,
			},
			{
				id: "agent.pi",
				displayName: "PI",
				category: "agent",
				description: "用 PI 执行一段提示词。密钥留在机器上。",
				fields: [
					agentPrompt(),
					{ key: "model", label: "模型", type: "string", required: false, default: "", help: "留空用默认" },
				],
				script: sh([
					'if [ -n "${ANOTIFY_PARAM_MODEL:-}" ]; then',
					'  pi --print -m "$ANOTIFY_PARAM_MODEL" -p "$ANOTIFY_PARAM_PROMPT"',
					"else",
					'  pi --print -p "$ANOTIFY_PARAM_PROMPT"',
					"fi",
				]),
				requires: ["pi"],
				timeoutSec: 3600,
			},
			{
				id: "agent.custom",
				displayName: "自定义 Agent CLI",
				category: "agent",
				description: "调用任意已安装在机器上的 Agent 命令行。",
				fields: [
					{
						key: "agent_command",
						label: "命令名",
						type: "string",
						required: true,
						default: "",
						help: "例如 aider / amp / cursor-agent",
					},
					agentPrompt(),
				],
				script: sh(['"$ANOTIFY_PARAM_AGENT_COMMAND" "$ANOTIFY_PARAM_PROMPT"']),
				requires: [],
				timeoutSec: 3600,
			},
		];
	}

	// ---------- 资源 YAML（由存储的规范化定义重建）----------
	//
	function renderDoc(kindId, doc) {
		const yamldoc = window.AnotifyYamlDoc;
		if (!yamldoc) throw new Error("yamldoc.js 未加载：/yaml 路由需要它（layout 里同步引入）");
		return yamldoc.render(kindId, doc);
	}
	// 能力的定义文档：完整 spec（含 run.files 全文）—— 不是读投影。
	function capabilityYaml(row) {
		const meta = { name: row.name };
		if (row.displayName) meta.displayName = row.displayName;
		meta.version = row.version;
		return renderDoc("Capability", { apiVersion: API_VERSION, kind: "Capability", metadata: meta, spec: clone(row.spec || {}) });
	}
	// 源的定义文档：用**读投影的脱敏 config**（hookUrl/secretSet），所以文档里
	// 一定没有 token/secret 明文（凭据只写不读，写回时留空 = 保留）。
	function sourceYaml(row) {
		const meta = { name: row.name };
		if (row.displayName) meta.displayName = row.displayName;
		return renderDoc("Source", { apiVersion: API_VERSION, kind: "Source", metadata: meta, spec: sourceResource(row).spec });
	}

	// ---------- 资源文档读取器（只服务两条 POST …/yaml，契约 §5.4）----------
	//
	// 预览态要把「粘贴的整份文档」读成**写信封**，才能交回既有的 create 处理器
	// （不另写一套存储，也不另写一套同名语义）。真服务端用 internal/yamldoc 严格
	// 解析；这里只覆盖控制台真能粘贴出来的子集：映射、序列、字面量块（| >）、
	// 行内集合、引号标量、行尾注释。不支持的语法**显式报错**，绝不当成 {} ——
	// 「解析失败」和「文档是空的」必须长得不一样。
	// 为什么不复用 partials.js 的 playbook 读取器：它的注释把它限死在 playbook 包
	// （契约 D8 的理由），这里要读的是资源文档；两套语义混用比一段小解析器更贵。
	function readResourceDoc(source) {
		const text = String(source == null ? "" : source);
		// JSON 也是 YAML：先试一次（粘 JSON 文档不该被拒）
		try {
			const asJson = JSON.parse(text);
			if (asJson && typeof asJson === "object" && !Array.isArray(asJson)) return asJson;
		} catch (e) {
			/* 不是 JSON：按 YAML 继续读 */
		}
		const lines = text.replace(/\r\n?/g, "\n").split("\n");
		let at = 0;
		const fail = (message, line) => {
			throw Object.assign(new Error(message), { line: line || 0 });
		};
		// 去行尾注释（引号里的 # 不算）并去右侧空白；缩进原样保留
		const strip = (line) => {
			let quote = "";
			for (let i = 0; i < line.length; i++) {
				const ch = line[i];
				if (quote) {
					if (ch === "\\" && quote === '"') i++;
					else if (ch === quote) quote = "";
				} else if (ch === '"' || ch === "'") quote = ch;
				else if (ch === "#" && (i === 0 || /\s/.test(line[i - 1]))) return line.slice(0, i).replace(/\s+$/, "");
			}
			return line.replace(/\s+$/, "");
		};
		const indentOf = (line) => /^ */.exec(line)[0].length;
		const blank = (line) => {
			const body = strip(line).trim();
			return !body || body === "---" || body === "...";
		};
		const skip = () => {
			while (at < lines.length && blank(lines[at])) at++;
		};
		// 找「键与值之间的冒号」：后面必须是空白或行尾，且不在引号里
		const colonAt = (body) => {
			let quote = "";
			for (let i = 0; i < body.length; i++) {
				const ch = body[i];
				if (quote) {
					if (ch === "\\" && quote === '"') i++;
					else if (ch === quote) quote = "";
				} else if (ch === '"' || ch === "'") quote = ch;
				else if (ch === ":" && (i + 1 === body.length || /\s/.test(body[i + 1]))) return i;
			}
			return -1;
		};
		// 行内集合的顶层逗号切分（引号与嵌套里不切）
		const cutFlow = (body) => {
			const out = [];
			let quote = "",
				depth = 0,
				start = 0;
			for (let i = 0; i < body.length; i++) {
				const ch = body[i];
				if (quote) {
					if (ch === "\\" && quote === '"') i++;
					else if (ch === quote) quote = "";
					continue;
				}
				if (ch === '"' || ch === "'") quote = ch;
				else if (ch === "[" || ch === "{") depth++;
				else if (ch === "]" || ch === "}") depth--;
				else if (ch === "," && depth === 0) {
					out.push(body.slice(start, i));
					start = i + 1;
				}
			}
			out.push(body.slice(start));
			return out;
		};
		const scalarOf = (raw, line) => {
			const body = raw.trim();
			if (!body) return null;
			if (/^[|>]/.test(body)) fail("块标量只能写在键的冒号后面", line);
			if (/^[!&*]|^<<:/.test(body)) fail("不支持锚点 / 别名 / 标签", line);
			if (body.startsWith('"')) {
				try {
					return JSON.parse(body);
				} catch (e) {
					fail("双引号标量没有闭合或转义非法", line);
				}
			}
			if (body.startsWith("'")) {
				if (body.length < 2 || !body.endsWith("'")) fail("单引号标量没有闭合", line);
				return body.slice(1, -1).replaceAll("''", "'");
			}
			if (body.startsWith("[") || body.startsWith("{")) {
				const closing = body[0] === "[" ? "]" : "}";
				const inner = body.endsWith(closing) ? body.slice(1, -1) : body.slice(1);
				if (body[0] === "[") {
					return inner.trim() ? cutFlow(inner).map((part) => scalarOf(part, line)) : [];
				}
				const out = {};
				if (!inner.trim()) return out;
				for (const part of cutFlow(inner)) {
					const colon = colonAt(part);
					if (colon < 0) fail("行内映射缺少冒号", line);
					out[String(scalarOf(part.slice(0, colon), line))] = scalarOf(part.slice(colon + 1), line);
				}
				return out;
			}
			if (body === "true") return true;
			if (body === "false") return false;
			if (body === "null" || body === "~") return null;
			if (/^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:e[+-]?\d+)?$/i.test(body)) return Number(body);
			return body;
		};
		function valueOf(rest, owner, line) {
			// 字面量块（| / >，可带 - / + 收尾策略）：按缩进整段收进来
			if (/^[|>][+-]?$/.test(rest)) {
				const chunk = [];
				let contentIndent = null;
				while (at < lines.length) {
					const row = lines[at];
					if (row.trim() && indentOf(row) <= owner) break;
					if (row.trim() && contentIndent == null) contentIndent = indentOf(row);
					if (row.trim() && indentOf(row) < contentIndent) fail("块标量里的缩进不一致", at + 1);
					chunk.push(row.trim() ? row.slice(contentIndent) : "");
					at++;
				}
				let out = chunk.join("\n");
				if (rest[0] === ">") out = out.replace(/([^\n])\n(?=[^\n])/g, "$1 ");
				if (rest.endsWith("-")) return out.replace(/\n+$/, "");
				if (rest.endsWith("+")) return out + "\n";
				return out.replace(/\n+$/, "") + "\n";
			}
			if (rest) return scalarOf(rest, line);
			skip();
			return at < lines.length && indentOf(lines[at]) > owner ? block(indentOf(lines[at])) : null;
		}
		function block(level) {
			skip();
			const sequence = /^-(\s|$)/.test(strip(lines[at]).slice(level));
			const out = sequence ? [] : {};
			while (at < lines.length) {
				skip();
				if (at >= lines.length) break;
				const row = lines[at];
				if (indentOf(row) < level) break;
				if (indentOf(row) > level) fail("缩进不一致", at + 1);
				const body = strip(row).slice(level);
				const line = at + 1;
				at++;
				if (sequence) {
					if (!/^-(\s|$)/.test(body)) fail("序列与映射混在同一节", line);
					const rest = body.replace(/^-/, "").trim();
					const colon = colonAt(rest);
					if (colon > 0) {
						const item = {};
						const key = scalarOf(rest.slice(0, colon), line);
						if (typeof key !== "string" || !key) fail("映射键必须是字符串", line);
						item[key] = valueOf(rest.slice(colon + 1).trim(), level, line);
						// `- key: v` 之后同一项的兄弟键，缩进比 `- ` 更深
						skip();
						if (at < lines.length && indentOf(lines[at]) > level) {
							const more = block(indentOf(lines[at]));
							if (!more || typeof more !== "object" || Array.isArray(more)) fail("序列项里只能是映射", at);
							Object.assign(item, more);
						}
						out.push(item);
					} else {
						out.push(valueOf(rest, level, line));
					}
					continue;
				}
				const colon = colonAt(body);
				if (colon < 0) fail("缺少冒号的映射行", line);
				const key = scalarOf(body.slice(0, colon), line);
				if (typeof key !== "string" || !key) fail("映射键必须是字符串", line);
				if (Object.prototype.hasOwnProperty.call(out, key)) fail("重复的键「" + key + "」", line);
				out[key] = valueOf(body.slice(colon + 1).trim(), level, line);
			}
			return out;
		}
		skip();
		if (at >= lines.length) return null;
		const doc = block(indentOf(lines[at]));
		skip();
		if (at < lines.length) fail("无法解析的行", at + 1);
		return doc;
	}

	// `metadata:` 那行的行号（1-based；找不到给 0）：模缺少 metadata.name 时的定位点
	// 与真服务端同口径（Line = 父节点行，契约 §2 要点 6）。
	function metadataLineOf(text) {
		const lines = String(text).replace(/\r\n?/g, "\n").split("\n");
		for (let i = 0; i < lines.length; i++) if (/^ *metadata:(\s|$)/.test(lines[i])) return i + 1;
		return 0;
	}

	// 把一条 POST …/yaml 的 `{yaml}` 请求体读成写信封（或一个 400 响应）。
	// 契约 §5.4 的最小语义：空文档 / 缺 metadata.name 走带行号的 invalid_yaml，
	// 其余一律交回既有 create 处理器（同名折叠、唯一索引冲突都由它们决定）。
	function yamlWriteBody(ctx, kind) {
		const raw = ctx.body && typeof ctx.body.yaml === "string" ? ctx.body.yaml : "";
		if (!raw.trim()) return { err: statusErr(400, "BadRequest", "yaml 文档为空") };
		const yamlError = (field, message) => ({
			err: statusErr(400, "invalid_yaml", message, { causes: [{ reason: "invalid_yaml", field: field, message: message }] }),
		});
		let doc;
		try {
			doc = readResourceDoc(raw);
		} catch (e) {
			return yamlError("", "第 " + (e.line || 1) + " 行：" + (e.message || "无法解析"));
		}
		if (!doc || typeof doc !== "object" || Array.isArray(doc)) return yamlError("", "文档必须是一个映射");
		const metaLine = metadataLineOf(raw);
		const name = doc.metadata && typeof doc.metadata === "object" ? doc.metadata.name : null;
		if (name == null || String(name).trim() === "") {
			return yamlError("metadata.name", "第 " + (metaLine || 1) + " 行 metadata.name：必填字段缺失");
		}
		// 省略 kind 时按端点定（真服务端也会对齐：kind_mismatch 只报写错的那个）
		if (doc.kind == null) doc.kind = kind;
		return { doc: doc };
	}

	// ---------- 路由表 ----------
	//
	// 每个条目：(method, 正则) → handler(ctx) → Response
	// ctx 里：m（正则捕获）、query（.get）、body（JSON）、path。
	const routes = [];
	function on(method, pattern, handler) {
		routes.push({ method: method, pattern: pattern, handler: handler });
	}

	// 命名空间存在性：v4 的 ns 私有资源路径里 ns 是**定位器**，不存在就 404。
	function nsRow(name) {
		return state.namespaces.find((n) => n.name === name) || null;
	}
	function nsMissing(name) {
		return name === "*" ? null : nsRow(name) ? null : notFound("命名空间 ");
	}

	// `namespace` query 必填（stats / console.events 不再默认全 ns）。
	function requireNamespace(query) {
		const ns = query.get("namespace");
		if (ns == null || ns === "") {
			return {
				err: badRequest(
					"BadRequest",
					"namespace query 必填：v4 没有默认的全命名空间返回",
				),
			};
		}
		if (ns !== "*" && !nsRow(ns)) return { err: notFound("命名空间 ") };
		return { ns: ns };
	}

	const findCap = (ns, name) =>
		state.capabilities.find((c) => c.ns === ns && c.name === name) || null;
	const findSource = (ns, name) =>
		state.sources.find((s) => s.ns === ns && s.name === name) || null;
	const findTask = (ns, name) =>
		state.tasks.find((t) => t.ns === ns && t.name === name) || null;

	// 名称规则与 capability.md §2 的 metadata.name 一致（源/能力共用）。
	const NAME_RE = /^[a-z0-9][a-z0-9._-]{0,62}$/;

	// AUTH1: retained identity errors are {error}, never resource Status.
	// This is a private, known-user preview fixture, NOT backend authentication.
	const mockSession = "mock-preview-demo-session";
	const loginAttempts = new Map();
	function authResponse(body, code = 200) {
		const text = JSON.stringify(body);
		const type = "application/json; charset=utf-8";
		if (typeof Response === "function") return new Response(text, { status: code, headers: { "Content-Type": type } });
		const headers = new Map([["content-type", type]]);
		return { status: code, ok: code >= 200 && code < 300, headers: { get: k => headers.get(k.toLowerCase()) || null, set: (k, v) => headers.set(k.toLowerCase(), v) }, json: async () => body, text: async () => text };
	}
	const identityError = (code, error) => authResponse({ error }, code);
	const anonymous = () => authResponse({ error: "未登录" }, 401);
	const hasSession = () => !state.auth.loggedOut && String(document.cookie || "").split(";").some(c => c.trim() === "anotify_session=" + mockSession);
	function sessionCookie(clear = false) {
		const expires = new Date(clear ? 0 : Date.now() + 7 * 86400000).toUTCString();
		const cookie = "anotify_session=" + (clear ? "" : mockSession) + "; Path=/; SameSite=Lax; Expires=" + expires;
		document.cookie = cookie; // JS cookie only in explicit preview; real server owns HttpOnly.
		return cookie.replace("; SameSite", "; HttpOnly; SameSite");
	}
	if (!state.auth.loggedOut) sessionCookie();
	function loginLimited(key) {
		const time = Date.now(), old = loginAttempts.get(key);
		const bucket = old && old.until > time ? old : { count: 0, until: time + 60000 };
		loginAttempts.set(key, bucket);
		if (++bucket.count <= 10) return null;
		const res = identityError(429, "请求过于频繁，请稍后再试");
		res.headers.set("Retry-After", String(Math.max(1, Math.ceil((bucket.until - time) / 1000))));
		return res;
	}
	on("GET", /^\/v1\/auth\/me$/, () => hasSession() ? json(ME) : anonymous());
	on("GET", /^\/v1\/auth\/registration$/, () => json({ registration: "open" }));
	on("POST", /^\/v1\/auth\/password\/login$/, ctx => {
		const ipLimit = loginLimited("preview-ip"); if (ipLimit) return ipLimit;
		const { username, password } = ctx.body || {};
		if (typeof username !== "string" || !username.trim() || typeof password !== "string" || !password) return identityError(400, "缺少 username 或 password");
		const userLimit = loginLimited("user:" + username.trim().toLowerCase()); if (userLimit) return userLimit;
		if (username.trim() !== ME.username || !state.auth.passwordHash || mockDigest(password) !== state.auth.passwordHash) return identityError(401, "Username or password is incorrect");
		state.auth.loggedOut = false;
		if (typeof sessionStorage !== "undefined") sessionStorage.removeItem("anotify.mock.loggedOut");
		const res = authResponse({ ok: true }); res.headers.set("Set-Cookie", sessionCookie()); return res;
	});
	on("POST", /^\/v1\/auth\/logout$/, () => {
		state.auth.loggedOut = true;
		if (typeof sessionStorage !== "undefined") sessionStorage.setItem("anotify.mock.loggedOut", "1");
		const res = authResponse({ ok: true }); res.headers.set("Set-Cookie", sessionCookie(true)); return res;
	});
	// ===== 命名空间（cluster，读 + 建）=====
	//
	// 读要 `NamespaceList` 信封（`ensureScope` 靠 items[].metadata.name 选默认范围），
	// 建也是信封进、信封出。v3 的 `{namespaces:[{id,slug,name}]}` 已删除。
	on("GET", /^\/v1\/namespaces$/, () =>
		json(listOf("NamespaceList", state.namespaces.map(namespaceResource))),
	);

	on("POST", /^\/v1\/namespaces$/, (ctx) => {
		const body = ctx.body;
		const derr = validateWriteBody(body, "Namespace", null);
		if (derr) return derr;
		const name = String((body.metadata && body.metadata.name) || "").trim();
		if (!NAME_RE.test(name)) {
			return badRequest("BadRequest", "metadata.name 只允许小写字母/数字/._-，且以字母或数字开头");
		}
		if (nsRow(name)) return statusErr(409, "AlreadyExists", "命名空间 " + name + " 已存在");
		const row = {
			name: name,
			displayName: (body.metadata && body.metadata.displayName) || name,
			uid: "ns_mock_" + name,
			rv: nextRV(),
			createdAt: isoNow(),
		};
		state.namespaces.push(row);
		state.nsVars[name] = clone((body.spec && body.spec.vars) || {});
		return json(namespaceResource(row), 201);
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)$/, (ctx) => {
		const name = decodeURIComponent(ctx.m[1]);
		const row = nsRow(name);
		if (!row) return notFound("命名空间 ");
		return json(namespaceResource(row));
	});

	on("PATCH", /^\/v1\/namespaces\/([^/]+)$/, (ctx) => {
		const name = decodeURIComponent(ctx.m[1]);
		const row = nsRow(name);
		if (!row) return notFound("命名空间 ");
		const body = ctx.body;
		const derr = validateWriteBody(body, "Namespace", null);
		if (derr) return derr;
		const meta = (body && body.metadata) || {};
		if (meta.name && String(meta.name) !== row.name) return badRequest("name_immutable", "metadata.name is immutable");
		const displayName = String(meta.displayName == null ? "" : meta.displayName).trim();
		if (!displayName) return badRequest("BadRequest", "metadata.displayName is required");
		const cas = checkCas(body, row);
		if (cas) return cas;
		row.displayName = displayName;
		row.rv = nextRV();
		return json(namespaceResource(row));
	});

	on("DELETE", /^\/v1\/namespaces\/([^/]+)$/, (ctx) => {
		const name = decodeURIComponent(ctx.m[1]);
		const row = nsRow(name);
		if (!row) return notFound("命名空间 ");
		if (state.namespaces.length <= 1) return badRequest("BadRequest", "不允许删除最后一个命名空间");
		const cas = checkCasQuery(ctx.query, row);
		if (cas) return cas;
		const owned = [["capabilities", state.capabilities], ["sources", state.sources], ["playbooks", state.playbooks], ["tasks", state.tasks], ["events", state.events], ["deployments", state.deployments]];
		const blocking = owned.map(([label, list]) => [label, list.filter((row => row.ns === name)).length]).filter(([, n]) => n > 0).map(([label, n]) => label + "=" + n);
		const force = ctx.query.get("force") === "true" || ctx.query.get("force") === "1";
		if (blocking.length && !force) {
			return statusErr(409, "Conflict", "namespace is not empty", {
				causes: blocking.map((message) => ({ reason: "Conflict", field: "blocking", message: message })),
			});
		}
		state.namespaces.splice(state.namespaces.indexOf(row), 1);
		delete state.nsVars[name];
		delete state.nsConfig[name];
		for (const [, list] of owned) {
			for (let i = list.length - 1; i >= 0; i--) if (list[i].ns === name) list.splice(i, 1);
		}
		return noContent();
	});

	// ===== Node/config (W4/W5/A3): one fact and CAS per node =====
	const configObject = v => !!v && typeof v === "object" && !Array.isArray(v);
	const findNode = name => state.nodes.find(n => n.name === name);
	function nodeCliAccount(row) {
		if (!state.cliAccounts[row.name]) {
			state.cliAccounts[row.name] = {
				id: "nsa_mock_" + row.name,
				rv: 1,
				enabled: false,
				scopes: [],
				namespaces: [],
				credentialIssued: false,
				credentialVersion: 0,
				credentialHash: "",
				rotatedAt: "",
				lastUsedAt: "",
			};
		}
		return state.cliAccounts[row.name];
	}
	function nodeCliAccountRV(acct) {
		return acct.id + ":" + acct.rv;
	}
	function nodeCliAccessResource(row, acct) {
		const status = { credentialIssued: acct.credentialIssued, credentialVersion: acct.credentialVersion };
		if (acct.rotatedAt) status.rotatedAt = acct.rotatedAt;
		if (acct.lastUsedAt) status.lastUsedAt = acct.lastUsedAt;
		return {
			apiVersion: API_VERSION,
			kind: "NodeCLIAccess",
			metadata: { name: row.name, uid: acct.id, resourceVersion: nodeCliAccountRV(acct) },
			spec: { enabled: acct.enabled, scopes: clone(acct.scopes), namespaces: clone(acct.namespaces) },
			status,
		};
	}
	function nodeCliValueInvalid(field, message) {
		return statusErr(400, "value_invalid", message, { causes: [{ reason: "value_invalid", field, message }] });
	}
	function nodeCliValidateWrite(row, acct, body) {
		if (!configObject(body)) return badRequest("BadRequest", "request body must be an object");
		const invalid = validateWriteBody(body, "NodeCLIAccess", null);
		if (invalid) return invalid;
		if (body.apiVersion !== API_VERSION) return badRequest("value_invalid", "apiVersion must be " + API_VERSION);
		if (body.kind !== "NodeCLIAccess") return badRequest("kind_mismatch", "kind must be NodeCLIAccess");
		if (!configObject(body.metadata) || body.metadata.name !== row.name) return badRequest("name_invalid", "metadata.name must match the node");
		if (Object.keys(body.metadata).some(k => !["name", "resourceVersion"].includes(k))) return badRequest("unknown_field", "metadata only accepts name and resourceVersion");
		const rv = body.metadata.resourceVersion;
		if (rv == null || rv === "") return badRequest("resource_version_required", "metadata.resourceVersion is required");
		if (String(rv) !== nodeCliAccountRV(acct)) return conflict("resourceVersion is stale", { rv: nodeCliAccountRV(acct) });
		if (!configObject(body.spec)) return nodeCliValueInvalid("spec", "spec must be an object");
		if (Object.keys(body.spec).some(k => !["enabled", "scopes", "namespaces"].includes(k))) return badRequest("unknown_field", "spec contains an unknown field");
		for (const key of ["enabled", "scopes", "namespaces"]) {
			if (!(key in body.spec) || body.spec[key] == null) return nodeCliValueInvalid("spec." + key, key + " is required");
		}
		if (typeof body.spec.enabled !== "boolean") return nodeCliValueInvalid("spec.enabled", "enabled must be a boolean");
		if (!Array.isArray(body.spec.scopes)) return nodeCliValueInvalid("spec.scopes", "scopes must be an array");
		const scopes = [];
		for (let i = 0; i < body.spec.scopes.length; i++) {
			const scope = body.spec.scopes[i];
			if (scope !== "console:read" && scope !== "console:write") return nodeCliValueInvalid("spec.scopes[" + i + "]", "scope must be console:read or console:write");
			if (!scopes.includes(scope)) scopes.push(scope);
		}
		if (body.spec.enabled && scopes.length === 0) return nodeCliValueInvalid("spec.scopes", "enabled cli access requires at least one scope");
		if (!Array.isArray(body.spec.namespaces)) return nodeCliValueInvalid("spec.namespaces", "namespaces must be an array");
		const namespaces = [];
		for (let i = 0; i < body.spec.namespaces.length; i++) {
			const raw = body.spec.namespaces[i];
			const name = typeof raw === "string" ? raw.trim() : "";
			if (!name || name.includes("*")) return nodeCliValueInvalid("spec.namespaces[" + i + "]", "namespace must be an explicit existing name");
			if (!nsRow(name)) return nodeCliValueInvalid("spec.namespaces[" + i + "]", "namespace does not exist");
			if (!namespaces.includes(name)) namespaces.push(name);
		}
		return { enabled: body.spec.enabled, scopes, namespaces };
	}
	function configFields(body, allowed) {
		if (!configObject(body)) return badRequest("BadRequest", "Expected configuration object");
		if (Object.keys(body).some(k => !allowed.includes(k))) return badRequest("unknown_field", "Only writable configuration fields are accepted");
		if (body.metadata && (!configObject(body.metadata) || Object.keys(body.metadata).some(k => k !== "resourceVersion"))) return badRequest("unknown_field", "Only metadata.resourceVersion is writable");
		return null;
	}
	function validateNodeConfig(body) {
		if (body.namespaces != null && (!Array.isArray(body.namespaces) || !body.namespaces.length || new Set(body.namespaces).size !== body.namespaces.length || body.namespaces.some(n => n !== "*" && (typeof n !== "string" || !NAME_RE.test(n))))) return badRequest("namespace_invalid", "Nonempty unique namespace names or * required");
		if (body.vars != null && (!configObject(body.vars) || Object.entries(body.vars).some(([k,v]) => !/^[A-Z][A-Z0-9_]{0,63}$/.test(k) || typeof v !== "string" || !v || v.includes("\0") || unescape(encodeURIComponent(v)).length > 4096))) return badRequest("vars_invalid", "vars must contain nonempty, nonsecret strings with uppercase names");
		const limits = body.limits;
		if (limits != null && (!configObject(limits) || Object.keys(limits).some(k => !["total", "perCapability"].includes(k)) || (limits.total != null && (!Number.isInteger(limits.total) || limits.total < 1)) || (limits.perCapability != null && (!configObject(limits.perCapability) || Object.entries(limits.perCapability).some(([k,v]) => (k !== "*" && !NAME_RE.test(k)) || !Number.isInteger(v) || v < 1))))) return badRequest("limits_invalid", "limits.total/perCapability leaves must be positive integers; no namespace limits");
		if (body.tags != null && (!Array.isArray(body.tags) || body.tags.length > 16 || new Set(body.tags).size !== body.tags.length || body.tags.some(t => typeof t !== "string" || !/^[a-z0-9][a-z0-9._-]{0,31}$/.test(t)))) return statusErr(400, "value_invalid", "tags 最多 16 个且每个须匹配 ^[a-z0-9][a-z0-9._-]{0,31}$ 且不重复", { causes: [{ reason: "value_invalid", field: "spec.tags", message: "tags 最多 16 个且每个须匹配 ^[a-z0-9][a-z0-9._-]{0,31}$ 且不重复" }] });
		return null;
	}
	function nodeConfig(row) {
		return { metadata: { resourceVersion: String(row.rv) }, namespaces: clone(row.spec.namespaces), vars: clone(row.spec.vars), limits: clone(row.spec.limits), configRevision: String(row.configRevision), appliedRevision: String(row.appliedRevision), appliedHash: row.appliedRevision ? mockDigest("applied-" + row.name + "-" + row.appliedRevision) : "" };
	}
	function updateNodeConfig(row, body, opts) {
		const fields = ["metadata", "namespaces", "vars", "limits"];
		if (opts && opts.tags) fields.push("tags");
		const invalid = configFields(body, fields) || checkCas(body, row) || validateNodeConfig(body);
		if (invalid) return invalid;
		// Keep the last machine-applied report honest while defaults are pending.
		const old = deriveNodeStatus(row);
		row.facts.machineVars = clone(old.machineVars); row.facts.machineLimits = clone(old.machineLimits);
		if (body.vars) row.overrideStale = Object.keys(row.facts.localVars || {}).some(k => body.vars[k] !== row.spec.vars[k]);
		for (const k of fields) if (k !== "metadata" && body[k] != null) row.spec[k] = clone(body[k]);
		row.rv = nextRV(); if (row.rv === body.metadata.resourceVersion) row.rv = nextRV();
		row.configRevision = String(Number(row.configRevision) + 1);
		return json(nodeConfig(row));
	}
	on("GET", /^\/v1\/nodes$/, ctx => {
		const ns = ctx.query.get("namespace"); if (ns && nsMissing(ns)) return nsMissing(ns);
		return json(listOf("NodeList", state.nodes.map(n => nodeResource(n, ns || null))));
	});
	on("POST", /^\/v1\/nodes$/, ctx => {
		const body = ctx.body; const invalid = validateWriteBody(body, "Node", null);
		if (invalid) return invalid;
		if (body.apiVersion !== API_VERSION || body.kind !== "Node") return badRequest("kind_mismatch", "Node envelope required");
		const name = body.metadata?.name;
		if (!NAME_RE.test(name || "")) return badRequest("name_invalid", "metadata.name required");
		if (body.metadata.namespace != null) return badRequest("namespace_mismatch", "Node is cluster scoped");
		if (findNode(name)) return statusErr(409, "AlreadyExists", "Cluster node name already exists");
		const spec = { namespaces: ["*"], vars: {}, limits: { total: 1, perCapability: {} }, tags: [], ...(body.spec || {}) };
		if (Object.keys(spec).some(k => !["namespaces", "vars", "limits", "tags"].includes(k))) return badRequest("unknown_field", "Node spec contains an unknown field");
		const err = validateNodeConfig(spec); if (err) return err;
		const row = { name, uid: nextUID("node"), displayName: body.metadata.displayName || "", spec, declared: [], facts: {}, connected: false, rv: nextRV(), configRevision: "1", appliedRevision: "", createdAt: isoNow() };
		state.nodes.push(row); return json(nodeResource(row), 201);
	});
	on("GET", /^\/v1\/nodes\/([^/]+)$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		const ns = ctx.query.get("namespace"); if (ns && nsMissing(ns)) return nsMissing(ns);
		return json(nodeResource(row, ns || null));
	});
	on("PUT", /^\/v1\/nodes\/([^/]+)$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		const invalid = validateWriteBody(ctx.body, "Node", null); if (invalid) return invalid;
		const saved = updateNodeConfig(row, { metadata: { resourceVersion: ctx.body.metadata?.resourceVersion }, ...(ctx.body.spec || {}) }, { tags: true });
		return saved.status === 200 ? json(nodeResource(row)) : saved;
	});
	// 删节点 = 204 无体（resource_node.go），CAS 令牌在 query（?resourceVersion=）。
	on("DELETE", /^\/v1\/nodes\/([^/]+)$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		const cas = checkCasQuery(ctx.query, row); if (cas) return cas;
		state.nodes.splice(state.nodes.indexOf(row), 1);
		return noContent();
	});
	on("POST", /^\/v1\/nodes\/([^/]+)\/tokens$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		if (ctx.body != null && (!configObject(ctx.body) || Object.keys(ctx.body).length)) return badRequest("unknown_field", "tokens accepts an empty body");
		row.identityToken = "ant_node_mock_" + row.name + "_" + nextRV();
		// 轮换令牌只换哈希：SetNodeTokenHash（internal/store/node.go:602）不碰 last_seen_at。
		return json({ apiVersion: API_VERSION, kind: "NodeToken", node: { name: row.name }, token: row.identityToken });
	});
	on("GET", /^\/v1\/nodes\/([^/]+)\/cli-access$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		return json(nodeCliAccessResource(row, nodeCliAccount(row)));
	});
	on("PUT", /^\/v1\/nodes\/([^/]+)\/cli-access$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		const acct = nodeCliAccount(row);
		const parsed = nodeCliValidateWrite(row, acct, ctx.body);
		if (parsed && typeof parsed.status === "number") return parsed;
		acct.enabled = parsed.enabled;
		acct.scopes = parsed.scopes;
		acct.namespaces = parsed.namespaces;
		if (!parsed.enabled) {
			acct.credentialIssued = false;
			acct.credentialHash = "";
		} else if (!acct.credentialHash) {
			acct.credentialVersion += 1;
			acct.credentialHash = "mock-sa-" + row.name + "-" + acct.credentialVersion;
			acct.rotatedAt = isoNow();
			acct.credentialIssued = true;
		}
		acct.rv += 1;
		return json(nodeCliAccessResource(row, acct));
	});
	on("POST", /^\/v1\/nodes\/([^/]+)\/cli-access\/rotate$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		if (ctx.body != null && (!configObject(ctx.body) || Object.keys(ctx.body).length)) return badRequest("unknown_field", "rotate takes no writable field");
		const acct = nodeCliAccount(row);
		if (!acct.enabled || !acct.credentialHash) return statusErr(409, "cli_access_disabled", "cli access is disabled");
		acct.credentialVersion += 1;
		acct.credentialHash = "mock-sa-" + row.name + "-" + acct.credentialVersion;
		acct.rotatedAt = isoNow();
		acct.credentialIssued = true;
		acct.rv += 1;
		return json(nodeCliAccessResource(row, acct));
	});
	on("GET", /^\/v1\/nodes\/([^/]+)\/config$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); return row ? json(nodeConfig(row)) : notFound("Node ");
	});
	on("PUT", /^\/v1\/nodes\/([^/]+)\/config$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); return row ? updateNodeConfig(row, ctx.body) : notFound("Node ");
	});
	/* #476：Node / Namespace 的 `PUT …/yaml` —— 预览只认**这份文档的 vars 子集**。
	   真服务端用 internal/yamldoc 严格解析并整份校验；这里复用 readResourceDoc（同一套
	   映射/序列/标量语法），只取 metadata.resourceVersion + spec.vars，其余字段忽略
	   （预览不是第二个真相：spec 的其它形状仍由表单 PUT …/config 管）。
	   返回 { vars } 或一个已经构造好的错误响应。 */
	function varsYAMLWrite(ctx, { kind, name, currentRV }) {
		if (!configObject(ctx.body) || Object.keys(ctx.body).some(k => k !== "yaml") || typeof ctx.body.yaml !== "string") return { err: badRequest("BadRequest", "yaml document required") };
		let doc;
		try {
			doc = readResourceDoc(ctx.body.yaml);
		} catch (e) {
			return { err: statusErr(400, "invalid_yaml", "第 " + (e.line || 1) + " 行：" + (e.message || "无法解析")) };
		}
		if (!doc || typeof doc !== "object" || Array.isArray(doc)) return { err: statusErr(400, "invalid_yaml", "文档必须是一个映射") };
		if (doc.status != null) return { err: statusErr(400, "status_not_writable", "status 不可写（它由服务端从当前事实投影）") };
		if (doc.apiVersion !== API_VERSION) return { err: badRequest("value_invalid", "apiVersion 必须是 " + API_VERSION) };
		if (doc.kind !== kind) return { err: badRequest("value_invalid", "kind 必须是 " + kind) };
		if (!doc.metadata || doc.metadata.name !== name) return { err: badRequest("value_invalid", "metadata.name 必须是 " + name) };
		const rv = doc.metadata.resourceVersion;
		if (rv == null || rv === "") return { err: statusErr(400, "resource_version_required", "metadata.resourceVersion 必填（CAS）") };
		if (String(rv) !== String(currentRV())) return { err: statusErr(409, "resource_version_conflict", "配置已被并发修改（resourceVersion 过期），请重新加载") };
		const vars = doc.spec && doc.spec.vars;
		if (vars == null || typeof vars !== "object" || Array.isArray(vars)) return { err: badRequest("value_invalid", "spec.vars 必须是映射（清空请写 {}）") };
		const keys = Object.keys(vars);
		if (keys.length > 64) return { err: badRequest("value_invalid", "spec.vars 最多 64 项") };
		for (const key of keys) {
			if (!/^[A-Z][A-Z0-9_]{0,63}$/.test(key)) return { err: badRequest("value_invalid", "变量名 " + key + " 必须是 ^[A-Z][A-Z0-9_]{0,63}$") };
			if (typeof vars[key] !== "string" || vars[key] === "") return { err: badRequest("value_invalid", "变量 " + key + " 的值必须是非空字符串") };
		}
		return { vars, tags: doc.spec ? doc.spec.tags : undefined };
	}
	/* ② Node YAML（IA 重构）：读面把同一份事实序列化成规范化文档。
	 * 写面在预览里刻意**不实现**：YAML 解析器只能有一份（服务端 internal/yamldoc），
	 * 在 mock 里再写一个宽松解析器就等于造第二个真相 —— 直接具名拒绝，比假装解析安全。
	 * 真写路径由真实权威的 e2e（frontend 套件）覆盖。 */
	function nodeDocText(row) {
		const spec = row.spec || {}, limits = spec.limits || {};
		return renderDoc("Node", {
			apiVersion: API_VERSION,
			kind: "Node",
			metadata: { name: row.name, resourceVersion: String(row.rv) },
			spec: {
				namespaces: clone(spec.namespaces || []),
				vars: clone(spec.vars || {}),
				limits: { total: limits.total == null ? null : limits.total, perCapability: clone(limits.perCapability || {}) },
				tags: clone(spec.tags || []),
			},
		});
	}
	on("GET", /^\/v1\/nodes\/([^/]+)\/yaml$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		return json({ yaml: nodeDocText(row) });
	});
	on("PUT", /^\/v1\/nodes\/([^/]+)\/yaml$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		const parsed = varsYAMLWrite(ctx, { kind: "Node", name: row.name, currentRV: () => row.rv });
		if (parsed.err) return parsed.err;
		// 复用 config 的 CAS/apply：YAML 与表单写的是同一份事实，只是输入面不同。
		const applied = updateNodeConfig(row, { metadata: { resourceVersion: String(row.rv) }, vars: parsed.vars, tags: parsed.tags }, { tags: true });
		if (applied.status !== 200) return applied;
		return json({ yaml: nodeDocText(row) });
	});
	on("POST", /^\/v1\/nodes\/config\/batch$/, async ctx => {
		if (!configObject(ctx.body) || !Array.isArray(ctx.body.updates) || Object.keys(ctx.body).some(k => k !== "updates")) return badRequest("BadRequest", "updates array required");
		const items = [];
		for (const update of ctx.body.updates) {
			const { name, ...body } = configObject(update) ? update : {};
			const row = findNode(name); const response = row ? updateNodeConfig(row, body) : notFound("Node ");
			const value = await response.json();
			items.push(response.status === 200 ? { name, ok: true, config: value } : { name: name || "", ok: false, error: value });
		}
		return json({ items });
	});
	function namespaceConfig(name) {
		const ns = nsRow(name);
		const row = state.nsConfig[name] ||= { revision: "1" };
		return { metadata: { resourceVersion: String(ns.rv) }, vars: clone(state.nsVars[name] || {}), namespaceVarsRevision: row.revision };
	}
	on("GET", /^\/v1\/namespaces\/([^/]+)\/config$/, ctx => {
		const name = decodeURIComponent(ctx.m[1]); return nsMissing(name) || json(namespaceConfig(name));
	});
	on("PUT", /^\/v1\/namespaces\/([^/]+)\/config$/, ctx => {
		const name = decodeURIComponent(ctx.m[1]); if (nsMissing(name)) return nsMissing(name);
		const ns = nsRow(name); const row = state.nsConfig[name] ||= { revision: "1" };
		const invalid = configFields(ctx.body, ["metadata", "vars"]) || checkCas(ctx.body, ns) || validateNodeConfig(ctx.body);
		if (invalid) return invalid;
		if (ctx.body.vars != null) state.nsVars[name] = clone(ctx.body.vars);
		ns.rv = nextRV(); if (ns.rv === ctx.body.metadata.resourceVersion) ns.rv = nextRV(); row.revision = String(Number(row.revision) + 1);
		return json(namespaceConfig(name));
	});
	/* Namespace 文档：`{yaml}` 全文。与真服务端同形状（apiVersion / kind / metadata / spec.vars）。 */
	function namespaceDocText(name) {
		return renderDoc("Namespace", {
			apiVersion: API_VERSION,
			kind: "Namespace",
			metadata: { name: name, resourceVersion: String(namespaceConfig(name).metadata.resourceVersion) },
			spec: { vars: clone(state.nsVars[name] || {}) },
		});
	}
	on("GET", /^\/v1\/namespaces\/([^/]+)\/yaml$/, ctx => {
		const name = decodeURIComponent(ctx.m[1]); if (nsMissing(name)) return nsMissing(name);
		return json({ yaml: namespaceDocText(name) });
	});
	on("PUT", /^\/v1\/namespaces\/([^/]+)\/yaml$/, ctx => {
		const name = decodeURIComponent(ctx.m[1]); const missing = nsMissing(name); if (missing) return missing;
		const ns = nsRow(name); const row = state.nsConfig[name] ||= { revision: "1" };
		const parsed = varsYAMLWrite(ctx, { kind: "Namespace", name, currentRV: () => ns.rv });
		if (parsed.err) return parsed.err;
		state.nsVars[name] = clone(parsed.vars);
		ns.rv = nextRV(); if (ns.rv === ctx.body.metadata?.resourceVersion) ns.rv = nextRV();
		row.revision = String(Number(row.revision) + 1);
		return json({ yaml: namespaceDocText(name) });
	});
	const systemConfig = () => ({ metadata: { resourceVersion: state.systemConfig.rv }, retention: clone(state.systemConfig.retention) });
	on("GET", /^\/v1\/system\/config$/, () => ME.role === "admin" ? json(systemConfig()) : statusErr(403, "Forbidden", "Administrator required"));
	on("PUT", /^\/v1\/system\/config$/, ctx => {
		if (ME.role !== "admin") return statusErr(403, "Forbidden", "Administrator required");
		const invalid = configFields(ctx.body, ["metadata", "retention"]) || checkCas(ctx.body, state.systemConfig); if (invalid) return invalid;
		if (!configObject(ctx.body.retention) || Object.keys(ctx.body.retention).some(k => !["resultTtlSec", "eventTtlSec", "taskTtlSec"].includes(k)) || Object.values(ctx.body.retention).some(v => !Number.isInteger(v) || v < 0)) return badRequest("retention_invalid", "TTL must be nonnegative integer seconds; 0 means permanent");
		state.systemConfig.retention = { ...state.systemConfig.retention, ...clone(ctx.body.retention) };
		state.systemConfig.rv = nextRV(); if (state.systemConfig.rv === ctx.body.metadata.resourceVersion) state.systemConfig.rv = nextRV();
		return json(systemConfig());
	});
	/* SystemConfig 文档（只读）：与 GET /v1/system/config 同一份事实、同一道管理员闸门。
	   没有 PUT（写入口只有上面那条 CAS 路由）。 */
	on("GET", /^\/v1\/system\/yaml$/, () => {
		if (ME.role !== "admin") return statusErr(403, "Forbidden", "Administrator required");
		const cfg = systemConfig();
		const r = cfg.retention;
		const lines = [
			"# SystemConfig document (read-only). retention holds three TTLs in seconds; 0 means",
			"# keep forever. Writes go through PUT /v1/system/config (CAS) - this endpoint",
			"# deliberately has no PUT.",
			"apiVersion: anotify/v1",
			"kind: SystemConfig",
			"metadata:",
			'  resourceVersion: "' + cfg.metadata.resourceVersion + '"',
			"spec:",
			"  retention:",
			"    eventTtlSec: " + r.eventTtlSec,
			"    taskTtlSec: " + r.taskTtlSec,
			"    resultTtlSec: " + r.resultTtlSec,
		];
		return json({ yaml: lines.join("\n") + "\n" });
	});
	on("POST", /^\/v1\/nodes\/([^/]+)\/drain$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		if (row.draining !== true) { row.draining = true; row.drainedAt = isoNow(); row.drainedBy = ME.username; }
		return json(nodeResource(row));
	});
	on("POST", /^\/v1\/nodes\/([^/]+)\/undrain$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		if (row.draining !== true) return statusErr(409, "node_not_draining", "Node is not draining");
		row.draining = false; row.drainedAt = null; row.drainedBy = "";
		return json(nodeResource(row));
	});
	on("POST", /^\/v1\/nodes\/([^/]+)\/upgrade$/, ctx => {
		const row = findNode(decodeURIComponent(ctx.m[1])); if (!row) return notFound("Node ");
		if (!nodeOnline(row)) return statusErr(409, "node_offline", "Node is offline");
		if (!state.agentBinary) return statusErr(501, "agent_binary_unavailable", "Server has no node binary; install locally");
		if (state.upgradeFailCode) return statusErr(500, state.upgradeFailCode, "Node upgrade failed");
		const force = ctx.query.get("force") === "true" || ctx.query.get("force") === "1" || (ctx.body && ctx.body.force === true);
		if (!force && String((row.facts || {}).agentVersion || "") === AGENT_VERSION) return json({ status: "up_to_date", targetVersion: AGENT_VERSION });
		return json({ status: "sent", targetVersion: AGENT_VERSION });
	});

	// ===== Playbook: raw package -> pure render -> atomic additive plan =====
	const PB_LIST = /^\/v1\/namespaces\/([^/]+)\/playbooks$/;
	const PB_ONE = /^\/v1\/namespaces\/([^/]+)\/playbooks\/([^/]+)$/;
	// dryRun 回执的 `ins_…` 预览序号（不进库，也不占真实安装的序号）。
	let previewInstalls = 0;
	const pbObject = v => !!v && typeof v === "object" && !Array.isArray(v);
	const pbFail = (reason, message) => { throw Object.assign(new Error(message), { reason }); };
	const pbParse = (text, path) => {
		try { return window.Anotify.model.playbook.parseDocument(text); }
		catch (error) { return pbFail("invalid_playbook", path + ": " + error.message); }
	};
	function pbPackage(files, slug) {
		if (!pbObject(files)) pbFail("invalid_playbook", "spec.files must be a relative-path -> string map");
		if (!("playbook.yaml" in files)) pbFail("entry_missing", "playbook.yaml is required");
		const keys = Object.keys(files);
		if (keys.length > 64) pbFail("too_many_items", "At most 64 files");
		let bytes = 0;
		for (const path of keys) {
			if (!path || path.startsWith("/") || path.includes("\\") || path.split("/").some(s => s === ".." || s === "." || !s) || path.length > 255 || path.includes("\0") || path.includes("{{")) {
				pbFail("file_path_invalid", "Invalid package path: " + path);
			}
			if (typeof files[path] !== "string") pbFail("invalid_playbook", path + ": expected string content");
			const size = unescape(encodeURIComponent(files[path])).length;
			if (size > 2 * 1024 * 1024) pbFail("invalid_playbook", path + ": file exceeds 2 MiB");
			if (/\.ya?ml$/i.test(path)) bytes += size;
		}
		if (bytes > 8 * 1024 * 1024) pbFail("invalid_playbook", "YAML package exceeds 8 MiB");
		const root = pbParse(files["playbook.yaml"], "playbook.yaml");
		if (!pbObject(root) || !pbObject(root.metadata) || !pbObject(root.spec)) pbFail("invalid_playbook", "playbook.yaml needs metadata and spec");
		if (!/^[a-z0-9]+(-[a-z0-9]+)*$/.test(root.metadata.name || "") || root.metadata.name.length > 64) pbFail("slug_invalid", "Invalid package slug");
		if (root.metadata.name !== slug) pbFail("invalid_playbook", "metadata.name must match playbook.yaml slug");
		if (root.metadata.namespace != null) pbFail("namespace_in_package", "playbook.yaml: namespace is installation context");
		if (root.metadata.version != null && (!Number.isInteger(root.metadata.version) || root.metadata.version < 1)) pbFail("invalid_playbook", "Package version must be a positive integer");
		if (root.spec.values != null && !pbObject(root.spec.values)) pbFail("invalid_playbook", "spec.values must be JSON Schema");
		if (["edges", "triggers"].some(k => k in root.spec)) pbFail("invalid_playbook", "v3 package shape is not supported");
		const seen = new Set(["playbook.yaml"]);
		const documents = { capabilities: [], sources: [] };
		for (const slot of Object.keys(documents)) {
			const refs = root.spec[slot] || [];
			if (!Array.isArray(refs)) pbFail("invalid_playbook", "spec." + slot + " must be relative path references");
			if (refs.length > 32) pbFail("too_many_items", slot + ": at most 32 items");
			for (const path of refs) {
				if (typeof path !== "string" || !path || path.startsWith("/") || path.split("/").includes("..") || path.length > 255 || path.includes("\0") || path.includes("{{")) pbFail("file_path_invalid", "Invalid reference path");
				if (seen.has(path)) pbFail("file_duplicate", path + ": repeated reference");
				if (!(path in files)) pbFail("file_missing", path + ": referenced file missing");
				seen.add(path);
				const doc = pbParse(files[path], path);
				if (!pbObject(doc) || !pbObject(doc.metadata) || typeof doc.metadata.name !== "string" || !pbObject(doc.spec)) pbFail("invalid_playbook", path + ": metadata.name and spec required");
				if (doc.metadata.namespace != null) pbFail("namespace_in_package", path + ": namespace forbidden");
				delete doc.status;
				if (slot === "capabilities" && (!pbObject(doc.spec.run) || !pbObject(doc.spec.run.files) || typeof doc.spec.run.entrypoint !== "string")) pbFail("invalid_playbook", path + ": Capability requires run/files/entrypoint");
				if (slot === "sources" && !["manual", "webhook", "cron"].includes(doc.spec.kind)) pbFail("invalid_playbook", path + ": Source kind required");
				documents[slot].push({ path, doc });
			}
		}
		for (const path of keys) if (/\.ya?ml$/i.test(path) && !seen.has(path)) pbFail("file_unreferenced", path + ": unreferenced YAML");
		return { root, documents };
	}
	function pbDefaults(schema, value) {
		if (value === undefined && schema && "default" in schema) value = clone(schema.default);
		if (pbObject(value)) {
			value = clone(value);
			for (const [key, sub] of Object.entries(schema?.properties || {})) {
				const result = pbDefaults(sub, value[key]);
				if (result !== undefined) value[key] = result;
			}
		}
		return value;
	}
	function pbValidateValues(schema, value, path = "values") {
		if (!schema || typeof schema !== "object") return;
		const message = validateSchema(schema, value, path);
		if (message) {
			const missing = /^(.+) 缺少必填字段 (.+)$/.exec(message);
			if (missing) pbFail("values_missing", missing[1] + "." + missing[2] + " 没有默认值也没传；要么 install 时给，要么在 spec.values 里写 default");
			pbFail("values_invalid", message);
		}
		if (typeof value === "string") {
			if (schema.pattern && !new RegExp(schema.pattern).test(value)) pbFail("values_invalid", path + ": pattern does not match");
			if (schema.minLength != null && value.length < schema.minLength || schema.maxLength != null && value.length > schema.maxLength) pbFail("values_invalid", path + ": invalid length");
		}
		if (typeof value === "number" && (schema.minimum != null && value < schema.minimum || schema.maximum != null && value > schema.maximum)) pbFail("values_invalid", path + ": out of bounds");
		if (pbObject(value)) for (const [key, v] of Object.entries(value)) {
			if (!schema.properties?.[key] && schema.additionalProperties === false) pbFail("values_invalid", path + "." + key + ": unknown field");
			pbValidateValues(schema.properties?.[key], v, path + "." + key);
		}
		if (Array.isArray(value)) value.forEach((v, i) => pbValidateValues(schema.items, v, path + "." + i));
	}
	function pbInterpolate(value, values, path, release) {
		if (Array.isArray(value)) return value.map((v, i) => pbInterpolate(v, values, path + "." + i, release));
		if (pbObject(value)) return Object.fromEntries(Object.entries(value).map(([k, v]) => [k, pbInterpolate(v, values, path + "." + k, release)]));
		if (typeof value !== "string") return value;
		const get = key => {
			let result = values;
			for (const part of key.split(".")) {
				if (result == null || !Object.prototype.hasOwnProperty.call(result, part)) pbFail("values_missing", path + ": values." + key + " missing; supply a value or schema default");
				result = result[part];
			}
			return clone(result);
		};
		const other = /\{\{release\.([\w.-]+)\}\}/.exec(value);
		if (other && other[1] !== "name") pbFail("invalid_playbook", path + ": unknown template reference {{release." + other[1] + "}}; only {{values.path}} and {{release.name}} are supported");
		const whole = /^\{\{values\.([\w.-]+)\}\}$/.exec(value);
		if (whole) return get(whole[1]);
		if (value === "{{release.name}}") return release;
		return value
			.replace(/\{\{values\.([\w.-]+)\}\}/g, (_, key) => {
				const v = get(key); return typeof v === "string" ? v : JSON.stringify(v);
			})
			.replace(/\{\{release\.name\}\}/g, () => release);
	}
	function pbSecrets(schema, value, list = [], inherited = false) {
		const secret = inherited || schema?.writeOnly;
		if (secret && typeof value === "string" && value) list.push(value);
		if (pbObject(value)) for (const [k, v] of Object.entries(value)) pbSecrets(schema?.properties?.[k], v, list, secret);
		if (Array.isArray(value)) value.forEach(v => pbSecrets(schema?.items, v, list, secret));
		return list;
	}
	function pbMask(value, secrets = [], schema) {
		if (schema?.writeOnly) return "***";
		if (Array.isArray(value)) return value.map((v, i) => pbMask(v, secrets, schema?.prefixItems?.[i] || schema?.items));
		if (pbObject(value)) return Object.fromEntries(Object.entries(value).map(([k, v]) => [k, /^(token|secret)$/i.test(k) ? "***" : pbMask(v, secrets, schema?.properties?.[k])]));
		if (typeof value === "string" && secrets.some(s => s && value.includes(s))) return "***";
		return value;
	}
	// A policy contains only schema/template provenance, never submitted values.
	// It travels with an applied mock resource so an older actual route is masked
	// by its OWN template even after a package update changes reference locations.
	function pbSchemaPolicy(schema) {
		if (schema?.writeOnly) return { writeOnly: true };
		return { ...(schema?.properties ? { properties: Object.fromEntries(Object.entries(schema.properties).map(([k, v]) => [k, pbSchemaPolicy(v)])) } : {}),
			...(schema?.items ? { items: pbSchemaPolicy(schema.items) } : {}) };
	}
	function pbReferencePolicy(schema, key) {
		for (const part of key.split(".")) {
			if (schema?.writeOnly) return { writeOnly: true };
			schema = /^\d+$/.test(part) ? schema?.items : schema?.properties?.[part];
		}
		return pbSchemaPolicy(schema);
	}
	function pbPolicySecret(policy) {
		if (!policy) return false;
		return !!policy.writeOnly || Object.values(policy?.properties || {}).some(pbPolicySecret) || pbPolicySecret(policy?.items);
	}
	function pbTemplatePolicy(template, schema) {
		if (Array.isArray(template)) return { prefixItems: template.map(v => pbTemplatePolicy(v, schema)) };
		if (pbObject(template)) return { properties: Object.fromEntries(Object.entries(template).map(([k, v]) => [k, pbTemplatePolicy(v, schema)])) };
		if (typeof template !== "string") return {};
		const whole = /^\{\{values\.([\w.-]+)\}\}$/.exec(template);
		if (whole) return pbReferencePolicy(schema, whole[1]);
		return [...template.matchAll(/\{\{values\.([\w.-]+)\}\}/g)].some(m => pbPolicySecret(pbReferencePolicy(schema, m[1]))) ? { writeOnly: true } : {};
	}
	function pbDisplaySecrets(raw, masked, secrets = []) {
		if (typeof raw === "string" && raw !== masked && raw) secrets.push(raw);
		if (raw && typeof raw === "object") for (const [k, v] of Object.entries(raw)) pbDisplaySecrets(v, masked?.[k], secrets);
		return secrets;
	}
	function pbRelease(value, slug) {
		if (value == null || value === "") return slug;
		if (typeof value !== "string" || !/^[a-z0-9][a-z0-9._-]{0,62}$/.test(value)) pbFail("invalid_playbook", "release must match ^[a-z0-9][a-z0-9._-]{0,62}$ and is 1..63 characters");
		return value;
	}
	function pbRender(row, input, release) {
		const pkg = pbPackage(row.files, row.name);
		const rel = pbRelease(release, row.name);
		if (input != null && !pbObject(input)) pbFail("values_invalid", "values must be an object");
		const values = pbDefaults(pkg.root.spec.values || {}, input || {});
		pbValidateValues(pkg.root.spec.values, values);
		// `files` 只含**被引用的**能力/源文件（playbook.yaml 不渲染、未被引用的文件不进结果），
		// 与 playbook.Render 的 RenderResult.Files 同键集。mock 没有 YAML 序列化器，
		// 正文用 JSON 文本（真服务端是渲染后的 YAML 文本）：页面只展示不解包。
		const documents = { capabilities: [], sources: [] }; const files = {};
		const errorSecrets = pbSecrets(pkg.root.spec.values, values);
		try {
		for (const [slot, entries] of Object.entries(pkg.documents)) {
			const names = new Set();
			for (const { path, doc } of entries) {
				const rendered = pbInterpolate(doc, values, path, rel);
				pbDisplaySecrets(rendered, pbMask(rendered, [], pbTemplatePolicy(doc, pkg.root.spec.values)), errorSecrets);
				if (typeof rendered.metadata.name !== "string") pbFail("render_type_mismatch", path + ": metadata.name must render to string");
				if (!NAME_RE.test(rendered.metadata.name)) pbFail("render_name_invalid", path + ": " + doc.metadata.name + " rendered to " + rendered.metadata.name + "; tighten values schema pattern");
				if (names.has(rendered.metadata.name)) pbFail(slot === "capabilities" ? "duplicate_capability" : "duplicate_source", path + ": duplicate rendered name");
				names.add(rendered.metadata.name);
				if (slot === "capabilities") {
					const spec = rendered.spec; const run = spec.run;
					if (typeof run.entrypoint !== "string" || !pbObject(run.files) || typeof run.files[run.entrypoint] !== "string" || !run.files[run.entrypoint].startsWith("#!")) pbFail("entrypoint_no_shebang", path + ": entrypoint must start with #!");
					for (const [file, content] of Object.entries(run.files)) if (typeof content !== "string") pbFail("render_type_mismatch", path + ": run.files." + file + " requires string");
					if (!Array.isArray(spec.next || []) || (spec.next || []).some(ref => typeof ref !== "string" || !NAME_RE.test(splitRef(ref).name))) pbFail("invalid_playbook", path + ": invalid next reference");
					if (rendered.metadata.version != null && (!Number.isInteger(rendered.metadata.version) || rendered.metadata.version < 1)) pbFail("invalid_playbook", path + ": version must be a positive integer");
					// Shared single-create semantic checks, without database next lookup.
					const basic = validateNewCapability(Object.assign({}, spec, { next: [] }), row.ns);
					if (basic) pbFail("invalid_playbook", path + ": invalid capability contract");
				} else {
					const err = validateSourceSpec(rendered.spec); if (err) pbFail(err.reason, path + ": " + err.message);
				}
				documents[slot].push(rendered); files[path] = JSON.stringify(rendered, null, 2);
			}
		}
		return { values, valuesDigest: mockDigest(stableStringify(values)), files, documents, release: rel };
		} catch (error) { if (error.reason) error.message = pbMask(error.message, errorSecrets); throw error; }
	}
	// `/render` 的响应体是**平铺**的 RenderResult（api/resource.yaml·PlaybookRenderResult）：
	// {values, valuesDigest, files, capabilities, sources}。`documents` 只是本文件内部给 plan
	// 用的一份索引，不上 wire。能力是归一化后的能力文档；源是 `{name, displayName?, spec}`
	// （playbook.Source：名字在顶层，没有 metadata 包装）。
	function pbRenderResult(rendered) {
		return {
			values: rendered.values,
			valuesDigest: rendered.valuesDigest,
			files: rendered.files,
			capabilities: rendered.documents.capabilities,
			sources: rendered.documents.sources.map((d) => ({
				name: d.metadata.name,
				...(d.metadata.displayName ? { displayName: d.metadata.displayName } : {}),
				spec: d.spec,
			})),
		};
	}
	function pbVersions(row) {
		return row ? [row].concat((row.versions || []).map(v => Object.assign({}, row, v, { receiptPolicy: clone(v.receiptPolicy || {}), receiptRef: v.receiptRef, versions: [] }))) : [];
	}
	function pbOwned(row) {
		const installs = state.playbookInstalls.filter(i => i.ns === row.ns && i.playbookUid === row.uid);
		const ids = new Set(installs.map(i => i.id));
		return { installs, capabilities: state.capabilities.filter(c => c.ns === row.ns).flatMap(pbVersions).filter(c => ids.has(c.installedFrom)), sources: state.sources.filter(s => s.ns === row.ns && ids.has(s.installedFrom)) };
	}
	function pbStatus(row) {
		const owned = pbOwned(row); const last = owned.installs.at(-1)?.receipt;
		const unapplied = clone(last?.unapplied || []);
		const caps = owned.capabilities.map(c => ({ row: c, status: deriveCapabilityStatus(c) }));
		const metadataPolicy = c => c.receiptPolicy?.properties?.metadata?.properties;
		const conditionMessage = (c, condition) => {
			if (!condition?.message) return "";
			const policy = c.receiptPolicy?.properties?.spec?.properties;
			if (condition.type === "DownstreamResolved") {
				const next = c.spec.next || [], masked = pbMask(next, [], policy?.next);
				// This message derives missing ref NAMES, not the whole name@version.
				if (next.some((ref, i) => !resolveCapRef(ref, c.ns) && (masked === "***" || masked[i] !== ref))) return "***";
			} else if (condition.type === "NodesAvailable" && ["CommandMissing", "ValueMissing", "NoMatchingNode"].includes(condition.reason)) {
				const fields = condition.reason === "CommandMissing" ? ["commands"] : condition.reason === "ValueMissing" ? ["values"] : ["commands", "values"];
				const raw = Object.fromEntries(fields.map(k => [k, c.spec.requires?.[k] || []]));
				return pbMask(condition.message, pbDisplaySecrets(raw, pbMask(raw, [], policy?.requires)));
			}
			return condition.message;
		};
		const conditions = ["Implemented", "NodesAvailable", "DownstreamResolved", "Deployed"].map(type => {
			const bad = caps.filter(c => c.status.conditions.find(x => x.type === type)?.status !== "True");
			return { type, status: caps.length && !bad.length ? "True" : "False", reason: !caps.length ? "NotInstalled" : bad[0]?.status.conditions.find(x => x.type === type)?.reason || "Valid",
				members: bad.map(c => pbMask(c.row.name, [], metadataPolicy(c.row)?.name)), message: bad.map(c => conditionMessage(c.row, c.status.conditions.find(x => x.type === type))).filter(Boolean).join("; ") };
		});
		const items = caps.map(c => ({ kind: "capability", name: pbMask(c.row.name, [], metadataPolicy(c.row)?.name), version: pbMask(c.row.version, [], metadataPolicy(c.row)?.version), state: c.status.conditions.find(x => x.type === "NodesAvailable")?.status === "True" ? "ok" : "no_node" }));
		for (const s of owned.sources) {
			const differing = unapplied.some(u => u.kind === "source" && u.ref === s.name);
			const state = differing ? "unapplied" : deriveSourceStatus(s).health;
			const targetsPolicy = s.receiptPolicy?.properties?.spec?.properties?.targets;
			// Mask the display copy before selecting leaves, retaining array/object ancestors.
			const displayTargets = pbMask(s.targets || [], [], targetsPolicy);
			items.push({ kind: "source", name: pbMask(s.name, [], metadataPolicy(s)?.name), state, targets: (s.targets || []).map((t, i) => displayTargets === "***" || displayTargets[i] === "***" ? "***" : displayTargets[i].capability) });
		}
		const sources = { total: owned.sources.length, enabled: owned.sources.filter(s => s.enabled).length, blocked: 0, disabled: 0, unapplied: 0 };
		for (const i of items.filter(i => i.kind === "source")) if (i.state in sources) sources[i.state]++;
		const bad = conditions.find(c => c.status !== "True");
		// Mask only provenance-bearing display leaves above, not fixed action/type
		// identities by a substring sweep of the entire status object.
		return pbMask({ ready: caps.length > 0 && !bad && !unapplied.length, unapplied, total: items.length, conditions, items, sources, lastInstallId: last?.install.id || null, ...(row.source ? { source: row.source } : {}) });
	}
	function pbResource(row, body = false) {
		return { apiVersion: API_VERSION, kind: "Playbook", metadata: { name: row.name, namespace: row.ns, uid: row.uid, resourceVersion: row.rv, creationTimestamp: row.createdAt, displayName: row.root.metadata.displayName || row.name, description: row.root.metadata.description || "", ...(row.root.metadata.version ? { version: row.root.metadata.version } : {}) },
			spec: body ? { files: clone(row.files) } : {}, status: pbStatus(row) };
	}
	function pbSourceComparable(spec, existing) {
		const cfg = sourceWriteConfig(spec.config, spec.kind);
		if (spec.kind === "webhook") {
			if (!("token" in cfg) && existing?.config.token) cfg.token = existing.config.token;
			if (!("secret" in cfg)) cfg.secret = "";
		} else {
			if (!("payload" in cfg)) cfg.payload = {};
			if (spec.kind === "cron" && !cfg.tz) cfg.tz = "UTC";
		}
		return { kind: spec.kind, enabled: spec.enabled !== false, config: cfg };
	}
	function pbDiff(a, b, path = "") {
		if (stableStringify(a) === stableStringify(b)) return [];
		if (pbObject(a) && pbObject(b)) return [...new Set([...Object.keys(a), ...Object.keys(b)])].flatMap(k => pbDiff(a[k], b[k], path ? path + "." + k : k));
		return [path];
	}
	function pbPlan(row, rendered, dryRun) {
		// install 身份每一**次**尝试都有一个 `ins_…`（playbook.InstallRef.id 是 required），
		// dryRun 也不例外：区别只在“不进库”（store 整事务回滚），所以预览用独立序号，
		// 不吃真实安装的序号。
		const id = dryRun ? "ins_mock_preview_" + (++previewInstalls) : "ins_mock_" + (state.playbookInstalls.length + 1);
		const receipt = { apiVersion: API_VERSION, kind: "InstallReceipt", playbook: { name: row.name, version: row.root.metadata.version || null }, ...(row.source ? { source: row.source } : {}), install: { id, at: isoNow(), dryRun, release: rendered.release }, namespace: row.ns,
			values: rendered.values, valuesDigest: rendered.valuesDigest, created: { capabilities: [], sources: [] }, skipped: { capabilities: [], sources: [] }, upgraded: [], unapplied: [], external: [], pending: [], notes: [] };
		const additions = { capabilities: [], sources: [] }; const conflicts = [];
		const templates = pbPackage(row.files, row.name).documents;
		const policies = new Map();
		const secrets = pbSecrets(row.root.spec.values, rendered.values);
		const display = (value, policy) => {
			const masked = pbMask(value, [], policy); pbDisplaySecrets(value, masked, secrets); return masked;
		};
		for (const slot of ["capabilities", "sources"]) rendered.documents[slot].forEach((d, i) => {
			const policy = pbTemplatePolicy(templates[slot][i].doc, row.root.spec.values);
			policies.set(d, policy);
			const masked = display(d, policy);
			if (d.metadata.version != null && masked.metadata.version !== d.metadata.version) secrets.push(d.metadata.name + "@" + d.metadata.version);
		});
		const note = (code, ref, message) => receipt.notes.push({ code, ...(ref ? { ref } : {}), message });
		for (const d of rendered.documents.capabilities) {
			const name = d.metadata.name; const current = findCap(row.ns, name); const versions = pbVersions(current);
			const explicit = d.metadata.version; const key = capabilityContentKey(d.spec);
			const existing = explicit == null ? versions.find(v => capabilityContentKey(v.spec) === key) : versions.find(v => v.version === explicit);
			if (existing && capabilityContentKey(existing.spec) !== key) {
				conflicts.push({ kind: "capability", ref: name + "@" + explicit, reason: "version_conflict", declaredDigest: capabilityDigest(name, explicit, d.spec), actualDigest: existing.digest, fields: pbDiff(capabilityContent(d.spec), capabilityContent(existing.spec), "spec") });
				continue;
			}
			if (existing) {
				const ref = name + "@" + existing.version;
				display({ metadata: { name, version: existing.version } }, existing.receiptPolicy);
				if (existing.receiptRef && existing.receiptRef !== ref || existing.receiptPolicy?.properties?.metadata?.properties?.version?.writeOnly) secrets.push(ref);
				receipt.skipped.capabilities.push(ref);
				if (stableStringify([...(d.spec.next || [])].sort()) !== stableStringify([...(existing.spec.next || [])].sort())) {
					receipt.unapplied.push({ kind: "capability", ref, field: "next", reason: "routing_unapplied", declared: display(d.spec.next || [], policies.get(d).properties?.spec?.properties?.next), actual: display(existing.spec.next || [], (existing.receiptPolicy || policies.get(d)).properties?.spec?.properties?.next) });
					note("routing_unapplied", ref, "Declared next was not applied; edit the existing capability explicitly.");
				}
			} else {
				const version = explicit == null ? Math.max(0, ...versions.map(v => v.version)) + 1 : explicit;
				additions.capabilities.push({ ns: row.ns, name, version, receiptPolicy: policies.get(d), displayName: d.metadata.displayName || "", spec: clone(d.spec), digest: capabilityDigest(name, version, d.spec), installedFrom: id });
				receipt.created.capabilities.push(name + "@" + version);
				if (current && version > current.version) receipt.upgraded.push({ capability: name, from: display(current.version, current.receiptPolicy?.properties?.metadata?.properties?.version), to: display(version, policies.get(d).properties?.metadata?.properties?.version), affects: {
					edges: state.capabilities.filter(c => c.ns === row.ns).flatMap(pbVersions).reduce((n, c) => n + (c.spec.next || []).filter(ref => ref === name).length, 0),
					sources: state.sources.filter(s => s.ns === row.ns && (s.targets || []).some(t => t.capability === name)).length,
				} });
			}
		}
		for (const d of rendered.documents.sources) {
			const name = d.metadata.name; const existing = findSource(row.ns, name);
			const declared = pbSourceComparable(d.spec, existing);
			if (existing) {
				const actual = pbSourceComparable(existing);
				const fields = pbDiff(declared, actual);
				if (fields.length) { conflicts.push({ kind: "source", ref: name, reason: "config_differs", declaredDigest: mockDigest(stableStringify(declared)), actualDigest: mockDigest(stableStringify(actual)), fields }); continue; }
				display({ metadata: { name } }, existing.receiptPolicy);
				if (existing.receiptRef && existing.receiptRef !== name) secrets.push(name);
				receipt.skipped.sources.push(name);
				const targets = ts => (ts || []).map(t => Object.assign({}, t, { params: t.params || {} })).sort((a, b) => stableStringify(a).localeCompare(stableStringify(b)));
				if (stableStringify(targets(d.spec.targets)) !== stableStringify(targets(existing.targets))) {
					receipt.unapplied.push({ kind: "source", ref: name, field: "targets", reason: "targets_unapplied", declared: display(d.spec.targets || [], policies.get(d).properties?.spec?.properties?.targets), actual: display(existing.targets || [], (existing.receiptPolicy || policies.get(d)).properties?.spec?.properties?.targets) });
					note("targets_unapplied", name, "Declared targets/params were not applied; edit the existing source explicitly.");
				}
			} else {
				const config = sourceWriteConfig(d.spec.config, d.spec.kind);
				if (d.spec.kind === "webhook" && !config.token) config.token = "src_mock_" + row.ns + "_" + name;
				additions.sources.push({ ns: row.ns, name, displayName: d.metadata.displayName || "", kind: d.spec.kind, enabled: d.spec.enabled !== false, config, receiptPolicy: policies.get(d), targets: clone(d.spec.targets || []), installedFrom: id, lastFiredAt: null, nextFireAt: null, lastError: null, lastPollAt: null, consecutiveFailures: 0, skippedOverlaps: 0, cursor: null, unapplied: false });
				receipt.created.sources.push(name);
			}
			if (d.spec.enabled === false) note("source_disabled", name, "Source is disabled.");
		}
		// 400 的**顶层** reason 是封闭码（playbook.conflictError）：只要有源冲突就是
		// `playbook_conflict`，纯能力冲突是 `version_content_immutable`。逐条明细（conflicts[]）
		// 才是 `version_conflict` / `config_differs`。
		if (conflicts.length) return { error: statusErr(400, conflicts.some(c => c.kind === "source") ? "playbook_conflict" : "version_content_immutable", "Whole package rejected; no resources or receipt written", pbMask({ valuesDigest: rendered.valuesDigest, conflicts, hint: "Choose a new explicit capability version or edit the existing source separately; install never overwrites existing definitions." }, secrets)) };
		const inPackage = new Set(rendered.documents.capabilities.map(d => d.metadata.name));
		const refs = rendered.documents.capabilities.flatMap(d => d.spec.next || []).concat(rendered.documents.sources.flatMap(d => (d.spec.targets || []).map(t => t.capability)));
		for (const ref of [...new Set(refs)]) {
			const parsed = splitRef(ref);
			const added = additions.capabilities.find(c => c.name === parsed.name && (parsed.version == null || c.version === parsed.version));
			const existing = resolveCapRef(ref, row.ns);
			if (!added && !existing) { receipt.pending.push(ref); note("pending_ref", ref, "Reference does not resolve; add the missing capability."); }
			else if (!inPackage.has(parsed.name) && existing) {
				const actualRef = existing.name + "@" + existing.version;
				// The execution resolver deliberately returns a minimal archived deployment view.
				// Read ONLY the selected version's original display provenance separately.
				const identity = pbVersions(findCap(row.ns, existing.name)).find(c => c.version === existing.version);
				display({ metadata: { name: existing.name, version: existing.version } }, identity?.receiptPolicy);
				if (identity?.receiptRef && identity.receiptRef !== actualRef || identity?.receiptPolicy?.properties?.metadata?.properties?.version?.writeOnly) secrets.push(actualRef);
				// external 里的 ref 是**包里写的那一串**（plan.go·resolveRefs 原样收集），
				// 不补 `@版本`：回执说的是“包里写了什么”，版本由那条能力自己决定。
				receipt.external.push(ref);
			}
		}
		// Reachability uses ACTUAL reused routes, not the unapplied declaration.
		const actualCaps = rendered.documents.capabilities.map(d => additions.capabilities.find(c => c.name === d.metadata.name) || pbVersions(findCap(row.ns, d.metadata.name)).find(c => receipt.skipped.capabilities.includes(c.name + "@" + c.version)));
		const actualSources = rendered.documents.sources.map(d => additions.sources.find(s => s.name === d.metadata.name) || findSource(row.ns, d.metadata.name));
		const incoming = new Set(actualCaps.flatMap(c => c?.spec.next || []).concat(actualSources.flatMap(s => (s?.targets || []).map(t => t.capability))).map(ref => splitRef(ref).name));
		for (const c of actualCaps) if (c && !incoming.has(c.name)) note("unreachable", c.name + "@" + c.version, "No package upstream/source points to this capability.");
		if (actualCaps.length && !actualCaps.some(c => deriveCapabilityStatus(c).conditions.find(x => x.type === "NodesAvailable")?.status === "True")) note("no_node", null, "No package capability can run on the current node pool.");
		secrets.push(...rendered.documents.sources.flatMap(d => [d.spec.config?.token, d.spec.config?.secret]).filter(v => typeof v === "string" && v));
		// 脱敏分两层：schema 的 writeOnly 路径按**字段身份**遮（数字/布尔/对象/数组
		// 同样遮得住，不依赖“secret 是不是字符串”），字符串包含匹配只用于 schema
		// 之外的值（source token/secret 等）。应用值（写进资源的 config）与
		// valuesDigest 都不受影响 —— 脱敏只改回执/历史的展示副本。
		receipt.values = pbMask(receipt.values, secrets, row.root.spec.values);
		return { receipt: pbMask(receipt, secrets), additions };
	}
	function pbCommit(row, plan) {
		for (const [index, added] of plan.additions.capabilities.entries()) {
			const old = findCap(row.ns, added.name);
			const time = isoNow(); const fresh = Object.assign({}, added, { uid: old ? old.uid : nextUID("cap"), receiptRef: plan.receipt.created.capabilities[index], rv: nextRV(), createdAt: time, versionAt: time, versions: [] });
			if (!old) state.capabilities.push(fresh);
			else {
				const all = pbVersions(old).concat(fresh).sort((a, b) => b.version - a.version);
				const latest = Object.assign({}, all[0], { versions: all.slice(1).map(v => ({ version: v.version, spec: clone(v.spec), digest: v.digest, at: v.versionAt || v.createdAt, installedFrom: v.installedFrom, receiptPolicy: clone(v.receiptPolicy || {}), receiptRef: v.receiptRef })) });
				state.capabilities.splice(state.capabilities.indexOf(old), 1, latest);
			}
		}
		for (const [index, added] of plan.additions.sources.entries()) state.sources.push(Object.assign({}, added, { uid: nextUID("src"), receiptRef: plan.receipt.created.sources[index], rv: nextRV(), createdAt: isoNow() }));
		const receipt = plan.receipt;
		state.playbookInstalls.push({ id: receipt.install.id, ns: row.ns, playbookName: row.name, playbookUid: row.uid, release: receipt.install.release, valuesDigest: receipt.valuesDigest, values: clone(receipt.values), source: row.source || null, receipt: clone(receipt) });
	}
	function pbRequest(handler) {
		return ctx => {
			try { return handler(ctx); }
			catch (error) { if (error.reason) return statusErr(400, error.reason, error.message); throw error; }
		};
	}
	const pbFind = (ns, name) => state.playbooks.find(p => p.ns === ns && p.name === name);
	function pbSave(ctx, updating) {
		const ns = decodeURIComponent(ctx.m[1]); const miss = nsMissing(ns); if (miss) return miss;
		const body = ctx.body; const invalid = validateWriteBody(body, "Playbook", ns); if (invalid) return invalid;
		const name = body.metadata?.name;
		if (typeof name !== "string" || !/^[a-z0-9]+(-[a-z0-9]+)*$/.test(name) || name.length > 64) return badRequest("slug_invalid", "metadata.name must be a package slug");
		const existing = pbFind(ns, updating ? decodeURIComponent(ctx.m[2]) : name);
		if (updating && !existing) return notFound("Playbook ");
		if (updating && existing.name !== name) return badRequest("name_immutable", "metadata.name is immutable");
		if (!updating && existing) return statusErr(409, "slug_taken", "Package exists; use PUT with its current resourceVersion to replace the template");
		if (updating) { const cas = checkCas(body, existing); if (cas) return cas; }
		const spec = body.spec;
		if (!pbObject(spec) || Object.keys(spec).some(k => !["files", "source"].includes(k)) || ("files" in spec) === ("source" in spec)) return badRequest("invalid_playbook", "spec.files OR spec.source, never a second root manifest");
		// No fake OCI success: the in-browser mock has no registry credentials/network.
		if ("source" in spec) return badRequest(typeof spec.source === "string" && spec.source.startsWith("oci://") ? "oci_pull_failed" : "oci_unsupported", "Mock cannot pull an OCI registry; upload a self-contained file map or use the real server");
		const pkg = pbPackage(spec.files, name);
		const row = Object.assign({}, existing || {}, { ns, name, root: pkg.root, files: clone(spec.files), source: null, rv: nextRV(), uid: existing?.uid || nextUID("pb"), createdAt: existing?.createdAt || isoNow() });
		// 版本历史与真服务端同判据：内容变了才留一版，同版本号改内容覆盖那一行。
		const digest = mockDigest(stableStringify(spec.files));
		const declared = pkg.root.metadata.version || 1;
		const history = (existing?.versions || []).filter(v => v.version !== declared);
		if (!existing || mockDigest(stableStringify(existing.files)) !== digest) history.push({ version: declared, digest, at: isoNow(), by: ME.id, files: clone(spec.files) });
		row.versions = history.sort((a, b) => a.version - b.version);
		if (existing) state.playbooks.splice(state.playbooks.indexOf(existing), 1, row); else state.playbooks.push(row);
		return json(pbResource(row), updating ? 200 : 201);
	}
	on("POST", PB_LIST, pbRequest(ctx => pbSave(ctx, false)));
	on("PUT", PB_ONE, pbRequest(ctx => pbSave(ctx, true)));
	on("GET", PB_LIST, ctx => {
		const ns = decodeURIComponent(ctx.m[1]); const miss = nsMissing(ns); if (miss) return miss;
		return json(listOf("PlaybookList", state.playbooks.filter(p => p.ns === ns).map(p => pbResource(p))));
	});
	on("GET", PB_ONE, ctx => {
		const ns = decodeURIComponent(ctx.m[1]); const miss = nsMissing(ns); if (miss) return miss;
		const row = pbFind(ns, decodeURIComponent(ctx.m[2])); return row ? json(pbResource(row, ctx.query.get("includeBody") === "true")) : notFound("Playbook ");
	});
	for (const action of ["render", "install"]) on("POST", new RegExp("^/v1/namespaces/([^/]+)/playbooks/([^/]+)/" + action + "$"), pbRequest(ctx => {
		const ns = decodeURIComponent(ctx.m[1]); const miss = nsMissing(ns); if (miss) return miss;
		const row = pbFind(ns, decodeURIComponent(ctx.m[2])); if (!row) return notFound("Playbook ");
		if (!pbObject(ctx.body || {}) || Object.keys(ctx.body || {}).some(k => !["values", "release", "version", ...(action === "install" ? ["dryRun"] : [])].includes(k))) return badRequest("unknown_field", action === "install" ? "Only values, release, version and dryRun are accepted" : "Only values, release and version are accepted");
		const want = ctx.body?.version;
		if (want != null && (!Number.isInteger(want) || want < 1)) return badRequest("invalid_playbook", "version must be a positive integer");
		let pinned = row; let pinnedVersion = row.root.metadata.version || 1;
		if (want != null && want !== (row.root.metadata.version || 1)) {
			const entry = (row.versions || []).find(v => v.version === want);
			if (!entry) return statusErr(404, "version_not_found", "No such package version");
			pinned = Object.assign({}, row, { files: entry.files || row.files }); pinnedVersion = want;
		}
		const rendered = pbRender(pinned, ctx.body?.values, ctx.body?.release);
		if (action === "render") return json(pbRenderResult(rendered));
		const dryRun = ctx.body?.dryRun === true;
		const plan = pbPlan(pinned, rendered, dryRun); if (plan.error) return plan.error;
		plan.receipt.playbook.version = pinnedVersion;
		plan.receipt.playbook.filesDigest = mockDigest(stableStringify(pinned.files));
		if (!dryRun) pbCommit(row, plan);
		return json(plan.receipt);
	}));
	on("GET", /^\/v1\/namespaces\/([^/]+)\/playbooks\/([^/]+)\/versions$/, ctx => {
		const ns = decodeURIComponent(ctx.m[1]); const miss = nsMissing(ns); if (miss) return miss;
		const row = pbFind(ns, decodeURIComponent(ctx.m[2])); if (!row) return notFound("Playbook ");
		const current = row.root.metadata.version || 1;
		const versions = (row.versions || []).slice().sort((a, b) => b.version - a.version);
		return json({ total: versions.length, currentVersion: current, versions: versions.map(v => ({ version: v.version, filesDigest: v.digest, createdAt: v.at, createdBy: v.by, current: v.version === current })) });
	});
	on("GET", /^\/v1\/namespaces\/([^/]+)\/playbooks\/([^/]+)\/installs(?:\/([^/]+))?$/, ctx => {
		const ns = decodeURIComponent(ctx.m[1]); const miss = nsMissing(ns); if (miss) return miss;
		const name = decodeURIComponent(ctx.m[2]); const row = pbFind(ns, name);
		const records = state.playbookInstalls.filter(i => i.ns === ns && i.playbookName === name && (!row || i.playbookUid === row.uid));
		if (ctx.m[3]) {
			const record = records.find(i => i.id === decodeURIComponent(ctx.m[3])); return record ? json(clone(record.receipt)) : notFound("InstallReceipt ");
		}
		if (!row) return notFound("Playbook ");
		const groups = new Map();
		for (const i of records) {
			const key = (i.release || "") + "\u0000" + i.valuesDigest;
			let g = groups.get(key);
			if (!g) { g = { release: i.release || "", valuesDigest: i.valuesDigest, values: clone(i.values), firstAt: i.receipt.install.at, lastAt: i.receipt.install.at, attempts: 0, lastInstallId: i.id, capabilities: [], sources: [] }; groups.set(key, g); }
			g.attempts++; g.lastAt = i.receipt.install.at; g.lastInstallId = i.id;
			const ids = new Set(records.filter(r => (r.release || "") === (i.release || "") && r.valuesDigest === i.valuesDigest).map(r => r.id));
			g.capabilities = [...new Set(state.capabilities.filter(c => c.ns === ns).flatMap(pbVersions).filter(c => ids.has(c.installedFrom)).map(c => c.receiptRef || c.name + "@" + c.version))];
			g.sources = state.sources.filter(s => s.ns === ns && ids.has(s.installedFrom)).map(s => s.receiptRef || s.name);
		}
		return json({ total: groups.size, installs: [...groups.values()].sort((a, b) => b.lastAt.localeCompare(a.lastAt)).slice(0, 200) });
	});
	on("GET", /^\/v1\/namespaces\/([^/]+)\/playbooks\/([^/]+)\/releases\/([^/]+)$/, ctx => {
		const ns = decodeURIComponent(ctx.m[1]); const miss = nsMissing(ns); if (miss) return miss;
		const name = decodeURIComponent(ctx.m[2]); const row = pbFind(ns, name); if (!row) return notFound("Playbook ");
		const release = decodeURIComponent(ctx.m[3]);
		const records = state.playbookInstalls.filter(i => i.ns === ns && i.playbookName === name && i.playbookUid === row.uid && (i.release || "") === release);
		if (!records.length) return notFound("PlaybookRelease ");
		const groups = new Map();
		for (const i of records) {
			let g = groups.get(i.valuesDigest);
			if (!g) { g = { valuesDigest: i.valuesDigest, values: clone(i.values), attempts: 0, installedAt: i.receipt.install.at, lastInstallId: i.id, objects: { capabilities: [], sources: [] }, dependencies: [] }; groups.set(i.valuesDigest, g); }
			g.attempts++; g.installedAt = i.receipt.install.at; g.lastInstallId = i.id;
			const ids = new Set(records.filter(r => r.valuesDigest === i.valuesDigest).map(r => r.id));
			g.objects = {
				capabilities: [...new Set(state.capabilities.filter(c => c.ns === ns).flatMap(pbVersions).filter(c => ids.has(c.installedFrom)).map(c => ({ name: c.name, version: c.version, digest: c.digest })))],
				sources: state.sources.filter(s => s.ns === ns && ids.has(s.installedFrom)).map(s => ({ name: s.name, kind: s.kind })),
			};
		}
		const list = [...groups.values()].sort((a, b) => String(b.installedAt).localeCompare(String(a.installedAt)));
		const primary = list[0];
		return json({
			playbook: { name: row.name, version: row.root.metadata.version || 1 },
			release,
			valuesDigest: primary.valuesDigest,
			installedAt: primary.installedAt,
			lastInstallId: primary.lastInstallId,
			params: { digest: primary.valuesDigest, groups: list.length },
			objects: primary.objects,
			dependencies: [],
			groups: list,
			pinned: [],
		});
	});
	on("DELETE", PB_ONE, ctx => {
		const ns = decodeURIComponent(ctx.m[1]); const miss = nsMissing(ns); if (miss) return miss;
		const row = pbFind(ns, decodeURIComponent(ctx.m[2])); if (!row) return notFound("Playbook ");
		const cas = checkCasQuery(ctx.query, row); if (cas) return cas;
		const owned = pbOwned(row);
		state.playbooks.splice(state.playbooks.indexOf(row), 1);
		return json({ deleted: true, kept: { capabilities: [...new Set(owned.capabilities.map(c => c.name + "@" + c.version))], sources: owned.sources.map(s => s.name) }, values: [...new Map(owned.installs.map(i => [i.valuesDigest, clone(i.values)])).values()], note: "Only the manifest was removed. Resources and receipts remain; remove capabilities/sources separately if needed." });
	});

	// ===== 能力（ns 私有）=====
	//
	// 写入期的版本规则按 capability.md §3：
	// foldKey/digest 都**不含** `spec.next` 与 `metadata.displayName` —— 改路由不产生
	// 新版本、digest 也不变；改 params/requires/lifecycle/concurrency/run 一定产生
	// 新版本；显式版本的内容不可变（同版本正文不同 → 400 version_content_immutable）。
	// mock 里同样实现，页面才能演示“改 run 出新版本 / 只改 next 不换版本”。
	function stableStringify(v) {
		if (v === null || typeof v !== "object") return JSON.stringify(v);
		if (Array.isArray(v)) return "[" + v.map(stableStringify).join(",") + "]";
		const keys = Object.keys(v).sort();
		return (
			"{" +
			keys.map((k) => JSON.stringify(k) + ":" + stableStringify(v[k])).join(",") +
			"}"
		);
	}

	// 参与「是不是同一版内容」的部分：next/displayName 刻意排除。
	function capabilityContent(spec) {
		const s = spec && typeof spec === "object" ? spec : {};
		return {
			params: s.params === undefined ? {} : s.params,
			requires: s.requires === undefined ? {} : s.requires,
			lifecycle: s.lifecycle === undefined ? {} : s.lifecycle,
			concurrency: s.concurrency === undefined ? {} : s.concurrency,
			run: s.run === undefined ? {} : s.run,
		};
	}
	function capabilityContentKey(spec) {
		return stableStringify(capabilityContent(spec));
	}
	function capabilityDigest(name, version, spec) {
		return mockDigest("cap:" + name + "@" + version + ":" + capabilityContentKey(spec));
	}

	// 单建（POST）的写入期校验（capability.md §6.1 的常用项）。
	// 只做能在 mock 里确定性回答的几条；执行期才知道的事不在此列。
	function validateNewCapability(spec, ns) {
		const s = spec && typeof spec === "object" ? spec : {};
		const run = s.run && typeof s.run === "object" ? s.run : {};
		if (!run.entrypoint) {
			return badRequest("impl_missing", "没有 run.entrypoint：能力的实现只有脚本一种");
		}
		if (!run.files || !Object.prototype.hasOwnProperty.call(run.files, run.entrypoint)) {
			return badRequest(
				"entrypoint_no_shebang",
				"entrypoint " + run.entrypoint + " 不在 run.files 里（入口必须是文件里的一个路径）",
			);
		}
		const next = Array.isArray(s.next) ? s.next : [];
		const unknown = next.filter((ref) => !resolveCapRef(ref, ns)).map((ref) => splitRef(ref).name);
		if (unknown.length) {
			return badRequest(
				"unknown_target",
				"next 里的能力在当前命名空间解析不到：" + unknown.join("、") +
					"（单建严格；先建下游，或用安装包补齐）",
			);
		}
		const requires = s.requires && typeof s.requires === "object" ? s.requires : {};
		const declaredValues = Array.isArray(requires.values) ? requires.values : [];
		const env = run.env && typeof run.env === "object" ? run.env : {};
		const missing = [];
		for (const key of Object.keys(env)) {
			const val = env[key];
			const path =
				val && typeof val === "object" && val.valueFrom && val.valueFrom.fieldRef
					? String(val.valueFrom.fieldRef.fieldPath || "")
					: "";
			if (path.indexOf("vars.") === 0 && declaredValues.indexOf(path) < 0) missing.push(path);
		}
		if (missing.length) {
			return badRequest(
				"undeclared_need",
				"run.env 引用了没声明进 spec.requires.values 的值：" + missing.join("、"),
			);
		}
		const conc = s.concurrency && typeof s.concurrency === "object" ? s.concurrency : {};
		if (conc.maxPerNode != null) {
			const n = Number(conc.maxPerNode);
			if (!Number.isInteger(n) || n < 1) {
				return badRequest("concurrency_invalid", "spec.concurrency.maxPerNode 必须是 ≥1 的整数");
			}
		}
		return null;
	}

	// 版本历史的有序视图（新→旧）：当前版本在最前，归档版本按版本号倒序。
	// 版本历史 = `CapabilityList.items`，每项都是**同一种 Capability 信封**
	// （api-conventions §5.3：versions 不是独立 kind，也没有自造 item.current）。
	// “当前版本”由调用方按 max(metadata.version) 判定，不写进 wire。
	function versionSpec(spec, includeBody) {
		const out = clone(spec || {});
		if (!includeBody && out.run && typeof out.run === "object") delete out.run.files;
		return out;
	}
	function archivedVersionResource(row, v, includeBody) {
		return {
			apiVersion: API_VERSION,
			kind: "Capability",
			metadata: {
				name: row.name,
				namespace: row.ns,
				uid: row.uid,
				version: v.version,
				displayName: row.displayName || "",
				creationTimestamp: v.at,
			},
			spec: versionSpec(v.spec, includeBody),
			// 历史版本只给身份/摘要字段：conditions/nodes 是“当前事实”的派生，
			// 不能伪造到旧版本上（版本化 status 语义未冻结）。
			status: { version: v.version, digest: v.digest },
		};
	}
	function currentVersionResource(row, includeBody) {
		const res = capabilityResource(row);
		if (!includeBody) {
			const copy = clone(res);
			if (copy.spec && copy.spec.run && typeof copy.spec.run === "object") delete copy.spec.run.files;
			return copy;
		}
		return res;
	}
	// 列表只带摘要（`?includeBody=true` 才把 run.files 正文带上）。
	function capabilityVersionList(row) {
		return [currentVersionResource(row, false)].concat(
			(row.versions || [])
				.slice()
				.sort((a, b) => b.version - a.version)
				.map((v) => archivedVersionResource(row, v, false)),
		);
	}

	const CAPS = /^\/v1\/namespaces\/([^/]+)\/capabilities$/;
	const CAP_ONE = /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)$/;

	function placementRow(ns, name) {
		return state.placements.find((p) => p.ns === ns && p.name === name) || null;
	}

	function placementAllows(list, ns) {
		return Array.isArray(list) && (list.indexOf("*") >= 0 || list.indexOf(ns) >= 0);
	}

	function placementExcludedReason(node, ns, matchTags) {
		const declared = Array.isArray(node.declared) ? node.declared : [];
		const authorized = node.spec && Array.isArray(node.spec.namespaces) ? node.spec.namespaces : ["*"];
		if (node.draining === true) return { reason: "draining", missingTags: [] };
		if (!placementAllows(declared, ns)) return { reason: "namespace_not_declared", missingTags: [] };
		if (!placementAllows(authorized, ns)) return { reason: "namespace_unauthorized", missingTags: [] };
		const tags = node.spec && Array.isArray(node.spec.tags) ? node.spec.tags : [];
		const missing = (matchTags || []).filter((t) => tags.indexOf(t) < 0).sort();
		if (missing.length) return { reason: "tag_mismatch", missingTags: missing };
		return null;
	}

	function placementNodeState(ns, name, capRow, node) {
		let stale = false;
		for (const d of state.deployments) {
			if (d.ns !== ns || d.capability !== name || d.node !== node.name) continue;
			if (d.state === "pending" || d.state === "failed") continue;
			if (d.digest === capRow.digest) return "deployed";
			stale = true;
		}
		return stale ? "stale" : "missing";
	}

	function placementStatus(ns, name, spec, capRow) {
		if (!capRow || !spec || spec.mode !== "auto") return { matchedNodes: [], excludedNodes: [] };
		const matches = [];
		const excluded = [];
		const nodes = state.nodes.slice().sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
		for (const node of nodes) {
			const ex = placementExcludedReason(node, ns, spec.matchTags || []);
			if (ex) {
				excluded.push({ name: node.name, reason: ex.reason, missingTags: ex.missingTags });
				continue;
			}
			matches.push({
				name: node.name,
				online: nodeOnline(node),
				tags: clone((node.spec && node.spec.tags) || []),
				state: placementNodeState(ns, name, capRow, node),
			});
		}
		return { matchedNodes: matches, excludedNodes: excluded };
	}

	function placementEnvelope(ns, name, row) {
		const capRow = findCap(ns, name);
		const spec = row
			? { mode: row.mode, matchTags: clone(row.matchTags || []) }
			: { mode: "manual", matchTags: [] };
		const metadata = { name: name, namespace: ns };
		if (row && row.rv != null && row.rv !== "") metadata.resourceVersion = String(row.rv);
		return {
			apiVersion: API_VERSION,
			kind: "CapabilityPlacement",
			metadata: metadata,
			spec: spec,
			status: placementStatus(ns, name, spec, capRow),
		};
	}

	function placementValueInvalid(field, message) {
		return statusErr(400, "value_invalid", message, {
			causes: [{ reason: "value_invalid", field: field, message: message }],
		});
	}

	function validatePlacementSpec(spec) {
		if (!spec || typeof spec !== "object" || Array.isArray(spec)) {
			return { err: badRequest("BadRequest", "spec 必须是对象") };
		}
		if (spec.mode !== "manual" && spec.mode !== "auto") {
			return { err: placementValueInvalid("spec.mode", "spec.mode 必须是 manual 或 auto") };
		}
		if (!Array.isArray(spec.matchTags)) {
			return { err: placementValueInvalid("spec.matchTags", "spec.matchTags 必须是数组") };
		}
		const tags = [];
		for (let i = 0; i < spec.matchTags.length; i++) {
			const raw = spec.matchTags[i];
			if (typeof raw !== "string") {
				return { err: placementValueInvalid("spec.matchTags[" + i + "]", "标签必须是字符串") };
			}
			const tag = raw.trim();
			if (!tag || tag.length < 1 || tag.length > 32 || !/^[a-z0-9][a-z0-9._-]*$/.test(tag)) {
				return { err: placementValueInvalid("spec.matchTags[" + i + "]", "标签不合法：" + tag) };
			}
			if (tags.indexOf(tag) < 0) tags.push(tag);
		}
		if (tags.length > 16) {
			return { err: placementValueInvalid("spec.matchTags", "标签最多 16 个") };
		}
		if (spec.mode === "manual" && tags.length) {
			return { err: placementValueInvalid("spec.matchTags", "manual 模式 matchTags 必须为空") };
		}
		return { mode: spec.mode, matchTags: tags };
	}

	on("GET", CAPS, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		// 列表是摘要：**默认剥 `spec.run.files`**（真后端 capabilitySpecView 同口径，
		// resource_capability.go）。mock 若默认回正文，「详情面板从不懒加载正文」的
		// bug 在预览里永远看不见 —— 页面读列表就不会空，真实权威下才空。
		const includeBody = ctx.query.get("includeBody") === "true";
		return json(
			listOf(
				"CapabilityList",
				state.capabilities
					.filter((c) => c.ns === ns)
					.map((c) => currentVersionResource(c, includeBody)),
			),
		);
	});

	// 创建能力：JSON POST 与 POST …/yaml 共用这一个实现（YAML 只多一层「文档 → 写信封」）。
	const createCapability = (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const body = ctx.body;
		const derr = validateWriteBody(body, "Capability", ns);
		if (derr) return derr;
		const name = String((body.metadata && body.metadata.name) || "").trim();
		if (!NAME_RE.test(name)) {
			return badRequest("BadRequest", "metadata.name 只允许小写字母/数字/._-，且以字母或数字开头");
		}
		const requested =
			body.metadata && body.metadata.version != null && body.metadata.version !== ""
				? Number(body.metadata.version)
				: null;
		if (requested != null && (!Number.isInteger(requested) || requested < 1)) {
			return badRequest("BadRequest", "metadata.version 必须是 ≥1 的整数");
		}
		const spec = clone(body.spec || {});
		// 单建严格（capability.md §6.3）：next 解析不到 / env 用了没声明的值都拒。
		const verr = validateNewCapability(spec, ns);
		if (verr) return verr;
		// v4 的 POST 是**内容寻址**（store.createCapabilityTx，不是“同名就 409”）：
		// 显式版本按 (name, version) 找行、省略版本按 foldKey（不含 version/next）找同内容行，
		// 找到就复用那一行；**同版本异正文**才是 400 version_content_immutable。
		// 因此“改正文”的合法路径永远是 POST（省略 version 自动分配 max+1）。
		const current = findCap(ns, name);
		const versions = pbVersions(current);
		const hit =
			requested != null
				? versions.find((v) => v.version === requested)
				: versions.find((v) => capabilityContentKey(v.spec) === capabilityContentKey(spec));
		if (hit) {
			if (capabilityContentKey(hit.spec) !== capabilityContentKey(spec)) {
				return badRequest(
					"version_content_immutable",
					name + "@" + requested + "（版本行不可变；改内容请开新版本）",
				);
			}
			// 复用哪一行就回哪一行的信封（真服务返回被复用的那个版本行，
			// 不是“当前版本”）。
			return json(
				hit.version === current.version
					? currentVersionResource(current, ctx.query.get("includeBody") === "true")
					: archivedVersionResource(current, hit, ctx.query.get("includeBody") === "true"),
				201,
			);
		}
		const version = requested != null ? requested : Math.max(0, ...versions.map((v) => v.version)) + 1;
		const fresh = {
			ns: ns,
			name: name,
			displayName: (body.metadata && body.metadata.displayName) || "",
			version: version,
			spec: spec,
			digest: capabilityDigest(name, version, spec),
			rv: nextRV(),
			createdAt: isoNow(),
			versionAt: isoNow(),
			versions: [],
			installedFrom: null,
			receiptPolicy: {},
			uid: nextUID("cap"),
		};
		if (!current) {
			state.capabilities.push(fresh);
			return json(currentVersionResource(fresh, ctx.query.get("includeBody") === "true"), 201);
		}
		// 资源级事实（uid / 创建时刻 / 安装来源 / 隐私策略）跟着**名字**走：mock 用一行
		// 代表一个名字的当前版本（真服务是每版本一行），所以手动新版本不能把这些
		// 事实清成空——否则历史上 `name@版本` 的脱敏与安装归属会丢。
		const inherited = {
			uid: current.uid,
			createdAt: current.createdAt,
			displayName: (body.metadata && body.metadata.displayName) || current.displayName || "",
			installedFrom: current.installedFrom,
			receiptPolicy: clone(current.receiptPolicy || {}),
			receiptRef: current.receiptRef,
		};
		// · 更大的版本号 → 旧当前版进历史，新行成为“当前”；
		// · 更小的显式版本号（“空洞”）→ 直接进历史，**不把当前版本降下去**
		// （真服务也是每版本一行，当前 = max）。
		if (version < current.version) {
			const entry = {
				version: version,
				digest: fresh.digest,
				at: fresh.createdAt,
				spec: clone(spec),
				installedFrom: inherited.installedFrom,
				receiptPolicy: clone(inherited.receiptPolicy),
				receiptRef: inherited.receiptRef,
			};
			current.versions = (current.versions || []).concat([entry]);
			current.rv = nextRV();
			return json(archivedVersionResource(current, entry, ctx.query.get("includeBody") === "true"), 201);
		}
		const archived = (current.versions || []).concat([
			{
				version: current.version,
				digest: current.digest,
				at: current.versionAt || current.createdAt,
				spec: clone(current.spec || {}),
				installedFrom: current.installedFrom,
				receiptPolicy: clone(current.receiptPolicy || {}),
				receiptRef: current.receiptRef,
			},
		]);
		const row = Object.assign(fresh, inherited, { versions: archived });
		state.capabilities.splice(state.capabilities.indexOf(current), 1, row);
		return json(currentVersionResource(row, ctx.query.get("includeBody") === "true"), 201);
	};

	on("POST", CAPS, createCapability);

	// 从 YAML 创建能力（契约 §1.2/§5.4）：只多一层读取，创建语义（foldKey 复用 /
	// version_content_immutable）完全交回 createCapability —— 不另写一套存储。
	on("POST", /^\/v1\/namespaces\/([^/]+)\/capabilities\/yaml$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const parsed = yamlWriteBody(ctx, "Capability");
		if (parsed.err) return parsed.err;
		return createCapability({ m: ctx.m, query: ctx.query, body: parsed.doc, path: ctx.path });
	});

	on("GET", CAP_ONE, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		// 与列表同一读面：默认剥正文，`?includeBody=true`（详情面板/编辑器）才回全文。
		return json(currentVersionResource(row, ctx.query.get("includeBody") === "true"));
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/placement$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const name = decodeURIComponent(ctx.m[2]);
		if (!findCap(ns, name)) return notFound("能力 ");
		return json(placementEnvelope(ns, name, placementRow(ns, name)));
	});

	on("PUT", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/placement$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const name = decodeURIComponent(ctx.m[2]);
		if (!findCap(ns, name)) return notFound("能力 ");
		const body = ctx.body;
		if (!body || typeof body !== "object" || Array.isArray(body)) {
			return badRequest("BadRequest", "请求体必须是 JSON 对象");
		}
		const topAllowed = ["apiVersion", "kind", "metadata", "spec"];
		const topExtra = Object.keys(body).filter((k) => topAllowed.indexOf(k) < 0);
		if (topExtra.length) return badRequest("unknown_field", "未知字段: " + topExtra.join(", "));
		if (body.status != null) return badRequest("status_not_writable", "status 不可写");
		if (body.apiVersion !== API_VERSION) return badRequest("BadRequest", "apiVersion 不匹配");
		if (body.kind !== "CapabilityPlacement") return badRequest("kind_mismatch", "kind 必须是 CapabilityPlacement");
		const meta = body.metadata;
		if (!meta || typeof meta !== "object" || Array.isArray(meta)) {
			return badRequest("BadRequest", "metadata 必须是对象");
		}
		const metaExtra = Object.keys(meta).filter((k) => ["name", "namespace", "resourceVersion"].indexOf(k) < 0);
		if (metaExtra.length) return badRequest("unknown_field", "metadata 含未知字段: " + metaExtra.join(", "));
		if (meta.name != null && String(meta.name) !== name) return badRequest("name_immutable", "metadata.name 不可变");
		if (meta.namespace != null && String(meta.namespace) !== ns) return badRequest("namespace_mismatch", "metadata.namespace 与路径不一致");
		const checked = validatePlacementSpec(body.spec);
		if (checked.err) return checked.err;
		const existing = placementRow(ns, name);
		const rv = meta.resourceVersion == null ? "" : String(meta.resourceVersion);
		if (existing) {
			if (!rv) return statusErr(400, "resource_version_required", "metadata.resourceVersion 必填");
			if (rv !== String(existing.rv)) {
				return statusErr(409, "resource_version_conflict", "放置规则已被并发修改", {
					current: { resourceVersion: String(existing.rv) },
				});
			}
			existing.mode = checked.mode;
			existing.matchTags = checked.matchTags;
			const num = Number(existing.rv);
			existing.rv = String((Number.isFinite(num) ? num : 0) + 1);
		} else {
			if (rv) {
				return statusErr(409, "resource_version_conflict", "放置规则尚未创建", {
					current: { resourceVersion: "" },
				});
			}
			state.placements.push({ ns: ns, name: name, mode: checked.mode, matchTags: checked.matchTags, rv: "1" });
		}
		return json(placementEnvelope(ns, name, placementRow(ns, name)));
	});

	on("POST", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/placement\/sync$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const name = decodeURIComponent(ctx.m[2]);
		const capRow = findCap(ns, name);
		if (!capRow) return notFound("能力 ");
		const row = placementRow(ns, name);
		if (!row || row.mode !== "auto") {
			return statusErr(409, "placement_manual", "手动放置的能力请使用部署入口");
		}
		const before = placementEnvelope(ns, name, row);
		for (const m of before.status.matchedNodes) {
			for (const d of state.deployments) {
				if (d.ns === ns && d.capability === name && d.node === m.name && d.digest === capRow.digest && d.state === "failed") {
					d.state = "pending";
				}
			}
		}
		return json(placementEnvelope(ns, name, row));
	});

	on("PATCH", CAP_ONE, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		const body = ctx.body;
		const derr = validateWriteBody(body, "Capability", ns);
		if (derr) return derr;
		const cas = checkCas(body, row);
		if (cas) return cas;

		// name / namespace 不可变（改名 = 另建一个）
		if (body.metadata && body.metadata.name && body.metadata.name !== row.name) {
			return badRequest("name_immutable", "metadata.name 不可变");
		}
		// 内容面不可变（capability.md §3 / resource_capability.go·immutableCapabilitySpecPatch）：
		// PATCH 只接 `spec.next` / `spec.join` 与 `metadata.displayName`；写了别的 spec 键一律 400
		// immutable_field —— 静默忽略会让人以为改生效了，而部署 digest 根本没变。
		// next / join 不进 digest、可原地改（join: null = 清除）；改正文的合法路径是 POST 新版本。
		const rejected = Object.keys(pbObject(body.spec) ? body.spec : {})
			.filter((k) => k !== "next" && k !== "join")
			.sort();
		if (rejected.length) {
			return badRequest(
				"immutable_field",
				"PATCH 只接受 spec.next / spec.join 与 metadata.displayName；内容不可变，改内容请提交新版本（POST）: spec." +
					rejected.join(", spec."),
			);
		}
		const applyJoin = (spec) => {
			if (!pbObject(body.spec) || !("join" in body.spec)) return spec;
			const next = clone(spec || {});
			if (body.spec.join == null) delete next.join;
			else next.join = clone(body.spec.join);
			return next;
		};
		// 显式 metadata.version 只是定位（version 并非 PATCH 的写入面）：对不上任何已存在
		// 版本就是 404，版本号本身永远不会被 PATCH 改掉。
		const targeted =
			body.metadata && body.metadata.version != null && body.metadata.version !== ""
				? Number(body.metadata.version)
				: null;
		if (targeted != null && (!Number.isInteger(targeted) || targeted < 1)) {
			return badRequest("BadRequest", "metadata.version 必须是 ≥1 的整数");
		}
		const includeBody = ctx.query.get("includeBody") === "true";
		if (targeted != null && targeted !== row.version) {
			const archived = (row.versions || []).find((v) => v.version === targeted);
			if (!archived) return notFound("能力 ");
			if (pbObject(body.spec) && "next" in body.spec) {
				archived.spec = Object.assign({}, clone(archived.spec || {}), { next: clone(body.spec.next) });
			}
			archived.spec = applyJoin(archived.spec);
			if (body.metadata && "displayName" in body.metadata) row.displayName = body.metadata.displayName || "";
			row.rv = nextRV();
			return json(archivedVersionResource(row, archived, includeBody));
		}
		if (pbObject(body.spec) && "next" in body.spec) {
			row.spec = Object.assign({}, clone(row.spec || {}), { next: clone(body.spec.next) });
		}
		row.spec = applyJoin(row.spec);
		if (body.metadata && "displayName" in body.metadata) {
			row.displayName = body.metadata.displayName || "";
		}
		row.rv = nextRV();
		return json(currentVersionResource(row, includeBody));
	});

	on("DELETE", CAP_ONE, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		const cas = checkCasQuery(ctx.query, row);
		if (cas) return cas;
		// 允许直接删：不因 next / targets 阻塞（引用方由 status 报缺失）
		state.capabilities.splice(state.capabilities.indexOf(row), 1);
		state.deployments = state.deployments.filter(
			(d) => !(d.ns === ns && d.capability === row.name),
		);
		// 删除成功 = 204 无体（真实服务没有需要回给客户端的对象状态）。
		return noContent();
	});

	// 人工部署：把目标版本的 digest 写成 deployments 事实（install 不会自动调用它）。
	on("POST", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/deploy$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		const body = ctx.body || {};
		if (body.status != null) return badRequest("status_not_writable", "deploy 不接受 status");
		const placement = placementRow(ns, row.name);
		if (placement && placement.mode === "auto") {
			return statusErr(409, "placement_auto", "该能力已启用自动放置：切回手动放置后再指定节点");
		}
		const version = body.version == null ? row.version : Number(body.version);
		if (!Number.isInteger(version) || version < 1) {
			return badRequest("BadRequest", "version 必须是 ≥1 的整数");
		}
		// 目标版本可以比当前版本旧（节点上还拿着旧 digest 时手动回滚）；只在历史里查到也算。
		const target = resolveCapRef(row.name + "@" + version, ns);
		if (!target) {
			return badRequest("BadRequest", "能力 " + row.name + " 没有版本 " + version);
		}
		const nodes =
			Array.isArray(body.nodes) && body.nodes.length
				? body.nodes.map(String)
				: capCandidates(ns).map((n) => n.name);
		const outcomes = [];
		for (const node of nodes) {
			const hit = state.deployments.find(
				(d) => d.ns === ns && d.capability === row.name && d.node === node,
			);
			const fact = {
				ns: ns,
				capability: row.name,
				version: target.version,
				digest: target.digest,
				node: node,
				// 意图刚落库：真服务等节点回报 capability.deployed 才变 applied。
				state: "pending",
				updatedAt: isoNow(),
			};
			if (hit) Object.assign(hit, fact);
			else state.deployments.push(fact);
			// CapabilityDeployResponse.deployed[]（resource.yaml · CapabilityDeployOutcome）：
			// `node` 是节点 **id**；sent=false = mock 没有 WS 会话（同「离线节点收下意图」）。
			outcomes.push({
				node: mockNodeUID(node),
				state: "pending",
				sent: false,
				requestId: "req_mock_dep_" + row.name + "_" + node,
			});
		}
		// 响应是 CapabilityDeployResponse（`{deployed, version}`），不是 DeploymentList 信封。
		return json({ deployed: outcomes, version: target.version });
	});

	// 能力启停 + 手动试跑（#432）。
	//
	// 形状与真后端逐字一致（internal/server/resource_capability.go）：
	// · enable/disable 回**整个 Capability 信封**，`status.enabled` 由开关派生，
	// 能力行的 resourceVersion **不变**（动作 POST 不套 CAS、不产生新版本）；
	// · test 回 `{traceId, origin:"test", tasks[], pruned[], warnings[]}`，空列表恒 `[]`；
	// 未部署在真后端是 `200 + warnings`（不是 4xx），mock 只说同一句话；
	// · audit 回非信封 `{items:[...]}`，最新在前。
	//
	// 审计只活在本次页面会话里（不写 state）：刷新即清空，避免预览把「你刚才点过什么」
	// 伪装成服务端历史。actor 用 mock 会话主体，不是伪造的 usr_*。
	const capAudits = [];
	const auditItemsFor = (ns, name) =>
		capAudits
			.filter((a) => a.ns === ns && a.name === name)
			.slice()
			.reverse()
			.map((a) => ({ id: a.id, action: a.action, actor: a.actor, at: a.at, detail: clone(a.detail) }));
	const appendCapAudit = (ns, name, action, detail) => {
		capAudits.push({
			id: "aud_mock_" + (capAudits.length + 1),
			ns: ns,
			name: name,
			action: action,
			actor: ME.id,
			at: isoNow(),
			detail: detail || {},
		});
	};
	const setCapEnabled = (ctx, enabled) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		const body = ctx.body || {};
		if (body.status != null) return badRequest("status_not_writable", "启停不接受 status");
		// reason 只对 disable 有意义（enable 的可写面是空的），长度上限与真后端一致。
		const reason = body.reason == null ? "" : String(body.reason);
		if (!enabled && Array.from(reason).length > 200) {
			return badRequest("ValueInvalid", "reason 最多 200 字符");
		}
		row.enabled = enabled;
		appendCapAudit(ns, row.name, enabled ? "enable" : "disable", enabled ? {} : { reason: reason });
		return json(capabilityResource(row));
	};
	on("POST", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/enable$/, (ctx) =>
		setCapEnabled(ctx, true),
	);
	on("POST", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/disable$/, (ctx) =>
		setCapEnabled(ctx, false),
	);

	// 人工试跑：省略 version = 当前版本；params 原样回显（mock 不做 JSON Schema 校验——
	// 参数校验的判据在真后端，预览只保证形状）。
	on("POST", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/test$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		const body = ctx.body || {};
		if (body.status != null) return badRequest("status_not_writable", "试跑不接受 status");
		const version = body.version == null ? row.version : Number(body.version);
		if (!Number.isInteger(version) || version < 1) {
			return badRequest("BadRequest", "version 必须是 ≥1 的整数");
		}
		const target =
			version === row.version ? row : pbVersions(row).find((v) => v.version === version);
		if (!target) return notFound("能力版本 ");
		const traceId = "trc_mock_" + (state.tasks.length + capAudits.length + 1);
		const taskId = "tsk_mock_" + (state.tasks.length + capAudits.length + 1);
		appendCapAudit(ns, row.name, "test", { traceId: traceId, version: target.version });
		// 有没有机器能跑：与 status.nodes 同一份派生事实（持有所需 digest 的在线节点）。
		const holdsDigest = (nodeName) =>
			!target.digest ||
			state.deployments.some(
				(d) =>
					d.ns === ns &&
					d.capability === row.name &&
					d.node === nodeName &&
					d.digest === target.digest,
			);
		const holders = capCandidates(ns).filter((n) => nodeOnline(n) && holdsDigest(n.name));
		const warnings = holders.length
			? []
			: [
					{
						reason: "capability_not_deployed",
						detail:
							"没有在线节点持有 " +
							row.name +
							"@" +
							target.version +
							" 的 digest；任务已排队，等节点上线或完成部署后自动派发",
					},
				];
		return json({
			traceId: traceId,
			origin: "test",
			tasks: [{ taskId: taskId, capability: row.name, version: target.version }],
			pruned: [],
			warnings: warnings,
		});
	});

	// 最近操作（非信封；空 → `{items: []}`，不是 null）。
	on("GET", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/audit$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		const raw = ctx.query.get("limit");
		if (raw != null && raw !== "") {
			const n = Number(raw);
			if (!Number.isInteger(n) || n < 1) return badRequest("BadRequest", "limit 必须是 ≥1 的整数");
		}
		const limit = Math.min(Number(raw) || 50, 200);
		return json({ items: auditItemsFor(ns, row.name).slice(0, limit) });
	});

	// 版本历史（只读列表：CapabilityList.items，每项同 Capability 信封）。
	on("GET", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/versions$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		return json(listOf("CapabilityList", capabilityVersionList(row)));
	});

	// 单版本 = 同一个 Capability 信封；`?includeBody=true` 才把 run.files 正文带上。
	on(
		"GET",
		/^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/versions\/([^/]+)$/,
		(ctx) => {
			const ns = decodeURIComponent(ctx.m[1]);
			const miss = nsMissing(ns);
			if (miss) return miss;
			const row = findCap(ns, decodeURIComponent(ctx.m[2]));
			if (!row) return notFound("能力 ");
			const want = Number(decodeURIComponent(ctx.m[3]));
			const includeBody = ctx.query.get("includeBody") === "true";
			if (want === row.version) return json(currentVersionResource(row, includeBody));
			const v = (row.versions || []).find((x) => x.version === want);
			if (!v) return notFound("版本 ");
			return json(archivedVersionResource(row, v, includeBody));
		},
	);

	// 原始 YAML：`{yaml}` 文档（不是信封 —— 没有 apiVersion/kind/metadata 外壳）。
	on("GET", /^\/v1\/namespaces\/([^/]+)\/capabilities\/([^/]+)\/yaml$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findCap(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("能力 ");
		return json({ yaml: capabilityYaml(row) });
	});

	// ===== 源（ns 私有）=====
	const SRC = /^\/v1\/namespaces\/([^/]+)\/sources$/;
	const SRC_ONE = /^\/v1\/namespaces\/([^/]+)\/sources\/([^/]+)$/;
	const SOURCE_KINDS = ["cron", "webhook", "manual", "poll"];

	// 配置期校验（source.md §6）：cron 五段、payloadSchema 形状、模板引用合法性。
	function validateSourceSpec(spec) {
		if (!SOURCE_KINDS.includes(spec && spec.kind)) return {reason:"invalid_source_kind",message:"kind: cron | webhook | manual | poll"};
		const invalid = message => ({reason:"invalid_source_config",message});
		const obj = v => v && typeof v === "object" && !Array.isArray(v);
		const cfg = spec.config || {};
		if (!obj(cfg)) return invalid("config must be an object");
		if (cfg.payloadSchema != null && !obj(cfg.payloadSchema)) return invalid("config.payloadSchema must be an object or null");
		if (cfg.sample != null && !obj(cfg.sample)) return invalid("config.sample must be an object");
		if (cfg.payload != null && !obj(cfg.payload)) return invalid("config.payload must be an object");
		if (spec.kind === "cron") {
			const fields = String(cfg.expr || "").trim().split(/\s+/);
			const bounds = [[0,59],[0,23],[1,31],[1,12],[0,6]];
			if (fields.length !== 5 || fields.some((f,i) => f.split(",").some(part => {
				const m = /^(\*|\d+(?:-\d+)?)(?:\/(\d+))?$/.exec(part);
				if (!m || (m[2] && Number(m[2]) < 1)) return true;
				if (m[1] === "*") return false;
				const nums = m[1].split("-").map(Number);
				return nums.some(n=>n<bounds[i][0] || n>bounds[i][1]) || (nums.length===2 && nums[0]>nums[1]);
			}))) return invalid("config.expr: invalid five-field cron expression");
			if (cfg.tz && cfg.tz !== "Local") { try { new Intl.DateTimeFormat("en",{timeZone:cfg.tz}); } catch { return invalid("config.tz: invalid IANA timezone"); } }
		}
		if (spec.kind === "poll") {
			if (typeof cfg.url !== "string" || !cfg.url.trim()) return invalid("config.url is required");
			if (!obj(cfg.schedule) || typeof cfg.schedule.expr !== "string" || !cfg.schedule.expr.trim()) return invalid("config.schedule.expr is required");
		}
		if (!Array.isArray(spec.targets || [])) return invalid("spec.targets must be an array");
		for (const target of spec.targets || []) {
			if (!target || typeof target.capability !== "string" || !target.capability) return invalid("targets[].capability required");
			if (target.params != null && !obj(target.params)) return invalid("targets[].params must be an object");
			const err = templateError(target.params || {}); if (err) return invalid(err);
		}
		return null;
	}

	function rejectReadOnlySourceConfig(config) {
		if (!config || typeof config !== "object" || Array.isArray(config)) return null;
		for (const key of ["hookUrl", "secretSet"]) {
			if (Object.prototype.hasOwnProperty.call(config, key)) {
				return badRequest("unknown_field", "spec.config." + key + " is a read-only projection; remove it before writing");
			}
		}
		return null;
	}

	// Read-only config projections never become stored credentials/default webhook payload.
	function sourceWriteConfig(config, kind) {
		const cfg = clone(config || {});
		delete cfg.hookUrl; delete cfg.secretSet;
		if (kind === "webhook") delete cfg.payload;
		else { delete cfg.token; delete cfg.secret; delete cfg.sample; }
		return cfg;
	}
	function sourcePayload(row, body) {
		return Object.assign({}, row.kind === "webhook" ? {} : row.config.payload || {}, body.payload || {});
	}
	function previewSource(row, payload) {
		const plan = planDispatch(row, payload);
		return {
			targets: (row.targets || []).map(t => {
				const cap = resolveCapRef(t.capability, row.ns);
				const single = planDispatch(Object.assign({},row,{targets:[t]}), payload);
				const ready = single.tasks[0]; const prune = single.pruned[0];
				return Object.assign({capability:t.capability,params:ready ? ready.params : {},state:!cap ? "missing" : ready ? "ready" : "pruned"},
					cap ? {version:cap.version} : {}, prune ? {reason:prune.reason,detail:prune.detail} : {});
			}),
			pruned: plan.pruned.map(p=>Object.assign(p.to ? {capability:p.to} : {},{reason:p.reason,detail:p.detail}))
		};
	}

	on("GET", SRC, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		return json(
			listOf(
				"SourceList",
				state.sources.filter((s) => s.ns === ns).map(sourceResource),
			),
		);
	});

	// 创建源：JSON POST 与 POST …/yaml 共用这一个实现（YAML 只多一层「文档 → 写信封」）。
	const createSource = (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const body = ctx.body;
		const derr = validateWriteBody(body, "Source", ns);
		if (derr) return derr;
		const name = String((body.metadata && body.metadata.name) || "").trim();
		if (!NAME_RE.test(name)) {
			return badRequest("BadRequest", "metadata.name 只允许小写字母/数字/._-，且以字母或数字开头");
		}
		const spec = clone(body.spec || {});
		const ro = rejectReadOnlySourceConfig(spec.config);
		if (ro) return ro;
		const verr = validateSourceSpec(spec);
		if (verr) return statusErr(400, verr.reason, verr.message);
		if (findSource(ns, name)) {
			return statusErr(409, "source_name_used", "源 " + name + " 已存在");
		}
		const cfg = sourceWriteConfig(spec.config, spec.kind);
		// webhook：没给 token 就服务端生成（GET 只回 hookUrl，不回 token 本身）
		if (spec.kind === "webhook" && !cfg.token) cfg.token = "src_mock_" + name + (ns === "default" ? "" : "_" + ns);
		const row = {
			ns: ns,
			name: name,
			displayName: (body.metadata && body.metadata.displayName) || "",
			kind: spec.kind,
			enabled: spec.enabled !== false,
			config: cfg,
			targets: clone(spec.targets || []),
			rv: nextRV(),
			createdAt: isoNow(),
			lastFiredAt: null,
			nextFireAt: null,
			lastError: null,
			lastPollAt: null,
			consecutiveFailures: 0,
			skippedOverlaps: 0,
			cursor: null,
			installedFrom: null,
			unapplied: false,
			uid: nextUID("src"),
		};
		state.sources.push(row);
		return json(sourceResource(row), 201);
	};

	on("POST", SRC, createSource);

	// 从 YAML 创建源（契约 §1.2/§5.4）：同名仍走 store 语义 —— 409 source_name_used
	// （不做 upsert，schema.sql 的 UNIQUE(namespace_id,name) 是硬约束）。
	on("POST", /^\/v1\/namespaces\/([^/]+)\/sources\/yaml$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const parsed = yamlWriteBody(ctx, "Source");
		if (parsed.err) return parsed.err;
		return createSource({ m: ctx.m, query: ctx.query, body: parsed.doc, path: ctx.path });
	});

	on("GET", SRC_ONE, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findSource(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("源 ");
		return json(sourceResource(row));
	});

	// 原始 YAML：`{yaml}` 文档（不是信封）。默认读面剥正文，这里回**完整定义**。
	on("GET", /^\/v1\/namespaces\/([^/]+)\/sources\/([^/]+)\/yaml$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findSource(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("源 ");
		return json({ yaml: sourceYaml(row) });
	});

	on("PATCH", SRC_ONE, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findSource(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("源 ");
		const body = ctx.body;
		const derr = validateWriteBody(body, "Source", ns);
		if (derr) return derr;
		const cas = checkCas(body, row);
		if (cas) return cas;
		if (body.metadata && body.metadata.name && body.metadata.name !== row.name) {
			return badRequest("name_immutable", "metadata.name 不可变");
		}
		const spec = clone(body.spec || {});
		const ro = rejectReadOnlySourceConfig(spec.config);
		if (ro) return ro;
		if (spec.kind && spec.kind !== row.kind) {
			return statusErr(400, "source_kind_immutable", "spec.kind 不可变（换 kind 请删了重建）");
		}
		const merged = {
			kind: row.kind,
			enabled: spec.enabled === undefined ? row.enabled : spec.enabled !== false,
			config: Object.assign({}, row.config, sourceWriteConfig(spec.config, row.kind)),
			targets: spec.targets === undefined ? row.targets : spec.targets,
		};
		const verr = validateSourceSpec(merged);
		if (verr) return statusErr(400, verr.reason, verr.message);
		// 写请求省略 token / secret = **保留已有**（前端用空串表示"没改"）
		const cfg = merged.config;
		if (!cfg.token) cfg.token = row.config.token;
		if (!cfg.secret) cfg.secret = row.config.secret;
		if (merged.kind === "webhook" && !cfg.token) cfg.token = "src_mock_" + row.name;
		row.enabled = merged.enabled;
		row.config = cfg;
		row.targets = clone(merged.targets || []);
		if (body.metadata && "displayName" in body.metadata) {
			row.displayName = body.metadata.displayName || "";
		}
		row.rv = nextRV();
		return json(sourceResource(row));
	});

	on("DELETE", SRC_ONE, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findSource(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("源 ");
		const cas = checkCasQuery(ctx.query, row);
		if (cas) return cas;
		state.sources.splice(state.sources.indexOf(row), 1);
		// 204 无体（resource_source.go·remove）：删除没有回执对象。
		return noContent();
	});

	// 事件入库 + 派发：fire 与 ingress 共用（去重、剪枝留痕、建任务）。
	let taskSeq = 12;
	function nextTaskName() {
		for (const t of state.tasks) {
			const m = /^tsk_mock_(\d+)$/.exec(t && t.name);
			if (m && Number(m[1]) > taskSeq) taskSeq = Number(m[1]);
		}
		return "tsk_mock_" + ++taskSeq;
	}
	function recordEvent(ev) {
		state.events.push(ev);
		return ev;
	}
	// 派发计划落地：建 pending 任务 + 剪枝事件（剪枝**永远留痕**）。
	function applyPlan(row, ev, plan, payload) {
		const created = [];
		for (const p of plan.tasks) {
			const tk = {
				ns: row.ns,
				name: nextTaskName(),
				traceUID: ev.traceUID,
				sequence: created.length + 2,
				sourceRef: row.name,
				parentRef: null,
				parentTaskId: null,
				capability: p.capability,
				capabilityVersion: p.version,
				params: clone(p.params),
				phase: "pending",
				attempt: 0,
				maxAttempts: 3,
				waitingReason: "waiting_for_slot",
				nextAttemptAt: iso(now() + 5),
				createdAt: isoNow(),
				envDiagnostics: [],
				result: { summary: null, artifacts: [], error: null },
				attempts: [],
			};
			state.tasks.push(tk);
			created.push({ name: tk.name, capability: tk.capability, version: tk.capabilityVersion });
		}
		if (plan.pruned.length) {
			const pruneEv = {
				ns: row.ns,
				name: "evt_mock_" + (state.events.length + 1) + "_prune",
				reason: "Pruned",
				involvedObject: { kind: "Source", name: row.name, uid: "src_mock_" + row.name },
				traceUID: ev.traceUID,
				eventType: ev.eventType,
				deliveryId: null,
				payload: clone(payload || {}),
				signature: null,
				prunedCount: plan.pruned.length,
				deliveredAt: isoNow(),
				createdAt: isoNow(),
			};
			recordEvent(pruneEv);
			for (const p of plan.pruned) {
				state.prunes.push({
					ns: row.ns,
					traceUID: ev.traceUID,
					task: created.length ? created[0].name : null,
					event: pruneEv.name,
					to: p.to || null,
					reason: p.reason,
					detail: p.detail,
				});
			}
		}
		return created;
	}

	// 一次投递的公共路径（fire / ingress 共用）：入库 → 去重 → 派发 → 回执。
	function deliver(row, opts) {
		const o = opts || {};
		const payload = clone(o.payload || {});
		const deliveryId = o.deliveryId || null;
		// (namespace, source, deliveryId) 去重30天；接受不是任务成功。
		if (deliveryId) {
			const dup = state.events.find(
				(e) => e.ns === row.ns && e.involvedObject.name === row.name && e.deliveryId === deliveryId && e.reason === "Ingested" && Date.parse(e.createdAt) >= Date.now() - 2592000000,
			);
			if (dup) return Object.assign({}, clone(dup.receipt || {eventId:dup.name,traceId:dup.traceUID,tasks:[],pruned:[]}), {duplicate:true});
		}
		const ev = {
			ns: row.ns,
			name: "evt_mock_" + (state.events.length + 1),
			reason: "Ingested",
			involvedObject: { kind: "Source", name: row.name, uid: "src_mock_" + row.name },
			traceUID: "trace_mock_run" + (state.events.length + 1),
			eventType: o.eventType || row.name,
			origin: o.origin || "source",
			deliveryId: deliveryId,
			payload: payload,
			signature: o.signature || null,
			prunedCount: 0,
			deliveredAt: isoNow(),
			createdAt: isoNow(),
		};
		recordEvent(ev);
		const plan = planDispatch(row, payload);
		const created = applyPlan(row, ev, plan, payload);
		ev.prunedCount = plan.pruned.length;
		row.lastFiredAt = isoNow();
		const receipt = {
			eventId: ev.name, traceId: ev.traceUID, duplicate: false,
			tasks: created.map(c=>({taskId:c.name,capability:c.capability,version:c.version})),
			pruned: plan.pruned.map(p=>Object.assign(p.to ? {capability:p.to} : {}, {reason:p.reason,detail:p.detail}))
		};
		ev.receipt = clone(receipt);
		return receipt;
	}

	// 手动触发：真的往 state 里加事件 + 任务，页面上能看到链长出来。
	on("POST", /^\/v1\/namespaces\/([^/]+)\/sources\/([^/]+)\/fire$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findSource(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("源 ");
		if (!row.enabled) {
			return badRequest("BadRequest", "源 " + row.name + " 已停用，不能触发");
		}
		const body = ctx.body || {};
		// cron / manual：config.payload 打底，本次输入一层覆盖（深合并不做）
		const base = row.kind === "webhook" ? {} : clone(row.config.payload || {});
		const out = deliver(row, {
			payload: Object.assign(base, body.payload || {}),
			eventType: row.name,
		});
		return json(out);
	});

	on("POST", /^\/v1\/namespaces\/([^/]+)\/sources\/([^/]+)\/poll$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findSource(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("源 ");
		if (row.kind !== "poll") return statusErr(409, "not_poll_source", "only kind=poll sources can be polled on demand");
		if (!row.enabled) return statusErr(409, "source_disabled", "source is disabled");
		const started = Date.now();
		const receipt = deliver(row, { payload: clone(row.config.sample || {}) });
		row.lastPollAt = isoNow();
		row.cursor = 'W/"mock-poll-round-' + (state.events.length + 1) + '"';
		row.consecutiveFailures = 0;
		row.lastError = null;
		return json({
			items: receipt.duplicate ? 0 : 1,
			created: receipt.tasks.length,
			duplicates: receipt.duplicate ? 1 : 0,
			durationMs: Date.now() - started,
			cursorAdvanced: receipt.duplicate !== true,
		});
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/sources\/([^/]+)\/audit$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findSource(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("源 ");
		const raw = ctx.query.get("limit");
		if (raw != null && raw !== "") {
			const n = Number(raw);
			if (!Number.isInteger(n) || n < 1 || n > 200) return badRequest("BadRequest", "limit 必须是 1..200 的整数");
		}
		const limit = Math.min(Number(raw) || 50, 200);
		const items = [
			{
				id: "sraudit_mock_1",
				action: "source.polled_manually",
				actor: ME.username,
				at: isoNow(),
				detail: { ok: true, items: 3, created: 1, duplicates: 0 },
			},
		];
		return json({ items: items.slice(0, limit) });
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/secrets\/([^/]+)\/audit$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const raw = ctx.query.get("limit");
		if (raw != null && raw !== "") {
			const n = Number(raw);
			if (!Number.isInteger(n) || n < 1 || n > 200) return badRequest("BadRequest", "limit 必须是 1..200 的整数");
		}
		const limit = Math.min(Number(raw) || 50, 200);
		const items = [{ id: "secrait_mock_1", action: "rotated", actor: ME.username, at: isoNow() }];
		return json({ items: items.slice(0, limit) });
	});

	// 试运行：算出「会派发什么、会剪什么」，**不落库**（草稿也能先验一遍）。
	on("POST", /^\/v1\/namespaces\/([^/]+)\/sources\/dry-run$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const body = ctx.body || {};
		const draft = body.source;
		if (!draft || typeof draft !== "object") {
			return badRequest("BadRequest", "body.source 必填（草稿源）");
		}
		const derr = validateWriteBody(draft, "Source", ns);
		if (derr) return derr;
		const spec = draft.spec || {};
		if (!Array.isArray(spec.targets)) {
			return badRequest("BadRequest", "source.spec.targets 必须是数组");
		}
		const draftConfig = clone(spec.config || {});
		delete draftConfig.hookUrl;
		delete draftConfig.secretSet;
		const verr = validateSourceSpec(Object.assign({}, spec, { config: draftConfig }));
		if (verr) return statusErr(400, verr.reason, verr.message);
		const row = {
			ns: ns,
			name: (draft.metadata && draft.metadata.name) || "draft",
			kind: spec.kind,
			enabled: spec.enabled !== false,
			config: draftConfig,
			targets: clone(spec.targets || []),
		};
		return json(previewSource(row, sourcePayload(row, body)));
	});

	on("POST", /^\/v1\/namespaces\/([^/]+)\/sources\/([^/]+)\/dry-run$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findSource(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("源 ");
		const body = ctx.body || {};
		return json(previewSource(row, sourcePayload(row, body)));
	});

	// 外部投递入口（webhook 免登录；token 定位 ns）。停用的源一律 404 ——
	// 不区分"token 不存在"与"源已停用"，免得用状态码差异探测 token。
	on("POST", /^\/v1\/hooks\/([^/]+)$/, async (ctx) => {
		const token = decodeURIComponent(ctx.m[1]);
		const row = state.sources.find(
			(s) => s.kind === "webhook" && s.config && s.config.token === token,
		);
		if (!row || !row.enabled) return notFound("源 ");
		if (row.config.secret) {
			const headers = ctx.headers || {};
			const signature = typeof headers.get === "function" ? headers.get("X-Anotify-Signature") : Object.entries(headers).find(([k])=>k.toLowerCase()==="x-anotify-signature")?.[1];
			if (!/^sha256=[0-9a-f]{64}$/.test(signature || "") || !window.crypto?.subtle) return statusErr(401,"Unauthorized","Invalid HMAC signature");
			const key = await window.crypto.subtle.importKey("raw",new TextEncoder().encode(row.config.secret),{name:"HMAC",hash:"SHA-256"},false,["sign"]);
			const signed = await window.crypto.subtle.sign("HMAC",key,new TextEncoder().encode(ctx.rawBody || ""));
			const expected = "sha256=" + [...new Uint8Array(signed)].map(x=>x.toString(16).padStart(2,"0")).join("");
			if (signature !== expected) return statusErr(401,"Unauthorized","Invalid HMAC signature");
		}
		if (ctx.rawBody && ctx.body === null) return badRequest("BadRequest","Invalid JSON");
		const body = ctx.body || {};
		const out = deliver(row, {
			payload: body.payload && typeof body.payload === "object" ? body.payload : {},
			eventType: body.type || row.name,
			deliveryId: body.id || null,
			signature: row.config.secret
				? { algorithm: "hmac-sha256", verified: true }
				: null,
		});
		return json(out);
	});

	const continuations = new Map();
	let continuationId = 0;
	function pageFacts(list, query, binding, maxLimit = 100) {
		const raw = query.get("limit");
		const limit = raw == null ? 50 : Number(raw);
		if (!Number.isInteger(limit) || limit < 1 || limit > maxLimit) {
			return { err: badRequest("invalid_limit", "limit must be 1.." + maxLimit) };
		}
		let offset = 0;
		const token = query.get("continue");
		if (token) {
			const cursor = continuations.get(token);
			if (!cursor || cursor.binding !== binding) {
				// 与真服务同文（api_cas.go·decodeCursor）：cursor 绑 ns+筛选条件，
				// “它就是不属于这次查询” —— 不静默回第一页。
				return { err: badRequest("BadRequest", "continue token does not belong to this query") };
			}
			offset = cursor.offset;
		}
		const items = list.slice(offset, offset + limit);
		let next = "";
		if (offset + limit < list.length) {
			next = "page_" + (++continuationId).toString(36) + "_" + mockDigest(binding).slice(-12);
			continuations.set(next, { binding, offset: offset + limit });
		}
		return { items, metadata: { continue: next } };
	}

	// ===== 任务（ns 私有，只读 + 动作）=====
	const TASKS = /^\/v1\/namespaces\/([^/]+)\/tasks$/;
	const TASK_ONE = /^\/v1\/namespaces\/([^/]+)\/tasks\/([^/]+)$/;

	function taskTimeMs(raw, allowRelative) {
		const text = String(raw == null ? "" : raw).trim();
		if (!text) return null;
		if (/^\d+$/.test(text)) {
			let n = Number(text);
			if (n > 1e12) n = Math.floor(n / 1000);
			return n > 0 ? n * 1000 : NaN;
		}
		if (allowRelative) {
			const rel = /^(\d+)([smhd])$/.exec(text.toLowerCase());
			if (rel) {
				const mult = { s: 1000, m: 60000, h: 3600000, d: 86400000 }[rel[2]];
				const n = Number(rel[1]);
				return n > 0 ? Date.now() - n * mult : NaN;
			}
		}
		const parsed = Date.parse(text);
		return Number.isFinite(parsed) ? parsed : NaN;
	}

	on("GET", TASKS, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		let list = state.tasks.filter((t) => t.ns === ns);
		const trace = ctx.query.get("traceId") || ctx.query.get("traceUID");
		if (trace) list = list.filter((t) => t.traceUID === trace);
		const phase = ctx.query.get("status") || ctx.query.get("phase");
		if (phase) list = list.filter((t) => t.phase === phase);
		const cap = ctx.query.get("capability");
		if (cap) list = list.filter((t) => t.capability === cap);
		const nodeID = ctx.query.get("nodeId");
		if (nodeID) list = list.filter((t) => (t.nodeId || mockNodeUID(t.nodeName)) === nodeID);
		const node = ctx.query.get("nodeName");
		if (node) list = list.filter((t) => t.nodeName === node);
		const rawSince = ctx.query.get("since");
		const rawUntil = ctx.query.get("until");
		const sinceMs = taskTimeMs(rawSince, true);
		if (rawSince != null && rawSince !== "" && !Number.isFinite(sinceMs)) {
			return badRequest("value_invalid", "since must be Unix seconds or RFC3339, got " + rawSince);
		}
		const untilMs = taskTimeMs(rawUntil, false);
		if (rawUntil != null && rawUntil !== "" && !Number.isFinite(untilMs)) {
			return badRequest("value_invalid", "until must be Unix seconds or RFC3339, got " + rawUntil);
		}
		if (Number.isFinite(sinceMs) && Number.isFinite(untilMs) && untilMs < sinceMs) {
			return badRequest("value_invalid", "until must not be earlier than since");
		}
		if (Number.isFinite(sinceMs)) list = list.filter((t) => Date.parse(t.createdAt || "") >= sinceMs);
		if (Number.isFinite(untilMs)) list = list.filter((t) => Date.parse(t.createdAt || "") <= untilMs);
		list = list
			.slice()
			.sort((a, b) => String(b.createdAt).localeCompare(String(a.createdAt)) || String(b.name || "").localeCompare(String(a.name || "")));
		const binding = JSON.stringify(["tasks", ns, trace || "", phase || "", cap || "", nodeID || "", node || "",
			rawSince || "", rawUntil || ""]);
		const paged = pageFacts(list, ctx.query, binding, 500);
		if (paged.err) return paged.err;
		const out = listOf("TaskList", paged.items.map(taskResource));
		if (paged.metadata && paged.metadata.continue) out.metadata.continue = paged.metadata.continue;
		return json(out);
	});

	// Task 只读：不能 POST / DELETE（只由派发器 / ingress 产生）。
	on("POST", TASKS, () => statusErr(405, "BadRequest", "Task 只读：只能由派发器/投递入口产生"));

	on("GET", TASK_ONE, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findTask(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("任务 ");
		return json(taskResource(row));
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/tasks\/([^/]+)\/outcome$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findTask(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("任务 ");
		const table = state.taskOutcomes && typeof state.taskOutcomes === "object" ? state.taskOutcomes : null;
		const key = ns + "/" + row.name;
		if (table && Object.hasOwn(table, key)) return json(clone(table[key]));
		return json({
			kind: "unknown",
			summary: { code: "unknown" },
			taskId: row.name,
			namespace: ns,
			traceUID: row.traceUID || "",
			phase: String(row.phase || ""),
			rawOutcome: "",
			reasonCode: "",
			findings: "",
			error: "",
			resultSummary: row.result && row.result.summary ? String(row.result.summary) : "",
			links: [],
			artifacts: [],
			attention: [],
			roots: [],
			rootCount: 1,
			counts: { total: 1, succeeded: 0, failed: 0, running: 0, pending: 0, stopped: 0 },
			eventsCount: 0,
			prunedCount: 0,
			prunedItems: [],
			prunedReasons: [],
			needsHuman: false,
			unknown: true,
		});
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/tasks\/([^/]+)\/logs$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findTask(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("任务 ");
		const rawAttempt = ctx.query.get("attempt");
		if (rawAttempt != null && (!Number.isInteger(Number(rawAttempt)) || Number(rawAttempt) < 0)) {
			return badRequest("BadRequest", "attempt must be >= 0");
		}
		const requestedAttempt = rawAttempt == null ? 0 : Number(rawAttempt);
		const previous = ctx.query.get("previous") === "true";
		if (previous && requestedAttempt > 0) return badRequest("BadRequest", "attempt and previous are mutually exclusive");
		const history = (row.attempts || []).filter(a => a.attempt < row.attempt).sort((a, b) => b.attempt - a.attempt);
		const archives = state.taskLogs.filter(l => l.task === row.name).sort((a, b) => b.attempt - a.attempt);
		const attempt = requestedAttempt > 0 ? requestedAttempt : (previous ? (history[0]?.attempt || 0) : (archives[0]?.attempt || row.attempt));
		if (previous && !attempt) return json({ taskId: row.name, attempt: 0, lines: [], truncated: false });
		const log = archives.find(l => l.attempt === attempt);
		if (log && log.unavailable) return statusErr(503, log.unavailable, "Node archive is unavailable");
		if (!log) return statusErr(410, "logs_expired", "Task log archive is unavailable or expired");
		let lines = log ? clone(log.lines || []) : [];
		const since = ctx.query.get("sinceSeconds");
		if (since != null) {
			if (!Number.isFinite(Number(since)) || Number(since) < 0) return badRequest("invalid_since_seconds", "sinceSeconds must be nonnegative");
			lines = lines.filter(l => Date.parse(l.at) >= Date.now() - Number(since) * 1000);
		}
		const tail = ctx.query.get("tailLines");
		let truncated = !!(log && log.truncated);
		if (tail != null) {
			if (!Number.isInteger(Number(tail)) || Number(tail) < 0) return badRequest("invalid_tail_lines", "tailLines must be nonnegative");
			truncated = truncated || lines.length > Number(tail);
			lines = Number(tail) === 0 ? [] : lines.slice(-Number(tail));
		}
		return json({ taskId: row.name, attempt, lines, truncated });
	});

	// #810：日志实时流（SSE）。mock 只把当前档案切一段再补 end，预览里能走完整个路径。
	on("GET", /^\/v1\/namespaces\/([^/]+)\/tasks\/([^/]+)\/logs\/stream$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findTask(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("任务 ");
		const archives = state.taskLogs.filter(l => l.task === row.name).sort((a, b) => b.attempt - a.attempt);
		const wantAttempt = Number(ctx.query.get("attempt") || 0);
		const attempt = wantAttempt > 0 ? wantAttempt : (archives[0]?.attempt || row.attempt || 0);
		const after = Number(ctx.query.get("afterSequence") || 0);
		const log = archives.find(l => l.attempt === attempt);
		const lines = log ? clone(log.lines || []).filter(l => Number(l.sequence) > after) : [];
		const frames = [];
		if (lines.length) {
			frames.push("event: logs\ndata: " + JSON.stringify({ taskId: row.name, attempt: attempt, lines: lines, truncated: !!(log && log.truncated) }) + "\n\n");
		}
		frames.push("event: end\ndata: " + JSON.stringify({ taskId: row.name, attempt: attempt, phase: row.phase }) + "\n\n");
		const text = frames.join("");
		const headers = { "Content-Type": "text/event-stream; charset=utf-8", "Cache-Control": "no-store" };
		if (typeof Response === "function") return new Response(text, { status: 200, headers: headers });
		return { ok: true, status: 200, headers: { get: k => headers[k] || null }, text: async () => text };
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/tasks\/([^/]+)\/emissions$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findTask(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("任务 ");
		const unique = new Map();
		state.emissions.filter(e => e.ns === ns && e.task === row.name)
			.sort((a, b) => String(b.at).localeCompare(String(a.at)))
			.forEach(e => { if (!unique.has(e.eventId)) unique.set(e.eventId, e); });
		const paged = pageFacts([...unique.values()], ctx.query, JSON.stringify(["emissions", ns, row.name]));
		if (paged.err) return paged.err;
		return json({ metadata: paged.metadata, items: paged.items.map(e => {
			const fact = { eventId: e.eventId, to: e.to, version: e.version, taskId: e.taskId, pruned: clone(e.pruned) };
			if (e.id != null) fact.id = e.id;
			return fact;
		}) });
	});

	// A1: task manifest authorization comes before looking up managed bytes.
	on("GET", /^\/v1\/namespaces\/([^/]+)\/tasks\/([^/]+)\/artifacts\/([a-f0-9]{64})$/, ctx => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findTask(ns, decodeURIComponent(ctx.m[2]));
		const hash = ctx.m[3];
		const artifact = row?.result?.artifacts?.find(a => a.sha256 === hash);
		if (!artifact) return notFound("artifact reference ");
		const bytes = state.taskArtifacts.find(a => a.ns === ns && a.task === row.name && a.sha256 === hash);
		if (!bytes || bytes.expired) return statusErr(410, "artifact_expired", "Managed artifact expired; task manifest retained");
		const basename = artifact.path.split("/").pop().replace(/[\r\n]/g, "");
		const headers = { "Content-Type": "application/octet-stream", "Content-Disposition": 'attachment; filename="' + basename + '"' };
		if (typeof Response === "function") return new Response(bytes.content, { status: 200, headers });
		return { ok: true, status: 200, headers: { get: key => headers[key] || null }, text: async () => bytes.content };
	});

	// 取消 / 放弃：pending 直接终态，running 只记停止意图；终态任务不能再动（409 Conflict）。
	const TASK_ACTIONS = {
		cancel: { phase: "cancelled", reason: "cancelled_by_user", message: "用户取消" },
		abandon: { phase: "abandoned", reason: "abandoned_by_user", message: "用户放弃" },
	};
	const TERMINAL = ["succeeded", "failed", "cancelled", "abandoned"];
	function takeTaskActionFailure(ns, id, action) {
		const failures = state.taskActionFailures && typeof state.taskActionFailures === "object" ? state.taskActionFailures : {};
		const candidates = [ns + "/" + id + "/" + action, id + "/" + action];
		let key = "";
		let fail = null;
		for (const candidate of candidates) {
			if (!failures[candidate]) continue;
			key = candidate;
			fail = failures[candidate];
			break;
		}
		if (!fail) return null;
		const left = fail.times == null ? 1 : Number(fail.times);
		if (!Number.isFinite(left) || left <= 1) delete failures[key];
		else fail.times = left - 1;
		return statusErr(Number(fail.status) || 500, fail.reason || "InternalError", fail.message || "mock 任务动作失败");
	}
	for (const action of Object.keys(TASK_ACTIONS)) {
		on(
			"POST",
			new RegExp("^/v1/namespaces/([^/]+)/tasks/([^/]+)/" + action + "$"),
			(ctx) => {
				const ns = decodeURIComponent(ctx.m[1]);
				const miss = nsMissing(ns);
				if (miss) return miss;
				const row = findTask(ns, decodeURIComponent(ctx.m[2]));
				if (!row) return notFound("任务 ");
				const failure = takeTaskActionFailure(ns, row.name, action);
				if (failure) return failure;
				if (TERMINAL.indexOf(row.phase) >= 0) {
					return statusErr(409, "Conflict", "任务已到终态（" + row.phase + "），不能再" + action);
				}
				const spec = TASK_ACTIONS[action];
				if (row.phase === "running") {
					if (!row.cancelRequestedAt) {
						row.cancelReason = spec.reason;
						row.cancelRequestedAt = isoNow();
						row.stopIntent = action;
					}
					return json(taskResource(row));
				}
				row.cancelReason = spec.reason;
				row.cancelRequestedAt = isoNow();
				row.stopIntent = action;
				row.phase = spec.phase;
				row.waitingReason = null;
				row.nextAttemptAt = null;
				row.finishedAt = isoNow();
				row.result = {
					summary: spec.message,
					artifacts: [],
					error: { reason: spec.reason, message: spec.message },
				};
				return json(taskResource(row));
			},
		);
	}

	on("POST", /^\/v1\/namespaces\/([^/]+)\/tasks\/([^/]+)\/rerun$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const row = findTask(ns, decodeURIComponent(ctx.m[2]));
		if (!row) return notFound("任务 ");
		const failure = takeTaskActionFailure(ns, row.name, "rerun");
		if (failure) return failure;
		const body = ctx.body || {};
		const params = clone(row.params || {});
		if (body.params != null) {
			if (!configObject(body.params)) {
				return badRequest("BadRequest", "params 必须是对象（在复制的原任务输入之上逐字段覆盖）");
			}
			for (const k of Object.keys(body.params)) params[k] = clone(body.params[k]);
		}
		const version = body.version == null ? 0 : Number(body.version);
		if (!Number.isInteger(version) || version < 0) {
			return badRequest("BadRequest", "version 必须是 ≥0 的整数（0 = live）");
		}
		const cap = findCap(ns, row.capability);
		if (!cap) return notFound("能力 ");
		const target =
			version === 0 ? cap : pbVersions(cap).find((v) => v.version === version) || null;
		if (!target) return notFound("能力版本 ");
		const created = {
			ns: row.ns,
			name: nextTaskName(),
			// #880：重跑沿用原 trace、序号 +1（旧版开新 trace + attemptIndex 兜底成 1，
			// 把本 PR 要消灭的现象当成默认演示演了出来）。
			traceUID: row.traceUID,
			attemptIndex: Math.min(64, attemptIndexOf(row, ns) + 1),
			sequence: 1,
			sourceRef: null,
			parentRef: null,
			parentTaskId: null,
			rerunOf: row.name,
			capability: row.capability,
			capabilityVersion: target.version,
			params: params,
			phase: "pending",
			attempt: 0,
			maxAttempts: 3,
			waitingReason: "waiting_for_slot",
			nextAttemptAt: iso(now() + 5),
			createdAt: isoNow(),
			envDiagnostics: [],
			result: { summary: null, artifacts: [], error: null },
			attempts: [],
		};
		state.tasks.push(created);
		extraTasks.push(created);
		persistExtraTasks();
		return json(taskResource(created));
	});

	// ===== 事件（ns 私有，只读资源 + 投递入口）=====
	function filterEventRows(rows, query, allowTraceAlias) {
		const trace = query.get("traceId") || (allowTraceAlias ? query.get("trace") : "") || "";
		const source = query.get("source") || "";
		let origin = String(query.get("origin") || "").toLowerCase();
		let category = String(query.get("category") || query.get("kind") || "").toLowerCase();
		if (origin === "all") { if (!category) category = "all"; origin = ""; }
		else if (origin === "route") { if (!category) category = "route"; origin = ""; }
		else if (origin === "external" || origin === "delivery") { if (!category) category = "source"; origin = ""; }
		const status = String(query.get("status") || "").toLowerCase();
		const nowSec = Math.floor(Date.now() / 1000);
		let since = 0, until = 0;
		const range = String(query.get("range") || "").toLowerCase();
		if (range && range !== "all") {
			const m = /^(\d+)([hdm])$/.exec(range);
			if (m) since = nowSec - Number(m[1]) * (m[2] === "d" ? 86400 : m[2] === "h" ? 3600 : 60);
		}
		const timePoint = (raw) => {
			if (!raw) return 0;
			if (/^\d+$/.test(raw)) return Number(raw);
			const ms = Date.parse(raw);
			return Number.isFinite(ms) ? Math.floor(ms / 1000) : 0;
		};
		const sRaw = query.get("since") || query.get("from") || "";
		const uRaw = query.get("until") || query.get("to") || "";
		if (sRaw) since = Math.max(since, timePoint(sRaw) || (nowSec - (/^\d+[hdm]$/.test(sRaw) ? Number(sRaw.slice(0, -1)) * (sRaw.endsWith("d") ? 86400 : sRaw.endsWith("h") ? 3600 : 60) : 0)));
		if (uRaw) until = timePoint(uRaw);
		let list = rows.filter((e) => {
			const eSource = (e.involvedObject || {}).name || "";
			const eOrigin = e.origin || "source";
			if (trace && e.traceUID !== trace) return false;
			if (source && eSource !== source) return false;
			if (!category) {
				if (!trace && !source && !origin) {
					if (eSource === "route" || eOrigin === "test") return false;
				}
			} else if (category === "route") {
				if (eSource !== "route") return false;
			} else if (category === "test") {
				if (eOrigin !== "test") return false;
			} else if (category === "source") {
				if (eSource === "route" || eOrigin === "test") return false;
			}
			if (origin === "test" && eOrigin !== "test") return false;
			if (origin === "source" && eOrigin !== "source") return false;
			if (status === "failed") {
				const hasFailed = state.tasks.some((t) => t.ns === e.ns && t.traceUID === e.traceUID && t.phase === "failed");
				if (!hasFailed) return false;
			}
			const at = Math.floor(Date.parse(e.createdAt) / 1000);
			if (since && at < since) return false;
			if (until && at > until) return false;
			return true;
		});
		list.sort((a, b) => String(b.createdAt).localeCompare(String(a.createdAt)) || String(b.name).localeCompare(String(a.name)));
		return list;
	}
	function eventQueryBinding(query, extra) {
		return JSON.stringify(["events", extra, query.get("source") || "", query.get("traceId") || "",
			query.get("origin") || "", query.get("category") || query.get("kind") || "",
			query.get("range") || "", query.get("since") || query.get("from") || "",
			query.get("until") || query.get("to") || "", query.get("status") || ""]);
	}
	on("GET", /^\/v1\/namespaces\/([^/]+)\/events$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const limitRaw = ctx.query.get("limit");
		const limit = limitRaw == null ? 50 : Number(limitRaw);
		if (!Number.isInteger(limit) || limit < 1) return badRequest("BadRequest", "limit must be a positive integer");
		const source = ctx.query.get("source");
		const list = filterEventRows(state.events.filter((e) => e.ns === ns), ctx.query, true).slice(0, Math.min(limit, 500));
		return json(listOf("EventList", list.map(eventResource)));
	});

	// 投递入口：body `{source, type?, id?, payload}`（Bearer key 鉴权，mock 不校验）。
	on("POST", /^\/v1\/namespaces\/([^/]+)\/events$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const body = ctx.body || {};
		const row = findSource(ns, String(body.source || ""));
		if (!row) return notFound("源 ");
		const out = deliver(row, {
			payload: body.payload && typeof body.payload === "object" ? body.payload : {},
			eventType: body.type || row.name,
			deliveryId: body.id || null,
		});
		return json(out);
	});

	on("POST", /^\/v1\/namespaces\/([^/]+)\/events\/([^/]+)\/replay$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const id = decodeURIComponent(ctx.m[2]);
		const ev = state.events.find((e) => e.ns === ns && e.name === id);
		if (!ev) return notFound("事件 ");
		if (ev.reason !== "Ingested") return statusErr(409, "event_not_replayable", "事件 " + id + " 不可重放");
		const sourceName = String((ev.involvedObject && ev.involvedObject.name) || "");
		const row = findSource(ns, sourceName);
		if (!row) return statusErr(409, "source_missing", "源 " + sourceName + " 不存在");
		if (!row.enabled) return statusErr(409, "source_disabled", "源 " + row.name + " 已停用");
		const dryRun = !!(ctx.body && ctx.body.dryRun);
		if (dryRun) {
			const plan = planDispatch(row, ev.payload || {});
			const pruned = plan.pruned.map((p) => Object.assign(p.to ? { capability: p.to } : {}, { reason: p.reason, detail: p.detail }));
			const targets = plan.tasks.map((t) => ({
				capability: t.capability,
				version: t.version,
				params: clone(t.params),
				state: "ready",
			})).concat(plan.pruned.map((p) => Object.assign(
				{ capability: p.to || "", params: {}, state: "pruned" },
				Object.assign({}, p.reason ? { reason: p.reason } : {}, p.detail ? { detail: p.detail } : {}),
			)));
			return json({
				dryRun: true,
				replayedFromEventId: ev.name,
				eventId: "",
				traceId: "",
				tasks: [],
				pruned: clone(pruned),
				targets: clone(targets),
			});
		}
		const receipt = deliver(row, {
			payload: ev.payload || {},
			eventType: ev.eventType,
			origin: ev.origin || "source",
			deliveryId: null,
		});
		const replayEv = state.events.find((e) => e.ns === ns && e.name === receipt.eventId);
		if (replayEv) replayEv.replayedFromEventId = ev.name;
		return json({
			dryRun: false,
			replayedFromEventId: ev.name,
			eventId: receipt.eventId,
			traceId: receipt.traceId,
			tasks: clone(receipt.tasks),
			pruned: clone(receipt.pruned),
			targets: [],
		});
	});

	// ===== Trace（只读虚拟 kind：`{events,tasks,pruned}`）=====
	on("GET", /^\/v1\/namespaces\/([^/]+)\/traces\/([^/]+)\/outcome$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const uid = decodeURIComponent(ctx.m[2]);
		const doc = traceDoc(uid, ns);
		if (!doc) return notFound("trace ");
		return json(clone(traceOutcome(uid, ns, doc)));
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/traces\/([^/]+)$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const doc = traceDoc(decodeURIComponent(ctx.m[2]), ns);
		if (!doc) return notFound("trace ");
		return json(doc);
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/traces\/([^/]+)\/outcome$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		const uid = decodeURIComponent(ctx.m[2]);
		const doc = traceDoc(uid, ns);
		if (!doc) return notFound("trace ");
		const table = state.traceOutcomes && typeof state.traceOutcomes === "object" ? state.traceOutcomes : null;
		const key = ns + "/" + uid;
		if (table && Object.hasOwn(table, key)) return json(clone(table[key]));
		return json({
			kind: "unknown",
			summary: { code: "unknown" },
			traceUID: uid,
			namespace: ns,
			taskId: "",
			primaryTaskId: "",
			rawOutcome: "",
			reasonCode: "",
			phase: "",
			findings: "",
			error: "",
			resultSummary: "",
			links: [],
			artifacts: [],
			attention: [],
			roots: [],
			rootCount: doc.tasks.length,
			counts: { total: doc.tasks.length, succeeded: 0, failed: 0, running: 0, pending: 0, stopped: 0 },
			eventsCount: doc.events.length,
			prunedCount: doc.pruned.length,
			prunedItems: [],
			prunedReasons: [],
			needsHuman: false,
			unknown: true,
		});
	});

	// ===== edges / deployments（只读投影）=====
	on("GET", /^\/v1\/namespaces\/([^/]+)\/edges$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		// 契约（resource.yaml · listEdges / EdgeList）：只读投影是 `{items}` 文档，
		// **没有** apiVersion/kind。以前这里发 EdgeList 信封，让页面误以为可以走
		// apiList，真实服务一接就把「不是 *List 信封」变成整页错误。
		return json({ items: edgeItems(ns) });
	});

	on("GET", /^\/v1\/namespaces\/([^/]+)\/deployments$/, (ctx) => {
		const ns = decodeURIComponent(ctx.m[1]);
		const miss = nsMissing(ns);
		if (miss) return miss;
		// 契约（resource.yaml · DeploymentList）：裸 `{deployments:[…]}`，**不套信封**。
		// 与 edges 同理：套信封会让页面对照 mock 写 apiList，真实服务一接就整块报
		// malformed_list。可选 ?nodeId / ?capabilityId 也照服务端过滤（部署行的身份是 id）。
		let rows = deploymentItems(ns);
		const nodeID = ctx.query.get("nodeId") || "";
		const capabilityID = ctx.query.get("capabilityId") || "";
		if (nodeID) rows = rows.filter((d) => d.nodeId === nodeID);
		if (capabilityID) rows = rows.filter((d) => d.capabilityId === capabilityID);
		return json({ deployments: rows });
	});

	// ===== 统计 / 事件流读模型（保留形状；namespace 必填）=====
	on("GET", /^\/v1\/stats$/, (ctx) => {
		const want = requireNamespace(ctx.query);
		if (want.err) return want.err;
		return json(statsDoc(want.ns));
	});

	on("GET", /^\/v1\/orphans$/, (ctx) => {
		const want = requireNamespace(ctx.query);
		if (want.err) return want.err;
		const olderThan = Number.parseInt(ctx.query.get("olderThan") || "", 10) || 3600;
		const limit = Number.parseInt(ctx.query.get("limit") || "", 10) || 200;
		const nowMs = Date.now();
		const rows = state.tasks
			.filter((row) => (want.ns === "*" || row.ns === want.ns) && row.phase === "pending")
			.map((row) => {
				const created = Date.parse(row.createdAt) || nowMs;
				return {
					id: row.name,
					namespaceId: "ns_mock_" + row.ns,
					traceId: row.traceUID || "",
					capabilityId: "cap_mock_" + String(row.capability || ""),
					capability: row.capability || "",
					version: row.capabilityVersion || 0,
					phase: row.phase,
					attempt: row.attempt || 0,
					maxAttempts: row.maxAttempts || 3,
					nodeId: null,
					nodeName: "anode-1",
					waitingReason: row.waitingReason || null,
					idleSec: Math.max(0, Math.round((nowMs - created) / 1000)),
					reason: "no_online_node",
					nodeReason: "NodeOffline",
				};
			})
			.filter((row) => row.idleSec >= olderThan)
			.slice(0, limit);
		return json({
			orphans: rows,
			count: rows.length,
			olderThan: olderThan,
			namespace: want.ns,
			allScopes: want.ns === "*",
			hint: "孤儿任务不会被自动清理：确认后用 POST /v1/namespaces/{ns}/tasks/{id}/abandon 显式处置",
		});
	});

	on("GET", /^\/v1\/console\/events$/, (ctx) => {
		const want = requireNamespace(ctx.query);
		if (want.err) return want.err;
		const trace = ctx.query.get("traceId") || "";
		const source = ctx.query.get("source") || "";
		/* `namespace=*` = 全部命名空间（服务端原生支持）：不再要求一个具体 ns，
		 * 事件行仍各自带自己的 metadata.namespace（首页的全部模式靠它画徽标）。 */
		const list = filterEventRows(state.events.filter(e => want.ns === "*" || e.ns === want.ns), ctx.query, false);
		const page = pageFacts(list, ctx.query, eventQueryBinding(ctx.query, want.ns));
		if (page.err) return page.err;
		/* 按 trace 查时观察行就在同一份响应里 → 投递行不再借「代表」（与服务端同一判据）。 */
		const rows = page.items.map((e) => eventResource(e, { ownPruneOnly: Boolean(trace) }));
		return json(Object.assign(listOf("EventList", rows), { metadata: page.metadata }));
	});

	// 能力模板（cluster 读模型，公共模板不承载 ns 私有数据）
	on("GET", /^\/v1\/capability-templates$/, () => json({ templates: mockTemplates() }));

	// ===== API Keys（保留域）=====
	on("GET", /^\/v1\/keys$/, (ctx) => {
		const page = pageFacts(state.keys, ctx.query, JSON.stringify(["keys"]));
		if (page.err) return page.err;
		return json({ keys: clone(page.items), count: page.items.length, continue: page.metadata.continue });
	});

	on("POST", /^\/v1\/keys$/, (ctx) => {
		const b = ctx.body || {};
		const k = {
			id: "key_mock_" + (state.keys.length + 1),
			orgId: ORG,
			name: b.name || "未命名",
			scopes: b.scopes || ["send"],
			prefix: "ant_mock_" + (state.keys.length + 1),
			createdAt: now(),
			lastUsedAt: null,
			enabled: true,
			revoked: false,
		};
		state.keys.push(k);
		// 与真后端一致：`key` 是**明文字符串**（只返回一次），record 是记录本体。
		const plaintext = k.prefix + "_" + "x".repeat(28);
		return json({ ok: true, key: plaintext, record: clone(k) }, 200);
	});

	on("POST", /^\/v1\/keys\/([^/]+)\/revoke$/, (ctx) => {
		const k = state.keys.find((x) => x.id === ctx.m[1]);
		if (!k) return notFound("key ");
		k.revoked = true;
		k.enabled = false;
		return json({ ok: true });
	});

	on("DELETE", /^\/v1\/keys\/([^/]+)$/, (ctx) => {
		const i = state.keys.findIndex((x) => x.id === ctx.m[1]);
		if (i < 0) return notFound("key ");
		state.keys.splice(i, 1);
		return json({ deleted: ctx.m[1] });
	});

	// ===== 安全 / passkey / 会话（保留域）=====
	on("GET", /^\/v1\/auth\/passkeys$/, () => json({ passkeys: [] }));
	on("GET", /^\/v1\/auth\/password$/, () => json({ hasPassword: !!state.auth.passwordHash, updatedAt: state.auth.passwordUpdatedAt }));
	on("POST", /^\/v1\/auth\/password$/, ctx => {
		if (state.auth.passwordHash && mockDigest(ctx.body?.currentPassword || "") !== state.auth.passwordHash) return badRequest("current_password_invalid", "Current password is incorrect");
		const value = ctx.body?.newPassword;
		if (typeof value !== "string" || value.length < 8 || value.length > 256 || !value.trim()) return badRequest("password_invalid", "New password must be 8–256 characters");
		state.auth.passwordHash = mockDigest(value); state.auth.passwordUpdatedAt = now(); return json({ ok: true });
	});
	on("DELETE", /^\/v1\/auth\/password$/, ctx => {
		if (mockDigest(ctx.body?.currentPassword || "") !== state.auth.passwordHash) return badRequest("current_password_invalid", "Current password is incorrect");
		return statusErr(409, "last_login_method", "Keep at least one login method: add a Passkey before removing the password");
	});

	on("GET", /^\/v1\/auth\/sessions$/, () =>
		json({
			sessions: [
				{
					id: "sess_mock_old",
					deviceName: "Browser · Unknown OS",
					username: ME.username,
					ip: "",
					userAgent: "",
					createdAt: now() - 86400 * 9,
					expiresAt: now() + 86400 * 7,
					lastSeen: now() - 86400 * 2,
					current: false,
				},
				{
					id: "sess_mock_current",
					deviceName: "Chrome · Linux",
					username: ME.username,
					ip: "203.0.113.10",
					userAgent: "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36",
					createdAt: now() - 3600,
					expiresAt: now() + 86400 * 7,
					lastSeen: now() - 60,
					current: true,
				},
			],
		}),
	);
	on("DELETE", /^\/v1\/auth\/sessions$/, () => json({ ok: true }));
	on("DELETE", /^\/v1\/auth\/sessions\/([^/]+)$/, () => json({ ok: true }));
	on("GET", /^\/v1\/auth\/recovery\/status$/, () => json({ unusedCount: 8, hasCodes: true }));
	on("POST", /^\/v1\/auth\/recovery\/regenerate$/, () =>
		json({
			ok: true,
			recoveryCodes: Array.from({ length: 10 }, (_, i) => "MOCK-CODE-" + (i + 1)),
		}),
	);

	// ===== 管理后台（保留域）=====
	on("GET", /^\/v1\/admin\/stats$/, () =>
		json({
			users: 3,
			orgs: 1,
			nodes: state.nodes.length,
			events: state.events.length,
			tasks: state.tasks.length,
			userCount: 3, adminCount: 1, activeUserCount: 3, disabledUsers: 0,
			eventCount: 0, todayEvents: 0,
			keyCount: state.keys.length, succeededTasks: 0, finishedTasks: 0, topUsers: [],
		}),
	);
	on("GET", /^\/v1\/admin\/users$/, () =>
		json({
			users: [
				Object.assign(clone(ME), { role: "admin", lastSeenAt: now() - 60 }),
				{
					id: "usr_mock_b",
					username: "alice",
					displayName: "Alice",
					role: "member",
					createdAt: now() - 86400 * 5,
					lastSeenAt: now() - 3600,
				},
			],
		}),
	);
	on("PATCH", /^\/v1\/admin\/users\/([^/]+)\/role$/, (ctx) => {
		const role = ctx.body && ctx.body.role;
		if (role !== "admin" && role !== "member") return badRequest("role_invalid", "role must be admin or member");
		return json({ id: decodeURIComponent(ctx.m[1]), role: role });
	});
	on("POST", /^\/v1\/admin\/users\/([^/]+)\/(enable|disable)$/, (ctx) =>
		json({ id: decodeURIComponent(ctx.m[1]), disabled: ctx.m[2] === "disable" }),
	);
	on("GET", /^\/v1\/admin\/sessions$/, () =>
		json({
			sessions: [
				{
					id: "sess_mock_current",
					username: ME.username,
					deviceName: "Chrome on Linux",
					createdAt: now() - 3600,
					expiresAt: now() + 86400 * 7,
					lastSeen: now() - 60,
				},
			],
		}),
	);
	/* 「全局事件流」面板的数据源是 events（#80），行形 = AdminEvent（api/auth.yaml）：
	 * id / namespaceId / source / type / traceId / deliveryId / createdAt。
	 * 这里给两条真实形状的行：预览里三列（事件/来源/命名空间）必须有值，
	 * 空列表看不出渲染对不对（#456 就是这么带着一页空白上的）。 */
	on("GET", /^\/v1\/admin\/events$/, () =>
		json({
			events: [
				{
					id: "evt_mock_a1",
					namespaceId: "ns_mock_default",
					source: "github",
					type: "pr_opened",
					traceId: "trc_mock_a1",
					deliveryId: "gh-delivery-88213",
					createdAt: now() - 120,
				},
				{
					id: "evt_mock_b2",
					namespaceId: "ns_mock_default",
					source: "cron",
					type: "daily_report",
					traceId: "trc_mock_b2",
					deliveryId: "",
					createdAt: now() - 3600,
				},
			],
			count: 2,
		}),
	);

	// ===== CLI 设备授权（保留域）=====
	const CLI_SESSION = {
		id: "cas_mock_1",
		code: "MOCK-1234",
		deviceName: "anotify-cli on laptop",
		requestedScopes: ["notify:send"],
		requesterIp: "203.0.113.42",
		requesterUserAgent: "anotify-cli/1.4.0",
	};
	const cliSessionView = () => ({
		sessionId: CLI_SESSION.id,
		deviceName: CLI_SESSION.deviceName,
		requestedScopes: CLI_SESSION.requestedScopes.slice(),
		status: "pending",
		createdAt: now() - 120,
		requesterIp: CLI_SESSION.requesterIp,
		requesterUserAgent: CLI_SESSION.requesterUserAgent,
		expiresAt: now() + 600,
	});
	on("POST", /^\/v1\/cli-auth\/sessions$/, () =>
		json(
			{
				id: CLI_SESSION.id,
				code: CLI_SESSION.code,
				url: "/cli-auth.html?code=" + CLI_SESSION.code,
				expiresAt: now() + 600,
			},
			201,
		),
	);
	on("GET", /^\/v1\/cli-auth\/sessions\/by-code$/, () => json(cliSessionView()));
	on("GET", /^\/v1\/cli-auth\/sessions\/([^/]+)$/, (ctx) =>
		decodeURIComponent(ctx.m[1]) === CLI_SESSION.id
			? json(cliSessionView())
			: notFound("授权会话 "),
	);

	// ===== Passkey 设备注册会话（保留域）=====
	//
	// 状态机与真后端一致：pending → requested → approved / denied / expired。
	//
	// **刻意不伪造 WebAuthn**：mock 永远不返回 attestationOptions，所以页面会停在
	// "等待批准"而不是假装完成了一次真实的 passkey 创建 —— 预览里那一步（平台
	// 认证器）本来就跑不了，假装成功反而会让人以为绑定成功了。
	const ENROLL = "/v1/passkey-enroll/sessions";

	function enrollView(row) {
		const out = { sessionId: row.id, status: row.status, expiresAt: row.expiresAt };
		if (row.initiatorName) out.initiatorName = row.initiatorName;
		if (row.deviceHint) out.deviceHint = row.deviceHint;
		return out;
	}

	const findEnroll = (id) =>
		state.passkeyEnroll.find((x) => x.id === decodeURIComponent(id)) || null;

	on("POST", /^\/v1\/passkey-enroll\/sessions$/, (ctx) => {
		const b = ctx.body || {};
		const n = state.passkeyEnroll.length + 1;
		const row = {
			id: "pes_mock_" + n,
			secret: "pes_secret_mock_" + n,
			userCode: "MOCK-" + String(1000 + n),
			status: "pending",
			deviceName: b.deviceName || "anotify-cli",
			deviceHint: "",
			initiatorName: "anotify-cli (mock)",
			expiresAt: now() + 600,
		};
		state.passkeyEnroll.push(row);
		return json(
			{
				sessionId: row.id,
				secret: row.secret,
				userCode: row.userCode,
				authUrl: "/passkey-enroll.html?s=" + row.id,
				pollInterval: 2,
				expiresAt: row.expiresAt,
				kind: "passkey",
			},
			201,
		);
	});

	// 按 code 查（CLI 显示的四位码）—— 必须比 `{id}` 先注册，否则 "by-code" 会被当成 id
	on("GET", /^\/v1\/passkey-enroll\/sessions\/by-code$/, (ctx) => {
		const code = String(ctx.query.get("code") || "").toUpperCase();
		const row = state.passkeyEnroll.find((x) => String(x.userCode).toUpperCase() === code);
		if (!row) return notFound("注册会话 ");
		return json(enrollView(row));
	});

	on("GET", /^\/v1\/passkey-enroll\/sessions\/([^/]+)$/, (ctx) => {
		const row = findEnroll(ctx.m[1]);
		if (!row) return notFound("注册会话 ");
		return json(enrollView(row));
	});

	on("POST", /^\/v1\/passkey-enroll\/sessions\/([^/]+)\/request$/, (ctx) => {
		const row = findEnroll(ctx.m[1]);
		if (!row) return notFound("注册会话 ");
		if (row.status !== "pending") {
			return statusErr(409, "Conflict", "会话已经是 " + row.status + "，不能再请求");
		}
		const b = ctx.body || {};
		row.status = "requested";
		row.deviceHint = b.deviceHint || "未知设备";
		// secret 只发给**发起请求的设备**（真后端同此口径）
		return json(Object.assign(enrollView(row), { secret: row.secret }));
	});

	on("GET", /^\/v1\/passkey-enroll\/sessions\/([^/]+)\/poll$/, (ctx) => {
		const row = findEnroll(ctx.m[1]);
		const secret = ctx.query.get("secret");
		if (!row || !secret || secret !== row.secret) return notFound("注册会话 ");
		return json({ status: row.status, expiresAt: row.expiresAt });
	});

	on("POST", /^\/v1\/passkey-enroll\/sessions\/([^/]+)\/approve$/, (ctx) => {
		const row = findEnroll(ctx.m[1]);
		if (!row) return notFound("注册会话 ");
		if (row.status === "consumed" || row.status === "denied") {
			return statusErr(409, "Conflict", "会话已经是 " + row.status);
		}
		row.status = "approved";
		return json(enrollView(row));
	});

	on("POST", /^\/v1\/passkey-enroll\/sessions\/([^/]+)\/complete$/, (ctx) => {
		const row = findEnroll(ctx.m[1]);
		if (!row) return notFound("注册会话 ");
		row.status = "consumed";
		return json({ ok: true, status: row.status, name: ctx.query.get("name") || null });
	});

	// ===== passkey 注册流程（mock 模式不支持真实 WebAuthn）=====
	on("POST", /^\/v1\/auth\/register\/options$/, () =>
		badRequest("BadRequest", "mock 模式不支持真实 passkey 注册"),
	);
	on("POST", /^\/v1\/auth\/login\/options$/, () =>
		badRequest("BadRequest", "mock 模式不支持真实 passkey 登录"),
	);

	// ---------- 已删除的 v3 端点 ----------
	//
	// v4 明确移除：扁平资源路径、`PUT .../downstreams`、Edge / Deployment 写端点。
	// 这些必须回 **404 Status**（不是 501）：501 留给"mock 还没实现的新接口"，
	// 混在一起会让"这个端点已经不存在了"和"这个端点我还没写"看起来一样。
	//
	// 只在**没有路由命中**时才查这张表（所以 GET /v1/namespaces/x/edges 正常返回，
	// 而 POST 同一个路径落到这里 → 404）。
	const REMOVED = [
		{
			re: /^\/v1\/capabilities(\/.*)?$/,
			msg: "v3 扁平能力路径已删除：用 /v1/namespaces/{namespace}/capabilities",
		},
		{
			re: /^\/v1\/sources(\/.*)?$/,
			msg: "v3 扁平源路径已删除：用 /v1/namespaces/{namespace}/sources",
		},
		{
			re: /^\/v1\/tasks(\/.*)?$/,
			msg: "v3 扁平任务路径已删除：用 /v1/namespaces/{namespace}/tasks",
		},
		{
			re: /^\/v1\/events$/,
			msg: "v3 投递入口已删除：用 POST /v1/namespaces/{namespace}/events",
		},
		{
			re: /^\/v1\/playbooks(\/.*)?$/,
			msg: "v3 扁平安装包路径已删除：用 /v1/namespaces/{namespace}/playbooks",
		},
		{
			re: /^\/v1\/edges(\/.*)?$/,
			msg: "Edge 没有写端点；读走 GET /v1/namespaces/{namespace}/edges",
		},
		{
			re: /^\/v1\/deployments(\/.*)?$/,
			msg: "Deployment 只读；部署走 POST .../capabilities/{name}/deploy",
		},
		{
			re: /^\/v1\/traces(\/.*)?$/,
			msg: "trace 挂在命名空间下：GET /v1/namespaces/{namespace}/traces/{traceUID}",
		},
		{ re: /^\/v1\/orgs(\/.*)?$/, msg: "v3 组织端点已删除（v4 用 /v1/namespaces）" },
		{
			re: /^\/v1\/(namespaces\/[^/]+\/)?capabilities\/[^/]+\/downstreams$/,
			msg: "PUT .../downstreams 已删除：下游写在 spec.next 里（PATCH 能力）",
		},
		{
			re: /^\/v1\/namespaces\/[^/]+\/capabilities\/[^/]+\/artifact$/,
			msg: "artifact 已删除：脚本全文走 GET .../versions/{version}?includeBody=true",
		},
		{
			re: /^\/v1\/namespaces\/[^/]+\/capabilities\/[^/]+\/revisions(\/.*)?$/,
			msg: "revisions 已删除（v4 没有 CapabilityRevision）：用 .../versions",
		},
		{
			re: /^\/v1\/namespaces\/[^/]+\/edges$/,
			msg: "Edge 没有写端点（POST/DELETE 已删除）：边是 spec.next / spec.targets 的投影",
		},
		{
			re: /^\/v1\/namespaces\/[^/]+\/deployments(\/.*)?$/,
			msg: "Deployment 只读（POST/DELETE 已删除）：部署走 POST .../capabilities/{name}/deploy",
		},
	];

	// ---------- fetch 拦截 ----------
	//
	// 自己解析 URL（不用 `new URL`）：mock 也会在 node:vm 单测里加载，
	// 那里没有 URL / URLSearchParams 这两个全局。手写解析足够——
	// 我们只关心 pathname 与 query。
	const origFetch =
		typeof window.fetch === "function" ? window.fetch.bind(window) : null;

	function makeQuery(search) {
		const map = new Map();
		const s = String(search == null ? "" : search).replace(/^\?/, "");
		if (!s) return { get: () => null, has: () => false };
		for (const part of s.split("&")) {
			if (!part) continue;
			const i = part.indexOf("=");
			const k = decodeURIComponent((i < 0 ? part : part.slice(0, i)).replace(/\+/g, " "));
			const v = i < 0 ? "" : decodeURIComponent(part.slice(i + 1).replace(/\+/g, " "));
			if (!map.has(k)) map.set(k, v);
		}
		return {
			get: (k) => (map.has(k) ? map.get(k) : null),
			has: (k) => map.has(k),
		};
	}

	function parseTarget(input) {
		let href =
			typeof input === "string"
				? input
				: input && input.url
					? String(input.url)
					: String(input);
		// 绝对 URL → 只留 pathname + search（预览场景就是同源，不需要 origin）
		const abs = /^[a-z][a-z0-9+.-]*:\/\/[^/]*(\/.*)?$/i.exec(href);
		if (abs) href = abs[1] || "/";
		const qi = href.indexOf("?");
		return {
			pathname: qi >= 0 ? href.slice(0, qi) : href,
			query: makeQuery(qi >= 0 ? href.slice(qi + 1) : ""),
		};
	}

	const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

	window.fetch = async function (input, init) {
		const opts = init || {};
		const target = parseTarget(input);
		const pathOnly = target.pathname;
		if (pathOnly.indexOf("/v1/") !== 0) {
			if (!origFetch) throw new Error("mock: 没有可用的网络层（非 /v1/ 请求）");
			return origFetch(input, init);
		}

		const method = String(
			(opts.method || (input && input.method) || "GET").toUpperCase(),
		);

		// 解析 body（只认 JSON 字符串；其它形态在 mock 里用不到）
		let body = null;
		if (opts.body != null) {
			if (typeof opts.body === "string") {
				try {
					body = JSON.parse(opts.body);
				} catch (e) {
					body = null;
				}
			}
		}

		// 延迟：让 loading 态能被看到，也避免请求瞬间返回让页面闪烁得"不像真的"
		if (state.latencyMs > 0) await sleep(state.latencyMs + Math.random() * 180);

		// ?mockFail=1 强制看错误态（调试用；所有 /v1/ 请求一致）
		if (target.query.get("mockFail") === "1") {
			return statusErr(500, "BadRequest", "mock 强制失败（?mockFail=1）");
		}

		for (const r of routes) {
			if (r.method !== method) continue;
			const m = r.pattern.exec(pathOnly);
			if (!m) continue;
			try {
				return r.handler({ m: m, query: target.query, body: body, path: pathOnly, rawBody: opts.body, headers: opts.headers });
			} catch (e) {
				console.error("[mock] handler 抛错", r.pattern, e);
				return statusErr(500, "BadRequest", "mock handler error: " + e.message);
			}
		}

		// 已删除的 v3 端点：404（不是 501 —— 见 REMOVED 的注释）
		for (const gone of REMOVED) {
			if (!gone.re.test(pathOnly)) continue;
			return statusErr(404, "NotFound", gone.msg);
		}

		// 没实现的接口：明确说出来，而不是静默返回 {} 让页面莫名其妙地空。
		//
		// 这条 warn 的**措辞是门禁契约的一部分**：scripts/e2e 的 fe-preview 套件只在
		// console **文本**里搜 "mock 未实现" 这个子串，用它判定「页面调的接口 mock 有没有实现」。
		// 所以这里**不能加 "[mock] " 前缀** —— `"[mock] 未实现：…".includes("mock 未实现")` 是 false
		//（`] ` 卡在中间），断言会永远绿。
		console.warn("mock 未实现：" + method + " " + pathOnly);
		return statusErr(501, "BadRequest", "mock 未实现：" + method + " " + pathOnly);
	};

	// ---------- EventSource 垫片（#810）----------
	// SSE 由浏览器自己发起、**不经过** fetch：垫片把 /v1/* 也拉回上面那份路由表，
	// 并且必须**无条件覆盖**原生实现（原生 EventSource 永远存在，条件安装等于不生效）。
	{
		const OPEN = 1;
		const CLOSED = 2;
		class MockEventSource {
			constructor(url) {
				this.url = String(url);
				this.readyState = OPEN;
				this.onerror = null;
				this._listeners = new Map();
				this._closed = false;
				Promise.resolve()
					.then(() => window.fetch(this.url))
					.then(async (res) => {
						if (!res || !res.ok) throw new Error("HTTP " + (res ? res.status : 0));
						const text = await res.text();
						if (this._closed) return;
						for (const block of text.split("\n\n")) this._dispatchBlock(block);
					})
					.catch((err) => {
						if (this._closed) return;
						this.readyState = CLOSED;
						if (typeof this.onerror === "function") this.onerror({ type: "error", data: undefined });
						else console.warn("mock EventSource 失败：" + err.message);
					});
			}
			addEventListener(type, fn) {
				if (!this._listeners.has(type)) this._listeners.set(type, []);
				this._listeners.get(type).push(fn);
			}
			removeEventListener(type, fn) {
				const list = this._listeners.get(type) || [];
				const at = list.indexOf(fn);
				if (at >= 0) list.splice(at, 1);
			}
			_dispatchBlock(block) {
				let event = "message";
				const data = [];
				for (const line of String(block).split("\n")) {
					if (!line || line.charAt(0) === ":") continue;
					if (line.indexOf("event: ") === 0) event = line.slice(7).trim();
					else if (line.indexOf("data: ") === 0) data.push(line.slice(6));
				}
				if (!data.length) return;
				const payload = { type: event, data: data.join("\n") };
				for (const fn of this._listeners.get(event) || []) fn(payload);
				if (event === "error" && typeof this.onerror === "function") this.onerror(payload);
			}
			close() {
				this._closed = true;
				this.readyState = CLOSED;
			}
		}
		MockEventSource.CONNECTING = 0;
		MockEventSource.OPEN = OPEN;
		MockEventSource.CLOSED = CLOSED;
		window.EventSource = MockEventSource;
	}

	// ---------- 预览提示条 ----------
	//
	// 让人一眼知道"这是假数据"，否则很容易误以为后端坏了。
	// 位置是**左下角**小卡片（早先是底部居中的黑影胶囊，会压在页面底部内容上）。
	// 颜色全走 web/tokens.css 的主题 token，不硬编码 rgba/hex。
	const BANNER_DISMISSED_KEY = "anotify-mock-banner";

	// localStorage 在隐私模式 / 被禁 / 部分 iframe 沙箱里读会抛异常：
	// 读不到就当"没关过"，写不进也只影响刷新后的复现，不能把整个 mock 拖挂。
	function bannerDismissed() {
		try {
			return window.localStorage.getItem(BANNER_DISMISSED_KEY) === "1";
		} catch (e) {
			return false;
		}
	}

	function mountBanner() {
		if (bannerDismissed()) return;
		if (!document || !document.createElement) return;
		const css = document.createElement("style");
		css.textContent = `
			#mock-banner {
				position: fixed;
				left: 12px;
				bottom: 12px;
				z-index: 999999;
				display: flex;
				align-items: center;
				gap: 8px;
				padding: 6px 10px;
				border-radius: var(--r-md);
				background: var(--panel-overlay);
				border: 1px solid var(--line);
				color: var(--warn);
				font-size: 11.5px;
				font-weight: 500;
				font-family: ui-sans-serif, system-ui, sans-serif;
				box-shadow: var(--shadow-2);
				backdrop-filter: blur(8px);
				cursor: pointer;
				user-select: none;
			}
			#mock-banner .dot {
				width: 6px; height: 6px; border-radius: 9999px;
				background: var(--warn);
				box-shadow: 0 0 8px var(--warn);
			}
			#mock-banner .x {
				margin-left: 4px; opacity: 0.6; font-size: 14px; line-height: 1;
			}
			#mock-banner:hover .x { opacity: 1; }
			@media (max-width: 639px) {
				#mock-banner { left: 8px; right: 8px; bottom: 8px; }
			}
		`;
		document.head.appendChild(css);

		const bar = document.createElement("div");
		bar.id = "mock-banner";
		bar.title = "点击关闭提示（数据仍是 mock 的）";
		const dot = document.createElement("span");
		dot.className = "dot";
		const txt = document.createElement("span");
		txt.textContent = "前端预览 · 数据均为 mock（接口未真正调用）";
		const x = document.createElement("span");
		x.className = "x";
		x.textContent = "✕";
		bar.appendChild(dot);
		bar.appendChild(txt);
		bar.appendChild(x);
		bar.addEventListener("click", () => {
			// 写标记再移除：下次加载（含刷新）就不再挂
			try {
				window.localStorage.setItem(BANNER_DISMISSED_KEY, "1");
			} catch (e) {
				/* localStorage 不可用：本次会话照样关掉就行 */
			}
			bar.remove();
		});

		const attach = () => document.body && document.body.appendChild(bar);
		if (document.readyState === "loading") {
			document.addEventListener("DOMContentLoaded", attach);
		} else {
			attach();
		}
	}

	// 挂到 window 上方便调试与演示：MockApi.state / MockApi.reset()
	window.MockApi = {
		state: state,
		reset: () => window.location.reload(),
		// 按名字取能力（最高版本；可带命名空间）
		capByName: capByName,
		// 升级演示控制（F2c 节点页消费）——两个都只改内存，刷 F5 就回初始值。
		noAgentBinary: (on) => {
			state.agentBinary = !(on === undefined ? true : on);
			return state.agentBinary;
		},
		failUpgrade: (code) => {
			state.upgradeFailCode = code || "";
			return state.upgradeFailCode;
		},
		// mock 响应延迟（毫秒）。0 = 立即返回（截图 / 批量断言用）。
		latency: (ms) => {
			state.latencyMs = Math.max(0, Number(ms) || 0);
			return state.latencyMs;
		},
		failTaskAction: (taskId, action, failure) => {
			const act = action || "rerun";
			const spec = failure && typeof failure === "object" ? failure : {};
			const entry = {
				status: Number(spec.status) || 500,
				reason: spec.reason || "InternalError",
				message: spec.message || "mock 任务动作失败",
				times: spec.times == null ? 1 : Math.max(1, Number(spec.times) || 1),
			};
			if (!state.taskActionFailures || typeof state.taskActionFailures !== "object") state.taskActionFailures = {};
			state.taskActionFailures[String(taskId) + "/" + String(act)] = entry;
			return entry;
		},
		clearTaskActionFailures: () => {
			const failures = state.taskActionFailures && typeof state.taskActionFailures === "object" ? state.taskActionFailures : {};
			const keys = Object.keys(failures);
			for (const key of keys) delete failures[key];
			return keys.length;
		},
	};
	mountBanner();

	console.info(
		"[mock] 前端预览模式（v4）：所有 /v1/* 请求由本地 mock 应答。\n" +
			"  - 数据存在 window.MockApi.state，可改\n" +
			"  - 任意接口加 ?mockFail=1 可看错误态\n" +
			"  - 去掉响应延迟：MockApi.latency(0)\n" +
			"  - 刷新页面恢复初始数据",
	);
})();
