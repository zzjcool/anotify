package main

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	fixtureSource = "testdata/fixtures/strong/mutfix.go"
	fixtureRoot   = "cmd/mutate/testdata/fixtures/"
)

func TestOperatorRegistry(t *testing.T) {
	want := []string{"boundary", "cond_negate", "return_value", "stmt_delete"}
	if len(operatorNames) != len(want) {
		t.Fatalf("算子 %v，想 %v", operatorNames, want)
	}
	for i := range want {
		if operatorNames[i] != want[i] {
			t.Fatalf("算子 %v，想 %v", operatorNames, want)
		}
	}
}

func TestCandidatesCoverAllOperators(t *testing.T) {
	src, err := parseSource(fixtureSource)
	if err != nil {
		t.Fatalf("解析夹具: %v", err)
	}
	seen := map[string]int{}
	for _, cand := range src.candidates() {
		seen[cand.op]++
	}
	for _, op := range operatorNames {
		if seen[op] == 0 {
			t.Fatalf("算子 %s 在这个夹具上产出 0 个变异（算子失效或夹具退化）：%v", op, seen)
		}
	}
}

func TestMutantSourceDiffersAndParses(t *testing.T) {
	src, err := parseSource(fixtureSource)
	if err != nil {
		t.Fatalf("解析夹具: %v", err)
	}
	cands := src.candidates()
	if len(cands) == 0 {
		t.Fatal("夹具上产出了 0 个变异")
	}
	for _, cand := range cands {
		cand.apply()
		rendered, err := src.render()
		cand.undo()
		if err != nil {
			t.Fatalf("%s 渲染失败: %v", cand.op, err)
		}
		if string(rendered) == string(src.orig) {
			t.Fatalf("%s@%d 渲染后与原文完全相同 —— 这是个恒等变异，永远会被判存活", cand.op, cand.line)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), "mutant.go", rendered, 0); err != nil {
			t.Fatalf("%s@%d 渲染出的是非法 Go: %v", cand.op, cand.line, err)
		}
		again, err := src.render()
		if err != nil {
			t.Fatalf("%s 回滚后渲染失败: %v", cand.op, err)
		}
		if string(again) != string(src.orig) {
			t.Fatalf("%s@%d 回滚不彻底：AST 没复位", cand.op, cand.line)
		}
	}
}

func TestStrongFixtureKillsEveryMutant(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runPackage(root, fixtureRoot+"strong", 0, 1, 120)
	if err != nil {
		t.Fatalf("strong 夹具跑不动: %v", err)
	}
	if rep.Total == 0 {
		t.Fatal("strong 夹具产出 0 个变异")
	}
	if rep.Survived != 0 {
		t.Fatalf("断言齐全的夹具仍有 %d 个存活变异：%+v", rep.Survived, rep.Survivors)
	}
	if rep.Score != 1 {
		t.Fatalf("strong 分数 = %.2f，想 1", rep.Score)
	}
}

func TestWeakFixtureSurvivorsAreKilledByStrongFixture(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	weak, err := runPackage(root, fixtureRoot+"weak", 0, 1, 120)
	if err != nil {
		t.Fatalf("weak 夹具跑不动: %v", err)
	}
	strong, err := runPackage(root, fixtureRoot+"strong", 0, 1, 120)
	if err != nil {
		t.Fatalf("strong 夹具跑不动: %v", err)
	}
	if weak.Survived == 0 {
		t.Fatalf("删掉断言后仍有 0 个存活变异 —— 说明判据看不见缺失的断言：%+v", weak)
	}
	if weak.Score >= strong.Score {
		t.Fatalf("weak 分数 %.2f 不低于 strong %.2f —— 分数区分不了断言强弱", weak.Score, strong.Score)
	}
	if len(strong.Survivors) != 0 {
		t.Fatalf("strong 不该有存活变异：%+v", strong.Survivors)
	}
	for _, s := range weak.Survivors {
		if !strings.Contains(s.File, "mutfix.go") {
			t.Fatalf("存活变异的文件路径不对：%q", s.File)
		}
		if s.Line <= 0 || s.Op == "" {
			t.Fatalf("存活变异缺少可追溯位置：%+v", s)
		}
	}
}

func TestRedBaselineIsAnError(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runPackage(root, fixtureRoot+"broken", 0, 1, 120)
	if err == nil {
		t.Fatalf("基线红的包必须报错，否则每个变异都像是「被杀掉」：%+v", rep)
	}
	if !strings.Contains(err.Error(), "基线") {
		t.Fatalf("错误里要说明基线不绿，实际：%v", err)
	}
}

