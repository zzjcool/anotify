package store


import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/playbook"
)

// pbSharedDirFiles 造一个「并发 2 + 脚本 cd 进节点目录」的包 —— #737 的形状。
func pbSharedDirFiles(slug string) map[string]string {
	return map[string]string{
		"playbook.yaml": pbEntry(slug, 1, []string{"capabilities/shared.yaml"}, nil),
		"capabilities/shared.yaml": `apiVersion: anotify/v1
kind: Capability
metadata:
  name: '{{values.project}}-shared'
spec:
  params: {type: object}
  next: []
  concurrency: {maxPerNode: 2}
  requires: {values: [vars.REPO_DIR]}
  run:
    entrypoint: run.sh
    env:
      REPO_DIR:
        valueFrom:
          fieldRef: {fieldPath: vars.REPO_DIR}
    files:
      run.sh: |
        #!/bin/sh
        repo_dir=${REPO_DIR:?没配 REPO_DIR}
        cd "$repo_dir"
`,
	}
}

func TestPublishRejectsSharedDirConcurrency(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)

	_, err := db.CreatePlaybook(ctx, nsID, "shared-pkg", pbSharedDirFiles("shared-pkg"), "")
	var pbErr *playbook.Error
	if !errors.As(err, &pbErr) || pbErr.Code != playbook.CodeInvalidPlaybook {
		t.Fatalf("发布期应以 playbook_invalid 拒绝，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "maxPerNode") {
		t.Fatalf("错误文本要指到 maxPerNode：%v", err)
	}

	files := pbSharedDirFiles("shared-pkg")
	files["capabilities/shared.yaml"] = strings.Replace(files["capabilities/shared.yaml"],
		"concurrency: {maxPerNode: 2}", "concurrency: {maxPerNode: 1}", 1)
	if _, err := db.CreatePlaybook(ctx, nsID, "shared-pkg", files, ""); err != nil {
		t.Fatalf("并发改 1 应当可以发布：%v", err)
	}
}

func TestInstallFrozenPlaybookWithSharedDirConcurrency(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)

	files := pbSharedDirFiles("frozen-pkg")
	if _, err := db.Exec(`INSERT INTO playbooks (id, namespace_id, slug, name, version, files, resource_version, created_at, updated_at)
		VALUES ('pb_frozen_shared', ?, 'frozen-pkg', 'frozen-pkg', 1, ?, 1, 1, 1)`,
		nsID, mustJSON(t, files)); err != nil {
		t.Fatalf("insert frozen playbook: %v", err)
	}

	if _, err := db.RenderPlaybook(ctx, nsID, "frozen-pkg", "", pbValues("demo")); err != nil {
		t.Fatalf("render 冻结包不应被并发判据拦：%v", err)
	}
	if _, err := db.InstallPlaybook(ctx, nsID, "frozen-pkg", "", pbValues("demo"), true); err != nil {
		t.Fatalf("dryRun 冻结包不应被并发判据拦：%v", err)
	}
	if _, err := db.InstallPlaybook(ctx, nsID, "frozen-pkg", "", pbValues("demo"), false); err != nil {
		t.Fatalf("install 冻结包不应被并发判据拦：%v", err)
	}
	got, err := db.GetCapability(ctx, nsID, "demo-shared", 1)
	if err != nil {
		t.Fatalf("get installed capability: %v", err)
	}
	if got.Spec.Concurrency.EffectiveMaxPerNode() != 2 {
		t.Fatalf("冻结正文被改写：maxPerNode=%d", got.Spec.Concurrency.EffectiveMaxPerNode())
	}
}
