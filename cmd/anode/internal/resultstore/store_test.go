package resultstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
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

	never := beginAttempt(t, s, "never", 1, 0)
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

func TestDefaultMaxAttemptsMatchesDocumentedCap(t *testing.T) {
	s := newStore(t)
	if s.MaxAttempts != 2000 || DefaultMaxAttempts != 2000 {
		t.Fatalf("DEVELOPMENT.md 写「最多 2000 个 attempt 目录」，实现是 New=%d、DefaultMaxAttempts=%d",
			s.MaxAttempts, DefaultMaxAttempts)
	}
}

func TestCollectCapsAttemptCountOldestFirst(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	s.MaxAttempts = 2
	userDir := t.TempDir()
	keepFile := filepath.Join(userDir, "important.txt")
	if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	never := finishedAttempt(t, s, "never", 0, now.Add(-70*time.Hour))
	active := finishedAttempt(t, s, "active", 1000*3600, now.Add(-60*time.Hour))
	oldest := finishedAttempt(t, s, "oldest", 1000*3600, now.Add(-50*time.Hour))
	owner, err := s.Begin(Record{
		TaskID: "owner", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 1000 * 3600, Phase: "succeeded", CreatedAt: now.Add(-41 * time.Hour), FinishedAt: now.Add(-40 * time.Hour),
		SystemWorkDir: filepath.Join(s.WorkRoot, hexName("owner"), "1"), UserWorkDir: userDir,
		Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin(owner): %v", err)
	}
	if err := os.MkdirAll(owner.Record().SystemWorkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	middle := finishedAttempt(t, s, "middle", 1000*3600, now.Add(-20*time.Hour))
	newest := finishedAttempt(t, s, "newest", 1000*3600, now.Add(-10*time.Hour))
	broken, err := s.Begin(Record{
		TaskID: "broken", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 1000 * 3600, Phase: "succeeded", CreatedAt: now.Add(-2 * time.Hour), FinishedAt: now,
		Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin(broken): %v", err)
	}
	patchMeta(t, broken.Dir(), func(fields map[string]any) { delete(fields, "taskId") })

	removed, errs := s.Collect(now, map[string]bool{"active": true})
	if len(errs) != 1 {
		t.Fatalf("只有那条读不懂的 meta 该报错（条数上限不得把它当可删对象）：%+v", errs)
	}
	for _, dir := range []string{oldest.Dir(), owner.Dir()} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("超出 MaxAttempts 时最旧的 attempt 该被回收：%s（err=%v）", dir, err)
		}
	}
	if _, err := os.Stat(owner.Record().SystemWorkDir); !os.IsNotExist(err) {
		t.Fatalf("系统 workDir 应随被封顶回收的 attempt 一起删：%v", err)
	}
	if data, err := os.ReadFile(keepFile); err != nil || string(data) != "keep" {
		t.Fatalf("用户 workDir 原文件不能被条数上限删：%q err=%v", data, err)
	}
	for name, dir := range map[string]string{
		"TTL=0 的永不清理": never.Dir(),
		"活动任务":        active.Dir(),
		"未超限的较新档案":    middle.Dir(),
		"最新档案":        newest.Dir(),
		"读不懂的 meta":   broken.Dir(),
	} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("%s必须留着：%s（err=%v）", name, dir, err)
		}
	}
	want := []string{owner.Record().SystemWorkDir, oldest.Dir(), owner.Dir()}
	sort.Strings(want)
	sort.Strings(removed)
	if len(removed) != len(want) {
		t.Fatalf("只删超上限的那两条（removed 含系统路径）：%+v", removed)
	}
	for i := range want {
		if removed[i] != want[i] {
			t.Fatalf("removed = %+v，期望 %+v", removed, want)
		}
	}
}

func finishedAttempt(t *testing.T, s *Store, taskID string, ttl int, finishedAt time.Time) *Attempt {
	t.Helper()
	att, err := s.Begin(Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: ttl, Phase: "succeeded", CreatedAt: finishedAt.Add(-time.Minute),
		FinishedAt: finishedAt, Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin(%s): %v", taskID, err)
	}
	return att
}

func blockRemoval(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("靠目录权限注入「删不掉」，root 无视 DAC；非特权的 CI 覆盖这条路径")
	}
	locked := filepath.Join(dir, "locked")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
}

