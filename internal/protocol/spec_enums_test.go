// spec-doc: 本文件是「api 的 enum ↔ Go 词表」对账自己的规格说明（#939），不是外部声称。
package protocol

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type reasonScope string

const (
	scopeEmitError           reasonScope = "EmitError"
	scopeTaskCancelReason    reasonScope = "TaskCancelFrame.reason"
	scopeTaskRejectReason    reasonScope = "TaskRejectFrame.reason"
	scopeTaskPhase           reasonScope = "TaskResultFrame.phase"
	scopeTaskStatusPhase     reasonScope = "TaskStatus.phase"
	scopeWaitingReason       reasonScope = "TaskStatus.waitingReason"
	scopeStopIntent          reasonScope = "TaskStatus.stopIntent"
	scopeConditionType       reasonScope = "CapabilityCondition.type"
	scopeConditionStatus     reasonScope = "CapabilityCondition.status"
	scopeConditionReason     reasonScope = "CapabilityCondition.reason"
	scopeDeployExcluded      reasonScope = "CapabilityDeployExcluded.reason"
	scopeUpgradePhase        reasonScope = "UpgradeStatusFrame.phase"
	scopeUpgradeTimeline     reasonScope = "NodeUpgradeStatus.phase"
	scopeArtifactUploadError reasonScope = "ArtifactUploadErrorBody.error"
	scopeHelloSupervisor     reasonScope = "HelloFrame.supervisor"
	scopeDeployStatus        reasonScope = "CapabilityDeployedFrame.status"
)

// allowNull：OpenAPI 3.1 的 enum 不含 null 就是非法值，#939 的 waitingReason 因此测不出来。
//
// 映射留在测试里：prod 不该背 api 文件名，也不该留零消费方的导出面（#939 review 第 4 条）。
type specEnum struct {
	scope     reasonScope
	file      string
	schema    string
	field     string
	codes     []string
	allowNull bool
}

// specEnumField 是 spec 侧读出来的形状：码集合 + enum 的 null + type 的 null。
type specEnumField struct {
	codes    []string
	enumNull bool
	typeNull bool
}

func specEnumUnits(t *testing.T) []specEnum {
	t.Helper()
	return []specEnum{
		{scope: scopeEmitError, file: "agent.yaml", schema: "EmitError", field: "error", codes: EmitErrorCodes()},
		{scope: scopeTaskCancelReason, file: "agent.yaml", schema: "TaskCancelFrame", field: "reason", codes: TaskCancelReasons()},
		{scope: scopeTaskRejectReason, file: "agent.yaml", schema: "TaskRejectFrame", field: "reason", codes: TaskRejectReasons()},
		{scope: scopeTaskPhase, file: "agent.yaml", schema: "TaskResultFrame", field: "phase", codes: TaskPhases()},
		{scope: scopeTaskStatusPhase, file: "resource.yaml", schema: "TaskStatus", field: "phase", codes: TaskPhases()},
		{scope: scopeWaitingReason, file: "resource.yaml", schema: "TaskStatus", field: "waitingReason", codes: WaitingReasons(), allowNull: true},
		{scope: scopeStopIntent, file: "resource.yaml", schema: "TaskStatus", field: "stopIntent", codes: constValuesByPrefix(t, filepath.Join("..", "..", "internal", "store", "task.go"), "StopIntent"), allowNull: true},
		{scope: scopeConditionType, file: "resource.yaml", schema: "CapabilityCondition", field: "type", codes: ConditionTypes()},
		{scope: scopeConditionStatus, file: "resource.yaml", schema: "CapabilityCondition", field: "status", codes: ConditionStatuses()},
		{scope: scopeConditionReason, file: "resource.yaml", schema: "CapabilityCondition", field: "reason", codes: ConditionReasonsAll()},
		{scope: scopeDeployExcluded, file: "resource.yaml", schema: "CapabilityDeployExcluded", field: "reason", codes: constValuesByPrefix(t, "enums.go", "DeployExcluded")},
		{scope: scopeUpgradePhase, file: "agent.yaml", schema: "UpgradeStatusFrame", field: "phase", codes: UpgradeStatusPhases()},
		{scope: scopeArtifactUploadError, file: "agent.yaml", schema: "ArtifactUploadErrorBody", field: "error", codes: ArtifactUploadErrorCodes()},
		{scope: scopeArtifactUploadError, file: "resource.yaml", schema: "NodeUploadError", field: "error", codes: ArtifactUploadErrorCodes()},
		{scope: scopeUpgradeTimeline, file: "resource.yaml", schema: "NodeUpgradeStatus", field: "phase", codes: UpgradeTimelinePhases()},
		{scope: scopeUpgradeTimeline, file: "resource.yaml", schema: "NodeUpgradePhase", field: "phase", codes: UpgradeTimelinePhases()},
		{scope: scopeHelloSupervisor, file: "agent.yaml", schema: "HelloFrame", field: "supervisor", codes: constValuesByPrefix(t, "ops_frames.go", "Supervisor")},
		{scope: scopeDeployStatus, file: "agent.yaml", schema: "CapabilityDeployedFrame", field: "status", codes: constValuesByPrefix(t, "deploy_frames.go", "DeployStatus")},
	}
}

