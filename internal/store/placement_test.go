package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestValidateNodeTags(t *testing.T) {
	valid := [][]string{
		nil,
		{},
		{"gpu"},
		{"pool-a", "gpu", "zone-1"},
		{"a", strings.Repeat("b", 31)},
	}
	for _, tags := range valid {
		if err := ValidateNodeTags(tags); err != nil {
			t.Fatalf("ValidateNodeTags(%v) = %v, want nil", tags, err)
		}
	}
	many := make([]string, PlacementNodeTagMaxCount)
	for i := range many {
		many[i] = fmt.Sprintf("tag-%d", i)
	}
	if err := ValidateNodeTags(many); err != nil {
		t.Fatalf("16 个合法标签应通过: %v", err)
	}
	tooMany := append(append([]string{}, many...), "tag-extra")
	invalid := []struct {
		name string
		tags []string
	}{
		{"empty", []string{""}},
		{"blank", []string{"   "}},
		{"uppercase", []string{"GPU"}},
		{"overlong", []string{strings.Repeat("a", PlacementNodeTagMaxLen+1)}},
		{"illegal_char", []string{"gpu:1"}},
		{"leading_dash", []string{"-gpu"}},
		{"duplicate", []string{"gpu", "gpu"}},
		{"too_many", tooMany},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateNodeTags(tc.tags)
			if err == nil {
				t.Fatalf("ValidateNodeTags(%v) 应报错", tc.tags)
			}
			if !errors.Is(err, ErrConfigInvalid) {
				t.Fatalf("应包装 ErrConfigInvalid，实际 %v", err)
			}
			if !strings.Contains(err.Error(), "tags") {
				t.Fatalf("错误信息应指出 tags 字段: %v", err)
			}
		})
	}
}

func TestNodeWritesValidateTagsAndLegacyReadsTolerated(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	if _, err := db.CreateNode(ctx, &Node{Name: "bad-tags-node", Tags: []string{"BAD"}}); !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("CreateNode 非法标签应返回 ErrConfigInvalid，实际 %v", err)
	}
	if _, err := db.GetNodeByName(ctx, "bad-tags-node"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("非法标签不应落库，实际 %v", err)
	}

	n := v4Node(t, db, "legacy-tags-node", 0)
	if _, err := db.Exec(`UPDATE nodes SET tags = ? WHERE id = ?`, `["Bad Tag"]`, n.ID); err != nil {
		t.Fatalf("seed legacy invalid tags: %v", err)
	}
	legacy, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("读取旧非法标签不应失败: %v", err)
	}
	if !slices.Equal(legacy.Tags, []string{"Bad Tag"}) {
		t.Fatalf("旧标签应原样读出: %v", legacy.Tags)
	}
	if _, err := db.ListNodes(ctx); err != nil {
		t.Fatalf("ListNodes 不应因旧非法标签失败: %v", err)
	}

	_, err = db.UpdateNode(ctx, legacy.Name, NodePatch{Tags: &[]string{"also bad"}}, ResourceVersion(legacy.ID, legacy.ResourceVersion))
	if !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("UpdateNode 非法标签应返回 ErrConfigInvalid，实际 %v", err)
	}
	still, err := db.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatalf("get after rejected update: %v", err)
	}
	if !slices.Equal(still.Tags, []string{"Bad Tag"}) {
		t.Fatalf("被拒更新不得改动标签: %v", still.Tags)
	}

	updated, err := db.UpdateNode(ctx, still.Name, NodePatch{Vars: map[string]string{"FOO": "bar"}}, ResourceVersion(still.ID, still.ResourceVersion))
	if err != nil {
		t.Fatalf("只改 vars 不校验旧标签: %v", err)
	}
	if !slices.Equal(updated.Tags, []string{"Bad Tag"}) {
		t.Fatalf("只改 vars 应保留旧标签: %v", updated.Tags)
	}

	fixed, err := db.UpdateNode(ctx, updated.Name, NodePatch{Tags: &[]string{"gpu", "zone-1"}}, ResourceVersion(updated.ID, updated.ResourceVersion))
	if err != nil {
		t.Fatalf("合法标签更新失败: %v", err)
	}
	if !slices.Equal(fixed.Tags, []string{"gpu", "zone-1"}) {
		t.Fatalf("合法标签未写入: %v", fixed.Tags)
	}
}

