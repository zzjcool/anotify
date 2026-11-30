# #805 review 第 1 轮返工记录（PR #827）

对象：`pi-subagent/issue-805-r1` 上的追加提交（不 force push、不重开 PR）。
本文件只记「review 每条怎么裁决 + 为什么」，实现细节看代码与用例。

## 一、租约释放的归属校验（阻塞 → 已改）

`ReleaseSourcePollLease` 改成按抢到的 `until` 做 CAS：`WHERE id=? AND poll_lease_until=?`。
过期后被别的实例合法抢到的新租约不会被旧持有者清掉；claim **出错**时 `claim` 返回空租约，
`release` 对空租约直接返回——不再出现「一次瞬时 DB 错误既并发跑一轮、又把别人的锁删掉」。

租期不再只按 `timeoutMs + 60s` 一次性拍死：`roundOnce` 在抓取成功后、`ingest` 按固定块大小
各续租一次（`RenewSourcePollLease`，同样 CAS 到自己的 `until`）。慢轮（整页上限逐条入库）
不会因为 ingest 超过抓取超时就让第二个实例合法进来；续租失败 = 锁已丢（`lease.lost`），
后续不再续/不再 release。

用例：
- `internal/store/source_poll_lease_test.go`：过期后新持有者持租、旧持有者 release 返回
  false 且列上仍是新 `until`；续租只有当前 `until` 能改，拿旧 `until` 续不进去。
- `internal/source/poll_test.go`：`TestPollLeaseRenewExtendsAndStaleReleaseCannotClear`
  （poller 层同一路径）、`TestPollClaimErrorRunsWithoutLease`（claim 出错 → 空租约，
  收尾不碰锁）。

## 二、内容哈希去重改成显式开关（阻塞 → 已改）

新增 `config.envelope.contentHash`（仅 poll，默认 **关闭**，只接受 `true`）：

- 关闭（缺省）：行为回到 #805 之前——没有稳定 id 时不去重，日志告警说明「每轮会重复建
  事件与任务」，并给出两条出路（配 `deliveryId`，或显式开 `contentHash`）。
- 开启：`envelope.deliveryId` 取不到的 item 用 `pollhash:<sha256(item)[:16]>` 当幂等键；
  `deliveryId` 配了但指针取不到时也回落到它，这就是「上游没有稳定 id」的退路。

两条口径已写进 `api/resource.yaml`（SourceSpec.config 的 poll 段）与 `sourcespec.Envelope`
的 doc：

1. 同一页里内容完全相同的两条 item 会命中同一个键、合并成一条投递（默认关闭时不合并）。
2. 去重窗口 = events 保留期（默认 30 天）。窗口外同一份内容会再整页重建一次事件与任务；
   所以「没有 ETag 的源永不重复建任务」只在不短于该窗口的周期上成立，PR 描述已按此改写。

没有实现 issue 方案 1 的业务水位：它要往查询模板注入 `since/after` 并改游标语义（游标现在
只承载 ETag/Last-Modified，304 与 If-None-Match 都依赖它），与本次「去重/单飞」的修复面
不同；review 给的二选一里取了「文档 + 开关」这条。

用例：`TestPollContentHashDedupeRequiresOptIn`（默认 6/6，显式不改语义）、
`TestPollContentHashDedupesWithoutDeliveryID`（开启后第二轮 3/3）、
`TestPollContentHashMergesIdenticalItemsInOnePage`（同页相同内容合并 vs 不合并）、
`TestPollEnvelopeContentHashIsOptIn`（webhook/manual 不认、false 被拒）。

## 三、param_missing 覆盖所有嵌套形状（非阻塞 → 已改）

`parseProperty` 现在在三种形状上都构造嵌套 `Params`：声明了 `properties`、只写 `required`、
布尔型 `additionalProperties`。`Params.checkObject` 不再对 `PassThrough` 提前返回，`required`
与 `properties` 解耦（`properties:{}` + required 也判）。对象形态 `additionalProperties` 下的
required 由 `schema.Value` 抛错，`schema.MissingRequired` 把「缺必填」这一类错标成
`Issue.Missing`，`issuePrune` 于是报 `param_missing` 而不是 `param_type`。

用例：`internal/schema/param_test.go` 的
`TestNestedRequiredMissingOutsideDeclaredProperties`、`internal/route/params_test.go` 的
同名用例（三条形状都断言 reason = param_missing）。

## 四、租约用例的时序（非阻塞 → 已改）

`TestPollSweepClaimsCrossProcessLease` 不再在 `tasks == 1` 后立刻数持租行：等到
`last_poll_at` 落地且 `poll_lease_until IS NULL`（3s 预算）。不再依赖 MarkSourcePolled 与
defer release 的调度顺序。

## 五、告警改看运行期事实（非阻塞 → 已改）

`warnDelivery` 按本轮计数分流：有 item 走了内容哈希 → 告警说明窗口/合并口径；配了
`deliveryId` 但指针取不到 → 告警（以前这类最该告警的源被配置存在本身挡掉了）；没配
deliveryId、又没有 ETag/Last-Modified → 告警说明会重复建。用例
`TestPollWarnsWhenConfiguredDeliveryPointerMisses` 用 `slog` handler 抓日志断言。

## 六、warned 表有上限（非阻塞 → 已改）

`warned` 超过 `pollWarnedCap`（1024）就整体清空并只留当前源：源删除后条目不会永久累积，
上限内仍保持「每源每进程一条」。用例 `TestPollWarnedMapIsBounded`。

## 七、无关的注释压缩（非阻塞 → 已处理）

还原那条被压成一行、与本次修复无关的注释：不再压缩，而是按注释纪律**删除**——它的
「裸 error 会落 500」这半句已经并入 `ErrSourceTargetInvalid` 的 doc（导出符号的 doc 是
`go doc` 可见的契约），留在函数体里是重复。同批把 impl 基线从 34535 收紧到 34534
（`node scripts/check-comment-density.mjs --update`），没有再为省一行去动别的文件。

## 八、文档同步（非阻塞 → 已改）

- `api/resource.yaml`：`SourceStatus.skippedOverlaps` 描述改为「上一轮未结束**或另一实例持租**」；
  poll 的 `envelope` 段补 `contentHash` 与两条口径。
- 本文件记录 review 裁决；`docs/contracts/` 是待收缩目录（只能减不能增），语义变化以
  `api/` + 本报告 + `sourcespec.Envelope` doc 为准。

## 验证

见提交信息与本次 `agent.log`：相关包 `go test`（store / store/v4test / source / schema /
route / sourcespec / artifact / playbook / server）、`make contract`、四条 `scripts/check-*.mjs`
守卫。
