// F3b2b: registered UI-shift matrix + retained UX19–23 browser cases.
// Explicit preview authority only under E2E_MOCK_ONLY=1; the default is the real server.
import assert from "node:assert/strict";
import { mkdir } from "node:fs/promises";
import path from "node:path";
import {
  ANCHORS, DATA_PAGES, KEY_PAGES, LANGS, MATRIX_VIEWS, PAGES, STANDALONE, TABLET_VIEW, THEMES, VIEWPORTS,
  auditPage, fixtures, gotoGuarded, gotoPage, matrixCases, openDriver, shoot, viewUrl, greetGuest, greetMember, passiveUiProbe,
} from "./f3-ui-helper.mjs";

export const GRID = matrixCases();
const shots = KEY_PAGES.map(page => ({ id: "shots-" + page, page }));
const SUITES = Object.freeze({
  ui_shift: Object.freeze([
    ...GRID.map(c => ({ id: c.id, kind: "grid", pages: c.pages, lang: c.lang, theme: c.theme, viewport: c.viewport, views: c.pages.length })),
    { id: "shift-lang-hint", kind: "shift", lang: "zh-CN", views: 1 },
    { id: "shift-scope-slot", kind: "shift", lang: "zh-CN", views: 1 },
    { id: "shift-collapsed", kind: "shift", lang: "zh-CN", views: 1 },
    { id: "shift-prelayout-expanded", kind: "shift", lang: "zh-CN", views: 1 },
    { id: "shift-prelayout-collapsed", kind: "shift", lang: "zh-CN", views: 1 },
    { id: "sidebar-nav-fit", kind: "sidebar", lang: "zh-CN", views: 4 },
    { id: "interact-namespace-switch", kind: "interact", lang: "zh-CN", views: 1 },
    { id: "interact-dialogs", kind: "interact", lang: "zh-CN", views: 1 },
    { id: "interact-error-states", kind: "interact", lang: "zh-CN", views: 2 },
    { id: "interact-error-403", kind: "interact", lang: "zh-CN", views: 1 },
    { id: "retained-auth-shell", kind: "retained", lang: "en", views: 1 },
    { id: "retained-graph", kind: "retained", lang: "en", views: 1 },
    { id: "guards-guest", kind: "guard", lang: "zh-CN", views: 5 },
    /* #369（覆盖 #384 的旧方案）：390 视口下四类主内容（keys/admin 表 / 链路图 /
       热力图 / docs 代码块）必须「不用横滚就能读完」，但**不许靠折叠**：
       链路图要画出完整链路（节点数/连线数与 1440 档一致），热力图要画出完整
       53 周（371 格），只是几何缩小。默认态零横向滚动容器。 */
    {
      id: "mobile-390-fits",
      kind: "mobile",
      pages: ["keys", "admin", "index", "docs", "trace"],
      lang: "zh-CN",
      theme: "dark",
      viewport: "mobile",
      views: 5,
    },
    /* 同一组事实在 768×1024 竖屏平板上必须同样成立 —— 验收口径是
       390 / 360 / **768** 三档，而「内容档」820 正是为 768 而立（640 档覆盖不到）。
       没有这条，断点退回 <640 也一样是绿的。 */
    {
      id: "mobile-768-fits",
      kind: "tablet",
      pages: ["keys", "admin", "index", "docs", "trace"],
      lang: "zh-CN",
      theme: "dark",
      viewport: "tablet",
      views: 5,
    },
    /* 宽档回归守卫：桌面（1440/1024/820）必须还是横向完整图，且 DOM 里不能残留
       任何紧凑视图控件（#369 已把 `.flograph-compact*` 整块删掉，这里同时钉住
       「删干净了」这件事）。820 是内容档边界外侧 —— JS 的 matchMedia 与 ui.css 的
       819.98 必须同时切，差 1px 就会在 820 上画纵向图。三个宽度都要量：
       ① 无 compact 残留；② 完整图可见；③ .flograph-scroll 无纵向嵌套滚动
       （24px 的纵向溢出会吃掉滚轮，f3 clean() 的 mouse.wheel 断言会超时）；
       ④ 页面级不横滚。 */
    {
      id: "desktop-graph-clean",
      kind: "desktop",
      pages: ["index", "trace"],
      lang: "zh-CN",
      theme: "dark",
      viewport: "desktop",
      views: 2,
    },
    ...shots.map(s => ({ id: s.id, kind: "shots", lang: "zh-CN", page: s.page, views: 4 })),
  ]),
  ux_regression_19_23: Object.freeze([
    { id: "ux19-member-admin", kind: "ux", views: 1 },
    { id: "ux21-authme-identity", kind: "ux", views: 1 },
    { id: "ux22-passkey-empty-enrollment", kind: "ux", views: 1 },
    { id: "ux23-no-push-surface", kind: "ux", views: 1 },
    { id: "retained-guards", kind: "guard", views: 5 },
    { id: "retained-login-form", kind: "guard", views: 1 },
  ]),
});

export function casesFor(suite) {
  const cases = SUITES[suite];
  assert.ok(cases, "registered suite " + suite);
  assert.equal(new Set(cases.map(c => c.id)).size, cases.length, "unique case ids in " + suite);
  return cases.map(c => ({ ...c }));
}
export function registeredViews(suite) {
  const cases = casesFor(suite);
  if (suite !== "ui_shift") return { views: cases.reduce((n, c) => n + c.views, 0), matrix: 0 };
  const matrix = cases.filter(c => c.kind === "grid").reduce((n, c) => n + c.pages.length, 0);
  assert.equal(matrix, MATRIX_VIEWS, "registered matrix views");
  return { views: cases.reduce((n, c) => n + c.views, 0), matrix };
}

const counter = () => ({ n: 0, inc() { this.n++; } });
async function withDriver(id, options, fn) {
  const d = await openDriver(id, options);
  const count = counter();
  try { return await fn(d, count); }
  finally { await d.stop(); }
}
const ok = (checks, views, extra = {}) => ({ ok: true, checks, report: { errors: [], views, ...extra } });
// Reads the live call log; archiving (which clears it) only happens after a read.
const writeWrites = async d => (await d.calls()).filter(x => x.method !== "GET");

// ---------- matrix: 19 pages x 4 langs x light/dark x desktop1440/mobile390 ----------
async function gridCase(c) {
  return withDriver(c.id, { lang: c.lang, theme: c.theme }, async (d, count) => {
    await d.page.setViewportSize(VIEWPORTS[c.viewport]);
    const f = await fixtures(d);
    const pages = [];
    for (const page of c.pages) {
      const guest = page === "login";
      const errorsFrom = d.report.errors.length;
      try {
        await gotoPage(d, page, f, c.lang, { guest });
        pages.push(await auditPage(d, { page, lang: c.lang, theme: c.theme, viewport: c.viewport, guest, anchor: ANCHORS[page] }, errorsFrom));
        count.inc();
      } catch (error) {
        pages.push({ page, lang: c.lang, theme: c.theme, viewport: c.viewport, guest, attempted: true, ok: false, error: String(error.message || error).slice(0, 500), viewErrors: d.report.errors.slice(errorsFrom).slice(0, 4) });
      }
    }
    await d.finish();
    const failed = pages.filter(p => !p.ok);
    return { ok: failed.length === 0, checks: count.n, error: failed.length ? failed.map(p => p.page + ": " + p.error).join(" | ").slice(0, 900) : null, report: { errors: [], pages } };
  });
}

// ---------- 390 / 768：四类主内容不再需要横滚，且**不是靠折叠** ----------
// 断言的是四条验收（keys/admin 行式卡片、链路图完整图、热力图完整 53 周、
// docs 代码块软换行），全部量真实 DOM 几何；另加三条全局约束：
//   ① documentElement.scrollWidth == innerWidth（页面级不横滚）；
//   ② #page-main 里默认态下**没有任何**横向滚动容器 —— 不是「有提示就算过」，
//      而是主内容根本不该需要滚（保留的横滚只允许是用户主动打开的完整视图，
//      那条路径由 auditPage 的「白名单 + 可见提示」断言守）；
//   ③ 手机档画的必须**和宽档是同一张图**：节点数、连线数逐项相等（见下
//      mobileGraphFacts 的 mobile===wide 断言），不是 3 步摘要。
/* 链图 / 热力图的**真实几何**探针（page.evaluate 里跑，不引用外部变量）。
 * 「手机档画的是一张完整的图」不能被写成「有 .flograph-scroll 就算过」——
 * 这里量的是节点数、连线数、是否纵向、卡内有没有嵌套滚动、控件真实尺寸，
 * 以及热力图的 53×7 = 371 格是否整幅落在卡片内。 */
const GRAPH_FACTS = () => {
  const main = document.getElementById("page-main") || document.body;
  const graph = main.querySelector(".flograph--silk");
  const gScroll = main.querySelector(".flograph-scroll");
  const canvas = main.querySelector(".flograph-canvas");
  const int = (n) => Math.round(n);
  const nodeEls = graph ? [...graph.querySelectorAll("[data-node-id]")] : [];
  const cRect = canvas ? canvas.getBoundingClientRect() : null;
  /* 「画出来了」不能只看 DOM 里有没有节点 —— #384 的紧凑视图把节点留在 DOM 里
   * 只藏掉滚动容器，光数节点是量不出来的（那正是这条断言以前的漏洞）。所以这里
   * 逐卡量真实盒子，并核对每一张都落在画布内。 */
  const visible = nodeEls.filter((el) => {
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  });
  const inside = cRect
    ? nodeEls.filter((el) => {
        const r = el.getBoundingClientRect();
        return r.left >= cRect.left - 1 && r.right <= cRect.right + 1 && r.top >= cRect.top - 1 && r.bottom <= cRect.bottom + 1;
      })
    : [];
  return {
    hasGraph: !!graph,
    isVertical: graph ? graph.classList.contains("is-vertical") : false,
    nodes: nodeEls.length,
    visibleNodes: visible.length,
    nodesInsideCanvas: inside.length,
    edges: graph ? graph.querySelectorAll("path.sl-core").length : 0,
    /* #369 删掉紧凑视图之后，这三种 class 一个都不该再出现（DOM 里残留就是死代码） */
    compactDom: main.querySelectorAll(".flograph-compact, .flograph-compact-collapse, .flograph-compact-more").length,
    /* 卡内纵向滚动必须为 0：纵向图靠**页面**滚动看全图，卡里再套一层会吃掉滚轮 */
    gVertOver: gScroll ? gScroll.scrollHeight - gScroll.clientHeight : -1,
    gHorzOver: gScroll ? gScroll.scrollWidth - gScroll.clientWidth : -1,
    canvasW: cRect ? int(cRect.width) : 0,
    canvasH: cRect ? int(cRect.height) : 0,
    scrollW: gScroll ? gScroll.clientWidth : 0,
    scrollH: gScroll ? gScroll.clientHeight : 0,
    scrollVisible: (() => {
      if (!gScroll) return false;
      const r = gScroll.getBoundingClientRect();
      return getComputedStyle(gScroll).display !== "none" && r.width > 0 && r.height > 0;
    })(),
    ctrl: [...main.querySelectorAll(".flograph-ctrl button")].map((b) => {
      const r = b.getBoundingClientRect();
      return { w: int(r.width), h: int(r.height) };
    }),
    hmCells: main.querySelectorAll("#hm .hm-cell").length,
    hmSummary: !!main.querySelector("#hm-summary"),
    hmScrollOver: (() => { const e = main.querySelector(".hm-scroll"); return e ? e.scrollWidth - e.clientWidth : -1; })(),
    hmGridW: (() => { const e = main.querySelector("#hm"); return e ? int(e.getBoundingClientRect().width) : 0; })(),
    hmBoxW: (() => { const e = main.querySelector(".hm-scroll"); return e ? e.clientWidth : 0; })(),
    hmVisible: (() => {
      const e = main.querySelector("#hm .hm-cell");
      if (!e) return false;
      const r = e.getBoundingClientRect();
      return r.width > 0 && r.height > 0;
    })(),
  };
};

