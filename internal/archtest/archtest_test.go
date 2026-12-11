package archtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	projectImportPrefix = "github.com/zzjcool/anotify/"
	sunkSpecPackage     = projectImportPrefix + "internal/pkgspec"
	minScannedPackages  = 40
	minModules          = 11
)

const (
	codeImportNotAllowed = "IMPORT_NOT_ALLOWED"
	codeImportAllowMiss  = "IMPORT_ALLOW_MISSING"
	codeAllowUnknown     = "ALLOW_UNKNOWN"
	codeAllowUnused      = "ALLOW_UNUSED"
	codeAllowSelf        = "ALLOW_SELF"
	codeAllowAndDeny     = "ALLOW_AND_DENY"
	codeDenyUnknown      = "DENY_UNKNOWN"
	codeUnclassified     = "UNCLASSIFIED"
)

type moduleSpec struct {
	Area        string    `json:"area"`
	Paths       []string  `json:"paths"`
	ImportAllow *[]string `json:"importAllow"`
	ImportDeny  []string  `json:"importDeny"`
}

type moduleConfig struct {
	DefaultArea string       `json:"defaultArea"`
	Modules     []moduleSpec `json:"modules"`
}

type goPackage struct {
	ImportPath string
	Dir        string
	Imports    []string
}

type finding struct {
	Code    string
	Area    string
	Message string
}

func (f finding) String() string {
	return fmt.Sprintf("%s [%s] %s", f.Code, f.Area, f.Message)
}

func loadModuleConfig(file string) (*moduleConfig, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("读模块配置 %s: %w", file, err)
	}
	var cfg moduleConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析模块配置 %s: %w", file, err)
	}
	if len(cfg.Modules) == 0 {
		return nil, fmt.Errorf("%s 没有 modules 条目", file)
	}
	if cfg.DefaultArea == "" {
		return nil, fmt.Errorf("%s 缺少 defaultArea", file)
	}
	return &cfg, nil
}

func listPackages(root string) ([]goPackage, error) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return nil, fmt.Errorf("找不到 go（依赖边界判定需要它）: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "list", "-json", "./...")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list ./...: %w\n%s", err, stderr.String())
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	pkgs := []goPackage{}
	for {
		var raw struct {
			ImportPath string
			Dir        string
			Imports    []string
		}
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("解析 go list 输出: %w", err)
		}
		dir, err := filepath.Rel(root, raw.Dir)
		if err != nil {
			return nil, fmt.Errorf("算 %s 的相对路径: %w", raw.Dir, err)
		}
		pkgs = append(pkgs, goPackage{ImportPath: raw.ImportPath, Dir: filepath.ToSlash(dir), Imports: raw.Imports})
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("go list ./... 返回 0 个包：扫描面坏了")
	}
	return pkgs, nil
}

func dirBase(p string) (string, bool) {
	p = strings.TrimSuffix(strings.TrimSpace(p), "/")
	if strings.HasSuffix(p, "/**") {
		p = strings.TrimSuffix(p, "/**")
	} else if strings.Contains(p, "*") || strings.Contains(path.Base(p), ".") {
		return "", false
	}
	if p == "" || strings.Contains(p, "*") || strings.Contains(path.Base(p), ".") {
		return "", false
	}
	return p, true
}

func (c *moduleConfig) areaOf(dir string) string {
	for _, m := range c.Modules {
		for _, p := range m.Paths {
			base, ok := dirBase(p)
			if !ok {
				continue
			}
			if dir == base || strings.HasPrefix(dir, base+"/") {
				return m.Area
			}
		}
	}
	return c.DefaultArea
}

