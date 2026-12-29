package batch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/testenv"
)

type registrationGitHubClient struct {
	fakeGitHubClient
	comments []github.PRComment
	reviews  []github.PRReview
	inline   []github.PRReviewComment
}

type registrationGateSnapshotClient struct {
	fakeGitHubClient
	comments  []github.PRComment
	responses []*github.PR
	failAt    int
	calls     int
}

func (c *registrationGateSnapshotClient) FindPRByBranch(context.Context, string) (*github.PR, error) {
	index := c.calls
	c.calls++
	if c.calls == c.failAt {
		return nil, errors.New("refresh unavailable")
	}
	if index >= len(c.responses) {
		index = len(c.responses) - 1
	}
	if index < 0 || c.responses[index] == nil {
		return nil, nil
	}
	copy := *c.responses[index]
	return &copy, nil
}

func (c *registrationGateSnapshotClient) ListPRComments(context.Context, int) ([]github.PRComment, error) {
	return attributedComments(c.comments), nil
}

type registrationStoreStub struct {
	records  map[string]reviewRequestRegistration
	readErr  error
	writeErr error
	reads    int
	writes   int
}

func (s *registrationStoreStub) Write(path string, registration reviewRequestRegistration) error {
	s.writes++
	if s.writeErr != nil {
		return s.writeErr
	}
	if s.records == nil {
		s.records = make(map[string]reviewRequestRegistration)
	}
	s.records[path] = registration
	return nil
}

func (s *registrationStoreStub) Read(path string) (reviewRequestRegistration, error) {
	s.reads++
	if s.readErr != nil {
		return reviewRequestRegistration{}, s.readErr
	}
	registration, ok := s.records[path]
	if !ok {
		return reviewRequestRegistration{}, os.ErrNotExist
	}
	return registration, nil
}

func (c *registrationGitHubClient) ListPRComments(context.Context, int) ([]github.PRComment, error) {
	return attributedComments(c.comments), nil
}

func (c *registrationGitHubClient) ListPRReviews(context.Context, int) ([]github.PRReview, error) {
	return attributedReviews(c.reviews), nil
}

func (c *registrationGitHubClient) ListPRReviewComments(context.Context, int) ([]github.PRReviewComment, error) {
	return attributedReviewComments(c.inline), nil
}

func migratePendingReviewGeneration(t *testing.T, workDir string, prNumber int) reviewRequestRegistration {
	t.Helper()
	layout := paths.NewLayout(nil, workDir)
	registration, err := readFileReviewRegistration(layout.PRReviewRegistrationPath(prNumber))
	if err != nil {
		t.Fatalf("read canonical pending registration: %v", err)
	}
	requestData, err := json.MarshalIndent(registration.Request, "", "  ")
	if err != nil {
		t.Fatalf("encode legacy review request: %v", err)
	}
	state := registration.State
	state.State = "pending"
	state.Lifecycle = "started"
	state.Reason = "pending"
	state.ObservedState = ""
	state.ObservedReason = ""
	state.ObservedAt = ""
	state.Evidence = nil
	state.ElapsedSeconds = intPointer(0)
	stateData, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatalf("encode legacy pending state: %v", err)
	}
	if err := os.WriteFile(layout.PRReviewRequestPath(prNumber), requestData, 0o600); err != nil {
		t.Fatalf("write legacy review request: %v", err)
	}
	if err := os.WriteFile(layout.PRReviewRequestStatePath(prNumber), stateData, 0o600); err != nil {
		t.Fatalf("write legacy pending state: %v", err)
	}
	if err := os.WriteFile(layout.PRHeadShaPath(prNumber), []byte(registration.Request.HeadSHA+"\n"), 0o600); err != nil {
		t.Fatalf("write legacy review head: %v", err)
	}
	if err := os.Remove(layout.PRReviewRegistrationPath(prNumber)); err != nil {
		t.Fatalf("remove canonical registration for migration: %v", err)
	}
	return registration
}

func TestReviewRegistration_RunSessionReceivesConfiguredSeams(t *testing.T) {
	store := &registrationStoreStub{}
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	o := newTestOrchestrator(nil, nil, nil, nil, WithRunSessionOpts(runSessionOptions{
		reviewRegistrationStore: store,
		reviewRegistrationNow:   func() time.Time { return now },
	}))
	session := newRunSession(o.newRunExecutor(context.Background(), BatchConfig{}, nil, nil), RowSpec{})
	if session.reviewRegistrationStore != store {
		t.Fatal("run session did not receive the configured registration store")
	}
	if !session.reviewNow().Equal(now) {
		t.Fatalf("run session clock = %s, want %s", session.reviewNow(), now)
	}
}

func TestReviewTriggerIdentity_NormalizesCommentIDAndURL(t *testing.T) {
	tests := []struct {
		name string
		id   string
		want string
	}{
		{name: "numeric id", id: "1001", want: "comment:1001"},
		{name: "comment url", id: "https://github.com/owner/repo/pull/42#issuecomment-1001", want: "comment:1001"},
		{name: "opaque id", id: " trigger-1001 ", want: "raw:trigger-1001"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := reviewTriggerIdentity(tt.id); got != tt.want {
				t.Fatalf("reviewTriggerIdentity(%q) = %q, want %q", tt.id, got, tt.want)
			}
		})
	}
}

func TestReviewRegistration_RegistersOnePendingCurrentHeadRecord(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	registeredAt := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	triggeredAt := registeredAt.Add(-time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-1001",
			Body:      "/sandman review",
			CreatedAt: triggeredAt,
		}},
	}
	session := &runSession{
		deps: runDeps{
			github: resolveGitHubRoles(client),
			layout: paths.NewLayout(nil, workDir),
		},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return registeredAt },
		reviewAttemptStartedAt: triggeredAt.Add(-time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}

	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("register review request: %v", err)
	}

	data, err := os.ReadFile(session.deps.layout.PRReviewRegistrationPath(pr.Number))
	if err != nil {
		t.Fatalf("read registration: %v", err)
	}
	var record reviewRequestRegistration
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	if record.Protocol != reviewRegistrationProtocol {
		t.Fatalf("registration protocol = %q, want %q", record.Protocol, reviewRegistrationProtocol)
	}
	if record.Request.PullRequest != pr.Number || record.Request.HeadSHA != "current-sha" || record.Request.TriggerID != "trigger-1001" || record.Request.TriggerIdentity != "raw:trigger-1001" {
		t.Fatalf("registration identity = %#v", record.Request)
	}
	if record.Request.DeadlineUnixSeconds != int(registeredAt.Unix())+600 {
		t.Fatalf("registration deadline = %d, want %d", record.Request.DeadlineUnixSeconds, registeredAt.Unix()+600)
	}
	if record.State.State != "pending" || record.State.ObservedHeadSHA != "current-sha" {
		t.Fatalf("registration initial state = %#v, want pending current-head", record.State)
	}
	if got := record.Request.PollPlan; len(got) != 1 || got[0] != 30 {
		t.Fatalf("registration poll plan = %#v, want the 30-second default", got)
	}
	read, err := readReviewRegistration(
		session.deps.layout.PRReviewRegistrationPath(pr.Number),
		"owner/repo",
		pr,
		"current-sha",
	)
	if err != nil {
		t.Fatalf("read valid registration: %v", err)
	}
	if read.State.State != "pending" || read.Request.TriggerID != "trigger-1001" {
		t.Fatalf("read registration = %#v", read)
	}
	firstDeadline := read.Request.DeadlineUnixSeconds
	session.reviewRegistrationNow = func() time.Time { return registeredAt.Add(100 * time.Second) }
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("re-register same trigger: %v", err)
	}
	read, err = readReviewRegistration(
		session.deps.layout.PRReviewRegistrationPath(pr.Number),
		"owner/repo",
		pr,
		"current-sha",
	)
	if err != nil {
		t.Fatalf("read re-registered request: %v", err)
	}
	if read.Request.TriggerID != "trigger-1001" || read.Request.DeadlineUnixSeconds != firstDeadline {
		t.Fatalf("same-trigger registration = %#v, want unchanged identity and deadline", read)
	}
	client.comments = append(client.comments, github.PRComment{
		ID:        "trigger-1002",
		Body:      "/sandman review focus",
		CreatedAt: triggeredAt.Add(2 * time.Minute),
	})
	session.reviewRegistrationNow = func() time.Time { return registeredAt.Add(200 * time.Second) }
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("register newer trigger: %v", err)
	}
	read, err = readReviewRegistration(
		session.deps.layout.PRReviewRegistrationPath(pr.Number),
		"owner/repo",
		pr,
		"current-sha",
	)
	if err != nil {
		t.Fatalf("read newer registration: %v", err)
	}
	if read.Request.TriggerID != "trigger-1002" || read.Request.DeadlineUnixSeconds != int(registeredAt.Unix())+200+600 {
		t.Fatalf("newer-trigger registration = %#v", read)
	}
}

