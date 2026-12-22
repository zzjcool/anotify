# Anotify · 构建 / 测试 / 运行
# Go 依赖直连（不使用镜像代理）
export GOPROXY    := direct
export GOSUMDB    := sum.golang.org
export GOTOOLCHAIN := auto

PORT ?= 8080

# sitegen 的语言表（第一个是默认语言，输出到根；其余进 /{lang}/）。
# fe-clean 要用同一份语言表推语言目录，所以它只在这里写一次。
LANGS ?= zh-CN,en,ja,es
comma := ,
LANG_DIRS := $(filter-out zh-CN,$(subst $(comma), ,$(LANGS)))

# 构建版本元数据（契约 §1）：注入 server/devseed 的 internal/version，以及节点
# 二进制 anode 的 main.version / main.commit（两处变量不同源，必须由同一份构建事实注入）。
#
#   VERSION   语义化版本（缺省由 scripts/build-version.sh 从 git 推导；可 make VERSION=1.5.0 覆盖）
#   GIT_SHA   git short sha
#   BUILT_AT  构建时间（RFC3339，UTC）
#
# 这三个值与 `-X` 的拼法只有一份实现（`scripts/build-version.sh`，#960）：
# Makefile / Dockerfile / Dockerfile.anode / .github/workflows 全部消费它的输出。
# 各构建路径各自拼一份 -X 时，GHCR 官方镜像那条一个 build-arg 都没传 —— 镜像里
# anotify 与自带 anode 恒报 dev，isUniqueVersion 拒绝 dev 当升级目标，于是
# 「已是最新」永不命中、每次点升级都真的重启节点。
# linker 按**空格**拆参数，所以三个值一律不许带空白（脚本当场拒绝）。
VERSION ?= $(shell ./scripts/build-version.sh --field version)
GIT_SHA ?= $(shell ./scripts/build-version.sh --field git-sha)
# 必须 `:=`（一次求值）：`?=` 是递归展开，manifest 再展开一次拿到的就是几秒后的新时间，
# 与 -ldflags 注入的 BuiltAt 漂移，而 manifest 是发布对账的输入（#334 / #960 review）。
BUILT_AT := $(shell ./scripts/build-version.sh --field built-at)
BUILD_VERSION := $(or $(VERSION),dev)

# **节点与中枢必须报同一个版本串**：中枢拿 internal/version.String()（= Version+Commit）
# 当升级目标版本（internal/server/version_seam.go），节点用 main.version 在 hello 里上报
# 自己（cmd/anode/internal/app）；两者不等 → 「已是最新」永远判不出来，节点会被反复
# 升级。所以 anode 的 main.version 注入的是内部同一份 String() 形状的标签。
VERSION_LABEL := $(shell VERSION='$(VERSION)' GIT_SHA='$(GIT_SHA)' ./scripts/build-version.sh --field label)
VERSION_LDFLAGS := $(shell VERSION='$(VERSION)' GIT_SHA='$(GIT_SHA)' BUILT_AT='$(BUILT_AT)' ./scripts/build-version.sh --ldflags server)
ANODE_LDFLAGS := $(shell VERSION='$(VERSION)' GIT_SHA='$(GIT_SHA)' ./scripts/build-version.sh --ldflags anode)
ANOTIFYCTL_LDFLAGS := $(shell VERSION='$(VERSION)' GIT_SHA='$(GIT_SHA)' ./scripts/build-version.sh --ldflags anotifyctl)

# 节点二进制的输出名（与 scripts/install-anode.sh 下载的发布资产同名：anode）。
ANODE_OUT ?= anode

# 临时目录泄漏守卫（#326）：本机 /tmp 是 tmpfs，测试漏下的目录吃的是**内存**。
TMP_GUARD := node scripts/check-tmp-leaks.mjs

# #1175：反馈回路的长度要先有数字可比 —— `make test` 落一份 go test -json，
# 出表与预算判定在 `make timings`（上限真源 .anotify/timings-budget.json）。
TIMINGS_DIR ?= .ci-timings
TIMINGS_GO := $(TIMINGS_DIR)/go.json
TIMINGS_OUT := $(TIMINGS_DIR)/summary.json
NODE_TEST_TAP = node --test --test-reporter=spec --test-reporter-destination=stdout --test-reporter=tap --test-reporter-destination

.PHONY: help build build-server anode e2e-bins manifest fe dist contract fe-clean check-wire-fields check-agents agent-context check-makefile check-module-capabilities check-dom-contract sitegen api-bundles test anotifyctl test-repeat test-race test-property cover-report cover-update fuzz check-fuzz bench bench-dispatch bench-report run dev dev-local dev-env dev-up dev-down dev-reset dev-wipe dev-logs dev-seed dev-demo dev-sh dev-node dev-tunnel-setup dev-tunnel-quick doctor audit-mobile docker docker-anode docker-run up down push integration tunnel tunnel-url clean check-classes check-tailwind check-graph-access check-anode-skill check-anotifyctl-skill tmp-leak-guard check-reap tailwind ci mock mock-local fe-preview fe-preview-port check-css check-i18n-keys check-ui-copy check-contrast check-dist-fresh check-test-discipline check-no-raw-errors check-comment-density check-globals check-error-envelopes check-guard-selftest check-annotations check-release-injection check-doc-links check-doc-endpoints check-doc-index check-retired check-examples check-secrets check-config-writes check-raw-fetch check-yaml-doc check-doc-fields check-affected-map check-e2e-lock hooks lint-go lint-go-core agent-gate check-errcheck tools test-frontend test-frontend-v4 test-e2e-harness test-affected e2e e2e-parallel e2e-serial e2e-one e2e-quick e2e-affected plan-affected pr-ready check-pr-comments check-guard-manifest check-env-docs env-docs mutate mutate-diff check-mutation check-timings timings

help: ## 显示帮助
	@grep -E '^[a-zA-Z0-9_.-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

sitegen: check-classes check-tailwind check-graph-access ## 构建期静态站点生成：web-src/（layouts+pages+locales）→ web/*.html + i18n js
	go run ./cmd/sitegen -src web-src -out web -langs $(LANGS) $(if $(VERSION),-version '$(VERSION)',)

api-bundles: ## 重新生成 server 与 anotifyctl 的内嵌 OpenAPI bundle
	go run ./cmd/sitegen -src web-src -out web -langs $(LANGS) -openapi api -specbundle internal/server/runtime_specs_gen.go -anotifyctl-specbundle cmd/anotifyctl/api_specs_gen.go

check-classes: ## 前端死类守卫：校验 web-src 里每个 class 都落在设计系统 / Tailwind 工具类内（防自造未定义类）
	node scripts/check-classes.mjs

check-agents: ## 模块约定检查：AGENTS.md 的 path:line 引用 / 索引表 / 行数预算 / 迁移块号 / 入口文档 path#Symbol（防文档漂移）
	@node scripts/check-agents.mjs --self-test
	@node scripts/check-agents.mjs

agent-context: ## 重新生成 docs/agent-context.md（智能体上下文索引）
	@node scripts/check-agents.mjs --emit-context

# @guard scripts/check-makefile.mjs#PHONY_MISSING
# @guard scripts/check-makefile.mjs#HELP_HIDDEN
check-makefile: ## Makefile 结构：.PHONY 全覆盖 / 幽灵项 / make help 可见性 / 递归 make 引用 / 构建命令只一份
	@node scripts/check-makefile.mjs --self-test
	@node scripts/check-makefile.mjs

check-module-capabilities: ## 模块能力：单个 implement 能力与 triage 派发清单由 .anotify/modules.json 生成
	@node scripts/gen-module-capabilities.mjs --self-test
	@node scripts/gen-module-capabilities.mjs --check

check-wire-fields: ## 契约字段守卫：前端 model 读的 spec./status. 字段必须是服务端真的会发的
	@node scripts/check-wire-fields.mjs --self-test
	node scripts/check-wire-fields.mjs

# #1178：e2e 用 [data-*] / #id 定位页面，页面删一个属性没有任何静态反馈，只能在分钟级 e2e 里红。
# 清单由抽取器生成（scripts/e2e/dom-selectors.json），页面侧的缺席与清单腐烂都在 make fe 阶段判红。
# @guard scripts/check-dom-contract.mjs#SELECTOR_UNRESOLVED
# @guard scripts/check-dom-contract.mjs#MANIFEST_STALE
# @guard scripts/check-dom-contract.mjs#ALLOW_STALE
# @guard scripts/check-dom-contract.mjs#SCAN_TOO_SMALL
check-dom-contract: ## DOM 契约守卫：e2e 的 [data-*] / #id 选择器必须在页面/脚本里命中，清单与豁免不许腐烂（#1178）
	@node scripts/check-dom-contract.mjs --self-test
	node scripts/check-dom-contract.mjs

# #476：`/config` 降级成**读投影**（YAML 是唯一编辑面）。页面再出现 `PUT …/config`
# 就是同一份事实的第二条写路径 —— 运行期两边各自 200，只有用户看到的值对不上
# （docs/lint-guards.md §0 第 ⑤ 类缝隙）。唯一例外是系统保留期 `PUT /v1/system/config`：
# 它的 system YAML 只读，所以那个 PUT 是保留期的唯一写入口，收掉它等于删功能。
# @guard scripts/check-config-writes.mjs#config-literal-write
check-config-writes: ## 配置写路径守卫：web-src/pages 里对资源级 …/config 的写调用必须为 0（#476）
	@node scripts/check-config-writes.mjs --self-test
	@node scripts/check-config-writes.mjs

