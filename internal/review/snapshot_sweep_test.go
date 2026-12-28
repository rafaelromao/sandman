package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/sandbox/sandboxtest"
)

// scanProbeGH calls probe when the daemon scans for the first time.
type scanProbeGH struct {
	*fakeGH
	probe chan func()
}

func (g scanProbeGH) ListOpenPRs(ctx context.Context) ([]github.PR, error) {
	select {
	case probe := <-g.probe:
		probe()
	default:
	}
	return g.fakeGH.ListOpenPRs(ctx)
}

// writeSnapshot creates the config snapshot of a review Run below baseDir.
func writeSnapshot(t *testing.T, baseDir, runID string, abandoned bool) string {
	t.Helper()
	snapshot := filepath.Join(baseDir, "batches", runID, "runs", runID, "config")
	if err := os.MkdirAll(snapshot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapshot, "hosts.yml"), []byte("fake token"), 0600); err != nil {
		t.Fatal(err)
	}
	if abandoned {
		sandboxtest.AbandonSnapshot(t, snapshot)
	}
	return snapshot
}

func TestDaemon_SweepsSnapshotsBeforeTheFirstScan(t *testing.T) {
	gh := scanProbeGH{fakeGH: &fakeGH{}, probe: make(chan func(), 1)}
	d, buf, dir := newDaemonForTest(t, gh, &capturedRequest{}, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"})
	abandoned := writeSnapshot(t, dir, "review-1", true)
	unproven := writeSnapshot(t, dir, "review-2", false)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	scanned := false
	gh.probe <- func() {
		scanned = true
		if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
			t.Errorf("the abandoned snapshot is still there at the first scan: %v", err)
		}
		if _, err := os.Stat(unproven); err != nil {
			t.Errorf("a snapshot that may be in use was removed: %v", err)
		}
		cancel()
	}
	if err := d.Run(ctx); err != nil {
		t.Fatal(err)
	}

	if !scanned {
		t.Fatal("the daemon did not scan")
	}
	for _, want := range []string{"removed 1 stale config snapshot", unproven} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log does not contain %q:\n%s", want, buf.String())
		}
	}
}

// A daemon acts for the repository once it has its control socket, not before.
func TestDaemon_LeavesSnapshotsAloneWhenItCannotStart(t *testing.T) {
	d, _, dir := newDaemonForTest(t, &fakeGH{}, &capturedRequest{}, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"})
	abandoned := writeSnapshot(t, dir, "review-1", true)
	if err := os.WriteFile(d.reviewsDir(), nil, 0600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := d.Run(ctx); err == nil || !strings.Contains(err.Error(), "create reviews dir") {
		t.Fatalf("Run = %v, want the socket directory to fail", err)
	}
	if _, err := os.Stat(abandoned); err != nil {
		t.Errorf("the daemon swept without its socket: %v", err)
	}
}

func TestDaemon_SnapshotSweepReportsAnUnreadableEventLog(t *testing.T) {
	d, buf, dir := newDaemonForTest(t, &fakeGH{}, &capturedRequest{}, &config.Config{})
	unproven := writeSnapshot(t, dir, "review-1", false)

	d.sweepStaleSnapshots(unreadableEventLog{})

	for _, want := range []string{"disk error", unproven} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log does not contain %q:\n%s", want, buf.String())
		}
	}
	if _, err := os.Stat(unproven); err != nil {
		t.Errorf("a snapshot that may be in use was removed: %v", err)
	}
}

type unreadableEventLog struct{ events.EventLog }

func (unreadableEventLog) Read() ([]events.Event, error) { return nil, errors.New("disk error") }
