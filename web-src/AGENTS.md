# web · 模块约定

as_of: 2026-12-11 · area: web · 门禁: `make fe && make check-dist-fresh && make test-frontend && make test-frontend-v4`

## 1. 边界

- **负责**：`web-src/`（页面模板 / 布局 / 四语言 locale）、`web/`（手写 CSS/JS 及生成物）、`internal/sitegen/` 与 `cmd/sitegen/`、`cmd/fe-preview/`。
- **不负责**：后端接口与数据持久化（`internal/server`、`internal/store`）。

## 2. 改之前必读

1. `web-src/layouts/base.html:1`（站点壳与脚本加载顺序）
2. `web/tokens.css:1`（双主题颜色与间距变量真源）
3. `web/ui.css:1`（共享组件类定义）

## 3. 硬红线

1. **class 纪律**：HTML 里的类名只能来自 `ui.css`/`tokens.css`、页面内联 `<style>` 或 Tailwind 工具类，禁止自造未定义类（由 `make check-classes` 校验）。
2. **颜色只用 tokens**：禁止在页面或样式里硬编码色值，双主题对比度由 `make check-contrast` 校验。
3. **四语言键集合一致**：修改 `web-src/locales/` 必须同步 `zh-CN` / `en` / `ja` / `es`，且用户文案不得混入开发过程旁白（`make check-i18n-keys`、`make check-ui-copy`）。
4. **文档编辑只走 YAML**：页面不得再写 `PUT …/config` 或自建 YAML 序列化器，统一复用 `web/yamldoc.js`（`make check-config-writes`、`make check-yaml-doc`）。
5. **DOM 钩子是契约**：被 e2e 选择器引用的 `data-*` / `id` 不能无声改名或删除 ——
   `make fe` 里的 `make check-dom-contract` 会点名依赖它的 e2e 文件与选择器（#1178）。
   `#id` 只认声明形态（`id=` / `id:` / `.id =` / `setAttribute("id", …)` / `"前缀-" + 变量`），
   删掉元素而页面脚本还留着旧名字（`getElementById("旧名")`）同样判红；
   页内助手函数（如 `section(title, id)`）拼出来的钩子不是字面量声明，按「静态抽取器看不到」
   登记进 `scripts/e2e/dom-contract-allow.json`。
6. **改完必重跑 `make fe`**：静态页面和指纹产物需重新生成进 `internal/server/dist/`，否则 embed 仍是旧指纹且 `make check-dist-fresh` 会失败。

## 4. 门禁

```bash
make fe
make check-dom-contract
make check-dist-fresh
make test-frontend
make test-frontend-v4
```

## 5. 上下游契约

- 与 `api` / `server`：前端读取的 `spec.*` / `status.*` 字段必须与服务端真实响应对齐（`make check-wire-fields`）。
- 与 `e2e`：新增或删改页面需同步 `scripts/e2e/affected-map.mjs` 的 `pages` 清单。
