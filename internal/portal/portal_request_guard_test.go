package portal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// newGuardTestRepo returns a repository root the Portal handler can serve.
func newGuardTestRepo(t *testing.T) string {
	t.Helper()
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repoRoot
}

// waitForPortalHandler stops the test only after the handler's startup stale
// cleanup has finished with the repository.
func waitForPortalHandler(t *testing.T, handler *portalServer) http.Handler {
	t.Helper()
	t.Cleanup(handler.waitForStaleCleanup)
	return handler
}

// servePortalRequest sends one request with the given Host to handler.
func servePortalRequest(handler http.Handler, method, host, target string, header http.Header, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = host
	for key, values := range header {
		req.Header[key] = values
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func TestPortalHostAllowed(t *testing.T) {
	cases := []struct {
		requestHost string
		bindHost    string
		want        bool
	}{
		{"127.0.0.1:5000", "127.0.0.1", true},
		{"127.0.0.1", "127.0.0.1", true},
		{"127.10.20.30:5000", "127.0.0.1", true},
		{"localhost:5000", "127.0.0.1", true},
		{"LOCALHOST.:5000", "127.0.0.1", true},
		{"[::1]:5000", "127.0.0.1", true},
		{"[::1]", "127.0.0.1", true},
		{"evil.example:5000", "127.0.0.1", false},
		{"localhost.evil.example:5000", "127.0.0.1", false},
		{"192.168.1.10:5000", "127.0.0.1", false},
		{"", "127.0.0.1", false},
		{"evil.example:5000", "", false},
		{"localhost:5000", "", true},
		{"portal.example.internal:5000", "portal.example.internal", true},
		{"Portal.Example.Internal.:5000", "portal.example.internal", true},
		{"other.example:5000", "portal.example.internal", false},
		{"192.168.1.10:5000", "192.168.1.10", true},
		{"192.168.1.11:5000", "192.168.1.10", false},
		{"192.168.1.10:5000", "0.0.0.0", true},
		{"[fe80::1]:5000", "0.0.0.0", true},
		{"10.0.0.7:5000", "::", true},
		{"10.0.0.7:5000", "[::]", true},
		{"localhost:5000", "0.0.0.0", true},
		{"mybox.local:5000", "0.0.0.0", false},
		{"evil.example:5000", "0.0.0.0", false},
	}
	for _, tc := range cases {
		if got := portalHostAllowed(tc.requestHost, tc.bindHost); got != tc.want {
			t.Errorf("portalHostAllowed(%q, %q) = %v, want %v", tc.requestHost, tc.bindHost, got, tc.want)
		}
	}
}

func TestPortalHandler_RejectsForeignHostBeforeAnyEndpoint(t *testing.T) {
	handler := waitForPortalHandler(t, newPortalHandler(newGuardTestRepo(t)))
	for _, target := range []string{"/", "/api/runs", "/api/instances", "/api/runs/abort"} {
		method := http.MethodGet
		if target == "/api/runs/abort" {
			method = http.MethodPost
		}
		resp := servePortalRequest(handler, method, "evil.example:5000", target, http.Header{"Content-Type": {"application/json"}}, guardAbortBody())
		if resp.Code != http.StatusForbidden {
			t.Fatalf("%s %s with a foreign Host: status %d, want 403; body %q", method, target, resp.Code, resp.Body.String())
		}
		if got := strings.TrimSpace(resp.Body.String()); got != "invalid Host header" {
			t.Fatalf("%s %s with a foreign Host: body %q, want %q", method, target, got, "invalid Host header")
		}
	}
	for _, host := range []string{"127.0.0.1:5000", "localhost:5000", "[::1]:5000", "localhost"} {
		for _, target := range []string{"/", "/api/runs"} {
			if resp := servePortalRequest(handler, http.MethodGet, host, target, nil, ""); resp.Code != http.StatusOK {
				t.Fatalf("GET %s with Host %q: status %d, want 200; body %q", target, host, resp.Code, resp.Body.String())
			}
		}
	}
}

func TestPortalHTTPServer_AcceptsTheConfiguredHost(t *testing.T) {
	repoRoot := newGuardTestRepo(t)
	cases := []struct {
		bindHost string
		host     string
		want     int
	}{
		{"portal.example.internal", "portal.example.internal:5000", http.StatusOK},
		{"portal.example.internal", "other.example:5000", http.StatusForbidden},
		{"portal.example.internal", "127.0.0.1:5000", http.StatusOK},
		{"0.0.0.0", "192.168.1.10:5000", http.StatusOK},
		{"0.0.0.0", "mybox.local:5000", http.StatusForbidden},
		{"127.0.0.1", "192.168.1.10:5000", http.StatusForbidden},
	}
	for _, tc := range cases {
		handler := newPortalServer(repoRoot, tc.bindHost).httpServer().Handler
		if resp := servePortalRequest(handler, http.MethodGet, tc.host, "/api/runs", nil, ""); resp.Code != tc.want {
			t.Errorf("--host %q, Host %q: status %d, want %d; body %q", tc.bindHost, tc.host, resp.Code, tc.want, resp.Body.String())
		}
	}
}

// fakePortalMutations returns an option that replaces the abort and archive
// seams of a server, and counts of how often each is reached.
func fakePortalMutations() (fake func(*portalServer), aborts, archives *int) {
	aborts, archives = new(int), new(int)
	return func(s *portalServer) {
		s.abortRun = func(context.Context, string, int) error {
			*aborts++
			return nil
		}
		s.archiveRow = func(string, string) error {
			*archives++
			return nil
		}
	}, aborts, archives
}

func portalJSONError(t *testing.T, resp *httptest.ResponseRecorder) string {
	t.Helper()
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil || payload.Error == "" {
		t.Fatalf("expected a JSON error body, got %q (%v)", resp.Body.String(), err)
	}
	return payload.Error
}

func TestPortalSameOrigin(t *testing.T) {
	cases := []struct {
		origin, host string
		want         bool
	}{
		{"http://127.0.0.1:5000", "127.0.0.1:5000", true},
		{"HTTP://LOCALHOST:5000", "localhost:5000", true},
		{"http://portal.example.internal", "portal.example.internal", true},
		{"http://evil.example", "127.0.0.1:5000", false},
		{"http://127.0.0.1:5001", "127.0.0.1:5000", false},
		{"https://127.0.0.1:5000", "127.0.0.1:5000", false},
		{"http://127.0.0.1:5000/", "127.0.0.1:5000", false},
		{"null", "127.0.0.1:5000", false},
		{"", "127.0.0.1:5000", false},
	}
	for _, tc := range cases {
		if got := portalSameOrigin(tc.origin, tc.host); got != tc.want {
			t.Errorf("portalSameOrigin(%q, %q) = %v, want %v", tc.origin, tc.host, got, tc.want)
		}
	}
}

func TestPortalMutations_RejectCrossOriginPOST(t *testing.T) {
	fake, aborts, archives := fakePortalMutations()
	handler := waitForPortalHandler(t, newPortalHandler(newGuardTestRepo(t), fake))
	requests := []struct{ target, body string }{
		{"/api/runs/abort", guardAbortBody()},
		{"/api/runs/archive", guardArchiveBody()},
	}
	for _, req := range requests {
		for _, origin := range []string{"http://evil.example", "null", "http://127.0.0.1:5001"} {
			for _, contentType := range []string{"application/json", "text/plain"} {
				header := http.Header{"Origin": {origin}, "Content-Type": {contentType}}
				resp := servePortalRequest(handler, http.MethodPost, "127.0.0.1:5000", req.target, header, req.body)
				if resp.Code != http.StatusForbidden {
					t.Fatalf("POST %s with Origin %q and %s: status %d, want 403; body %q", req.target, origin, contentType, resp.Code, resp.Body.String())
				}
				if msg := portalJSONError(t, resp); msg != "cross-origin request rejected" {
					t.Fatalf("POST %s with Origin %q: error %q", req.target, origin, msg)
				}
			}
		}
	}
	if *aborts != 0 || *archives != 0 {
		t.Fatalf("cross-origin POSTs reached the seams: %d aborts, %d archives", *aborts, *archives)
	}
}

func TestPortalMutations_RejectWrongContentType(t *testing.T) {
	fake, aborts, archives := fakePortalMutations()
	handler := waitForPortalHandler(t, newPortalHandler(newGuardTestRepo(t), fake))
	requests := []struct{ target, body string }{
		{"/api/runs/abort", guardAbortBody()},
		{"/api/runs/archive", guardArchiveBody()},
	}
	for _, req := range requests {
		for _, origin := range []string{"", "http://127.0.0.1:5000"} {
			for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x", "application/jsonx", "not a media type;"} {
				header := http.Header{}
				if origin != "" {
					header.Set("Origin", origin)
				}
				if contentType != "" {
					header.Set("Content-Type", contentType)
				}
				resp := servePortalRequest(handler, http.MethodPost, "127.0.0.1:5000", req.target, header, req.body)
				if resp.Code != http.StatusUnsupportedMediaType {
					t.Fatalf("POST %s with Content-Type %q and Origin %q: status %d, want 415; body %q", req.target, contentType, origin, resp.Code, resp.Body.String())
				}
				if msg := portalJSONError(t, resp); msg != "content type must be application/json" {
					t.Fatalf("POST %s with Content-Type %q: error %q", req.target, contentType, msg)
				}
			}
		}
	}
	if *aborts != 0 || *archives != 0 {
		t.Fatalf("POSTs with the wrong content type reached the seams: %d aborts, %d archives", *aborts, *archives)
	}
}

// guardAbortBody and guardArchiveBody are request bodies for tests that fake
// the abort and archive seams or stop the request before them, so only a
// synthetic run label is needed.
func guardAbortBody() string {
	return `{"runKey":"` + fixtureLabel("run", "42", "1") + `","issue":42}`
}

func guardArchiveBody() string {
	return `{"runId":"` + fixtureLabel("run", "42", "1") + `"}`
}

// portalLegitimateMutationHeaders are the two legitimate callers: the
// Portal page in the browser, and a command-line client that sends no Origin.
var portalLegitimateMutationHeaders = map[string]http.Header{
	"same-origin page": {"Origin": {"http://127.0.0.1:5000"}, "Content-Type": {"application/json"}},
	"command line":     {"Content-Type": {"application/json; charset=utf-8"}},
}

func TestPortalMutations_AcceptSameOriginAndCommandLineAbort(t *testing.T) {
	fake, aborts, _ := fakePortalMutations()
	handler := waitForPortalHandler(t, newPortalHandler(newGuardTestRepo(t), fake))
	for name, header := range portalLegitimateMutationHeaders {
		before := *aborts
		resp := servePortalRequest(handler, http.MethodPost, "127.0.0.1:5000", "/api/runs/abort", header, guardAbortBody())
		if resp.Code != http.StatusOK {
			t.Fatalf("%s abort: status %d, want 200; body %q", name, resp.Code, resp.Body.String())
		}
		if *aborts != before+1 {
			t.Fatalf("%s abort did not reach the aborter", name)
		}
	}
	for _, target := range []string{"/api/runs/abort", "/api/runs/archive"} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			if resp := servePortalRequest(handler, method, "127.0.0.1:5000", target, nil, ""); resp.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s: status %d, want 405", method, target, resp.Code)
			}
		}
	}
}

