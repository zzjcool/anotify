package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestNodeCLIServiceAccountLifecycleAndRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "node-sa.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	alpha, err := db.CreateNamespace(ctx, "alpha", "Alpha")
	if err != nil {
		t.Fatalf("create alpha: %v", err)
	}
	beta, err := db.CreateNamespace(ctx, "beta", "Beta")
	if err != nil {
		t.Fatalf("create beta: %v", err)
	}
	node, _ := mkNode(t, db, "node-sa")
	acc, err := db.GetNodeCLIServiceAccount(ctx, node.ID, "")
	if err != nil {
		t.Fatalf("get default account: %v", err)
	}
	if !strings.HasPrefix(acc.ID, "nsa_") || acc.NodeID != node.ID || acc.NodeName != "node-sa" || acc.Name != NodeCLIServiceAccountDefaultName {
		t.Fatalf("default account identity mismatch: %+v", acc)
	}
	if acc.Enabled || acc.CredentialIssued || acc.CredentialHash != "" || acc.CredentialVersion != 0 || acc.ResourceVersion != 1 || acc.UpdatedBy != "" || len(acc.Scopes) != 0 || len(acc.Namespaces) != 0 || acc.LastUsedAt != nil {
		t.Fatalf("default account shape mismatch: %+v", acc)
	}
	updated, credential, err := db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    true,
		Scopes:     []string{NodeCLIServiceAccountScopeConsoleRead, NodeCLIServiceAccountScopeConsoleWrite, NodeCLIServiceAccountScopeConsoleRead},
		Namespaces: []string{alpha.Slug, beta.ID, alpha.Slug},
	}, ResourceVersion(acc.ID, acc.ResourceVersion), "usr_alice")
	if err != nil {
		t.Fatalf("enable account: %v", err)
	}
	if !strings.HasPrefix(credential, NodeCLIServiceAccountCredentialPrefix) || len(credential) <= len(NodeCLIServiceAccountCredentialPrefix) {
		t.Fatalf("credential prefix mismatch: %q", credential)
	}
	if updated.Enabled != true || !updated.CredentialIssued || updated.CredentialVersion != 1 || updated.ResourceVersion != 2 || updated.UpdatedBy != "usr_alice" {
		t.Fatalf("enabled account shape mismatch: %+v", updated)
	}
	if updated.CredentialHash != HashNodeCLIServiceAccountCredential(credential) || updated.CredentialHash == credential {
		t.Fatalf("credential hash mismatch: hash=%q credential=%q", updated.CredentialHash, credential)
	}
	if !reflect.DeepEqual(updated.Scopes, []string{NodeCLIServiceAccountScopeConsoleRead, NodeCLIServiceAccountScopeConsoleWrite}) {
		t.Fatalf("scopes roundtrip mismatch: %v", updated.Scopes)
	}
	if !reflect.DeepEqual(updated.Namespaces, []string{alpha.Slug, beta.ID}) {
		t.Fatalf("namespaces roundtrip mismatch: %v", updated.Namespaces)
	}
	if updated.CredentialIssuedAt <= 0 || updated.CredentialRotatedAt != updated.CredentialIssuedAt || updated.CredentialAckedVersion != 0 {
		t.Fatalf("credential timestamps mismatch: %+v", updated)
	}
	var storedHash, storedPrevious string
	if err := db.QueryRow(`SELECT credential_hash, previous_credential_hash FROM node_cli_service_accounts WHERE id = ?`, acc.ID).Scan(&storedHash, &storedPrevious); err != nil {
		t.Fatalf("read stored hash: %v", err)
	}
	if storedHash != updated.CredentialHash || storedHash == credential || storedPrevious != "" {
		t.Fatalf("stored credential material mismatch: hash=%q prev=%q", storedHash, storedPrevious)
	}
	rawJSON, err := json.Marshal(updated)
	if err != nil {
		t.Fatalf("marshal account: %v", err)
	}
	if strings.Contains(string(rawJSON), updated.CredentialHash) || strings.Contains(string(rawJSON), credential) {
		t.Fatalf("account JSON leaked credential material: %s", rawJSON)
	}
	if !strings.Contains(string(rawJSON), `"credentialIssued":true`) || !strings.Contains(string(rawJSON), `"id":"`+acc.ID+`"`) {
		t.Fatalf("account JSON lost public fields: %s", rawJSON)
	}
	firstHash := updated.CredentialHash
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.GetNodeCLIServiceAccount(ctx, node.ID, "default")
	if err != nil {
		t.Fatalf("get after reopen: %v", err)
	}
	updated.LastUsedAt = nil
	if !reflect.DeepEqual(got, updated) {
		t.Fatalf("roundtrip mismatch:\n got %+v\nwant %+v", got, updated)
	}
	second, noCredential, err := reopened.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    true,
		Scopes:     []string{NodeCLIServiceAccountScopeConsoleWrite},
		Namespaces: []string{alpha.Slug},
	}, ResourceVersion(got.ID, got.ResourceVersion), "usr_bob")
	if err != nil {
		t.Fatalf("second put: %v", err)
	}
	if noCredential != "" {
		t.Fatalf("stable credential must not be reissued: %q", noCredential)
	}
	if second.CredentialHash != firstHash || second.CredentialVersion != 1 || second.ResourceVersion != 3 || second.UpdatedBy != "usr_bob" {
		t.Fatalf("stable credential changed unexpectedly: %+v", second)
	}
	if !reflect.DeepEqual(second.Scopes, []string{NodeCLIServiceAccountScopeConsoleWrite}) || !reflect.DeepEqual(second.Namespaces, []string{alpha.Slug}) {
		t.Fatalf("second put fields mismatch: %+v", second)
	}
	found, err := reopened.GetNodeCLIServiceAccountByCredentialHash(ctx, firstHash, second.CredentialIssuedAt+10)
	if err != nil {
		t.Fatalf("lookup credential hash: %v", err)
	}
	if found.ID != second.ID || found.NodeID != node.ID || found.NodeName != "node-sa" || !found.Enabled {
		t.Fatalf("lookup result mismatch: %+v", found)
	}
	if _, err := reopened.GetNodeCLIServiceAccountByCredentialHash(ctx, "", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty hash should ErrNotFound, got %v", err)
	}
	if _, err := reopened.GetNodeCLIServiceAccountByCredentialHash(ctx, strings.Repeat("0", 64), 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown hash should ErrNotFound, got %v", err)
	}
	touched, err := reopened.TouchNodeCLIServiceAccountLastUsed(ctx, second.ID, 1000, 60)
	if err != nil || !touched {
		t.Fatalf("first touch = %v, %v; want true/nil", touched, err)
	}
	touched, err = reopened.TouchNodeCLIServiceAccountLastUsed(ctx, second.ID, 1030, 60)
	if err != nil || touched {
		t.Fatalf("throttled touch = %v, %v; want false/nil", touched, err)
	}
	touched, err = reopened.TouchNodeCLIServiceAccountLastUsed(ctx, second.ID, 1060, 60)
	if err != nil || !touched {
		t.Fatalf("second touch = %v, %v; want true/nil", touched, err)
	}
	afterTouch, err := reopened.GetNodeCLIServiceAccount(ctx, node.ID, "default")
	if err != nil {
		t.Fatalf("get after touch: %v", err)
	}
	if afterTouch.LastUsedAt == nil || *afterTouch.LastUsedAt != 1060 || afterTouch.ResourceVersion != second.ResourceVersion {
		t.Fatalf("last_used_at mismatch: %+v", afterTouch)
	}
	disabled, disabledCredential, err := reopened.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    false,
		Scopes:     second.Scopes,
		Namespaces: second.Namespaces,
	}, ResourceVersion(afterTouch.ID, afterTouch.ResourceVersion), "usr_carol")
	if err != nil {
		t.Fatalf("disable account: %v", err)
	}
	if disabledCredential != "" || disabled.Enabled || disabled.CredentialIssued || disabled.CredentialHash != "" || disabled.CredentialAckedVersion != 0 || disabled.CredentialVersion != 1 {
		t.Fatalf("disabled account shape mismatch: %+v", disabled)
	}
	if !reflect.DeepEqual(disabled.Scopes, second.Scopes) || !reflect.DeepEqual(disabled.Namespaces, second.Namespaces) {
		t.Fatalf("disable dropped configured spec: %+v", disabled)
	}
	if _, err := reopened.GetNodeCLIServiceAccountByCredentialHash(ctx, firstHash, 2000); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled account credential should be rejected, got %v", err)
	}
	touched, err = reopened.TouchNodeCLIServiceAccountLastUsed(ctx, second.ID, 2000, 0)
	if err != nil || touched {
		t.Fatalf("touch disabled account = %v, %v; want false/nil", touched, err)
	}
	reenabled, newCredential, err := reopened.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    true,
		Scopes:     []string{NodeCLIServiceAccountScopeConsoleRead},
		Namespaces: []string{alpha.Slug},
	}, ResourceVersion(disabled.ID, disabled.ResourceVersion), "usr_dave")
	if err != nil {
		t.Fatalf("re-enable account: %v", err)
	}
	if !strings.HasPrefix(newCredential, NodeCLIServiceAccountCredentialPrefix) || newCredential == credential || newCredential == firstHash {
		t.Fatalf("re-enable credential not fresh: %q", newCredential)
	}
	if reenabled.CredentialVersion != 2 || reenabled.CredentialHash == firstHash || reenabled.CredentialHash != HashNodeCLIServiceAccountCredential(newCredential) || reenabled.CredentialAckedVersion != 0 {
		t.Fatalf("re-enabled credential state mismatch: %+v", reenabled)
	}
	if _, err := reopened.GetNodeCLIServiceAccountByCredentialHash(ctx, firstHash, 3000); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old credential should stay invalid after re-enable, got %v", err)
	}
	if _, err := reopened.GetNodeCLIServiceAccountByCredentialHash(ctx, reenabled.CredentialHash, 3000); err != nil {
		t.Fatalf("new credential lookup failed: %v", err)
	}
}

