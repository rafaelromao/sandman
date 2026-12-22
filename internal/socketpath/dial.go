package socketpath

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"
)

// probeTimeout bounds the connection that tells which of two addresses has a
// live daemon.
const probeTimeout = 100 * time.Millisecond

// ErrUntrustedPeer reports that something accepted the connection, but that it
// is not a daemon of the expected user.
var ErrUntrustedPeer = errors.New("untrusted socket peer")

// Dial connects to the daemon socket at address and checks who listens there,
// where the platform can tell. It fails with ErrUntrustedPeer when that is not
// the expected user; any other error means that nothing accepted the
// connection. A timeout of zero means no limit besides ctx.
func Dial(ctx context.Context, address string, timeout time.Duration) (*net.UnixConn, error) {
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "unix", address)
	if err != nil {
		return nil, err
	}
	unixConn := conn.(*net.UnixConn)
	if err := checkPeer(address, unixConn); err != nil {
		_ = unixConn.Close()
		return nil, err
	}
	return unixConn, nil
}

// checkPeer refuses a daemon of another user. In a per-user directory the
// daemon must also be the user the directory is named after.
//
// Elsewhere root may reach any user's daemon, as file modes allow: `sudo
// sandman` in a user's repository, or root in a container that shares it.
// Anyone else can only connect to a daemon's socket (mode 0600) as the same
// kernel user, so a mapped user id reads as the client's own id here.
func checkPeer(address string, conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUntrustedPeer, err)
	}
	var (
		peer    int
		peerErr error
	)
	if err := raw.Control(func(fd uintptr) { peer, peerErr = peerUID(int(fd)) }); err != nil {
		return fmt.Errorf("%w: %v", ErrUntrustedPeer, err)
	}
	if errors.Is(peerErr, errors.ErrUnsupported) {
		return nil
	}
	if peerErr != nil {
		return fmt.Errorf("%w: read the user of the process at %s: %v", ErrUntrustedPeer, address, peerErr)
	}
	user := effectiveUID()
	owner, inUserDir := directoryUID(address)
	if (inUserDir && peer != owner) || (user != 0 && peer != user) {
		return fmt.Errorf("%w: the process at %s belongs to another user", ErrUntrustedPeer, address)
	}
	return nil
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