// TestSpecEnumsMatchGo 逐条对账 specEnumUnits 登记的 api enum 字段与 Go 词表（#939）。
//
// 只比字段名的守卫看不见「spec 声称一个可达值非法」与「实现返回 spec 没声明的值」：这里比
// 非空码集合与可空性，两个方向都红。
func TestSpecEnumsMatchGo(t *testing.T) {
	t.Parallel()
	units := specEnumUnits(t)
	if len(units) < 17 {
		t.Fatalf("对账单元只剩 %d 组（#939 要求至少 17 组：emit/cancel/reject/phase×2/waitingReason/stopIntent/condition×3/upgradeFrame/upload×2/upgradeTimeline×2/supervisor/deployed）", len(units))
	}
	docs := map[string]map[string]any{}
	seen := map[string]bool{}
	byScope := map[reasonScope]int{}
	nullable := 0
	for _, unit := range units {
		if unit.scope == "" || unit.file == "" || unit.schema == "" || unit.field == "" {
			t.Fatalf("单元 scope/file/schema/field 不完整：%+v", unit)
		}
		key := unit.file + "#" + unit.schema + "." + unit.field
		if seen[key] {
			t.Fatalf("单元 %s 登记了两次", key)
		}
		seen[key] = true
		byScope[unit.scope]++
		if len(unit.codes) == 0 {
			t.Fatalf("scope %q 没有词表", unit.scope)
		}
		if len(unit.codes) != len(uniqueStrings(unit.codes)) {
			t.Fatalf("scope %q 的词表有重复值：%v", unit.scope, unit.codes)
		}
		if unit.allowNull {
			nullable++
		}
		doc, ok := docs[unit.file]
		if !ok {
			doc = readSpecDoc(t, unit.file)
			docs[unit.file] = doc
		}
		spec := readSpecEnumField(t, doc, unit)
		where := fmt.Sprintf("%s 的 %s.%s（scope=%s）", unit.file, unit.schema, unit.field, unit.scope)
		if diff := enumMismatch(spec, unit); diff != "" {
			t.Fatalf("%s 与 Go 词表不一致：%s", where, diff)
		}
		if spec.enumNull != spec.typeNull {
			t.Fatalf("%s：enum 的 null 与 type 的可空性不一致（enum null=%v / type null=%v）", where, spec.enumNull, spec.typeNull)
		}
		for _, mutation := range []struct {
			label string
			field specEnumField
		}{
			{"Go 词表少一个码", specEnumField{codes: unit.codes[:len(unit.codes)-1], enumNull: spec.enumNull}},
			{"Go 词表多一个码", specEnumField{codes: append(append([]string(nil), unit.codes...), "ghost_code"), enumNull: spec.enumNull}},
			{"enum 的 null 反过来", specEnumField{codes: spec.codes, enumNull: !unit.allowNull}},
		} {
			if enumMismatch(mutation.field, unit) == "" {
				t.Fatalf("变异自测失败：%s 时守卫仍然绿（%s）", mutation.label, where)
			}
		}
	}
	if byScope[scopeArtifactUploadError] < 2 {
		t.Fatalf("上传错误体只登记了 %d 份 schema：agent.yaml 的镜像与 resource.yaml 里真正被 400/401/403/409/413/503 $ref 的 NodeUploadError 都必须对账（#939）", byScope[scopeArtifactUploadError])
	}
	if nullable == 0 {
		t.Fatal("没有任何登记单元允许 null：可空性守卫等于没开（#939 的 waitingReason 是 required 且恒为 null 的真实返回）")
	}
	if enumMismatch(specEnumField{codes: []string{"a"}}, specEnum{scope: "synthetic", codes: []string{"a"}, allowNull: true}) == "" {
		t.Fatal("变异自测失败：spec 的 enum 删掉 null 时守卫仍然绿")
	}
	if enumMismatch(specEnumField{codes: []string{"a"}, enumNull: true}, specEnum{scope: "synthetic", codes: []string{"a"}}) == "" {
		t.Fatal("变异自测失败：spec 的 enum 多出 null 时守卫仍然绿")
	}
}

