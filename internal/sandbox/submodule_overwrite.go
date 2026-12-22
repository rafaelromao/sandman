package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/rafaelromao/sandman/internal/hostgit"
)

// OverwrittenSubmodule returns the path of a submodule in worktree whose
// directory holds files and that moving worktree from HEAD to target would
// overwrite, or "" when there is none.
//
// Git deletes what the user has there without a word when target puts a file
// at the submodule's path or at a parent directory, or puts one inside it over
// a directory of the user's. Sandman does not know whether there is anything
// to lose, because hostgit keeps `git status` from looking inside a submodule,
// so callers must not make such a move. Git keeps the directory when target
// only removes the submodule or records another commit for it.
//
// Paths are compared without regard to case, because on a case-insensitive
// file system they name the same directory.
func OverwrittenSubmodule(ctx context.Context, worktree, target string) (string, error) {
	current, err := listTree(ctx, worktree, "HEAD")
	if err != nil {
		return "", err
	}
	var populated []string
	for _, entry := range current {
		if !entry.submodule {
			continue
		}
		files, err := os.ReadDir(filepath.Join(worktree, filepath.FromSlash(entry.path)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("read submodule %q: %w", entry.path, err)
		}
		if len(files) > 0 {
			populated = append(populated, entry.path)
		}
	}
	if len(populated) == 0 {
		return "", nil
	}
	next, err := listTree(ctx, worktree, target)
	if err != nil {
		return "", err
	}
	for _, submodule := range populated {
		at := strings.ToLower(submodule)
		for _, entry := range next {
			path := strings.ToLower(entry.path)
			if path == at && entry.submodule {
				continue
			}
			if path == at || strings.HasPrefix(at, path+"/") || strings.HasPrefix(path, at+"/") {
				return submodule, nil
			}
		}
	}
	return "", nil
}

type treeEntry struct {
	path      string // relative to the top of the tree, with slashes
	submodule bool
}

// listTree lists the files, symbolic links and submodules of commit.
func listTree(ctx context.Context, repo, commit string) ([]treeEntry, error) {
	out, err := hostgit.CommandContext(ctx, repo, "ls-tree", "-r", "-z", "--full-tree", commit).Output()
	if err != nil {
		return nil, fmt.Errorf("list the files of %s: %w", commit, err)
	}
	// Each entry is mode SP type SP object TAB path NUL.
	var entries []treeEntry
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		meta, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		entries = append(entries, treeEntry{path: path, submodule: strings.HasPrefix(meta, "160000 ")})
	}
	return entries, nil
}
