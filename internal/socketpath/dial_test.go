package socketpath

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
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
		stranger  bool // the client is not the user who owns the sockets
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
			prepare:  func(t *testing.T, _, older string) { listenAt(t, older) },
			stranger: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := testHost(t)
			logical := longPath(t)
			// Create the per-user directory the way a daemon does.
			listener, err := h.listen(logical)
			if err != nil {
				t.Fatal(err)
			}
			_ = listener.Close()
			older := h.olderAddress(logical)

			tc.prepare(t, h.path(logical), older)
			if tc.stranger {
				h = h.as(h.uid + 1)
			}

			want := h.path(logical)
			if tc.wantOlder {
				want = older
			}
			if got := h.clientPath(logical); got != want {
				t.Fatalf("clientPath() = %q, want %q", got, want)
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
			h := testHost(t).as(tc.client)
			address := filepath.Join(h.sharedDir, "daemon.sock")
			if tc.directory >= 0 {
				address = h.addressFor(tc.directory, longPath(t))
				if err := os.Mkdir(filepath.Dir(address), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			listenAt(t, address)

			conn, err := h.dial(context.Background(), address, time.Second)
			if err == nil {
				conn.Close()
			}
			if tc.refused && !errors.Is(err, ErrUntrustedPeer) {
				t.Fatalf("dial() error = %v, want ErrUntrustedPeer", err)
			}
			if !tc.refused && err != nil {
				t.Fatalf("dial() error = %v, want a connection", err)
			}
		})
	}
}

// A failed connection is not a refusal: callers treat the two differently.
func TestDial_ReportsMissingDaemonAsConnectionFailure(t *testing.T) {
	h := testHost(t)
	address := filepath.Join(h.sharedDir, "daemon.sock")
	leaveStale(t, address)

	for _, target := range []string{address, address + ".missing"} {
		if _, err := h.dial(context.Background(), target, time.Second); err == nil || errors.Is(err, ErrUntrustedPeer) {
			t.Fatalf("dial(%q) error = %v, want a connection failure", target, err)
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
	cases := map[string]func(h host, logical string) string{
		"current release": host.path,
		"older release":   host.olderAddress,
	}
	for name, addressOf := range cases {
		t.Run(name, func(t *testing.T) {
			h := testHost(t)
			runDir := filepath.Join(h.sharedDir, strings.Repeat("long-path-segment-", 6))
			if err := os.Mkdir(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			logical := filepath.Join(runDir, "batch.sock")
			address := addressOf(h, logical)
			if err := os.MkdirAll(filepath.Dir(address), 0o700); err != nil {
				t.Fatal(err)
			}
			listenAt(t, address)

			if got := h.as(0).clientPath(logical); got != address {
				t.Errorf("clientPath() as root = %q, want %q", got, address)
			}
			other := h.as(owner + 1)
			if got := other.clientPath(logical); got != other.path(logical) {
				t.Errorf("clientPath() as another user = %q, want its own address %q", got, other.path(logical))
			}
		})
	}
}

// Root passes the peer check at the older address whoever listens there, so
// only the owner of the socket decides whether to look at it.
func TestClientPath_RootIgnoresOlderSocketOfAStranger(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a socket that does not belong to root")
	}
	h := testHost(t).as(0)
	logical := longPath(t) // no such run folder, so its owner is unknown
	listenAt(t, h.olderAddress(logical))

	if got, want := h.clientPath(logical), h.path(logical); got != want {
		t.Fatalf("clientPath() = %q, want %q", got, want)
	}
}

// A socket that someone else serves at the current address does not hide the
// daemon that an older release started.
func TestClientPath_ForeignDaemonDoesNotHideAnOlderDaemon(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a run folder that does not belong to root")
	}
	h := testHost(t).as(0)
	runDir := filepath.Join(h.sharedDir, strings.Repeat("long-path-segment-", 6))
	logical := filepath.Join(runDir, "batch.sock")
	for _, dir := range []string{runDir, filepath.Dir(h.path(logical))} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	listenAt(t, h.path(logical))
	listenAt(t, h.olderAddress(logical))

	if got, want := h.clientPath(logical), h.olderAddress(logical); got != want {
		t.Fatalf("clientPath() = %q, want %q", got, want)
	}
}

// A refusal must reach the caller of Dial. Falling back to an address where
// nothing listens would make a daemon that is there look dead.
func TestFirstReachable_PrefersRefusedPeerToNoDaemon(t *testing.T) {
	gone, refusal := errors.New("connection refused"), fmt.Errorf("%w: test", ErrUntrustedPeer)
	cases := map[string]struct {
		results []error
		want    int
	}{
		"first answers":            {results: []error{nil, nil}, want: 0},
		"answer after a refusal":   {results: []error{refusal, nil}, want: 1},
		"refusal after no daemon":  {results: []error{gone, refusal}, want: 1},
		"first of two refusals":    {results: []error{gone, refusal, refusal}, want: 1},
		"no daemon at any address": {results: []error{gone, gone}, want: 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			addresses := []string{"0", "1", "2"}[:len(tc.results)]
			got := firstReachable(addresses, func(address string) error {
				return tc.results[slices.Index(addresses, address)]
			})
			if want := addresses[tc.want]; got != want {
				t.Fatalf("firstReachable() = %s, want %s", got, want)
			}
		})
	}
}
