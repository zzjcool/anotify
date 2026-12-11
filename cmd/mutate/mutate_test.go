package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
	rep, err := runPackage(root, fixtureRoot+"strong", runOptions{timeout: 120})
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
	weak, err := runPackage(root, fixtureRoot+"weak", runOptions{timeout: 120})
	if err != nil {
		t.Fatalf("weak 夹具跑不动: %v", err)
	}
	strong, err := runPackage(root, fixtureRoot+"strong", runOptions{timeout: 120})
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

func TestConcurrentSlotsMatchSerialRun(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	serial, err := runPackage(root, fixtureRoot+"weak", runOptions{timeout: 120, jobs: 1})
	if err != nil {
		t.Fatalf("jobs=1 跑不动: %v", err)
	}
	if len(serial.Survivors) == 0 {
		t.Fatal("弱夹具在 jobs=1 下 0 存活 —— 这条用例看不出并发差异")
	}
	for round := 0; round < 2; round++ {
		parallel, err := runPackage(root, fixtureRoot+"weak", runOptions{timeout: 120, jobs: 4})
		if err != nil {
			t.Fatalf("jobs=4 跑不动: %v", err)
		}
		if serial.Sampled != parallel.Sampled || serial.Killed != parallel.Killed || serial.Survived != parallel.Survived || serial.Invalid != parallel.Invalid {
			t.Fatalf("jobs=4 与 jobs=1 的统计不同：serial %+v / parallel %+v", serial, parallel)
		}
		if got, want := survivorSet(parallel), survivorSet(serial); got != want {
			t.Fatalf("jobs=4 的存活清单 %q 与 jobs=1 的 %q 不同", got, want)
		}
	}
}

func survivorSet(rep packageReport) string {
	refs := append([]mutantRef(nil), rep.Survivors...)
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].File != refs[j].File {
			return refs[i].File < refs[j].File
		}
		return refs[i].Line < refs[j].Line
	})
	parts := make([]string, 0, len(refs))
	for _, r := range refs {
		parts = append(parts, fmt.Sprintf("%s:%d:%s", r.File, r.Line, r.Op))
	}
	return strings.Join(parts, ",")
}

func TestSampleIsDeterministicStride(t *testing.T) {
	all := make([]mutant, 10)
	for i := range all {
		all[i] = mutant{file: "a.go", index: i, line: i + 1, op: "cond_negate"}
	}
	picked := sample(all, 3)
	if len(picked) != 3 {
		t.Fatalf("sample(10, 3) 取了 %d 个", len(picked))
	}
	if picked[0].index != 0 || picked[1].index != 3 || picked[2].index != 6 {
		t.Fatalf("等距抽样不对：%d/%d/%d，想 0/3/6", picked[0].index, picked[1].index, picked[2].index)
	}
	if keys := mutantKeys(picked); keys != mutantKeys(sample(all, 3)) {
		t.Fatalf("同一个 -max 抽出了不同的集合 %q —— 分数不可复现", keys)
	}
	for _, limit := range []int{0, 10, 99} {
		if got := len(sample(all, limit)); got != len(all) {
			t.Fatalf("sample(10, %d) 取了 %d 个，想 %d", limit, got, len(all))
		}
	}
}

func mutantKeys(picked []mutant) string {
	keys := make([]string, 0, len(picked))
	for _, p := range picked {
		keys = append(keys, fmt.Sprintf("%s:%d", p.file, p.index))
	}
	return strings.Join(keys, ",")
}

