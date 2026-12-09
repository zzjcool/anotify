// Package resultstore 是节点上的系统结果目录：双流日志、托管产物副本、attempt
// 元数据与有限保留（GC）。
//
// 三条硬边界（capability.md §8.4 / ARTIFACT-HANDOFF §3）：
//
//  1. **只删自己创建并记录的路径**：GC 只处理 result root 下的 attempt 目录、以及
//     meta 里登记的 system work dir（必须在 work root 下）；用户 workDir 永不删除。
//  2. **独立副本**：导出产物先安全复制到系统结果目录，result.artifacts 指向副本，
//     不是用户 workDir 里的原文件；复制拒绝符号链接与越界路径。
//  3. **活动任务不删**：调用方把当前在跑的 taskId 传进来，GC 跳过它们。
//
// 元数据（meta.json）是重启后安全 GC 的唯一依据：目录名只是 hex 编码的 taskId，
// 真实 taskId / attempt / TTL / 系统目录都在 meta 里；读不懂的 meta 一律不删。
package resultstore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/atomicfile"
	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// 导出上限引用 A1 共享常量（protocol/artifact_transfer.go），不在这里再写一份。
const (
	// MaxArtifactBytes 是单个导出文件上限（16 MiB）。
	MaxArtifactBytes = protocol.MaxArtifactTransferBytes
	// MaxAttemptArtifactBytes 是单个 attempt 的导出合计上限（64 MiB）。
	MaxAttemptArtifactBytes = protocol.MaxAttemptArtifactBytes
	// MaxArtifacts 是单个 attempt 最多的导出条目数。
	MaxArtifacts = protocol.MaxArtifactTransferItems
	// ManifestPathPrefix 是托管 manifest 的逻辑名前缀。逻辑名不带宿主目录前缀
	// （用户 workDir / 系统目录都不出现），下载 basename 与 API 展示都稳定。
	ManifestPathPrefix = "artifacts"
	// ExportRootPrefix 是每 attempt 系统导出目录的名字前缀（A2）。
	// 目录名带唯一随机后缀：两个任务共享同一 workDir、同 task 重试、旧 attempt
	// 短时重叠都不会写进同一个导出目录，节点只枚举自己 attempt 的那个。
	ExportRootPrefix = "export-"
	// DefaultMaxAttempts 是结果根下保留的 attempt 目录条数上限（DEVELOPMENT.md 的「最多 2000 个」）。
	DefaultMaxAttempts = 2000
)

// MetaFileName 是 attempt 元数据文件名（写入路径只有 atomicfile：先 fsync 再 rename）。
const MetaFileName = "meta.json"

// LogsDirName / StdoutFileName / StderrFileName 是双流日志布局。
const (
	LogsDirName    = "logs"
	StdoutFileName = "stdout.log"
	StderrFileName = "stderr.log"
)

