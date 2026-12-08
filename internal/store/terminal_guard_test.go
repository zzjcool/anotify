package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 相位写入只许出现在终态实现里；唯一的例外是派发授予（pending→running 与租约/槽绑定同一条语句）。
var taskPhaseWriteAllow = map[string]int{
	"execution_auth.go": 1,
}

func storeSourceFiles(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读目录: %v", err)
	}
	out := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(".", name))
		if rerr != nil {
			t.Fatalf("读 %s: %v", name, rerr)
		}
		out[name] = string(raw)
	}
	if len(out) < 40 {
		t.Fatalf("只扫到 %d 个源文件 —— 扫描面坏了，绿是假的", len(out))
	}
	return out
}

func taskPhaseWritesPerFile(src string) int {
	n := 0
	rest := src
	for {
		i := strings.Index(rest, "UPDATE tasks")
		if i < 0 {
			return n
		}
		rest = rest[i+len("UPDATE tasks"):]
		end := strings.Index(rest, "`")
		if end < 0 {
			end = len(rest)
		}
		stmt := rest[:end]
		if w := strings.Index(stmt, "WHERE"); w >= 0 {
			stmt = stmt[:w]
		}
		if strings.Contains(stmt, "phase = ") || strings.Contains(stmt, "phase=") {
			n++
		}
	}
}

func TestTaskPhaseWritesLiveInTerminal(t *testing.T) {
	total := 0
	for name, src := range storeSourceFiles(t) {
		got := taskPhaseWritesPerFile(src)
		total += got
		allow := taskPhaseWriteAllow[name]
		if name == "terminal.go" {
			allow = got
		}
		if got != allow {
			t.Errorf("%s 有 %d 条 UPDATE tasks 写 phase，允许 %d 条：终态/重排相位只能在 terminal.go 里写（新终态入口走 finishTxGuarded，不要手写列集合）", name, got, allow)
		}
	}
	if total < 3 {
		t.Fatalf("只扫到 %d 条相位写入 —— 扫描面坏了（终态 + 重排 + 授予 = 3）", total)
	}
}

func TestSlotReleaseCallSitesLiveInTerminal(t *testing.T) {
	total := 0
	for name, src := range storeSourceFiles(t) {
		got := 0
		for _, line := range strings.Split(src, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "func releaseSlotBindingOn(") {
				continue
			}
			got += strings.Count(line, "releaseSlotBindingOn(")
		}
		total += got
		if got > 0 && name != "terminal.go" {
			t.Errorf("%s 直接调 releaseSlotBindingOn：还槽只有 terminal.go 的两个入口（reapAndReleaseSlotOn / ReleaseSlot）", name)
		}
	}
	if total != 2 {
		t.Fatalf("releaseSlotBindingOn 的调用点是 %d，want 2（reapAndReleaseSlotOn + ReleaseSlot）——#926 要求释槽不是调用方义务", total)
	}
}
