package batch

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/shellenv"
)

// fakeGH puts a gh on PATH that writes output and exits with status. The
// returned function reads the arguments of its last call.
func fakeGH(t *testing.T, output string, status int) (lastCall func() string) {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" > %s\necho %s\nexit %d\n", shellenv.Quote(calls), shellenv.Quote(output), status)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string {
		data, err := os.ReadFile(calls)
		if err != nil {
			t.Fatalf("gh was not called: %v", err)
		}
		return strings.TrimSpace(string(data))
	}
}

func TestLookupOpenPR_None(t *testing.T) {
	lastCall := fakeGH(t, "[]", 0)

	exists, number, mergeable, err := LookupOpenPR("42-fix-bug")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exists {
		t.Fatalf("exists = true, want false (no open PR)")
	}
	if number != 0 {
		t.Fatalf("number = %d, want 0", number)
	}
	if mergeable != "" {
		t.Fatalf("mergeable = %q, want empty", mergeable)
	}
	if got, want := lastCall(), "pr list --head 42-fix-bug --state open --json number,mergeable --limit 1"; got != want {
		t.Fatalf("gh arguments = %q, want %q", got, want)
	}
}

func TestLookupOpenPR_OpenClean(t *testing.T) {
	fakeGH(t, `[{"mergeable":"MERGEABLE","number":17}]`, 0)

	exists, number, mergeable, err := LookupOpenPR("42-fix-bug")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Fatalf("exists = false, want true")
	}
	if number != 17 {
		t.Fatalf("number = %d, want 17", number)
	}
	if mergeable != "MERGEABLE" {
		t.Fatalf("mergeable = %q, want MERGEABLE", mergeable)
	}
}

func TestLookupOpenPR_OpenConflicting(t *testing.T) {
	fakeGH(t, `[{"mergeable":"CONFLICTING","number":42}]`, 0)

	exists, number, mergeable, err := LookupOpenPR("42-fix-bug")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Fatalf("exists = false, want true")
	}
	if number != 42 {
		t.Fatalf("number = %d, want 42", number)
	}
	if mergeable != "CONFLICTING" {
		t.Fatalf("mergeable = %q, want CONFLICTING", mergeable)
	}
}

func TestLookupOpenPR_OpenUnknown(t *testing.T) {
	fakeGH(t, `[{"mergeable":"UNKNOWN","number":9}]`, 0)

	exists, _, mergeable, err := LookupOpenPR("42-fix-bug")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Fatalf("exists = false, want true")
	}
	if mergeable != "UNKNOWN" {
		t.Fatalf("mergeable = %q, want UNKNOWN", mergeable)
	}
}

func TestLookupOpenPR_GHError(t *testing.T) {
	fakeGH(t, "gh not authenticated", 1)

	exists, _, _, err := LookupOpenPR("42-fix-bug")
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "gh not authenticated") {
		t.Fatalf("err = %v, want the output of gh", err)
	}
	if exists {
		t.Fatalf("exists = true on error, want false")
	}
}

// openPRChecks are the two places where a session asks for the open pull
// request of its branch.
func openPRChecks(session *runSession) map[string]any {
	conflict, _ := session.detectConflictingPR("42-fix-bug")
	blocker, _ := session.hasBlockingOpenPR("42-fix-bug")
	return map[string]any{"conflict": conflict["pr_number"], "blocker": blocker["pr_number"]}
}

func TestRunSession_FindsOpenPRsWithItsOwnLookup(t *testing.T) {
	build := func(number int) *runSession {
		return &runSession{
			deps: runDeps{errorLog: io.Discard},
			opts: runSessionOptions{lookupOpenPR: func(string) (bool, int, string, error) { return true, number, "CONFLICTING", nil }},
		}
	}
	first, second := build(1), build(2)

	if got, want := openPRChecks(first), map[string]any{"conflict": 1, "blocker": 1}; !maps.Equal(got, want) {
		t.Errorf("first session found %v, want %v", got, want)
	}
	if got, want := openPRChecks(second), map[string]any{"conflict": 2, "blocker": 2}; !maps.Equal(got, want) {
		t.Errorf("second session found %v, want %v", got, want)
	}
}

func TestRunSession_FindsOpenPRsWithGHByDefault(t *testing.T) {
	fakeGH(t, `[{"mergeable":"CONFLICTING","number":42}]`, 0)

	got := openPRChecks(&runSession{deps: runDeps{errorLog: io.Discard}})

	if want := map[string]any{"conflict": 42, "blocker": 42}; !maps.Equal(got, want) {
		t.Errorf("found %v, want %v", got, want)
	}
}
