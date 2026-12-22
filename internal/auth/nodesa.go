package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"time"
)

const NodeServiceAccountCredentialPrefix = "ant_sa_"

const (
	nodeServiceAccountCredentialRandomLen = 32
	nodeServiceAccountCredentialDigestLen = 43
	nodeServiceAccountCredentialHashLen   = 64
	defaultNodeServiceAccountCacheTTL     = 60 * time.Second
	nodeServiceAccountTouchInterval       = 60 * time.Second
)

type NodeServiceAccountRecord struct {
	ID             string
	NodeID         string
	NodeName       string
	Name           string
	Enabled        bool
	Scopes         []string
	Namespaces     []string
	CredentialHash string
	LastUsedAt     int64
}

type NodeServiceAccountStore interface {
	GetNodeServiceAccountByCredentialHash(ctx context.Context, credentialHash string) (*NodeServiceAccountRecord, error)
	NodeExists(ctx context.Context, nodeID string) (bool, error)
	TouchNodeServiceAccountLastUsed(ctx context.Context, id string, at int64) error
}

type NodeServiceAccountCredentialService interface {
	AuthenticateNodeServiceAccount(ctx context.Context, credential string) (*Principal, error)
	IssueNodeServiceAccountCredential() (credential string, hash string, err error)
	InvalidateNodeServiceAccounts(nodeID string)
	BumpNodeServiceAccountGeneration()
}

var _ NodeServiceAccountCredentialService = (*Service)(nil)

type nodeServiceAccountVerifier struct {
	source   NodeServiceAccountStore
	cacheTTL time.Duration
	cache    *nodeSACache
	now      func() time.Time
}

func newNodeServiceAccountVerifier(source NodeServiceAccountStore, cacheTTL time.Duration) *nodeServiceAccountVerifier {
	if cacheTTL == 0 {
		cacheTTL = defaultNodeServiceAccountCacheTTL
	}
	v := &nodeServiceAccountVerifier{source: source, cacheTTL: cacheTTL, now: time.Now}
	if cacheTTL > 0 {
		cache, err := newNodeSACache()
		if err != nil {
			slog.Warn("node service account cache disabled",
				"event", "auth.nodesa.cache_disabled",
				"error", err.Error(),
			)
			v.cacheTTL = -1
		} else {
			v.cache = cache
		}
	}
	return v
}

func generateNodeServiceAccountCredential() (string, string, error) {
	raw := make([]byte, nodeServiceAccountCredentialRandomLen)
	if _, err := rand.Read(raw); err != nil {
		return "", "", errors.New("auth: 随机数生成失败")
	}
	credential := NodeServiceAccountCredentialPrefix + base64.RawURLEncoding.EncodeToString(raw)
	return credential, hashNodeServiceAccountToken(credential), nil
}

func hashNodeServiceAccountToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func isNodeServiceAccountToken(token string) bool {
	if len(token) != len(NodeServiceAccountCredentialPrefix)+nodeServiceAccountCredentialDigestLen {
		return false
	}
	if token[:len(NodeServiceAccountCredentialPrefix)] != NodeServiceAccountCredentialPrefix {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(token[len(NodeServiceAccountCredentialPrefix):])
	return err == nil
}

func (v *nodeServiceAccountVerifier) issueCredential() (string, string, error) {
	return generateNodeServiceAccountCredential()
}

func (v *nodeServiceAccountVerifier) validate(ctx context.Context, token string) (*Principal, error) {
	if !isNodeServiceAccountToken(token) {
		return nil, ErrUnauthorized
	}
	now := v.now()
	hash := hashNodeServiceAccountToken(token)
	var digest [32]byte
	var genAtRead uint64
	if v.cache != nil {
		digest = v.cache.digestOf(token)
		genAtRead = v.cache.generation()
		if e := v.cache.lookup(digest, now); e != nil {
			got := v.cache.verifierOf(token)
			if constTimeEqual(got[:], e.verifier[:]) {
				v.cache.hits.Add(1)
				v.touchThrottled(ctx, e, now)
				return e.principal(), nil
			}
			v.cache.forget(digest)
		}
		v.cache.misses.Add(1)
	}
	if v.source == nil {
		return nil, ErrUnauthorized
	}
	rec, err := v.source.GetNodeServiceAccountByCredentialHash(ctx, hash)
	if err != nil || rec == nil {
		return nil, ErrUnauthorized
	}
	if len(rec.CredentialHash) != nodeServiceAccountCredentialHashLen ||
		!constTimeEqual([]byte(hash), []byte(rec.CredentialHash)) {
		return nil, ErrUnauthorized
	}
	if !rec.Enabled {
		return nil, ErrUnauthorized
	}
	exists, err := v.source.NodeExists(ctx, rec.NodeID)
	if err != nil || !exists {
		return nil, ErrUnauthorized
	}
	p := &Principal{
		Kind:               PrincipalNodeServiceAccount,
		NodeID:             rec.NodeID,
		NodeName:           rec.NodeName,
		ServiceAccountID:   rec.ID,
		ServiceAccountName: rec.Name,
		Scopes:             slices.Clone(rec.Scopes),
		AllowedNamespaces:  slices.Clone(rec.Namespaces),
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	lastTouch := rec.LastUsedAt
	if lastTouch <= 0 || now.Unix()-lastTouch >= int64(nodeServiceAccountTouchInterval/time.Second) {
		if err := v.source.TouchNodeServiceAccountLastUsed(ctx, rec.ID, now.Unix()); err != nil {
			slog.Warn("node service account: last_used_at refresh failed",
				"event", "auth.nodesa.touch_failed",
				"service_account_id", rec.ID,
				"error", err.Error(),
			)
		}
		lastTouch = now.Unix()
	}
	if v.cache != nil {
		e := &nodeSAEntry{
			nodeID:             rec.NodeID,
			nodeName:           rec.NodeName,
			serviceAccountID:   rec.ID,
			serviceAccountName: rec.Name,
			scopes:             slices.Clone(rec.Scopes),
			allowedNamespaces:  slices.Clone(rec.Namespaces),
			expiresAt:          now.Add(v.cacheTTL),
			gen:                genAtRead,
			verifier:           v.cache.verifierOf(token),
		}
		e.lastTouched.Store(lastTouch * int64(time.Second))
		v.cache.put(digest, e, now)
	}
	return p, nil
}

func (v *nodeServiceAccountVerifier) touchThrottled(ctx context.Context, e *nodeSAEntry, now time.Time) {
	prev := e.lastTouched.Load()
	if now.UnixNano()-prev < int64(nodeServiceAccountTouchInterval) {
		return
	}
	if !e.lastTouched.CompareAndSwap(prev, now.UnixNano()) {
		return
	}
	if err := v.source.TouchNodeServiceAccountLastUsed(ctx, e.serviceAccountID, now.Unix()); err != nil {
		slog.Warn("node service account: throttled last_used_at refresh failed",
			"event", "auth.nodesa.touch_failed",
			"service_account_id", e.serviceAccountID,
			"error", err.Error(),
		)
	}
}

func (v *nodeServiceAccountVerifier) invalidateNode(nodeID string) {
	if v.cache == nil {
		return
	}
	v.cache.bumpGeneration()
	if nodeID != "" {
		v.cache.invalidateNode(nodeID)
	}
}

func (v *nodeServiceAccountVerifier) bumpGeneration() {
	if v.cache != nil {
		v.cache.bumpGeneration()
	}
}

func (s *Service) AuthenticateNodeServiceAccount(ctx context.Context, credential string) (*Principal, error) {
	if s == nil || s.nodeSAs == nil {
		return nil, ErrUnauthorized
	}
	return s.nodeSAs.validate(ctx, credential)
}

func (s *Service) IssueNodeServiceAccountCredential() (string, string, error) {
	if s == nil || s.nodeSAs == nil {
		return "", "", errors.New("auth: 服务不可用")
	}
	return s.nodeSAs.issueCredential()
}

func (s *Service) InvalidateNodeServiceAccounts(nodeID string) {
	if s != nil && s.nodeSAs != nil {
		s.nodeSAs.invalidateNode(nodeID)
	}
}

func (s *Service) BumpNodeServiceAccountGeneration() {
	if s != nil && s.nodeSAs != nil {
		s.nodeSAs.bumpGeneration()
	}
}
