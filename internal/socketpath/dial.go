package socketpath

import (
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"
)

// probeTimeout bounds the connection that tells which of two addresses has a
// live daemon.
const probeTimeout = 100 * time.Millisecond

// Dial connects to the daemon socket at address. A timeout of zero means no
// limit besides ctx.
func Dial(ctx context.Context, address string, timeout time.Duration) (*net.UnixConn, error) {
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "unix", address)
	if err != nil {
		return nil, err
	}
	return conn.(*net.UnixConn), nil
}

// ClientPath returns the address where a client reaches the daemon socket for
// a logical path. That is the address Path returns, except while the daemon
// that answers was started by an older release: those bound long paths directly
// in the shared directory, and such a daemon keeps running through an upgrade.
// A stale or foreign entry at either address never hides a daemon that answers
// at the other.
//
// The older address can go once no supported release binds it.
func ClientPath(logicalPath string) string {
	address := Path(logicalPath)
	if address == logicalPath {
		return address
	}
	older := olderAddress(logicalPath)
	if !isSocketOf(effectiveUID(), older) || answers(address) || !answers(older) {
		return address
	}
	return older
}

// olderAddress is where releases without per-user directories bound a long
// path.
func olderAddress(logicalPath string) string {
	return filepath.Join(sharedDir, "sandman-"+digest(logicalPath)+".sock")
}

func answers(address string) bool {
	conn, err := Dial(context.Background(), address, probeTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// isSocketOf reports whether address is a socket, not a link to one, that
// belongs to user uid.
func isSocketOf(uid int, address string) bool {
	info, err := os.Lstat(address)
	return err == nil && info.Mode().Type() == fs.ModeSocket && ownerUID(info) == uid
}
