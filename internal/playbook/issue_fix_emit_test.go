package playbook

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// TestIssueFixEmitParamsAreDeclared 钉住「脚本 emit 的字段必须在该能力的 params.properties 里」。
//
// triage 现在会把 area/areas/touchesShared 传给下游、review 会把 findings 传给 fix；
// 漏声明一个，route 的 PrepareParams 在建任务时会把它当未声明键剪掉，
// 症状只是下游 prompt 里少了那段约定（不报错），很难在 e2e 前发现。
func TestIssueFixEmitParamsAreDeclared(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix", nil)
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

	// 只认两种写法：`--arg <name>`（jq 命名参数）与 `"<key>":`（手拼 JSON 的键）。
	argName := regexp.MustCompile(`--arg ([a-zA-Z_][a-zA-Z0-9_]*) `)
	jsonKey := regexp.MustCompile(`"?([a-zA-Z_][a-zA-Z0-9_]*)"?:`)
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		for _, raw := range strings.Split(body, "anode emit")[1:] {
			// 段只到这一条 emit 的语句结束（下一个换行）为止：后面的 --arg/JSON 属于别的 emit。
			line, _, _ := strings.Cut(raw, "\n")
			target := emitTarget(line)
			if target == "" {
				continue
			}
			seg := line
			keys, ok := declared[target]
			if !ok {
				t.Fatalf("%s emit 到 %q，但包里没有这个能力", c.Metadata.Name, target)
			}
			for _, re := range []*regexp.Regexp{argName, jsonKey} {
				for _, m := range re.FindAllStringSubmatch(seg, -1) {
					if !keys[m[1]] {
						t.Fatalf("%s emit %q 的字段 %q 没在该能力的 params.properties 里声明（会被当未声明的键剪掉）",
							c.Metadata.Name, target, m[1])
					}
				}
			}
		}
	}
}

// emitTarget 从 `anode emit` 之后的那段里取目标能力名（单引号或双引号都认）。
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
