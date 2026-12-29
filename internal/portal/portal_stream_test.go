package portal

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/events"
)

// Historical test names are preserved for native compatibility selectors. The
// production Portal endpoint now streams the Saved Run Log, independently of
// daemon socket availability, replay windows and timestamp prefix writers.
func TestPortal_RunStream_BridgesControlSocketToSSE(t *testing.T) {
	server, path, logger, runID := savedPortalStreamHTTPFixture(t, "\x1b[32m[row]\x1b[0m 12:00:01 starting work\r\n[row] 12:00:02 \x1b[1;33mwarning\x1b[0m: low disk\n[row] 12:00:03 done\n")
	resp := getSavedPortalStream(t, server.URL, runID)
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	frame := readPortalLogFrame(t, reader)
	if frame.Type != "snapshot" || !reflect.DeepEqual(recordTexts(frame), []string{"12:00:01 starting work", "12:00:02 warning: low disk", "12:00:03 done"}) {
		t.Fatalf("saved snapshot = %#v", frame)
	}
	appendSavedLog(t, path, "[row] 12:00:04 live after snapshot\n")
	appendFrame := readPortalLogFrame(t, reader)
	if appendFrame.Type != "append" || appendFrame.Start != frame.End || !reflect.DeepEqual(recordTexts(appendFrame), []string{"12:00:04 live after snapshot"}) {
		t.Fatalf("saved tail = %#v", appendFrame)
	}
	appendSavedLog(t, path, "final fragment")
	if err := logger.Log(events.Event{Type: "run.finished", RunID: runID, Timestamp: time.Now(), Payload: map[string]any{"status": "success"}}); err != nil {
		t.Fatal(err)
	}
	final := readPortalLogFrame(t, reader)
	end := readPortalLogFrame(t, reader)
	if final.Type != "append" || !reflect.DeepEqual(recordTexts(final), []string{"final fragment"}) || end.Type != "end" || end.End != final.End {
		t.Fatalf("final drain = %#v; end = %#v", final, end)
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("end must close stream, got %v", err)
	}
}

func TestPortal_RunStream_DefaultsToLegacyPlainLines(t *testing.T) {
	server, _, _, runID := savedPortalStreamHTTPFixture(t, "{\"agent\":\"json\"}\n[row] plain output\n")
	resp := getSavedPortalStreamProtocol(t, server.URL, runID, "")
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	first, second := readPortalLegacyEvent(t, reader), readPortalLegacyEvent(t, reader)
	if first != `{"agent":"json"}` || second != "plain output" {
		t.Fatalf("legacy stream records = %q, %q", first, second)
	}
}

func TestPortal_RunStream_EmitsHeartbeatOnIdleSocket(t *testing.T) {
	server, _, _, runID := savedPortalStreamHTTPFixture(t, "quiet\n", func(s *portalServer) { s.streamHeartbeat = 20 * time.Millisecond })
	resp := getSavedPortalStream(t, server.URL, runID)
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if frame := readPortalLogFrame(t, reader); frame.Type != "snapshot" {
		t.Fatalf("initial frame = %#v", frame)
	}
	for n := 0; n < 3; {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == ": keepalive\n" {
			n++
		} else if strings.HasPrefix(line, "data:") {
			t.Fatalf("unfinished EOF emitted a terminal/data event: %s", line)
		}
	}
}

func TestPortal_RunStream_RejectsNonActiveRun(t *testing.T) {
	server, _, logger, runID := savedPortalStreamHTTPFixture(t, "saved terminal output\n")
	resp, err := http.Get(server.URL + "/api/runs/stream")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing runKey: got %d", resp.StatusCode)
	}
	if err := logger.Log(events.Event{Type: "run.finished", RunID: runID, Timestamp: time.Now(), Payload: map[string]any{"status": "success"}}); err != nil {
		t.Fatal(err)
	}
	// Terminal saved artifacts are streamable even with no control socket.
	resp = getSavedPortalStream(t, server.URL, runID)
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	frame := readPortalLogFrame(t, reader)
	if frame.Type != "snapshot" || !reflect.DeepEqual(recordTexts(frame), []string{"saved terminal output"}) || readPortalLogFrame(t, reader).Type != "end" {
		t.Fatalf("terminal artifact = %#v", frame)
	}
}

func TestPortal_RunStream_FiltersCrossRunBleed(t *testing.T) {
	server, path, _, runID := savedPortalStreamHTTPFixture(t, "[row] 18:51:00 working on PR\n18:51:05 still on it\n\n")
	// Sibling and batch artifacts must never be used as the per-run source.
	if err := os.MkdirAll(filepath.Join(filepath.Dir(filepath.Dir(path)), "sibling"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(path)), "sibling", "run.log"), []byte("sibling output\n"), 0600); err != nil {
		t.Fatal(err)
	}
	resp := getSavedPortalStream(t, server.URL, runID)
	defer resp.Body.Close()
	frame := readPortalLogFrame(t, bufio.NewReader(resp.Body))
	if !reflect.DeepEqual(recordTexts(frame), []string{"18:51:00 working on PR", "18:51:05 still on it", ""}) {
		t.Fatalf("per-run source = %#v", frame)
	}
}

