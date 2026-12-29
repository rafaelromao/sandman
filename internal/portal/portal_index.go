package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/runid"
)

const portalRunsSnapshotTTL = 250 * time.Millisecond
const portalRunsIndexMaxSocketReaders = 4

type portalRunsIndex struct {
	repoRoot          string
	eventLog          events.EventLog
	view              *portalRunsView
	mu                sync.Mutex
	snapshotAt        time.Time
	snapshotReady     bool
	snapshotCache     []portalRun
	snapshotSourceKey string
	snapshotETag      string
	snapshotVersion   string
}

type portalSummaryState struct {
	eventsList      []events.Event
	runStates       []events.RunState
	eventsByRun     map[string][]portalEvent
	activeInstances []portalActiveRun
	batchesIndex    *batchindex.Index
	sourceKey       string
}

type portalSummaryResponse struct {
	Runs        []portalRun
	ETag        string
	NotModified bool
}

type portalReviewEvidenceFingerprint struct {
	Path    string    `json:"path"`
	Exists  bool      `json:"exists"`
	Size    int64     `json:"size,omitempty"`
	ModTime time.Time `json:"modTime,omitempty"`
}

func newPortalRunsIndex(repoRoot string, eventLog events.EventLog, view *portalRunsView) *portalRunsIndex {
	return &portalRunsIndex{
		repoRoot: repoRoot,
		eventLog: eventLog,
		view:     view,
	}
}

func (idx *portalRunsIndex) Snapshot(ctx context.Context) ([]portalRun, error) {
	response, err := idx.snapshot(ctx, "", false)
	return response.Runs, err
}

func (idx *portalRunsIndex) SummarySnapshot(ctx context.Context, ifNoneMatch string) (portalSummaryResponse, error) {
	return idx.snapshot(ctx, ifNoneMatch, true)
}

func (idx *portalRunsIndex) snapshot(ctx context.Context, ifNoneMatch string, summary bool) (portalSummaryResponse, error) {
	list, version, cached, err := idx.readSnapshot(ifNoneMatch, summary)
	if err != nil {
		return portalSummaryResponse{}, err
	}
	if cached != nil {
		return *cached, nil
	}
	state, err := idx.loadSummaryProbe(list)
	if err != nil {
		return portalSummaryResponse{}, err
	}

	idx.mu.Lock()
	if summary && idx.snapshotReady && version != "" && version == idx.snapshotVersion && state.sourceKey == idx.snapshotSourceKey {
		runs := portalSummaryRuns(idx.snapshotCache)
		etag := idx.snapshotETag
		idx.mu.Unlock()
		if etag != "" && etagMatches(ifNoneMatch, etag) {
			return portalSummaryResponse{ETag: etag, NotModified: true}, nil
		}
		return portalSummaryResponse{Runs: runs, ETag: etag}, nil
	}
	idx.mu.Unlock()

	state.activeInstances = idx.hydrateActiveRunOutputs(ctx, state.activeInstances)
	runs, err := idx.view.computeWithActiveRunsAndIndex(idx.repoRoot, state.eventsList, state.eventsByRun, state.activeInstances, state.batchesIndex)
	if err != nil {
		return portalSummaryResponse{}, err
	}
	etag, err := portalSummaryETag(idx.repoRoot, runs)
	if err != nil {
		return portalSummaryResponse{}, err
	}

	idx.mu.Lock()
	idx.snapshotAt = time.Now()
	idx.snapshotReady = true
	idx.snapshotCache = clonePortalRuns(runs)
	idx.snapshotSourceKey = state.sourceKey
	idx.snapshotVersion = version
	idx.snapshotETag = etag
	idx.mu.Unlock()
	if !summary {
		return portalSummaryResponse{Runs: clonePortalRuns(runs)}, nil
	}
	if etag != "" && etagMatches(ifNoneMatch, etag) {
		return portalSummaryResponse{ETag: etag, NotModified: true}, nil
	}
	return portalSummaryResponse{Runs: portalSummaryRuns(runs), ETag: etag}, nil
}

// Both views and streams may reuse a projection only after the injected
// log confirms its version. An unversioned log always needs a fresh fold.
func readPortalEvents(log events.EventLog, previous string) ([]events.Event, string, error) {
	if versioned, ok := log.(interface {
		ReadSince(string) ([]events.Event, string, error)
	}); ok {
		return versioned.ReadSince(previous)
	}
	list, err := log.Read()
	return list, "", err
}

