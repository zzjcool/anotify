package ws

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/store"
)

// TestNamespaceVarsForReadsPinnedRow 守住 #803 的派发面：卸载软删能力行只该拦住**新的触发解析**，
// 已启动任务派发时仍要拿到它 requires.values 点名的 ns 默认值（读的是任务钉住的那一行）。
func TestNamespaceVarsForReadsPinnedRow(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	cfg, err := e.db.GetNamespaceConfig(ctx, e.ns.ID)
	if err != nil {
		t.Fatalf("读命名空间配置: %v", err)
	}
	if _, err := e.db.PutNamespaceConfig(ctx, e.ns.ID, map[string]string{"API_TOKEN": "t-1", "UNUSED": "x"}, cfg.ResourceVersion); err != nil {
		t.Fatalf("写命名空间默认值: %v", err)
	}
	capability := e.capability(t, "analyze", "", false, nil, func(spec *artifact.Spec) {
		spec.Requires.Values = []string{"vars.API_TOKEN"}
	})
	task := e.pendingTask(t, capability)

	want := map[string]string{"API_TOKEN": "t-1"}
	if got := e.hub.namespaceVarsFor(ctx, task); !reflect.DeepEqual(got, want) {
		t.Fatalf("派发帧的 ns 默认值只该含 requires.values 点名的键，得到 %v", got)
	}

	if err := e.db.DeleteCapability(ctx, e.ns.ID, capability.Name, store.ResourceVersion(capability.ID, capability.ResourceVersion)); err != nil {
		t.Fatalf("软删能力行: %v", err)
	}
	if _, err := e.db.GetCapabilityByID(ctx, e.ns.ID, capability.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("软删后新触发解析不得再看到该行，得到 %v", err)
	}
	if got := e.hub.namespaceVarsFor(ctx, e.task(t, task.ID)); !reflect.DeepEqual(got, want) {
		t.Fatalf("软删后已启动任务仍须按钉住的行拿到 ns 默认值，得到 %v", got)
	}
}
