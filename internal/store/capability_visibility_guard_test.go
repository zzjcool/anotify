package store

import (
	"fmt"
	"go/token"
	"strings"
	"testing"
)

const capabilityVisibilityMinimumSites = 6

func TestCapabilityVisibilitySQLOnlyInCapabilityGo(t *testing.T) {
	if !capabilityVisibilityPredicateText("WHERE c.deleted_at IS NOT NULL") {
		t.Fatalf("判据自身失效：手写的软删谓词没被认出来")
	}
	fset := token.NewFileSet()
	files, consts := orderByParsePackage(t, fset)

	sites, violations := 0, []string{}
	for name, f := range files {
		for _, stmt := range orderByStatementsFromSource(fset, name, f, consts) {
			if !strings.Contains(strings.ToLower(stmt.String()), "from capability_versions") {
				continue
			}
			predicated := false
			for _, chunk := range stmt.chunks {
				if !capabilityVisibilityPredicateText(chunk.text) {
					continue
				}
				predicated = true
				if chunk.file != "capability.go" {
					violations = append(violations, fmt.Sprintf("%s:%d 手写了软删谓词：%s",
						chunk.file, chunk.line, strings.TrimSpace(chunk.text)))
				}
			}
			if predicated && name == "capability.go" {
				sites++
			}
		}
	}
	if len(violations) > 0 {
		t.Fatalf("capability_versions 的软删谓词只允许引用 capabilityLivePredicate / capabilityDeletedPredicate，手写点 %d 处:\n%s",
			len(violations), strings.Join(violations, "\n"))
	}
	if sites < capabilityVisibilityMinimumSites {
		t.Fatalf("capability.go 只扫到 %d 条带软删谓词的 capability_versions 读，下限 %d",
			sites, capabilityVisibilityMinimumSites)
	}
	t.Logf("capability.go 带软删谓词的读法 %d 条，手写谓词 0 处", sites)
}

func capabilityVisibilityPredicateText(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "deleted_at is null") || strings.Contains(lower, "deleted_at is not null")
}
