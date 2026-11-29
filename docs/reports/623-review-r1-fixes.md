# #623 review 第 1 轮：逐条处理（PR #763 追加提交）

as_of: 2026-11-29 · PR zzjcool/anotify#763 · 分支 `pi-subagent/issue-623-r1` · 本文件＝ r1 的裁决与取证

snapshot-doc: 2026-11-29 的取证快照（数字是当时实测的定格，不是对未来的承诺）

> 取证来源：issue #623 的 r1 评论在 `node.get("` 处被截断（GitHub 上存储的正文就到此为止），
> 第 3 条非阻塞意见是从 review 的 verdict 落盘件里补全的；本文件按完整性逐条裁决。

## 结论

4 条意见全部处理，没有静默跳过：1（阻塞）把注释密度压回基线；2/3/4（非阻塞）都改到
「门禁能自证」的程度，不是只改实例。

| # | 级别 | 裁决 | 落点 |
| --- | --- | --- | --- |
| 1 | 阻塞 | 认，压缩注释到基线 | `internal/server/openapi_parity_test.go`、`scripts/check_openapi.py`、`scripts/check_envelope.py` |
| 2 | 非阻塞 | 认，补指针口径门禁 + 2 条变异自测 | 同上（`compareNullable` / `nullPointerExceptions`） |
| 3 | 非阻塞 | 认，两条样例并存 | `scripts/check_envelope.py` 自测 |
| 4 | 非阻塞 | 认，跳过示例子树 + 反向自测 | `scripts/check_openapi.py`（`DATA_PAYLOAD_KEYS`） |

## 逐条

### 1. [阻塞] `make check-comment-density` 红（internal/server +16、scripts +3）

改法：新增注释压到只留「代码无法自述」的那几句，差额在同一目录内用等量压缩抵扣
（先例见 `docs/reports/667-review-r1-fixes.md:22`、`docs/reports/681-review-r1-fixes.md:165`）。
`resolveSchemaNode` / `schemaParts` / `checkType` 三段说明各压到 2~5 行；例外表、可空核对、
`acceptsNull` 各留 1~2 行；同时把 `typeOfASTExpr` / `assignmentText` / `newProbeMux` /
`collectSpecDetails` 四处本来就是「一句话解释」的段落并成一行。

```
$ node scripts/check-comment-density.mjs
   扫描 802 个文件（下限 600）· 注释行 42820 / 基线 42820
   目录：80 个有基线，0 个与基线不一致
✅ 与基线完全一致（超与降都算不一致）
```

### 2. [非阻塞] 门禁只修了实例，没堵住「Go 是 *T、schema 声明不可空」这一类

新增 `compareNullable`：`compareStruct` 的每个字段在比对类型**之前**先核可空口径——

- 无 `omitempty` 的指针 ⇒ nil 会序列化成 `null`，schema 必须接受 null（否则红，即 #623 的
  失效模式；把 27 处里任意一处改回旧写法立刻红，见下面变异）；
- 非指针 ⇒ schema 声明可空即红（文档夸大：客户端要为永不出现的 null 写分支）；
- 指针 + `omitempty` ⇒ 整键缺省，不进判据（`jsonFields` 现在是 `jsonFieldShapes`，把
  `omitempty` 一起带出来）。

`acceptsNull` 认三种可空写法：`type: [X, 'null']`、`oneOf/anyOf` 里的 `{type: 'null'}`
（含 `$ref` 链），以及 3.0 的 `nullable: true`（`check_openapi.py` 已禁，但工具侧仍认，
避免「同一份 spec 两种理解」）。

剩下 13 个「指针但 schema 不该写可空」的字段进 `nullPointerExceptions`：6 个请求体（指针
用来区分「没给」与给出的零值，服务端不回显请求体）、7 个协议帧 `slot`（spec 的 `required`
+ `minimum: 0` 不能放宽成 null，指针只为解码期 presence，发送方恒赋值）。例外**用不到即
过期报红**，不会变成永久后门。

变异自测（两条都跑过「改回去即红」）：

```
--- PASS: TestOpenAPIParityMutations/Go_指针字段的_schema_没写可空_→_必须红（#623_的失效模式）
--- PASS: TestOpenAPIParityMutations/非指针字段的_schema_写成可空_→_必须红（不得夸大）
```

### 3. [非阻塞] E3 自测退化：`nullable: true` 分支零覆盖

`scripts/check_envelope.py` 的自测现在是**两条样例并存**：`type: [array, 'null']`（3.1）
与 `nullable: true`（3.0 残留）各一条，规则里两个分支都有用例守着。

```
$ python3 scripts/check_contract.py
✅ 信封/status/cursor/CAS 字段级检查通过（5 份文件 / 265 个 schema / 3 个具名 snake_case 例外）
```

### 4. [非阻塞] 守卫口径偏宽：`nullable` 扫到 example/examples 的 payload

`nullable_keyword_errors` 现在跳过 `DATA_PAYLOAD_KEYS = {example, examples, default, const,
enum}` 这些「装任意数据、不是 schema」的子树，其余仍然全扫（`properties` 里的真 schema
照判）。加了一条**反向**自测：示例 payload 里出现业务键 `nullable` 不得被判红。

```
$ python3 scripts/check_openapi.py
  OpenAPI exact-five 通过（5 份文件 / 146 个 operation / 146 个唯一 operationId / 跨文件 $ref 与 pathItems 可解析）
```

## 没有改的部分（明确说清）

- #623 验收第 2 条「用 2020-12 校验器对真实 GET 响应做运行期校验」仍在「遗留」：它需要活的
  e2e 实例与额外依赖，review 已判可接受（非阻塞）。本次只保证静态写法正确 + 字段级门禁不退化。
- 环境备注里的 `/tmp` tmpfs 配额与本 PR 无关，本地验证用 `TMPDIR=<家目录>` 绕开。

## 复跑命令

```
node scripts/check-comment-density.mjs                          # 42820 == 42820
python3 scripts/check_openapi.py                                # 含示例子树反向自测
python3 scripts/check_contract.py                               # 含 check_envelope 的两条 E3 样例
make contract                                                   # 含 TestOpenAPIParity + go build ./cmd/anode
go test ./internal/server/... -count=1                           # ok 76.322s
go test ./internal/sitegen/... -count=1                          # ok 0.933s
make lint-go && go build ./...                                   # gofmt / vet / staticcheck
```