func evaluate(c *moduleConfig, pkgs []goPackage) []finding {
	byRel := map[string]goPackage{}
	existing := map[string]bool{}
	internalPkgs := map[string]bool{}
	for _, p := range pkgs {
		rel := strings.TrimPrefix(p.ImportPath, projectImportPrefix)
		byRel[rel] = p
		existing[rel] = true
		if strings.HasPrefix(rel, "internal/") {
			internalPkgs[rel] = true
		}
	}
	ownByArea := map[string]map[string]bool{}
	for _, p := range pkgs {
		rel := strings.TrimPrefix(p.ImportPath, projectImportPrefix)
		area := c.areaOf(p.Dir)
		if ownByArea[area] == nil {
			ownByArea[area] = map[string]bool{}
		}
		ownByArea[area][rel] = true
	}

	out := []finding{}
	for _, m := range c.Modules {
		own := ownByArea[m.Area]
		if m.ImportAllow == nil {
			out = append(out, finding{codeImportAllowMiss, m.Area,
				fmt.Sprintf(".anotify/modules.json 的 %s 没有 importAllow：每个 area 都要显式登记依赖边界（#1164）", m.Area)})
			continue
		}
		allow := map[string]bool{}
		for _, a := range *m.ImportAllow {
			allow[a] = true
		}
		denied := map[string]bool{}
		for _, d := range m.ImportDeny {
			denied[d] = true
		}

		used := map[string]bool{}
		from := make([]string, 0, len(own))
		for rel := range own {
			from = append(from, rel)
		}
		sort.Strings(from)
		for _, rel := range from {
			for _, imp := range byRel[rel].Imports {
				if !strings.HasPrefix(imp, projectImportPrefix) {
					continue
				}
				dep := strings.TrimPrefix(imp, projectImportPrefix)
				if own[dep] {
					continue
				}
				used[dep] = true
				if !allow[dep] {
					out = append(out, finding{codeImportNotAllowed, m.Area,
						fmt.Sprintf("%s imports %s，但 %s 的 importAllow 没有它（.anotify/modules.json；改边界前先读该 area 的模块约定）", rel, dep, m.Area)})
				}
			}
		}

		for _, entry := range *m.ImportAllow {
			switch {
			case own[entry]:
				out = append(out, finding{codeAllowSelf, m.Area,
					fmt.Sprintf("importAllow 里的 %q 就在 %s 自己名下：同 area 的 import 本来就放行，删掉这条", entry, m.Area)})
			case !existing[entry]:
				out = append(out, finding{codeAllowUnknown, m.Area,
					fmt.Sprintf("importAllow 里的 %q 不是真实存在的包：过期条目删掉", entry)})
			case !used[entry]:
				out = append(out, finding{codeAllowUnused, m.Area,
					fmt.Sprintf("importAllow 里的 %q 没有被 %s 的任何包 import：过期条目删掉，别留着当先例", entry, m.Area)})
			}
			if denied[entry] {
				out = append(out, finding{codeAllowAndDeny, m.Area,
					fmt.Sprintf("%q 同时出现在 importAllow 与 importDeny", entry)})
			}
		}

		if len(m.ImportDeny) == 0 {
			continue
		}
		for _, dep := range sortedKeys(internalPkgs) {
			if own[dep] || allow[dep] {
				continue
			}
			if !denied[dep] {
				out = append(out, finding{codeUnclassified, m.Area,
					fmt.Sprintf("internal 包 %q 既不在 importAllow 也不在 importDeny：新增包必须择一登记（.anotify/modules.json 的 %s）", dep, m.Area)})
			}
		}
		for _, entry := range m.ImportDeny {
			if !existing[entry] {
				out = append(out, finding{codeDenyUnknown, m.Area,
					fmt.Sprintf("importDeny 里的 %q 不是真实存在的包：过期条目删掉", entry)})
			}
		}
	}
	return out
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("定位仓库根失败: %v", err)
	}
	return root
}

