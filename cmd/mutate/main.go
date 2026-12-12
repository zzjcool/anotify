// Package main 是 #1172 的变异测试运行器：向登记包注入变异，逐个跑该包的测试，产出「改坏产品是否被判红」的数字。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/build"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zzjcool/anotify/internal/timefmt"
)

const (
	statusKilled   = "killed"
	statusSurvived = "survived"
	statusInvalid  = "invalid"
	statusTimedOut = "timedOut"
)

const (
	sampleFromBaseline = "baseline"
	sampleFromFlag     = "flag"
)

const minScoredMutants = 6

type mutantRef struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Op   string `json:"op"`
	Desc string `json:"desc"`
}

type packageReport struct {
	Package        string      `json:"package"`
	Total          int         `json:"total"`
	SampleLimit    int         `json:"sampleLimit"`
	SampleFrom     string      `json:"sampleFrom"`
	Sampled        int         `json:"sampled"`
	Killed         int         `json:"killed"`
	Survived       int         `json:"survived"`
	Invalid        int         `json:"invalid"`
	TimedOut       int         `json:"timedOut"`
	Score          float64     `json:"score"`
	Survivors      []mutantRef `json:"survivors"`
	InvalidMutants []mutantRef `json:"invalidMutants"`
	DurationMS     int64       `json:"durationMs"`
}

type report struct {
	SchemaVersion int             `json:"schemaVersion"`
	GeneratedAt   string          `json:"generatedAt"`
	DefaultSample int             `json:"defaultSample"`
	Packages      []packageReport `json:"packages"`
	Score         float64         `json:"score"`
}

type baselinePackage struct {
	MinScore     float64 `json:"minScore"`
	MaxSurvivors int     `json:"maxSurvivors"`
	Sample       int     `json:"sample,omitempty"`
}

