# node · 模块约定

as_of: 2026-11-30 · area: node · 门禁: `go test ./cmd/anode/... -count=1`

## 1. 边界

- **负责**：节点二进制 `anode`（CLI / 守护进程 / WS 客户端 / 本地运行器 / 执行环境隔离 / emit 网关 / 产物上传 / 自升级）。
- **不负责**：中枢 HTTP 装配（`internal/server`）、SQLite 持久化（`internal/store`）。

## 2. 改之前必读

1. `cmd/anode/main.go:1`（CLI 子命令面与版本标签注入）
2. `cmd/anode/internal/runner/runner.go:1`（dispatch → accept/reject → grant → exec → result 状态机与硬不变量）
3. `cmd/anode/internal/execenv/execenv.go:1`（环境变量注入、契约前缀保护与 workDir 校验）
4. `cmd/anode/internal/atomicfile/atomicfile.go:1`（节点内唯一的原子写实现）

## 3. 硬红线

1. **dispatch 不是授权**：收到 `task.dispatch` 只做预检并预约本地槽位，不启动进程；只有 `lease.grant` 才真正 exec（`internal/runner/runner.go:5`）。
2. **禁止覆盖 `ANOTIFY_*` 契约变量与 `PATH`**：`envPassthrough` 与 `run.env` 都不得篡改契约前缀。
3. **资源锁两侧同口径**：节点侧锁解析必须复用 `internal/artifact` 的 `ResolveLocksForTask` / `LocksConflict`（`internal/runner/runner.go:694`），不另写第二套实现。
4. **物理事实优先**：重启恢复只认持久化记录与真实进程组状态，不得因内存为空假报 idle（`internal/runner/runner.go:388`）。
5. **CLI 面与文档对齐**：增改子命令或 flag 必须同步手册与 `scripts/install-anode.sh`，由 `make check-anode-skill` 校验。
6. **出站 HTTP 与退避各只有一份实现**：出站请求只走 `cmd/anode/internal/httpclient`（`Read`/`Write` + `Do`），
   等待只走 `internal/backoff`（`Reconnect`/`Retry`/`Upload`/`Spawn`，等待统一经 `backoff.SleepCtx`）；不另写 `http.Client{` 字面量
   （`rg -F 'http.Client{' cmd/anode -g '*.go'` 只许命中工厂）或第二套曲线。
7. **原子写只有一条路**：写盘一律走 `cmd/anode/internal/atomicfile`（同目录 tmp → chmod → 写入 → fsync → rename，`Options{DirSync: true}` 额外落目录）；`os.CreateTemp`/`os.WriteFile` 在生产代码里只允许出现在该包，判据是 `TestNodeTempFileWriteOnlyInAtomicfile`（`go test ./cmd/anode/internal/atomicfile`）。

## 4. 门禁

```bash
go test ./cmd/anode/... -count=1
make check-anode-skill
```

## 5. 上下游契约

- 与 `edge`：帧格式严格遵循 `internal/protocol` 与 `api/agent.yaml`，不私加私有字段。
- 与 `playbook`：能力解析、workDir 模板与锁语义统一调用 `internal/artifact`。