async function mobileFitsCase(c) {
  const viewport = c.viewport === "tablet" ? TABLET_VIEW : VIEWPORTS.mobile;
  const vpLabel = c.viewport === "tablet" ? "768" : "390";
  return withDriver(c.id, { lang: c.lang, theme: c.theme }, async (d, count) => {
    await d.page.setViewportSize(viewport);
    const f = await fixtures(d);
    const pages = [];
    for (const page of c.pages) {
      const errorsFrom = d.report.errors.length;
      const view = { page, lang: c.lang, theme: c.theme, viewport: c.viewport, attempted: true, ok: false };
      try {
        await gotoPage(d, page, f, c.lang);
        const facts = await d.page.evaluate(() => {
          const main = document.getElementById("page-main") || document.body;
          const scrollers = [];
          /* 图内横向滚动是**设计**（用户裁决：手机上也要横向完整图，和电脑一样）。
           * 但"能横滚"必须同时"看得出能横滚"：容器带 can-left/can-right，
           * 且「← 可横向拖动 →」提示可见。没有提示的横滚仍然算违规。 */
          const graphScrollers = [];
          for (const el of main.querySelectorAll("*")) {
            const cs = getComputedStyle(el);
            if (cs.overflowX !== "auto" && cs.overflowX !== "scroll") continue;
            if (el.scrollWidth - el.clientWidth <= 2) continue;
            const cls = String(el.className || "").trim().split(/\s+/).slice(0, 2).join(".");
            const name = el.tagName.toLowerCase() + (el.id ? "#" + el.id : "") + (cls ? "." + cls : "");
            if (el.classList.contains("flograph-scroll")) {
              const hint = main.querySelector(".flograph-pan-hint");
              const hintVisible = !!hint && getComputedStyle(hint).display !== "none" && parseFloat(getComputedStyle(hint).opacity) > 0.05;
              graphScrollers.push({ name: name, affordance: el.classList.contains("can-left") || el.classList.contains("can-right"), hintVisible: hintVisible });
              continue;
            }
            scrollers.push(name);
          }
          const codeOver = Array.from(main.querySelectorAll(".code-body"))
            .filter((el) => el.getBoundingClientRect().width > 0)
            .map((el) => el.scrollWidth - el.clientWidth)
            .filter((n) => n > 1);
          // 行尾操作按钮：跳过「你自己」这种没有按钮的行（admin 的 demo 行）
          const lastBtn = main.querySelector("tbody tr td:last-child button");
          const lastRect = lastBtn ? lastBtn.getBoundingClientRect() : null;
          return {
            docW: document.documentElement.scrollWidth,
            innerW: innerWidth,
            scrollers,
            graphScrollers,
            codeOver,
            rowActionRight: lastRect ? Math.round(lastRect.right) : null,
            rowActionW: lastRect ? Math.round(lastRect.width) : null,
          };
        });
        const graph = await d.page.evaluate(GRAPH_FACTS);
        /* 宽档对照：同一页在 1440 下渲染的节点/连线数。手机档必须与它**逐项相等**。
         * 注意单靠这条不够（#384 的紧凑视图把节点留在 DOM、只藏滚动容器，也能全绿），
         * 所以下面还配了三条正向锚点：每张卡有真实盒子、全落在画布内、滚动容器可见。
         * 三条合起来才等于「手机档画的是一张看得见的完整图」。 */
        let wide = null;
        if (graph.hasGraph) {
          await d.page.setViewportSize(VIEWPORTS.desktop);
          await d.page.waitForTimeout(450);
          wide = await d.page.evaluate(GRAPH_FACTS);
          await d.page.setViewportSize(viewport);
          await d.page.waitForTimeout(350);
        }
        const label = page + "\u00b7" + vpLabel;
        assert.ok(facts.docW <= facts.innerW + 1, label + ": document horizontal overflow " + facts.docW + ">" + facts.innerW);
        assert.deepEqual(facts.scrollers, [], label + ": \u9ed8\u8ba4\u6001\u4e3b\u5185\u5bb9\u4e0d\u8be5\u6709\u4efb\u4f55\u6a2a\u5411\u6eda\u52a8\u5bb9\u5668: " + JSON.stringify(facts.scrollers));
        assert.deepEqual(facts.codeOver, [], label + ": \u4ee3\u7801\u5757\u4e0d\u5e94\u628a\u5185\u5bb9\u85cf\u5230\u53f3\u8fb9\u754c\u5916: " + JSON.stringify(facts.codeOver));
        if (page === "keys" || page === "admin") {
          assert.ok(facts.rowActionRight !== null && facts.rowActionW > 0, label + ": \u884c\u5185\u64cd\u4f5c\u6309\u94ae\u5fc5\u987b\u5b58\u5728\u4e14\u53ef\u89c1");
          assert.ok(facts.rowActionRight <= facts.innerW, label + ": \u64cd\u4f5c\u5217\u4e0d\u8be5\u9700\u8981\u6a2a\u6eda\u624d\u80fd\u770b\u5230\uff08right=" + facts.rowActionRight + " > " + facts.innerW + "\uff09");
        }
        // trace 一定有图；index 的「最新链路」在没有任何执行时可以是空的
        // （source.html 已删除 → 这里不再有第二个图页可断言）
        if (page === "trace") assert.ok(graph.hasGraph, label + ": \u94fe\u8def\u56fe\u5fc5\u987b\u6e32\u67d3\u51fa\u6765");
        if (graph.hasGraph) {
          assert.equal(graph.compactDom, 0, label + ": #369 \u5df2\u5220\u6389\u7d27\u51d1\u89c6\u56fe\uff0cDOM \u91cc\u4e0d\u5f97\u6b8b\u7559 .flograph-compact*");
          /* 用户第二裁决：手机上也要**横向**（和桌面同一种排布），
           * 只把卡片/图标/线宽缩小 —— 不再要求纵向。 */
          assert.equal(graph.isVertical, false, label + ": " + vpLabel + " 下流向必须是横向（和 1440 同一套排布）");
          /* 图内横滚必须带可见提示（can-left/can-right + 「← 可横向拖动 →」）。 */
          for (const gs of facts.graphScrollers) {
            assert.ok(gs.affordance, label + ": 图内横滚容器必须带 can-left/can-right 提示（" + gs.name + "）");
            assert.ok(gs.hintVisible, label + ": 图内横滚时必须显示「← 可横向拖动 →」（" + gs.name + "）");
          }
          assert.ok(graph.nodes >= 4, label + ": \u5b8c\u6574\u94fe\u8def\u5fc5\u987b\u753b\u51fa\u8282\u70b9\uff0cgot " + graph.nodes);
          /* \u4e0b\u9762\u4e09\u6761\u662f\u300c\u56fe\u771f\u7684\u663e\u793a\u51fa\u6765\u4e86\u300d\u7684\u6b63\u5411\u951a\u70b9\uff1a\u53ea\u6570 DOM \u91cc\u7684\u8282\u70b9\u6570\u662f\u91cf\u4e0d\u51fa
           * \u7d27\u51d1\u89c6\u56fe\u7684\uff08\u5b83\u628a\u8282\u70b9\u7559\u5728 DOM\u3001\u53ea\u85cf\u6389\u6eda\u52a8\u5bb9\u5668\uff09\u3002 */
          assert.equal(graph.visibleNodes, graph.nodes, label + ": \u6bcf\u4e00\u5f20\u5361\u90fd\u5fc5\u987b\u6709\u771f\u5b9e\u76d2\u5b50\uff08display \u4e0d\u5f97\u4e3a none\uff09\uff0cgot " + graph.visibleNodes + "/" + graph.nodes);
          assert.equal(graph.nodesInsideCanvas, graph.nodes, label + ": \u5361\u7247\u5fc5\u987b\u5168\u90e8\u843d\u5728\u753b\u5e03\u5185\uff08\u753b\u5e03 " + graph.canvasW + "x" + graph.canvasH + "\uff09\uff0cgot " + graph.nodesInsideCanvas + "/" + graph.nodes);
          assert.ok(graph.scrollVisible && graph.scrollW > 0 && graph.scrollH > 0, label + ": \u56fe\u7684\u6eda\u52a8\u5bb9\u5668\u5fc5\u987b\u53ef\u89c1\u4e14\u6709\u771f\u5b9e\u5c3a\u5bf8\uff08" + graph.scrollW + "x" + graph.scrollH + "\uff09");
          if (graph.isVertical) { /* 纵向已退役：保留分支不进入，删掉会牵动上一轮注释 */
            /* #369 \u88c1\u51b3\u7b2c 5 \u6761\uff1a\u7a84\u6863\u753b\u5e03\u9ad8\u5ea6 = \u5185\u5bb9\u9ad8\u5ea6\uff0c\u6574\u56fe\u8ddf\u9875\u9762\u6eda\u3002
             * \u753b\u5e03\u9ad8\u88ab\u622a\u77ed\u5c31\u4f1a\u91cd\u65b0\u51fa\u73b0\u5361\u5185\u7eb5\u5411\u6eda\u52a8\uff08\u4e0a\u9762 gVertOver \u5df2\u9489\uff09\u3002 */
            assert.ok(Math.abs(graph.canvasH - graph.scrollH) <= 1, label + ": \u7eb5\u5411\u6863\u753b\u5e03\u9ad8\u5fc5\u987b\u7b49\u4e8e\u53ef\u89c6\u9ad8\uff08canvas " + graph.canvasH + " vs \u53ef\u89c6 " + graph.scrollH + "\uff09");
          }
          assert.ok(graph.edges >= graph.nodes - 1, label + ": \u8fde\u7ebf\u6570\u5fc5\u987b \u2265 \u8282\u70b9\u6570-1\uff08got " + graph.edges + " / " + graph.nodes + "\uff09");
          assert.ok(wide, label + ": \u5bbd\u6863\u5bf9\u7167\u91c7\u96c6\u5931\u8d25");
          assert.equal(graph.nodes, wide.nodes, label + ": \u624b\u673a\u6863\u8282\u70b9\u6570\u5fc5\u987b\u4e0e 1440 \u4e00\u81f4\uff08" + graph.nodes + " vs " + wide.nodes + "\uff09");
          assert.equal(graph.edges, wide.edges, label + ": \u624b\u673a\u6863\u8fde\u7ebf\u6570\u5fc5\u987b\u4e0e 1440 \u4e00\u81f4\uff08" + graph.edges + " vs " + wide.edges + "\uff09");
          assert.equal(wide.isVertical, false, label + ": 1440 \u6863\u5fc5\u987b\u4ecd\u662f\u6a2a\u5411\u6d41\u5411");
          assert.ok(graph.gVertOver <= 1, label + ": \u5361\u5185\u4e0d\u5f97\u6709\u7eb5\u5411\u5d4c\u5957\u6eda\u52a8\uff08scrollHeight-clientHeight=" + graph.gVertOver + "\uff09");
          /* 用户第二裁决：「手机上应该和电脑上一样，横向的」—— 完整图**允许**
           * 图内横滚（桌面窄窗口也是这样），前提是上面已经断言过的可见提示。
           * 这条原来写的是「不许横滚」，会把用户要的横向图判死。 */
          assert.ok(graph.gHorzOver >= 0, label + ": 图的可滚动宽度必须可测（got " + graph.gHorzOver + "）");
          assert.ok(graph.ctrl.length > 0, label + ": \u56fe\u63a7\u4ef6\u5fc5\u987b\u5b58\u5728");
          for (const b of graph.ctrl) {
            assert.ok(b.w > 0 && b.h > 0, label + ": \u56fe\u63a7\u4ef6\u5fc5\u987b\u6709\u771f\u5b9e\u5c3a\u5bf8\uff0cgot " + b.w + "\u00d7" + b.h);
            /* #382 \u7684 44\u00d744 \u662f**\u624b\u673a\u6863**\uff08\u2264639\uff09\u7684\u547d\u533a\uff1b768 \u5e73\u677f\u4ecd\u662f\u684c\u9762\u5c3a\u5bf8\uff0c\u5728\u90a3\u91cc\u65ad\u8a00 44 \u7b49\u4e8e\u628a\u53e6\u4e00\u4e2a issue \u7684\u8303\u56f4\u5077\u5077\u6269\u5927\u3002 */
            if (c.viewport === "mobile") {
              assert.ok(b.w >= 44 && b.h >= 44, label + ": #382 \u89e6\u63a7\u70ed\u533a\u5fc5\u987b \u2265 44\u00d744\uff0cgot " + b.w + "\u00d7" + b.h);
            }
          }
        }
        if (page === "index") {
          assert.equal(graph.hmSummary, false, label + ": #369 \u5df2\u5220\u6389\u70ed\u529b\u56fe\u6458\u8981\u6309\u94ae\uff08#hm-summary\uff09");
          assert.equal(graph.hmCells, 371, label + ": \u70ed\u529b\u56fe\u5fc5\u987b\u662f\u5b8c\u6574 53\u00d77=371 \u683c\uff0cgot " + graph.hmCells);
          assert.equal(graph.hmVisible, true, label + ": \u70ed\u529b\u56fe\u683c\u5b50\u5fc5\u987b\u771f\u7684\u663e\u793a\u51fa\u6765\uff08\u4e0d\u662f\u85cf\u5728 display:none \u91cc\u6570\u6570\uff09");
          assert.ok(graph.hmScrollOver <= 2, label + ": \u5b8c\u6574 53 \u5468\u5fc5\u987b\u4e0d\u6a2a\u6eda\u5c31\u80fd\u770b\u5168\uff08overflow=" + graph.hmScrollOver + "\uff09");
          assert.ok(graph.hmGridW <= graph.hmBoxW + 1, label + ": \u70ed\u529b\u56fe\u7f51\u683c\u4e0d\u5f97\u6ea2\u51fa\u5361\u7247\uff08" + graph.hmGridW + " > " + graph.hmBoxW + "\uff09");
        }
        assert.deepEqual(d.report.errors.slice(errorsFrom), [], label + ": pageerror/console/network \u5931\u8d25");
        view.ok = true;
        count.inc();
        pages.push(view);
      } catch (error) {
        view.error = String(error.message || error).slice(0, 500);
        pages.push(view);
      }
    }
    await d.finish();
    const failed = pages.filter((p) => !p.ok);
    return {
      ok: failed.length === 0,
      checks: count.n,
      error: failed.length ? failed.map((p) => p.page + ": " + p.error).join(" | ").slice(0, 900) : null,
      report: { errors: [], views: pages, pages },
    };
  });
}

