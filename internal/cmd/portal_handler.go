package cmd

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rafaelromao/sandman/internal/paths"
)

// portalAPIContentSecurityPolicy is sent with every response except the
// page: an API response, error or download never needs to load anything.
const portalAPIContentSecurityPolicy = "default-src 'none'"

// portalPageContentSecurityPolicy allows only the page's own inline scripts
// and stylesheet, which carry nonce, and same-origin API requests (fetch and
// the log EventSource).
func portalPageContentSecurityPolicy(nonce string) string {
	return fmt.Sprintf("default-src 'none'; script-src 'nonce-%[1]s'; style-src 'nonce-%[1]s'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'", nonce)
}

var permittedLogPath = regexp.MustCompile(`^batches/[^/]+/runs/[^/]+/run\.log$|^archive/[^/]+/runs/[^/]+/run\.log$`)

type portalHandler struct {
	repoRoot string
	// bindHost is the host the Portal listens on (--host). Requests must
	// name it or a loopback host; the zero value means the loopback default.
	bindHost     string
	runsIndex    *portalRunsIndex
	staleCleaner func(string) error
	handler      http.Handler
	staleDone    chan struct{}
}

// newPortalHandler returns the Portal handler for the default loopback bind.
func newPortalHandler(repoRoot string) http.Handler {
	return newPortalHandlerForHost(repoRoot, portalDefaultHost)
}

// newPortalHandlerForHost returns the Portal handler for a server bound to
// bindHost (the --host value), which requests may name besides loopback.
func newPortalHandlerForHost(repoRoot, bindHost string) http.Handler {
	h := &portalHandler{
		repoRoot:     repoRoot,
		bindHost:     bindHost,
		runsIndex:    getPortalRunsIndex(repoRoot),
		staleCleaner: portalStaleCleaner,
	}
	h.handler = h.routes()
	h.startStaleCleaner()
	return h
}

// routes returns the Portal's endpoint mux. ServeHTTP checks the Host header
// before it reaches this mux; the endpoints that change run state also pass
// through portalMutationGuard.
func (h *portalHandler) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/instances", h.handleInstances)
	mux.HandleFunc("/api/runs", h.handleRuns)
	mux.HandleFunc("/api/runs/stream", h.handleRunStream)
	mux.HandleFunc("/api/runs/abort", portalMutationGuard(h.handleRunAbort))
	mux.HandleFunc("/api/runs/archive", portalMutationGuard(h.handleRunArchive))
	mux.HandleFunc("/api/logs", h.handleLogs)
	mux.HandleFunc("/", h.handlePage)
	return mux
}

func (h *portalHandler) startStaleCleaner() {
	done := make(chan struct{})
	h.staleDone = done
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				log.Printf("portal: stale cleanup panicked: %v", r)
			}
		}()
		if err := h.staleCleaner(h.repoRoot); err != nil {
			log.Printf("portal: stale cleanup failed: %v", err)
		}
	}()
}

func (h *portalHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", portalAPIContentSecurityPolicy)
	if !portalHostAllowed(r.Host, h.bindHost) {
		http.Error(w, "invalid Host header", http.StatusForbidden)
		return
	}
	h.handler.ServeHTTP(w, r)
}

func (h *portalHandler) waitForStaleCleanup() {
	if h.staleDone != nil {
		<-h.staleDone
	}
}

func (h *portalHandler) handleInstances(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	instances, err := discoverPortalInstances(h.repoRoot)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"repoRoot": h.repoRoot, "instances": instances})
}

func (h *portalHandler) handleRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	runKey := strings.TrimSpace(r.URL.Query().Get("runKey"))
	if runKey != "" {
		run, err := h.runsIndex.FindByKey(r.Context(), runKey)
		if err != nil {
			status := http.StatusInternalServerError
			var abortErr *portalAbortError
			if errors.As(err, &abortErr) {
				status = abortErr.status
			}
			writeJSONError(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"repoRoot": h.repoRoot, "run": run})
		return
	}
	summary := strings.TrimSpace(r.URL.Query().Get("summary")) == "1"
	if summary {
		result, err := h.runsIndex.SummarySnapshot(r.Context(), r.Header.Get("If-None-Match"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if result.ETag != "" {
			w.Header().Set("ETag", result.ETag)
		}
		if result.NotModified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"repoRoot": h.repoRoot, "runs": result.Runs})
		return
	}
	runs, err := h.runsIndex.Snapshot(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"repoRoot": h.repoRoot, "runs": runs})
}

