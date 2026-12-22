package socketpath

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/testenv"
)

// longPath is a logical socket path that does not fit in sun_path.
func longPath(t *testing.T) string {
	t.Helper()
	logical := "/repo/" + strings.Repeat("long-path-segment-", 6) + "/.sandman/batches/" + t.Name() + "/batch.sock"
	if len(logical) <= SunPathLimit {
		t.Fatalf("fixture is too short: %d", len(logical))
	}
	return logical
}

// useSharedDir points the package at a private stand-in for /tmp, so a test
// never touches the real per-user directory of whoever runs it.
func useSharedDir(t *testing.T) string {
	t.Helper()
	previous := sharedDir
	t.Cleanup(func() { sharedDir = previous })
	sharedDir = testenv.MkdirShort(t, "sm-sock-")
	return sharedDir
}

func TestListen_LongPathUsesPrivatePerUserDirectory(t *testing.T) {
	shared := useSharedDir(t)
	logical := longPath(t)

	listener, err := Listen(logical)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer listener.Close()

	address := Path(logical)
	dir := filepath.Dir(address)
	if want := filepath.Join(shared, "sandman-"+strconv.Itoa(os.Geteuid())); dir != want {
		t.Fatalf("socket directory = %q, want %q", dir, want)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := info.Mode(), os.ModeDir|0o700; got != want {
		t.Errorf("socket directory mode = %v, want %v", got, want)
	}
	info, err = os.Lstat(address)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := info.Mode(), os.ModeSocket|0o600; got != want {
		t.Errorf("socket mode = %v, want %v", got, want)
	}
}

// The user id has at most ten digits, so the address fits on every host
// whoever runs the daemon.
func TestPath_FitsTheLimitForTheLargestUserID(t *testing.T) {
	if got := len(addressFor(1<<32-1, longPath(t))); got > SunPathLimit {
		t.Fatalf("address length = %d, want at most %d", got, SunPathLimit)
	}
}

// An existing directory is trusted only when it is a real directory that
// belongs to the current user and that nobody else can enter.
func TestListen_RefusesUntrustedDirectory(t *testing.T) {
	cases := map[string]struct {
		prepare func(t *testing.T, dir string)
		want    string
	}{
		"open to other users": {
			prepare: func(t *testing.T, dir string) {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o711); err != nil {
					t.Fatal(err)
				}
			},
			want: "chmod 700",
		},
		"symbolic link": {
			prepare: func(t *testing.T, dir string) {
				if err := os.Symlink(testenv.MkdirShort(t, "sm-sock-"), dir); err != nil {
					t.Fatal(err)
				}
			},
			want: "not a directory",
		},
		"regular file": {
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(dir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "not a directory",
		},
		"another owner": {
			prepare: func(t *testing.T, dir string) {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				// Tests cannot give a directory away, so the process
				// claims to be the user the directory is named after.
			},
			want: "belongs to another user",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			useSharedDir(t)
			if name == "another owner" {
				runAs(t, os.Geteuid()+1)
			}
			logical := longPath(t)
			dir := filepath.Dir(Path(logical))
			tc.prepare(t, dir)
			before, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}

			listener, err := Listen(logical)
			if err == nil {
				listener.Close()
				t.Fatal("Listen() trusted the directory")
			}
			if !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Listen() error = %q, want it to name %s and say %q", err, dir, tc.want)
			}
			after, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if before.Mode() != after.Mode() {
				t.Errorf("mode changed from %v to %v", before.Mode(), after.Mode())
			}
		})
	}
}

// runAs makes the package believe that the process runs as uid.
func runAs(t *testing.T, uid int) {
	t.Helper()
	previous := effectiveUID
	t.Cleanup(func() { effectiveUID = previous })
	effectiveUID = func() int { return uid }
}

// A socket path inside another user's directory is refused before anything is
// created there.
func TestListen_RefusesAnotherUsersDirectory(t *testing.T) {
	useSharedDir(t)
	address := addressFor(os.Geteuid()+1, longPath(t))

	if listener, err := Listen(address); err == nil {
		listener.Close()
		t.Fatal("Listen() bound a socket in another user's directory")
	}
	if _, err := os.Lstat(filepath.Dir(address)); !os.IsNotExist(err) {
		t.Fatalf("Listen() created another user's directory: %v", err)
	}
}