func TestReviewRegistration_ImportsValidatedLegacyObservationOnce(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-canonical-import",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	registrationPath := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number)
	before, err := readFileReviewRegistration(registrationPath)
	if err != nil {
		t.Fatalf("read pending registration: %v", err)
	}
	writeRespondedApprovalForCanonicalRequest(t, workDir, pr.Number)
	if artifacts, artifactErr := readReviewTimeoutArtifacts(workDir, "owner/repo", pr, pr.HeadRefOid); artifactErr != nil {
		t.Fatalf("validate legacy observation: %v", artifactErr)
	} else if _, handoffErr := reviewTimeoutHandoffFromArtifacts(artifacts, pr.HeadRefOid); handoffErr != nil {
		t.Fatalf("decode legacy observation: %v", handoffErr)
	}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("import responded observation: %v", err)
	}
	client.reviews = []github.PRReview{{ID: "2001", State: "APPROVED", CommitID: "current-sha", CreatedAt: now.Add(time.Minute)}}
	after, err := readFileReviewRegistration(registrationPath)
	if err != nil {
		t.Fatalf("read imported registration: %v", err)
	}
	if after.Request.DeadlineUnixSeconds != before.Request.DeadlineUnixSeconds {
		t.Fatalf("import reset deadline from %d to %d", before.Request.DeadlineUnixSeconds, after.Request.DeadlineUnixSeconds)
	}
	if after.State.ObservedState != "responded" || after.State.Evidence == nil {
		t.Fatalf("canonical observation = %#v, want responded evidence", after.State)
	}
	originalEvidence := string(after.State.Evidence.Classification)
	statePath := paths.NewLayout(nil, workDir).PRReviewRequestStatePath(pr.Number)
	legacy, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read legacy state: %v", err)
	}
	legacy = []byte(strings.Replace(string(legacy), `"decision":"approved"`, `"decision":"responded"`, 1))
	if err := os.WriteFile(statePath, legacy, 0o600); err != nil {
		t.Fatalf("mutate legacy state: %v", err)
	}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("re-read canonical request: %v", err)
	}
	unchanged, err := readFileReviewRegistration(registrationPath)
	if err != nil {
		t.Fatalf("read canonical registration after legacy mutation: %v", err)
	}
	if got := string(unchanged.State.Evidence.Classification); got != originalEvidence {
		t.Fatalf("legacy mutation changed canonical evidence to %q", got)
	}
	for _, path := range []string{
		paths.NewLayout(nil, workDir).PRReviewRequestPath(pr.Number),
		paths.NewLayout(nil, workDir).PRReviewRequestStatePath(pr.Number),
		paths.NewLayout(nil, workDir).PRHeadShaPath(pr.Number),
	} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove legacy artifact %q: %v", path, err)
		}
	}
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome != retainedReviewApproval || evidence.payload == nil {
		t.Fatalf("canonical lifecycle evidence = %#v, want current-head approval", evidence)
	}
	if session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid).requestActive {
		t.Fatal("responded canonical observation remained an active request")
	}
}

func TestReviewRegistration_ImportsEquivalentNumericAndURLTriggerIdentity(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	writeRespondedApprovalForCanonicalRequest(t, workDir, pr.Number)
	statePath := paths.NewLayout(nil, workDir).PRReviewRequestStatePath(pr.Number)
	stateData, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read legacy response: %v", err)
	}
	var state reviewWaitState
	if err := json.Unmarshal(stateData, &state); err != nil {
		t.Fatalf("decode legacy response: %v", err)
	}
	var classification map[string]any
	if err := json.Unmarshal(state.Evidence.Classification, &classification); err != nil {
		t.Fatalf("decode classification: %v", err)
	}
	request := classification["request"].(map[string]any)
	boundary := classification["boundary_evidence"].(map[string]any)["request"].(map[string]any)
	request["trigger_id"] = "https://github.com/owner/repo/pull/17#issuecomment-1001"
	boundary["trigger_id"] = request["trigger_id"]
	state.Evidence.Classification, err = json.Marshal(classification)
	if err != nil {
		t.Fatalf("encode equivalent-identity classification: %v", err)
	}
	if err := atomicfs.WriteAtomicJSON(statePath, state, 0o600); err != nil {
		t.Fatalf("write equivalent-identity response: %v", err)
	}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("import equivalent-identity response: %v", err)
	}
	client.reviews = []github.PRReview{{ID: "2001", State: "APPROVED", CommitID: "current-sha", CreatedAt: now.Add(time.Minute)}}
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome != retainedReviewApproval || evidence.payload == nil {
		t.Fatalf("equivalent-identity lifecycle evidence = %#v, want approval", evidence)
	}
}

func TestReviewRegistration_PersistsDirectCurrentHeadObservation(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
		reviews:          []github.PRReview{{ID: "2001", State: "APPROVED", CommitID: "current-sha", CreatedAt: now.Add(time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return now.Add(2 * time.Minute) },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("persist direct response: %v", err)
	}
	registration, err := readReviewRegistration(paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number), "owner/repo", pr, pr.HeadRefOid)
	if err != nil {
		t.Fatalf("read canonical registration: %v", err)
	}
	if registration.LegacyImported || registration.State.ObservedState != "responded" || registration.State.Evidence == nil {
		t.Fatalf("direct canonical observation = %#v, want non-legacy responded evidence", registration)
	}
	if evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid); evidence.outcome != retainedReviewApproval {
		t.Fatalf("direct canonical lifecycle evidence = %#v, want approval", evidence)
	}
}

func TestReviewRegistration_ReplacesEditedDecisionObservation(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	currentNow := now.Add(2 * time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{
			{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)},
			{ID: "1002", Body: "## Decision\n\n**APPROVED**", CreatedAt: now.Add(time.Minute)},
		},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return currentNow },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("persist initial approval: %v", err)
	}
	if evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid); evidence.outcome != retainedReviewApproval {
		t.Fatalf("initial lifecycle evidence = %#v, want approval", evidence)
	}

	client.comments[1].Body = "## Decision\n\n**CHANGES_REQUESTED**"
	currentNow = now.Add(4 * time.Minute)
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome == retainedReviewApproval || evidence.payload != nil {
		t.Fatalf("edited decision retained revoked approval: %#v", evidence)
	}
}

func TestReviewRegistration_ReplacesDismissedApprovalObservation(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	currentNow := now.Add(2 * time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
		reviews:          []github.PRReview{{ID: "2001", State: "APPROVED", CommitID: "current-sha", CreatedAt: now.Add(time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return currentNow },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("persist initial approval: %v", err)
	}
	if evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid); evidence.outcome != retainedReviewApproval {
		t.Fatalf("initial lifecycle evidence = %#v, want approval", evidence)
	}

	client.reviews[0].State = "DISMISSED"
	currentNow = now.Add(4 * time.Minute)
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome == retainedReviewApproval || evidence.payload != nil {
		t.Fatalf("dismissed approval remained authoritative: %#v", evidence)
	}
}

func TestReviewRegistration_EmptySnapshotClearsDeletedApproval(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	currentNow := now.Add(2 * time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
		reviews:          []github.PRReview{{ID: "2001", State: "APPROVED", CommitID: "current-sha", CreatedAt: now.Add(time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return currentNow },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("persist initial approval: %v", err)
	}
	registrationPath := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number)
	before, err := readReviewRegistration(registrationPath, "owner/repo", pr, pr.HeadRefOid)
	if err != nil {
		t.Fatalf("read initial registration: %v", err)
	}

	client.reviews = nil
	currentNow = now.Add(4 * time.Minute)
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome == retainedReviewApproval || evidence.payload != nil {
		t.Fatalf("deleted approval remained authoritative: %#v", evidence)
	}
	after, err := readReviewRegistration(registrationPath, "owner/repo", pr, pr.HeadRefOid)
	if err != nil {
		t.Fatalf("read cleared registration: %v", err)
	}
	if after.Request.DeadlineUnixSeconds != before.Request.DeadlineUnixSeconds {
		t.Fatalf("empty observation reset deadline from %d to %d", before.Request.DeadlineUnixSeconds, after.Request.DeadlineUnixSeconds)
	}
	if after.State.ObservedState != "responded" || after.State.Evidence == nil {
		t.Fatalf("empty observation = %#v, want persisted pending evidence", after.State)
	}
	classification, err := decodeReviewClassification(after.State.Evidence, after.Request, pr.HeadRefOid)
	if err != nil {
		t.Fatalf("decode empty observation: %v", err)
	}
	if classification.Decision != "pending" || classification.FormalDecision != "none" {
		t.Fatalf("empty observation classification = %#v, want pending/no formal decision", classification)
	}
}

func TestReviewRegistration_AdvancesPastAcknowledgementToApproval(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	currentNow := now.Add(2 * time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		opts:                   runSessionOptions{now: func() time.Time { return currentNow }},
		reviewRegistrationNow:  func() time.Time { return currentNow },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	client.comments = append(client.comments, github.PRComment{ID: "1002", Body: "Review is in progress", CreatedAt: now.Add(time.Minute)})
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("persist acknowledgement: %v", err)
	}
	if !session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid).requestActive {
		t.Fatal("acknowledgement ended the active review request")
	}

	client.reviews = []github.PRReview{{ID: "2001", State: "APPROVED", CommitID: "current-sha", CreatedAt: now.Add(3 * time.Minute)}}
	currentNow = now.Add(4 * time.Minute)
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome != retainedReviewApproval || evidence.payload == nil {
		t.Fatalf("later approval evidence = %#v, want current-head approval", evidence)
	}
}

func TestReviewRegistration_AdvancesPastAcknowledgementToFeedback(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	currentNow := now.Add(2 * time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		opts:                   runSessionOptions{now: func() time.Time { return currentNow }},
		reviewRegistrationNow:  func() time.Time { return currentNow },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	client.comments = append(client.comments, github.PRComment{ID: "1002", Body: "Review is in progress", CreatedAt: now.Add(time.Minute)})
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("persist acknowledgement: %v", err)
	}
	if !session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid).requestActive {
		t.Fatal("acknowledgement ended the active review request")
	}

	client.comments = append(client.comments, github.PRComment{ID: "1003", Body: "Please update internal/batch/review_registration.go before merging", CreatedAt: now.Add(3 * time.Minute)})
	currentNow = now.Add(4 * time.Minute)
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if len(evidence.informalFeedback) == 0 || evidence.payload == nil {
		t.Fatalf("later feedback evidence = %#v, want retained feedback", evidence)
	}
	if session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid).requestActive {
		t.Fatal("actionable feedback remained an active review request")
	}
}

