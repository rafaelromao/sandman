package paths

import (
	"fmt"
	"path/filepath"
	"strings"
)

// ValidateOwned reports an error unless candidate is an absolute path strictly
// inside one of the trusted roots, both by name and after symbolic links are
// resolved. Neither the candidate nor the root has to exist: the part that
// does is resolved, and the rest is joined to it.
func ValidateOwned(candidate string, roots ...string) error {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || !filepath.IsAbs(candidate) {
		return fmt.Errorf("path must be absolute and non-empty")
	}
	candidate = filepath.Clean(candidate)
	if candidate == string(filepath.Separator) {
		return fmt.Errorf("path must not be filesystem root")
	}
	for _, root := range roots {
		root, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		root = filepath.Clean(root)
		rel, err := filepath.Rel(root, candidate)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		resolvedRoot, err := existingResolvedPath(root)
		if err != nil {
			continue
		}
		resolvedCandidate, err := existingResolvedPath(candidate)
		if err != nil {
			continue
		}
		resolvedRel, err := filepath.Rel(resolvedRoot, resolvedCandidate)
		if err == nil && resolvedRel != "." && resolvedRel != ".." && !strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
			return nil
		}
	}
	return fmt.Errorf("path is outside trusted roots")
}

func existingResolvedPath(path string) (string, error) {
	for current := path; ; current = filepath.Dir(current) {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			rel, relErr := filepath.Rel(current, path)
			if relErr != nil {
				return "", relErr
			}
			return filepath.Join(resolved, rel), nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
	}
}
