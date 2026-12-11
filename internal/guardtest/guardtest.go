// Package guardtest 是静态扫描共用的走查脚手架（#1166）：internal/ 与 cmd/ 的非测试 Go 文件、剥行注释、豁免标记各只有一份。
package guardtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type Source struct {
	Path string
	Body string
}

func Scan(t *testing.T, skip ...string) []Source {
	t.Helper()
	root := filepath.Join("..", "..")
	skipped := make(map[string]bool, len(skip))
	for _, dir := range skip {
		skipped[filepath.Join(root, filepath.FromSlash(dir))] = true
	}
	var files []Source
	for _, area := range []string{"internal", "cmd"} {
		walkErr := filepath.WalkDir(filepath.Join(root, area), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if skipped[path] {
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
			files = append(files, Source{Path: filepath.ToSlash(rel), Body: string(raw)})
			return nil
		})
		if walkErr != nil {
			t.Fatalf("扫描 %s/ 失败: %v", area, walkErr)
		}
	}
	if len(files) < 100 {
		t.Fatalf("只扫到 %d 个非测试 Go 文件：扫描面坏了", len(files))
	}
	return files
}

func StripComment(line string) string {
	if i := strings.Index(line, "//"); i >= 0 {
		return line[:i]
	}
	return line
}

func ExemptNear(lines []string, i int, tag string) bool {
	return strings.Contains(lines[i], tag) || (i > 0 && strings.Contains(lines[i-1], tag))
}