// ---------- #384 rev-400 回滚守卫：宽档没有紧凑视图的残留 ----------
// 三个宽度：1440（记录视图）、1024（平板档）、820（内容档**外侧**一格 —— JS 的
// matchMedia 与 ui.css 的 819.98 必须同时切，差 1px 就会漏出裸按钮）。每个宽度都量
// 真实几何，任一条不成立即红：
//   ① 紧凑块与「收起紧凑视图」都不可见（宽档退回 UA 按钮 = 24px 的裸 <button>）；
//   ② 完整图在（宽档不该被藏），且 .flograph-scroll 没有纵向嵌套滚动
//      —— 24px 的纵向溢出会把滚轮事件吃掉，f3 clean() 的 mouse.wheel 断言超时；
//   ③ 页面级不横滚。
const DESKTOP_WIDTHS = [1440, 1024, 820];
async function desktopGraphCleanCase(c) {
  return withDriver(c.id, { lang: c.lang, theme: c.theme }, async (d, count) => {
    await d.page.setViewportSize(VIEWPORTS.desktop);
    const f = await fixtures(d);
    const pages = [];
    for (const page of c.pages) {
      const errorsFrom = d.report.errors.length;
      const view = { page, lang: c.lang, theme: c.theme, viewport: c.viewport, attempted: true, ok: false };
      try {
        await gotoPage(d, page, f, c.lang);
        const widths = [];
        for (const width of DESKTOP_WIDTHS) {
          if (width !== VIEWPORTS.desktop.width) await d.page.setViewportSize({ width, height: 900 });
          // flograph 的 resize 走 rAF + relayout（重新算 geo），量之前在两帧后
          await d.page.waitForTimeout(400);
          widths.push(await d.page.evaluate((width) => {
            const main = document.getElementById("page-main") || document.body;
            const visible = (el) => {
              if (!el) return false;
              const r = el.getBoundingClientRect();
              const cs = getComputedStyle(el);
              return cs.display !== "none" && cs.visibility !== "hidden" && r.width > 0 && r.height > 0;
            };
            const scroll = main.querySelector(".flograph-scroll");
            const graph = main.querySelector(".flograph--silk");
            return {
              width,
              docW: document.documentElement.scrollWidth,
              innerW: innerWidth,
              // #369：紧凑视图的 DOM 已经从 flograph.js 里删掉，任何宽度都不该再出现
              compactDom: main.querySelectorAll(".flograph-compact, .flograph-compact-collapse, .flograph-compact-more").length,
              isVertical: graph ? graph.classList.contains("is-vertical") : false,
              nodes: graph ? graph.querySelectorAll("[data-node-id]").length : 0,
              edges: graph ? graph.querySelectorAll("path.sl-core").length : 0,
              graphScrollVisible: visible(scroll),
              graphVertOverflow: scroll ? scroll.scrollHeight - scroll.clientHeight : 0,
            };
          }, width));
        }
        await d.page.setViewportSize(VIEWPORTS.desktop);
        for (const facts of widths) {
          const label = page + "\u00b7" + facts.width;
          assert.ok(facts.docW <= facts.innerW + 1, label + ": document horizontal overflow " + facts.docW + ">" + facts.innerW);
          assert.equal(facts.compactDom, 0, label + ": #369 \u5df2\u5220\u6389\u7d27\u51d1\u89c6\u56fe\uff0c\u4efb\u4f55\u5bbd\u5ea6\u90fd\u4e0d\u5f97\u6b8b\u7559 .flograph-compact*");
          assert.equal(facts.isVertical, false, label + ": \u5bbd\u6863\uff08\u2265820\uff09\u5fc5\u987b\u4ecd\u662f\u6a2a\u5411\u6d41\u5411\uff08JS \u65ad\u70b9\u4e0e ui.css \u7684 819.98 \u5fc5\u987b\u540c\u65f6\u5207\uff09");
          assert.ok(facts.nodes >= 4, label + ": \u5bbd\u6863\u5fc5\u987b\u753b\u51fa\u5b8c\u6574\u56fe\uff0cgot " + facts.nodes + " \u8282\u70b9");
          assert.ok(facts.edges >= facts.nodes - 1, label + ": \u5bbd\u6863\u8fde\u7ebf\u6570\u5fc5\u987b \u2265 \u8282\u70b9\u6570-1\uff08got " + facts.edges + " / " + facts.nodes + "\uff09");
          assert.equal(facts.graphScrollVisible, true, label + ": \u5bbd\u6863\u5fc5\u987b\u663e\u793a\u5b8c\u6574\u56fe");
          assert.ok(
            facts.graphVertOverflow <= 1,
            label + ": .flograph-scroll \u4e0d\u8be5\u6709\u7eb5\u5411\u5d4c\u5957\u6eda\u52a8\uff08scrollHeight-clientHeight=" + facts.graphVertOverflow + "\uff0c\u5403\u6389 wheel \u4e8b\u4ef6\uff09",
          );
        }
        assert.deepEqual(d.report.errors.slice(errorsFrom), [], page + ": pageerror/console/network \u5931\u8d25");
        view.ok = true;
        view.widths = widths.map((x) => x.width);
        count.inc();
        pages.push(view);
      } catch (error) {
        view.error = String(error.message || error).slice(0, 500);
        pages.push(view);
      }
    }
    await d.finish();
    const failed = pages.filter((p) => !p.ok);
    return {
      ok: failed.length === 0,
      checks: count.n,
      error: failed.length ? failed.map((p) => p.page + ": " + p.error).join(" | ").slice(0, 900) : null,
      report: { errors: [], views: pages, pages },
    };
  });
}

// ---------- retained shift anchors, upgraded to the v4 page facts ----------
async function shiftLangHint(c) {
  return withDriver(c.id, { lang: "en-US", theme: "light" }, async (d, count) => {
    if (process.env.E1B_PASSIVE_UI === "1") await d.context.addInitScript(passiveUiProbe);
    await d.context.addInitScript(shiftProbe);
    await d.page.goto(viewUrl(d, "index", {}, "zh-CN"), { waitUntil: "load" });
    await d.page.waitForFunction(() => !!document.getElementById("sidebar"), null, { timeout: 9000 }).catch(() => {});
    await d.page.waitForTimeout(1500);
    const probe = await readProbe(d.page);
    if (process.env.E1B_PASSIVE_UI === "1") {
      d.report.passive = await d.page.evaluate(() => { window.__e1bPassive.stop=true;return window.__e1bPassive; });
      d.report.originalShift = probe;
      console.log("E1B_PASSIVE " + JSON.stringify({frames:d.report.passive.frames.length,events:d.report.passive.events.length,http:d.report.passive.http,richReport:"report.json passive + originalShift (no frame removed)"}));
    }
    const banner = await d.page.evaluate(() => {
      const b = document.querySelector(".lang-hint");
      if (!b) return null;
      const r = b.getBoundingClientRect();
      return { h: Math.round(r.height * 100) / 100, open: b.classList.contains("lang-hint--open") };
    });
    assert.ok(banner && banner.h > 0 && banner.open === true, "en-US visit of the Chinese page shows the in-flow language hint: " + JSON.stringify(banner));
    const nav = nonNull(probe.nav), shell = nonNull(probe.shell);
    assert.ok(nav.length > 0 && uniq(nav).length === 1, ".app-nav y is single-valued from the first frame: " + seq(nav));
    assert.ok(shell.length > 0 && uniq(shell).length === 1, "#app-shell y is single-valued from the first frame: " + seq(shell));
    assert.ok(Math.abs(uniq(shell)[0] - banner.h) <= 1, "shell offset equals the in-flow banner height (" + uniq(shell)[0] + " vs " + banner.h + ")");
    assert.ok(probe.frames >= 60, "sampling window covers first frame +1.5s: " + probe.frames + " frames");
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "index", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, frames: probe.frames }]);
  });
}
async function shiftScopeSlot(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    await d.context.addInitScript(shiftProbe);
    await d.page.goto(viewUrl(d, "index", {}, "zh-CN"), { waitUntil: "load" });
    await d.page.waitForFunction(() => { const sw = document.getElementById("scope-switcher"); return !!sw && !sw.classList.contains("hidden"); }, null, { timeout: 9000 }).catch(() => {});
    await d.page.waitForTimeout(900);
    const probe = await readProbe(d.page);
    const slot = await d.page.evaluate(() => {
      const el = document.getElementById("scope-slot"), sw = document.getElementById("scope-switcher");
      return { h: el ? Math.round(el.getBoundingClientRect().height * 100) / 100 : null, visible: sw ? !sw.classList.contains("hidden") : null, trigger: !!document.querySelector("#scope-switcher .scope-trigger, #scope-switcher button"), skel: !!document.querySelector(".scope-skel") };
    });
    assert.ok(slot.visible === true && slot.trigger === true && slot.skel === false, "namespace switcher replaced its skeleton with real data: " + JSON.stringify(slot));
    assert.ok(slot.h !== null && slot.h > 0, "#scope-slot reserves layout height: " + slot.h);
    assert.equal(uniq(nonNull(probe.slotH)).length, 1, "#scope-slot height constant from the first frame: " + seq(nonNull(probe.slotH)));
    assert.equal(uniq(nonNull(probe.slotH))[0], slot.h, "sampled slot height equals the measured slot height");
    const states = probe.scopeStates;
    const inserted = states.find(m => m.stage === "insert"), revealed = states.find(m => m.stage === "reveal");
    assert.ok(states.length >= 2 && inserted && inserted.hidden === true, "namespace switcher enters the DOM hidden, before its data arrives: " + JSON.stringify(states));
    assert.ok(revealed && revealed.hidden === false, "namespace switcher is uncovered once its data arrived: " + JSON.stringify(states));
    assert.equal(uniq(states.filter(m => m.navY !== null).map(m => m.navY)).length, 1, "nav.y unchanged across namespace data arrival: " + JSON.stringify(states.slice(0, 4)));
    assert.equal(uniq(nonNull(probe.nav)).length, 1, "nav.y single-valued across all frames: " + seq(nonNull(probe.nav)));
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "index", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, slotWidth: slot.h }]);
  });
}
async function shiftCollapsed(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    await d.context.addInitScript(() => { try { localStorage.setItem("anotify-sidebar", "collapsed"); } catch { /* storage off */ } });
    await d.context.addInitScript(shiftProbe);
    await d.page.goto(viewUrl(d, "index", {}, "zh-CN"), { waitUntil: "load" });
    await d.page.waitForFunction(() => !!document.getElementById("sidebar"), null, { timeout: 9000 }).catch(() => {});
    await d.page.waitForTimeout(1500);
    const probe = await readProbe(d.page);
    const geo = await d.page.evaluate(() => ({
      sidebarW: Math.round(document.getElementById("sidebar").getBoundingClientRect().width * 100) / 100,
      collapsed: document.getElementById("app-shell").getAttribute("data-collapsed"),
      preW: getComputedStyle(document.documentElement).getPropertyValue("--pre-sidebar-w").trim(),
      stored: localStorage.getItem("anotify-sidebar"),
    }));
    assert.equal(geo.stored, "collapsed", "collapsed preference retained in storage");
    assert.equal(geo.collapsed, "true", "#app-shell reports a collapsed shell");
    assert.equal(geo.preW, "76px", "pre-layout sidebar width pinned before scripts");
    assert.equal(geo.sidebarW, 76, "collapsed sidebar is 76px wide");
    assert.equal(uniq(nonNull(probe.nav)).length, 1, "collapsed nav.y single-valued: " + seq(nonNull(probe.nav)));
    assert.equal(uniq(nonNull(probe.slotH)).length, 1, "collapsed slot height constant");
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "index", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, sidebarWidth: geo.sidebarW }]);
  });
}
async function shiftPrelayout(c, collapsed) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    const { attachGeometry, recordGeometry, assertPrelayoutGeometry } = await import("./parent-geometry-probe.mjs");
    await attachGeometry(d);
    if (collapsed) await d.context.addInitScript(() => { try { localStorage.setItem("anotify-sidebar", "collapsed"); } catch { /* storage off */ } });
    await d.context.addInitScript(shiftProbe);
    const f = await fixtures(d);
    let delayed = 0;
    // The shell script is fingerprinted in built sites; match both names so the
    // delay hook cannot silently stop applying (that would fake a green).
    await d.page.route(/\/partials(\.[0-9a-f]+)?\.js$/, async route => { delayed++; await new Promise(r => setTimeout(r, 1200)); await route.continue(); });
    await d.page.goto(viewUrl(d, "index", f, "zh-CN"), { waitUntil: "load" });
    await d.page.waitForFunction(() => !!document.getElementById("sidebar"), null, { timeout: 12000 }).catch(() => {});
    await d.page.waitForTimeout(900);
    const probe = await readProbe(d.page);
    const geo = await d.page.evaluate(() => ({
      sidebarW: Math.round(document.getElementById("sidebar").getBoundingClientRect().width),
      mainX: Math.round(document.getElementById("page-main").getBoundingClientRect().x),
      pageX: document.querySelector(".page") ? Math.round(document.querySelector(".page").getBoundingClientRect().x) : null,
    }));
    const pre = probe.pageMainX.map((x, i) => ({ x, shell: probe.shell[i], page: probe.pageX[i] })).filter(o => o.shell === null && o.x !== null);
    const geometry = await recordGeometry(d, "parent-prelayout", { collapsed, measured: geo, originalPreFrames: pre, originalProbe: probe });
    assert.equal(delayed, 1, "shell script delayed exactly once through a real route hook (fingerprinted name tolerated)");
    assert.ok(pre.length >= 10, "≥10 pre-mounted frames sampled: " + pre.length);
    const verifiedBoundary = assertPrelayoutGeometry(geometry);
    d.report.geometryBoundary = verifiedBoundary;
    assert.equal(uniq(pre.map(o => o.x)).length, 1, "pre-mount #page-main x is single-valued: " + JSON.stringify(uniq(pre.map(o => o.x))));
    if (geo.pageX !== null) assert.equal(uniq(nonNull(probe.pageX)).length, 1, ".page x constant across shell mount: " + seq(nonNull(probe.pageX)));
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "index", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, preFrames: pre.length, mainX: geo.mainX }]);
  });
}

