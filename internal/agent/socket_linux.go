// Package agent provides the Linux Unix-socket adapter around the public client
// library. It forwards opaque agent traffic without storing keys or interpreting
// requests. Socket paths are private to the launching Linux user.
package agent

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// Socket owns its listener and filesystem entry. Close removes only the socket
// inode it created, never a replacement path. Directory is nonempty only for an
// automatically created private directory, which Close removes if empty.
type Socket struct {
	Listener        *net.UnixListener
	Path, Directory string
	info            os.FileInfo
	once            sync.Once
	err             error
}

// Listen creates a socket without deleting existing files (including stale
// sockets). An empty path chooses a fresh mode-0700 temporary directory. Explicit
// paths require a private directory owned by the effective user, so the socket
// is inaccessible to other users even before its mode is narrowed to 0600.
func Listen(path string) (*Socket, error) {
	var directory string
	var err error
	if path == "" {
		directory, err = os.MkdirTemp("", "wsl-proxy-agent-")
		if err != nil {
			return nil, err
		}
		path = filepath.Join(directory, "agent.sock")
	}
	fail := func(err error) (*Socket, error) {
		if directory != "" {
			_ = os.Remove(directory)
		}
		return nil, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return fail(err)
	}
	if err = privateDirectory(filepath.Dir(path)); err != nil {
		return fail(err)
	}
	// Linux sockaddr_un includes the terminating NUL in its 108-byte path.
	if len(path) >= 108 {
		return fail(errors.New("Unix socket path must be shorter than 108 bytes"))
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return fail(err)
	}
	listener.SetUnlinkOnClose(false)
	info, err := os.Lstat(path)
	if err != nil {
		listener.Close()
		return fail(err)
	}
	s := &Socket{Listener: listener, Path: path, Directory: directory, info: info}
	if err = os.Chmod(path, 0600); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func privateDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("socket directory %q must be owned by the current user and private (mode 0700)", path)
	}
	return nil
}

// Inherit adopts a listener passed by the launcher. The file remains owned by
// the caller; net.FileListener duplicates it. The launcher has already secured
// the path and transfers filesystem cleanup responsibility after readiness.
func Inherit(file *os.File, path, directory string) (*Socket, error) {
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, err
	}
	unix, ok := listener.(*net.UnixListener)
	if !ok {
		listener.Close()
		return nil, errors.New("inherited listener is not a Unix socket")
	}
	unix.SetUnlinkOnClose(false)
	info, err := os.Lstat(path)
	if err != nil {
		unix.Close()
		return nil, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		unix.Close()
		return nil, errors.New("inherited socket path is not a socket")
	}
	return &Socket{Listener: unix, Path: path, Directory: directory, info: info}, nil
}

func (s *Socket) Close() error {
	s.once.Do(func() {
		s.err = s.Listener.Close()
		if errors.Is(s.err, net.ErrClosed) {
			s.err = nil
		}
		info, err := os.Lstat(s.Path)
		if err == nil && os.SameFile(s.info, info) {
			s.err = errors.Join(s.err, os.Remove(s.Path))
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			s.err = errors.Join(s.err, err)
		}
		if s.Directory != "" {
			s.err = errors.Join(s.err, os.Remove(s.Directory))
		}
	})
	return s.err
}
