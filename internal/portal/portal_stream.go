package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/paths"
)

const portalStreamHeartbeat = 15 * time.Second
const portalLogPollInterval = 200 * time.Millisecond
const portalLogResolveInterval = time.Second

var portalSavedLogRegistry = newPortalLogRegistry()

type portalLogTicker interface {
	Chan() <-chan time.Time
	Stop()
}

type portalWallLogTicker struct{ *time.Ticker }

func (t portalWallLogTicker) Chan() <-chan time.Time { return t.C }

// The resolved run, relocation resolver, fresh lifecycle predicate and ticker
// are the HTTP seam shared by production and real EventSource fixtures. Neither
// a portal status label nor EOF/socket state can authorize a terminal drain.
type portalLogStreamOptions struct {
	Resolve   func(context.Context) (portalRun, error)
	Terminal  func(context.Context) (bool, error)
	NewTicker func() portalLogTicker
	// Heartbeat is the interval between keepalives; zero means the default.
	Heartbeat time.Duration
	Registry  *portalLogRegistry
	Scope     string
	Legacy    bool
}

func (s *portalServer) servePortalRunStream(w http.ResponseWriter, r *http.Request) {
	repoRoot, idx := s.repoRoot, s.runsIndex
	runKey := strings.TrimSpace(r.URL.Query().Get("runKey"))
	if runKey == "" {
		writeJSONError(w, "missing runKey", http.StatusBadRequest)
		return
	}
	run, err := idx.FindByKey(r.Context(), runKey)
	if err != nil {
		status := http.StatusInternalServerError
		var abortErr *portalAbortError
		if errors.As(err, &abortErr) {
			status = abortErr.status
		}
		writeJSONError(w, err.Error(), status)
		return
	}
	if err := validatePortalSavedLogPath(repoRoot, run); err != nil {
		writeJSONError(w, "invalid saved log source", http.StatusConflict)
		return
	}
	servePortalLogStream(w, r, run, portalLogStreamOptions{
		Scope:     repoRoot,
		Heartbeat: s.streamHeartbeat,
		Legacy:    r.URL.Query().Get("protocol") != "frames",
		Resolve: func(ctx context.Context) (portalRun, error) {
			// Only path disappearance invokes the full artifact resolver. Normal
			// idle ticks do not hydrate the view, index or any daemon socket.
			idx.Invalidate()
			relocated, err := idx.FindByKey(ctx, runKey)
			if err == nil {
				err = validatePortalSavedLogPath(repoRoot, relocated)
			}
			return relocated, err
		},
		Terminal: portalSavedLogTerminal(idx.eventLog, run.RunID),
	})
}

func validatePortalSavedLogPath(repoRoot string, run portalRun) error {
	if run.RunID == "" {
		return fmt.Errorf("missing RunID")
	}
	if run.LogPath == "" {
		return nil
	}
	layout := paths.NewLayout(nil, repoRoot)
	if err := paths.ValidateOwned(run.LogPath, layout.BatchesDir, layout.ArchiveDir); err != nil {
		return err
	}
	if filepath.Base(run.LogPath) != "run.log" || filepath.Base(filepath.Dir(run.LogPath)) != run.RunID || filepath.Base(filepath.Dir(filepath.Dir(run.LogPath))) != "runs" {
		return fmt.Errorf("saved log identity does not match RunID")
	}
	return nil
}

// Check the same lifecycle source as the index without hydrating the
// view or contacting any daemon on an idle stream tick.
func portalSavedLogTerminal(log events.EventLog, runID string) func(context.Context) (bool, error) {
	var previous string
	var terminal bool
	return func(ctx context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		list, version, err := readPortalEvents(log, previous)
		if err != nil {
			return false, err
		}
		if previous != "" && previous == version {
			return terminal, nil
		}
		terminal = false
		for _, state := range events.ProjectRunStates(list) {
			if state.RunID == runID {
				terminal = state.IsTerminal()
				break
			}
		}
		previous = version
		return terminal, nil
	}
}

