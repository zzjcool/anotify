#!/usr/bin/env node
/* SUITE: vars_ui — 节点页 / 命名空间页的「可视化 vars」（issue #476）
 *
 * 这张表要回答四个问题，本套件逐条钉死（真服务 + 真 Chrome，不用 mock）：
 *   ① 值 / 来源与服务端 `status.effectiveVars` **逐键一致**（页面不自己猜来源层）；
 *   ② 「被哪些能力用到」= 当前 ns 能力读面的 `spec.requires.values` 聚合；
 *   ③ 被能力要求但没有生效值 → 红标（`data-missing="true"` + ⚠ 必填）；
 *   ④ 阶段 2 的增删改**序列化进同一份 YAML 文档**，走 `PUT …/yaml`：改一个 var → YAML 只有该键 +resourceVersion
 *      变化，其它行逐字不变；删一个 var → YAML 只消失那个键；前端拒非法名字，后端对非法名字 400；`/config` 写调用 = 0。
 *
 * 造数全走真实产品路径（能力 → 节点 → 命名空间默认 vars）；不直插库、不 mock 端点、不拿 `.config` 写入口"造"状态。
 */
import * as H from "../lib/harness.mjs";
import * as V from "../lib/v4.mjs";
import { nodeHello, waitForFrame } from "../lib/nodes.mjs";
import { wsConnect } from "../lib/wsclient.mjs";

const NS = V.DEFAULT_NS;
const NODE = "anode-vars";

let server, browser;

async function injectSession(ctx, sessionValue, base) {
	const u = new URL(base);
	await ctx.addCookies([
		{
			name: "anotify_session",
			value: sessionValue,
			domain: u.hostname,
			path: "/",
			httpOnly: true,
			secure: u.protocol === "https:",
		},
	]);
}

async function declareNode(base, session, name, namespace) {
	const tok = await H.req(base, V.P.nodeTokens(name), { session, body: {} });
	V.expectStatus(`签发 ${name} 的令牌`, tok, 200);
	const token = tok.json?.token || "";
	const conn = await wsConnect(base, token);
	const frames = [];
	conn.onFrame((f) => frames.push(f));
	conn.send(nodeHello({ name, token, namespaces: [namespace], slots: 1 }));
	if (!(await waitForFrame(frames, (f) => f.type === "welcome", 3000))) throw new Error(`节点 ${name} 没有收到 welcome`);
	conn.close();
}

/* 「scope = default」必须落在页面脚本读到 localStorage 之前：节点页没有自己的 ns 选择器（IA：节点是节点维度），它的有效值表跟着侧栏作用域走。 */
async function primeScope(ctx) {
	await ctx.addInitScript((ns) => {
		window.localStorage.setItem("anotify.scope", JSON.stringify({ namespace: ns }));
	}, NS);
}

async function readRows(page, hostId) { // 行级快照：名字 / 值 / 来源 / 是否红标 / 来源单元格原文
	return page.evaluate((id) => {
		const host = document.getElementById(id);
		if (!host) return null;
		const rows = Array.from(host.querySelectorAll("tbody tr[data-key]"));
		return rows.map((tr) => {
			const cells = Array.from(tr.querySelectorAll("td"));
			return {
				name: tr.dataset.key,
				missing: tr.dataset.missing === "true",
				sourceAttr: tr.dataset.source || "",
				value: cells[1] ? cells[1].innerText.trim() : "",
				source: cells[2] ? cells[2].innerText.trim() : "",
				used: cells[3] ? cells[3].innerText.trim() : "",
			};
		});
	}, hostId);
}

/* 行级 YAML diff：键序稳定，按「行集合」比较就够（值改动 = 一行换一行）。打印原文，报告里的前后 diff 就是从这里摘的（要求「贴前后 diff 原文」）。 */
function lineDiff(before, after) {
	const a = before.split("\n");
	const b = after.split("\n");
	const setA = new Set(a), setB = new Set(b);
	const removed = a.filter((line) => !setB.has(line));
	const added = b.filter((line) => !setA.has(line));
	console.log("--- yaml before ---");
	console.log(removed.length ? removed.map((l) => "- " + l).join("\n") : "(no removed lines)");
	console.log("+++ yaml after ---");
	console.log(added.length ? added.map((l) => "+ " + l).join("\n") : "(no added lines)");
	return { removed, added };
}

/* 取 `spec.vars` 里某个键的整行：缩进由 yaml.v3 决定（2/4 空格都可能），按 trim 后的键名匹配、值逐字比较。 */
function yamlLine(text, name) {
	for (const line of String(text || "").split("\n")) {
		const trimmed = line.trim();
		if (trimmed.startsWith(name + ":") || trimmed.startsWith('"' + name + '":')) return line;
	}
	return "";
}

function onlyVarLine(lines, name) {
	return lines.filter((line) => {
		const trimmed = line.trim();
		return trimmed.startsWith(name + ":") || trimmed.startsWith('"' + name + '":');
	});
}

function yamlSection(text, key) {
	const out = [];
	let indent = -1;
	for (const line of String(text || "").split("\n")) {
		if (line.trim() === "") continue;
		const lead = line.length - line.trimStart().length;
		const head = line.trim();
		if (indent < 0) {
			if (head === key + ":" || head.startsWith(key + ": ")) {
				indent = lead;
				out.push(line);
			}
			continue;
		}
		if (lead <= indent) break; // 回到同级或更浅 = 本段结束
		out.push(line);
	}
	return out.join("\n");
}

function yamlWithoutSection(text, key) {
	const out = [];
	let skip = -1;
	for (const line of String(text || "").split("\n")) {
		const lead = line.length - line.trimStart().length;
		const head = line.trim();
		if (skip >= 0) {
			if (head === "" || lead > skip) continue;
			skip = -1;
		}
		if (head === key + ":" || head.startsWith(key + ": ")) {
			skip = lead;
			continue;
		}
		out.push(line);
	}
	return out.join("\n");
}

function yamlWithoutLine(text, prefix) {
	return String(text || "")
		.split("\n")
		.filter((line) => !line.trimStart().startsWith(prefix))
		.join("\n");
}

function namespaceDocShell(text) {
	return yamlWithoutLine(yamlWithoutSection(text, "spec"), "resourceVersion:");
}

/* 超时现场：表格里现在有哪些 key（带 deleted/editing/missing 标记）、保存按钮是否 enabled、状态文案。 */
async function varsFacts(page) {
	return page.evaluate(() => {
		const rows = (id) => {
			const host = document.getElementById(id);
			if (!host) return null;
			return Array.from(host.querySelectorAll("tbody tr")).map((tr) => {
				const flags = ["deleted", "editing", "missing"].filter((k) => tr.dataset[k] === "true");
				return (tr.dataset.key || "") + (flags.length ? ":" + flags.join("+") : "");
			});
		};
		const button = (id) => {
			const el = document.getElementById(id);
			return el ? { disabled: el.disabled === true, label: el.textContent.trim() } : null;
		};
		const state = (id) => {
			const el = document.getElementById(id);
			return el ? el.textContent.trim() : "";
		};
		return {
			nodeRows: rows("node-vars-table"),
			namespaceRows: rows("namespace-effective-vars"),
			nodeSave: button("node-vars-save"),
			namespaceSave: button("namespace-vars-save"),
			nodeState: state("node-vars-state"),
			namespaceState: state("namespace-vars-state"),
		};
	});
}

/* 保存收尾（#544）：PUT 回执之后前端还有一段串行重载，最后一跳把表格从服务端重建 —— 本地还没落库的删行、还没提交的编辑器正是被它冲掉的，所以下一步操作必须等在这段收尾之后。 */
const STATE_WAIT = 30000; // 等页面状态的上界刻意与 Playwright 动作自动等待同量级：不能比它刚替掉的等待更紧（否则把「慢」换成「红」）
function watchInflight(page) { // 页面里还有几个请求在飞：等收尾真的停下用（不睡觉、不猜 URL）
	const open = new Set(), waiters = new Set();
	const release = () => {
		if (open.size) return;
		for (const wake of waiters) wake();
		waiters.clear();
	};
	page.on("request", (req) => open.add(req));
	page.on("requestfinished", (req) => { open.delete(req); release(); });
	page.on("requestfailed", (req) => { open.delete(req); release(); });
	return {
		idle: (timeout = 15000) => new Promise((resolve, reject) => {
			if (!open.size) return resolve();
			let timer = null;
			const wake = () => {
				if (timer) clearTimeout(timer);
				resolve();
			};
			timer = setTimeout(() => {
				waiters.delete(wake);
				reject(new Error(`还有 ${open.size} 个请求在飞：${Array.from(open).map((r) => r.method() + " " + r.url()).join(" · ")}`));
			}, timeout);
			waiters.add(wake);
		}),
	};
}

