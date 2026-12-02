package playbook

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestIssueFixEmitParamsAreDeclared 钉住「脚本 emit 的字段必须在该能力的 params.properties 里」：
// 漏声明一个，PrepareParams 会当未声明键剪掉，症状只是下游 prompt 少了那段约定。
func TestIssueFixEmitParamsAreDeclared(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix", nil)
	var mods struct {
		Modules []struct{ Area string } `json:"modules"`
	}
	raw, err := os.ReadFile("../../.anotify/modules.json")
	if err != nil {
		t.Fatalf("读模块清单: %v", err)
	}
	if err := json.Unmarshal(raw, &mods); err != nil {
		t.Fatalf("解析模块清单: %v", err)
	}
	var areas []string
	for _, m := range mods.Modules {
		areas = append(areas, m.Area)
	}
	if len(areas) == 0 {
		t.Fatal("模块清单里没有任何 area：这条守卫会空转")
	}
	declared := map[string]map[string]bool{}
	for _, c := range res.Capabilities {
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(c.Spec.Params, &schema); err != nil {
			t.Fatalf("%s 的 params 不是 JSON: %v", c.Metadata.Name, err)
		}
		keys := map[string]bool{}
		for k := range schema.Properties {
			keys[k] = true
		}
		declared[c.Metadata.Name] = keys
	}

	argName := regexp.MustCompile(`--arg ([a-zA-Z_][a-zA-Z0-9_]*) `)
	jsonKey := regexp.MustCompile(`"?([a-zA-Z_][a-zA-Z0-9_]*)"?:`)
	shellParam := regexp.MustCompile(`\$\{[^}]*\}`)
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		lines := strings.Split(body, "\n")
		for i, line := range lines {
			at := strings.Index(line, "anode emit")
			if at < 0 {
				continue
			}
			seg := line[at+len("anode emit"):]
			target := emitTarget(seg)
			if target == "" {
				continue
			}
			payload := seg
			if strings.Contains(seg, "--data-file") {
				payload = jqPayloadBefore(lines, i)
			}
			payload = shellParam.ReplaceAllString(payload, "\"\"")
			expanded := []string{target}
			if strings.Contains(target, "$area") {
				expanded = nil
				for _, a := range areas {
					expanded = append(expanded, strings.ReplaceAll(target, "$area", a))
				}
			}
			for _, tg := range expanded {
				keys, ok := declared[tg]
				if !ok {
					t.Fatalf("%s emit 到 %q，但包里没有这个能力", c.Metadata.Name, tg)
				}
				for _, re := range []*regexp.Regexp{argName, jsonKey} {
					for _, m := range re.FindAllStringSubmatch(payload, -1) {
						if !keys[m[1]] {
							t.Fatalf("%s emit %q 的字段 %q 没在该能力的 params.properties 里声明（会被当未声明的键剪掉）",
								c.Metadata.Name, tg, m[1])
						}
					}
				}
			}
		}
	}
}

// jq 命令可能用反斜杠续行，所以载荷不止 emit 行本身。
func jqPayloadBefore(lines []string, emit int) string {
	for i := emit - 1; i >= 0 && emit-i <= 8; i-- {
		if strings.Contains(lines[i], "jq -n") {
			return strings.Join(lines[i:emit+1], " ")
		}
	}
	return lines[emit]
}

func emitTarget(seg string) string {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return ""
	}
	quote := seg[0]
	if quote != '\'' && quote != '"' {
		return ""
	}
	// emit_event 包装函数的第一个参数是变量（$_target），它的字段由调用点各自声明。
	if strings.HasPrefix(seg[1:], "$") {
		return ""
	}
	rest := seg[1:]
	end := strings.IndexByte(rest, quote)
	if end < 0 {
		return ""
	}
	return rest[:end]
}
