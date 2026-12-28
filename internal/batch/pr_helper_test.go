package batch

import (
	"fmt"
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
