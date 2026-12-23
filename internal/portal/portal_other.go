//go:build !linux && !darwin

package portal

import "fmt"

func resolvePortalPeerPID(sockPath string) (int, error) {
	return 0, fmt.Errorf("resolve run process id: unsupported on this platform")
}

func portalAbortSupported() bool { return false }
