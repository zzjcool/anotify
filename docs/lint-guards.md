# 守卫（lint）总账 · 从返工事故反推的机械门禁

snapshot-doc: 2026-11-16 体检快照（本文件里的数字是那次的定格；每节的「复算命令」才是事实源）

> 本文是「最近犯错 → 变成什么 lint」的冻结契约与 backlog。
> 事实来源：`git log -400` 返工 commit 逐条 diff、`docs/history/UI-EPIC-369/`（Epic #369 的交付契约与逐轮报告）、
> `docs/history/UI-REVIEW-2026-11-13.md`、`docs/history/UI-AUDIT-v3.md`、issue #338/#355/#356/#357/#362/#369~#385。

## 0. 结论先行：反复犯错的不是「不小心」，而是五类结构缝隙

### 0.1 最优先发现：CI 门禁其实一直是红的

`make ci` 在干净 checkout 上必红：`scripts/check-wire-fields.mjs` 依赖 npm 包 `yaml`
（只是 `tailwindcss → postcss-load-config` 的传递依赖，`package.json` 里没有），
而 `.github/workflows/ci.yml` 从不装 npm 依赖 ⇒ `make fe` 直接 `ERR_MODULE_NOT_FOUND`。

```bash
gh run view 43699298020 --log-failed | grep -A3 ERR_MODULE_NOT_FOUND
# → make[1]: *** [Makefile:54: check-wire-fields] Error 1      （每条 PR 都这样）
gh run list --limit 8   # main 上 ci 连续 failure，docker 才是 success
```

这就是「打回率 77%」能长期存在的土壤：PR 门禁红了没人看，问题全靠 reviewer 人肉抓。
修法（已落地）：`ci.yml` 加一步 `npm install --no-save yaml@2`（只装这一个纯 JS 小包，不写 lock）。

### 0.2 第二层：本机 `make ci` 也有一条「合法掩体」——已挖掉

`internal/sitegen TestDocsPageRendersFiveSpecFixturesFourLanguages` 长期报
`want 16 tag groups, got 0`，并被登记成「main 既有确定性失败」，于是没人查。真相是**测试脆弱性，不是产品 bug**：

- `3f3e041b`（docs 页 UI 改版）给容器加了一个 Tailwind 类 → `class="doc-ep-table table-wrap"`；
- 断言写的是**属性整串相等** `strings.Count(page, "class=\"doc-ep-table\"")` → 计数恒 0；
- 更糟的是同一处的**反向断言**（「空态不该出现」）也用了 `strings.Contains` → 属性一变它**永远成立**，静默漏检。

修法：按 **class token** 计数（`countClassTokens`），正反向共用同一判据，数量断言（35 端点 / 16 分组 / 2 行）一条不减。
修完 `make ci` 在本机**恢复全绿**（2026-11-16 实测 `MAKE_CI_EXIT=0`）。

教训（已进 backlog #12）：**「已知红」是合法掩体**——一旦某条恒红被写进台账，它既掩盖新产品 bug，
又让「失败集合与 base 逐条相同」这条判据失去基准。台账条目必须自己也会过期。


| 缝隙 | 事故次数 | 代表证据 | 为什么人肉 review 拦不住 |
|---|---|---|---|
| ① 门禁测错了对象（假绿） | ≥6 | 陈旧 dist 假绿 `22d14d47`/`1256350f`；扫骨架屏 `84dee2d5`；空转扫登录页 `18f32d82`；单次读数当几何事实 `44184536` | 「绿」与「没检查」同形 |
| ② 门禁自己有口子 | ≥5 | `-run` 匹配不到即 exit 0（`check_contract.py:384` 事后补）；`check-wire-fields.mjs:206` YAML 解析失败曾 `continue`（#937 起退 2）；`openapi_parity_test.go:4329` 只对账 `in: query`；`pageerror` 不进退出码 `37bbef09`；`make ci 2>&1 | tail` 的退出码来自 `tail`（实测把 `Error 2` 记成 exit 0） | 口子本身不会报错 |
| ③ 静默跳过 / 静默豁免 | ≥5 | `t.Skip` on dist（`static_test.go:114`，#965 改成默认 `t.Fatalf`，只剩显式 `SKIP_DIST=1`）；`waitForAppReady` 超时只 warn（`harness.mjs:335`）；`KNOWN_DEAD` 9 条无期限（#937 起 7 条 + 到期日 `2027-06-30`，登记不再命中即红） | skip 永远是绿的 |
| ④ 结构件被「写了等于没写」 | ≥8 | CSS 丢两个 `}` 整段被吞（`fdba2013`）；safe-area 被后置规则覆盖 + 选择器从未命中（`11120c23`）；默认态只写在 `@media` 里（`13addbdf`） | 静态看不出来，只能靠真机几何 |
| ⑤ 同一事实两处各自演化 | ≥12 | 打码 3 个 walker 分叉（9 个 fix，#356）；前端读服务端不发字段（`ef0a773b` 一次 6 个）；契约文本把修好的 bug 诱导回来（`189a57f3`） | 单点看都对，缝在中间 |

设计原则（照抄本仓已验证的范式）：**纯函数判据 + `--self-test` 红/绿双侧自证 + 打印检查数量（0 项也算红）+ 例外表过期即红 + 退出码 0/1/2**。
恒红的门禁等于没有门禁（`check_contract.py:1-30` 的头注释教训），所有新守卫必须在合入时**真的是绿的**。

## 1. 本批落地

| 编号 | 文件 | 抓什么事故 | 判据要点 | 接在哪 |
|---|---|---|---|---|
| L1 | `scripts/check-css.mjs` | `fdba2013`（丢 `}` → 整段 ui.css 被吞成后代选择器，`check-classes` 结构性失明） | 去注释/字符串后括号平衡；**禁止 CSS 嵌套**（规则块内再出现规则块 ⇒ 疑似丢失右括号）；顶层不得裸声明；规则数下限 | `make fe` |
| L2 | `scripts/check-i18n-keys.mjs` | `8e253d4e`（补四语言键）、`7dc2c260`（en/es 中文残留）；sitegen 缺键只 `WARN`（`sitegen.go:356,370`） | 模板里引用的 key 必须在 4 份 locale 里都存在；4 份 locale 的 key 集合互等；解析必须 fail-loud（不认识的 YAML 语法直接报错，不许静默跳过）。#961 起死词条（无人引用的 key）是**单向天花板棘轮**：超过 `UNREFERENCED_MAX` 即红（新增死词条不许再靠 WARN 蒙过），减少放行并提示 `--update` 把上限压到实测值；**动态拼接前缀覆盖的键算已引用**（`t("message.v4." + x)`、`{{t (printf "docs.openapi.tag.%s" .Tag)}}`），否则往活前缀家族加键会被判红而合法出路只剩假的字面量引用（当前 89 处动态引用、28 个前缀、单测三种形态）；**#933 起多一条占位符判据**：locale 值（四份并集）与兜底文案里出现的 `{name}`，必须在同一调用点的第二/三参对象里有同名键（`t("k", { n })` / `t("k", { n }, "共 {n} 条")`），漏了就是用户读到裸 `{n}`；第二参本身静态不可判（`t(key, vars)`）与 Go 模板 `{{t "k"}}` 只计数、打印在 `placeholder-unjudged` 警告里。前缀包装器（`x`/`xc`/`nt`/`nx`/`dev`…）与 `t` 同等视为 key 引用点，`FLOORS.placeholders` 钉住判定面 | `make fe` |
| L3 | `scripts/check-test-discipline.mjs` | `edc71233`/`44184536`（`waitForTimeout` 当就绪）、`.catch(()=>{})` 吞断言、`t.Skip` 静默、裸标签定位器 + `.first()` 掩盖双命中 | **棘轮**：现值为基线，超基线红、低于基线也红（必须同步下调）；每项打印 count/baseline。#946 起另加两条判据：①`make test-race` 目标必须存在、recipe 先真的执行 `scripts/test-race-detector.sh`（检测器活性证明；行被删/被注释/脚本没了都红）、真的带 `-race`、覆盖四个 goroutine 密集包，且 nightly 真有一处跑它（目标被删或 CI 引用被摘 → 当场红；行尾注释与 `&&` 链式写法放行）；②`t.Parallel()` 只许出现在 `PARALLEL_ALLOWLIST` 登记过的文件里（老文件一律不动，未登记红、登记过期红、扫描面下限按树算 `internal≥400` / `cmd≥55`，少一整棵树也红）；③#1077 表内顺序耦合：`internal/**` + `cmd/**` 的 `for … range` 循环体里裸 `t.Setenv(` / `os.Setenv(` / `t.Chdir(` ≤ `BASELINE.loopEnvAssign`（同循环的 `t.Run(` 闭包内的不算 —— 子测试自己 set/restore 才是隔离；`range []T{a,b} {` 这种头部里的复合字面量不当循环体；字符串/注释里的不算）。实测两处已抽子测试，基线 0；④#1170 断言形态两条棘轮 + 一条只计数：`go/err-nil-only` = 函数体里**只有错误存在性断言**的 Test 函数数（`t.Fatal(err)` / `t.Fatalf("…: %v", err)` / 零信息的 `t.Fatalf("boom")`；同一函数里出现带比较值的断言或 `t.Fail`/`t.FailNow` 就不计数），`go/assertion-in-helper` = **一条直接断言都没有**的 Test 函数数 —— 断言藏在 helper 里时改弱一个 helper 能让一整面用例静默失效，所以每一处都要在 `ASSERTION_HELPER_ALLOWLIST` 登记承接它的 helper 名 + 理由（helper 由 `x.Helper()` 标记识别，未登记 / 登记过期 / 无理由都红）；`weak-contains` 只计数不判红（`strings.Contains` 出现在 Test 函数体里的次数，先观察一版）。口径差异已写进脚本：issue #1170 报的 12 / 38 是「只认 `if err == nil` 字面量」的抽样，本守卫按上面更宽的口径实测 120 / 53（基线取实测值，只许降；develop 合并带来的两个 debug 不变量用例断言全在 requireInvariantPanic 里，已登记）。weak 的边界只认「消息里没有任何值」：`t.Fatalf("boom")` / `t.Fatalf("…: %v", err)` 算 weak；`t.Fatalf("%d", n)`（消息里带着实测值）与紧跟在比较条件后的 `t.Fatal("…")` 算 strong —— 实测把非 f 形态的字面量消息也判 weak 会把 146 个真比较用例计成 err-nil-only（假红），所以那两种形态保留 strong。一条 hit 调多个已登记 helper 时每条登记都算 used（不再只记第一条） @count node scripts/check-test-discipline.mjs | `make ci` |
| L4 | `internal/store/orderby_tiebreak_test.go` | `1461f7e4`（`usr_`+`crypto/rand` 破平局 → `TestAdmin_ListUsers` 42.5% 随机红） | store 里每条 `ORDER BY` 的末键必须唯一（`rowid` / 主键 / UNIQUE 索引覆盖，含部分唯一索引的 `WHERE deleted_at IS NULL` 谓词）；白名单条目过期即红；7 条变异子测试自证判据有牙 | `make test`（→ `make ci`） |
| L5 | `scripts/check-annotations.mjs` | `189a57f3`（文档把 bug 诱导回来）、`e16c2536`（契约缺口写成注释）、`30856f69`（过期计数注释）、`DEVELOPMENT.md`（把未接线的脚本称「回归测试」） | ①文档/注释里的 `scripts/*`、`make <target>`、`npm run <x>` 引用必须解析（含指向已删套件这类真事实）；②`@guard/@decision` 锚点必须解析到存在的规则码/决策号；③约束性注释无锚点数量、计数型注释无 `@count` 数量 —— **棘轮，只许降**（`--counts` 只执行 `COUNT_CHECKS` 登记的三条命令（守卫脚本下限 / e2e 套件数 / OpenAPI schema 总数），与同行/上一行声明的数字比对：不一致 exit 1、锚点丢失/读不出数字/命令失败 exit 2 —— 任意 `@count` 不会被当成命令执行面，#1168 洞 3）；④反假绿下限 = 扫描面覆盖（`git ls-files` 里落在扫描面的文件必须全被读到，漏读即红）+ 解析器存活（注释/引用/锚点不得归零）—— 2026-11-21 起不再写死「仓库存量」型下限（#495 B 前置，见 `docs/reports/doc-density-b.md`） | `make ci` |

