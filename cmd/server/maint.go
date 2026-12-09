package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzjcool/anotify/internal/resultspool"
	"github.com/zzjcool/anotify/internal/store"
)

const maxReportedIDs = 20

func maintUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: anotify <command>")
	fmt.Fprintln(w, "  anotify db stats   --db PATH              库文件字节 + page_count/page_size/freelist（打开即应用幂等迁移）")
	fmt.Fprintln(w, "  anotify db verify  --db PATH              integrity_check + foreign_key_check（恢复后自检）")
	fmt.Fprintln(w, "  anotify db compact --db PATH --yes        wal_checkpoint(TRUNCATE) + VACUUM（必须停服）")
	fmt.Fprintln(w, "  anotify spool orphans --db PATH [--root DIR] [--delete]")
	fmt.Fprintln(w, "                                            枚举 artifacts/objects 里不在库中的孤儿字节（默认只读）")
	fmt.Fprintln(w, "  PATH 缺省取 ANOTIFY_DB（默认 ./anotify.db）；--root 缺省取 ANOTIFY_ARTIFACT_SPOOL_DIR 或 <db 同目录>/artifacts")
}

func wantsHelp(s string) bool { return s == "-h" || s == "--help" || s == "help" }

func parseMaintFlags(fs *flag.FlagSet, args []string, stderr io.Writer) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 2, false
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "多余的参数: %v\n", fs.Args())
		return 2, false
	}
	return 0, true
}

func runMaintenance(stdout, stderr io.Writer, args []string) int {
	if len(args) == 0 {
		maintUsage(stderr)
		return 2
	}
	switch args[0] {
	case "db":
		return runDBMaintenance(stdout, stderr, args[1:])
	case "spool":
		return runSpoolMaintenance(stdout, stderr, args[1:])
	case "-h", "--help", "help":
		maintUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "未知命令 %q\n", args[0])
		maintUsage(stderr)
		return 2
	}
}

func runDBMaintenance(stdout, stderr io.Writer, args []string) int {
	if len(args) == 0 {
		maintUsage(stderr)
		return 2
	}
	if wantsHelp(args[0]) {
		maintUsage(stdout)
		return 0
	}
	switch args[0] {
	case "stats":
		return runDBStats(stdout, stderr, args[1:])
	case "verify":
		return runDBVerify(stdout, stderr, args[1:])
	case "compact":
		return runDBCompact(stdout, stderr, args[1:])
	default:
		fmt.Fprintf(stderr, "未知的 db 子命令 %q\n", args[0])
		maintUsage(stderr)
		return 2
	}
}

func runSpoolMaintenance(stdout, stderr io.Writer, args []string) int {
	if len(args) == 0 {
		maintUsage(stderr)
		return 2
	}
	if wantsHelp(args[0]) {
		maintUsage(stdout)
		return 0
	}
	if args[0] == "orphans" {
		return runSpoolOrphans(stdout, stderr, args[1:])
	}
	fmt.Fprintf(stderr, "未知的 spool 子命令 %q\n", args[0])
	maintUsage(stderr)
	return 2
}

func defaultDBPath() string {
	if v := strings.TrimSpace(os.Getenv("ANOTIFY_DB")); v != "" {
		return v
	}
	return "./anotify.db"
}

func defaultSpoolRoot(dbPath string) string {
	if v := strings.TrimSpace(os.Getenv("ANOTIFY_ARTIFACT_SPOOL_DIR")); v != "" {
		return v
	}
	return filepath.Join(filepath.Dir(dbPath), "artifacts")
}

func dbFlags(stderr io.Writer, name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("db", defaultDBPath(), "SQLite 库路径（默认 ANOTIFY_DB 或 ./anotify.db）")
	return fs, path
}

func openExistingDB(path string) (*store.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("库文件 %s 不可用: %w", path, err)
	}
	db, err := store.Open(path)
	if err != nil {
		return nil, err
	}
	return db, nil
}

func formatStats(s store.DBFileStats) string {
	return fmt.Sprintf("page_size=%d page_count=%d freelist=%d data_bytes=%d free_bytes=%d file_bytes=%d wal_bytes=%d",
		s.PageSize, s.PageCount, s.FreelistCount, s.DataBytes, s.FreeBytes, s.FileBytes, s.WalBytes)
}