# #938：页面的传输语义只有一份（A.api）。裸 fetch( 把 Status.message 压成 "HTTP 400"、
# 并绕开首个 401 的跳转去抖（并发 401 重复写 location.href → net::ERR_ABORTED）。
# @guard scripts/check-raw-fetch.mjs#page-bare-fetch
check-raw-fetch: ## 裸 fetch 守卫：web-src/pages 只能走 A.api（要裸 Response 用 raw: true）
	@node scripts/check-raw-fetch.mjs --self-test
	@node scripts/check-raw-fetch.mjs

# #473：文档层只有一份实现。三条判据（脚本自测里每条都红/绿双侧自证过）：
#   ① 页面与页面级脚本不得声明 YAML 序列化器（转义/拼行/整份渲染都算）；
#   ② 页面不得自己拼文档文本（`'apiVersion: ' + …` 这种字面量拼装）；
#   ③ 前端 kind 表的字段顺序必须与 `internal/server` 的文档结构体一致 —— 前后端同一套
#      规则，服务端加一个文档字段而前端没跟上时立刻红，而不是等到「字段被静默丢掉」。
# @guard scripts/check-yaml-doc.mjs#kind-parity
check-yaml-doc: ## 文档层检查：页面不得自带 YAML 序列化器，且前端 kind 表与服务端文档结构体逐字段一致（#473）
	@node scripts/check-yaml-doc.mjs --self-test
	@node scripts/check-yaml-doc.mjs

check-graph-access: ## 图库访问守卫：画图页只能走 Anotify.graphLib()（防 defer 加载竞态回归）
	node scripts/check-graph-access.mjs

check-tailwind: ## 核对已提交的 web/tailwind.css 覆盖源码工具类（stdlib，不跑 Tailwind CLI）
	@node scripts/check-tailwind-css.mjs --self-test
	node scripts/check-tailwind-css.mjs

# ---- 从返工事故反推的四条守卫（docs/lint-guards.md）----
#
# 每个静态守卫都先跑 --self-test：守卫自己坏掉（判据失效、解析出 0 条）时"绿"与
# "没检查"同形，这类假绿在本仓反复出现过（例如丢两个 } 让 check-classes 结构性失明）。

check-css: ## CSS 结构守卫：括号配平 + 禁原生嵌套（fdba2013：丢两个 } 让整段 ui.css 被吞）
	node scripts/check-css.mjs --self-test
	node scripts/check-css.mjs

check-i18n-keys: ## i18n 键守卫：模板引用的 key 必须在 4 份 locale 里都有且集合一致（sitegen 缺键只 WARN）
	node scripts/check-i18n-keys.mjs --self-test
	node scripts/check-i18n-keys.mjs

check-ui-copy: ## 文案检查：用户可见文案（locale 值 + 页面文本节点）里不许出现开发过程叙述（迁移/工单号/v4/构建命令/对开发者喊话）
	@# 事故：`9ec8afff`（PR #447）节点页挂着「命名空间与系统配置不在这页…已迁到…」，
	@# 用户看到直接问「搞笑吧？你没有审核出来吗？」。check-i18n-keys 只验键在不在，
	@# 验不了「这条文案写得对不对」，所以任何旁白都能绿到生产。
	@# #458：扫描面从「只有 locale 值」扩到「页面模板的文本节点」—— 散文本来就会落在
	@# 页面上（当时的「写给维护者与排障者」就写在 docs 页的 <p> 里）。
	node scripts/check-ui-copy.mjs --self-test
	node scripts/check-ui-copy.mjs

check-contrast: ## 对比度守卫：tokens.css 双主题 48 对 WCAG 复算（#370/#371 打回点）
	node scripts/check-contrast.mjs

check-dist-fresh: ## dist 新鲜度与洁净度：源指纹必须一致，且不许有「源已不存在」的残留（陈旧/残留就判红，不自动重建）
	node scripts/dist-stamp.mjs --self-test
	node scripts/dist-stamp.mjs --check

check-test-discipline: ## 测试纪律棘轮：waitForTimeout/吞异常/t.Skip/time.Sleep/裸标签+.first()（超基线红，降基线也红）
	node scripts/check-test-discipline.mjs --self-test
	node scripts/check-test-discipline.mjs

check-globals: ## 全局可变状态检查：internal/server 的包级 var 只许是只读值（#947）
	node scripts/check-globals.mjs --self-test
	node scripts/check-globals.mjs

# @guard scripts/check-error-envelopes.mjs#FAMILY_MISMATCH
# @guard scripts/check-error-envelopes.mjs#UNREGISTERED_FILE
check-error-envelopes: ## 错误信封归属：每个 server 文件写哪族信封（auth/status/nodeUpload）必须登记且与调用点一致（#1165）
	node scripts/check-error-envelopes.mjs --self-test
	node scripts/check-error-envelopes.mjs

check-no-raw-errors: ## 错误响应脱敏：500/401 与信封 500 不回 err.Error()、adminErr 的 500 必带 cause（#624：库层原文只进日志）
	node scripts/check-no-raw-errors.mjs --self-test
	node scripts/check-no-raw-errors.mjs

check-comment-density: ## 注释/文档棘轮：目录与总量注释行冻结、单文件密度阈值、docs 面只许收缩（docs/lint-guards.md L12）
	node scripts/check-comment-density.mjs --self-test
	node scripts/check-comment-density.mjs

check-pr-comments: ## PR 净新增注释判据（AGENTS.md §3）
	node scripts/check-pr-comments.mjs --self-test
	node scripts/check-pr-comments.mjs

# @guard scripts/check-guards-manifest.mjs#GUARD_SELFTEST_DUPLICATE
# 自测清单只有一份（scripts/lib/guards.mjs）：每个自测只挂一个 target，写两遍会被元守卫判红。
check-guard-selftest: ## 守卫自测：拦"守卫自己静默不查了"（恒绿的门禁等于没有门禁）
	node scripts/lib/guards.mjs --run=check-guard-selftest

check-guard-manifest: ## 元守卫：每个守卫都有自测、都登记在同一份清单里，且自测在 make ci 里恰好跑一次（#937）
	@node scripts/check-guards-manifest.mjs --self-test
	@node scripts/check-guards-manifest.mjs

check-annotations: ## 注解即外键：文档/注释里的 scripts、make、npm 引用与 @guard/@decision 锚点必须解析（docs/lint-guards.md §3）
	node scripts/check-annotations.mjs --self-test
	node scripts/check-annotations.mjs
	node scripts/check-annotations.mjs --counts

check-release-injection: ## 发布通道（#960）：docker.yml 的 build-args 三件齐，版本注入只有一处定义
	node scripts/check-release-injection.mjs --self-test
	node scripts/check-release-injection.mjs

check-doc-links: ## 工作区引用：`.pi-orchestrator/` 已不入库，仓库里不许再有指向它的悬空文件引用
	node scripts/check-doc-links.mjs --self-test
	node scripts/check-doc-links.mjs

check-doc-index: ## 文档入口检查：docs/README §3 的入口表必须覆盖 docs 目录与 CHANGELOG（#975）
	node scripts/check-doc-index.mjs --self-test
	node scripts/check-doc-index.mjs

check-doc-endpoints: ## 文档端点检查：文档里的 /v1/<path> 必须存在于 api/*.yaml（#457：接入文档教已删除端点）
	node scripts/check-doc-endpoints.mjs --self-test
	node scripts/check-doc-endpoints.mjs

check-retired: ## 退役登记表：已退役的端点/字段/scope/页面/表/env 不许再出现（负例须带理由与证人）
	@# #961：退役面登记成数据（.anotify/retired.json）—— 漏删一处即判红，负例白名单过期也判红。
	node scripts/check-retired.mjs --self-test
	node scripts/check-retired.mjs

# @guard scripts/check-doc-fields.mjs#doc-field-extra
check-doc-fields: ## 文档字段表守卫：docs 的 #events 字段与必填标记取自 api/ingress.yaml 的 EventIngestRequest，Key 前缀取自 scopeLabel 的产出
	node scripts/check-doc-fields.mjs --self-test
	node scripts/check-doc-fields.mjs

# #943：ANOTIFY_* 曾有四张成员各不相同的表，好几个真变量在任何一份里都查不到，`.env.compose.example` 还教了
# 服务端不读的 ANOTIFY_PORT。一个变量名是否被读到、有没有默认值、写没写进唯一清单，
# 全都是没有执行者的事实 —— 现在两个方向都判（代码↔表、模板→表、dev 脚本/Makefile→表），白名单带 why、过期即红。
# @guard scripts/check-env-docs.mjs#CODE_UNDOCUMENTED
# @guard scripts/check-env-docs.mjs#DOC_STALE
# @guard scripts/check-env-docs.mjs#SCRIPT_UNDOCUMENTED
# @guard scripts/check-env-docs.mjs#RETIRED_LIVE
check-env-docs: ## 环境变量清单：代码读的 ANOTIFY_* / dev 脚本 / compose / README 表 / .env 模板一致（#943）
	node scripts/check-env-docs.mjs --self-test
	node scripts/check-env-docs.mjs

env-docs: ## 环境变量表重新生成：把 scripts/check-env-docs.mjs 的数据渲染进 README（改完运行）
	node scripts/check-env-docs.mjs --update

# 能力样例（#472）：examples/capabilities/*.yaml 是给用户抄的 run.workDir 实物，没有执行者复算
# 就只能随时间变错。这里复用 internal/artifact 的 Parse（经 go test），并在临时副本上做三处
# 变异（删 workDir / 删 requires.values / 删被引用的 params.project），每一处都必须失败。
check-examples: ## 能力样例检查：examples/capabilities/*.yaml 必须真过 artifact.Parse 且带 workDir（含变异自证）
	node scripts/check-examples.mjs --self-test
	node scripts/check-examples.mjs