func TestCapabilityPlacementCRUDAndCAS(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID := newTestExtraNS(t, db, "placement-crud")
	v4Cap(t, db, nsID, "place-crud", 1)

	def, err := db.GetCapabilityPlacement(ctx, nsID, "place-crud")
	if err != nil {
		t.Fatalf("default get: %v", err)
	}
	if def.Mode != PlacementModeManual || !slices.Equal(def.MatchTags, []string{}) || def.MatchTags == nil || def.ID != "" || def.ResourceVersion != 0 {
		t.Fatalf("默认放置规则应为 manual/[]/无行: %+v", def)
	}

	created, err := db.PutCapabilityPlacement(ctx, nsID, "place-crud", CapabilityPlacementSpec{
		Mode:      PlacementModeAuto,
		MatchTags: []string{" gpu ", "zone-1", "gpu"},
	}, "", "usr_alice")
	if err != nil {
		t.Fatalf("create placement: %v", err)
	}
	if created.ID == "" || created.Mode != PlacementModeAuto || !slices.Equal(created.MatchTags, []string{"gpu", "zone-1"}) || created.ResourceVersion != 1 || created.UpdatedBy != "usr_alice" || created.UpdatedAt == 0 {
		t.Fatalf("create 返回异常: %+v", created)
	}
	got, err := db.GetCapabilityPlacement(ctx, nsID, "place-crud")
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got.ID != created.ID || got.Mode != created.Mode || !slices.Equal(got.MatchTags, created.MatchTags) || got.ResourceVersion != created.ResourceVersion || got.UpdatedBy != created.UpdatedBy || got.UpdatedAt != created.UpdatedAt {
		t.Fatalf("往返不一致: created=%+v got=%+v", created, got)
	}

	_, err = db.PutCapabilityPlacement(ctx, nsID, "place-crud", CapabilityPlacementSpec{Mode: PlacementModeManual}, "", "usr_bob")
	if !errors.Is(err, ErrResourceVersionRequired) {
		t.Fatalf("更新缺 CAS 应 ErrResourceVersionRequired，实际 %v", err)
	}
	_, err = db.PutCapabilityPlacement(ctx, nsID, "place-crud", CapabilityPlacementSpec{Mode: PlacementModeManual}, ResourceVersion(created.ID, created.ResourceVersion+1), "usr_bob")
	var conflict *ResourceVersionConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("旧令牌应 ResourceVersionConflictError，实际 %v", err)
	}
	if conflict.CurrentResourceVersion != ResourceVersion(created.ID, created.ResourceVersion) {
		t.Fatalf("conflict current = %q", conflict.CurrentResourceVersion)
	}

	updated, err := db.PutCapabilityPlacement(ctx, nsID, "place-crud", CapabilityPlacementSpec{Mode: PlacementModeAuto, MatchTags: []string{"zone-1"}}, ResourceVersion(created.ID, created.ResourceVersion), "usr_bob")
	if err != nil {
		t.Fatalf("update placement: %v", err)
	}
	if updated.ID != created.ID || updated.ResourceVersion != 2 || updated.UpdatedBy != "usr_bob" || !slices.Equal(updated.MatchTags, []string{"zone-1"}) {
		t.Fatalf("update 返回异常: %+v", updated)
	}

	_, err = db.PutCapabilityPlacement(ctx, nsID, "place-crud", CapabilityPlacementSpec{Mode: PlacementModeManual, MatchTags: []string{"gpu"}}, ResourceVersion(updated.ID, updated.ResourceVersion), "usr_bob")
	if !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("manual 带 matchTags 应 ErrConfigInvalid，实际 %v", err)
	}
	manual, err := db.PutCapabilityPlacement(ctx, nsID, "place-crud", CapabilityPlacementSpec{Mode: PlacementModeManual, MatchTags: []string{}}, ResourceVersion(updated.ID, updated.ResourceVersion), "usr_carol")
	if err != nil {
		t.Fatalf("切回 manual: %v", err)
	}
	if manual.Mode != PlacementModeManual || manual.MatchTags == nil || len(manual.MatchTags) != 0 || manual.ResourceVersion != 3 || manual.UpdatedBy != "usr_carol" {
		t.Fatalf("manual 结果异常: %+v", manual)
	}

	badSpecs := []CapabilityPlacementSpec{
		{Mode: "bogus"},
		{Mode: PlacementModeAuto, MatchTags: []string{"BAD"}},
		{Mode: PlacementModeAuto, MatchTags: []string{strings.Repeat("a", PlacementMatchTagMaxLen+1)}},
		{Mode: PlacementModeAuto, MatchTags: []string{""}},
		{Mode: PlacementModeAuto, MatchTags: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p", "q"}},
	}
	for _, spec := range badSpecs {
		if _, err := db.PutCapabilityPlacement(ctx, nsID, "place-crud", spec, ResourceVersion(manual.ID, manual.ResourceVersion), "usr_carol"); !errors.Is(err, ErrConfigInvalid) {
			t.Fatalf("spec %+v 应 ErrConfigInvalid，实际 %v", spec, err)
		}
	}
	afterBad, err := db.GetCapabilityPlacement(ctx, nsID, "place-crud")
	if err != nil {
		t.Fatalf("get after bad specs: %v", err)
	}
	if afterBad.ResourceVersion != manual.ResourceVersion || afterBad.Mode != PlacementModeManual {
		t.Fatalf("校验失败的写不得改行: %+v", afterBad)
	}

	if _, err := db.GetCapabilityPlacement(ctx, nsID, "missing-cap"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知能力 get 应 ErrNotFound，实际 %v", err)
	}
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "missing-cap", CapabilityPlacementSpec{Mode: PlacementModeAuto}, "", "usr"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知能力 put 应 ErrNotFound，实际 %v", err)
	}

	v4Cap(t, db, nsID, "place-conflict", 1)
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "place-conflict", CapabilityPlacementSpec{Mode: PlacementModeAuto}, ResourceVersion("other", 1), "usr"); !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("无行带 CAS 应冲突，实际 %v", err)
	}
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "place-conflict", CapabilityPlacementSpec{Mode: PlacementModeAuto}, "not-a-token", "usr"); !errors.Is(err, ErrResourceVersionInvalid) {
		t.Fatalf("无行带坏令牌应 ErrResourceVersionInvalid，实际 %v", err)
	}
	pc, err := db.GetCapabilityPlacement(ctx, nsID, "place-conflict")
	if err != nil {
		t.Fatalf("get conflict default: %v", err)
	}
	if pc.ID != "" || pc.ResourceVersion != 0 || pc.Mode != PlacementModeManual {
		t.Fatalf("冲突后不应落行: %+v", pc)
	}
}

func TestCapabilityPlacementPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "placement.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	nsID := newTestExtraNS(t, db, "placement-reopen")
	v4Cap(t, db, nsID, "reopen-cap", 1)
	created, err := db.PutCapabilityPlacement(ctx, nsID, "reopen-cap", CapabilityPlacementSpec{Mode: PlacementModeAuto, MatchTags: []string{"gpu", "zone-1"}}, "", "usr_alice")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.GetCapabilityPlacement(ctx, nsID, "reopen-cap")
	if err != nil {
		t.Fatalf("get after reopen: %v", err)
	}
	if got.ID != created.ID || got.Mode != created.Mode || !slices.Equal(got.MatchTags, created.MatchTags) || got.ResourceVersion != created.ResourceVersion || got.UpdatedBy != created.UpdatedBy {
		t.Fatalf("重开后不一致: created=%+v got=%+v", created, got)
	}
}

func TestMigration40UpgradesOldDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migrate40.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	nsID := newTestExtraNS(t, db, "migrate40")
	v4Cap(t, db, nsID, "migrate40-cap", 1)
	if _, err := db.Exec(`DROP TABLE capability_placements`); err != nil {
		t.Fatalf("drop placement table: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM schema_version WHERE version >= 40`); err != nil {
		t.Fatalf("delete ledger 40+: %v", err)
	}
	if v, err := db.SchemaVersion(); err != nil || v != 39 {
		t.Fatalf("回退后的版本 = %d, %v; want 39", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen old db: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if v, err := reopened.SchemaVersion(); err != nil || v != 41 {
		t.Fatalf("迁移后版本 = %d, %v; want 41", v, err)
	}
	if !tableExists(t, reopened, "capability_placements") {
		t.Fatal("迁移 40 应建出 capability_placements 表")
	}
	p, err := reopened.GetCapabilityPlacement(ctx, nsID, "migrate40-cap")
	if err != nil {
		t.Fatalf("get after migration: %v", err)
	}
	if p.Mode != PlacementModeManual || !slices.Equal(p.MatchTags, []string{}) || p.ResourceVersion != 0 {
		t.Fatalf("迁移后存量能力默认 manual: %+v", p)
	}
}

func TestDeleteCapabilityClearsPlacement(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID := newTestExtraNS(t, db, "placement-delete")
	capRow := v4Cap(t, db, nsID, "delete-cap", 1)
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "delete-cap", CapabilityPlacementSpec{Mode: PlacementModeAuto, MatchTags: []string{"gpu"}}, "", "usr"); err != nil {
		t.Fatalf("put placement: %v", err)
	}
	if err := db.DeleteCapability(ctx, nsID, "delete-cap", ResourceVersion(capRow.ID, capRow.ResourceVersion)); err != nil {
		t.Fatalf("delete capability: %v", err)
	}
	if got := countRows(t, db, "capability_placements"); got != 0 {
		t.Fatalf("删除能力后 placement 行数 = %d, want 0", got)
	}
	if _, err := db.GetCapabilityPlacement(ctx, nsID, "delete-cap"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除能力后取 placement 应 ErrNotFound，实际 %v", err)
	}
	v4Cap(t, db, nsID, "delete-cap", 1)
	rebuilt, err := db.GetCapabilityPlacement(ctx, nsID, "delete-cap")
	if err != nil {
		t.Fatalf("同名重建后 get placement: %v", err)
	}
	if rebuilt.Mode != PlacementModeManual || !slices.Equal(rebuilt.MatchTags, []string{}) || rebuilt.ResourceVersion != 0 {
		t.Fatalf("同名重建应回到 manual: %+v", rebuilt)
	}
}

func TestPlaybookUninstallClearsPlacement(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	pbCreate(t, db, nsID, "place-pb", pbBundle("place-pb"))
	if _, err := db.InstallPlaybook(ctx, nsID, "place-pb", "blue", pbValues("demo"), false); err != nil {
		t.Fatalf("install playbook: %v", err)
	}
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "demo-review", CapabilityPlacementSpec{Mode: PlacementModeAuto, MatchTags: []string{"gpu"}}, "", "usr"); err != nil {
		t.Fatalf("put placement: %v", err)
	}
	if _, err := db.UninstallPlaybookRelease(ctx, nsID, "place-pb", "blue", ""); err != nil {
		t.Fatalf("uninstall playbook: %v", err)
	}
	if got := countRows(t, db, "capability_placements"); got != 0 {
		t.Fatalf("卸载后 placement 行数 = %d, want 0", got)
	}
	if _, err := db.GetCapabilityPlacement(ctx, nsID, "demo-review"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("卸载后取 placement 应 ErrNotFound，实际 %v", err)
	}
	if _, err := db.InstallPlaybook(ctx, nsID, "place-pb", "blue", pbValues("demo"), false); err != nil {
		t.Fatalf("reinstall playbook: %v", err)
	}
	rebuilt, err := db.GetCapabilityPlacement(ctx, nsID, "demo-review")
	if err != nil {
		t.Fatalf("重装后 get placement: %v", err)
	}
	if rebuilt.Mode != PlacementModeManual || !slices.Equal(rebuilt.MatchTags, []string{}) || rebuilt.ResourceVersion != 0 {
		t.Fatalf("重装后 placement 应回到 manual: %+v", rebuilt)
	}
}

