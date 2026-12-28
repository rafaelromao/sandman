//go:build !linux

package library

import "path/filepath"

func place(root string) string { return filepath.Join(root, folder, "worktrees") } // built
