//go:build darwin

package auth

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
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
	var cred *unix.Xucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return LocalPeer{}, err
	}
	if sockErr != nil {
		return LocalPeer{}, sockErr
	}
	if cred == nil {
		return LocalPeer{}, errors.New("empty peer credentials")
	}
	var gid uint32
	if cred.Ngroups > 0 {
		gid = cred.Groups[0]
	}
	return LocalPeer{UID: cred.Uid, GID: gid}, nil
}