func runDBStats(stdout, stderr io.Writer, args []string) int {
	fs, dbPath := dbFlags(stderr, "anotify db stats")
	if code, ok := parseMaintFlags(fs, args, stderr); !ok {
		return code
	}
	db, err := openExistingDB(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	defer db.Close()
	stats, err := db.FileStats(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "db=%s %s\n", *dbPath, formatStats(stats))
	return 0
}

func runDBVerify(stdout, stderr io.Writer, args []string) int {
	fs, dbPath := dbFlags(stderr, "anotify db verify")
	if code, ok := parseMaintFlags(fs, args, stderr); !ok {
		return code
	}
	db, err := openExistingDB(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	defer db.Close()
	rep, err := db.IntegrityCheck(context.Background())
	integrity := "ok"
	if len(rep.IntegrityIssues) != 0 {
		integrity = "failed"
	}
	foreignKey := "ok"
	if rep.ForeignKeyIssues != 0 {
		foreignKey = "failed"
	}
	fmt.Fprintf(stdout, "db=%s integrity=%s foreign_key=%s foreign_key_issues=%d\n",
		*dbPath, integrity, foreignKey, rep.ForeignKeyIssues)
	for _, issue := range rep.IntegrityIssues {
		fmt.Fprintf(stdout, "  integrity: %s\n", issue)
	}
	for _, detail := range rep.ForeignKeyDetails {
		fmt.Fprintf(stdout, "  foreign_key: %s\n", detail)
	}
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	if !rep.OK {
		return 1
	}
	return 0
}

func runDBCompact(stdout, stderr io.Writer, args []string) int {
	fs, dbPath := dbFlags(stderr, "anotify db compact")
	yes := fs.Bool("yes", false, "确认执行 VACUUM（需要约 2× 文件大小的空闲空间与整段停机）")
	if code, ok := parseMaintFlags(fs, args, stderr); !ok {
		return code
	}
	if !*yes {
		fmt.Fprintln(stderr, "拒绝执行：compact 会先 wal_checkpoint(TRUNCATE)、再 VACUUM（独占写锁 + 约 2× 文件大小的空闲空间）。")
		fmt.Fprintln(stderr, "先停掉服务，确认磁盘余量后再加 --yes 重跑。")
		return 2
	}
	db, err := openExistingDB(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	defer db.Close()
	rep, err := db.Compact(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "db=%s\n", *dbPath)
	fmt.Fprintf(stdout, "before %s\n", formatStats(rep.Before))
	fmt.Fprintf(stdout, "after  %s\n", formatStats(rep.After))
	fmt.Fprintf(stdout, "reclaimed_bytes=%d\n", rep.ReclaimedBytes)
	return 0
}

func runSpoolOrphans(stdout, stderr io.Writer, args []string) int {
	fs, dbPath := dbFlags(stderr, "anotify spool orphans")
	root := fs.String("root", "", "产物托管根（默认 ANOTIFY_ARTIFACT_SPOOL_DIR 或 <db 同目录>/artifacts）")
	remove := fs.Bool("delete", false, "删除孤儿字节（只删 objects/ 里不在库中的 id）")
	if code, ok := parseMaintFlags(fs, args, stderr); !ok {
		return code
	}
	if strings.TrimSpace(*root) == "" {
		*root = defaultSpoolRoot(*dbPath)
	}
	if info, err := os.Stat(*root); err != nil {
		fmt.Fprintf(stderr, "错误: 产物根 %s 不可用: %v\n", *root, err)
		return 1
	} else if !info.IsDir() {
		fmt.Fprintf(stderr, "错误: 产物根 %s 不是目录\n", *root)
		return 1
	}
	db, err := openExistingDB(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	defer db.Close()
	scan, err := resultspool.ListObjectsAt(*root)
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	ctx := context.Background()
	ids := make([]string, 0, len(scan.Objects))
	for _, o := range scan.Objects {
		ids = append(ids, o.ID)
	}
	known, err := db.KnownArtifactObjectIDs(ctx, ids)
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	live, err := db.LiveManifestObjectIDs(ctx, 0)
	if err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}

	onDisk := make(map[string]bool, len(scan.Objects))
	orphans := make([]string, 0)
	var orphanBytes int64
	for _, o := range scan.Objects {
		if known[o.ID] {
			onDisk[o.ID] = true
			continue
		}
		orphans = append(orphans, o.ID)
		orphanBytes += o.Bytes
	}
	missing := make([]string, 0)
	for _, id := range live {
		if !onDisk[id] {
			missing = append(missing, id)
		}
	}

	fmt.Fprintf(stdout, "root=%s db=%s objects=%d ignored=%d known=%d orphans=%d orphan_bytes=%d missing=%d\n",
		*root, *dbPath, len(scan.Objects), len(scan.Ignored), len(ids)-len(orphans),
		len(orphans), orphanBytes, len(missing))
	for i, id := range orphans {
		if i == maxReportedIDs {
			fmt.Fprintf(stdout, "  ... 还有 %d 个孤儿（用 --delete 清理，或直接看 objects/）\n", len(orphans)-maxReportedIDs)
			break
		}
		fmt.Fprintf(stdout, "  orphan id=%s\n", id)
	}
	for i, id := range missing {
		if i == maxReportedIDs {
			fmt.Fprintf(stdout, "  ... 还有 %d 个缺字节的对象\n", len(missing)-maxReportedIDs)
			break
		}
		fmt.Fprintf(stdout, "  missing id=%s\n", id)
	}
	if len(scan.Ignored) != 0 {
		fmt.Fprintf(stdout, "  忽略（不是合法对象名/非普通文件）: %s\n", strings.Join(scan.Ignored, ", "))
	}

	status := 0
	if *remove && len(orphans) != 0 {
		sp, err := resultspool.New(*root)
		if err != nil {
			fmt.Fprintf(stderr, "错误: 打开产物池: %v\n", err)
			return 1
		}
		failed := 0
		for _, id := range orphans {
			if err := sp.Remove(id); err != nil {
				failed++
				fmt.Fprintf(stderr, "错误: 删除孤儿 %s: %v\n", id, err)
			}
		}
		fmt.Fprintf(stdout, "deleted=%d failed=%d\n", len(orphans)-failed, failed)
		if failed != 0 {
			status = 1
		}
	}
	if len(missing) != 0 {
		fmt.Fprintln(stderr, "警告: 库里有活动 manifest 的对象缺字节（下载会 410，且 purged_at 仍为空）——见 docs/backup-restore.md")
		status = 1
	}
	return status
}
