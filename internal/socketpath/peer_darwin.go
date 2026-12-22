//go:build darwin

package socketpath

import "golang.org/x/sys/unix"

// peerUID returns the user whose process listens on the other end, as the
// kernel recorded it when that process called listen.
func peerUID(fd int) (int, error) {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return 0, err
	}
	return int(cred.Uid), nil
}
