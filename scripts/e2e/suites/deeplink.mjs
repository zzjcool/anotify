#!/usr/bin/env node
/* SUITE: deeplink — 点击通知 → task.html?id=<taskId> 展示任务详情
 *
 * #80 之后旧「通知/消息」模型已下线（/v1/notify、/v1/notifications 删除），
 * 深链的目标从「消息详情」变成「任务详情」。v4 迁移后覆盖（锚点随 #335 前端重写换到
 * 新 DOM，断言强度不降反升：改成判精确值 / 精确锚点，而不是全页 textContent 找词）：
 *
 *  A. 提交事件后建出任务 → task.html?id=<taskId> 展示完整事实
 *     （#msg-title = 能力@版本、#msg-sub = ns · 任务 ID、#task-facts 里的 nodeName/digest）
 *  B. **详情页不再显示 out 字段**（P1.5 退役 + 迁移 28 删列）：路由结果只存在于
 *     emission，任务行上没有这个维度；#msg-content 里残留的 out 文案会被这条钉住
 *  C. 任务链入口：详情页的「查看链路」指向 trace.html?...&traceUID=<该 trace>
 *  D. 任务列表契约（v4：ns 进路径 + 列表信封 items[]）：未登录 401 / traceId 过滤 /
 *     空列表为 []
 *  E. 首页 ?msg=<taskId>（历史推送深链）重定向到 task.html?id=<taskId>
 *  F. 未登录点深链 → 跳登录页时 next 保留 task.html?id=
 *  G. 不存在的 id → 页面降级到统一的「找不到」组件（#576）、无 JS pageerror
 *
 * 造数走 v4 的真实产品路径：能力（信封）→ 源 targets（入口边）→ 登记节点 + 签发令牌
 * + WS hello + config.applied + 部署回执 → 投递事件。派发证据用 tasks 行的
 * node_id/assignment_id/node_name（v4 的 assign 只记候选，phase 仍是 pending）。
 */
import * as H from "../lib/harness.mjs";
import * as V from "../lib/v4.mjs";

let server, browser;