func TestNodeCLIServiceAccountValidationAndCAS(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	alpha, err := db.CreateNamespace(ctx, "alpha", "Alpha")
	if err != nil {
		t.Fatalf("create alpha: %v", err)
	}
	node, _ := mkNode(t, db, "node-cas")
	acc, err := db.GetNodeCLIServiceAccount(ctx, node.ID, "default")
	if err != nil {
		t.Fatalf("get default: %v", err)
	}
	var invalidated []string
	db.SetNodeCLIServiceAccountInvalidator(func(nodeID string) { invalidated = append(invalidated, nodeID) })
	validToken := ResourceVersion(acc.ID, acc.ResourceVersion)
	invalidCases := []NodeCLIServiceAccountSpec{
		{Enabled: true, Scopes: []string{"admin"}, Namespaces: []string{alpha.Slug}},
		{Enabled: true, Scopes: []string{"console:admin"}, Namespaces: []string{alpha.Slug}},
		{Enabled: true, Scopes: []string{""}, Namespaces: []string{alpha.Slug}},
		{Enabled: true, Scopes: []string{NodeCLIServiceAccountScopeConsoleRead}, Namespaces: []string{"*"}},
		{Enabled: true, Scopes: []string{NodeCLIServiceAccountScopeConsoleRead}, Namespaces: []string{"missing-ns"}},
		{Enabled: true, Scopes: []string{NodeCLIServiceAccountScopeConsoleRead}, Namespaces: []string{""}},
	}
	for _, spec := range invalidCases {
		if _, _, err := db.PutNodeCLIServiceAccount(ctx, node.ID, "default", spec, validToken, "usr_bad"); !errors.Is(err, ErrConfigInvalid) {
			t.Fatalf("spec %+v should ErrConfigInvalid, got %v", spec, err)
		}
	}
	if len(invalidated) != 0 {
		t.Fatalf("failed validation invalidated cache: %v", invalidated)
	}
	if _, _, err := db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{Enabled: true, Scopes: []string{NodeCLIServiceAccountScopeConsoleRead}, Namespaces: []string{alpha.Slug}}, "", "usr_bad"); !errors.Is(err, ErrResourceVersionRequired) {
		t.Fatalf("missing RV should ErrResourceVersionRequired, got %v", err)
	}
	if _, _, err := db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{Enabled: true, Scopes: []string{NodeCLIServiceAccountScopeConsoleRead}, Namespaces: []string{alpha.Slug}}, "garbage", "usr_bad"); !errors.Is(err, ErrResourceVersionInvalid) {
		t.Fatalf("invalid RV should ErrResourceVersionInvalid, got %v", err)
	}
	if _, _, err := db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{Enabled: true, Scopes: []string{NodeCLIServiceAccountScopeConsoleRead}, Namespaces: []string{alpha.Slug}}, ResourceVersion("nsa_other", acc.ResourceVersion), "usr_bad"); !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("wrong UID RV should ErrResourceVersionConflict, got %v", err)
	}
	if len(invalidated) != 0 {
		t.Fatalf("failed CAS invalidated cache: %v", invalidated)
	}
	updated, credential, err := db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    true,
		Scopes:     []string{NodeCLIServiceAccountScopeConsoleRead},
		Namespaces: []string{alpha.Slug},
	}, validToken, "usr_ok")
	if err != nil {
		t.Fatalf("valid put: %v", err)
	}
	if len(invalidated) != 1 || invalidated[0] != node.ID {
		t.Fatalf("successful put invalidator calls = %v, want [%s]", invalidated, node.ID)
	}
	_, _, err = db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    false,
		Scopes:     []string{NodeCLIServiceAccountScopeConsoleRead},
		Namespaces: []string{alpha.Slug},
	}, validToken, "usr_stale")
	if !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("stale RV should ErrResourceVersionConflict, got %v", err)
	}
	var conflict *ResourceVersionConflictError
	if !errors.As(err, &conflict) || conflict.CurrentResourceVersion != ResourceVersion(acc.ID, 2) {
		t.Fatalf("conflict should carry current token %q, got %v", ResourceVersion(acc.ID, 2), err)
	}
	if len(invalidated) != 1 {
		t.Fatalf("stale put invalidated cache: %v", invalidated)
	}
	after, err := db.GetNodeCLIServiceAccount(ctx, node.ID, "default")
	if err != nil {
		t.Fatalf("get after stale put: %v", err)
	}
	if !after.Enabled || after.ResourceVersion != updated.ResourceVersion || after.CredentialHash != updated.CredentialHash || credential == "" {
		t.Fatalf("stale write mutated account: %+v", after)
	}
	_, err = db.Exec(`INSERT INTO node_cli_service_accounts (id, node_id, name, created_at, updated_at) VALUES (?, ?, 'default', 1, 1)`, NewNodeCLIServiceAccountID(), node.ID)
	if err == nil {
		t.Fatal("duplicate (node_id,name) insert should fail")
	}
}