func TestReviewRegistration_MigratedPendingGenerationAdvancesToApproval(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	currentNow := now
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return currentNow },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	before := migratePendingReviewGeneration(t, workDir, pr.Number)

	currentNow = now.Add(time.Minute)
	if evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid); evidence.payload != nil {
		t.Fatalf("pending migration produced lifecycle payload: %#v", evidence)
	}
	client.reviews = []github.PRReview{{ID: "2001", State: "APPROVED", CommitID: "current-sha", CreatedAt: now.Add(2 * time.Minute)}}
	currentNow = now.Add(3 * time.Minute)
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome != retainedReviewApproval || evidence.payload == nil {
		t.Fatalf("migrated pending approval evidence = %#v, want current-head approval", evidence)
	}
	registration, err := readReviewRegistration(paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number), "owner/repo", pr, pr.HeadRefOid)
	if err != nil {
		t.Fatalf("read advanced migrated registration: %v", err)
	}
	if registration.LegacyImported || registration.Request.DeadlineUnixSeconds != before.Request.DeadlineUnixSeconds {
		t.Fatalf("migrated generation = %#v, want runtime evidence and original deadline", registration)
	}
}

func TestReviewRegistration_MigratedPendingGenerationIgnoresLaterLegacyApproval(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	currentNow := now
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return currentNow },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	migratePendingReviewGeneration(t, workDir, pr.Number)

	currentNow = now.Add(time.Minute)
	if evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid); evidence.payload != nil {
		t.Fatalf("pending migration produced lifecycle payload: %#v", evidence)
	}

	writeRespondedApprovalForCanonicalRequest(t, workDir, pr.Number)
	currentNow = now.Add(3 * time.Minute)
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome == retainedReviewApproval || evidence.payload != nil {
		t.Fatalf("later legacy approval authorized lifecycle resume: %#v", evidence)
	}
}

func TestReviewRegistration_MigratedPendingGenerationAdvancesToFeedback(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	currentNow := now
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: now.Add(-time.Minute)}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return currentNow },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	migratePendingReviewGeneration(t, workDir, pr.Number)
	currentNow = now.Add(time.Minute)
	_ = session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)

	client.comments = append(client.comments, github.PRComment{
		ID:        "1002",
		Body:      "Please update internal/batch/review_registration.go before merging",
		CreatedAt: now.Add(2 * time.Minute),
	})
	currentNow = now.Add(3 * time.Minute)
	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if len(evidence.informalFeedback) == 0 || evidence.payload == nil {
		t.Fatalf("migrated pending feedback evidence = %#v, want retained feedback", evidence)
	}
}

func TestReviewRegistration_ImportsOnTimeEvidenceWhenObservedAtOrAfterDeadline(t *testing.T) {
	for _, observation := range []struct {
		name string
		now  time.Duration
	}{
		{name: "at deadline", now: 10 * time.Minute},
		{name: "after deadline", now: 11 * time.Minute},
	} {
		t.Run(observation.name, func(t *testing.T) {
			workDir := testenv.MkdirShort(t, "sm-review-registration-")
			registeredAt := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
			currentNow := registeredAt
			client := &registrationGitHubClient{
				fakeGitHubClient: fakeGitHubClient{},
				comments:         []github.PRComment{{ID: "1001", Body: "/sandman review", CreatedAt: registeredAt.Add(-time.Minute)}},
				reviews:          []github.PRReview{{ID: "2001", State: "APPROVED", CommitID: "current-sha", CreatedAt: registeredAt.Add(10 * time.Minute)}},
			}
			session := &runSession{
				deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
				renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
				reviewRegistrationNow:  func() time.Time { return currentNow },
				reviewAttemptStartedAt: registeredAt.Add(-2 * time.Minute),
			}
			pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
			if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
				t.Fatalf("register pending request: %v", err)
			}
			currentNow = registeredAt.Add(observation.now)
			evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
			if evidence.outcome != retainedReviewApproval || evidence.payload == nil {
				t.Fatalf("late observation evidence = %#v, want on-time approval", evidence)
			}
		})
	}
}

func TestRetainedLifecycleEvidence_ImportsLegacyWhenCanonicalIsAbsent(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-canonical-lifecycle-import",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	writeRespondedApprovalForCanonicalRequest(t, workDir, pr.Number)
	canonicalPath := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number)
	if err := os.Remove(canonicalPath); err != nil {
		t.Fatalf("remove canonical registration: %v", err)
	}

	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if evidence.outcome != retainedReviewApproval || evidence.payload == nil {
		t.Fatalf("lifecycle evidence = %#v, want imported current-head approval", evidence)
	}
	if _, err := readFileReviewRegistration(canonicalPath); err != nil {
		t.Fatalf("legacy evidence was not imported canonically: %v", err)
	}
	if session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid).requestActive {
		t.Fatal("responded imported observation remained an active request")
	}
}

func TestRetainedLifecycleEvidence_RejectsInvalidLegacyWithoutCanonicalAuthority(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-invalid-legacy",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 17, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register pending request: %v", err)
	}
	writeRespondedApprovalForCanonicalRequest(t, workDir, pr.Number)
	canonicalPath := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number)
	if err := os.Remove(canonicalPath); err != nil {
		t.Fatalf("remove canonical registration: %v", err)
	}
	statePath := paths.NewLayout(nil, workDir).PRReviewRequestStatePath(pr.Number)
	state, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read legacy state: %v", err)
	}
	state = []byte(strings.Replace(string(state), `"observed_head_sha": "current-sha"`, `"observed_head_sha": "stale-sha"`, 1))
	if err := os.WriteFile(statePath, state, 0o600); err != nil {
		t.Fatalf("write stale legacy state: %v", err)
	}

	evidence := session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid)
	if !evidence.present || !evidence.stateError || evidence.outcome == retainedReviewApproval {
		t.Fatalf("invalid legacy evidence = %#v, want diagnostic-only state error", evidence)
	}
	if _, err := os.Stat(canonicalPath); !os.IsNotExist(err) {
		t.Fatalf("invalid legacy evidence created canonical record, stat error = %v", err)
	}
	if session.retainedLifecycleEvidence(context.Background(), workDir, pr, pr.HeadRefOid).requestActive {
		t.Fatal("invalid legacy evidence authorized an active request")
	}
}

func TestReviewRegistration_RepeatedHeadMismatchWarningIsSuppressed(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	var warningLog strings.Builder
	client := &registrationGitHubClient{fakeGitHubClient: fakeGitHubClient{}}
	session := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(client),
			layout:   paths.NewLayout(nil, workDir),
			errorLog: &warningLog,
		},
		reviewAttemptStartedAt: time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC),
	}
	pr := &github.PR{Number: 592, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "new-head"}

	for range 2 {
		if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "old-head", "run-260928115623-9590-561"); err == nil {
			t.Fatal("stale local head unexpectedly registered")
		}
	}

	if got := strings.Count(warningLog.String(), "implementation review registration for PR #592"); got != 1 {
		t.Fatalf("registration warnings = %d, want one repeated warning suppressed; log=%q", got, warningLog.String())
	}
}

