package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
)

// 本文件钉住 #628：回收判据的每个引用列都只 seek，稳态代价与任务行数脱钩。

// seedPurgeTask 直插一条引用 capID 的任务行（digest 写实，否则 tasks_resolved_pin_shape 会挡）。
func seedPurgeTask(t *testing.T, db *DB, nsID, capID, capName, trace string, now int64) string {
	t.Helper()
	id := NewTaskID()
	mustExec(t, db, `INSERT INTO tasks
	   (id, namespace_id, trace_id, capability_id, capability, version, digest,
	    phase, reported, created_at, finished_at)
	 VALUES (?,?,?,?,?,1,?,?,0,?,?)`,
		id, nsID, trace, capID, capName, "sha256:"+strings.Repeat("d", 64),
		TaskSucceeded, now-3600, now-3600)
	return id
}

// purgeSeedPinnedTombstones 造 n 个「已删、但仍被一条最近任务钉住」的版本（稳态轮次）。
func purgeSeedPinnedTombstones(t *testing.T, db *DB, nsID string, n int, now int64) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("purge-628-%03d", i)
		c := v4Cap(t, db, nsID, name, 1)
		if err := db.DeleteCapability(context.Background(), nsID, name,
			ResourceVersion(c.ID, c.ResourceVersion)); err != nil {
			t.Fatalf("delete tombstone %d: %v", i, err)
		}
		seedPurgeTask(t, db, nsID, c.ID, name, fmt.Sprintf("tr_purge_pin_%03d", i), now)
		ids = append(ids, c.ID)
	}
	return ids
}

func purgeSeedReceipts(t *testing.T, db *DB, nsID string, n int, now int64) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		id := newID("ins")
		mustExec(t, db, `INSERT INTO playbook_installs
		   (id, namespace_id, namespace_slug, playbook_id, playbook_slug, "values",
		    values_digest, receipt, source, created_at, release)
		   VALUES (?, ?, 'default', 'pb-purge-954', 'purge-954', '{}', ?, ?, 'purge-954', ?, 'r1')`,
			id, nsID, "sha256:"+strings.Repeat("f", 64),
			`{"created":{"capabilities":["purge-628-000@1"],"sources":[],"pinned":[]}}`,
			now-int64(i))
		ids = append(ids, id)
	}
	return ids
}

