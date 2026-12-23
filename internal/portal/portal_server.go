// Package portal serves the browser view of one repository's runs: a page, the
// JSON and streaming endpoints behind it, and the abort and archive actions.
package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/socketpath"
)

const (
	portalPollInterval       = 2 * time.Second
	portalReadLimit          = 64 * 1024
	portalReadTimeout        = 250 * time.Millisecond
	portalAbortTimeout       = 5 * time.Second
	portalSocketProbeTimeout = 100 * time.Millisecond
	DefaultHost              = "127.0.0.1"
	portalReadHeaderTimeout  = 10 * time.Second
	portalWriteTimeout       = 30 * time.Second
	portalIdleTimeout        = 2 * time.Minute
	portalMaxBodyBytes       = 1 << 20
)

var portalANSISequence = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// portalServer serves the Portal of one repository.
type portalServer struct {
	repoRoot string
	// bindHost is the host the Portal listens on (--host). Requests must
	// name it or a loopback host; the zero value means the loopback default.
	bindHost  string
	runsIndex *portalRunsIndex
	handler   http.Handler
	staleDone chan struct{}

	// How the server reaches the runs outside it. newPortalServer sets the real
	// ones; a test replaces them on its own server.

	// abortRun asks a run's daemon to stop one issue.
	abortRun func(ctx context.Context, runKey string, issueNumber int) error
	// peerPID identifies the process that listens on a command socket.
	peerPID func(sockPath string) (int, error)
	// runIsLive reports whether a batch's daemon still answers.
	runIsLive func(batchDir string) bool
	// archiveRow moves one row of the batch entry to the archive and records the
	// move in the batches index.
	archiveRow func(entryID, runID string) error
	// cleanStaleRuns recovers stale runs once, when the server starts.
	cleanStaleRuns func() error
	// recoverStaleRuns is the recovery that cleanStaleRuns performs. It returns
	// the numbers of recovered runs and of dead directories.
	recoverStaleRuns func(sandmanDir string, eventsList []events.Event, log events.EventLog) (int, int, error)
	// streamHeartbeat is the interval between keepalives on an idle log stream.
	streamHeartbeat time.Duration
}

// newPortalServer returns a server for the repository at repoRoot that has not
// touched it yet: serve starts the recovery of stale runs. Requests may name
// bindHost (the --host value) besides loopback.
func newPortalServer(repoRoot, bindHost string) *portalServer {
	s := &portalServer{
		repoRoot:         repoRoot,
		bindHost:         bindHost,
		peerPID:          resolvePortalPeerPID,
		runIsLive:        daemon.IsRunActive,
		recoverStaleRuns: daemon.RecoverStaleRuns,
		streamHeartbeat:  portalStreamHeartbeat,
	}
	s.abortRun = s.abortPortalRun
	s.archiveRow = s.archivePortalRow
	s.cleanStaleRuns = s.recoverPortalRuns
	s.runsIndex = newPortalRunsIndex(repoRoot, &portalRunsView{
		runIsLive: func(batchDir string) bool { return s.runIsLive(batchDir) },
	})
	s.handler = s.routes()
	return s
}

// recoverPortalRuns recovers stale runs and logs how many it found.
func (s *portalServer) recoverPortalRuns() error {
	layout := paths.NewLayout(&config.Config{}, s.repoRoot)
	logPath := layout.EventsLogPath
	logPathLogger := &events.JSONLLogger{Path: logPath}
	eventsList, err := logPathLogger.Read()
	if err != nil {
		return fmt.Errorf("read event log: %w", err)
	}
	recovered, deadDirs, err := s.recoverStaleRuns(layout.SandmanDir, eventsList, logPathLogger)
	if err != nil {
		return err
	}
	if recovered > 0 {
		log.Printf("portal: recovered %d stale runs as aborted across %d dead directories.", recovered, deadDirs)
	}
	return nil
}

type portalInstance struct {
	Name       string `json:"name"`
	Dir        string `json:"-"`
	SocketPath string `json:"socketPath"`
}

