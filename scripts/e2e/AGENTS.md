# e2e · 模块约定

as_of: 2026-11-30 · area: e2e · 门禁: `make check-affected-map && make check-e2e-lock`

## 1. 边界

- **负责**：`scripts/e2e/`（真二进制 + 真 Chrome 端到端套件、共享 harness、影响面映射与分片器）及 `cmd/devseed/`（测试身份播种工具）。
- **不负责**：产品业务逻辑实现；发现产品缺陷时只暴露不迁就。

## 2. 改之前必读

1. `scripts/e2e/run_all.sh:1`（构建、机器级 flock 互斥与套件调度入口）
2. `scripts/e2e/affected-map.mjs:1`（改动路径 → e2e 套件映射真源，fail-closed）
3. `scripts/e2e/fixtures/f3/f3-driver.mjs:1`（有界等待 `withDeadline` 与真实 HTTP 夹具）

## 3. 硬红线

1. **映射表必须双向对齐**：新增套件或给已有套件新增页面跳转后，必须同步 `scripts/e2e/affected-map.mjs`，由 `make check-affected-map` 反向校验。
2. **禁止假绿与弱化断言**：禁止用 `waitForTimeout` / 裸 `sleep` 当就绪等待、禁止 `.catch(()=>{})` 吞断言、禁止为过测试而放宽断言（`make check-test-discipline`）。
3. **所有等待必须有界**：浏览器侧 `evaluate` 与网络等待必须带明确 deadline（`fixtures/f3/f3-driver.mjs:21`）。
4. **遵守机器级互斥锁**：同机并发执行由 `run_all.sh` 的 flock 协调，禁止在共享资源冲突时滥用 `E2E_LOCK=0`。
5. **不遗留临时目录**：测试创建的临时目录必须回收，避免触发 `scripts/check-tmp-leaks.mjs`。

## 4. 门禁

```bash
make check-affected-map
make check-e2e-lock
node scripts/e2e/harness_selftest.mjs
```

## 5. 上下游契约

- `scripts/e2e/affected-map.mjs` 是跨 area 共享热点，变动它或其选择器会触发全量 e2e。
