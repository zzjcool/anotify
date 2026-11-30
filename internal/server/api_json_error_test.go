package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var jsonLeakMarkers = []string{ // 400 响应体里出现任何一个都算泄漏 Go 内部细节
	"json:", "unexpected EOF", "invalid character", "cannot unmarshal",
	"artifact.", "sourcespec.", "[]string", "must be ",
}

func causeFieldOf(t *testing.T, doc map[string]any) string {
	t.Helper()
	field, _ := firstCause(t, doc)["field"].(string)
	return field
}

func assertNoJSONLeak(t *testing.T, body string) {
	t.Helper()
	for _, marker := range jsonLeakMarkers {
		if strings.Contains(body, marker) {
			t.Fatalf("400 响应泄漏 Go 内部细节 %q：%s", marker, body)
		}
	}
}

func jsonFieldInBody(t *testing.T, body, field string) bool { // field 必须是请求体里真实存在的路（空 = 根）
	t.Helper()
	if field == "" {
		return true
	}
	var root any
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		return false
	}
	cur := root
	for _, seg := range strings.Split(field, ".") {
		name, rest := seg, ""
		if i := strings.IndexByte(seg, '['); i >= 0 {
			name, rest = seg[:i], seg[i:]
		}
		if name != "" {
			obj, ok := cur.(map[string]any)
			if !ok {
				return false
			}
			if cur, ok = obj[name]; !ok {
				return false
			}
		}
		for strings.HasPrefix(rest, "[") {
			end := strings.IndexByte(rest, ']')
			if end < 0 {
				return false
			}
			idx, err := strconv.Atoi(rest[1:end])
			arr, ok := cur.([]any)
			if err != nil || !ok || idx < 0 || idx >= len(arr) {
				return false
			}
			cur = arr[idx]
			rest = rest[end+1:]
		}
		if rest != "" {
			return false
		}
	}
	return true
}

func TestCapabilityWriteJSONDecodeErrors(t *testing.T) {
	env := newCapTestEnv(t)
	base := env.capPath(env.slugA, "", "")
	run := `"run":{"entrypoint":"run.sh","files":{"run.sh":"#!/bin/sh\n"}}`
	cases := []struct {
		name     string
		body     string
		reason   string
		field    string
		contains string
	}{
		{"截断", `{"metadata":{"name":"c4-a1"},"spec":{`, "invalid_json", "", "不是合法 JSON"},
		{"少逗号", `{"metadata":{"name":"c4-a2"} "spec":{}}`, "invalid_json", "", "不是合法 JSON"},
		{"顶层部分", `{"metadata":{"name":"c4-a3"},`, "invalid_json", "", "不是合法 JSON"},
		{"metadata 未知字段",
			`{"metadata":{"name":"c4-b0","shell":"bash"},"spec":{` + run + `}}`,
			"unknown_field", "metadata.shell", "未知字段「shell」"},
		{"嵌套未知字段",
			`{"metadata":{"name":"c4-b1"},"spec":{"run":{"shell":"bash","entrypoint":"run.sh","files":{"run.sh":"#!/bin/sh\n"}}}}`,
			"unknown_field", "spec.run.shell", "允许：entrypoint, env, files, workDir"},
		{"类型错",
			`{"metadata":{"name":"c4-c1"},"spec":{"lifecycle":{"timeoutSec":"10"},` + run + `}}`,
			"value_invalid", "spec.lifecycle.timeoutSec", "必须是整数，实际是字符串"},
		{"spec 形状错", `{"metadata":{"name":"c4-c2"},"spec":[]}`, "value_invalid", "spec", "必须是对象，实际是数组"},
		{"数组字段形状错",
			`{"metadata":{"name":"c4-c3"},"spec":{"next":"apply-fix",` + run + `}}`,
			"value_invalid", "spec.next", "必须是数组，实际是字符串"},
		{"env 值不是字符串",
			`{"metadata":{"name":"c4-c4"},"spec":{"run":{"entrypoint":"run.sh",` +
				`"files":{"run.sh":"#!/bin/sh\n"},"env":{"JOBS":4}}}}`,
			"env_invalid", "spec.run.env.JOBS", "env 值必须是字面量字符串或"},
		{"env 引用缺 fieldPath",
			`{"metadata":{"name":"c4-c5"},"spec":{"run":{"entrypoint":"run.sh",` +
				`"files":{"run.sh":"#!/bin/sh\n"},"env":{"JOBS":{"valueFrom":{"fieldRef":{}}}}}}}`,
			"env_invalid", "spec.run.env.JOBS", "必须给出 fieldRef.fieldPath"},
		{"requires 未知子键",
			`{"metadata":{"name":"c4-c6"},"spec":{"requires":{"command":["jq"]},` + run + `}}`,
			"requires_invalid", "spec.requires.command", "不认识的子键"},
		{"concurrency 类型错",
			`{"metadata":{"name":"c4-c7"},"spec":{"concurrency":{"maxPerNode":"2"},` + run + `}}`,
			"concurrency_invalid", "spec.concurrency.maxPerNode", "必须是整数"},
		{"onFailure 未知子键",
			`{"metadata":{"name":"c4-c8"},"spec":{"lifecycle":{"onFailure":{"to":"a","zzz":1}},` + run + `}}`,
			"BadRequest", "spec.lifecycle.onFailure.zzz", "不认识的子键"},
		{"多错误·requires 在前", // 多错误并存时 field 必须与 reason 同处，且是请求里真实存在的路径（review r2）
			`{"metadata":{"name":"c4-m1"},"spec":{"requires":{"commands":1},"concurrency":{"maxPerNode":"2"},` + run + `}}`,
			"requires_invalid", "spec.requires.commands", "requires.commands 必须是字符串数组"},
		{"多错误·env 在前",
			`{"metadata":{"name":"c4-m2"},"spec":{"run":{"env":{"JOBS":4},"entrypoint":"run.sh","files":{"run.sh":"#!/bin/sh\n"}},"concurrency":{"maxPerNode":"2"}}}`,
			"env_invalid", "spec.run.env.JOBS", "env 值必须是字面量字符串或"},
		{"多错误·同一 env 按文档顺序",
			`{"metadata":{"name":"c4-m3"},"spec":{"run":{"env":{"LEVEL":4,"JOBS":5},"entrypoint":"run.sh","files":{"run.sh":"#!/bin/sh\n"}}}}`,
			"env_invalid", "spec.run.env.LEVEL", "env 值必须是字面量字符串或"},
		{"多错误·onFailure 在前",
			`{"metadata":{"name":"c4-m4"},"spec":{"lifecycle":{"onFailure":{"to":"a","zzz":1}},"concurrency":{"maxPerNode":"2"},` + run + `}}`,
			"BadRequest", "spec.lifecycle.onFailure.zzz", "不认识的子键"},
		{"未知字段·同名字段按文档顺序",
			`{"metadata":{"name":"c4-m5"},"spec":{"run":{"shell":"bash","entrypoint":"run.sh","files":{"run.sh":"#!/bin/sh\n"}},"lifecycle":{"shell":1}}}`,
			"unknown_field", "spec.run.shell", "未知字段「shell」"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := env.do(t, http.MethodPost, base, c.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("期望 400，得到 %d：%s", rec.Code, rec.Body.String())
			}
			doc := decodeCapJSON(t, rec)
			if got := capString(t, doc, "reason"); got != c.reason {
				t.Fatalf("reason = %q，want %q（%s）", got, c.reason, rec.Body.String())
			}
			msg, _ := doc["message"].(string)
			if !strings.Contains(msg, c.contains) {
				t.Fatalf("message 应含 %q，实际 %q（%s）", c.contains, msg, rec.Body.String())
			}
			assertNoJSONLeak(t, rec.Body.String())
			if got := causeFieldOf(t, doc); got != c.field {
				t.Fatalf("details.causes[0].field = %q，want %q（%s）", got, c.field, rec.Body.String())
			}
			if !jsonFieldInBody(t, c.body, c.field) {
				t.Fatalf("details.causes[0].field = %q 在请求体里不存在（凭空拼路径）", c.field)
			}
		})
	}
}