// ---------- real in-page interactions ----------
const SIDEBAR_HEIGHTS = [700, 720, 760, 780, 800, 860, 900];
const SIDEBAR_COLLAPSED = [{ width: 1440, height: 900 }, { width: 1280, height: 700 }];
async function sidebarNavFit(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    const audit = () => d.page.evaluate(() => {
      const round = n => Math.round(n * 100) / 100;
      const rect = el => { const r = el.getBoundingClientRect(); return { left: round(r.left), top: round(r.top), right: round(r.right), bottom: round(r.bottom), w: round(r.width), h: round(r.height) }; };
      const scroller = document.querySelector(".app-nav-scroll");
      const foot = document.querySelector(".app-sidebar-foot");
      const admin = document.getElementById("admin-nav-section");
      if (!scroller || !foot || !admin) return { error: "sidebar structure missing " + JSON.stringify({ scroller: !!scroller, foot: !!foot, admin: !!admin }) };
      const nav = scroller.querySelector("nav.app-nav");
      const links = [...document.querySelectorAll("#sidebar a.side-link")].filter(a => a.getBoundingClientRect().height > 0);
      const overlap = [];
      for (let i = 0; i < links.length; i++) for (let j = i + 1; j < links.length; j++) {
        const a = rect(links[i]), b = rect(links[j]);
        const dx = Math.min(a.right, b.right) - Math.max(a.left, b.left);
        const dy = Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top);
        if (dx > 1 && dy > 1) overlap.push((links[i].dataset.label || "?") + " × " + (links[j].dataset.label || "?"));
      }
      const box = rect(scroller);
      const links_ = links.map(a => {
        a.scrollIntoView({ block: "nearest", inline: "nearest" });
        const r = a.getBoundingClientRect();
        const hit = document.elementFromPoint(Math.round(r.left + r.width / 2), Math.round(r.top + r.height / 2));
        return {
          label: a.dataset.label || "",
          box: rect(a),
          inside: r.top >= box.top - 1 && r.bottom <= box.bottom + 1 && r.left >= box.left - 1 && r.right <= box.right + 1,
          hitSelf: !!hit && (hit === a || a.contains(hit)),
          hit: hit ? (hit.id ? "#" + hit.id : String(hit.className || hit.tagName).slice(0, 60)) : "null",
        };
      });
      scroller.scrollTop = 0;
      return {
        viewport: { w: innerWidth, h: innerHeight },
        scroll: { clientHeight: scroller.clientHeight, scrollHeight: scroller.scrollHeight, overflowY: getComputedStyle(scroller).overflowY },
        adminHidden: admin.classList.contains("hidden"),
        adminInScroller: admin.parentElement === scroller,
        navInScroller: !!nav && nav.parentElement === scroller,
        footOutsideScroller: !scroller.contains(foot),
        footBelowScroller: rect(foot).top >= box.bottom - 0.5,
        footTop: rect(foot).top,
        boxBottom: box.bottom,
        links: links_,
        overlap,
      };
    });
    const assertFit = (state, label, opts) => {
      assert.ok(!state.error, label + ": " + state.error);
      assert.equal(state.scroll.overflowY, "auto", label + ": .app-nav-scroll owns vertical scrolling");
      assert.equal(state.navInScroller, true, label + ": nav lives inside .app-nav-scroll");
      assert.equal(state.adminInScroller, true, label + ": the admin group shares the nav scroll container");
      assert.equal(state.footOutsideScroller, true, label + ": the footer never joins the scrolling area");
      assert.ok(state.footBelowScroller, label + ": footer stays below the scroll container (" + state.footTop + " vs " + state.boxBottom + ")");
      assert.ok(state.links.length >= opts.minLinks, label + ": every nav link rendered (" + state.links.length + " < " + opts.minLinks + ")");
      assert.deepEqual(state.overlap, [], label + ": no two sidebar links overlap");
      assert.deepEqual(state.links.filter(l => !l.inside || !l.hitSelf), [], label + ": every link is fully visible after scrolling it in and its centre hits itself");
      if (opts.scrolls) assert.ok(state.scroll.scrollHeight > state.scroll.clientHeight + 1, label + ": tall content really needs the scroller " + JSON.stringify(state.scroll));
      if (opts.fits) assert.ok(state.scroll.scrollHeight <= state.scroll.clientHeight + 1, label + ": content fits without scrolling " + JSON.stringify(state.scroll));
    };
    const settle = (width, height) =>
      d.page.waitForFunction(expect => window.innerWidth === expect.w && window.innerHeight === expect.h, { w: width, h: height }, { timeout: 5000 });
    const views = [];
    await d.goto("index");
    await d.page.waitForFunction(() => !!document.querySelector("#admin-nav-section a.side-link") && !document.getElementById("admin-nav-section").classList.contains("hidden"), null, { timeout: 9000 });
    const heights = [];
    for (const height of SIDEBAR_HEIGHTS) {
      await d.page.setViewportSize({ width: 1280, height });
      await settle(1280, height);
      const state = await audit();
      assertFit(state, "admin 1280×" + height, { minLinks: 12, scrolls: height <= 780, fits: height === 900 });
      heights.push({ height, links: state.links.length, clientHeight: state.scroll.clientHeight, scrollHeight: state.scroll.scrollHeight });
    }
    d.check("admin sidebar 1280×{700..900}: 12 links (incl. 管理后台) pairwise disjoint and each centre point hits itself");
    views.push({ page: "index", lang: c.lang, theme: "light", viewport: "desktop-1280-heights", attempted: true, ok: true, heights });
    await d.page.evaluate(() => sessionStorage.removeItem("f3-member"));
    await d.page.reload({ waitUntil: "domcontentloaded" });
    await d.page.waitForFunction(() => !!document.querySelector("#admin-nav-section a.side-link"), null, { timeout: 9000 });
    const drawers = [];
    for (const vp of [{ width: 390, height: 844 }, { width: 360, height: 640 }]) {
      await d.page.setViewportSize(vp);
      await settle(vp.width, vp.height);
      const opened = await d.page.evaluate(() => !document.getElementById("sidebar").classList.contains("-translate-x-full"));
      if (!opened) {
        await d.page.click("#menu-btn");
        await d.page.waitForFunction(() => !document.getElementById("sidebar").classList.contains("-translate-x-full"), null, { timeout: 5000 });
      }
      await d.page.waitForFunction(() => {
        const m = getComputedStyle(document.getElementById("sidebar")).transform;
        return m === "none" || m === "matrix(1, 0, 0, 1, 0, 0)";
      }, null, { timeout: 5000 });
      const state = await audit();
      assertFit(state, "drawer " + vp.width + "×" + vp.height, { minLinks: 12, scrolls: vp.height === 640 });
      drawers.push({ width: vp.width, height: vp.height, links: state.links.length });
    }
    d.check("mobile drawer 390×844 / 360×640: all 12 links scroll into view and receive their own centre point");
    views.push({ page: "index", lang: c.lang, theme: "light", viewport: "mobile-drawer", attempted: true, ok: true, drawers });
    if (d.mock) await d.page.evaluate(() => sessionStorage.setItem("f3-member", "1"));
    else {
      assert.ok(process.env.E2E_V4_MEMBER_SESSION, "member view requires a real member session under real authority");
      await d.context.addCookies([{ name: "anotify_session", value: process.env.E2E_V4_MEMBER_SESSION, url: d.base }]);
    }
    await d.page.reload({ waitUntil: "domcontentloaded" });
    await d.page.waitForFunction(() => {
      const admin = document.getElementById("admin-nav-section");
      const user = (document.getElementById("sidebar-username")?.textContent || "").trim();
      return !!admin && admin.classList.contains("hidden") && !admin.querySelector("a.side-link") && user.length > 0 && user !== "…";
    }, null, { timeout: 9000 });
    const memberHeights = [];
    for (const height of [700, 780]) {
      await d.page.setViewportSize({ width: 1280, height });
      await settle(1280, height);
      const state = await audit();
      assert.equal(state.adminHidden, true, "member 1280×" + height + ": the admin group stays hidden");
      assert.equal(state.links.length, 12, "member 1280×" + height + ": exactly the 12 primary links (incl. orphans), no admin entry");
      assertFit(state, "member 1280×" + height, { minLinks: 11, scrolls: height === 700 });
      memberHeights.push({ height, links: state.links.length });
    }
    d.check("member sidebar 1280×{700,780}: no admin group, no overlap, every link clickable");
    views.push({ page: "index", lang: c.lang, theme: "light", viewport: "desktop-1280-heights-member", attempted: true, ok: true, heights: memberHeights });
    if (d.mock) await d.page.evaluate(() => sessionStorage.removeItem("f3-member"));
    else await d.context.addCookies([{ name: "anotify_session", value: d.fixtures.adminSession, url: d.base }]);
    await d.context.addInitScript(() => { try { localStorage.setItem("anotify-sidebar", "collapsed"); } catch { /* storage off */ } });
    await d.page.setViewportSize({ width: 1440, height: 900 });
    await d.page.reload({ waitUntil: "domcontentloaded" });
    await d.page.waitForFunction(() => document.getElementById("app-shell").dataset.collapsed === "true" && Math.round(document.getElementById("sidebar").getBoundingClientRect().width) === 76 && !!document.querySelector("#admin-nav-section a.side-link"), null, { timeout: 9000 });
    const collapsed = [];
    for (const vp of SIDEBAR_COLLAPSED) {
      await d.page.setViewportSize(vp);
      await settle(vp.width, vp.height);
      const probe = await d.page.evaluate(() => {
        const links = [...document.querySelectorAll("#sidebar a.side-link")];
        const admin = document.querySelector("#admin-nav-section a.side-link");
        return {
          collapsed: document.getElementById("app-shell").dataset.collapsed,
          width: Math.round(document.getElementById("sidebar").getBoundingClientRect().width * 100) / 100,
          count: links.length,
          missing: links.filter(a => !(a.getAttribute("title") || "").trim()).map(a => a.dataset.label || a.getAttribute("href") || "?"),
          adminTitle: admin ? admin.getAttribute("title") || "" : null,
          visibleHints: links
            .map(a => a.querySelector(".side-link-hint"))
            .filter(h => h && (h.getBoundingClientRect().width > 0 || h.getBoundingClientRect().height > 0)).length,
        };
      });
      const label = "collapsed " + vp.width + "×" + vp.height;
      assert.equal(probe.collapsed, "true", label + ": the shell reports a collapsed sidebar");
      assert.equal(probe.width, 76, label + ": collapsed sidebar is 76px wide");
      assert.ok(probe.count >= 12, label + ": every nav link still rendered (" + probe.count + " < 12)");
      assert.deepEqual(probe.missing, [], label + ": every collapsed link falls back to its title");
      assert.equal(probe.adminTitle, "管理后台", label + ": the late-injected admin link gets a title too");
      assert.equal(probe.visibleHints, 0, label + ": the gloss leaves no visible trace in the icon rail");
      collapsed.push({ width: vp.width, height: vp.height, links: probe.count, adminTitle: probe.adminTitle });
    }
    d.check("collapsed 76px 1440×900 / 1280×700: all 12 links (incl. the late-injected admin link) keep a title fallback");
    views.push({ page: "index", lang: c.lang, theme: "light", viewport: "desktop-collapsed-titles", attempted: true, ok: true, collapsed });
    await d.finish(); count.inc();
    return ok(count.n, views);
  });
}

