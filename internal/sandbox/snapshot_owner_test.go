package sandbox

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func openSnapshot(t *testing.T, parentDir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(filepath.Join(parentDir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

// probeOwner probes the snapshot under parentDir and gives any claim back.
func probeOwner(t *testing.T, parentDir string) SnapshotOwner {
	t.Helper()
	owner, release := ProbeSnapshotOwner(openSnapshot(t, parentDir))
	release()
	return owner
}

const snapshotOwnerChildEnv = "SANDMAN_TEST_SNAPSHOT_OWNER_PARENT"

// TestSnapshotOwnerChild is the owner process of the test below.
func TestSnapshotOwnerChild(t *testing.T) {
	parentDir := os.Getenv(snapshotOwnerChildEnv)
	if parentDir == "" {
		t.Skip("runs only as a child process")
	}
	_, cleanup, err := ResolveConfigMounts(parentDir, []string{filepath.Join(os.Getenv("HOME"), ".agent")}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The lock must not depend on the garbage collector.
	for range 3 {
		runtime.GC()
	}
	os.Stdout.WriteString("ready\n")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	cleanup()
}

func TestSnapshotOwner_OutlivesNothingButItsProcess(t *testing.T) {
	home := t.TempDir()
	writeFileMode(t, filepath.Join(home, ".agent", "auth.json"), "{}", 0600)
	parentDir := t.TempDir()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSnapshotOwnerChild$")
	child.Env = append(os.Environ(), snapshotOwnerChildEnv+"="+parentDir, "HOME="+home)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		_ = child.Process.Kill()
		_ = child.Wait()
		t.Fatalf("owner process said %q, %v", line, err)
	}

	if got := probeOwner(t, parentDir); got != SnapshotInUse {
		t.Errorf("owner of a snapshot whose process runs = %v, want in use", got)
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if got := probeOwner(t, parentDir); got != SnapshotAbandoned {
		t.Errorf("owner of a snapshot whose process was killed = %v, want abandoned", got)
	}
	if _, err := os.Stat(filepath.Join(parentDir, "config", ".agent", "auth.json")); err != nil {
		t.Errorf("probing changed the snapshot: %v", err)
	}
}

func TestProbeSnapshotOwner_HoldsAnAbandonedSnapshotUntilReleased(t *testing.T) {
	parentDir := t.TempDir()
	writeFileMode(t, filepath.Join(parentDir, "config", snapshotOwnerFile), "", 0600)
	root := openSnapshot(t, parentDir)

	owner, release := ProbeSnapshotOwner(root)
	if owner != SnapshotAbandoned {
		t.Fatalf("first probe = %v, want abandoned", owner)
	}
	if got := probeOwner(t, parentDir); got != SnapshotInUse {
		t.Errorf("probe while another one holds the snapshot = %v, want in use", got)
	}
	release()
	if got := probeOwner(t, parentDir); got != SnapshotAbandoned {
		t.Errorf("probe after the release = %v, want abandoned", got)
	}
}

func TestProbeSnapshotOwner_WithoutARegularOwnerFileProvesNothing(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	writeFileMode(t, outside, "", 0600)
	for name, prepare := range map[string]func(path string) error{
		"earlier release":  func(string) error { return nil },
		"directory":        func(path string) error { return os.Mkdir(path, 0700) },
		"link to a file":   func(path string) error { return os.Symlink(outside, path) },
		"named pipe":       func(path string) error { return unix.Mkfifo(path, 0600) },
		"unreadable file":  func(path string) error { return os.WriteFile(path, nil, 0000) },
		"link to nowhere":  func(path string) error { return os.Symlink("missing", path) },
		"link to a member": func(path string) error { return os.Symlink("auth.json", path) },
	} {
		t.Run(name, func(t *testing.T) {
			if name == "unreadable file" && os.Geteuid() == 0 {
				t.Skip("root opens every file")
			}
			parentDir := t.TempDir()
			writeFileMode(t, filepath.Join(parentDir, "config", "auth.json"), "{}", 0600)
			ownerPath := filepath.Join(parentDir, "config", snapshotOwnerFile)
			if err := prepare(ownerPath); err != nil {
				t.Fatal(err)
			}
			_, before := os.Lstat(ownerPath)

			probed := make(chan SnapshotOwner, 1)
			root := openSnapshot(t, parentDir)
			go func() {
				owner, release := ProbeSnapshotOwner(root)
				release()
				probed <- owner
			}()
			select {
			case got := <-probed:
				if got != SnapshotOwnerUnknown {
					t.Errorf("owner = %v, want unknown", got)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the probe blocked")
			}
			if _, after := os.Lstat(ownerPath); os.IsNotExist(before) != os.IsNotExist(after) {
				t.Errorf("the probe changed the owner file: before %v, after %v", before, after)
			}
		})
	}
}

func TestResolveConfigMounts_InterruptedCleanupLeavesAnAbandonedSnapshot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from every directory")
	}
	source := t.TempDir()
	writeFileMode(t, filepath.Join(source, "stuck", "auth.json"), "{}", 0600)
	parentDir := t.TempDir()
	mounts, cleanup, err := ResolveConfigMounts(parentDir, []string{source}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	stuck := filepath.Join(mounts[0].Source, "stuck")
	if err := os.Chmod(stuck, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0700) })

	cleanup()

	if _, err := os.Stat(filepath.Join(stuck, "auth.json")); err != nil {
		t.Fatalf("the cleanup was meant to fail part way: %v", err)
	}
	if got := probeOwner(t, parentDir); got != SnapshotAbandoned {
		t.Errorf("owner after a cleanup that failed part way = %v, want abandoned", got)
	}
}
