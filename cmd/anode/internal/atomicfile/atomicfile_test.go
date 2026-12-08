package atomicfile

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteReplacesContentAndMode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "meta.json")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(target, []byte(`{"a":1}`), 0o600, Options{DirSync: true}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"a":1}` {
		t.Fatalf("内容不是最后一次写入：%q", got)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("权限应为 0600，实际 %v", info.Mode().Perm())
	}
	assertNoResidual(t, dir)
}

func TestWriteChmodFailureLeavesTargetAndNoResidual(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "anode")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := Write(target, []byte("new"), 0o755, Options{Chmod: func(*os.File, os.FileMode) error {
		return os.ErrPermission
	}})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("设权失败必须原样返回：%v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "old" {
		t.Fatalf("设权失败不得改动目标：%q %v", got, err)
	}
	assertNoResidual(t, dir)
}

func TestWriterCommitAfterClose(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "anode")
	w, err := Create(target, 0o755, Options{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := w.Write([]byte("payload")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Commit 之前目标不该存在：%v", err)
	}
	if err := w.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "payload" {
		t.Fatalf("Commit 结果不对：%q %v", got, err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("权限应为 0755，实际 %v", info.Mode().Perm())
	}
	assertNoResidual(t, dir)
}

func TestWriterAbortRemovesTemporary(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(filepath.Join(dir, "artifact.yaml"), 0o600, Options{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := w.Write([]byte("half")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	w.Abort()
	w.Abort()
	assertNoResidual(t, dir)
	if _, err := os.Stat(filepath.Join(dir, "artifact.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Abort 不得落盘目标：%v", err)
	}
}

func TestCommitTwiceRejected(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(filepath.Join(dir, "applied.yaml"), 0o600, Options{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := w.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := w.Commit(); err == nil {
		t.Fatal("同一 Writer 收口两次必须报错")
	}
}

func TestSweepRemovesResidualsOnly(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "ab", "1")
	if err := os.MkdirAll(filepath.Join(nested, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	residuals := []string{
		filepath.Join(root, Prefix+"123"),
		filepath.Join(root, ".meta-456"),
		filepath.Join(root, ".anode-upgrade-789"),
		filepath.Join(nested, ".applied.yaml.tmp-1"),
		filepath.Join(nested, "logs", "index.done.tmp"),
	}
	for _, p := range residuals {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keep := []string{
		filepath.Join(nested, "meta.json"),
		filepath.Join(nested, "logs", "index.done"),
		filepath.Join(nested, "logs", "index.ndjson"),
		filepath.Join(root, "applied.yaml"),
	}
	for _, p := range keep {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := Sweep(root)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(removed) != len(residuals) {
		t.Fatalf("只该删残留：removed=%v", removed)
	}
	for _, p := range residuals {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("残留没删掉：%s", p)
		}
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("判据文件被误删：%s（%v）", p, err)
		}
	}
	if removed, err = Sweep(""); err != nil || len(removed) != 0 {
		t.Fatalf("空 root 应是无操作：%v %v", removed, err)
	}
	if removed, err = Sweep(filepath.Join(root, "missing")); err != nil || len(removed) != 0 {
		t.Fatalf("目录不存在应是无操作：%v %v", removed, err)
	}
}

func TestNodeTempFileWriteOnlyInAtomicfile(t *testing.T) {
	nodeRoot := filepath.Join("..", "..")
	self := filepath.Join(nodeRoot, "internal", "atomicfile")
	scanned := 0
	var offenders []string
	err := filepath.WalkDir(nodeRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if filepath.Dir(path) == self {
			return nil
		}
		scanned++
		fset := token.NewFileSet()
		file, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != "os" {
				return true
			}
			if sel.Sel.Name == "CreateTemp" || sel.Sel.Name == "WriteFile" {
				offenders = append(offenders, fset.Position(sel.Pos()).String())
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 cmd/anode 失败：%v", err)
	}
	if scanned < 20 {
		t.Fatalf("只扫到 %d 个非测试 Go 文件，判据面已失效", scanned)
	}
	if len(offenders) > 0 {
		t.Fatalf("os.CreateTemp/os.WriteFile 只允许出现在 atomicfile：%v", offenders)
	}
}

func assertNoResidual(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), Prefix) {
			t.Fatalf("残留临时文件：%s", filepath.Join(dir, e.Name()))
		}
	}
}
