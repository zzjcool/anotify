// Attributed F2b2 browser interactions promoted to registered F3 cases.
//
// 两种权威，两条事实来源（#335 第三轮）：
//   · mock（E2E_MOCK_ONLY=1，显式浏览器预览）：事实是 web/mock.js 的种子，断言写死
//     种子里的固定值（4 条事件 / 7 个节点 / trace_mock_t1 …）。
//   · real（默认）：事实只能由产品自己长出来。夹具用真实事件入口 + 一个守协议的
//     节点（fixtures/f3/f3-node.mjs）造出**同语义**的事实，断言按真实派生值对齐：
//     KPI = /v1/stats 与 TaskList 的真实计数；trace 节点数 = readmodel.tasks；
//     事件面板显示每一条事件的真实 eventType；剪枝面板显示真实原因码对应的人话（#572）。
// 两条分支都不放宽：mock 分支保留原来的固定值断言，real 分支把每个数字都先读成
// 真实事实再等值比较（不写“至少/不为空”这种无法证伪的形状）。
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createHash } from 'node:crypto';
// #378：原生 confirm() 已下线，危险操作的确认层由 #anotify-dialog 承载 ——
// 驱动必须点真实按钮（Playwright 的 dialog 事件不会再触发）。
import { acceptDialog } from './f3-dialogs.mjs';
export async function observability(d, mode) {
 const {page,goto,calls,req,check,shot,clean,archive:archiveCalls}=d;
 const count=sel=>page.locator(sel).count();

 const assertSingleTraceRead = async (label) => {
   const reads=(await calls()).filter(c=>c.url.includes('/traces/'));
   const traceReads=reads.filter(c=>!/\/outcome(?:\?|$)/.test(c.url));
   const outcomeReads=reads.filter(c=>/\/outcome(?:\?|$)/.test(c.url));
   assert.ok(traceReads.length>=1&&traceReads.length<=2, label+'：trace 读次数必须是 1..2（首次 + 至多一次 5s 自动刷新；钉死 1 次会在跨过刷新周期的慢机器上偶发红），实际 '+traceReads.length);
   assert.equal(new Set(traceReads.map(c=>c.url)).size, 1, label+'：重复读必须是同一条 trace，实际 '+JSON.stringify(traceReads.map(c=>c.url)));
   assert.equal(outcomeReads.length, traceReads.length, label+'：每次 trace 读同时取服务端 outcome，实际 trace='+traceReads.length+' outcome='+outcomeReads.length);
   assert.equal(new Set(outcomeReads.map(c=>c.url)).size, 1, label+'：outcome 读必须属于同一条 trace，实际 '+JSON.stringify(outcomeReads.map(c=>c.url)));
 };
 /* 事件面板的「查询已落下」锚点 —— 用真实条件而不是时长。
  * 病根（#493）：events 页的查询是**事件驱动**的（change/submit/refresh 各一轮），每轮先
  * 把 `#ev-list` 换成骨架行（reset() → skeletonRows()）再等 fetch 回来画行；骨架行没有文本
  * ⇒ 窗口里 innerText/textContent 都是空串，断言读到空气（CI 上 observe-events 的偶发红
  * `did not match /<列表断言>/. Input: ''`）。所以读面板前必须等「这一轮真的画完」：没有
  * aria-busy、没有骨架行。`#ev-list article` 计数不能当锚点：旧行在被顶掉之前也满足计数，骨架窗口里是 0。 */
 const settledList = () => page.waitForFunction(() => {
   const list = document.getElementById('ev-list');
   return !!list && !list.hasAttribute('aria-busy') && !list.querySelector('.ev-skel-row');
 }, null, { timeout: 15000 });
 if(mode==='errors') { await page.goto(d.base+'/en/index.html?namespace=default',{waitUntil:'domcontentloaded'}); await page.waitForFunction(()=>!!window.Anotify); await page.evaluate(()=>window.__f3Fault='/console/events'); }
  if (mode === 'events') {
    await goto('events', 'namespace=default&status=failed');
    await settledList();
    assert.equal(await page.locator('#ev-status').inputValue(), 'failed', '#1303：status=failed 同步到筛选控件');
    assert.equal(await page.locator('#ev-status-notice').isVisible(), true, '#1303：带 status=failed 进来显示生效说明');
    assert.ok((await page.locator('#ev-status-notice').innerText()).trim().length > 0, '#1303：说明条不能是空的');
    const failedReq = (await calls()).findLast(call => call.url.includes('/console/events') && call.response);
    assert.ok(failedReq.url.includes('status=failed'), '#1303：status=failed 必须进真实查询');
    assert.ok((await count('#ev-list article')) > 0, '#1303：失败筛选不应清空含失败任务的事件');
    await goto('events', 'namespace=default');
    assert.equal(await page.locator('#ev-status-notice').isVisible(), false, '#601：没有 status 参数时不占位（不制造新的空行）');
    /* B-3：筛选栏**全即时** —— 每个控件 change 即查询，不再有「应用筛选」按钮。
     * selectOption 自带 change；文本框先用 fill（它只发 input），再补**同一个 change**
     * （浏览器在失焦时补的就是这个事件）—— 断的就是「change 即查询」这条接线本身。 */
    assert.equal(await page.locator('#ev-filter').count(), 0, 'events 页不得再有「应用筛选」按钮');
    const fireChange = (sel) => page.locator(sel).dispatchEvent('change');
    const allEvents = await req('/v1/console/events?namespace=default&category=source&limit=100');
    assert.equal(allEvents.kind, 'EventList');
    const totalEvents = allEvents.items.length;
    if (!d.mock) assert.ok(totalEvents > 10, '夹具必须在默认 ns 造出 >10 条事件覆盖两页，实际 ' + totalEvents);
    const isLimit10 = call => /\/console\/events\?/.test(call.url) && /[?&]limit=10(?:&|$)/.test(call.url);
    const beforeLimit = (await calls()).length;
    await page.locator('#ev-limit').selectOption('10');
    await page.waitForFunction((before) => window.__f3Calls.slice(before).some(call =>
      /\/console\/events\?/.test(call.url) && /[?&]limit=10(?:&|$)/.test(call.url) && !!call.response), beforeLimit);
    await settledList();
    const first = (await calls()).findLast(call => isLimit10(call) && call.response).response;
    assert.equal(first.kind, 'EventList');
    assert.equal(await count('#ev-list article'), Math.min(10, totalEvents));
    if (totalEvents > 10) {
      assert.ok(first.metadata.continue);
      // D-2 的反面：还有下一页时它必须真的看得见，否则下面的 click 就是点空气。
      assert.equal(await page.locator('#ev-more').isVisible(), true, '还有下一页时「加载更多」必须可见');
      await page.locator('#ev-more').click();
      await page.waitForFunction((n) => document.querySelectorAll('#ev-list article').length === n, totalEvents);
    } else {
      assert.equal(first.metadata.continue || '', '');
    }
    // D-2：这一页已经到底（所有事件都在）⇒「加载更多」整块 hidden，而不是只置灰占位。
    await page.waitForFunction(() => document.getElementById('ev-more').hidden === true);
    assert.equal(await page.locator('#ev-more').isVisible(), false, '到底后「加载更多」必须整块 hidden');
    await page.locator('#ev-refresh').click();
    await page.waitForFunction(() => !document.querySelector('#ev-refresh').disabled);
    assert.equal(await count('#ev-list article'), totalEvents);
    const uids = await page.locator('#ev-list article').evaluateAll(nodes => nodes.map(n => n.dataset.uid));
    assert.equal(new Set(uids).size, totalEvents);
    check('Actual EventList pagination and first-page UID refresh dedup');
    await page.locator('#ev-source').fill(d.fx('source'));
    await fireChange('#ev-source');
    await page.locator('#ev-trace').fill(d.fx('defaultTrace'));
    await fireChange('#ev-trace');
    /* 两个 change 各发一次查询；等到**同时带两个参数**的那一发落地再断言（先到的那发
       只有 source，拿它当结果就是拿一个中间态当事实）。 */
    // 等的是**已经拿到响应**的那一发（__f3Calls 在 fetch 之前就 push，只等 url 会拿到半条记录）。
    await page.waitForFunction(([source, trace]) => window.__f3Calls.some(call =>
      call.url.includes('/console/events') && !!call.response &&
      call.url.includes('source=' + encodeURIComponent(source)) &&
      call.url.includes('traceId=' + encodeURIComponent(trace)) &&
      !call.url.includes('continue=')), [d.fx('source'), d.fx('defaultTrace')]);
    const filtered = (await calls()).filter(call => call.url.includes('/console/events') && call.response).at(-1);
    assert.ok(filtered.url.includes('source=' + encodeURIComponent(d.fx('source'))) && filtered.url.includes('traceId=' + encodeURIComponent(d.fx('defaultTrace'))));
    assert.ok(!filtered.url.includes('continue='));
    assert.ok(filtered.response.items.every(event => event.spec.traceUID === d.fx('defaultTrace')));
    await page.locator('#scope-switcher .scope-trigger').click(); // #573：范围只有侧栏一个入口，切范围 = 整页重载
    await page.locator('#scope-switcher [data-ns-id="prod"]').click();
    await page.waitForFunction(() => new URL(location.href).searchParams.get('namespace') === 'prod'); // #585：URL 还带筛选，按参数判范围不按后缀
    await page.waitForFunction(() => (document.querySelector('#scope-switcher .scope-text')?.textContent || '').includes('prod'), null, { timeout: 15000 });
    await page.waitForFunction(() => window.__f3Calls.some(c => c.url.includes('/console/events') && c.url.includes('namespace=prod') && !!c.response), null, { timeout: 15000 });
    await settledList();
    assert.equal(await page.locator('#ev-namespace').count(), 0, '事件流页不得再有页内命名空间控件（#573）');
    assert.match(await page.locator('#scope-switcher .scope-trigger').innerText(), /prod/, '顶栏范围选择器必须显示当前范围');
    const prodList = (await calls()).findLast(c => c.url.includes('/console/events'));
    assert.ok(prodList.url.includes('namespace=prod'));
    assert.equal(prodList.url.includes('continue='), false, '换范围后的首屏不带上一页游标');
    assert.ok(page.url().includes('source='), '#585：筛选写进 URL 后换范围仍保留，列表才可能为空');
    assert.equal(await page.locator('#ev-list .empty button').count(), 1, '#585：筛出 0 条必须给「清除筛选」，不是首次使用的空态');
    const foreign = await page.evaluate(async token => {
      const response = await fetch('/v1/console/events?namespace=prod&continue=' + encodeURIComponent(token));
      return { status: response.status, body: await response.json() };
    }, first.metadata.continue);
    // cursor 绑 ns+筛选条件（api_cas.go·decodeCursor）：拿默认 ns 的游标读 prod 必须
    // 400（真实 reason 是 BadRequest，"它就是不属于这次查询"），不是静默回第一页。
    assert.equal(foreign.status, 400);
    assert.match(String(foreign.body.message), /continue token/);
    await page.locator('#scope-switcher .scope-trigger').click();
    await page.locator('#scope-switcher [data-ns-id="default"]').click(); // 反向：切回 default ⇒ 列表回到非空（空→非空）
    await page.waitForFunction(() => new URL(location.href).searchParams.get('namespace') === 'default');
    await page.waitForFunction(() => document.querySelectorAll('#ev-list article').length > 0, null, { timeout: 15000 });
    const backList = (await calls()).findLast(c => c.url.includes('/console/events'));
    assert.ok(backList.url.includes('namespace=default'));
    assert.equal(backList.url.includes('continue='), false, '切回后也不带游标');
    await page.locator('#ev-list details').first().locator('summary').click();
    /* 点击本身可能刚触发一轮查询（点走焦点 ⇒ 文本框补 change ⇒ 页面 change 即查询）：
     * 等这一轮画完再读面板，否则读到骨架行（空串）。 */
    await settledList();
    /* 严重度字段 `spec.type` 在 v4 **不存在**（events.yaml 刻意不带 Normal/Warning）。
     * 之前 mock 硬塞了它，把「真实数据里第三个 chip 是空药丸」这个 bug 藏住了；
     * mock 已对齐真实 wire，这里两种模式都断言**真实字段** reason。
     * #572：reason 也是机器码（Ingested / Pruned），界面只说人话 —— Ingested 是正常
     * 投递的恒量（信息量为零），**不占药丸位**；只有异常态才出药丸，文本取自字典
     * `code.event_reason.<码>`。所以断言按「API 事实 → 该码在页面上的表现」逐行对账，
     * 而不是拿 wire 码去 match 界面文本（那样 #572 之后必假红）。 */
    const listed = (await calls()).findLast(c => c.url.includes('/console/events') && c.response)?.response;
    assert.ok(Array.isArray(listed?.items) && listed.items.length, '事件列表必须真的拿回过一页事件');
    const evDict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
    const evRows = await page.locator('#ev-list article[data-uid]').evaluateAll((nodes) => nodes.map((n) => ({
      uid: n.getAttribute('data-uid'),
      text: n.innerText,
      pills: [...n.querySelectorAll('.ev-reason')].map((p) => ({ text: (p.textContent || '').trim(), title: p.getAttribute('title') })),
    })));
    assert.ok(evRows.length >= listed.items.length, '列表必须画出 API 返回的每一行，实际 ' + evRows.length + ' / ' + listed.items.length);
    for (const item of listed.items) {
      const reason = item.spec?.reason;
      assert.ok(reason, '事件必须带 spec.reason');
      const row = evRows.find((r) => r.uid === item.metadata.uid);
      assert.ok(row, '列表必须画出 API 返回的这条事件 ' + item.metadata.uid);
      if (reason === 'Ingested') {
        assert.equal(row.pills.length, 0, '#572：Ingested 不占药丸位（实际：' + JSON.stringify(row.pills) + '）');
        assert.ok(!row.text.includes('Ingested'), '#572：机器码不得当页面文案（实际：' + row.text + '）');
      } else {
        const label = evDict['code.event_reason.' + reason];
        assert.equal(typeof label, 'string', '字典必须有 code.event_reason.' + reason + '（否则异常态只能露出 wire 码）');
        assert.equal(row.pills.length, 1, '#572：异常态必须出一条 reason 药丸（实际：' + JSON.stringify(row.pills) + '）');
        assert.equal(row.pills[0].text, label, '#572：药丸必须显示人话「' + label + '」（实际：' + row.pills[0].text + '）');
      }
    }
    /* 空 chip 守卫：v4 没有 severity，页面不许再渲染空的 .ev-chip/.ix-chip——
     * 空 chip 被 44px 最小触控尺寸撑成空圆圈（用户实拍的那张图）。 */
    const emptyChips = await page.locator('#ev-list .ev-chip').evaluateAll((els) =>
      els.filter((e) => !(e.textContent || '').trim()).length);
    assert.equal(emptyChips, 0, '事件行不得有空的 chip（v4 没有 severity 字段）');
    // #374：deliveryId 是投递层内部标识，收进行内「明细」折叠 —— 断言改读 textContent（含折叠内容）
    assert.match(await page.locator('#ev-list').textContent(), /deliveryId/);
    check('Actual source+trace filter reset, sidebar-only namespace switch (reload), and cursor isolation across namespaces (empty→nonempty)');
    await shot('pagination-filters-scope'); await clean('events interaction');
  }
  if (mode === 'index') {
    if (d.mock) {
      await goto('index', 'namespace=default');
      assert.equal(await page.locator('#kpi-total').innerText(), '4');
      assert.equal(await page.locator('#kpi-today').innerText(), '4');
      assert.equal(await page.locator('#kpi-running').innerText(), '3');
      assert.equal(await page.locator('#kpi-failed').innerText(), '1');
      await page.waitForFunction(() => document.getElementById('notify-bell')?.dataset.failed != null, null, { timeout: 10000 });
      assert.equal(await page.locator('#notify-bell .notify-count').isVisible(), true, '#601：有失败任务时铃铛必须显示红点');
      assert.equal((await page.locator('#notify-bell .notify-count').innerText()).trim(), '1', '#601：红点上的数字 = 真实失败任务数');
      assert.equal(await count('#index-events [data-uid]'), 4);
      assert.equal(await count('#hm .hm-cell'), 371);
      assert.equal(await count('#flow-host.flograph--silk'), 1);
      assert.ok(await count('#flow-host svg'));
      assert.equal(await count('#flow-host .sl-node'), 7);
      const paths = (await calls()).map(c => c.url);
      assert.ok(paths.some(url => url === '/v1/stats?namespace=default'));
      assert.ok(paths.some(url => url === '/v1/namespaces/default/traces/trace_mock_t1'));
      assert.ok(paths.every(url => !url.startsWith('/v1/tasks')));
      assert.equal(await count('[data-nonpush-tile] .stat-spark svg'), 0);
      assert.equal(await count('[data-spark-scope="events"] svg'), 2);
      await shot('statistics-overview');
      await page.locator('#flow-host').scrollIntoViewIfNeeded();
      await shot('statistics-graph');
      await archiveCalls();
      await page.locator('#flow-open').click();
      await page.waitForURL((u) => u.pathname.endsWith('/trace.html') && u.searchParams.get('namespace') === 'default' && u.searchParams.get('traceUID') === 'trace_mock_t1' && u.searchParams.get('from') === 'index');
      await page.locator('#trace-tasks [data-task]').first().waitFor();
      check('Genuine namespace statistics/heatmap/events/graph, retained zero-device KPI, actual trace click');
      await clean('index-to-trace'); await shot('statistics-trace-link');
      return;
    }
    /* 真实权威：期望值从**同一份真实事实**算。
     *   · kpi-total / kpi-today 是 /v1/stats 的**事件**口径（total/today）；
     *   · kpi-running / kpi-failed 是 TaskList 的真实相位计数（pending+running / failed）；
     *   · 事件条数 = 页面同一条件（limit=8）的 console events。 */
    const stats = await d.api('/v1/stats?namespace=default');
    assert.equal(stats.status, 200);
    assert.ok(Number.isInteger(stats.body.total) && Number.isInteger(stats.body.today), '/v1/stats 必须给 total/today 数字');
    const taskList = await d.api('/v1/namespaces/default/tasks?limit=500');
    assert.equal(taskList.status, 200); assert.equal(taskList.body.kind, 'TaskList');
    const phases = taskList.body.items.map(t => t.status.phase);
    const working = phases.filter(p => p === 'pending' || p === 'running').length;
    const failed = phases.filter(p => p === 'failed').length;
    assert.ok(phases.length >= 4, '夹具必须长出多条真实任务，实际 ' + phases.length);
    assert.ok(working > 0 && failed > 0, '真实任务里必须同时有在途与失败（实际 ' + JSON.stringify(phases) + '）');
    const eventPage = await d.api('/v1/console/events?namespace=default&limit=8');
    assert.equal(eventPage.status, 200); assert.equal(eventPage.body.kind, 'EventList');
    const latestWithTrace = eventPage.body.items.find(e => e.spec.traceUID);
    assert.ok(latestWithTrace, 'console events 必须带 traceUID');
    const flowTrace = await d.api('/v1/namespaces/default/traces/' + latestWithTrace.spec.traceUID);
    assert.equal(flowTrace.status, 200);
    await goto('index', 'namespace=default');
    assert.equal(await page.locator('#kpi-total').innerText(), String(stats.body.total));
    assert.equal(await page.locator('#kpi-today').innerText(), String(stats.body.today));
    assert.equal(await page.locator('#kpi-running').innerText(), String(working));
    assert.equal(await page.locator('#kpi-failed').innerText(), String(failed));
    /* C-1（结构性）：已经有事件 ⇒ 「从 0 到第一条事件」与「接入你的 Agent」两块都收起。
       两块留在 DOM 里只切 hidden（排版/锚点不变），标记照旧置上——收起不等于没渲染过。 */
    assert.ok(stats.body.total > 0, '夹具必须让这个命名空间真的有事件（实际 total=' + stats.body.total + '）');
    assert.equal(await page.locator('#first-event').evaluate(n => n.hidden), true, '有事件时三步引导必须 hidden');
    assert.equal(await page.locator('#quickstart').evaluate(n => n.hidden), true, '有事件时「接入你的 Agent」必须 hidden');
    assert.equal(await page.locator('#first-event').getAttribute('data-ready'), '1', '收起不等于未渲染：data-ready 仍置 1');
    assert.equal(await page.locator('#first-event').getAttribute('data-complete'), '1', '收起不等于未渲染：data-complete 仍置 1');
    /* D-1（结构性）：失败 KPI 整个包在一个真链接里（数字本身可点）。落点是阻塞任务页
       （事件流没有服务端 status 过滤，#1063 把「自我否认的深链」换成能动手修的地方）。 */
    const failedLink = page.locator('#kpi-failed-link');
    assert.equal(await failedLink.count(), 1, '失败 KPI 必须有入口链接 #kpi-failed-link');
    assert.equal(await failedLink.evaluate(n => n.tagName), 'A', '入口必须是 <a>（不是 div + onclick）');
    assert.equal(await failedLink.getAttribute('href'), 'orphans.html?view=failed&namespace=default', '入口指向阻塞任务页的失败任务视图（#1280）');
    assert.equal(await failedLink.locator('#kpi-failed').count(), 1, '链接必须包住 KPI 数字本身（#kpi-failed）');
    await page.waitForFunction(() => document.getElementById('notify-bell')?.dataset.failed != null, null, { timeout: 10000 });
    assert.equal(await page.locator('#notify-bell .notify-count').isVisible(), true, '#601：有失败任务时铃铛必须显示红点');
    assert.equal((await page.locator('#notify-bell .notify-count').innerText()).trim(), failed > 9 ? '9+' : String(failed), '#601：红点上的数字 = 真实失败任务数');
    assert.ok((await page.locator('#notify-bell').getAttribute('aria-label')).includes(String(failed > 9 ? 9 : failed)), '#601：读屏要能读到条数');
    /* C-2 的另一半：没有对比数据时不得写「暂无对比」这种散文 —— 要么收起并留空文本，
       要么是真实数字（药丸里带数字）。 */
    const trend = page.locator('#kpi-total-trend');
    const trendHidden = await trend.evaluate(n => n.hidden);
    const trendText = (await trend.textContent()).trim();
    if (trendHidden) assert.equal(trendText, '', '趋势药丸收起时不得留文字（实际：' + trendText + '）');
    else assert.match(trendText, /[0-9]/, '趋势药丸要么收起，要么是真实数字（不得写「暂无对比」）：' + trendText);
    assert.equal(await count('#index-events [data-uid]'), eventPage.body.items.length);
    assert.equal(await count('#hm .hm-cell'), 371);
    assert.equal(await count('#flow-host.flograph--silk'), 1);
    assert.ok(await count('#flow-host svg'));
    // 首页链路卡与 trace / 源页同一套：底图（源的配置拓扑）+ 执行染色。
    // 所以图里有触发器节点 + 拓扑里的能力，而不是"只画这条 trace 的任务"。
    assert.equal(await count('#flow-host [data-node-id="__trigger__"]'), 1,
      '首页必须画出触发器节点（与其他页对齐）');
    const flowIds = await page.$$eval('#flow-host [data-node-id]', (ns) => ns.map((n) => n.getAttribute('data-node-id')));
    assert.ok(flowIds.length >= flowTrace.body.tasks.length + 1,
      '底图节点应包含触发器 + 执行过的能力，实际 ' + JSON.stringify(flowIds));
    const paths = (await calls()).map(c => c.url);
    assert.ok(paths.some(url => url === '/v1/stats?namespace=default'));
    assert.ok(paths.some(url => url === '/v1/namespaces/default/traces/' + latestWithTrace.spec.traceUID));
    assert.ok(paths.every(url => !url.startsWith('/v1/tasks')));
    assert.equal(await count('[data-nonpush-tile] .stat-spark svg'), 0);
    assert.equal(await count('[data-spark-scope="events"] svg'), 2);
    await shot('statistics-overview');
    await page.locator('#flow-host').scrollIntoViewIfNeeded();
    await shot('statistics-graph');
    await archiveCalls();
    await page.locator('#flow-open').click();
    await page.waitForURL((u) => u.pathname.endsWith('/trace.html') && u.searchParams.get('namespace') === 'default' && u.searchParams.get('traceUID') === latestWithTrace.spec.traceUID && u.searchParams.get('from') === 'index');
    await page.locator('#trace-tasks [data-task]').first().waitFor();
    assert.equal(await count('#trace-tasks [data-task]'), flowTrace.body.tasks.length);
    check('Genuine namespace statistics/heatmap/events/graph, retained zero-device KPI, actual trace click');
    await clean('index-to-trace'); await shot('statistics-trace-link');
  }
  if (mode === 'trace') {
    if (d.mock) {
      await goto('trace', 'namespace=default&traceUID=trace_mock_t1');
      assert.equal(await count('#trace-tasks [data-task]'), 7);
      assert.equal(await count('#trace-graph.flograph--silk'), 1);
      assert.ok(await count('#trace-graph svg'));
      assert.equal(await count('#trace-graph .sl-node'), 7, '底图 = 触发器 + deploy-hook 拓扑里的 5 个能力 + 历史已执行能力 notify 补回节点（#1384）；7 个节点与 7 张任务卡各算各的');
      const cards = await page.$$eval('#trace-tasks [data-task] [data-phase]', (ns) => ns.map((n) => n.getAttribute('data-phase')));
      const open = cards.filter((p) => !['succeeded', 'failed', 'cancelled', 'abandoned'].includes(p)).length;
      assert.equal(open, 3, 'fixture：tsk_mock_5/7 pending + tsk_mock_6 running，实际 ' + JSON.stringify(cards));
      const settledText = (sel) => page.waitForFunction((s2) => {
        const text = (document.querySelector(s2)?.textContent || '').trim();
        return text || false;
      }, sel, { timeout: 15000 }).then((h) => h.jsonValue());
      const barMeta = await settledText('#trace-graph .flograph-bar-meta');
      assert.equal(barMeta, '7 tasks · replay 3.5s · 1 failed', '条前缀的任务数必须与回放时长同源（7 拍 × 0.5s）');
      assert.equal(await settledText('#trace-graph .hud-active'),
        'replay ended · ' + (cards.length - open) + '/' + cards.length + ' tasks finished · 1 failed',
        'HUD 分母必须是任务卡数（7），不是图节点数（6）');
      /* #572：剪枝码走人话（prune.<码>），wire 码不再当页面文案。期望值取自运行时字典。 */
      const mockPruneDict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
      assert.equal(typeof mockPruneDict['prune.param_schema'], 'string', '字典必须有 prune.param_schema');
      const mockPrunedText = await page.locator('#trace-pruned').innerText();
      assert.ok(mockPrunedText.includes(mockPruneDict['prune.param_schema']),
        '剪枝面板必须显示人话「' + mockPruneDict['prune.param_schema'] + '」，实际：' + mockPrunedText);
      assert.match(await page.locator('#trace-events').innerText(), /capability.emit/);
      await assertSingleTraceRead('mock trace 页');
      assert.match(await page.locator('#trace-tasks [data-task="tsk_mock_4"]').innerText(), /3\/3/);
      const outcomeCard = page.locator('#trace-outcome');
      assert.equal(await outcomeCard.count(), 1);
      assert.equal(await outcomeCard.getAttribute('data-outcome-kind'), 'failed');
      assert.ok((await outcomeCard.innerText()).includes(mockPruneDict['outcome.kind.failed']));
      assert.equal(await page.locator('#trace-outcome [data-outcome-jump="tsk_mock_4"]').getAttribute('href'), '#trace-task-tsk_mock_4');
      assert.equal(await page.locator('#trace-tasks [data-task="tsk_mock_4"]').getAttribute('id'), 'trace-task-tsk_mock_4');
      assert.equal(await page.locator('#trace-outcome [data-outcome-action="logs"]').getAttribute('href'), 'task.html?namespace=default&id=tsk_mock_4&from=trace&name=trace_mock_t1#task-logs');
      assert.equal(await page.locator('#trace-outcome [data-outcome-action="rerun"]').count(), 1);
      assert.equal(await page.$$eval('#trace-content > *', (ns) => ns[0] && ns[0].getAttribute('id')), 'trace-outcome');
      await goto('trace', 'namespace=prod&traceUID=trace_mock_t3');
      await page.locator('#trace-outcome').waitFor();
      assert.equal(await page.locator('#trace-outcome').getAttribute('data-outcome-kind'), 'needs_human');
      assert.ok((await page.locator('#trace-outcome').innerText()).includes(mockPruneDict['outcome.kind.needs_human']));
      assert.equal(await page.locator('#trace-outcome [data-outcome-link="pr"]').getAttribute('href'), 'https://github.com/acme/api/pull/77');
      assert.equal(await page.locator('#trace-outcome [data-outcome-link="issue"]').getAttribute('href'), 'https://github.com/acme/api/issues/1392');
      assert.equal(await page.locator('#trace-outcome [data-outcome-task="tsk_mock_21"]').count(), 1);
      await goto('trace', 'namespace=default&traceUID=trace_mock_t1');
      await page.locator('#trace-tasks [data-task]').first().waitFor();
      await shot('nonempty-graph-pruned');
      await archiveCalls();
      await page.locator('#trace-tasks [data-task="tsk_mock_5"] .tr-head > a.tr-id').click();
      await page.waitForURL((u) => u.pathname.endsWith('/task.html') && u.searchParams.get('namespace') === 'default' && u.searchParams.get('id') === 'tsk_mock_5' && u.searchParams.get('from') === 'trace' && u.searchParams.get('name') === 'trace_mock_t1');
      await page.locator('#task-phase').waitFor();
      const taskFactsDict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
      const waitingText = await page.locator('#task-facts [data-field="waitingReason"]').innerText();
      assert.ok(waitingText.includes(taskFactsDict['task.v4.waiting_reason.retry_backoff']), 'waitingReason must render locale text: ' + waitingText);
      assert.ok(waitingText.includes('retry_backoff'), 'waitingReason keeps the raw code beside the label: ' + waitingText);
      check('Actual single Trace readmodel, nonempty v4 graph/pruned/attempt facts and Task deep link');
      await clean('trace-to-task');
      return;
    }
    /* 真实多跳链 trace（夹具：chain-root ─emit→ chain-mid ─emit→ chain-leaf，外加一条
     * 向非法 params schema 能力的 emit 被 route 剪枝）。断言按 readmodel 的真实事实对齐：
     * 节点数 = tasks 数（没有底图时 graphs.js 走 useTaskIds，不为触发器画节点）。 */
    const traceId = d.fx('chainTrace');
    const model = await d.api('/v1/namespaces/default/traces/' + traceId);
    assert.equal(model.status, 200);
    assert.ok(model.body.tasks.length >= 3, '夹具必须造出多跳链，实际 ' + model.body.tasks.length + ' 个任务');
    assert.ok(model.body.pruned.length >= 1, '夹具必须造出真实剪枝，实际 ' + model.body.pruned.length);
    await goto('trace', 'namespace=default&traceUID=' + traceId);
    assert.equal(await count('#trace-tasks [data-task]'), model.body.tasks.length);
    assert.equal(await count('#trace-graph.flograph--silk'), 1);
    assert.ok(await count('#trace-graph svg'));
    const nodeIds = await page.$$eval('#trace-graph [data-node-id]', (ns) => ns.map((n) => n.getAttribute('data-node-id')));
    assert.ok(nodeIds.length >= model.body.tasks.length, 'graph nodes cover every executed task: ' + nodeIds.join(','));
    assert.ok(nodeIds.includes('__trigger__'), 'base graph carries the trigger node: ' + nodeIds.join(','));
    /* 剪枝面板必须逐条显示 readmodel 里的真实原因码——以**人话**（#572：界面只说
     * 人话，wire 码不是文案）。期望值取自运行时字典 `prune.<码>`，四语改词自动跟随；
     * 原码仍由 `fact.spec.eventType` 的 readmodel 断言（以及折叠的工具 JSON）钉住。 */
    const pruneDict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
    for (const fact of model.body.pruned) {
      assert.equal(fact.spec.eventType, 'param_schema');
      const pruneLabel = pruneDict['prune.' + fact.spec.eventType];
      assert.equal(typeof pruneLabel, 'string', '字典必须有 prune.' + fact.spec.eventType + '（否则页面只能露出 wire 码）');
      const prunedText = await page.locator('#trace-pruned').innerText();
      assert.ok(prunedText.includes(pruneLabel), '剪枝面板必须显示人话「' + pruneLabel + '」，实际：' + prunedText);
      assert.ok(!prunedText.includes(fact.spec.eventType), '#572：剪枝码不得当页面文案，实际：' + prunedText);
    }
    // 事件面板必须显示 readmodel 里每条事件的真实 eventType（v4 没有 mock 的
    // `capability.emit`：剪枝观察行的 type 就是原因码）。
    const eventsText = await page.locator('#trace-events').innerText();
    for (const event of model.body.events) assert.ok(eventsText.includes(event.spec.eventType), '事件面板必须显示 ' + event.spec.eventType);
    await assertSingleTraceRead('real trace 页');
    const realOutcomeCard = page.locator('#trace-outcome');
    assert.equal(await realOutcomeCard.count(), 1);
    assert.equal(await realOutcomeCard.getAttribute('data-outcome-kind'), 'success');
    assert.ok((await realOutcomeCard.innerText()).includes(pruneDict['outcome.kind.success']));
    assert.ok((await page.locator('#trace-outcome-facts').innerText()).includes(traceId));
    assert.equal(await page.locator('#trace-outcome [data-outcome-action="pruned"]').getAttribute('href'), '#trace-pruned');
    const firstTask = model.body.tasks[0];
    assert.match(await page.locator('#trace-tasks [data-task="' + firstTask.metadata.name + '"]').innerText(),
      new RegExp(firstTask.status.attempt + '/' + firstTask.status.maxAttempts));
    await shot('nonempty-graph-pruned');
    await archiveCalls();
    await page.locator('#trace-tasks [data-task="' + firstTask.metadata.name + '"] .tr-head > a.tr-id').click();
    await page.waitForURL((u) => u.pathname.endsWith('/task.html') && u.searchParams.get('namespace') === 'default' && u.searchParams.get('id') === firstTask.metadata.name && u.searchParams.get('from') === 'trace' && u.searchParams.get('name') === traceId);
    await page.locator('#task-phase').waitFor();
    assert.equal(await page.locator('#task-phase').getAttribute('data-phase'), firstTask.status.phase);
    const factsText = await page.locator('#task-facts').innerText();
    assert.match(factsText, new RegExp(firstTask.status.attempt + '/' + firstTask.status.maxAttempts));
    // #374：configRevision / namespaceVarsRevision 收进「开发者信息」折叠 ——
    // 断言改读折叠区（textContent 含折叠内容），事实本身仍然被验证。
    const devText = await page.locator('#task-facts #task-dev').textContent();
    assert.match(devText, /namespaceVarsRevision/);
    assert.match(devText, new RegExp('configRevision[\\s\\S]*' + firstTask.status.configRevision));
    check('Actual multi-hop Trace readmodel, real task-node graph/pruned codes/attempt facts and Task deep link');
    await clean('trace-to-task');
    const failedTask = d.fx('failedTask');
    const failedBefore = await d.api('/v1/namespaces/default/tasks/' + failedTask);
    assert.equal(failedBefore.status, 200);
    assert.equal(failedBefore.body.status.phase, 'failed');
    await goto('orphans', 'view=failed&namespace=default');
    const failedRow = page.locator('#orp-list .orp-row[data-task="' + failedTask + '"]');
    await failedRow.waitFor();
    assert.equal(await failedRow.locator('[data-orp-action="rerun"]').isDisabled(), false);
    assert.equal(await failedRow.locator('[data-orp-action="abandon"]').isDisabled(), true);
    assert.ok((await failedRow.locator('[data-orp-action="abandon"]').getAttribute('title')).length > 0, 'terminal abandon must explain why it is disabled');
    await failedRow.locator('input[data-orp-select]').check();
    assert.match(await page.locator('#orp-batch-count').innerText(), /1 selected/);
    await page.locator('#orp-batch-rerun').click();
    await page.locator('#orp-batch-modal').waitFor({ state: 'visible' });
    assert.match(await page.locator('#orp-batch-summary').innerText(), /1 selected: 1 eligible, 0 will be skipped/);
    assert.match(await page.locator('#orp-batch-distribution').innerText(), /failed ×1/);
    assert.match(await page.locator('#orp-batch-distribution').innerText(), /chain-root ×1/);
    await page.locator('#orp-batch-confirm').click();
    await page.waitForFunction(() => /Done: 1 succeeded, 0 failed, 0 skipped/.test(document.querySelector('#orp-batch-status')?.textContent || ''), null, { timeout: 15000 });
    const outcomeLink = failedRow.locator('[data-orp-result="ok"] a');
    await outcomeLink.waitFor();
    const newId = new URL(await outcomeLink.getAttribute('href'), d.base).searchParams.get('id');
    const created = await d.api('/v1/namespaces/default/tasks/' + newId);
    assert.equal(created.status, 200);
    assert.equal(created.body.spec.rerunOf, failedTask);
    assert.equal(created.body.spec.traceUID, failedBefore.body.spec.traceUID);
    await page.locator('#orp-batch-close').click();
    await page.locator('#orp-batch-modal').waitFor({ state: 'hidden' });
    assert.equal(new URL(page.url()).searchParams.get('view'), 'failed');
    assert.equal(new URL(page.url()).searchParams.get('namespace'), 'default');
    check('Actual failed view inline terminal disable, batch confirmation, rerun task link and filter preservation');
    await clean('orphans-failed-batch');
  }
  if (mode === 'task') {
    if (d.mock) {
      await goto('task', 'namespace=default&id=tsk_mock_5');
      const mockTaskDict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
      const mockWaitingText = await page.locator('#task-facts [data-field="waitingReason"]').innerText();
      assert.ok(mockWaitingText.includes(mockTaskDict['task.v4.waiting_reason.retry_backoff']), 'waitingReason must render locale text: ' + mockWaitingText);
      assert.ok(mockWaitingText.includes('retry_backoff'), 'waitingReason keeps the raw code beside the label: ' + mockWaitingText);
      assert.match(await page.locator('#task-facts #task-dev').textContent(), /namespaceVarsRevision/);
      assert.equal(await page.locator('#task-facts [data-field="leaseExpiresAt"]').count(), 1, 'unset leaseExpiresAt keeps its field hook');
      assert.equal((await page.locator('#task-facts').innerText()).includes('leaseExpiresAt'), false, 'raw leaseExpiresAt label must not be visible');
      await page.locator('#logs-previous').selectOption('true');
      await page.waitForFunction(() => document.querySelector('#logs-output').textContent.includes('infra_transient'));
      assert.match(await page.locator('#logs-status').innerText(), /Truncated/);
      await page.locator('#task-logs').scrollIntoViewIfNeeded();
      await shot('actual-prior-attempt-logs');
      await acceptDialog(page, () => page.locator('#task-cancel').click());
      await page.waitForFunction(() => document.querySelector('#task-phase').dataset.phase === 'cancelled');
      assert.ok(await page.locator('#task-abandon').isDisabled());
      check('Actual waiting facts/previous archive logs/truncation/confirmed cancel terminal state');
      await shot('waiting-previous-cancelled');
      await goto('task', 'namespace=default&id=tsk_mock_6');
      await acceptDialog(page, () => page.locator('#task-abandon').click());
      await page.waitForFunction(() => document.querySelector('#task-phase').dataset.phase === 'abandoned');
      check('Actual running-task confirmed abandon terminal state, real unavailable log state');
      await goto('task', 'namespace=default&id=tsk_mock_2');
      await page.waitForFunction(() => document.querySelectorAll('#emissions-list [data-event-id]').length === 3);
      assert.equal(await count('#emissions-list [data-event-id]'), 3);
      assert.equal(await page.locator('#emissions-more').isDisabled(), true);
      const emissionsCall = (await calls()).findLast(call => /\/emissions(\?|$)/.test(call.url));
      assert.match(emissionsCall.url, /limit=20/);
      const emissionsText = await page.locator('#emissions-list').innerText();
      assert.match(emissionsText, /params do not satisfy the target contract/);
      assert.ok(!emissionsText.includes('param_schema'), '页面文案不出现实现术语（原因码只在 API/标题里）');
      assert.match(await page.locator('#task-env').innerText(), /SOURCE_ROOT/);
      const envPairs = await page.locator('#task-env dl > div').evaluateAll(rows => rows.map(row => ({
        name: row.querySelector('dt').textContent, source: row.querySelector('dd').textContent,
      })));
      const diagnostics = (await calls()).findLast(call => call.url === '/v1/namespaces/default/tasks/tsk_mock_2').response.status.envDiagnostics;
      assert.ok(diagnostics.every(fact => Object.keys(fact).sort().join(',') === 'name,source'));
      assert.deepEqual(envPairs, diagnostics);
      assert.deepEqual(envPairs, [
        { name: 'SOURCE_ROOT', source: 'local' },
        { name: 'GIT_TERMINAL_PROMPT', source: 'node' },
      ]);
      assert.ok(!/ghp_secret|hmac_mock_secret|never-print-value/.test(await page.locator('#task-env').innerText()));
      const artifact = page.locator('#task-result a');
      const href = await artifact.getAttribute('href');
      assert.match(href, /^\/v1\/namespaces\/default\/tasks\/tsk_mock_2\/artifacts\/[a-f0-9]{64}$/);
      const downloading = page.waitForEvent('download');
      await artifact.click();
      const download = await downloading;
      assert.equal(download.suggestedFilename(), 'report.md');
      const data = await readFile(await download.path());
      assert.equal(createHash('sha256').update(data).digest('hex'), href.split('/').at(-1));
      check('Actual emissions first page shows all 3 at 20 per page and managed artifact download hash, env names only');
      await shot('emissions-env-managed-artifact');
      await goto('task', 'namespace=default&id=tsk_mock_4');
      await page.locator('#task-result a').click();
      await page.waitForFunction(() => document.querySelector('#task-result').textContent.includes('410 artifact_expired'));
      check('Actual expired artifact410 shown while retained manifest remains');
      await clean('message diagnostics'); await shot('artifact-expired410');
      await page.evaluate(() => {
        const sample = MockApi.state.tasks.find(t => t.phase === 'failed');
        const base = JSON.parse(JSON.stringify(sample));
        const mk = (name, patch) => ({
          ...base, ...patch, name, ns: 'default', traceUID: 'trace_mock_t1', phase: 'failed', attempts: [],
          createdAt: new Date(Date.now() - 5000).toISOString(),
          result: { summary: 'fixture failed', artifacts: [], error: { reason: 'script_failed', message: 'fixture failed' } },
        });
        MockApi.state.tasks.push(mk('tsk_mock_failed_nd', { capability: 'fixer', capabilityVersion: 1, params: {} }));
        MockApi.state.tasks.push(mk('tsk_mock_failed_nocap', { capability: '', capabilityVersion: null, params: {} }));
        MockApi.state.tasks.push(mk('tsk_mock_failed_flaky', { capability: 'run-tests', capabilityVersion: 3, params: {} }));
        sessionStorage.setItem('f3-facts', JSON.stringify(MockApi.state));
      });
      await goto('orphans', 'view=failed&namespace=default');
      const ndRow = page.locator('#orp-list .orp-row[data-task="tsk_mock_failed_nd"]');
      await ndRow.waitFor();
      assert.equal(await page.locator('#orp-list .orp-row').count(), 4);
      assert.equal(await ndRow.locator('[data-orp-action="rerun"]').isDisabled(), false);
      assert.equal(await ndRow.locator('[data-orp-action="abandon"]').isDisabled(), true);
      assert.match(await ndRow.locator('[data-orp-action="abandon"]').getAttribute('title'), /terminal/i);
      const noCapRow = page.locator('#orp-list .orp-row[data-task="tsk_mock_failed_nocap"]');
      assert.equal(await noCapRow.locator('[data-orp-action="rerun"]').isDisabled(), true);
      assert.match(await noCapRow.locator('[data-orp-action="rerun"]').getAttribute('title'), /Missing capability name/);
      const inlineConfirm = await acceptDialog(page, () => ndRow.locator('[data-orp-action="rerun"]').click());
      assert.match(inlineConfirm, /idempotent:false/);
      assert.match(inlineConfirm, /same trace/);
      await ndRow.locator('[data-orp-result="ok"] a').waitFor();
      const inlineRerun = (await calls()).findLast(c => c.url.endsWith('/tasks/tsk_mock_failed_nd/rerun'));
      assert.equal(inlineRerun.method, 'POST');
      assert.equal(inlineRerun.httpStatus, 200);
      assert.equal(inlineRerun.response.spec.rerunOf, 'tsk_mock_failed_nd');
      assert.equal(inlineRerun.response.spec.traceUID, 'trace_mock_t1');
      assert.equal(new URL(page.url()).searchParams.get('view'), 'failed');
      assert.equal(new URL(page.url()).searchParams.get('namespace'), 'default');
      await page.evaluate(() => { window.__f3Reject = '/tasks/tsk_mock_failed_flaky/rerun'; });
      await page.locator('#orp-select-all').check();
      assert.match(await page.locator('#orp-batch-count').innerText(), /4 selected/);
      await page.locator('#orp-batch-rerun').click();
      await page.locator('#orp-batch-modal').waitFor({ state: 'visible' });
      assert.match(await page.locator('#orp-batch-summary').innerText(), /4 selected: 3 eligible, 1 will be skipped/);
      assert.match(await page.locator('#orp-batch-distribution').innerText(), /failed ×4/);
      assert.match(await page.locator('#orp-batch-distribution').innerText(), /fixer ×1/);
      assert.match(await page.locator('#orp-batch-warning').innerText(), /idempotent:false/);
      assert.match(await page.locator('#orp-batch-warning').innerText(), /tsk_mock_failed_nd/);
      assert.match(await page.locator('#orp-batch-skipped').innerText(), /tsk_mock_failed_nocap/);
      assert.match(await page.locator('#orp-batch-skipped').innerText(), /Missing capability name/);
      await page.locator('#orp-batch-confirm').click();
      await page.waitForFunction(() => /Done: 2 succeeded, 1 failed, 1 skipped/.test(document.querySelector('#orp-batch-status')?.textContent || ''), null, { timeout: 15000 });
      const failedItem = page.locator('#orp-batch-modal .orp-batch-item.is-failed');
      await failedItem.waitFor();
      assert.match(await failedItem.innerText(), /tsk_mock_failed_flaky/);
      assert.match(await failedItem.innerText(), /retained_rejection/);
      assert.match(await failedItem.innerText(), /Actual retained rejection sentinel/);
      assert.equal(await page.locator('#orp-batch-retry').isVisible(), true);
      assert.equal(await page.locator('#orp-batch-confirm').isVisible(), false);
      await page.evaluate(() => { window.__f3Reject = ''; });
      await page.locator('#orp-batch-retry').click();
      await page.waitForFunction(() => /Done: 3 succeeded, 0 failed, 1 skipped/.test(document.querySelector('#orp-batch-status')?.textContent || ''), null, { timeout: 15000 });
      assert.equal(await page.locator('#orp-batch-retry').isVisible(), false);
      assert.equal(await page.locator('#orp-batch-close').isVisible(), true);
      const retried = (await calls()).findLast(c => c.url.endsWith('/tasks/tsk_mock_failed_flaky/rerun'));
      assert.equal(retried.httpStatus, 200);
      assert.equal(retried.response.spec.rerunOf, 'tsk_mock_failed_flaky');
      assert.equal((await calls()).filter(c => c.url.includes('tsk_mock_failed_nocap') && c.method === 'POST').length, 0, 'skipped item must never be posted');
      assert.equal((await calls()).filter(c => c.url.endsWith('/abandon')).length, 0, 'failed view abandon must not post');
      await page.locator('#orp-batch-close').click();
      await page.locator('#orp-batch-modal').waitFor({ state: 'hidden' });
      assert.equal(await page.locator('#orp-list .orp-row[data-task="tsk_mock_failed_flaky"] [data-orp-result="ok"] a').count(), 1);
      assert.equal(await page.locator('#orp-list .orp-row[data-task="tsk_mock_failed_nocap"] [data-orp-result]').count(), 0);
      assert.match(await page.locator('#orp-batch-count').innerText(), /0 selected/);
      await page.locator('#orp-select-all').check();
      await page.locator('#orp-batch-abandon').click();
      await page.locator('#orp-batch-modal').waitFor({ state: 'visible' });
      assert.match(await page.locator('#orp-batch-summary').innerText(), /4 selected: 0 eligible, 4 will be skipped/);
      assert.equal(await page.locator('#orp-batch-confirm').isDisabled(), true);
      await page.locator('#orp-batch-cancel').click();
      await page.locator('#orp-batch-modal').waitFor({ state: 'hidden' });
      assert.equal(new URL(page.url()).searchParams.get('view'), 'failed');
      assert.equal(new URL(page.url()).searchParams.get('namespace'), 'default');
      check('Actual failed view inline rerun, batch select-all, non-idempotent warning, skip, partial failure retry and abandon skip reasons');
      await clean('orphans-failed-batch'); await shot('failed-batch-results');
      return;
    }
    /* 真实权威：任务详情页的每一块事实都由最近一次真实执行产生 ——
     *   · 在跑任务：真实 lease（leaseExpiresAt/attempt 都是产品写的行）；
     *     日志档案由执行它的节点回答 logs_request（truncated=true）；
     *   · pending 任务：真取消 → cancelled 终态（不乐观上屏）；
     *   · 成功任务：3 条真实 emission（2 条建子任务 + 1 条 param_schema 剪枝，每页 20 首屏全部展示）
     *     + 一条**真实上传**的产物（下载字节的 sha256 就是路径里的 sha256）；
     *   · 产物副本被保留期清掉的任务：下载必须 410 artifact_expired。 */
    const runningTask = d.fx('runningTask');
    const running = await d.api('/v1/namespaces/default/tasks/' + runningTask);
    assert.equal(running.status, 200);
    assert.equal(running.body.status.phase, 'running');
    await goto('task', 'namespace=default&id=' + runningTask);
    const factsText = await page.locator('#task-facts').innerText();
    assert.equal(await page.locator('#task-facts [data-field="waitingReason"]').count(), 1, 'unset waitingReason keeps its field hook');
    assert.equal(await page.locator('#task-facts [data-field="leaseExpiresAt"]').count(), 1, 'running leaseExpiresAt keeps its field hook');
    assert.equal(factsText.includes('waitingReason'), false, 'raw waitingReason label must not be visible: ' + factsText);
    assert.equal(factsText.includes('leaseExpiresAt'), false, 'raw leaseExpiresAt label must not be visible: ' + factsText);
    assert.match(factsText, new RegExp(running.body.status.attempt + '/' + running.body.status.maxAttempts));
    // 任务行的真实配置版本（不是 mock 的固定 7/12）。
    // #374：revision 字段收进「开发者信息」折叠 —— 断言改读折叠区
    const devText = await page.locator('#task-facts #task-dev').textContent();
    assert.match(devText, new RegExp('configRevision[\\s\\S]*' + running.body.status.configRevision));
    assert.match(devText, new RegExp('namespaceVarsRevision[\\s\\S]*' + running.body.status.namespaceVarsRevision));
    // 当前 attempt 的日志：中枢转发 logs_request，节点回 logs_response（truncated=true）。
    const logLines = d.fx('runningLogLines');
    await page.waitForFunction(text => document.querySelector('#logs-output').textContent.includes(text), logLines[1]);
    assert.match(await page.locator('#logs-status').innerText(), /Truncated/);
    assert.match(await page.locator('#logs-status').innerText(), new RegExp('\\b' + running.body.status.attempt + '\\b'));
    // previous=true 且没有上一次执行：契约唯一允许的空结果（attempt 0 / lines []）。
    await page.locator('#logs-previous').selectOption('true');
    // 空结果的可见文案来自 locale（task.v4.logs_empty）；等它出现，证明页面真的
    // 拿到了「200 + attempt 0 + lines []」而不是把 410/超时画成"什么都没打印"。
    await page.waitForFunction(() => document.querySelector('#logs-status').textContent.includes('0') && document.querySelector('#logs-output').textContent.includes('No lines for this attempt'));
    const previous = await d.api('/v1/namespaces/default/tasks/' + runningTask + '/logs?previous=true&tailLines=100');
    assert.equal(previous.status, 200);
    assert.equal(previous.body.attempt, 0);
    assert.deepEqual(previous.body.lines, []);
    await page.locator('#task-logs').scrollIntoViewIfNeeded();
    await shot('actual-attempt-logs');
    // pending 任务：真取消 → cancelled 终态。#586：没执行过的任务一次都不请求 /logs（真服务只能回 410 把它说成“已过期”）。
    const pendingTask = d.fx('pendingTask');
    await goto('task', 'namespace=default&id=' + pendingTask);
    assert.ok(!(await calls()).some(c => c.url.includes('/logs')), '未执行的任务不得请求 /logs');
    assert.match(await page.locator('#task-logs').innerText(), /hasn.t started yet/, '未执行的任务要直说还没开始，不是“已过期”');
    await acceptDialog(page, () => page.locator('#task-cancel').click());
    await page.waitForFunction(() => document.querySelector('#task-phase').dataset.phase === 'cancelled');
    assert.ok(await page.locator('#task-abandon').isDisabled());
    assert.equal((await d.api('/v1/namespaces/default/tasks/' + pendingTask)).body.status.phase, 'cancelled');
    check('Actual waiting facts/real node log archive truncation/confirmed cancel terminal state');
    await shot('waiting-logs-cancelled');
    // 在跑任务：真放弃 → abandoned 终态（节点回 cancel.ack{reaped:true}）。
    await goto('task', 'namespace=default&id=' + runningTask);
    await acceptDialog(page, () => page.locator('#task-abandon').click());
    await page.waitForFunction(() => document.querySelector('#task-phase').dataset.phase === 'abandoned');
    assert.equal((await d.api('/v1/namespaces/default/tasks/' + runningTask)).body.status.phase, 'abandoned');
    check('Actual running-task confirmed abandon terminal state, real unavailable log state');
    // 成功任务：emission 首屏 + 真实产物下载。
    const messageTask = d.fx('messageTask');
    await goto('task', 'namespace=default&id=' + messageTask);
    await page.waitForFunction(() => document.querySelectorAll('#emissions-list [data-event-id]').length === 3);
    assert.equal(await count('#emissions-list [data-event-id]'), 3);
    assert.equal(await page.locator('#emissions-more').isDisabled(), true);
    const firstEmissionsCall = (await calls()).findLast(call => /\/emissions(\?|$)/.test(call.url));
    assert.match(firstEmissionsCall.url, /limit=20/);
    const pagedEmissionsText = await page.locator('#emissions-list').innerText();
    assert.match(pagedEmissionsText, /params do not satisfy the target contract/);
    assert.ok(!pagedEmissionsText.includes('param_schema'), '页面文案不出现实现术语（原因码只在 API/标题里）');
    const envPairs = await page.locator('#task-env dl > div').evaluateAll(rows => rows.map(row => ({
      name: row.querySelector('dt').textContent, source: row.querySelector('dd').textContent,
    })));
    const detail = (await calls()).findLast(call => call.url === '/v1/namespaces/default/tasks/' + messageTask).response;
    // envDiagnostics 是 TaskStatus 的契约字段（resource.yaml·TaskEnvDiagnostic）：页面必须
    // 逐条等于服务端给的那份（只 name/source，没有值）。
    const diagnostics = detail.status.envDiagnostics || [];
    assert.deepEqual(envPairs, diagnostics.map(fact => ({ name: fact.name, source: fact.source })));
    assert.ok(envPairs.every(pair => Object.keys(pair).sort().join(',') === 'name,source'));
    // 真实产物：下载字节的 sha256 必须等于 URL 里的 sha256（中枢 spool 的真实副本）。
    const artifact = page.locator('#task-result a');
    const href = await artifact.getAttribute('href');
    assert.match(href, new RegExp('^/v1/namespaces/default/tasks/' + messageTask + '/artifacts/[a-f0-9]{64}$'));
    const downloading = page.waitForEvent('download');
    await artifact.click();
    const download = await downloading;
    assert.equal(download.suggestedFilename(), 'report.md');
    const data = await readFile(await download.path());
    assert.equal(createHash('sha256').update(data).digest('hex'), href.split('/').at(-1));
    check('Actual emissions first page shows all 3 at 20 per page and managed artifact download hash, env names only');
    await shot('emissions-env-managed-artifact');
    // 产物与日志档案被保留期清掉：元数据在、副本不在 → 410 artifact_expired；跑过的任务档案不在 → 410 no_local_archive。
    await goto('task', 'namespace=default&id=' + d.fx('expiredTask'));
    await page.waitForFunction(() => document.querySelector('#logs-output').textContent.includes('The log archive is no longer available'), null, { timeout: 15000 });
    await page.locator('#task-result a').click();
    await page.waitForFunction(() => document.querySelector('#task-result').textContent.includes('410 artifact_expired'));
    check('Actual expired artifact410 shown while retained manifest remains');
    await clean('message diagnostics'); await shot('artifact-expired410');
  }
  if (mode === 'errors') {
    await goto('index', 'namespace=default');
    const disconnected = (await calls()).filter(c => c.url.includes('/console/events') && c.error);
    assert.ok(disconnected.length > 0, 'Actual Event transport requests fail after same-case navigation');
    assert.ok(disconnected.every(c => c.error.includes('deliberate disconnected transport') && c.httpStatus === undefined), 'Transport failure is not a normal HTTP200 or an empty EventList');
    assert.equal(await page.evaluate(() => window.__f3Fault), '/console/events', 'Fault survives navigation until explicit clear');
    /* #378：loadErrorNode 现在固定带「复制详情」（报障要机器事实），所以"按钮恰好 1 个"
       不再是事实；断言改成"恰好 1 个**重试动作**" —— 意图（错误态里有真重试）不变且更准。 */
    assert.equal(await count('#flow-host [data-err-action="retry"]'), 1, 'Graph failure has a real retry action');
    assert.ok(!(await page.locator('#flow-host').innerText()).includes('No events'));
    assert.ok(await count('#index-events button'));
    // KPI 的 total 是事件口径：真实权威下它等于 /v1/stats 的 total（mock 下是种子里的 4）。
    const total = d.mock ? '4' : String((await d.api('/v1/stats?namespace=default')).body.total);
    assert.equal(await page.locator('#kpi-total').innerText(), total);
    check('Disconnected Event read: graph/list show real errors while genuine statistics remain');
    await page.locator('#flow-host').scrollIntoViewIfNeeded();
    await shot('index-event-error-not-empty');
    await page.evaluate(() => window.__f3Fault = '');
    const beforeRetry = (await calls()).length;
    await page.locator('#flow-host [data-err-action="retry"]').click();
    await page.waitForFunction(before => window.__f3Calls.slice(before).some(c => c.url.includes('/console/events') && c.httpStatus === 200 && c.result?.kind === 'EventList'), beforeRetry);
    await page.locator('#flow-host svg').first().waitFor();
    assert.ok(!(await page.locator('#flow-host').innerText()).includes('disconnected'), 'Native retry replaces the Graph error with a real graph');
    await page.waitForFunction(() => { const list=document.querySelector('#index-events'); return !!list?.textContent.trim() && !list.textContent.includes('disconnected'); });
    assert.equal(await count('#index-events button'), 0, 'The same native refresh also restores the Event list, without another retry');
    const recovered = (await calls()).slice(beforeRetry).filter(c => c.url.includes('/console/events'));
    assert.ok(recovered.length > 0 && recovered.every(c => !c.error && c.httpStatus === 200 && c.result?.kind === 'EventList'), 'Cleared fault yields only actual successful Event requests, not stale failure evidence');
    assert.equal(await page.evaluate(() => sessionStorage.getItem('f3-transport-fault')), null, 'Explicit clear does not leave a fault in the next document');
    check('Actual disconnected requests persist across navigation; the unique native Graph retry recovers HTTP200/EventList/SVG');
    const pendingTask = d.fx('pendingTask');
    await goto('task', 'namespace=default&id=' + pendingTask);
    await req('/v1/namespaces/default/tasks/' + pendingTask + '/cancel', { method: 'POST', body: '{}' });
    await acceptDialog(page, () => page.locator('#task-abandon').click());
    await page.waitForFunction(() => document.querySelector('#task-action-error button'));
    const rejected = (await calls()).findLast(call => call.url.endsWith('/abandon'));
    assert.equal(rejected.status, 409);
    assert.equal(await page.locator('#task-phase').getAttribute('data-phase'), 'pending');
    await page.locator('#msg-refresh').click();
    await page.waitForFunction(() => document.querySelector('#task-phase').dataset.phase === 'cancelled');
    assert.ok(await page.locator('#task-abandon').isDisabled());
    check('Concurrent actual cancel produces visible abandon409, no optimistic terminal, explicit refresh confirms');
    await shot('task-action409-refreshed-terminal');
  }

}
