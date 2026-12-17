package sitegen

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/pkgspec"
)

func TestPlaybookStarterMatchesDocsAndParses(t *testing.T) {
	pages := filepath.Join("..", "..", "web-src", "pages")
	docsRaw, err := os.ReadFile(filepath.Join(pages, "docs.html"))
	if err != nil {
		t.Fatalf("read docs.html: %v", err)
	}
	listRaw, err := os.ReadFile(filepath.Join(pages, "playbooks.html"))
	if err != nil {
		t.Fatalf("read playbooks.html: %v", err)
	}
	docs := string(docsRaw)
	start := strings.Index(docs, `id="playbooks"`)
	if start < 0 {
		t.Fatal("docs.html missing playbooks section")
	}
	docsSample := regexp.MustCompile(`(?s)<pre class="code-body">(.*?)</pre>`).FindStringSubmatch(docs[start:])
	if docsSample == nil {
		t.Fatal("docs.html missing playbook starter")
	}
	listSample := regexp.MustCompile(`(?s)<pre id="pb-import-sample-body"[^>]*>(.*?)</pre>`).FindStringSubmatch(string(listRaw))
	if listSample == nil {
		t.Fatal("playbooks.html missing playbook starter")
	}
	starter := strings.TrimSpace(listSample[1])
	if strings.TrimSpace(docsSample[1]) != starter {
		t.Fatal("docs.html and playbooks.html starters differ")
	}
	pkg, err := pkgspec.Parse(map[string]string{pkgspec.EntryFile: starter + "\n"})
	if err != nil {
		t.Fatalf("starter rejected by pkgspec.Parse: %v", err)
	}
	if pkg.Name != "hello-playbook" {
		t.Fatalf("starter name = %q", pkg.Name)
	}
}