| L6 | `scripts/check-secrets.mjs` | GitHub 上的 `GitGuardian Security Checks` 是**服务端 App**：推上去之后才扫 PR diff，本地 `git commit` 时无感。本仓的秘密面又很具体（`install.json`/`anode.yaml` 里的令牌、VAPID 私钥、`docs/` 里的示例命令） | PEM 私钥块 / 供应商形状（`ghp_`、`AKIA`、`sk-`…）/ 本仓令牌形状（`token:` + ≥32 字符字面量、`Bearer`）/ 被跟踪的 `.env`、`*.pem`、`id_*`。**不做熵检测**（夹具里全是假令牌）；`ALLOWLIST` 每条带理由且过期即红；`--staged` 供 pre-commit。**首次提交就自证了一次**：默认模式只扫**被跟踪**文件，于是它把自己的 self-test 夹具当成泄漏——已把夹具改成运行时拼接（源码里不留秘密形状）。这与 L5 那个「未跟踪文档漏扫」是同一类不对称 | `make ci` + `make hooks` |
| L7 | `Makefile` 的 `lint-go` | Go 侧原先只有 `gofmt` + `go vet`；AGENTS.md §3 写的「包注释」「`%w` 包装」两条纪律**无机检**（实测 `%v` 包 err 为 0 处、3 个包缺包注释、staticcheck SA 类 5 条） | gofmt + 包注释（`go list -f '{{if not .Doc}}'`）+ vet + `staticcheck -checks=SA*,U1000`（正确性类 + 未使用符号；`U1000` 已清零后再开，见 backlog #14；`S*`/`ST*` 噪声大仍另立项）+ `errcheck -blank`（丢弃返回值，见 L27） | `make ci` |
| L8 | `scripts/dist-stamp.mjs` | 陈旧 dist 假绿 `22d14d47` / `1256350f` / 一次波末假绿（`run_all.sh:31-43` 只在 dist 缺失或为空时才重建 ⇒ 改了 `web-src/` 却忘了 `make fe` 时，e2e 验的是上一轮的前端产物） | 对输入面（`web-src/**` + `api/*.yaml` + `web/` 的 git 源文件，**不含** `internal/server/dist` 自己）逐个 sha256 → `dist/.source-stamp`；`--check` 重算并逐条列出变动/新增/删除（路径 + 旧前 8 位 → 新前 8 位）；stamp 缺失、输入面解析为空、stamp 字段与 digests 不自洽一律判红；二进制照算（字体/图标变 dist 就变），超上限的大文件跳过但打印计数（不静默） | `make fe`（写）+ `make check-dist-fresh` / `make test` / `scripts/e2e/run_all.sh` 前置（验） |
| L9 | `scripts/check-ui-copy.mjs` | `9ec8afff`（PR #447）节点页挂着「命名空间与系统配置不在这页…已迁到…」，用户看到直接问「搞笑吧？你没有审核出来吗？」——但这类文案不只一处，而且**旧门禁完全没有抓它的面**：`check-i18n-keys` 只验 key 在不在、e2e 只验页面 200，于是任何旁白都能绿到生产。`#458` 补的第二个面：散文也会直接写在页面模板里（「写给维护者与排障者」当时就在 docs 页的 `<p>` 里），只扫 locale = 漏一半 | ①扫 `web-src/locales/*.yaml` 的**值**；②扫 `web-src/pages/*.html` 的**文本节点**——排除 HTML 注释、`<script>`/`<style>` 内容、标签（属性名/属性值/类名）、`{{…}}` 表达式，以及没被 layout `{{block}}` 接进渲染树的 define 体（sitegen 只执行 `__layout__`）。5 类高危特征 = 迁移叙述 / 对照内部实现（工单号、`v4`、`docs/`、构建命令）/ 对开发者喊话 / 历史形态对照 / TODO。词表**窄而准**：宽带扫定稿前在现有 locale 上实测命中 0 条；被故意排除的误报词（`make test`、`移行`、`旧 `、`XXX`）逐条记在脚本头注释里。行内豁免 `# ui-copy-ok: <理由>`（locale 值）/ `<!-- ui-copy-ok: <理由> -->`（页面），理由必填。反假绿：locale 文件/值、页面/文本节点四个下限（页面扫到 0 条不许算绿）；`--self-test` 红 / 绿 / 豁免样例（条数看它自己的输出：写死在文档里会过期；绿样例钉住抽到的节点数）+ 反向证明 **#470 扩面（同一条线上的下一段）**：`#479` 清掉 CAS/resourceVersion 那批之后，同一句式仍以「端点路径 / wire 字段名」的形态活着（`metadata.name`、`config.payloadSchema`、`deliveryId`、`形如 /v1/hooks/src_xxx`）。三条**散文**规则补上：R1 方法名+端点、R2 `CAS`/`resourceVersion`、R3 端点路径与 wire 字段名；每条带 `minHits` 常量并在 `--self-test` 里断言（正则写坏成永不命中 → 自测红；真实语料修完后命中必为 0，所以下限钉在红样例上，每次打印实测值）。「散文」判据窄到只认句子：中文/日文有汉字即算，拉丁要 ≥3 词且先剔除端点路径与 `{占位}` ——纯端点值（表格一格 `POST /v1/…`）与纯字段名标签放行，`409：版本旧了先重载` 这类用户真会看到的状态码照留。豁免按**文件级白名单**（`web-src/pages/docs.html`；locale 值只在「key 的全部静态引用点都落在白名单文件」时豁免，多一个引用点就不豁免）+ 「原始 YAML（高级）」面板的**精确 key 表**（禁止通配，过期即红）+ `pre/code` 结构判据；「开发者信息」折叠（`uxaudit.dev.*`）**不在**豁免面。变异自证四段见 `docs/reports/ui-copy-470.md` §5。**#594 一概念一名**：「禁用词表」（`BANNED_TERMS`，`docs/glossary.md` 是词表本体）按 locale 文件名分语言查旧写法（`实例` / `超管` / `集群列表` / `安装包` / `Super admin` / `Fire now` / `Trace UID`），页面文本节点只查不分语言的写法；豁免只能按**精确 key** 登记理由，每条禁用词都必须在 `--self-test` 里有红样例（正则写坏成永不命中 → 自测红）| `make fe`（自测在 `make check-ui-copy` 里，与全扫同一个 target） |
| L10 | `scripts/check-doc-endpoints.mjs` | #457：接入文档教**已删除的端点** —— `docs` 页「接入 Agent」步骤与 `events.empty` 文案都写 `POST /v1/notify` / `POST /v1/events`（v4 入口是 `POST /v1/namespaces/{namespace}/events`，旧扁平路由的下线由 `internal/server/api_integration_test.go` 钉住），照文档打过去必 404。文档里的 URL 没有执行者复算，所以只能随时间变错 | 事实源是 `api/*.yaml` 的 `paths:` 键；扫面 = sitegen 的输入面（`web-src/`）+ 两份 README + `docs/contracts` + `docs/reports`（`docs/history` 与 `DEVELOPMENT.md` 按原件豁免）；文档里的每个 `/v1/<path>` 必须命中一条 spec 路径（去 query / 行尾标点，`{param}` 与 `:param` 按段比对，以斜杠结尾的基路径另有前缀规则）。#961 起措辞不再是免死金牌：历史对照必须「同一行标注已废弃」**且**带决策号 `V4-D<n>`，该号还得能在决策索引里找到（探测顺序同 `@decision`，编一个号判红）；整段用 `<!-- docs-endpoints:historical V4-D<n> -->` 同理；整份归档件只认守卫侧的 `ARCHIVE_DOCS`（reason + witness，证人不在或没豁免任何引用即红，活契约 `docs/contracts/v4/` 不许入表，文档自己写的 `snapshot-doc:` / `frozen-doc:` 在这里不生效）；「同一行在路径之前写不新增/不提供/不存在/禁止/不得」是给「这条路径不该有」的窄口，单独计数且上限 10。`<script>` 与 HTML 注释先遮罩（那是客户端代码，不是教学文案）。反假绿：spec 路径 / 扫描文件 / 引用数三条下限，任一不足 ⇒ 退出码 2；`paths:` 块内出现无法识别的行 ⇒ 退出码 2（不静默跳过）；决策索引解析不到 5 个决策号 ⇒ 退出码 2。`--self-test` 含变异用例：写一个不存在的端点、或一个索引里没有的决策号，都必须判红 | `make ci` |
| L11 | `scripts/check-config-writes.mjs` | #476：`/config` 降级成**读投影**（YAML 是唯一编辑面）之后，节点页与命名空间页仍各留着一条 `PUT …/config` 的第二写路径（清理前实测：`node.html:550` 的 `write(path + '/config', body)`、`namespace.html:156` 的 `write(nsPath(saveScope), …)`）——YAML 那一面看不到表单改的值，两个入口各自 200，只有用户看到的值对不上（§0 第 ⑤ 类缝隙） | 扫 `web-src/pages/*.html` 的内联 `<script>`（`<script src>` 跳过），用状态机剥注释（字符串 / 模板 / 正则里的 `//` 不是注释，否则 `'https://…/config'` 被吞成假绿）；「config 路径源」= 静态尾部以 `/config` 结尾的字面量，或 `const\|let\|var NAME =` 初始化器里含它的名字（含 `NAME = ns => …/config` 这种 helper 形态）；写调用点 = 页面自定义 `write(...)`（显式第 3 参 `'GET'` 除外）/ `….api(` 且 `method:` 字面量是写方法 / `fetch(` 同判；第一个实参括号配平切出后，**含 `/config` 字面量**或**等于 / 以 `NAME(` / `NAME +` 引用路径源**即红。输出 `文件:行 → 调用原文 → 命中原因`，退出码 0 绿 / 1 违规 / 2 解析或用法错误。**唯一例外面**：明写 `…/system/config` 的系统保留期单例不判红（system YAML 只读 ⇒ 它是保留期唯一写入口，不在 #476 范围），且例外只认后缀精确匹配，其余 `/config` 一律 fail-closed | `make fe`（自测在 `make check-config-writes` 里，与全扫同一个 target） |
| L12 | `scripts/check-comment-density.mjs` | #495：注释被当成第二份真相 —— `check-annotations`（L5）只保证「留下的注释不说谎」，没有任何东西保证「这些注释不该存在」；Go 注释行 24,947 而代码行 145,191，`docs/v4/` 的清单快照早已指向被删的套件。判据：注释只在「代码无法自述」处（非显然取舍、外部约束、危险操作）；文档只留操作手册，设计与契约定居代码与测试。#767 起注释**分两本账**：紧贴导出声明（Go 的 `func`/`type`/`const`/`var`/分组声明成员，ESM 的 `export`）上方的连续注释块 = **doc 注释**（`go doc` / IDE 悬浮能看见的 API 契约，随 API 面增长属正常）；其余（函数体内、未导出符号上方、行尾、非声明位置）= **实现注释**（会过时的那一类） | **单向天花板棘轮（只拦增长，减少放行；`--strict` 才做等值核对）**：①每个目录的**实现注释**行不超基线；②仓库**实现注释**总量不超基线；③单文件**实现注释** ≤ max(12, 代码行 × 0.5)，当前已超限文件登记预算且不许再长；④`docs/` 面：`design`/`specs`/`plans`/`v4`/`research`/`perf` 禁止重建，待收缩目录（`contracts`）只许下调。**⑤doc 注释单列、只计量不判红**（2026-12-04 取消 `DOC_COMMENT_UNDER` 下限：下限会逼着「为了数字保住注释」，与「过时注释比没有更有害」冲突）。实现注释减少时不阻断 PR（避免并发 PR 互撞全局基线），定期跑 `--update` 锁定更低上限（只降不升）。`--init` 仅首次可建。逐目录判据与 B 阶段计划见 [reports/comment-and-doc-ratchet.md](reports/comment-and-doc-ratchet.md) @count node scripts/check-comment-density.mjs --report | `make ci` |
| L13 | `scripts/check-release-injection.mjs` | #960：GHCR 官方镜像（`.github/workflows/docker.yml`）一个 build-arg 都没传，于是镜像里 `anotify --version` 与自带 anode 恒为 `dev`；`isUniqueVersion` 明确拒绝 `dev` 当升级目标 ⇒「已是最新」永不命中，用 compose 部署的用户每次点升级都真的重启节点。同族：版本串此前有 `Makefile` / `release.yml` / `Dockerfile` / `Dockerfile.anode` 各自拼一份 `-X`，且 `make docker` 传 `BUILD_VERSION`、`make docker-anode` 传 `VERSION_LABEL` 已经分叉 | ①`docker.yml` 的 `build-args` 必须含 `VERSION` / `GIT_SHA` / `BUILT_AT`，值只能是 `steps.<id>.outputs.<key>` —— 那个步骤必须调用 `scripts/build-version.sh` 且带 `--github-output`（写死常量同样判红）②版本注入（`internal/version.{Version,Commit,BuiltAt}` 与 `main.{version,commit}`）只允许出现在 `scripts/build-version.sh`，其余构建面逐文件扫，白名单每条带理由且过期即红 ③`--self-test` 拿真 `docker.yml` 与真 `Makefile` 做变异（删 `build-args` 整块 / 漏 `GIT_SHA` / 常量 / 步骤 id 不存在 / 步骤不再调脚本 / 自己拼 `-X` / 扫描面为空），扫描面为空时退出 2 | `make ci`（`make check-release-injection`） |
| L14 | `scripts/check-makefile.mjs` | #936：Makefile 是唯一入口（CI / e2e / 前端构建 / 发布都挂在上面），而它的结构没有任何执行者。实测形态：15 个目标不在 `.PHONY` 里（产物落到同名目录，`make dist` / `make e2e` 就「已是最新」静默不跑，而 CI 全绿）；`.PHONY` 里的 `keys` 没有定义（全仓零引用）；`make help` 的字符类不含数字与下划线，四个 e2e 变体与 `check-e2e-lock` / `test-frontend-v4` 在新人第一入口里根本不存在；同一条 `go build … ./cmd/server` 抄了三份，其中 e2e 那份漏了 ldflags ⇒ e2e 跑的二进制版本恒为 dev | ①每个定义的目标都在 `.PHONY`；②`.PHONY` 每一项都有定义（幽灵项即红）；③每个目标都带帮助行；④递归 make 引用的目标必须存在（注释行不算引用）；⑤**用 `make help` 自己那条 grep 正则**跑一遍：带帮助行的目标必须全部可见 —— 正则从 Makefile 里读，不在检查里复制一份（复制就会重新分叉）；⑥产出二进制的 `go build -o … ./cmd/<x>` 在 Makefile 与 `scripts/**/*.sh` 里各只允许一份（`-o /dev/null` 是编译冒烟，不算；`scripts/perf/` 的例外条目带理由且过期即红）。扫描面就是这两处：`.github/workflows/*.yml` 不在面内 —— `release.yml` 的矩阵交叉编译是发布资产的构建，版本注入那半已由 L13 逐文件扫，不是「同一份命令的第二份拷贝」。`--self-test` 十八条 fixture 两侧自证（含 `.PHONY` 的逻辑行：tab 续行上的幽灵项必须红、续行上声明的真实目标与行尾注释不许假红），扫描面为空退出 2 | `make ci` + `make check-guard-selftest` |
| L15 | `scripts/check-guards-manifest.mjs` + `scripts/lib/guards.mjs` | #937：守卫自己的门禁没有单一清单 —— 2 个 mjs 守卫完全没有自测（`scripts/check-wire-fields.mjs`、`scripts/check-tailwind-css.mjs`），而「唯一没有自测的那个正好是历史上出现过静默口子的守卫」（`docs/lint-guards.md` §0 ②的「YAML 解析失败 continue」）；`scripts/check_anode_skill.py` 不走隐式约定；「哪些守卫要跑自测」由 `make check-guard-selftest` / `make fe` / `make ci` 三处各自定义，聚合 target 只覆盖一部分，另有 4 个在同一次 `make ci` 里跑两遍 | ①`scripts/check-*.mjs` 必须真的分发 `--self-test`（注释/用法字符串不算），`scripts/check_*.py` 必须有 `def self_test` **且有调用点**（声明了不调 = 没跑）；②两者都必须登记在 `scripts/lib/guards.mjs`（唯一清单）：漏登记 ⇒ `GUARD_MANIFEST_UNLISTED`，登记了已删脚本 ⇒ `GUARD_MANIFEST_STALE`，同一脚本登记两次 ⇒ `GUARD_MANIFEST_DUP`；③每条登记的自测在 `make ci` 的**实际执行图**里恰好被调用 1 次（按次数计、不按 target 去重） —— 解析 Makefile 的 prerequisites、`$(MAKE)` 与 `$(TMP_GUARD)` 这类变量；解析器先认赋值行（`^[A-Za-z_][A-Za-z0-9_]*\s*[:?+]?=`）、再剥行尾注释后才认 target（`## … PI_E2E_FULL=1 …` 这类帮助文本里带等号的 target 不许被静默丢掉），并用「形如 `<target>:` 的声明行数 = 解析到的 target 数」对账（丢行 ⇒ `MAKEFILE_UNPARSED`）；`make check-guard-selftest` 由 `node scripts/lib/guards.mjs --run=check-guard-selftest` 统一跑（写两遍 ⇒ `GUARD_SELFTEST_DUPLICATE`，不可达 ⇒ `GUARD_SELFTEST_UNREACHABLE`，`via` 用于 python 那种由兄弟脚本代跑的形态）；④脚本数下限 `MIN_GUARD_SCRIPTS`（现 30），删脚本必须同步下调，不许让数字悄悄变小；每条正则规则还要声明它盯着的 Go 符号（`scripts/lib/rule-targets.mjs`）：符号在扫描面里不存在 ⇒ exit 2（规则失明不是绿；`check-no-raw-errors` 的 `RAW_ERR_IN_APISTATUS500` 指向从未存在的 `writeAPIStatus`，只在自测夹具里命中过，已改成真仓里真实存在、且规则正则真正锚定的 `newStatusDoc`）；`$(MAKE)` 后面先剥 make 自己的选项（`--no-print-directory` / `-n` / `-s` / `-C <dir>` / `-j <n>` / `--`）与 `VAR=值` 赋值再取目标，其后依次都算目标（`$(MAKE) a b` 两条边都记；遇到 shell 分隔符/非目标 token 停），只写选项没有目标的 recipe 一律 `MAKEFILE_MAKE_NO_TARGET` 判红（#1168 洞 1：此前 `Makefile:344` 的边被解析成伪 target `--no-print-directory`，`check-dist-fresh` 实际跑两次而守卫是绿的）。同批补的两个自测：`check-wire-fields`（未知字段红 / KNOWN_DEAD 命中绿 / `api/*.yaml` 解析失败退 2 而不是 continue）+ `KNOWN_DEAD` 加到期日（2027-06-30）且「登记了但没人读」过期即红（本批据此删掉 `blocker` 一条）；`check-tailwind-css`（缺类红 / 组件类绿 / 模板占位符不变成类名 / 产物不像 Tailwind 输出时不许「缺 0 个类」假绿）；`check_anode_skill.py` 补 `self_test`（同一函数发现一处真口子：`-version` 单横线曾被归一化后当成 `--version` 放行）。**#965 起 `check-wire-fields` 的字段判据从「全仓 json tag ∪ api 属性名并集」换成按作用域登记精确判**：作用域 = `<文件>:<顶层函数>` → `spec`/`st` 各自指向的 schema，同名在别处还活着不算数（实测：只删 `TaskStatus.attemptIndex`，新判据报 2 处、并集只报 1 处）；登记表过期即红（函数改名/消失、schema 名不存在、登记了某类读取却一条都没扫到），`LOCAL` 是「不是 wire 对象」的唯一口子且必须带理由 + 证人。**残留风险（既有形态，非本批引入）**：作用域靠 `^\tfunction` 推断，函数体结束后的模块级语句会记到上一个函数名下；`EDITING?.spec?.config` 这类可选链读取本来就匹配不到 | `make ci`（`make check-guard-manifest`） @count node scripts/lib/guards.mjs --list
| L16 | `scripts/check-raw-fetch.mjs` | #938：`A.api` 已经收口了会话门闩、**首个** 401 才跳登录页的去抖、`Status{message,reason,code,details}` 拆解与 `requestId`，可页面仍各自 `fetch(`—— keys / security / admin 还各造了一套 `fetchApi` 包装，服务端「名字只能包含小写字母」被压成 `HTTP 400`；同一份 500 在两页给两种说法（一个有 requestId 可复制、一个没有），release 页的 401 也绕过去抖（并发写 `location.href` → `net::ERR_ABORTED`）| 扫 `web-src/pages/*.html` 的内联 `<script>`，以及这些页面用 `<script src>` 引的本地脚本（`/x.js` → `web/x.js`；`/vendor/` 与 `partials.js` 不在面内，后者单独查传输实现），复用 check-config-writes 的剥注释扫描器：代码视图里任何 `fetch(` 调用点即红（含 `window.fetch(` / `self.fetch(` / `x.fetch(` 这类成员形态）；例外只有**能力**不是文件名单 —— `A.api(url, { raw: true })` 回传 `{ res, status }`（要读 `text()` / `blob()` / 响应头，或要按状态码分支），失败用 `A.errorFrom(res)` 折回同形状错误。第二条判据是短别名作用域：块内出现 `A.` 而**本块**没有 `const/let/var A =`、`A =` 或 `window.A =` 绑定即红 —— 页面第一段 script 只解构 `const { api, t, el } = Anotify;`，写 `A.api(` 是 ReferenceError，被动作的 `catch` 吞成「网络错误」且请求根本没发出去（#1011 review 实测）。反假绿下限钉这一次的实测值 24 / 25 / 60 / 6（页面 / script 块 / `.api(` 调用点 / `<script src>` 本地文件）：少一页、少一块脚本、少一处调用点、少一门 src 都单独判红，另加「`web/partials.js` 里传输实现必须仍在」；字符串 / 注释 / 块注释里的 `fetch(` 不算，`<script src>` 读不到也退 2，解析失败退 2。第三条判据（#969）是共享实现只有一份：页面的代码视图里出现 `navigator.clipboard` 或 `function toast(` ⇒ 判红（剪贴板只走 `A.copyText`、提示只走 `A.toast`；判据与 `fetch(` 同一个剥注释代码视图，写一条「不用 navigator.clipboard」的说明不会误报） | `make fe` + `make check-guard-manifest` |
| L17 | `scripts/check-agents.mjs` | #941：迁移规则有 3 份散文副本，其中 2 份的块数已经错（`DEVELOPMENT.md` 说「只有一块 baseline」、根 `AGENTS.md` 把块数写成散文断言，而真源是 `schema.sql` + `migrate.go` 的 `headVersion`）—— 照任一份做都不是「文档过时」而是真实的迁移事故：按旧编号追加块 → 与已有块撞号，`Open` 直接失败（新库老库都起不来）；认为「只有 baseline」→ 把新列写进 baseline，已记账的库收到 `ErrSchemaInvalid` | ①`schema.sql` 的 `-- +migration` 最大块号 == `migrate.go` 的 `headVersion`（解析不到即红，不允许「没看见事实」算通过）；②三份规范性文档不得出现字面量 `+migration <数字>`（占位符 `N` 放行）；判据带迁移上下文的块数散文（`迁移`/`migration`/`baseline`/`schema.sql` 后 12 字内的「当前/现在/目前 + 是/到 + 数字」）在**全仓** markdown 里都红，「本模块当前是 3 个测试入口」不算；③其余 markdown 的块号引用只查「这一块存在」，不比对 head —— 历史报告引用当时的块号是刻意留的边界。每份 markdown 只扫一遍（规范性文档不在 walk 里重复计）。行内 `agents-ref-ignore` 对①②③都生效 | `make check-agents`（`make ci`） |

