package store

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// TestRequireNamespace 钉住唯一判据本身（#924）。
func TestRequireNamespace(t *testing.T) {
	cases := []struct {
		in   string
		want error
	}{
		{"", ErrNamespaceRequired},
		{AllNamespaces, ErrNamespaceRequired},
		{"ns_1", nil},
		{"default", nil},
	}
	for _, c := range cases {
		if err := requireNamespace(c.in); !errors.Is(err, c.want) {
			t.Fatalf("requireNamespace(%q) = %v, want %v", c.in, err, c.want)
		}
	}
}

// nsScopedCase 是一条「作用域由命名空间承载的 *DB 入口」登记项；arg 是位置参数
// （不含接收者）里承载作用域的那个索引。
type nsScopedCase struct {
	method string
	arg    int
}

// nsScopedExtras 是签名推导判不出来、但作用域确实由命名空间承载的入口（#924）。
// 前两条的参数叫 id/slug；后两条收的是 ns 列表 / 任务切片。
var nsScopedExtras = []nsScopedCase{
	{"GetNamespace", 1},
	{"GetNamespaceBySlug", 1},
	{"MessageStatsAll", 1},
	{"CreateTasks", 1},
}

// nsScopedExempt 登记「签名看着带 ns、但不承担拒绝职责」的方法；空理由就是漏判的藏身处（#924）。
var nsScopedExempt = map[string]string{
	"DispatchBudgets":         "作用域来自已落库的已授权任务行，不是调用方传入的作用域",
	"DispatchBudgetsMemoized": "同上（DispatchBudgets 的实现体）",
}

// TestNamespaceScopedReadsRejectWildcard 把「带 ns 的入口」变成一个可枚举的集合（#924）：
// 静态要求调用链到达 requireNamespace，再真调用一次要求拒绝 "" 与 "*"。集合由签名推导而不是
// 手写清单 —— 手写清单的失效方式正是本条要堵的那种：新入口「忘了登记」不会有任何信号。
func TestNamespaceScopedReadsRejectWildcard(t *testing.T) {
	db := newTestDB(t)
	derived := deriveNSScopedMethods(t)
	guarded := callClosureReachesRequireNamespace(t)

	cases := map[string]nsScopedCase{}
	for name, arg := range derived {
		if _, ok := nsScopedExempt[name]; ok {
			continue
		}
		cases[name] = nsScopedCase{method: name, arg: arg}
	}
	for _, c := range nsScopedExtras {
		if _, ok := derived[c.method]; ok {
			t.Fatalf("%s 已能被签名推导覆盖，从 nsScopedExtras 里删掉", c.method)
		}
		cases[c.method] = c
	}
	for name := range nsScopedExempt {
		if _, ok := derived[name]; !ok {
			t.Fatalf("豁免表里的 %s 已经不是带 ns 参数的入口了，删掉这条豁免", name)
		}
	}
	if len(cases) < 50 {
		t.Fatalf("只枚举到 %d 个入口，推导逻辑可能已经失效", len(cases))
	}

	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		c := cases[name]
		t.Run(name, func(t *testing.T) {
			if !guarded[name] {
				t.Fatalf("%s 的调用链上没有 requireNamespace：命名空间隔离只靠自觉", name)
			}
			for _, ns := range []string{"", AllNamespaces} {
				assertRejectsNamespace(t, db, c, ns)
			}
		})
	}
}

func assertRejectsNamespace(t *testing.T, db *DB, c nsScopedCase, ns string) {
	t.Helper()
	m, ok := reflect.TypeOf(db).MethodByName(c.method)
	if !ok {
		t.Fatalf("%s 不在 *DB 上", c.method)
	}
	in := make([]reflect.Value, m.Type.NumIn())
	in[0] = reflect.ValueOf(db)
	for i := 1; i < m.Type.NumIn(); i++ {
		if i-1 == c.arg {
			in[i] = namespaceArg(m.Type.In(i), ns)
			continue
		}
		in[i] = zeroArg(m.Type.In(i))
	}
	out := m.Func.Call(in)
	if len(out) == 0 {
		t.Fatalf("%s 没有返回值", c.method)
	}
	err, ok := out[len(out)-1].Interface().(error)
	if !ok {
		t.Fatalf("%s 的最后一个返回值不是 error", c.method)
	}
	if err == nil {
		t.Fatalf("%s 收到 namespace=%q 时没有报错：把不可用的作用域当成了有效作用域", c.method, ns)
	}
}