// 判据必须对三张表的 capability_id 走索引（migration 13）。
func TestPurgeDeletedCapabilitiesUsesIndexes(t *testing.T) {
	db, _ := newTestDBFile(t)
	nsID, _ := newTestNS(t, db)
	now := Now()

	live := v4Cap(t, db, nsID, "purge-628-live", 1)
	taskIDs := make([]string, 0, 400)
	for i := 0; i < 400; i++ {
		taskIDs = append(taskIDs, seedPurgeTask(t, db, nsID, live.ID, live.Name,
			fmt.Sprintf("tr_purge_live_%03d", i), now))
	}
	// attempt / manifest 也灌一些行：ANALYZE 之后计划才按真实基数选，不会是「空表随便挑」。
	mustExec(t, db, `INSERT INTO task_artifact_objects (id, created_at) VALUES ('obj-purge-628', ?)`, now)
	for _, id := range taskIDs[:200] {
		mustExec(t, db, `INSERT INTO task_attempts (task_id, attempt, node_id, capability_id)
		   VALUES (?, 1, 'node-purge-628', ?)`, id, live.ID)
		mustExec(t, db, `INSERT INTO task_artifact_manifests
		   (task_id, attempt, namespace_id, capability_id, path, sha256, size, object_id,
		    published_at, expires_at)
		   VALUES (?, 1, ?, ?, 'out.txt', ?, 1, 'obj-purge-628', ?, ?)`,
			id, nsID, live.ID, "sha256:"+strings.Repeat("e", 64), now, now+86400)
	}
	// 候选集非空（tombstone 仍被任务钉住），否则这条判据在空集上怎么写都「很快」。
	tombs := purgeSeedPinnedTombstones(t, db, nsID, 3, now)
	receipts := purgeSeedReceipts(t, db, nsID, 200, now)
	for i, id := range tombs {
		mustExec(t, db, `UPDATE capability_versions SET installed_from = ? WHERE id = ?`, receipts[i], id)
	}

	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	plan := strings.Join(explainQueryPlan(t, db, purgeDeletedCapabilitiesCandidateSQL(), DefaultRetentionBatch), "\n")
	t.Logf("EXPLAIN QUERY PLAN（能力 tombstone 回收候选集）:\n%s", plan)

	// 回执保护必须按主键 seek（#954）：SCAN p 就是「每条回执的 json_tree 展开一遍」的入口。
	for _, scan := range []string{"SCAN t", "SCAN a", "SCAN m", "SCAN p"} {
		if strings.Contains(plan, scan) {
			t.Errorf("候选集出现 `%s`（引用列全表扫）：代价 = 引用行数 × tombstone 数，与删了几行无关\n%s", scan, plan)
		}
	}
	if !strings.Contains(plan, "SEARCH p") {
		t.Errorf("回执保护没有走索引 seek：tombstone 被活着的回执永久钉死（#954）:\n%s", plan)
	}
	for _, idx := range []string{
		"idx_tasks_capability_id",
		"idx_task_attempts_capability",
		"idx_task_artifact_manifests_capability",
	} {
		if !strings.Contains(plan, idx) {
			t.Errorf("候选集没有走 %s（migration 13 的索引没被用上）:\n%s", idx, plan)
		}
	}

	handOver := strings.Join(explainQueryPlan(t, db,
		purgeHandOverDeploymentsSQL+purgeDeletedCapabilitiesCandidateSQL()+`)`,
		DeploymentApplied, DefaultRetentionBatch), "\n")
	t.Logf("EXPLAIN QUERY PLAN（回收前的部署行移交）:\n%s", handOver)
	for _, want := range []string{"SEARCH deployments USING INDEX idx_deploy_capability", "idx_cap_live_digest"} {
		if !strings.Contains(handOver, want) {
			t.Errorf("部署行移交没有走 %s（回收轮次会全表扫 deployments）:\n%s", want, handOver)
		}
	}
	if strings.Contains(handOver, "SCAN deployments") {
		t.Errorf("部署行移交全表扫 deployments:\n%s", handOver)
	}

	// ON DELETE RESTRICT 的父行检查同样要 seek（真删时才有的第二份代价）。
	fkPlan := strings.Join(explainQueryPlan(t, db, `SELECT 1 FROM tasks WHERE capability_id = ?`, live.ID), "\n")
	t.Logf("EXPLAIN QUERY PLAN（tasks.capability_id 外键 RESTRICT 检查）:\n%s", fkPlan)
	if !strings.Contains(fkPlan, "idx_tasks_capability_id") {
		t.Errorf("外键 RESTRICT 检查没有走 idx_tasks_capability_id:\n%s", fkPlan)
	}

	// 这里测的必须是生产语句：DELETE 字面量只允许出现在候选集函数一处。
	src, err := os.ReadFile("retention.go")
	if err != nil {
		t.Fatalf("read retention.go: %v", err)
	}
	if got := strings.Count(compactSQL(string(src)), "delete from capability_versions where id in ("); got != 1 {
		t.Fatalf("retention.go 有 %d 处 `DELETE FROM capability_versions` 字面量，want 1（生产语句只能从 purgeDeletedCapabilitiesCandidateSQL() 拼出来）", got)
	}
	if got := strings.Count(string(src), "purgeDeletedCapabilitiesCandidateSQL()"); got != 3 {
		t.Fatalf("purgeDeletedCapabilitiesCandidateSQL() 出现 %d 次，want 3（定义 + 移交 + DELETE 各一处）", got)
	}
}

