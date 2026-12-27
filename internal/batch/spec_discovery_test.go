package batch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/github/githubtest"
)

// discoveryClient is a client with the two optional capabilities of the
// open-issue scan. It records how they are used.
type discoveryClient struct {
	*githubtest.Client

	// openIssues answers ListOpenIssues.
	openIssues []github.Issue
	// forcePostError fails every PostIssueComment call.
	forcePostError error

	postedComments        []postedComment
	listOpenIssuesCalls   int
	postIssueCommentCalls int
}

type postedComment struct {
	issueNumber int
	body        string
}

func newDiscoveryClient() *discoveryClient {
	return &discoveryClient{Client: &githubtest.Client{}}
}

func (c *discoveryClient) ListOpenIssues(context.Context) ([]github.Issue, error) {
	c.listOpenIssuesCalls++
	return c.openIssues, nil
}

func (c *discoveryClient) PostIssueComment(_ context.Context, issueNumber int, body string) error {
	c.postIssueCommentCalls++
	if c.forcePostError != nil {
		return c.forcePostError
	}
	c.postedComments = append(c.postedComments, postedComment{issueNumber: issueNumber, body: body})
	return nil
}

// --- Tests ---

// TestBuildDiscoveredChildrenComment pins the comment-body format:
// hidden HTML marker followed by a `## Discovered children` H2
// section with `- #N` bullets sorted ascending. The format is what
// the existing comment harvest (github.ParseChildrenFromBody) recognises on
// subsequent runs, so the expensive open-issue scan is short-circuited
// for any spec whose marker comment is intact.
func TestBuildDiscoveredChildrenComment(t *testing.T) {
	t.Parallel()
	got := buildDiscoveredChildrenComment([]int{103, 101, 102})
	want := "<!-- sandman-discovered-children -->\n\n## Discovered children\n\n- #101\n- #102\n- #103\n"
	if got != want {
		t.Errorf("unexpected comment body:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestOpenIssueScan_FiresWhenCheaperSourcesEmpty reproduces the
// threeterm-#58-style gap: spec body is silent, no comments, no
// native sub-issues, search returns nothing, but two open issues in
// the repo carry `## Parent` citations of the spec. The scan must
// find them, accept them via the verifier, and post the marker
// comment exactly once.
func TestOpenIssueScan_FiresWhenCheaperSourcesEmpty(t *testing.T) {
	t.Parallel()
	spec := &github.Issue{
		Number: 58,
		Title:  "umbrella spec",
		Body:   "## Problem Statement\n\nUmbrella for v2.\n",
	}
	client := newDiscoveryClient()
	client.Issues = map[int]*github.Issue{spec.Number: spec}
	client.openIssues = []github.Issue{
		{
			Number: 232,
			Body:   "## Parent\n\n#58\n",
		},
		{
			Number: 234,
			Body:   "## Parent\n\n#58\n",
		},
		// A non-matching open issue — must be ignored.
		{
			Number: 999,
			Body:   "## Parent\n\n#999\n",
		},
	}

	resolver := NewSpecificationResolver(client, io.Discard)
	got := resolver.collectCandidates(context.Background(), 58, spec.Body, nil)
	wantSet := map[int]bool{232: true, 234: true}
	if len(got) != len(wantSet) {
		t.Fatalf("expected %d candidates, got %d: %v", len(wantSet), len(got), got)
	}
	for _, n := range got {
		if !wantSet[n] {
			t.Errorf("unexpected candidate #%d in %v", n, got)
		}
	}
	if client.listOpenIssuesCalls != 1 {
		t.Errorf("expected exactly 1 ListOpenIssues call, got %d", client.listOpenIssuesCalls)
	}
	if client.postIssueCommentCalls != 1 {
		t.Fatalf("expected exactly 1 PostIssueComment call, got %d", client.postIssueCommentCalls)
	}
	posted := client.postedComments[0]
	if posted.issueNumber != 58 {
		t.Errorf("expected comment on issue 58, got %d", posted.issueNumber)
	}
	if !strings.Contains(posted.body, discoveredChildrenMarker) {
		t.Errorf("posted comment missing marker %q; got:\n%s", discoveredChildrenMarker, posted.body)
	}
	if !strings.Contains(posted.body, "## Discovered children") {
		t.Errorf("posted comment missing heading; got:\n%s", posted.body)
	}
	for _, n := range []string{"- #232", "- #234"} {
		if !strings.Contains(posted.body, n) {
			t.Errorf("posted comment missing bullet %s; got:\n%s", n, posted.body)
		}
	}
	if strings.Contains(posted.body, "- #999") {
		t.Errorf("posted comment should not contain non-matching issue #999; got:\n%s", posted.body)
	}
}

// TestOpenIssueScan_SkippedWhenCheaperSourcesReturnCandidates
// verifies the gating: when the spec body has a child reference (or
// any cheaper source fires), the expensive open-issue scan is not
// invoked. This is the same gate the existing mention-search fallback
// uses (`len(order) == 0` after the cheaper sources).
func TestOpenIssueScan_SkippedWhenCheaperSourcesReturnCandidates(t *testing.T) {
	t.Parallel()
	spec := &github.Issue{
		Number: 100,
		Body:   "## Children\n\n- #101\n",
	}
	client := newDiscoveryClient()
	client.Issues = map[int]*github.Issue{spec.Number: spec}
	// Even with open issues ready, the scan should not fire because
	// the body already declared #101 as a child.
	client.openIssues = []github.Issue{
		{Number: 200, Body: "## Parent\n\n#100\n"},
	}

	resolver := NewSpecificationResolver(client, io.Discard)
	got := resolver.collectCandidates(context.Background(), 100, spec.Body, nil)
	if len(got) != 1 || got[0] != 101 {
		t.Fatalf("expected [101] from body, got %v", got)
	}
	if client.listOpenIssuesCalls != 0 {
		t.Errorf("expected 0 ListOpenIssues calls when cheaper sources fired, got %d", client.listOpenIssuesCalls)
	}
	if client.postIssueCommentCalls != 0 {
		t.Errorf("expected 0 PostIssueComment calls when cheaper sources fired, got %d", client.postIssueCommentCalls)
	}
}

// TestOpenIssueScan_FilterUsesBroadenedParentMatcher verifies the
// scan reuses HasParentSectionBacklinkTo from ADR-0042: a candidate
// whose body uses `## Parent area` (substring match, not the strict
// `^## Parent$` literal) is harvested. Without the broadened matcher
// the candidate would be invisible to the scan.
func TestOpenIssueScan_FilterUsesBroadenedParentMatcher(t *testing.T) {
	t.Parallel()
	spec := &github.Issue{
		Number: 500,
		Body:   "## Problem Statement\n\nUmbrella for the v2 effort.\n",
	}
	client := newDiscoveryClient()
	client.Issues = map[int]*github.Issue{spec.Number: spec}
	client.openIssues = []github.Issue{
		{Number: 501, Body: "## Parent area\n\n#500\n"},
		{Number: 502, Body: "## parent\n\n#500\n"},  // case-insensitive
		{Number: 503, Body: "### Parent\n\n#500\n"}, // H3 — must NOT match (broadened matcher is H2 only)
	}

	resolver := NewSpecificationResolver(client, io.Discard)
	got := resolver.collectCandidates(context.Background(), 500, spec.Body, nil)
	gotSet := map[int]bool{}
	for _, n := range got {
		gotSet[n] = true
	}
	if !gotSet[501] {
		t.Errorf("expected `## Parent area` candidate #501 to be accepted; got %v", got)
	}
	if !gotSet[502] {
		t.Errorf("expected lowercase `## parent` candidate #502 to be accepted; got %v", got)
	}
	if gotSet[503] {
		t.Errorf("expected H3 `### Parent` candidate #503 to be REJECTED; got %v", got)
	}
}

// TestOpenIssueScan_FilterAcceptsMultiRefParentSection reproduces
// the threeterm umbrella pattern: a candidate's `## Parent area`
// section cites both its intermediate parent area AND the umbrella
// spec. The scan must accept it when the spec number is in the
// reference set.
func TestOpenIssueScan_FilterAcceptsMultiRefParentSection(t *testing.T) {
	t.Parallel()
	spec := &github.Issue{
		Number: 58,
		Body:   "## Problem Statement\n\nUmbrella.\n",
	}
	client := newDiscoveryClient()
	client.Issues = map[int]*github.Issue{spec.Number: spec}
	client.openIssues = []github.Issue{
		{Number: 232, Body: "## Parent area\n\n#59\n#58\n"},
	}

	resolver := NewSpecificationResolver(client, io.Discard)
	got := resolver.collectCandidates(context.Background(), 58, spec.Body, nil)
	if len(got) != 1 || got[0] != 232 {
		t.Fatalf("expected multi-ref candidate #232 accepted; got %v", got)
	}
}

// TestOpenIssueScan_ExcludesSpecItself guards against the scan
// harvesting the spec issue as its own child. The resolver's `add`
// closure already filters by `n == parent`, but the scan helper
// short-circuits earlier for clarity.
func TestOpenIssueScan_ExcludesSpecItself(t *testing.T) {
	t.Parallel()
	spec := &github.Issue{
		Number: 100,
		Body:   "## Problem Statement\n\nSelf-referential.\n",
	}
	client := newDiscoveryClient()
	client.Issues = map[int]*github.Issue{spec.Number: spec}
	// The spec itself appears in the open-issue list (the gh CLI
	// returns it because it is open). It must be excluded.
	client.openIssues = []github.Issue{
		{Number: 100, Body: "## Parent\n\n#100\n"},
		{Number: 101, Body: "## Parent\n\n#100\n"},
	}

	resolver := NewSpecificationResolver(client, io.Discard)
	got := resolver.collectCandidates(context.Background(), 100, spec.Body, nil)
	for _, n := range got {
		if n == 100 {
			t.Errorf("spec #100 must not be harvested as its own child; got %v", got)
		}
	}
	if len(got) != 1 || got[0] != 101 {
		t.Fatalf("expected exactly [#101]; got %v", got)
	}
}

// TestOpenIssueScan_IdempotentMarkerComment pins the idempotency
// contract: when the marker comment is already on the spec, the
// second run does not post a duplicate comment. Operators force a
// re-scan by deleting the marker.
func TestOpenIssueScan_IdempotentMarkerComment(t *testing.T) {
	t.Parallel()
	spec := &github.Issue{
		Number: 58,
		Body:   "## Problem Statement\n\nUmbrella.\n",
	}
	client := newDiscoveryClient()
	client.Issues = map[int]*github.Issue{spec.Number: spec}
	client.openIssues = []github.Issue{
		{Number: 232, Body: "## Parent\n\n#58\n"},
	}
	// Pre-existing marker comment — second run sees this and skips.
	client.IssueComments = map[int][]github.IssueComment{
		58: {{Body: "<!-- sandman-discovered-children -->\n\n## Discovered children\n\n- #232\n"}},
	}

	resolver := NewSpecificationResolver(client, io.Discard)
	got := resolver.collectCandidates(context.Background(), 58, spec.Body, nil)
	if len(got) != 1 || got[0] != 232 {
		t.Fatalf("expected [#232] from scan; got %v", got)
	}
	if client.postIssueCommentCalls != 0 {
		t.Errorf("expected 0 PostIssueComment calls when marker exists, got %d", client.postIssueCommentCalls)
	}
}

// TestOpenIssueScan_PostFailureDoesNotAbortResolver verifies that a
// failed PostIssueComment is logged but does not abort the resolver:
// the candidates harvested in memory are still added to the accept
// set and the operator sees the warning.
func TestOpenIssueScan_PostFailureDoesNotAbortResolver(t *testing.T) {
	t.Parallel()
	spec := &github.Issue{
		Number: 58,
		Body:   "## Problem Statement\n\nUmbrella.\n",
	}
	client := newDiscoveryClient()
	client.Issues = map[int]*github.Issue{spec.Number: spec}
	client.openIssues = []github.Issue{
		{Number: 232, Body: "## Parent\n\n#58\n"},
	}
	client.forcePostError = errors.New("simulated post failure")

	var warning bytes.Buffer
	resolver := NewSpecificationResolver(client, &warning)
	got := resolver.collectCandidates(context.Background(), 58, spec.Body, nil)
	if len(got) != 1 || got[0] != 232 {
		t.Fatalf("expected [#232] despite post failure; got %v", got)
	}
	if client.postIssueCommentCalls != 1 {
		t.Errorf("expected exactly 1 PostIssueComment call (the failed one), got %d", client.postIssueCommentCalls)
	}
	if !strings.Contains(warning.String(), "simulated post failure") {
		t.Errorf("expected failure logged to warningWriter; got %q", warning.String())
	}
}

// TestOpenIssueScan_NoOpWhenClientLacksOptionalInterfaces pins that
// the resolver silently skips the scan for a client without
// OpenIssueLister and IssueCommentPoster.
func TestOpenIssueScan_NoOpWhenClientLacksOptionalInterfaces(t *testing.T) {
	t.Parallel()
	spec := &github.Issue{
		Number: 58,
		Body:   "## Problem Statement\n\nUmbrella.\n",
	}
	bare := &githubtest.Client{Issues: map[int]*github.Issue{spec.Number: spec}}

	resolver := NewSpecificationResolver(bare, io.Discard)
	got := resolver.collectCandidates(context.Background(), 58, spec.Body, nil)
	if len(got) != 0 {
		t.Errorf("expected no candidates from bare client; got %v", got)
	}
}
