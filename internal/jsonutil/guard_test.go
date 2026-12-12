package jsonutil

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/guardtest"
)

var (
	useNumber   = regexp.MustCompile(`\.UseNumber\(\)`)
	anyTarget   = regexp.MustCompile(`\bvar\s+\w+\s+(?:any|interface\{\}|map\[string\]any|\[\]any)`)
	exemptToken = "jsonutil-exempt"
)

func scanLocalAnyDecoders(files []guardtest.Source) []string {
	var bad []string
	for _, f := range files {
		lines := strings.Split(f.Body, "\n")
		for i, line := range lines {
			if !useNumber.MatchString(guardtest.StripComment(line)) || guardtest.ExemptNear(lines, i, exemptToken) {
				continue
			}
			lo, hi := max(i-8, 0), min(i+8, len(lines)-1)
			for j := lo; j <= hi; j++ {
				if !anyTarget.MatchString(guardtest.StripComment(lines[j])) {
					continue
				}
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.Path, i+1, strings.TrimSpace(guardtest.StripComment(line))))
				break
			}
		}
	}
	return bad
}

func TestNoLocalJSONDecoder(t *testing.T) {
	if bad := scanLocalAnyDecoders(guardtest.Scan(t, "internal/jsonutil")); len(bad) > 0 {
		t.Fatalf(`手写的「任意 JSON」解码器（#1166）：数字保留原写法只有 jsonutil.Value 一份，语义比较只有 jsonutil.Same 一份：
  %s
确有理由的局部实现用 `+"`// "+exemptToken+": <理由>`"+` 显式豁免。`, strings.Join(bad, "\n  "))
	}
}

func TestLocalJSONDecoderGuardCriteria(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "UseNumber 解成 any",
			body: "package x\n\nfunc decode(raw []byte) (any, error) {\n\tdec := json.NewDecoder(bytes.NewReader(raw))\n\tdec.UseNumber()\n\tvar v any\n\tif err := dec.Decode(&v); err != nil {\n\t\treturn nil, err\n\t}\n\treturn v, nil\n}\n",
			want: 1,
		},
		{
			name: "UseNumber 解成 interface{}",
			body: "package x\n\nfunc decode(raw []byte) {\n\tdec := json.NewDecoder(bytes.NewReader(raw))\n\tdec.UseNumber()\n\tvar v interface{}\n\t_ = dec.Decode(&v)\n}\n",
			want: 1,
		},
		{
			name: "UseNumber 解成 map[string]any",
			body: "package x\n\nfunc decode(raw []byte) map[string]any {\n\tvar out map[string]any\n\tdec := json.NewDecoder(bytes.NewReader(raw))\n\tdec.UseNumber()\n\t_ = dec.Decode(&out)\n\treturn out\n}\n",
			want: 1,
		},
		{
			name: "UseNumber 解成 []any",
			body: "package x\n\nfunc decode(raw []byte) []any {\n\tvar out []any\n\tdec := json.NewDecoder(bytes.NewReader(raw))\n\tdec.UseNumber()\n\t_ = dec.Decode(&out)\n\treturn out\n}\n",
			want: 1,
		},
		{
			name: "解成具体结构体",
			body: "package x\n\nfunc decode(raw []byte) (wire, error) {\n\tvar out wire\n\tdec := json.NewDecoder(bytes.NewReader(raw))\n\tdec.UseNumber()\n\tif err := dec.Decode(&out); err != nil {\n\t\treturn wire{}, err\n\t}\n\treturn out, nil\n}\n",
			want: 0,
		},
		{
			name: "解成 typed map",
			body: "package x\n\nfunc decode(raw []byte) (map[string]json.RawMessage, error) {\n\tvar fields map[string]json.RawMessage\n\tdec := json.NewDecoder(bytes.NewReader(raw))\n\tdec.UseNumber()\n\treturn fields, dec.Decode(&fields)\n}\n",
			want: 0,
		},
		{
			name: "共享实现自身",
			body: "package x\n\nfunc decode(raw []byte) (any, error) { return jsonutil.Value(raw) }\n",
			want: 0,
		},
		{
			name: "豁免标记",
			body: "package x\n\nfunc decode(raw []byte) {\n\tdec := json.NewDecoder(bytes.NewReader(raw))\n\tdec.UseNumber() // " + exemptToken + ": 只探测嵌套深度\n\tvar v any\n\t_ = dec.Decode(&v)\n}\n",
			want: 0,
		},
	}
	for _, tc := range cases {
		if got := scanLocalAnyDecoders([]guardtest.Source{{Path: tc.name + ".go", Body: tc.body}}); len(got) != tc.want {
			t.Fatalf("%s：命中 %d 条（want %d）：%v", tc.name, len(got), tc.want, got)
		}
	}
}

func TestSameComparesSemanticallyButRespectsNumbers(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{"键序无关", `{"a":1,"b":2}`, `{"b":2,"a":1}`, true},
		{"空白无关", `{"a":[1,2]}`, "{\n  \"a\": [1, 2]\n}", true},
		{"整数与浮点写法不等", `{"a":1}`, `{"a":1.0}`, false},
		{"嵌套差异", `{"a":{"b":true}}`, `{"a":{"b":false}}`, false},
		{"坏 JSON 判不同", `{"a":`, `{"a":1}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Same([]byte(tc.a), []byte(tc.b)); got != tc.want {
				t.Fatalf("Same(%s, %s) = %v，期望 %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestValueKeepsNumbersAsJSONText(t *testing.T) {
	v, err := Value([]byte(`{"n":1,"f":1.0,"big":9007199254740993}`))
	if err != nil {
		t.Fatalf("Value 解码失败：%v", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("Value 应返回对象，得到 %T", v)
	}
	for key, want := range map[string]string{"n": "1", "f": "1.0", "big": "9007199254740993"} {
		if got, ok := obj[key].(json.Number); !ok || got.String() != want {
			t.Fatalf("obj[%q] = %#v，期望 json.Number(%q)", key, obj[key], want)
		}
	}
}