// 稳态（没有可删的 tombstone）持锁时长与任务行数脱钩：报告里 50k 是 380ms、150k 是 3.3s。
func TestPurgeDeletedCapabilitiesSteadyStateCost(t *testing.T) {
	db, _ := newTestDBFile(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	now := Now()

	live := v4Cap(t, db, nsID, "purge-cost-628", 1)
	const taskRows = 60_000
	seedRetentionTasks(t, db, nsID, live, taskRows, now-2*86400) // 最近 2 天内完成：一条都不过期
	const tombs = 100
	purgeSeedPinnedTombstones(t, db, nsID, tombs, now)
	purgeSeedReceipts(t, db, nsID, 200, now)
	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	start := time.Now()
	n, err := db.PurgeDeletedCapabilities(ctx, DefaultRetentionBatch)
	took := time.Since(start)
	t.Logf("%d 任务 + %d 个被任务钉住的 tombstone：PurgeDeletedCapabilities deleted=%d took=%v",
		taskRows, tombs, n, took)
	if err != nil {
		t.Fatalf("purge deleted capability: %v", err)
	}
	if n != 0 {
		t.Fatalf("删了 %d 行，期望 0（每个 tombstone 都还被一条任务钉住）", n)
	}
	if took > 150*time.Millisecond {
		t.Fatalf("稳态回收耗时 %v（>150ms）：判据又退回全表扫，写锁会被持住（#628）", took)
	}
	if got := countRows(t, db, "capability_versions"); got != tombs+1 {
		t.Fatalf("capability_versions 行数 = %d, want %d（tombstone 都该留着）", got, tombs+1)
	}
}

func TestPurgeDeletedCapabilitiesEndsUninstallPins(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	nsGone, _ := newTestNS(t, db)
	pbCreate(t, db, nsGone, "purge-954-gone", pbPinnedBundle("purge-954-gone"))
	if _, err := db.InstallPlaybook(ctx, nsGone, "purge-954-gone", "blue", pbValues("gone"), false); err != nil {
		t.Fatalf("install gone: %v", err)
	}
	rows, err := db.Query(`SELECT id FROM capability_versions WHERE namespace_id = ? AND deleted_at IS NULL`, nsGone)
	if err != nil {
		t.Fatalf("list installed capabilities: %v", err)
	}
	capIDs := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan installed capability: %v", err)
		}
		capIDs = append(capIDs, id)
	}
	rows.Close()
	if len(capIDs) == 0 {
		t.Fatal("包里没有装出能力行")
	}
	node := v4Node(t, db, "purge-954-node", 0)
	for _, id := range capIDs {
		if _, err := db.CreateDeployments(ctx, nsGone, id, "", []string{node.ID}); err != nil {
			t.Fatalf("deploy %s: %v", id, err)
		}
	}
	if _, err := db.UninstallPlaybookRelease(ctx, nsGone, "purge-954-gone", "blue", ""); err != nil {
		t.Fatalf("uninstall: %v", err)
	}

	nsLive, _ := newTestNS(t, db)
	pbCreate(t, db, nsLive, "purge-954-live", pbPinnedBundle("purge-954-live"))
	if _, err := db.InstallPlaybook(ctx, nsLive, "purge-954-live", "blue", pbValues("live"), false); err != nil {
		t.Fatalf("install live: %v", err)
	}
	var liveID string
	var liveRV int64
	if err := db.QueryRow(`SELECT id, resource_version FROM capability_versions
	   WHERE namespace_id = ? AND name = 'live-gate' AND deleted_at IS NULL`, nsLive).Scan(&liveID, &liveRV); err != nil {
		t.Fatalf("read live capability: %v", err)
	}
	if err := db.DeleteCapability(ctx, nsLive, "live-gate", ResourceVersion(liveID, liveRV)); err != nil {
		t.Fatalf("delete live-installed capability: %v", err)
	}

	n, err := db.PurgeDeletedCapabilities(ctx, DefaultRetentionBatch)
	if err != nil {
		t.Fatalf("purge deleted capability: %v", err)
	}
	if n != int64(len(capIDs)) {
		t.Fatalf("回收 %d 行，want %d（已卸载 release 的墓碑；未卸载安装钉住的那一行不算）", n, len(capIDs))
	}
	if got := countRows(t, db, "deployments"); got != 0 {
		t.Fatalf("deployments 残留 %d 行：能力行被回收后应随 ON DELETE CASCADE 一起走", got)
	}
	var liveRows int
	if err := db.QueryRow(`SELECT count(*) FROM capability_versions WHERE id = ? AND deleted_at IS NOT NULL`, liveID).Scan(&liveRows); err != nil {
		t.Fatalf("count live tombstone: %v", err)
	}
	if liveRows != 1 {
		t.Fatalf("未卸载的安装应继续钉住它装出的墓碑 %s", liveID)
	}
}

