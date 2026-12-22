package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
)

const localSocketProbeTimeout = 200 * time.Millisecond

type localSocketListener struct {
	*net.UnixListener
	path string
	info os.FileInfo
}

func isLocalSocketListener(ln net.Listener) bool {
	_, ok := ln.(*localSocketListener)
	return ok
}

func validateLocalSocketPath(path string) error {
	if path == "" || path == "-" {
		return errors.New("path is empty or disabled")
	}
	if strings.IndexByte(path, 0) >= 0 {
		return errors.New("path contains NUL")
	}
	lower := strings.ToLower(path)
	if strings.Contains(lower, "://") {
		return errors.New("must be a filesystem path, not a URL")
	}
	if net.ParseIP(path) != nil {
		return errors.New("must be a filesystem path, not a network address")
	}
	if host, port, err := net.SplitHostPort(path); err == nil {
		if _, perr := strconv.Atoi(port); perr == nil && !strings.ContainsAny(host, "/\\") {
			return errors.New("must be a filesystem path, not host:port")
		}
	}
	return nil
}

func prepareLocalSocketPath(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("path %s is a symlink", path)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("path %s exists and is not a socket", path)
	}
	conn, dialErr := net.DialTimeout("unix", path, localSocketProbeTimeout)
	if dialErr == nil {
		_ = conn.Close()
		return fmt.Errorf("path %s is already in use", path)
	}
	if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
		return fmt.Errorf("probe %s: %w", path, dialErr)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket %s: %w", path, err)
	}
	return nil
}

func ListenLocalSocket(path string) (net.Listener, error) {
	trimmed := strings.TrimSpace(path)
	if err := validateLocalSocketPath(trimmed); err != nil {
		return nil, fmt.Errorf("local socket: %w", err)
	}
	parent := filepath.Dir(trimmed)
	if parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return nil, fmt.Errorf("local socket: create parent directory %s: %w", parent, err)
		}
	}
	if err := prepareLocalSocketPath(trimmed); err != nil {
		return nil, fmt.Errorf("local socket: %w", err)
	}
	raw, err := net.Listen("unix", trimmed)
	if err != nil {
		return nil, fmt.Errorf("local socket: listen %s: %w", trimmed, err)
	}
	unixLn, ok := raw.(*net.UnixListener)
	if !ok {
		_ = raw.Close()
		return nil, errors.New("local socket: unexpected listener type")
	}
	unixLn.SetUnlinkOnClose(false)
	if err := os.Chmod(trimmed, 0o660); err != nil {
		return nil, fmt.Errorf("local socket: chmod %s: %w", trimmed, errors.Join(err, unixLn.Close(), os.Remove(trimmed)))
	}
	info, err := os.Lstat(trimmed)
	if err != nil {
		return nil, fmt.Errorf("local socket: stat %s: %w", trimmed, errors.Join(err, unixLn.Close(), os.Remove(trimmed)))
	}
	return &localSocketListener{UnixListener: unixLn, path: trimmed, info: info}, nil
}

func (l *localSocketListener) Close() error {
	err := l.UnixListener.Close()
	if info, statErr := os.Lstat(l.path); statErr == nil && l.info != nil && os.SameFile(info, l.info) {
		if rmErr := os.Remove(l.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && err == nil {
			err = rmErr
		}
	}
	return err
}

func localPeerConnContext(ctx context.Context, c net.Conn) context.Context {
	if _, ok := c.(*net.UnixConn); !ok {
		return ctx
	}
	peer, err := auth.PeerCredentials(c)
	if err != nil {
		slog.Warn("local socket peer credentials unavailable",
			"event", "server.local_socket.peercred_failed",
			"error", err.Error(),
		)
		return auth.WithLocalPeerError(ctx, err)
	}
	return auth.WithLocalPeer(ctx, peer)
}

func NewLocalHTTPServer(addr string, h http.Handler) *http.Server {
	return NewHTTPServer(addr, h)
}

func NewHTTPServerForListener(addr string, h http.Handler, ln net.Listener) *http.Server {
	if isLocalSocketListener(ln) {
		return NewLocalHTTPServer(addr, h)
	}
	return NewHTTPServer(addr, h)
}
