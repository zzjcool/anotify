package auth

import (
	"context"
	"errors"
	"net"
)

type LocalPeer struct {
	UID uint32
	GID uint32
}

type localPeerContext struct {
	peer LocalPeer
	err  error
}

type localPeerContextKey struct{}

func WithLocalPeer(ctx context.Context, peer LocalPeer) context.Context {
	return context.WithValue(ctx, localPeerContextKey{}, localPeerContext{peer: peer})
}

func WithLocalPeerError(ctx context.Context, err error) context.Context {
	if err == nil {
		err = errors.New("local peer credentials unavailable")
	}
	return context.WithValue(ctx, localPeerContextKey{}, localPeerContext{err: err})
}

func LocalPeerFromContext(ctx context.Context) (LocalPeer, bool, error) {
	if ctx == nil {
		return LocalPeer{}, false, nil
	}
	v, ok := ctx.Value(localPeerContextKey{}).(localPeerContext)
	if !ok {
		return LocalPeer{}, false, nil
	}
	if v.err != nil {
		return LocalPeer{}, true, v.err
	}
	return v.peer, true, nil
}

func PeerCredentials(conn net.Conn) (LocalPeer, error) {
	return peerCredentials(conn)
}
