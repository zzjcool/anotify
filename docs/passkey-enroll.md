# passkey-enroll · 新设备补建 Passkey 的时序

> 行为判据是代码、测试与 `api/auth.yaml` 里 passkey-enroll 端点族的描述；
> 本文只画流程与「谁有权做什么」，供 review 与排障对照。

## 参与者与凭证

- **旧设备** = 发起者：持 `anotify_session` cookie，`user_id` 在**建会话时**写入。
- **新设备** = 匿名：只能凭短码/二维码找到会话。
- `secret`：`knock` 返回，仅给新设备，`poll` 时作为门控。
- `knockNonce`：建会话时签发的一次性**敲门凭证**。服务端只存 sha256；明文只出现在
  `authUrl` 的 fragment（`#n=…`）与建会话响应里，浏览器不会把 fragment 发给服务端，
  所以反代/访问日志里没有它。`knock` 与 `qr.txt` 都要带上它。
  短码路径（新设备手动输码，没有 fragment 可用）用 `userCode` 当敲门凭证——它同样是只有
  这两台设备才知道的带外秘密（`POST /{id}/request` 的 `knockNonce` 字段二选一）。
- `registrationToken`：`poll` 在 `approved` 时返回的一次性 token，`complete` 时校验。

## 时序（当前实现）

```text
旧设备(发起者, cookie)         服务端                        新设备(匿名)
        │                       │                              │
        │ POST /sessions        │ 建会话：user_id = 发起者      │
        │──────────────────────▶│ status=pending，短 TTL       │
        │◀──────────────────────│ {sessionId, secret, knockNonce,
        │                       │  userCode, authUrl#n=nonce}   │
        │                       │                              │
        │                       │◀────── GET by-code?code= ────│ 输短码
        │                       │──────▶ {status, initiatorName, deviceHint?}
        │   （扫码 = 打开 authUrl，nonce 从 fragment 读到）
        │                       │◀─ POST /{id}/request ────────│ 敲门：deviceHint（自报→裁剪）
        │                       │   nonce / 短码比对 → 不匹配 403 │      + knockNonce（或短码）
        │                       │ pending→requested 只接受一次 │
        │                       │   落 knock 来源 IP / UA       │
        │                       │──────▶ {secret} ─────────────│
        │ GET /{id}/watch       │                              │
        │──────────────────────▶│ 属主校验（先于惰性过期）      │
        │◀──────────────────────│ {status:requested, deviceHint,
        │                       │  createdAt, requesterIp,
        │                       │  requesterUserAgent}         │
        │  对比新设备上的 4 位配对码（nonce 前 4 位）与来源      │

        │ POST /{id}/approve    │                              │
        │        或 /deny       │ 属主 → kind → 过期 → 状态     │
        │──────────────────────▶│                              │
        │◀──────────────────────│ {status:approved|denied}     │
        │                       │◀────── GET /poll?secret= ────│
        │                       │──────▶ {attestationOptions, registrationToken, initiatorName}
        │                       │◀────── POST /complete ───────│ 一次性 token + attestation
        │                       │ approved→consumed，写 Passkey（归属发起者）
        │ GET /{id}/watch       │                              │
        │◀──────────────────────│ {status:consumed}            │
```

## 谁有权做什么（#625 的核心修复）

| 端点 | 属主校验 | 非发起者 | 说明 |
| --- | --- | --- | --- |
| `watch` | 发起者 | `404` | 属主校验先于惰性过期，非发起者不替别人推进状态机 |
| `approve` | 发起者 | `404` | 批准**不写** `user_id` |
| `deny` | 发起者 | `404` | 否则任何登录用户都能拒掉别人的授权 |
| `DELETE`（取消） | 发起者 | `404` | 属主校验先于 kind guard |

- `user_id` 只有一义：**建会话时写入的发起者**。改动前 `approve` 会把它覆盖成批准者，
  于是新设备被绑进批准者的账号、发起者再 `watch` 反而 `404`。
- 校验顺序固定为 **属主 → kind → 惰性过期 → 状态**：非发起者即使拿到已过期或
  apikey-kind 会话的 id，看到的也是 `404`（不是 `409` / `400`，少一层存在性泄露）；
  发起者操作过期会话才是 `409`，操作 apikey-kind 会话是 `400`。
- `user_id` 为空（cli-auth 的匿名会话）时，任何登录用户都不是发起者 → `404`。
- 新设备侧只能拿到「给哪个账号加设备」的 `initiatorName` 与自报的 `deviceHint`；
  它不参与任何授权判断。

## 敲门凭证与批准页上下文（#625 剩余项的修法）

