package store

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 相位写入只允许发生在 task_transition.go（#926 防回退）：新开一条手写终态路径
// 会绕过「清授权列 + 释槽」的同事务副作用，正是 #682 的形态。
func TestTaskPhaseWriteHasSingleSource(t *testing.T) {
	pattern := regexp.MustCompile(`UPDATE tasks SET phase`)
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	var hits []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(".", name))
		if rerr != nil {
			t.Fatalf("read %s: %v", name, rerr)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if pattern.MatchString(line) {
				hits = append(hits, name+":"+itoa64(int64(i+1)))
			}
		}
	}
	if len(hits) != 1 || !strings.HasPrefix(hits[0], "task_transition.go:") {
		t.Fatalf("tasks.phase 只能由 task_transition.go 的 updatePhaseOn 写（#926），实际命中 %v", hits)
	}
}
