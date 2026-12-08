package store

import (
	"context"
	"errors"
	"testing"
)

func TestCapabilityVisibilityMatrix(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)

	c := mkCap(nsID, "matrix-demo", 1, nil)
	c.DisplayName = "矩阵演示"
	if err := db.CreateCapability(ctx, c); err != nil {
		t.Fatalf("create capability: %v", err)
	}
	node := v4Node(t, db, "matrix-node", 0)
	deps, err := db.CreateDeployments(ctx, nsID, c.ID, c.Digest, []string{node.ID})
	if err != nil || len(deps) != 1 {
		t.Fatalf("create deployment: %v (%d 行)", err, len(deps))
	}
	dep := deps[0]

	presence := func(err error) (bool, error) {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	capsOf := func(name string) func() (bool, error) {
		return func() (bool, error) {
			caps, err := db.ListCapabilities(ctx, nsID)
			if err != nil {
				return false, err
			}
			for _, got := range caps {
				if got.Name == name {
					return true, nil
				}
			}
			return false, nil
		}
	}

	probes := []struct {
		name         string
		read         func() (bool, error)
		absentBefore bool
		afterDelete  bool
	}{
		{"GetCapability", func() (bool, error) {
			_, err := db.GetCapability(ctx, nsID, "matrix-demo", 1)
			return presence(err)
		}, false, false},
		{"GetCapabilityByID", func() (bool, error) {
			_, err := db.GetCapabilityByID(ctx, nsID, c.ID)
			return presence(err)
		}, false, false},
		{"GetCapabilityLatest", func() (bool, error) {
			_, err := db.GetCapabilityLatest(ctx, nsID, "matrix-demo")
			return presence(err)
		}, false, false},
		{"CapabilityNamespace", func() (bool, error) {
			ns, err := db.CapabilityNamespace(ctx, c.ID)
			if err != nil {
				return presence(err)
			}
			return ns == nsID, nil
		}, false, false},
		{"NextCapabilityVersion", func() (bool, error) {
			v, err := db.NextCapabilityVersion(ctx, nsID, "matrix-demo")
			return v == 2, err
		}, false, false},
		{"ListCapabilities", capsOf("matrix-demo"), false, false},
		{"ListCapabilitiesPage", func() (bool, error) {
			caps, err := db.ListCapabilitiesPage(ctx, nsID, "", 0, 50)
			if err != nil {
				return false, err
			}
			for _, got := range caps {
				if got.ID == c.ID {
					return true, nil
				}
			}
			return false, nil
		}, false, false},
		{"GetDeployment", func() (bool, error) {
			_, err := db.GetDeployment(ctx, nsID, dep.ID)
			return presence(err)
		}, false, false},
		{"GetDeploymentByNodeCapability", func() (bool, error) {
			_, err := db.GetDeploymentByNodeCapability(ctx, nsID, node.ID, c.ID)
			return presence(err)
		}, false, false},
		{"ListDeployments", func() (bool, error) {
			rows, err := db.ListDeployments(ctx, nsID, DeploymentFilter{})
			if err != nil {
				return false, err
			}
			for _, got := range rows {
				if got.ID == dep.ID {
					return true, nil
				}
			}
			return false, nil
		}, false, false},
		{"ListDeploymentsByCapabilityName", func() (bool, error) {
			rows, err := db.ListDeploymentsByCapabilityName(ctx, nsID, "matrix-demo")
			if err != nil {
				return false, err
			}
			for _, got := range rows {
				if got.ID == dep.ID {
					return true, nil
				}
			}
			return false, nil
		}, false, false},
		{"ListDeploymentsByCapabilityNames", func() (bool, error) {
			byName, err := db.ListDeploymentsByCapabilityNames(ctx, nsID, []string{"matrix-demo"})
			if err != nil {
				return false, err
			}
			for _, got := range byName["matrix-demo"] {
				if got.ID == dep.ID {
					return true, nil
				}
			}
			return false, nil
		}, false, false},
		{"ListNamespaces.CapabilityCount", func() (bool, error) {
			all, err := db.ListNamespaces(ctx)
			if err != nil {
				return false, err
			}
			for _, ns := range all {
				if ns.ID == nsID {
					return ns.CapabilityCount == 1, nil
				}
			}
			return false, nil
		}, false, false},
		{"GetCapabilityForSnapshot", func() (bool, error) {
			got, err := db.GetCapabilityForSnapshot(ctx, nsID, "matrix-demo", 1)
			if err != nil {
				return presence(err)
			}
			return got.DisplayName == "矩阵演示", nil
		}, false, true},
		{"GetCapabilityByIDIncludingDeleted", func() (bool, error) {
			got, err := db.GetCapabilityByIDIncludingDeleted(ctx, nsID, c.ID)
			if err != nil {
				return presence(err)
			}
			return got.DisplayName == "矩阵演示", nil
		}, false, true},
		{"ListDeletedCapabilitiesByIDs", func() (bool, error) {
			rows, err := db.ListDeletedCapabilitiesByIDs(ctx, nsID, []string{c.ID})
			if err != nil {
				return false, err
			}
			for _, got := range rows {
				if got.DisplayName == "矩阵演示" {
					return true, nil
				}
			}
			return false, nil
		}, true, true},
	}

	for _, p := range probes {
		got, err := p.read()
		if err != nil {
			t.Fatalf("%s（删前）: %v", p.name, err)
		}
		if got == p.absentBefore {
			t.Fatalf("%s 软删前可见性 = %v，want %v", p.name, got, !p.absentBefore)
		}
	}
	if err := db.DeleteCapability(ctx, nsID, "matrix-demo", ResourceVersion(c.ID, c.ResourceVersion)); err != nil {
		t.Fatalf("soft delete capability: %v", err)
	}
	for _, p := range probes {
		got, err := p.read()
		if err != nil {
			t.Fatalf("%s（删后）: %v", p.name, err)
		}
		if got != p.afterDelete {
			t.Fatalf("%s 软删后可见性 = %v，want %v", p.name, got, p.afterDelete)
		}
	}
}

func TestCapabilityVisibilityPlaybookInstallFollowsLiveRows(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	row := pbCreate(t, db, nsID, "vis-installs", pbBundle("vis-installs"))
	if _, err := db.InstallPlaybook(ctx, nsID, "vis-installs", "", pbValues("demo"), false); err != nil {
		t.Fatalf("install playbook: %v", err)
	}
	installed := func() (bool, error) {
		list, err := db.ListPlaybookInstalls(ctx, nsID, row.ID)
		if err != nil {
			return false, err
		}
		for _, g := range list.Installs {
			if len(g.Capabilities) > 0 {
				return true, nil
			}
		}
		return false, nil
	}
	if ok, err := installed(); err != nil || !ok {
		t.Fatalf("安装后应列出装出的能力: ok=%v err=%v", ok, err)
	}
	cap0, err := db.GetCapabilityLatest(ctx, nsID, "demo-review")
	if err != nil {
		t.Fatalf("get installed capability: %v", err)
	}
	if err := db.DeleteCapability(ctx, nsID, "demo-review", ResourceVersion(cap0.ID, cap0.ResourceVersion)); err != nil {
		t.Fatalf("soft delete capability: %v", err)
	}
	if ok, err := installed(); err != nil || ok {
		t.Fatalf("软删后不该算装出来的（#907）: ok=%v err=%v", ok, err)
	}
}
