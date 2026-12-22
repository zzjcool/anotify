package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/authn"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

type nodeServiceAccountStore struct {
	db *store.DB
}

func (s nodeServiceAccountStore) GetNodeServiceAccountByCredentialHash(ctx context.Context, credentialHash string) (*auth.NodeServiceAccountRecord, error) {
	acc, err := s.db.GetNodeCLIServiceAccountByCredentialHash(ctx, credentialHash, store.Now())
	if err != nil {
		return nil, err
	}
	rec := &auth.NodeServiceAccountRecord{
		ID:             acc.ID,
		NodeID:         acc.NodeID,
		NodeName:       acc.NodeName,
		Name:           acc.Name,
		Enabled:        acc.Enabled,
		Scopes:         append([]string(nil), acc.Scopes...),
		Namespaces:     append([]string(nil), acc.Namespaces...),
		CredentialHash: acc.CredentialHash,
	}
	if acc.LastUsedAt != nil {
		rec.LastUsedAt = *acc.LastUsedAt
	}
	return rec, nil
}

func (s nodeServiceAccountStore) NodeExists(ctx context.Context, nodeID string) (bool, error) {
	if _, err := s.db.GetNode(ctx, nodeID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s nodeServiceAccountStore) TouchNodeServiceAccountLastUsed(ctx context.Context, id string, at int64) error {
	_, err := s.db.TouchNodeCLIServiceAccountLastUsed(ctx, id, at, 0)
	return err
}

type nodeServiceAccountCredentialProvider struct {
	svc *auth.Service
}

func (p nodeServiceAccountCredentialProvider) ResolvePrincipal(ctx context.Context, r *http.Request) (*Principal, error) {
	tok := authn.BearerToken(r.Header.Get("Authorization"))
	if tok == "" {
		return nil, auth.ErrUnauthorized
	}
	ap, err := p.svc.AuthenticateNodeServiceAccount(ctx, tok)
	if err != nil {
		return nil, err
	}
	return serverPrincipalFromAuth(ap), nil
}

func decodeNodeCLIAccessWrite(r *http.Request) (objectMeta, nodeCLIAccessSpec, error) {
	var spec nodeCLIAccessSpec
	raw, err := readJSONBody(r, writeBodyLimit)
	if err != nil {
		return objectMeta{}, spec, err
	}
	meta, err := decodeWriteEnvelopeBytes(raw, kindNodeCLIAccess, &spec, writeMetaAllowList(r))
	if err != nil {
		return objectMeta{}, spec, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return objectMeta{}, spec, errStatus(http.StatusBadRequest, reasonInvalidJSON, "invalid JSON body")
	}
	if v, ok := top["apiVersion"]; !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		return objectMeta{}, spec, errStatus(http.StatusBadRequest, reasonBadRequest, "apiVersion is required")
	}
	var apiVersion string
	if err := json.Unmarshal(top["apiVersion"], &apiVersion); err != nil || strings.TrimSpace(apiVersion) == "" {
		return objectMeta{}, spec, errStatus(http.StatusBadRequest, reasonBadRequest, "apiVersion is required")
	}
	if v, ok := top["kind"]; !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		return objectMeta{}, spec, errStatus(http.StatusBadRequest, reasonBadRequest, "kind is required")
	}
	var kind string
	if err := json.Unmarshal(top["kind"], &kind); err != nil || strings.TrimSpace(kind) == "" {
		return objectMeta{}, spec, errStatus(http.StatusBadRequest, reasonBadRequest, "kind is required")
	}
	metaRaw, ok := top["metadata"]
	if !ok || bytes.Equal(bytes.TrimSpace(metaRaw), []byte("null")) {
		return objectMeta{}, spec, errStatus(http.StatusBadRequest, reasonBadRequest, "metadata is required")
	}
	specRaw, ok := top["spec"]
	if !ok || bytes.Equal(bytes.TrimSpace(specRaw), []byte("null")) {
		return objectMeta{}, spec, errStatus(http.StatusBadRequest, reasonBadRequest, "spec is required")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(specRaw, &fields); err != nil || fields == nil {
		return objectMeta{}, spec, errStatus(http.StatusBadRequest, reasonBadRequest, "spec is required")
	}
	for _, name := range []string{"enabled", "scopes", "namespaces"} {
		v, present := fields[name]
		if !present || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return objectMeta{}, spec, nodeCLIAccessValueInvalid("spec."+name, name+" is required")
		}
	}
	return meta, spec, nil
}

func (a *nodeAPI) cliAccessAPIBaseURL(r *http.Request) string {
	if a != nil && a.d != nil {
		if u := strings.TrimRight(strings.TrimSpace(a.d.APIBaseURL), "/"); u != "" {
			return u
		}
	}
	if r != nil {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if host := strings.TrimSpace(r.Host); host != "" {
			return scheme + "://" + host
		}
	}
	return "http://localhost"
}

func (a *nodeAPI) publishNodeCLICredential(ctx context.Context, n *store.Node, acct *store.NodeCLIServiceAccount, credential string, rotate bool, apiBaseURL string) {
	if a == nil || a.d == nil || a.d.Hub == nil || n == nil || acct == nil || credential == "" {
		return
	}
	frame := &protocol.CLICredentialFrame{
		Type:       protocol.FrameCLICredential,
		State:      protocol.CLICredentialStateActive,
		Version:    acct.CredentialVersion,
		Credential: credential,
		APIBaseURL: apiBaseURL,
		Account: protocol.CLICredentialAccount{
			ID:       acct.ID,
			Name:     acct.Name,
			NodeID:   n.ID,
			NodeName: n.Name,
		},
	}
	var err error
	if rotate {
		if st, ok := a.d.Hub.CLICredentialStatus(n.ID); ok && st.State == protocol.CLICredentialStateActive {
			err = a.d.Hub.RotateCLICredential(ctx, n.ID, frame)
		} else {
			err = a.d.Hub.PublishCLICredential(ctx, n.ID, frame)
		}
	} else {
		err = a.d.Hub.PublishCLICredential(ctx, n.ID, frame)
	}
	if err != nil {
		a.d.logger().Warn("node cli access credential delivery failed",
			"event", "api.nodes.cli_access_delivery_failed",
			"node_id", n.ID,
			"credential_version", acct.CredentialVersion,
			"err", err)
	}
}

func (a *nodeAPI) revokeNodeCLICredential(ctx context.Context, nodeID, reason string) {
	if a == nil || a.d == nil || a.d.Hub == nil || nodeID == "" {
		return
	}
	if err := a.d.Hub.RevokeCLICredential(ctx, nodeID, reason); err != nil {
		a.d.logger().Warn("node cli access credential revoke failed",
			"event", "api.nodes.cli_access_revoke_failed",
			"node_id", nodeID,
			"reason", reason,
			"err", err)
	}
}

func nodeCLICredentialAckHook(db *store.DB) func(context.Context, string, *protocol.CLICredentialAckFrame) {
	return func(ctx context.Context, nodeID string, f *protocol.CLICredentialAckFrame) {
		if db == nil || f == nil || !f.Accepted || f.State != protocol.CLICredentialStateActive {
			return
		}
		if _, err := db.AckNodeCLIServiceAccountCredential(ctx, nodeID, store.NodeCLIServiceAccountDefaultName, f.Version, store.Now()); err != nil {
			slog.Warn("node cli access credential ack persist failed",
				"event", "api.nodes.cli_access_ack_failed",
				"node_id", nodeID,
				"credential_version", f.Version,
				"err", err)
		}
	}
}
