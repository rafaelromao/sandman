package library

import (
	"fmt"
	"path/filepath"
	"strings"

	"example.com/planted/internal/paths"
	"example.com/planted/names"
)

// The copy of a Task in a Run folder is another file, .git/worktrees belongs to
// Git, and a name that holds a whole path is not a second spelling of it.
func allowed(worktree, runFolder string, layout paths.Layout) []string {
	return []string{
		filepath.Join(runFolder, "task.md"),
		filepath.Join(layout.RunFolder("run"), "task.md"),
		filepath.Join(worktree, ".sandman", "runs", "task.md"),
		filepath.Join(worktree, ".sandman", runFolder, "task.md"),
		filepath.Join(worktree, ".sandman", "task-history", "task.md"),
		filepath.Join(worktree, ".sandman", "task-anchors"),
		filepath.Join(worktree, ".sandman", "worktrees-old"),
		filepath.Join(worktree, "my.sandman", "task.md"),
		filepath.Join(worktree, ".git", "worktrees"),
		filepath.Join(worktree, wholeTask),
		filepath.Join(worktree, names.DefaultDir, "branch"),
		"see <worktree>/.sandman/task.md",
		fmt.Sprintf("read %s/.sandman/task.md: %d", worktree, 1),
		"Keep the plan in " + "`.sandman/task.md`" + " and update it.",
		strings.Join([]string{".sandman", "task.md"}, ", "),
	}
}

func shadowed(folder string) string {
	return filepath.Join(folder, "task.md")
}

// The guard does not follow an assignment.
func assigned() string {
	var folder string
	folder = ".sandman"
	return filepath.Join(folder, "worktrees")
}