| L19 | `scripts/check-globals.mjs` | #947：`internal/server` 的 poll 节流器是包级 `var pollG`，`var trustProxyHeaders` 又由 `NewApp` 写回 —— 测试只能靠「记得重置」或 `time.Sleep(2200ms)` 绕开它，失败形态是「先跑哪个用例决定后跑的结果」（`-shuffle` 必现）。收进实例后，同一个形态再加一份（新的包级限速器 / 配置开关）时 `make ci` 没有任何执行者会红 | 扫 `internal/server` 的 `*.go`（含 `_test.go`）；包级 `var` 满足任一即红：① 初始化式以 `&` / `new(` / `make(` 开头（共享可变单例）；② **同包任一非测试文件**的函数体里出现 `name = …`（声明在 a.go、写回在 b.go 同样命中，`trustProxyHeaders` 就是这个形态）。只读值放行：`errors.New` / `regexp.MustCompile` / 字面量表 / `embed.FS` / `sync.Pool`。例外写在声明行或上一行：`//nolint:global <理由正文明说>`，空理由判红。测试里 `old := knob; knob = 小值; t.Cleanup(还原)` 是局部覆盖，不算命中；包级 knob + 测试还原（`static.go:52` 的 `staticInlineMax`）①/② 都放行 —— 按字面执行「除 NewApp 与 const 外禁止包级 var」时本守卫只覆盖 ①/② 两种形态。`--self-test` 十组 fixture 红/绿双侧自证（含「声明与写回分两个文件」） | `make ci`（`make check-globals`） |
| L20 | `scripts/check-retired.mjs` + `.anotify/retired.json` | #961：退役一个功能要同步的面**没有可执行登记表** —— 唯一的清单是 `docs/reports/retire-push.md` 里的人肉表格 + 一段从未进任何 target 的 grep；`.gitignore`/`.dockerignore` 的旧文件名、负例测试、schema 的 legacy 判定清单全靠记忆维护，「已退役」还成了文档免检的通行证 | ①退役面是**数据文件**（不是文档）：`{kind, id, decision: V4-D<n>, at, allow[]}`，kind 取 `endpoint` / `field` / `scope` / `page` / `localePrefix` / `table` / `env` / `file`；②扫 Go / OpenAPI / web-src / web / locale / schema / e2e / ignore 与 env 面，命中一律不许落在该条目的 `allow` 之外；`env` 的 id 允许 `_` 续写（否则 `ANOTIFY_VAPID` 抓不到 `ANOTIFY_VAPID_PUBLIC_KEY` 这类真实变量名，登记项就是永远不命中的死条目；本表按完整变量名登记 `_PUBLIC_KEY`/`_PRIVATE_KEY`/`_SUBJECT`）；`page`/`file` 另有**存在性判据**：`git ls-files` 里重新出现该路径即红（光扫文本抓不到「把退役页面原样加回来、内容里不提它」）；③`allow` 每条必须带**理由 + 证人符号**（witness，如测试函数名）+ **钉住该文件的命中数 `hits`**：文件里已没有该 id、证人不见了、或命中数变了（新增一处就被一并放行是旧粒度）分别报 `RETIRED_ALLOW_STALE` / `RETIRED_ALLOW_DRIFT` —— 负例白名单不许变成永久豁免；证人必须**独立于 id**（拿 id 自身当证人，校验就退化成「命中在不在」）；④**整份 `.md` 都不在扫描面** —— `docs/`、`AGENTS.md`、`DEVELOPMENT.md`、`E2E_TESTING.md`、两份 README 一律不扫（文档面归 L10 管），所以把退役名写进 md 不会被抓，守卫面只覆盖代码 / 契约 / 夹具 / 配置；⑤反假绿：登记条目数、扫描文件数、locale 份数各有下限，登记表 kind/决策号/日期形态坏了直接退 2（`RETIRED_REGISTRY` 是登记表自身坏了，不是扫描命中，所以与 `RETIRED_LIVE` 的退出码 1 分开）；locale 解析失败报在文件上（`RETIRED_LOCALE_UNPARSABLE`），不栽给第一个前缀条目；每次运行打印「0 命中且 0 allow」的条目（退役后 0 命中是常态，列出来是为了核对 id 形状真能匹配）| `make ci` |
| L21 | `scripts/check-env-docs.mjs` | #943：`ANOTIFY_*` 有四张成员各不相等的清单（README / `DEVELOPMENT.md` / `.env.example` / `.env.compose.example`），`ANOTIFY_DB_MAX_CONNS`、`ANOTIFY_LEASE_TTL`、`ANOTIFY_LOG_LEVEL` 等在四份里一次都查不到；反方向同样在坏：`.env.compose.example` 教用户配 `ANOTIFY_PORT`，而服务端根本不读它（只有 `docker-compose.yml` 拿它做宿主端口映射），按默认改完之后容器内仍是 8080、`ANOTIFY_RP_ORIGIN` 与实际访问地址对不上，Passkey 注册直接失败。同一时期 README 把 `ANOTIFY_MAX_HOPS` / `ANOTIFY_TRACE_TASK_BUDGET` 写成「v4 不再消费」，实际它们是 A7 的生效刹车（`route.Router.checkBudget` 在源入口 / 能力 emit / 判决结局三条路径剪 `pruned/max_hops` / `pruned/budget`）；`ANOTIFY_STATS_INTERVAL_SEC` 则描述着一个装配时丢掉的开关 | `ENV_DOCS` 是唯一数据源，渲染进 README 的 `env-docs` 标记块（`make env-docs` 重写，手改即 `README_DRIFT`）。五条双向判据：① `internal/**` + `cmd/server/**` 里作为**完整字符串字面量**出现的 `ANOTIFY_*` 必须在表里或 `INJECTED`（每条带 why）；② 表里每行登记的出处（hub / compose / dev）必须真有人读 —— 白名单过期即红，这正是幽灵变量的形态；③ 三份 `.env*.example` 的未注释赋值必须在表里；④ `config.go` 的 `get("NAME", "字面量")` 默认值必须与「默认」列一致；⑤ 反方向：`scripts/dev.sh` / `scripts/mock.sh` / `docker-compose*.yml` / `Makefile` 里出现的名字也必须在表里或 `INJECTED` / `TOOLING` / `RETIRED`（带 why；`INJECTED` 与 `TOOLING` 过期即红）里 —— 只判「表 → 出处」会漏掉新加的旋钮（`ANOTIFY_DEV_PPROF_PORT` 就是被 compose 真读、却长期不在任何清单里的那一个）。退役旧名只能留在 `RETIRED` 台账（回到表里或又被代码读即 `RETIRED_LIVE`）；扫面低于下限（Go / 表格 / 模板 / dev 脚本 / compose / Makefile）退出 2。`--self-test` 14 组红/绿变异（compose 反方向、dev 反方向、退役复活、TOOLING 过期、README 手改、默认值漂移、扫面归零）| `make ci` + `make check-guard-selftest` |
| L22 | `scripts/check-doc-index.mjs` | #975：`docs/README.md` 是文档唯一入口，却漏了 `glossary.md` / `anode-cli.md` 两份真文档（新人不知道文案命名的真源，在 locale 里发明叫法直到被守卫拦下）；`CHANGELOG.md` 没有入口却在 `docs/contracts/v4/CONTRACT.md` §2 的所有权面里被称「CHANGELOG 说明」，成了「没有读者的第二部契约」；仓库根的 `g2-resume-evidence/`（三份 md，其中一份写着接口契约）零入链且被 `check-annotations` 的排除表显式跳过 —— 藏起来的文件既不被入口表承认、也不被 lint 校验，读者无法判断它是承诺还是记录 | ①扫描面是 `git ls-files`：顶层 `docs/*.md` 与 `CHANGELOG.md` 的每一份都必须在 README §3 的入口表里（markdown 链接解析成仓库相对路径后比对，行内代码 block 里提到不算）；②归档目录（`docs/reports/`、`docs/history/`、`docs/contracts/`）按脚本里的 `unlisted: <理由>` 登记：条目一份都没豁免（过期）或理由为空即红 —— 豁免是登记，不是通行证；③入口表里的链接必须解析（删/改一份文档而表里仍指着它 ⇒ 红，目录行下没有跟踪文件同判）；④反假绿：枚举到的文档数与入口表链接数各有下限，不足退 2（「绿」与「没扫到」不同形）。`--self-test` 七组红/绿变异（新增未登记 / CHANGELOG 无入口 / 死链 / 过期豁免 / 空理由 / 扫面塌了 / 目录行不存在）+ 四条纯函数断言。同批把 `g2-resume-evidence/` 归档到 `docs/history/`（并加上 `.md` 头部的历史快照标记），从 L5 的 `EXCLUDE_PREFIXES` 里删掉那条排除 | `make ci`（`make check-doc-index`）
@guard scripts/check-doc-index.mjs#DOC_INDEX_UNLISTED
@guard scripts/check-doc-index.mjs#DOC_INDEX_UNLISTED_STALE
@guard scripts/check-doc-index.mjs#DOC_INDEX_DEAD_LINK
| L23 | `scripts/check-agents.mjs` 的入口文档面 | #942：`DEVELOPMENT.md` 是「新 Agent 上手必读」，它用 `path:line` 精确指路，而这份文件不在任何守卫的扫描面内 —— 三条代码锚点（`internal/store/node.go:1533` / `:1602` / `:757`）全部指错（真实定义在 `nodeIneligibilityReason` / `NodeAvailabilityReason` / `FreeSlotsByNode`），且偏差都还落在文件的真实行范围内，所以「行范围校验」即便扩过来也会 100% 绿；错的锚点把人（和子 agent）带到看起来合理的错位置 | 扫面 = 入口必读文档（根 `AGENTS.md`、`DEVELOPMENT.md`、`E2E_TESTING.md`、`docs/README.md`、两份 README）；①`<file>.go:<行号>` 出现即红（行号不可复算），只许 `path#Symbol`；②`path#Symbol` 的文件必须存在，且该符号在文件里真有 `func`/`type`/`const`/`var` 定义（含 `const (` / `var (` / `type (` 分组内的成员：`Name Type = v`、`A, B = v`、`Name struct{}`）—— 写错符号名即红；③反假绿：`path#Symbol` 解析数归零即判据空转（红）。`--self-test` 每条 case 独立临时目录（共享 fixture 会让上一条的坏数据替下一条兜红）+ 断言规则码（`doc-line-anchor` / `doc-symbol-unresolved` / `doc-anchor-floor`）：把对应规则整块删掉，该条 case 必须自己变红。`docs/reports/`、`docs/history/`、`docs/contracts/` 与 `docs/lint-guards.md` 本身是定格记录，按文件粒度不在此面内 @guard scripts/check-agents.mjs#doc-line-anchor @count node scripts/check-agents.mjs | `make ci`（`make check-agents`） |
| L24 | `scripts/check-error-envelopes.mjs` + `internal/server/error-envelopes.json` | #1165：两套错误信封都是契约明文（auth 域 `{"error":…}` = `AuthError`，资源域 = `Status`），危险的不是并存而是**抄隔壁文件抄错**——编译通过、成功路径通过，错误分支的断言通常只看状态码，于是同一个 400 在两个端点有不同正文（`api_page.go` 的 `pageLimit` / `pageLimitPlain` 就是这条缝的化石）。原本没有任何机械判据回答「这个路由实际返回的 4xx 正文，与它 spec 声明的错误族一致吗」：`check_envelope.py` 的 E6 只校验 spec 内自洽，`openapi_parity_test.go` 只登记 `writeErr` ↔ `AuthError` 的形状，`api_contract` 只对少数路径断言了错误体 | ①静态：登记表逐文件声明 `family`（auth / status / nodeUpload = A1 动作文档），守卫扫 `writeErr(` / `writeAPIError(` / `writeStatus(` / `writeStatusDoc(` / `writeInternal(` / `writeReadJSONErr(` / `writeArtifactActionError(` 的**调用点与定义** —— 未登记的新文件、登记与实际不符、同一文件混用两族、登记了却零命中（文件删了/搬走/改名）、写出口函数体之外手拼 `map[string]string{"error"…}` 各自判红（只认这一个字面形状：`map[string]any{"error"…}` 与 `struct{… json:"error"}` 是已知边界，不进判据；`fn` 在顶格 `}` / `var|const|type|import` 处复位，写出口定义之后的包级手拼信封不会被当成函数体放过）；写出口定义消失、写出口重名、调用点总数低于下限（解析器归零）退 2，扫描面 61 个文件 653 个调用点。②`--self-test` 十四态，其中三条是对**真文件**做的变异（`auth_handlers.go` 的 `writeErr(` → `writeAPIError(`、`resource_task.go` 的 `writeAPIError(` → `writeErr(`、`handlers.go` 的 `writeErr` 定义之后插一行包级手拼信封），不靠内存 fixture；①号用例同时断言本仓当前真的绿 —— 违规一进来自测就红。落地即抓到一处真分叉：`resource_event_ingest.go` 的 500 曾走 `writeInternal`（auth 信封），资源端点已改回 `writeAPIError`。⑭ 走与 CLI 同一个报码函数，断言「判据自坏」时退出码 2 且打出具体规则码（此前只能人工反证）。运行期探针随后抓到第二处真分叉：`api/ingress.yaml` 把 events 入口的 401/403 声明成 `AuthError401/403`，而该端点没有认证中间件、handler 走 `writeStatus` —— spec 已改成 `Status401/403`（403 那条无探针也一并改对）。③运行时逐端点对账：`scripts/e2e/suites/api_contract.mjs` 从五份 spec 派生探针 —— 枚举含 `paths.<p>.$ref` → `components.pathItems` 的 operation（155 个，agent/events/ingress 三份各自持有同 path 的一个 method），声明了 401 且要求鉴权的 operation（134 个：129 条 `AuthError401` + 4 条 `Status401` + 1 条 `NodeUploadError401`）各打一次匿名请求（断言 401 + 正文是该端点**自己声明的**族），下限统计的是**实际执行且通过**的探针数（不是静态 `anonOps.length`）；再对 14 条写路径各打一次最小非法输入、**钉住该行的具体状态码并通过**（下限统计通过行数而非处理行数）（只断言 ≥400 会让「400 分支塌成 404/500」仍绿）；正文按 spec **声明的 schema** 校验 required / 未声明键 / enum，因此「在 spec 里给资源端点声明 `AuthError400`、实现仍返回 Status」当场红。纯判据单测 `scripts/e2e/envelopes.test.mjs`（含跨文件 `$ref`、oneOf、未声明状态码、规格变异四类） @count node scripts/check-error-envelopes.mjs | `make ci`（`make check-error-envelopes`）+ `make test-frontend`（纯判据单测） |
| L25 | `scripts/check-dom-contract.mjs` + `scripts/e2e/dom-selectors.json` + `scripts/e2e/dom-contract-allow.json` | #1178：e2e 用 409 条静态 `[data-*]` / `#id` 选择器定位页面，而「哪些 DOM 属性是契约」没有任何清单——`message.html` → `task.html` 改名（#1158）时 deeplink 的 301 与选择器只在分钟级 e2e 里才暴露；反过来废弃的 `data-testid` / `data-sec` 也没人清 | ①**清单是生成物**：扫 `scripts/e2e/**/*.mjs` 里 `locator` / `querySelector(All)` / `$(...)` 的**参数字符串**（注释与 `${}` 表达式不计），静态 token 写进 `dom-selectors.json`，与 e2e 实际引用不一致即红（双向：少登记、过期残留都红）；②**正向**：每个静态选择器必须在 `web-src/pages` + `web-src/layouts` + `web/*.js` 里至少命中一次；**`#id` 只认声明形态**（`id=` / `id:` / `.id =` / `setAttribute("id", …)` / 以 `+` 续接的字面量前缀，如 `"pb-value-" + key`），`getElementById("x")` 这类读取不算——否则删掉元素而脚本里还留着旧名字时守卫假绿（#1158 的实际事故面）；**`[data-x]` 查询形态与 `getAttribute("data-x")` 读取都不算属性声明**（属性名出现在标记 / props 键 / 模板串 / `dataset.*` / `setAttribute` 才算）。未命中即红并报 `deeplink.mjs:123 依赖 [data-task-id]`；③**豁免**：动态拼装（`[data-x="${y}"]`）与按「必须不存在」或页内助手函数拼装使用的选择器登记进 `dom-contract-allow.json`，每条带 `why`。**豁免面 = 选择器 kind + 引用类型**：`dynamic` 只放行同一 token 的动态引用（静态那条仍红），`unresolved` 才覆盖全部；同一 token 同时被 `[data-*]` 与 `#id` 引用时判 `ALLOW_UNREASONED`（一条豁免不许压两个面）；e2e 不再引用 / 页面已能解析 / 标动态却只剩静态引用 / 同一 token 登记两次 / `why` 不足 12 字 → 红；④**反向只 WARN**：页面的 `data-testid` / `data-sec` 值没有 e2e 引用即死钩子提示（先观察一版，不判红）；⑤抽取面下限（40 属性 / 200 id）与 `--self-test` 二十态（静态命中 / 缺失定位 / 动态豁免 / 过期豁免 / 反向过期 / 清单双向 / 缺理由 / 抽取器失明 / 注释不算引用 / 动态拼 id / 死钩子 WARN / 动态豁免不洗静态 / 跨 kind 歧义 / 重复豁免 / 非法 kind / schemaVersion / HTML 注释 / 声明形态 / `--update` 幂等 / 退出码）挡住「抽取器坏了与没有违规同形」；退出码 0 绿 / 1 违规 / 2 判据自坏（抽取面失明、清单或豁免的 schemaVersion 与形状不合法、文件解析失败） | `make fe` |
| L26 | `scripts/check-coverage.mjs` | #1170：`go test ./internal/store/...` 报 72.8%，但 `internal/store/v4test`（314 个用例、对 store 覆盖 46.7%）在默认口径下**整段不计入** —— 测试包对被测包的覆盖只在自己那份 profile 里，不合并就消失，于是同一个包能被引用成两个数；没有合并口径就没有可比的数字，也就没有包级下限 | 读 `-coverpkg=./internal/...` 的合并 profile（`make cover-report` 生成），按包算 covered/total 并打印表（含合计与低于 60% 的标记，`--files` 追加低覆盖文件）；判据是 `docs/coverage-baseline.json` 的**包级下限**：低于下限红、基线里的包从 profile 里消失红（删包/改名要显式 `--update`）、**覆盖率升高不红**（提升是目的，每加一条测试就改基线只会让人改数字）；**低于下限不足 `FLOOR_TOLERANCE_PCT`（0.5pp）只告警不判红** —— 实测两轮全量下 server 83.5/83.4、source 86.0/85.7、store 81.7/81.6，带 goroutine/计时器的用例会漏几个语句，按 0.1pp 精度判红就是抛硬币；`internal/inflight` 98.4→96.2 不是删测试 —— develop 合进来的不变量断言在 `assert.Enabled=false` 的构建里整段不可达（只有 `anotify_debug` 标签能跑到）；`--update` **拒绝**写下比旧下限更低的数字，并把本次 profile 里消失的包从基线删掉（逐条打印删除清单，删包/改名走这条路），`--allow-drop` 是显式逃生口并逐包打印；**基线文件不存在或 `packages` 为空要退 2**（判据缺失不是绿，首次落地用 `--update`）。profile 解析 / 分组 / 同一块取最大 count 合并 / 空 profile 退 2（口径写错不许当绿）/ 基线缺失、`--update` 拒绝下调与删除同步的退出码路径 / 十组 `--self-test`。两处口径细节写在 Makefile 里：没有测试文件的包不进 `go test` 目标列表（go1.25 在 `-coverpkg` 下会给它们打一个空覆盖二进制并报 `no such tool covdata`，整条命令 exit 1），`-skip` 只留给「判据是绝对耗时」的用例（插桩会把它拖出预算，那条判据与覆盖率无关、在 `make test` 里照旧跑） @count node scripts/check-coverage.mjs | `make cover-report`（CI 独立 `coverage` 作业，timeout 40；nightly / release） |
| L27 | `scripts/check-errcheck.mjs` + `scripts/errcheck-excludes.txt` | #1167：Go 静态检查只看 `go vet` / staticcheck SA*，两者都不看「返回值被丢弃」——实测非测试代码里大量 `_ =` / `_, _ =` 丢弃，其中 `internal/auth/stepup.go` 与 `internal/auth/webauthn.go` 的 passkey 签名计数写库失败被吞 ⇒ 注册/登录照样成功、签名计数器不再前进、clone detection **静默**降级（编译过、测试过、CI 绿）。同族：`api key` / 会话 `last_seen` 刷新失败与响应体写失败也无人记录 | ①`errcheck -blank -ignoretests -exclude scripts/errcheck-excludes.txt ./...` 零命中（`-blank` 把丢弃到 `_` 的返回值也纳入；`-ignoretests` 只看产品代码）；②排除表每条必须带 `why:` 与 `expires:`（YYYY-MM-DD）—— 缺一、日期坏、已过期、重复登记都判红；③**条目不再命中任何调用点也红**（逐条单独 `-exclude` 重跑：零命中 ⇒ 这条没人需要了，删掉它，别让它变成永久后门）；④反假绿：打印排除条目数与未排除的丢弃数，条目数低于下限退 2，`.bin/errcheck` 缺失按 `make tools` 装、装不上退 2（不是「跳过」）@guard scripts/check-errcheck.mjs#ERRCHECK_FINDINGS