async function interactNamespaceSwitch(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    const { attachGeometry, geometrySnapshot, recordGeometry, assertNamespaceGeometry } = await import("./parent-geometry-probe.mjs");
    await attachGeometry(d);
    const f = await fixtures(d);
    await gotoPage(d, "index", f, "zh-CN");
    const beforeGeometry = await geometrySnapshot(d, "before-native-scope-click");
    const before = await d.page.evaluate(() => ({ scope: localStorage.getItem("anotify.scope") }));
    const trigger = d.page.locator("#scope-switcher .scope-trigger");
    assert.equal(await trigger.count(), 1, "one actual namespace trigger");
    await trigger.click();
    await d.page.waitForTimeout(300);
    const target = d.page.locator('#scope-switcher button[role="menuitemradio"][data-ns-id="prod"]');
    assert.equal(await target.count(), 1, "one canonical prod namespace button, not a guessed/first option");
    await d.archive();
    await target.click();
    await d.page.waitForFunction(() => location.search.includes("namespace=prod") || (localStorage.getItem("anotify.scope") || "").includes("prod"), null, { timeout: 9000 });
    const after = await d.page.evaluate(() => ({ scope: localStorage.getItem("anotify.scope"), url: location.href, slot: document.getElementById("scope-slot")?.getBoundingClientRect().height }));
    const atOriginalAfter = await geometrySnapshot(d, "original-after-measurement");
    assert.equal(JSON.parse(after.scope).namespace, "prod", "native click updates namespace storage");
    assert.equal(new URL(after.url).searchParams.get("namespace"), "prod", "native click updates URL namespace");
    await d.page.waitForFunction(() => window.__f3Calls.some(c => c.method === "GET" && (/\/v1\/namespaces\/prod\//.test(c.url) || /[?&]namespace=prod(?:&|$)/.test(c.url))), null, { timeout: 7000 });
    const afterRequests = await geometrySnapshot(d, "after-original-prod-request-wait");
    const geometry = await recordGeometry(d, "parent-namespace-switch", { before, after, beforeGeometry, atOriginalAfter, afterRequests });
    assert.ok((await d.calls()).some(c => c.method === "GET" && (/\/v1\/namespaces\/prod\//.test(c.url) || /[?&]namespace=prod(?:&|$)/.test(c.url))), "next real controller request uses prod context");
    assert.notEqual(after.scope, before.scope, "scope storage changed by the real click, not by a fixture");
    const verifiedMount = assertNamespaceGeometry(geometry);
    d.report.geometryBoundary = verifiedMount;
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "index", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, scopeAfter: after.scope }]);
  });
}
async function interactDialogs(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    const f = await fixtures(d);
    // Discover the destructive control in a real data row (locale-independent label match).
    let buttons, target = -1, host = null;
    // Keys are retained auth identities; revoke is NOT a namespaced resource delete.
    for (const page of ["capabilities", "sources", "playbooks"]) {
      await gotoPage(d, page, f, "zh-CN");
      /* #376：源列表的「删除源」收进了行内 ⋯ 菜单 —— 菜单未开时不可见即不可点。
         先逐行打开菜单，再只用 `:visible` 找破坏性动作（发现语义不变：仍然只认
         用户真正点得到的控件，隐藏项不再被误当成可点目标）。 */
      if (page === "sources") {
        /* 只开第一行：菜单是浮层，开着的菜单会挡住下面那行的 ⋯，逐行开点不到。 */
        const more = d.page.locator("#src-list [data-name] .act-more").first();
        if (await more.count()) await more.click();
        await d.page.locator("#src-list [data-name] .menu:not(.hidden)").first().waitFor({ state: "visible" });
      }
      const candidates = d.page.locator("#page-main [data-cap] button:visible, #page-main [data-cap] a:visible, #page-main tbody tr button:visible, #page-main .rc-dev-row button:visible, #page-main [data-name] button:visible, #page-main [data-slug] button:visible");
      const total = await candidates.count();
      for (let i = 0; i < total; i++) {
        const text = ((await candidates.nth(i).innerText().catch(() => "")) || "").trim() + " " + ((await candidates.nth(i).getAttribute("aria-label").catch(() => "")) || "");
        if (/删除|Delete|削除|Eliminar|移除|Remove|Revoke|吊销/.test(text)) { buttons = candidates; target = i; host = page; break; }
      }
      if (target >= 0) break;
    }
    assert.ok(target >= 0, "a genuine resource DELETE action exists (capabilities/sources/playbooks); retained Keys coverage stays separate");
    /* #376：源列表的破坏性动作在行内 ⋯ 菜单里，条目点一次就收起 —— 每次点它之前
       先把菜单重新打开（这个助手只对 sources 生效）。 */
    const ensureRowMenu = async () => {
      if (host !== "sources") return;
      const open = d.page.locator("#src-list [data-name] .menu:not(.hidden)").first();
      if (await open.count()) return;
      await d.page.locator("#src-list [data-name] .act-more").first().click();
      await open.waitFor({ state: "visible" });
    };
    const rowSelector = host === "capabilities" ? "#page-main [data-cap]" : host === "keys" ? "#page-main tbody tr" : host === "playbooks" ? "#page-main [data-slug]" : "#page-main [data-name]";
    const rowsBefore = await d.page.locator(rowSelector).count();
    let credentialSource = false;
    if (host === "sources") {
      const sourceName = await d.page.locator(rowSelector).first().getAttribute("data-name");
      const sourceDoc = await d.req("/v1/namespaces/default/sources/" + encodeURIComponent(sourceName));
      const kind = sourceDoc && sourceDoc.spec ? sourceDoc.spec.kind : "";
      const cfg = sourceDoc && sourceDoc.spec && sourceDoc.spec.config ? sourceDoc.spec.config : {};
      credentialSource = kind === "webhook" || (kind === "poll" && !!(cfg.secretRef || cfg.secretSet));
    }

    /* #378：原生 confirm 换成了共享弹层 #anotify-dialog（partials.js）。
       旧断言的事实全部保留，并且多钉两件事：
         · 弹层是**真实可点控件**（不是 window.confirm），危险动作用 danger 按钮；
         · 弹层 Esc 可关（C5），关掉同样是零写入。 */
    const dialogOk = d.page.locator("#anotify-dialog [data-dialog-ok]");
    const dialogCancel = d.page.locator("#anotify-dialog [data-dialog-cancel]");
    const dialogBody = d.page.locator("#anotify-dialog-body");
    const waitClosed = () => d.page.locator("#anotify-dialog").waitFor({ state: "hidden", timeout: 5000 });
    const openDialog = async () => {
      await ensureRowMenu();
      await buttons.nth(target).click();
      await dialogOk.waitFor({ state: "visible", timeout: 5000 });
      return { body: (await dialogBody.innerText()).trim(), title: (await d.page.locator("#anotify-dialog-title").innerText()).trim(), cls: (await dialogOk.getAttribute("class")) || "" };
    };

    // ① 取消：零写入、行保留（旧断言）
    const first = await openDialog();
    assert.ok(first.body.length > 0, "danger dialog opened with a real message: " + JSON.stringify(first.body));
    assert.ok(first.title.length > 0, "danger dialog has a visible title: " + JSON.stringify(first.title));
    assert.ok(first.cls.includes("btn-danger"), "destructive actions use the danger button, never a neutral one: " + first.cls);
    await dialogCancel.click();
    await waitClosed();
    assert.deepEqual(await writeWrites(d), [], "dismissed dialog performs zero write");
    const rowsAfterDismiss = await d.page.locator(rowSelector).count();
    assert.equal(rowsAfterDismiss, rowsBefore, "dismissed dialog keeps the row: " + rowsBefore + "→" + rowsAfterDismiss);

    // ② Esc：弹层可关（#378 C5），同样零写入（旧的「重开文案相同」也在这里钉住）
    const second = await openDialog();
    assert.equal(second.body, first.body, "second click repeats the exact same confirm message");
    await d.page.keyboard.press("Escape");
    await waitClosed();
    assert.deepEqual(await writeWrites(d), [], "Esc-dismissed dialog performs zero write");
    assert.equal(await d.page.locator(rowSelector).count(), rowsBefore, "Esc-dismissed dialog keeps the row");

    // ③ 确认：恰好一次真实 DELETE（旧断言）
    const accepted = await openDialog();
    assert.equal(accepted.body, first.body, "confirm message is stable across opens");
    await dialogOk.click();
    await waitClosed();
    /* #378：撤销条只有 5 秒窗口 —— 它比"行消失"更容易错过，所以先钉它（它同时是
       "删除真的成功"的证据：撤销条只在 DELETE + 列表重载都成功后才会弹）。 */
    // 15s 是「等它出现」的上界，不是断言：撤销条自己的 5s 存活窗口（#378）由产品决定，
    // 与这个等待无关。CI runner 上 DELETE + 列表重载更慢，原来 4500ms 贴着 5s 窗口会误红。
    const writes = await writeWrites(d);
    assert.equal(writes.length, 1, "accepted dialog issues exactly one real write: " + JSON.stringify(writes.map(x => x.method + " " + x.url)).slice(0, 200));
    assert.equal(writes[0].method, "DELETE", "resource deletion is not Key revocation");
    assert.match(writes[0].url, /\/v1\/namespaces\/default\/(capabilities|sources|playbooks)\//, "write targets the real resource identity: " + writes[0].url);
    assert.ok(new URL(writes[0].url, d.base).searchParams.get("resourceVersion"), "DELETE carries the actual CAS query");
    assert.ok([200, 202, 204].includes(writes[0].httpStatus), "write answered by the wire: " + writes[0].httpStatus);
    const rowsAfter = await d.page.locator(rowSelector).count();
    assert.equal(rowsAfter, rowsBefore - 1, "the deleted row left the live list " + rowsBefore + "→" + rowsAfter);
    await d.page.waitForFunction(() => !document.querySelector("[aria-busy=\"true\"]"), null, { timeout: 5000 });
    if (credentialSource) {
      assert.match(accepted.body, /凭据不可恢复/);
      assert.equal(await d.page.locator("#anotify-undo-host [data-undo-bar]").count(), 0, "凭据源删除后不承诺撤销");
      assert.deepEqual(await d.page.evaluate(() => Array.from(document.querySelectorAll("[data-error-bar]")).map(n => n.innerText.replace(/\s+/g, " ").trim())), [], "凭据源删除成功不应报错");
      await d.finish(); count.inc();
      return ok(count.n, [{ page: host, lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, dialog: first.body, write: writes[0].method + " " + writes[0].url, undo: "none" }]);
    }
    const undo = d.page.locator("#anotify-undo-host [data-undo-bar]").last();
    await undo.waitFor({ state: "visible", timeout: 15000 });
    const undoText = (await undo.innerText()).replace(/\s+/g, " ").trim();

    // ④ 删除后可撤销（#378）：撤销 = 用删除前的快照重建（不是延迟提交）
    assert.match(undoText, /已删除|Deleted|削除|Eliminad/i, "undo bar names the deleted object: " + undoText);
    assert.match(undoText, /5/, "undo bar states the 5s window: " + undoText);
    await undo.locator("[data-undo-action]").click();
    await d.page.waitForFunction(() => (window.__f3Calls || []).some(c => c.method === "POST" && /\/v1\/namespaces\/default\/(capabilities|sources|playbooks)$/.test(c.url) && c.httpStatus >= 200 && c.httpStatus < 300), null, { timeout: 6000 });
    /* 重建是 POST + 列表重载，等行数回到删除前（不睡固定时长）。 */
    await d.page.waitForFunction(([sel, n]) => document.querySelectorAll(sel).length === n, [rowSelector, rowsBefore], { timeout: 6000 });
    assert.equal(await d.page.locator(rowSelector).count(), rowsBefore, "undo restores the row " + rowsAfter + "→" + rowsBefore);
    assert.deepEqual(await d.page.evaluate(() => Array.from(document.querySelectorAll("[data-error-bar]")).map(n => n.innerText.replace(/\s+/g, " ").trim())), [], "undo did not have to fall back to an error bar");
    await d.finish(); count.inc();
    return ok(count.n, [{ page: host, lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, dialog: first.body, write: writes[0].method + " " + writes[0].url, undo: undoText }]);
  });
}

