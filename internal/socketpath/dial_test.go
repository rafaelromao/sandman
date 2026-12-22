package socketpath

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestDial_RefusesPeerOfAnotherUser(t *testing.T) {
	me := os.Geteuid()
	const root = 0
	cases := map[string]struct {
		client    int
		directory int // whose per-user directory holds the socket; -1 for none
		refused   bool
	}{
		"own daemon":                                  {client: me, directory: -1},
		"own daemon in own directory":                 {client: me, directory: me},
		"another user's daemon":                       {client: me + 1, directory: -1, refused: true},
		"another user's daemon in that directory":     {client: me + 1, directory: me, refused: true},
		"own daemon in another user's directory":      {client: me, directory: me + 1, refused: true},
		"root reaches a user's daemon":                {client: root, directory: -1},
		"root reaches a user's daemon in its own dir": {client: root, directory: me},
		"root meets a foreign daemon in a user's dir": {client: root, directory: me + 1, refused: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			address := filepath.Join(useSharedDir(t), "daemon.sock")
			if tc.directory >= 0 {
				address = addressFor(tc.directory, longPath(t))
				if err := os.Mkdir(filepath.Dir(address), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			listenAt(t, address)
			runAs(t, tc.client)

			conn, err := Dial(context.Background(), address, time.Second)
			if err == nil {
				conn.Close()
			}
			if tc.refused && !errors.Is(err, ErrUntrustedPeer) {
				t.Fatalf("Dial() error = %v, want ErrUntrustedPeer", err)
			}
			if !tc.refused && err != nil {
				t.Fatalf("Dial() error = %v, want a connection", err)
			}
		})
	}
}

// A failed connection is not a refusal: callers treat the two differently.
func TestDial_ReportsMissingDaemonAsConnectionFailure(t *testing.T) {
	address := filepath.Join(useSharedDir(t), "daemon.sock")
	leaveStale(t, address)

	for _, target := range []string{address, address + ".missing"} {
		if _, err := Dial(context.Background(), target, time.Second); err == nil || errors.Is(err, ErrUntrustedPeer) {
			t.Fatalf("Dial(%q) error = %v, want a connection failure", target, err)
		}
	}
}

// The per-user directory of a root client is not the one of the user whose
// repository it works in, so it also looks where that user's daemon binds.
func TestClientPath_RootFindsDaemonOfTheRunFolderOwner(t *testing.T) {
	owner := os.Geteuid()
	if owner == 0 {
		t.Skip("needs a run folder that does not belong to root")
	}
	cases := map[string]func(logical string) string{
		"current release": func(logical string) string { return addressFor(owner, logical) },
		"older release":   olderAddress,
	}
	for name, addressOf := range cases {
		t.Run(name, func(t *testing.T) {
			shared := useSharedDir(t)
			runDir := filepath.Join(shared, strings.Repeat("long-path-segment-", 6))
			if err := os.Mkdir(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			logical := filepath.Join(runDir, "batch.sock")
			address := addressOf(logical)
			if err := os.MkdirAll(filepath.Dir(address), 0o700); err != nil {
				t.Fatal(err)
			}
			listenAt(t, address)

			runAs(t, 0)
			if got := ClientPath(logical); got != address {
				t.Errorf("ClientPath() as root = %q, want %q", got, address)
			}
			runAs(t, owner+1)
			if got := ClientPath(logical); got != Path(logical) {
				t.Errorf("ClientPath() as another user = %q, want its own address %q", got, Path(logical))
			}
		})
	}
}
