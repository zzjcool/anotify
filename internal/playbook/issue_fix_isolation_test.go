package playbook

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIssueFixPublishIsolation(t *testing.T) {
	dir := "../../examples/playbooks/issue-fix"
	files := map[string]string{}
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		switch filepath.Ext(p) {
		case ".yaml", ".json", ".md":
		default:
			return nil
		}
		b, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		files[rel] = string(b)
		return nil
	})
	pkg, err := Parse(files)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := CheckPublishConcurrencyIsolation(pkg); err != nil {
		t.Fatalf("issue-fix 发布期隔离检查未过：%v", err)
	}
}