func (idx *portalRunsIndex) readSnapshot(ifNoneMatch string, summary bool) ([]events.Event, string, *portalSummaryResponse, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var previous string
	if (idx.snapshotReady || len(idx.snapshotCache) > 0) && time.Since(idx.snapshotAt) < portalRunsSnapshotTTL &&
		(!summary || (idx.snapshotETag != "" && etagMatches(ifNoneMatch, idx.snapshotETag))) {
		previous = idx.snapshotVersion
	}
	list, version, err := readPortalEvents(idx.eventLog, previous)
	if err != nil {
		return nil, "", nil, fmt.Errorf("read event log: %w", err)
	}
	if previous == "" || previous != version {
		return list, version, nil, nil
	}
	if summary {
		return nil, version, &portalSummaryResponse{ETag: idx.snapshotETag, NotModified: true}, nil
	}
	return nil, version, &portalSummaryResponse{Runs: clonePortalRuns(idx.snapshotCache)}, nil
}

func (idx *portalRunsIndex) loadSummaryProbe(eventsList []events.Event) (portalSummaryState, error) {
	eventsByRun := idx.view.groupEventsByRun(eventsList)
	runStates := events.ProjectRunStates(eventsList)
	activeInstances, err := idx.view.discoverActiveRuns(idx.repoRoot, eventsByRun)
	if err != nil {
		return portalSummaryState{}, err
	}
	batchesIndex := idx.view.loadBatchesIndex(idx.repoRoot)
	sourceKey, err := portalSummarySourceKey(idx.repoRoot, runStates, activeInstances, batchesIndex)
	if err != nil {
		return portalSummaryState{}, err
	}
	return portalSummaryState{
		eventsList:      eventsList,
		runStates:       runStates,
		eventsByRun:     eventsByRun,
		activeInstances: activeInstances,
		batchesIndex:    batchesIndex,
		sourceKey:       sourceKey,
	}, nil
}

func (idx *portalRunsIndex) hydrateActiveRunOutputs(ctx context.Context, instances []portalActiveRun) []portalActiveRun {
	sem := make(chan struct{}, portalRunsIndexMaxSocketReaders)
	var wg sync.WaitGroup
	for i := range instances {
		if instances[i].SocketPath == "" {
			continue
		}
		select {
		case <-ctx.Done():
			return instances
		default:
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			instances[i].LiveOutput = idx.view.readPortalSocketOutput(instances[i].SocketPath)
		}(i)
	}
	wg.Wait()
	return instances
}

func (idx *portalRunsIndex) FindByKey(ctx context.Context, runKey string) (portalRun, error) {
	runs, err := idx.Snapshot(ctx)
	if err != nil {
		return portalRun{}, err
	}
	for _, run := range runs {
		if run.Key == runKey {
			return run, nil
		}
	}
	return portalRun{}, &portalAbortError{status: 404, message: fmt.Sprintf("run %q not found", runKey)}
}

func (idx *portalRunsIndex) Invalidate() {
	idx.mu.Lock()
	idx.snapshotAt = time.Time{}
	idx.snapshotReady = false
	idx.snapshotCache = nil
	idx.mu.Unlock()
}

