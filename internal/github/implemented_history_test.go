package github

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type gitHistory struct {
	initial, implementation, tip string
	// Pull request heads, whose changes arrived as implementation and tip.
	implementationHead, tipHead string
}

func TestImplementedRechecksRemoteTip(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	gitRun(t, "revert", "--no-edit", h.implementation)
	reverted := gitRun(t, "rev-parse", "HEAD")
	runner := &fakeRunner{responses: []fakeResponse{
		{output: implementedRepoResponse},
		{output: historyResponse(reverted, h.implementationHead, h.implementation)},
		{output: historyResponse(h.initial, h.implementationHead, h.implementation)},
	}}
	client := NewCLIClient(WithRunner(runner))
	for _, want := range []bool{true, false} {
		got, err := client.FindImplementingPRs(context.Background(), "feature/x", []int{17})
		if err != nil || (got[17].Number == 40) != want {
			t.Fatalf("lookup after revert, then branch recreation: got %v, %v; want included=%t", got, err, want)
		}
	}
}

// The tip includes the implementation and an unrelated change.
func newGitHistory(t *testing.T) gitHistory {
	t.Helper()
	gitRun(t, "init")
	gitRun(t, "symbolic-ref", "HEAD", "refs/heads/main")
	gitRun(t, "config", "user.name", "Sandman Test")
	gitRun(t, "config", "user.email", "sandman-test@example.invalid")
	gitRun(t, "config", "commit.gpgSign", "false")
	initial := gitCommit(t, "base.txt", "initial content")
	implementation := gitCommit(t, "implementation.txt", "implementation content")
	tip := gitCommit(t, "unrelated.txt", "unrelated content")
	head := func(result string) string {
		return gitRun(t, "commit-tree", result+"^{tree}", "-p", initial, "-m", "pull request head")
	}
	return gitHistory{initial: initial, implementation: implementation, tip: tip,
		implementationHead: head(implementation), tipHead: head(tip)}
}

// gitCommit writes name with content and commits it on the current branch,
// returning the new commit SHA.
func gitCommit(t *testing.T, name, content string) string {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	gitRun(t, "add", "--", name)
	gitRun(t, "commit", "--quiet", "--message", "add "+name)
	return gitRun(t, "rev-parse", "HEAD")
}

func gitRun(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func historyResponse(tip, head, merged string) string {
	return lookupResponse(tip, nativeLinks(17, closingNode(40, "feature/x", head, merged)))
}

func TestImplementedPromotedMerge(t *testing.T) {
	t.Chdir(t.TempDir())
	history := newGitHistory(t)
	if history.implementation == "" || history.tip == history.implementation {
		t.Fatal("fixture needs distinct implementation and tip commits")
	}
	graphql := historyResponse(history.tip, history.implementationHead, history.implementation)
	got, _, err := implementedLookup(t, "main", []int{17}, graphql)
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}
	if pr := got[17]; pr.Number != 40 || pr.BaseRefName != "feature/x" {
		t.Fatalf("FindImplementingPRs() = %+v, want issue 17 implemented by promoted PR 40 from feature/x", got)
	}
}

func TestImplementedRemoteObjectsWithoutCheckout(t *testing.T) {
	origin := t.TempDir()
	t.Chdir(origin)
	h := newGitHistory(t)
	t.Chdir(t.TempDir())
	gitRun(t, "init")
	gitRun(t, "remote", "add", "origin", origin)
	got, _, err := implementedLookup(t, "main", []int{17}, historyResponse(h.tip, h.implementationHead, h.implementation))
	if err != nil || got[17].Number != 40 {
		t.Fatalf("lookup before first local fetch: %v, %v", got, err)
	}
	if refs := gitRun(t, "for-each-ref"); refs != "" {
		t.Fatalf("lookup created refs: %s", refs)
	}
	if _, err := os.Stat(".git/FETCH_HEAD"); !os.IsNotExist(err) {
		t.Fatalf("lookup wrote FETCH_HEAD: %v", err)
	}
}

func TestImplementedMissingEvidenceFailsLookup(t *testing.T) {
	t.Chdir(t.TempDir())
	gitRun(t, "init")
	for _, response := range []string{
		historyResponse("", beforeOID, tipOID),
		historyResponse(tipOID, beforeOID, ""),
		historyResponse(tipOID, beforeOID, "--help"),
		historyResponse(tipOID, beforeOID, beforeOID), // No objects and no remote.
	} {
		got, _, err := implementedLookup(t, "main", []int{17}, response)
		if err == nil || got != nil || !strings.Contains(err.Error(), "PR #40") {
			t.Errorf("incomplete evidence: got %v, %v; want a lookup error naming PR #40", got, err)
		}
	}
}