check-affected-map: ## 改动选择的映射表自测：已知耦合必须选中、已知无关不许选中、删一行必须红、表不许腐烂
	node --test scripts/e2e/affected.test.mjs
	@# CI 上 e2e 的判定器（已知环境性失败清单 + 「清单外必须拦」的变异自测）
	node scripts/e2e/ci-e2e-verdict.mjs --self-test

check-e2e-lock: ## 机器级 e2e 锁自测（#529）：无争用 / 争用等待 / 超时 exit 75 / kill -9 恢复 / 逃生口 / 粒度
	@# 锁的失败模式是「静默降级成并发」——那正是随机假红的来源，所以八个方向都要有秒级用例钉住。
	@# 它用私有 TMPDIR，不碰本机真实 e2e 锁：`make ci` 与正在跑的 e2e 可以同时存在。
	bash scripts/e2e/lock_selftest.sh

test-frontend: ## 前端单测（node:test）：事件流字段映射（#456）+ YAML 文档层（#473）+ vars 表格行逻辑（#476）
	@# 为什么必须接进 ci：这页的事故是「页面读的字段名服务端从不发」，静态检查
	@# （check-classes / check-i18n-keys）和 e2e（只看端点 200 + 数组）当时都通过了，
	@# 只有真的把一条事件送进渲染路径才会失败。
	@mkdir -p $(TIMINGS_DIR)
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-admin-messages.tap scripts/admin-messages.test.mjs
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-e2e-envelopes.tap scripts/e2e/envelopes.test.mjs
	@# #473：文档层的转义/字段顺序/空集合/省略规则 + 「读 → 表单编辑 → 写 → 再读」字段保真，
	@# 并把「换回页面各自拼一份」写成同一份测试里的变异自证（旧实现必须让保真判据红）。
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-yamldoc.tap scripts/yamldoc.test.mjs
	@# #906：playbook 页的包文档解析器 —— 它 2026-11-26 起把合法折行标量判成
	@# 「unexpected indentation at line 27」，整个 playbook 页打不开，而服务端 install 一直 200。
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-playbook-yaml.tap scripts/playbook-yaml.test.mjs
	@# #476：表格的行聚合 / 「缺但被要求」判据（含变异自证）。
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-vars-table.tap scripts/vars-table.test.mjs
	@# #631：命名空间列表的阻塞清单 / 清理目标 / 范围自愈（含变异自证）。
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-namespace-list.tap scripts/namespace-list.test.mjs
	@# #649：指纹脚本的真磁盘 prune —— 残留消失、其它阶段产物保留、写盘集与 dist-stamp 的期望集相等。
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-hash.tap scripts/hash.test.mjs
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-v4-causes.tap scripts/v4-causes.test.mjs
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-source-preset.tap scripts/source-preset.test.mjs

# 页面控制器的回归面（2026-11-25 清零基线红后接进 ci）。
# 跑真实页面内联脚本（vm + 记录型 DOM + 真 mock）：命名空间 CAS/ABA、链路图底图语义、
# node YAML 写入口、错误分级、注册表唯一性。go 单测与静态检查都看不见这些面；
# 未接线期间它烂过一轮，还长出三处静默假绿（自动造节点让「不存在」断言恒真）。
test-frontend-v4: ## 前端页面控制器单测（scripts/v4-frontend.test.mjs）
	@mkdir -p $(TIMINGS_DIR)
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-v4-frontend.tap scripts/v4-frontend.test.mjs

test-e2e-harness: ## e2e 共享 harness 单测（scripts/e2e/goto_stable.test.mjs；独立进程，不与 harness_selftest 同进程）
	@mkdir -p $(TIMINGS_DIR)
	$(NODE_TEST_TAP)=$(TIMINGS_DIR)/node-e2e-goto-stable.tap scripts/e2e/goto_stable.test.mjs

# GitHub 上那条 `GitGuardian Security Checks` 是**服务端 App**：推上去之后才扫 PR diff。
# 本地这一道才是推之前的防线；它同时也盯「被跟踪的 .env / *.pem / *.key」。
check-secrets: ## 秘密守卫：私钥块 / 供应商密钥形状 / 本仓令牌形状 / 被跟踪的 .env 文件
	node scripts/check-secrets.mjs --self-test
	node scripts/check-secrets.mjs --staged
	node scripts/check-secrets.mjs

hooks: ## 安装本地 git 钩子：pre-commit 跑 check-secrets --staged（不覆盖别人的钩子）
	@mkdir -p .git/hooks
	@if [ -f .git/hooks/pre-commit ] && ! grep -q "check-secrets.mjs" .git/hooks/pre-commit; then \
		printf '%s\n' "✗ .git/hooks/pre-commit 已存在且不是本仓的钩子，拒绝覆盖：" "  $$(head -1 .git/hooks/pre-commit)" "  要合并就手工在它里加一行：node scripts/check-secrets.mjs --staged"; \
		exit 1; \
	fi
	@printf '%s\n' '#!/bin/sh' \
		'# 由 `make hooks` 安装：提交前扫暂存区里的秘密。' \
		'# 为什么本地还要一道：GitHub 上的 GitGuardian 是推上去之后才扫（服务端 App）。' \
		'exec node scripts/check-secrets.mjs --staged' > .git/hooks/pre-commit
	@chmod +x .git/hooks/pre-commit
	@echo "✅ 已安装 .git/hooks/pre-commit → node scripts/check-secrets.mjs --staged"

tailwind: ## 重新生成 web/tailwind.css（改了工具类后执行；需要 npm install）
	node scripts/build-tailwind.mjs

fe: check-classes check-wire-fields check-dom-contract check-config-writes check-raw-fetch check-css check-i18n-keys check-ui-copy check-contrast sitegen ## 前端指纹：sitegen 生成 web/ 后 → internal/server/dist/（content-hash + 引用改写，供 embed）
	node scripts/hash.mjs web internal/server/dist
	@# 产物指纹落好之后记下输入面指纹（dist/.source-stamp）：e2e 前置据此判定 dist 是否陈旧。
	node scripts/dist-stamp.mjs --write

dist: fe ## 同 fe（生成 embed 产物）

