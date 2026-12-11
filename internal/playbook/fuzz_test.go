package playbook

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func FuzzPlaybookParse(f *testing.F) {
	seed := newBundle().cap("capabilities/a.yaml", reviewDoc)
	f.Add(seed.entry(), reviewDoc)
	f.Add("", "")
	f.Add("apiVersion: anotify/v1\nkind: Playbook\nmetadata:\n  name: x\nspec:\n  values: {}\n  capabilities:\n    - capabilities/a.yaml\n", fixerDoc)
	f.Fuzz(func(t *testing.T, entry, capability string) {
		files := map[string]string{EntryFile: entry, "capabilities/a.yaml": capability}
		pkg, err := Parse(files)
		_, aerr := Parse(files)
		if (err == nil) != (aerr == nil) {
			t.Fatalf("同一输入的解析结论不稳定: %v / %v", err, aerr)
		}
		if err != nil {
			var perr *Error
			if !errors.As(err, &perr) {
				t.Fatalf("解析错误不是 *Error: %T %v", err, err)
			}
			if perr.Code == "" || perr.Message == "" {
				t.Fatalf("解析错误缺 code/message: %+v", perr)
			}
			var aerrAs *Error
			if !errors.As(aerr, &aerrAs) || aerrAs.Code != perr.Code {
				t.Fatalf("同一输入的错误码不稳定: %v / %v", err, aerr)
			}
			return
		}
		if pkg == nil {
			t.Fatalf("解析成功但包为 nil")
		}
		if got := pkg.Files[EntryFile]; got != entry {
			t.Fatalf("入口原文没有原样保留: %q -> %q", entry, got)
		}
		for _, p := range append(append([]string{}, pkg.CapabilityPaths...), pkg.SourcePaths...) {
			if _, ok := pkg.Files[p]; !ok {
				t.Fatalf("引用未闭合: %q 不在包体里", p)
			}
			if msg := pathProblem(p); msg != "" {
				t.Fatalf("解析成功却放过了逃逸路径 %q: %s", p, msg)
			}
		}
		if len(pkg.Values) > 0 && !json.Valid(pkg.Values) {
			t.Fatalf("spec.values 不是合法 JSON: %q", pkg.Values)
		}
		reparsed, rerr := Parse(pkg.Files)
		if rerr != nil {
			t.Fatalf("解析成功的包再解析一次失败: %v", rerr)
		}
		if !reflect.DeepEqual(reparsed.CapabilityPaths, pkg.CapabilityPaths) ||
			!reflect.DeepEqual(reparsed.SourcePaths, pkg.SourcePaths) ||
			!reflect.DeepEqual(reparsed.Requires, pkg.Requires) {
			t.Fatalf("包体解析结果不稳定: %+v / %+v", pkg, reparsed)
		}
	})
}
