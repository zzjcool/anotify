# #954 · 墓碑回收与派发资格（决策记录）

as_of: 2026-12-08 · 关联: issue #954 / PR #1017 · 代码: `internal/store/retention.go`

## 1. 二选一（issue 要求产品决策，这里落账）

| 方案 | 行为 | 取舍 |
| --- | --- | --- |
| ①（已采纳）回收前把 applied 部署行按 digest 转给同命名空间的 live 行 | 卸载 → 同 values 重装 / 按快照复原：节点保持可派发，不必人工再 deploy | 回收不再被部署行钉住；「节点持有这份字节」的事实跟着内容走 |
| ②（未采纳）让部署行随墓碑 CASCADE 消失 | 重装后必须重新 deploy 才恢复派发 | 把一次静默的能力降级（`NotDeployed`）当正常流程，派发会中断 |

采纳 ① 的理由：它不改变可观测的派发语义（#954 之前部署行本身就把墓碑钉住，资格一直在），只换掉「用墓碑行钉住」这个实现方式。

不新增 `V4-D<n>` 决策号：`V4-D6`（有限保留与引用完整性）已覆盖这个方向，本次只是它的实现判据；契约文档面只许收缩，决策记录落在本文件。

## 2. 判据

`purgeDeletedCapabilitiesCandidateSQL` 仍是唯一候选集；回收事务里先跑 `purgeHandOverDeploymentsSQL`：

- 只转 `state = applied` 的行。pending（节点未确认）/ failed 行不转，随墓碑 CASCADE 走 —— 节点从没确认持有这份字节，转过去等于伪造事实。
- 目标 live 行按 `(namespace_id, digest)` 找：`idx_cap_live_digest` 是 `(namespace_id, digest) WHERE deleted_at IS NULL` 的唯一索引。
- `UPDATE OR IGNORE` 吃掉两种落空：没有同 digest 的 live 行（子查询 NULL → NOT NULL 拒绝）、live 行上已有同节点同 digest 的部署行（唯一键冲突）。两种情况下旧行都保持原样，随后随 CASCADE 走。
- 扫描面：`SEARCH deployments USING INDEX idx_deploy_capability` + `SEARCH live USING INDEX idx_cap_live_digest`，不对 deployments 全表扫（`TestPurgeDeletedCapabilitiesUsesIndexes` 钉住）。

## 3. 用例

- `internal/store/retention_purge_index_test.go`
  - `TestPurgeDeletedCapabilitiesKeepsEligibilityAfterReinstall`：安装 → 部署 applied → 卸载 → 同 values 重装（新铸行、digest 逐字相同）→ 回收：`EligibleNodes` 仍是那台节点，部署行的 `capability_id` 指向 live 行。变异（去掉移交语句）后该用例失败，症状与 issue 报告一致：`eligible=0 reasons=…NotDeployed`。
  - `TestPurgeDeletedCapabilitiesDropsEligibilityWhenDigestChanged`：换 values 重装（digest 变了）→ 回收后部署行为空、新行 `NotDeployed`；人工 deploy 后恢复。钉住「移交按 digest 匹配，内容变了就得重新部署」。
  - `TestPurgeDeletedCapabilitiesEndsUninstallPins`：没有同 digest 的 live 行、部署行还是 pending 时，行随墓碑 CASCADE 走。
- `internal/server/capability_gc_test.go`：驱动层同样回收（`TestCapabilityGCDeploymentDoesNotPinTombstone`）。

## 4. 已知边界

- 只转 applied：pending 行被回收后，同 digest 的重装不会自动重新下发。节点本来就没确认持有，人工 deploy 一次即可（与方案 ② 的恢复路径相同）。
- 转交只在同一命名空间内：跨命名空间的同 digest 行不共享部署行（`deployments.namespace_id` 是授权维度）。
- live 行上已有同节点同 digest 的行（比如重装之后部署失败留下的 failed 行）时，唯一键冲突让旧 applied 行随墓碑走：较新的 failed 结论优先，重试一次 deploy 即可。