type baseline struct {
	SchemaVersion int                        `json:"schemaVersion"`
	MeasuredAt    string                     `json:"measuredAt"`
	Packages      map[string]baselinePackage `json:"packages"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "✗ %v\n", err)
		os.Exit(2)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("mutate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pkgList := fs.String("pkgs", "", "空格分隔的包列表（与位置参数等价）")
	maxMutants := fs.Int("max", 0, "每包变异上限（0 = 不限；基线里登记了 sample 的包以基线为准）")
	dryRun := fs.Bool("dry-run", false, "只枚举变异体数量，不跑测试")
	timeoutSeconds := fs.Int("timeout", 300, "单个变异体（及基线）的测试上界秒数")
	jobs := fs.Int("jobs", 1, "并行槽数")
	minScored := fs.Int("min-scored", minScoredMutants, "每包参与计分的最少变异体数（不足即判红：分母太小，分数不可信）")
	out := fs.String("out", "mutation-report.json", "报告输出路径")
	baselinePath := fs.String("baseline", ".anotify/mutation-baseline.json", "棘轮基线；空串跳过")
	diffRef := fs.String("diff", "", "只变异该 git ref 以来改过文件的登记包")
	if err := fs.Parse(args); err != nil {
		return err
	}

	root, err := moduleRoot()
	if err != nil {
		return err
	}
	var base baseline
	hasBaseline := *baselinePath != ""
	if hasBaseline {
		if base, err = loadBaseline(*baselinePath); err != nil {
			return err
		}
	}
	targets := append(fs.Args(), strings.Fields(*pkgList)...)
	pkgs, err := resolvePackages(root, targets, *diffRef, base)
	if err != nil {
		return err
	}
	if len(pkgs) == 0 {
		if *diffRef != "" {
			fmt.Fprintf(stdout, "本次改动没有落在登记包（%s）里，跳过\n", *diffRef)
			return nil
		}
		return errors.New("没有要变异的包（参数为空且 -diff 没有命中登记包）")
	}

	if *dryRun {
		return dryRunPackages(root, pkgs, *maxMutants, base, stdout)
	}
	rep := report{SchemaVersion: 1, GeneratedAt: timefmt.Time(time.Now().UTC()), DefaultSample: *maxMutants}
	totalKilled, totalSurvived := 0, 0
	for _, pkg := range pkgs {
		limit, from := sampleSize(base, pkg, *maxMutants)
		opt := runOptions{sampleLimit: limit, sampleFrom: from, jobs: *jobs, timeout: *timeoutSeconds}
		pr, err := runPackage(root, pkg, opt)
		if err != nil {
			return fmt.Errorf("%s: %w", pkg, err)
		}
		rep.Packages = append(rep.Packages, pr)
		totalKilled += pr.Killed
		totalSurvived += pr.Survived
	}
	if totalKilled+totalSurvived > 0 {
		rep.Score = roundScore(float64(totalKilled) / float64(totalKilled+totalSurvived))
	}

	payload, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, append(payload, '\n'), 0o644); err != nil {
		return err
	}
	writeSummary(stdout, rep, *out)

	var problems []string
	for _, p := range rep.Packages {
		if err := scoredFloorProblem(p, *minScored); err != nil {
			problems = append(problems, err.Error())
		}
	}
	if hasBaseline {
		problems = append(problems, checkRatchet(rep, base)...)
	}
	if len(problems) > 0 {
		return errors.New("变异测试判红：\n  " + strings.Join(problems, "\n  "))
	}
	return nil
}

func dryRunPackages(root string, pkgs []string, maxMutants int, base baseline, w io.Writer) error {
	for _, pkg := range pkgs {
		mutants, err := collectMutants(root, pkg)
		if err != nil {
			return fmt.Errorf("%s: %w", pkg, err)
		}
		limit, _ := sampleSize(base, pkg, maxMutants)
		fmt.Fprintf(w, "%-28s 变异体 %6d（本轮跑 %d，上限 %s）\n", pkg, len(mutants), len(sample(mutants, limit)), sampleLimitLabel(limit))
	}
	return nil
}

func sampleSize(base baseline, pkg string, def int) (int, string) {
	if floor, ok := base.Packages[pkg]; ok && floor.Sample > 0 {
		return floor.Sample, sampleFromBaseline
	}
	return def, sampleFromFlag
}

func sampleLimitLabel(limit int) string {
	if limit <= 0 {
		return "不限"
	}
	return strconv.Itoa(limit)
}

func writeSummary(w io.Writer, rep report, out string) {
	fmt.Fprintf(w, "%-28s %6s %6s %7s %6s %8s %7s %6s  %s\n", "package", "total", "limit", "sampled", "killed", "survived", "invalid", "score", "time")
	fromBaseline := false
	for _, p := range rep.Packages {
		limit := sampleLimitLabel(p.SampleLimit)
		if p.SampleFrom == sampleFromBaseline {
			limit += "*"
			fromBaseline = true
		}
		fmt.Fprintf(w, "%-28s %6d %6s %7d %6d %8d %7d %6.2f  %s\n", p.Package, p.Total, limit, p.Sampled, p.Killed, p.Survived, p.Invalid, p.Score, time.Duration(p.DurationMS)*time.Millisecond)
		for _, s := range p.Survivors {
			fmt.Fprintf(w, "    存活 %s:%d %s（%s）\n", s.File, s.Line, s.Op, s.Desc)
		}
		for _, s := range p.InvalidMutants {
			fmt.Fprintf(w, "    不可编译 %s:%d %s（%s，不计入分母）\n", s.File, s.Line, s.Op, s.Desc)
		}
	}
	if fromBaseline {
		fmt.Fprintf(w, "  * 上限来自基线登记的 sample；其余包用 -max 默认（%s）\n", sampleLimitLabel(rep.DefaultSample))
	}
	fmt.Fprintf(w, "总分 %.2f（报告：%s）\n", rep.Score, out)
}

func loadBaseline(path string) (baseline, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return baseline{}, err
	}
	var base baseline
	if err := json.Unmarshal(raw, &base); err != nil {
		return baseline{}, fmt.Errorf("%s 不是合法基线: %w", path, err)
	}
	if len(base.Packages) == 0 {
		return baseline{}, fmt.Errorf("%s 没有任何包 —— 空基线等于没有棘轮", path)
	}
	return base, nil
}

func checkRatchet(rep report, base baseline) []string {
	var problems []string
	for _, p := range rep.Packages {
		floor, ok := base.Packages[p.Package]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s 不在基线里（新包要先量一次再登记 minScore）", p.Package))
			continue
		}
		if p.Score+1e-9 < floor.MinScore {
			problems = append(problems, fmt.Sprintf("%s 分数 %.2f 低于基线 %.2f", p.Package, p.Score, floor.MinScore))
		}
		if p.Survived > floor.MaxSurvivors {
			problems = append(problems, fmt.Sprintf("%s 存活变异 %d 条超过基线 %d 条", p.Package, p.Survived, floor.MaxSurvivors))
		}
	}
	return problems
}

func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("找不到 go.mod")
		}
		dir = parent
	}
}

func resolvePackages(root string, args []string, diffRef string, base baseline) ([]string, error) {
	var pkgs []string
	for _, arg := range args {
		rel, err := packageDir(root, arg)
		if err != nil {
			return nil, err
		}
		pkgs = append(pkgs, rel)
	}
	if diffRef == "" {
		return dedupe(pkgs), nil
	}
	changed, err := changedDirs(root, diffRef)
	if err != nil {
		return nil, err
	}
	registered := append([]string(nil), pkgs...)
	for name := range base.Packages {
		registered = append(registered, name)
	}
	for _, dir := range changed {
		for _, reg := range registered {
			if dir == reg || strings.HasPrefix(dir, reg+"/") {
				pkgs = append(pkgs, reg)
			}
		}
	}
	return dedupe(pkgs), nil
}

func changedDirs(root, ref string) ([]string, error) {
	cmd := exec.Command("git", "diff", "--name-only", ref)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s: %w", ref, err)
	}
	var dirs []string
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if name == "" || !strings.HasSuffix(name, ".go") {
			continue
		}
		dirs = append(dirs, filepath.Dir(name))
	}
	return dirs, nil
}

func packageDir(root, arg string) (string, error) {
	abs := arg
	if !filepath.IsAbs(abs) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		abs = filepath.Join(wd, arg)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("%s 不在模块内", arg)
	}
	return filepath.ToSlash(rel), nil
}

func dedupe(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, v := range values {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

type mutant struct {
	file  string
	index int
	op    string
	line  int
	desc  string
}

func collectMutants(root, pkg string) ([]mutant, error) {
	dir := filepath.Join(root, pkg)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []mutant
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		matched, err := build.Default.MatchFile(dir, entry.Name())
		if err != nil {
			return nil, err
		}
		if !matched {
			continue
		}
		src, err := parseSource(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		for i, cand := range src.candidates() {
			out = append(out, mutant{file: entry.Name(), index: i, op: cand.op, line: cand.line, desc: cand.desc})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		return out[i].line < out[j].line
	})
	return out, nil
}

type runOptions struct {
	sampleLimit int
	sampleFrom  string
	jobs        int
	timeout     int
}

func runPackage(root, pkg string, opt runOptions) (packageReport, error) {
	start := time.Now()
	rep := packageReport{Package: pkg, SampleLimit: opt.sampleLimit, SampleFrom: opt.sampleFrom, Survivors: []mutantRef{}, InvalidMutants: []mutantRef{}}
	mutants, err := collectMutants(root, pkg)
	if err != nil {
		return rep, err
	}
	rep.Total = len(mutants)
	mutants = sample(mutants, opt.sampleLimit)
	rep.Sampled = len(mutants)
	jobs := opt.jobs
	if jobs < 1 {
		jobs = 1
	}
	if jobs > len(mutants) {
		jobs = max(1, len(mutants))
	}

	work, err := os.MkdirTemp(root, ".mutation-work-")
	if err != nil {
		return rep, err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			slog.Warn("mutate: 清理变异工作目录失败", "event", "mutate.workdir_cleanup_failed", "error", err.Error(), "path", work)
		}
	}()

	slots := make([]string, 0, jobs)
	for i := 0; i < jobs; i++ {
		slot := filepath.Join(work, fmt.Sprintf("slot%d", i))
		if err := copyTree(filepath.Join(root, pkg), slot); err != nil {
			return rep, err
		}
		if i == 0 {
			spec := "./" + filepath.ToSlash(strings.TrimPrefix(slot, root+string(filepath.Separator)))
			if err := runGoTest(root, spec, opt.timeout); err != nil {
				return rep, fmt.Errorf("基线本身不绿，变异分数无意义: %w", err)
			}
		}
		slots = append(slots, slot)
	}

	results := make([]string, len(mutants))
	failures := make([]error, len(mutants))
	queue := make(chan int)
	var wg sync.WaitGroup
	for slot := range slots {
		wg.Add(1)
		go func(slot int) { // goroutine-owner: runPackage(wg.Wait)
			defer wg.Done()
			spec := "./" + filepath.ToSlash(strings.TrimPrefix(slots[slot], root+string(filepath.Separator)))
			for index := range queue {
				m := mutants[index]
				results[index], failures[index] = applyAndTest(root, spec, filepath.Join(root, pkg, m.file), filepath.Join(slots[slot], m.file), m, opt.timeout)
			}
		}(slot)
	}
	for i := range mutants {
		queue <- i
	}
	close(queue)
	wg.Wait()
	if err := errors.Join(failures...); err != nil {
		return rep, err
	}

	for i, m := range mutants {
		ref := mutantRef{File: filepath.ToSlash(filepath.Join(pkg, m.file)), Line: m.line, Op: m.op, Desc: m.desc}
		switch results[i] {
		case statusKilled:
			rep.Killed++
		case statusSurvived:
			rep.Survived++
			rep.Survivors = append(rep.Survivors, ref)
		case statusTimedOut:
			rep.TimedOut++
			rep.Killed++
		default:
			rep.Invalid++
			rep.InvalidMutants = append(rep.InvalidMutants, ref)
		}
	}
	if rep.Killed+rep.Survived > 0 {
		rep.Score = roundScore(float64(rep.Killed) / float64(rep.Killed+rep.Survived))
	}
	rep.DurationMS = time.Since(start).Milliseconds()
	return rep, nil
}

func roundScore(v float64) float64 {
	return math.Round(v*100) / 100
}

func scoredFloorProblem(rep packageReport, minScored int) error {
	if scored := rep.Killed + rep.Survived; scored < minScored {
		return fmt.Errorf("%s 参与计分的变异体只有 %d 个（抽样 %d，不可编译 %d，超时 %d）：分母太小，分数不可信；提高抽样或先修掉不可编译的算子", rep.Package, scored, rep.Sampled, rep.Invalid, rep.TimedOut)
	}
	return nil
}

func sample(mutants []mutant, maxMutants int) []mutant {
	if maxMutants <= 0 || len(mutants) <= maxMutants {
		return mutants
	}
	picked := make([]mutant, 0, maxMutants)
	stride := float64(len(mutants)) / float64(maxMutants)
	for i := 0; i < maxMutants; i++ {
		picked = append(picked, mutants[int(float64(i)*stride)])
	}
	return picked
}

func applyAndTest(root, spec, source, target string, m mutant, timeoutSeconds int) (string, error) {
	src, err := parseSource(source)
	if err != nil {
		return statusInvalid, err
	}
	cands := src.candidates()
	if m.index >= len(cands) || cands[m.index].op != m.op || cands[m.index].line != m.line {
		return statusInvalid, fmt.Errorf("%s:%d 的 %s 与枚举时不一致（枚举后源文件变了？）", m.file, m.line, m.op)
	}
	cand := cands[m.index]
	cand.apply()
	rendered, err := src.render()
	cand.undo()
	if err != nil {
		return statusInvalid, nil
	}
	if err := os.WriteFile(target, rendered, 0o644); err != nil {
		return statusInvalid, err
	}
	defer func() {
		if err := os.WriteFile(target, src.orig, 0o644); err != nil {
			slog.Warn("mutate: 还原源文件失败（槽位里仍是变异体）", "event", "mutate.source_restore_failed", "error", err.Error(), "path", target)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSeconds)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", spec, "-count=1", "-timeout", fmt.Sprintf("%ds", timeoutSeconds))
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return statusTimedOut, nil
	}
	if err == nil {
		return statusSurvived, nil
	}
	if strings.Contains(string(out), "[build failed]") || strings.Contains(string(out), "setup failed") {
		return statusInvalid, nil
	}
	return statusKilled, nil
}

func runGoTest(root, spec string, timeoutSeconds int) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSeconds)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", spec, "-count=1", "-timeout", fmt.Sprintf("%ds", timeoutSeconds))
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("%s 超时", spec)
	}
	if err != nil {
		return fmt.Errorf("%s\n%s", err, lastLines(string(out), 20))
	}
	return nil
}

func copyTree(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		from := filepath.Join(src, entry.Name())
		to := filepath.Join(dst, entry.Name())
		if entry.IsDir() {
			if err := copyTree(from, to); err != nil {
				return err
			}
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		if err := os.WriteFile(to, data, info.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}
