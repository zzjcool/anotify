# #1115 review 第 1 轮返工记录（PR #1138）

as_of: 2026-12-10 · 分支 `pi-subagent/issue-1115-web-r1` · 本文件＝ r1 的裁决与取证

snapshot-doc: 本文件是当时实测的定格记录，数字与命令输出不要当现行契约读。

## 结论

5 条意见全部处理，另加 1 条测试覆盖意见；没有静默跳过。

| # | 级别 | 裁决 | 落点 |
| --- | --- | --- | --- |
| 1 | 阻塞 | 认，改词（不走 `vocabWhitelist`） | `web-src/locales/zh-CN.yaml` |
| 2 | 阻塞 | 认，测试侧按新 DOM 展开折叠 | `scripts/e2e/fixtures/f3/f3-quickstart-copy.mjs` |
| 3 | 非阻塞 | 认，补显式 chevron（不依赖 `::marker`） | `web-src/pages/index.html` |
| 4 | 非阻塞 | 认，窄档把折叠内边距还给设计稿 | `web-src/pages/index.html` |
| 5 | 非阻塞 | **认这个事实，决定不改行为**；产品决定记在本文（见 §5） | `web-src/pages/index.html`（未改） |
| b | 非阻塞 | 认，补 1 条用例钉住 hash 展开 / 第 1 步链接 / auth 行 / 手机档 | `scripts/v4-frontend.test.mjs` |

## 1. 阻塞 1：zh 文案「机器」命禁词表

`index.steps.auth.desc` 原文「在这台机器上跑一条命令完成登录授权…」命中
`internal/server/vocabulary_test.go` 的 `{"机器", "节点"}`。按 review 的改法改成「在本机跑一条命令…」：
`ui.index.quickstart_hint` 早就用「本机」表述同一件事（一条命令拿到本机上报凭证），这是既有惯例，
所以不该为这一句开 `vocabWhitelist`（那句话不是「这里的机器不是 Node」，它就是 Node）。

    $ go test ./internal/server -run TestVocabulary -count=1
    ok  	github.com/zzjcool/anotify/internal/server	0.067s

en / ja / es 三份不动：它们不在禁词表覆盖面内，且 `on this machine` / `このマシン` /
`en esta máquina` 与各自语言里的 Node 术语不冲突（review 已人工核对过）。

## 2. 阻塞 2：`#quickstart` 折起来后 f3 复制用例必然超时

`#quickstart` 从并列的 `<section class="card qs-strip">` 变成了 `#first-event` 末尾的
`<details>`（默认收起）。收起时内部的 `.copy-btn` `checkVisibility()` 为 false、
`elementFromPoint` 命中 `<html>`，playwright 的可操作性检查永不通过 → `locator.click()`
重试到 driver 超时（本地 4500ms / CI 15000ms），case 判失败。挑选关系上 `--base origin/main`
明确选中 `frontend`，`known-env-failures.json` 又是空数组，所以这条会在 quick 修好后立刻露头。

改法（测试侧，跟新 DOM 走）：每个 lang 的循环里，读完 `data-copy-text` 后先
`page.locator('#quickstart > summary').click()`，再断言 `details.open === true`
（顺带把「点摘要即展开」钉在真浏览器里），然后才点两个复制按钮。

`f3-observability.mjs` 的「有事件时 `#quickstart` hidden === true」不受影响（`hideOnboarding`
切的是 `hidden`，与 `open` 正交），未改。`cli_auth.mjs` 只 `page.evaluate` 读
`#quickstart .qs-cmd [data-copy-text]`，不点按钮，未改。

## 3. 非阻塞 3：摘要没有展开指示

`.fe-more-sum` 是 `display: flex`，Chrome 因此不再按 `list-item` 画 `::marker`，
折叠区只剩「文字 + cursor:pointer」。补显式指示：`list-style: none` +
`::-webkit-details-marker { display: none }` + `::before` 的 `▸` / `[open] > summary::before`
的 `▾`，与 `web-src/pages/admin.html` / `capability.html` 的 `.devf` 折叠块同一套写法
（颜色用 `--faint`，不是硬编码色值）。

