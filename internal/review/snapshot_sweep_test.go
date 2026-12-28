package review

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/sandbox"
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

func TestDaemon_SweepsSnapshotsBeforeTheFirstScan(t *testing.T) {
	gh := scanProbeGH{fakeGH: &fakeGH{}, probe: make(chan func(), 1)}
	d, buf, dir := newDaemonForTest(t, gh, &capturedRequest{}, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"})
	write := func(folder string, files map[string]string) string {
		t.Helper()
		snapshot := filepath.Join(dir, "batches", folder, "config")
		if err := os.MkdirAll(snapshot, 0700); err != nil {
			t.Fatal(err)
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(snapshot, name), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return snapshot
	}
	// The owner file of a snapshot that is still locked, without the lock.
	owned := t.TempDir()
	_, cleanup, err := sandbox.ResolveConfigMounts(owned, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	record, err := os.ReadFile(filepath.Join(owned, "config", ".sandman-owner"))
	if err != nil {
		t.Fatal(err)
	}
	abandoned := write("review-1/runs/review-1", map[string]string{"hosts.yml": "fake token", ".sandman-owner": string(record)})
	unproven := write("review-2/runs/review-2", map[string]string{"hosts.yml": "fake token"})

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
