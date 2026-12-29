package library

import (
	"fmt"
	"os"
	"path"
	files "path/filepath"

	"example.com/planted/internal/paths"
	"example.com/planted/names"
)

const folder = ".sandman"

const (
	wholeTask = "./.sandman/task.md"              // built
	joined    = folder + "/" + "task.md"          // built
	separated = folder + string(os.PathSeparator) // only a part
	fromParts = separated + "worktrees"           // built
)

var parent = files.Join("repository", folder)

type daemon struct{ BaseDir string }

func built(worktree, branch string, layout paths.Layout, d daemon) []string {
	const task = "task.md"
	local := files.Join(worktree, ".sandman")
	return []string{
		files.Join(worktree, ".sandman", "task.md"),           // built
		files.Join(".", ".sandman", "task.md"),                // built
		files.Join(worktree, `.sandman`, "./task.md"),         // built
		files.Join(worktree, ".sandman", "worktrees", "b"),    // built
		path.Join(worktree, ".sandman", "task.md"),            // built
		path.Join(worktree, ".sandman/worktrees"),             // built
		files.Join(files.Join(worktree, folder), "task.md"),   // built
		files.Join(worktree, folder, task),                    // built
		files.Join(worktree, names.Folder, names.Task),        // built
		files.Join(worktree, names.Folder, names.Worktrees),   // built
		files.Join(local, "task.md"),                          // built
		files.Join(parent, "worktrees", branch),               // built
		files.Join(layout.SandmanDir, "task.md"),              // built
		files.Join(d.BaseDir, "worktrees"),                    // built
		layout.SandmanDir + "/worktrees",                      // built
		worktree + "/.sandman/task.md",                        // built
		worktree + ("/.sandman/" + task),                      // built
		worktree + string(files.Separator) + separated + task, // built
		folder + string(files.Separator) + task,               // built
		".sandman/worktrees/" + branch,                        // built
		fmt.Sprintf("%s/.sandman/task.md", worktree),          // built
		fmt.Sprint(len(files.Join(worktree, folder, task))),   // built
	}
}
