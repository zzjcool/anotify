package server

import (
	"context"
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
