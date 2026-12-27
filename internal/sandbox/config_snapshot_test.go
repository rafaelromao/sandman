package sandbox

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// writeFileMode creates a file with exactly this mode, whatever the umask.
func writeFileMode(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// snapshotModes returns the permission bits of every entry under dir, keyed
// by its slash-separated path relative to dir.
func snapshotModes(t *testing.T, dir string) map[string]os.FileMode {
	t.Helper()
	modes := map[string]os.FileMode{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		modes[filepath.ToSlash(rel)] = info.Mode().Perm()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return modes
}

func TestResolveConfigMounts_SnapshotIsPrivateToItsOwner(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	agentDir := filepath.Join(home, ".agent")
	writeFileMode(t, filepath.Join(agentDir, "world-readable.json"), "{}", 0644)
	writeFileMode(t, filepath.Join(agentDir, "world-writable.json"), "{}", 0666)
	writeFileMode(t, filepath.Join(agentDir, "read-only.json"), "{}", 0400)
	writeFileMode(t, filepath.Join(agentDir, "nested", "private.json"), "{}", 0600)
	writeFileMode(t, filepath.Join(agentDir, "hooks", "hook.sh"), "#!/bin/sh\n", 0755)
	writeFileMode(t, filepath.Join(agentDir, "hooks", "read-only-hook.sh"), "#!/bin/sh\n", 0555)
	writeFileMode(t, filepath.Join(agentDir, "hooks", "not-for-owner.sh"), "#!/bin/sh\n", 0655)
	settings := filepath.Join(home, ".agent.json")
	writeFileMode(t, settings, "{}", 0644)

	parentDir := t.TempDir()
	_, cleanup, err := ResolveConfigMounts(parentDir, []string{agentDir}, []string{settings}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	modes := snapshotModes(t, filepath.Join(parentDir, "config"))
	for path, want := range map[string]os.FileMode{
		".":                              0700,
		".agent":                         0700,
		".agent/nested":                  0700,
		".agent/hooks":                   0700,
		".agent.json":                    0600,
		".agent/world-readable.json":     0600,
		".agent/world-writable.json":     0600,
		".agent/read-only.json":          0600,
		".agent/nested/private.json":     0600,
		".agent/hooks/hook.sh":           0700,
		".agent/hooks/read-only-hook.sh": 0700,
		".agent/hooks/not-for-owner.sh":  0600,
	} {
		got, ok := modes[path]
		if !ok {
			t.Errorf("%s is missing from the snapshot", path)
			continue
		}
		if got != want {
			t.Errorf("mode of %s = %04o, want %04o", path, got, want)
		}
	}
	for path, mode := range modes {
		if mode&0077 != 0 {
			t.Errorf("%s has mode %04o, which gives access to group or others", path, mode)
		}
	}
}

// readerFunc runs a check when the copy first asks for content.
type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestWriteSnapshotFile_IsPrivateBeforeItHoldsContent(t *testing.T) {
	for name, existing := range map[string]bool{"new file": false, "over a readable file": true} {
		t.Run(name, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "id_test")
			if existing {
				writeFileMode(t, dst, "old and longer content", 0644)
			}
			checked := false
			source := readerFunc(func(p []byte) (int, error) {
				if checked {
					return 0, io.EOF
				}
				checked = true
				info, err := os.Stat(dst)
				if err != nil {
					return 0, err
				}
				if got := info.Mode().Perm(); got != 0600 {
					t.Errorf("mode before the first byte = %04o, want 0600", got)
				}
				return copy(p, "fake"), nil
			})
			if err := writeSnapshotFile(dst, source, 0644); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(dst)
			if err != nil {
				t.Fatal(err)
			}
			if !checked || string(got) != "fake" {
				t.Fatalf("content = %q (source read: %v), want %q", got, checked, "fake")
			}
		})
	}
}

func TestResolveConfigMounts_ReplacesAnOpenSnapshot(t *testing.T) {
	source := t.TempDir()
	writeFileMode(t, filepath.Join(source, "auth.json"), "{}", 0600)
	parentDir := t.TempDir()
	published := filepath.Join(parentDir, "config")
	writeFileMode(t, filepath.Join(published, "left-behind"), "old", 0644)
	if err := os.Chmod(published, 0755); err != nil {
		t.Fatal(err)
	}

	_, cleanup, err := ResolveConfigMounts(parentDir, []string{source}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	modes := snapshotModes(t, published)
	if modes["."] != 0700 {
		t.Errorf("mode of the replaced snapshot = %04o, want 0700", modes["."])
	}
	if _, ok := modes["left-behind"]; ok {
		t.Error("a file of the earlier attempt is still in the snapshot")
	}
}
