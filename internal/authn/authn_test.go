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
		"strings.EqualFold(parts[0], EmitAuthScheme)": "internal/protocol/emit.go",
		`"Bearer"`:                            "internal/protocol/emit.go",
		"strings.ToLower(parts[0])":           "",
		"func bearerToken(":                   "",
		`URL.Query().Get("access_token")`:     "",
		"return protocol.BearerToken(header)": "internal/authn/authn.go",
		"var ErrUnauthorized =":               "internal/auth/apikey.go",
		"var ErrForbidden =":                  "internal/auth/apikey.go",
		"ScopeNotifySend =":                   "internal/auth/apikey.go",
	}
	root := filepath.Join("..", "..")
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
				name == "testdata" || name == "node_modules" || name == "web") {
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
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		files[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo root: %v", err)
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
