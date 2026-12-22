package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const maxNodeSACacheEntries = 4096

const (
	nodeSACacheKeyDomain = "anotify/nodesa/cache/v1\x00"
	nodeSACacheVerDomain = "anotify/nodesa/verify/v1\x00"
)

type nodeSAEntry struct {
	nodeID             string
	nodeName           string
	serviceAccountID   string
	serviceAccountName string
	scopes             []string
	allowedNamespaces  []string
	expiresAt          time.Time
	gen                uint64
	verifier           [32]byte
	lastTouched        atomic.Int64
}

func (e *nodeSAEntry) principal() *Principal {
	return &Principal{
		Kind:               PrincipalNodeServiceAccount,
		NodeID:             e.nodeID,
		NodeName:           e.nodeName,
		ServiceAccountID:   e.serviceAccountID,
		ServiceAccountName: e.serviceAccountName,
		Scopes:             slices.Clone(e.scopes),
		AllowedNamespaces:  slices.Clone(e.allowedNamespaces),
	}
}

type nodeSACache struct {
	mu      sync.RWMutex
	entries map[[32]byte]*nodeSAEntry
	gen     atomic.Uint64
	hits    atomic.Uint64
	misses  atomic.Uint64
	secret  [32]byte
}

func newNodeSACache() (*nodeSACache, error) {
	c := &nodeSACache{entries: make(map[[32]byte]*nodeSAEntry)}
	if _, err := rand.Read(c.secret[:]); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *nodeSACache) macOf(domain, token string) [32]byte {
	m := hmac.New(sha256.New, c.secret[:])
	_, _ = m.Write([]byte(domain))
	_, _ = m.Write([]byte(token))
	var out [32]byte
	copy(out[:], m.Sum(nil))
	return out
}

func (c *nodeSACache) digestOf(token string) [32]byte {
	return c.macOf(nodeSACacheKeyDomain, token)
}

func (c *nodeSACache) verifierOf(token string) [32]byte {
	return c.macOf(nodeSACacheVerDomain, token)
}

func (c *nodeSACache) generation() uint64 {
	return c.gen.Load()
}

func (c *nodeSACache) bumpGeneration() uint64 {
	return c.gen.Add(1)
}

func (c *nodeSACache) lookup(digest [32]byte, now time.Time) *nodeSAEntry {
	c.mu.RLock()
	e := c.entries[digest]
	c.mu.RUnlock()
	if e == nil || !now.Before(e.expiresAt) || e.gen != c.gen.Load() {
		return nil
	}
	return e
}

func (c *nodeSACache) forget(digest [32]byte) {
	c.mu.Lock()
	delete(c.entries, digest)
	c.mu.Unlock()
}

func (c *nodeSACache) put(digest [32]byte, e *nodeSAEntry, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[digest]; !exists && len(c.entries) >= maxNodeSACacheEntries {
		c.sweepExpiredLocked(now)
		if len(c.entries) >= maxNodeSACacheEntries {
			clear(c.entries)
		}
	}
	c.entries[digest] = e
}

func (c *nodeSACache) sweepExpiredLocked(now time.Time) {
	gen := c.gen.Load()
	for k, e := range c.entries {
		if !now.Before(e.expiresAt) || e.gen != gen {
			delete(c.entries, k)
		}
	}
}

func (c *nodeSACache) invalidateNode(nodeID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.entries {
		if e.nodeID == nodeID {
			delete(c.entries, k)
		}
	}
}