func TestSourceWriteJSONDecodeErrors(t *testing.T) {
	env := newSourceResEnv(t)
	base := env.sourcesPath()
	cases := []struct {
		name     string
		body     string
		reason   string
		field    string
		contains string
	}{
		{"截断", `{"metadata":{"name":"c4-d1"},`, "invalid_json", "", "不是合法 JSON"},
		{"数组元素未知字段",
			`{"metadata":{"name":"c4-e1"},"spec":{"kind":"webhook","targets":[{"parms":{}}]}}`,
			"unknown_field", "spec.targets[0].parms", "未知字段「parms」"},
		{"数组字段形状错",
			`{"metadata":{"name":"c4-e2"},"spec":{"kind":"webhook","targets":{"a":1}}}`,
			"value_invalid", "spec.targets", "必须是数组，实际是对象"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := env.request(http.MethodPost, base, c.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("期望 400，得到 %d：%s", rec.Code, rec.Body.String())
			}
			doc := env.doc(rec)
			if got := sourceResString(t, doc["reason"]); got != c.reason {
				t.Fatalf("reason = %q，want %q（%s）", got, c.reason, rec.Body.String())
			}
			msg, _ := doc["message"].(string)
			if !strings.Contains(msg, c.contains) {
				t.Fatalf("message 应含 %q，实际 %q（%s）", c.contains, msg, rec.Body.String())
			}
			assertNoJSONLeak(t, rec.Body.String())
			if got := causeFieldOf(t, doc); got != c.field {
				t.Fatalf("details.causes[0].field = %q，want %q（%s）", got, c.field, rec.Body.String())
			}
			if !jsonFieldInBody(t, c.body, c.field) {
				t.Fatalf("details.causes[0].field = %q 在请求体里不存在（凭空拼路径）", c.field)
			}
		})
	}
}