func purgeInstallLive(t *testing.T, db *DB, nsID, slug, project string) []*CapabilityVersion {
	t.Helper()
	ctx := context.Background()
	if _, err := db.InstallPlaybook(ctx, nsID, slug, "blue", pbValues(project), false); err != nil {
		t.Fatalf("install %s: %v", slug, err)
	}
	caps, err := db.ListCapabilities(ctx, nsID)
	if err != nil {
		t.Fatalf("list live capabilities: %v", err)
	}
	if len(caps) == 0 {
		t.Fatalf("包 %s 没有装出能力行", slug)
	}
	return caps
}

func purgeDeployApplied(t *testing.T, db *DB, nsID, nodeID string, caps []*CapabilityVersion) {
	t.Helper()
	ctx := context.Background()
	for _, c := range caps {
		if _, err := db.CreateDeployments(ctx, nsID, c.ID, "", []string{nodeID}); err != nil {
			t.Fatalf("deploy %s: %v", c.Name, err)
		}
		mustExec(t, db, `UPDATE deployments SET state = ? WHERE node_id = ? AND capability_id = ?`,
			DeploymentApplied, nodeID, c.ID)
	}
}

func TestPurgeDeletedCapabilitiesKeepsEligibilityAfterReinstall(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	node := v4Node(t, db, "purge-954-reinstall-node", 1)
	const slug = "purge-954-reinstall"
	pbCreate(t, db, nsID, slug, pbPinnedBundle(slug))

	old := purgeInstallLive(t, db, nsID, slug, "demo")
	purgeDeployApplied(t, db, nsID, node.ID, old)
	for _, c := range old {
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil || len(eligible) != 1 {
			t.Fatalf("部署后 %s 应可派发：eligible=%d reasons=%v err=%v", c.Name, len(eligible), reasons, err)
		}
	}
	if _, err := db.UninstallPlaybookRelease(ctx, nsID, slug, "blue", ""); err != nil {
		t.Fatalf("uninstall: %v", err)
	}

	live := purgeInstallLive(t, db, nsID, slug, "demo")
	if len(live) != len(old) {
		t.Fatalf("重装后 live 能力 %d 行，want %d", len(live), len(old))
	}
	digests := map[string]string{}
	for i, c := range live {
		if c.ID == old[i].ID {
			t.Fatalf("重装复用了墓碑行 %s（用例前提是重铸新行）", c.ID)
		}
		if c.Digest != old[i].Digest {
			t.Fatalf("重装 %s 的 digest %s != 原 %s（用例前提是同内容重装）", c.Name, c.Digest, old[i].Digest)
		}
		digests[c.ID] = c.Digest
	}

	n, err := db.PurgeDeletedCapabilities(ctx, DefaultRetentionBatch)
	if err != nil {
		t.Fatalf("purge deleted capability: %v", err)
	}
	if n != int64(len(old)) {
		t.Fatalf("回收 %d 行，want %d（已卸载 + 已重装的墓碑）", n, len(old))
	}

	for _, c := range live {
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil {
			t.Fatalf("重装 + 回收后读 %s 的派发资格: %v", c.Name, err)
		}
		if len(eligible) != 1 {
			t.Fatalf("重装 + 回收后 %s 掉了派发资格：eligible=%d reasons=%v（同 digest 的 applied 行应转给 live 行，#954）",
				c.Name, len(eligible), reasons)
		}
	}
	rows, err := db.Query(`SELECT node_id, capability_id, state FROM deployments`)
	if err != nil {
		t.Fatalf("read deployments: %v", err)
	}
	moved := map[string]string{}
	for rows.Next() {
		var nodeID, capID, state string
		if err := rows.Scan(&nodeID, &capID, &state); err != nil {
			rows.Close()
			t.Fatalf("scan deployment: %v", err)
		}
		if nodeID != node.ID || state != DeploymentApplied {
			rows.Close()
			t.Fatalf("deployments 残留行 (%s,%s,%s)：applied 行应转给 live 行、节点与状态不变", nodeID, capID, state)
		}
		if _, ok := digests[capID]; !ok {
			rows.Close()
			t.Fatalf("deployments 指向 %s：既不是 live 行也不该在回收后存在", capID)
		}
		moved[capID] = state
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate deployments: %v", err)
	}
	rows.Close()
	if len(moved) != len(live) {
		t.Fatalf("转给 live 行的部署行 %d 条，want %d（每台节点 × 每个 live 能力）", len(moved), len(live))
	}
}