# 生成物不是一次性的：web/*.html 与 internal/server/dist/ 都是 gitignore 的产物，
# 只写不删就会留下「源已删、产物还在」的死页面，再被 go:embed 编进二进制（#649）。
# 日常自愈是 fe 里的 prune（只删本轮没产出的文件）；fe-clean 是整份重置的显式入口
# （换分支 / 改 -langs 之后本地与源对不上，或想从零核对时用）。
fe-clean: ## 清掉前端生成物（web/*.html + 语言目录 + i18n js + dist），下次 make fe 从零重建
	rm -rf web/*.html $(addprefix web/,$(LANG_DIRS)) web/i18n.*.js internal/server/dist
	@echo "✅ 已清掉前端生成物（web-src/ 与 web/ 里手写的源文件不受影响）"

# 默认 go build / go run 不嵌入 dist（开发期 ANOTIFY_STATIC 即可编译）。
# 生产单二进制加 -tags embeddist，且依赖本目标先跑的 fe。
# v4 产品二进制：中枢 anotify（server，内嵌前端）、节点 anode 与操作 CLI anotifyctl。
# VERSION_LDFLAGS / ANODE_LDFLAGS / ANOTIFYCTL_LDFLAGS 共用同一份构建事实（版本 + commit）。
# 构建命令行只有这一份（#936）：`make build` / `make ci` / e2e 都走这里的 define，
# 输出目录由参数给。各抄一份时会分叉 —— e2e 那份就曾不带 ldflags，版本恒为 dev（#960）。
E2E_BIN_DIR ?= .e2e-bin
# @guard scripts/check-makefile.mjs#BUILD_DUP
define build_server
	go build -trimpath -ldflags="-s -w $(VERSION_LDFLAGS)" -tags embeddist -o $(1)/anotify ./cmd/server
endef
define build_devseed
	go build -trimpath -ldflags="-s -w $(VERSION_LDFLAGS)" -o $(1)/devseed ./cmd/devseed
endef
define build_anode
	go build -trimpath -ldflags="-s -w $(ANODE_LDFLAGS)" -o $(1)/$(ANODE_OUT) ./cmd/anode
endef
define build_anotifyctl
	go build -trimpath -ldflags="-s -w $(ANOTIFYCTL_LDFLAGS)" -o $(1)/anotifyctl ./cmd/anotifyctl
endef

# 顺序 recipe 而不是同级前置（#936）：并行构建时同级前置会在 fe 产出 dist 之前起 build-server。
build: fe ## 构建生产二进制：anotify（server，内嵌指纹前端）+ anode（节点）+ anotifyctl
	$(MAKE) --no-print-directory build-server anode anotifyctl
	@echo "✅ anotify + $(ANODE_OUT) + anotifyctl 已构建（$(VERSION_LABEL)）"

build-server: ## 只构建中枢二进制 anotify（不跑 fe —— ci 自己会跑 fe）
	$(call build_server,.)

# anode 单独一个目标：它跑在**用户机器**上，不该为了它去构建前端产物（make build 会跑 fe）。
# 中枢镜像把它当作升级源（GET /v1/node/binary，契约 agent.yaml）发给节点，所以必须带
# 同一份版本信息——否则节点升级上来以后 hello 里报的还是 dev，控制台永远显示「过期」。
anode: ## 构建节点二进制 anode（带版本信息；输出名 ANODE_OUT，缺省 ./anode）
	$(call build_anode,.)

anotifyctl: ## 构建操作 CLI anotifyctl（带版本信息；输出 ./anotifyctl）
	$(call build_anotifyctl,.)

e2e-bins: ## 把 e2e 要的四个二进制建到 .e2e-bin（供 scripts/e2e/run_all.sh 调用；命令仍只有上面一份）
	@test -d internal/server/dist || { echo "✗ e2e-bins 需要前端产物 internal/server/dist（-tags embeddist 的 //go:embed all:dist）—— 先跑 make fe"; exit 1; }
	$(call build_server,$(E2E_BIN_DIR))
	$(call build_devseed,$(E2E_BIN_DIR))
	$(call build_anode,$(E2E_BIN_DIR))
	$(call build_anotifyctl,$(E2E_BIN_DIR))

# 产物对账：issue #334 要求「make build 产物 manifest 可对账」——二进制 sha256、
# git sha、五份 spec 的合并 hash、前端指纹（dist/manifest.json）各一行，便于和
# 随发布记录比对（对账口径以本 target 的输出为准，不再另存清单文档）。
manifest: build ## 打印构建产物对账信息（二进制 sha256 / 版本 / git sha / spec hash / 前端指纹）
	@echo "version:  $(VERSION_LABEL)"
	@echo "git:      $(GIT_SHA)"
	@echo "built_at: $(BUILT_AT)"
	@sha256sum anotify $(ANODE_OUT) anotifyctl
	@printf 'spec:     %s  (api/*.yaml)\n' "$$(cat api/*.yaml | sha256sum | cut -d' ' -f1)"
	@printf 'fe:       %s  (internal/server/dist/manifest.json)\n' "$$(sha256sum internal/server/dist/manifest.json | cut -d' ' -f1)"

test: ## 运行全部单元测试（前置 dist 新鲜度；缺产物/陈旧即红，SKIP_DIST=1 显式跳过；落 .ci-timings/go.json 并出耗时表）
	@if [ "$$SKIP_DIST" = "1" ]; then echo "⚠️  SKIP_DIST=1：跳过 dist 新鲜度前置（产物级守卫会跳过并打印缺了什么）"; else $(MAKE) --no-print-directory check-dist-fresh; fi
	@mkdir -p $(TIMINGS_DIR)
	@go test ./... -count=1 -shuffle=on -json > $(TIMINGS_GO); node scripts/check-ci-timings.mjs --go-log $(TIMINGS_GO)

# 一次性出表 + 预算判定：`make test` 只保证 go 侧数字落盘，这里把 node 单测的 TAP 也合进来，
# 并把这次的 summary 轮转成下一份对比基准（.ci-timings/summary.json.prev）。
timings: ## 汇总耗时（每包 + 最慢用例 + 预算判定 + 与上一份对比），写 .ci-timings/summary.json
	node scripts/check-ci-timings.mjs --go-log $(TIMINGS_GO) --out $(TIMINGS_OUT) $(if $(wildcard $(TIMINGS_DIR)/node-*.tap),--node-logs $(wildcard $(TIMINGS_DIR)/node-*.tap),)

check-timings: ## 耗时判据自测：解析 / 预算 / top-N / 差异表的红绿双侧
	@node scripts/check-ci-timings.mjs --self-test

# 为什么 `make test` 也带 shuffle：Go 默认**固定**测试顺序，于是「用例 A 污染的全局
# 状态只有 B 才看得见」这类顺序耦合在固定顺序下永远不会暴露。
#
# 曾经因为 `internal/ws` 有一条时钟型 flake（TestRehelloUnknownBusyDoesNotRelease）
# 先把 shuffle 收窄到 test-repeat：随机红的入口不如没有。那条已修成「同一条节点事实
# 只用一个采样点」（hub.applyInstances → store.UpsertInstancesAt；钉死用例在
# internal/ws/rehello_clock_test.go），`internal/ws` 在 -shuffle=on -count=100 下
# 0 失败，于是 shuffle 抬回 `make test`。
#
# shuffle 失败时 go test 会把种子打在 `-test.shuffle <seed>` 那行，用它可原样复现。
test-repeat: ## 合并前/夜间用：go test ./... -shuffle=on -count=2，专治与执行顺序相关的 flake
	go test ./... -shuffle=on -count=2

test-race: ## 竞态检测：先证明检测器是活的，再用 -race 跑 goroutine 密集包（nightly，不进 PR）
	@sh scripts/test-race-detector.sh
	go test -race -timeout 20m ./internal/ws/... ./cmd/anode/internal/runner/... ./internal/resultspool/... ./internal/source/... -count=1

# 覆盖率口径（#1170）：`go test ./internal/store/...` 只统计「本包测试覆盖本包非测试文件」，v4test 这类
# 测试包对被测包的覆盖在默认口径下整段消失（store 单跑 72.8%、漏掉 v4test 的 46.7%）。
# -coverpkg 把跨包覆盖合进一份 profile，scripts/check-coverage.mjs 按包打印并按包级下限判红（只许升）。
COVER_PROFILE ?= $${TMPDIR:-/tmp}/anotify-coverage.cover
cover-report: ## 覆盖率（-coverpkg 合并口径 + 包级下限，nightly）：按包打印真实数字并判红
	@# 只把「有测试文件的包」交给 go test：没有测试文件的包在 -coverpkg 下会去打一个空的覆盖
	@# 测试二进制，go1.25 在那种形态上报 "no such tool covdata" 然后整条命令 exit 1。
	@# 它们的覆盖由 import 它们的那些包提供，不进目标列表不影响数字。
	@# -skip 只留给「判据是绝对耗时」的用例：覆盖率的插桩会把它拖到预算之外（实测 55ms > 25ms），
	@# 那条用例的判据（#953 保留期删除的成本）与覆盖率无关，在 make test 里照旧跑。
	@pkgs=$$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./internal/... ./cmd/...); \
	go test $$pkgs -count=1 -skip 'TestDeleteExpiredEventsSteadyStateCost' -covermode=count -coverpkg=./internal/... -coverprofile=$(COVER_PROFILE)
	node scripts/check-coverage.mjs --files $(COVER_PROFILE)

cover-update: ## 覆盖率下限落地（只许上调）：把上一次 cover-report 的 profile 写进 docs/coverage-baseline.json
	node scripts/check-coverage.mjs --update $(COVER_PROFILE)

test-property: ## 属性测试加深（nightly）：-rapid.checks=1000 跑分页/ORDER BY/CAS/幂等/cron 性质（PR 上是 rapid 默认 100）
	go test -timeout 40m -count=1 -run 'Property|Differential|CAS|ResourceVersion|Emit|Cron' ./internal/store/ ./internal/server/ ./internal/sourcespec/ -rapid.checks=1000

FUZZ_TARGETS ?= ./internal/protocol:FuzzProtocolDecode ./internal/protocol:FuzzArtifactPathHeader ./internal/sourcespec:FuzzParseCron ./internal/sourcespec:FuzzParsePointer ./internal/pkgspec:FuzzPlaybookParse ./internal/yamldoc:FuzzYAMLDecode ./internal/schema:FuzzParseParams
FUZZTIME ?= 60s

fuzz: ## fuzz：每个登记目标跑 FUZZTIME（默认 60s，nightly；crasher 落 testdata/fuzz/，PR 只重放语料）
	@set -e; start=$$(date +%s); \
	for spec in $(FUZZ_TARGETS); do \
	  pkg=$${spec%%:*}; name=$${spec##*:}; \
	  echo "== fuzz $$name ($$pkg) -fuzztime=$(FUZZTIME)"; \
	  go test "$$pkg" -run "^$$name$$" -fuzz "^$$name$$" -fuzztime=$(FUZZTIME); \
	done; \
	echo "✅ fuzz 完成：$$(( $$(date +%s) - start ))s"

check-fuzz: ## fuzz 接线检查：目标 / 语料 / Makefile / nightly 工作流四处同时成立（#1169）
	@node scripts/check-fuzz.mjs --self-test
	@node scripts/check-fuzz.mjs

# #1172：变异测试回答「断言抓得住吗」，覆盖率回答不了。登记包的变异体数量是
# lease 98 / route 503 / store 7180，全量跑一次是小时级，所以每轮只抽 MUTATION_MAX 个
# @count go run ./cmd/mutate -dry-run -max $(MUTATION_MAX) $(MUTATION_PACKAGES)
# （等距抽样，跨文件分布；抽到的集合由抽样规模完全决定，因此分数可复现；
# 基线里某个包可以用 "sample" 抬高自己的抽样规模——lease 的删语句变异大多不可编译，
# 抽样 8 只剩三条进分母，所以它抽 32）。MUTATION_JOBS 只影响墙钟：每个变异体各自 parse，
# jobs=4 与 jobs=1 的存活清单逐条相同（cmd/mutate 的并发用例对照）。
# 分数与存活清单落在 mutation-report.json；低于 .anotify/mutation-baseline.json 的
# minScore / maxSurvivors 即判红 —— 棘轮只能往上抬。
MUTATION_PACKAGES ?= ./internal/lease ./internal/route ./internal/store
MUTATION_MAX ?= 8
MUTATION_JOBS ?= 4

# @guard scripts/check-mutation.mjs#MUTATION_MAKE_MISMATCH
# @guard scripts/check-mutation.mjs#MUTATION_ARTIFACT_MISMATCH
mutate: ## 变异测试（nightly）：登记包抽样注入变异并跑该包测试，低于基线分即红
	go run ./cmd/mutate -pkgs "$(MUTATION_PACKAGES)" -max $(MUTATION_MAX) -jobs $(MUTATION_JOBS) -out mutation-report.json

mutate-diff: ## 变异测试（局部）：只跑 BASE 以来改过的登记包（BASE 缺省 origin/develop）
	go run ./cmd/mutate -pkgs "$(MUTATION_PACKAGES)" -diff $(or $(BASE),origin/develop) -max $(MUTATION_MAX) -jobs $(MUTATION_JOBS) -out mutation-report.json

# @guard scripts/check-mutation.mjs#MUTATION_CI_UNWIRED
# @guard scripts/check-mutation.mjs#MUTATION_OPERATOR_DRIFT
check-mutation: ## 变异测试接线检查：基线 / Makefile / nightly 工作流 / 算子 / artifact 五处一致（#1172）
	@node scripts/check-mutation.mjs --self-test
	node scripts/check-mutation.mjs

# contract: 契约 §9 的静态断言。这几条不依赖运行期，放在 CI 里最快。
#
# A2（I1）：schema 里不得出现可执行的命令/脚本概念
# A4（I3）：kind 是推导量，**不得**落库
# A5（I1）：中枢侧任何包不得 import os/exec —— 执行只发生在节点
# A6（I1）：artifacts / deployments 必须有 digest 列（内容寻址）
# A7（I1）：cmd/agent 不得触碰 node_capabilities（归属只能由部署派生）
# openapi：path/security 由 check_openapi.py 查；**字段级**（Go json tag ↔ schema
# properties，双向）由 internal/server/openapi_parity_test.go 查（见本 target 的注释）。
contract: ## CONTRACT.md §9 的静态不变量断言（A2/A4/A5/A6/A7）+ openapi 与 mux 一致性 + openapi 字段级核对
	@set -e; \
	if grep -riE 'argv|shell|script' internal/store/schema.sql >/dev/null; then \
		echo "❌ A2 失败：schema.sql 里出现 argv/shell/script（不变量 I1）"; \
		grep -riE 'argv|shell|script' internal/store/schema.sql; \
		exit 1; \
	fi
	@python3 scripts/check_contract.py
	@python3 scripts/check_openapi.py
	@# 字段级核对（Capability Spec v3 §7 P6）：check_openapi.py 只查 path 与 security，
	@# schema 与 Go 结构体的双向核对在 Go 测试里（要拿 reflect 读 json tag）。
	@# 放在 contract 而不是只靠 ci 的 test 阶段：PR 里最快的那道门就能当场回答
	@# 「我加的这个字段声明了吗」——否则它要等到几分钟后的全量 test 才红。
	@go test ./internal/server/ -run TestOpenAPIParity -count=1
	@# 节点是独立产品（契约 I1）：它必须真的编得过，而不是靠 import 图偶然成立。
	@go build -o /dev/null ./cmd/anode
	@echo "✅ 契约静态断言（A2/A4/A5/A6/A7 + openapi 一致性 + 字段级核对 + anode 可编译）通过"

# 节点 CLI 的可发现面（#334，v3 #317 的等价迁移）：v4 的节点产品是 anode（serve/install/emit），
# 没有内嵌 skill.md，于是「手册 ↔ 真二进制」的对账落在 docs/anode-cli.md 与
# scripts/install-anode.sh 上：
#   · 手册代码块里的每个 `anode <sub>` 与 `--flag` 必须能在**真二进制**的 -h 里找到
#     （不 grep 源码：flag 的注册形状会重构，-h 才是用户/脚本看到的那份事实）；
#   · `--version` 的单行 JSON 必须与注入值一致，且 install-anode.sh 的版本校验吃得下；
#   · 边界：anode 只依赖 internal/protocol + internal/artifact + internal/schema，不 import 中枢包、不开数据库。
# 故意写错一个 flag → 这里红。
check-anode-skill: ## 校验 anode CLI 与 docs/anode-cli.md / install-anode.sh 一致（防漂移）
	@python3 scripts/check_anode_skill.py

check-anotifyctl-skill: ## 校验 anotifyctl CLI 与 docs/anotifyctl-cli.md / skill 指南一致（防漂移）
	@node scripts/check-anotifyctl-skill.mjs --self-test
	@node scripts/check-anotifyctl-skill.mjs

# 临时目录泄漏守卫（#326）：本机 /tmp 是 tmpfs，测试漏下的目录吃的是**内存**。
# 这里只跑「不执行被测代码」的部分（毫秒级）：
#   · --self-test：守卫自己的红/绿/透传自测（守卫坏了要立刻红，而不是假绿）
#   · --lint：静态拦截 e2e 里的裸 mkdtempSync（新套件不许绕过 H.mkdtempTmp）
# 动态守卫（包住 $(MAKE) test）放在 ci 里，避免把单测再跑一遍。
tmp-leak-guard: ## 临时目录泄漏守卫：自测 + 静态检查（毫秒级）
	$(TMP_GUARD) --self-test
	$(TMP_GUARD) --lint

# 节点自清理（issue-fix nightly 的 reap 步骤）：/tmp 是 tmpfs，被 SIGKILL 的 nightly
# 留下的 go-build* / Test* / anotify-* 吃的是内存，且会让下一次更容易被 kill。
# 判据本身要有执行者：fixture 沙箱里真 git init + commit，把「该删 / 不该删」两侧都跑一遍。
check-reap: ## 节点自清理脚本（scripts/reap-node.sh）：fixture 沙箱真跑 git，dry-run 与 --apply 两侧
	bash scripts/reap-node.selftest.sh

# Go 静态门禁（docs/lint-guards.md §1 的 L7）：把「AGENTS.md 写了但从没人查」的两条纪律
# 变成可执行断言（gofmt / 包注释），再用 staticcheck 兜住真正确性类问题
# （nil 解引用、无效 break、append 结果丢弃、误用 deprecated API…）。
#
# 检查面是 SA* + U1000。U1000（未使用符号）台账记 41 条、本次实测 40 条，被当成噪声另立项；
# chore/u1000-cleanup 把它们逐条判过（产品 11 条 + 测试 29 条，全部是真死代码，没有一条
# 值得用抑制注释保下来）后清零。敢把它放进来的理由是这个不对称：基线是 0，它只会点名
# **本次新写下的**死符号，而不是像当初那样一开就让整条检查红到没人看
# （见 docs/lint-guards.md §0 的第一类缝隙）。落地时做过变异自证：往任意包里加一个
# 没人调的私有函数，这条检查立刻红并点名它。
#
# 为什么值得为此付一次清理成本：同族的真事故就是「清单/夹具写了却没人用 ⇒ 断言从没跑过」
# ——maskShapesSecrets、v4test/fixture_test.go 整套夹具、schema_baseline 的 baselineTables
# 清单都是这么烂掉的，而它们当时谁都没报错。
# S*/ST*（风格）仍然不开：那是口味，不是「写了没人用」这种可判定的负债。
#
# GOTOOLCHAIN 必须钉住：`go run pkg@version` 按**那个模块**的 go 指令选工具链，默认会拿到
# 1.23.x，而 staticcheck 2025.1.1 分析 go1.25 的模块会报 "was built with go1.23.4"。
STATICCHECK_VERSION ?= 2025.1.1
ERRCHECK_VERSION ?= v1.9.0
GOTOOLCHAIN_PIN := go1.25.0
# staticcheck 装在仓库内的 .bin/（gitignore），而不是每次 `go run pkg@version`：
# 后者每次都要向 honnef.co 做一次 go-get 解析，网络抖一下就让整条检查随机红
# （2026-11-16 实测过一次 `https fetch: EOF`，把一个与代码无关的失败伪装成代码失败）。
STATICCHECK_BIN := $(CURDIR)/.bin/staticcheck
ERRCHECK_BIN := $(CURDIR)/.bin/errcheck