// Manifest 是托管副本的一条：逻辑相对路径 + 内容摘要 + 字节数。
type Manifest struct {
	// Path 是相对结果目录的逻辑名（`artifacts/<相对路径>`），不含宿主目录前缀。
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Record 是 attempt 元数据（重启后 GC / ops 读取的唯一事实源）。
// Locks 记的是本次执行占着的节点资源锁（已展开的名字 + 模式）：Recover 靠它恢复节点侧第二道闸。
type Record struct {
	TaskID     string `json:"taskId"`
	Namespace  string `json:"namespace,omitempty"`
	Node       string `json:"node"`
	Attempt    int    `json:"attempt"`
	Capability string `json:"capability"`
	Digest     string `json:"digest"`
	// TTL 是本次 attempt 钉住的结果保留期（秒）；0 = 永不清理。
	TTL int `json:"ttlSec"`
	// Phase 是终态；运行中为 "running"（崩溃后按 TTL 过期，不当作活动任务）。
	Phase string `json:"phase"`
	// SystemWorkDir 非空 = 这个目录是系统创建并拥有的（可被 GC 删除）。
	SystemWorkDir string `json:"systemWorkDir,omitempty"`
	// UserWorkDir 是用户指定的目录（仅为诊断记录，GC 永不删除）。
	UserWorkDir string `json:"userWorkDir,omitempty"`
	// Slot 是本次执行占用的物理槽位（A3；presence：缺失 = 旧记录/未知）。
	Slot  *int            `json:"slot,omitempty"`
	Locks []artifact.Lock `json:"locks,omitempty"`
	// LeaseID / PGID 是重启后核查「进程组是否真的回收」的持久事实（A3）。
	// PGID=0 = 尚未 spawn 或未知；Reaped 只在节点确认回收后置 true。
	LeaseID     string `json:"leaseId,omitempty"`
	PGID        int    `json:"pgid,omitempty"`
	BootID      string `json:"bootId,omitempty"`      // /proc/sys/kernel/random/boot_id（#797）
	LeaderStart int64  `json:"leaderStart,omitempty"` // leader 的 /proc/<pid>/stat 第 22 字段（#797）
	// PreCheckPGID 一系是 resume 预检进程组的身份（#927）：它与 task 进程组（PGID…）不是同一个，崩溃在预检窗口时只能靠它认领（#797）。
	PreCheckPGID   int    `json:"preCheckPgid,omitempty"`
	PreCheckBootID string `json:"preCheckBootId,omitempty"`
	PreCheckStart  int64  `json:"preCheckStart,omitempty"`
	Reaped         bool   `json:"reaped,omitempty"`
	// AckOwed/AckSent = 欠一条 reaped 回执 / 它是否已送达（cancel 路径才欠）；只许经 Store.MarkAckOwed/MarkAckSent 写：Attempt.writeMeta 整体覆盖会把它冲掉。
	AckOwed bool `json:"ackOwed,omitempty"`
	AckSent bool `json:"ackSent,omitempty"`

	ResultFrame   *protocol.TaskResultFrame `json:"resultFrame,omitempty"`
	ResultAckOwed bool                      `json:"resultAckOwed,omitempty"`
	ResultAckSent bool                      `json:"resultAckSent,omitempty"`
	ResultReplays int                       `json:"resultReplays,omitempty"`

	CreatedAt  time.Time  `json:"createdAt"`
	FinishedAt time.Time  `json:"finishedAt,omitempty"`
	Manifest   []Manifest `json:"manifest"`
}

// Store 是结果根 + 系统 work 根。
type Store struct {
	// Root 是结果目录根（<dataDir>/results）。
	Root string
	// WorkRoot 是系统创建的任务目录根（status.workRoot）。
	WorkRoot    string
	Clock       clock.Clock
	MaxAttempts int

	// live 是同进程活跃日志索引写入者的私有登记（R9-A）：key = logs 目录绝对路径，只用于读侧区分「正常活跃的零记录」与「崩溃留下的 header-only」。
	liveMu sync.Mutex
	live   map[string]*LogRecorder

	// metaMu 串行化 meta 的读-改-写与整体写：写入者分布在读循环、attempt 协程与复核协程里。
	metaMu sync.Mutex

	// cursorMu 保护 cursors（#810 review）：索引只追加，实时跟随每秒读一次，
	// 没有续读点就得把整份档案从头解析一遍。前置条件不成立就退回完整扫描。
	cursorMu sync.Mutex
	cursors  map[string]logIndexCursor
}

// maxLogIndexCursors 是续读点表的硬上限：超了直接清空（退回完整扫描，不无界增长）。
const maxLogIndexCursors = 1024

// logIndexCursor 是续读点：最后一条记录序号 + 绝对字节偏移 + 偏移前那段字节的摘要。
type logIndexCursor struct {
	sequence int
	offset   int64
	// tail 是 offset 之前 logIndexCursorTailBytes 字节的 sha256：追加不改、截断重建（O_TRUNC）会改，所以它是「索引仍从同一个 offset 续下去」的判据（#810 review 3）。
	tail [sha256.Size]byte
}

const logIndexCursorTailBytes = 256

func (s *Store) cursorFor(path string, afterSequence int, f *os.File) (logIndexCursor, bool) {
	if s == nil || afterSequence <= 0 || f == nil {
		return logIndexCursor{}, false
	}
	s.cursorMu.Lock()
	cur, ok := s.cursors[path]
	s.cursorMu.Unlock()
	if !ok || cur.sequence != afterSequence {
		return logIndexCursor{}, false
	}
	tail, err := logIndexTailDigest(f, cur.offset)
	if err != nil || tail != cur.tail {
		return logIndexCursor{}, false
	}
	return cur, true
}

// logIndexTailDigest 算 [offset-N, offset) 的摘要；offset 超过文件长度时报错 = 指纹不成立。
func logIndexTailDigest(f *os.File, offset int64) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	start := offset - logIndexCursorTailBytes
	if start < 0 {
		start = 0
	}
	if offset <= start {
		return sum, nil
	}
	buf := make([]byte, offset-start)
	if _, err := f.ReadAt(buf, start); err != nil {
		return sum, err
	}
	return sha256.Sum256(buf), nil
}

func (s *Store) rememberCursor(path string, sequence int, offset int64, tail [sha256.Size]byte) {
	if s == nil || path == "" || sequence <= 0 || offset <= 0 {
		return
	}
	s.cursorMu.Lock()
	defer s.cursorMu.Unlock()
	if s.cursors == nil {
		s.cursors = make(map[string]logIndexCursor)
	}
	if len(s.cursors) >= maxLogIndexCursors {
		s.cursors = make(map[string]logIndexCursor)
	}
	s.cursors[path] = logIndexCursor{sequence: sequence, offset: offset, tail: tail}
}

func (s *Store) registerLive(key string, r *LogRecorder) {
	if s == nil || key == "" || r == nil {
		return
	}
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.live == nil {
		s.live = make(map[string]*LogRecorder)
	}
	s.live[key] = r
}

// unregisterLive 注销写入者；只有当前登记的还是同一个 recorder 才删（重开竞态安全）。
func (s *Store) unregisterLive(key string, r *LogRecorder) {
	if s == nil || key == "" {
		return
	}
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.live[key] == r {
		delete(s.live, key)
	}
}

func (s *Store) liveLogRecorder(key string) *LogRecorder {
	if s == nil || key == "" {
		return nil
	}
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	return s.live[key]
}

// New 构造（目录可尚不存在）。
func New(root, workRoot string) *Store {
	return &Store{Root: root, WorkRoot: workRoot, MaxAttempts: DefaultMaxAttempts}
}

func (s *Store) now() time.Time { return clock.OrReal(s.Clock).Now() }

// Attempt 是一次 attempt 的结果目录句柄。
type Attempt struct {
	store  *Store
	dir    string
	record Record
	// openIndexPublished 是索引打开器的私有测试 seam（生产恒为 nil）：openLogIndexFS 在把 recorder
	// 登记进 live 表（即对读侧发布）的边界调用一次，用来确定性钉住「已登记、初始化尚未完成」的窗口。
	openIndexPublished func(*LogRecorder)
}

func (a *Attempt) Dir() string { return a.dir }

func (a *Attempt) Record() Record {
	out := a.record
	out.Manifest = append([]Manifest(nil), a.record.Manifest...)
	return out
}