func TestReviewRegistration_WarningIncludesTimestampAndRunID(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	var warningLog strings.Builder
	baseTime := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	clockCalls := 0
	session := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(&registrationGitHubClient{fakeGitHubClient: fakeGitHubClient{}}),
			layout:   paths.NewLayout(nil, workDir),
			errorLog: &warningLog,
		},
		reviewRegistrationNow: func() time.Time {
			at := baseTime.Add(time.Duration(clockCalls) * time.Second)
			clockCalls++
			return at
		},
	}
	pr := &github.PR{Number: 592, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "new-head"}

	for range 2 {
		if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "old-head", "run-260928115623-9590-561"); err == nil {
			t.Fatal("stale local head unexpectedly registered")
		}
	}

	lines := strings.Split(strings.TrimSpace(warningLog.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("registration warning lines = %d, want one; log=%q", len(lines), warningLog.String())
	}
	timestamp, remainder, ok := strings.Cut(lines[0], " ")
	if !ok {
		t.Fatalf("warning line has no timestamp separator: %q", lines[0])
	}
	if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil {
		t.Fatalf("warning timestamp %q is not RFC3339: %v", timestamp, err)
	}
	if !strings.HasPrefix(remainder, "run=run-260928115623-9590-561 warning: implementation review registration for PR #592:") {
		t.Fatalf("warning line lacks run ID and message: %q", remainder)
	}
}

func TestReviewRegistration_RepeatsWarningAfterDifferentRunLogEntry(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	var warningLog strings.Builder
	session := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(&registrationGitHubClient{fakeGitHubClient: fakeGitHubClient{}}),
			layout:   paths.NewLayout(nil, workDir),
			errorLog: &warningLog,
		},
	}
	pr := &github.PR{Number: 592, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "new-head"}

	for attempt := 0; attempt < 2; attempt++ {
		if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "old-head", "run-260928115623-9590-561"); err == nil {
			t.Fatal("stale local head unexpectedly registered")
		}
		if attempt == 0 {
			if _, err := fmt.Fprintln(session.deps.errorLog, "warning: an unrelated run log entry"); err != nil {
				t.Fatalf("write intervening log entry: %v", err)
			}
		}
	}

	if got := strings.Count(warningLog.String(), "implementation review registration for PR #592"); got != 2 {
		t.Fatalf("registration warnings = %d, want warning repeated after an intervening log entry; log=%q", got, warningLog.String())
	}
	if got := strings.Count(warningLog.String(), "an unrelated run log entry"); got != 1 {
		t.Fatalf("intervening log entries = %d, want one; log=%q", got, warningLog.String())
	}
}

func TestReviewRegistration_RepeatsWarningAfterMultiWriteLogEntry(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	var warningLog strings.Builder
	session := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(&registrationGitHubClient{fakeGitHubClient: fakeGitHubClient{}}),
			layout:   paths.NewLayout(nil, workDir),
			errorLog: &warningLog,
		},
	}
	pr := &github.PR{Number: 592, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "new-head"}

	if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "old-head", "run-260928115623-9590-561"); err == nil {
		t.Fatal("stale local head unexpectedly registered")
	}
	if _, err := fmt.Fprint(session.deps.errorLog, "unrelated partial entry"); err != nil {
		t.Fatalf("write partial log entry: %v", err)
	}
	if _, err := fmt.Fprintln(session.deps.errorLog, "warning: implementation review registration for PR #592: review registration head changed: current pull-request head changed during registration"); err != nil {
		t.Fatalf("finish intervening log entry: %v", err)
	}
	if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "old-head", "run-260928115623-9590-561"); err == nil {
		t.Fatal("stale local head unexpectedly registered on second observation")
	}

	if got := strings.Count(warningLog.String(), "run=run-260928115623-9590-561 warning: implementation review registration for PR #592"); got != 2 {
		t.Fatalf("registration warning lines = %d, want repeated warning after a multi-write intervening entry; log=%q", got, warningLog.String())
	}
}

func TestReviewRegistration_IgnoresSameTriggerFromStaleCanonicalHead(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	livePR := &github.PR{
		Number:      39,
		State:       "open",
		HeadRefName: gateTestBranch,
		HeadRefOid:  "old-sha",
	}
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{gateTestBranch: livePR}},
		comments: []github.PRComment{{
			ID:        "trigger-stale-canonical",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	var warningLog strings.Builder
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir), errorLog: &warningLog},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	oldPR := *livePR
	if err := session.registerReviewRequest(context.Background(), workDir, &oldPR, "old-sha"); err != nil {
		t.Fatalf("register old generation: %v", err)
	}
	registrationPath := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(oldPR.Number)

	livePR.HeadRefOid = "current-sha"
	currentPR := *livePR
	// The newest request still belongs to the earlier head. That is stale
	// evidence, not a failure: it is a quiet duplicate that is never rebound.
	if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, &currentPR, "current-sha", "run-registration-test"); err != nil {
		t.Fatalf("stale canonical duplicate = %v, want a quiet duplicate", err)
	}
	if session.reviewRegistrationObserved {
		t.Fatal("stale canonical duplicate reported an observation that would refresh the live gate")
	}
	if warningLog.Len() != 0 {
		t.Fatalf("stale canonical duplicate wrote warnings: %q", warningLog.String())
	}
	stale, err := readFileReviewRegistration(registrationPath)
	if err != nil {
		t.Fatalf("read stale registration: %v", err)
	}
	if stale.Request.TriggerID != "trigger-stale-canonical" || stale.Request.HeadSHA != "old-sha" {
		t.Fatalf("stale registration = %#v, want it left bound to the earlier head", stale.Request)
	}

	client.comments = append(client.comments, github.PRComment{
		ID:        "trigger-new-current-head",
		Body:      "/sandman review follow-up",
		CreatedAt: now.Add(-30 * time.Second),
	})
	if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, &currentPR, "current-sha", "run-registration-test"); err != nil {
		t.Fatalf("register newer current-head generation: %v", err)
	}
	registration, err := readReviewRegistration(registrationPath, "owner/repo", &currentPR, "current-sha")
	if err != nil {
		t.Fatalf("read newer current-head generation: %v", err)
	}
	if registration.Request.TriggerID != "trigger-new-current-head" || registration.Request.HeadSHA != "current-sha" {
		t.Fatalf("replacement generation = %#v, want newer trigger on current head", registration.Request)
	}
}

// seedStaleReviewRegistration persists a canonical registration for trigger,
// bound to staleHead, so later observations see a newest request that belongs
// to an earlier pull-request head.
func seedStaleReviewRegistration(t *testing.T, workDir string, now time.Time, prNumber int, staleHead string, trigger github.PRComment) {
	t.Helper()
	seedClient := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{gateTestBranch: {
			Number:      prNumber,
			State:       "open",
			HeadRefName: gateTestBranch,
			HeadRefOid:  staleHead,
		}}},
		comments: []github.PRComment{trigger},
	}
	seedSession := &runSession{
		deps: runDeps{github: resolveGitHubRoles(seedClient), errorLog: io.Discard},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	if err := seedSession.registerReviewRequest(context.Background(), workDir, &github.PR{
		Number:      prNumber,
		State:       "open",
		HeadRefName: gateTestBranch,
		HeadRefOid:  staleHead,
	}, staleHead); err != nil {
		t.Fatalf("seed stale generation: %v", err)
	}
}

func TestReviewRegistration_StaleRequestObservationsStayQuiet(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	trigger := github.PRComment{
		ID:        "trigger-stale-quiet",
		Body:      "/sandman review",
		CreatedAt: now.Add(-time.Minute),
	}
	seedStaleReviewRegistration(t, workDir, now, 41, "stale-sha", trigger)

	var warningLog strings.Builder
	client := &registrationGateSnapshotClient{
		comments: []github.PRComment{trigger},
		responses: []*github.PR{{
			Number:            41,
			State:             "open",
			HeadRefName:       gateTestBranch,
			HeadRefOid:        "current-sha",
			StatusCheckRollup: "pending",
			MergeStateStatus:  "BLOCKED",
		}},
	}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), errorLog: &warningLog},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		opts: runSessionOptions{
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}

	for observation := 1; observation <= 2; observation++ {
		verdict := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
		if !verdict.handled() || verdict.status() != "await" || verdict.Evidence["gate"] != "pending" {
			t.Fatalf("observation %d = (%q, %#v, %t), want the CI-authorized await/pending", observation, verdict.status(), verdict.Evidence, verdict.handled())
		}
		diagnostic, ok := verdict.Evidence["review_diagnostic"].(map[string]any)
		if !ok || diagnostic["status"] != "invalid" || diagnostic["reason"] != string(gateReviewTimeoutError) ||
			diagnostic["error"] != "review registration head does not match the current pull request" {
			t.Fatalf("observation %d review_diagnostic = %#v, want the unchanged stale-head diagnostic", observation, verdict.Evidence["review_diagnostic"])
		}
	}

	if log := warningLog.String(); strings.Contains(log, "warning:") {
		t.Fatalf("stale request wrote warning lines on repeated observations: %q", log)
	}
	if client.calls != 2 {
		t.Fatalf("PR lookups = %d, want only the ordinary lookup per observation (2), no stale-request refresh", client.calls)
	}
}

