package decisions

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

const (
	contractFile       = "docs/contracts/v4/CONTRACT.md"
	minParsedDecisions = 5
)

var (
	decisionIDRE = regexp.MustCompile(`^V4-D[1-9][0-9]*$`)
	tableRowRE   = regexp.MustCompile(`^\|\s*(V4-D[0-9]+)\s*\|`)
	anchorRE     = regexp.MustCompile(`@decision\s+(V4-D[0-9]+)`)
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller 失败：定位不到测试文件")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

func indexSet(t *testing.T) map[string]bool {
	t.Helper()
	out := make(map[string]bool, len(Implementations)+len(NoCodeLanding))
	for id := range Implementations {
		out[id] = true
	}
	for id, reason := range NoCodeLanding {
		if out[id] {
			t.Fatalf("%s 同时登记在 Implementations 与 NoCodeLanding：它到底有没有代码落点？", id)
		}
		if strings.TrimSpace(reason) == "" {
			t.Fatalf("%s 登记在 NoCodeLanding 却没有理由：没有代码落点这件事必须写明为什么", id)
		}
		out[id] = true
	}
	return out
}

func contractIDs(t *testing.T, root string) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, contractFile))
	if err != nil {
		t.Fatalf("读不到决策索引的契约副本 %s：%v", contractFile, err)
	}
	seen := map[string]bool{}
	var ids []string
	for _, line := range strings.Split(string(body), "\n") {
		m := tableRowRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if seen[m[1]] {
			t.Fatalf("%s 的决策表重复登记 %s", contractFile, m[1])
		}
		seen[m[1]] = true
		ids = append(ids, m[1])
	}
	if len(ids) < minParsedDecisions {
		t.Fatalf("%s 的决策表只解析到 %d 条（下限 %d）：表格形状变了，还是探针路径过期？", contractFile, len(ids), minParsedDecisions)
	}
	sort.Strings(ids)
	return ids
}

func TestDecisionIndexMatchesContract(t *testing.T) {
	index := indexSet(t)
	doc := contractIDs(t, repoRoot(t))
	inDoc := make(map[string]bool, len(doc))
	for _, id := range doc {
		inDoc[id] = true
	}
	var missing, extra []string
	for _, id := range doc {
		if !index[id] {
			missing = append(missing, id)
		}
	}
	for id := range index {
		if !inDoc[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("决策索引与 %s 不是双向相等：文档有而索引没登记 %v；索引有而文档没有 %v", contractFile, missing, extra)
	}
}

func TestDecisionIDsAreWellFormed(t *testing.T) {
	for id := range indexSet(t) {
		if !decisionIDRE.MatchString(id) {
			t.Fatalf("决策号形状不是 V4-D<n>：%q", id)
		}
	}
}

func TestDecisionImplementationsCarryAnchor(t *testing.T) {
	root := repoRoot(t)
	for id, rel := range Implementations {
		body, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("%s 的执行者读不到：%s（%v）", id, rel, err)
		}
		anchor := regexp.MustCompile(`@decision\s+` + regexp.QuoteMeta(id) + `([^0-9]|$)`)
		if !anchor.Match(body) {
			t.Fatalf("%s 的执行者 %s 里没有 `@decision %s`：索引指着的文件已经不是决策落点，改映射或把锚点搬到新执行者", id, rel, id)
		}
	}
}

func TestDecisionAnchorsRoundTrip(t *testing.T) {
	root := repoRoot(t)
	index := indexSet(t)
	found := map[string][]string{}
	for _, dir := range []string{"internal", "cmd"} {
		walkErr := filepath.WalkDir(filepath.Join(root, dir), func(p string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(p, ".go") {
				return nil
			}
			body, readErr := os.ReadFile(p)
			if readErr != nil {
				return readErr
			}
			rel, relErr := filepath.Rel(root, p)
			if relErr != nil {
				return relErr
			}
			for _, m := range anchorRE.FindAllStringSubmatch(string(body), -1) {
				found[m[1]] = append(found[m[1]], rel)
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("扫 %s 里的 @decision 锚点失败：%v", dir, walkErr)
		}
	}
	if len(found) < len(Implementations) {
		t.Fatalf("全仓只找到 %d 个决策号的 @decision 锚点，而有代码落点的决策 %d 条：扫描面断了，别把这条当成通过", len(found), len(Implementations))
	}
	for id, files := range found {
		if !index[id] {
			t.Fatalf("@decision %s 出现在 %v，但索引里没有这个决策号：先登记再挂锚点", id, files)
		}
		if reason, ok := NoCodeLanding[id]; ok {
			t.Fatalf("@decision %s 出现在 %v，但索引把它登记成没有代码落点（%s）：把锚点删掉，或把它移进 Implementations", id, files, reason)
		}
	}
}

func TestDecisionV4D9ContractFreezesAuthzBoundaries(t *testing.T) {
	if AgentOperability != "V4-D9" {
		t.Fatalf("AgentOperability = %q, want V4-D9", AgentOperability)
	}
	body, err := os.ReadFile(filepath.Join(repoRoot(t), contractFile))
	if err != nil {
		t.Fatalf("读不到契约 %s：%v", contractFile, err)
	}
	var d7, d9 string
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "| "+PushDomainRetired+" |") {
			d7 = line
		}
		if strings.HasPrefix(line, "| "+AgentOperability+" |") {
			d9 = line
		}
	}
	if d7 == "" {
		t.Fatalf("%s 缺少 V4-D7 决策行", contractFile)
	}
	if d9 == "" {
		t.Fatalf("%s 缺少 V4-D9 决策行", contractFile)
	}
	for _, keep := range []string{"推送域整体退役", "唯一残留 scope 是 `notify:send`"} {
		if !strings.Contains(d7, keep) {
			t.Errorf("V4-D7 历史条文被改写，缺 %q", keep)
		}
	}
	for _, want := range []string{
		"扩展 V4-D7",
		"notify:send",
		"console:read",
		"console:write",
		"admin",
		"api_keys",
		"POST /v1/cli-auth/sessions",
		"node_service_account",
		"external",
		"CredentialProvider",
		"store.AuthorizeNamespace",
		"fail closed",
		"RequireAdmin",
		"adminSession",
		"nodeServiceAccount",
		"localTransport",
		"auth.AuditActor(ctx)",
		"local:<uid>",
		"node:<name>/<account>",
		"RBAC",
		"命名空间成员表",
		"多租户",
		"第六份 OpenAPI",
	} {
		if !strings.Contains(d9, want) {
			t.Errorf("V4-D9 契约条文缺关键冻结口径 %q", want)
		}
	}
}
