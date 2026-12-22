package socketpath

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
)

// Listen binds the daemon socket for path, a logical path or an address that
// Path returned, and restricts it to the current user. It replaces a stale
// socket left at the address by a daemon that did not stop cleanly.
func Listen(path string) (net.Listener, error) {
	address := Path(path)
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
