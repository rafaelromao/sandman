package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/portal"
)

// The command tests read the Portal as its page does: over HTTP, from a
// running server. These types name the parts of the API that they check.

type portalAPIRun struct {
	Key          string           `json:"key"`
	RunID        string           `json:"runId"`
	Kind         string           `json:"kind"`
	Status       string           `json:"status"`
	IssueNumber  int              `json:"issueNumber"`
	BatchKey     string           `json:"batchKey"`
	BatchIssues  []int            `json:"batchIssues"`
	SocketPath   string           `json:"socketPath"`
	LogPath      string           `json:"logPath"`
	Log          string           `json:"log"`
	Events       []portalAPIEvent `json:"events"`
	FinishedAt   *time.Time       `json:"finishedAt"`
	LastOutputAt *time.Time       `json:"lastOutputAt"`
	Archived     bool             `json:"archived"`
	SourceExists bool             `json:"sourceExists"`
}

type portalAPIEvent struct {
	Type    string         `json:"type"`
	Payload map[string]any `json:"payload"`
}

type portalAPIInstance struct {
	Name       string `json:"name"`
	SocketPath string `json:"socketPath"`
}

// runningPortal is a Portal server that listens in this process.
type runningPortal struct {
	url string
	// stop shuts the server down and waits until it has ended. By then its
	// startup recovery of stale runs has ended too, so a test may change what is
	// alive, or count recovered runs, without racing the server.
	stop func()
}

// startPortal serves the repository at repoRoot on a free loopback port.
func startPortal(t *testing.T, repoRoot string) *runningPortal {
	t.Helper()
	return startPortalWith(t, func(ctx context.Context, out io.Writer) error {
		log := events.NewIncrementalLog(&events.JSONLLogger{Path: paths.NewLayout(nil, repoRoot).EventsLogPath})
		return portal.Serve(ctx, repoRoot, 0, "", out, log)
	})
}

// startPortalWith runs serve until the test stops it, and returns once serve has
// written the address it listens on.
func startPortalWith(t *testing.T, serve func(ctx context.Context, out io.Writer) error) *runningPortal {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := serve(ctx, writer)
		_ = writer.Close()
		done <- err
	}()
	var once sync.Once
	stop := func() {
		t.Helper()
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("the Portal stopped with %v, want a clean exit", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("the Portal did not stop")
			}
		})
	}
	t.Cleanup(stop)

	lines := bufio.NewReader(reader)
	line, err := lines.ReadString('\n')
	if err != nil {
		t.Fatalf("read the Portal's address line: %q, %v", line, err)
	}
	go func() { _, _ = io.Copy(io.Discard, lines) }()
	url, found := strings.CutPrefix(strings.TrimSpace(line), "Portal listening on ")
	if !found {
		t.Fatalf("the Portal's address line = %q", line)
	}
	return &runningPortal{url: url, stop: stop}
}

func fetchPortalRuns(t *testing.T, baseURL string) []portalAPIRun {
	t.Helper()
	var payload struct {
		Runs []portalAPIRun `json:"runs"`
	}
	fetchPortalJSON(t, baseURL+"/api/runs", &payload)
	return payload.Runs
}

func fetchPortalInstances(t *testing.T, baseURL string) []portalAPIInstance {
	t.Helper()
	var payload struct {
		Instances []portalAPIInstance `json:"instances"`
	}
	fetchPortalJSON(t, baseURL+"/api/instances", &payload)
	return payload.Instances
}

func fetchPortalJSON(t *testing.T, url string, payload any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(payload); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

func portalRunByID(t *testing.T, runs []portalAPIRun, runID string) portalAPIRun {
	t.Helper()
	for _, run := range runs {
		if run.RunID == runID {
			return run
		}
	}
	t.Fatalf("the Portal has no run %q: %+v", runID, runs)
	return portalAPIRun{}
}

// archivePortalRun asks the Portal to archive one run and returns its answer.
func archivePortalRun(t *testing.T, baseURL, runID string) (int, string) {
	t.Helper()
	request, err := json.Marshal(map[string]string{"runId": runID})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(baseURL+"/api/runs/archive", "application/json", strings.NewReader(string(request)))
	if err != nil {
		t.Fatalf("archive run %s: %v", runID, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}
