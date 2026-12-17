# 术语表 · 一概念一名

> 界面文案的唯一命名来源。`web-src/locales/*.yaml` 的**值**按本表写，键名不变。
> 表里「不再使用」列是**写给读者的旧说法**，不是历史记录：界面上再出现就是文案缺陷。

## 1. 为什么要有这张表

同一个概念在界面上有多个名字时，用户按其中一个去搜索、去提问、去对日志，都找不到另一个。
`#594` 记录的实测里，「实例」同时指**这套部署**、**预案的一次安装**、**节点上的进程槽位**，
而「停用」在 API Key 上是不可恢复的吊销、在能力上却是可恢复的暂停 —— 后者会直接导致误操作。

## 2. 词表

| 概念（代码 / API） | 中文 | English | Español | 日本語 | 不再使用 |
| --- | --- | --- | --- | --- | --- |
| Anotify 部署本身 | 本站 | this hub | este hub | このハブ | 实例 · instance |
| Playbook | 预案 | Playbook | Playbook | プレイブック | 安装包 · 文件包 · 包 · package |
| 预案的一次安装（release） | 安装 | Installation | Instalación | インストール | 实例 · instance · 组 · release（作界面词时） |
| 对已有安装名再装一次（换版本 / 换参数） | 升级安装 | Upgrade installation | Instalación de actualización | アップグレードインストール | 升级（指预案时）· 升级到 vN · 升级这个安装 |
| 按较早版本安装（预案版本历史） | 按较早版本安装 | Install an older version | Instalar una versión anterior | 旧バージョンでインストール | 回滚（指预案版本时） |
| 一次安装的一组参数（valuesDigest） | 参数组 | Param set | Conjunto de parámetros | パラメータセット | 组安装参数 · 参数摘要 · values（作界面词时） |
| 安装时留下的可恢复记录（pinned 快照） | 安装记录 | Install record | Registro de instalación | インストール記録 | 快照 · pinned · 按快照重装 |
| 内容指纹（digest） | 内容指纹 | Content fingerprint | Huella del contenido | 内容フィンガープリント | 内容摘要 · 摘要（指 digest 时）· digest（作界面词时） |
| 安装回执（receipt） | 安装回执 | Install receipt | Recibo de instalación | インストール受領書 | 回执记录 · 结果记录 · receipt（作界面词时） |
| 节点上的进程槽位（`instances[i]`） | 槽位 | slot | ranura | スロット | 实例 · instance |
| Source | 源 | Source | fuente | ソース | 事件源 · 来源 |
| Capability | 能力 | Capability | capacidad | ケイパビリティ | — |
| 版本（能力 / 源 / 预案内容的一版） | 版本 | Version | versión | バージョン | — |
| Deploy（digest → 节点） | 部署 | Deploy | despliegue | デプロイ | 下发 · 分发 |
| Install（预案 → 资源） | 安装 | Install | Instalar | インストール | 部署（指预案时） |
| Task | 任务 | Task | tarea | タスク | 通知 · 运行 · 执行记录 · 消息 · message |
| 链路（trace） | 链路 | Trace | traza | トレース | 任务链 · 事件链路 · chain |
| `traceUID` | 链路 ID | Trace ID | ID de traza | トレース ID | Trace UID · Trace · traceId（作界面标签时） |
| `involvedObject` | 涉及对象 | Involved object | objeto implicado | 対象オブジェクト | 「涉及对象 / 源」 |
| Event stream | 事件流 | Event stream | flujo de eventos | イベントストリーム | 消息 · message · mensaje · メッセージ |
| Node | 节点 | Node | nodo | ノード | 集群 · cluster |
| Admin 角色 | 管理员 | Admin | administrador | 管理者 | 超管 · 超级管理员 · Super admin |
| 管理后台 | 管理后台 | Admin console | consola de administración | 管理コンソール | — |
| 账户与登录页 | 安全与登录 | Security & sign-in | Seguridad y acceso | セキュリティとログイン | 账户安全 · Account security |
| Revoke（不可恢复：Key、登录会话） | 吊销 | Revoke | Revocar | 失効 | 停用（指 Key）· 禁用 · 無効化 |
| Disable（可恢复：能力、源、用户） | 停用 | Disable | Deshabilitar | 無効化 | 禁用 |
| Undo（撤销上一步） | 撤销 | Undo | Deshacer | 取り消す | — |
| 手动触发源 | 立即运行 | Run now | Ejecutar ahora | 今すぐ実行 | Fire now |
| 手动试跑能力 | 试跑 | Test run | Ejecución de prueba | テスト実行 | — |
| 文档页（导航 + 标题同名） | 接入文档 | Integration docs | Documentación de integración | 連携ドキュメント | API 文档 · API Docs |

「接收设备」一行随 `V4-D7` 一起退役（推送域整体删除了），表里不再保留该概念。

预案按较早版本安装不是回滚：内容相同的能力复用现有版本，内容不同的新长出一个版本号，
已有版本保持不变（12 格矩阵见 `internal/pkgspec/plan.go`）。所以预案的安装入口统一写
「安装 / 升级安装」「升级安装到 vN」；版本历史与安装抽屉的说明必须写明「按较早版本安装不是回滚」。

## 3. 链路 ID：一个规范名 + 兼容别名

`#582`、`#594`、`#600` 三处修的是同一件事，所以口径一次定死：

| 位置 | 规范写法 | 兼容别名（仍接受，不再新增） |
| --- | --- | --- |
| 界面标签 | 链路 ID / Trace ID | Trace UID |
| 页面地址 | `traceId` | `traceUID` |
| 事件列表过滤 | `traceId` | `trace` |
| 事件对象字段 | `traceUID`（wire 字段名，不改） | — |

`web-src/pages/trace.html` 两个参数都读（规范名优先），所以按旧名拼出来的链接不会断；
事件流筛选框、链路页空态、能力试跑回执的标签都按上表第一行写。

## 4. 落地方式

- **只改值，不改键名**：键名是模板与脚本的引用坐标，改名要同步 `web-src/**`；
  词表这一批约定是「同一个键换一个更准的值」，所以 e2e 的 DOM 契约不受影响。
- **键名与页面名也按概念命名**：`message.*` → `task.*`、`message.html` → `task.html`（#1158）
  这类改名属于**标识符**改动，必须同一批改完模板、脚本、`api/` 与 e2e，并保留旧深链（`?msg=`、
  `message.html`）的跳转。
- **旧写法由脚本拦**：`scripts/check-ui-copy.mjs` 的 `BANNED_TERMS` 里登记了
  `实例` / `超管` / `集群列表` / `安装包` / `Super admin` / `Fire now` / `Trace UID`、
  `组安装参数` / `参数摘要` / 界面词后挂的 `（release）/（values）/（created）` 等 wire 原词，
  以及预案安装的 `安装 / 升级` / `升级到 vN` / `升级这个安装`（统一写「安装 / 升级安装」「升级安装」），
  @guard scripts/check-ui-copy.mjs#banned-term
  命中即失败；确实需要保留的键按**精确键名**登记理由（禁止通配），与 `EXEMPT_KEYS` 同形状。
- 新增语言时，本表那一列就是译文来源；新增概念先加行，再改文案。