// Serve serves the Portal for the repository at repoRoot on host and
// port, port 0 meaning any free one, and writes the address it listens on to
// out. It returns when ctx is canceled, once the server has shut down and the
// startup recovery of stale runs has ended.
func Serve(ctx context.Context, repoRoot string, port int, host string, out io.Writer) error {
	bindHost := strings.TrimSpace(host)
	if bindHost == "" {
		bindHost = DefaultHost
	}
	return newPortalServer(repoRoot, bindHost).serve(ctx, port, out)
}

func (s *portalServer) serve(ctx context.Context, port int, out io.Writer) error {
	bindHost := s.bindHost
	listener, err := net.Listen("tcp", fmt.Sprintf("%s:%d", bindHost, port))
	if err != nil {
		return fmt.Errorf("bind portal on %s:%d: %w", bindHost, port, err)
	}
	defer listener.Close()

	tcpAddr, _ := listener.Addr().(*net.TCPAddr)
	actualPort := port
	if tcpAddr != nil {
		actualPort = tcpAddr.Port
	}

	if _, err := fmt.Fprintf(out, "Portal listening on http://%s:%d\n", bindHost, actualPort); err != nil {
		return fmt.Errorf("write portal address: %w", err)
	}

	s.startStaleCleaner()
	server := s.httpServer()
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(listener)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
		s.waitForStaleCleanup()
		err := <-errCh
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve portal: %w", err)
	case err := <-errCh:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve portal: %w", err)
	}
}

// httpServer constructs the hardened HTTP server that backs the portal
// command. This factory is the testable seam: tests assert that the timeouts
// and request checks are configured without having to drive a real connection.
func (s *portalServer) httpServer() *http.Server {
	server := &http.Server{
		Handler:           s,
		ReadTimeout:       portalReadHeaderTimeout,
		ReadHeaderTimeout: portalReadHeaderTimeout,
		WriteTimeout:      portalWriteTimeout,
		IdleTimeout:       portalIdleTimeout,
	}
	return server
}

