# 备份、恢复、缩容与孤儿字节

面向运维的剧本。判据仍是代码与测试；本文只回答「停服前后该敲哪几条命令，看到什么才算对」。

一条主线：**§2 停服备份 → §4 恢复后自检 → §5 缩容 → §7 孤儿字节**。每节都能单独执行。

## 1. 数据在哪三处

| 位置 | 内容 | 怎么备 |
| --- | --- | --- |
| `<ANOTIFY_DB>`（容器默认 `/data/anotify.db`） | 全部元数据：用户、命名空间、能力、任务、事件、产物 manifest | 与 `-wal` / `-shm` **一起**，或做一致性快照（§3） |
| `<ANOTIFY_ARTIFACT_SPOOL_DIR>/objects/`（默认 `<db 同目录>/artifacts`） | 任务产物的字节（中枢侧唯一副本） | `rsync -a` 整目录 |
| 各节点本地的 `results/` | 节点自己的执行产物 | 不在中枢卷里；中枢的副本就是上面那一处 |

DSN 固定 `journal_mode(WAL)` + `synchronous(NORMAL)`（`internal/store/store.go`），所以库文件旁边
会同时出现 `-wal` 与 `-shm`。**`-wal` 里是已经提交、但还没写回主库文件的事务**——只拷 `anotify.db`
等于把它们丢掉。

`PRAGMA auto_vacuum` 不设（= 0）：DELETEd 的页只进 freelist，文件只平台化、不缩小（§6）。

## 2. 基线：停服 + 整目录拷贝

```sh
# 1) 停服（必须：运行期拷贝会撕裂文件或丢 -wal）
docker stop anotify

# 2) 整目录拷贝（含 -wal / -shm / artifacts）
docker run --rm -v anotify-data:/data -v "$PWD/backup:/backup" alpine \
  sh -c 'cd /data && tar -czf /backup/anotify-$(date +%Y%m%d-%H%M%S).tgz .'

# 3) 起服
docker start anotify

# 4) 备份物留一份 sha256
sha256sum backup/anotify-*.tgz
```

- **只拷 `anotify.db` 是错的**：`-wal` 里的事务会静默丢（`scripts/perf/3a/lib.sh` 的压测真踩过，
  丢了一整行源配置）；`artifacts/objects/` 没拷则 manifest 指向不存在的字节（§4 的 `missing`）。
- `-shm` 可以不拷（SQLite 会重建），但整目录拷贝最省心，也顺带带上 `artifacts/`。
- 停服后 SQLite 在最后一条连接关闭时已经 checkpoint 并删掉 `-wal`；看见没有 `-wal` 是正常的，
  不代表可以热拷。演练实测过反面：服务运行期插一行后只 `cp` 主库，恢复出来的库少那行（`-wal` 里
  的事务丢了）；同一时刻整目录拷的那份读回是全的（§8）。

## 3. 不能停服时：一致性快照

```sh
# 1) 先拍库（在线一致快照，含 -wal 里已提交的内容；不要 cp 正在写的库）
sqlite3 /data/anotify.db ".backup '/backup/anotify.db'"

# 2) 再拷字节（-a 保时间戳，--delete 让备份目录与源一致）
rsync -a --delete /data/artifacts/objects/ /backup/artifacts/objects/
```

（`VACUUM INTO '/backup/anotify.db'` 等价，多一次全库读写、顺带压缩 freelist。）

产品的字节与库是两条流，**顺序必须是「先拍库、再拷字节」**；反过来（先 rsync、后拍库）会丢字节。
两条代码事实定死了这个方向：

- **登记的先后是「先字节、后清单行」。** 上传的第 ⑧ 步是「先原子发布字节，再用同一批授权事实登记」
  （`internal/server/artifact_upload.go`），`BeginArtifactUpload` 只在字节之前建 object 行与 30s ticket。
  于是**拍库那一刻的每条 live manifest，字节早就落在盘上**，之后那次 rsync 一定拷得到；
  反过来先在 rsync 里拷字节，rsync 期间**新完成登记**的对象会进库快照、字节却不在备份里 ——
  恢复后正好是 §4 的 `missing`，而这批字节本来拷得到。