func mustConfig(t *testing.T, root string) *moduleConfig {
	t.Helper()
	cfg, err := loadModuleConfig(filepath.Join(root, ".anotify", "modules.json"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func mustPackages(t *testing.T, root string) []goPackage {
	t.Helper()
	pkgs, err := listPackages(root)
	if err != nil {
		t.Fatal(err)
	}
	return pkgs
}

func codesOf(findings []finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Code)
	}
	return out
}

func hasCode(findings []finding, code string) bool {
	for _, f := range findings {
		if f.Code == code {
			return true
		}
	}
	return false
}

func pkg(rel string, imports ...string) goPackage {
	full := make([]string, 0, len(imports))
	for _, i := range imports {
		full = append(full, projectImportPrefix+i)
	}
	return goPackage{ImportPath: projectImportPrefix + rel, Dir: rel, Imports: full}
}

func fixtureConfig() *moduleConfig {
	emptyAllow := []string{}
	storeAllow := []string{"internal/pkgspec"}
	edgeAllow := []string{"internal/store"}
	return &moduleConfig{
		DefaultArea: "cross",
		Modules: []moduleSpec{
			{Area: "store", Paths: []string{"internal/store/**"}, ImportAllow: &storeAllow},
			{Area: "edge", Paths: []string{"internal/protocol/**", "internal/ws/**"}, ImportAllow: &edgeAllow},
			{Area: "cross", Paths: []string{"AGENTS.md"}, ImportAllow: &emptyAllow},
		},
	}
}

func TestAbsentImportAllowIsRed(t *testing.T) {
	cfg := &moduleConfig{DefaultArea: "cross", Modules: []moduleSpec{
		{Area: "routing", Paths: []string{"internal/route/**"}},
	}}
	if fs := evaluate(cfg, []goPackage{pkg("internal/route")}); !hasCode(fs, codeImportAllowMiss) {
		t.Fatalf("缺 importAllow 的 area 必须判红，实际 %v", fs)
	}
}

func TestImportOutsideAllowListIsRed(t *testing.T) {
	cfg := fixtureConfig()
	pkgs := []goPackage{
		pkg("internal/ws", "internal/server", "internal/store"),
		pkg("internal/server"),
		pkg("internal/store", "internal/pkgspec"),
		pkg("internal/pkgspec"),
	}
	fs := evaluate(cfg, pkgs)
	if !hasCode(fs, codeImportNotAllowed) {
		t.Fatalf("internal/ws -> internal/server 必须判红（edge 的 importAllow 里没有 server），实际 %v", fs)
	}
	if hasCode(fs, codeAllowUnused) {
		t.Fatalf("fixture 的 allow 条目都被用到了，不该报过期：%v", fs)
	}
	for _, f := range fs {
		if f.Code == codeImportNotAllowed && !strings.Contains(f.Message, "internal/server") {
			t.Fatalf("只有 ws -> server 这一条该判越界，实际 %v", f)
		}
	}
}

func TestSameAreaAndAllowedImportsAreGreen(t *testing.T) {
	cfg := fixtureConfig()
	pkgs := []goPackage{
		pkg("internal/ws", "internal/protocol", "internal/store"),
		pkg("internal/protocol"),
		pkg("internal/store", "internal/pkgspec"),
		pkg("internal/pkgspec"),
	}
	if fs := evaluate(cfg, pkgs); len(fs) != 0 {
		t.Fatalf("同 area 与白名单内的 import 必须放行，实际 %v", fs)
	}
}

func TestExpiredAllowEntriesAreRed(t *testing.T) {
	cfg := fixtureConfig()
	cfg.Modules[1].ImportAllow = &[]string{"internal/store", "internal/lease"}
	pkgs := []goPackage{
		pkg("internal/ws", "internal/store"),
		pkg("internal/store", "internal/pkgspec"),
		pkg("internal/pkgspec"),
		pkg("internal/lease"),
	}
	fs := evaluate(cfg, pkgs)
	if !hasCode(fs, codeAllowUnused) {
		t.Fatalf("白名单里没被用到的条目必须判红，实际 %v", fs)
	}
	if hasCode(fs, codeImportNotAllowed) {
		t.Fatalf("代码仍在用的条目不该被判成越界：%v", fs)
	}
}

func TestUnknownAllowAndSelfEntriesAreRed(t *testing.T) {
	cfg := fixtureConfig()
	cfg.Modules[0].ImportAllow = &[]string{"internal/pkgspec", "internal/gone", "internal/store/storetest"}
	pkgs := []goPackage{
		pkg("internal/store", "internal/pkgspec"),
		pkg("internal/store/storetest"),
		pkg("internal/pkgspec"),
	}
	fs := evaluate(cfg, pkgs)
	if !hasCode(fs, codeAllowUnknown) {
		t.Fatalf("指向不存在包的条目必须判红，实际 %v", fs)
	}
	if !hasCode(fs, codeAllowSelf) {
		t.Fatalf("指向本 area 的条目必须判红，实际 %v", fs)
	}
}

func TestDenyListClassificationIsBidirectional(t *testing.T) {
	cfg := fixtureConfig()
	allow := []string{"internal/pkgspec"}
	cfg.Modules[0] = moduleSpec{
		Area:        "store",
		Paths:       []string{"internal/store/**"},
		ImportAllow: &allow,
		ImportDeny:  []string{"internal/server", "internal/gone"},
	}
	pkgs := []goPackage{
		pkg("internal/store", "internal/pkgspec"),
		pkg("internal/pkgspec"),
		pkg("internal/server"),
		pkg("internal/ws"),
	}
	fs := evaluate(cfg, pkgs)
	if !hasCode(fs, codeUnclassified) {
		t.Fatalf("既不在 allow 也不在 deny 的 internal 包必须判红，实际 %v", codesOf(fs))
	}
	if !hasCode(fs, codeDenyUnknown) {
		t.Fatalf("deny 里指向不存在包的条目必须判红，实际 %v", codesOf(fs))
	}
}

func TestAllowAndDenyOverlapIsRed(t *testing.T) {
	cfg := fixtureConfig()
	cfg.Modules[0].ImportDeny = []string{"internal/pkgspec"}
	pkgs := []goPackage{
		pkg("internal/store", "internal/pkgspec"),
		pkg("internal/pkgspec"),
	}
	if fs := evaluate(cfg, pkgs); !hasCode(fs, codeAllowAndDeny) {
		t.Fatalf("allow/deny 重叠必须判红，实际 %v", codesOf(fs))
	}
}

func TestEmptyAllowListIsDistinctFromMissing(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "modules.json")
	body := `{"defaultArea":"cross","modules":[
		{"area":"api","paths":["api/**"],"importAllow":[]},
		{"area":"cross","paths":["AGENTS.md"]}
	]}`
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatalf("写 fixture 配置: %v", err)
	}
	cfg, err := loadModuleConfig(file)
	if err != nil {
		t.Fatalf("解析 fixture 配置: %v", err)
	}
	if cfg.Modules[0].ImportAllow == nil || len(*cfg.Modules[0].ImportAllow) != 0 {
		t.Fatalf("`importAllow: []` 必须读成「显式空」，实际 %v", cfg.Modules[0].ImportAllow)
	}
	if cfg.Modules[1].ImportAllow != nil {
		t.Fatalf("缺 importAllow 的模块必须读成 nil，实际 %v", *cfg.Modules[1].ImportAllow)
	}
}