func namespaceArg(pt reflect.Type, ns string) reflect.Value {
	switch pt.Kind() {
	case reflect.String:
		return reflect.ValueOf(ns).Convert(pt)
	case reflect.Slice:
		v := reflect.MakeSlice(pt, 1, 1)
		v.Index(0).Set(namespaceArg(pt.Elem(), ns))
		return v
	case reflect.Ptr:
		v := reflect.New(pt.Elem())
		setNamespaceField(v.Elem(), ns)
		return v
	case reflect.Struct:
		v := reflect.New(pt).Elem()
		setNamespaceField(v, ns)
		return v
	}
	panic("namespace arg is not a string, []string or ns-carrying struct: " + pt.String())
}

func setNamespaceField(v reflect.Value, ns string) {
	if v.Kind() != reflect.Struct {
		panic("namespace carrier is not a struct: " + v.Type().String())
	}
	f := v.FieldByName("NamespaceID")
	if !f.IsValid() || f.Kind() != reflect.String || !f.CanSet() {
		panic("namespace carrier has no settable NamespaceID: " + v.Type().String())
	}
	f.SetString(ns)
}

var contextType = reflect.TypeOf((*context.Context)(nil)).Elem()

func zeroArg(pt reflect.Type) reflect.Value {
	if pt == contextType {
		return reflect.ValueOf(context.Background())
	}
	switch pt.Kind() {
	case reflect.Ptr:
		return reflect.New(pt.Elem())
	case reflect.Struct:
		return reflect.New(pt).Elem()
	}
	return reflect.Zero(pt)
}

// deriveNSScopedMethods 从声明签名推导「*DB 上带命名空间参数」的导出方法 → 该参数的索引。
func deriveNSScopedMethods(t *testing.T) map[string]int {
	t.Helper()
	files, nsStructs := parsePackage(t)
	scoped := map[string]int{}
	for _, f := range files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Name == nil || !fd.Name.IsExported() || !recvIsDB(fd.Recv) {
				continue
			}
			if idx, ok := nsParamIndex(fd.Type, nsStructs); ok {
				scoped[fd.Name.Name] = idx
			}
		}
	}
	return scoped
}

// callClosureReachesRequireNamespace 取传递闭包：多数入口只是转交给同包的 guarded 实现。
func callClosureReachesRequireNamespace(t *testing.T) map[string]bool {
	t.Helper()
	files, _ := parsePackage(t)
	direct := map[string]bool{}
	calls := map[string][]string{}
	for _, f := range files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Name == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name, ok := calleeName(call.Fun)
				if !ok {
					return true
				}
				if name == "requireNamespace" {
					direct[fd.Name.Name] = true
					return true
				}
				calls[fd.Name.Name] = append(calls[fd.Name.Name], name)
				return true
			})
		}
	}
	guarded := map[string]bool{}
	for name := range direct {
		guarded[name] = true
	}
	for changed := true; changed; {
		changed = false
		for name, callees := range calls {
			if guarded[name] {
				continue
			}
			for _, c := range callees {
				if guarded[c] {
					guarded[name] = true
					changed = true
					break
				}
			}
		}
	}
	return guarded
}

func calleeName(fun ast.Expr) (string, bool) {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name, true
	case *ast.SelectorExpr:
		return f.Sel.Name, true
	}
	return "", false
}

func parsePackage(t *testing.T) ([]*ast.File, map[string]bool) {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	nsStructs := map[string]bool{}
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			for _, fld := range st.Fields.List {
				id, ok := fld.Type.(*ast.Ident)
				if !ok || id.Name != "string" {
					continue
				}
				for _, nm := range fld.Names {
					if nm.Name == "NamespaceID" {
						nsStructs[ts.Name.Name] = true
					}
				}
			}
			return true
		})
	}
	return files, nsStructs
}

func recvIsDB(recv *ast.FieldList) bool {
	if recv == nil || len(recv.List) != 1 {
		return false
	}
	star, ok := recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	id, ok := star.X.(*ast.Ident)
	return ok && id.Name == "DB"
}

func nsParamIndex(ft *ast.FuncType, nsStructs map[string]bool) (int, bool) {
	if ft.Params == nil {
		return 0, false
	}
	idx := 0
	for _, fld := range ft.Params.List {
		if len(fld.Names) == 0 {
			idx++
			continue
		}
		for j, nm := range fld.Names {
			if strings.EqualFold(nm.Name, "namespaceID") {
				return idx + j, true
			}
		}
		if len(fld.Names) == 1 && nsStructParam(fld.Type, nsStructs) {
			return idx, true
		}
		idx += len(fld.Names)
	}
	return 0, false
}

func nsStructParam(expr ast.Expr, nsStructs map[string]bool) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	id, ok := expr.(*ast.Ident)
	return ok && nsStructs[id.Name]
}