func writeJSONError(w http.ResponseWriter, msg string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// writeJSONArchiveError writes a structured 409 body for the per-row
// archive endpoint. The body carries the error message and (when
// supplied) the existing ArchivePath the operator can inspect.
func writeJSONArchiveError(w http.ResponseWriter, msg, archivePath string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload := map[string]string{"error": msg}
	if archivePath != "" {
		payload["archivePath"] = archivePath
	}
	_ = json.NewEncoder(w).Encode(payload)
}

type portalAbortError struct {
	status  int
	message string
}

func (e *portalAbortError) Error() string { return e.message }

type portalArchiveError struct {
	status  int
	message string
	path    string
}

func (e *portalArchiveError) Error() string {
	if e.path == "" {
		return e.message
	}
	return fmt.Sprintf("%s (archivePath=%q)", e.message, e.path)
}

// portalArchiveDir returns the absolute archive directory path for a
// given repo root and run id.
func portalArchiveDir(repoRoot, runID string) string {
	layout := paths.NewLayout(&config.Config{}, repoRoot)
	return filepath.Join(layout.ArchiveDir, runID)
}

// archivePortalRun performs the per-row terminal-check and destination
// collision checks, then hands off to archiveRow.
// The function returns portalArchiveError values so the HTTP handler
// can map each failure mode to a specific status code; the archiver
// itself is only invoked on the happy path.
//
// The supplied runID may be either the batch index batch id (e.g.
// "260618113825-abcd-42+1") or the per-row run id the portal UI sends
// (e.g. "260618113825-abcd-43"). resolveBatchFromRunIDFastOrScan
// resolves either form to the batch index batch; the rest of the
// handler then uses batch.ID so the archive directory name and the
// response payload are coherent across both forms. The first return
// value is the resolved batch id, surfaced in the success response so
// the portal UI sees the canonical id even when the request body used
// the per-row form.
func (s *portalServer) archivePortalRun(runID string) (string, error) {
	layout := paths.NewLayout(&config.Config{}, s.repoRoot)

	idx, err := batchindex.Load(layout.BatchesIndexPath)
	if err != nil {
		return "", &portalArchiveError{status: http.StatusInternalServerError, message: fmt.Sprintf("load batches index: %v", err)}
	}
	batch := resolveBatchFromRunIDFastOrScan(idx, runID)
	if batch == nil {
		return "", &portalArchiveError{status: http.StatusNotFound, message: fmt.Sprintf("run %q not found", runID)}
	}

	if batch.Status != batchindex.StatusActive {
		return batch.ID, &portalArchiveError{status: http.StatusConflict, message: fmt.Sprintf("batch %q is not active (status=%s)", batch.ID, batch.Status)}
	}

	states, stateErr := events.ReadRunStates(&events.JSONLLogger{Path: layout.EventsLogPath})
	if stateErr != nil {
		return batch.ID, &portalArchiveError{status: http.StatusInternalServerError, message: stateErr.Error()}
	}
	state := states[runID]
	if !state.IsTerminal() {
		return batch.ID, &portalArchiveError{status: http.StatusConflict, message: fmt.Sprintf("run %q is not in a terminal status", runID)}
	}
	// The request named a finished run of this repository. The event log's copy of
	// that ID is the same text, and no path below is built from the request.
	runID = state.RunID

	if rec := idx.RunRecordFor(batch.ID, runID); rec != nil && rec.Status == batchindex.RunRecordStatusArchived && rec.ArchivePath != "" {
		return batch.ID, &portalArchiveError{
			status:  http.StatusConflict,
			message: fmt.Sprintf("run %q is already archived at %q", runID, rec.ArchivePath),
			path:    rec.ArchivePath,
		}
	}

	// On-disk collision check: if the per-row destination already
	// exists (legacy state from before the index recorded Runs[]),
	// surface 409 with the existing path so the operator can inspect
	// it.
	relArchive, relErr := filepath.Rel(s.repoRoot, layout.ArchiveBatch(batch.ID).Run(runID).Dir)
	if relErr != nil {
		return batch.ID, &portalArchiveError{status: http.StatusInternalServerError, message: relErr.Error()}
	}
	if _, err := os.Stat(filepath.Join(s.repoRoot, relArchive)); err == nil {
		return batch.ID, &portalArchiveError{
			status:  http.StatusConflict,
			message: fmt.Sprintf("run %q is already archived at %q", runID, relArchive),
			path:    relArchive,
		}
	} else if !os.IsNotExist(err) {
		return batch.ID, &portalArchiveError{status: http.StatusInternalServerError, message: fmt.Sprintf("stat archive target: %v", err)}
	}

	if err := s.archiveRow(batch.ID, runID); err != nil {
		var archived *daemon.AlreadyArchivedError
		if errors.As(err, &archived) {
			return batch.ID, &portalArchiveError{
				status:  http.StatusConflict,
				message: fmt.Sprintf("run %q is already archived at %q", runID, archived.ArchivePath),
				path:    archived.ArchivePath,
			}
		}
		var nonTerminal *daemon.NonTerminalRowError
		if errors.As(err, &nonTerminal) {
			return batch.ID, &portalArchiveError{status: http.StatusConflict, message: fmt.Sprintf("run %q is not in a terminal status", runID)}
		}
		return batch.ID, &portalArchiveError{status: http.StatusInternalServerError, message: err.Error()}
	}
	return batch.ID, nil
}

// archivePortalRow is the default archiveRow: it resolves the entry's path,
// calls daemon.ArchiveRow for the targeted run, and writes the resulting
// RunRecord into the entry's Runs slice. It also appends an active
// RunRecord for the row if the index has not seen it yet so the
// record survives crash recovery.
func (s *portalServer) archivePortalRow(entryID, runID string) error {
	layout := paths.NewLayout(&config.Config{}, s.repoRoot)
	return batchindex.Update(layout.BatchesIndexPath, func(idx *batchindex.Index) error {
		entry := idx.ResolveBatch(entryID)
		if entry == nil {
			return fmt.Errorf("entry %q not found", entryID)
		}
		if idx.RunRecordFor(entryID, runID) == nil {
			idx.AddRun(entryID, batchindex.RunRecord{RunID: runID, Status: batchindex.RunRecordStatusActive})
		}
		rec, err := daemon.ArchiveRow(s.repoRoot, entry, runID, &events.JSONLLogger{Path: layout.EventsLogPath})
		if err != nil {
			return err
		}
		if err := idx.MarkRunArchived(entryID, runID, rec.ArchivePath); err != nil {
			return fmt.Errorf("mark run archived: %w", err)
		}
		return nil
	})
}

// resolveBatchFromRunIDFastOrScan returns the batch index batch that
// the given run id identifies, accepting either the public batch id
// (the batches.json Batch.ID == folder basename) or the per-row
// run id (the row RunID the portal UI sends). It returns nil when no
// batch matches either form.
//
// The fast path is idx.ResolveBatch(runID), which matches the public
// batch id directly and is the only signal for batches whose per-row
// run id equals their batch id (single-issue issue runs,
// the first row of a multi-issue batch when the first subject happens
// to match, --continue issue runs that resume the existing batch dir).
//
// The second path consults each entry's Runs[] records so already-
// archived rows can still be resolved from the index after their live
// folder has moved. This is what stops the per-row archive endpoint
// from 404'ing on archived rows when the operator paginates back to
// them in the portal UI.
//
// The final fallback path scans each entry's runs/<runID>/run.json
// on disk and returns the first entry that hosts the per-row manifest.
// This is the signal the portal UI relies on for multi-issue batches,
// reviews (where ReviewRunIDFor produces e.g. "260618113825-abcd-42-PR99"
// while the batch entry id is "260618113825-abcd-PR42"), and
// prompt-only runs (where req.RunID is the user-supplied string and
// the batch entry id is "{ts}-{shortid}-{userid}").
//
// The helper returns the batch regardless of its Status; callers
// apply any active/archived check separately so the 404/409/500 paths
// stay observable per kind.
func resolveBatchFromRunIDFastOrScan(idx *batchindex.Index, runID string) *batchindex.Batch {
	return idx.ResolveRunBatch(idx.Layout(), runID)
}

// abortPortalRun sends an abort command to the run's cmd.sock for a single issue row.
func (s *portalServer) abortPortalRun(ctx context.Context, runKey string, issueNumber int) error {
	run, err := s.runsIndex.FindByKey(context.Background(), runKey)
	if err != nil {
		return err
	}
	if run.SocketPath == "" {
		if run.Status == "queued" || run.Status == "blocked" {
			if err := emitRunAbortedForQueuedRun(s.repoRoot, run, issueNumber); err != nil {
				return err
			}
			return nil
		}
		if run.BatchKey == "" {
			return &portalAbortError{status: http.StatusConflict, message: fmt.Sprintf("daemon for run %q is no longer live", runKey)}
		}
		return &portalAbortError{status: http.StatusNotFound, message: fmt.Sprintf("active run %q not found", runKey)}
	}

	if _, err := os.Stat(run.SocketPath); os.IsNotExist(err) {
		return &portalAbortError{status: http.StatusConflict, message: fmt.Sprintf("daemon for run %q is no longer live", runKey)}
	}

	runDir := run.RunDir
	if runDir == "" {
		runDir = filepath.Dir(run.SocketPath)
	}

	// For batch-level sockets (batch.sock), resolve to the per-run folder.
	cmdSock := paths.RunLocation{Dir: runDir}.SocketPath()
	if _, err := os.Stat(cmdSock); err != nil {
		// If the command socket isn't at the batch level, check the per-run folder.
		if run.RunID != "" && run.BatchKey != "" {
			perRunID := run.RunID
			// Post-#1675: manifest.BatchId ALWAYS equals the per-row RunID
			// (the orchestrator's emitted run_id) for every batch kind,
			// not the batch dir name. The previous fallback that used
			// `filepath.Base(runDir)` (= batchDirName) was correct only
			// for orphan reviews where batchDirName == perRowRunID, and
			// would have regressed issue runs where batchDirName carries
			// the `+N` suffix. `run.RunID` is now the canonical per-row
			// id in all cases, so use it directly.
			perRunDir := filepath.Join(runDir, "runs", perRunID)
			perRunSock := paths.RunLocation{Dir: perRunDir}.SocketPath()
			if _, statErr := os.Stat(perRunSock); statErr == nil {
				// SA4006 flagged the old runDir reassignment; cmdSock is the
				// authoritative value used by the remaining abort path.
				cmdSock = perRunSock
			}
		}
	}
	cmdInfo, err := os.Stat(cmdSock)
	if err != nil {
		if os.IsNotExist(err) {
			return &portalAbortError{status: http.StatusNotFound, message: fmt.Sprintf("active run %q not found", runKey)}
		}
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("could not inspect abort command socket for run %q", runKey)}
	}
	if cmdInfo.Mode().Type()&os.ModeSocket == 0 {
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("could not connect to the agent daemon for run %q", runKey)}
	}

	pid, err := s.peerPID(cmdSock)
	if err != nil {
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("could not resolve the active run process for run %q", runKey)}
	}
	if pid <= 0 {
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("daemon for run %q not responding", runKey)}
	}

	dialCtx, cancel := context.WithTimeout(ctx, portalAbortTimeout)
	defer cancel()

	conn, err := socketpath.Dial(dialCtx, cmdSock, 0)
	if err != nil {
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("could not connect to the agent daemon for run %q", runKey)}
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("could not prepare abort command for run %q", runKey)}
	}

	req := struct {
		Action string `json:"action"`
		Issue  int    `json:"issue"`
	}{Action: "abort", Issue: issueNumber}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("could not send abort request for run %q", runKey)}
	}

	var resp daemon.CommandResponse
	if err := json.NewDecoder(io.LimitReader(conn, portalMaxBodyBytes)).Decode(&resp); err != nil {
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("could not read abort response for run %q", runKey)}
	}
	if resp.Status == "error" {
		return &portalAbortError{status: http.StatusConflict, message: resp.Message}
	}
	if resp.Status != "ok" {
		return &portalAbortError{status: http.StatusBadGateway, message: fmt.Sprintf("unexpected abort response for run %q", runKey)}
	}

	return nil
}

