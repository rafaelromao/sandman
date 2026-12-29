//go:build linux

package portal

import (
	"context"
	"fmt"
	"syscall"
	"time"

	"github.com/rafaelromao/sandman/internal/socketpath"
)

func resolvePortalPeerPID(sockPath string) (int, error) {
	conn, err := socketpath.Dial(context.Background(), sockPath, time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}

	var (
		cred    *syscall.Ucred
		ctrlErr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, ctrlErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if ctrlErr != nil {
		return 0, ctrlErr
	}
	if cred == nil || cred.Pid == 0 {
		return 0, fmt.Errorf("resolve run process id: empty peer credentials")
	}
	return int(cred.Pid), nil
}

func portalAbortSupported() bool { return true }
