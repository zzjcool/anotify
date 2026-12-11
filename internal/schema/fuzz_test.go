package schema

import (
	"encoding/json"
	"reflect"
	"testing"
)

func FuzzParseParams(f *testing.F) {
	for _, seed := range []string{
		`{}`,
		`null`,
		`{"type":"object","properties":{"repo":{"type":"string","minLength":1}},"required":["repo"]}`,
		`{"type":"object","properties":{"n":{"type":"integer","minimum":1,"maximum":9},"p":{"type":"string","pattern":"^[a-z]+$"}},"additionalProperties":false}`,
		`{"type":"object","properties":{"nested":{"type":"object","properties":{"cpu":{"type":"integer","default":1}}}}}`,
		`{"type":"array"}`,
		`{"type":"object","properties":{"x":{"type":"string","format":"uuid"}}}`,
		`{"type":"object","properties":{"x":{"type":"string","enum":[1,"a"],"default":true}}}`,
		`{"type":"object","properties":[]}`,
		`{"type":"object","required":"repo"}`,
		`[]`,
		`{"type":"object","properties":{"x":{"minimum":10,"maximum":1}}}`,
		`{"type":"object","properties":{"x":{"pattern":"("}}}`,
		`{"type":"object","properties":{"x":1e400}}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		params, problems := ParseParams(json.RawMessage(raw))
		again, againProblems := ParseParams(json.RawMessage(raw))
		if (params == nil) != (again == nil) {
			t.Fatalf("同一输入的可用性结论不稳定: %q", raw)
		}
		if !reflect.DeepEqual(problems, againProblems) {
			t.Fatalf("同一输入的问题列表不稳定: %q -> %+v / %+v", raw, problems, againProblems)
		}
		seen := map[string]bool{}
		for _, problem := range problems {
			if problem.Keyword == "" {
				t.Fatalf("问题缺关键字（分流会失去判据）: %+v (%q)", problem, raw)
			}
			if problem.Msg == "" {
				t.Fatalf("问题缺人话原因: %+v (%q)", problem, raw)
			}
			if seen[problem.Path] {
				t.Fatalf("同一路径出现两条未去重的问题: %+v (%q)", problem, raw)
			}
			seen[problem.Path] = true
		}
		if len(problems) == 0 {
			if params == nil {
				t.Fatalf("没有问题却返回 nil Params: %q", raw)
			}
			return
		}
		if params != nil {
			t.Fatalf("有问题却返回了 Params（问题非空 ⇔ 运行期不可用）: %q", raw)
		}
	})
}
