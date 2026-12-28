package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// CleanupStaleRunSnapshots removes the config snapshots that no process uses
// any more: `config/` in a batch folder and `config/` in each of its Run
// folders. They hold credentials copied from the host, so they must not pile
// up after crashes. Nothing else in those folders changes.
//
// A snapshot goes when its owner process is gone, as sandbox.ProbeSnapshotOwner
// proves it, also when that process crashed before it could log a terminal
// event. Where that proof is missing, as for a snapshot from an earlier release
// or another host, its batch must have no live socket and every Run it served
// must be terminal by events.RunState.IsTerminal. Where a live batch socket
// contradicts the proof, those Runs must be terminal as well. Anything less
// counts as live.
//
// It returns the number of snapshots removed, and an error that joins one line
// for each snapshot that it left behind without proof that it is in use. The
// count is valid along with the error.
func CleanupStaleRunSnapshots(baseDir string, log events.EventLog) (int, error) {
	return cleanupStaleRunSnapshots(baseDir, log, nil)
}

// cleanupStaleRunSnapshots is CleanupStaleRunSnapshots with beforeRemove, which
// tests use to act between the decision about a snapshot and its removal.
func cleanupStaleRunSnapshots(baseDir string, log events.EventLog, beforeRemove func(path string)) (int, error) {
	baseDir, err := filepath.Abs(baseDir)
	if err != nil {
		return 0, err
	}
	s := &snapshotSweep{
		layout:       layoutForBaseDir(baseDir),
		beforeRemove: beforeRemove,
		// Read at most once, and only when a snapshot needs it.
		runStates: sync.OnceValues(func() (map[string]events.RunState, error) { return events.ReadRunStates(log) }),
	}
	s.idx, s.idxErr = batchindex.Load(s.layout.BatchesIndexPath)
	if s.idxErr != nil {
		s.report("read %s: %w", s.layout.BatchesIndexPath, s.idxErr)
		s.idx = &batchindex.Index{}
	}
	for _, dir := range s.batchDirs() {
		s.sweepBatch(dir)
	}
	return s.removed, errors.Join(s.errs...)
}

// snapshotSweep is one pass over the batch folders of a repository. It opens
// every directory below a trusted root one level at a time and never through a
// symbolic link, and it removes a snapshot through the directories it opened,
// so that swapping one for a link cannot lead it anywhere else.
type snapshotSweep struct {
	layout       paths.Layout
	idx          *batchindex.Index
	idxErr       error
	runStates    func() (map[string]events.RunState, error)
	beforeRemove func(path string)
	removed      int
	errs         []error
}

func (s *snapshotSweep) report(format string, args ...any) {
	s.errs = append(s.errs, fmt.Errorf(format, args...))
}

// batchDirs returns the sorted batch folders to visit: those in batches/ and
// archive/, and those that the index places elsewhere under .sandman/.
func (s *snapshotSweep) batchDirs() []string {
	var dirs []string
	for _, root := range []string{s.layout.BatchesDir, s.layout.ArchiveDir} {
		entries, err := os.ReadDir(root)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				s.report("read %s: %w", root, err)
			}
			continue
		}
		for _, entry := range entries {
			dirs = append(dirs, filepath.Join(root, entry.Name()))
		}
	}
	for _, batch := range s.idx.Batches {
		dir, owned := s.ownedDir(batch.Location(s.layout).Dir)
		if !owned {
			s.reportForeignSnapshots(dir)
			continue
		}
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// ownedDir spells dir as a path below the .sandman directory, and reports
// whether it is one. The index can hold a path through a link to .sandman, or
// the resolved path behind one.
func (s *snapshotSweep) ownedDir(dir string) (string, bool) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return dir, false
	}
	if _, ok := below(s.layout.SandmanDir, dir); ok {
		return dir, true
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return dir, false
	}
	resolved := filepath.Join(parent, filepath.Base(dir))
	for _, root := range s.roots() {
		target, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if rel, ok := below(target, resolved); ok {
			return filepath.Join(root, rel), true
		}
	}
	return dir, false
}