// Begin 创建 attempt 结果目录（0700）、日志目录与初始 meta（phase=running）。
func (s *Store) Begin(rec Record) (*Attempt, error) {
	if strings.TrimSpace(rec.TaskID) == "" {
		return nil, errors.New("resultstore: taskId 为空")
	}
	if rec.Attempt < 1 {
		return nil, errors.New("resultstore: attempt 必须 ≥1")
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = s.now()
	}
	if rec.Phase == "" {
		rec.Phase = "running"
	}
	if rec.Manifest == nil {
		rec.Manifest = []Manifest{}
	}
	dir := filepath.Join(s.Root, hexName(rec.TaskID), strconv.Itoa(rec.Attempt))
	if err := mkdirOwned(s.Root, dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, LogsDirName), 0o700); err != nil {
		return nil, fmt.Errorf("resultstore: 创建日志目录: %w", err)
	}
	a := &Attempt{store: s, dir: dir, record: rec}
	if err := a.writeMeta(); err != nil {
		return nil, err
	}
	return a, nil
}

// mkdirOwned 逐级创建 root 下的目录，拒绝把已存在的符号链接当目录用。
func mkdirOwned(root, dir string) error {
	if !under(root, dir) {
		return fmt.Errorf("resultstore: %s 不在结果根 %s 下", dir, root)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("resultstore: 创建结果根: %w", err)
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("resultstore: 结果根 %s 不是普通目录", root)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("resultstore: 创建 attempt 目录: %w", err)
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("resultstore: attempt 目录 %s 不是普通目录", dir)
	}
	return nil
}

func (a *Attempt) OpenLogs() (stdout, stderr *os.File, err error) {
	stdout, err = a.OpenLogFile(StdoutFileName)
	if err != nil {
		return nil, nil, err
	}
	stderr, err = a.OpenLogFile(StderrFileName)
	if err != nil {
		_ = stdout.Close()
		return nil, nil, err
	}
	return stdout, stderr, nil
}

