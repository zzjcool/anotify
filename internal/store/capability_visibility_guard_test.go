package store

import (
	"fmt"
	"go/token"
	"regexp"
	"strings"
	"testing"
)

// @guard internal/store/capability_visibility_guard_test.go#TestCapabilityVisibilitySQLOnlyInCapabilityGo
const capabilityVisibilityMinimumSites = 8

var (
	capabilityTableName = regexp.MustCompile(`\bcapability_versions\b`)
	capabilitySpaceRun  = regexp.MustCompile(`[\t\n\r ]+`)
)

func TestCapabilityVisibilitySQLOnlyInCapabilityGo(t *testing.T) {
	capabilityVisibilityCriterionProbes(t)

	fset := token.NewFileSet()
	files, consts := orderByParsePackage(t, fset)

	sites, violations := 0, []string{}
	for name, f := range files {
		for _, stmt := range orderByStatementsFromSource(fset, name, f, consts) {
			predicated, bad := capabilityVisibilityStatement(stmt)
			violations = append(violations, bad...)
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
		t.Fatalf("capability.go 只扫到 %d 条带软删谓词的 capability_versions 语句，下限 %d",
			sites, capabilityVisibilityMinimumSites)
	}
	t.Logf("capability.go 带软删谓词的语句 %d 条，手写谓词 0 处", sites)
}

func capabilityVisibilityCriterionProbes(t *testing.T) {
	t.Helper()
	probes := []struct {
		sql  string
		file string
		want bool
		bad  int
	}{
		{"SELECT id FROM capability_versions WHERE deleted_at IS NULL", "capability.go", true, 0},
		{"SELECT id FROM\n\tcapability_versions\n\tWHERE deleted_at IS NULL", "capability.go", true, 0},
		{"UPDATE capability_versions SET display_name = ? WHERE id = ? AND deleted_at IS NULL", "resource_cas.go", true, 1},
		{"SELECT 1 FROM capability_versions c WHERE c.deleted_at IS NOT NULL", "ref.go", true, 1},
		{"INSERT INTO capability_versions (id) VALUES (?)", "capability.go", false, 0},
		{"SELECT id FROM sources WHERE deleted_at IS NULL", "source.go", false, 0},
	}
	for _, p := range probes {
		stmt := orderByText{chunks: []orderByChunk{{file: p.file, line: 1, text: p.sql}}}
		got, bad := capabilityVisibilityStatement(stmt)
		if got != p.want || len(bad) != p.bad {
			t.Fatalf("判据自证失败（%s）：命中 = %v / 违规 %d 处，want %v / %d", p.sql, got, len(bad), p.want, p.bad)
		}
	}
	split := orderByText{chunks: []orderByChunk{
		{file: "resource_cas.go", line: 1, text: "UPDATE capability_versions SET deleted_at = ? WHERE id = ? AND deleted_at"},
		{file: "resource_cas.go", line: 2, text: " IS NULL"},
	}}
	if got, bad := capabilityVisibilityStatement(split); !got || len(bad) != 1 {
		t.Fatalf("判据自证失败（谓词跨片段拼装）：命中 = %v / 违规 %d 处，want true / 1", got, len(bad))
	}
}

func capabilityVisibilityStatement(stmt orderByText) (bool, []string) {
	text := capabilityVisibilityNormalize(stmt.String())
	if !capabilityTableName.MatchString(text) || !capabilityVisibilityPredicateText(text) {
		return false, nil
	}
	bad := []string{}
	for _, chunk := range stmt.chunks {
		if chunk.file == "capability.go" || !capabilityVisibilityPredicateText(chunk.text) {
			continue
		}
		bad = append(bad, fmt.Sprintf("%s:%d 手写了软删谓词：%s", chunk.file, chunk.line, strings.TrimSpace(chunk.text)))
	}
	if len(bad) == 0 && len(stmt.chunks) > 0 && !capabilityVisibilityPredicateChunks(stmt) {
		bad = append(bad, fmt.Sprintf("%s:%d 软删谓词跨片段拼装，无法归因", stmt.chunks[0].file, stmt.chunks[0].line))
	}
	return true, bad
}

func capabilityVisibilityPredicateChunks(stmt orderByText) bool {
	for _, chunk := range stmt.chunks {
		if capabilityVisibilityPredicateText(chunk.text) {
			return true
		}
	}
	return false
}

func capabilityVisibilityNormalize(text string) string {
	return capabilitySpaceRun.ReplaceAllString(strings.ToLower(text), " ")
}

func capabilityVisibilityPredicateText(text string) bool {
	normalized := capabilityVisibilityNormalize(text)
	return strings.Contains(normalized, "deleted_at is null") || strings.Contains(normalized, "deleted_at is not null")
}