func TestPurgeDeletedCapabilitiesDropsEligibilityWhenDigestChanged(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	node := v4Node(t, db, "purge-954-changed-node", 1)
	const slug = "purge-954-changed"
	pbCreate(t, db, nsID, slug, pbPinnedBundle(slug))

	old := purgeInstallLive(t, db, nsID, slug, "demo")
	purgeDeployApplied(t, db, nsID, node.ID, old)
	if _, err := db.UninstallPlaybookRelease(ctx, nsID, slug, "blue", ""); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	live := purgeInstallLive(t, db, nsID, slug, "prod")
	for i, c := range live {
		if c.Digest == old[i].Digest {
			t.Fatalf("用例前提不成立：换 values 后 %s 的 digest 没变", c.Name)
		}
	}

	n, err := db.PurgeDeletedCapabilities(ctx, DefaultRetentionBatch)
	if err != nil {
		t.Fatalf("purge deleted capability: %v", err)
	}
	if n != int64(len(old)) {
		t.Fatalf("回收 %d 行，want %d", n, len(old))
	}
	if got := countRows(t, db, "deployments"); got != 0 {
		t.Fatalf("deployments 残留 %d 行：digest 变了就没有可转的 live 行，行随墓碑走", got)
	}
	for _, c := range live {
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil {
			t.Fatalf("read eligibility for %s: %v", c.Name, err)
		}
		if len(eligible) != 0 || reasons[node.ID] != protocol.ConditionReasonNotDeployed {
			t.Fatalf("%s 换了 digest 仍是 eligible=%d reasons=%v，want NotDeployed（必须人工再 deploy）",
				c.Name, len(eligible), reasons)
		}
	}
	purgeDeployApplied(t, db, nsID, node.ID, live)
	for _, c := range live {
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil || len(eligible) != 1 {
			t.Fatalf("人工 deploy 后 %s 未恢复派发：eligible=%d reasons=%v err=%v", c.Name, len(eligible), reasons, err)
		}
	}
}

func TestPurgeDeletedCapabilitiesPurgedBeforeReinstallNeedsDeploy(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	node := v4Node(t, db, "purge-954-purged-first-node", 1)
	const slug = "purge-954-purged-first"
	pbCreate(t, db, nsID, slug, pbPinnedBundle(slug))

	old := purgeInstallLive(t, db, nsID, slug, "demo")
	purgeDeployApplied(t, db, nsID, node.ID, old)
	if _, err := db.UninstallPlaybookRelease(ctx, nsID, slug, "blue", ""); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	n, err := db.PurgeDeletedCapabilities(ctx, DefaultRetentionBatch)
	if err != nil {
		t.Fatalf("purge between uninstall and reinstall: %v", err)
	}
	if n != int64(len(old)) {
		t.Fatalf("回收 %d 行，want %d（卸载后已没有同 digest 的 live 行可接收 applied 部署行）", n, len(old))
	}
	if got := countRows(t, db, "deployments"); got != 0 {
		t.Fatalf("deployments 残留 %d 行：回收先于重装时 applied 行随墓碑 CASCADE", got)
	}

	live := purgeInstallLive(t, db, nsID, slug, "demo")
	for i, c := range live {
		if c.Digest != old[i].Digest {
			t.Fatalf("重装 %s 的 digest %s != 原 %s（用例前提是同内容重装）", c.Name, c.Digest, old[i].Digest)
		}
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil {
			t.Fatalf("read eligibility for %s: %v", c.Name, err)
		}
		if len(eligible) != 0 || reasons[node.ID] != protocol.ConditionReasonNotDeployed {
			t.Fatalf("「卸载 → 回收 → 重装」后 %s 仍 eligible=%d reasons=%v，want NotDeployed（#954 已知边界：等同于方案 ②）",
				c.Name, len(eligible), reasons)
		}
	}
	purgeDeployApplied(t, db, nsID, node.ID, live)
	for _, c := range live {
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil || len(eligible) != 1 {
			t.Fatalf("重新 deploy 后 %s 未恢复派发：eligible=%d reasons=%v err=%v", c.Name, len(eligible), reasons, err)
		}
	}
}