// OpenLogFile 打开一条日志流（0600，截断重建）。
func (a *Attempt) OpenLogFile(name string) (*os.File, error) {
	if name != StdoutFileName && name != StderrFileName {
		return nil, fmt.Errorf("resultstore: 未知日志流 %q", name)
	}
	f, err := os.OpenFile(filepath.Join(a.dir, LogsDirName, name),
		os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("resultstore: 打开 %s: %w", name, err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (a *Attempt) Finish(phase string, manifest []Manifest, finishedAt time.Time) error {
	return a.FinishResult(phase, manifest, finishedAt, nil)
}

// FinishResult 写入终态、托管 manifest 与还没拿到 result.ack 的 task.result 事实。
//
// 三件事必须在同一次写里落盘：分两步写会在中间窗口丢掉唯一一份已完成结果，重启后
// 中枢只能等租约过期按 maxAttempts 重跑（重副作用 + 算力浪费）。frame 非空即记一条欠账，
// 重启由 Store.PendingResultAckRecords 取回原文补发——中枢对同事实重放是幂等的。
//
// frame 为 nil 只写终态，不擦已落盘的事实：收尾写不是撤销通道（重启恢复过的 frame 不能被
// 一次「授权已停」的收尾抹掉），撤销只走 DiscardResultOwed。
func (a *Attempt) FinishResult(phase string, manifest []Manifest, finishedAt time.Time, frame *protocol.TaskResultFrame) error {
	a.record.Phase = phase
	a.record.FinishedAt = finishedAt
	if manifest == nil {
		manifest = []Manifest{}
	}
	a.record.Manifest = manifest
	if frame != nil {
		a.record.ResultFrame = frame
		a.record.ResultAckOwed = true
		a.record.ResultReplays = 0
	}
	return a.writeMeta()
}

// writeMeta 原子写 meta（0600）。与 mutateMeta 共用 metaMu：整体覆盖与读-改-写不能交错。
func (a *Attempt) writeMeta() error {
	a.store.metaMu.Lock()
	defer a.store.metaMu.Unlock()
	data, err := json.Marshal(a.record)
	if err != nil {
		return fmt.Errorf("resultstore: 编码 meta: %w", err)
	}
	return atomicfile.Write(filepath.Join(a.dir, MetaFileName), data, 0o600, atomicfile.Options{DirSync: true})
}

// SetSlot 持久记录本次执行的物理槽位（A3）。
func (a *Attempt) SetSlot(slot *int) error {
	a.record.Slot = slot
	return a.writeMeta()
}

// SetLeaseID 持久记录本次执行的 leaseId（重启/历史回收用）。
func (a *Attempt) SetLeaseID(id string) error {
	a.record.LeaseID = id
	return a.writeMeta()
}

// SetPGID 在 spawn 后把进程组身份写进 meta（重启核查用）。
//
// 光有 pgid 不足以在重启后认领进程组：宿主机重启过（boot_id 变了）或长时间
// 运行让 pid 回绕复用时，同一个 pgid 指向的是别人的进程组（#797）。所以同时记
// 下开机标识与 leader 的 starttime，Recover 只在两者都对上时才敢 kill(-pgid)。
// 读不到（非 Linux / 进程已消失）留空，Recover 退回「只看存活」的老判据。
func (a *Attempt) SetPGID(pgid int) error {
	a.record.PGID = pgid
	a.record.BootID = BootID()
	if start, ok := ProcStartTime(pgid); ok {
		a.record.LeaderStart = start
	} else {
		a.record.LeaderStart = 0
	}
	return a.writeMeta()
}

// SetPreCheckPGID 在 resume 预检 spawn 后落盘该进程组的身份（#927）：它不进 rec.PGID
// 那条账（task 进程还没 spawn），不落盘则崩溃在预检窗口后孤儿组凭据全无（#797）。
func (a *Attempt) SetPreCheckPGID(pgid int) error {
	a.record.PreCheckPGID = pgid
	a.record.PreCheckBootID = BootID()
	if start, ok := ProcStartTime(pgid); ok {
		a.record.PreCheckStart = start
	} else {
		a.record.PreCheckStart = 0
	}
	return a.writeMeta()
}

// ClearPreCheckPGID 在预检结束后清掉预检组身份（组已被回收或已确认消失）。
func (a *Attempt) ClearPreCheckPGID() error {
	if a.record.PreCheckPGID == 0 {
		return nil
	}
	a.record.PreCheckPGID = 0
	a.record.PreCheckBootID = ""
	a.record.PreCheckStart = 0
	return a.writeMeta()
}

// GroupIdentity 是「记录里那个 pgid 现在还是不是本节点的进程组」的判定结果（#927）。
// 它取代此前的三个谓词（OwnsProcessGroup / ProcessGroupReused / ReclaimableGroup）：
// 同一批 /proc 事实只算一次，调用方必须显式选一个分支，不许再挑最宽松的谓词蒙过去。
type GroupIdentity int

const (
	// GroupNotOurs 是「没有可认领的组」（PGID<=0）。
	GroupNotOurs GroupIdentity = iota
	// GroupReused 是「号已经被别人占用了」：开机标识变了，或 leader 的 starttime 变了。
	// 这两种情况本节点那条执行都已确定不在，绝不能 kill(-pgid)（#797）。
	GroupReused
	// GroupReclaimable 是「同一次开机、没有复用证据，但证明不了 leader 还是原来那个」：leader 已退出而组里还有成员（内核不回收非空组的 pgid），可以回收，但别指望 leader 还在（#750 / #797 review）。
	GroupReclaimable
	// GroupOwned 是「开机标识与 leader starttime 都对上」：就是本节点当初启动的那个组。
	// 缺身份字段的老记录（#797 升级前写的 meta）也归这一档：退回「只看 pgid 存活」的旧判据。
	GroupOwned
)

// Owned 报告能否证明这个组仍是本节点当初启动的那一个。
func (id GroupIdentity) Owned() bool { return id == GroupOwned }

// Reused 报告号是否已被别人占用。
func (id GroupIdentity) Reused() bool { return id == GroupReused }

// Reclaimable 报告这个组能否被 kill(-pgid) 安全回收：期限收割必须用它而不是 Owned，
// 按 Owned 卡会让「leader 先死、子进程忽略 SIGTERM」的组永久不收、槽位无声泄漏（#797 review）。
func (id GroupIdentity) Reclaimable() bool { return id == GroupOwned || id == GroupReclaimable }

// GroupIdentity 算 rec 记的进程组现在的身份。
func (rec Record) GroupIdentity() GroupIdentity {
	return groupIdentity(rec.PGID, rec.BootID, rec.LeaderStart)
}

// PreCheckIdentity 算 rec 记的 resume 预检进程组现在的身份（#927）：它不是 task 进程组。
func (rec Record) PreCheckIdentity() GroupIdentity {
	return groupIdentity(rec.PreCheckPGID, rec.PreCheckBootID, rec.PreCheckStart)
}

func groupIdentity(pgid int, bootID string, leaderStart int64) GroupIdentity {
	if pgid <= 0 {
		return GroupNotOurs
	}
	if bootID != "" {
		if boot := BootID(); boot != "" && boot != bootID {
			return GroupReused
		}
	}
	if leaderStart > 0 {
		start, ok := ProcStartTime(pgid)
		switch {
		case !ok:
			return GroupReclaimable
		case start != leaderStart:
			return GroupReused
		default:
			return GroupOwned
		}
	}
	return GroupOwned
}

// SetReaped 在 Finish 前记录回收事实（Finish 会一起落盘）。
func (a *Attempt) SetReaped(reaped bool) { a.record.Reaped = reaped }

// MarkReaped 持久记录「进程组是否已确认回收」。
func (a *Attempt) MarkReaped(reaped bool) error {
	a.record.Reaped = reaped
	return a.writeMeta()
}

func needsAckDelivery(rec Record) bool {
	return rec.AckOwed && rec.Reaped && !rec.AckSent && rec.Slot != nil
}

func needsResultDelivery(rec Record) bool {
	return rec.ResultAckOwed && !rec.ResultAckSent && rec.ResultFrame != nil
}

// DefaultResultOwedMaxAge 是一条未确认 task.result 的自身期限：FinishedAt 之后这么久仍收不到
// result.ack，GC 就撤掉欠账并交给 resultTtlSec 的常规回收。
//
// 取两个中枢默认租约窗口，因为可接受窗口由中枢租约界定（重放只有在剩余租约内才被接受）：
// 第一个窗口给重启后的第一次补发，第二个窗口给节点自己的 ResultAckWait 摘下来的那次。
const DefaultResultOwedMaxAge = 2 * protocol.DefaultLeaseTTL

// RunningRecords returns records whose task phase is running.
func (s *Store) RunningRecords() ([]Record, error) {
	return s.scanRecords(func(rec Record) bool { return rec.Phase == "running" })
}

// UnreapedRecords returns all known records not physically reaped, regardless
// of task phase. A terminal task can still own a live process group.
func (s *Store) UnreapedRecords() ([]Record, error) {
	return s.scanRecords(func(rec Record) bool { return !rec.Reaped })
}

// PendingAckRecords 返回欠一条 reaped 回执、还没送达、且带 slot 的记录（重启后按盘上事实补发；老 meta 无 AckOwed = 不欠）。
func (s *Store) PendingAckRecords() ([]Record, error) {
	return s.scanRecords(needsAckDelivery)
}

// PendingResultAckRecords 返回已算出、还没被 result.ack 确认、且带完整 frame 的记录（老 meta 无标记 = 不欠）。
func (s *Store) PendingResultAckRecords() ([]Record, error) {
	return s.scanRecords(needsResultDelivery)
}

func (s *Store) scanRecords(include func(Record) bool) ([]Record, error) {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Record
	for _, taskEntry := range entries {
		if !taskEntry.IsDir() {
			continue
		}
		taskDir := filepath.Join(s.Root, taskEntry.Name())
		attempts, err := os.ReadDir(taskDir)
		if err != nil {
			continue
		}
		for _, attEntry := range attempts {
			if !attEntry.IsDir() {
				continue
			}
			rec, err := readMeta(filepath.Join(taskDir, attEntry.Name()))
			if err != nil || hexName(rec.TaskID) != taskEntry.Name() {
				continue
			}
			if include(rec) {
				out = append(out, rec)
			}
		}
	}
	return out, nil
}

// MarkReaped 是恢复扫描用的便捷入口（按 taskId/attempt 更新 meta 的回收事实）；记录已被 GC 时不是错误：
// 没有 meta 就没有可补记的事实。
func (s *Store) MarkReaped(taskID string, attempt int, reaped bool) error {
	err := s.mutateMeta(taskID, attempt, func(rec *Record) bool {
		rec.Reaped = reaped
		if reaped && rec.Phase == "running" {
			rec.Phase = "failed"
			rec.FinishedAt = s.now().UTC()
		}
		return true
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) MarkAckOwed(taskID string, attempt int, owed bool) error {
	err := s.mutateMeta(taskID, attempt, func(rec *Record) bool {
		rec.AckOwed = owed
		return true
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) MarkAckSent(taskID string, attempt int, sent bool) error {
	err := s.mutateMeta(taskID, attempt, func(rec *Record) bool {
		rec.AckSent = sent
		return true
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// DiscardResultOwed 撤掉一条再也不会被接受的 task.result 欠账（取消 / 失租约 / 超过送达期限），
// 连同 frame 与补发计数一起清掉：留下它会让重启后的补发与中枢的裁定对撞。
//
// leaseID 非空时只撤这条租约的欠账：内存 pending 与盘上事实必须同一个判据，否则会出现
// 「内存还在补发、盘上已不欠账（重启后事实消失）」的分裂。leaseID 为空 = 无条件（GC 的期限收尾）。
func (s *Store) DiscardResultOwed(taskID string, attempt int, leaseID string) error {
	err := s.mutateMeta(taskID, attempt, func(rec *Record) bool {
		if leaseID != "" && rec.LeaseID != leaseID {
			return false
		}
		rec.ResultAckOwed = false
		rec.ResultAckSent = false
		rec.ResultFrame = nil
		rec.ResultReplays = 0
		return true
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// MarkResultReplay 持久记录这条 task.result 已经补发出去 n 次（跨重启累计的上界，见
// runner 的 ResultReplayLimit）。
func (s *Store) MarkResultReplay(taskID string, attempt, n int) error {
	err := s.mutateMeta(taskID, attempt, func(rec *Record) bool {
		rec.ResultReplays = n
		return true
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// MarkResultAckSent 持久记录「这条 task.result 已被 result.ack 确认」（accepted 真假都算确认）。
func (s *Store) MarkResultAckSent(taskID string, attempt int, sent bool) error {
	err := s.mutateMeta(taskID, attempt, func(rec *Record) bool {
		rec.ResultAckSent = sent
		return true
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// mutateMeta 是对 meta 的唯一读-改-写入口；mutate 返回 false 表示无需写盘（判据不匹配）。
func (s *Store) mutateMeta(taskID string, attempt int, mutate func(*Record) bool) error {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	dir := filepath.Join(s.Root, hexName(taskID), strconv.Itoa(attempt))
	metaPath := filepath.Join(dir, MetaFileName)
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return err
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return err
	}
	if !mutate(&rec) {
		return nil
	}
	data, err := json.Marshal(&rec)
	if err != nil {
		return err
	}
	return atomicfile.Write(metaPath, data, 0o600, atomicfile.Options{DirSync: true})
}

// NewExportDir 创建本 attempt 专属的系统导出目录（A2）。
//
// 位置：`<attempt 结果目录>/export-<16 hex>`，0700、绝对路径、唯一随机后缀。
// 它由节点创建并拥有（随 attempt 结果目录一起按 resultTtlSec 清理），绝不放在
// 用户 workDir 里、也不创建/删除用户工作目录内的专用目录。
func (a *Attempt) NewExportDir() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("resultstore: 生成导出目录随机后缀: %w", err)
	}
	dir := filepath.Join(a.dir, ExportRootPrefix+hex.EncodeToString(buf[:]))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("resultstore: 创建导出目录 %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("resultstore: 导出目录 %s 不是普通目录", dir)
	}
	return dir, nil
}

// ExportDir 安全枚举本 attempt 的导出目录并托管复制（A2 的正式入口语义）。
//
// 规则：
//   - 目录必须是本 attempt 结果目录下直接子目录且带 ExportRootPrefix（不信任外部路径）；
//   - 只接受普通文件：符号链接、目录以外的特殊文件、越界路径一律明确报错；
//   - 单文件 16MiB / 合计 64MiB / 最多 32 项（不静默截断）；
//   - 逻辑名 = `artifacts/<相对导出目录的路径>`（不含宿主路径前缀）；
//   - **空目录是真空**：返回 []（不是错误，也不是"未实现"占位）。
func (a *Attempt) ExportDir(dir string) ([]Manifest, error) {
	manifest := []Manifest{}
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("resultstore: 导出目录为空")
	}
	clean := filepath.Clean(dir)
	if filepath.Dir(clean) != filepath.Clean(a.dir) ||
		!strings.HasPrefix(filepath.Base(clean), ExportRootPrefix) {
		return nil, fmt.Errorf("resultstore: 导出目录 %s 不是本 attempt 的系统导出目录", dir)
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, fmt.Errorf("resultstore: 检查导出目录: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("resultstore: 导出目录 %s 是符号链接，拒绝读取", clean)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("resultstore: 导出目录 %s 不是目录", clean)
	}
	dstRoot := filepath.Join(a.dir, ManifestPathPrefix)
	var (
		total   int64
		walkErr error
	)
	err = filepath.WalkDir(clean, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(clean, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			walkErr = fmt.Errorf("resultstore: 导出目录里有符号链接 %q（拒绝跟随/越界）", rel)
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			walkErr = fmt.Errorf("resultstore: 导出条目 %q 不是普通文件", rel)
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		size := info.Size()
		if size > MaxArtifactBytes {
			walkErr = fmt.Errorf("resultstore: 导出文件 %q 有 %d 字节，超过单文件上限 %d",
				rel, size, MaxArtifactBytes)
			return walkErr
		}
		total += size
		if total > MaxAttemptArtifactBytes {
			walkErr = fmt.Errorf("resultstore: 导出合计超过 attempt 上限 %d", MaxAttemptArtifactBytes)
			return walkErr
		}
		if len(manifest) >= MaxArtifacts {
			walkErr = fmt.Errorf("resultstore: 导出条目超过上限 %d", MaxArtifacts)
			return walkErr
		}
		logical := filepath.ToSlash(filepath.Join(ManifestPathPrefix, rel))
		sha, copied, err := copyOwned(path, filepath.Join(dstRoot, rel))
		if err != nil {
			return err
		}
		if copied != size {
			walkErr = fmt.Errorf("resultstore: 导出文件 %q 复制时大小变化（%d → %d）", rel, size, copied)
			return walkErr
		}
		manifest = append(manifest, Manifest{Path: logical, SHA256: sha, Size: copied})
		return nil
	})
	if err != nil {
		if walkErr != nil {
			return nil, walkErr
		}
		return nil, fmt.Errorf("resultstore: 遍历导出目录: %w", err)
	}
	sort.Slice(manifest, func(i, j int) bool { return manifest[i].Path < manifest[j].Path })
	a.record.Manifest = manifest
	return manifest, nil
}

// copyOwned 复制单个普通文件到托管目录：拒绝目标符号链接/非普通文件，边写边算 sha。
func copyOwned(src, dst string) (string, int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", 0, fmt.Errorf("resultstore: 打开 %s: %w", src, err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", 0, fmt.Errorf("resultstore: 创建托管子目录: %w", err)
	}
	if info, err := os.Lstat(dst); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", 0, fmt.Errorf("resultstore: 托管目标 %s 是符号链接，拒绝写穿", dst)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, fmt.Errorf("resultstore: 创建托管副本 %s: %w", dst, err)
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, MaxArtifactBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		return "", 0, fmt.Errorf("resultstore: 复制 %s: %w", src, copyErr)
	}
	if closeErr != nil {
		return "", 0, fmt.Errorf("resultstore: 关闭 %s: %w", dst, closeErr)
	}
	if n > MaxArtifactBytes {
		_ = os.Remove(dst)
		return "", 0, fmt.Errorf("resultstore: %s 超过单文件上限 %d", src, MaxArtifactBytes)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// Logs 读取 (taskID, attempt) 的精确本机档案。
//
// attempt=0 表示最新一次有档案的 attempt（logs_request 省略 attempt 时的语义）。
func (s *Store) Logs(taskID string, attempt int) (got int, stdout, stderr []byte, found bool, err error) {
	if attempt > 0 {
		dir := filepath.Join(s.Root, hexName(taskID), strconv.Itoa(attempt))
		if _, statErr := os.Lstat(filepath.Join(dir, MetaFileName)); statErr != nil {
			return 0, nil, nil, false, nil
		}
		stdout, _, err = readLog(filepath.Join(dir, LogsDirName, StdoutFileName))
		if err != nil {
			return 0, nil, nil, false, err
		}
		stderr, _, err = readLog(filepath.Join(dir, LogsDirName, StderrFileName))
		if err != nil {
			return 0, nil, nil, false, err
		}
		return attempt, stdout, stderr, true, nil
	}
	return s.LatestLogs(taskID)
}

// LatestLogs 读取某逻辑 task 最近一次有档案的 attempt 的双流日志。
//
// 返回 attempt 号、两段内容与「是否还有更多」标记。
func (s *Store) LatestLogs(taskID string) (attempt int, stdout, stderr []byte, found bool, err error) {
	base := filepath.Join(s.Root, hexName(taskID))
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil, nil, false, nil
	}
	if err != nil {
		return 0, nil, nil, false, err
	}
	attempts := make([]int, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, err := strconv.Atoi(e.Name())
		if err != nil || n < 1 {
			continue
		}
		attempts = append(attempts, n)
	}
	if len(attempts) == 0 {
		return 0, nil, nil, false, nil
	}
	sort.Ints(attempts)
	attempt = attempts[len(attempts)-1]
	dir := filepath.Join(base, strconv.Itoa(attempt))
	stdout, _, err = readLog(filepath.Join(dir, LogsDirName, StdoutFileName))
	if err != nil {
		return 0, nil, nil, false, err
	}
	stderr, _, err = readLog(filepath.Join(dir, LogsDirName, StderrFileName))
	if err != nil {
		return 0, nil, nil, false, err
	}
	return attempt, stdout, stderr, true, nil
}

// maxLogRead 是单流读取上限（更大的档案在 ops 层按帧上限截断，档案本身完整）。
const maxLogRead = 8 << 20

func readLog(path string) ([]byte, bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxLogRead+1))
	if err != nil {
		return nil, false, err
	}
	return data, len(data) > maxLogRead, nil
}

// Collect 执行一次安全 GC：只删记录在案、已过期、非活动任务的系统目录/副本/日志。
//
// 还欠 cancel.ack / task.result 的记录先留着（删了就没有事实可补），但欠账是有界的：
// 确认到达、补发上限用尽、或送达期限（DefaultResultOwedMaxAge）过后撤掉欠账，下轮就能回收。
//
// 清空后静置超过 pruneParentMinAge 的 <hex> 父目录一并回收（#797：只删 attempt
// 子目录会让 work/ 与 results/ 各留下永不消失的空父目录）。返回被删除的系统路径
// （诊断用，不含这些父目录）。读不懂的 meta、越界路径、符号链接、名字不是 <hex> 的目录
// （不是本节点建的）一律跳过并计入错误。
// 结果根的 attempt 目录条数也受 MaxAttempts 封顶（≤0 = 不封顶）：配额只数可回收的那些，超出的按最旧优先删。
func (s *Store) Collect(now time.Time, active map[string]bool) ([]string, []error) {
	var removed []string
	var errs []error
	baseEntries, err := os.ReadDir(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []error{err}
	}
	var kept []attemptDir
	for _, be := range baseEntries {
		if !be.IsDir() {
			continue
		}
		taskDir := filepath.Join(s.Root, be.Name())
		if info, err := os.Lstat(taskDir); err != nil || info.Mode()&os.ModeSymlink != 0 {
			errs = append(errs, fmt.Errorf("resultstore: %s 不是可清理的普通目录", taskDir))
			continue
		}
		entries, err := os.ReadDir(taskDir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(taskDir, e.Name())
			rec, err := readMeta(dir)
			if err != nil {
				errs = append(errs, &MetaIssue{Dir: dir, Err: err})
				continue
			}
			a := newAttemptDir(dir, rec)
			attempted, paths, oneErrs := s.collectExpired(now, active, a)
			removed = append(removed, paths...)
			errs = append(errs, oneErrs...)
			if attempted {
				continue
			}
			kept = append(kept, a)
		}
	}
	overCap, capErrs := s.collectOverCap(now, active, kept)
	removed = append(removed, overCap...)
	errs = append(errs, capErrs...)
	errs = append(errs, pruneEmptyDirs(s.Root, now)...)
	errs = append(errs, pruneEmptyDirs(s.WorkRoot, now)...)
	return removed, errs
}

type attemptDir struct {
	dir             string
	taskID          string
	attempt         int
	systemWorkDir   string
	ttl             int
	reference       time.Time
	ackOwed         bool
	resultOwedUntil time.Time
}

func newAttemptDir(dir string, rec Record) attemptDir {
	a := attemptDir{
		dir:           dir,
		taskID:        rec.TaskID,
		attempt:       rec.Attempt,
		systemWorkDir: rec.SystemWorkDir,
		ttl:           rec.TTL,
		reference:     rec.CreatedAt,
		ackOwed:       needsAckDelivery(rec),
	}
	if !rec.FinishedAt.IsZero() {
		a.reference = rec.FinishedAt
	}
	if needsResultDelivery(rec) {
		a.resultOwedUntil = a.reference.Add(DefaultResultOwedMaxAge)
	}
	return a
}

func (a attemptDir) ttlBounded() bool { return a.ttl > 0 }

func (a attemptDir) expired(now time.Time) bool {
	return a.ttlBounded() && !now.Before(a.reference.Add(time.Duration(a.ttl)*time.Second))
}

func (a attemptDir) pinned(now time.Time, active map[string]bool) bool {
	if active[a.taskID] || a.ackOwed {
		return true
	}
	return !a.resultOwedUntil.IsZero() && now.Before(a.resultOwedUntil)
}

func (s *Store) collectExpired(now time.Time, active map[string]bool, a attemptDir) (bool, []string, []error) {
	if a.pinned(now, active) {
		return false, nil, nil
	}
	if !a.resultOwedUntil.IsZero() {
		if err := s.DiscardResultOwed(a.taskID, a.attempt, ""); err != nil {
			return true, nil, []error{fmt.Errorf("resultstore: 撤销 %s 的过期结果欠账: %w", a.dir, err)}
		}
	}
	if !a.expired(now) {
		return false, nil, nil
	}
	_, paths, errs := s.removeAttempt(a)
	return true, paths, errs
}

// removeAttempt 先删系统创建的 work dir（必须在 work root 下），再删结果副本。
func (s *Store) removeAttempt(a attemptDir) (bool, []string, []error) {
	var removed []string
	var errs []error
	if a.systemWorkDir != "" {
		if err := removeOwned(s.WorkRoot, a.systemWorkDir); err != nil {
			errs = append(errs, err)
		} else {
			removed = append(removed, a.systemWorkDir)
		}
	}
	if err := removeOwned(s.Root, a.dir); err != nil {
		return false, removed, append(errs, err)
	}
	return true, append(removed, a.dir), errs
}

func (s *Store) collectOverCap(now time.Time, active map[string]bool, kept []attemptDir) ([]string, []error) {
	if s.MaxAttempts <= 0 {
		return nil, nil
	}
	candidates := make([]attemptDir, 0, len(kept))
	for _, a := range kept {
		if a.ttlBounded() && !a.pinned(now, active) {
			candidates = append(candidates, a)
		}
	}
	over := len(candidates) - s.MaxAttempts
	if over <= 0 {
		return nil, nil
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].reference.Before(candidates[j].reference) })
	var removed []string
	var errs []error
	for _, a := range candidates {
		if over <= 0 {
			break
		}
		deleted, paths, oneErrs := s.removeAttempt(a)
		removed = append(removed, paths...)
		errs = append(errs, oneErrs...)
		if deleted {
			over--
		}
	}
	return removed, errs
}

const pruneParentMinAge = 10 * time.Minute // 空父目录至少静置这么久才回收：新建目录（Begin 正在填）不算

func isHexDirName(name string) bool {
	if name == "" || len(name)%2 != 0 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func pruneEmptyDirs(root string, now time.Time) []error {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []error{err}
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !isHexDirName(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		info, lerr := os.Lstat(dir)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 || now.Sub(info.ModTime()) < pruneParentMinAge {
			continue
		}
		if rerr := os.Remove(dir); rerr != nil && !errors.Is(rerr, os.ErrNotExist) &&
			!errors.Is(rerr, syscall.ENOTEMPTY) && !errors.Is(rerr, syscall.EEXIST) {
			errs = append(errs, fmt.Errorf("resultstore: 清理空父目录 %s: %w", dir, rerr))
		}
	}
	return errs
}

// readMeta 读取 attempt 元数据：未知字段只忽略（版本演进/回滚留下的旧 meta 仍要能被 GC 认领，#797）。
func readMeta(dir string) (Record, error) {
	data, err := os.ReadFile(filepath.Join(dir, MetaFileName))
	if err != nil {
		return Record{}, err
	}
	var rec Record
	dec := json.NewDecoder(strings.NewReader(string(data)))
	if err := dec.Decode(&rec); err != nil {
		return Record{}, err
	}
	if dec.More() {
		return Record{}, errors.New("meta 之后还有多余内容")
	}
	if rec.TaskID == "" || rec.Attempt < 1 {
		return Record{}, errors.New("meta 缺少 taskId/attempt")
	}
	if got := filepath.Base(dir); got != strconv.Itoa(rec.Attempt) {
		return Record{}, fmt.Errorf("meta attempt=%d 与目录 %s 不一致", rec.Attempt, got)
	}
	return rec, nil
}

// MetaIssue 是一条读不懂的 meta：GC 不回收它（删了就没进程组身份的唯一记录），Recover 也不敢据此认定进程组，只能交给人。
type MetaIssue struct {
	Dir string
	Err error
}

func (e *MetaIssue) Error() string {
	return fmt.Sprintf("resultstore: %s 的 meta 读不懂，需人工处理（GC 不回收、Recover 不敢 kill）: %v", e.Dir, e.Err)
}

func (e *MetaIssue) Unwrap() error { return e.Err }

// UnreadableMetas 列出所有 meta 读不懂的 attempt 目录（重启恢复把「不敢下结论」变成可见的计数与清单）。
func (s *Store) UnreadableMetas() ([]*MetaIssue, error) {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []*MetaIssue
	for _, taskEntry := range entries {
		if !taskEntry.IsDir() || !isHexDirName(taskEntry.Name()) {
			continue
		}
		taskDir := filepath.Join(s.Root, taskEntry.Name())
		attempts, err := os.ReadDir(taskDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, attEntry := range attempts {
			if !attEntry.IsDir() {
				continue
			}
			dir := filepath.Join(taskDir, attEntry.Name())
			if _, err := readMeta(dir); err != nil {
				out = append(out, &MetaIssue{Dir: dir, Err: err})
			}
		}
	}
	return out, nil
}

// removeOwned 只删除 root 下、非符号链接、真实路径仍在 root 下的目录。
func removeOwned(root, target string) error {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(target) == "" {
		return errors.New("resultstore: 拒绝删除空路径")
	}
	rootClean := filepath.Clean(root)
	targetClean := filepath.Clean(target)
	if targetClean == rootClean || !under(rootClean, targetClean) {
		return fmt.Errorf("resultstore: 拒绝删除 %s（不在 %s 之下）", targetClean, rootClean)
	}
	info, err := os.Lstat(targetClean)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("resultstore: 拒绝删除符号链接 %s", targetClean)
	}
	if !info.IsDir() {
		return fmt.Errorf("resultstore: 拒绝删除非目录 %s", targetClean)
	}
	resolvedRoot, err := filepath.EvalSymlinks(rootClean)
	if err != nil {
		resolvedRoot = rootClean
	}
	resolvedTarget, err := filepath.EvalSymlinks(targetClean)
	if err != nil {
		return err
	}
	if !under(filepath.Clean(resolvedRoot), filepath.Clean(resolvedTarget)) {
		return fmt.Errorf("resultstore: %s 解软链后逃出 %s", targetClean, rootClean)
	}
	return os.RemoveAll(targetClean)
}

// under 报告 target 是否是 root 的后代（root 本身不算）。
func under(root, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// TTLFor 返回产物生命周期里钉住的结果保留期（秒）。
func TTLFor(a *artifact.Artifact) int {
	if a == nil {
		return artifact.DefaultResultTTLSec
	}
	return a.Spec.Lifecycle.EffectiveResultTTLSec()
}

func hexName(s string) string {
	const digits = "0123456789abcdef"
	var b strings.Builder
	b.Grow(len(s) * 2)
	for i := 0; i < len(s); i++ {
		b.WriteByte(digits[s[i]>>4])
		b.WriteByte(digits[s[i]&0x0f])
	}
	return b.String()
}