- **`pending` 窗口的抢占已经关上**：`knock` 必须带上建会话时签发的 `knockNonce`，服务端用
  常量时间比对它与会话登记的 `knock_nonce_hash`，不匹配就是 `403` 且**不写任何状态**
  （`knock_nonce_hash` 也进 CAS，所以并发下也不会有半推进）。
  只有拿到 `authUrl`（二维码 / 完整链接）的人才有 nonce；知道 `sessionId` 本身不够。
- **配对码（SAS）**：nonce 的前 4 位分别显示在旧设备的批准面板与新设备的等待页上，
  两张屏对得上才说明「敲门的就是扫了我二维码的那台」。它只是给人看的核对手段，
  真正的门禁是上面的 nonce 校验。
- **`qr.txt` 也被 nonce 门控**：二维码正文含 nonce，若不门控，任何知道 `sessionId` 的人
  都能从这里取走 nonce。请求头 `X-Enroll-Nonce` 携带明文 nonce（不进 URL，因此不进访问日志）。
- **批准页的带外信息**：`watch`（属主可见）与服务端记录的 `requesterIp` /
  `requesterUserAgent` / `createdAt` 一起展示；`deviceHint` 只是新设备自报的字符串，
  服务端只做字符类裁剪与长度限制，不参与任何授权判断。
  `requesterIp` 在 `ANOTIFY_TRUST_PROXY=1` 时取 `X-Forwarded-For` 的**最右一跳**
  （紧邻代理追加的那一段），客户端自带的左端值不参与；它记录的是最外层代理看到的对端，
  cli-auth 建会话落库前也走同一套长度/字符类裁剪。
- **cli-auth 的批准页**：`by-code` 视图额外回 `createdAt` / `requesterIp` /
  `requesterUserAgent`（CLI 侧来源），不再只有 CLI 自报的 `deviceName`；`deny` 按 uid 限速
  10/min（匿名会话没有属主可校验，只能抬高批量拒绝的成本）。
- **短码**：8 → 10 字符（含熵 39.6 → 49.5 bit），展示为 `XXXXX-XXXXX`，字符集仍是
  拒绝采样的无偏 31 字符。

## 零因子自举标记（`bootstrap_only`）的运维口径

`users.bootstrap_only` 的语义、三跳 `403` 的判据与 `PasswordStatus.bootstrapOnly` 字段见
`api/auth.yaml`（#890）。标记不会自行清除，产品内也没有自助清标记的入口，清与置都由运维执行，
对 `ANOTIFY_DB` 指向的 SQLite 库（缺省 `./anotify.db`）：

- **清标记**（恢复重签恢复码 / 补建 Passkey / 批准新设备的能力）：
  `UPDATE users SET bootstrap_only = 0 WHERE id = '<user id>';` —— 执行前先走带外渠道确认是机主本人；
- **置标记**（升级前就已经自举过的存量账号）：`UPDATE users SET bootstrap_only = 1 WHERE id = '<user id>';`
  —— 迁移 34 只给新列默认 `0`，升级前的那批账号不会被自动置位。

升级当时写下的记录（含「存量账号不自动补标记」的来龙去脉）是
`docs/reports/upgrade-notes-unreleased.md` 的「升级注意（零因子账户）」；那是快照，不是现行判据。

## 仍未覆盖

- 批准页展示的 IP 在反代后是否可信取决于 `ANOTIFY_TRUST_PROXY`（与既有 `clientIP` 同口径）；
  不设它时所有请求算同一个 IP，这条带外信息会退化成「没有信息」。多级可信代理目前只认
  最后一跳，`clientIP` 不按跳数展开。
- **短码作为敲门凭证会进反代日志**：新设备手动输码时走
  `GET /v1/passkey-enroll/sessions/by-code?code=……`，任何记录 `$request_uri` 的反代/网关
  日志都会同时留下 `sessionId`（path）与一枚仍有效的敲门凭证（短码）。读得到该日志的人
  可以抢在真新设备前敲门，等发起者批准后用自己的 `secret` 轮询拿到 `registrationToken`。
  服务端自身的访问日志记的是**打码后**的 query（`?code=……` → `code=***`，见
  `internal/server/credential_coords.go`），这一份不再留下短码；但要彻底消除反代日志这条路径，
  需要把 `code` 从 query 挪到请求头/body，目前未做。

## 相关

- 契约：`api/auth.yaml` 的 passkey-enroll 端点族；`api/` 是 HTTP 形状的正本。
- 零因子自举标记的现行运维步骤：本文的「零因子自举标记（`bootstrap_only`）的运维口径」。
- 测试：`internal/auth/enroll_test.go`、`internal/server/passkey_enroll_test.go`、
  `scripts/e2e/suites/passkey_enroll.mjs`。
