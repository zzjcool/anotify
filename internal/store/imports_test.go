package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	projectImportPrefix = "github.com/zzjcool/anotify/"
	selfImportPath      = projectImportPrefix + "internal/store"
	storePattern        = "."
	internalPattern     = "../../internal/..."
)

type storeImportPolicy struct {
	allow []string
	deny  []string
}

func loadStoreImportPolicy(t *testing.T) storeImportPolicy {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".anotify", "modules.json"))
	if err != nil {
		t.Fatalf("读 .anotify/modules.json: %v", err)
	}
	var cfg struct {
		Modules []struct {
			Area        string   `json:"area"`
			ImportAllow []string `json:"importAllow"`
			ImportDeny  []string `json:"importDeny"`
		} `json:"modules"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("解析 .anotify/modules.json: %v", err)
	}
	for _, m := range cfg.Modules {
		if m.Area != "store" {
			continue
		}
		if len(m.ImportAllow) == 0 || len(m.ImportDeny) == 0 {
			t.Fatalf(".anotify/modules.json 的 store area 缺少 importAllow/importDeny（#949）")
		}
		return storeImportPolicy{allow: m.ImportAllow, deny: m.ImportDeny}
	}
	t.Fatalf(".anotify/modules.json 没有 store area")
	return storeImportPolicy{}
}

func goListLines(t *testing.T, format string, patterns ...string) []string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("找不到 go（import 方向检查需要它）：%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, goBin, append([]string{"list", "-f", format}, patterns...)...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("go list %v: %v\n%s", patterns, err, exitErr.Stderr)
		}
		t.Fatalf("go list %v: %v", patterns, err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestStoreImportsStayInsideWhitelistedLeaves(t *testing.T) {
	policy := loadStoreImportPolicy(t)
	allowed := map[string]bool{}
	for _, p := range policy.allow {
		allowed[projectImportPrefix+p] = true
	}
	used := map[string]bool{}
	for _, dep := range goListLines(t, "{{range .Imports}}{{println .}}{{end}}", storePattern) {
		if !strings.HasPrefix(dep, projectImportPrefix) {
			continue
		}
		if !allowed[dep] {
			t.Fatalf("internal/store import 了白名单外的本项目包 %q：白名单是 .anotify/modules.json 的 store importAllow，理由见 internal/store/AGENTS.md §1（#949）",
				strings.TrimPrefix(dep, projectImportPrefix))
		}
		used[dep] = true
	}
	for _, p := range policy.allow {
		if !used[projectImportPrefix+p] {
			t.Fatalf("importAllow 里的 %q 没被 store import：过期条目，删掉它而不是留着当先例", p)
		}
	}
}

func TestStoreImportWhitelistEntriesAreLeafPackages(t *testing.T) {
	policy := loadStoreImportPolicy(t)
	for _, p := range policy.allow {
		for _, dep := range goListLines(t, "{{range .Imports}}{{println .}}{{end}}", filepath.Join("..", "..", p)) {
			if dep == selfImportPath {
				t.Fatalf("importAllow 的 %q import 了 internal/store：store 再 import 它就是 import 循环，这条白名单项永远用不了（#949）", p)
			}
		}
	}
}

func TestStoreImportDenyListCoversEveryInternalPackage(t *testing.T) {
	policy := loadStoreImportPolicy(t)
	allowed := map[string]bool{"internal/store": true}
	for _, p := range policy.allow {
		allowed[p] = true
	}
	denied := map[string]bool{}
	for _, p := range policy.deny {
		denied[p] = true
	}
	existing := map[string]bool{}
	for _, pkg := range goListLines(t, "{{.ImportPath}}", internalPattern) {
		rel := strings.TrimPrefix(pkg, projectImportPrefix)
		existing[rel] = true
		if allowed[rel] {
			if denied[rel] {
				t.Fatalf("%q 同时出现在 importAllow 与 importDeny", rel)
			}
			continue
		}
		if !denied[rel] {
			t.Fatalf("internal 包 %q 既不在 importAllow 也不在 importDeny：新增包必须择一登记（.anotify/modules.json 的 store area）", rel)
		}
	}
	for _, p := range policy.deny {
		if !existing[p] {
			t.Fatalf("importDeny 里的 %q 不是真实的 internal 包：过期条目删掉（route/source 就是这么躺进白名单的，#949）", p)
		}
	}
}