/* #378：403 的**页级**断言。
 *
 * 为什么这么写：真实服务端上唯一产生 403 的地方是 /v1/admin/*（非管理员会话，
 * internal/auth/admin.go），而**没有任何页面**会在载入时请求 admin 接口
 * （admin.html 自己先看 role，成员看到的是它自己的无权限页）。所以：
 *   ① 先用真实会话向真实服务端要一个真的 403（不是伪造响应）；
 *   ② 再在真实页面里用**页面的 api()**（真实错误对象 → 真实分级 → 真实渲染）
 *      把这次失败画成 loadErrorNode，塞进 #page-main；
 * ③④⑤ 断言的是浏览器里最终看到的那一屏。
 * 这个 case 钉的正是 #378 的原始 bug：403 和 500 曾经共用同一句「请求被拒绝 HTTP 403」。 */
async function interactError403(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "dark" }, async (d, count) => {
    await d.goto("index");
    if (d.mock) await greetMember(d);
    await d.archive();
    await gotoPage(d, "nodes", await fixtures(d), "zh-CN");
    /* ① 先拿一个 403。
     * 真实权威：服务端 admin 中间件真的拒绝（internal/auth/admin.go:43）。
     * mock 权威：MockApi 没有权限模型（ME 恒为 admin，全库没有 403），mock 预览下
     * 一个 403 都不存在；这里的 403 由本用例在**传输层**给出，响应体逐字复制真实
     * 服务端那条 403（{"error":"需要管理员权限"}）—— 断言的是"403 这一屏"，不是
     * "mock 支持权限"。 */
    /* ① 403 从哪来，按权威分三种（都不是假绿灯，如实记在 view.authority 里）：
     *   · real + member 会话 → 服务端真的拒绝（最有力，端到端）
     *   · real + admin 会话  → admin 本来就不该被拒；构造与真实路径**同形**的错误
     *   · mock 预览          → MockApi 没有权限模型（ME 恒为 admin），同上
     * 后两种情况注入的只是"错误对象"，渲染/分级/文案/DOM 全是生产链路。 */
    const errorsFrom = d.report.errors.length;
    const me = d.mock ? null : await d.req("/v1/auth/me");
    const realMember = !!me && me.role !== "admin";
    if (realMember) {
      const probe = await d.api("/v1/admin/users");
      assert.equal(probe.status, 403, "a member session really is refused the admin API: " + JSON.stringify(probe.body));
    }
    const authority = realMember ? "real-server" : "constructed-same-shape";
    // ② 页面级渲染：走真实 api() 的错误对象 + 真实 loadErrorNode
    const state = await d.page.evaluate(async realMember => {
      const main = document.getElementById("page-main");
      let box = null, status = 0, message = "";
      try {
        /* 非 member 会话（mock 预览 / admin）没有可触发的真 403，见上面的 authority 说明：
           这里构造的错误对象与真实路径产出**同形**（status + 服务端原文），
           之后走的是同一条 apiError → loadErrorNode 生产链路。 */
        if (!realMember) throw Object.assign(new Error("需要管理员权限"), { status: 403 });
        await window.Anotify.api("/v1/admin/users");
      }
      catch (e) { status = e.status; message = String(e.message || ""); box = window.Anotify.loadErrorNode(e); }
      if (!box) return { status, message, rendered: false };
      main.replaceChildren(box);
      return {
        status, message, rendered: true,
        text: (main.innerText || "").replace(/\s+/g, " ").trim(),
        title: (box.querySelector("p") || {}).textContent || "",
        actions: Array.from(box.querySelectorAll("[data-err-action]")).map(n => n.getAttribute("data-err-action")),
        raw: box.querySelectorAll("[data-raw-content]").length,
        scrollWidth: document.documentElement.scrollWidth, inner: innerWidth,
      };
    }, realMember);
    assert.equal(state.status, 403, "the rendered error really carries status 403");
    assert.equal(state.rendered, true, "a 403 renders a real error node");
    assert.match(state.title, /你没有权限执行这个操作/, "403 heading names the situation in plain language: " + state.title);
    assert.match(state.text, /命名空间所有者/, "403 tells the user who to ask: " + state.text);
    assert.match(state.text, /管理员/, "403 also names the instance admin: " + state.text);
    assert.doesNotMatch(state.text, /HTTP ?403|\b403\b/, "no bare HTTP code is shown for a 403: " + state.text);
    assert.doesNotMatch(state.text, /服务端出错|服务端错误|Server error/, "403 never claims a server error: " + state.text);
    assert.ok(state.actions.includes("copy"), "403 keeps copy-details (machine facts stay available): " + JSON.stringify(state.actions));
    assert.ok(state.actions.includes("back"), "403 is not a dead end: it still offers a way out: " + JSON.stringify(state.actions));
    assert.equal(state.actions.includes("retry"), false, "403 offers no pointless retry: " + JSON.stringify(state.actions));
    assert.ok(state.raw >= 1, "the server's own message is still shown as data: " + state.raw);
    assert.ok(state.scrollWidth <= state.inner + 2, "403 error state stays bounded: " + state.scrollWidth + "<=" + state.inner);
    assert.ok(d.report.errors.slice(errorsFrom).every(e => /403|Forbidden/.test(e)), "the only tolerated console entries are the 403s we asked for: " + JSON.stringify(d.report.errors.slice(errorsFrom).slice(0, 3)));
    await d.shot("error-403-page");
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "nodes", lang: "zh-CN", theme: "dark", viewport: "desktop", attempted: true, ok: true, forbidden: state.status, authority, actions: state.actions }]);
  });
}
async function interactErrorStates(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "dark" }, async (d, count) => {
    const f = await fixtures(d);
    const errorsFrom = d.report.errors.length;
    await d.page.goto(d.base + "/trace.html?namespace=default&traceUID=not-a-real-trace", { waitUntil: "domcontentloaded" });
    await d.page.waitForFunction(() => !!window.Anotify && !document.querySelector('[aria-busy="true"]'), null, { timeout: 9000 }).catch(() => {});
    await d.page.waitForFunction(() => { const m = document.getElementById("page-main"); return !!m && /失败|Failed|错误|Error|not found|不存在/.test(m.innerText || ""); }, null, { timeout: 9000 }).catch(() => {});
    const state = await d.page.evaluate(() => {
      const main = document.getElementById("page-main");
      return {
        text: (main?.innerText || "").replace(/\s+/g, " ").trim().slice(0, 200),
        retry: Array.from(main?.querySelectorAll("button") || []).map(b => (b.textContent || "").trim()).slice(0, 6),
        scrollWidth: document.documentElement.scrollWidth, inner: innerWidth,
        theme: document.documentElement.getAttribute("data-theme"),
        anchor: !!main?.querySelector("#trace-error") && !!main?.querySelector("#trace-error")?.textContent.trim(),
      };
    });
    assert.match(state.text, /失败|Failed|错误|Error|not found|不存在/, "unknown trace shows a genuine error state: " + state.text);
    assert.ok(state.retry.length > 0, "error state keeps a real retry affordance: " + JSON.stringify(state.retry));
    assert.ok(state.anchor, "real visible trace-error region has failure content, not a success-only trace-tasks anchor");
    assert.ok((await d.calls()).some(c => /\/traces\/not-a-real-trace$/.test(c.url) && c.httpStatus === 404), "unknown trace has an actual 404 response");
    assert.ok(state.scrollWidth <= state.inner + 2, "error state stays bounded: " + state.scrollWidth + "<=" + state.inner);
    assert.equal(state.theme, "dark", "error state honours the requested theme");
    const viewErrors = d.report.errors.slice(errorsFrom);
    assert.ok(viewErrors.every(e => /404/.test(e)), "the only tolerated console entries are the real 404s of the missing trace: " + JSON.stringify(viewErrors.slice(0, 3)));
    count.inc();
    await d.finish(); // positive missing-resource UI must remain independently clean
    const negative = await openDriver(c.id + "-expected-unimplemented", { lang: "zh-CN", theme: "light" });
    let guard;
    try {
      await negative.goto("index");
      const probe = await negative.response("/v1/namespaces/default/not-implemented-f3b2b");
      assert.equal(probe.status, d.mock ? 501 : 404, "unknown route is a real non-success response, never functional PASS");
      if (d.mock) {
        assert.ok(negative.report.errors.some(e => e.includes("mock 未实现")), "negative provider preserves the real 501 diagnostic");
        await assert.rejects(negative.finish(), /unimplemented501 must fail/, "the actual finish guard MUST reject expected unimplemented probe");
      } else await negative.finish();
      guard = { identity: { id: negative.id, runId: negative.report.runId, attemptId: negative.report.attemptId }, expectedGuardRejection: d.mock, functionalRoutePass: false, httpStatus: probe.status, errors: [...negative.report.errors], reportPath: negative.report.reportPath };
      count.inc();
    } finally { await negative.stop(); }
    guard.reportPath = negative.report.reportPath;
    return ok(count.n, [
      { page: "trace", lang: "zh-CN", theme: "dark", viewport: "desktop", attempted: true, ok: true, errorState: true },
      { page: "index", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, unknownProbe: true, guard },
    ]);
  });
}

