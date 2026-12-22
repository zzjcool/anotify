//go:build linux

package auth

import (
	"errors"
	"net"
	"syscall"
)

func peerCredentials(conn net.Conn) (LocalPeer, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return LocalPeer{}, errors.New("not a unix socket connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return LocalPeer{}, err
	}
	var cred *syscall.Ucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return LocalPeer{}, err
	}
	if sockErr != nil {
		return LocalPeer{}, sockErr
	}
	if cred == nil {
		return LocalPeer{}, errors.New("empty peer credentials")
	}
	return LocalPeer{UID: cred.Uid, GID: cred.Gid}, nil
}