func TestCollectMutantsSkipsBuildExcludedFiles(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	all, err := collectMutants(root, fixtureRoot+"constraints")
	if err != nil {
		t.Fatalf("枚举夹具: %v", err)
	}
	if len(all) == 0 {
		t.Fatal("夹具上产出了 0 个变异")
	}
	for _, m := range all {
		if m.file != "probe.go" {
			t.Fatalf("%s 在当前平台不被编译（文件名后缀或 //go:build 排除），变异只会记成存活", m.file)
		}
	}
	plan9Fixture, err := parseSource(filepath.Join(root, fixtureRoot, "constraints", "probe_plan9.go"))
	if err != nil {
		t.Fatalf("解析 probe_plan9.go: %v", err)
	}
	if len(plan9Fixture.candidates()) == 0 {
		t.Fatal("probe_plan9.go 没有变异体 —— 这条用例证明不了 _plan9 后缀被过滤")
	}

	tagged := t.TempDir()
	bodies := map[string]string{
		"plain.go":        "package probe\n\nfunc plain(n int) int {\n\tif n < 3 {\n\t\treturn 1\n\t}\n\treturn 2\n}\n",
		"helper_plan9.go": "package probe\n\nfunc helper(n int) int {\n\tif n < 3 {\n\t\treturn 1\n\t}\n\treturn 2\n}\n",
		"tagged.go":       "//go:build mutfix_never_enabled\n\npackage probe\n\nfunc tagged(n int) int {\n\tif n <= 4 {\n\t\treturn 1\n\t}\n\treturn 2\n}\n",
	}
	for name, body := range bodies {
		if err := os.WriteFile(filepath.Join(tagged, name), []byte(body), 0o644); err != nil {
			t.Fatalf("写 %s: %v", name, err)
		}
	}
	picked, err := collectMutants(tagged, ".")
	if err != nil {
		t.Fatalf("枚举临时夹具: %v", err)
	}
	if len(picked) == 0 {
		t.Fatal("临时夹具上产出了 0 个变异")
	}
	for _, m := range picked {
		if m.file != "plain.go" {
			t.Fatalf("%s 在当前平台不被编译（文件名后缀或 //go:build 排除），变异只会记成存活", m.file)
		}
	}
	for _, name := range []string{"helper_plan9.go", "tagged.go"} {
		src, err := parseSource(filepath.Join(tagged, name))
		if err != nil {
			t.Fatalf("解析 %s: %v", name, err)
		}
		if len(src.candidates()) == 0 {
			t.Fatalf("%s 没有变异体 —— 这条用例证明不了它的排除来自编译条件", name)
		}
	}
}

func TestChangedDirsSelectsTestOnlyEdits(t *testing.T) {
	dir := t.TempDir()
	gitIn := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"HOME="+dir,
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, body string) {
		t.Helper()
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/lease/lease.go", "package lease\n")
	write("internal/lease/lease_test.go", "package lease\n")
	write("internal/route/route.go", "package route\n")
	gitIn("-c", "commit.gpgsign=false", "init", "-q")
	gitIn("-c", "commit.gpgsign=false", "add", "-A")
	gitIn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "seed")

	write("internal/lease/lease_test.go", "package lease\n\nfunc TestWeakened() {}\n")
	write("README.md", "docs only\n")

	base := baseline{Packages: map[string]baselinePackage{"internal/lease": {MinScore: 0.5}}}
	pkgs, err := resolvePackages(dir, nil, "HEAD", base)
	if err != nil {
		t.Fatalf("resolvePackages: %v", err)
	}
	if len(pkgs) != 1 || pkgs[0] != "internal/lease" {
		t.Fatalf("只改 _test.go 也要选中它所在的登记包（-diff 必须跑到这条路径），实际 %v", pkgs)
	}
	dirs, err := changedDirs(dir, "HEAD")
	if err != nil {
		t.Fatalf("changedDirs: %v", err)
	}
	if len(dirs) != 1 || dirs[0] != "internal/lease" {
		t.Fatalf("changedDirs = %v，想只有 internal/lease", dirs)
	}
}

