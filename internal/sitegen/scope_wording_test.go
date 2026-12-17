package sitegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopeWordingUnifiedAcrossLocalesAndNodePages(t *testing.T) {
	localesDir := filepath.Join("..", "..", "web-src", "locales")
	langs := []struct {
		lang    string
		global  string
		hint    string
		scopeNS string
		nodeNS  string
		sidebar string
		oldTerm string
	}{
		{
			lang:    "zh-CN",
			global:  "全局",
			hint:    "此页不随命名空间切换变化",
			scopeNS: "命名空间",
			nodeNS:  "命名空间",
			sidebar: "侧栏",
			oldTerm: "全部署",
		},
		{
			lang:    "en",
			global:  "Global",
			hint:    "This page does not change when you switch namespaces",
			scopeNS: "namespace",
			nodeNS:  "namespace",
			sidebar: "sidebar",
			oldTerm: "Deployment-wide",
		},
		{
			lang:    "es",
			global:  "Global",
			hint:    "Esta página no cambia al cambiar de espacio de nombres",
			scopeNS: "espacio",
			nodeNS:  "espacio",
			sidebar: "barra lateral",
			oldTerm: "Todo el despliegue",
		},
		{
			lang:    "ja",
			global:  "グローバル",
			hint:    "このページはネームスペースを切り替えても変わりません",
			scopeNS: "ネームスペース",
			nodeNS:  "名前空間",
			sidebar: "サイドバー",
			oldTerm: "デプロイ全体",
		},
	}

	for _, tc := range langs {
		t.Run(tc.lang, func(t *testing.T) {
			tr, err := LoadTranslations(localesDir, tc.lang)
			if err != nil {
				t.Fatalf("load translations: %v", err)
			}
			for key, want := range map[string]string{
				"scope.deployment_wide":      tc.global,
				"scope.deployment_scope":     tc.global,
				"admin.scopeChip":            tc.global,
				"scope.deployment_wide_hint": tc.hint,
				"scope.no_namespace_here":    tc.hint,
			} {
				if got := tr[key]; got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			if got := tr["scope.all_namespaces"]; got == tc.global || !strings.Contains(strings.ToLower(got), strings.ToLower(tc.scopeNS)) {
				t.Errorf("scope.all_namespaces = %q, want namespace-range wording containing %q", got, tc.scopeNS)
			}
			for key, needles := range map[string][]string{
				"nodes.v4.vars_ns":          {"{ns}", tc.nodeNS},
				"nodes.v4.vars_table_title": {tc.nodeNS},
				"nodes.v4.artifacts":        {tc.nodeNS},
				"nodes.v4.tasks":            {tc.nodeNS},
				"nodes.v4.vars_no_context":  {tc.nodeNS, tc.sidebar},
			} {
				got := tr[key]
				for _, needle := range needles {
					if !strings.Contains(strings.ToLower(got), strings.ToLower(needle)) {
						t.Errorf("%s = %q, want it to contain %q", key, got, needle)
					}
				}
			}
			for key, value := range tr {
				if strings.Contains(strings.ToLower(value), strings.ToLower(tc.oldTerm)) {
					t.Errorf("%s.%s still uses retired wording %q: %q", tc.lang, key, tc.oldTerm, value)
				}
			}
		})
	}

	read := func(parts ...string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(parts...))
		if err != nil {
			t.Fatalf("read %v: %v", parts, err)
		}
		return string(raw)
	}

	partials := read("..", "..", "web", "partials.js")
	for _, want := range []string{
		`text: t("scope.deployment_scope", "全局")`,
		`text: t("scope.deployment_wide", "全局")`,
		`"此页不随命名空间切换变化"`,
	} {
		if !strings.Contains(partials, want) {
			t.Errorf("web/partials.js missing %q", want)
		}
	}
	if strings.Contains(partials, "全部署") {
		t.Error("web/partials.js still contains retired wording 全部署")
	}

	nodePage := read("..", "..", "web-src", "pages", "node.html")
	for _, want := range []string{
		`id="node-vars-title"`,
		`$('node-vars-title').textContent = ns ? t('vars_ns', { ns }) : t('vars_table_title');`,
		`t('deployments_ns', { ns: namespace })`,
		`t('tasks_ns', { ns: namespace })`,
		`const varsNs = () => (A.readScope() || {}).namespace || '';`,
		`A.mountLayout({ active: 'nodes', title: t('config') });`,
	} {
		if !strings.Contains(nodePage, want) {
			t.Errorf("web-src/pages/node.html missing %q", want)
		}
	}
	for _, gone := range []string{
		"旧的 `?namespace=` 参数被忽略",
		"这里没有 namespace 选择器",
		"scopeLevel: 'deployment'",
	} {
		if strings.Contains(nodePage, gone) {
			t.Errorf("web-src/pages/node.html still contains %q", gone)
		}
	}

	nodesPage := read("..", "..", "web-src", "pages", "nodes.html")
	if !strings.Contains(nodesPage, `scopeLevel: 'deployment'`) {
		t.Error("web-src/pages/nodes.html must keep scopeLevel: 'deployment'")
	}
	if strings.Contains(nodesPage, "全部署") {
		t.Error("web-src/pages/nodes.html still contains retired wording 全部署")
	}
}