func TestNodeCLIServiceAccountRotationOverlapAckAndHook(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	alpha, err := db.CreateNamespace(ctx, "alpha", "Alpha")
	if err != nil {
		t.Fatalf("create alpha: %v", err)
	}
	node, _ := mkNode(t, db, "node-rotate")
	acc, err := db.GetNodeCLIServiceAccount(ctx, node.ID, "default")
	if err != nil {
		t.Fatalf("get default: %v", err)
	}
	acc, _, err = db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    true,
		Scopes:     []string{NodeCLIServiceAccountScopeConsoleRead, NodeCLIServiceAccountScopeConsoleWrite},
		Namespaces: []string{alpha.Slug},
	}, ResourceVersion(acc.ID, acc.ResourceVersion), "usr_init")
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	hash1 := acc.CredentialHash
	var invalidated []string
	db.SetNodeCLIServiceAccountInvalidator(func(nodeID string) { invalidated = append(invalidated, nodeID) })
	rotated, credential2, err := db.RotateNodeCLIServiceAccountCredential(ctx, node.ID, "default", ResourceVersion(acc.ID, acc.ResourceVersion), "usr_rotate")
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if credential2 == "" || !strings.HasPrefix(credential2, NodeCLIServiceAccountCredentialPrefix) || rotated.CredentialVersion != 2 || rotated.ResourceVersion != acc.ResourceVersion+1 || rotated.UpdatedBy != "usr_rotate" {
		t.Fatalf("rotated account mismatch: %+v credential=%q", rotated, credential2)
	}
	if rotated.CredentialHash != HashNodeCLIServiceAccountCredential(credential2) || rotated.CredentialHash == hash1 || rotated.PreviousCredentialHash != hash1 || rotated.PreviousCredentialExpiresAt != 0 || rotated.CredentialAckedVersion != 0 {
		t.Fatalf("rotated overlap state mismatch: %+v", rotated)
	}
	if len(invalidated) != 1 || invalidated[0] != node.ID {
		t.Fatalf("rotate invalidator calls = %v", invalidated)
	}
	if got, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, hash1, 100); err != nil || got.ID != acc.ID {
		t.Fatalf("old credential during pre-ack overlap: %+v %v", got, err)
	}
	if got, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, rotated.CredentialHash, 100); err != nil || got.ID != acc.ID {
		t.Fatalf("new credential lookup: %+v %v", got, err)
	}
	acked, err := db.AckNodeCLIServiceAccountCredential(ctx, node.ID, "default", 2, 5000)
	if err != nil {
		t.Fatalf("ack: %v", err)
	}
	if acked.CredentialAckedVersion != 2 || acked.PreviousCredentialExpiresAt != 5000+NodeCLIServiceAccountCredentialOverlapSec || acked.ResourceVersion != rotated.ResourceVersion {
		t.Fatalf("acked account mismatch: %+v", acked)
	}
	if len(invalidated) != 2 || invalidated[1] != node.ID {
		t.Fatalf("ack invalidator calls = %v", invalidated)
	}
	if got, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, hash1, 5059); err != nil || got.ID != acc.ID {
		t.Fatalf("old credential before overlap expiry: %+v %v", got, err)
	}
	if _, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, hash1, 5000+NodeCLIServiceAccountCredentialOverlapSec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old credential after overlap expiry should ErrNotFound, got %v", err)
	}
	if got, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, rotated.CredentialHash, 5000+NodeCLIServiceAccountCredentialOverlapSec); err != nil || got.ID != acc.ID {
		t.Fatalf("current credential after overlap expiry: %+v %v", got, err)
	}
	if stale, err := db.AckNodeCLIServiceAccountCredential(ctx, node.ID, "default", 1, 5100); err != nil || stale.CredentialAckedVersion != 2 || stale.PreviousCredentialExpiresAt != acked.PreviousCredentialExpiresAt {
		t.Fatalf("stale ack mutated account: %+v %v", stale, err)
	}
	if len(invalidated) != 2 {
		t.Fatalf("stale ack invalidated cache: %v", invalidated)
	}
	if _, err := db.AckNodeCLIServiceAccountCredential(ctx, node.ID, "default", 99, 5100); !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("future ack version should ErrConfigInvalid, got %v", err)
	}
	if _, _, err := db.RotateNodeCLIServiceAccountCredential(ctx, node.ID, "default", ResourceVersion(acc.ID, acc.ResourceVersion), "usr_stale"); !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("stale rotate should ErrResourceVersionConflict, got %v", err)
	}
	if len(invalidated) != 2 {
		t.Fatalf("failed rotate invalidated cache: %v", invalidated)
	}
	rotated2, credential3, err := db.RotateNodeCLIServiceAccountCredential(ctx, node.ID, "default", ResourceVersion(acked.ID, acked.ResourceVersion), "usr_rotate2")
	if err != nil {
		t.Fatalf("second rotate: %v", err)
	}
	if rotated2.CredentialVersion != 3 || rotated2.PreviousCredentialHash != rotated.CredentialHash || rotated2.PreviousCredentialExpiresAt != 0 || rotated2.CredentialHash != HashNodeCLIServiceAccountCredential(credential3) {
		t.Fatalf("second rotate state mismatch: %+v", rotated2)
	}
	rotated3, credential4, err := db.RotateNodeCLIServiceAccountCredential(ctx, node.ID, "default", "", "usr_rotate3")
	if err != nil {
		t.Fatalf("third rotate: %v", err)
	}
	if rotated3.CredentialVersion != 4 || rotated3.PreviousCredentialHash != rotated.CredentialHash || rotated3.CredentialHash != HashNodeCLIServiceAccountCredential(credential4) {
		t.Fatalf("third rotate should preserve last-acked previous credential: %+v", rotated3)
	}
	if _, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, HashNodeCLIServiceAccountCredential(credential3), 6000); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unacked superseded credential should be rejected, got %v", err)
	}
	if _, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, rotated.CredentialHash, 6000); err != nil {
		t.Fatalf("last-acked previous credential should remain valid before ack, got %v", err)
	}
	disabled, _, err := db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    false,
		Scopes:     rotated3.Scopes,
		Namespaces: rotated3.Namespaces,
	}, ResourceVersion(rotated3.ID, rotated3.ResourceVersion), "usr_disable")
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	if disabled.CredentialHash != "" || disabled.PreviousCredentialHash != "" || len(invalidated) != 5 {
		t.Fatalf("disable state/invalidation mismatch: %+v calls=%v", disabled, invalidated)
	}
	if _, _, err := db.RotateNodeCLIServiceAccountCredential(ctx, node.ID, "default", "", "usr_rotate_disabled"); !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("rotate disabled should ErrConfigInvalid, got %v", err)
	}
	if len(invalidated) != 5 {
		t.Fatalf("failed rotate on disabled invalidated cache: %v", invalidated)
	}
}