# @guard scripts/check-errcheck.mjs#ERRCHECK_FINDINGS
# @guard scripts/check-errcheck.mjs#ERRCHECK_EXCLUDE_STALE
check-errcheck: ## 丢弃返回值检查：errcheck -blank + 排除表（每条带理由/到期日；过期与失效条目都报错）(#1167)
	@if [ ! -x "$(ERRCHECK_BIN)" ]; then \
		echo "errcheck 未安装，先装一次（之后离线可用）：make tools"; \
		$(MAKE) tools; \
	fi
	@node scripts/check-errcheck.mjs --self-test
	@node scripts/check-errcheck.mjs

lint-go-core: ## Go 基础静态检查（gofmt/包注释/vet/staticcheck/死导出），不含 errcheck（节点上可能没有 .bin/errcheck）
	@unformatted=$$(git ls-files '*.go' | xargs -r gofmt -l 2>/dev/null); \
	if [ -n "$$unformatted" ]; then \
		printf '%s\n' "未通过 gofmt，请执行 gofmt -w：" "$$unformatted"; \
		exit 1; \
	fi
	@missing=$$(go list -f '{{if not .Doc}}{{.ImportPath}}{{end}}' ./... 2>/dev/null); \
	if [ -n "$$missing" ]; then \
		printf '%s\n' "以下包缺包注释（AGENTS.md §3：包注释要写这个包负责什么）：" "$$missing"; \
		exit 1; \
	fi
	go vet ./...
	@if [ ! -x "$(STATICCHECK_BIN)" ]; then \
		echo "静态检查工具未安装，先装一次（之后离线可用）：make tools"; \
		$(MAKE) tools; \
	fi
	GOTOOLCHAIN=$(GOTOOLCHAIN_PIN) "$(STATICCHECK_BIN)" -checks=SA*,U1000 ./...
	@node scripts/check-dead-exports.mjs --self-test
	@node scripts/check-dead-exports.mjs

lint-go: lint-go-core ## Go 静态检查：gofmt + 包注释 + vet + staticcheck SA*,U1000 + errcheck 丢弃返回值 + 零引用导出函数·方法/死依赖（正确性类 + 未使用符号）
	@$(MAKE) check-errcheck

agent-gate: ## 智能体推前自检（约 2 分钟，implement 跳内自测用）：gofmt/vet/staticcheck/死导出 + 变更包测试 + 自测 + 注释纪律
	@$(MAKE) --no-print-directory lint-go-core
	@node scripts/e2e/affected.mjs --run-go --base "origin/$${BASE_BRANCH:-main}"
	@$(MAKE) --no-print-directory check-guard-selftest
	@$(MAKE) --no-print-directory check-guard-manifest
	@$(MAKE) --no-print-directory check-module-capabilities
	@$(MAKE) --no-print-directory check-agents
	@node scripts/check-pr-comments.mjs
	@node scripts/check-comment-density.mjs
	@echo "✅ agent-gate 通过"