func servePortalLogStream(w http.ResponseWriter, r *http.Request, run portalRun, opts portalLogStreamOptions) {
	if opts.Registry == nil {
		opts.Registry = portalSavedLogRegistry
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = portalStreamHeartbeat
	}
	if opts.NewTicker == nil {
		opts.NewTicker = func() portalLogTicker { return portalWallLogTicker{time.NewTicker(portalLogPollInterval)} }
	}
	// Header presence takes precedence even if empty or invalid. Never fall
	// back to the original URL cursor after a failed native reconnection proof.
	resume := r.URL.Query().Get("cursor")
	if values, present := r.Header[http.CanonicalHeaderKey("Last-Event-ID")]; present {
		resume = "invalid-header"
		if len(values) == 1 && values[0] != "" {
			resume = values[0]
		}
	}
	source := newPortalLogSource(run.RunID, run.LogPath, resume, opts.Registry, opts.Scope)
	defer source.Close()
	ticker := opts.NewTicker()
	defer ticker.Stop()
	heartbeat := time.NewTicker(opts.Heartbeat)
	defer heartbeat.Stop()
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return
	}
	emit := func(frame *portalLogFrame) bool {
		if opts.Legacy {
			if frame.Type == "pending" || frame.Type == "unavailable" || frame.Type == "end" {
				return true
			}
			for _, record := range frame.Records {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", record.Text); err != nil {
					return false
				}
			}
			return rc.Flush() == nil
		}
		data, err := json.Marshal(frame)
		if err != nil {
			return false
		}
		if frame.Cursor != "" && frame.Type != "pending" && frame.Type != "unavailable" {
			if _, err := fmt.Fprintf(w, "id: %s\n", frame.Cursor); err != nil {
				return false
			}
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	var pending bool
	now, nextResolve := time.Now(), time.Time{}
	for {
		if r.Context().Err() != nil {
			return
		}
		terminal := false
		if opts.Terminal != nil {
			// Read errors fail closed: continuing to tail is safe, ending is not.
			observed, err := opts.Terminal(r.Context())
			terminal = err == nil && observed
		}
		frame, err := source.Poll(terminal)
		// Probe relocation immediately on disappearance, then back off while
		// missing. Pending startup must not rehydrate the full Portal view and
		// sockets at the much faster file-tail cadence.
		if os.IsNotExist(err) && opts.Resolve != nil && (terminal || !pending || !now.Before(nextResolve)) {
			nextResolve = now.Add(portalLogResolveInterval)
			if relocated, resolveErr := opts.Resolve(r.Context()); resolveErr == nil && relocated.RunID == run.RunID {
				source.path = relocated.LogPath
				frame, err = source.Poll(terminal)
			}
		}
		if err != nil {
			source.Suspend()
			kind, reason := "pending", "source-missing"
			if !os.IsNotExist(err) {
				reason = "source-unreadable"
			}
			if terminal {
				kind = "unavailable"
			}
			if !pending || terminal {
				if !emit(&portalLogFrame{Type: kind, RunID: run.RunID, Generation: source.generation, Start: source.end, End: source.end, Records: []portalLogRecord{}, Cursor: source.cursor, Reason: reason}) {
					return
				}
			}
			pending = true
		} else {
			pending = false
			if frame != nil && !emit(frame) {
				return
			}
		}
		if terminal {
			emit(&portalLogFrame{Type: "end", RunID: run.RunID, Generation: source.generation, Start: source.end, End: source.end, Records: []portalLogRecord{}, Cursor: source.cursor})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case tick, open := <-ticker.Chan():
			if !open {
				return
			}
			now = tick
		case <-heartbeat.C:
			now = time.Now()
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
}

// Retained for existing socket/cleaning compatibility tests. Saved Run Log
// records are already private to one RunID and must not be text-filtered.
func lineBelongsToRun(line, runID string) bool {
	if runID == "" {
		return false
	}
	stripped := portalANSISequence.ReplaceAllString(line, "")
	prefix := "[" + runID + "]"
	return strings.HasPrefix(stripped, prefix+" ")
}

func cleanPortalStreamLine(line string) string {
	line = portalANSISequence.ReplaceAllString(line, "")
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	line = stripLogLabel(line)
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, line)
}