// writeArchivableIssueRun creates a repository with one terminal single-issue
// run that the archive endpoint can move, and returns the repository and the
// run's per-row RunID.
func writeArchivableIssueRun(t *testing.T) (string, string) {
	t.Helper()
	repoRoot := testenv.MkdirShort(t, "sm-portal-")
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	batchID := fixtureBatchID("42")
	runID := fixtureRunID("42")
	recordFinishedRuns(t, repoRoot, runID)
	batchDir := filepath.Join(repoRoot, ".sandman", "batches", batchID)
	if err := os.MkdirAll(filepath.Join(batchDir, "runs", runID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := batchindex.WriteManifest(filepath.Join(batchDir, "runs", runID), batchindex.RunManifest{
		RunID: runID, BatchID: batchID, Issue: 42, Kind: batchindex.KindIssue, CreatedAt: time.Now(), Status: batchindex.RunManifestStatusSuccess,
	}); err != nil {
		t.Fatal(err)
	}
	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{
		{ID: batchID, Path: batchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: time.Now(), Issues: []int{42}},
	}}
	data, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, ".sandman", "batches.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return repoRoot, runID
}

func TestPortalMutations_AcceptSameOriginAndCommandLineArchive(t *testing.T) {
	for name, header := range portalLegitimateMutationHeaders {
		repoRoot, runID := writeArchivableIssueRun(t)
		handler := waitForPortalHandler(t, newPortalHandler(repoRoot, withRunsLive(false)))
		resp := servePortalRequest(handler, http.MethodPost, "127.0.0.1:5000", "/api/runs/archive", header, `{"runId":"`+runID+`"}`)
		if resp.Code != http.StatusOK {
			t.Fatalf("%s archive: status %d, want 200; body %q", name, resp.Code, resp.Body.String())
		}
		if _, err := os.Stat(filepath.Join(repoRoot, ".sandman", "archive")); err != nil {
			t.Fatalf("%s archive did not move the run: %v", name, err)
		}
	}
}

// The archive endpoint builds paths from the run ID. An ID with path elements
// can lead to a real run's folder, but no recorded run has that ID.
func TestPortalMutations_ArchiveRejectsRunIDWithPathElements(t *testing.T) {
	repoRoot, runID := writeArchivableIssueRun(t)
	handler := waitForPortalHandler(t, newPortalHandler(repoRoot, withRunsLive(false)))
	header := portalLegitimateMutationHeaders["same-origin page"]
	crafted := "../runs/" + runID
	resp := servePortalRequest(handler, http.MethodPost, "127.0.0.1:5000", "/api/runs/archive", header, `{"runId":"`+crafted+`"}`)
	if resp.Code != http.StatusConflict {
		t.Fatalf("archive of %q: status %d, want 409; body %q", crafted, resp.Code, resp.Body.String())
	}
	if _, err := os.Stat(filepath.Join(repoRoot, ".sandman", "archive")); !os.IsNotExist(err) {
		t.Fatalf("archive of %q moved something: %v", crafted, err)
	}
}