- **GC 是两步式，字节在 `purged_at` 之前就没了。** `RunOnce` 的顺序是 `ExpireObjects`（写 `expired_at`）
  → `spool.Remove`（删字节）→ `AckPurged`（才写 `purged_at`），见 `internal/resultspool/gc.go`。
  所以「字节只有在 `purged_at` 写过之后才删、快照里的行总能找到更早拷过的字节」是反的，不能拿它当顺序依据。

代价与残留窗口（写清楚，别当成没有）：

- **反方向不会误报。** 拍库之后才登记的 object 行与字节都不在备份里；拍库那一刻正在上传（object 行已建、ticket 还没换成
  manifest 行）或者之后登记失败的 object 行会进快照但没有 manifest，而 §4 的 `missing` 只按 live manifest 对账，
  不会把它算成丢字节，下一轮 `ExpireArtifactObjects` 自己回收。
- **真正的残留窗口**是「拍库之后、rsync 拷到那个文件之前，GC 正好清掉一个已到期对象」：快照里那行仍是 live，
  恢复后 `missing` 会点名它。它本来就是 410 的过期副本，不是这次备份丢的；要彻底消掉这个窗口就按 §2 停服，
  或者把 rsync 紧跟在 `.backup` 之后（窗口 ∝ 单次 rsync 时长）。

## 4. 恢复 + 自检

```sh
docker stop anotify

# 1) 放回原路径（属主与运行用户一致；目录 0700、文件 0600）
tar -xzf backup/anotify-20261207-120000.tgz -C /data

# 2) 自检：integrity_check + foreign_key_check（一条不许漏）
docker run --rm -v anotify-data:/data ghcr.io/zzjcool/anotify:latest \
  db verify --db /data/anotify.db
# db=/data/anotify.db integrity=ok foreign_key=ok foreign_key_issues=0

# 3) 字节与元数据对账
docker run --rm -v anotify-data:/data ghcr.io/zzjcool/anotify:latest \
  spool orphans --db /data/anotify.db --root /data/artifacts
# root=/data/artifacts db=/data/anotify.db objects=... ignored=0 known=... orphans=0 orphan_bytes=0 missing=0

# 4) 起服
docker start anotify
```

推荐部署是容器，宿主上通常没有 `anotify` 二进制，所以这里和 §2/§5 一样走 `docker run`
（路径换成本地部署时就跑 `anotify db verify …` / `anotify spool orphans …`，参数一字不差）。

判定口径：

- `integrity=ok` 且 `foreign_key=ok`（即 `foreign_key_issues=0`）才继续。两个维度分开报：
  `integrity=failed` 后面逐条列 `PRAGMA integrity_check` 的原文（截断的库会报 `*** in database main ***`、
  `btreeInitPage() returns error code 11` 之类的行）；`foreign_key=failed` 后面逐条列
  `table=… rowid=… parent=… constraint=…`（来自 `PRAGMA foreign_key_check`）。任何一个维度有问题都 exit 1。
- `missing=N`（N≠0）= **有活动 manifest 的对象行缺字节**：manifest 的 `expired_at IS NULL` 且未到 `expires_at`、
  对象行 `purged_at IS NULL`，而盘上没有那个文件。下载会 410，这就是恢复不完整的信号。
  **不要**靠让它「过期」来清掉——那是用删元数据的方式掩盖丢数据。补齐字节，或明确接受丢这批产物。
  从未发布的 object 行（上传中途失败/重复上传补偿后留下的、只被 ticket 引用过的）**不算** missing：
  它们从没进过清单、下载不会 410，下一轮 `ExpireArtifactObjects` 自己回收。
- `orphans=M`（M≠0）= `objects/` 里有库中不存在的 id：见 §7，默认不动。
- 没有二进制可用时，两条自检等价的 SQL：