### 1.1 本批顺带发现（真 bug，已修/待裁）

- **缺 i18n 键**（L2 首次运行即抓到，2 处）：
  - `web-src/pages/sources.html:946` 的 `t("save_failed")` 经页面内 `t = key => A.t("sources.v4."+key)` 前缀解析成 `sources.v4.save_failed`，**四份 locale 都没有** → toast 直接渲染裸 key；
  - `web/flograph.js:3548` 的 `tt("graph.silk_source", "源")` 四份 locale 都没有 → `tt()` 回退到中文默认值，**ja/es/en 用户看到中文「源」**（正是 `7dc2c260` 同型）。
  - 已各补 4 行翻译（复用同语言既有的 `save_failed` 口径），`make fe` 重新生成通过。
- **两处「测试退化」被 staticcheck 抓出来**（`SA4010`）：`api_page_test.go` 的 `liveIDs` 与
  `page_test.go` 的 `created` 都是「只 append、从未被读」——测试里建了 ground truth 却没有断言用它，
  于是「条数对」掩盖了「条不对」。已补回断言（不删变量），判据见 commit body。
- **0 条 `ORDER BY` 无唯一末键**（已登记进 `orderByKnownGapBudget = 0`，只许降）@count go test ./internal/store -run TestStoreOrderByTiebreak -v
  8 条历史缺口（`admin.go` 三条、`auth.go` 两条各覆盖一句 `created_at` 升/降、`deployment.go` 一条）在 #1171 全部补上唯一末键；数据层判据是 `internal/store/orderby_differential_test.go#TestOrderByLayoutDifferential`（同一份逻辑数据换插入序，结果序列必须不变）。
  例外是 Top 10 活跃用户：它的末键 `u.rowid` 本身就是插入序，换插入序结果按定义应当跟着变，数据层只能断言「12 行里哪 10 行进 Top 10」（`wantByLayout`），「去掉 `u.rowid` 必须红」由静态判据 `TestStoreOrderByTiebreak` 守（它的变异自证就钉在这条子句上）。
  `TestStoreOrderByGapBudgetDocMatches` 复算本文的数字：只改常量不改这里 → 红（#965）。
  历史：`admin.go ListUsersWithStats`（**与 1461f7e4 完全同形**：分页版早修、非分页版漏着）于 2026-11-18 补上 `, u.rowid`；
  #907 又给 `playbook.go` 补了 `deleted_at IS NULL`（软删行可与活行撞 `(name,version)`），再把实测缺口之外的历史松量收掉。

