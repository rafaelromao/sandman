package batch

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/rafaelromao/sandman/internal/paths"
)

// A response whose author's permission cannot be read never approves: the
// observation persists nothing and the Run waits under GitHub recovery with
// its own lookup error. Once the permission can be read, the approval counts.
func TestInformalApprovalLifecycle_AuthorLookupFailureWaitsForGitHub(t *testing.T) {
	s, client, pr, workDir, _ := informalApprovalLifecycleFixture(t, approvingMetricsReview)
	pr.StatusCheckRollup = "success"
	client.permissionErr = errors.New("GitHub unavailable")
	path := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number)
	before, err := readFileReviewRegistration(path)
	if err != nil {
		t.Fatal(err)
	}

	failed := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
	if failed.Action != lifecycleAwait || failed.Kind != lifecycleVerdictGitHubUnavailable || failed.Evidence["lookup_error"] != reviewAuthorLookupError {
		t.Fatalf("failed author lookup = %+v, want GitHub recovery with %q", failed, reviewAuthorLookupError)
	}
	after, err := readFileReviewRegistration(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.State.ObservedState != before.State.ObservedState || after.State.Evidence != nil {
		t.Fatalf("failed author lookup persisted an observation: %+v", after.State)
	}

	client.permissionErr = nil
	recovered := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
	if status := recovered.status(); status != "resume" || recovered.Evidence["gate"] != gateReadyToMerge {
		t.Fatalf("recovered lookup = %s/%v, want the writer's approval to resume merge work", status, recovered.Evidence)
	}
}

// A retained classification written before the author check existed carries
// no author_access marker. Its responses were never checked, so it neither
// approves nor requests changes until a live observation replaces it.
func TestRetainedClassificationWithoutAuthorCheckDecidesNothing(t *testing.T) {
	s, _, pr, workDir, _ := informalApprovalLifecycleFixture(t, approvingMetricsReview)
	pr.StatusCheckRollup = "success"
	if got := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run"); got.Evidence["reason"] != "REVIEW_APPROVED" {
		t.Fatalf("fixture approval = %v, want REVIEW_APPROVED", got.Evidence)
	}
	path := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number)
	registration, err := readFileReviewRegistration(path)
	if err != nil {
		t.Fatal(err)
	}
	checked, err := canonicalReviewHandoff(&registration, pr.HeadRefOid)
	if err != nil || checked == nil || checked.Outcome != retainedReviewApproval {
		t.Fatalf("checked classification = %+v (%v), want approval", checked, err)
	}

	var raw map[string]any
	if err := json.Unmarshal(registration.State.Evidence.Classification, &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "author_access")
	if registration.State.Evidence.Classification, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	unchecked, err := canonicalReviewHandoff(&registration, pr.HeadRefOid)
	if err != nil || unchecked == nil {
		t.Fatalf("unchecked classification = %+v (%v), want a decodable handoff", unchecked, err)
	}
	if unchecked.Outcome == retainedReviewApproval || unchecked.hasActionableFeedback() ||
		len(unchecked.Classification.reviewDecisionApprovalEvidenceFor(unchecked.Request, "")) != 0 ||
		len(unchecked.Classification.informalFeedbackEvidenceFor(unchecked.Request, "")) != 0 {
		t.Fatalf("an unchecked classification decided: outcome %s", unchecked.Outcome)
	}
}