async function waitVarsRerender(page, net, node, ns, gate) { // 收尾最后一跳：重建表格的那两个 GET + 空网 + 一帧（node.html:349 / namespace.html:357）；只在 gate.put 之后到达的回执算这次保存的
	const u = (resp) => new URL(resp.url());
	const isNodes = (resp) => gate.put && resp.request().method() === "GET" && u(resp).pathname === "/v1/nodes/" + node && u(resp).searchParams.get("namespace") === ns;
	const isCaps = (resp) => gate.put && resp.request().method() === "GET" && u(resp).pathname === "/v1/namespaces/" + ns + "/capabilities";
	try {
		await Promise.all([page.waitForResponse(isNodes, { timeout: 15000 }), page.waitForResponse(isCaps, { timeout: 15000 })]);
	} catch (e) {
		throw new Error(`等不到表格重建（保存收尾里必出现 GET /v1/nodes/<node>?namespace=<ns> 与 GET /v1/namespaces/<ns>/capabilities）：${e.message}`);
	}
	await net.idle();
	await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
}

async function deleteVarsRow(page, net, tableSel, key, saveSelector) { // 删掉的行不消失、只变 data-deleted=true（还能撤销），所以判据是标删而不是 count=0
	await net.idle(); // 点之前先确认上一次收尾停了：否则这次删除会被它的重建冲掉
	await page.locator(`${tableSel} tr[data-key="${key}"] [data-act="vars-delete"]`).click();
	await page.waitForFunction(
		([tbl, k, save]) => {
			const tr = document.querySelector(`${tbl} tbody tr[data-key="${k}"]`);
			const btn = document.querySelector(save);
			return !!tr && tr.dataset.deleted === "true" && !!btn && btn.disabled === false;
		},
		[tableSel, key, saveSelector],
		{ timeout: STATE_WAIT },
	);
}

async function openVarsEditor(page, tableSel, clickSelector, field = "value") { // 「先点后填」：点开编辑器后先等输入框真的在，再 fill（挡的是渲染延迟；挡重建的是 saveAndWait 的收尾等待）
	await page.locator(clickSelector).click();
	await page.locator(`${tableSel} tr[data-editing="true"] input[data-field="${field}"]`).waitFor({ state: "visible", timeout: STATE_WAIT });
}

/* 点保存并等**真的** PUT …/yaml 回执（不是等本地行状态变化 —— 那只证明点了按钮）。等不到时把现场拼进错误：一次 timeout 三个字什么都说明不了（#544）。 */
async function saveAndWait(page, saveSelector, pathSuffix, settle) { // settle(gate)：收尾等待（waitVarsRerender）；点击前就注册，只认 gate.put 之后的回执
	const before = await page.evaluate((sel) => {
		const el = document.querySelector(sel);
		return el ? { found: true, disabled: el.disabled === true } : { found: false };
	}, saveSelector);
	const writes = []; // 浏览器真正发出的写请求：点禁用按钮、handler 提前 return 都不发
	const onRequest = (req) => {
		if (req.method() !== "GET") writes.push(req.method() + " " + req.url());
	};
	page.on("request", onRequest);
	const gate = { put: false };
	const put = page.waitForResponse((resp) => resp.request().method() === "PUT" && new URL(resp.url()).pathname.endsWith(pathSuffix), { timeout: 15000 });
	// 收尾锚点必须在点击**之前**注册：waitForResponse 只看注册之后派发的事件，而一次 read 的多条消息可能在同一 macrotask 连发 —— 等 PUT 回执再注册会连同收尾回执一起漏掉（#544 审查 F1）；gate.put 挡住早于这次保存的回执。
	const tail = settle ? settle(gate) : null;
	if (tail) tail.catch((e) => console.error(`（保存未成功，忽略收尾等待的报错）${e.message}`)); // 只在 PUT 自己失败的路上用得上
	try {
		const [response] = await Promise.all([put, page.locator(saveSelector).click()]);
		if (response.status() !== 200) {
			throw new Error(`保存失败：HTTP ${response.status()} ${await response.text()}`);
		}
		gate.put = true; // 到此为止：以后到达的重建回执才是这次保存的收尾（收尾最后一跳离 PUT 还有 3 段串行往返）
		if (tail) await tail;
		return response;
	} catch (e) {
		if (gate.put) throw e; // PUT 已 200：是收尾自己等不到，别把标题写成「等不到写 …/yaml」（#544 审查 F4）
		let facts;
		try {
			facts = await varsFacts(page);
		} catch (inner) {
			facts = { unreadable: String(inner) };
		}
		const nsSide = saveSelector.startsWith("#namespace");
		const rows = nsSide ? facts.namespaceRows : facts.nodeRows;
		const button = nsSide ? facts.namespaceSave : facts.nodeSave;
		const state = nsSide ? facts.namespaceState : facts.nodeState;
		console.log(`--- 保存超时现场（${pathSuffix} · ${saveSelector}）---\n${JSON.stringify(facts, null, 1)}`); // 必须落 stdout：runner 只透传 stdout，stderr 会丢（parallel_runner.mjs:394）
		throw new Error(
			`等不到写 ${pathSuffix}：${e.message}\n` +
				`按钮(点击前)=${JSON.stringify(before)} 按钮(现在)=${JSON.stringify(button)} 点击后写请求=${JSON.stringify(writes)} 表格=${JSON.stringify(rows)} 状态=${JSON.stringify(state)}`,
		);
	} finally {
		page.off("request", onRequest);
	}
}

