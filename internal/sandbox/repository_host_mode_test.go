package sandbox

import (
	"path/filepath"
	"testing"

	"github.com/rafaelromao/sandman/internal/testenv"
)

// A repair Run's prompt is the first file written into its run folder.
func TestRepositoryHostSandboxWritePromptCreatesOwnerOnlyRunFolder(t *testing.T) {
	testenv.ClearUmask(t)
	runFolder := filepath.Join(t.TempDir(), "runs", "repair")
	sb := NewRepositoryHostSandbox(t.TempDir(), filepath.Join(runFolder, "task.md"))

	if err := sb.WritePrompt("repair"); err != nil {
		t.Fatal(err)
	}

	testenv.RequireMode(t, runFolder, 0o700)
}