// roots are the directories Sandman trusts to be where they say, innermost
// first. A user can put any of them on another disk with a link.
func (s *snapshotSweep) roots() []string {
	return []string{s.layout.BatchesDir, s.layout.ArchiveDir, s.layout.SandmanDir}
}

// below returns the path of dir relative to root when dir is inside it.
func below(root, dir string) (string, bool) {
	rel, err := filepath.Rel(root, dir)
	return rel, err == nil && rel != "." && filepath.IsLocal(rel)
}

// reportForeignSnapshots names the snapshots of a batch folder outside
// .sandman/, which is not Sandman's to delete from.
func (s *snapshotSweep) reportForeignSnapshots(dir string) {
	folders := []string{dir}
	runs, err := os.ReadDir(filepath.Join(dir, "runs"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.report("read %s: %w", filepath.Join(dir, "runs"), err)
	}
	for _, run := range runs {
		folders = append(folders, filepath.Join(dir, "runs", run.Name()))
	}
	for _, folder := range folders {
		path := filepath.Join(folder, sandbox.SnapshotDirName)
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			s.report("kept %s: it is outside %s; delete this folder if no Sandman process uses it", path, s.layout.SandmanDir)
		}
	}
}

func (s *snapshotSweep) sweepBatch(dir string) {
	batch := s.openBatch(dir)
	if batch == nil {
		return
	}
	defer batch.Close()
	s.sweepSnapshot(batch, dir, func() string { return s.batchMayBeLive(batch, dir) }, dir)

	runs := s.openDir(batch, "runs", filepath.Join(dir, "runs"))
	if runs == nil {
		return
	}
	defer runs.Close()
	names, err := readNames(runs)
	if err != nil {
		s.report("read %s: %w", filepath.Join(dir, "runs"), err)
	}
	for _, runID := range names {
		runDir := filepath.Join(dir, "runs", runID)
		run := s.openDir(runs, runID, runDir)
		if run == nil {
			continue
		}
		s.sweepSnapshot(run, runDir, func() string { return s.runsMayBeLive(runID) }, dir)
		_ = run.Close()
	}
}

// openBatch opens a batch folder from the innermost trusted root around it.
func (s *snapshotSweep) openBatch(dir string) *os.Root {
	for _, path := range s.roots() {
		rel, ok := below(path, dir)
		if !ok {
			continue
		}
		folder, err := os.OpenRoot(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				s.report("open %s: %w", path, err)
			}
			return nil
		}
		for name := range strings.SplitSeq(rel, string(filepath.Separator)) {
			path = filepath.Join(path, name)
			next := s.openDir(folder, name, path)
			_ = folder.Close()
			if next == nil {
				return nil
			}
			folder = next
		}
		return folder
	}
	return nil
}

// openDir opens the directory name in parent. It returns nil when there is
// none, and reports a link instead of following it.
func (s *snapshotSweep) openDir(parent *os.Root, name, path string) *os.Root {
	dir, err := atomicfs.OpenDirIn(parent, name)
	switch {
	case err == nil:
		return dir
	case errors.Is(err, os.ErrNotExist):
	case errors.Is(err, atomicfs.ErrNotDir):
		if info, statErr := parent.Lstat(name); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			s.report("skipped %s: it is a symbolic link, which the cleanup of config snapshots does not follow", path)
		}
	default:
		s.report("open %s: %w", path, err)
	}
	return nil
}

func readNames(dir *os.Root) ([]string, error) {
	file, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	names, err := file.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}

