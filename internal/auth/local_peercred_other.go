//go:build !linux && !darwin

package auth

import (
	"errors"
	"net"
)

func peerCredentials(net.Conn) (LocalPeer, error) {
	return LocalPeer{}, errors.New("local socket peer credentials unsupported on this platform")
}