func TestDefaultAreaCoversUnmappedPackages(t *testing.T) {
	cfg := fixtureConfig()
	pkgs := []goPackage{
		pkg("internal/ws", "internal/store"),
		pkg("internal/store", "internal/pkgspec"),
		pkg("internal/pkgspec"),
		pkg("scripts/perf/loadgen"),
	}
	fs := evaluate(cfg, pkgs)
	for _, f := range fs {
		if f.Area != "cross" {
			continue
		}
		if f.Code != codeAllowUnused && f.Code != codeImportNotAllowed {
			t.Fatalf("未登记 area 的包必须落到 defaultArea，实际 %v", f)
		}
	}
	if area := cfg.areaOf("scripts/perf/loadgen"); area != "cross" {
		t.Fatalf("未命中任何 paths 的包必须落到 defaultArea，实际 %q", area)
	}
	if area := cfg.areaOf("internal/store/storetest"); area != "store" {
		t.Fatalf("internal/store 子包必须落在 store area，实际 %q", area)
	}
}

func TestModuleImportBoundaries(t *testing.T) {
	root := repoRoot(t)
	cfg := mustConfig(t, root)
	if len(cfg.Modules) < minModules {
		t.Fatalf("只读到 %d 个模块（下限 %d）：模块配置的扫描面坏了", len(cfg.Modules), minModules)
	}
	for _, m := range cfg.Modules {
		if m.ImportAllow == nil {
			t.Fatalf("%s 没有 importAllow：11 个 area 都要显式登记依赖边界（#1164）", m.Area)
		}
	}
	pkgs := mustPackages(t, root)
	if len(pkgs) < minScannedPackages {
		t.Fatalf("go list 只返回 %d 个包（下限 %d）：扫描面坏了", len(pkgs), minScannedPackages)
	}
	for _, f := range evaluate(cfg, pkgs) {
		t.Errorf("%s", f)
	}
}

func TestStoreDependsOnSunkSpecLayer(t *testing.T) {
	root := repoRoot(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("找不到 go: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "list", "-deps", "./internal/store")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps ./internal/store: %v\n%s", err, stderr.String())
	}
	deps := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			deps[line] = true
		}
	}
	if !deps[sunkSpecPackage] {
		t.Fatalf("store 的依赖里没有 %s：安装包的纯逻辑必须住在下沉层，而不是被搬回 store", sunkSpecPackage)
	}
	for dep := range deps {
		if strings.HasPrefix(dep, projectImportPrefix+"internal/playbook") {
			t.Fatalf("store 的传递依赖里有 %s：数据层不能依赖 playbook 领域包（#1164 的下沉判据）", dep)
		}
	}
}

func TestDecisionImplementationsResolve(t *testing.T) {
	root := repoRoot(t)
	if len(DecisionImplementations) == 0 {
		t.Fatal("决策索引为空：internal/decisions 的编译外键必须有内容")
	}
	ids := make([]string, 0, len(DecisionImplementations))
	for id := range DecisionImplementations {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		rel := DecisionImplementations[id]
		info, err := os.Stat(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("%s 的执行者 %s 读不到: %v", id, rel, err)
		}
		if info.IsDir() {
			t.Fatalf("%s 的执行者 %s 是目录，不是文件", id, rel)
		}
	}
}
