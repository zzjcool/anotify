package sitegen

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestDocsObjectModelSectionTOCDiagramAndLocales(t *testing.T) {
	srcDir := filepath.Join("..", "..", "web-src")
	langs := []string{"zh-CN", "en", "ja", "es"}
	keys := []string{
		"docs.toc.object_model",
		"docs.object_model.title",
		"docs.object_model.lede",
		"docs.object_model.glossary",
		"docs.object_model.diagram_title",
		"docs.object_model.defs.namespace",
		"docs.object_model.defs.node",
		"docs.object_model.defs.capability",
		"docs.object_model.defs.source",
		"docs.object_model.defs.playbook",
		"docs.object_model.vars",
	}
	tokens := []string{"Namespace", "Node", "Capability", "Source", "Playbook", "Install", "Deploy", "Vars"}

	raw, err := os.ReadFile(filepath.Join(srcDir, "pages", "docs.html"))
	if err != nil {
		t.Fatalf("read docs.html: %v", err)
	}
	doc := string(raw)

	if strings.Count(doc, `id="object-model"`) != 1 {
		t.Fatalf("docs.html must declare one #object-model section")
	}
	if strings.Index(doc, `id="object-model"`) > strings.Index(doc, `id="agent"`) {
		t.Fatalf("#object-model must precede #agent")
	}
	if got := strings.Count(doc, `href="#object-model"`); got != 2 {
		t.Fatalf("desktop and mobile TOC must both link #object-model, got %d", got)
	}
	if !regexp.MustCompile(`class="doc-chip" href="#object-model"`).MatchString(doc) {
		t.Fatalf("mobile TOC missing #object-model chip")
	}
	if !regexp.MustCompile(`class="toc-link" href="#object-model"`).MatchString(doc) {
		t.Fatalf("desktop TOC missing #object-model link")
	}
	sectionMatch := regexp.MustCompile(`(?s)<section id="object-model"[^>]*>.*?</section>`).FindStringSubmatch(doc)
	if sectionMatch == nil {
		t.Fatalf("docs.html missing #object-model section")
	}
	section := sectionMatch[0]
	if !strings.Contains(section, `class="code-body doc-journey"`) {
		t.Fatalf("#object-model must contain the relationship diagram")
	}
	if !strings.Contains(section, `href="https://github.com/zzjcool/anotify/blob/main/docs/glossary.md"`) {
		t.Fatalf("#object-model must link to the glossary")
	}
	if !strings.Contains(section, `{{t "docs.object_model.glossary"}}`) {
		t.Fatalf("#object-model glossary link must use localized label")
	}
	defsMatch := regexp.MustCompile(`(?s)<ul class="doc-list" id="object-model-defs">(.*?)</ul>`).FindStringSubmatch(doc)
	if defsMatch == nil {
		t.Fatalf("docs.html missing #object-model-defs list")
	}
	if got := strings.Count(defsMatch[1], "<li>"); got != 5 {
		t.Fatalf("#object-model-defs must have five definition lines, got %d", got)
	}
	for _, key := range keys {
		if strings.Contains(doc, `{{t "`+key+`"}}`) || strings.Contains(doc, `{{tHTML "`+key+`"}}`) {
			continue
		}
		t.Fatalf("docs.html does not reference %s", key)
	}

	outDir := t.TempDir()
	gen, err := New(srcDir, outDir, langs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := gen.Generate(); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	for _, lang := range langs {
		tr, err := LoadTranslations(filepath.Join(srcDir, "locales"), lang)
		if err != nil {
			t.Fatalf("%s: load translations: %v", lang, err)
		}
		for _, key := range keys {
			if strings.TrimSpace(tr[key]) == "" {
				t.Errorf("%s: missing %s", lang, key)
			}
		}
		dir := outDir
		if lang != "zh-CN" {
			dir = filepath.Join(outDir, lang)
		}
		pageRaw, err := os.ReadFile(filepath.Join(dir, "docs.html"))
		if err != nil {
			t.Fatalf("%s: read rendered docs.html: %v", lang, err)
		}
		page := string(pageRaw)
		for _, bare := range []string{"docs.object_model.", "docs.toc.object_model"} {
			if strings.Contains(page, bare) {
				t.Errorf("%s: rendered page still contains bare key %s", lang, bare)
			}
		}
		for _, key := range keys {
			if !strings.Contains(page, tr[key]) {
				t.Errorf("%s: rendered page missing %s = %q", lang, key, tr[key])
			}
		}
		for _, token := range tokens {
			if !strings.Contains(page, token) {
				t.Errorf("%s: rendered #object-model missing %s", lang, token)
			}
		}
		renderedDefs := regexp.MustCompile(`(?s)<ul class="doc-list" id="object-model-defs">(.*?)</ul>`).FindStringSubmatch(page)
		if renderedDefs == nil {
			t.Errorf("%s: rendered page missing #object-model-defs", lang)
			continue
		}
		if got := strings.Count(renderedDefs[1], "<li>"); got != 5 {
			t.Errorf("%s: rendered #object-model-defs has %d definition lines, want 5", lang, got)
		}
		if !strings.Contains(page, `href="#object-model" data-toc="#object-model"`) {
			t.Errorf("%s: rendered TOC missing #object-model link", lang)
		}
	}
}