func TestReviewRegistration_StaleRequestNeverAuthorizesWait(t *testing.T) {
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	trigger := github.PRComment{
		ID:        "trigger-stale-gate",
		Body:      "/sandman review",
		CreatedAt: now.Add(-time.Minute),
	}
	// Current-head checks and approval are settled, so only a delegated review
	// request authorized for this head could justify another wait.
	observe := func(t *testing.T, withStaleRequest bool) lifecycleVerdict {
		t.Helper()
		workDir := testenv.MkdirShort(t, "sm-review-registration-")
		var comments []github.PRComment
		if withStaleRequest {
			seedStaleReviewRegistration(t, workDir, now, 40, "stale-sha", trigger)
			comments = []github.PRComment{trigger}
		}
		client := &registrationGateSnapshotClient{
			comments: comments,
			responses: []*github.PR{{
				Number:            40,
				State:             "open",
				HeadRefName:       gateTestBranch,
				HeadRefOid:        "current-sha",
				StatusCheckRollup: "success",
				ReviewDecision:    "APPROVED",
				MergeStateStatus:  "CLEAN",
			}},
		}
		session := &runSession{
			deps: runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard},
			renderCfg: prompt.RenderConfig{
				ReviewCommand: "/sandman review",
				ReviewTimeout: 600,
			},
			opts: runSessionOptions{
				currentHead: func(string) (string, error) { return "current-sha", nil },
			},
			reviewRegistrationNow:  func() time.Time { return now },
			reviewAttemptStartedAt: now.Add(-2 * time.Minute),
		}
		verdict := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
		if client.calls != 1 {
			t.Fatalf("PR lookups = %d, want only the ordinary lookup (stale evidence=%t)", client.calls, withStaleRequest)
		}
		return verdict
	}

	stale := observe(t, true)
	control := observe(t, false)

	if stale.status() == "await" {
		t.Fatalf("stale request authorized a wait: %#v", stale.Evidence)
	}
	if stale.Action != control.Action || stale.Evidence["gate"] != control.Evidence["gate"] || stale.Evidence["reason"] != control.Evidence["reason"] {
		t.Fatalf("stale request changed the lifecycle decision: stale=(%q, %#v) control=(%q, %#v)",
			stale.status(), stale.Evidence, control.status(), control.Evidence)
	}
}

func TestReviewRegistration_HeadChangeStillWarnsWhenStaleRequestIsRetained(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	trigger := github.PRComment{
		ID:        "trigger-stale-head-race",
		Body:      "/sandman review",
		CreatedAt: now.Add(-time.Minute),
	}
	seedStaleReviewRegistration(t, workDir, now, 44, "stale-sha", trigger)

	var warningLog strings.Builder
	session := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(&registrationGitHubClient{fakeGitHubClient: fakeGitHubClient{}, comments: []github.PRComment{trigger}}),
			errorLog: &warningLog,
		},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	// The head under observation is no longer the live head: a genuine head
	// change outranks the retained stale request and is never mistaken for it.
	livePR := &github.PR{Number: 44, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "newer-sha"}

	err := session.ensureReviewRegistrationForPR(context.Background(), workDir, livePR, "current-sha", "run-registration-test")

	if !errors.Is(err, errReviewRegistrationHeadChanged) {
		t.Fatalf("registration error = %v, want a head change", err)
	}
	if !strings.Contains(warningLog.String(), "implementation review registration for PR #44: review registration head changed: current pull-request head changed during registration") {
		t.Fatalf("head change over a retained stale request did not warn: %q", warningLog.String())
	}
}

func TestReviewRegistration_HeadChangeDuringRegistrationWarnsAndRefreshesLiveGate(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	trigger := github.PRComment{
		ID:        "trigger-head-race",
		Body:      "/sandman review",
		CreatedAt: now.Add(-time.Minute),
	}
	var warningLog strings.Builder
	client := &registrationGateSnapshotClient{
		comments: []github.PRComment{trigger},
		responses: []*github.PR{
			{
				// The snapshot the observation starts from: settled and approved.
				Number:            43,
				State:             "open",
				HeadRefName:       gateTestBranch,
				HeadRefOid:        "current-sha",
				StatusCheckRollup: "success",
				ReviewDecision:    "APPROVED",
				MergeStateStatus:  "CLEAN",
			},
			{
				// A push lands while the request is being registered.
				Number:            43,
				State:             "open",
				HeadRefName:       gateTestBranch,
				HeadRefOid:        "newer-sha",
				StatusCheckRollup: "pending",
				MergeStateStatus:  "BLOCKED",
			},
		},
	}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), errorLog: &warningLog},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		opts: runSessionOptions{
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}

	verdict := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")

	if !strings.Contains(warningLog.String(), "implementation review registration for PR #43: write review registration: review registration head changed: pull-request head changed during registration") {
		t.Fatalf("head change during registration did not warn: %q", warningLog.String())
	}
	if client.calls < 3 {
		t.Fatalf("PR lookups = %d, want the initial lookup, the registration head check and the refresh", client.calls)
	}
	if verdict.Evidence["head_sha"] != "newer-sha" || verdict.Evidence["external_gate"] == "ready-to-merge" {
		t.Fatalf("gate was decided from the pre-race snapshot: (%q, %#v), want the refreshed newer-sha snapshot", verdict.status(), verdict.Evidence)
	}
}

func TestReviewRegistration_ReaderRejectsMismatchedCurrentHead(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	triggeredAt := now.Add(-time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-2001",
			Body:      "/sandman review",
			CreatedAt: triggeredAt,
		}},
	}
	session := &runSession{
		deps: runDeps{
			github: resolveGitHubRoles(client),
			layout: paths.NewLayout(nil, workDir),
		},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: triggeredAt.Add(-time.Minute),
	}
	pr := &github.PR{Number: 18, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("register review request: %v", err)
	}

	if _, err := readReviewRegistration(
		paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number),
		"owner/repo",
		pr,
		"new-sha",
	); err == nil {
		t.Fatal("reader accepted a registration for a different current head")
	}
}

func TestReviewRegistration_ReaderRejectsStartedTimestampArithmeticMismatch(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-2101",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 21, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("register review request: %v", err)
	}
	path := session.deps.layout.PRReviewRegistrationPath(pr.Number)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read registration: %v", err)
	}
	var record reviewRequestRegistration
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	startedAt := now.Add(time.Second).Format(time.RFC3339Nano)
	record.Request.StartedAt = startedAt
	record.State.StartedAt = startedAt
	if err := atomicfs.WriteAtomicJSON(path, record, 0o600); err != nil {
		t.Fatalf("write mismatched registration: %v", err)
	}
	if _, err := readReviewRegistration(path, "owner/repo", pr, "current-sha"); err == nil {
		t.Fatal("reader accepted started timestamp with inconsistent unix arithmetic")
	}
}

func TestReviewRegistration_MigratesValidLegacyWithoutResettingDeadline(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	registeredAt := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	triggeredAt := registeredAt.Add(-time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-2501",
			Body:      "/sandman review",
			CreatedAt: triggeredAt,
		}},
	}
	session := &runSession{
		deps: runDeps{
			github: resolveGitHubRoles(client),
			layout: paths.NewLayout(nil, workDir),
		},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return registeredAt },
		reviewAttemptStartedAt: triggeredAt.Add(-time.Minute),
	}
	pr := &github.PR{Number: 25, State: "open", HeadRefOid: "current-sha"}
	registrationPath := session.deps.layout.PRReviewRegistrationPath(pr.Number)

	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("create source registration: %v", err)
	}
	data, err := os.ReadFile(registrationPath)
	if err != nil {
		t.Fatalf("read source registration: %v", err)
	}
	var source reviewRequestRegistration
	if err := json.Unmarshal(data, &source); err != nil {
		t.Fatalf("decode source registration: %v", err)
	}
	if err := os.Remove(registrationPath); err != nil {
		t.Fatalf("remove canonical registration: %v", err)
	}
	if err := atomicfs.WriteAtomicJSON(session.deps.layout.PRReviewRequestPath(pr.Number), source.Request, 0o600); err != nil {
		t.Fatalf("write legacy request: %v", err)
	}
	if err := atomicfs.WriteAtomicJSON(session.deps.layout.PRReviewRequestStatePath(pr.Number), source.State, 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	if err := os.WriteFile(session.deps.layout.PRHeadShaPath(pr.Number), []byte("current-sha"), 0o600); err != nil {
		t.Fatalf("write legacy head: %v", err)
	}

	session.reviewRegistrationNow = func() time.Time { return registeredAt.Add(100 * time.Second) }
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("migrate legacy registration: %v", err)
	}
	migrated, err := readReviewRegistration(registrationPath, "owner/repo", pr, "current-sha")
	if err != nil {
		t.Fatalf("read migrated registration: %v", err)
	}
	if migrated.Request.TriggerID != source.Request.TriggerID {
		t.Fatalf("migrated trigger = %q, want %q", migrated.Request.TriggerID, source.Request.TriggerID)
	}
	if migrated.Request.DeadlineUnixSeconds != source.Request.DeadlineUnixSeconds {
		t.Fatalf("migrated deadline = %d, want preserved %d", migrated.Request.DeadlineUnixSeconds, source.Request.DeadlineUnixSeconds)
	}
	if migrated.State.State != "pending" {
		t.Fatalf("migrated state = %q, want pending", migrated.State.State)
	}
}

