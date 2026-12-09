package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

// Every classification reads the phrase file, so the daemon applies an edit
// without a restart, and an invalid file is reported instead of guessed.
func TestReviewQuotaClassificationReadsThePhraseFileOnEveryCall(t *testing.T) {
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	d, _, dir := newDaemonForTest(t, &fakeGH{}, &quotaProbeRunner{}, cfg)
	quotaPath := filepath.Join(dir, "agent-quota.md")
	providerErr := errors.New("Error: Provider credits exhausted for today")

	quota, err := d.classifyQuotaError(providerErr)
	if err != nil || quota {
		t.Fatalf("classify with the shipped default = (%t, %v), want (false, nil)", quota, err)
	}
	if data, err := os.ReadFile(quotaPath); err != nil || string(data) != agentquota.DefaultMarkdown() {
		t.Fatalf("classification did not materialize the shipped default: %v", err)
	}

	if err := os.WriteFile(quotaPath, []byte("- provider credits exhausted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if quota, err := d.classifyQuotaError(providerErr); err != nil || !quota {
		t.Fatalf("classify after adding the phrase = (%t, %v), want (true, nil)", quota, err)
	}

	if err := os.WriteFile(quotaPath, []byte("- provider credits exhausted\n-\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	quota, err = d.classifyQuotaError(providerErr)
	if quota || err == nil || !strings.Contains(err.Error(), quotaPath+":2:") || !strings.Contains(err.Error(), "empty phrase") {
		t.Fatalf("classify with an invalid file = (%t, %v), want (false, the file's validation error)", quota, err)
	}
	if d.isQuotaError(providerErr) {
		t.Fatal("health classification treated an unclassifiable error as a quota limit")
	}
}

// A review launch that fails while the phrase file is invalid is an ordinary
// launch failure carrying the file's error, never a daemon-wide quota pause.
func TestReviewWithAnInvalidPhraseFileIsAnOrdinaryLaunchFailure(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
	runner := &quotaProbeRunner{reviewErr: errors.New("prompt-only run failed: Error: The usage limit has been reached")}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	d, logs, dir := newDaemonForTest(t, gh, runner, cfg)
	if err := os.WriteFile(filepath.Join(dir, "agent-quota.md"), []byte("# nothing listed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.Clock = func() time.Time { return now }
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())

	if runner.reviewCalls != 1 {
		t.Fatalf("review calls = %d, want 1", runner.reviewCalls)
	}
	if d.IsQuotaPaused() {
		t.Fatal("an unclassifiable failure entered the daemon-wide quota pause")
	}
	if !strings.Contains(logs.String(), "agent-quota.md") || !strings.Contains(logs.String(), "no phrases") {
		t.Fatalf("daemon log does not report the phrase file error:\n%s", logs.String())
	}
}