### 1.2 L5「注解即外键」首次体检结果（已修）

复算命令：`node scripts/check-annotations.mjs --report`（盘点模式，不判红）。首次全量体检把①坏引用、②过期指令、③谎报已接线这三类全扫了一遍，已全部处置：

- **过期指令**：`internal/version/version.go:16` 注释让人 `go run ./cmd/agent`（该目录已删除）→ 改成 `./cmd/anode`。
- **坏引用**：`cmd/agent`（v3 节点，已删除）/ `make demo-chain`（已退役）/ `scripts/e2e/suites/real_backend.mjs`（已删除）/ `make mountpoint`（把报错原文当成了目标名）—— 逐条改成「已删除/已退役」的历史提及，或改指向现存目标。
- **v3 设计文档**挂了 `frozen-doc:`（随 2026-11-19 设计文档整套移除，已不存在），
  冻结文档不再参与引用检查；**标记本身也被校验**：哪天引用全部解析了，标记会红（强迫删）。
- **谎报已接线**：`DEVELOPMENT.md` 把零调用点的 `scripts/v4-frontend.test.mjs` 称「回归测试」
  → 改成「尚未接线、手工跑、判据是失败集合与 base 逐条相同」，并把旁边的禁裸读 `AnotifyGraphs`
  那条改成带锚点的形式：`@guard scripts/check-graph-access.mjs#no-direct-graph-lib`。

