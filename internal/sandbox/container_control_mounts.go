package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/paths"
)

// controlPathMounts returns the -v values that keep repository control paths
// read-only inside the container, which otherwise sees the whole repository
// read-write at ContainerWorkspaceMount:
//
//   - .git/hooks, so a hook planted in the default location cannot run in a
//     later git command on the host;
//   - .sandman, which only Sandman on the host writes.
//
// The worktree directory is mounted again, read-write, over the read-only
// .sandman so agents can still edit their worktrees and Tasks. worktreeDir is
// resolved like paths.Layout.WorktreeDir.
//
// Only a .git or .sandman that is a real directory is protected. One that is
// missing, a file (a linked worktree's .git) or a symlink gets no mount, and
// nothing is created under it. A missing .git/hooks or worktree directory is
// created first: a bind mount needs its source, and the container starts
// before WorktreeSandbox.Start creates the worktree base.
func controlPathMounts(absRepo, worktreeDir string) ([]string, error) {
	var mounts []string
	gitDir := filepath.Join(absRepo, ".git")
	if isRealDir(gitDir) {
		hooks := filepath.Join(gitDir, "hooks")
		if err := os.Mkdir(hooks, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("create %s: %w", hooks, err)
		}
		if isRealDir(hooks) {
			mounts = append(mounts, hooks+":"+filepath.Join(ContainerWorkspaceMount, ".git", "hooks")+":ro")
		}
	}

	sandmanDir := filepath.Join(absRepo, ".sandman")
	if !isRealDir(sandmanDir) {
		return mounts, nil
	}
	// Containment is decided on resolved paths, so a repository reached
	// through a symlink (macOS /var is /private/var) still gets a writable
	// worktree directory.
	resolvedRepo := resolveBase(absRepo)
	resolvedSandman := filepath.Join(resolvedRepo, ".sandman")
	worktrees, err := canonicalWorktreePath(paths.NewLayout(&config.Config{WorktreeDir: worktreeDir}, absRepo).WorktreeDir)
	if err != nil {
		return nil, fmt.Errorf("resolve worktree directory: %w", err)
	}
	if worktrees == resolvedSandman {
		// .sandman is the worktree directory itself, so it stays writable.
		return mounts, nil
	}
	mounts = append(mounts, sandmanDir+":"+filepath.Join(ContainerWorkspaceMount, ".sandman")+":ro")
	if !isStrictDescendant(resolvedSandman, worktrees) {
		// A worktree directory outside .sandman stays writable through the
		// repository mount, or stays invisible when it is outside the
		// repository.
		return mounts, nil
	}
	// The nested mount lasts as long as the container because Sandman never
	// removes the worktree base, only the worktrees inside it. A base removed
	// and recreated while the container runs would show through the read-only
	// .sandman mount instead.
	if err := os.MkdirAll(worktrees, 0o755); err != nil {
		return nil, fmt.Errorf("create worktree directory %s: %w", worktrees, err)
	}
	rel, err := filepath.Rel(resolvedRepo, worktrees)
	if err != nil {
		return nil, fmt.Errorf("resolve worktree directory: %w", err)
	}
	return append(mounts, worktrees+":"+filepath.Join(ContainerWorkspaceMount, rel)), nil
}

// isRealDir reports whether path is a directory and not a symlink.
func isRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// isStrictDescendant reports whether path is below dir. Both must be clean.
func isStrictDescendant(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
