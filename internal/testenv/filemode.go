package testenv

import (
	"os"
	"syscall"
	"testing"
)

// ClearUmask clears the process umask for the rest of the test, so that a mode
// the test asserts is the mode the code asked for. The umask is process-wide:
// the test must not call t.Parallel.
func ClearUmask(t testing.TB) {
	t.Helper()
	previous := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(previous) })
}

// RequireMode fails the test unless the permission bits of path are want. A
// symbolic link is followed.
func RequireMode(t testing.TB, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Errorf("stat %s: %v", path, err)
		return
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("mode of %s = %04o, want %04o", path, got, want)
	}
}
