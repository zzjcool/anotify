package store

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

var txGuardBeginAllow = map[string]string{
	"migrate.go": "迁移引擎自持 *sql.DB 与事务，不经 DB 连接池",
}

var txGuardPoolAllow = map[string]string{
	"createTasksTx":                      "首参是显式传入的 *sql.Tx，不读连接池",
	"recoverOneTx":                       "首参是显式传入的 *sql.Tx，不读连接池",
	"finishTxGuarded":                    "首参是显式传入的 *sql.Tx，不读连接池",
	"createOutcomeDispatchTx":            "首参是显式传入的 *sql.Tx，不读连接池",
	"reclaimLostBinding":                 "首参是显式传入的 *sql.Tx，不读连接池",
	"updateSourceOn":                     "接收 queryExec，调用方传入事务句柄",
	"prepareSourceConfig":                "纯计算，不碰数据库",
	"recordJoinIntentTx":                 "接收 txExec，调用方传入事务句柄",
	"writeEmitPlannedFactsOn":            "接收 queryExec，调用方传入事务句柄",
	"createInstalledSourceOn":            "接收 queryExec，调用方传入事务句柄",
	"restoreCandidatesOn":                "接收 queryExec，调用方传入事务句柄",
	"restoreMissingSourcesOn":            "接收 queryExec，调用方传入事务句柄",
	"RegistrationPolicy":                 "进程内原子闸门，不碰数据库",
	"LookupEmit":                         "仅出现在 ex.rollback() 之后的重读路径，事务已结束",
	"now":                                "纯内存时钟（#1174），不碰连接池也不产生事务外快照",
	"newNodeCLIServiceAccountCredential": "纯内存凭证生成（crypto/rand + 注入的签发器），不碰连接池也不读事务外快照",
}

type txGuardFile struct {
	name string
	file *ast.File
	fset *token.FileSet
}

func txGuardFiles(t *testing.T) []txGuardFile {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读目录: %v", err)
	}
	fset := token.NewFileSet()
	out := []txGuardFile{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", name, err)
		}
		out = append(out, txGuardFile{name: name, file: f, fset: fset})
	}
	if len(out) < 20 {
		t.Fatalf("只扫到 %d 个源文件 —— 扫描面坏了，绿是假的", len(out))
	}
	return out
}

func txGuardBeginViolations(src txGuardFile) []string {
	var owners []string
	var stack []string
	ast.Inspect(src.file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncDecl:
			name := ""
			if node.Name != nil {
				name = node.Name.Name
			}
			stack = append(stack, name)
		case *ast.FuncLit:
			stack = append(stack, "")
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "BeginTx" && sel.Sel.Name != "Begin") {
				break
			}
			owner := "<包级>"
			if len(stack) > 0 {
				owner = stack[len(stack)-1]
			}
			if owner == "writeTx" {
				break
			}
			owners = append(owners, owner+" @ "+src.fset.Position(node.Pos()).String())
		}
		return true
	})
	sort.Strings(owners)
	return owners
}

func TestBeginTxOnlyInsideWriteTx(t *testing.T) {
	for _, src := range txGuardFiles(t) {
		base := filepath.Base(src.name)
		if reason, ok := txGuardBeginAllow[base]; ok {
			if reason == "" {
				t.Fatalf("%s: 白名单条目缺少理由", src.name)
			}
			continue
		}
		for _, entry := range txGuardBeginViolations(src) {
			t.Errorf("%s 里的 %s：Begin/BeginTx 必须只出现在 (*DB).writeTx 内部（begin 包装、defer Rollback、commit 包装都在那里）；要开独立事务就走 writeTx，确属例外请登记进 txGuardBeginAllow 并写理由", src.name, entry)
		}
	}
}

func txGuardPoolViolations(src txGuardFile) (int, []string) {
	checked := 0
	var violations []string
	ast.Inspect(src.file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "writeTx" {
			return true
		}
		if len(call.Args) != 3 {
			violations = append(violations, fmt.Sprintf("%s: writeTx 调用参数个数 %d，want 3（ctx, op, fn）", src.name, len(call.Args)))
			return true
		}
		lit, ok := call.Args[2].(*ast.FuncLit)
		if !ok {
			violations = append(violations, src.name+": writeTx 的第三个参数必须是函数字面量（事务体），否则守卫看不见它")
			return true
		}
		checked++
		ast.Inspect(lit, func(node ast.Node) bool {
			inner, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			isel, ok := inner.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			recv, ok := isel.X.(*ast.Ident)
			if !ok || recv.Name != "d" {
				return true
			}
			if reason, ok := txGuardPoolAllow[isel.Sel.Name]; ok {
				if reason == "" {
					violations = append(violations, fmt.Sprintf("白名单条目 %q 缺少理由", isel.Sel.Name))
				}
				return true
			}
			violations = append(violations, src.name+": d."+isel.Sel.Name)
			return true
		})
		return true
	})
	sort.Strings(violations)
	return checked, violations
}