func TestReviewRegistration_DoesNotRebindLegacyTriggerToNewHead(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	registeredAt := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	triggeredAt := registeredAt.Add(-time.Minute)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-2601",
			Body:      "/sandman review",
			CreatedAt: triggeredAt,
		}},
	}
	session := &runSession{
		deps: runDeps{
			github: resolveGitHubRoles(client),
			layout: paths.NewLayout(nil, workDir),
		},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return registeredAt },
		reviewAttemptStartedAt: triggeredAt.Add(-time.Minute),
	}
	pr := &github.PR{Number: 26, State: "open", HeadRefOid: "old-sha"}
	registrationPath := session.deps.layout.PRReviewRegistrationPath(pr.Number)

	if err := session.registerReviewRequest(context.Background(), workDir, pr, "old-sha"); err != nil {
		t.Fatalf("create source registration: %v", err)
	}
	data, err := os.ReadFile(registrationPath)
	if err != nil {
		t.Fatalf("read source registration: %v", err)
	}
	var source reviewRequestRegistration
	if err := json.Unmarshal(data, &source); err != nil {
		t.Fatalf("decode source registration: %v", err)
	}
	if err := os.Remove(registrationPath); err != nil {
		t.Fatalf("remove canonical registration: %v", err)
	}
	if err := atomicfs.WriteAtomicJSON(session.deps.layout.PRReviewRequestPath(pr.Number), source.Request, 0o600); err != nil {
		t.Fatalf("write legacy request: %v", err)
	}
	if err := atomicfs.WriteAtomicJSON(session.deps.layout.PRReviewRequestStatePath(pr.Number), source.State, 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	if err := os.WriteFile(session.deps.layout.PRHeadShaPath(pr.Number), []byte("old-sha"), 0o600); err != nil {
		t.Fatalf("write legacy head: %v", err)
	}

	pr.HeadRefOid = "new-sha"
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "new-sha"); err != nil {
		t.Fatalf("observe changed head: %v", err)
	}
	if _, err := os.Stat(registrationPath); !os.IsNotExist(err) {
		t.Fatalf("rebound registration error = %v, want no canonical record", err)
	}
}

func TestReviewRegistration_ProductionGateRegistersBeforeLivePendingHandoff(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Now().UTC().Truncate(time.Second)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{
			gateTestBranch: {
				Number:            19,
				State:             "open",
				HeadRefName:       gateTestBranch,
				HeadRefOid:        "current-sha",
				StatusCheckRollup: "pending",
				MergeStateStatus:  "BLOCKED",
			},
		}},
		comments: []github.PRComment{{
			ID:        "trigger-3001",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Second),
		}},
	}
	opts := gateTestRunOptions()
	session := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(client),
			errorLog: io.Discard,
		},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		opts:                   opts,
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-time.Minute),
	}

	observedLifecycle1380 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle1380.status(), observedLifecycle1380.Evidence, observedLifecycle1380.handled()
	if !handled || status != "await" || extras["gate"] != "pending" {
		t.Fatalf("live pending handoff = (%q, %#v, %t), want await/pending", status, extras, handled)
	}
	request, ok := extras["review_request"].(map[string]any)
	if !ok || request["trigger_id"] != "trigger-3001" || request["state"] != "pending" {
		t.Fatalf("live pending registration handoff = %#v, want trigger-3001/pending", extras["review_request"])
	}
	registrationPath := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(19)
	registration, err := readReviewRegistration(registrationPath, "owner/repo", client.PRs[gateTestBranch], "current-sha")
	if err != nil {
		t.Fatalf("read production registration: %v", err)
	}
	if registration.Request.TriggerID != "trigger-3001" || registration.State.State != "pending" {
		t.Fatalf("production registration = %#v, want trigger-3001/pending", registration)
	}
	before, err := os.ReadFile(registrationPath)
	if err != nil {
		t.Fatalf("read first production registration bytes: %v", err)
	}
	observedLifecycle1400 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled = observedLifecycle1400.status(), observedLifecycle1400.Evidence, observedLifecycle1400.handled()
	if !handled || status != "await" || extras["gate"] != "pending" {
		t.Fatalf("repeat live pending handoff = (%q, %#v, %t), want await/pending", status, extras, handled)
	}
	after, err := os.ReadFile(registrationPath)
	if err != nil {
		t.Fatalf("read repeated production registration bytes: %v", err)
	}
	if string(after) != string(before) {
		t.Fatal("same confirmed trigger rewrote the canonical registration")
	}
	if session.reviewRegistrationAttempted != true {
		t.Fatal("production gate did not attempt registration")
	}
}

func TestReviewRegistration_WriteFailureWaitsOnlyOnActiveCIGate(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{
			gateTestBranch: {
				Number:            20,
				State:             "open",
				HeadRefName:       gateTestBranch,
				HeadRefOid:        "current-sha",
				StatusCheckRollup: "pending",
				MergeStateStatus:  "BLOCKED",
			},
		}},
		comments: []github.PRComment{{
			ID:        "trigger-write-failure",
			Body:      "/sandman review",
			CreatedAt: time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC),
		}},
	}
	store := &registrationStoreStub{writeErr: errors.New("interrupted before commit")}
	session := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(client),
			errorLog: io.Discard,
		},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationStore: store,
		reviewRegistrationNow:   func() time.Time { return time.Date(2026, 8, 14, 20, 1, 0, 0, time.UTC) },
		reviewAttemptStartedAt:  time.Date(2026, 8, 14, 19, 59, 0, 0, time.UTC),
		opts:                    gateTestRunOptions(),
	}

	observedLifecycle1451 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle1451.status(), observedLifecycle1451.Evidence, observedLifecycle1451.handled()
	if !handled || status != "await" || extras["gate"] != string(lifecycleGatePending) {
		t.Fatalf("write failure gate = (%q, %#v, %t), want current-CI await", status, extras, handled)
	}
	if _, ok := extras["ci_wait"].(map[string]any); !ok {
		t.Fatalf("write failure await omitted active CI identity/deadline: %#v", extras)
	}
	if store.writes != 1 {
		t.Fatalf("registration writes = %d, want one attempted atomic commit", store.writes)
	}
	if _, err := os.Stat(paths.NewLayout(nil, workDir).PRReviewRegistrationPath(20)); !os.IsNotExist(err) {
		t.Fatalf("failed registration path error = %v, want absent canonical record", err)
	}
}

func TestReviewRegistration_WriteFailureCannotWaitOnAggregateReadyGate(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{
			gateTestBranch: {
				Number:            23,
				State:             "open",
				HeadRefName:       gateTestBranch,
				HeadRefOid:        "current-sha",
				StatusCheckRollup: "success",
				ReviewDecision:    "APPROVED",
				MergeStateStatus:  "CLEAN",
			},
		}},
		comments: []github.PRComment{{
			ID:        "trigger-ready-write-failure",
			Body:      "/sandman review",
			CreatedAt: time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC),
		}},
	}
	session := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(client),
			errorLog: io.Discard,
		},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationStore: &registrationStoreStub{writeErr: errors.New("interrupted before commit")},
		reviewRegistrationNow:   func() time.Time { return time.Date(2026, 8, 14, 20, 1, 0, 0, time.UTC) },
		reviewAttemptStartedAt:  time.Date(2026, 8, 14, 19, 59, 0, 0, time.UTC),
		opts:                    gateTestRunOptions(),
	}

	observedLifecycle1501 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle1501.status(), observedLifecycle1501.Evidence, observedLifecycle1501.handled()
	if !handled || status != "failure" || extras["reason"] != string(stateErrorReason) {
		t.Fatalf("write failure ready gate = (%q, %#v, %t), want review-state failure", status, extras, handled)
	}
	if _, ok := extras["gate"]; ok {
		t.Fatalf("write failure terminal result carries gate: %#v", extras)
	}
}

func TestReviewRegistration_RetriesAfterHostPathsBecomeAvailable(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{
			gateTestBranch: {
				Number:      27,
				State:       "open",
				HeadRefName: gateTestBranch,
				HeadRefOid:  "current-sha",
			},
		}},
		comments: []github.PRComment{{
			ID:        "trigger-host-paths",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	store := &registrationStoreStub{}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationStore: store,
		reviewRegistrationNow:   func() time.Time { return now },
		reviewAttemptStartedAt:  now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 27, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha"}

	session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "", "run-registration-test")
	session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "current-sha", "run-registration-test")
	if store.writes != 1 {
		t.Fatalf("registration writes = %d, want one retry after host paths restore", store.writes)
	}
}

func TestReviewRegistration_OrphanTempFileFallsThroughToLiveState(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	layout := paths.NewLayout(nil, workDir)
	if err := os.MkdirAll(layout.StateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	tmpPath := layout.PRReviewRegistrationPath(21) + ".tmp.orphan"
	if err := os.WriteFile(tmpPath, []byte(`{"protocol":"review-registration/v1"}`), 0o600); err != nil {
		t.Fatalf("write orphan temp record: %v", err)
	}
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{gateTestBranch: {
			Number:            21,
			State:             "open",
			HeadRefOid:        "current-sha",
			StatusCheckRollup: "pending",
			MergeStateStatus:  "BLOCKED",
		}}},
	}
	session := &runSession{deps: runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard}, opts: gateTestRunOptions()}

	observedLifecycle1569 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle1569.status(), observedLifecycle1569.Evidence, observedLifecycle1569.handled()
	if !handled || status != "await" || extras["gate"] != "pending" {
		t.Fatalf("orphan temp gate = (%q, %#v, %t), want await/pending", status, extras, handled)
	}
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("orphan temp record disappeared unexpectedly: %v", err)
	}
}

