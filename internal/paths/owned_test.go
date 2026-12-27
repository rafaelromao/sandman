package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateOwnedPath_RejectsUnsafeCandidates(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "owned")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(inside, "escape")); err != nil {
		t.Fatal(err)
	}

	for name, candidate := range map[string]string{
		"empty":       "",
		"root":        string(filepath.Separator),
		"relative":    filepath.Join("owned", "batch"),
		"traversal":   filepath.Join(root, "owned", "..", "..", "outside"),
		"symlink":     filepath.Join(inside, "escape", "batch"),
		"trustedroot": inside,
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateOwned(candidate, inside); err == nil {
				t.Fatalf("ValidateOwned(%q) accepted unsafe path", candidate)
			}
		})
	}

	if err := ValidateOwned(filepath.Join(inside, "missing", "batch"), inside); err != nil {
		t.Fatalf("absent owned path rejected: %v", err)
	}
}

func TestValidateOwnedPath_AllowsAbsentTrustedRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing", "owned")
	candidate := filepath.Join(root, "batch")
	if err := ValidateOwned(candidate, root); err != nil {
		t.Fatalf("absent trusted root rejected: %v", err)
	}
}
