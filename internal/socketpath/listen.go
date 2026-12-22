package socketpath

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// Listen binds the daemon socket for path, a logical path or an address that
// Path returned, and restricts it to the current user. It replaces a stale
// socket left at the address by a daemon that did not stop cleanly.
func Listen(path string) (net.Listener, error) { return thisHost().listen(path) }

func (h host) listen(path string) (net.Listener, error) {
	address := h.path(path)
	if uid, ok := h.directoryUID(address); ok {
		if err := h.prepareUserDir(filepath.Dir(address), uid); err != nil {
			return nil, err
		}
	}
	if err := os.Remove(address); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("remove stale socket: %w", err)
	}
	listener, err := net.Listen("unix", address)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(address, 0o600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("restrict socket: %w", err)
	}
	return listener, nil
}

// prepareUserDir creates the socket directory of user uid, or checks that the
// one already there is safe to use. The directory has a predictable name in a
// directory every user can write to, so an existing one is never repaired or
// replaced: whoever made it may already have put something in it.
func (h host) prepareUserDir(dir string, uid int) error {
	if uid != h.uid {
		return fmt.Errorf("socket directory %s belongs to another user", dir)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create socket directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("check socket directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("socket directory %s is not a directory; remove it and try again", dir)
	}
	if ownerUID(info) != uid {
		return fmt.Errorf("socket directory %s belongs to another user; ask its owner or an administrator to remove it, or use a shorter repository path", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("socket directory %s is open to other users (mode %04o); check its contents, then run chmod 700 %s", dir, info.Mode().Perm(), dir)
	}
	return nil
}

// ownerUID returns the user who owns the file, or -1 when unknown.
func ownerUID(info fs.FileInfo) int {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return -1
	}
	return int(stat.Uid)
}
