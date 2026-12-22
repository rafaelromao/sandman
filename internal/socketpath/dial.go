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
	return thisHost().dial(ctx, address, timeout)
}

func (h host) dial(ctx context.Context, address string, timeout time.Duration) (*net.UnixConn, error) {
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "unix", address)
	if err != nil {
		return nil, err
	}
	unixConn := conn.(*net.UnixConn)
	if err := h.checkPeer(address, unixConn); err != nil {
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
// That includes the address of an older release, whose owner ClientPath checked
// just before: if that daemon stops in between, root could reach a socket that
// another user puts in its place. Anyone else can only connect to a daemon's
// socket (mode 0600) as the same kernel user, so a mapped user id reads as the
// client's own id here.
func (h host) checkPeer(address string, conn *net.UnixConn) error {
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
	owner, inUserDir := h.directoryUID(address)
	if (inUserDir && peer != owner) || (h.uid != 0 && peer != h.uid) {
		return fmt.Errorf("%w: the process at %s belongs to another user", ErrUntrustedPeer, address)
	}
	return nil
}

// ClientPath returns the address where a client reaches the daemon socket for
// a logical path: the address Path returns, unless a daemon answers only
// elsewhere. For a long path that happens in two cases:
//
//   - An older release started the daemon. Those bound long paths directly in
//     the shared directory, and such a daemon keeps running through an upgrade.
//     This case can go once no supported release binds that address.
//   - The client is root and the daemon belongs to the owner of the run folder,
//     whose per-user directory is another one.
//
// Either way the socket must belong to a user whose daemon is expected. A
// stale or foreign entry at one address never hides a daemon that answers at
// another. When none answers but one is refused, ClientPath returns that one,
// so that Dial reports the refusal instead of a daemon that is not there.
func ClientPath(logicalPath string) string { return thisHost().clientPath(logicalPath) }

func (h host) clientPath(logicalPath string) string {
	address := h.path(logicalPath)
	if address == logicalPath {
		return address
	}
	candidates := []string{address}
	for _, uid := range h.daemonUsers(logicalPath) {
		for _, other := range []string{h.addressFor(uid, logicalPath), h.olderAddress(logicalPath)} {
			if other != address && isSocketOf(uid, other) {
				candidates = append(candidates, other)
			}
		}
	}
	if len(candidates) == 1 {
		return address
	}
	return firstReachable(candidates, func(candidate string) error {
		conn, err := h.dial(context.Background(), candidate, probeTimeout)
		if err == nil {
			_ = conn.Close()
		}
		return err
	})
}

// firstReachable returns the first address where a daemon answers, else the
// first where one was refused, else the first address.
func firstReachable(addresses []string, try func(address string) error) string {
	refused := ""
	for _, address := range addresses {
		err := try(address)
		if err == nil {
			return address
		}
		if refused == "" && errors.Is(err, ErrUntrustedPeer) {
			refused = address
		}
	}
	if refused != "" {
		return refused
	}
	return addresses[0]
}

// daemonUsers returns the users whose daemon may serve a logical path: the
// current user and, for root, the owner of the folder the path is in.
func (h host) daemonUsers(logicalPath string) []int {
	users := []int{h.uid}
	if h.uid == 0 {
		if info, err := os.Stat(filepath.Dir(logicalPath)); err == nil && ownerUID(info) > 0 {
			users = append(users, ownerUID(info))
		}
	}
	return users
}

// olderAddress is where releases without per-user directories bound a long
// path.
func (h host) olderAddress(logicalPath string) string {
	return filepath.Join(h.sharedDir, "sandman-"+digest(logicalPath)+".sock")
}

// isSocketOf reports whether address is a socket, not a link to one, that
// belongs to user uid.
func isSocketOf(uid int, address string) bool {
	info, err := os.Lstat(address)
	return err == nil && info.Mode().Type() == fs.ModeSocket && ownerUID(info) == uid
}