// sweepSnapshot removes the snapshot of one batch or Run folder unless it is or
// may be in use. mayBeLive gives the reason to keep one that the owner lock and
// the batch socket do not settle, or "" when every Run it served is terminal.
func (s *snapshotSweep) sweepSnapshot(folder *os.Root, folderPath string, mayBeLive func() string, batchDir string) {
	path := filepath.Join(folderPath, sandbox.SnapshotDirName)
	snapshot := s.openDir(folder, sandbox.SnapshotDirName, path)
	if snapshot == nil {
		return
	}
	defer snapshot.Close()
	owner, release := sandbox.ProbeSnapshotOwner(snapshot)
	defer release()
	if owner == sandbox.SnapshotInUse {
		return
	}
	// A batch listens before it creates a snapshot, so the batch of a snapshot
	// that was there before this probe already listened.
	batchIsLive := IsRunActive(batchDir)
	switch {
	case owner == sandbox.SnapshotAbandoned && !batchIsLive:
		// Nobody is left who could use it.
	case owner == sandbox.SnapshotOwnerUnknown && batchIsLive:
		return
	default:
		if reason := mayBeLive(); reason != "" {
			if !batchIsLive {
				s.report("kept %s: %s; delete this folder if no Sandman process uses it", path, reason)
			}
			return
		}
	}
	if s.beforeRemove != nil {
		s.beforeRemove(path)
	}
	if err := sandbox.RemoveSnapshot(folder, snapshot); err != nil {
		s.report("remove %s: %w", path, err)
		return
	}
	s.removed++
}

// runsMayBeLive returns why not all of these Runs are known to be over.
func (s *snapshotSweep) runsMayBeLive(runIDs ...string) string {
	states, err := s.runStates()
	if err != nil {
		return err.Error()
	}
	for _, id := range runIDs {
		state, known := states[id]
		if !known {
			return fmt.Sprintf("the event log has nothing about Run %s", id)
		}
		if !state.IsTerminal() {
			return fmt.Sprintf("Run %s has not finished (if it crashed, `sandman clean --stale` recovers it)", id)
		}
	}
	return ""
}

// batchMayBeLive returns why not every Run of the batch in dir is known to be
// over. It collects them from every record there is, because a Run can be
// missing from any of them: one that still waits for its turn has no event.
func (s *snapshotSweep) batchMayBeLive(batch *os.Root, dir string) string {
	if s.idxErr != nil {
		return "the batch index cannot be read"
	}
	manifest, err := ReadManifest(dir)
	if err != nil {
		return fmt.Sprintf("its batch manifest cannot be read: %v", err)
	}
	states, err := s.runStates()
	if err != nil {
		return err.Error()
	}
	runIDs := map[string]bool{}
	runs, err := atomicfs.OpenDirIn(batch, "runs")
	if err == nil {
		var names []string
		names, err = readNames(runs)
		_ = runs.Close()
		for _, name := range names {
			runIDs[name] = true
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Sprintf("its Run folders cannot be read: %v", err)
	}
	batchIDs := map[string]bool{filepath.Base(dir): true}
	for _, entry := range s.idx.Batches {
		if entryDir, _ := s.ownedDir(entry.Location(s.layout).Dir); entryDir != dir {
			continue
		}
		batchIDs[entry.ID] = true
		for _, run := range entry.Runs {
			runIDs[run.RunID] = true
		}
	}
	for id, state := range states {
		if batchIDs[id] || batchIDs[state.BatchID()] || s.idx.MatchesBatchLocation(s.layout, state.BatchID(), dir) {
			runIDs[id] = true
		}
	}
	if len(runIDs) == 0 {
		return "nothing says which Runs it served"
	}
	covered := map[int]bool{}
	ids := make([]string, 0, len(runIDs))
	for id := range runIDs {
		ids = append(ids, id)
		covered[states[id].IssueNumber()] = true
	}
	slices.Sort(ids)
	if reason := s.runsMayBeLive(ids...); reason != "" {
		return reason
	}
	for _, issue := range manifest.Issues {
		if !covered[issue] {
			return fmt.Sprintf("the event log has no Run for issue #%d", issue)
		}
	}
	return ""
}
