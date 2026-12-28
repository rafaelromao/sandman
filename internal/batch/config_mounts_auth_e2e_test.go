//go:build e2e

package batch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// The config snapshot has other modes than the originals and leaves out some
// SSH files, so this checks with the real clients in a real container that a
// remote still authenticates. The key and the token exist only in this test.
func TestContainerConfigSnapshot_RemotesAuthenticate(t *testing.T) {
	if err := exec.Command("podman", "version").Run(); err != nil {
		t.Skip("podman not available")
	}
	image := fmt.Sprintf("sandman-config-auth-test:%d", os.Getpid())
	build := exec.CommandContext(t.Context(), "podman", "build", "-q", "-t", image, "-")
	build.Stdin = strings.NewReader("FROM alpine\nRUN apk add --no-cache git openssh github-cli\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build image: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("podman", "rmi", "-f", image).Run() })

	const (
		port       = "2222"
		serverDir  = "/workspace/server"
		token      = "fake-token-of-this-test"
		repository = "forge:/tmp/repo.git"
	)
	// The tagged tests of this package use /tmp, which is a link on macOS. The
	// Podman machine there shares only its target.
	tempDir := func(t *testing.T) string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	generateKey := func(t *testing.T, path string) (public string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "test", "-f", path).CombinedOutput(); err != nil {
			t.Fatalf("generate throwaway key: %v\n%s", err, out)
		}
		data, err := os.ReadFile(path + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	for _, tt := range []struct {
		scheme  string
		prepare func(t *testing.T, home, worktree string)
		script  string
	}{
		{
			scheme: "ssh",
			prepare: func(t *testing.T, home, worktree string) {
				// The key is reachable only through an included host alias.
				write(t, filepath.Join(worktree, "server", "authorized"), generateKey(t, filepath.Join(home, ".ssh", "keys", "id_test")))
				host := generateKey(t, filepath.Join(worktree, "server", "host_key"))
				write(t, filepath.Join(home, ".ssh", "known_hosts"), "[127.0.0.1]:"+port+" "+host)
				write(t, filepath.Join(home, ".ssh", "config"), "Include conf.d/*.conf\n")
				write(t, filepath.Join(home, ".ssh", "conf.d", "forge.conf"),
					"Host forge\n  HostName 127.0.0.1\n  Port "+port+"\n  User root\n  IdentityFile ~/.ssh/keys/id_test\n  IdentitiesOnly yes\n  BatchMode yes\n")
			},
			// Without the key the same command must fail, or it proves nothing.
			script: `/usr/sbin/sshd -f /dev/null -p ` + port + ` -h ` + serverDir + `/host_key -o StrictModes=no -o AuthorizedKeysFile=` + serverDir + `/authorized
git init -q --bare /tmp/repo.git
git ls-remote ` + repository + ` && echo authenticated
rm /root/.ssh/keys/id_test
git ls-remote ` + repository + ` 2>/dev/null || echo refused without the key`,
		},
		{
			scheme: "https",
			prepare: func(t *testing.T, home, _ string) {
				// As gh leaves it when the token is in the keyring.
				write(t, filepath.Join(home, ".config", "gh", "hosts.yml"), "github.com:\n    user: tester\n    git_protocol: https\n")
			},
			script: `printf 'protocol=https\nhost=github.com\n\n' | GIT_TERMINAL_PROMPT=0 git credential fill`,
		},
	} {
		t.Run(tt.scheme, func(t *testing.T) {
			realHome := os.Getenv("HOME")
			home, worktree := tempDir(t), tempDir(t)
			t.Setenv("HOME", home)
			tt.prepare(t, home, worktree)
			opts, err := buildStartOptions(config.Agent{}, func(string) (string, bool) { return "", false })
			if err != nil {
				t.Fatal(err)
			}
			opts.SSH = tt.scheme == "ssh"
			opts.RemoteScheme = tt.scheme
			cleanup, err := PrepareContainerConfigMounts(t.Context(), worktree, tempDir(t), &opts,
				func(context.Context) (string, error) { return token, nil })
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			for _, mount := range opts.ConfigMounts {
				if strings.HasPrefix(mount.Source, realHome+string(filepath.Separator)) {
					t.Fatalf("mount from the real home: %s", mount.Target)
				}
			}

			// Podman finds its engine and images through the real home.
			t.Setenv("HOME", realHome)
			c, err := sandbox.NewContainerRuntime("podman").Start(t.Context(), image, worktree, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Stop() })
			out, err := exec.CommandContext(t.Context(), "podman", "exec", c.ID(), "sh", "-euc", tt.script).CombinedOutput()
			if err != nil {
				t.Fatalf("in the container: %v\n%s", err, out)
			}
			want := []string{"authenticated\n", "refused without the key\n"}
			if tt.scheme == "https" {
				want = []string{"password=" + token + "\n"}
			}
			for _, line := range want {
				if !strings.Contains(string(out), line) {
					t.Errorf("output does not contain %q:\n%s", line, out)
				}
			}
		})
	}
}