async function retainedAuthShell(c) {
  return withDriver(c.id, { lang: "en", theme: "light" }, async (d, count) => {
    const f = await fixtures(d);
    const me = await d.req("/v1/auth/me");
    await gotoPage(d, "index", f, "en");
    const shell = await d.page.evaluate(() => ({
      sidebar: !!document.getElementById("sidebar"),
      user: (document.getElementById("sidebar-username")?.textContent || "").trim(),
      scope: !!document.querySelector("#scope-switcher:not(.hidden)"),
      navLinks: document.querySelectorAll("#sidebar a").length,
    }));
    assert.ok(shell.sidebar && shell.navLinks >= 5, "retained shell renders real navigation: " + JSON.stringify(shell));
    assert.ok(shell.user.includes(me.displayName), "identity comes from /auth/me: " + JSON.stringify({ user: shell.user, expect: me.displayName }));
    assert.equal(shell.scope, true, "namespace switcher retained on the authenticated shell");
    count.inc();
    for (const page of ["capabilities", "nodes", "playbooks", "security", "events"]) {
      const errorsFrom = d.report.errors.length;
      await gotoPage(d, page, f, "en");
      const state = await d.page.evaluate(sel => ({ anchor: !!document.querySelector(sel), text: (document.getElementById("page-main")?.innerText || "").replace(/\s+/g, " ").trim().slice(0, 80) }), ANCHORS[page]);
      assert.ok(state.anchor, "retained authenticated page " + page + " keeps its structural anchor");
      assert.ok(state.text.length >= 20, "retained authenticated page " + page + " renders controller content: " + state.text);
      assert.deepEqual(d.report.errors.slice(errorsFrom), [], page + ": no console/network failure");
      count.inc();
    }
    await d.finish();
    return ok(count.n, [{ page: "index+5", lang: "en", theme: "light", viewport: "desktop", attempted: true, ok: true }]);
  });
}
async function retainedGraph(c) {
  return withDriver(c.id, { lang: "en", theme: "dark" }, async (d, count) => {
    const f = await fixtures(d);
    await gotoPage(d, "trace", f, "en");
    await d.page.waitForTimeout(600);
    const graph = await d.page.evaluate(() => {
      const main = document.getElementById("page-main");
      return {
        svg: main ? main.querySelectorAll("svg").length : 0,
        nodes: main ? main.querySelectorAll("[data-node-key], g.node, .graph-node, [data-task]").length : 0,
        text: (main?.innerText || "").replace(/\s+/g, " ").trim().slice(0, 120),
        taskLinks: main ? main.querySelectorAll('a[href*="task.html"]').length : 0,
        canvas: main ? main.querySelectorAll("canvas, [data-graph]").length : 0,
      };
    });
    assert.ok(graph.svg > 0 || graph.nodes > 0 || graph.canvas > 0, "the trace page renders a real graph surface: " + JSON.stringify(graph));
    assert.ok(graph.text.length >= 20, "the trace page renders real task facts: " + graph.text);
    assert.ok(graph.taskLinks > 0, "the trace links to canonical Task.name identities: " + graph.taskLinks);
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "trace", lang: "en", theme: "dark", viewport: "desktop", attempted: true, ok: true, svg: graph.svg }]);
  });
}

const GUARDED = ["index", "keys", "security", "capabilities", "nodes"];
// 匿名视图的**真实就绪条件**（#338 flake：全量 3/3 假失败于 guest index/keys）。
// 旧写法 `waitForFunction(login 路径匹配 || login-panel 存在)` + `.catch(()=>{})` 有两处错：
//   ① 条件里有 `||`，URL 一变到 login.html 就立刻返回，而页面控制器还没把密码表单挂上来
//      —— 紧接着 evaluate 读到 {panel:false,fields:0}，断言假失败（报文恒 panel:false,fields:0）；
//   ② 未登录页会连发好几个 401，每个都执行一次 `location.href = login.html?next=...`，
//      前一次导航被中止时页面执行上下文会被销毁，waitForFunction 整条抛错；
//      `.catch(()=>{})` 把它吞掉后照样读到空 DOM —— 失败被吞，假绿/假红都不受控。
// 所以改成 Node 侧轮询「路径 + 密码表单字段数」两个事实都成立；超时抛**真实断言错误**
// （带最后一次观测到的状态），不 catch 后继续。轮询本身也天然容忍上下文销毁。
const GUEST_FORM_TIMEOUT = 15000; // 单 case 外层预算是 52s，这里留足余量
async function waitGuestPasswordForm(page, label) {
  const deadline = Date.now() + GUEST_FORM_TIMEOUT;
  let last = { path: "(unobserved)", panel: false, fields: 0, error: "" };
  while (Date.now() < deadline) {
    try {
      last = await page.evaluate(() => ({ path: location.pathname + location.search, panel: !!document.getElementById("login-panel"), fields: document.querySelectorAll("#login-panel input").length }));
      if (/login\.html/.test(last.path) && last.panel && last.fields >= 2) return last;
    } catch (error) { last = { ...last, error: String(error).split("\n")[0] }; }
    await new Promise(r => setTimeout(r, 100));
  }
  assert.fail("guest " + label + " never reached the real password form within " + GUEST_FORM_TIMEOUT + "ms: " + JSON.stringify(last));
}
async function guardsGuest(c, pages = GUARDED) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    await d.goto("index");
    const views = [];
    for (const page of pages) {
      const errorsFrom = d.report.errors.length;
      await greetGuest(d);
      await gotoGuarded(d.page, viewUrl(d, page, {}, "zh-CN", true));
      await waitGuestPasswordForm(d.page, page);
      const state = await d.page.evaluate(() => ({ path: location.pathname + location.search, panel: !!document.getElementById("login-panel"), fields: document.querySelectorAll("#login-panel input").length, sidebar: !!document.getElementById("sidebar") }));
      assert.match(state.path, /login\.html/, "guest " + page + " redirected to the password login, not a blank shell: " + state.path);
      assert.ok(state.panel && state.fields >= 2, "guest " + page + " lands on the real password form: " + JSON.stringify(state));
      assert.equal(state.sidebar, false, "guest " + page + " never renders the authenticated shell");
      assert.deepEqual(d.report.errors.slice(errorsFrom).filter(e => !/401/.test(e)), [], "guest " + page + " only reports the deliberate 401");
      views.push({ page, lang: "zh-CN", theme: "light", viewport: "desktop", guest: true, attempted: true, ok: true });
      count.inc();
    }
    await d.finish();
    return ok(count.n, views);
  });
}

// ---------- 4-view PNG evidence for every changed key page ----------
async function shotsCase(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    const f = await fixtures(d);
    const dir = path.join(process.env.E2E_RESULTS_DIR || path.join(process.env.TMPDIR || "/tmp", "f3ui-shots"), "shots");
    await mkdir(dir, { recursive: true });
    await d.context.addInitScript(() => { try { const t = sessionStorage.getItem("f3-theme"); if (t) localStorage.setItem("anotify-theme", t); } catch { /* storage off */ } });
    const views = [];
    for (const theme of THEMES) for (const viewport of Object.keys(VIEWPORTS)) {
      const errorsFrom = d.report.errors.length;
      await d.page.setViewportSize(VIEWPORTS[viewport]);
      const setTheme = t => { try { sessionStorage.setItem("f3-theme", t); } catch { /* storage off */ } };
      await d.page.evaluate(setTheme, theme);
      await d.page.evaluate(t => localStorage.setItem("anotify-theme", t), theme);
      const page = c.page;
      await gotoPage(d, page, f, "zh-CN", { guest: page === "login" });
      const applied = await d.page.evaluate(() => document.documentElement.getAttribute("data-theme"));
      assert.equal(applied, theme, "screenshot view applied the requested theme " + theme);
      const box = await d.page.evaluate(sel => { const el = document.querySelector(sel); return el ? Math.round(el.getBoundingClientRect().height) : -1; }, ANCHORS[page]);
      assert.ok(box > 0, "screenshot taken only with live content (" + page + " anchor " + ANCHORS[page] + " height " + box + ")");
      assert.deepEqual(d.report.errors.slice(errorsFrom), [], "screenshot view has no JS/console/network failure");
      const shot = await shoot(d, `${page}-${theme}-${viewport}`, dir);
      views.push({ page, lang: "zh-CN", theme, viewport, attempted: true, ok: true, png: shot });
      count.inc();
    }
    await d.finish();
    return ok(count.n, views);
  });
}