func TestImplementedCombinedSquash(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	gitRun(t, "checkout", "-qb", "delivery", h.initial)
	gitRun(t, "checkout", h.tip, "--", "implementation.txt", "unrelated.txt")
	tip := gitCommit(t, "extra.txt", "part of the larger squash")
	if err := os.WriteFile("extra.txt", []byte("local edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, "add", "extra.txt")
	if err := os.WriteFile("extra.txt", []byte("unstaged edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		return gitRun(t, "show-ref", "--head") + gitRun(t, "diff", "--cached") + gitRun(t, "diff")
	}
	before := snapshot()
	got, _, err := implementedLookup(t, "main", []int{17}, historyResponse(tip, h.tipHead, h.tip))
	if err != nil || got[17].Number != 40 {
		t.Fatalf("complete change included by squash: %v, %v", got, err)
	}
	if snapshot() != before {
		t.Fatal("lookup changed refs, index or checkout")
	}
}

func TestImplementedCherryPicks(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	gitRun(t, "checkout", "-qb", "delivery", h.initial)
	gitCommit(t, "extra.txt", "unrelated work")
	gitRun(t, "cherry-pick", h.tip)
	check := func(want bool) {
		t.Helper()
		tip := gitRun(t, "rev-parse", "HEAD")
		got, _, err := implementedLookup(t, "main", []int{17}, historyResponse(tip, h.tipHead, h.tip))
		if err != nil || (got[17].Number == 40) != want {
			t.Fatalf("lookup %s: %v, %v; want included=%t", tip, got, err, want)
		}
	}
	check(false) // Only the last commit of a multi-commit change.
	gitRun(t, "cherry-pick", h.implementation)
	check(true)
	gitCommit(t, "implementation.txt", "conflicting edit")
	check(false)
}

func TestImplementedEmptyChangeWithoutAncestry(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	gitRun(t, "commit", "--allow-empty", "-m", "empty")
	empty := gitRun(t, "rev-parse", "HEAD")
	got, _, err := implementedLookup(t, "main", []int{17}, historyResponse(h.initial, gitRun(t, "commit-tree", empty+"^{tree}", "-p", h.tip, "-m", "pull request head"), empty))
	if err != nil || len(got) != 0 {
		t.Fatalf("empty replay qualified: %v, %v", got, err)
	}
}

func TestImplementedShallowGap(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	gitRun(t, "revert", "--no-edit", h.implementation)
	tip := gitRun(t, "rev-parse", "HEAD")
	// Both endpoints are available but the intervening history is cut off.
	if err := os.WriteFile(".git/shallow", []byte(tip+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, err := implementedLookup(t, "main", []int{17}, historyResponse(tip, h.implementationHead, h.implementation))
	if got != nil || err == nil || !strings.Contains(err.Error(), "shallow") {
		t.Fatalf("incomplete history: %v, %v; want shallow history error", got, err)
	}
}

func TestImplementedShallowEquivalentChange(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	gitRun(t, "checkout", "-qb", "delivery", h.initial)
	gitCommit(t, "other.txt", "unrelated work")
	gitRun(t, "cherry-pick", h.implementation)
	tip := gitRun(t, "rev-parse", "HEAD")
	if err := os.WriteFile(".git/shallow", []byte(tip+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, err := implementedLookup(t, "main", []int{17}, historyResponse(tip, h.implementationHead, h.implementation))
	if err != nil || got[17].Number != 40 {
		t.Fatalf("cherry-pick proven by replay despite shallow history: %v, %v", got, err)
	}
}

func TestImplementedConflictIgnoresLocalDriver(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	gitRun(t, "checkout", "-qb", "delivery", h.initial)
	gitCommit(t, ".gitattributes", "implementation.txt merge=ours\n")
	tip := gitCommit(t, "implementation.txt", "incompatible content")
	gitRun(t, "config", "merge.ours.driver", "true")
	got, _, err := implementedLookup(t, "main", []int{17}, historyResponse(tip, h.implementationHead, h.implementation))
	if err != nil || len(got) != 0 {
		t.Fatalf("driver masked a conflict: %v, %v", got, err)
	}
}

func TestImplementedAdvancedBase(t *testing.T) {
	for _, method := range []string{"squash", "merge", "rebase"} {
		t.Run(method, func(t *testing.T) {
			t.Chdir(t.TempDir())
			h := newGitHistory(t)
			gitRun(t, "checkout", "-qb", "integration", h.initial)
			gitCommit(t, "another-pr.txt", "landed after the last push")
			switch method {
			case "merge":
				gitRun(t, "merge", "--no-ff", "-m", "merge", h.tip)
			case "squash":
				gitRun(t, "merge", "--squash", h.tip)
				gitRun(t, "commit", "-m", "squash")
			case "rebase":
				gitRun(t, "cherry-pick", h.implementation, h.tip)
			}
			merged := gitRun(t, "rev-parse", "HEAD")
			node := closingNode(40, "integration", h.tip, merged)
			gitRun(t, "checkout", "-qb", "release", h.initial)
			gitCommit(t, "release.txt", "release only")
			check := func(want bool) {
				t.Helper()
				tip := gitRun(t, "rev-parse", "HEAD")
				got, _, err := implementedLookup(t, "release", []int{17}, lookupResponse(tip, nativeLinks(17, node)))
				if err != nil || (got[17].Number == 40) != want {
					t.Fatalf("lookup on %s: %v, %v; want included=%t", method, got, err, want)
				}
			}
			switch method {
			case "rebase":
				gitRun(t, "cherry-pick", merged)
				check(false)
				gitRun(t, "cherry-pick", merged+"^")
			case "merge":
				gitRun(t, "cherry-pick", "-m", "1", merged)
			case "squash":
				gitRun(t, "cherry-pick", merged)
			}
			check(true)
		})
	}
}

func TestImplementedErrorsCarryGitsExplanation(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	fails := func(graphql string, wants ...string) {
		t.Helper()
		_, _, err := implementedLookup(t, "main", []int{17}, graphql)
		for _, want := range wants {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("lookup error = %v; want it to contain %q", err, want)
			}
		}
	}
	// No origin to fetch the missing merge commit from.
	fails(historyResponse(h.tip, h.implementationHead, beforeOID), "does not appear to be a git repository")

	// As in a blobless partial clone: the trees are here, a file's content is not.
	gitRun(t, "checkout", "-qb", "delivery", h.initial)
	tip := gitCommit(t, "implementation.txt", "incompatible content")
	blob := gitRun(t, "rev-parse", "HEAD:implementation.txt")
	if err := os.Remove(filepath.Join(".git", "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	fails(historyResponse(tip, h.implementationHead, h.implementation), "Git 2.40", "partial clone", blob)
}