## 4. 非阻塞 4：窄屏内边距被压掉一档

`.fe-more > .qs-strip { padding: 12px }`（0,2,0）盖掉了 ≤639 的 `.qs-strip { padding: 14px 16px }`
（0,1,0）。在折叠块的规则后面补同一档的 `@media (max-width: 639px) { .fe-more > .qs-strip { padding: 14px 16px } }`：
窄档回到设计稿的上下 14px，桌面档仍是嵌套盒子的 12px。选择器提权而不是把窄档写成 `!important`，
也不去动 `.qs-strip` 的基础规则（同一套 padding 还被别处引用）。

## 5. 非阻塞 5：深链对「已有事件」的用户仍是空盒子 —— 产品决定：保持收起

事实认可：`hideOnboarding()` 在有事件时把 `#first-event` 整块 `hidden`，`#quickstart` 现在在它里面，
所以 `index.html#quickstart` 会展开折叠但整块不可见。这是**改前就有的行为**（原先 `#quickstart`
也被 `hideOnboarding` 收起），不是本 PR 引入的回归。

决定：**维持收起，不在本单里改**。理由：

1. 老用户（已经有事件）必然已经接入过 Agent，接入命令对他们是「重装/再加一个节点」的需求，
   落点是 `docs.html#agent` 与节点详情页的安装命令，那不是首屏 onboarding 的位置；
2. `scripts/e2e/fixtures/f3/f3-observability.mjs` 把「有事件 ⇒ `#first-event` 与 `#quickstart`
   都 hidden」写成结构性断言（#381 / #601 的交付口径），改行为要连带改那条契约，超出 #1115 的范围；
3. 本单的目标是「新手首屏只留一条主链」，把接入命令从老用户面前收走正是「主链 vs 次路径」的一半。

要改的话是独立一单（对象：老用户如何再加一个节点），届时 `hideOnboarding()` 的判据与
f3-observability 的 C-1 一起改，不在 review 返工里顺手做。

## 6. (b) 新行为现在是自动化的

`scripts/v4-frontend.test.mjs` 新增一条用例（`#1115 index: #quickstart 折叠在主链卡内，深链与第 1 步链接都展开它`）：

- 结构：`#quickstart` 是 `<section id="first-event">` 卡内的 `<details>`（默认没有 `open`），
  带 `<summary class="fe-more-sum">`；`data-step="auth"` 的行在卡里、但在 `<ol id="fe-steps">` 之外
  （状态机仍只算源/能力/节点）；`#first-event[data-complete="1"] .fe-step[data-step="auth"]` 仍在 ≤639 的收起规则里。
- 行为（跑真页面的内联脚本，假 DOM 只把 `#quickstart` 造成 `DETAILS`）：`location.hash === "#quickstart"`
  开屏即展开；点 `#fe-auth-link` 展开；`hashchange` 到同一 hash 也展开（页内重复点同一锚点不触发导航）。

变异自证：把 `revealMoreAccess()` 的开屏调用删掉后该用例判红（`ℹ fail 1`），复原后转绿。

## 7. 验证

    make fe                     # exit 0（含 check-classes / check-tailwind / check-contrast）
    make check-dist-fresh       # exit 0
    make test-frontend          # exit 0
    make test-frontend-v4       # exit 0（324 条）
    go test ./internal/server -run TestVocabulary -count=1
    node scripts/check-pr-comments.mjs      # 净新增注释 0 行
    node scripts/check-comment-density.mjs  # 实现注释 32909 / 基线 34526

e2e 与 playwright 套件按本单要求没有在本地跑（CI 会跑）；`f3-quickstart-copy` 只做了语法检查
（`node --check`），它依赖真浏览器与 fixture server。