func TestCollectCapDoesNotCountPinnedAttempts(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	s.MaxAttempts = 3
	var pinned []*Attempt
	for i, name := range []string{"never-a", "never-b", "never-c", "never-d", "never-e"} {
		pinned = append(pinned, finishedAttempt(t, s, name, 0, now.Add(-time.Duration(100-i)*time.Hour)))
	}
	fresh := finishedAttempt(t, s, "fresh", 7*24*3600, now.Add(-time.Minute))

	removed, errs := s.Collect(now, nil)
	if len(errs) != 0 {
		t.Fatalf("Collect: %+v", errs)
	}
	if len(removed) != 0 {
		t.Fatalf("TTL=0 不占配额，可回收的只有 1 个 < 上限 3，一条都不该删：%+v", removed)
	}
	for _, att := range append(pinned, fresh) {
		if _, err := os.Stat(att.Dir()); err != nil {
			t.Fatalf("不可删的目录挤不掉正常结果：%s（err=%v）", att.Dir(), err)
		}
	}
}

func TestCollectCapTrimsOnlyReclaimableAttempts(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	s.MaxAttempts = 2
	var pinned []*Attempt
	for i, name := range []string{"never-a", "never-b", "never-c", "never-d", "never-e"} {
		pinned = append(pinned, finishedAttempt(t, s, name, 0, now.Add(-time.Duration(100-i)*time.Hour)))
	}
	var reclaimable []*Attempt
	for i, name := range []string{"old", "older", "mid", "new"} {
		reclaimable = append(reclaimable, finishedAttempt(t, s, name, 1000*3600, now.Add(-time.Duration(80-10*i)*time.Hour)))
	}

	removed, errs := s.Collect(now, nil)
	if len(errs) != 0 {
		t.Fatalf("Collect: %+v", errs)
	}
	want := []string{reclaimable[0].Dir(), reclaimable[1].Dir()}
	sort.Strings(want)
	sort.Strings(removed)
	if len(removed) != len(want) || removed[0] != want[0] || removed[1] != want[1] {
		t.Fatalf("只按可回收集合封顶（4 - 2），最旧两条该走：removed = %+v，期望 %+v", removed, want)
	}
	for _, att := range pinned {
		if _, err := os.Stat(att.Dir()); err != nil {
			t.Fatalf("TTL=0 的目录不占配额也不该被删：%s（err=%v）", att.Dir(), err)
		}
	}
	for _, att := range reclaimable[2:] {
		if _, err := os.Stat(att.Dir()); err != nil {
			t.Fatalf("可回收集合回到上限 2 就该停手：%s（err=%v）", att.Dir(), err)
		}
	}
}

func TestCollectCapDeletionFailureDoesNotConsumeQuota(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	s.MaxAttempts = 2
	blocked := finishedAttempt(t, s, "blocked", 1000*3600, now.Add(-50*time.Hour))
	middle := finishedAttempt(t, s, "middle", 1000*3600, now.Add(-30*time.Hour))
	newest := finishedAttempt(t, s, "newest", 1000*3600, now.Add(-10*time.Hour))
	blockRemoval(t, blocked.Dir())

	removed, errs := s.Collect(now, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), blocked.Dir()) {
		t.Fatalf("只该报一条「%s 删不掉」：%+v", blocked.Dir(), errs)
	}
	if _, err := os.Stat(blocked.Dir()); err != nil {
		t.Fatalf("删不掉的目录这一轮留在原地：%v", err)
	}
	if _, err := os.Stat(middle.Dir()); !os.IsNotExist(err) {
		t.Fatalf("删不掉的那条不扣配额，本轮该继续删下一条（middle）：%v", err)
	}
	if _, err := os.Stat(newest.Dir()); err != nil {
		t.Fatalf("配额 2 用满后最新的必须留着：%v", err)
	}
	if len(removed) != 1 || removed[0] != middle.Dir() {
		t.Fatalf("removed = %+v，期望只有 %s", removed, middle.Dir())
	}
}

