package authn

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBearerToken(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"Bearer tok", "tok"},
		{"bearer tok", "tok"},
		{"BEARER tok", "tok"},
		{"Bearer   tok  ", "tok"},
		{"", ""},
		{"tok", ""},
		{"Basic tok", ""},
		{"Bearer", ""},
		{"Bearer tok extra", ""},
		{"Bearer: tok", ""},
	}
	for _, c := range cases {
		if got := BearerToken(c.header); got != c.want {
			t.Errorf("BearerToken(%q) = %q, want %q", c.header, got, c.want)
		}
	}
}

func TestAuthPrimitivesHaveSingleImplementation(t *testing.T) {
	patterns := map[string]string{
		"func BearerToken(":     "authn/authn.go",
		"func bearerToken(":     "",
		"var ErrUnauthorized =": "auth/apikey.go",
		"var ErrForbidden =":    "auth/apikey.go",
		"ScopeNotifySend =":     "auth/apikey.go",
	}
	files := map[string]string{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != ".." && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		files[filepath.ToSlash(strings.TrimPrefix(path, "../"))] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
	for pattern, wantFile := range patterns {
		var hits []string
		for file, text := range files {
			if strings.Contains(text, pattern) {
				hits = append(hits, file)
			}
		}
		if wantFile == "" {
			if len(hits) != 0 {
				t.Errorf("%q 又出现了第二份实现：%v", pattern, hits)
			}
			continue
		}
		if len(hits) != 1 || hits[0] != wantFile {
			t.Errorf("%q 的实现点 = %v, want 只有 %s", pattern, hits, wantFile)
		}
	}
}