func TestPurgeDeletedCapabilitiesKeepsLiveRowOnDigestConflict(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	node := v4Node(t, db, "purge-954-conflict-node", 1)
	const slug = "purge-954-conflict"
	pbCreate(t, db, nsID, slug, pbPinnedBundle(slug))

	old := purgeInstallLive(t, db, nsID, slug, "demo")
	purgeDeployApplied(t, db, nsID, node.ID, old)
	if _, err := db.UninstallPlaybookRelease(ctx, nsID, slug, "blue", ""); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	live := purgeInstallLive(t, db, nsID, slug, "demo")
	liveIDs := map[string]bool{}
	for i, c := range live {
		if c.Digest != old[i].Digest {
			t.Fatalf("用例前提不成立：同 values 重装后 %s 的 digest %s != %s", c.Name, c.Digest, old[i].Digest)
		}
		liveIDs[c.ID] = true
		if _, err := db.CreateDeployments(ctx, nsID, c.ID, "", []string{node.ID}); err != nil {
			t.Fatalf("create conflicting deployment for %s: %v", c.Name, err)
		}
		mustExec(t, db, `UPDATE deployments SET state = ? WHERE node_id = ? AND capability_id = ?`,
			DeploymentFailed, node.ID, c.ID)
	}

	n, err := db.PurgeDeletedCapabilities(ctx, DefaultRetentionBatch)
	if err != nil {
		t.Fatalf("回收时 live 行上已有同节点同 digest 的行（唯一键冲突）必须被 OR IGNORE 吃掉，得 %v", err)
	}
	if n != int64(len(old)) {
		t.Fatalf("回收 %d 行，want %d（唯一键冲突不阻止墓碑回收）", n, len(old))
	}
	if got := countRows(t, db, "deployments"); got != int64(len(live)) {
		t.Fatalf("deployments 行数 = %d，want %d（live 行上的 failed 行保留，旧 applied 行随墓碑 CASCADE）", got, len(live))
	}
	rows, err := db.Query(`SELECT capability_id, state FROM deployments WHERE node_id = ?`, node.ID)
	if err != nil {
		t.Fatalf("read deployments: %v", err)
	}
	kept := map[string]string{}
	for rows.Next() {
		var capID, state string
		if err := rows.Scan(&capID, &state); err != nil {
			rows.Close()
			t.Fatalf("scan deployment: %v", err)
		}
		kept[capID] = state
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate deployments: %v", err)
	}
	rows.Close()
	for capID, state := range kept {
		if !liveIDs[capID] {
			t.Fatalf("deployments 指向 %s：既不是 live 行也不该在回收后存在", capID)
		}
		if state != DeploymentFailed {
			t.Fatalf("live 行 %s 上的部署行状态 = %s，want %s（较新的 failed 结论优先，旧 applied 行不覆盖它）",
				capID, state, DeploymentFailed)
		}
	}
	for _, c := range live {
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil {
			t.Fatalf("read eligibility for %s: %v", c.Name, err)
		}
		if len(eligible) != 0 || reasons[node.ID] != protocol.ConditionReasonNotDeployed {
			t.Fatalf("%s 的 failed 行不该给出派发资格：eligible=%d reasons=%v", c.Name, len(eligible), reasons)
		}
	}
	mustExec(t, db, `UPDATE deployments SET state = ? WHERE node_id = ?`, DeploymentApplied, node.ID)
	for _, c := range live {
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil || len(eligible) != 1 {
			t.Fatalf("重新 deploy 后 %s 未恢复派发：eligible=%d reasons=%v err=%v", c.Name, len(eligible), reasons, err)
		}
	}
}