func emitRunAbortedForQueuedRun(repoRoot string, run portalRun, issueNumber int) error {
	layout := paths.NewLayout(&config.Config{}, repoRoot)
	logger := &events.JSONLLogger{Path: layout.EventsLogPath}
	runID := run.RunID
	if runID == "" {
		runID = run.BatchKey
	}
	ev := events.Event{
		Type:      events.TypeRunAborted,
		Timestamp: time.Now(),
		RunID:     runID,
		Issue:     issueNumber,
		Payload:   map[string]any{"status": "aborted", "branch": run.Branch},
	}
	if err := logger.Log(ev); err != nil {
		return &portalAbortError{status: http.StatusInternalServerError, message: fmt.Sprintf("failed to emit run.aborted event: %v", err)}
	}
	return nil
}

// discoverPortalInstances lists the batches of the repository whose daemon
// isLive reports as answering.
func discoverPortalInstances(repoRoot string, isLive func(batchDir string) bool) ([]portalInstance, error) {
	layout := paths.NewLayout(nil, repoRoot)

	idx, err := batchindex.Load(layout.BatchesIndexPath)
	if err != nil {
		return nil, fmt.Errorf("load batches index: %w", err)
	}

	if idx.MarkUnavailable() {
		if err := batchindex.Update(layout.BatchesIndexPath, func(current *batchindex.Index) error {
			current.MarkUnavailable()
			*idx = *current
			return nil
		}); err != nil {
			return nil, fmt.Errorf("save batches index: %w", err)
		}
	}

	instances := make([]portalInstance, 0, len(idx.Batches))
	for _, entry := range idx.Batches {
		if entry.Status != batchindex.StatusActive && entry.Status != batchindex.StatusArchived {
			continue
		}

		location := entry.Location(layout)
		batchDir := location.Dir
		sockPath := location.SocketPath()
		info, err := os.Stat(sockPath)
		if err != nil || info.IsDir() || info.Mode()&os.ModeSocket == 0 {
			continue
		}
		if !isLive(batchDir) {
			continue
		}
		instances = append(instances, portalInstance{Name: entry.ID, Dir: batchDir, SocketPath: sockPath})
	}

	sort.Slice(instances, func(i, j int) bool {
		return strings.Compare(instances[i].Name, instances[j].Name) < 0
	})
	return instances, nil
}
