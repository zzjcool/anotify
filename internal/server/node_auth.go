package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/authn"
	"github.com/zzjcool/anotify/internal/store"
)

const (
	nodeTokenMissing = "missing_node_token"
	nodeTokenInvalid = "invalid_node_token"
)

var (
	errNodeTokenMissing = errors.New(nodeTokenMissing)
	errNodeTokenInvalid = errors.New(nodeTokenInvalid)
)

func requireNode(ctx context.Context, db *store.DB, header string) (*store.Node, error) {
	token := authn.BearerToken(header)
	if token == "" {
		return nil, errNodeTokenMissing
	}
	node, err := db.GetNodeByTokenHash(ctx, store.HashNodeToken(token))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errNodeTokenInvalid, err)
	}
	return node, nil
}

const nodeCLIAccessCredentialPrefix = "ancli_"

func newNodeCLIAccessCredential() (token, hash string, err error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", fmt.Errorf("generate node cli access credential: %w", err)
	}
	token = nodeCLIAccessCredentialPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	return token, hashNodeCLIAccessCredential(token), nil
}

func hashNodeCLIAccessCredential(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