func TestNodeCLIServiceAccountCascadeAndInvalidation(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	alpha, err := db.CreateNamespace(ctx, "alpha", "Alpha")
	if err != nil {
		t.Fatalf("create alpha: %v", err)
	}
	node, _ := mkNode(t, db, "node-cascade")
	acc, err := db.GetNodeCLIServiceAccount(ctx, node.ID, "default")
	if err != nil {
		t.Fatalf("get default: %v", err)
	}
	acc, _, err = db.PutNodeCLIServiceAccount(ctx, node.ID, "default", NodeCLIServiceAccountSpec{
		Enabled:    true,
		Scopes:     []string{NodeCLIServiceAccountScopeConsoleRead},
		Namespaces: []string{alpha.Slug},
	}, ResourceVersion(acc.ID, acc.ResourceVersion), "usr_init")
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	hash := acc.CredentialHash
	var invalidated []string
	db.SetNodeCLIServiceAccountInvalidator(func(nodeID string) { invalidated = append(invalidated, nodeID) })
	root, err := db.GetNode(ctx, node.ID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if err := db.DeleteNodeByName(ctx, node.Name, ResourceVersion(root.ID, root.ResourceVersion+9)); !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("stale delete should ErrResourceVersionConflict, got %v", err)
	}
	if len(invalidated) != 0 {
		t.Fatalf("failed delete invalidated cache: %v", invalidated)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM node_cli_service_accounts WHERE node_id = ?`, node.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("failed delete removed account rows: count=%d err=%v", count, err)
	}
	if err := db.DeleteNodeByName(ctx, node.Name, ResourceVersion(root.ID, root.ResourceVersion)); err != nil {
		t.Fatalf("delete node by name: %v", err)
	}
	if len(invalidated) != 1 || invalidated[0] != node.ID {
		t.Fatalf("delete invalidator calls = %v, want [%s]", invalidated, node.ID)
	}
	if err := db.QueryRow(`SELECT count(*) FROM node_cli_service_accounts WHERE node_id = ?`, node.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("cascade left account rows: count=%d err=%v", count, err)
	}
	if _, err := db.GetNodeCLIServiceAccountByCredentialHash(ctx, hash, 100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted node credential should ErrNotFound, got %v", err)
	}
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check reported violations after cascade delete")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("foreign_key_check rows: %v", err)
	}
	second, _ := mkNode(t, db, "node-cascade-two")
	root2, err := db.GetNode(ctx, second.ID)
	if err != nil {
		t.Fatalf("get second node: %v", err)
	}
	if err := db.DeleteNode(ctx, second.ID, root2.ResourceVersion); err != nil {
		t.Fatalf("delete node by id: %v", err)
	}
	if len(invalidated) != 2 || invalidated[1] != second.ID {
		t.Fatalf("delete by id invalidator calls = %v", invalidated)
	}
	if err := db.QueryRow(`SELECT count(*) FROM node_cli_service_accounts WHERE node_id = ?`, second.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("delete by id left account rows: count=%d err=%v", count, err)
	}
}