func TestNamespaceDeleteCascadesPlacement(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	newTestNS(t, db)
	nsID := newTestExtraNS(t, db, "placement-ns-del")
	v4Cap(t, db, nsID, "ns-del-cap", 1)
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "ns-del-cap", CapabilityPlacementSpec{Mode: PlacementModeAuto, MatchTags: []string{"gpu"}}, "", "usr"); err != nil {
		t.Fatalf("put placement: %v", err)
	}
	ns, err := db.GetNamespace(ctx, nsID)
	if err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if err := db.DeleteNamespace(ctx, nsID, true, ns.ResourceVersion); err != nil {
		t.Fatalf("delete namespace: %v", err)
	}
	if got := countRows(t, db, "capability_placements"); got != 0 {
		t.Fatalf("删命名空间后 placement 行数 = %d, want 0", got)
	}
}

func TestPlacementStatusAutoAndManual(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID := newTestExtraNS(t, db, "placement-status")
	slug := "placement-status"
	capV1 := v4Cap(t, db, nsID, "status-cap", 1)
	mk := func(name, status string, tags, declared, authorized []string) *Node {
		t.Helper()
		n := &Node{Name: name, Status: status, Tags: tags, DeclaredNamespaces: declared}
		if _, err := db.CreateNode(ctx, n); err != nil {
			t.Fatalf("create node %s: %v", name, err)
		}
		putV4NodeCfg(t, db, n.ID, authorized, nil, nil)
		return n
	}
	deployedNode := mk("n-a-deployed", NodeStatusOnline, []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	staleNode := mk("n-b-stale", NodeStatusOnline, []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	pendingNode := mk("n-c-pending", NodeStatusOnline, []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	failedNode := mk("n-d-failed", NodeStatusOnline, []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	missingNode := mk("n-e-missing", NodeStatusOffline, []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	mk("n-f-mismatch", NodeStatusOnline, []string{"gpu"}, []string{"*"}, []string{"*"})
	drainNode := mk("n-g-draining", NodeStatusOnline, []string{}, []string{"other"}, []string{"other"})
	if _, err := db.SetNodeDraining(ctx, drainNode.ID, true, "test"); err != nil {
		t.Fatalf("drain: %v", err)
	}
	mk("n-h-undeclared", NodeStatusOnline, []string{"gpu"}, []string{"other"}, []string{"other"})
	mk("n-i-unauth", NodeStatusOnline, []string{"gpu"}, []string{"*"}, []string{"other"})
	mk("n-j-extra", NodeStatusOnline, []string{"gpu", "zone-1", "extra"}, []string{"*"}, []string{"*"})
	mk("n-k-explicit", NodeStatusOnline, []string{"zone-1", "gpu"}, []string{"*"}, []string{slug})

	deploy := func(cap *CapabilityVersion, node *Node, state, reason string) {
		t.Helper()
		rows, err := db.CreateDeployments(ctx, nsID, cap.ID, cap.Digest, []string{node.ID})
		if err != nil {
			t.Fatalf("create deployment %s: %v", node.Name, err)
		}
		var dep *Deployment
		for _, r := range rows {
			if r.NodeID == node.ID {
				dep = r
				break
			}
		}
		if dep == nil {
			t.Fatalf("deployment row for %s not returned", node.Name)
		}
		if state != DeploymentPending {
			if err := db.MarkDeployResult(ctx, nsID, dep.ID, state, reason); err != nil {
				t.Fatalf("mark deploy %s %s: %v", node.Name, state, err)
			}
		}
	}
	deploy(capV1, staleNode, DeploymentApplied, "")
	capV2 := v4Cap(t, db, nsID, "status-cap", 2)
	deploy(capV2, deployedNode, DeploymentApplied, "")
	deploy(capV2, pendingNode, DeploymentPending, "")
	deploy(capV2, failedNode, DeploymentFailed, "boom")

	status, err := db.PlacementStatus(ctx, nsID, "status-cap", CapabilityPlacementSpec{Mode: PlacementModeAuto, MatchTags: []string{"gpu", "zone-1"}})
	if err != nil {
		t.Fatalf("placement status: %v", err)
	}
	matchedWant := []struct {
		name   string
		online bool
		state  string
		count  int
	}{
		{"n-a-deployed", true, PlacementNodeStateDeployed, 2},
		{"n-b-stale", true, PlacementNodeStateStale, 2},
		{"n-c-pending", true, PlacementNodeStatePending, 2},
		{"n-d-failed", true, PlacementNodeStateFailed, 2},
		{"n-e-missing", false, PlacementNodeStateMissing, 2},
		{"n-j-extra", true, PlacementNodeStateMissing, 3},
		{"n-k-explicit", true, PlacementNodeStateMissing, 2},
	}
	if len(status.MatchedNodes) != len(matchedWant) {
		t.Fatalf("matchedNodes = %+v, want %d", status.MatchedNodes, len(matchedWant))
	}
	for i, want := range matchedWant {
		got := status.MatchedNodes[i]
		if got.Name != want.name || got.Online != want.online || got.State != want.state || len(got.Tags) != want.count || got.Tags == nil {
			t.Fatalf("matched[%d] = %+v, want name=%s online=%t state=%s tags=%d", i, got, want.name, want.online, want.state, want.count)
		}
	}
	if missingNode.Tags[0] != "gpu" || status.MatchedNodes[4].Tags[0] != "gpu" {
		t.Fatalf("offline node tags 不应丢失: %+v", status.MatchedNodes[4])
	}
	excludedWant := []struct {
		name    string
		reason  string
		missing []string
	}{
		{"n-f-mismatch", PlacementExcludedTagMismatch, []string{"zone-1"}},
		{"n-g-draining", PlacementExcludedDraining, []string{}},
		{"n-h-undeclared", PlacementExcludedNamespaceNotDeclared, []string{}},
		{"n-i-unauth", PlacementExcludedNamespaceUnauthorized, []string{}},
	}
	if len(status.ExcludedNodes) != len(excludedWant) {
		t.Fatalf("excludedNodes = %+v, want %d", status.ExcludedNodes, len(excludedWant))
	}
	for i, want := range excludedWant {
		got := status.ExcludedNodes[i]
		if got.Name != want.name || got.Reason != want.reason || !slices.Equal(got.MissingTags, want.missing) || got.MissingTags == nil {
			t.Fatalf("excluded[%d] = %+v, want %+v", i, got, want)
		}
	}

	manual, err := db.PlacementStatus(ctx, nsID, "status-cap", DefaultCapabilityPlacementSpec())
	if err != nil {
		t.Fatalf("manual status: %v", err)
	}
	if manual.MatchedNodes == nil || manual.ExcludedNodes == nil || len(manual.MatchedNodes) != 0 || len(manual.ExcludedNodes) != 0 {
		t.Fatalf("manual 模式应返回空 status: %+v", manual)
	}
	if _, err := db.PlacementStatus(ctx, nsID, "missing-cap", DefaultCapabilityPlacementSpec()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知能力 status 应 ErrNotFound，实际 %v", err)
	}
	if _, err := db.PlacementStatus(ctx, nsID, "status-cap", CapabilityPlacementSpec{Mode: "bad"}); !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("非法 spec status 应 ErrConfigInvalid，实际 %v", err)
	}
}