// ---------- UX19–23 retained behaviours ----------
async function ux19(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    await d.goto("index");
    const me = await d.req("/v1/auth/me");
    if (d.mock) { await greetMember(d); assert.equal((await d.req("/v1/auth/me")).role, "member", "explicit preview member fixture is a real member identity"); }
    else assert.equal(me.role, "member", "the real seeded operator is a member, never an admin hardcode");
    await d.archive();
    await d.page.goto(d.base + "/admin.html?namespace=default", { waitUntil: "domcontentloaded" });
    await d.page.waitForFunction(() => { const m = document.getElementById("page-main"); return !!m && /无权|Forbidden|not an admin|无权限/.test(m.innerText || ""); }, null, { timeout: 10000 }).catch(() => {});
    const state = await d.page.evaluate(() => {
      const main = document.getElementById("page-main");
      return { text: (main?.innerText || "").replace(/\s+/g, " ").trim().slice(0, 200), back: !!main?.querySelector('a[href="index.html"]'), kpi: !!document.getElementById("kpi-messages"), role: window.Anotify?.me?.role || null };
    });
    assert.match(state.text, /无权|Forbidden|not an admin|无权限/, "#19 member sees the explicit forbidden page: " + state.text);
    assert.equal(state.back, true, "#19 forbidden page links back to the overview");
    assert.equal(state.kpi, false, "#19 no broken KPI shell behind the denial");
    assert.ok(state.role === null || state.role === "member", "#19 page identity stays a member: " + state.role);
    const actualCalls = await d.calls(); // snapshot BEFORE archive clears live calls
    assert.deepEqual(actualCalls.filter(x => x.method !== "GET"), [], "#19 member attempt performs zero privileged write");
    assert.deepEqual(actualCalls.filter(x => /\/v1\/admin/.test(x.url)), [], "#19 no privileged admin API is called for a member");
    await d.archive();
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "admin", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, member: true }]);
  });
}
async function ux21(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    await d.archive();
    await d.page.goto(d.base + "/index.html?namespace=default&u=zheng", { waitUntil: "domcontentloaded" });
    // 每条 /auth/me 的原始事实：驱动在 fetch 发起时就占一行，`httpStatus` 早于 body 解析落盘，
    // 只有 `settled` 才同时代表两者（f3-driver 的 #483 注释）。旧判据只等 `httpStatus`，于是把
    // 半条记录的空身份读成「另一份身份」（#338 → #563 同一个 flake）。
    const factsOf = calls => calls.map((x, i) => ({
      call: (i + 1) + "/" + calls.length, url: x.url, hs: x.httpStatus, contentType: x.contentType,
      bodyBytes: x.bodyBytes, hasBody: x.result !== undefined, err: x.error, settled: x.settled === true,
      id: x.result?.id, username: x.result?.username, displayName: x.result?.displayName,
    }));
    const deadline = Date.now() + 9000;
    let meCalls = [];
    for (;;) {
      meCalls = (await d.calls()).filter(x => x.method === "GET" && /\/v1\/auth\/me$/.test(x.url));
      if (meCalls.length >= 1 && meCalls.every(x => x.settled === true)) break;
      if (Date.now() > deadline) break;
      await new Promise(r => setTimeout(r, 50));
    }
    const facts = factsOf(meCalls);
    assert.ok(meCalls.length >= 1, "#21 the identity is backed by GET /auth/me: " + meCalls.length + " call(s)");
    assert.deepEqual(facts.filter(f => !f.settled), [], "#21 every recorded /auth/me call settled (httpStatus + parsed body; a half record is not a response): " + JSON.stringify(facts));
    assert.deepEqual(facts.filter(f => !f.id || !f.username), [], "#21 every /auth/me call carries the full identity (id + username): " + JSON.stringify(facts));
    const diverging = facts.filter(f => f.id + "|" + f.username !== facts[0].id + "|" + facts[0].username);
    assert.deepEqual(diverging, [], "#21 all " + facts.length + " recorded /auth/me responses agree on one identity: call(s) " + JSON.stringify(diverging) + " diverge from " + JSON.stringify(facts[0]));
    const me = meCalls[0].result;
    assert.ok(me.displayName, "#21 the identity comes from the recorded /auth/me response: " + JSON.stringify(me).slice(0, 160));
    let names = { sidebar: "" };
    for (;;) {
      names = await d.page.evaluate(() => ({ sidebar: (document.getElementById("sidebar-username")?.textContent || "").trim() }));
      if (names.sidebar.includes(me.displayName)) break;
      if (Date.now() > deadline) break;
      await new Promise(r => setTimeout(r, 50));
    }
    assert.ok(names.sidebar.includes(me.displayName), "#21 sidebar identity matches the /auth/me response");
    assert.ok(!/zheng/.test(names.sidebar) || me.displayName.includes("zheng"), "#21 the query-string fake user cannot replace the identity: " + names.sidebar);
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "index", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, authMe: meCalls.length, identities: facts.map(f => f.id + "|" + f.username) }]);
  });
}
async function ux22(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    await d.page.goto(d.base + "/security.html?namespace=default", { waitUntil: "domcontentloaded" });
    await d.page.waitForFunction(() => { const l = document.getElementById("passkey-list"); return !!l && (l.innerText || "").trim().length > 0; }, null, { timeout: 9000 }).catch(() => {});
    const copy = await d.page.evaluate(() => ({
      empty: (document.getElementById("passkey-list")?.innerText || "").replace(/\s+/g, " ").trim().slice(0, 240),
      buttons: Array.from(document.querySelectorAll("button")).map(b => (b.textContent || "").trim()).slice(0, 10),
      count: document.querySelectorAll("#passkey-list [data-passkey], #passkey-list li").length,
    }));
    const addText = /本机添加|Add on this device|このデバイス|este dispositivo/i;
    assert.ok(copy.empty.length > 0, "#22 the empty passkey list renders a meaningful enrollment anchor: " + copy.empty);
    assert.match(copy.empty, addText, "#22 the empty state points at this device: " + copy.empty);
    assert.ok(!/在新设备添加|点右上角「\+ 添加 Passkey」/.test(copy.empty), "#22 obsolete add-on-new-device copy is gone: " + copy.empty);
    /* #1127：空态自带「本机添加」CTA（与页头同一个 addPasskey），#376 的「全页唯一入口」由本单取代。
       隐藏的恢复码 nudge（文案也含「本机添加」）不在范围内。 */
    assert.doesNotMatch(copy.empty, /页头|页面顶部|page header|ページ上部|cabecera|右上角/i, "#1127 the empty state states the outcome instead of pointing at the page header: " + copy.empty);
    assert.equal(await d.page.locator('.page-head button').filter({ hasText: addText }).count(), 1, "#22 the page-header add control stays unique inside the header: " + JSON.stringify(copy.buttons));
    const add = d.page.locator('#passkey-list button').filter({ hasText: addText });
    assert.equal(await add.count(), 1, "#1127 the empty state carries its own add-on-this-device control: " + JSON.stringify(copy.buttons));
    const before = d.page.url();
    const beforeFeedback = await d.page.evaluate(() => ({ toast: (document.getElementById("anotify-toast-host")?.textContent || "").trim(), list: (document.getElementById("passkey-list")?.innerText || "").slice(0, 160) }));
    const beforeCalls = (await d.calls()).length;
    const dialogs = [];
    const answer = async dialog => { dialogs.push({ type: dialog.type(), message: dialog.message() }); await dialog.dismiss(); };
    d.page.on("dialog", answer);
    try { await add.click(); await d.page.waitForTimeout(900); }
    finally { d.page.off("dialog", answer); }
    assert.equal(d.page.url(), before, "#22 the add click stays on the live security page");
    const feedback = await d.page.evaluate(() => ({ toast: (document.getElementById("anotify-toast-host")?.textContent || "").trim(), list: (document.getElementById("passkey-list")?.innerText || "").slice(0, 160), inputOpen: !!document.querySelector("#anotify-input-dialog:not(.hidden)") }));
    const actionCalls = (await d.calls()).slice(beforeCalls).filter(c => c.method === "POST" && /\/v1\/auth\/passkeys\//.test(c.url));
    assert.ok(actionCalls.length > 0 || dialogs.some(x => ["prompt", "alert"].includes(x.type) && x.message.trim().length > 0) || feedback.inputOpen || (feedback.toast.length > 0 && feedback.toast !== beforeFeedback.toast) || feedback.list !== beforeFeedback.list, "#22 the add click is answered, never silent: " + JSON.stringify({ ...feedback, dialogs }));
    if (feedback.inputOpen) await d.page.locator("#anotify-input-dialog [data-dialog-cancel]").click();
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "security", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, passkeys: copy.count, response: { dialogs, inputOpen: feedback.inputOpen, actionCount: actionCalls.length, changedFeedback: feedback.toast !== beforeFeedback.toast || feedback.list !== beforeFeedback.list } }]);
  });
}
async function ux23(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    await d.goto("index");
    const f = await fixtures(d);
    await gotoPage(d, "index", f, "zh-CN");
    await d.page.waitForTimeout(600);
    const state = await d.page.evaluate(() => ({
      pushSwitch: !!(window.Anotify && "pushUIEnabled" in window.Anotify),
      tiles: document.querySelectorAll("[data-push-tile]").length,
      rate: document.getElementById("kpi-rate") !== null,
      deviceKpi: document.getElementById("kpi-devices") !== null,
      testNotify: !!document.getElementById("test-notify") || !!document.getElementById("tn-form") || !!document.getElementById("tn-toggle"),
      percent: /(^|\D)100\s*%/.test(document.body.innerText || ""),
    }));
    assert.equal(state.pushSwitch, false, "V4-D7 推送开关 pushUIEnabled 必须不存在");
    assert.equal(state.tiles, 0, "V4-D7 首页不再有 [data-push-tile]");
    assert.equal(state.rate, false, "V4-D7 送达率 KPI 卡已删");
    assert.equal(state.deviceKpi, false, "V4-D7 接收设备 KPI 卡已删");
    assert.equal(state.testNotify, false, "#23 the obsolete test-notification panel stays deleted");
    assert.equal(state.percent, false, "#23 no fabricated 100% claim anywhere on the page");
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "index", lang: "zh-CN", theme: "light", viewport: "desktop", attempted: true, ok: true, devices: 0 }]);
  });
}
async function retainedLoginForm(c) {
  return withDriver(c.id, { lang: "zh-CN", theme: "light" }, async (d, count) => {
    await d.goto("index");
    await greetGuest(d);
    await d.page.goto(d.base + "/login.html", { waitUntil: "domcontentloaded" });
    await d.page.waitForFunction(() => !!document.getElementById("login-panel"), null, { timeout: 9000 }).catch(() => {});
    const form = await d.page.evaluate(() => {
      const panel = document.getElementById("login-panel");
      const inputs = Array.from(panel?.querySelectorAll("input") || []);
      return { panel: !!panel, password: inputs.filter(i => i.type === "password").length, other: inputs.filter(i => i.type !== "password").length, submit: !!panel?.querySelector('button[type=submit], button'), text: (panel?.innerText || "").replace(/\s+/g, " ").trim().slice(0, 120) };
    });
    assert.ok(form.panel && form.password >= 1 && form.other >= 1 && form.submit, "the retained password login form is intact: " + JSON.stringify(form));
    await d.finish(); count.inc();
    return ok(count.n, [{ page: "login", lang: "zh-CN", theme: "light", viewport: "desktop", guest: true, attempted: true, ok: true }]);
  });
}

// ---------- shift sampling probe (self-contained: serialised into the page) ----------
function shiftProbe() {
  const round = v => Math.round(v * 100) / 100;
  const box = sel => { const el = document.querySelector(sel); if (!el) return null; const r = el.getBoundingClientRect(); return { x: round(r.x), y: round(r.y), h: round(r.height) }; };
  const s = { frames: 0, stop: false, t: [], nav: [], shell: [], slotH: [], pageMainX: [], pageX: [], switcherVisible: [], scopeStates: [] };
  window.__shift = s;
  const navY = () => { const nav = box(".app-nav"); return nav ? nav.y : null; };
  let inserted = false;
  new MutationObserver(records => {
    for (const rec of records) {
      if (rec.type === "childList") {
        if (inserted) continue;
        const sw = document.getElementById("scope-switcher");
        if (!sw) continue;
        inserted = true;
        s.scopeStates.push({ stage: "insert", hidden: sw.classList.contains("hidden"), navY: navY() });
        continue;
      }
      if (!rec.target || rec.target.id !== "scope-switcher" || !/(^|\s)hidden(\s|$)/.test(String(rec.oldValue || ""))) continue;
      s.scopeStates.push({ stage: "reveal", hidden: rec.target.classList.contains("hidden"), navY: navY() });
    }
  }).observe(document, { childList: true, subtree: true, attributes: true, attributeFilter: ["class"], attributeOldValue: true });
  const tick = () => {
    s.frames++; s.t.push(Math.round(performance.now()));
    const nav = box(".app-nav"), shell = box("#app-shell"), slot = box("#scope-slot"), main = box("#page-main"), page = box(".page");
    s.nav.push(nav ? nav.y : null); s.shell.push(shell ? shell.y : null); s.slotH.push(slot ? slot.h : null);
    s.pageMainX.push(main ? main.x : null); s.pageX.push(page ? page.x : null);
    const sw = document.getElementById("scope-switcher");
    s.switcherVisible.push(sw ? !sw.classList.contains("hidden") : null);
    if (!s.stop) requestAnimationFrame(tick);
  };
  requestAnimationFrame(tick);
}
const seq = (arr, max = 400) => arr.map(String).join("→").slice(0, max);
const uniq = arr => { const out = []; for (const v of arr) if (!out.includes(v)) out.push(v); return out; };
const nonNull = arr => arr.filter(v => v !== null && v !== undefined);
async function readProbe(page) { return page.evaluate(() => { window.__shift.stop = true; return window.__shift; }); }

export async function runUiCase(suite, id) {
  const c = casesFor(suite).find(x => x.id === id);
  assert.ok(c, "unknown registered case " + id);
  if (c.kind === "grid") return gridCase(c);
  if (c.kind === "mobile" || c.kind === "tablet") return mobileFitsCase(c);
  if (c.kind === "desktop") return desktopGraphCleanCase(c);
  if (c.kind === "shots") return shotsCase(c);
  if (c.kind === "guard") return id === "retained-login-form" ? retainedLoginForm(c) : guardsGuest(c);
  if (c.kind === "sidebar") return sidebarNavFit(c);
  const single = {
    "shift-lang-hint": () => shiftLangHint(c), "shift-scope-slot": () => shiftScopeSlot(c), "shift-collapsed": () => shiftCollapsed(c),
    "shift-prelayout-expanded": () => shiftPrelayout(c, false), "shift-prelayout-collapsed": () => shiftPrelayout(c, true),
    "interact-namespace-switch": () => interactNamespaceSwitch(c), "interact-dialogs": () => interactDialogs(c), "interact-error-states": () => interactErrorStates(c),
    "interact-error-403": () => interactError403(c),
    "retained-auth-shell": () => retainedAuthShell(c), "retained-graph": () => retainedGraph(c),
    "ux19-member-admin": () => ux19(c), "ux21-authme-identity": () => ux21(c),
    "ux22-passkey-empty-enrollment": () => ux22(c), "ux23-no-push-surface": () => ux23(c),
  }[id];
  assert.ok(single, "case " + id + " has a registered body");
  return single();
}
export { PAGES, LANGS, THEMES, VIEWPORTS, STANDALONE, DATA_PAGES };