收益就在这一条：**被引用方改规则码/删文件时，注解会立刻红，而不是安静地变成谎**。
棘轮基线写在脚本常量里（`CLAIM_UNBACKED_BASELINE` / `COUNT_UNMARKED_BASELINE`，带实测日期与命令），只许降。

**未接线的既有工具**（本批只登记，不改行为）：`scripts/ui-audit-mobile.mjs`（需站点+浏览器，属合并前手工门禁）。`scripts/v4-frontend.test.mjs` 已于 2026-11-25 清零并接进 `make ci`（`make test-frontend-v4`，全绿）—— 它曾以「未接线 + 基线红」状态继续腐烂，还长出静默假绿，是「带基线红的门禁不许进 CI」这条规则的反面教材。`scripts/check-contrast.mjs` 已接进 `make fe`。

### 1.3 L11 判据的三个易踩点（#476）

- **为什么必须真解析而不是 grep 一遍字符串**：节点页的读与写在**同一段脚本**里（`A.api(path + '/config')` 读、
  `write(path + '/config', body)` 写），所以 grep `'/config'` 会把读也算成违规；只 grep 写方法又会漏掉
  `write(nsPath(scope), …)` 这种「路径在 helper 里拼」的形态。判据因此分两层：先按**值**找出路径源，
  再只对**写调用点**求值 —— 读调用根本不进这个集合（`A.api(nsPath(x))` / `A.api(nsPath(x), { method: 'GET' })`
  两种读法在自测里都是绿的）。