tools: ## 安装 Go 静态检查工具到 .bin/（版本钉在 Makefile；装一次后 lint-go 不再走网络）
	@mkdir -p .bin
	GOBIN=$(CURDIR)/.bin GOTOOLCHAIN=$(GOTOOLCHAIN_PIN) go install honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION)
	GOBIN=$(CURDIR)/.bin GOTOOLCHAIN=$(GOTOOLCHAIN_PIN) go install github.com/kisielk/errcheck@$(ERRCHECK_VERSION)
	@echo "✅ $(STATICCHECK_BIN) $$( $(STATICCHECK_BIN) -version 2>/dev/null | head -1 )"
	@echo "✅ $(ERRCHECK_BIN) $(ERRCHECK_VERSION)"

ci: contract ## PR 门禁：契约静态断言、gofmt、前端 embed 产物、vet、build、单元测试、基准冒烟（不含 e2e / integration）
	@# 模块约定漂移检查：AGENTS.md 里的 `mux.go:69` 这类引用一旦指向不存在的行，
	@# 读它的子 agent 会把错的当约定照做（本轮已真实发生过两次：迁移块规则、悬空指路）。
	@# 放在 ci 而不是 contract：它需要 node，而 contract 目前在只有 Go 的环境也能跑。
	$(MAKE) check-agents
	@# implement 能力与 triage.next 由 .anotify/modules.json 生成。
	$(MAKE) check-module-capabilities
	$(MAKE) lint-go
	$(MAKE) fe
	@# dist 新鲜度/残留（#649）只跑一次：在下面 `$(MAKE) test` 的前置里（#1168：同一门禁跑两次既费时又让「恰好一次」失守）
	@# 守卫自测 + 测试纪律棘轮（docs/lint-guards.md）：毫秒级，放在最便宜的位置，
	@# 让"检查本身坏了"和"测试纪律倒退"在 PR 里第一批就红。
	$(MAKE) check-guard-selftest
	$(MAKE) check-guard-manifest
	@# 文档层（#473）：前端只有一份 YAML 序列化，且它的字段顺序与服务端文档结构体对齐。
	$(MAKE) check-yaml-doc
	$(MAKE) check-test-discipline
	@# 耗时判据（#1175）：`make test` 把 go test -json 落盘后，这里出表 + 按预算判红。
	$(MAKE) check-timings
	$(MAKE) check-fuzz
	$(MAKE) check-mutation
	$(MAKE) check-globals
	$(MAKE) check-error-envelopes
	$(MAKE) check-no-raw-errors
	@# 注释密度棘轮（#495）：`check-annotations` 只管「注释不许说谎」，这里管「注释不该存在」——
	@# 两者不打架：前者管极少数留下者的可追溯性，后者管总量只许降。
	$(MAKE) check-comment-density
	$(MAKE) check-pr-comments
	$(MAKE) check-annotations
	@# 发布通道（#960）：GHCR 镜像漏传 build-arg 时版本恒为 dev，而 isUniqueVersion 拒绝 dev
	@# 当升级目标 ⇒「已是最新」永不命中。镜像只在 tag / main push 上构建，这里是最便宜的回滚点。
	$(MAKE) check-release-injection
	@# 协调者工作区引用：`.pi-orchestrator/` 自 2026-11-19 起不入库，所以 docs/ 里指向它的
	@# 「唯一事实源」链接会在 fresh clone 里直接扑空。检查面是 git ls-files（不是工作区），
	@# 本地那 300 多份文件照旧在盘上，拿文件系统判会得到全员绿的假绿。
	$(MAKE) check-doc-links
	$(MAKE) check-doc-index
	@# 文档端点检查（#457）：文档里的 URL 没有执行者复算，接入文档曾教过已删除的
	@# /v1/notify（真打必 404）。把「文档提到的端点」变成对 api/*.yaml 的外键。
	$(MAKE) check-doc-endpoints
	$(MAKE) check-retired
	$(MAKE) check-doc-fields
	@# 环境变量清单（#943）：四份文档成员各不相同、真变量查不到、模板里还有没人读的幽灵变量。
	$(MAKE) check-env-docs
	@# 能力样例（#472）：删掉 workDir / requires.values / 被引用的 params.project 都必须失败，
	@# 否则用户抄到的是写入期会被 400 拒绝的 YAML。
	$(MAKE) check-examples
	@# 改动选择器的护栏：映射表烂掉不会让 CI 变红（只会让「跳过」变多）—— 那是最贵的假绿。
	@# 它同时反证「选择确实来自表」（删一行必红），所以放进 make ci，而不是只留在报告里。
	$(MAKE) check-affected-map
	@# 前端单测（#456）：管理后台「全局消息」三列真的从事件字段读值（变异自证同在此）。
	$(MAKE) test-frontend
	$(MAKE) test-frontend-v4
	$(MAKE) test-e2e-harness
	$(MAKE) check-secrets
	go build ./...
	$(MAKE) check-makefile
	@# 节点 CLI 的可发现面（#334）：手册/安装脚本里的子命令与 flag 必须能在真 anode 里找到，
	@# 且 --version 的 JSON 与注入值一致。写错一个 flag，这里就红。
	$(MAKE) check-anode-skill
	$(MAKE) check-anotifyctl-skill
	$(MAKE) build-server
	$(MAKE) anode
	@# 单测外面套一层临时目录守卫（#326）：给被包命令一个私有 TMPDIR，跑完
	@# 断言这个私有目录里没有 anotify-* 残留。用归因隔离而不是直接比对 /tmp ——
	@# 本机可能同时有别的 e2e / 测试在跑（并行子 agent、另一个 worktree 的
	@# make ci），集合差会把别人漏的算到本次头上（实测发生过）。
	$(MAKE) tmp-leak-guard
	@# 回收面的判据（issue-fix nightly 的 reap 步骤）：白名单 / 已合并 / 干净 / 保留期四道闸门，
	@# 每一道都要有 fixture 证据，否则脚本会安静地删掉别人的工作树。
	$(MAKE) check-reap
	$(TMP_GUARD) -- $(MAKE) test
	@# 耗时表与预算判定（#1175）：`make test` 落的 go 日志 + 上面 node 单测的 TAP 一起出表。
	$(MAKE) timings
	@# 基准冒烟（#315 ③）：基准烂掉比测试烂掉更隐蔽——没人跑，坏了也没人知道，
	@# 等真要用时拿到的是错数（#264 就撞过一次：夹具缺 EntryFromKey/EntryFromPort，
	@# 基准静默一条都派不出去，还在打印正常的 ns/op）。
	@# 这里固定 1x：只证明「编译得过 + 能跑出数字 + 夹具仍能真的派出任务」；
	@# 真基准（拿数字对比）仍手动跑 `make bench-dispatch` / `make bench`。
	$(MAKE) bench-dispatch
	@# harness 自测（#215）：/health 的 boot 身份校验是"看不见的"修复——正常跑什么都不打印。
	@# 而这个缺陷的症状是「套件随机 0通过/0失败」，跟超时/代码 bug 分不开，所以必须有秒级用例钉住它。
	ANOTIFY_BIN=$(CURDIR)/anotify node scripts/e2e/harness_selftest.mjs
	@# e2e 机器级锁自测（#529）：等锁/超时/崩溃恢复/逃生口八个方向，秒级；锁坏掉 = 随机假红回来。
	$(MAKE) check-e2e-lock
	@# 安装自测（#338）：v3 的 scripts/install_agent_selftest.sh（install-agent.sh + cmd/agent）
	@# **已删除** —— 它的被测对象 cmd/agent 随 v3 节点产品退役，脚本第一步就要编
	@# 那个已不存在的二进制（必红），留着只是让 `grep cmd/agent` 多一条假线索。
	@# v4 的安装面是 scripts/install-anode.sh（只下载/校验，安装逻辑在 cmd/anode install），由
	@# `go test ./cmd/anode/...` 与 `make check-anode-skill` 覆盖。

# doctor：把「机器不做的事」打印出来（#936）。它不是又一份文档：清单本体就在下面两条
# 标记之间，`make doctor` 用 sed 取这两行之间的正文打印，marker 被改坏就报错（不静默清空）。
# 每条都带真命令与判据，所以看到清单的人能当场补上自己跳过的那一步。
# doctor: 本仓机器不做的清单（ci 与 pr-ready 都不跑）：
#   · 真基准数字：ci 只跑 1x 冒烟（编译得过 + 夹具还能派出任务）；要数字就 `make bench` / `make bench-dispatch`
#   · 手机端布局：触控热区 / iOS 聚焦缩放 / 横滚是几何事实，没有任何必跑路径在跑它；跑 `make audit-mobile`（先 `make mock`）
#   · 全量 e2e：PR 只跑 `make e2e-affected`，全量在 nightly / full-ci；合并前想全量就 `make e2e`
#   · pre-commit 钩子：只能人手装一次 `make hooks`（已存在别人的钩子时它要求手工合并一行）
#   · 视觉观感（dark/light 截图）：只有人眼；自动化只量对比度与几何（`make check-contrast` 与 e2e）
# /doctor
doctor: ## 打印「机器不做」清单（每条带命令与判据；接在 pr-ready 的输出里，不阻断）
	@out=$$(sed -n '/^# doctor:/,/^# \/doctor/p' $(MAKEFILE_LIST) | sed -n 's/^#   //p'); \
	if [ -z "$$out" ]; then echo "❌ doctor 清单为空（Makefile 里的 doctor 注释标记被改坏）"; exit 1; fi; \
	printf '本仓有 %s 件事机器不做：\n%s\n' "$$(printf '%s\n' "$$out" | wc -l | tr -d ' ')" "$$out"

