package yamldoc_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/zzjcool/anotify/internal/yamldoc"
)

func FuzzYAMLDecode(f *testing.F) {
	shape := testShape()
	for _, seed := range []string{
		successDoc,
		"apiVersion: anotify/v1\nkind: Capability\nmetadata:\n  name: x\n",
		"a: &x 1\nb: *x\n",
		"metadata:\n  name: a\nmetadata:\n  name: b\n",
		"metadata:\n  name: !custom x\n",
		"apiVersion: anotify/v1\n---\nkind: Capability\n",
		"1: x\n",
		"apiVersion: anotify/v1\nkind: Capability\nmetadata:\n  name: x\nspec:\n  ratio: .nan\n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		res, err := yamldoc.Decode(data, shape)
		if err != nil {
			if res != nil {
				t.Fatalf("解码失败却返回了结果: %q", data)
			}
			var perr *yamldoc.Error
			if !errors.As(err, &perr) {
				t.Fatalf("解码错误不是 *yamldoc.Error: %T %v", err, err)
			}
			if len(perr.Problems) == 0 {
				t.Fatalf("解码错误的 Problems 为空: %q", data)
			}
			return
		}
		if res == nil || len(res.JSON) == 0 {
			t.Fatalf("解码成功但结果为空: %q", data)
		}
		if !json.Valid(res.JSON) {
			t.Fatalf("canonical JSON 非法: %q -> %q", data, res.JSON)
		}
		var doc map[string]any
		if uerr := json.Unmarshal(res.JSON, &doc); uerr != nil || doc == nil {
			t.Fatalf("canonical JSON 不是对象: %q -> %v", res.JSON, uerr)
		}
		if res.LineOf == nil {
			t.Fatalf("LineOf 为 nil: %q", data)
		}
		_ = res.LineOf("metadata.name")
		again, aerr := yamldoc.Decode(data, shape)
		if aerr != nil {
			t.Fatalf("同一输入第二次解码失败: %q: %v", data, aerr)
		}
		if !bytes.Equal(again.JSON, res.JSON) {
			t.Fatalf("同一输入的解码结果不稳定: %q -> %q / %q", data, res.JSON, again.JSON)
		}
	})
}