async function injectSession(ctx, sessionValue, base) {
	let u;
	try {
		u = new URL(base);
	} catch {
		throw new Error("server.base 非法: " + base);
	}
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

async function main() {
	H.startTimer();
	console.log("=== SUITE: deeplink（任务深链 task.html?id=<taskId>）===");
	server = await H.startServer({ suiteName: "deeplink", rpId: "localhost" });
	const s = H.seed(server.dbPath, "deeplink");

	// v4 没有 `/v1/edges` 写入口：边是**只读派生投影**（能力边来自 `spec.next`，
	// 入口边来自 `source.spec.targets`，api-conventions §9 / A5）。所以这里改用语
	// 资源本身表达同一条拓扑：`deeplink.src --go--> review`。
	const NS = V.DEFAULT_NS;
	const cap = await V.mkCapability(server.base, s.session, "review", {
		body: V.capabilityBody({ name: "review" }),
	});
	await V.mkSource(server.base, s.session, "deeplink.src", {
		namespace: NS,
		targets: [{ capability: "review" }],
	});

	// 边投影：入口边的左端是**源名**（不是能力名），右端是**引用**（name / name@version）。
	const edgesResp = await H.req(server.base, V.P.edges(NS), { session: s.session });
	V.expectStatus("读边投影 …/edges → 200", edgesResp, 200);
	const edgeItems = Array.isArray(edgesResp.json?.items) ? edgesResp.json.items : null;
	H.check("边投影是 {items:[…]} 列表（v4：没有 Edge 资源）", !!edgeItems, V.brief(edgesResp));
	const entryEdge = (edgeItems || []).find((e) => e.kind === "source" && e.from === "deeplink.src");
	H.check(
		"入口边 deeplink.src → review（引用口径，kind=source）",
		!!entryEdge && entryEdge.to === "review",
		JSON.stringify(edgeItems),
	);
	// v3 的 Edge 视图带 `toCapabilityId` / `fromCapabilityId` 两个字段；v4 的投影**刻意
	// 只给引用**（前端图按 name@version 连，id 由请求方解析）。等价的强断言是：
	// 引用能在这个 ns 里解析到一个真实能力，且入口边的左端不会被当成能力名。
	const resolved = await H.req(server.base, V.P.capability(NS, entryEdge?.to || "review"), { session: s.session });
	V.expectStatus("边上的引用解析到真实能力 → 200", resolved, 200);
	H.eq("解析到的正是刚建的 review", resolved.json?.metadata?.uid, cap.id);
	H.check(
		"入口边的左端是源名，不是能力（没有 capability 类边从 deeplink.src 出发）",
		!(edgeItems || []).some((e) => e.kind === "capability" && e.from === "deeplink.src"),
		JSON.stringify(edgeItems),
	);

	// 节点：v4 的「节点能跑某任务」= 登记 → 签发令牌 → WS hello → config.applied →
	// 部署回执（deployments.state=applied），判定在 store.EligibleNodesForTask。
	// 这里走真实产品路径造这台节点（不直插 nodes：v4 已删 node_capabilities 那张表）。
	const node = await V.bringUpEligibleNode(server.base, s.session, {
		name: "deeplink-node",
		namespace: NS,
		slots: 1,
	});
	await V.deployApplied(server.base, s.session, node, cap, NS);

	// ---------- 提交事件 → 建出任务 ----------
	const ev = await V.ingestEvent(server.base, s.sendKey, NS, {
		source: "deeplink.src",
		type: "go",
		payload: { title: "深链验证-构建完成", cwd: "/repo/prod" },
	});
	H.eq("提交事件 → 200", ev.status, 200);
	const traceId = ev.json?.traceId;
	const tasks0 = ev.json?.tasks || [];
	H.check("事件建出任务", tasks0.length >= 1, JSON.stringify({
		tasks: tasks0,
		pruned: ev.json?.pruned,
	}));
	const taskId = tasks0[0]?.taskId;
	H.check("任务有 ID", typeof taskId === "string" && taskId.length > 0, JSON.stringify(tasks0[0]));
	H.eq("任务能力是 review", tasks0[0]?.capability, "review");

	// assign 只记候选（phase 仍可能 pending），派到了的证据是 node_id + assignment_id 写上。
	const dispatchedRow = await V.poll(
		`任务 ${taskId} 被派到节点 ${node.name}`,
		() => {
			const row = V.readTaskRow(server.dbPath, taskId);
			return row && row.node_id && row.assignment_id ? row : null;
		},
		{ timeoutMs: 20000, intervalMs: 200 },
	);
	H.eq("任务派到真节点（node_name）", dispatchedRow.node_name, node.name);

	// ---------- D. 任务列表契约（v4：ns 进路径 + 列表信封 items[]）----------
	console.log("--- 任务列表契约 ---");
	H.eq(
		"tasks 未登录 → 401",
		(await H.req(server.base, V.P.tasks(NS))).status,
		401,
	);
	const listAll = await H.req(server.base, V.P.tasks(NS) + "?limit=50", {
		session: s.session,
	});
	const listItems = V.assertListEnvelope("tasks 列表", listAll, "TaskList");
	H.check(
		"tasks 列表里有刚建的任务",
		listItems.some((it) => it?.metadata?.name === taskId),
		JSON.stringify(listItems.map((it) => it?.metadata?.name)),
	);
	const byTrace = await H.req(
		server.base,
		V.P.tasks(NS) + "?traceId=" + encodeURIComponent(traceId),
		{ session: s.session },
	);
	const traceItems = V.assertListEnvelope("tasks?traceId 列表", byTrace, "TaskList");
	H.check(
		"traceId 过滤命中",
		traceItems.some((it) => it?.metadata?.name === taskId),
		JSON.stringify(traceItems.map((it) => it?.metadata?.name)),
	);
	const emptyTrace = await H.req(server.base, V.P.tasks(NS) + "?traceId=trace_none", {
		session: s.session,
	});
	V.expectStatus("不存在的 trace → 200", emptyTrace, 200);
	H.check(
		"不存在的 trace → [] 而非 null",
		Array.isArray(V.items(emptyTrace)) && V.items(emptyTrace).length === 0,
		JSON.stringify(emptyTrace.json),
	);

	console.log("--- 重跑：用原任务的输入再跑一次 ---");
	const origBefore = await H.req(server.base, V.P.tasks(NS) + "/" + taskId, {
		session: s.session,
	});
	V.expectStatus("读原任务 → 200", origBefore, 200);
	V.assertEnvelope("原任务是 Task 信封", origBefore.json, "Task");
	const rerun = await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
		method: "POST",
		session: s.session,
		body: {},
	});
	V.expectStatus("重跑 → 200", rerun, 200);
	V.assertEnvelope("重跑回执是**新任务**信封", rerun.json, "Task");
	const rerunId = rerun.json?.metadata?.name;
	H.check(
		"重跑建的是新任务（新 taskId）",
		typeof rerunId === "string" && rerunId.length > 0 && rerunId !== taskId,
		String(rerunId),
	);
	H.eq("新任务 spec.rerunOf 指回原任务", rerun.json?.spec?.rerunOf, taskId);
	H.check(
		"新任务 params 与原任务深度相等",
		JSON.stringify(rerun.json?.spec?.params) === JSON.stringify(origBefore.json?.spec?.params),
		`new=${JSON.stringify(rerun.json?.spec?.params)} orig=${JSON.stringify(origBefore.json?.spec?.params)}`,
	);
	H.eq(
		"重跑默认钉住当前 live 版本",
		rerun.json?.spec?.capability?.version,
		origBefore.json?.spec?.capability?.version,
	);
	const traceUID = origBefore.json?.spec?.traceUID;
	H.eq("重跑继承原 trace（#880）", rerun.json?.spec?.traceUID, traceUID);
	H.eq("重跑是链上第 2 次尝试", rerun.json?.status?.attemptIndex, 2);
	const rerunAgain = await H.req(server.base, V.P.tasks(NS) + "/" + rerunId + "/rerun", {
		method: "POST",
		session: s.session,
		body: {},
	});
	V.expectStatus("再重跑一次 → 200", rerunAgain, 200);
	const rerunAgainId = rerunAgain.json?.metadata?.name;
	H.check(
		"第二次重跑仍是新任务",
		typeof rerunAgainId === "string" && rerunAgainId.length > 0 && rerunAgainId !== rerunId,
		String(rerunAgainId),
	);
	H.eq("第二次重跑的 rerunOf 指向上一次执行", rerunAgain.json?.spec?.rerunOf, rerunId);
	H.eq("第二次重跑也在同一条 trace 上", rerunAgain.json?.spec?.traceUID, traceUID);
	H.eq("第二次重跑是链上第 3 次尝试", rerunAgain.json?.status?.attemptIndex, 3);
	const traceView = await H.req(server.base, V.P.trace(NS, traceUID), { session: s.session });
	V.expectStatus("读这条 trace → 200", traceView, 200);
	const attempts = (traceView.json?.tasks || []).map((it) => ({
		id: it?.metadata?.name,
		index: it?.status?.attemptIndex,
		up: it?.spec?.rerunOf ?? null,
	}));
	H.eq("一条 trace 里看到三次尝试（#880 验收 5）", attempts.length, 3);
	// tasks[] 按 (created_at, id) 排，同一秒内建的重跑没有先后保证：按序号归位再断言链。
	const chain = attempts.slice().sort((a, b) => a.index - b.index);
	H.eq("尝试序号是 1/2/3（原始任务算第 1 次）", chain.map((it) => it.index).join(","), "1,2,3");
	H.eq("尝试链与原任务接通", chain.map((it) => it.id).join(","), [taskId, rerunId, rerunAgainId].join(","));
	H.eq("原任务是链的起点（rerunOf=null）", chain[0]?.up, null);
	H.eq("第二次尝试指回原任务", chain[1]?.up, taskId);
	H.eq("第三次尝试指回第二次", chain[2]?.up, rerunId);
	H.eq(
		"新数据没有散到别的 trace（relatedTraces 恒 []）",
		(traceView.json?.relatedTraces || []).length,
		0,
	);
	const origAfter = await H.req(server.base, V.P.tasks(NS) + "/" + taskId, {
		session: s.session,
	});
	V.expectStatus("重跑后读原任务 → 200", origAfter, 200);
	H.eq("原任务 phase 不变", origAfter.json?.status?.phase, origBefore.json?.status?.phase);
	H.check(
		"原任务 params 不变",
		JSON.stringify(origAfter.json?.spec?.params) === JSON.stringify(origBefore.json?.spec?.params),
		JSON.stringify(origAfter.json?.spec?.params),
	);
	H.check("原任务没有 rerunOf（重跑不改原任务）", !origAfter.json?.spec?.rerunOf, JSON.stringify(origAfter.json?.spec));
	// 原 task 行任何字段不变；只比 spec/metadata 与 status 的结果相位（派发时刻列由后台推进）。
	const immutableFace = (doc) => JSON.stringify({
		metadata: doc?.metadata,
		spec: doc?.spec,
		phase: doc?.status?.phase,
		attempt: doc?.status?.attempt,
		attemptIndex: doc?.status?.attemptIndex,
		result: doc?.status?.result,
		startedAt: doc?.status?.startedAt,
		finishedAt: doc?.status?.finishedAt,
		cancelRequestedAt: doc?.status?.cancelRequestedAt,
	});
	H.check(
		"两次重跑后原任务的不可变面逐字段不变（任务行不可改写）",
		immutableFace(origAfter.json) === immutableFace(origBefore.json),
		`before=${immutableFace(origBefore.json).slice(0, 240)} after=${immutableFace(origAfter.json).slice(0, 240)}`,
	);

	const fork = await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
		method: "POST",
		session: s.session,
		body: {},
	});
	V.expectStatus("原任务第二次重跑（分叉）→ 200", fork, 200);
	const forkId = fork.json?.metadata?.name;
	H.eq("分叉重跑的 rerunOf 指回原任务", fork.json?.spec?.rerunOf, taskId);
	H.eq("分叉重跑并列第 2 轮（attemptIndex 不是唯一序号）", fork.json?.status?.attemptIndex, 2);
	const forkView = await H.req(server.base, V.P.trace(NS, traceUID), { session: s.session });
	V.expectStatus("分叉后读这条 trace → 200", forkView, 200);
	const forkIndexes = (forkView.json?.tasks || [])
		.map((it) => it?.status?.attemptIndex)
		.sort((a, b) => a - b);
	H.eq("分叉后 trace 里的轮次 = 1/2/2/3", forkIndexes.join(","), "1,2,2,3");

	const listed = await H.req(
		server.base,
		V.P.tasks(NS) + "?traceId=" + encodeURIComponent(traceUID) + "&limit=50",
		{ session: s.session },
	);
	V.assertListEnvelope("分叉后的任务列表", listed, "TaskList");
	const listIndexes = V.items(listed)
		.map((it) => it?.status?.attemptIndex)
		.sort((a, b) => a - b);
	H.eq("任务列表批量序号 = 1/2/2/3", listIndexes.join(","), "1,2,2,3");

	// 摆成 #880 的真实现场（失败 → 失败 → 成功）；mock WS 节点不会自己改这些行。
	V.setTaskPhase(server.dbPath, taskId, "failed");
	V.setTaskPhase(server.dbPath, forkId, "failed");
	V.setTaskPhase(server.dbPath, rerunAgainId, "succeeded");

	const legacy = await V.ingestEvent(server.base, s.sendKey, NS, {
		source: "deeplink.src",
		type: "go",
		payload: { title: "旧数据-散开的链路" },
	});
	V.expectStatus("旧数据形状的第二个事件 → 200", legacy, 200);
	const legacyTaskId = legacy.json?.tasks?.[0]?.taskId;
	const legacyTraceId = legacy.json?.traceId;
	H.check("旧数据形状造出了任务", typeof legacyTaskId === "string" && legacyTaskId.length > 0, JSON.stringify(legacy.json?.tasks));
	V.setTaskRerunOf(server.dbPath, legacyTaskId, rerunAgainId);
	const legacyView = await H.req(server.base, V.P.trace(NS, traceUID), { session: s.session });
	V.expectStatus("读带旧数据的 trace → 200", legacyView, 200);
	H.check(
		"散开的旧 trace 出现在 relatedTraces 里（历史行不迁移）",
		(legacyView.json?.relatedTraces || []).includes(legacyTraceId),
		JSON.stringify(legacyView.json?.relatedTraces),
	);
	V.expectReason(
		"重跑未知字段 → 400 unknown_field（参数域封闭）",
		await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
			method: "POST",
			session: s.session,
			body: { verison: 1 },
		}),
		400,
		"unknown_field",
	);
	V.expectStatus(
		"重跑不存在的任务 → 404",
		await H.req(server.base, V.P.tasks(NS) + "/tsk_missing/rerun", {
			method: "POST",
			session: s.session,
			body: {},
		}),
		404,
	);

	// #861：params 是浅覆盖而非替换，「续跑只改一个 round」不必再建临时源。
	const overridden = await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
		method: "POST",
		session: s.session,
		body: { params: { round: 3 } },
	});
	V.expectStatus("重跑带 params 覆盖 → 200", overridden, 200);
	V.assertEnvelope("覆盖重跑回执仍是新任务信封", overridden.json, "Task");
	const origParams = origBefore.json?.spec?.params || {};
	const overParams = overridden.json?.spec?.params || {};
	H.eq("覆盖后的 round 是入参值", overParams.round, 3);
	H.eq(
		"浅覆盖：键集 = 原参数 + round",
		Object.keys(overParams).filter((k) => k !== "round").sort(),
		Object.keys(origParams).filter((k) => k !== "round").sort(),
	);
	H.check(
		"浅覆盖：未覆盖的字段逐个沿用原任务",
		Object.keys(origParams).every(
			(k) => JSON.stringify(overParams[k]) === JSON.stringify(origParams[k]),
		),
		`over=${JSON.stringify(overParams)} orig=${JSON.stringify(origParams)}`,
	);
	H.eq("覆盖后的新任务仍指向原任务（rerunOf）", overridden.json?.spec?.rerunOf, taskId);
	const afterOverride = await H.req(server.base, V.P.tasks(NS) + "/" + taskId, {
		session: s.session,
	});
	V.expectStatus("覆盖后读原任务 → 200", afterOverride, 200);
	H.check(
		"覆盖不写回原任务",
		JSON.stringify(afterOverride.json?.spec?.params) === JSON.stringify(origParams),
		JSON.stringify(afterOverride.json?.spec?.params),
	);
	const cancelled = await H.req(server.base, V.P.tasks(NS) + "/" + rerunId + "/cancel", {
		method: "POST",
		session: s.session,
		body: {},
	});
	V.expectStatus("取消重跑出来的任务 → 200", cancelled, 200);
	H.eq("取消后是终态 cancelled", cancelled.json?.status?.phase, "cancelled");
	const cancelledOverride = await H.req(
		server.base,
		V.P.tasks(NS) + "/" + overridden.json?.metadata?.name + "/cancel",
		{ method: "POST", session: s.session, body: {} },
	);
	V.expectStatus("取消覆盖重跑出来的任务 → 200", cancelledOverride, 200);

	browser = await H.launchBrowser({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });

	// ---------- A/B/C. 详情页完整展示 ----------
	console.log("--- 任务详情页 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		await page.goto(server.base + "/task.html?id=" + taskId, {
			waitUntil: "load",
			timeout: 15000,
		});
		// 等布局挂载 + 数据渲染（固定 sleep 不可靠：API 往返时间不定）
		await H.waitForAppReady(page, "workspace");
		await page
			.waitForFunction(
				() => {
					const el = document.getElementById("msg-title");
					return el && el.textContent && el.textContent.trim().length > 0 &&
						el.textContent.indexOf("@") >= 0;
				},
				{ timeout: 10000 },
			)
			.catch(() => {});

		// v4 的 task.html 换了 DOM（#335 前端重写）：
		//   #msg-title = `能力@版本`， #msg-sub = `ns · taskId`， #msg-trace = 链路链接，
		//   字段卡是 #task-facts（诊断区），不再是 v3 的 #msg-fields。
		// 断言全部**盯 DOM 锚点与精确值**，不用全页 textContent 判词（侧栏导航会把
		// 「能力」「节点」这类词污染成永远为真）。
		const title = await page.evaluate(
			() => (document.getElementById("msg-title") || {}).textContent || "",
		);
		const sub = await page.evaluate(
			() => (document.getElementById("msg-sub") || {}).textContent || "",
		);
		const traceHref = await page.evaluate(
			() => (document.getElementById("msg-trace") || {}).getAttribute?.("href") || "",
		);
		const factsTxt = await page.evaluate(() => {
			const el = document.getElementById("task-facts");
			return el ? el.textContent || "" : null;
		});

		H.eq("详情页标题是 能力@版本", title.trim(), `${cap.name}@${cap.version}`);
		H.check("详情页含任务 ID", sub.includes(taskId), sub);
		H.check(
			"详情页「查看链路」链接带该 traceUID",
			traceHref.includes("trace.html") && traceHref.includes(traceId),
			traceHref,
		);
		H.check(
			"详情页诊断区已渲染（下面的「没有出口」才有意义）",
			!!factsTxt && factsTxt.trim().length > 0,
			String(factsTxt).slice(0, 160),
		);
		const nodeField = await page.evaluate(() => {
			const node = document.querySelector('#task-facts [data-field="nodeName"]');
			return node ? { field: node.getAttribute("data-field"), text: node.textContent || "" } : null;
		});
		H.check("详情页诊断区含 nodeName 字段", !!nodeField && nodeField.field === "nodeName" && !!factsTxt && !factsTxt.includes("nodeName"), JSON.stringify(nodeField));
		H.check("详情页诊断区字段值包含真实节点名", !!nodeField && nodeField.text.includes(node.name), JSON.stringify(nodeField));
		H.check(
			"详情页诊断区显示真实节点名",
			!!factsTxt && factsTxt.includes(node.name),
			String(factsTxt).slice(0, 300),
		);
		H.check(
			"详情页诊断区显示 digest（能力身份，不是编的版本号）",
			!!factsTxt && factsTxt.includes(cap.digest),
			String(factsTxt).slice(0, 300),
		);
		// P1.5 退役 / 迁移 28 删列之后，详情页**不再有出口这一栏**。
		// 改动前这里断言「含出口字段」+「out 三态文案可见」——那两条覆盖的是已经
		// 删掉的路径（tasks.out 列），现在反过来钉住它的消失。
		//
		// 范围仍是**字段区**（v4 的 #task-facts + #task-result 所在的 #msg-content），
		// 不是整个 body：侧栏的导航项叫「下游」之类，拿全页文本判「含出口」会被污染。
		const contentTxt = await page.evaluate(() => {
			const el = document.getElementById("msg-content");
			return el ? el.textContent || "" : null;
		});
		H.check(
			"详情页字段区已渲染（「没有出口」的前置守卫）",
			!!contentTxt && contentTxt.trim().length > 0,
			String(contentTxt).slice(0, 160),
		);
		H.check(
			"详情页字段区里没有 出口 栏（迁移 28 删列，产出只走 emit）",
			!!contentTxt && !contentTxt.includes("出口"),
			String(contentTxt).slice(0, 200),
		);
		H.check(
			"详情页字段区里没有 out 两态文案（未回报/到头了）",
			!!contentTxt && !/(未回报|到头了)/.test(contentTxt),
			String(contentTxt).slice(0, 200),
		);
		// 任务链区块：v4 用「查看链路」链接承接（不再内嵌区块）。
		H.check(
			"详情页有任务链入口（#msg-trace 可见）",
			await page.evaluate(() => {
				const el = document.getElementById("msg-trace");
				return !!el && !el.hidden;
			}),
			traceHref,
		);
		H.check("详情页无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 120));
		await page.close();
		await ctx.close();
	}

	console.log("--- 重跑入口（终态页） ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		await page.goto(server.base + "/task.html?id=" + rerunId, {
			waitUntil: "load",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "workspace");
		await page.waitForFunction(() => {
			const el = document.getElementById("task-phase");
			return !!el && el.getAttribute("data-phase") === "cancelled";
		}, { timeout: 10000 });
		const ui = await page.evaluate(() => ({
			banner: (document.getElementById("task-rerun-of") || {}).textContent || "",
			rerun: !!document.getElementById("task-rerun"),
			rerunEdit: !!document.getElementById("task-rerun-edit"),
			noRetry: (document.getElementById("task-no-retry") || {}).textContent || "",
			facts: (document.getElementById("task-facts") || {}).textContent || "",
		}));
		H.check("重跑出来的任务首屏注明「是谁的重跑」", ui.banner.includes(taskId), ui.banner);
		H.check("终态任务有「重跑」按钮", ui.rerun, JSON.stringify(ui));
		H.check("终态任务有「修改参数后重跑」按钮", ui.rerunEdit, JSON.stringify(ui));
		H.check("非幂等终态任务说明「不会自动重试」", ui.noRetry.includes("不会自动重试"), ui.noRetry);
		H.check(
			"非幂等终态任务不再显示「N/M」的剩余次数",
			!/[0-9]+\/[0-9]+/.test(ui.facts),
			ui.facts.slice(0, 240),
		);
		await page.click("#task-rerun");
		await page.waitForFunction(() => {
			const box = document.getElementById("rerun-modal");
			return !!box && !box.classList.contains("hidden") &&
				document.querySelectorAll("#rerun-versions .msg-rerun-choice").length >= 1;
		}, { timeout: 10000 });
		const modal = await page.evaluate(() => {
			const box = document.getElementById("rerun-modal");
			const versions = Array.from(document.querySelectorAll("#rerun-versions .msg-rerun-choice")).map((n) => n.textContent.trim());
			return {
				open: !!box && !box.classList.contains("hidden"),
				versions,
				submitDisabled: document.getElementById("rerun-submit").disabled,
			};
		});
		H.check("点「重跑」打开版本选择弹层", modal.open, JSON.stringify(modal));
		H.check("弹层里有一个可选的版本", modal.versions.length >= 1 && modal.versions[0].includes(`v${cap.version}`), JSON.stringify(modal.versions));
		H.check("弹层可以提交", modal.submitDisabled === false, JSON.stringify(modal));
		H.check("重跑入口无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 120));
		await page.close();
		await ctx.close();
	}

	// ---------- E. 首页 ?msg=<taskId> 深链 → 任务详情页 ----------
	//
	// 首页的「最近任务」列表与任务弹层已下线（产品对象是事件流），
	// 但历史推送载荷里还留着 index.html?msg=<taskId> —— 不能点成空页，
	// 所以首页脚本把它转到 task.html?id=<taskId>（见 index.html 的
	// redirectLegacyMsg）。这条用例钉住「旧深链仍然到得了那条任务」。
	console.log("--- 首页 ?msg 深链 → 任务详情页 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		await page.goto(server.base + "/index.html?msg=" + taskId, {
			waitUntil: "load",
			timeout: 15000,
		});
		await page
			.waitForURL(/task\.html\?id=/, { timeout: 10000 })
			.catch(() => {});
		H.check(
			"首页 ?msg=<taskId> 重定向到 task.html?id=",
			page.url().includes("task.html") && page.url().includes("id=" + taskId),
			page.url(),
		);
		await H.waitForAppReady(page, "workspace");
		await page
			.waitForFunction(
				() => {
					const el = document.getElementById("msg-title");
					return el && el.textContent && el.textContent.includes("@");
				},
				{ timeout: 10000 },
			)
			.catch(() => {});
		const txt = await page.evaluate(() => document.body.textContent || "");
		H.check("重定向后详情页渲染该任务", txt.includes(taskId), txt.slice(0, 120));
		H.check(
			"首页 ?msg 深链无 JS pageerror",
			errs.length === 0,
			errs[0]?.slice(0, 120),
		);
		await page.close();
		await ctx.close();
	}

	console.log("--- 旧页名 message.html → task.html ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		const redirects = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		page.on("response", (res) => {
			if (res.status() >= 300 && res.status() < 400) redirects.push(res.status() + " " + res.url() + " -> " + (res.headers()["location"] || ""));
		});
		await page.goto(server.base + "/message.html?namespace=" + NS + "&id=" + taskId, {
			waitUntil: "load",
			timeout: 15000,
		});
		await page.waitForURL(/task\.html\?namespace=/, { timeout: 10000 });
		const url = new URL(page.url());
		H.check(
			"旧页名 message.html 301 到 task.html（查询串原样带走）",
			url.pathname.endsWith("/task.html") &&
				url.searchParams.get("id") === taskId &&
				url.searchParams.get("namespace") === NS,
			page.url(),
		);
		H.check(
			"旧页名跳转是服务端 301，不是 JS 重定向",
			redirects.some((r) => r.startsWith("301") && r.includes("/message.html") && r.includes("-> task.html")),
			JSON.stringify(redirects),
		);
		await H.waitForAppReady(page, "workspace");
		await page
			.waitForFunction(
				() => {
					const el = document.getElementById("msg-title");
					return el && el.textContent && el.textContent.includes("@");
				},
				{ timeout: 10000 },
			);
		const txt = await page.evaluate(() => document.body.textContent || "");
		H.check("旧页名跳转后详情页渲染该任务", txt.includes(taskId), txt.slice(0, 120));
		H.check("旧页名跳转无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 120));
		await page.close();
		await ctx.close();
	}

	// ---------- G. 不存在的 id → 降级 ----------
	console.log("--- 不存在的 id ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		await page.goto(server.base + "/task.html?id=tsk_not_exist", {
			waitUntil: "load",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "workspace");
		// v4 的 404 分支把状态放进 #msg-error（标题保持「任务详情」不变）。
		// #576：8 个详情页共用同一个「找不到」组件，所以断言锚点换成 data-not-found
		// （比匹配某一版文案稳），文案只验证「标题里带资源类型与名字」。
		await page
			.waitForFunction(
				() => {
					const el = document.getElementById("msg-error");
					return el && el.querySelector('[data-not-found="missing"]');
				},
				{ timeout: 10000 },
			)
			.catch(() => {});
		const state = await page.evaluate(() => {
			const el = document.getElementById("msg-error");
			const nf = el && el.querySelector("[data-not-found]");
			return {
				kind: nf ? nf.getAttribute("data-not-found") : null,
				title: nf ? (nf.querySelector(".empty-title") || {}).textContent || "" : "",
				text: (el || {}).textContent || "",
			};
		});
		H.check("未命中走统一的「找不到」组件", state.kind === "missing", state.text.slice(0, 200));
		H.check(
			"标题含任务类型与不存在的 id",
			state.title.includes("任务") && state.title.includes("tsk_not_exist"),
			state.title.slice(0, 200),
		);
		H.check(
			"不存在的 id 无 JS pageerror",
			errs.length === 0,
			errs[0]?.slice(0, 120),
		);
		await page.close();
		await ctx.close();
	}

	// ---------- F. 未登录点深链 → next 保留 ----------
	console.log("--- 未登录深链 → next 保留 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		const page = await ctx.newPage();
		await page.goto(server.base + "/task.html?id=" + taskId, {
			waitUntil: "load",
			timeout: 15000,
		});
		await H.waitForUrl(page, /login\.html/, 8000);
		const u = page.url();
		H.check("未登录点深链 → 跳登录页", u.includes("login.html"), u);
		let next = "";
		try {
			next = new URL(u).searchParams.get("next") || "";
		} catch {
			/* next 为空时下面的断言会失败 */
		}
		H.check(
			"next 保留 task.html?id= 深链",
			next.includes("task.html") && next.includes("id=" + taskId),
			`next=${next}`,
		);
		await page.close();
		await ctx.close();
	}

	let strictVersion = null;
	console.log("--- 重跑：按目标版本的参数契约归一 ---");
	{
		const v2 = await V.mkCapability(server.base, s.session, "review", {
			body: V.capabilityBody({
				name: "review",
				params: {
					type: "object",
					properties: { channel: { type: "string", default: "slack" } },
				},
			}),
		});
		H.check("追加 review@2（新的参数契约）", v2.version === cap.version + 1, JSON.stringify(v2));

		const norm = await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
			method: "POST",
			session: s.session,
			body: {},
		});
		V.expectStatus("重跑 → 200（原输入能对上 v2 契约）", norm, 200);
		H.eq("新任务钉住 live v2", norm.json?.spec?.capability?.version, v2.version);
		H.eq("params 按 v2 契约补上 default", norm.json?.spec?.params, { channel: "slack" });

		const v3 = await V.mkCapability(server.base, s.session, "review", {
			body: V.capabilityBody({
				name: "review",
				params: {
					type: "object",
					required: ["repo"],
					properties: { repo: { type: "string" } },
				},
			}),
		});
		// 用前后差判：分叉/版本段都可能给 taskId 添子任务，绝对数字会被合法重跑打红。
		const childrenBefore = await H.req(server.base, V.P.tasks(NS), { session: s.session });
		V.expectStatus("拒绝前读任务列表 → 200", childrenBefore, 200);
		const childCount = (doc) =>
			(doc.json?.items || []).filter((t) => t?.spec?.rerunOf === taskId).length;
		const bad = await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
			method: "POST",
			session: s.session,
			body: {},
		});
		V.expectReason("重跑不合 v3 契约 → 400", bad, 400, "param_missing");
		H.eq(
			"400 的 details.causes[0].field 指到具体参数",
			bad.json?.details?.causes?.[0]?.field,
			"params.repo",
		);
		const badOverride = await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
			method: "POST",
			session: s.session,
			body: { params: { repo: 42 } },
		});
		V.expectReason("覆盖值不合 v3 契约 → 400 param_type", badOverride, 400, "param_type");
		H.eq(
			"覆盖 400 的 details.causes[0].field 指到字段",
			badOverride.json?.details?.causes?.[0]?.field,
			"params.repo",
		);
		const afterBad = await H.req(server.base, V.P.tasks(NS), {
			session: s.session,
		});
		V.expectStatus("400 之后读任务列表 → 200", afterBad, 200);
		const rerunRows = (afterBad.json?.items || []).filter(
			(t) => t?.spec?.rerunOf === taskId,
		);
		// 不写死条数：本支的分叉用例也是 taskId 的重跑，#881 的覆盖用例又在前面加了一次。
		H.eq("被拒的重跑没有建任务（成功的重跑数不变）", childCount(afterBad), childCount(childrenBefore));
		H.eq("被拒的重跑没有建任务（重跑行数不变）", rerunRows.length, childCount(childrenBefore));

		const filled = await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
			method: "POST",
			session: s.session,
			body: { params: { repo: "acme/api" } },
		});
		V.expectStatus("补上缺的必填参数后重跑 → 200", filled, 200);
		H.eq("覆盖后的 params 对上 v3 契约", filled.json?.spec?.params, { repo: "acme/api" });
		H.eq("覆盖重跑钉住 live v3", filled.json?.spec?.capability?.version, v3.version);
		H.eq("覆盖重跑仍指回原任务", filled.json?.spec?.rerunOf, taskId);

		const pinned = await H.req(server.base, V.P.tasks(NS) + "/" + taskId + "/rerun", {
			method: "POST",
			session: s.session,
			body: { version: v2.version },
		});
		V.expectStatus("显式点名 v2 重跑 → 200", pinned, 200);
		H.eq("显式版本钉住的还是 v2（不回退到 live v3）", pinned.json?.spec?.capability?.version, v2.version);

		for (const id of [norm.json?.metadata?.name, pinned.json?.metadata?.name, filled.json?.metadata?.name]) {
			if (!id) continue;
			const r = await H.req(server.base, V.P.tasks(NS) + "/" + id + "/cancel", {
				method: "POST",
				session: s.session,
				body: {},
			});
			V.expectStatus("清场：取消重跑出来的任务 " + id, r, 200);
		}
		H.check("live 已是 v3（本段之外的重跑都会被 v3 契约挡）", v3.version > v2.version, JSON.stringify(v3));
		strictVersion = v3.version;
	}

	console.log("--- 重跑被契约挡住 → 改走试跑 ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		await page.goto(server.base + "/task.html?namespace=" + NS + "&id=" + rerunId, {
			waitUntil: "load",
			timeout: 15000,
		});
		await H.waitForAppReady(page, "workspace");
		await page.waitForSelector("#task-rerun", { timeout: 10000 });
		await page.click("#task-rerun");
		await page.waitForSelector("#rerun-versions .msg-rerun-choice", { timeout: 10000 });
		await page.click("#rerun-submit");
		await page.waitForSelector("#rerun-error button", { timeout: 10000 });
		const rejected = await page.evaluate(() => {
			const box = document.getElementById("rerun-error");
			return {
				text: (box || {}).textContent || "",
				buttons: Array.from((box || {}).querySelectorAll("button") || []).map((b) => b.textContent.trim()),
				modalOpen: !document.getElementById("rerun-modal").classList.contains("hidden"),
			};
		});
		H.check("400 后弹层停在原地（没有跳走）", rejected.modalOpen, JSON.stringify(rejected).slice(0, 240));
		H.check("错误里点名缺哪个参数（repo）", rejected.text.includes("repo"), rejected.text.slice(0, 200));
		H.check("给了「修改参数后重跑」按钮", rejected.buttons.some((b) => b.includes("修改参数")), JSON.stringify(rejected.buttons));

		await page.click("#rerun-error button");
		const capUrl = await H.waitForUrl(page, new RegExp("capability" + "\\.html"), 10000);
		H.check("按钮跳到能力页（rerun=1 一次性入口）", capUrl.includes("capability.html") && capUrl.includes("rerun=1"), capUrl);
		await H.waitForAppReady(page, "workspace");
		await page.waitForSelector("#test-modal:not(.hidden)", { timeout: 10000 });
		const prefill = await page.evaluate(() => ({
			hint: (document.getElementById("test-version-hint") || {}).textContent || "",
			version: (document.getElementById("test-version") || {}).value || "",
			params: (document.getElementById("test-params") || {}).textContent || "",
		}));
		H.check("能力页带着原参数打开试跑弹层", prefill.params.length > 0, JSON.stringify(prefill).slice(0, 240));
		H.check("提示行写明「已带入任务 X 的参数」", prefill.hint.includes(rerunId), prefill.hint);
		H.check("版本默认当前 live（v3）", prefill.version === String(strictVersion), prefill.version);

		await page.click("#test-close");
		await page.waitForFunction(
			() => document.getElementById("test-modal").classList.contains("hidden"),
			{ timeout: 10000 },
		);
		await page.click('#cap-actions [data-act="test"]');
		await page.waitForSelector("#test-modal:not(.hidden)", { timeout: 10000 });
		const plain = await page.evaluate(() => ({
			hint: (document.getElementById("test-version-hint") || {}).textContent || "",
			params: (document.getElementById("test-params") || {}).textContent || "",
		}));
		H.check("普通试跑的提示行已还原（不再说「已带入任务」）", !plain.hint.includes("已带入任务"), plain.hint);
		H.check("普通试跑的表单没有残留上一条任务的参数", !plain.params.includes(rerunId), plain.params.slice(0, 160));
		H.check("重跑被拒 → 改走试跑全程无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	console.log("--- 链路页：手机档铺满容器宽（390） ---");
	{
		const ctx = await browser.newContext({
			viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2,
		});
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		await page.goto(
			server.base + "/trace.html?namespace=" + NS + "&traceUID=" + encodeURIComponent(traceUID),
			{ waitUntil: "load", timeout: 15000 },
		);
		await H.waitForAppReady(page, "workspace");
		await page.locator("#trace-graph [data-node-id]").first().waitFor({ timeout: 10000 });
		const m = await page.evaluate(() => {
			const g = document.querySelector("#trace-graph");
			const ns = [...g.querySelectorAll(".wf-node")];
			const rects = ns.map((n) => n.getBoundingClientRect());
			const gr = g.getBoundingClientRect();
			const overlap = (n) => {
				const c = n.querySelector(".n-attempts");
				if (!c) return false;
				const a = c.getBoundingClientRect();
				return [n.querySelector(".n-title"), n.querySelector(".n-sub")].some((t) => {
					if (!t) return false;
					const b = t.getBoundingClientRect();
					return !(a.right < b.left || a.left > b.right || a.bottom < b.top || a.top > b.bottom);
				});
			};
			return {
				isVertical: g.classList.contains("is-vertical"),
				leftGap: Math.min(...rects.map((r) => r.left)) - gr.left,
				rightGap: gr.right - Math.max(...rects.map((r) => r.right)),
				titleWhiteSpace: getComputedStyle(ns[0].querySelector(".n-title")).whiteSpace,
				cardHeights: ns.map((n) => Math.round(n.getBoundingClientRect().height)),
				chipOverlap: ns.filter(overlap).length,
			};
		});
		H.check("手机档仍是横向（用户第二轮裁决）", m.isVertical === false, JSON.stringify(m));
		// 图要铺满可用宽：留白是 fit 的 pad，窄档 348px 容器上两侧各不该超过 pad 本身
		H.check("左边不留大片空白（≤40px）", m.leftGap <= 40, JSON.stringify(m));
		H.check("右边不留大片空白（≤40px）", m.rightGap <= 40, JSON.stringify(m));
		// 样式与 PC 同款：单行 + 省略号（不是折行），卡片高度不被内容撑高
		H.check("标题单行（与 PC 同款样式）", m.titleWhiteSpace === "nowrap", JSON.stringify(m));
		H.check("卡片不被内容撑高（≤配置高 78px）", Math.max(...m.cardHeights) <= 78, JSON.stringify(m));
		H.check("重试角标不压标题/副标题", m.chipOverlap === 0, JSON.stringify(m));
		H.check("手机档无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	console.log("--- 链路页：重跑的多次尝试各占一个节点（#880） ---");
	{
		const ctx = await browser.newContext();
		await H.mockExternalCdn(ctx);
		await injectSession(ctx, s.session, server.base);
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", (e) => errs.push(String(e)));
		await page.goto(
			server.base + "/trace.html?namespace=" + NS + "&traceUID=" + encodeURIComponent(traceUID),
			{ waitUntil: "load", timeout: 15000 },
		);
		await H.waitForAppReady(page, "workspace");
		await page.locator("#trace-graph [data-node-id]").first().waitFor({ timeout: 10000 });
		const nodeIds = await page.$$eval("#trace-graph [data-node-id]", (nodes) =>
			nodes.map((n) => n.getAttribute("data-node-id")),
		);
		const dict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
		const word = (key, n) => String(dict[key] || "").replace("{n}", String(n));
		// 默认折叠：同一能力的 N 次重试只画一个节点，逐次明细走点击弹层
		for (const [label, id] of [
			["第 1 次", taskId],
			["第 2 次", rerunId],
			["分叉的第 2 次", forkId],
			["第 3 次", rerunAgainId],
		]) {
			H.check(`链路图不为${label}尝试单独成节点（默认折叠）`, !nodeIds.includes(id), nodeIds.join(","));
		}
		const folded = nodeIds.filter((id) => !id.startsWith("tsk_") || id === nodeIds.find((x) => x.includes("run-tests")));
		H.check("折叠节点仍存在（能力名节点）", folded.length >= 1, nodeIds.join(","));
		// 点折叠节点 → 弹层列出每次尝试
		const chip = page.locator("#trace-graph .n-attempts").first();
		H.check("折叠节点带「重试 N 次」角标", (await chip.count()) === 1,
			"nodes=" + nodeIds.join(",") + " | html=" + (await page.locator("#trace-graph").innerHTML()).slice(0, 400));
		await chip.evaluate((el) => el.scrollIntoView({ block: "center", inline: "center" }));
		const box = await chip.boundingBox();
		const top = await page.evaluate(([x, y]) => {
			const e = document.elementFromPoint(x, y);
			return e ? (e.className || e.tagName).toString().slice(0, 60) : "null";
		}, [box.x + box.width / 2, box.y + box.height / 2]);
		H.check("角标未被遮挡", String(top).includes("n-attempts"), "box=" + JSON.stringify(box) + " top=" + top);
		await chip.click({ timeout: 5000 });
		await page.locator(".modal-panel").waitFor({ timeout: 5000 });
		const popText = await page.locator(".modal-panel").innerText();
		for (const [label, id] of [
			["第 1 次", taskId],
			["第 2 次", rerunId],
			["第 3 次", rerunAgainId],
		]) {
			H.check(`弹层列出${label}尝试`, popText.includes(id) || popText.includes(word("trace.attempt_n", 1)) , popText.slice(0, 200));
		}
		H.check("弹层标出最后一次尝试成功", popText.includes(dict["task.v4.phase.succeeded"]), popText.slice(0, 240));
		H.check("弹层标出早期尝试失败", popText.includes(dict["task.v4.phase.failed"]), popText.slice(0, 240));
		await page.keyboard.press("Escape");
		await page.locator(".modal-panel").waitFor({ state: "detached", timeout: 5000 });
		await page.locator("#trace-tasks [data-task]").first().waitFor();
		const rowText = await page.locator('#trace-tasks [data-task="' + rerunAgainId + '"]').innerText();
		H.check("任务行标出第 3 次尝试", rowText.includes(word("trace.attempt_n", 3)), rowText);
		H.check("任务行显示重跑自上一次（可点）", rowText.includes(rerunId), rowText);
		const relatedCount = await page.locator("#trace-related").count();
		H.check("相关链路卡片存在（旧数据看得见）", relatedCount === 1, String(relatedCount));
		const relatedText = relatedCount ? await page.locator("#trace-related").innerText() : "";
		H.check("相关链路卡片列出散开的旧 trace", relatedText.includes(legacyTraceId), relatedText);
		const relatedHref = relatedCount
			? await page.locator('#trace-related a[href*="' + legacyTraceId + '"]').getAttribute("href")
			: "";
		H.check(
			"相关链路的链接指向那条旧 trace",
			String(relatedHref).includes("trace.html") && String(relatedHref).includes(legacyTraceId),
			String(relatedHref),
		);
		// 等入场动画播完：播放期间未点亮的节点 opacity:0，点它没有意义
		await page.waitForFunction(
			() => !document.querySelector("#trace-graph .flograph--silk.is-growing"),
			null,
			{ timeout: 20000 },
		);
		// 折叠后节点 id 是能力名；点它仍应落到**最后一次**尝试（不是失败那次）
		// 折叠节点 id 是能力名（排除触发器与逐次节点）
		const foldedId = nodeIds.find((id) => !id.startsWith("tsk_") && id !== "__trigger__");
		H.check("折叠节点 id 是能力名", !!foldedId, nodeIds.join(","));
		// 点卡片中部（角标在右上角，点它只弹层不跳转）
		const foldedNode = page.locator('#trace-graph [data-node-id="' + foldedId + '"]');
		await foldedNode.evaluate((el) => el.scrollIntoView({ block: "center", inline: "center" }));
		const nb = await foldedNode.boundingBox();
		await page.mouse.click(nb.x + nb.width / 2, nb.y + nb.height / 2);
		await page.waitForFunction(
			() => location.pathname.endsWith("/task.html"),
			null,
			{ timeout: 10000 },
		);
		const jumped = await page.evaluate(() => new URLSearchParams(location.search).get("id"));
		H.check("点折叠节点落到最后一次尝试（不是失败那次）", jumped === rerunAgainId, "id=" + jumped + " want=" + rerunAgainId);
		H.check(
			"节点点击落到最新一次尝试（不是失败那次）",
			(await page.evaluate(() => location.search)).includes("id=" + rerunAgainId),
			await page.evaluate(() => location.href),
		);
		H.check("链路页无 JS pageerror", errs.length === 0, errs[0]?.slice(0, 160));
		await page.close();
		await ctx.close();
	}

	const passed = H.summary("deeplink");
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
		/* ignore */
	}
	process.exit(1);
});