- **为什么系统保留配置是例外而不是漏判**：`admin.html` 对系统保留期的 `PUT …/system/config` 是管理员单例，
  而它的 system YAML 是**只读**的（`…/system/yaml` 只有 GET）⇒ 那个 PUT 就是保留期的**唯一**写入口
  （服务端 `putSystemConfig`），收掉它等于删功能，且 #476 的范围是节点/命名空间 vars 的投影。
  例外实现成「后缀精确匹配 `/system/config`」：`…/system/nodes/x/config` 这类路径仍判红（自测里钉住了这条）。
- **反假绿**：页面数 / script 块数 / 写调用点数 / config 路径源数四个下限（任一为 0 即红），目录读不到退 2；
  输出单列一行「例外：识别为写调用并豁免 N 处」—— 否则「豁免」与「根本没扫到」同形。

接线：`make check-config-writes`（先 `--self-test` 再全扫）；它是 `make fe` 的依赖（排在
`check-wire-fields` 之后），自测与全扫在同一个 target（`make check-config-writes`），不再重复登记（自测清单见 §1 L15）。

变异口径（`--self-test`，本批落地时为 49 项断言）：红 9（源名调用 / 字面量 / 源名等于 / `fetch` + PATCH /
模板尾部 / URL 含 `//` / 写 helper 定义在另一个 script 块 / 例外不溢出）+ 绿 10（GET 两种形态 /
`path + '/yaml'` 的 PUT / `write(path + '/yaml')` / 第 3 参 `'GET'` / 注释里的写调用 / `<script src>` 块 /
系统配置的两种写法）+ 解析错误 2（括号不配平、字符串不闭合 ⇒ 退出码 2，不静默跳过）+ 下限 2 + 行号 1 +
变异自证 2（`'/yaml'` 改 `'/config'` 必转红、GET 改 PUT 必转红）。每条红断言**命中的是哪条规则**
（防碰巧被另一条规则抓到），每条绿断言写调用计数 > 0（证明扫描面非空）。

实测（本批）：对齐到清理前的页面（HEAD 的 `node.html` / `namespace.html`）时全扫红，逐条点名
`web-src/pages/node.html:550 → write(path + '/config', body) → config-literal-write` 与
`web-src/pages/namespace.html:156 → write(nsPath(saveScope), …) → config-source-write`；
lead 删掉这两条写路径后全扫转绿（23 页 / 32 个写调用点 / 1 处系统配置例外）。

## 2. Backlog（按性价比排序，未开工）

1. ~~**打码 fail-open 的一致性 property 测试**（#356，9 个 fix）~~ —— **已完成（PR #412 + #413）**：
   `internal/pkgspec/mask_consistency_property_test.go`（100 固定种子 / P1 两 walker 同判（含 param 粒度）/
   P2 无明文 / P3 顺序无关 + 覆盖账本）；它一上线就抓到 **GAP-1**：`spec.values` 用 `$ref` 藏 writeOnly 时
   明文进回执 → 已按 **fail-closed 整值打码**修掉（判据反转成 allowlist 语义，契约 §1.2 同步）。
   原始构想：判据：「`MaskValues` 打成 `***`」⇔「`refHitsWriteOnly` 同判」；随机生成含 `writeOnly`/`additionalProperties`/`prefixItems`/`items`/`type:[object,array]` 的 schema 对撞。一次性覆盖 6 个历史 fix，判据无启发式，误报≈0。
2. ~~**`openapi_parity_test.go:4329` 放开到 `in: header`**~~ —— **已完成（PR #412）**：双向对账 + 两张例外表过期即红 + `headerParamFloor` + 7 条变异子测试。实况：契约 7 条 header 全部已实现（`X-Anotify-Signature` 早已由 e897e015 落地），缺口是门禁本身。原始构想：（抓 #355：`X-Anotify-Signature` 验签在契约里、实现里不存在）。复用现成 `literals` 判据 + 白名单 + 过期即红。
3. ~~**dist 新鲜度守卫**~~ —— **已完成**：`scripts/dist-stamp.mjs`（`make fe` 末尾 `--write` 把输入面 sha256 写进
   `internal/server/dist/.source-stamp`；`--check` 重算并逐条列出变动/新增/删除，stamp 缺失、输入面解析为空、
   stamp 字段与 digests 不自洽一律判红）+ `make check-dist-fresh` + `scripts/e2e/run_all.sh` 前置 `--check`。
   **为什么陈旧就硬失败、不自动重建**：自动 `make fe` 会把「你忘了 `make fe`」这条缝隙重新变成静默 —— 重建后永远绿，
   人再也看不到「刚才验的那份是旧的」；而且每次 e2e 都要多付一次 sitegen + 指纹。硬失败把「忘了」换成一次
   带文件名与新旧指纹的显式报错，代价只有一次 `make fe`。
   原始构想：`make e2e` 前断言 `internal/server/dist` 含本次 `web-src` 指纹（`run_all.sh:31-43` 至今只在缺失时重建，已三次假绿）。
4. **白名单到期机制**：`KNOWN_DEAD`/`vocabWhitelist`/`bareMount405Exceptions` 等所有例外表必须带 `issue#`，缺即红（`vocabulary_test.go:303` 已有「白名单不许过期」的范本，缺的是统一执行）。
5. ~~**`go test -json` 断言 skip 集合为空**~~ —— **已由 #965 用默认 `t.Fatalf` 达成**：dist 缺失直接失败（`make test` 还先跑 `check-dist-fresh`），CI 里不设 `SKIP_DIST` ⇒ `t.Skip` 集合恒空，不必再解析 `-json`。
6. **`-shuffle=on`（每次跑）+ `-count=2`（nightly）**：全仓现在 `-shuffle` 0 处、`-count≥2` 0 处，所有 flake 都是人肉 `-count=40` 事后发现的。
7. **`check-wire-fields.mjs` 扩到 `web-src/pages/*.html`**：现只扫 4 个 js 文件，页面内联 179 处 `spec./st./status.` 无覆盖。**前置**：先把页面里的 `st`（局部 state）与 `st`（status）改名区分，否则误报爆炸。
8. **契约文本 ↔ SQL 一致性**（`189a57f3`：`api/auth.yaml` 写「id 破平局」而实现已改 rowid）。近似做法：文档里 backtick 包住的列名必须能在那份资源的 `ORDER BY` 里找到。
9. **CSS 覆盖/命中率的窄规则**：`env(safe-area-inset-*)` 所在属性禁止被无 `env` 的简写覆盖（`11120c23` 形态）；`@media` 档内的规则若声明了元素显示必须同时有档外默认态（`13addbdf` 形态）。全量级联分析误报高，只做这两条窄规则。
10. ~~**`check-wire-fields` 的 npm 依赖**~~ —— 已修（见 §0.1）：`ci.yml` 加 `npm install --no-save yaml@2`。
11. **退出码必须来自被测量的进程**：人工与后台命令同样是「判分口子」的重灾区 ——
    `make ci 2>&1 | tail -25` 的 `$?` 是 `tail` 的，实测把一次 `make: *** Error 2` 记成 exit 0
    （同族：`44184536` 删 `pass-warning`、`37bbef09` 里 `pageerror` 不进退出码、`check_contract.py:384` 的
    `go test -run` 匹配不到即 0）。规矩：跑门禁/后台任务一律 `set -o pipefail`，或
    `cmd > log 2>&1; echo EXIT=$?`；可机械化的一面是把 `scripts/**` 与文档代码块里
    「`| tail` / `| head` 且无 pipefail」的形态扫出来（`check-annotations.mjs` 的 `REF` 已能定位代码块，可复用）。
