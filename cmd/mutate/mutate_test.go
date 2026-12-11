package main

import (
	"go/parser"
	"go/token"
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