# 推送 / 开 PR 前的唯一放行口。内环可以只跑相关包的 go test，但那不是放行条件：
# GitHub 的 PR 跑的是合并后整棵树上的 make ci + affected e2e，缺任一条都会在 CI 才红
#（注释棘轮、check-affected-map、test-frontend-v4 都在 make ci 里，不在包测试里）。
# 退出码必须是 make 的：`make pr-ready 2>&1 | tail` 的 $? 是 tail 的，会把 Error 2 记成 0。
# 调用前工作区必须已经包含 origin/main（git merge-base --is-ancestor），否则本地绿的是另一棵树。
pr-ready: ## 推送前放行：make ci + 按改动选择的 e2e（与 GitHub PR 的两条检查相同；不含 nightly 全量）
	-@$(MAKE) --no-print-directory doctor
	$(MAKE) ci
	$(MAKE) e2e-affected

# dispatch 全链基准（v4）：真 store + 真 route 投影 + 真 source.Ingest + assign/grant/complete。
# 平时不在任何必跑路径上（`go test ./...` 不跑 Benchmark），所以给它一条命令，否则它只会
# 安静地腐烂（#315 ③）。issue #338 里它就是这么烂掉的：v3 形状 + `dispatchbench` build tag，
# 全仓唯一跑它的地方是这里，而 `go test ./...` 看不见它。现在**没有 build tag** 了——
# 这个基准与它的护栏用例都在 `go test ./internal/store` 里正常编译/运行。
# 选点预算（#681）也在这里：它按任务 × 候选决定 1Hz sweep 的库访问量，跑空/跑贵都要有数字。
bench-dispatch: ## 跑 dispatch 全链基准（1x：只保证编译+能跑出数字；要数字自己加大 -benchtime）
	go test ./internal/store -run '^$$' -bench 'BenchmarkDispatchChain|BenchmarkDispatchBudgetSweep' -benchtime 1x -benchmem

bench: ## 运行全部基准测试（吞吐/分配热点；仅基准不跑单测）
	go test ./... -run=NONE -bench=. -benchmem -benchtime=1s

bench-report: ## 运行基准并输出到 bench.txt（留存对比基线）
	go test ./... -run=NONE -bench=. -benchmem -benchtime=1s > bench.txt 2>&1
	@echo "基准结果已写入 bench.txt"

run: build ## 本地运行
	./anotify

# dev 的真实入口只有三个（v4）：cmd/server（中枢）、cmd/devseed（播种/示例链路）、
# cmd/anode（节点）。cmd/agent 已随 v3 退役，任何目标都不得再引用它。
dev: check-classes sitegen ## 开发模式：起 server + cloudflared tunnel（读 .env.local，固定 dev.openaaas.org）
	./scripts/dev.sh

dev-local: check-classes sitegen ## 开发模式：只起 server，不起 tunnel（本地 localhost）
	NO_TUNNEL=1 ./scripts/dev.sh

# ---- 纯前端预览（不连后端）----
#
# 只想看前端效果时的最短路径：不需要 server、devseed、WS worker。
# 所有 /v1/* 请求由浏览器里的 web/mock.js 应答，一个请求都不会真正发出。
#
# 默认带 trycloudflare 隧道（和 make dev 一样），方便直接发给别人看。
# 端口用独立变量：PORT 是 dev 的 8080，复用会跟 dev 抢端口。
MOCK_PORT ?= 7788
# 监听地址。默认只绑回环（不暴露到局域网）；
# 要给同一 WiFi 的手机/别人看就用 make mock MOCK_BIND=0.0.0.0，
# 并按脚本输出的提示放行防火墙端口（sudo ufw allow 7788/tcp）。
MOCK_BIND ?= 127.0.0.1

mock: check-classes sitegen ## 启动 mock 服务器（纯前端 + trycloudflare 隧道）
	@MOCK_PORT=$(MOCK_PORT) MOCK_BIND=$(MOCK_BIND) ./scripts/mock.sh

mock-local: check-classes sitegen ## 同上，但不起隧道（只本机访问）
	@NO_TUNNEL=1 MOCK_PORT=$(MOCK_PORT) MOCK_BIND=$(MOCK_BIND) ./scripts/mock.sh

# fe-preview 保留为同义词：文档和旧习惯都在用它
fe-preview: mock ## mock 的同义词（兼容旧写法）
fe-preview-port: ## 同 mock，指定端口（用法：make mock MOCK_PORT=7789）
	@MOCK_PORT=$(MOCK_PORT) MOCK_BIND=$(MOCK_BIND) ./scripts/mock.sh

