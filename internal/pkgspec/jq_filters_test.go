package pkgspec

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type jqFilter struct {
	program string
	vars    []string
}

var jqCommandWord = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])jq(?:[^A-Za-z0-9_-]|$)`)

func shellLogicalLines(script string) []string {
	var lines []string
	var cur strings.Builder
	var quote byte
	var last byte
	comment := false
	for i := 0; i < len(script); i++ {
		c := script[i]
		if comment {
			if c == '\n' {
				comment = false
				lines = append(lines, cur.String())
				cur.Reset()
				last = '\n'
			}
			continue
		}
		if quote == '\'' {
			cur.WriteByte(c)
			last = c
			if c == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if c == '\\' && i+1 < len(script) {
				if script[i+1] == '\n' {
					i++
					continue
				}
				if script[i+1] == '\r' && i+2 < len(script) && script[i+2] == '\n' {
					i += 2
					continue
				}
				cur.WriteByte(c)
				cur.WriteByte(script[i+1])
				last = script[i+1]
				i++
				continue
			}
			cur.WriteByte(c)
			last = c
			if c == '"' {
				quote = 0
			}
			continue
		}
		switch c {
		case '\\':
			if i+1 < len(script) && script[i+1] == '\n' {
				i++
				continue
			}
			if i+1 < len(script) && script[i+1] == '\r' && i+2 < len(script) && script[i+2] == '\n' {
				i += 2
				continue
			}
			cur.WriteByte(c)
			last = c
			if i+1 < len(script) {
				i++
				cur.WriteByte(script[i])
				last = script[i]
			}
		case '\'':
			quote = '\''
			cur.WriteByte(c)
			last = c
		case '"':
			quote = '"'
			cur.WriteByte(c)
			last = c
		case '#':
			if last == 0 || strings.ContainsRune(" \t\n;|&(", rune(last)) {
				comment = true
				continue
			}
			cur.WriteByte(c)
			last = c
		case '\n':
			lines = append(lines, cur.String())
			cur.Reset()
			last = '\n'
		default:
			cur.WriteByte(c)
			last = c
		}
	}
	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}
	return lines
}

func readShellWord(s string, i int) (byte, string, int) {
	n := len(s)
	for i < n && strings.ContainsRune(" \t\r\n", rune(s[i])) {
		i++
	}
	if i >= n {
		return 0, "", i
	}
	switch s[i] {
	case '\'':
		j := strings.IndexByte(s[i+1:], '\'')
		if j < 0 {
			return 's', s[i+1:], n
		}
		end := i + 1 + j
		return 's', s[i+1 : end], end + 1
	case '"':
		var b strings.Builder
		j := i + 1
		for j < n {
			if s[j] == '\\' && j+1 < n {
				b.WriteByte(s[j])
				b.WriteByte(s[j+1])
				j += 2
				continue
			}
			if s[j] == '"' {
				return 'd', b.String(), j + 1
			}
			b.WriteByte(s[j])
			j++
		}
		return 'd', b.String(), n
	default:
		j := i
		for j < n && !strings.ContainsRune(" \t\r\n;|&<>()", rune(s[j])) {
			j++
		}
		return 'b', s[i:j], j
	}
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func parseJQInvocation(line string, pos int) (jqFilter, int, bool) {
	var vars []string
	i := pos
	for {
		kind, val, next := readShellWord(line, i)
		if next <= i {
			return jqFilter{}, i, false
		}
		i = next
		if kind == 0 {
			return jqFilter{}, i, false
		}
		if kind == 'b' {
			if val == "" || val == ";" || val == "|" || val == "&" || val == "&&" || val == "||" || val == ")" {
				return jqFilter{}, i, false
			}
			if strings.HasPrefix(val, "-") {
				switch val {
				case "--arg", "--argjson", "--argfile", "--slurpfile", "--rawfile":
					nameKind, name, nameNext := readShellWord(line, i)
					if nameKind == 0 || nameNext <= i || (nameKind == 'b' && name == "") {
						return jqFilter{}, i, false
					}
					vars = append(vars, name)
					_, _, valueNext := readShellWord(line, nameNext)
					if valueNext <= nameNext {
						return jqFilter{}, nameNext, false
					}
					i = valueNext
				case "--indent", "-L", "--from-file":
					_, _, valueNext := readShellWord(line, i)
					if valueNext <= i {
						return jqFilter{}, i, false
					}
					i = valueNext
				}
				continue
			}
			return jqFilter{}, i, false
		}
		if kind == 's' {
			return jqFilter{program: val, vars: dedupeStrings(vars)}, i, true
		}
		return jqFilter{}, i, false
	}
}

func extractJQFilters(script string) []jqFilter {
	var out []jqFilter
	for _, line := range shellLogicalLines(script) {
		for _, loc := range jqCommandWord.FindAllStringIndex(line, -1) {
			at := strings.Index(line[loc[0]:loc[1]], "jq")
			filter, _, ok := parseJQInvocation(line, loc[0]+at+len("jq"))
			if ok {
				out = append(out, filter)
			}
		}
	}
	return out
}

func compileJQFilter(filter jqFilter) error {
	args := []string{"-n"}
	for _, v := range filter.vars {
		args = append(args, "--arg", v, "")
	}
	args = append(args, filter.program)
	out, err := exec.Command("jq", args...).CombinedOutput()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return fmt.Errorf("执行 jq 失败: %w", err)
	}
	if exitErr.ExitCode() == 3 || strings.Contains(string(out), "compile error") {
		return fmt.Errorf("jq 过滤器编译失败（exit=%d）: %s\n%s", exitErr.ExitCode(), filter.program, out)
	}
	return nil
}

func TestExtractJQFiltersHandlesShellShapes(t *testing.T) {
	script := strings.Join([]string{
		"#!/bin/sh",
		"x=$(jq -r --argjson i \"$i\" '.split[$i].key // \"\"' \"$verdict\")",
		"y=$(printf '%s' \"$json\" | jq -r '[.[] | .name] | join(\";\")' 2>/dev/null || true)",
		"jq -n --arg title \"$t\" \\",
		"  --arg branch 'main' \\",
		"  '{a: $title, b: $branch}' > out.json",
		"jq -n \"$@\" > dynamic.json",
		"jq -n --arg x 'y' \"{x: \\\"$not_a_filter\\\"}\" > quoted.json",
		"bad=$(jq -r '[.[] | \"#\\(.n) \\(.t)] | join(\"\\n\")' file)",
		"# comment with ' apostrophe and jq -r 'ignored'",
		"echo done",
	}, "\n")
	filters := extractJQFilters(script)
	if len(filters) != 4 {
		t.Fatalf("提取到 %d 个 jq 过滤器，期望 4: %#v", len(filters), filters)
	}
	want := []jqFilter{
		{program: `.split[$i].key // ""`, vars: []string{"i"}},
		{program: `[.[] | .name] | join(";")`},
		{program: `{a: $title, b: $branch}`, vars: []string{"title", "branch"}},
		{program: `[.[] | "#\(.n) \(.t)] | join("\n")`},
	}
	for i, w := range want {
		if filters[i].program != w.program {
			t.Fatalf("第 %d 个过滤器 = %q，期望 %q", i, filters[i].program, w.program)
		}
		if strings.Join(filters[i].vars, ",") != strings.Join(w.vars, ",") {
			t.Fatalf("第 %d 个过滤器变量 = %v，期望 %v", i, filters[i].vars, w.vars)
		}
	}
}

