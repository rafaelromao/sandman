package testenv

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// ForeignSocket serves a Unix socket called name that Sandman clients must
// refuse, and returns its path. It lies in the per-user socket directory of a
// user id nobody has, while the process that listens belongs to the user who
// runs the test. Each connection receives payload and is closed.
//
// The directory itself doubles as a batch or run folder that holds the socket.
func ForeignSocket(t *testing.T, name, payload string) string {
	t.Helper()
	// Above the ids that systems assign, and random so that test packages
	// running in parallel do not share the directory.
	dir := fmt.Sprintf("/tmp/sandman-%d", 4_000_000_000+rand.IntN(200_000_000))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, name)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(payload))
			_ = conn.Close()
		}
	}()
	return path
}