func TestCollectExpiredDeletionFailureReportedOnce(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	s.MaxAttempts = 1
	stuck := finishedAttempt(t, s, "stuck", 1, now.Add(-2*time.Hour))
	expired := finishedAttempt(t, s, "expired", 1, now.Add(-2*time.Hour))
	live := finishedAttempt(t, s, "live", 1000*3600, now.Add(-time.Hour))
	blockRemoval(t, stuck.Dir())

	removed, errs := s.Collect(now, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), stuck.Dir()) {
		t.Fatalf("同一个删不掉的目录只该报一条（TTL 删过就不再进封顶候选）：%+v", errs)
	}
	if _, err := os.Stat(stuck.Dir()); err != nil {
		t.Fatalf("删不掉的过期目录仍在：%v", err)
	}
	if _, err := os.Stat(expired.Dir()); !os.IsNotExist(err) {
		t.Fatalf("过期档案照常回收：%v", err)
	}
	if _, err := os.Stat(live.Dir()); err != nil {
		t.Fatalf("删不掉的那条不该挤掉配额内的活档案：%v", err)
	}
	if len(removed) != 1 || removed[0] != expired.Dir() {
		t.Fatalf("removed = %+v，期望只有 %s", removed, expired.Dir())
	}
}

func TestCollectWithoutCapKeepsEveryAttempt(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	s.MaxAttempts = 0
	older := beginAttempt(t, s, "older", 1, 1000*3600)
	if err := older.Finish("succeeded", nil, now.Add(-50*time.Hour)); err != nil {
		t.Fatal(err)
	}
	younger := beginAttempt(t, s, "younger", 1, 1000*3600)
	if err := younger.Finish("succeeded", nil, now); err != nil {
		t.Fatal(err)
	}
	if _, errs := s.Collect(now, map[string]bool{}); len(errs) != 0 {
		t.Fatalf("Collect: %+v", errs)
	}
	for _, dir := range []string{older.Dir(), younger.Dir()} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("MaxAttempts=0 是不封顶，未过 TTL 的 attempt 都要留着：%s（err=%v）", dir, err)
		}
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
	cmd := exec.Command("sleep", "30")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
	if err := rec.SetPGID(pgid); err != nil {
		t.Fatalf("SetPGID: %v", err)
	}
	records, err := s.RunningRecords()
	if err != nil || len(records) != 1 {
		t.Fatalf("running 记录：%+v err=%v", records, err)
	}
	got := records[0]
	if got.PGID != pgid || got.LeaseID != "lease-1" || got.Slot == nil || *got.Slot != 0 {
		t.Fatalf("持久事实不对：%+v", got)
	}
	start, ok := ProcStartTime(pgid)
	if !ok {
		t.Fatalf("ProcStartTime(%d) 读不到", pgid)
	}
	if got.BootID == "" || got.BootID != BootID() {
		t.Fatalf("bootId 没有往返（空 = 写盘/读盘丢了它）：%+v", got)
	}
	if got.LeaderStart != start {
		t.Fatalf("leaderStart 没有往返：got %d want %d", got.LeaderStart, start)
	}
	if id := got.GroupIdentity(); id != GroupOwned {
		t.Fatalf("往返后的记录必须还能认领自己启动的进程组：%v %+v", id, got)
	}
	if err := rec.SetPreCheckPGID(pgid); err != nil {
		t.Fatalf("SetPreCheckPGID: %v", err)
	}
	records, err = s.UnreapedRecords()
	if err != nil || len(records) != 1 {
		t.Fatalf("precheck 记录：%+v err=%v", records, err)
	}
	if pre := records[0]; pre.PreCheckPGID != pgid || pre.PreCheckBootID != BootID() ||
		!pre.PreCheckIdentity().Owned() || pre.PreCheckStart != start {
		t.Fatalf("预检组身份没有往返（崩溃窗口里认不出它）：%+v", pre)
	}
	if err := rec.ClearPreCheckPGID(); err != nil {
		t.Fatalf("ClearPreCheckPGID: %v", err)
	}
	records, _ = s.UnreapedRecords()
	if len(records) != 1 || records[0].PreCheckPGID != 0 || records[0].PreCheckIdentity() != GroupNotOurs {
		t.Fatalf("预检结束后必须清掉预检组身份：%+v", records)
	}
	if err := rec.Finish("succeeded", nil, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	records, _ = s.RunningRecords()
	if len(records) != 0 {
		t.Fatalf("终态后不能再算 running：%+v", records)
	}
}

