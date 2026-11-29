package resultstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	return New(filepath.Join(dir, "results"), filepath.Join(dir, "work"))
}

func beginAttempt(t *testing.T, s *Store, taskID string, attempt int, ttl int) *Attempt {
	t.Helper()
	rec, err := s.Begin(Record{
		TaskID: taskID, Node: "node-a", Attempt: attempt, Capability: "echo",
		Digest: "sha256:aa", TTL: ttl, Phase: "running", CreatedAt: time.Now().UTC(),
		Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	return rec
}

func TestExportDirEmptyIsValidEmptyList(t *testing.T) {
	s := newStore(t)
	rec := beginAttempt(t, s, "t1", 1, 0)
	dir, err := rec.NewExportDir()
	if err != nil {
		t.Fatalf("NewExportDir: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("导出目录应存在且是目录：%v %v", info, err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("导出目录必须 0700：%v", info.Mode())
	}
	if filepath.Dir(dir) != rec.Dir() {
		t.Fatalf("导出目录必须是 attempt 直接子目录：%s vs %s", dir, rec.Dir())
	}
	manifest, err := rec.ExportDir(dir)
	if err != nil {
		t.Fatalf("空导出目录必须合法：%v", err)
	}
	if manifest == nil || len(manifest) != 0 {
		t.Fatalf("空目录 = []（非 nil）：%#v", manifest)
	}
}

func TestExportDirCopiesNestedFilesAndHashes(t *testing.T) {
	s := newStore(t)
	rec := beginAttempt(t, s, "t1", 1, 0)
	dir, err := rec.NewExportDir()
	if err != nil {
		t.Fatalf("NewExportDir: %v", err)
	}
	files := map[string]string{
		"report.md":        "hello",
		"reports/deep.txt": "nested",
	}
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := rec.ExportDir(dir)
	if err != nil {
		t.Fatalf("ExportDir: %v", err)
	}
	if len(manifest) != 2 {
		t.Fatalf("应导出 2 个文件：%+v", manifest)
	}
	sort.Slice(manifest, func(i, j int) bool { return manifest[i].Path < manifest[j].Path })
	want := []string{"artifacts/report.md", "artifacts/reports/deep.txt"}
	for i, m := range manifest {
		if m.Path != want[i] {
			t.Fatalf("逻辑名必须相对导出目录：%+v", manifest)
		}
		sum := sha256.Sum256([]byte(files[want[i][len(ManifestPathPrefix)+1:]]))
		if m.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("sha256 不对：%+v", m)
		}
		copyPath := filepath.Join(rec.Dir(), filepath.FromSlash(m.Path))
		if data, err := os.ReadFile(copyPath); err != nil || string(data) != files[want[i][len(ManifestPathPrefix)+1:]] {
			t.Fatalf("托管副本不对：%q err=%v", data, err)
		}
	}
}

func TestExportDirRejectsSymlinkAndSpecialFiles(t *testing.T) {
	s := newStore(t)
	rec := beginAttempt(t, s, "t1", 1, 0)
	dir, err := rec.NewExportDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "leak")); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.ExportDir(dir); err == nil {
		t.Fatal("导出目录里的符号链接必须报错（不能跟随/越界）")
	}
	_ = os.Remove(filepath.Join(dir, "leak"))

	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo 不可用：%v", err)
	}
	if _, err := rec.ExportDir(dir); err == nil {
		t.Fatal("非普通文件必须报错")
	}
}

func TestExportDirRejectsForeignDirectory(t *testing.T) {
	s := newStore(t)
	rec := beginAttempt(t, s, "t1", 1, 0)
	other := beginAttempt(t, s, "t2", 1, 0)
	foreign, err := other.NewExportDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rec.ExportDir(foreign); err == nil {
		t.Fatal("不能枚举另一个 attempt 的导出目录")
	}
	if _, err := rec.ExportDir(filepath.Join(rec.Dir(), "not-export")); err == nil {
		t.Fatal("非 export-* 目录必须被拒绝")
	}
}

