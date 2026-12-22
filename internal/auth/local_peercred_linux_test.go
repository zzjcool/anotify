//go:build linux

package auth

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestPeerCredentialsAndContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		c, aerr := ln.Accept()
		accepted <- acceptResult{conn: c, err: aerr}
	}()
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	res := <-accepted
	if res.err != nil {
		t.Fatalf("accept: %v", res.err)
	}
	defer res.conn.Close()
	peer, err := PeerCredentials(res.conn)
	if err != nil {
		t.Fatalf("PeerCredentials: %v", err)
	}
	if peer.UID != uint32(os.Geteuid()) || peer.GID != uint32(os.Getegid()) {
		t.Fatalf("peer = %+v, want uid=%d gid=%d", peer, os.Geteuid(), os.Getegid())
	}
	if _, err := PeerCredentials(client); err != nil {
		t.Fatalf("PeerCredentials(client): %v", err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	if _, err := PeerCredentials(left); err == nil {
		t.Fatal("non-unix connection must fail peer credential extraction")
	}

	if _, present, err := LocalPeerFromContext(context.Background()); present || err != nil {
		t.Fatalf("absent local peer = present %v err %v", present, err)
	}
	ctx := WithLocalPeer(context.Background(), LocalPeer{UID: 7, GID: 8})
	if got, present, err := LocalPeerFromContext(ctx); !present || err != nil || got.UID != 7 || got.GID != 8 {
		t.Fatalf("valid local peer = %+v present=%v err=%v", got, present, err)
	}
	badCtx := WithLocalPeerError(context.Background(), errors.New("boom"))
	if _, present, err := LocalPeerFromContext(badCtx); !present || err == nil {
		t.Fatalf("invalid local peer = present=%v err=%v", present, err)
	}
}