12. **脚本里「必须成功的步骤」不许吞子进程退出码**：`scripts/install-anode.sh` 的 `anode_install()`
    在提权分支里 `run_maybe_root … ; return 0`，把 `anode install` 的失败码清零 —— 于是失败后脚本
    继续 `enable/restart` 并报「已装好」、exit 0（契约要求退 2 且回滚旧服务）。它只在**非 root + 有 sudo**
    （GH runner）现形，本机 root 直跑走另一条分支 → 用例长期「本机绿、CI 红」。已修（2e51156b），
    并给夹具加了 `forcePrivileged` 强制走该分支（修前必红，负向对照已复核）。同族可扫：`cmd ; return 0`、
    `cmd || true`（清理路径允许，但必须写明理由）、以及 `| tail`/`| head` 取错退出码（见 #11）。
14. ~~**`U1000`（未使用符号）与风格类（S*/ST*）另立项**~~ —— **`U1000` 已完成（`chore/u1000-cleanup`）**：
    台账记 41 条（本条原先这么写的），本次在 `cd5f79b5` 上实测 **40** 条 —— 差的那条在前序改动里已消失，
    未逐条追溯；其中 11 条在**产品代码**（`fixedWindow.allow`、`nodeDecodeStrictJSON`、
    `scanCapability`、`checkCapabilityInNamespace`、`nsQueryer`、`nsRefIndex`…）、29 条在测试夹具。
    逐条判过：**全部是真死代码 —— 删 40 条，零条值得留抑制注释**（判据：`git grep` 复核 + 无 build tag/
    平台变体 + 无反射/脚本/文档引用）。现在 `make lint-go` 的检查面是 `-checks=SA*,U1000`，全仓 0 条，
    所以它只会点名**新**写下的死符号。
    为什么现在敢开——不对称：基线是 0 的检查不会重演 §0 第一类缝隙（恒红即无门禁）；当初不开正是因为那 41 条
    存量会让它长期红着。落地时做了变异自证：往任意包里加一个没人调的私有函数，`make lint-go` 立刻红并点名它。
    **真正的收获不是删掉的代码行数，而是两处「断言从没跑过」被暴露**：`internal/store/v4test/fixture_test.go`
    整套（6 个夹具构造器，零调用点）与 `internal/store/schema_baseline_test.go` 的 `baselineTables`/
    `baselineIndexes` 期望清单（配 5 件探针，同样零调用点 —— 而文件头一直声称「表集合 / 外键 / 索引 /
    唯一约束 / 主键」都被守）。后者的覆盖**现在真的不存在**：要么补成真断言，要么承认没有，不能在注释里假装有
    （§3.1）。同理，产品侧 `checkCapabilityInNamespace`（跨命名空间校验）零调用点并不构成 bug —— 隔离靠
    `WHERE namespace_id = ?` 的 SQL 作用域已成立；但它是「补丁式校验没接线」的活标本。
    `S*`/`ST*`（风格类）仍另立项：那是口味，不是可判定负债。
16. ~~**注解棘轮对「测试文档段」是噪音源**~~ —— **已完成（本轮）**：连续两批被批末校准（324→332→338），增量全部来自
    新测试文件里描述「这条测试查什么」的注释段（`openapi_parity_test.go` 的对账说明、
    `mask_consistency_property_test.go` 的不变量说明）。它们不是「无锚点的门禁声称」，而是门禁自身的规格。
    落地做法：文件头 `spec-doc: 理由` 标记（**仅代码文件**，语义与三条硬校验见 §3.1），整份跳过 claim 棘轮并单独记账，
    基线随之 **338 → 301**。原计划同批标的 `mask_consistency_property_test.go` 实测零条 claim 行，
    加标记会直接撞 `SPEC_DOC_STALE`，故未加（没声明就不给豁免）。
15. **「已知红」台账要自证仍然红**：把 CONTRACT 一类的基线红清单变成可执行断言 ——
    逐条重跑登记的命令，**某条其实已经绿了就红**（清单过期，必须删条目），同时新增红必须**不在**清单里。
    这样「基线红」就不会同时冒充两类掩体（掩盖新 bug / 误导判据）。范本：`openapi_parity_test.go` 的
    `bareMount405Exceptions` 过期即红、`vocabulary_test.go:303` 的「白名单不许过期」。

## 3. 注解即外键（为什么不要用「注释提醒」防呆）

本仓已经吃过太多次「注释当契约」的亏：

| 注释形式的承诺 | 实际发生了什么 |
|---|---|
| `resource_capability.go:716-719` 注释写「本域不查节点上报，所以不声称 stale（宁可少报，不伪造）」 | **契约缺口被写成了注释**，`capabilityNodeStale` 常量全文只出现 1 次（声明本身），stale 永不可达（`e16c2536` / #362） |
| `api/auth.yaml:1400` 散文写「id 破平局」 | 实现已改 `rowid`，**契约文本把修好的 bug 诱导回来**（`189a57f3`） |
| `#372` 文件头写「9 个宽度值 / 33 条内联」，残留 `767` 注释 | 实为 13/38，**反向诱导回退**（`30856f69`） |
| `web/ui.css` 注释称「已给控件让位」 | 实际被后置规则覆盖，390 + inset 34 仍是 8px（`11120c23`） |
| `DEVELOPMENT.md` 把 `v4-frontend.test.mjs` 称作「回归测试」 | 它**零调用点、且带 11 条基线红**，任何依赖它的保护都是软的 |

原因很直接：**注释没有执行者**。它的真伪无人复算，于是随时间只能变错；而 agent / 新人对注释的信任度
高于对代码的信任度，一份过期注释的杀伤力大于没有注释。

### 3.1 规则：注释只能回答「为什么」，不能回答「现在是什么」

| 类型 | 例子 | 处置 |
|---|---|---|
| 可判定的事实/约束 | 「不得裸读 `AnotifyGraphs`」「缺键会回退」「有 13 个宽度值」 | **改成可执行断言**（lint/test），注释里只留锚点 `@guard <脚本>#<规则码>` |
| 不可判定的意图 | 「为什么宁可少报也不伪造 stale」 | 保留，但必须挂**决策编号** `@decision V4-D1`，编号由 lint 校存在性 |
| 历史/废止物 | v3 设计文档里提到的已删脚本 | 文件头打 `frozen-doc: 理由`，**该标记自己也由 lint 校验仍需要**（引用全部解析成功即红，强迫删标记） |
| 检查文件自己的规格段 | 测试文件头写「这条测试查什么」（如 `openapi_parity_test.go` 的对账说明） | 代码文件头（四十行内）打 `spec-doc: 理由`（**仅代码文件**），整份跳过 claim 棘轮并单独记账；三条硬校验：① 必须真是测试/检查文件（Go `func Test…` / JS `test(`、`describe(`、`it(`），否则 `SPEC_DOC_NOT_TEST` 红；② 去掉标记行后必须仍有 claim 行，否则 `SPEC_DOC_STALE` 红；③ markdown 里写它无效（`SPEC_DOC_NOT_CODE` 红），文档类继续用 `frozen-doc` / `snapshot-doc` |

### 3.2 锚点格式（写进代码/文档即可，lint 校验）

```
@guard    scripts/check-css.mjs#NESTED_RULE     ← 脚本必须存在，且真的会抛这个规则码
@decision V4-D1                                  ← 决策编号必须在决策索引里找到（internal/decisions/decisions.go 或 docs/contracts/v4/CONTRACT.md §0）
@count    node scripts/check-contrast.mjs        ← 计数型断言必须附可重跑的命令
frozen-doc: v3 设计快照，不再随代码演进           ← 仅 markdown 前 40 行，且引用已全部解析时必红
spec-doc:  本文件是这条检查自己的规格说明         ← 仅代码文件（测试/检查文件）的文件头，整份跳过 claim 棘轮；
                                                   三条硬校验见 §3.1（不是免死金牌）
```

这样「注解」就从自由文本降级为**外键**：外键的引用完整性由 lint 检查，
被引用的脚本改规则名/被删时，锚点立刻红——**而不是安静地变成谎**。
对应的守卫见 §1 的 `scripts/check-annotations.mjs`。

### 3.3 新包的包注释：`PR_COMMENTS_ADDED` 的唯一形态窄口（#929）

`make lint-go`（L7）用 `go list -f '{{if not .Doc}}'` 要求**每个包**都有包注释；而包注释本身就是一行注释。
两条守卫都是现行的（2026-12-07 的「doc 也算」把它们钉在一起，`c1e3e8e3`），所以**任何新包**都必然
让「净新增注释 = 0」红——`#929` 把节点出站 HTTP/退避收敛成 `cmd/anode/internal/{httpclient,backoff}`
两个新包时撞上的就是这个结构性互斥。

维护者口径（PR #1002 第 2 轮 review 的选项 (a)）是**只对这一种形状开口**，边界写进判据而不是写在文档里：

| 放行（自测 ⑨） | 判红（自测逐条钉住） |
|---|---|
| 新增（`A`，含未跟踪）`.go` 文件的**首行** `// Package <name>` 单行注释，且**紧贴**下一行 `package <name>`（同名） | 包注释写第二行（⑩）、名字与 `package` 子句不符（⑪）、与 `package` 之间隔空行（⑫，`go doc` 也看不见它）、出现在**已存在文件**里（⑬）、以及任何其他注释（③④） |

不动基线、不改「doc 也算」的口径：`stripNewFilePackageDoc` 只作用于新增文件的首行，
已存在文件补包注释照旧 +1（⑬ 就是钉这一点的反例）。红/绿两侧由
`node scripts/check-pr-comments.mjs --self-test` 的 ⑨–⑬ 自证；判据本身坏了会先红，而不是静默放行。

## 4. 明确不做（不能机械化的）

- 作用域写宽导致桌面逐像素回归（`70ef5776`）：只能视觉基线，仓库无入库基线图。
- 有效命中被祖先 `overflow` 裁掉（`37fea2c4`/`c12bec80`）：`ui-audit-mobile.mjs` 已做 clip-aware，但必须真浏览器跑 ⇒ 合并前手工。
- 需求裁决反转（`9f0154c1`→`b6e3417c`→`e620272e`）：唯一止损是「裁决写进契约 + 显式标注覆盖了哪条旧决定」。
- 状态机 intent 由 reason 反推（#348/#349）：可做弱规则（派生函数必须收 intent 而非自由文本），实质靠判别性用例矩阵。