func TestIsHexDirName(t *testing.T) {
	for name, want := range map[string]bool{
		"":                 false,
		"abc":              false, // 奇数位不是 hexName 的输出形状
		"abcdef":           true,
		"deadbeef":         true,
		"DEADBEEF":         false, // hexName 只产小写
		"user-notes":       false,
		"6a2b":             true,
		"6a2b-":            false,
		"6a2b\u00e9":       false,
		"0123456789abcdef": true,
	} {
		if got := isHexDirName(name); got != want {
			t.Fatalf("isHexDirName(%q) = %v, want %v", name, got, want)
		}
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

func TestCollectPrunesEmptiedParentsAndReadsUnknownMetaFields(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	expired, err := s.Begin(Record{
		TaskID: "expired", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 60, Phase: "succeeded", CreatedAt: now.Add(-2 * time.Hour),
		SystemWorkDir: filepath.Join(s.WorkRoot, hexName("expired"), "1"), Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := os.MkdirAll(expired.Record().SystemWorkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	future, err := s.Begin(Record{
		TaskID: "future", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 60, Phase: "succeeded", CreatedAt: now.Add(-2 * time.Hour), Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	patchMeta(t, future.Dir(), func(fields map[string]any) {
		fields["fieldFromANewerNode"] = map[string]any{"nested": []string{"a", "b"}}
	})
	kept := beginAttempt(t, s, "kept", 1, 0)
	broken, err := s.Begin(Record{
		TaskID: "broken", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 60, Phase: "succeeded", CreatedAt: now.Add(-2 * time.Hour), Manifest: []Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	patchMeta(t, broken.Dir(), func(fields map[string]any) { delete(fields, "taskId") })

	leaked := filepath.Join(s.Root, hexName("leaked-in-older-version")) // 旧版本只删子目录留下的空父目录
	if err := os.MkdirAll(leaked, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := now.Add(-2 * time.Hour)
	if err := os.Chtimes(leaked, stale, stale); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(s.Root, hexName("just-created"))
	if err := os.MkdirAll(fresh, 0o700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(s.Root, "user-notes")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(foreign, stale, stale); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.WorkRoot, "user-notes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(s.WorkRoot, "user-notes"), stale, stale); err != nil {
		t.Fatal(err)
	}

	removed, errs := s.Collect(now, map[string]bool{})
	if len(errs) != 1 {
		t.Fatalf("读不懂的 meta 必须跳过并计入错误（只有它一条）：%+v", errs)
	}
	if _, err := os.Stat(leaked); !os.IsNotExist(err) {
		t.Fatalf("旧版本留下的空父目录必须被回收：%v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("刚建的目录（可能正在被 Begin 填）不能回收：%v", err)
	}
	for _, dir := range []string{foreign, filepath.Join(s.WorkRoot, "user-notes")} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("名字不是 <hex> 的空目录不是本节点建的，不能删：%s（err=%v）", dir, err)
		}
	}
	if _, err := os.Stat(expired.Dir()); !os.IsNotExist(err) {
		t.Fatalf("过期目录应被回收：%v", err)
	}
	if _, err := os.Stat(expired.Record().SystemWorkDir); !os.IsNotExist(err) {
		t.Fatalf("系统 workDir 应随档案清理：%v", err)
	}
	emptied := []string{ // 刚清空的父目录要等静置够久（下一轮）才回收，避免和 Begin 抢建目录
		filepath.Dir(expired.Dir()), filepath.Dir(future.Dir()),
		filepath.Dir(expired.Record().SystemWorkDir)}
	for _, dir := range emptied {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("刚清空的父目录不该在同一轮里被回收：%s（err=%v）", dir, err)
		}
	}
	if _, errs = s.Collect(now.Add(time.Hour), map[string]bool{}); len(errs) != 1 {
		t.Fatalf("第二轮 Collect 只该剩那条读不懂的 meta：%+v", errs)
	}
	for _, dir := range emptied {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("静置够久的空父目录下一轮必须被回收：%s（err=%v）", dir, err)
		}
	}
	for _, dir := range []string{foreign, filepath.Join(s.WorkRoot, "user-notes")} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("非 <hex> 目录无论静置多久都不能被 GC 碰到：%s（err=%v）", dir, err)
		}
	}
	if _, err := os.Stat(kept.Dir()); err != nil {
		t.Fatalf("TTL=0 的档案与其父目录都要留着：%v", err)
	}
	if _, err := os.Stat(broken.Dir()); err != nil {
		t.Fatalf("读不懂的 meta 对应的目录不能被删：%v", err)
	}
	if _, err := os.Stat(filepath.Dir(broken.Dir())); err != nil {
		t.Fatalf("非空父目录不能被当成空父目录回收：%v", err)
	}
	sort.Strings(removed)
	want := []string{expired.Record().SystemWorkDir, expired.Dir(), future.Dir()}
	sort.Strings(want)
	if len(removed) != len(want) || removed[0] != want[0] || removed[1] != want[1] || removed[2] != want[2] {
		t.Fatalf("removed 只列系统路径（不含父目录）：%+v", removed)
	}
}

// TestGroupIdentityIsSingleSourceOfTruth 钉住 #927 的验收 4：同一批 fixture 上，
// 三个旧谓词合并成的 GroupIdentity 必须自洽 —— Owned ⇒ Reclaimable、Reused ⇒ !Reclaimable，
// 且任何一个解析器改动（字段偏移、boot_id 来源）都会让某一行红。
func TestGroupIdentityIsSingleSourceOfTruth(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
	start, ok := ProcStartTime(pgid)
	if !ok {
		t.Fatalf("ProcStartTime(%d) 读不到：%v", pgid, ok)
	}

	own := Record{PGID: pgid, BootID: BootID(), LeaderStart: start}
	otherStart := Record{PGID: pgid, BootID: BootID(), LeaderStart: start + 1}
	otherBoot := Record{PGID: pgid, BootID: "00000000-0000-0000-0000-000000000000", LeaderStart: start}
	leaderGone := Record{PGID: 999999, BootID: BootID(), LeaderStart: 1}
	legacy := Record{PGID: pgid}
	none := Record{PGID: 0}

	for _, tc := range []struct {
		name string
		rec  Record
		want GroupIdentity
	}{
		{"同一开机同一 leader 启动时刻", own, GroupOwned},
		{"starttime 变了 = 号被回绕复用", otherStart, GroupReused},
		{"boot_id 变了 = 重启过", otherBoot, GroupReused},
		{"leader 已退出但组不空", leaderGone, GroupReclaimable},
		{"缺身份字段的老记录退回只看 pgid 存活", legacy, GroupOwned},
		{"pgid=0", none, GroupNotOurs},
	} {
		got := tc.rec.GroupIdentity()
		if got != tc.want {
			t.Fatalf("%s：GroupIdentity = %v, want %v（%+v）", tc.name, got, tc.want, tc.rec)
		}
		if got.Owned() && !got.Reclaimable() {
			t.Fatalf("%s：Owned ⇒ Reclaimable 被破坏（%v）", tc.name, got)
		}
		if got.Reused() && got.Reclaimable() {
			t.Fatalf("%s：Reused ⇒ !Reclaimable 被破坏（%v）", tc.name, got)
		}
		if got == GroupNotOurs && (got.Reclaimable() || got.Owned()) {
			t.Fatalf("%s：没有组就既不可回收也不可认领（%v）", tc.name, got)
		}
		if got.Reclaimable() != (got == GroupOwned || got == GroupReclaimable) {
			t.Fatalf("%s：Reclaimable 只认 Owned/Reclaimable 两档（%v）", tc.name, got)
		}
	}
	if leaderGone.GroupIdentity().Owned() {
		t.Fatal("leader 已退出时证明不了身份，不能报 Owned（#797 review：按期收割仍可回收）")
	}
}

func patchMeta(t *testing.T, dir string, patch func(map[string]any)) {
	t.Helper()
	target := filepath.Join(dir, MetaFileName)
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("读 meta: %v", err)
	}
	fields := map[string]any{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("解 meta: %v", err)
	}
	patch(fields)
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("编 meta: %v", err)
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		t.Fatalf("写 meta: %v", err)
	}
}