func TestCompileJQFilterDetectsSyntaxError(t *testing.T) {
	broken := jqFilter{program: `[.[] | "#\(.number) \(.title)\n\(.body)] | join("\n---\n") | .[0:6000]`}
	if err := compileJQFilter(broken); err == nil {
		t.Fatal("缺少结束引号的 jq 过滤器竟然编译通过了")
	}
	valid := jqFilter{program: `[.[] | "#\(.number) \(.title)\n\(.body)"] | join("\n---\n") | .[0:6000]`}
	if err := compileJQFilter(valid); err != nil {
		t.Fatalf("修好的 jq 过滤器被判失败：%v", err)
	}
	validArg := jqFilter{program: `.modules[] | select(.area == $a) | .verify[]?`, vars: []string{"a"}}
	if err := compileJQFilter(validArg); err != nil {
		t.Fatalf("带变量的合法 jq 过滤器被判失败：%v", err)
	}
	missingArg := jqFilter{program: `.modules[] | select(.area == $a) | .verify[]?`}
	if err := compileJQFilter(missingArg); err == nil {
		t.Fatal("引用了未声明变量 $a 的 jq 过滤器竟然编译通过了")
	}
}

func TestExamplePlaybooksJQFiltersCompile(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("没有 jq：%v", err)
	}
	dirs, err := filepath.Glob("../../examples/playbooks/*")
	if err != nil || len(dirs) == 0 {
		t.Fatalf("找不到示例包：%v", err)
	}
	total := 0
	nightly := 0
	for _, dir := range dirs {
		info, statErr := os.Stat(dir)
		if statErr != nil || !info.IsDir() {
			continue
		}
		res := loadExample(t, dir)
		for _, c := range res.Capabilities {
			body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
			filters := extractJQFilters(body)
			if strings.HasSuffix(c.Metadata.Name, "-nightly-fix") {
				nightly += len(filters)
			}
			for _, filter := range filters {
				total++
				if err := compileJQFilter(filter); err != nil {
					t.Fatalf("%s/%s 的 jq 过滤器编译失败: %v", dir, c.Metadata.Name, err)
				}
			}
		}
	}
	if total == 0 {
		t.Fatal("示例包脚本里没有提取到任何 jq 过滤器：这条守卫会空转")
	}
	if nightly == 0 {
		t.Fatal("nightly-fix 能力里没有提取到 jq 过滤器：这条守卫会空转")
	}
}