func TestWriteTxBodiesDoNotUsePool(t *testing.T) {
	checked := 0
	for _, src := range txGuardFiles(t) {
		n, violations := txGuardPoolViolations(src)
		checked += n
		for _, v := range violations {
			t.Errorf("%s —— 事务内的读写必须走传入的 ex（否则落在事务外的连接上，看不到本事务刚写的行，且与提交之间出现检查时成立、提交后不成立的窗口）；确实需要把事务句柄交给辅助函数的，传 ex 或 ex.tx 并登记进 txGuardPoolAllow", v)
		}
	}
	if checked < 60 {
		t.Fatalf("只检查到 %d 个 writeTx 事务体（实测 81 个写入口）—— 扫描面坏了", checked)
	}
}

func TestNoRollbackOutsideHelper(t *testing.T) {
	for _, src := range txGuardFiles(t) {
		if _, ok := txGuardBeginAllow[filepath.Base(src.name)]; ok {
			continue
		}
		if src.name == "txwrite.go" {
			continue
		}
		ast.Inspect(src.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Rollback" && sel.Sel.Name != "Commit") {
				return true
			}
			t.Errorf("%s：事务的清理由 (*DB).writeTx 独占（defer Rollback + commit 包装）；这里又出现了 %s()。要在事务中途结束请用 ex.commit() / ex.rollback()", src.fset.Position(call.Pos()).String(), sel.Sel.Name)
			return true
		})
	}
}

func txGuardParse(t *testing.T, body string) txGuardFile {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "snippet.go", body, 0)
	if err != nil {
		t.Fatalf("解析片段: %v", err)
	}
	return txGuardFile{name: "snippet.go", file: f, fset: fset}
}

func TestTxGuardSelfCheck(t *testing.T) {
	bad := `package store

func (d *DB) Leaky(ctx context.Context) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	_ = tx
	return nil
}

func (d *DB) PooledRead(ctx context.Context) error {
	return d.writeTx(ctx, "pooled", func(ex txExec) error {
		_ = d.QueryRowContext(ctx, "SELECT 1")
		return nil
	})
}
`
	src := txGuardParse(t, bad)
	if got := txGuardBeginViolations(src); len(got) != 1 {
		t.Fatalf("变异片段里的裸 BeginTx 应被判红 1 处，实得 %v", got)
	}
	if _, got := txGuardPoolViolations(src); len(got) != 1 {
		t.Fatalf("变异片段里事务体内用 d.QueryRowContext 应被判红 1 处，实得 %v", got)
	}
	good := `package store

func (d *DB) Clean(ctx context.Context) error {
	return d.writeTx(ctx, "clean", func(ex txExec) error {
		return nil
	})
}

func (d *DB) CleanNested(ctx context.Context) error {
	return d.writeTx(ctx, "clean", func(ex txExec) error {
		if err := d.createTasksTx(ctx, ex.tx, nil); err != nil {
			return err
		}
		return nil
	})
}
`
	src = txGuardParse(t, good)
	if got := txGuardBeginViolations(src); len(got) != 0 {
		t.Fatalf("合规片段被误判：%v", got)
	}
	if n, got := txGuardPoolViolations(src); n != 2 || len(got) != 0 {
		t.Fatalf("合规片段被误判：检查 %d 处，违规 %v", n, got)
	}
}

func TestWriteTxBeginFailure(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	err = db.writeTx(context.Background(), "op", func(ex txExec) error {
		t.Fatalf("begin 失败时事务体不该被执行")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "op: begin:") {
		t.Fatalf("begin 失败应返回带 op 前缀的错误，实得 %v", err)
	}
}

func TestWriteTxCommitFailure(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	err := db.writeTx(ctx, "op", func(ex txExec) error {
		return ex.rollback()
	})
	if err != nil {
		t.Fatalf("显式回滚后 writeTx 不该再报 commit 失败：%v", err)
	}
	err = db.writeTx(ctx, "op", func(ex txExec) error {
		_, rerr := ex.execContext(ctx, "ROLLBACK")
		return rerr
	})
	if err == nil || !strings.Contains(err.Error(), "op: commit:") {
		t.Fatalf("commit 失败应返回带 op 前缀的错误，实得 %v", err)
	}
}

func TestWriteTxRollsBackOnBodyError(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID := NewNamespaceID()
	boom := fmt.Errorf("boom")
	err := db.writeTx(ctx, "insert ns", func(ex txExec) error {
		if _, ierr := ex.execContext(ctx, `INSERT INTO namespaces (id, slug, name, created_at) VALUES (?,?,?,?)`,
			nsID, "rolled-back", "rolled-back", Now()); ierr != nil {
			return ierr
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("事务体错误必须原样返回（不再加前缀），实得 %v", err)
	}
	var n int
	if qerr := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM namespaces WHERE id = ?`, nsID).Scan(&n); qerr != nil {
		t.Fatalf("count: %v", qerr)
	}
	if n != 0 {
		t.Fatalf("事务体返回错误后仍有 %d 行落库（连接会在 busy_timeout 前一直占着写锁）", n)
	}
}
