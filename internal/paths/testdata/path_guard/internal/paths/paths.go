package paths

import "path/filepath"

type Layout struct{ SandmanDir string }

func (l Layout) RunFolder(runID string) string {
	return filepath.Join(l.SandmanDir, "batches", runID)
}