func TestReportFieldsAndSummary(t *testing.T) {
	rep := report{
		SchemaVersion: 1,
		GeneratedAt:   "2026-12-11T00:00:00Z",
		DefaultSample: 8,
		Score:         0.75,
		Packages: []packageReport{{
			Package:        "internal/x",
			Total:          9,
			SampleLimit:    32,
			SampleFrom:     sampleFromBaseline,
			Sampled:        8,
			Killed:         3,
			Survived:       1,
			Invalid:        4,
			Score:          0.75,
			Survivors:      []mutantRef{{File: "internal/x/x.go", Line: 7, Op: "cond_negate", Desc: "< → >="}},
			InvalidMutants: []mutantRef{{File: "internal/x/x.go", Line: 9, Op: "stmt_delete"}},
		}},
	}
	payload, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("序列化报告: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		t.Fatalf("报告不是合法 JSON: %v", err)
	}
	for _, key := range []string{"schemaVersion", "generatedAt", "defaultSample", "packages", "score"} {
		if _, ok := top[key]; !ok {
			t.Fatalf("报告缺少字段 %q：%s", key, payload)
		}
	}
	var pkgs []map[string]json.RawMessage
	if err := json.Unmarshal(top["packages"], &pkgs); err != nil || len(pkgs) != 1 {
		t.Fatalf("packages 不是数组: %v", err)
	}
	for _, key := range []string{"package", "total", "sampleLimit", "sampleFrom", "sampled", "killed", "survived", "invalid", "timedOut", "score", "survivors", "invalidMutants", "durationMs"} {
		if _, ok := pkgs[0][key]; !ok {
			t.Fatalf("包报告缺少字段 %q：%s", key, payload)
		}
	}

	var buf bytes.Buffer
	writeSummary(&buf, rep, "mutation-report.json")
	for _, want := range []string{"internal/x", "x.go:7", "不可编译", "0.75", "mutation-report.json", "32*", "基线登记的 sample", "-max 默认（8）"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("摘要缺少 %q：\n%s", want, buf.String())
		}
	}
}

func TestScoredFloorRejectsTinyDenominator(t *testing.T) {
	tiny := packageReport{Package: "internal/lease", Sampled: 8, Killed: 0, Survived: 2, Invalid: 6}
	if err := scoredFloorProblem(tiny, minScoredMutants); err == nil {
		t.Fatal("分母只有 2 却没有判红 —— 一次抖动就能翻转分数的包必须先补抽样")
	}
	enough := packageReport{Package: "internal/lease", Sampled: 8, Killed: 5, Survived: 3, Invalid: 0}
	if err := scoredFloorProblem(enough, minScoredMutants); err != nil {
		t.Fatalf("分母够大却判红：%v", err)
	}
}

func TestRedBaselineIsAnError(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runPackage(root, fixtureRoot+"broken", runOptions{timeout: 120})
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

func TestScoreIsRoundedToTwoDecimals(t *testing.T) {
	if got := roundScore(12.0 / 32.0); got != 0.38 {
		t.Fatalf("roundScore(12/32) = %v，想 0.38（报告与基线都只写两位小数）", got)
	}
	base := baseline{Packages: map[string]baselinePackage{"internal/lease": {MinScore: 0.38, MaxSurvivors: 17}}}
	rep := report{Packages: []packageReport{{Package: "internal/lease", Score: roundScore(12.0 / 32.0), Survived: 17}}}
	if problems := checkRatchet(rep, base); len(problems) != 0 {
		t.Fatalf("12/32 四舍五入到 0.38 被基线 0.38 判红：%v", problems)
	}
}

func TestPackageSampleOverridesDefault(t *testing.T) {
	base := baseline{Packages: map[string]baselinePackage{"internal/lease": {Sample: 32}}}
	if got, from := sampleSize(base, "internal/lease", 8); got != 32 || from != sampleFromBaseline {
		t.Fatalf("登记包自己的抽样规模 %d（来源 %q）没生效，想 32（来源 %q）", got, from, sampleFromBaseline)
	}
	if got, from := sampleSize(base, "internal/route", 8); got != 8 || from != sampleFromFlag {
		t.Fatalf("没登记的包要用默认抽样规模，实际 %d（来源 %q）", got, from)
	}
	if got, from := sampleSize(baseline{}, "internal/route", 8); got != 8 || from != sampleFromFlag {
		t.Fatalf("没有基线时要用默认抽样规模，实际 %d（来源 %q）", got, from)
	}
}
