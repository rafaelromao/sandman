package review

import (
	"path/filepath"

	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
)

// sweepStaleSnapshots removes the config snapshots that earlier processes left
// behind. The daemon can run for weeks without anyone starting `sandman run`,
// so it cannot leave that to others. A failed sweep never stops reviews.
func (d *Daemon) sweepStaleSnapshots() {
	log := &events.JSONLLogger{Path: filepath.Join(d.BaseDir, "events.jsonl")}
	removed, err := daemon.CleanupStaleRunSnapshots(d.BaseDir, log)
	if removed > 0 {
		d.logf("removed %d stale config snapshot(s) from previous runs", removed)
	}
	if err != nil {
		d.logf("warning: cleanup stale run snapshots: %v", err)
	}
}
