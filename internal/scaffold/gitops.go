package scaffold

import (
	"fmt"
	"slices"
	"strings"

	"github.com/rafaelromao/sandman/internal/hostgit"
)

// GitOps abstracts the small slice of git functionality Scaffolder needs
// during init: probe whether a directory is a git worktree, untrack a path
// that should remain on disk but disappear from the index, and read the
// repository's default branch. Production code uses NewDefaultGitOps, which
// shells out to the real `git` binary.
type GitOps interface {
	IsRepo(repoRoot string) bool
	Untrack(repoRoot, path string) error
	// DefaultBranch returns the branch origin/HEAD points to, or "" when
	// it is unknown. It reads local refs only and never contacts the remote.
	DefaultBranch(repoRoot string) string
}

// NewDefaultGitOps returns the production GitOps backed by exec.Command.
func NewDefaultGitOps() GitOps {
	return &defaultGitOps{}
}

type defaultGitOps struct{}

func (g *defaultGitOps) IsRepo(repoRoot string) bool {
	cmd := hostgit.Command("", "-C", repoRoot, "rev-parse", "--git-dir")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}
	return len(strings.TrimSpace(string(out))) > 0
}

func (g *defaultGitOps) DefaultBranch(repoRoot string) string {
	out, err := hostgit.Command("", "-C", repoRoot, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "origin/")
}

// Untrack refuses, as `git rm --cached` does, when that would lose staged
// content that only the index has. It makes the check itself because hostgit
// runs the command with -f: without it Git starts `git status` inside each
// submodule under path, whose configuration can define hooks.
func (g *defaultGitOps) Untrack(repoRoot, path string) error {
	onlyStaged, err := pathsOnlyStaged(repoRoot, path)
	if err != nil {
		return err
	}
	if len(onlyStaged) > 0 {
		return fmt.Errorf("staged content differs from both the file and HEAD, so untracking would lose it: %s; commit, restage or unstage it first", strings.Join(onlyStaged, ", "))
	}
	cmd := hostgit.Command("", "-C", repoRoot, "rm", "--cached", "-r", "--ignore-unmatch", path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git rm --cached %s: %s: %w", path, strings.TrimSpace(string(out)), err)
	}
	return nil
}

// pathsOnlyStaged returns the paths under path whose staged content is neither
// in HEAD nor on disk. A file that is gone from the disk does not count, nor
// does a merge conflict or a file only marked to be added.
func pathsOnlyStaged(repoRoot, path string) ([]string, error) {
	changed := func(args ...string) ([]string, error) {
		args = append([]string{"-C", repoRoot, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=du"}, args...)
		out, err := hostgit.Command("", append(args, "--", path)...).Output()
		if err != nil {
			return nil, fmt.Errorf("git diff %s: %w", path, err)
		}
		return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
	}
	staged, err := changed("--cached")
	if err != nil || len(staged) == 0 {
		return nil, err
	}
	unstaged, err := changed()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(staged, func(name string) bool { return !slices.Contains(unstaged, name) }), nil
}
