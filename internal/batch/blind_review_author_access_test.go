package batch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

// A blind publication is review evidence only when its author has write
// access. A newer publication from another author neither approves nor
// overrides the newest qualifying one, and it is listed in the lifecycle
// evidence without its body.
func TestBlindReviewEvidenceCountsOnlyAuthorsWithWriteAccess(t *testing.T) {
	now := time.Now().UTC()
	client := &registrationGitHubClient{fakeGitHubClient: fakeGitHubClient{Permissions: map[string]string{"outsider": "read"}}}
	s := &runSession{deps: runDeps{github: resolveGitHubRoles(client)}, renderCfg: prompt.RenderConfig{ReviewCommandSet: true}}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "head"}
	outsiderApproval := github.PRComment{ID: "outsider-approval", AuthorLogin: "outsider", CreatedAt: now.Add(2 * time.Second),
		Body: reviewpub.BlindBody("## Decision\nAPPROVED", "head")}
	operatorFeedback := github.PRComment{ID: "operator-feedback", AuthorLogin: "operator", CreatedAt: now.Add(time.Second),
		Body: reviewpub.BlindBody("## Findings\nFix worker.go.\n\n## Decision\nCHANGES_REQUESTED", "head")}

	client.comments = []github.PRComment{outsiderApproval}
	got, err := s.blindReviewEvidence(t.Context(), pr, "head")
	if err != nil {
		t.Fatal(err)
	}
	if got.present || got.outcome == retainedReviewApproval {
		t.Fatalf("a read-access blind approval became evidence: %+v", got)
	}
	assertBlindReviewIgnored(t, got, "outsider-approval", "outsider", "read")

	client.comments = []github.PRComment{operatorFeedback, outsiderApproval}
	got, err = s.blindReviewEvidence(t.Context(), pr, "head")
	if err != nil {
		t.Fatal(err)
	}
	if !got.actionable || got.outcome == retainedReviewApproval {
		t.Fatalf("a newer read-access approval overrode the operator's requested changes: %+v", got)
	}
	if record, _ := got.payload[blindReviewKey].(map[string]any); record["comment_id"] != "operator-feedback" {
		t.Fatalf("blind evidence = %v, want the operator's publication", got.payload[blindReviewKey])
	}
	assertBlindReviewIgnored(t, got, "outsider-approval", "outsider", "read")
}

func assertBlindReviewIgnored(t *testing.T, got retainedReviewEvidence, id, author, permission string) {
	t.Helper()
	ignored, _ := got.diagnostics[blindReviewIgnoredKey].([]map[string]any)
	if len(ignored) != 1 || ignored[0]["comment_id"] != id || ignored[0]["author"] != author || ignored[0]["permission"] != permission {
		t.Fatalf("%s = %v, want %s by %s (%s)", blindReviewIgnoredKey, got.diagnostics[blindReviewIgnoredKey], id, author, permission)
	}
	if _, hasBody := ignored[0]["body"]; hasBody {
		t.Fatalf("ignored blind publication carries its body: %v", ignored[0])
	}
}

type blindPermissionFailureGitHub struct{ *continuityGitHub }

func (blindPermissionFailureGitHub) CollaboratorPermission(context.Context, string) (string, error) {
	return "", errors.New("GitHub unavailable")
}

// A blind publication whose author's permission cannot be read never
// approves: the lifecycle waits under GitHub recovery.
func TestBlindReviewAuthorLookupFailureUsesGitHubRecovery(t *testing.T) {
	g := newContinuityGitHub(greenCleanPR())
	g.post(reviewpub.BlindBody("## Decision\nAPPROVED", g.head()))
	client := blindPermissionFailureGitHub{continuityGitHub: g}
	s := &runSession{
		deps:      runDeps{github: resolveGitHubRoles(client)},
		renderCfg: prompt.RenderConfig{ReviewCommandSet: true},
		opts:      runSessionOptions{currentHead: func(string) (string, error) { return g.head(), nil }},
	}
	for _, status := range []string{"success", "failure"} {
		got := newLifecycleObserver(s).observeLifecycleForAttempt(context.Background(), lifecycleObservationRequest{Branch: continuityBranch, RunID: "run", HostPathsReady: true, AttemptStatus: status, AfterAgentAttempt: true})
		if got.Action != lifecycleAwait || got.Kind != lifecycleVerdictGitHubUnavailable || got.Evidence["lookup_error"] != blindReviewLookupError {
			t.Fatalf("%s: failed blind author lookup = %+v, want GitHub recovery with %q", status, got, blindReviewLookupError)
		}
	}
}