func TestCheckRatchet(t *testing.T) {
	base := baseline{Packages: map[string]baselinePackage{"internal/x": {MinScore: 0.9, MaxSurvivors: 2}}}
	green := report{Packages: []packageReport{{Package: "internal/x", Score: 1, Survived: 0}}}
	if problems := checkRatchet(green, base); len(problems) != 0 {
		t.Fatalf("达标却判红：%v", problems)
	}
	lower := report{Packages: []packageReport{{Package: "internal/x", Score: 0.89, Survived: 0}}}
	if problems := checkRatchet(lower, base); len(problems) == 0 {
		t.Fatal("分数低于基线没有判红 —— 棘轮失效")
	}
	more := report{Packages: []packageReport{{Package: "internal/x", Score: 1, Survived: 3}}}
	if problems := checkRatchet(more, base); len(problems) == 0 {
		t.Fatal("存活变异超过基线没有判红 —— 棘轮失效")
	}
	unknown := report{Packages: []packageReport{{Package: "internal/y", Score: 1}}}
	if problems := checkRatchet(unknown, base); len(problems) == 0 {
		t.Fatal("基线里没有的包没有判红 —— 新包可以绕过棘轮")
	}
}

func TestParallelJobsProduceSameSurvivors(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	serial, err := runPackage(root, fixtureRoot+"weak", 0, 1, 120)
	if err != nil {
		t.Fatalf("weak 夹具串行跑不动: %v", err)
	}
	parallel, err := runPackage(root, fixtureRoot+"weak", 0, 4, 120)
	if err != nil {
		t.Fatalf("weak 夹具并行跑不动: %v", err)
	}
	if serial.Total != parallel.Total || serial.Killed != parallel.Killed || serial.Survived != parallel.Survived || serial.Invalid != parallel.Invalid {
		t.Fatalf("jobs>1 与 jobs=1 的分项不一致：串行 %+v，并行 %+v", serial, parallel)
	}
	if got, want := strings.Join(survivorKeys(parallel), "\n"), strings.Join(survivorKeys(serial), "\n"); got != want {
		t.Fatalf("jobs>1 的存活清单与 jobs=1 不一致：\n串行\n%s\n并行\n%s", want, got)
	}
}

func TestSampleIsDeterministicAndEquidistant(t *testing.T) {
	many := make([]mutant, 100)
	for i := range many {
		many[i] = mutant{line: i}
	}
	picked := sample(many, 10)
	if len(picked) != 10 {
		t.Fatalf("sample(100, 10) 返回 %d 个，想 10", len(picked))
	}
	for i, m := range picked {
		if m.line != i*10 {
			t.Fatalf("第 %d 个抽到第 %d 行，想 %d（等距抽样，抽到的集合只由 -max 决定）", i, m.line, i*10)
		}
	}
	if again := sample(many, 10); strings.Join(lines(again), ",") != strings.Join(lines(picked), ",") {
		t.Fatalf("同一个 -max 抽出了不同集合：%v vs %v", lines(picked), lines(again))
	}
	if len(sample(many, 0)) != 100 {
		t.Fatalf("-max 0 应该不抽样，实际 %d 个", len(sample(many, 0)))
	}
	if len(sample(many, 250)) != 100 {
		t.Fatalf("-max 大于变异体总数时应该全跑，实际 %d 个", len(sample(many, 250)))
	}
}

func TestBuildConstraintExcludedFilesAreNotMutated(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("mutfix.go", "package mutfix\n\nfunc Plain(n int) int {\n\tif n < 5 {\n\t\treturn 1\n\t}\n\treturn 2\n}\n")
	write("mutfix_tagged.go", "//go:build ignore_never\n\npackage mutfix\n\nfunc Tagged(n int) int {\n\tif n < 3 {\n\t\treturn 1\n\t}\n\treturn 2\n}\n")
	mutants, err := collectMutants(filepath.Dir(dir), filepath.Base(dir))
	if err != nil {
		t.Fatalf("枚举临时包: %v", err)
	}
	if len(mutants) == 0 {
		t.Fatal("临时包上没有产出变异体 —— 判据看不见任何东西")
	}
	for _, m := range mutants {
		if m.file == "mutfix_tagged.go" {
			t.Fatalf("被构建约束排除的文件参与了变异：%s:%d", m.file, m.line)
		}
	}
}

