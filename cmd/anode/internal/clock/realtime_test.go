package clock

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type realtimeSite struct {
	file string
	code string
	why  string
}

var realtimeSites = []realtimeSite{
	{"internal/clock/clock.go", "func (Real) Now() time.Time { return time.Now() }",
		"Real 是生产时钟的唯一定义点"},
	{"internal/upload/upload.go", "lastProgress.Store(time.Now().UnixNano())",
		"无进展看门狗按 time.Ticker/time.Since 的真实经过时间判定，注入假时钟会让 stall 永不触发；上传总预算由租约 ctx 界定"},
	{"internal/upload/upload.go", "p.last.Store(time.Now().UnixNano())",
		"同上：progressReader 的进展时刻只被实时看门狗读取"},
	{"internal/install/install.go", "capturedAt := time.Now().UTC()",
		"PATH 抓取记录的是宿主安装事实的发生时刻，安装 CLI 没有任务/GC 时钟"},
}

func TestTimeNowIsConfinedToRealClockAndDeclaredSites(t *testing.T) {
	root := filepath.Join(repoRoot(t), "cmd", "anode")
	actual := map[string]int{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(data), "\n") {
			if i := strings.Index(line, "//"); i >= 0 {
				line = line[:i]
			}
			if strings.Contains(line, "time.Now()") {
				actual[filepath.ToSlash(rel)+"::"+strings.TrimSpace(line)]++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 cmd/anode 失败: %v", err)
	}
	declared := map[string]int{}
	for _, site := range realtimeSites {
		if strings.TrimSpace(site.why) == "" {
			t.Fatalf("白名单 %s::%s 缺理由", site.file, site.code)
		}
		declared[site.file+"::"+site.code]++
	}
	for key, n := range actual {
		if declared[key] < n {
			t.Errorf("非测试代码里的 time.Now() 没有登记理由（%s，%d 处）：改用注入的 clock.Clock", key, n)
		}
	}
	for key := range declared {
		if actual[key] == 0 {
			t.Errorf("白名单已过期：%s 处不再有 time.Now()，删掉这条", key)
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("从当前目录向上找不到 go.mod")
		}
		dir = parent
	}
}