```sh
sqlite3 /data/anotify.db "PRAGMA integrity_check; PRAGMA foreign_key_check;"
```

`db stats` / `db verify` / `db compact` 与 `spool orphans` 都会像服务一样打开库（会应用幂等迁移），
**库文件必须可写**。只读挂载上的副本先拷贝到可写目录再自检。

## 5. 缩容：`db compact`

前置条件（缺一不可）：

1. **停服**——`VACUUM` 全程独占写锁；
2. **≥ 2× 库文件大小的空闲空间**——SQLite 会写一份新库再换名；
3. 接受耗时 ∝ 库大小（几十 GB 的库是分钟级，不是秒级）。

```sh
docker stop anotify
docker run --rm -v anotify-data:/data ghcr.io/zzjcool/anotify:latest \
  db compact --db /data/anotify.db --yes
docker start anotify
```

做的事：`wal_checkpoint(TRUNCATE)` → `VACUUM` → 再 `wal_checkpoint(TRUNCATE)`，然后打印前后占用：

```
before page_size=4096 page_count=218 freelist=62 data_bytes=892928 free_bytes=253952 file_bytes=892928 wal_bytes=0
after  page_size=4096 page_count=156 freelist=0  data_bytes=638976 free_bytes=0      file_bytes=638976 wal_bytes=0
reclaimed_bytes=253952
```

- 没有 `--yes` 直接拒绝（exit 2）：这是「受控的离线命令」，不是可以顺手挂进 cron 的东西。
- 报 `wal checkpoint 被占用（busy=N）` = 还有进程连着这个库（最常见：服务没停）——停干净再跑。
- 为什么**不**放进自动 GC：2× 空间 + 长写锁这两条在线上随时可能把服务拖死。

## 6. 容量：`auto_vacuum=0` 的含义

启动日志里 `server.retention.configured` / `server.retention.permanent` 的 `note` 就是在说这条：
**删了不等于变小**。实测见 [`reports/capacity-and-backpressure.md`](reports/capacity-and-backpressure.md)：
events 全删（两万六千条）后文件字节一个没变，92% 的页进了 freelist；再灌同样多的数据只多花 1.4%（freelist 被复用）。

所以：

- 保留期封的是**增长上限**，不是省磁盘；磁盘阈值按「峰值积压 + 保留窗口」定，不按当前行数定。
- 一条 ingest 落两行 events（本体 + `pruned.*` 剪枝留痕），按行数估容量会算错一半。
- 要真还盘只有 §5 的 `db compact`；它的可回收上限就是 `freeBytes`。

可直接采集的指标（`GET /v1/admin/stats` 的 `db` 对象，超管会话；几条只读 PRAGMA，无写锁）：

| 字段 | 含义 | 怎么用 |
| --- | --- | --- |
| `db.dataBytes` | `page_count × page_size` | 库的容量水位（不看文件也能估） |
| `db.freeBytes` | `freelist_count × page_size` | `compact` 能还回来的上限 |
| `db.fileBytes` | 主库文件字节（不含 `-wal`） | 卷占用告警的分子 |
| `db.walBytes` | `-wal` 文件字节 | 长时间不 checkpoint 会一直涨；停服后应为 0。`walBytes>0` 时 `dataBytes` 会比 `fileBytes` 大（已提交的帧还在 `-wal` 里），两边只盯一个会算错 |

`freeBytes / dataBytes` 长期 > 50% 且盘吃紧 → 排一次停机窗口做 `compact`，而不是继续调小保留期。

## 7. 孤儿字节（`objects/` 里不在库中的 id）

```sh
# 只报告（默认）：只读扫描 objects/，不建目录、不清 tmp 草稿、不改任何文件
docker run --rm -v anotify-data:/data ghcr.io/zzjcool/anotify:latest \
  spool orphans --db /data/anotify.db --root /data/artifacts

# 清除孤儿（只删 objects/ 里「不在库中」的 id）
docker run --rm -v anotify-data:/data ghcr.io/zzjcool/anotify:latest \
  spool orphans --db /data/anotify.db --root /data/artifacts --delete
```

