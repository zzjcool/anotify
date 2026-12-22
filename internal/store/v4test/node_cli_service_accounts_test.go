package v4test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func TestMigration41BackfillsDefaultNodeCLIServiceAccount(t *testing.T) {
	ctx := context.Background()
	db, path := openTestDBWithPath(t)
	first := newClusterNode(t, db, "legacy-cli-sa")
	second := newClusterNode(t, db, "legacy-cli-sa-two")
	if _, err := db.Exec(`DROP TABLE node_cli_service_accounts`); err != nil {
		t.Fatalf("drop account table: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM schema_version WHERE version = 41`); err != nil {
		t.Fatalf("rollback ledger 41: %v", err)
	}
	if v, err := db.SchemaVersion(); err != nil || v != 40 {
		t.Fatalf("rolled back version = %d, %v; want 40", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close rolled back db: %v", err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen old db: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if v, err := reopened.SchemaVersion(); err != nil || v != 41 {
		t.Fatalf("migrated version = %d, %v; want 41", v, err)
	}
	if !tableExists(t, reopened, "node_cli_service_accounts") {
		t.Fatal("migration 41 did not create node_cli_service_accounts")
	}
	for _, n := range []*store.Node{first, second} {
		acc, err := reopened.GetNodeCLIServiceAccount(ctx, n.ID, "default")
		if err != nil {
			t.Fatalf("get backfilled account for %s: %v", n.Name, err)
		}
		if !strings.HasPrefix(acc.ID, "nsa_") || acc.NodeID != n.ID || acc.NodeName != n.Name || acc.Name != store.NodeCLIServiceAccountDefaultName {
			t.Fatalf("backfilled account identity mismatch: %+v", acc)
		}
		if acc.Enabled || acc.CredentialIssued || acc.CredentialHash != "" || acc.CredentialVersion != 0 || acc.ResourceVersion != 1 || len(acc.Scopes) != 0 || len(acc.Namespaces) != 0 {
			t.Fatalf("backfilled account shape mismatch: %+v", acc)
		}
	}
	var rows int
	if err := reopened.QueryRow(`SELECT count(*) FROM node_cli_service_accounts`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("backfilled row count = %d, %v; want 2", rows, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close first reopen: %v", err)
	}
	again, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen migrated db: %v", err)
	}
	defer func() { _ = again.Close() }()
	if v, err := again.SchemaVersion(); err != nil || v != 41 {
		t.Fatalf("reopened version = %d, %v; want 41", v, err)
	}
	if err := again.QueryRow(`SELECT count(*) FROM node_cli_service_accounts`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("reopen duplicated backfill rows: count=%d err=%v", rows, err)
	}
}

func TestNodeCLIServiceAccountExternalCASAndCascade(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	ns := newNS(t, db, "cli-sa")
	node := newClusterNode(t, db, "cli-sa-node")
	acc, err := db.GetNodeCLIServiceAccount(ctx, node.ID, "")
	if err != nil {
		t.Fatalf("get default account: %v", err)
	}
	oldToken := store.ResourceVersion(acc.ID, acc.ResourceVersion)
	updated, credential, err := db.PutNodeCLIServiceAccount(ctx, node.ID, "default", store.NodeCLIServiceAccountSpec{
		Enabled:    true,
		Scopes:     []string{store.NodeCLIServiceAccountScopeConsoleRead, store.NodeCLIServiceAccountScopeConsoleWrite},
		Namespaces: []string{ns},
	}, oldToken, "usr_ext")
	if err != nil {
		t.Fatalf("put account: %v", err)
	}
	if !strings.HasPrefix(credential, store.NodeCLIServiceAccountCredentialPrefix) || updated.CredentialHash != store.HashNodeCLIServiceAccountCredential(credential) {
		t.Fatalf("credential mismatch: %+v", updated)
	}
	_, _, err = db.PutNodeCLIServiceAccount(ctx, node.ID, "default", store.NodeCLIServiceAccountSpec{
		Enabled:    false,
		Scopes:     []string{store.NodeCLIServiceAccountScopeConsoleRead},
		Namespaces: []string{ns},
	}, oldToken, "usr_stale")
	if !errors.Is(err, store.ErrResourceVersionConflict) {
		t.Fatalf("stale CAS should ErrResourceVersionConflict, got %v", err)
	}
	looked, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, updated.CredentialHash, updated.CredentialRotatedAt)
	if err != nil || looked.ID != acc.ID || looked.NodeName != node.Name {
		t.Fatalf("credential lookup mismatch: %+v %v", looked, err)
	}
	root, err := db.GetNode(ctx, node.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if err := db.DeleteNodeByName(ctx, node.Name, store.ResourceVersion(root.ID, root.ResourceVersion)); err != nil {
		t.Fatalf("delete node: %v", err)
	}
	if _, err := db.GetNodeCLIServiceAccount(ctx, node.ID, "default"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted node account should ErrNotFound, got %v", err)
	}
	if _, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, updated.CredentialHash, 1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted node credential should ErrNotFound, got %v", err)
	}
}