// TestTaskCancelReasonDefaultsMatchGo 钉住 TaskStatus.cancelReason 描述里的默认码（#939 review 第 2 条）。
//
// 该字段不是 enum：它允许落人话原因，只有「没给理由」时才用默认封闭码，所以对账换一种形状——
// 描述里反引号包住的小写码必须与 enums.go 的 cancelReasons 两向一致（上一版描述写的是
// `infra`，Go 侧的值是 `abandoned`，普通 enum 对账看不见这种漂移）。
func TestTaskCancelReasonDefaultsMatchGo(t *testing.T) {
	t.Parallel()
	doc := readSpecDoc(t, "resource.yaml")
	desc := specFieldDescription(t, doc, "resource.yaml", "TaskStatus", "cancelReason")
	if diff := enumSetDiff(backtickCodeTokens(desc), cancelReasons); diff != "" {
		t.Fatalf("resource.yaml 的 TaskStatus.cancelReason 描述与 Go 的默认取消码不一致：%s（描述里反引号包住的码要么改描述，要么进 cancelReasons）", diff)
	}
}

// TestSpecEnumsMatchGoProducers 钉住生产侧：store 里引用的 condition reason 必须在词表里，
// 且不许用裸字面量绕过选择器检查（#939）。
//
// 它读 internal/store 的源码而不是 import store：protocol 是叶子包，反方向 import 会成环。
func TestSpecEnumsMatchGoProducers(t *testing.T) {
	t.Parallel()
	values := protocolConstValues(t)
	fset, files := parseGoDir(t, filepath.Join("..", "..", "internal", "store"))
	known := map[string]string{}
	for name, value := range values {
		if strings.HasPrefix(name, "ConditionReason") {
			known[value] = name
		}
	}
	if len(known) == 0 {
		t.Fatal("enums.go 里没有 ConditionReason* 常量：守卫失效")
	}
	for _, parsed := range files {
		ast.Inspect(parsed, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if name, ok := known[value]; ok {
				t.Fatalf("%s 用裸字面量 %q 承载 condition reason：改用 protocol.%s（#939）", fset.Position(lit.Pos()), value, name)
			}
			return true
		})
	}
	checked := 0
	for _, parsed := range files {
		ast.Inspect(parsed, func(n ast.Node) bool {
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
				t.Fatalf("%s 引用了 protocol.%s，但 enums.go 里没有这个常量", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			if !containsString(ConditionReasonsAll(), value) {
				t.Fatalf("%s 引用了 protocol.%s=%q，但任何 condition type 都不允许它：线上真实返回值会被判成非法（#939）", fset.Position(sel.Pos()), sel.Sel.Name, value)
			}
			checked++
			return true
		})
	}
	if checked == 0 {
		t.Fatal("store 里一个 condition reason 引用都没找到：守卫失效")
	}
	for _, name := range []string{"nodeIneligibilityReason", "NodeAvailabilityReason"} {
		decl := findFuncDecl(files, name)
		if decl == nil {
			t.Fatalf("store 里没有 %s：可用性判据改名了就把这条守卫一起改（#939）", name)
		}
		found := 0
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
			found++
			return true
		})
		if found == 0 {
			t.Fatalf("store/%s 里一个 condition reason 都没找到：守卫失效", name)
		}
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

