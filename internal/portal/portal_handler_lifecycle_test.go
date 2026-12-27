package portal

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestRunPortalServerWaitsForStaleCleanupOnShutdown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	server := newPortalServer(t.TempDir(), DefaultHost)
	server.cleanStaleRuns = func() error {
		close(started)
		<-release
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	var out bytes.Buffer
	go func() {
		result <- server.serve(ctx, 0, &out)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("stale cleanup did not start")
	}
	cancel()
	select {
	case err := <-result:
		t.Fatalf("portal server shutdown returned before stale cleanup completed: %v", err)
	case <-time.After(10 * time.Millisecond):
	}

	close(release)
	released = true
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("serve returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("portal server shutdown did not return after stale cleanup completed")
	}
}

func TestPortalServer_StartsTheRecoveryOnceAfterTheAddress(t *testing.T) {
	var out bytes.Buffer
	printed := make(chan string, 2)
	server := newPortalServer(t.TempDir(), DefaultHost)
	server.cleanStaleRuns = func() error {
		printed <- out.String()
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- server.serve(ctx, 0, &out) }()

	select {
	case got := <-printed:
		if !strings.Contains(got, "Portal listening on http://"+DefaultHost+":") {
			t.Fatalf("recovery started before the address was printed; output so far %q", got)
		}
	case err := <-result:
		t.Fatalf("serve returned before the recovery: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the recovery did not start")
	}
	cancel()
	if err := <-result; err != nil {
		t.Fatalf("serve returned error: %v", err)
	}
	if len(printed) != 0 {
		t.Fatal("the recovery started more than once")
	}
}

func TestPortalServer_DoesNotShareItsSnapshotWithAnotherServer(t *testing.T) {
	repoRoot := t.TempDir()
	first, second := newPortalServer(repoRoot, DefaultHost), newPortalServer(repoRoot, DefaultHost)
	runID := fixtureRunID("42")

	if runs, err := first.runsIndex.Snapshot(context.Background()); err != nil || len(runs) != 0 {
		t.Fatalf("first server before the run: %d runs, error %v", len(runs), err)
	}
	recordFinishedRuns(t, repoRoot, runID)
	runs, err := second.runsIndex.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].RunID != runID {
		t.Fatalf("second server must read the repository itself, got %#v", runs)
	}
}
