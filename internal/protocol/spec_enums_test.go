// spec-doc: 本文件是「api 的 enum ↔ Go 词表」对账自己的规格说明（#939），不是外部声称。
package protocol

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestSpecEnumsMatchGo 逐条对账 specEnumSources 登记的 api enum 字段与 Go 词表（#939）。
//
// 只比字段名的守卫看不见「spec 声称一个可达值非法」与「实现返回 spec 没声明的值」：这里比**值集合**，双向都红。
func TestSpecEnumsMatchGo(t *testing.T) {
	units := SpecEnums()
	if len(units) < 13 {
		t.Fatalf("对账单元只剩 %d 组（#939 要求至少 13 组：emit/cancel/reject/phase/waitingReason/condition×3/upgradeFrame/upload×2/upgradeTimeline×2）", len(units))
	}
	docs := map[string]map[string]any{}
	seen := map[string]bool{}
	byScope := map[ReasonScope]int{}
	for _, unit := range units {
		if unit.Scope == "" || unit.File == "" || unit.Schema == "" || unit.Field == "" {
			t.Fatalf("单元 scope/file/schema/field 不完整：%+v", unit)
		}
		key := unit.File + "#" + unit.Schema + "." + unit.Field
		if seen[key] {
			t.Fatalf("单元 %s 登记了两次", key)
		}
		seen[key] = true
		byScope[unit.Scope]++
		if len(unit.Codes) == 0 {
			t.Fatalf("scope %q 没有词表", unit.Scope)
		}
		for _, code := range unit.Codes {
			if !ValidReason(unit.Scope, code) {
				t.Fatalf("ValidReason(%q, %q) = false，码表与查询不一致", unit.Scope, code)
			}
		}
		doc, ok := docs[unit.File]
		if !ok {
			doc = readSpecDoc(t, unit.File)
			docs[unit.File] = doc
		}
		spec := specEnumValues(t, doc, unit)
		if diff := enumSetDiff(spec, unit.Codes); diff != "" {
			t.Fatalf("%s 的 %s.%s 与 Go 词表 scope=%s 不一致：%s", unit.File, unit.Schema, unit.Field, unit.Scope, diff)
		}
		if diff := enumSetDiff(spec, dropLast(unit.Codes)); diff == "" {
			t.Fatalf("变异自测失败：Go 词表少一个码（%q）时守卫仍然绿", unit.Codes[len(unit.Codes)-1])
		}
		if diff := enumSetDiff(spec, append(append([]string(nil), unit.Codes...), "ghost_code")); diff == "" {
			t.Fatal("变异自测失败：Go 词表多一个码时守卫仍然绿")
		}
	}
	if byScope[ScopeArtifactUploadError] < 2 {
		t.Fatalf("上传错误体只登记了 %d 份 schema：agent.yaml 的镜像与 resource.yaml 里真正被 400/401/403/409/413/503 $ref 的 NodeUploadError 都必须对账（#939）", byScope[ScopeArtifactUploadError])
	}
	if ValidReason("ghost_scope", ConditionReasonValid) {
		t.Fatal("未知 scope 不该接受任何码")
	}
}

// TestSpecEnumsMatchGoProducers 钉住生产侧：store 的 NodesAvailable 判据会返回的每个
// condition reason 都必须登记在词表里（#939）。
//
// 它读 `internal/store/node.go` 的源码而不是 import store：protocol 是叶子包，反方向
// import 会成环；而这张表的意义正是「实现真的返回的值 ⊆ 词表」。
func TestSpecEnumsMatchGoProducers(t *testing.T) {
	values := protocolConstValues(t)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join("..", "..", "internal", "store", "node.go"), nil, 0)
	if err != nil {
		t.Fatalf("读 store/node.go: %v", err)
	}
	checked := 0
	for _, name := range []string{"nodeIneligibilityReason", "NodeAvailabilityReason"} {
		decl := findFuncDecl(file, name)
		if decl == nil {
			t.Fatalf("store/node.go 里没有 %s（改名了就把这条守卫一起改）", name)
		}
		ast.Inspect(decl.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "protocol" || !strings.HasPrefix(sel.Sel.Name, "ConditionReason") {
				return true
			}
			value, ok := values[sel.Sel.Name]
			if !ok {
				t.Fatalf("store/%s 引用了 protocol.%s，但 enums.go 里没有这个常量", name, sel.Sel.Name)
			}
			if !IsConditionReason(ConditionNodesAvailable, value) {
				t.Fatalf("store/%s 会返回 %s=%q，但 NodesAvailable 的词表里没有它：线上真实返回值会被判成非法（#939）", name, sel.Sel.Name, value)
			}
			checked++
			return true
		})
	}
	if checked == 0 {
		t.Fatal("store 的两个判据函数里一个 condition reason 都没找到：守卫失效")
	}
}

func readSpecDoc(t *testing.T, file string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", file))
	if err != nil {
		t.Fatalf("读 api/%s: %v", file, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("解析 api/%s: %v", file, err)
	}
	return doc
}

func specEnumValues(t *testing.T, doc map[string]any, unit SpecEnum) []string {
	t.Helper()
	where := fmt.Sprintf("%s:%s.%s", unit.File, unit.Schema, unit.Field)
	components, _ := doc["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	schema, ok := schemas[unit.Schema].(map[string]any)
	if !ok {
		t.Fatalf("%s: components.schemas 里没有 %s", unit.File, unit.Schema)
	}
	props, _ := schema["properties"].(map[string]any)
	prop, ok := props[unit.Field].(map[string]any)
	if !ok {
		t.Fatalf("%s: 字段不存在", where)
	}
	raw, ok := prop["enum"].([]any)
	if !ok {
		t.Fatalf("%s: 没有 enum（封闭集合必须以机器可读的形状声明，#939）", where)
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			t.Fatalf("%s: enum 值 %v 不是字符串", where, v)
		}
		out = append(out, s)
	}
	if len(out) != len(uniqueStrings(out)) {
		t.Fatalf("%s: enum 有重复值 %v", where, out)
	}
	return out
}

func enumSetDiff(spec []string, goCodes []string) string {
	inSpec := map[string]bool{}
	inGo := map[string]bool{}
	for _, v := range spec {
		inSpec[v] = true
	}
	for _, v := range goCodes {
		inGo[v] = true
	}
	var missing, extra []string
	for _, v := range goCodes {
		if !inSpec[v] {
			missing = append(missing, v)
		}
	}
	for _, v := range spec {
		if !inGo[v] {
			extra = append(extra, v)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return ""
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return fmt.Sprintf("spec 缺 %v；spec 多 %v", missing, extra)
}

func dropLast(codes []string) []string {
	if len(codes) == 0 {
		return nil
	}
	return append([]string(nil), codes[:len(codes)-1]...)
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func protocolConstValues(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join("..", "..", "internal", "protocol", "enums.go"), nil, 0)
	if err != nil {
		t.Fatalf("读 protocol/enums.go: %v", err)
	}
	out := map[string]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
				continue
			}
			lit, ok := vs.Values[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("解引号 %s: %v", vs.Names[0].Name, err)
			}
			out[vs.Names[0].Name] = value
		}
	}
	if len(out) == 0 {
		t.Fatal("enums.go 里没读到任何字符串常量：守卫失效")
	}
	return out
}

func findFuncDecl(file *ast.File, name string) *ast.FuncDecl {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == name && fn.Body != nil {
			return fn
		}
	}
	return nil
}