func TestSmallDenominatorIsAnError(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runPackage(root, fixtureRoot+"invalidheavy", 0, 1, 120)
	if err == nil {
		t.Fatalf("有效变异体只有 %d 个时不该给出分数：%+v", rep.Killed+rep.Survived, rep)
	}
	if !strings.Contains(err.Error(), "分母") {
		t.Fatalf("错误要说明分母太小，实际：%v", err)
	}
}

func TestDiffSelectorPicksRegisteredPackagesIncludingTestOnlyChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("没有 git，-diff 选择器测不了：%v", err)
	}
	repo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(rel, body string) {
		target := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Join(repo, ".anotify", "mutation-baseline.json")
	write("internal/lease/lease.go", "package lease\n")
	write("internal/lease/lease_test.go", "package lease\n")
	write("internal/route/route.go", "package route\n")
	write(".anotify/mutation-baseline.json", `{"schemaVersion":1,"measuredAt":"2026-12-11","maxPerPackage":8,"packages":{"internal/lease":{"minScore":0.3,"maxSurvivors":3}}}`)
	runGit("init", "-q")
	runGit("add", "-A")
	runGit("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "base")

	selected := func() []string {
		pkgs, err := resolvePackages(repo, nil, "HEAD", base)
		if err != nil {
			t.Fatalf("resolvePackages: %v", err)
		}
		return pkgs
	}
	if got := selected(); len(got) != 0 {
		t.Fatalf("没有改动却选中了 %v", got)
	}
	write("internal/lease/lease_test.go", "package lease\n\nvar _ = 1\n")
	if got := selected(); len(got) != 1 || got[0] != "internal/lease" {
		t.Fatalf("只改 _test.go 时选中 %v，想 [internal/lease]（弱化断言的 PR 必须跑它所在的登记包）", got)
	}
	runGit("checkout", "--", ".")
	write("internal/route/route.go", "package route\n\nvar _ = 2\n")
	if got := selected(); len(got) != 0 {
		t.Fatalf("未登记包的改动选中了 %v，想空", got)
	}
	runGit("checkout", "--", ".")
	write("internal/lease/lease.go", "package lease\n\nvar _ = 3\n")
	if got := selected(); len(got) != 1 || got[0] != "internal/lease" {
		t.Fatalf("产品文件改动选中 %v，想 [internal/lease]", got)
	}
}

func TestWriteSummaryListsSurvivorsAndScore(t *testing.T) {
	rep := report{
		MaxPerPackage: 8,
		Score:         0.67,
		Packages: []packageReport{{
			Package:    "internal/x",
			Total:      4,
			Killed:     2,
			Survived:   1,
			Invalid:    1,
			Score:      0.67,
			DurationMS: 1500,
			Survivors:  []survivor{{File: "internal/x/x.go", Line: 7, Op: "stmt_delete", Desc: "删除第 7 行的语句"}},
		}},
	}
	var buf bytes.Buffer
	writeSummary(&buf, rep, "mutation-report.json")
	out := buf.String()
	for _, want := range []string{"internal/x", "internal/x/x.go:7", "stmt_delete", "总分 0.67", "mutation-report.json"} {
		if !strings.Contains(out, want) {
			t.Fatalf("摘要里缺 %q：\n%s", want, out)
		}
	}
}

func TestScoreIsRoundedToTwoDecimals(t *testing.T) {
	if got := roundScore(4.0 / 6.0); got != 0.67 {
		t.Fatalf("roundScore(4/6) = %v，想 0.67（报告与基线都写两位小数）", got)
	}
	if got := roundScore(6.0 / 7.0); got != 0.86 {
		t.Fatalf("roundScore(6/7) = %v，想 0.86", got)
	}
	base := baseline{Packages: map[string]baselinePackage{"internal/x": {MinScore: 0.67, MaxSurvivors: 2}}}
	rep := report{Packages: []packageReport{{Package: "internal/x", Score: roundScore(4.0 / 6.0), Survived: 2}}}
	if problems := checkRatchet(rep, base); len(problems) != 0 {
		t.Fatalf("4/6 四舍五入到 0.67 被基线 0.67 判红：%v", problems)
	}
}

func survivorKeys(rep packageReport) []string {
	keys := make([]string, 0, len(rep.Survivors))
	for _, s := range rep.Survivors {
		keys = append(keys, s.File+":"+strconv.Itoa(s.Line)+":"+s.Op)
	}
	sort.Strings(keys)
	return keys
}

func lines(mutants []mutant) []string {
	out := make([]string, 0, len(mutants))
	for _, m := range mutants {
		out = append(out, strconv.Itoa(m.line))
	}
	return out
}
