# playbook · 模块约定

as_of: 2026-12-09 · area: playbook · 门禁: `go test ./internal/pkgspec/... ./internal/artifact/... -count=1 && node scripts/check-examples.mjs`

## 1. 边界

- **负责**：能力产物解析/校验/内容寻址（`internal/artifact`）、目录安装包的**纯逻辑**（`internal/pkgspec`：解析/渲染/安装计划/回执）、以及仓库内置示例包（`examples/playbooks/`、`examples/capabilities/`）。
- **不负责**：运行时任务调度（`internal/ws`）、数据库持久化（`internal/store`）。
- **`internal/pkgspec` 是共享叶子（#1164）**：模块名仍是 `playbook`（API/示例包都叫 playbook），但纯逻辑住在
  `internal/pkgspec`，`store` 直接依赖它（存包体、跑安装计划、落回执）。所以它只能 import
  `internal/artifact`/`internal/schema`/`internal/sourcespec` 这三个叶子：想加任何上层包先改
  `.anotify/modules.json` 的 playbook `importAllow`，`internal/archtest` 会双向判红。

## 2. 改之前必读

1. `internal/artifact/artifact.go:1`（能力产物格式、两级内容身份 `foldKey`/`digest`、并发锁与 `#737` 隔离校验）
2. `internal/pkgspec/playbook.go:1`（目录包结构、封闭错误码与回执形状）
3. `examples/playbooks/issue-fix/playbook.yaml:1`（示例修复链入口与参数 schema）
4. 要加能力/新链：先读 `internal/pkgspec/examples_test.go` 里 `TestIssueFix*` 的能力名匹配方式，再看 `scripts/gen-module-capabilities.mjs` 的 `handwritten`。

## 3. 硬红线

1. **内容身份稳定**：`artifact.Spec` 字段顺序与默认归一化参与 `digest`，新增可选字段必须保持省略与显式默认同 digest（不破坏存量产物）。
2. **并发与隔离一致**：`maxPerNode > 1` 时必须保证每任务独立执行目录（`internal/pkgspec/concurrency.go#CheckPublishConcurrencyIsolation`，#737）；跨能力/跨节点资源互斥通过 `concurrency.locks` 显式声明。判据是字面量扫的：`git -C <溯源到 vars.REPO_DIR 的变量>` 只放行 `worktree`/`fetch`/只读子命令，`tag`/`push` 这类写 refs 的要么进 worktree 后 `cd` 裸跑，要么把该能力 `maxPerNode` 设 1。
3. **包模板只做纯渲染**：模板仅支持 `{{values.*}}` 与 `{{release.name}}`，不读库；示例脚本禁止硬编码机器绝对路径、禁止在双引号 prompt 里写反引号、禁止手拼自由文本 JSON。
4. **示例包必须真跑可测**：修改 `examples/playbooks/` 或 `examples/capabilities/` 后必须有对应单测验证渲染与关键脚本分支。
5. **新增能力先看两处隐式契约**（踩了才知道，文档原先没写）：
   - `scripts/gen-module-capabilities.mjs` 的 `handwritten` 数组**决定 `playbook.yaml` 的 capabilities 列表**——没登记的能力会被生成器从列表里删掉（`make check-module-capabilities` 才红）。
   - `internal/pkgspec/examples_test.go` 里 20 个 `TestIssueFix*` 是按**单链**写的，能力名靠 `strings.HasSuffix(name, "-fix"/"-review"/"-record")` 匹配：给同包加第二条链会整体误判（新增链的能力被当成 issue-fix 链的）。要么改它们精确匹配（`== "anotify-fix"`，已改 14 处），要么新链自己写守卫。剩余 3 处 `HasSuffix` 靠上游 `Contains("-nightly-")` 排除或只判空，**新增能力前逐个看一眼**，别假设它们安全。

## 4. 门禁

```bash
go test ./internal/pkgspec/... ./internal/artifact/... -count=1
node scripts/check-examples.mjs
node scripts/gen-module-capabilities.mjs --check   # 动了 capabilities/ 必跑
node scripts/check-pr-comments.mjs                # 净新增注释 = 0（shebang 已豁免）
node scripts/check-comment-density.mjs            # 新目录只有 10 行实现注释预算
make check-guard-selftest                         # 改了 scripts/check-*.mjs 必跑
```

逐条守卫的判据与来历见 `docs/lint-guards.md`（L1–L15）。

## 5. 陷阱

1. **示例脚本的 shebang 不算注释**：`examples_test.go` 强制 entrypoint 以 `#!` 开头，而 yaml 块标量里的 shebang 必须缩进——两个守卫曾因此互相冲突（已修：豁免改为 `/^\s*#!/`，自测 ⑧b/⑧c）。
2. **同包多 source 共用一份 `spec.values`**：不能给不同 source 配不同仓库/分支，同名 key 还会撞义（现有 `baseBranch` 是修复基线，nightly 的目标分支叫 `nightlyBranch`）。包上限 `MaxCapabilities`/`MaxSources` 各 32。
3. **装包改 targets 不生效**：同名 source 会被复用（`skipped`），包里新的 `targets` 不写回去，只在回执留 `unapplied`——改 targets 必须先 uninstall 再 install。

## 6. 上下游契约

- 与 `node` / `store`：能力产物与资源锁展开/冲突判定共用 `internal/artifact` 单一实现。
- 与 `api`：`CapabilitySpec` 字段变更必须同步 `api/resource.yaml` 并通过 `make contract`。
