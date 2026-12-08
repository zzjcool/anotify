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
# 在线一致快照（含 -wal 里已提交的内容；不要 cp 正在写的库）
sqlite3 /data/anotify.db ".backup '/backup/anotify.db'"

# 或者输出一份紧凑副本（顺带压缩 freelist）
sqlite3 /data/anotify.db "VACUUM INTO '/backup/anotify.db'"
```

产物字节与库快照是两条流，**顺序必须是「先 rsync 字节，再拍 DB 快照」**：

```sh
rsync -a --delete /data/artifacts/objects/ /backup/artifacts/objects/
sqlite3 /data/anotify.db ".backup '/backup/anotify.db'"
```

反过来（先拍库、后拷字节）会漏掉快照之后新上传的对象。先拷字节是安全的：字节只有在
`purged_at` 写过之后才会删，所以快照里的行永远能找到更早拷过的那份字节。

## 4. 恢复 + 自检

```sh
docker stop anotify

# 1) 放回原路径（属主与运行用户一致；目录 0700、文件 0600）
tar -xzf backup/anotify-20261207-120000.tgz -C /data

# 2) 自检：integrity_check + foreign_key_check（一条不许漏）
anotify db verify --db /data/anotify.db
# db=/data/anotify.db integrity=ok foreign_key_issues=0

# 3) 字节与元数据对账
anotify spool orphans --db /data/anotify.db --root /data/artifacts
# root=/data/artifacts db=/data/anotify.db objects=... ignored=0 known=... orphans=0 orphan_bytes=0 missing=0

# 4) 起服
docker start anotify
```

判定口径：

- `integrity=ok` 且 `foreign_key_issues=0` 才继续；`integrity=failed` 后面会逐条列出
  `PRAGMA integrity_check` 的原文（截断的库会报 `*** in database main ***` 之类的行）。
- `missing=N`（N≠0）= 库里有对象行、盘上没有字节：下载会 410，且行仍是 `purged_at IS NULL`。
  **不要**靠让它「过期」来清掉——那是用删元数据的方式掩盖丢数据。补齐字节，或明确接受丢这批产物。
- `orphans=M`（M≠0）= `objects/` 里有库中不存在的 id：见 §7，默认不动。
- 没有二进制可用时，两条自检等价的 SQL：

```sh
sqlite3 /data/anotify.db "PRAGMA integrity_check; PRAGMA foreign_key_check;"
```

`db verify` / `db stats` / `db compact` 都会像服务一样打开库（会应用幂等迁移），**库文件必须可写**。
只读挂载上的副本先拷贝到可写目录再自检。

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
before page_size=4096 page_count=226 freelist=70 data_bytes=925696 free_bytes=286720 file_bytes=925696 wal_bytes=0
after  page_size=4096 page_count=156 freelist=0  data_bytes=638976 free_bytes=0      file_bytes=638976 wal_bytes=0
reclaimed_bytes=286720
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
# 只报告（默认）：不改任何文件
anotify spool orphans --db /data/anotify.db --root /data/artifacts

# 清除孤儿（只删 objects/ 里「不在库中」的 id）
anotify spool orphans --db /data/anotify.db --root /data/artifacts --delete
```

两类输出要分清：

- `orphans` / `orphan_bytes`：盘上有、库里没有。典型成因是「迁移时只删了 DB、保留 artifacts」，
  或换过一次库。`--delete` 才会删。
- `missing`：库里有、盘上没有（§4 的数据丢失信号）。

`ignored=N` 是 `objects/` 下**名字不合法或不是普通文件**的条目，命令一律不碰（`..`、符号链接、
子目录都在这一类）。自动 GC 只看 `tmp/` 草稿，**永远不扫 `objects/`**：误判一次就是删掉唯一的字节，
所以孤儿清理只做成手动维修命令。

## 8. 演练记录（2026-12-09）

在一份临时目录里按 §2 → §4 → §5 → §7 原样跑过（`go build ./cmd/server` 出的二进制 + `sqlite3`）：

| 步骤 | 命令 | 结果 |
| --- | --- | --- |
| 建库 | 起一次服务再停掉 | `page_count=152 freelist=0 file_bytes=622592` |
| 灌数据（产物表四千行） | `sqlite3 … INSERT` | `page_count=226 data_bytes=925696 file_bytes=909312 wal_bytes=24752` |
| 删空 | `sqlite3 … DELETE` | `freelist=70 free_bytes=286720`，`file_bytes` 一字节没降（§6） |
| 自检 | `anotify db verify --db …` | `integrity=ok foreign_key_issues=0` |
| 缩容 | `anotify db compact --db … --yes` | `page_count=226 → 156`、`freelist=70 → 0`、`reclaimed_bytes=286720` |
| 孤儿 | `anotify spool orphans --db … --root …` | `orphans=1 orphan_bytes=12 missing=0 ignored=1`（`not-an-id.tmp` 不碰）；`--delete` 后 `deleted=1 failed=0` |
| 缺字节 | 库里加一行、盘上不放字节 | `missing=1` + stderr 警告，exit 1 |
| 停服拷贝 → 恢复 | `tar -czf` → `tar -xzf` 到新目录 | 恢复目录 `db verify` 仍 `ok`，`PRAGMA integrity_check` 回 `ok` |
| 热拷对照 | 服务运行期插一行后只拷主库 vs 整目录 | 只拷主库的那份读回少一行（`-wal` 里的事务丢了），整目录那份是全的 —— §2 的反面证据 |

演练脚本可原样重跑：把上面的路径换成你自己的即可；`missing≠0` 就是恢复不完整的信号。