func TestReviewRegistration_CorruptCanonicalRecordCannotOverrideLivePendingState(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	writeTimedOutReviewRequest(t, workDir)
	canonicalPath := paths.NewLayout(nil, workDir).PRReviewRegistrationPath(17)
	if err := os.WriteFile(canonicalPath, []byte("not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt canonical record: %v", err)
	}
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{gateTestBranch: {
			Number:            17,
			State:             "open",
			HeadRefOid:        "current-sha",
			StatusCheckRollup: "pending",
			MergeStateStatus:  "BLOCKED",
		}}},
	}
	session := &runSession{deps: runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard}, opts: gateTestRunOptions()}

	observedLifecycle1596 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle1596.status(), observedLifecycle1596.Evidence, observedLifecycle1596.handled()
	if !handled || status != "await" || extras["gate"] != string(lifecycleGatePending) {
		t.Fatalf("corrupt canonical gate = (%q, %#v, %t), want active-CI await", status, extras, handled)
	}
	if _, ok := extras["ci_wait"].(map[string]any); !ok {
		t.Fatalf("corrupt canonical await omitted active CI evidence: %#v", extras)
	}
	diagnostic, ok := extras["review_diagnostic"].(map[string]any)
	if !ok || diagnostic["status"] != "invalid" {
		t.Fatalf("corrupt canonical diagnostic = %#v, want invalid evidence", extras["review_diagnostic"])
	}
}

func TestReviewRegistration_StaleGenerationCanBeReplacedByCurrentHead(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	firstAt := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-old",
			Body:      "/sandman review",
			CreatedAt: firstAt.Add(-time.Minute),
		}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		reviewRegistrationNow:  func() time.Time { return firstAt },
		reviewAttemptStartedAt: firstAt.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 22, State: "open", HeadRefOid: "old-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "old-sha"); err != nil {
		t.Fatalf("register old generation: %v", err)
	}

	client.comments = append(client.comments, github.PRComment{
		ID:        "trigger-new",
		Body:      "/sandman review follow-up",
		CreatedAt: firstAt.Add(time.Minute),
	})
	pr.HeadRefOid = "new-sha"
	session.reviewRegistrationNow = func() time.Time { return firstAt.Add(2 * time.Minute) }
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "new-sha"); err != nil {
		t.Fatalf("replace stale generation: %v", err)
	}
	registration, err := readReviewRegistration(paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number), "owner/repo", pr, "new-sha")
	if err != nil {
		t.Fatalf("read current generation: %v", err)
	}
	if registration.Request.TriggerID != "trigger-new" || registration.Request.HeadSHA != "new-sha" {
		t.Fatalf("current generation = %#v, want trigger-new/new-sha", registration.Request)
	}
}

func TestReviewRegistration_DoesNotReplaceCorruptCanonicalRecord(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	layout := paths.NewLayout(nil, workDir)
	if err := os.MkdirAll(layout.StateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	path := layout.PRReviewRegistrationPath(28)
	if err := os.WriteFile(path, []byte("not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt canonical record: %v", err)
	}
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-corrupt",
			Body:      "/sandman review",
			CreatedAt: time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC),
		}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: layout},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		reviewAttemptStartedAt: time.Date(2026, 8, 14, 19, 59, 0, 0, time.UTC),
	}
	pr := &github.PR{Number: 28, State: "open", HeadRefOid: "current-sha"}

	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("observe corrupt canonical record: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read canonical record: %v", err)
	}
	if string(data) != "not-json" {
		t.Fatalf("corrupt canonical record was replaced with %q", string(data))
	}
}

func TestReviewRegistration_ReaderRejectsTerminalCanonicalState(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-terminal",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 29, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("register canonical record: %v", err)
	}
	path := session.deps.layout.PRReviewRegistrationPath(pr.Number)
	var record reviewRequestRegistration
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read canonical record: %v", err)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatalf("decode canonical record: %v", err)
	}
	record.State.State = "timed_out"
	record.State.Reason = "request-deadline-exhausted"
	if err := atomicfs.WriteAtomicJSON(path, record, 0o600); err != nil {
		t.Fatalf("write terminal canonical state: %v", err)
	}
	if _, err := readReviewRegistration(path, "owner/repo", pr, "current-sha"); err == nil {
		t.Fatal("reader accepted terminal canonical state")
	}
}

func TestReviewRegistration_DoesNotRepairIncompleteLegacyEvidence(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	layout := paths.NewLayout(nil, workDir)
	if err := os.MkdirAll(layout.StateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-incomplete-legacy",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	request := `{"protocol":"review-wait/v1","repository":"owner/repo","pull_request":30,"head_sha":"current-sha","trigger_id":"trigger-incomplete-legacy"}`
	if err := os.WriteFile(layout.PRReviewRequestPath(30), []byte(request), 0o600); err != nil {
		t.Fatalf("write incomplete legacy request: %v", err)
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: layout},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 30, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("observe incomplete legacy evidence: %v", err)
	}
	if _, err := os.Stat(layout.PRReviewRegistrationPath(pr.Number)); !os.IsNotExist(err) {
		t.Fatalf("incomplete legacy evidence created canonical record: %v", err)
	}
}

func TestReviewRegistration_AllowsNewTriggerAfterOlderInvalidLegacyEvidence(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	layout := paths.NewLayout(nil, workDir)
	if err := os.MkdirAll(layout.StateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{
			{ID: "trigger-old-legacy", Body: "/sandman review", CreatedAt: now.Add(-2 * time.Minute)},
			{ID: "trigger-new-legacy", Body: "/sandman review follow-up", CreatedAt: now.Add(-time.Minute)},
		},
	}
	request := `{"protocol":"review-wait/v1","repository":"owner/repo","pull_request":35,"head_sha":"current-sha","trigger_id":"trigger-old-legacy"}`
	if err := os.WriteFile(layout.PRReviewRequestPath(35), []byte(request), 0o600); err != nil {
		t.Fatalf("write older legacy request: %v", err)
	}
	if err := os.WriteFile(layout.PRReviewRequestStatePath(35), []byte("not-json"), 0o600); err != nil {
		t.Fatalf("write invalid legacy state: %v", err)
	}
	if err := os.WriteFile(layout.PRHeadShaPath(35), []byte("current-sha"), 0o600); err != nil {
		t.Fatalf("write legacy head: %v", err)
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: layout},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-3 * time.Minute),
	}
	pr := &github.PR{Number: 35, State: "open", HeadRefOid: "current-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("register newer trigger: %v", err)
	}
	registration, err := readReviewRegistration(layout.PRReviewRegistrationPath(pr.Number), "owner/repo", pr, "current-sha")
	if err != nil {
		t.Fatalf("read newer registration: %v", err)
	}
	if registration.Request.TriggerID != "trigger-new-legacy" {
		t.Fatalf("registration trigger = %q, want newer trigger", registration.Request.TriggerID)
	}
}

func TestReviewRegistrationStore_DoesNotLetOlderGenerationOverwriteNewer(t *testing.T) {
	path := paths.NewLayout(nil, testenv.MkdirShort(t, "sm-review-registration-")).PRReviewRegistrationPath(31)
	store := fileReviewRegistrationStore{}
	newer := reviewRequestRegistration{Request: reviewRequestEnvelope{
		TriggerID:        "trigger-new",
		TriggerCreatedAt: "2026-08-14T20:02:00Z",
	}}
	older := reviewRequestRegistration{Request: reviewRequestEnvelope{
		TriggerID:        "trigger-old",
		TriggerCreatedAt: "2026-08-14T20:01:00Z",
	}}
	if err := store.Write(path, newer); err != nil {
		t.Fatalf("write newer registration: %v", err)
	}
	if err := store.Write(path, older); err != nil {
		t.Fatalf("write older registration: %v", err)
	}
	got, err := store.Read(path)
	if err != nil {
		t.Fatalf("read registration: %v", err)
	}
	if got.Request.TriggerID != "trigger-new" {
		t.Fatalf("stored generation = %q, want newer trigger", got.Request.TriggerID)
	}
}