func portalSummarySourceKey(repoRoot string, runStates []events.RunState, activeInstances []portalActiveRun, batchesIndex *batchindex.Index) (string, error) {
	type summaryActiveFingerprint struct {
		portalActiveRun
		LastOutputAt time.Time `json:"lastOutputAt,omitempty"`
	}
	activeStates := make([]events.RunState, 0, len(runStates))
	for _, runState := range runStates {
		if runState.IsActive() {
			activeStates = append(activeStates, runState)
		}
	}
	matches := (&portalRunsView{}).matchActiveRuns(activeInstances, activeStates)
	activeFingerprint := make([]summaryActiveFingerprint, len(matches))
	for i := range matches {
		match := matches[i]
		active := match.instance
		active.LiveOutput = ""
		runID := active.RunID
		batchID := active.BatchID
		startedAt := active.ModTime
		if startedAt.IsZero() {
			startedAt = active.StartedAt
		}
		if match.state != nil {
			runID = match.state.RunID
			startedAt = match.state.Started.Timestamp
			// Resolve batchID from the event payload's batch_id (with
			// "+N" on-disk suffix for multi-issue batches) first, and
			// only fall back to active.BatchID when the payload has no
			// batch_id. The active instance's BatchID comes from
			// manifest.BatchId, which equals the per-row RunID for the
			// first issue (ADR-0036) and does not match the on-disk
			// directory name; using it for the log-path locator makes
			// the summary ETag stat miss the real per-row log file
			// (issue #1715).
			batchID = match.state.BatchID()
			if batchID == "" {
				if active.BatchID != "" {
					batchID = active.BatchID
				} else {
					batchID = runid.BatchPrefix(runID)
				}
			}
		}
		activeFingerprint[i] = summaryActiveFingerprint{
			portalActiveRun: active,
			LastOutputAt:    portalLastOutputAt(portalSummaryLogPath(repoRoot, batchesIndex, active, batchID, runID), startedAt),
		}
	}
	payload, err := json.Marshal(struct {
		RunStates       []events.RunState                 `json:"runStates"`
		ActiveInstances []summaryActiveFingerprint        `json:"activeInstances"`
		BatchesIndex    *batchindex.Index                 `json:"batchesIndex,omitempty"`
		ReviewEvidence  []portalReviewEvidenceFingerprint `json:"reviewEvidence,omitempty"`
	}{
		RunStates:       runStates,
		ActiveInstances: activeFingerprint,
		BatchesIndex:    batchesIndex,
		ReviewEvidence:  portalReviewEvidence(repoRoot, runStates, batchesIndex),
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func portalSummaryLogPath(repoRoot string, idx *batchindex.Index, active portalActiveRun, batchID, runID string) string {
	if dir := persistedRunDir(repoRoot, idx, batchID, runID); dir != "" {
		return (paths.RunLocation{ID: runID, Dir: dir}).LogPath()
	}
	if active.Dir != "" {
		return (paths.BatchLocation{Dir: active.Dir}).Run(runID).LogPath()
	}
	return paths.NewLayout(nil, repoRoot).RunLogPath(batchID, runID)
}

func portalReviewEvidence(repoRoot string, runStates []events.RunState, idx *batchindex.Index) []portalReviewEvidenceFingerprint {
	runDirs := make(map[string]struct{})
	layout := paths.NewLayout(nil, repoRoot)
	if idx != nil {
		for i := range idx.Batches {
			batch := &idx.Batches[i]
			if batch.Kind != batchindex.KindReview || batch.Path == "" {
				continue
			}
			for _, record := range batch.Runs {
				if record.RunID == "" {
					continue
				}
				runDir := batch.RunLocation(layout, record.RunID).Dir
				runDirs[runDir] = struct{}{}
			}
			entries, err := os.ReadDir(batch.Location(layout).RunsDir())
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if entry.IsDir() {
					runDirs[batch.RunLocation(layout, entry.Name()).Dir] = struct{}{}
				}
			}
		}
	}
	for _, runState := range runStates {
		if !runState.IsReview() || runState.RunID == "" {
			continue
		}
		batchID := runState.BatchID()
		if runDir := persistedRunDir(repoRoot, idx, batchID, runState.RunID); runDir != "" {
			runDirs[runDir] = struct{}{}
		} else if batchID != "" {
			runDirs[layout.RunFolder(batchID, runState.RunID)] = struct{}{}
		}
	}

	dirs := make([]string, 0, len(runDirs))
	for runDir := range runDirs {
		dirs = append(dirs, runDir)
	}
	sort.Strings(dirs)
	fingerprints := make([]portalReviewEvidenceFingerprint, 0, len(dirs)*3)
	for _, runDir := range dirs {
		appendReviewEvidenceFingerprint(&fingerprints, filepath.Join(runDir, "run.json"))
		appendReviewEvidenceFingerprint(&fingerprints, filepath.Join(runDir, "review-state.json"))
		appendReviewEvidenceFingerprint(&fingerprints, filepath.Join(runDir, "decision.md"))
		manifest, err := batchindex.ReadManifest(runDir)
		if err == nil && strings.TrimSpace(manifest.WorktreePath) != "" {
			appendReviewEvidenceFingerprint(&fingerprints, filepath.Join(manifest.WorktreePath, "decision.md"))
		}
	}
	return fingerprints
}

func appendReviewEvidenceFingerprint(fingerprints *[]portalReviewEvidenceFingerprint, path string) {
	fingerprint := portalReviewEvidenceFingerprint{Path: path}
	info, err := os.Stat(path)
	if err == nil {
		fingerprint.Exists = true
		fingerprint.Size = info.Size()
		fingerprint.ModTime = info.ModTime()
	}
	*fingerprints = append(*fingerprints, fingerprint)
}

func portalSummaryETag(repoRoot string, runs []portalRun) (string, error) {
	summaryRuns := portalSummaryRuns(runs)
	payload, err := json.Marshal(map[string]any{"repoRoot": repoRoot, "runs": summaryRuns})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return `"` + hex.EncodeToString(sum[:]) + `"`, nil
}

func portalSummaryRuns(runs []portalRun) []portalRun {
	summaryRuns := clonePortalRuns(runs)
	for i := range summaryRuns {
		summaryRuns[i].Log = ""
		summaryRuns[i].LogURL = ""
	}
	return summaryRuns
}

func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		value := strings.TrimSpace(candidate)
		if value == etag {
			return true
		}
		if strings.HasPrefix(value, "W/") && strings.TrimPrefix(value, "W/") == etag {
			return true
		}
	}
	return false
}

func clonePortalRuns(in []portalRun) []portalRun {
	return append([]portalRun(nil), in...)
}