async function main() {
	H.startTimer();
	console.log("=== SUITE: vars_ui（#476 可视化 vars：只读表 + YAML 唯一写入口）===");
	server = await H.startServer({ suiteName: "vars_ui", rpId: "localhost" });
	const s = H.seed(server.dbPath, "varsui");

	const buildCap = await V.mkCapability(server.base, s.session, "build", {
		body: V.capabilityBody({ name: "build", requires: { values: ["vars.SOURCE_ROOT", "vars.JAVA_HOME"] } }),
	});
	const deployCap = await V.mkCapability(server.base, s.session, "deploy", {
		body: V.capabilityBody({ name: "deploy", requires: { values: ["vars.SOURCE_ROOT"] } }),
	});
	H.check("造数：build 要求 SOURCE_ROOT + JAVA_HOME", buildCap.name === "build");
	H.check("造数：deploy 要求 SOURCE_ROOT", deployCap.name === "deploy");

	// 节点默认值：SOURCE_ROOT 由节点层提供；NODE_ONLY 只有节点层有。
	const created = await H.req(server.base, V.P.nodes(), {
		session: s.session,
		body: {
			apiVersion: V.API_VERSION, kind: "Node",
			metadata: { name: NODE },
			spec: {
				namespaces: [NS],
				vars: { SOURCE_ROOT: "/from-node", NODE_ONLY: "node-value" },
				limits: { total: 4, perCapability: { "*": 2 } },
				tags: ["gpu", "prod"],
			},
		},
	});
	V.expectStatus("登记节点（带 spec.vars / limits / tags）", created, 201);
	await declareNode(server.base, s.session, NODE, NS);

	// 命名空间默认值：NS_ONLY 只有 ns 层有。走真实 API（页面写的是同一份事实）。
	const nsCfg = await H.req(server.base, V.P.namespaceConfig(NS), { session: s.session });
	V.expectStatus("读命名空间 config（CAS 令牌）", nsCfg, 200);
	const nsPut = await H.req(server.base, V.P.namespaceConfig(NS), {
		session: s.session,
		method: "PUT",
		body: {
			metadata: { resourceVersion: nsCfg.json?.metadata?.resourceVersion },
			vars: { NS_ONLY: "ns-value" },
		},
	});
	V.expectStatus("写命名空间默认 vars", nsPut, 200);

	// 服务端真相：页面必须与它逐键一致（这是 ① 的判据，不是页面自证）。
	const nodeRead = await H.req(server.base, V.P.node(NODE) + "?namespace=" + NS, { session: s.session });
	V.expectStatus("读节点有效值（?namespace=）", nodeRead, 200);
	const effective = nodeRead.json?.status?.effectiveVars || {};
	H.eq("服务端 effectiveVars 有 3 个键（SOURCE_ROOT / NODE_ONLY / NS_ONLY）", Object.keys(effective).sort().join(","), "NODE_ONLY,NS_ONLY,SOURCE_ROOT");
	H.eq("SOURCE_ROOT 来自节点层", effective.SOURCE_ROOT?.source, "node");
	H.eq("NS_ONLY 来自命名空间层", effective.NS_ONLY?.source, "namespace");

	browser = await H.launchBrowser({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });

	/* ================= 阶段 1：节点页只读表 ================= */
	console.log("--- 阶段 1：节点页 vars 表（值 / 来源 / 谁要 / 缺）---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await primeScope(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		const loads = [];
		page.on("request", (req) => { if (req.method() !== "GET") loads.push(req.method() + " " + req.url()); });
		await page.goto(server.base + "/node.html?id=" + NODE, { waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace");
		await page.locator('#node-vars-table tr[data-key="SOURCE_ROOT"]').waitFor({ timeout: 10000 });

		const rows = await readRows(page, "node-vars-table");
		H.check("节点页表已渲染（4 行：3 个有值 + 1 个被要求但缺）", rows && rows.length === 4, JSON.stringify(rows));
		const byName = Object.fromEntries((rows || []).map((r) => [r.name, r]));

		// ① 值与来源逐键对照服务端 effectiveVars。
		for (const name of ["SOURCE_ROOT", "NODE_ONLY", "NS_ONLY"]) {
			H.eq(name + " 的值 = effectiveVars.value", byName[name]?.value, effective[name]?.value);
			H.eq(name + " 的来源 = effectiveVars.source", byName[name]?.sourceAttr, effective[name]?.source);
			H.eq(name + " 不是红标（有生效值）", byName[name]?.missing, false);
		}
		// ② 需求侧：SOURCE_ROOT 被两个能力要求（build / deploy）。
		H.check("SOURCE_ROOT 的需求列 = 2 个能力", /2/.test(byName.SOURCE_ROOT?.used || ""), byName.SOURCE_ROOT?.used);
		H.check("SOURCE_ROOT 的需求列点名 build 与 deploy",
			(byName.SOURCE_ROOT?.used || "").includes("build@1") && (byName.SOURCE_ROOT?.used || "").includes("deploy@1"),
			byName.SOURCE_ROOT?.used);
		H.check("NODE_ONLY 没有被任何能力要求", (byName.NODE_ONLY?.used || "").trim() === "—", byName.NODE_ONLY?.used);

		// ③ 缺但被要求 → 红标（这就是变异 ② 要打掉的那一条）。
		H.eq("JAVA_HOME 有红标（data-missing=true）", byName.JAVA_HOME?.missing, true);
		H.check("JAVA_HOME 的值列显示缺失", ["(missing)", "（缺）"].includes(byName.JAVA_HOME?.value), byName.JAVA_HOME?.value);
		H.check("JAVA_HOME 的需求列点名 build@1（只有 build 要它）", (byName.JAVA_HOME?.used || "").includes("build@1"), byName.JAVA_HOME?.used);
		const badge = await page.locator('#node-vars-table tr[data-key="JAVA_HOME"] .badge-error').count();
		H.check("JAVA_HOME 行有 ⚠ 必填徽章（.badge-error）", badge >= 1, "count=" + badge);
		const missingNote = await page.locator("#node-vars-missing").innerText();
		H.check("红标汇总文案说明有 1 个缺口", /1/.test(missingNote), missingNote);

		H.check("阶段 1 加载零写请求", loads.length === 0, JSON.stringify(loads));
		H.check("节点页无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	/* ================= 阶段 1：命名空间页只读表 ================= */
	console.log("--- 阶段 1：命名空间页 vars 表 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await primeScope(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		await page.goto(server.base + "/namespace.html?name=" + NS, { waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace");
		await page.selectOption("#namespace-node", NODE);
		await page.locator('#namespace-effective-vars tr[data-key="SOURCE_ROOT"]').waitFor({ timeout: 10000 });

		const rows = await readRows(page, "namespace-effective-vars");
		const byName = Object.fromEntries((rows || []).map((r) => [r.name, r]));
		H.check("命名空间页表渲染了同一批行", rows && rows.length === 4, JSON.stringify(rows));
		H.eq("命名空间页 SOURCE_ROOT 值与 effectiveVars 一致", byName.SOURCE_ROOT?.value, effective.SOURCE_ROOT?.value);
		H.eq("命名空间页 SOURCE_ROOT 来源 = node", byName.SOURCE_ROOT?.sourceAttr, "node");
		H.eq("命名空间页 NS_ONLY 来源 = namespace", byName.NS_ONLY?.sourceAttr, "namespace");
		H.eq("命名空间页 JAVA_HOME 红标", byName.JAVA_HOME?.missing, true);
		const capsText = byName.SOURCE_ROOT?.used || "";
		H.check("命名空间页需求列同样点名 build@1 / deploy@1", capsText.includes("build@1") && capsText.includes("deploy@1"), capsText);
		H.check("命名空间页无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	/* ================= 阶段 2：节点页改 / 删 / 增（真 PUT …/yaml） ================= */
	console.log("--- 阶段 2：节点页表格保存 → PUT …/yaml ---");
	const nodeYamlPath = V.P.node(NODE) + "/yaml";
	const beforeNodeYAML = (await H.req(server.base, nodeYamlPath, { session: s.session })).json?.yaml || "";
	H.check("节点 YAML 读面可用", beforeNodeYAML.includes("kind: Node"), beforeNodeYAML.slice(0, 120));
	const nodeBefore = {
		tags: yamlSection(beforeNodeYAML, "tags"),
		limits: yamlSection(beforeNodeYAML, "limits"),
		namespaces: yamlSection(beforeNodeYAML, "namespaces"),
	};
	H.check("造数：节点文档改前含 tags / limits / namespaces 三段",
		!!nodeBefore.tags && !!nodeBefore.limits && !!nodeBefore.namespaces,
		JSON.stringify(nodeBefore));
	H.check('造数：limits 段是 total: 4 + perCapability 的 "*" 档',
		/total: 4/.test(nodeBefore.limits) && /\*'?: 2/.test(nodeBefore.limits),
		nodeBefore.limits);
	H.check("造数：tags 段是 gpu / prod",
		/- gpu/.test(nodeBefore.tags) && /- prod/.test(nodeBefore.tags),
		nodeBefore.tags);
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await primeScope(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		const net = watchInflight(page);
		const settle = (gate) => waitVarsRerender(page, net, NODE, NS, gate);
		const writes = [];
		page.on("request", (req) => { if (req.method() !== "GET") writes.push(req.method() + " " + req.url()); });
		await page.goto(server.base + "/node.html?id=" + NODE, { waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace");
		await page.locator('#node-vars-table tr[data-key="NODE_ONLY"] [data-act="vars-edit"]').waitFor({ timeout: 10000 });

		// —— 改一个 var：NODE_ONLY: node-value → node-value-v2
		await openVarsEditor(page, "#node-vars-table", '#node-vars-table tr[data-key="NODE_ONLY"] [data-act="vars-edit"]');
		await page.locator('#node-vars-table tr[data-editing="true"] input[data-field="value"]').fill("node-value-v2");
		await page.locator('#node-vars-table [data-act="vars-apply"]').click();
		await saveAndWait(page, "#node-vars-save", "/yaml", settle);
		await page.waitForFunction(() => {
			const cell = document.querySelector('#node-vars-table tr[data-key="NODE_ONLY"] td.vars-value');
			return cell && cell.textContent.trim() === "node-value-v2";
		}, null, { timeout: 10000 });
		const afterNodeYAML = (await H.req(server.base, nodeYamlPath, { session: s.session })).json?.yaml || "";
		const nodeAfter = {
			tags: yamlSection(afterNodeYAML, "tags"),
			limits: yamlSection(afterNodeYAML, "limits"),
			namespaces: yamlSection(afterNodeYAML, "namespaces"),
		};
		H.check("保真：表格保存后 tags 段逐字不变（gpu / prod 都还在）",
			nodeAfter.tags === nodeBefore.tags,
			JSON.stringify({ before: nodeBefore.tags, after: nodeAfter.tags }));
		H.check("保真：表格保存后 limits 段逐字不变（total: 4 与 perCapability 都在）",
			nodeAfter.limits === nodeBefore.limits,
			JSON.stringify({ before: nodeBefore.limits, after: nodeAfter.limits }));
		H.check("保真：表格保存后授权 namespaces 段逐字不变",
			nodeAfter.namespaces === nodeBefore.namespaces,
			JSON.stringify({ before: nodeBefore.namespaces, after: nodeAfter.namespaces }));
		const changeDiff = lineDiff(beforeNodeYAML, afterNodeYAML);
		H.check("改一个 var：YAML 里只有该键 + resourceVersion 变化",
			changeDiff.removed.length === 2 && changeDiff.added.length === 2,
			JSON.stringify(changeDiff));
		H.eq("被删的旧行是 NODE_ONLY", onlyVarLine(changeDiff.removed, "NODE_ONLY").length, 1);
		H.eq("新增的新行是 NODE_ONLY", onlyVarLine(changeDiff.added, "NODE_ONLY").length, 1);
		H.check("其它行逐字不变：SOURCE_ROOT 在两个版本里逐字相同",
			yamlLine(beforeNodeYAML, "SOURCE_ROOT") !== "" && yamlLine(beforeNodeYAML, "SOURCE_ROOT") === yamlLine(afterNodeYAML, "SOURCE_ROOT"),
			JSON.stringify([yamlLine(beforeNodeYAML, "SOURCE_ROOT"), yamlLine(afterNodeYAML, "SOURCE_ROOT")]));
		H.check("删掉的不是别人的键：NS_ONLY 不在节点文档里（层不同）",
			!beforeNodeYAML.includes("NS_ONLY") && !afterNodeYAML.includes("NS_ONLY"), afterNodeYAML);
		H.check("保存请求只打到 …/yaml（没有 /config 写）",
			writes.length >= 1 && writes.every((w) => /\/v1\/nodes\/[^/]+\/yaml$/.test(w.split(" ")[1])),
			JSON.stringify(writes));

		// —— 删一个 var：SOURCE_ROOT 从节点默认层消失
		await deleteVarsRow(page, net, "#node-vars-table", "SOURCE_ROOT", "#node-vars-save");
		await saveAndWait(page, "#node-vars-save", "/yaml", settle);
		await page.waitForFunction(() => {
			const tr = document.querySelector('#node-vars-table tr[data-key="SOURCE_ROOT"]');
			return tr && tr.dataset.missing === "true";
		}, null, { timeout: 10000 });
		const afterDeleteYAML = (await H.req(server.base, nodeYamlPath, { session: s.session })).json?.yaml || "";
		const deleteDiff = lineDiff(afterNodeYAML, afterDeleteYAML);
		H.check("删一个 var：YAML 只少了那一行（+resourceVersion）",
			onlyVarLine(deleteDiff.removed, "SOURCE_ROOT").length === 1 && onlyVarLine(deleteDiff.added, "SOURCE_ROOT").length === 0,
			JSON.stringify(deleteDiff));
		H.check("删除不影响同文档其它键（NODE_ONLY 仍是改后的值）",
			!afterDeleteYAML.includes("SOURCE_ROOT") && yamlLine(afterDeleteYAML, "NODE_ONLY").includes("node-value-v2"),
			afterDeleteYAML);
		H.check("节点页无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	/* ================= 阶段 2：命名空间页改 / 增 + 名字校验 ================= */
	console.log("--- 阶段 2：命名空间页表格保存 → PUT …/yaml ---");
	const nsYamlPath = V.P.namespace(NS) + "/yaml";
	const beforeNSYAML = (await H.req(server.base, nsYamlPath, { session: s.session })).json?.yaml || "";
	const nsBeforeShell = namespaceDocShell(beforeNSYAML);
	H.check("造数：命名空间文档壳含 apiVersion / kind / metadata.name",
		nsBeforeShell.includes("apiVersion: anotify/v1") && nsBeforeShell.includes("kind: Namespace") && nsBeforeShell.includes("name: " + NS),
		nsBeforeShell);
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await primeScope(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		const net = watchInflight(page);
		const settle = (gate) => waitVarsRerender(page, net, NODE, NS, gate);
		const writes = [];
		page.on("request", (req) => { if (req.method() !== "GET") writes.push(req.method() + " " + req.url()); });
		await page.goto(server.base + "/namespace.html?name=" + NS, { waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace");
		await page.selectOption("#namespace-node", NODE);
		await page.locator('#namespace-effective-vars tr[data-key="NS_ONLY"] [data-act="vars-edit"]').waitFor({ timeout: 10000 });
		await net.idle(); // 切节点触发的 loadEffective 还没停：不等它，下面开编辑器会被它的重建收掉
		await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => done()))); // idle 看不见链上的下一跳，补一帧让同步重绘落地

		const nodeDoc = await H.req(server.base, V.P.node(NODE) + "?namespace=" + NS, { session: s.session });
		V.expectStatus("读节点状态", nodeDoc, 200);
		H.eq("前置：这台节点从没上报过 appliedRevision", nodeDoc.json.status.appliedRevision, "0");
		H.eq(
			"未应用的节点单独显示「尚未生效」，不是「生效中…」",
			(await page.locator("#namespace-node-status").innerText()).includes(await page.evaluate(() => window.Anotify.t("namespace.v4.node_status_pending"))),
			true,
		);
		H.eq(
			"revisions title 写「尚未生效」，不出现「已生效 0」",
			await page.locator("#namespace-node-status").getAttribute("title"),
			(await page.evaluate(() => window.Anotify.t("namespace.v4.revisions_pending"))).replace("{config}", String(nodeDoc.json.status.configRevision)),
		);

		// —— 改命名空间默认值：NS_ONLY: ns-value → ns-value-v2
		await openVarsEditor(page, "#namespace-effective-vars", '#namespace-effective-vars tr[data-key="NS_ONLY"] [data-act="vars-edit"]');
		await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="value"]').fill("ns-value-v2");
		await page.locator('#namespace-effective-vars [data-act="vars-apply"]').click();
		await saveAndWait(page, "#namespace-vars-save", "/yaml", settle);
		await page.waitForFunction(() => {
			const cell = document.querySelector('#namespace-effective-vars tr[data-key="NS_ONLY"] td.vars-value');
			return cell && cell.textContent.trim() === "ns-value-v2";
		}, null, { timeout: 10000 });
		const afterNSYAML = (await H.req(server.base, nsYamlPath, { session: s.session })).json?.yaml || "";
		H.check("保真：命名空间文档除 spec.vars 与 resourceVersion 外的行逐字不变",
			namespaceDocShell(afterNSYAML) === nsBeforeShell,
			JSON.stringify({ before: nsBeforeShell, after: namespaceDocShell(afterNSYAML) }));
		const changeDiff = lineDiff(beforeNSYAML, afterNSYAML);
		H.check("命名空间改一个 var：YAML 只有该键 + resourceVersion 变化",
			onlyVarLine(changeDiff.removed, "NS_ONLY").length === 1 && onlyVarLine(changeDiff.added, "NS_ONLY").length === 1,
			JSON.stringify(changeDiff));
		H.check("命名空间文档的 apiVersion / kind / metadata.name 逐字不变",
			afterNSYAML.includes("apiVersion: anotify/v1") && afterNSYAML.includes("kind: Namespace") && afterNSYAML.includes("name: " + NS),
			afterNSYAML);
		H.check("命名空间保存请求只打到 …/yaml（没有 /config 写）",
			writes.length >= 1 && writes.every((w) => /\/v1\/namespaces\/[^/]+\/yaml$/.test(w.split(" ")[1])),
			JSON.stringify(writes));

		// —— 非法名字：前端即时拒（apply 禁用 + 说明文案）
		await openVarsEditor(page, "#namespace-effective-vars", "#namespace-vars-add", "name");
		await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="name"]').fill("1FOO");
		await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="value"]').fill("x");
		H.check("1FOO：前端即时禁用「确定」", await page.locator('#namespace-effective-vars [data-act="vars-apply"]').isDisabled(), "apply 仍可点");
		const shapeHint = await page.locator('#namespace-effective-vars tr[data-editing="true"] .vars-hint').innerText();
		H.check("1FOO：给出名字形状说明", shapeHint.includes("A-Za-z_"), shapeHint);
		await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="name"]').fill("FOO-BAR");
		H.check("FOO-BAR：前端即时禁用「确定」", await page.locator('#namespace-effective-vars [data-act="vars-apply"]').isDisabled(), "apply 仍可点");
		await page.locator('#namespace-effective-vars [data-act="vars-cancel"]').click();

		// —— 后端也必须拒：绕过页面直接 PUT 一份含非法键的 YAML → 400 value_invalid
		const freshNs = await H.req(server.base, V.P.namespaceConfig(NS), { session: s.session });
		V.expectStatus("读命名空间 config（新鲜 CAS 令牌）", freshNs, 200);
		const badYAML = [
			"apiVersion: anotify/v1", "kind: Namespace", "metadata:", "  name: " + NS,
			"  resourceVersion: " + freshNs.json.metadata.resourceVersion,
			"spec:", "  vars:", '    "1FOO": x', "",
		].join("\n");
		const badPut = await H.req(server.base, nsYamlPath, { session: s.session, method: "PUT", body: { yaml: badYAML } });
		H.eq("后端对非法名字 → 400", badPut.status, 400);
		H.eq("后端拒绝原因 = value_invalid", badPut.json?.reason, "value_invalid");
		H.check("后端拒绝消息点名非法键", String(badPut.json?.message || "").includes("1FOO"), badPut.text.slice(0, 200));

		// —— 新增一个「被要求但缺失」的名字（JAVA_HOME）：填上后红标消失
		await openVarsEditor(page, "#namespace-effective-vars", '#namespace-effective-vars tr[data-key="JAVA_HOME"] [data-act="vars-fill"]');
		await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="value"]').fill("/usr/lib/jvm/e2e");
		await page.locator('#namespace-effective-vars [data-act="vars-apply"]').click();
		await saveAndWait(page, "#namespace-vars-save", "/yaml", settle);
		await page.waitForFunction(() => {
			const tr = document.querySelector('#namespace-effective-vars tr[data-key="JAVA_HOME"]');
			return tr && tr.dataset.missing === "false";
		}, null, { timeout: 10000 });
		const filledYAML = (await H.req(server.base, nsYamlPath, { session: s.session })).json?.yaml || "";
		H.check("新增 JAVA_HOME 写进了命名空间文档", yamlLine(filledYAML, "JAVA_HOME").includes("/usr/lib/jvm/e2e"), filledYAML);
		H.check("新增只加一个键：NS_ONLY 仍是改后的值", yamlLine(filledYAML, "NS_ONLY").includes("ns-value-v2"), filledYAML);
		H.check("命名空间页无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	console.log("--- 边界：total: null 的文档原样贴回（issue #570） ---");
	const BARE = "anode-vars-bare";
	const bareCreated = await H.req(server.base, V.P.nodes(), {
		session: s.session,
		body: { apiVersion: V.API_VERSION, kind: "Node", metadata: { name: BARE }, spec: { namespaces: [NS] } },
	});
	V.expectStatus("登记 bare 节点（spec 不带 limits）", bareCreated, 201);
	const barePath = V.P.node(BARE) + "/yaml";
	const bareBefore = (await H.req(server.base, barePath, { session: s.session })).json?.yaml || "";
	H.check("边界前提：没有 limits.total 的节点，读面写成显式 total: null",
		bareBefore.includes("total: null"), bareBefore);
	const barePut = await H.req(server.base, barePath, { session: s.session, method: "PUT", body: { yaml: bareBefore } });
	V.expectStatus("边界：把 total: null 的原文原样贴回 → 200", barePut, 200);
	const bareAfter = (await H.req(server.base, barePath, { session: s.session })).json?.yaml || "";
	H.check("边界：回写后文档除 resourceVersion 外逐字不变",
		yamlWithoutLine(bareAfter, "resourceVersion:") === yamlWithoutLine(bareBefore, "resourceVersion:"),
		JSON.stringify({ before: bareBefore, after: bareAfter }));
	H.check("边界：读面语义不变（仍写显式 total: null）", bareAfter.includes("total: null"), bareAfter);
	const bareCfg = await H.req(server.base, V.P.nodeConfig(BARE), { session: s.session });
	H.check("边界：显式 null 没有落成 limits.total 键（= 不压住下层）",
		!("total" in (bareCfg.json?.limits || {})), JSON.stringify(bareCfg.json?.limits));

	/* ================= #546：刷新不许静默吃掉未保存的编辑 ================= */
	console.log("--- #546：后台刷新 / 手动刷新遇未保存改动 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await primeScope(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		const nodeReads = [];
		page.on("request", (req) => {
			const u = new URL(req.url());
			if (req.method() === "GET" && u.pathname === "/v1/nodes/" + NODE && u.searchParams.get("namespace") === NS) nodeReads.push(req.url());
		});
		await page.goto(server.base + "/node.html?id=" + NODE, { waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace");
		await page.locator('#node-vars-table tr[data-key="NODE_ONLY"] [data-act="vars-edit"]').waitFor({ timeout: 10000 });

		const state = () => page.evaluate(() => {
			const cell = document.querySelector('#node-vars-table tr[data-key="NODE_ONLY"] td.vars-value');
			const save = document.getElementById("node-vars-save");
			const paused = document.getElementById("node-vars-paused");
			return { value: cell ? cell.textContent.trim() : null, saveDisabled: save.disabled === true, paused: !paused.hidden, pausedText: paused.textContent.trim() };
		});
		/* 后台刷新由「切回标签页」触发：headless 切不出真的 hidden→visible，派发同名事件驱动同一个 handler。 */
		const background = () => page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
		const frame = () => page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
		const expects = await page.evaluate(() => ({ paused: window.Anotify.t("nodes.v4.vars_refresh_paused"), confirm: window.Anotify.t("nodes.v4.vars_refresh_confirm") }));
		/* 弹层关闭是 140ms 退场（closeModal 先加 .is-closing、计时到点才写 .hidden）：判据取 .hidden 类，用可见性会踩 #547。 */
		const dialogNow = () => page.evaluate(() => {
			const dlg = document.getElementById("anotify-dialog");
			const txt = (id) => (document.getElementById(id)?.textContent || "").trim();
			return {
				hidden: !dlg || dlg.classList.contains("hidden"),
				closing: !!dlg && dlg.classList.contains("is-closing"),
				title: txt("anotify-dialog-title"),
				body: txt("anotify-dialog-body"),
				editing: document.querySelectorAll('#node-vars-table tr[data-editing="true"]').length,
				dirty: document.getElementById("node-vars-save").disabled !== true,
				paused: !document.getElementById("node-vars-paused").hidden,
				visibleBackdrops: Array.from(document.querySelectorAll(".modal-backdrop:not(.hidden)")).map((e) => e.id || e.className),
			};
		});
		const waitDialogClosed = async (why) => { // 收尾只等条件（closeModal 计时真的写下 .hidden），不 sleep 猜时长
			try {
				await page.waitForFunction(() => {
					const dlg = document.getElementById("anotify-dialog");
					return !dlg || dlg.classList.contains("hidden");
				}, null, { timeout: 5000 });
			} catch {
				const now = await dialogNow();
				throw new Error(`${why}：确认框没收掉（${JSON.stringify(now)}）—— 下一个用例的断言会把这件事误报成「守卫有问题」`);
			}
		};

		console.log("--- ① 改一行不保存 → 后台刷新整轮跳过（输入 / 脏标记 / 提示都在，且一个读请求都不发）---");
		await openVarsEditor(page, "#node-vars-table", '#node-vars-table tr[data-key="NODE_ONLY"] [data-act="vars-edit"]');
		await page.locator('#node-vars-table tr[data-editing="true"] input[data-field="value"]').fill("draft-546");
		await page.locator('#node-vars-table [data-act="vars-apply"]').click();
		const readsBeforeBackground = nodeReads.length;
		await background();
		await frame();
		const afterBackground = await state();
		H.eq("① 后台刷新后行里还是未保存的草稿", afterBackground.value, "draft-546");
		H.eq("① 后台刷新后保存按钮仍 enabled", afterBackground.saveDisabled, false);
		H.eq("① 跳过时表格上方给一行说明", [afterBackground.paused, afterBackground.pausedText], [true, expects.paused]);
		H.eq("① 整轮跳过：没有发出任何节点读请求", nodeReads.length, readsBeforeBackground);

		console.log("--- ② 还没 apply 的那一行（没有脏标记）也活过后台刷新 ---");
		await openVarsEditor(page, "#node-vars-table", "#node-vars-add", "name");
		await page.locator('#node-vars-table tr[data-editing="true"] input[data-field="name"]').fill("PENDING_546");
		await page.locator('#node-vars-table tr[data-editing="true"] input[data-field="value"]').fill("pending-value");
		await background();
		await frame();
		H.eq("② 后台刷新不吃掉编辑中的那一行", await page.locator('#node-vars-table tr[data-editing="true"] input[data-field="value"]').inputValue(), "pending-value");
		await page.locator('#node-vars-table [data-act="vars-cancel"]').click();

		console.log("--- ③ 用户点刷新照样脏 → 先确认；取消 → 输入原样保留、整次刷新没发生 ---");
		const readsBeforeCancel = nodeReads.length;
		await page.locator("#node-refresh").click();
		await page.locator("#anotify-dialog [data-dialog-ok]").waitFor({ state: "visible", timeout: 5000 });
		H.eq("③ 手动刷新遇未保存改动 → 先出确认框，文案与「放弃改动」同一套口径", (await page.locator("#anotify-dialog-body").innerText()).trim(), expects.confirm);
		await page.locator("#anotify-dialog [data-dialog-cancel]").click();
		await waitDialogClosed("③ 取消刷新后的收尾");
		const afterCancel = await state();
		H.eq("③ 取消刷新 → 草稿原样保留", afterCancel.value, "draft-546");
		H.eq("③ 取消刷新 → 保存按钮仍 enabled", afterCancel.saveDisabled, false);
		H.eq("③ 取消整次刷新：没有发出任何节点读请求", nodeReads.length, readsBeforeCancel);

		console.log("--- ④ 确认刷新 → 按服务器当前值重建，脏标记与提示一起收掉 ---");
		await page.locator("#node-refresh").click();
		await page.locator("#anotify-dialog [data-dialog-ok]").click();
		await page.waitForFunction(() => {
			const cell = document.querySelector('#node-vars-table tr[data-key="NODE_ONLY"] td.vars-value');
			return cell && cell.textContent.trim() === "node-value-v2" && document.getElementById("node-vars-save").disabled === true;
		}, null, { timeout: STATE_WAIT });
		await waitDialogClosed("④ 确认刷新后的收尾");
		const afterConfirm = await state();
		H.eq("④ 确认刷新 → 表格回到服务器当前值", afterConfirm.value, "node-value-v2");
		H.eq("④ 刷新真的发生后暂停提示自己收掉", afterConfirm.paused, false);

		console.log("--- ⑤ 对照组：没改动时后台刷新照常生效（表格跟着服务器更新，不弹确认框）---");
		/* 前置先自证干净：红在这里是「上一个用例没清干净」（测试时序），与 ⑤ 那条产品行为断言分开记，才知道该修哪边。 */
		await waitDialogClosed("⑤ 前置：④ 的确认框收尾");
		const pre = await dialogNow();
		H.eq("⑤ 前置：④ 的确认框已收掉（.hidden；没清干净 = 前置问题，不是守卫问题）", pre.hidden, true);
		H.eq("⑤ 前置：无未保存改动（保存按钮 disabled）", pre.dirty, false);
		H.eq("⑤ 前置：没有编辑中的行", pre.editing, 0);
		H.eq("⑤ 前置：没有「暂停刷新」提示", pre.paused, false);
		H.eq("⑤ 前置：页面上没有可见弹层", pre.visibleBackdrops, []);
		const nodeDoc = (await H.req(server.base, V.P.node(NODE) + "/yaml", { session: s.session })).json;
		const bumped = String(nodeDoc.yaml).replace(/^(\s*)NODE_ONLY: .*$/m, "$1NODE_ONLY: server-bumped-546");
		H.check("⑤ 对照组造数：节点的 NODE_ONLY 行被改到 server-bumped-546", bumped !== nodeDoc.yaml, bumped.slice(0, 160));
		V.expectStatus("⑤ 对照组造数：直接 PUT 节点 YAML", await H.req(server.base, V.P.node(NODE) + "/yaml", { session: s.session, method: "PUT", body: { yaml: bumped } }), 200);
		const readsBeforeClean = nodeReads.length;
		await background();
		await page.waitForFunction(() => {
			const cell = document.querySelector('#node-vars-table tr[data-key="NODE_ONLY"] td.vars-value');
			return cell && cell.textContent.trim() === "server-bumped-546";
		}, null, { timeout: STATE_WAIT });
		H.check("⑤ 未改动时刷新照常生效：真的重读了节点读面并重建了表格", nodeReads.length > readsBeforeClean, `${readsBeforeClean} → ${nodeReads.length}`);
		/* 按正文文案认「刷新确认」那一个，不数页面上 dialog 的个数：全局计数会被无关弹层污染，也说不清红的是哪一个。 */
		const seen = await dialogNow();
		H.check("⑤ 不脏时后台刷新不弹刷新确认框（按正文文案认那一个）", seen.hidden || seen.body !== expects.confirm,
			`可见弹层：标题=${JSON.stringify(seen.title)} 正文=${JSON.stringify(seen.body)} closing=${seen.closing}`);
		H.eq("⑤ 不脏时没有暂停提示", (await state()).paused, false);
		H.check("节点页无 JS pageerror（#546 阶段）", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	/* ================= #639：页头「刷新」不许静默覆盖未保存的 vars 草稿 ================= */
	console.log("--- #639：命名空间页页头刷新遇未保存的草稿 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await primeScope(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		const net = watchInflight(page);
		const frame = () => page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
		const configPath = V.P.namespaceConfig(NS);
		const configReads = []; // 只数命名空间 config 的 GET：它就是被页头刷新丢掉的那份草稿的来源，比数「所有请求」精确
		const isConfigGet = (req) => req.method() === "GET" && new URL(req.url()).pathname === configPath;
		page.on("request", (req) => { if (isConfigGet(req)) configReads.push(req.url()); });
		await page.goto(server.base + "/namespace.html?name=" + NS, { waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace");
		/* 等首轮加载落地：YAML 编辑框回填并解禁，原始值也由它写入。 */
		await page.waitForFunction(() => {
			const ta = document.getElementById("namespace-yaml-editor");
			return ta && ta.disabled === false && ta.value.trim() !== "";
		}, null, { timeout: STATE_WAIT });
		H.eq("#1124 命名空间页高级原始编辑区默认收起", await page.locator("#ns-advanced").evaluate((el) => el.open === true), false);
		await H.expandDetails(page, "#ns-advanced");
		const expects = await page.evaluate(() => ({ confirm: window.Anotify.t("nodes.v4.reload_confirm") }));
		const DRAFT = [
			"apiVersion: anotify/v1",
			"kind: Namespace",
			"metadata:",
			"  name: " + NS,
			'  resourceVersion: "draft-639"',
			"spec:",
			"  vars:",
			"    DRAFT_639: unsaved",
			"",
		].join("\n");
		const textarea = page.locator("#namespace-yaml-editor");
		const dialogNow = () => page.evaluate(() => {
			const dlg = document.getElementById("anotify-dialog");
			return { hidden: !dlg || dlg.classList.contains("hidden"), closing: !!dlg && dlg.classList.contains("is-closing"), body: (document.getElementById("anotify-dialog-body")?.textContent || "").trim() };
		});
		const waitDialogClosed = async (why) => { // 收尾只等条件（closeModal 计时真的写下 .hidden），不 sleep 猜时长
			try {
				await page.waitForFunction(() => {
					const dlg = document.getElementById("anotify-dialog");
					return !dlg || dlg.classList.contains("hidden");
				}, null, { timeout: 5000 });
			} catch {
				throw new Error(`${why}：确认框没收掉（${JSON.stringify(await dialogNow())}）—— 下一个用例的断言会把这件事误报成「守卫有问题」`);
			}
		};

		console.log("--- ① 有草稿 → 页头刷新先确认；取消 → 草稿保留、整次刷新没发生 ---");
		await textarea.fill(DRAFT);
		const readsBeforeCancel = configReads.length;
		await page.locator("#ns-refresh").click();
		await page.locator("#anotify-dialog [data-dialog-ok]").waitFor({ state: "visible", timeout: 5000 });
		H.eq("① #ns-refresh 遇未保存的草稿 → 先确认，文案与「重新加载」逐字相同", (await page.locator("#anotify-dialog-body").innerText()).trim(), expects.confirm);
		await page.locator("#anotify-dialog [data-dialog-cancel]").click();
		await waitDialogClosed("① 取消刷新后的收尾");
		H.eq("① 取消 → 编辑框里的草稿原样保留", await textarea.inputValue(), DRAFT);
		H.eq("① 取消整次刷新：没有发出任何命名空间 config 读请求", configReads.length, readsBeforeCancel);

		console.log("--- ② 同一份草稿改成确认 → 刷新真的发生（草稿这次是被问过才丢的）---");
		await page.locator("#ns-refresh").click();
		await page.locator("#anotify-dialog [data-dialog-ok]").waitFor({ state: "visible", timeout: 5000 });
		await page.locator("#anotify-dialog [data-dialog-ok]").click();
		await page.waitForFunction(() => !document.getElementById("namespace-yaml-editor").value.includes("DRAFT_639"), null, { timeout: STATE_WAIT });
		H.check("② 确认刷新 → 编辑框回到服务端值", !(await textarea.inputValue()).includes("DRAFT_639"), await textarea.inputValue());
		H.check("② 确认刷新 → 真的重读了 …/config", configReads.length > readsBeforeCancel, `${readsBeforeCancel} → ${configReads.length}`);
		await waitDialogClosed("② 确认刷新后的收尾");
		await net.idle(); await frame(); // loadAll 是多跳：等收尾停下，再让同步重绘落地（④ 的开编辑器不能被它的重建收掉）

		console.log("--- ③ 无草稿时刷新不弹框（对照组：不是无条件拦截）---");
		const readsBeforeClean = configReads.length;
		const [cleanResp] = await Promise.all([
			page.waitForResponse((r) => r.request().method() === "GET" && new URL(r.url()).pathname === configPath, { timeout: STATE_WAIT }),
			page.locator("#ns-refresh").click(),
		]);
		H.eq("③ 无草稿时页头刷新照常发出 config 读（没有被守卫拦下）", cleanResp.status(), 200);
		H.eq("③ 无草稿时刷新不弹确认框", (await dialogNow()).hidden, true);
		H.check("③ 刷新真的发生了一次", configReads.length > readsBeforeClean, `${readsBeforeClean} → ${configReads.length}`);
		await net.idle(); await frame();

		console.log("--- ④ 右侧表格里未保存的行也是草稿：刷新同样先问，取消后行还在 ---");
		await page.locator("#namespace-vars-add").click();
		await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="name"]').fill("PENDING_639");
		await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="value"]').fill("pending-639");
		const readsBeforeTable = configReads.length;
		await page.locator("#ns-refresh").click();
		await page.locator("#anotify-dialog [data-dialog-ok]").waitFor({ state: "visible", timeout: 5000 });
		H.eq("④ 表格草稿遇到刷新 → 先确认（同一条文案）", (await page.locator("#anotify-dialog-body").innerText()).trim(), expects.confirm);
		await page.locator("#anotify-dialog [data-dialog-cancel]").click();
		await waitDialogClosed("④ 取消刷新后的收尾");
		H.eq("④ 取消 → 编辑中的那一行还在，刚填的值没被重画掉",
			await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="value"]').inputValue(), "pending-639");
		H.eq("④ 取消整次刷新：没有发出 config 读", configReads.length, readsBeforeTable);
		await page.locator('#namespace-effective-vars [data-act="vars-cancel"]').click();

		console.log("--- ⑤ 未保存的草稿在刷新/关标签时弹浏览器原生 beforeunload ---");
		await textarea.fill(DRAFT);
		await page.keyboard.press("Tab"); // 真 Chrome 的 beforeunload 只在本轮有用户手势后才弹
		await page.evaluate(() => { window.__varsUnloadSentinel = "alive"; }); // 哨兵：文档没换 = 刷新真被拦下
		const unloadPrompt = page.waitForEvent("dialog", { timeout: 8000 });
		page.reload({ timeout: 8000 }).catch(() => "aborted"); // 不 await：dismiss 之后它要等到超时才结算
		const unloadDialog = await unloadPrompt;
		H.eq("⑤ 有草稿时刷新 → 先弹原生 beforeunload", unloadDialog.type(), "beforeunload");
		await unloadDialog.dismiss();
		H.eq("⑤ 选「留下」→ 页面没刷新（哨兵还在），草稿原样保留",
			[await page.evaluate(() => window.__varsUnloadSentinel), await textarea.inputValue()], ["alive", DRAFT]);

		H.check("命名空间页无 JS pageerror（#639 阶段）", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	console.log("--- #932：命名空间页切节点遇未保存的表格草稿 ---");
	const ALT = "anode-vars-alt";
	V.expectStatus("造数：登记第二台节点（切节点用人）", await H.req(server.base, V.P.nodes(), {
		session: s.session,
		body: { apiVersion: V.API_VERSION, kind: "Node", metadata: { name: ALT }, spec: { namespaces: [NS] } },
	}), 201);
	await declareNode(server.base, s.session, ALT, NS);
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await primeScope(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		const altReads = [];
		page.on("request", (req) => {
			if (req.method() === "GET" && new URL(req.url()).pathname === V.P.node(ALT)) altReads.push(req.url());
		});
		await page.goto(server.base + "/namespace.html?name=" + NS, { waitUntil: "load", timeout: 15000 });
		await H.waitForAppReady(page, "workspace");
		await page.selectOption("#namespace-node", NODE);
		await page.locator('#namespace-effective-vars tr[data-key="NODE_ONLY"] [data-act="vars-edit"]').waitFor({ timeout: 10000 });
		await page.locator('#namespace-nodes tr[data-node="' + ALT + '"]').waitFor({ timeout: 10000 });
		const draftNow = () => page.evaluate(() => {
			const cell = document.querySelector('#namespace-effective-vars tr[data-key="NODE_ONLY"] td.vars-value');
			return {
				value: cell ? cell.textContent.trim() : null,
				saveDisabled: document.getElementById("namespace-vars-save").disabled === true,
				node: document.getElementById("namespace-node").value,
			};
		});
		const dialogBody = () => page.evaluate(() => (document.getElementById("anotify-dialog-body")?.textContent || "").trim());
		const waitDialogClosed = async (why) => {
			try {
				await page.waitForFunction(() => {
					const dlg = document.getElementById("anotify-dialog");
					return !dlg || dlg.classList.contains("hidden");
				}, null, { timeout: 5000 });
			} catch {
				throw new Error(why + "：确认框没收掉（下一个用例的断言会把这件事误报成「守卫有问题」）");
			}
		};
		const expects = await page.evaluate(() => window.Anotify.t("nodes.v4.reload_confirm"));

		console.log("--- ① 改一行不保存 → 点另一台节点先确认；取消 → 草稿与选中节点都留在原处 ---");
		await openVarsEditor(page, "#namespace-effective-vars", '#namespace-effective-vars tr[data-key="NODE_ONLY"] [data-act="vars-edit"]');
		await page.locator('#namespace-effective-vars tr[data-editing="true"] input[data-field="value"]').fill("draft-932");
		await page.locator('#namespace-effective-vars [data-act="vars-apply"]').click();
		H.eq("① 切节点前：草稿已落到行里、保存按钮可用", await draftNow(), { value: "draft-932", saveDisabled: false, node: NODE });
		await page.locator('#namespace-nodes tr[data-node="' + ALT + '"]').click();
		await page.locator("#anotify-dialog [data-dialog-ok]").waitFor({ state: "visible", timeout: 5000 });
		H.eq("① 切节点遇未保存的表格草稿 → 先确认（与页头刷新同一条文案）", await dialogBody(), expects);
		await page.locator("#anotify-dialog [data-dialog-cancel]").click();
		await waitDialogClosed("① 取消切节点后的收尾");
		H.eq("① 取消后草稿还在、保存按钮仍可用、选中节点退回原处", await draftNow(), { value: "draft-932", saveDisabled: false, node: NODE });
		H.eq("① 取消整次切节点：没有发出新节点的读请求", altReads.length, 0);

		console.log("--- ② 同一份草稿改成确认 → 真的切过去（草稿是被问过才丢的）---");
		await page.locator('#namespace-nodes tr[data-node="' + ALT + '"]').click();
		await page.locator("#anotify-dialog [data-dialog-ok]").waitFor({ state: "visible", timeout: 5000 });
		await page.locator("#anotify-dialog [data-dialog-ok]").click();
		await page.waitForFunction((alt) => {
			const cell = document.querySelector('#namespace-effective-vars tr[data-key="NODE_ONLY"] td.vars-value');
			return document.getElementById("namespace-node").value === alt && (!cell || cell.textContent.trim() !== "draft-932");
		}, ALT, { timeout: STATE_WAIT });
		await waitDialogClosed("② 确认切节点后的收尾");
		const afterSwitch = await draftNow();
		H.eq("② 确认后选中节点就是新节点", afterSwitch.node, ALT);
		H.check("② 确认后表格按服务器当前值重建（草稿没有留下来）", afterSwitch.value !== "draft-932", JSON.stringify(afterSwitch));
		H.check("② 真的重读了新节点的读面", altReads.length > 0, String(altReads.length));
		H.check("命名空间页无 JS pageerror（#932 阶段）", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	console.log("--- #631：命名空间列表的创建与删除 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		const uiText = (key) => page.evaluate((k) => window.Anotify.t(k), key);
		const rowOf = (name) => page.locator("#ns-list .nsl-row").filter({ has: page.locator(`[data-ns="${name}"]`) });
		const openDelete = async (name) => {
			await rowOf(name).locator(".act-more").click();
			await rowOf(name).locator('[data-act="ns-delete"]').click();
		};
		const openList = async () => {
			await page.goto(server.base + "/namespaces.html", { waitUntil: "load", timeout: 15000 });
			await H.waitForAppReady(page, "workspace");
			await page.locator('#ns-list [data-ns="default"]').waitFor({ timeout: 10000 });
		};
		await openList();
		const nsBefore = (await H.req(server.base, V.P.namespaces(), { session: s.session })).json.items.length;

		console.log("--- ① 创建弹层：slug 即时校验 + 重名 409 就地报错 ---");
		await page.locator("#ns-create").click();
		await page.locator("#ns-create-name").waitFor();
		await page.locator("#ns-create-name").fill("Bad_Name");
		H.eq("① 非法 slug → 「创建」禁用", await page.locator("#ns-create-ok").isDisabled(), true);
		H.eq("① 非法 slug → 字段错误可见", await page.locator("#ns-create-name-error").isVisible(), true);
		await page.locator("#ns-create-name").fill("default");
		H.eq("① 合法 slug → 「创建」可用", await page.locator("#ns-create-ok").isDisabled(), false);
		await page.locator("#ns-create-ok").click();
		await page.locator("#ns-create-error").waitFor({ state: "visible", timeout: 5000 });
		H.eq(
			"① 重名 → 弹层里就地给出「已经有叫 default 的命名空间了」",
			(await page.locator("#ns-create-error").innerText()).trim(),
			(await uiText("scope.new_ns_taken")).replace("{name}", "default"),
		);
		await page.keyboard.press("Escape");
		await page.waitForFunction(() => !document.getElementById("ns-create-name"), null, { timeout: 5000 });
		const nsAfterCancel = await H.req(server.base, V.P.namespaces(), { session: s.session });
		H.eq("① Esc 关掉弹层且没有创建任何命名空间", nsAfterCancel.json.items.length, nsBefore);

		console.log("--- ② 合法 slug：弹层创建 → 详情页 ---");
		await page.locator("#ns-create").click();
		await page.locator("#ns-create-name").fill("e2e-created");
		await page.locator("#ns-create-ok").click();
		await page.waitForURL(/namespace\.html\?name=e2e-created/, { timeout: 10000 });
		V.expectStatus("② 弹层创建真的落库", await H.req(server.base, V.P.namespace("e2e-created"), { session: s.session }), 200);
		H.eq(
			"② 创建成功的提示落在落地页（不在卸载前的那一帧空转）",
			(await page.locator("#anotify-toast-host").innerText()).includes((await uiText("scope.new_ns_created")).replace("{name}", "e2e-created")),
			true,
		);

		console.log("--- ③ 非空删除：409 → 阻塞清单 → 「输入名字才能级联」 ---");
		V.expectStatus("③ 造数：给 e2e-created 建一个能力", await V.createCapability(server.base, s.session, "e2e-created", V.capabilityBody({ name: "blocker" })), 201);
		await openList();
		await openDelete("e2e-created");
		await page.locator("#anotify-dialog [data-dialog-ok]").click();
		await page.locator("#ns-delete-blockers li").first().waitFor({ timeout: 10000 });
		H.eq(
			"③ 阻塞清单逐条列出 409 causes（能力 1）",
			await page.locator("#ns-delete-blockers li").allInnerTexts(),
			[(await uiText("namespaces.v4.col_capabilities")) + " 1"],
		);
		H.eq("③ 有可清理页 → 「去清理」可见", await page.locator("#ns-delete-cleanup").isVisible(), true);
		H.eq("③ 开关未点前不显示级联按钮", await page.locator("#ns-delete-force").isHidden(), true);
		await page.locator("#ns-delete-force-toggle").click();
		H.eq("③ 输入名字前级联按钮禁用", await page.locator("#ns-delete-force").isDisabled(), true);
		await page.locator("#ns-delete-expect").fill("e2e-create");
		H.eq("③ 名字差一个字仍禁用", await page.locator("#ns-delete-force").isDisabled(), true);
		await page.locator("#ns-delete-expect").fill("e2e-created");
		H.eq("③ 名字精确匹配才可用", await page.locator("#ns-delete-force").isDisabled(), false);
		await page.locator("#ns-delete-force").click();
		await page.waitForFunction(() => document.getElementById("ns-delete").classList.contains("hidden"), null, { timeout: 10000 });
		V.expectStatus("③ 级联后命名空间 404", await H.req(server.base, V.P.namespace("e2e-created"), { session: s.session }), 404);
		H.eq("③ 列表里不再有它", await page.locator('#ns-list [data-ns="e2e-created"]').count(), 0);

		console.log("--- ④ 删除当前范围（另一标签页刚改过 localStorage）→ 范围自愈落盘 ---");
		V.expectStatus("④ 造数：建空的 e2e-heal", await V.createNamespace(server.base, s.session, "e2e-heal"), 201);
		await openList();
		await rowOf("e2e-heal").locator(".act-more").waitFor({ timeout: 10000 });
		await page.evaluate(() => localStorage.setItem("anotify.scope", JSON.stringify({ namespace: "e2e-heal" })));
		H.eq("④ 前置：另一标签页把盘上范围改到 e2e-heal（本页内存仍是 default）", await page.evaluate(() => window.Anotify.readScope().namespace), "e2e-heal");
		await openDelete("e2e-heal");
		await page.locator("#anotify-dialog [data-dialog-ok]").click();
		await page.waitForFunction(() => JSON.parse(localStorage.getItem("anotify.scope") || "{}").namespace === "default", null, { timeout: 10000 });
		H.eq("④ 删掉当前范围 → localStorage 自愈到 default", await page.evaluate(() => window.Anotify.readScope().namespace), "default");
		H.check(
			"④ 自愈提示说清切换到了哪个命名空间",
			(await page.locator("#anotify-toast-host").innerText()).includes("default"),
			await page.locator("#anotify-toast-host").innerText(),
		);
		V.expectStatus("④ 空的命名空间一次确认即可删", await H.req(server.base, V.P.namespace("e2e-heal"), { session: s.session }), 404);

		console.log("--- ⑤ CAS 过期：另一处改过 rv 后删除 → stale 提示、命名空间仍在 ---");
		V.expectStatus("⑤ 造数：建空的 e2e-stale", await V.createNamespace(server.base, s.session, "e2e-stale"), 201);
		await openList();
		const staleCfg = await H.req(server.base, V.P.namespaceConfig("e2e-stale"), { session: s.session });
		V.expectStatus("⑤ 读配置的 CAS 令牌", staleCfg, 200);
		V.expectStatus("⑤ 另一处先写一次（抬 rv，列表页手里的令牌随即过期）", await H.req(server.base, V.P.namespaceConfig("e2e-stale"), {
			session: s.session,
			method: "PUT",
			body: { metadata: { resourceVersion: staleCfg.json.metadata.resourceVersion }, vars: { E2E_STALE_BUMP: "1" } },
		}), 200);
		await openDelete("e2e-stale");
		await page.locator("#anotify-dialog [data-dialog-ok]").click();
		await page.locator("#anotify-toast-host [data-error-bar]").waitFor({ timeout: 10000 });
		H.eq(
			"⑤ 删除失败 → stale 文案（不是静默失败，也不走「被阻塞」弹层）",
			(await page.locator("#anotify-toast-host [data-error-bar] span.flex-1").innerText()).trim(),
			await uiText("namespaces.v4.stale"),
		);
		H.eq("⑤ 列表里它还在（删除没发生）", await page.locator('#ns-list [data-ns="e2e-stale"]').count(), 1);
		H.check("⑤ stale 失败没有 pageerror", errs.length === 0, errs[0]?.slice(0, 160));
		V.expectStatus("⑤ 命名空间没被删掉", await H.req(server.base, V.P.namespace("e2e-stale"), { session: s.session }), 200);
		const staleNow = await H.req(server.base, V.P.namespace("e2e-stale"), { session: s.session });
		V.expectStatus("⑤ 清理：用刷新后的令牌删掉 e2e-stale", await H.req(server.base, V.P.namespace("e2e-stale") + "?resourceVersion=" + encodeURIComponent(staleNow.json.metadata.resourceVersion), { session: s.session, method: "DELETE" }), 204);

		H.check("命名空间列表页无 JS pageerror（#631 阶段）", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	const passed = H.summary("vars_ui");
	await browser.close();
	server.stop();
	process.exit(passed ? 0 : 1);
}

main().catch(async (e) => {
	console.error(e);
	try {
		await browser?.close();
		server?.stop();
	} catch {
		/* 清理失败不掩盖原始错误 */
	}
	process.exit(1);
});
