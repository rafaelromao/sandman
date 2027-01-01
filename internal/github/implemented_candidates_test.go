package github

import (
	"os"
	"strings"
	"testing"
)

// PR #30 names no readable merge commit, so its check alone fails.
func TestImplementedCandidatesUnreadablePR(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	nodes := nativeLinks(17,
		closingNode(30, "main", h.implementationHead, ""),
		closingNode(45, "main", h.implementationHead, h.implementation),
	)

	got, _, err := implementedLookup(t, "main", []int{17}, lookupResponse(h.tip, nodes))
	if err != nil || got[17].Number != 45 {
		t.Fatalf("later candidate qualifies: %v, %v; want PR #45", got, err)
	}

	got, _, err = implementedLookup(t, "main", []int{17}, lookupResponse(h.initial, nodes))
	if got != nil || err == nil || !strings.Contains(err.Error(), "PR #30") {
		t.Fatalf("no candidate qualifies: %v, %v; want the error of PR #30", got, err)
	}
}

func TestImplementedCandidatesShallowGap(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	gitRun(t, "revert", "--no-edit", h.implementation)
	tip := gitRun(t, "rev-parse", "HEAD")
	if err := os.WriteFile(".git/shallow", []byte(tip+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nodes := nativeLinks(17,
		closingNode(30, "main", h.implementationHead, h.implementation),
		closingNode(45, "main", h.implementationHead, tip),
	)
	got, _, err := implementedLookup(t, "main", []int{17}, lookupResponse(tip, nodes))
	if err != nil || got[17].Number != 45 {
		t.Fatalf("later candidate qualifies: %v, %v; want PR #45", got, err)
	}
}
