package socketpath

import (
	"net"
	"os"
	"testing"
)

func listenAt(t *testing.T, address string) *net.UnixListener {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// leaveStale leaves the socket file of a daemon that died at the address.
func leaveStale(t *testing.T, address string) {
	t.Helper()
	listener := listenAt(t, address)
	listener.SetUnlinkOnClose(false)
	_ = listener.Close()
}

func TestClientPath_ChoosesTheAddressWhereADaemonAnswers(t *testing.T) {
	cases := map[string]struct {
		prepare   func(t *testing.T, current, older string)
		wantOlder bool
	}{
		"no daemon": {
			prepare: func(*testing.T, string, string) {},
		},
		"current daemon": {
			prepare: func(t *testing.T, current, _ string) { listenAt(t, current) },
		},
		"older daemon": {
			prepare:   func(t *testing.T, _, older string) { listenAt(t, older) },
			wantOlder: true,
		},
		"both daemons": {
			prepare: func(t *testing.T, current, older string) {
				listenAt(t, current)
				listenAt(t, older)
			},
		},
		"older daemon behind a stale current socket": {
			prepare: func(t *testing.T, current, older string) {
				leaveStale(t, current)
				listenAt(t, older)
			},
			wantOlder: true,
		},
		"stale older socket": {
			prepare: func(t *testing.T, _, older string) { leaveStale(t, older) },
		},
		"link to a live socket at the older address": {
			prepare: func(t *testing.T, _, older string) {
				listenAt(t, older+".target")
				if err := os.Symlink(older+".target", older); err != nil {
					t.Fatal(err)
				}
			},
		},
		"another user's socket at the older address": {
			prepare: func(t *testing.T, _, older string) {
				listenAt(t, older)
				runAs(t, os.Geteuid()+1)
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			useSharedDir(t)
			logical := longPath(t)
			// Create the per-user directory the way a daemon does.
			listener, err := Listen(logical)
			if err != nil {
				t.Fatal(err)
			}
			_ = listener.Close()
			older := olderAddress(logical)

			tc.prepare(t, Path(logical), older)

			want := Path(logical)
			if tc.wantOlder {
				want = older
			}
			if got := ClientPath(logical); got != want {
				t.Fatalf("ClientPath() = %q, want %q", got, want)
			}
		})
	}
}

func TestClientPath_ShortPathIsReturnedVerbatim(t *testing.T) {
	const logical = "/repo/.sandman/batches/b/batch.sock"
	if got := ClientPath(logical); got != logical {
		t.Fatalf("ClientPath(%q) = %q", logical, got)
	}
}
