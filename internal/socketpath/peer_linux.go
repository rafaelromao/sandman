//go:build linux

package socketpath

import "golang.org/x/sys/unix"

// peerUID returns the user whose process listens on the other end. The kernel
// recorded it when that process called listen, and translates it into the
// user namespace of this process.
func peerUID(fd int) (int, error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, err
	}
	return int(cred.Uid), nil
}