func TestCapabilityEntrypointReasonSplit(t *testing.T) {
	env := newCapTestEnv(t)
	base := env.capPath(env.slugA, "", "")
	cases := []struct {
		name   string
		run    string
		reason string
	}{
		{"缺失", `{"files":{"run.sh":"#!/bin/sh\n"}}`, "entrypoint_missing"},
		{"不在 files 里", `{"entrypoint":"main.sh","files":{"run.sh":"#!/bin/sh\n"}}`, "entrypoint_not_in_files"},
		{"没有 shebang", `{"entrypoint":"run.sh","files":{"run.sh":"echo hi\n"}}`, "entrypoint_no_shebang"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := `{"metadata":{"name":"ep-` + c.reason + `"},"spec":{"run":` + c.run + `}}`
			rec := env.do(t, http.MethodPost, base, body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("期望 400，得到 %d：%s", rec.Code, rec.Body.String())
			}
			doc := decodeCapJSON(t, rec)
			if got := capString(t, doc, "reason"); got != c.reason {
				t.Fatalf("reason = %q，want %q（%s）", got, c.reason, rec.Body.String())
			}
			if got := causeFieldOf(t, doc); got != "spec.run.entrypoint" {
				t.Fatalf("details.causes[0].field = %q，want spec.run.entrypoint", got)
			}
		})
	}
}

func TestCapabilityDecodeErrorParityJSONvsYAML(t *testing.T) {
	env := newCapTestEnv(t)
	cases := []struct{ name, jsonSpec, yamlSpec string }{
		{"未知字段",
			`{"run":{"shell":"bash","entrypoint":"run.sh","files":{"run.sh":"#!/bin/sh\n"}}}`,
			"run:\n    shell: bash\n    entrypoint: run.sh\n    files:\n      run.sh: \"#!/bin/sh\\n\"\n"},
		{"自定义解码",
			`{"run":{"entrypoint":"run.sh","files":{"run.sh":"#!/bin/sh\n"},"env":{"JOBS":4}}}`,
			"run:\n    entrypoint: run.sh\n    files:\n      run.sh: \"#!/bin/sh\\n\"\n    env:\n      JOBS: 4\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			jsonBody := `{"metadata":{"name":"parity-json"},"spec":` + c.jsonSpec + `}`
			yamlText := "apiVersion: anotify/v1\n" +
				"kind: Capability\n" +
				"metadata:\n" +
				"  name: parity-yaml\n" +
				"spec:\n  " + c.yamlSpec

			jsonDoc := decodeCapJSON(t, env.do(t, http.MethodPost, env.capPath(env.slugA, "", ""), jsonBody))
			yamlDoc := decodeCapJSON(t, env.do(t, http.MethodPost, env.capPath(env.slugA, "", "yaml"), yamlBody(yamlText)))
			if a, b := capString(t, jsonDoc, "reason"), capString(t, yamlDoc, "reason"); a != b {
				t.Fatalf("JSON 入口 reason = %q，YAML 入口 = %q", a, b)
			}
			if a, b := firstCause(t, jsonDoc), firstCause(t, yamlDoc); a["field"] != b["field"] {
				t.Fatalf("JSON causes[0].field = %v，YAML = %v", a["field"], b["field"])
			}
		})
	}
}

type boomJSON struct{} // 没带分类的自定义解码错误也不能谎报 invalid_json，更不能回传原文

func (boomJSON) UnmarshalJSON([]byte) error { return errors.New(`boom: json: cannot unmarshal number`) }

func TestStrictJSONErrorUncodedUnmarshaler(t *testing.T) {
	dst := struct {
		X boomJSON `json:"x"`
	}{}
	raw := []byte(`{"x":1}`)
	if err := json.Unmarshal(raw, &dst); err == nil {
		t.Fatal("boomJSON 应该解码失败")
	}
	var ae *apiError
	if !errors.As(strictJSONError(json.Unmarshal(raw, &dst), raw, &dst, ""), &ae) {
		t.Fatal("应是 *apiError")
	}
	if ae.Reason != reasonValueInvalid {
		t.Fatalf("reason = %q，want %q（合法 JSON 不能报 invalid_json）", ae.Reason, reasonValueInvalid)
	}
	if strings.Contains(ae.Message, "boom") || strings.Contains(ae.Message, "json:") {
		t.Fatalf("message 泄漏解码器原文：%q", ae.Message)
	}
}

// 变异验证：把解码错误改回 err.Error() 原文，本条断言失败。
func TestNoRawDecoderTextInAPIErrors(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		src := string(raw)
		if strings.Contains(src, "unknownFieldError") {
			t.Fatalf("%s 还在用已删除的 unknownFieldError（会把 encoding/json 原文回给客户端）", path)
		}
		for _, line := range strings.Split(src, "\n") {
			if strings.Contains(line, "reasonUnknownField") && strings.Contains(line, "err.Error()") {
				t.Fatalf("%s 把解码器原文当 message：%s", path, strings.TrimSpace(line))
			}
		}
		// 每处严格解码都走 strictJSONError（decision.go 是自己的固定文案）。
		if path == "decision.go" {
			continue
		}
		if strings.Count(src, "DisallowUnknownFields()") > 0 && !strings.Contains(src, "strictJSONError(") {
			t.Fatalf("%s 有严格解码但没有 strictJSONError：畸形 JSON 会漏出编码器原文", path)
		}
	}
}
