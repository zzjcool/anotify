package inflight

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var handRolledTable = regexp.MustCompile(`^\s*[A-Za-z_][A-Za-z0-9_]*([Ii]nflight|[Ww]aiter|singleflight)[A-Za-z0-9_]*\s+map\[`)

func stripLineComment(line string) string {
	if i := strings.Index(line, "//"); i >= 0 {
		return line[:i]
	}
	return line
}

func TestNoHandRolledInFlightTables(t *testing.T) {
	root := filepath.Join("..", "..")
	self := filepath.Join(root, "internal", "inflight")
	var bad []string
	for _, area := range []string{"internal", "cmd"} {
		walkErr := filepath.WalkDir(filepath.Join(root, area), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path == self {
					return fs.SkipDir
				}
				return nil
			}
			if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			rel = filepath.ToSlash(rel)
			for i, line := range strings.Split(string(raw), "\n") {
				code := stripLineComment(line)
				if strings.Contains(code, "TryLock(") {
					bad = append(bad, fmt.Sprintf("%s:%d TryLock(...)", rel, i+1))
				}
				if handRolledTable.MatchString(code) {
					bad = append(bad, fmt.Sprintf("%s:%d map[...] 在飞表", rel, i+1))
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("扫描 %s/ 失败: %v", area, walkErr)
		}
	}
	if len(bad) > 0 {
		t.Fatalf(`手写单飞/在飞表（#952）：这些形状必须改用 inflight.Table，否则上限、TTL 与"超限/过期打 WARN"各写一遍：
  %s`, strings.Join(bad, "\n  "))
	}
}