func savedPortalStreamHTTPFixture(t *testing.T, raw string, options ...func(*portalServer)) (*httptest.Server, string, *events.JSONLLogger, string) {
	t.Helper()
	root := t.TempDir()
	batchID, runID := "test-batch", "test-batch-42"
	batchDir := filepath.Join(root, ".sandman", "batches", batchID)
	runDir := filepath.Join(batchDir, "runs", runID)
	if err := os.MkdirAll(runDir, 0755); err != nil {
		t.Fatal(err)
	}
	manifest, _ := json.Marshal(batchindex.RunManifest{Issue: 42, RunID: runID, BatchID: batchID})
	if err := os.WriteFile(filepath.Join(runDir, "run.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	idx := &batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{{ID: batchID, Path: batchDir, Kind: "issue", Status: "active", Issues: []int{42}}}}
	if err := idx.Save(filepath.Join(root, ".sandman", "batches.json")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(runDir, "run.log")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	logger := &events.JSONLLogger{Path: filepath.Join(root, ".sandman", "events.jsonl")}
	if err := logger.Log(events.Event{Type: "run.started", RunID: runID, Issue: 42, Timestamp: time.Now(), Payload: map[string]any{"batch_id": batchID}}); err != nil {
		t.Fatal(err)
	}
	s := newPortalServer(root, DefaultHost)
	for _, option := range options {
		option(s)
	}
	server := httptest.NewServer(http.HandlerFunc(s.handleRunStream))
	t.Cleanup(server.Close)
	return server, path, logger, runID
}

func getSavedPortalStream(t *testing.T, baseURL, runID string) *http.Response {
	return getSavedPortalStreamProtocol(t, baseURL, runID, "frames")
}

func getSavedPortalStreamProtocol(t *testing.T, baseURL, runID, protocol string) *http.Response {
	t.Helper()
	streamURL := baseURL + "/api/runs/stream?runKey=" + url.QueryEscape(runID)
	if protocol != "" {
		streamURL += "&protocol=" + url.QueryEscape(protocol)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(streamURL)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		resp.Body.Close()
		t.Fatalf("stream HTTP status %d, Content-Type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	return resp
}

func readPortalLegacyEvent(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var data string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		line = strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		} else if line == "" && data != "" {
			return data
		}
	}
}

func savedStreamReader(t *testing.T, r *bufio.Reader, protocol string) func(string, string) {
	t.Helper()
	return func(kind, want string) {
		t.Helper()
		if protocol == "frames" {
			frame := readPortalLogFrame(t, r)
			if frame.Type != kind || !reflect.DeepEqual(recordTexts(frame), []string{want}) {
				t.Fatalf("want %s %q, got %+v", kind, want, frame)
			}
		} else if got := readPortalLegacyEvent(t, r); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestPortalStreamLogAccessRevoked(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	for _, protocol := range []string{"plain", "frames"} {
		t.Run(protocol, func(t *testing.T) {
			server, saved, writer, id := savedPortalStreamHTTPFixture(t, "first\n")
			resp := getSavedPortalStreamProtocol(t, server.URL, id, protocol)
			defer resp.Body.Close()
			r := bufio.NewReader(resp.Body)
			read := savedStreamReader(t, r, protocol)
			read("snapshot", "first")
			if err := os.Chmod(writer.Path, 0); err != nil {
				t.Fatal(err)
			}
			// The writer still holds its append descriptor. The reader must
			// keep tailing until it can independently verify the finish.
			if err := writer.Log(events.Event{Type: events.TypeRunFinished, RunID: id, Issue: 42, Timestamp: time.Now()}); err != nil {
				t.Fatal(err)
			}
			appendSavedLog(t, saved, "mid\npart")
			read("append", "mid")
			appendSavedLog(t, saved, "ial\nlast")
			read("append", "partial")
			if err := os.Chmod(writer.Path, 0600); err != nil {
				t.Fatal(err)
			}
			read("append", "last")
			if protocol == "frames" && readPortalLogFrame(t, r).Type != "end" {
				t.Fatal("expected end")
			}
			if _, err := r.ReadByte(); err != io.EOF {
				t.Fatalf("stream did not end once: %v", err)
			}
		})
	}
}

func TestPortalStreamUsesInjectedLifecycleAcrossRewrite(t *testing.T) {
	for _, protocol := range []string{"plain", "frames"} {
		t.Run(protocol, func(t *testing.T) {
			injected := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "injected.jsonl")}
			server, saved, local, id := savedPortalStreamHTTPFixture(t, "first\npart", func(s *portalServer) {
				s.runsIndex.eventLog = events.NewIncrementalLog(injected)
			})
			// Only the repository-local log has finished. The injected log waits.
			if err := local.Log(events.Event{Type: events.TypeRunFinished, RunID: id, Issue: 42, Timestamp: time.Now()}); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{events.TypeRunStarted, events.TypeRunAwait} {
				if err := injected.Log(events.Event{Type: kind, RunID: id, Issue: 42, Timestamp: time.Now(), Payload: map[string]any{"batch_id": "test-batch"}}); err != nil {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile(injected.Path)
			if err != nil {
				t.Fatal(err)
			}
			waiting := strings.Replace(string(data), `"run.await"`, `"run.await"   `, 1)
			if err := os.WriteFile(injected.Path, []byte(waiting), 0600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(injected.Path)
			if err != nil {
				t.Fatal(err)
			}
			resp := getSavedPortalStreamProtocol(t, server.URL, id, protocol)
			defer resp.Body.Close()
			r := bufio.NewReader(resp.Body)
			read := savedStreamReader(t, r, protocol)
			read("snapshot", "first")
			appendSavedLog(t, saved, "ial\nlast")
			read("append", "partial")
			finished := strings.Replace(waiting, `"run.await"   `, `"run.finished"`, 1)
			if err := os.WriteFile(injected.Path, []byte(finished), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(injected.Path, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			read("append", "last")
			if protocol == "frames" && readPortalLogFrame(t, r).Type != "end" {
				t.Fatal("expected end")
			}
			if _, err := r.ReadByte(); err != io.EOF {
				t.Fatalf("stream did not end once: %v", err)
			}
		})
	}
}