audit-mobile: ## 手机端布局审计：输入框字号 / 触控热区 / 横滚 / 丢失元素（先 make mock；AUDIT_ARGS 透传）
	@BASE=$(or $(AUDIT_BASE),$(BASE),http://127.0.0.1:$(MOCK_PORT)) node scripts/ui-audit-mobile.mjs $(AUDIT_ARGS)

integration: ## 集成测试（需服务已在 PORT 运行）
	BASE=http://localhost:$(PORT) ./scripts/integration.sh

e2e: ## 【固化门禁】全量端到端测试（并行模式，不含单测）
	./scripts/e2e/run_all.sh

# v3 的 `demo-chain`（起 server + 3 个 cmd/agent 节点 + 多跳 emit）随 cmd/agent 退役：
# v4 的开发链路是 `make dev-demo`（devseed 用真实资源 + 真 WS hello 播种，见 dev.sh）。

e2e-parallel: ## 全量端到端测试（显式并行模式）
	./scripts/e2e/run_all.sh

e2e-serial: ## 全量端到端测试（串行模式，调试用）
	./scripts/e2e/run_all.sh --serial

e2e-one: ## 只跑某个 E2E 套件：make e2e-one S=auth_flow
	./scripts/e2e/run_all.sh $(S)

# ---- 按改动自适应选择（affected）----
#
# 为什么要它：CI 与本地 agent 的重复劳动主要来自「一页 HTML 的改动也跑全量 e2e」。
# 选择器把「这次需要跑什么」算出来，**并且必须打印**「跑哪些 / 跳过哪些 / 为什么」。
# 判据是 fail-closed：映射表（scripts/e2e/affected-map.mjs）没登记的路径 ⇒ 全量；
# 所以表腐烂的代价是「多跑」，不会变成「漏跑」。
#
# 三条入口：
#   plan-affected  只打印计划（不跑任何东西）——review 时用它核对「跳过是否合理」
#   test-affected  跑被选中的 Go 包测试 + 被选中的 e2e 套件
#   e2e-affected   只跑被选中的 e2e 套件（Go 那段由 make ci / make test 覆盖）
#
# 强制全量：PI_E2E_FULL=1 make test-affected（CI 的 nightly 走的是 make e2e 全量，
# 不是这个开关 —— 全量必须有一个与选择逻辑**无关**的出口）。
plan-affected: ## 只打印「按改动该跑什么」（Go 包 + e2e 套件 + 跳过原因），不执行
	node scripts/e2e/affected.mjs

test-affected: ## 按改动选择执行：Go 包测试 + 选中的 e2e 套件（PI_E2E_FULL=1 强制全量）
	node scripts/e2e/affected.mjs --run

e2e-affected: ## 按改动选择只跑 e2e 套件（PI_E2E_FULL=1 强制全量）
	node scripts/e2e/affected.mjs --run-e2e

# e2e-quick：合并前的快检（~25s），覆盖「派发能到 + 部署能对账 + 目录能生效 + 契约没漂」。
#
# 为什么是这四个：
#   live_agent  真 agent 跑真任务，到文件系统验收（专抓"每层都对、连起来才错"）
#   ws_protocol 派发链路 + 帧形状（含 assign 帧字段集合）
#   deploy      部署状态机 / 产物 digest / 本地变体
#   contract    API 形状没漂（契约静态断言 + openapi）
# 全量 e2e（含浏览器套件，约 3.5min）留给打 tag / 合并前最后一道。
e2e-quick: ## 合并前快检（~25s）：live_agent + ws_protocol + deploy + contract
	./scripts/e2e/run_all.sh live_agent ws_protocol deploy contract

# 三条 docker 构建路径只引用这一份参数表（#960）：三个 arg 缺一，镜像里就得自己拼
# `-X` 猜版本，那正是 GHCR 官方镜像恒报 dev 的来路。docker.yml 的 build-args 由
# scripts/check-release-injection.mjs 守着同样这三件。
DOCKER_BUILD_ARGS := --build-arg VERSION=$(BUILD_VERSION) --build-arg GIT_SHA=$(GIT_SHA) --build-arg BUILT_AT=$(BUILT_AT)

# Dockerfile.anode 只声明 VERSION / GIT_SHA（anode --version 不回 built_at），所以这里
# 不用 DOCKER_BUILD_ARGS：多传的 build-arg 不会被任何 ARG 消费（#960 review）。
DOCKER_ANODE_BUILD_ARGS := --build-arg VERSION=$(BUILD_VERSION) --build-arg GIT_SHA=$(GIT_SHA)

docker: ## 构建中枢镜像（server + 内置 anode 升级源）
	docker build -t anotify $(DOCKER_BUILD_ARGS) .

# docker-anode 构建节点侧镜像。用法（容器即节点，配置挂 /etc/anode/anode.yaml）：
#   docker run -d --restart=always -v $PWD/anode.yaml:/etc/anode/anode.yaml:ro \
#     -v anode-data:/var/lib/anode anotify-anode
#
# 与中枢镜像分开是刻意的：anode 不需要 web/dist（少一个量级的体积），
# 而且它跑在**用户的**机器上，不该把中枢的前端产物运过去。
docker-anode: ## 构建节点侧 Docker 镜像（anode 单二进制）
	docker build -f Dockerfile.anode -t anotify-anode $(DOCKER_ANODE_BUILD_ARGS) .

docker-run: ## 运行 Docker 容器
	docker run --rm -p $(PORT):8080 \
	  -e ANOTIFY_RP_ID=$$ANOTIFY_RP_ID \
	  -e ANOTIFY_RP_ORIGIN=$$ANOTIFY_RP_ORIGIN \
	  anotify

up: ## compose 部署（需先 cp .env.compose.example .env 并填好）
	docker compose up -d

down: ## compose 停止并移除容器（数据卷保留）
	docker compose down

push: ## 构建并推送镜像到 GHCR（ghcr.io/zzjcool/anotify）
	docker buildx build --platform linux/amd64,linux/arm64 $(DOCKER_BUILD_ARGS) \
	  -t ghcr.io/zzjcool/anotify:latest \
	  --push .

# ---- 本地开发环境（docker compose + 可选 Cloudflare 隧道）----
# 与 up/down 的区别：这份从**源码**构建（含 devseed 播种工具）、带隧道 sidecar、
# 默认只监听 127.0.0.1，容器名/卷名都带 -dev 后缀，不会碰已部署实例。

# --env-file 让 .env.dev 参与**变量插值**（env_file: 只给容器注入，不参与插值）
DEV_COMPOSE := docker compose --env-file .env.dev -f docker-compose.dev.yml

# 开发镜像的版本注入（CONTRACT-agent-upgrade §1）：compose 的 build.args 读这三个
# 环境变量。export 让所有 dev 目标（dev-up / dev-reset / dev-docker）都带上，
# 否则镜像里 /app/anode 报 dev —— 控制台就会一直提示"节点过期"。
export ANOTIFY_VERSION := $(or $(VERSION),dev)
export ANOTIFY_GIT_SHA := $(GIT_SHA)
export ANOTIFY_BUILT_AT := $(BUILT_AT)
DEV_PROFILE := $(if $(TUNNEL),--profile tunnel,)
# 重建（KEEP_DATA=1）时：显式 TUNNEL=1，或者隧道容器本来就在（说明这台机器配过隧道）
# 都要把它一起拉起来。不这么做的话「重建完公网 1033」这个坑会反复踩。
DEV_PROFILE_KEEP := $(if $(TUNNEL),--profile tunnel,$(shell docker ps -a --format '{{.Names}}' 2>/dev/null | grep -qx anotify-dev-tunnel && echo --profile tunnel))

dev-env: ## 生成 .env.dev（已存在则不动）
	@if [ -f .env.dev ]; then echo ".env.dev 已存在，跳过（要重建请先删除）"; else \
	  cp .env.dev.example .env.dev && \
	  echo "✅ .env.dev 已生成"; fi

dev-up: dev-env ## 构建并启动开发环境（TUNNEL=1 同时起 Cloudflare 隧道）
	$(DEV_COMPOSE) $(DEV_PROFILE) up -d --build
	@echo "  本地: http://localhost:$${ANOTIFY_DEV_PORT:-8080}"
	@echo "  日志: make dev-logs"
	@echo "  播种: make dev-seed（或 make dev-demo 跑完整链路）"

dev-down: ## 停止开发环境（数据卷保留）
	$(DEV_COMPOSE) --profile tunnel --profile tools --profile node down

# 破坏性操作必须**显式**。原来 `dev-reset` 默认 `down -v`，于是「代码改了我重启一下」
# 这一最常见的心智会把账号/节点/事件全删掉（真实踩过，而且是删完才发现）。
#
# 现在：
#   make dev-reset            → 重建镜像 + 容器，**数据卷保留**（默认安全）
#   make dev-reset WIPE=1     → 连数据卷一起删（从零开始）
#   make dev-wipe             → 同上，动作名字直说后果
dev-reset: ## 重建开发环境（默认保留数据；WIPE=1 连数据卷一起删）
ifeq ($(WIPE),1)
	$(DEV_COMPOSE) --profile tunnel --profile tools --profile node down -v
	@echo "  数据卷 anotify-dev-data / anotify-dev-node-data 已删除（WIPE=1）"
else
	$(DEV_COMPOSE) --profile tunnel --profile tools --profile node down
	@# build 必须**显式**跑一次：`up -d --build` 在容器已存在时可能既不重建镜像
	@# 也不重建容器（实测过：pull 到新代码后跑 dev-reset，镜像还是 1 小时前那个，
	@# 容器报 Healthy —— 于是"更新到最新"静默失败，界面还是旧的）。
	@# --force-recreate 再保一道：容器一定用新镜像重新起。
	$(DEV_COMPOSE) build anotify
	$(DEV_COMPOSE) $(DEV_PROFILE_KEEP) up -d --force-recreate
	@echo "  数据卷 anotify-dev-data 已保留"
	@echo "  本地: http://localhost:$${ANOTIFY_DEV_PORT:-8080}"
	@echo "  要清空数据（账号/节点/事件全删）：make dev-wipe"
endif

# dev-wipe 是 dev-reset WIPE=1 的别名：破坏性操作的入口不该藏在参数里。
# 删之前先把要删的东西说清楚——「删完才发现」是最贵的一类事故。
dev-wipe: ## ⚠️ 停止开发环境并删除数据卷（账号/节点/事件全部丢失）
	@echo "即将删除数据卷 anotify-dev-data / anotify-dev-node-data（命名空间、账号、passkey、节点、事件、任务）"
	$(DEV_COMPOSE) --profile tunnel --profile tools --profile node down -v
	@echo "  数据卷 anotify-dev-data / anotify-dev-node-data 已删除"

dev-logs: ## 跟踪开发环境日志（S=服务名，默认 anotify）
	$(DEV_COMPOSE) logs -f $(or $(S),anotify)

dev-seed: ## 播种 demo 用户（幂等）
	$(DEV_COMPOSE) --profile tools run --build --rm seed

dev-demo: ## 播种 + 真跑一条完整事件链（能力图/节点 WS/派发）
	$(DEV_COMPOSE) --profile tools run --build --rm demo

# 节点容器（可选）：真正跑能力的 anode 服务。config 挂 /etc/anode/anode.yaml（含真实
# name/server/token，token 由中枢 POST /v1/nodes + /tokens 签发），数据卷独立于中枢。
dev-node: ## 在开发环境里起一台真节点（需要 .dev-anode/anode.yaml）
	@test -f "$${ANODE_CONFIG:-.dev-anode/anode.yaml}" || { \
	  echo "缺少节点配置：$${ANODE_CONFIG:-.dev-anode/anode.yaml}"; \
	  echo "  1) 建节点 + 签 token：POST /v1/nodes 与 POST /v1/nodes/{name}/tokens"; \
	  echo "  2) 写 anode.yaml（name/server: ws://anotify:8080/token/namespaces）"; \
	  echo "  3) 再跑 make dev-node"; exit 1; }
	$(DEV_COMPOSE) --profile node up -d anode
	@echo "  日志：make dev-logs S=anode"

dev-sh: ## 进开发容器（调试）
	$(DEV_COMPOSE) exec anotify sh

dev-tunnel-setup: ## 一次性：建命名隧道 + 配 DNS + 写本地 ingress（需先 cloudflared tunnel login）
	@command -v cloudflared >/dev/null || { echo "缺 cloudflared（https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/）"; exit 1; }
	@test -f $$HOME/.cloudflared/cert.pem || { echo "未登录：先跑 cloudflared tunnel login"; exit 1; }
	@TUNNEL=$${TUNNEL:-anotify-dev}; DOMAIN=$${DOMAIN:-anotify-dev.openaaas.org}; \
	  if ! cloudflared tunnel list 2>/dev/null | grep -qE "$$TUNNEL\b"; then \
	    echo "建隧道 $$TUNNEL …"; cloudflared tunnel create $$TUNNEL; \
	  else echo "隧道 $$TUNNEL 已存在"; fi; \
	  TID=$$(cloudflared tunnel list 2>/dev/null | awk -v n="$$TUNNEL" '$$2==n{print $$1}'); \
	  echo "tunnel id = $$TID"; \
	  cloudflared tunnel route dns $$TUNNEL $$DOMAIN 2>&1 | tail -1; \
	  mkdir -p .dev-tunnel; \
	  printf '%s\n' \
	    "# .dev-tunnel/config.yml —— 本地开发隧道的 ingress（make dev-tunnel-setup 生成，不入库）" \
	    "tunnel: $$TID" \
	    "credentials-file: /etc/cloudflared/credentials.json" \
	    "no-autoupdate: true" \
	    "" \
	    "ingress:" \
	    "  - hostname: $$DOMAIN" \
	    "    service: http://anotify:8080" \
	    "    originRequest:" \
	    "      connectTimeout: 10s" \
	    "  - service: http_status:404" > .dev-tunnel/config.yml; \
	  echo "✅ 已写 .dev-tunnel/config.yml（$$DOMAIN → http://anotify:8080）"; \
	  echo "   启动：make dev-up TUNNEL=1"

dev-tunnel-quick: ## 临时隧道（随机 trycloudflare.com 域名，验证隧道链路用）
	@echo "⚠️  临时隧道域名随机，Passkey 用不了（RP_ID 不匹配）；固定域名见 docs/dev-docker.md"
	docker run --rm -it --network anotify-dev_default cloudflare/cloudflared:latest \
	  tunnel --no-autoupdate --url http://anotify:8080

tunnel: ## Cloudflare 命名隧道（固定域名 dev.openaaas.org）
	cloudflared tunnel run anotify

tunnel-url: ## 读取隧道公网地址（固定 dev.openaaas.org）
	@echo https://dev.openaaas.org

clean: ## 清理构建产物
	rm -rf dist anotify $(ANODE_OUT) anotifyctl server agent sitegen internal/server/dist
