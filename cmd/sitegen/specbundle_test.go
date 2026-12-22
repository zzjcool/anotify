package main

import (
	"bytes"
	"go/parser"
	"go/token"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteSpecBundleSkipsEmptyPaths(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "runtime_specs_gen.go")
	if err := writeSpecBundle("", out); err != nil {
		t.Fatalf("writeSpecBundle empty openapiDir: %v", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("empty openapiDir wrote %s (err=%v)", out, err)
	}
	src := filepath.Join(dir, "api")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := writeSpecBundle(src, ""); err != nil {
		t.Fatalf("writeSpecBundle empty outPath: %v", err)
	}
}

func TestWriteSpecBundleWarnsOnMissingDir(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-api")
	out := filepath.Join(dir, "runtime_specs_gen.go")
	if err := writeSpecBundle(missing, out); err != nil {
		t.Fatalf("writeSpecBundle missing dir: %v", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("missing dir wrote %s (err=%v)", out, err)
	}
	if !strings.Contains(logs.String(), "WARN spec bundle skipped") || !strings.Contains(logs.String(), missing) {
		t.Fatalf("missing dir log = %q", logs.String())
	}
}

func TestWriteSpecBundleDeterministic(t *testing.T) {
	src := t.TempDir()
	for _, name := range specBundleNames {
		content := []byte("openapi: 3.1.0\ninfo:\n  title: " + name + "\n")
		if err := os.WriteFile(filepath.Join(src, name), content, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	out := filepath.Join(t.TempDir(), "runtime_specs_gen.go")
	if err := writeSpecBundle(src, out); err != nil {
		t.Fatalf("first writeSpecBundle: %v", err)
	}
	first, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read first: %v", err)
	}
	if err := os.Remove(out); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := writeSpecBundle(src, out); err != nil {
		t.Fatalf("second writeSpecBundle: %v", err)
	}
	second, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read second: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("writeSpecBundle output is not deterministic")
	}
	if _, err := parser.ParseFile(token.NewFileSet(), out, second, 0); err != nil {
		t.Fatalf("generated bundle is not valid Go: %v", err)
	}
	for _, name := range specBundleNames {
		if !bytes.Contains(first, []byte(`"`+name+`":`)) {
			t.Fatalf("generated bundle missing %s", name)
		}
	}
}

func TestWriteNamedSpecBundleAnotifyctl(t *testing.T) {
	src := t.TempDir()
	for _, name := range specBundleNames {
		content := []byte("openapi: 3.1.0\ninfo:\n  title: " + name + "\n")
		if err := os.WriteFile(filepath.Join(src, name), content, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	out := filepath.Join(t.TempDir(), "api_specs_gen.go")
	if err := writeNamedSpecBundle(src, out, "main", "embeddedAPISpecBundle"); err != nil {
		t.Fatalf("writeNamedSpecBundle: %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read generated bundle: %v", err)
	}
	if !bytes.Contains(raw, []byte("package main")) || !bytes.Contains(raw, []byte("var embeddedAPISpecBundle = map[string]string{")) {
		t.Fatalf("generated anotifyctl bundle header mismatch: %s", raw)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), out, raw, 0); err != nil {
		t.Fatalf("generated anotifyctl bundle is not valid Go: %v", err)
	}
	for _, name := range specBundleNames {
		if !bytes.Contains(raw, []byte(`"`+name+`":`)) {
			t.Fatalf("generated anotifyctl bundle missing %s", name)
		}
	}
}

func TestWriteSpecBundleMissingSpecFile(t *testing.T) {
	src := t.TempDir()
	for _, name := range specBundleNames {
		if name == "auth.yaml" {
			continue
		}
		if err := os.WriteFile(filepath.Join(src, name), []byte("openapi: 3.1.0\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	out := filepath.Join(t.TempDir(), "runtime_specs_gen.go")
	err := writeSpecBundle(src, out)
	if err == nil || !strings.Contains(err.Error(), "auth.yaml") {
		t.Fatalf("missing spec file err = %v", err)
	}
}
