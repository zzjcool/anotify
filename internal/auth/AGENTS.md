# auth · 模块约定

as_of: 2026-11-30 · area: auth · 门禁: `go test ./internal/auth/... ./internal/authn/... -count=1`

## 1. 边界

- **负责**：WebAuthn / Passkey、密码认证、恢复码、会话与缓存（`internal/auth`）、API Key 校验与主体抽象（`internal/authn`）、CLI/新设备授权会话。
- **不负责**：HTTP 路由注册与中间件装配（`internal/server`）、底层 SQL 表结构（`internal/store`）。

## 2. 改之前必读

1. `internal/auth/session.go:1`（会话 Cookie 属性一致性与中间件错误体）
2. `internal/auth/password.go:1`（防枚举错误哨兵与 `UserMessage` 映射）
3. `internal/auth/webauthn.go:1`（Passkey 注册/登录与 `BackupEligible` 持久化）
4. `internal/authn/authn.go:1`（主体与 scope 校验边界）

## 3. 硬红线

1. **防枚举与脱敏**：登录失败不区分「用户不存在 / 密码错 / 未设密码」（统一 `ErrInvalidCredentials` / `ErrLoginUserUnavailable`），用户可见文案走 `UserMessage`，库原文只进日志。
2. **令牌永不明文落库**：会话令牌、API Key、恢复码只存哈希，明文只在签发响应返回一次（`session.go:203`）。
3. **Cookie 属性单一来源**：`SetCookie` 与 `ClearCookie` 共用 `sessionCookie`（`session.go:196`），确保登出能真正清掉浏览器 Cookie。
4. **BackupEligible 必持久化**：Passkey 注册时必须保留 `cred.Flags.BackupEligible`，否则登录验签失败。
5. **归属与失效同步**：吊销 Key / 删除设备授权必须校验属主，写库成功后同步失效进程内缓存。

## 4. 门禁

```bash
go test ./internal/auth/... ./internal/authn/... -count=1
```

## 5. 上下游契约

- 与 `server`：匿名 `/v1/auth/*` 路由限流由 `internal/server/ratelimit.go` 的声明表兜底。
- 与 `api`：错误码与 401/404 语义变更同步更新 `api/auth.yaml`。