func (h *portalHandler) handleRunStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	servePortalRunStream(w, r, h.repoRoot)
}

func (h *portalHandler) handleRunAbort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !portalAbortSupported() {
		writeJSONError(w, "abort issue is unsupported on this platform", http.StatusNotImplemented)
		return
	}
	var req struct {
		RunKey string `json:"runKey"`
		Issue  int    `json:"issue"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, portalMaxBodyBytes)).Decode(&req); err != nil {
		writeJSONError(w, "invalid run payload", http.StatusBadRequest)
		return
	}
	req.RunKey = strings.TrimSpace(req.RunKey)
	if req.RunKey == "" {
		writeJSONError(w, "missing runKey", http.StatusBadRequest)
		return
	}
	if req.Issue <= 0 {
		writeJSONError(w, "missing issue", http.StatusBadRequest)
		return
	}
	if err := portalRunAborter(r.Context(), h.repoRoot, req.RunKey, req.Issue); err != nil {
		var abortErr *portalAbortError
		if errors.As(err, &abortErr) {
			writeJSONError(w, abortErr.Error(), abortErr.status)
			return
		}
		writeJSONError(w, "abort failed", http.StatusInternalServerError)
		return
	}
	h.runsIndex.Invalidate()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"runKey": req.RunKey, "issue": req.Issue, "status": "aborted", "scope": "issue"})
}

func (h *portalHandler) handleRunArchive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		RunID string `json:"runId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, portalMaxBodyBytes)).Decode(&req); err != nil {
		writeJSONError(w, "invalid archive payload", http.StatusBadRequest)
		return
	}
	req.RunID = strings.TrimSpace(req.RunID)
	if req.RunID == "" {
		writeJSONError(w, "missing runId", http.StatusBadRequest)
		return
	}
	if _, err := archivePortalRunHandler(h.repoRoot, req.RunID); err != nil {
		var archiveErr *portalArchiveError
		if errors.As(err, &archiveErr) {
			writeJSONArchiveError(w, archiveErr.message, archiveErr.path, archiveErr.status)
			return
		}
		writeJSONError(w, "archive failed", http.StatusInternalServerError)
		return
	}
	h.runsIndex.Invalidate()
	w.WriteHeader(http.StatusOK)
}

func (h *portalHandler) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	relPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if relPath == "" {
		http.Error(w, "missing path", http.StatusBadRequest)
		return
	}
	if filepath.IsAbs(relPath) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if strings.Contains(relPath, "..") {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	sandmanPrefix := filepath.Join(".sandman") + string(filepath.Separator)
	if !strings.HasPrefix(relPath, sandmanPrefix) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	relPathInSandman := strings.TrimPrefix(relPath, sandmanPrefix)
	if !permittedLogPath.MatchString(relPathInSandman) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	absPath := filepath.Join(h.repoRoot, relPath)
	// The name alone does not say where the log is: a symbolic link may lead
	// out of the folder it names, or be the log itself.
	layout := paths.NewLayout(nil, h.repoRoot)
	if err := paths.ValidateOwned(absPath, layout.BatchesDir, layout.ArchiveDir); err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	info, err := os.Lstat(absPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !info.Mode().IsRegular() {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", info.Name()))
	http.ServeFile(w, r, absPath)
}

func (h *portalHandler) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	data, err := buildPortalPageData(h.repoRoot)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.CSPNonce = rand.Text()
	w.Header().Set("Content-Security-Policy", portalPageContentSecurityPolicy(data.CSPNonce))
	if err := portalPageTemplate.Execute(w, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