func TestCollectRespectsTTLActiveAndUserWorkDir(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	userDir := filepath.Join(t.TempDir(), "user-work")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1) TTL 0 = 永不清理。
	never := beginAttempt(t, s, "never", 1, 0)
	// 2) 已过期（TTL 3600，createdAt 2h 前）。
	expired, err := s.Begin(Record{
		TaskID: "expired", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 3600, Phase: "succeeded", CreatedAt: now.Add(-2 * time.Hour),
		SystemWorkDir: filepath.Join(s.WorkRoot, "expired", "1"),
		Manifest:      []Manifest{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(expired.Record().SystemWorkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 3) 用户 workDir：进度/原文件永不删。
	userRec, err := s.Begin(Record{
		TaskID: "user", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 1, Phase: "succeeded", CreatedAt: now.Add(-48 * time.Hour),
		UserWorkDir: userDir, Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatal(err)
	}
	keepFile := filepath.Join(userDir, "important.txt")
	if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 4) 活动任务不删。
	active := beginAttempt(t, s, "active", 1, 1)
	if err := active.Finish("succeeded", nil, now); err != nil {
		t.Fatal(err)
	}

	removed, errs := s.Collect(now, map[string]bool{"active": true})
	for _, err := range errs {
		t.Fatalf("Collect 错误: %v", err)
	}
	if _, err := os.Stat(never.Dir()); err != nil {
		t.Fatalf("TTL=0 的档案不能删：%v", err)
	}
	if _, err := os.Stat(expired.Dir()); !os.IsNotExist(err) {
		t.Fatalf("过期档案应被删：%v", err)
	}
	if _, err := os.Stat(expired.Record().SystemWorkDir); !os.IsNotExist(err) {
		t.Fatalf("系统 workDir 应随档案清理：%v", err)
	}
	if data, err := os.ReadFile(keepFile); err != nil || string(data) != "keep" {
		t.Fatalf("用户 workDir 原文件不能被删：%q err=%v", data, err)
	}
	if _, err := os.Stat(userRec.Dir()); !os.IsNotExist(err) {
		t.Fatalf("用户 workDir 的 attempt 档案（日志/托管副本）仍按 TTL 清理：%v", err)
	}
	if _, err := os.Stat(userDir); err != nil {
		t.Fatalf("用户 workDir 本身不能被删：%v", err)
	}
	if _, err := os.Stat(active.Dir()); err != nil {
		t.Fatalf("活动任务不能删：%v", err)
	}
	if len(removed) == 0 {
		t.Fatal("应至少删除一条过期记录")
	}
}

func TestLogsExactAttemptAndLatest(t *testing.T) {
	s := newStore(t)
	for attempt, content := range map[int]string{1: "first", 2: "second"} {
		rec := beginAttempt(t, s, "t1", attempt, 0)
		for name, text := range map[string]string{StdoutFileName: content + "-out", StderrFileName: content + "-err"} {
			f, err := rec.OpenLogFile(name)
			if err != nil {
				t.Fatalf("OpenLogFile: %v", err)
			}
			if _, err := f.WriteString(text); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
		}
	}
	attempt, stdout, stderr, found, err := s.Logs("t1", 1)
	if err != nil || !found || attempt != 1 || string(stdout) != "first-out" || string(stderr) != "first-err" {
		t.Fatalf("精确 attempt 读档不对：%d %q %q %v %v", attempt, stdout, stderr, found, err)
	}
	attempt, _, _, found, err = s.LatestLogs("t1")
	if err != nil || !found || attempt != 2 {
		t.Fatalf("latest 应选最大 attempt：%d %v %v", attempt, found, err)
	}
	if _, _, _, found, _ := s.Logs("t1", 9); found {
		t.Fatal("不存在的 attempt 不能伪造档案")
	}
}

func TestSetPGIDAndRunningRecords(t *testing.T) {
	s := newStore(t)
	rec := beginAttempt(t, s, "t1", 1, 0)
	slot := 0
	rec.SetSlot(&slot)
	rec.SetLeaseID("lease-1")
	if err := rec.SetPGID(4242); err != nil {
		t.Fatalf("SetPGID: %v", err)
	}
	records, err := s.RunningRecords()
	if err != nil || len(records) != 1 {
		t.Fatalf("running 记录：%+v err=%v", records, err)
	}
	got := records[0]
	if got.PGID != 4242 || got.LeaseID != "lease-1" || got.Slot == nil || *got.Slot != 0 {
		t.Fatalf("持久事实不对：%+v", got)
	}
	if err := rec.Finish("succeeded", nil, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	records, _ = s.RunningRecords()
	if len(records) != 0 {
		t.Fatalf("终态后不能再算 running：%+v", records)
	}
}

func reapedRecord(t *testing.T, s *Store, taskID string, slot int, ttl int, createdAt, finishedAt time.Time) *Attempt {
	t.Helper()
	att, err := s.Begin(Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: ttl, Phase: "cancelled", Slot: &slot, LeaseID: "lease-" + taskID,
		CreatedAt: createdAt, FinishedAt: finishedAt, Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin(%s): %v", taskID, err)
	}
	if err := att.MarkReaped(true); err != nil {
		t.Fatalf("MarkReaped(%s): %v", taskID, err)
	}
	return att
}

func owedRecord(t *testing.T, s *Store, taskID string, slot, ttl int, createdAt, finishedAt time.Time) *Attempt {
	t.Helper()
	att := reapedRecord(t, s, taskID, slot, ttl, createdAt, finishedAt)
	if err := s.MarkAckOwed(taskID, 1, true); err != nil {
		t.Fatalf("MarkAckOwed(%s): %v", taskID, err)
	}
	return att
}

func TestAckOwedRoundTripAndPendingAckRecords(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	owedRecord(t, s, "t1", 0, 60, now, now)

	pending, err := s.PendingAckRecords() // 欠回执且未送达应在补发集里
	if err != nil || len(pending) != 1 {
		t.Fatalf("欠回执且未送达应在补发集里：%+v err=%v", pending, err)
	}
	if got := pending[0]; !got.AckOwed || got.AckSent || !got.Reaped || got.Slot == nil || *got.Slot != 0 || got.LeaseID != "lease-t1" {
		t.Fatalf("补发记录的事实不全：%+v", got)
	}

	if err := s.MarkAckSent("t1", 1, true); err != nil {
		t.Fatalf("MarkAckSent: %v", err)
	}
	reopened := New(s.Root, s.WorkRoot) // 往返一致性：重开 store 读回刚写的标记
	if pending, err := reopened.PendingAckRecords(); err != nil || len(pending) != 0 {
		t.Fatalf("送达后不能再补发：%+v err=%v", pending, err)
	}
	records, err := reopened.scanRecords(func(Record) bool { return true })
	if err != nil || len(records) != 1 || !records[0].AckSent || !records[0].AckOwed {
		t.Fatalf("ackOwed/ackSent 没有落盘：%+v err=%v", records, err)
	}
	if err := reopened.MarkAckSent("t1", 1, false); err != nil {
		t.Fatalf("MarkAckSent(false): %v", err)
	}
	records, _ = reopened.scanRecords(func(Record) bool { return true })
	if len(records) != 1 || records[0].AckSent || !records[0].AckOwed {
		t.Fatalf("ackSent=false 也要往返：%+v", records)
	}
	if err := reopened.MarkAckOwed("no-such-task", 1, true); err != nil { // 缺记录不是错误
		t.Fatalf("MarkAckOwed 缺记录应静默忽略：%v", err)
	}
	if err := reopened.MarkAckSent("no-such-task", 1, true); err != nil {
		t.Fatalf("MarkAckSent 缺记录应静默忽略：%v", err)
	}
}

func TestPendingAckRecordsRequiresOwedReapedSlot(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()

	slotless, err := s.Begin(Record{TaskID: "slotless", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 60, Phase: "cancelled", LeaseID: "lease-slotless",
		CreatedAt: now, FinishedAt: now, Manifest: []Manifest{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := slotless.MarkReaped(true); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkAckOwed("slotless", 1, true); err != nil {
		t.Fatal(err)
	}
	unreapedOwed := owedRecord(t, s, "unreaped-owed", 1, 60, now, now)
	if err := unreapedOwed.MarkReaped(false); err != nil {
		t.Fatal(err)
	}
	owedRecord(t, s, "owed", 2, 60, now, now)
	owedRecord(t, s, "owed-sent", 3, 60, now, now)
	if err := s.MarkAckSent("owed-sent", 1, true); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.Begin(Record{TaskID: "legacy-cancel", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 60, Phase: "cancelled", Slot: &[]int{5}[0], LeaseID: "lease-legacy",
		CreatedAt: now, FinishedAt: now, Manifest: []Manifest{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.MarkReaped(true); err != nil {
		t.Fatal(err)
	}
	normal, err := s.Begin(Record{TaskID: "normal", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 60, Phase: "succeeded", Slot: &[]int{4}[0], LeaseID: "lease-normal",
		CreatedAt: now, FinishedAt: now, Manifest: []Manifest{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := normal.MarkReaped(true); err != nil {
		t.Fatal(err)
	}

	pending, err := s.PendingAckRecords()
	if err != nil {
		t.Fatalf("PendingAckRecords: %v", err)
	}
	if len(pending) != 1 || pending[0].TaskID != "owed" {
		t.Fatalf("补发集只应有 owed：%+v", pending)
	}
}

func TestCollectKeepsOwedAckButReclaimsNormalCompletion(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	owed := owedRecord(t, s, "owed-ack", 0, 1, now.Add(-48*time.Hour), now.Add(-47*time.Hour))
	normal, err := s.Begin(Record{TaskID: "normal-success", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 1, Phase: "succeeded", Slot: &[]int{1}[0], LeaseID: "lease-normal",
		CreatedAt: now.Add(-48 * time.Hour), FinishedAt: now.Add(-47 * time.Hour), Manifest: []Manifest{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := normal.MarkReaped(true); err != nil { // 正常成功的终态也会写 reaped=true
		t.Fatal(err)
	}

	removed, errs := s.Collect(now, map[string]bool{})
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	if len(removed) != 1 || removed[0] != normal.Dir() {
		t.Fatalf("只有不欠回执的正常完成该被回收：%+v", removed)
	}
	if _, err := os.Stat(normal.Dir()); !os.IsNotExist(err) {
		t.Fatalf("正常完成的过期档案应被删除：%v", err)
	}
	if _, err := os.Stat(owed.Dir()); err != nil {
		t.Fatalf("待补发的 attempt 目录必须还在：%v", err)
	}

	if err := s.MarkAckSent("owed-ack", 1, true); err != nil {
		t.Fatal(err)
	}
	removed, errs = s.Collect(now, map[string]bool{})
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	if len(removed) != 1 || removed[0] != owed.Dir() {
		t.Fatalf("送达后应按 TTL 正常回收：%+v", removed)
	}
	if _, err := os.Stat(owed.Dir()); !os.IsNotExist(err) {
		t.Fatalf("送达且过期的档案应被删除：%v", err)
	}
}

func resultFrame(t *testing.T, taskID string, at time.Time, exit *int) *protocol.TaskResultFrame {
	t.Helper()
	return &protocol.TaskResultFrame{
		Type: protocol.FrameTaskResult, TaskID: taskID, Attempt: 1, Node: "node-a",
		LeaseID: "lease-" + taskID, Phase: protocol.TaskPhaseSucceeded, ExitCode: exit,
		Result: protocol.TaskResult{
			Summary:   "echo v1 执行成功（退出码 0）",
			Artifacts: []protocol.TaskArtifact{{Path: "artifacts/b.txt", SHA256: "sha256:bb"}, {Path: "artifacts/a.txt", SHA256: "sha256:aa"}},
		},
		StartedAt: at, FinishedAt: at.Add(3*time.Second + 17*time.Nanosecond),
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func finishedResultRecord(t *testing.T, s *Store, taskID string, slot, ttl int, at time.Time, frame *protocol.TaskResultFrame) *Attempt {
	t.Helper()
	att, err := s.Begin(Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: ttl, Phase: "running", Slot: &slot, LeaseID: "lease-" + taskID,
		CreatedAt: at, Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin(%s): %v", taskID, err)
	}
	if err := att.MarkReaped(true); err != nil {
		t.Fatalf("MarkReaped(%s): %v", taskID, err)
	}
	if err := att.FinishResult(string(protocol.TaskPhaseSucceeded), nil, at, frame); err != nil {
		t.Fatalf("FinishResult(%s): %v", taskID, err)
	}
	return att
}

// 重启后要能原样补发：frame 必须逐字节往返（中枢按同事实重放是幂等的，差一个纳秒/时区就变成拒绝）。
func TestResultFrameRoundTripIsByteExact(t *testing.T) {
	s := newStore(t)
	zone := time.FixedZone("CST", 8*3600)
	at := time.Date(2026, 11, 28, 4, 27, 16, 123456789, zone)
	zero := 0
	frame := resultFrame(t, "t1", at, &zero)
	finishedResultRecord(t, s, "t1", 0, 60, at, frame)

	pending, err := s.PendingResultAckRecords()
	if err != nil || len(pending) != 1 {
		t.Fatalf("待补发集合应有一条：%v %d", err, len(pending))
	}
	got := pending[0]
	if !got.ResultAckOwed || got.ResultAckSent {
		t.Fatalf("补发记录的两个标记不对：%+v", got)
	}
	if mustJSON(t, got.ResultFrame) != mustJSON(t, frame) {
		t.Fatalf("frame 往返不一致：\nwant %s\ngot  %s", mustJSON(t, frame), mustJSON(t, got.ResultFrame))
	}

	if err := s.MarkResultAckSent("t1", 1, true); err != nil {
		t.Fatal(err)
	}
	reopened := New(s.Root, s.WorkRoot)
	if pending, err := reopened.PendingResultAckRecords(); err != nil || len(pending) != 0 {
		t.Fatalf("确认之后不应再欠：%v %d", err, len(pending))
	}
	all, err := reopened.scanRecords(func(Record) bool { return true })
	if err != nil || len(all) != 1 || !all[0].ResultAckOwed || !all[0].ResultAckSent {
		t.Fatalf("两个标记都要落盘：%v %+v", err, all)
	}

	if err := s.MarkResultAckSent("t1", 1, false); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingResultAckRecords(); err != nil || len(pending) != 1 {
		t.Fatalf("撤销确认后应重新欠账：%v %d", err, len(pending))
	}

	if err := s.MarkResultReplay("t1", 1, 2); err != nil {
		t.Fatal(err)
	}
	all, err = s.scanRecords(func(Record) bool { return true })
	if err != nil || len(all) != 1 || all[0].ResultReplays != 2 {
		t.Fatalf("补发计数要往返：%v %+v", err, all)
	}

	if err := s.DiscardResultOwed("t1", 1, "lease-other"); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingResultAckRecords(); err != nil || len(pending) != 1 {
		t.Fatalf("别的租约不能撤掉这条事实（判据只能一套）：%v %d", err, len(pending))
	}

	if err := s.DiscardResultOwed("t1", 1, "lease-t1"); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingResultAckRecords(); err != nil || len(pending) != 0 {
		t.Fatalf("撤销欠账后不应再补发：%v %d", err, len(pending))
	}
	all, err = s.scanRecords(func(Record) bool { return true })
	if err != nil || len(all) != 1 || all[0].ResultFrame != nil || all[0].ResultAckOwed || all[0].ResultReplays != 0 {
		t.Fatalf("撤销后 frame / 欠账 / 补发计数都要清掉：%v %+v", err, all)
	}

	if err := s.MarkResultAckSent("missing", 1, true); err != nil {
		t.Fatalf("缺记录不是错误：%v", err)
	}
	if err := s.DiscardResultOwed("missing", 1, ""); err != nil {
		t.Fatalf("缺记录不是错误：%v", err)
	}
	if err := s.MarkResultReplay("missing", 1, 3); err != nil {
		t.Fatalf("缺记录不是错误：%v", err)
	}
	if err := s.MarkReaped("missing", 1, true); err != nil {
		t.Fatalf("回收复核晚到（记录已被 GC）不是错误：%v", err)
	}
}

func TestPendingResultRecordsRequireOwedFrame(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	nilExit := resultFrame(t, "nil-exit", now, nil)

	finishedResultRecord(t, s, "owed", 0, 60, now, resultFrame(t, "owed", now, nil))
	finishedResultRecord(t, s, "nil-exit", 0, 60, now, nilExit)
	finishedResultRecord(t, s, "sent", 0, 60, now, resultFrame(t, "sent", now, nil))
	if err := s.MarkResultAckSent("sent", 1, true); err != nil {
		t.Fatal(err)
	}
	finishedResultRecord(t, s, "discarded", 0, 60, now, resultFrame(t, "discarded", now, nil))
	if err := s.DiscardResultOwed("discarded", 1, "lease-discarded"); err != nil {
		t.Fatal(err)
	}
	if err := beginAttempt(t, s, "no-frame", 1, 60).Finish("succeeded", nil, now); err != nil {
		t.Fatal(err)
	}
	if err := beginAttempt(t, s, "legacy", 1, 60).Finish("cancelled", nil, now); err != nil {
		t.Fatal(err)
	}

	pending, err := s.PendingResultAckRecords()
	if err != nil {
		t.Fatalf("PendingResultAckRecords: %v", err)
	}
	got := make([]string, 0, len(pending))
	for _, rec := range pending {
		got = append(got, rec.TaskID)
	}
	sort.Strings(got)
	if len(got) != 2 || got[0] != "nil-exit" || got[1] != "owed" {
		t.Fatalf("待补发集合只在「算出过且没确认」时为真：%v", got)
	}
}

// 未确认的结果在送达期限内有 GC 保护；过了期限由 GC 撤销欠账，改由 resultTtlSec 决定去留。
func TestCollectKeepsUnackedResultUntilAckedOrDeadline(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	fresh := finishedResultRecord(t, s, "fresh-owed", 0, 60, now.Add(-2*time.Minute), resultFrame(t, "fresh-owed", now.Add(-2*time.Minute), nil))
	expired := finishedResultRecord(t, s, "expired-owed", 0, 60, now.Add(-48*time.Hour), resultFrame(t, "expired-owed", now.Add(-48*time.Hour), nil))
	longTTL := finishedResultRecord(t, s, "long-ttl", 0, 604800, now.Add(-48*time.Hour), resultFrame(t, "long-ttl", now.Add(-48*time.Hour), nil))
	plain := beginAttempt(t, s, "plain", 1, 60)
	if err := plain.MarkReaped(true); err != nil {
		t.Fatal(err)
	}
	if err := plain.Finish("succeeded", nil, now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}

	removed, errs := s.Collect(now, map[string]bool{})
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	sort.Strings(removed)
	want := []string{expired.Dir(), plain.Dir()}
	sort.Strings(want)
	if len(removed) != 2 || removed[0] != want[0] || removed[1] != want[1] {
		t.Fatalf("期限内保护欠账，过期后交回 TTL：%+v", removed)
	}
	if _, err := os.Stat(fresh.Dir()); err != nil {
		t.Fatalf("期限内未确认的结果目录必须还在：%v", err)
	}
	if _, err := os.Stat(longTTL.Dir()); err != nil {
		t.Fatalf("TTL 未到时档案不该删：%v", err)
	}
	if meta, err := readMeta(longTTL.Dir()); err != nil || meta.ResultFrame != nil || meta.ResultAckOwed {
		t.Fatalf("过期的欠账要撤掉（frame/欠账都清）：%v %+v", err, meta)
	}
	if pending, err := s.PendingResultAckRecords(); err != nil || len(pending) != 1 || pending[0].TaskID != "fresh-owed" {
		t.Fatalf("只剩期限内那一条还欠：%v %+v", err, pending)
	}

	if err := s.MarkResultAckSent("fresh-owed", 1, true); err != nil {
		t.Fatal(err)
	}
	removed, errs = s.Collect(now, map[string]bool{})
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	if len(removed) != 1 || removed[0] != fresh.Dir() {
		t.Fatalf("确认之后按 TTL 正常回收：%+v", removed)
	}
}

// 收尾写不是撤销通道：frame 已落盘后再来一次 frame=nil 的 Finish 不能擦掉这份唯一副本。
func TestFinishWithoutFrameKeepsPersistedResult(t *testing.T) {
	s := newStore(t)
	at := time.Now().UTC()
	att := finishedResultRecord(t, s, "kept", 0, 60, at, resultFrame(t, "kept", at, nil))
	if err := att.FinishResult("failed", nil, at.Add(time.Second), nil); err != nil {
		t.Fatalf("FinishResult: %v", err)
	}
	pending, err := s.PendingResultAckRecords()
	if err != nil || len(pending) != 1 {
		t.Fatalf("收尾写不能擦掉已落盘的结果事实：%v %d", err, len(pending))
	}
	meta, err := readMeta(att.Dir())
	if err != nil || meta.Phase != "failed" || meta.ResultFrame == nil || !meta.ResultAckOwed {
		t.Fatalf("终态要更新、结果事实要保留：%v %+v", err, meta)
	}
}