func TestPurgeDeletedCapabilitiesHandOverStaysInNamespace(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsGone, _ := newTestNS(t, db)
	nsKeep, _ := newTestNS(t, db)
	node := v4Node(t, db, "purge-954-xns-node", 1)
	const slug = "purge-954-xns"
	pbCreate(t, db, nsGone, slug, pbPinnedBundle(slug))
	pbCreate(t, db, nsKeep, slug, pbPinnedBundle(slug))

	gone := purgeInstallLive(t, db, nsGone, slug, "demo")
	purgeDeployApplied(t, db, nsGone, node.ID, gone)
	if _, err := db.UninstallPlaybookRelease(ctx, nsGone, slug, "blue", ""); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	keep := purgeInstallLive(t, db, nsKeep, slug, "demo")
	if len(keep) != len(gone) {
		t.Fatalf("两个命名空间装出的能力 %d != %d", len(keep), len(gone))
	}
	for i := range keep {
		if keep[i].Digest != gone[i].Digest {
			t.Fatalf("%s 跨命名空间的 digest 不同（%s != %s）：用例前提是同一份内容", keep[i].Name, keep[i].Digest, gone[i].Digest)
		}
	}

	if _, err := db.PurgeDeletedCapabilities(ctx, DefaultRetentionBatch); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if got := countRows(t, db, "deployments"); got != 0 {
		t.Fatalf("deployments 残留 %d 行：%s 的部署行不得转给 %s 的同 digest 行（命名空间是授权维度）", got, nsGone, nsKeep)
	}
}

func TestPurgeDeletedCapabilitiesHandsOverAcrossTwoTombstones(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	node := v4Node(t, db, "purge-954-twice-node", 1)
	const slug = "purge-954-twice"
	pbCreate(t, db, nsID, slug, pbPinnedBundle(slug))

	gen1 := purgeInstallLive(t, db, nsID, slug, "demo")
	purgeDeployApplied(t, db, nsID, node.ID, gen1)
	if _, err := db.UninstallPlaybookRelease(ctx, nsID, slug, "blue", ""); err != nil {
		t.Fatalf("uninstall 1: %v", err)
	}
	gen2 := purgeInstallLive(t, db, nsID, slug, "demo")
	purgeDeployApplied(t, db, nsID, node.ID, gen2)
	if _, err := db.UninstallPlaybookRelease(ctx, nsID, slug, "blue", ""); err != nil {
		t.Fatalf("uninstall 2: %v", err)
	}
	live := purgeInstallLive(t, db, nsID, slug, "demo")
	liveIDs := map[string]bool{}
	for _, c := range live {
		liveIDs[c.ID] = true
	}

	n, err := db.PurgeDeletedCapabilities(ctx, DefaultRetentionBatch)
	if err != nil {
		t.Fatalf("同一 digest 的两个墓碑共用一条 live 行时必须由 OR IGNORE 吃掉唯一键冲突，得 %v", err)
	}
	if want := int64(len(gen1) + len(gen2)); n != want {
		t.Fatalf("回收 %d 行，want %d", n, want)
	}
	if got, want := countRows(t, db, "deployments"), int64(len(live)); got != want {
		t.Fatalf("deployments 行数 = %d，want %d（每个 live 能力一行 applied，重复的那条随墓碑走）", got, want)
	}
	rows, err := db.Query(`SELECT capability_id, node_id, state FROM deployments`)
	if err != nil {
		t.Fatalf("read deployments: %v", err)
	}
	for rows.Next() {
		var capID, nodeID, state string
		if err := rows.Scan(&capID, &nodeID, &state); err != nil {
			rows.Close()
			t.Fatalf("scan deployment: %v", err)
		}
		if !liveIDs[capID] || nodeID != node.ID || state != DeploymentApplied {
			rows.Close()
			t.Fatalf("残留部署行 (%s,%s,%s)：应只剩 live 行上的 applied 行", capID, nodeID, state)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate deployments: %v", err)
	}
	rows.Close()
	for _, c := range live {
		eligible, reasons, err := db.EligibleNodes(ctx, nsID, c.Spec, c.Digest)
		if err != nil || len(eligible) != 1 {
			t.Fatalf("两轮安装卸载后重装 + 回收，%s 掉了派发资格：eligible=%d reasons=%v err=%v", c.Name, len(eligible), reasons, err)
		}
	}
}