func specSchema(t *testing.T, doc map[string]any, file, schema string) map[string]any {
	t.Helper()
	components, _ := doc["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	out, ok := schemas[schema].(map[string]any)
	if !ok {
		t.Fatalf("%s: components.schemas 里没有 %s", file, schema)
	}
	return out
}

func specField(t *testing.T, doc map[string]any, file, schema, field string) map[string]any {
	t.Helper()
	props, _ := specSchema(t, doc, file, schema)["properties"].(map[string]any)
	out, ok := props[field].(map[string]any)
	if !ok {
		t.Fatalf("%s: %s 没有字段 %s", file, schema, field)
	}
	return out
}

func specFieldDescription(t *testing.T, doc map[string]any, file, schema, field string) string {
	t.Helper()
	desc, ok := specField(t, doc, file, schema, field)["description"].(string)
	if !ok {
		t.Fatalf("%s: %s.%s 没有 description", file, schema, field)
	}
	return desc
}

func readSpecEnumField(t *testing.T, doc map[string]any, unit specEnum) specEnumField {
	t.Helper()
	where := fmt.Sprintf("%s:%s.%s", unit.file, unit.schema, unit.field)
	prop := specField(t, doc, unit.file, unit.schema, unit.field)
	raw, ok := prop["enum"].([]any)
	if !ok {
		t.Fatalf("%s: 没有 enum（封闭集合必须以机器可读的形状声明，#939）", where)
	}
	out := specEnumField{codes: make([]string, 0, len(raw))}
	for _, v := range raw {
		if v == nil {
			out.enumNull = true
			continue
		}
		s, ok := v.(string)
		if !ok {
			t.Fatalf("%s: enum 值 %v 不是字符串", where, v)
		}
		out.codes = append(out.codes, s)
	}
	if len(out.codes) != len(uniqueStrings(out.codes)) {
		t.Fatalf("%s: enum 有重复值 %v", where, out.codes)
	}
	out.typeNull = specTypeAllowsNull(t, prop, where)
	return out
}

func specTypeAllowsNull(t *testing.T, prop map[string]any, where string) bool {
	t.Helper()
	switch typ := prop["type"].(type) {
	case string:
		if typ != "string" {
			t.Fatalf("%s: type 是 %q，不是 string", where, typ)
		}
		return false
	case []any:
		nullable := false
		for _, v := range typ {
			s, ok := v.(string)
			if !ok {
				t.Fatalf("%s: type 里的 %v 不是字符串", where, v)
			}
			switch s {
			case "string":
			case "null":
				nullable = true
			default:
				t.Fatalf("%s: type 里的 %q 既不是 string 也不是 null", where, s)
			}
		}
		return nullable
	default:
		t.Fatalf("%s: 没有可判定的 type（%T），可空性查不了", where, prop["type"])
	}
	return false
}

func enumMismatch(spec specEnumField, unit specEnum) string {
	if diff := enumSetDiff(spec.codes, unit.codes); diff != "" {
		return diff
	}
	if spec.enumNull != unit.allowNull {
		return fmt.Sprintf("enum 的可空性不一致：spec 里有 null=%v，登记的是 %v", spec.enumNull, unit.allowNull)
	}
	return ""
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

var backtickCodeRE = regexp.MustCompile("`([a-z][a-z0-9_]*)`")

func backtickCodeTokens(desc string) []string {
	var out []string
	for _, match := range backtickCodeRE.FindAllStringSubmatch(desc, -1) {
		out = append(out, match[1])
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
	out := stringConstValues(t, file)
	if len(out) == 0 {
		t.Fatal("enums.go 里没读到任何字符串常量：守卫失效")
	}
	return out
}

func stringConstValues(t *testing.T, file *ast.File) map[string]string {
	t.Helper()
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
	return out
}

func constValuesByPrefix(t *testing.T, path, prefix string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	values := stringConstValues(t, file)
	var names []string
	for name := range values {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, values[name])
	}
	if len(out) == 0 {
		t.Fatalf("%s 里没有 %s* 字符串常量：词表守卫失效", path, prefix)
	}
	return out
}

func parseGoDir(t *testing.T, dir string) (*token.FileSet, []*ast.File) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读 %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", name, err)
		}
		files = append(files, file)
	}
	if len(files) == 0 {
		t.Fatalf("%s 里没有非测试 Go 源文件：守卫失效", dir)
	}
	return fset, files
}

func findFuncDecl(files []*ast.File, name string) *ast.FuncDecl {
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Name.Name == name && fn.Body != nil {
				return fn
			}
		}
	}
	return nil
}