两类输出要分清：

- `orphans` / `orphan_bytes`：盘上有、库里没有。典型成因是「迁移时只删了 DB、保留 artifacts」，
  或换过一次库。`--delete` 才会删。
- `missing`：**有活动 manifest** 的对象行在盘上找不到字节（§4 的数据丢失信号，口径见 §4）。

`ignored=N` 是 `objects/` 下**名字不合法或不是普通文件**的条目，命令一律不碰（`..`、符号链接、
子目录都在这一类），`--delete` 也不会删它们。

两个模式的副作用不一样：`--delete` 要打开产物池（`resultspool.New`），它会建出 `root/objects` 与 `root/tmp`、
把 `root`/`objects`/`tmp` 显式 chmod 0700，并顺手清掉 `tmp/` 下超过 1 分钟的 `draft-*` 草稿；
默认的只报告模式不走这条路，是纯只读扫描。自动 GC 只看 `tmp/` 草稿，**永远不扫 `objects/`**：
误判一次就是删掉唯一的字节，所以孤儿清理只做成手动维修命令。

## 8. 演练记录（2026-12-09）

在一份临时目录里按 §2 → §4 → §5 → §7 原样跑过（`go build ./cmd/server` 出的二进制 + `sqlite3`）：

| 步骤 | 命令 | 结果 |
| --- | --- | --- |
| 建库 | 空目录开一次库（`store.Open`，与服务启动同一段迁移） | `page_count=152 freelist=0 file_bytes=622592` |
| 灌数据（产物表四千行） | `sqlite3 … INSERT` | `page_count=218 data_bytes=892928 file_bytes=876544 wal_bytes=24752` |
| 删空 | `sqlite3 … DELETE` | `freelist=62 free_bytes=253952`，`page_count` 一页没降（§6） |
| 自检 | `anotify db verify --db …` | `integrity=ok foreign_key=ok foreign_key_issues=0` |
| 缩容 | `anotify db compact --db … --yes` | `page_count=218 → 156`、`freelist=62 → 0`、`reclaimed_bytes=253952` |
| 孤儿 | `anotify spool orphans --db … --root …` | `objects=1 ignored=3 known=0 orphans=1 orphan_bytes=4 missing=0`（`not-an-id.tmp`、子目录、符号链接都不碰）；`--delete` 后 `deleted=1 failed=0`，`ignored` 那三个原样留着 |
| 只报告模式 | 同一个 root 里放一份 2 小时前的 `tmp/draft-*`，再跑一次（不带 `--delete`） | 草稿还在，`objects/` 没被动过，也没新建目录 |
| 缺字节 | 库里加一条活动 manifest、盘上不放字节 | `missing=1` + stderr 警告，exit 1 |
| 从未发布的 object 行 | 只加 object 行（没有 manifest） | `missing=0`、exit 0（§4 的口径，不算丢字节） |
| 外键违规 | 关掉外键插一条孤儿上传行 | `integrity=ok foreign_key=failed foreign_key_issues=3` + 三条 `foreign_key: table=…`，exit 1 |
| 坏库 | 把产物表的根页写成 `0xFF` | `integrity=failed` + `*** in database main ***` / `btreeInitPage() returns error code 11` 原文，exit 1 |
| checkpoint busy | 另一连接持读快照，再 `compact --yes` | `wal checkpoint 被占用（busy=1）`，exit 1 |
| 停服拷贝 → 恢复 | `tar -czf` → `tar -xzf` 到新目录 | 恢复目录 `db verify` 仍 `ok`（`artifacts/` 也在） |
| 热拷对照 | 服务运行期插一行后只拷主库 vs 整目录 | 只拷主库那份读回 `count=0`，整目录那份 `count=1` —— §2 的反面证据 |

演练脚本可原样重跑：把上面的路径换成你自己的即可；`missing≠0` 就是恢复不完整的信号。