func TestReviewRegistration_DoesNotWriteAfterLiveHeadChanges(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{
			gateTestBranch: {
				Number:      32,
				State:       "open",
				HeadRefName: gateTestBranch,
				HeadRefOid:  "new-sha",
			},
		}},
		comments: []github.PRComment{{
			ID:        "trigger-live-head",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	stalePR := &github.PR{Number: 32, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "old-sha"}
	if err := session.registerReviewRequest(context.Background(), workDir, stalePR, "old-sha"); err == nil {
		t.Fatal("stale pull-request snapshot was accepted for registration")
	}
	if _, err := os.Stat(session.deps.layout.PRReviewRegistrationPath(stalePR.Number)); !os.IsNotExist(err) {
		t.Fatalf("stale registration path error = %v, want absent canonical record", err)
	}
}

func TestReviewRegistration_GateRefreshesAfterHeadRevalidationFailure(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	livePR := &github.PR{
		Number:            37,
		State:             "open",
		HeadRefName:       gateTestBranch,
		HeadRefOid:        "old-sha",
		StatusCheckRollup: "success",
		ReviewDecision:    "APPROVED",
		MergeStateStatus:  "CLEAN",
	}
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{gateTestBranch: livePR}},
		comments: []github.PRComment{{
			ID:        "trigger-refresh-head",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	findCalls := 0
	client.OnFindPRByBranch = func() {
		findCalls++
		if findCalls == 2 {
			livePR.HeadRefOid = "new-sha"
		}
	}
	opts := gateTestRunOptions()
	opts.currentHead = func(string) (string, error) { return "old-sha", nil }
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		opts:                   opts,
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}

	observedLifecycle1906 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle1906.status(), observedLifecycle1906.Evidence, observedLifecycle1906.handled()
	// The re-fetch succeeds but reveals a head that differs from the local
	// checkout; without a confirmed request bound to the new head, the gate
	// is idle and must fail rather than wait (issue #2743).
	if !handled || status != "failure" {
		t.Fatalf("refreshed live gate = (%q, %#v, %t), want failure", status, extras, handled)
	}
	if extras["reason"] != string(idleGateReason) {
		t.Fatalf("refreshed live reason = %v, want %q", extras["reason"], idleGateReason)
	}
}

func TestReviewRegistration_HeadRefreshFailureDoesNotReuseReadySnapshot(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	livePR := &github.PR{
		Number:            39,
		State:             "open",
		HeadRefName:       gateTestBranch,
		HeadRefOid:        "old-sha",
		StatusCheckRollup: "success",
		ReviewDecision:    "APPROVED",
		MergeStateStatus:  "CLEAN",
	}
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{gateTestBranch: livePR}},
		comments: []github.PRComment{{
			ID:        "trigger-refresh-failure",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	findCalls := 0
	client.OnFindPRByBranch = func() {
		findCalls++
		switch findCalls {
		case 2:
			livePR.HeadRefOid = "new-sha"
		case 3:
			client.FindPRErr = errors.New("refresh unavailable")
		case 4:
			client.FindPRErr = nil
			livePR.HeadRefOid = "old-sha"
		}
	}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
		opts:                   gateTestRunOptions(),
	}

	observedLifecycle1962 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle1962.status(), observedLifecycle1962.Evidence, observedLifecycle1962.handled()
	// Issue #2743: the local head no longer matches the pull request and no
	// confirmed request binds either side, so nothing is resolving — fail
	// closed instead of waiting. The ready snapshot is still never reused
	// for a merge.
	if !handled || status != "failure" {
		t.Fatalf("head refresh failure gate = (%q, %#v, %t), want failure", status, extras, handled)
	}
	if extras["reason"] != string(idleGateReason) {
		t.Fatalf("head refresh reason = %v, want %q", extras["reason"], idleGateReason)
	}
}

func TestReviewRegistration_GateUsesLiveSnapshotAfterSuccessfulRegistration(t *testing.T) {
	for _, failAt := range []int{0, 3} {
		t.Run(fmt.Sprintf("failure_at_%d", failAt), func(t *testing.T) {
			checkRegistrationRefresh(t, failAt)
		})
	}
}

func checkRegistrationRefresh(t *testing.T, failAt int) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Now().UTC().Truncate(time.Second)
	health := &fakeGitHubStatus{}
	client := &registrationGateSnapshotClient{
		failAt: failAt,
		comments: []github.PRComment{{
			ID:        "trigger-live-snapshot",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
		responses: []*github.PR{
			{
				Number:            38,
				State:             "open",
				HeadRefName:       gateTestBranch,
				HeadRefOid:        "current-sha",
				StatusCheckRollup: "success",
				ReviewDecision:    "APPROVED",
				MergeStateStatus:  "CLEAN",
			},
			{
				Number:            38,
				State:             "open",
				HeadRefName:       gateTestBranch,
				HeadRefOid:        "current-sha",
				StatusCheckRollup: "pending",
				MergeStateStatus:  "BLOCKED",
			},
		},
	}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client), githubStatus: health, errorLog: io.Discard},
		renderCfg: prompt.RenderConfig{
			ReviewCommand: "/sandman review",
			ReviewTimeout: 600,
		},
		opts: runSessionOptions{
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}

	observedLifecycle2017 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle2017.status(), observedLifecycle2017.Evidence, observedLifecycle2017.handled()
	if !handled || status != "await" || extras["gate"] != "pending" {
		t.Fatalf("live gate after registration = (%q, %#v, %t), want await/pending", status, extras, handled)
	}
	retries := 0
	if failAt != 0 {
		retries = 1
	}
	if client.calls != 3+retries || health.calls != retries {
		t.Fatalf("PR lookups = %d, health checks = %d; want only failed refresh retried", client.calls, health.calls)
	}
}

func TestReviewRegistration_DoesNotMigrateStaleLegacyHeadSidecar(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{},
		comments: []github.PRComment{{
			ID:        "trigger-stale-sidecar",
			Body:      "/sandman review",
			CreatedAt: now.Add(-time.Minute),
		}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir)},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-2 * time.Minute),
	}
	pr := &github.PR{Number: 33, State: "open", HeadRefOid: "current-sha"}
	path := session.deps.layout.PRReviewRegistrationPath(pr.Number)
	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("create source registration: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read source registration: %v", err)
	}
	var source reviewRequestRegistration
	if err := json.Unmarshal(data, &source); err != nil {
		t.Fatalf("decode source registration: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove canonical registration: %v", err)
	}
	if err := atomicfs.WriteAtomicJSON(session.deps.layout.PRReviewRequestPath(pr.Number), source.Request, 0o600); err != nil {
		t.Fatalf("write legacy request: %v", err)
	}
	if err := atomicfs.WriteAtomicJSON(session.deps.layout.PRReviewRequestStatePath(pr.Number), source.State, 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	if err := os.WriteFile(session.deps.layout.PRHeadShaPath(pr.Number), []byte("stale-sha"), 0o600); err != nil {
		t.Fatalf("write stale head sidecar: %v", err)
	}

	if err := session.registerReviewRequest(context.Background(), workDir, pr, "current-sha"); err != nil {
		t.Fatalf("observe stale legacy evidence: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale legacy evidence created canonical record: %v", err)
	}
}

func TestReviewRegistration_RetriesWhenTriggerAppearsAfterFirstObservation(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{
		gateTestBranch: {
			Number:      34,
			State:       "open",
			HeadRefName: gateTestBranch,
			HeadRefOid:  "current-sha",
		},
	}}}
	store := &registrationStoreStub{}
	session := &runSession{
		deps:                    runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard},
		renderCfg:               prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		reviewRegistrationStore: store,
		reviewRegistrationNow:   func() time.Time { return now.Add(2 * time.Second) },
		reviewAttemptStartedAt:  now,
	}
	pr := &github.PR{Number: 34, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha"}

	session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "current-sha", "run-registration-test")
	client.comments = []github.PRComment{{
		ID:        "trigger-late",
		Body:      "/sandman review",
		CreatedAt: now.Add(time.Second),
	}}
	session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "current-sha", "run-registration-test")
	if store.writes != 1 {
		t.Fatalf("registration writes = %d, want one late-trigger registration", store.writes)
	}
}

func TestReviewRegistration_RegistersNewerTriggerAfterConfirmedGeneration(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-review-registration-")
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{
			gateTestBranch: {
				Number:      36,
				State:       "open",
				HeadRefName: gateTestBranch,
				HeadRefOid:  "current-sha",
			},
		}},
		comments: []github.PRComment{{
			ID:        "trigger-confirmed-old",
			Body:      "/sandman review",
			CreatedAt: now.Add(-2 * time.Minute),
		}},
	}
	session := &runSession{
		deps:                   runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard},
		renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: now.Add(-3 * time.Minute),
	}
	pr := &github.PR{Number: 36, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha"}

	if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "current-sha", "run-registration-test"); err != nil {
		t.Fatalf("register confirmed generation: %v", err)
	}
	client.comments = append(client.comments, github.PRComment{
		ID:        "trigger-confirmed-new",
		Body:      "/sandman review follow-up",
		CreatedAt: now.Add(-time.Minute),
	})
	if err := session.ensureReviewRegistrationForPR(context.Background(), workDir, pr, "current-sha", "run-registration-test"); err != nil {
		t.Fatalf("register newer generation: %v", err)
	}
	registration, err := readReviewRegistration(paths.NewLayout(nil, workDir).PRReviewRegistrationPath(pr.Number), "owner/repo", pr, "current-sha")
	if err != nil {
		t.Fatalf("read newer generation: %v", err)
	}
	if registration.Request.TriggerID != "trigger-confirmed-new" {
		t.Fatalf("registered trigger = %q, want newer trigger", registration.Request.TriggerID)
	}
}
