package batch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// retainedEvidenceFixture is one Run with a delivered review request and a
// write-access approval that GitHub returns for it.
type retainedEvidenceFixture struct {
	session *runSession
	pr      *github.PR
	layout  paths.Layout
	log     *strings.Builder
}

// headReadGitHub answers the head revalidation that guards every
// registration write.
type headReadGitHub struct {
	registrationGitHubClient
	liveHead string
	headErr  error
}

func (c *headReadGitHub) FindPRByBranch(context.Context, string) (*github.PR, error) {
	if c.headErr != nil {
		return nil, c.headErr
	}
	return &github.PR{Number: 17, State: "open", HeadRefName: gateTestBranch, HeadRefOid: c.liveHead}, nil
}

func newRetainedEvidenceFixture(t *testing.T, dirHint string) (*retainedEvidenceFixture, *headReadGitHub) {
	t.Helper()
	workDir := testenv.MkdirShort(t, dirHint)
	now := time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC)
	client := &headReadGitHub{
		registrationGitHubClient: registrationGitHubClient{comments: []github.PRComment{{
			ID: "trigger-retained", Body: "/sandman review", CreatedAt: now.Add(-time.Minute),
		}}},
		liveHead: "current-sha",
	}
	log := &strings.Builder{}
	fixture := &retainedEvidenceFixture{
		session: &runSession{
			deps:                   runDeps{github: resolveGitHubRoles(client), layout: paths.NewLayout(nil, workDir), errorLog: log},
			renderCfg:              prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
			reviewRegistrationNow:  func() time.Time { return now },
			reviewAttemptStartedAt: now.Add(-2 * time.Minute),
		},
		pr:     &github.PR{Number: 17, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha"},
		layout: paths.NewLayout(nil, workDir),
		log:    log,
	}
	if err := fixture.session.registerReviewRequest(t.Context(), workDir, fixture.pr, "current-sha"); err != nil {
		t.Fatalf("register review request: %v", err)
	}
	// The response arrives after registration, so only a later read sees it.
	client.reviews = []github.PRReview{{
		ID: "review-1", State: "APPROVED", CommitID: "current-sha", CreatedAt: now.Add(-30 * time.Second),
	}}
	return fixture, client
}

// observe persists the approval on the registration.
func (f *retainedEvidenceFixture) observe(t *testing.T) {
	t.Helper()
	if evidence := f.session.retainedLifecycleEvidence(t.Context(), f.layout.RepoRoot, f.pr, "current-sha"); evidence.outcome != retainedReviewApproval {
		t.Fatalf("fixture evidence = %#v, want a persisted approval", evidence)
	}
}

// edit changes the registration on disk as a map, so a case can also write a
// value that the Go types cannot hold.
func (f *retainedEvidenceFixture) edit(t *testing.T, change func(record map[string]any)) {
	t.Helper()
	path := f.layout.PRReviewRegistrationPath(17)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read registration: %v", err)
	}
	var record map[string]any
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	change(record)
	if data, err = json.Marshal(record); err != nil {
		t.Fatalf("encode registration: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write registration: %v", err)
	}
}

// requireDiagnostic reads the retained evidence and compares the error text,
// the classification and the warning in the run log.
func (f *retainedEvidenceFixture) requireDiagnostic(t *testing.T, currentHead, wantError string, wantStale, wantQuiet bool) {
	t.Helper()
	evidence := f.session.retainedLifecycleEvidence(t.Context(), f.layout.RepoRoot, f.pr, currentHead)
	if evidence.diagnosticErr == nil {
		t.Fatalf("evidence = %#v, want a diagnostic", evidence)
	}
	if got := evidence.diagnosticErr.Error(); got != wantError {
		t.Errorf("diagnostic = %q, want %q", got, wantError)
	}
	// Evidence with a diagnostic never carries an outcome or a payload.
	want := retainedReviewEvidence{present: true, stateError: !wantStale, diagnosticErr: evidence.diagnosticErr}
	if !reflect.DeepEqual(evidence, want) {
		t.Errorf("evidence = %#v, want %#v", evidence, want)
	}
	f.log.Reset()
	f.session.invalidRetainedReviewDiagnostic("feature", evidence.diagnosticErr)
	wantLog := "warning: retained review artifacts ignored for live gate on branch \"feature\": " + wantError + "\n"
	if wantQuiet {
		wantLog = ""
	}
	if got := f.log.String(); got != wantLog {
		t.Errorf("run log = %q, want %q", got, wantLog)
	}
}

// keepOnlyLegacyArtifacts leaves the approval in the files of an earlier
// Sandman version, without a registration.
func (f *retainedEvidenceFixture) keepOnlyLegacyArtifacts(t *testing.T) {
	t.Helper()
	writeRespondedApprovalForCanonicalRequest(t, f.layout.RepoRoot, 17)
	if err := os.Remove(f.layout.PRReviewRegistrationPath(17)); err != nil {
		t.Fatalf("remove registration: %v", err)
	}
}

// replaceWithFolder makes every read of path as a file fail. Unlike permission
// bits, that also holds for root.
func replaceWithFolder(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatalf("remove %s: %v", path, err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("create folder %s: %v", path, err)
	}
}

// set returns an edit of the value at a dotted path; a number is an index into
// a list. A nil value writes null, which the readers treat as missing.
func set(path string, value any) func(map[string]any) {
	return func(record map[string]any) {
		keys := strings.Split(path, ".")
		var node any = record
		for _, key := range keys[:len(keys)-1] {
			if list, ok := node.([]any); ok {
				index, _ := strconv.Atoi(key)
				node = list[index]
				continue
			}
			node = node.(map[string]any)[key]
		}
		node.(map[string]any)[keys[len(keys)-1]] = value
	}
}

// classification returns an edit below the persisted classification.
func classification(path string, value any) func(map[string]any) {
	return set("state.evidence.classification."+path, value)
}

const (
	headMismatchText          = "review registration head does not match the current pull request"
	invalidClassificationText = "review registration observation classification is invalid: "
	invalidCountsText         = "review registration observation counts are invalid: "
)

// Each case breaks one check of a valid registration. The texts are persisted
// evidence, so they are compared in full.
func TestRetainedLifecycleEvidence_ClassifiesInvalidRegistrations(t *testing.T) {
	topLevel := func(changes ...func(map[string]any)) func(map[string]any) {
		return func(record map[string]any) {
			comment := map[string]any{"id": "c-1", "source": "top_level", "response_timestamp": "2026-08-14T19:59:30Z", "head_status": "current", "body": "Looks good"}
			for _, change := range changes {
				change(comment)
			}
			classification("sources.top_level", []any{comment})(record)
		}
	}
	nextTrigger := func(createdAt, end, body, state string) func(map[string]any) {
		return func(record map[string]any) {
			classification("window.end", end)(record)
			classification("window.next_trigger", map[string]any{"id": "c-2", "created_at": createdAt, "body": body})(record)
			classification("request_state", state)(record)
		}
	}
	formalReview := "sources.formal_reviews.0."

	tests := []struct {
		name        string
		change      func(record map[string]any)
		currentHead string // the live head when empty
		wantError   string
		wantStale   bool
		wantQuiet   bool
	}{
		{name: "protocol", change: set("protocol", "other"), wantError: "review registration protocol is invalid"},
		{name: "request protocol", change: set("request.protocol", "other"), wantError: "review registration request protocol is invalid"},
		{name: "repository", change: set("request.repository", "owner/other"), wantError: "review registration identity does not match"},
		{name: "earlier head", change: set("request.head_sha", "earlier-sha"), wantError: headMismatchText, wantStale: true, wantQuiet: true},
		{name: "no head", change: set("request.head_sha", ""), wantError: headMismatchText, wantStale: true},
		{name: "live head only", change: func(map[string]any) {}, currentHead: "local-sha", wantError: headMismatchText, wantStale: true},
		{name: "current head only", change: set("request.head_sha", "local-sha"), currentHead: "local-sha", wantError: headMismatchText, wantStale: true},
		{name: "incomplete request", change: set("request.trigger_prefix", ""), wantError: "review registration identity or timing is incomplete"},
		{name: "trigger time", change: set("request.trigger_created_at", "noon"), wantError: "review registration trigger timestamp is invalid"},
		{name: "confirmation time", change: set("request.confirmed_at", "noon"), wantError: "review registration confirmation timestamp is invalid"},
		{name: "start time", change: set("request.started_at", "noon"), wantError: "review registration start timestamp is invalid"},
		{name: "deadline", change: set("request.deadline_at", "unix:1"), wantError: "review registration deadline arithmetic is invalid"},
		{name: "poll plan", change: set("request.poll_plan", []any{-1}), wantError: "review registration poll plan is invalid"},
		{name: "state differs from request", change: set("state.trigger_id", "other"), wantError: "review registration state does not match the request", wantStale: true},
		{name: "state head differs from request", change: set("state.head_sha", "earlier-sha"), wantError: "review registration state does not match the request", wantStale: true},
		{name: "initial state", change: set("state.state", "responded"), wantError: "review registration initial state is invalid"},
		{name: "initial elapsed time", change: set("state.elapsed_seconds", 5), wantError: "review registration initial elapsed time is invalid"},
		{name: "observed head", change: set("state.observed_head_sha", "earlier-sha"), wantError: "review registration observed head does not match the request"},

		{name: "evidence without observation", change: set("state.observed_state", ""), wantError: "review registration has incomplete observation metadata"},
		{name: "observed state", change: set("state.observed_state", "other"), wantError: "review registration observation state is invalid"},
		{name: "observed reason", change: set("state.observed_reason", ""), wantError: "review registration observation metadata is incomplete"},
		{name: "observed time", change: set("state.observed_at", "noon"), wantError: "review registration observation timestamp is invalid"},
		{name: "observation without evidence", change: set("state.evidence", nil), wantError: "review registration observation is missing evidence"},
		{name: "observation without counts", change: set("state.evidence.response_counts", nil), wantError: invalidCountsText + "review wait state has incomplete response counts"},
		{name: "negative count", change: set("state.evidence.response_counts.top_level", -1), wantError: invalidCountsText + "review response counters must not be negative"},
		{name: "counts differ", change: set("state.evidence.response_counts.top_level", 3), wantError: "review registration observation counts do not match classification"},
		{name: "response without classification", change: set("state.evidence.classification", nil), wantError: "responded review registration observation is missing classification"},

		{name: "classification state missing", change: classification("request_state", ""), wantError: invalidClassificationText + "review classification request state is missing"},
		{name: "classification protocol", change: classification("protocol", "other"), wantError: invalidClassificationText + "review classification protocol is invalid"},
		{name: "classification request", change: classification("request", nil), wantError: invalidClassificationText + "review classification request is missing"},
		{name: "classification request repository", change: classification("request.repository", "owner/other"), wantError: invalidClassificationText + "review classification request repository does not match retained request"},
		{name: "classification request head", change: classification("request.head_sha", "earlier-sha"), wantError: invalidClassificationText + "review classification request head_sha does not match retained request", wantStale: true},
		{name: "classification request trigger", change: classification("request.trigger_id", "other"), wantError: invalidClassificationText + "review classification request trigger_id does not match retained request"},
		{name: "classification observed head", change: classification("observed_head_sha", "earlier-sha"), wantError: invalidClassificationText + "review classification head does not match the retained request", wantStale: true},
		{name: "classification state", change: classification("request_state", "other"), wantError: invalidClassificationText + "review classification request state is invalid"},
		{name: "classification decision", change: classification("decision", "other"), wantError: invalidClassificationText + "review classification decision is invalid"},
		{name: "classification window", change: classification("window.start", "noon"), wantError: invalidClassificationText + "review classification window does not match retained request"},
		{name: "superseded without next trigger", change: classification("request_state", "superseded"), wantError: invalidClassificationText + "superseded review classification is missing its next trigger", wantStale: true},
		{name: "window end without next trigger", change: classification("window.end", "2026-08-14T19:59:45Z"), wantError: invalidClassificationText + "review classification next-trigger boundary is invalid"},
		{name: "next trigger time differs", change: nextTrigger("2026-08-14T19:59:40Z", "2026-08-14T19:59:45Z", "/sandman review", "superseded"), wantError: invalidClassificationText + "review classification next-trigger timestamp is inconsistent"},
		{name: "next trigger body", change: nextTrigger("2026-08-14T19:59:45Z", "2026-08-14T19:59:45Z", "hello", "superseded"), wantError: invalidClassificationText + "review classification next-trigger evidence is invalid"},
		{name: "next trigger before trigger", change: nextTrigger("2026-08-14T19:00:00Z", "2026-08-14T19:00:00Z", "/sandman review", "superseded"), wantError: invalidClassificationText + "review classification next-trigger timestamp is invalid"},
		{name: "active with next trigger", change: nextTrigger("2026-08-14T19:59:45Z", "2026-08-14T19:59:45Z", "/sandman review", "active"), wantError: invalidClassificationText + "active review classification has a next trigger"},
		{name: "sources", change: classification("sources", nil), wantError: invalidClassificationText + "review classification sources are missing"},
		{name: "trigger key", change: classification("trigger_key", 7), wantError: invalidClassificationText + "review classification trigger key is invalid"},
		{name: "source list missing", change: func(record map[string]any) { classification("sources", map[string]any{})(record) }, wantError: invalidClassificationText + "review classification source top_level is missing"},
		{name: "source list", change: classification("sources.top_level", "none"), wantError: invalidClassificationText + "review classification source top_level is invalid"},
		{name: "source entry", change: classification(formalReview+"id", ""), wantError: invalidClassificationText + "review classification source formal_reviews is incomplete"},
		{name: "source head status", change: classification(formalReview+"head_status", "other"), wantError: invalidClassificationText + "review classification source formal_reviews has invalid head status", wantStale: true},
		{name: "source commit", change: classification(formalReview+"commit_id", "earlier-sha"), wantError: invalidClassificationText + "review classification source formal_reviews has inconsistent head status", wantStale: true},
		{name: "source review state", change: classification(formalReview+"state", "PENDING"), wantError: invalidClassificationText + "review classification formal source has invalid state"},
		{name: "source time", change: classification(formalReview+"response_timestamp", "2026-08-14T10:00:00Z"), wantError: invalidClassificationText + "review classification source formal_reviews is outside the request window"},
		{name: "comment not current", change: topLevel(set("head_status", "stale")), wantError: invalidClassificationText + "review classification top-level evidence is not current"},
		{name: "comment body", change: topLevel(set("body", nil)), wantError: invalidClassificationText + "review classification top-level evidence body is invalid"},
		{name: "comment is a trigger", change: topLevel(set("body", "/sandman review again")), wantError: invalidClassificationText + "review classification includes a trigger as response evidence", wantStale: true},
		{name: "classification counts", change: classification("response_counts.top_level", 3), wantError: invalidClassificationText + "review classification response counts are inconsistent"},
		{name: "formal evidence", change: classification("formal", nil), wantError: invalidClassificationText + "review classification formal evidence is missing"},
		{name: "formal lists", change: classification("formal.requested_changes", nil), wantError: invalidClassificationText + "review classification formal evidence arrays are missing"},
		{name: "approval evidence", change: classification("formal.approval_evidence.0.head_status", "stale"), wantError: invalidClassificationText + "review classification approval evidence is invalid"},
		{name: "ambiguous approval evidence", change: classification("formal.ambiguous_approval_evidence", []any{map[string]any{}}), wantError: invalidClassificationText + "review classification ambiguous approval evidence is invalid"},
		{name: "requested changes evidence", change: classification("formal.requested_changes", []any{map[string]any{}}), wantError: invalidClassificationText + "review classification requested-changes evidence is invalid"},
		{name: "formal evidence differs", change: classification("formal.approval_evidence", []any{}), wantError: invalidClassificationText + "review classification formal evidence does not match sources"},
		{name: "formal decision", change: classification("formal.decision", "none"), wantError: invalidClassificationText + "review classification formal decision is inconsistent"},
		{name: "decision differs", change: classification("decision", "pending"), wantError: invalidClassificationText + "review classification decision is inconsistent"},
		{name: "boundary", change: classification("boundary_evidence", nil), wantError: invalidClassificationText + "review classification boundary evidence is missing"},
		{name: "boundary request", change: classification("boundary_evidence.request.head_sha", "earlier-sha"), wantError: invalidClassificationText + "review classification boundary request is inconsistent"},
		{name: "boundary sources", change: classification("boundary_evidence.sources.inline_comments", nil), wantError: invalidClassificationText + "review classification boundary sources are inconsistent"},
		{name: "boundary trigger key", change: classification("boundary_evidence.trigger_key", "other"), wantError: invalidClassificationText + "review classification boundary trigger key is inconsistent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture, _ := newRetainedEvidenceFixture(t, "sm-retained-")
			fixture.observe(t)
			fixture.edit(t, tt.change)
			currentHead := tt.currentHead
			if currentHead == "" {
				currentHead = fixture.pr.HeadRefOid
			}
			fixture.requireDiagnostic(t, currentHead, tt.wantError, tt.wantStale, tt.wantQuiet)
		})
	}
}

// Every registration write first reads the live head again. These cases refuse
// that write on each path that persists review evidence.
func TestRetainedLifecycleEvidence_ClassifiesRefusedWrites(t *testing.T) {
	writers := []struct {
		name    string
		prepare func(t *testing.T, fixture *retainedEvidenceFixture)
		prefix  string
	}{
		{name: "observed response", prefix: "persist observed review evidence: ",
			prepare: func(*testing.T, *retainedEvidenceFixture) {}},
		{name: "legacy response", prefix: "persist legacy review evidence: ",
			prepare: func(t *testing.T, fixture *retainedEvidenceFixture) {
				writeRespondedApprovalForCanonicalRequest(t, fixture.layout.RepoRoot, 17)
			}},
		{name: "legacy registration", prefix: "migrate legacy review registration: ",
			prepare: func(t *testing.T, fixture *retainedEvidenceFixture) { fixture.keepOnlyLegacyArtifacts(t) }},
	}
	causes := []struct {
		name      string
		liveHead  string
		headErr   error
		wantError string
		wantStale bool
	}{
		{name: "head changed", liveHead: "newer-sha", wantError: "review registration head changed: pull-request head changed during registration", wantStale: true},
		{name: "head lookup failed", headErr: errors.New("refresh unavailable"), wantError: "revalidate pull-request head: refresh unavailable", wantStale: true},
		{name: "head lookup failed with an observed head in the message", headErr: errors.New("no observed head"), wantError: "revalidate pull-request head: no observed head", wantStale: true},
	}
	for _, writer := range writers {
		for _, cause := range causes {
			t.Run(writer.name+"/"+cause.name, func(t *testing.T) {
				fixture, client := newRetainedEvidenceFixture(t, "sm-retained-")
				writer.prepare(t, fixture)
				client.liveHead, client.headErr = cause.liveHead, cause.headErr
				fixture.requireDiagnostic(t, "current-sha", writer.prefix+cause.wantError, cause.wantStale, false)
			})
		}
		// The loader treats each "file does not exist" as "nothing retained yet",
		// also when it comes from starting gh.
		t.Run(writer.name+"/head lookup found no file", func(t *testing.T) {
			fixture, client := newRetainedEvidenceFixture(t, "sm-retained-")
			writer.prepare(t, fixture)
			client.headErr = fmt.Errorf("start gh: %w", fs.ErrNotExist)
			evidence := fixture.session.retainedLifecycleEvidence(t.Context(), fixture.layout.RepoRoot, fixture.pr, "current-sha")
			want := retainedReviewEvidence{diagnostics: map[string]any{"review_diagnostic": map[string]any{"status": "pending"}}}
			if !reflect.DeepEqual(evidence, want) {
				t.Fatalf("evidence = %#v, want %#v", evidence, want)
			}
		})
	}
}

func TestRetainedLifecycleEvidence_ClassifiesInvalidLegacyArtifacts(t *testing.T) {
	fixture, _ := newRetainedEvidenceFixture(t, "sm-retained-")
	fixture.keepOnlyLegacyArtifacts(t)
	if err := os.WriteFile(fixture.layout.PRHeadShaPath(17), []byte("earlier-sha\n"), 0o600); err != nil {
		t.Fatalf("write legacy head: %v", err)
	}
	fixture.requireDiagnostic(t, "current-sha", "legacy review artifacts are invalid", false, false)
}

// A file error is a state error whatever the folders are called. A worktree is
// named after its branch, so a path can contain words such as "head" and
// "superseded" that also describe stale evidence.
func TestRetainedLifecycleEvidence_ClassifiesFileErrors(t *testing.T) {
	for _, dirHint := range []string{"sm-retained-", "sm-ahead-", "sm-superseded-"} {
		t.Run(dirHint+"registration", func(t *testing.T) {
			fixture, _ := newRetainedEvidenceFixture(t, dirHint)
			path := fixture.layout.PRReviewRegistrationPath(17)
			replaceWithFolder(t, path)
			fixture.requireDiagnostic(t, "current-sha", "read review registration: read "+path+": is a directory", false, false)
		})
		t.Run(dirHint+"lock", func(t *testing.T) {
			fixture, _ := newRetainedEvidenceFixture(t, dirHint)
			path := fixture.layout.PRReviewRegistrationPath(17) + ".lock"
			replaceWithFolder(t, path)
			fixture.requireDiagnostic(t, "current-sha", "persist observed review evidence: open registration lock: open "+path+": is a directory", false, false)
		})
		t.Run(dirHint+"write", func(t *testing.T) {
			fixture, _ := newRetainedEvidenceFixture(t, dirHint)
			path := fixture.layout.PRReviewRegistrationPath(17)
			registration, err := readFileReviewRegistration(path)
			if err != nil {
				t.Fatalf("read registration: %v", err)
			}
			fixture.session.reviewRegistrationStore = &registrationStoreStub{
				records:  map[string]reviewRequestRegistration{path: registration},
				writeErr: &fs.PathError{Op: "rename", Path: path, Err: errors.New("disk full")},
			}
			fixture.requireDiagnostic(t, "current-sha", "persist observed review evidence: rename "+path+": disk full", false, false)
		})
	}
}

func TestRetainedLifecycleEvidence_ClassifiesSidecarsThatCannotBeInspected(t *testing.T) {
	for _, tt := range []struct {
		name string
		path func(paths.Layout) string
	}{
		{name: "request", path: func(l paths.Layout) string { return l.PRReviewRequestPath(17) }},
		{name: "state", path: func(l paths.Layout) string { return l.PRReviewRequestStatePath(17) }},
		{name: "head", path: func(l paths.Layout) string { return l.PRHeadShaPath(17) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture, _ := newRetainedEvidenceFixture(t, "sm-retained-")
			fixture.keepOnlyLegacyArtifacts(t)
			path := tt.path(fixture.layout)
			if err := os.Remove(path); err != nil {
				t.Fatalf("remove %s: %v", path, err)
			}
			if err := os.Symlink(path, path); err != nil {
				t.Fatalf("create symlink loop: %v", err)
			}
			fixture.requireDiagnostic(t, "current-sha", "inspect legacy review evidence: stat "+path+": too many levels of symbolic links", false, false)
		})
	}
}

// Go releases word decode errors differently, so the prefix and the type are
// compared instead of the full text.
func TestRetainedLifecycleEvidence_ClassifiesRegistrationsThatDoNotDecode(t *testing.T) {
	for _, tt := range []struct {
		path       string
		value      any
		wantPrefix string
	}{
		{path: "request.repository", value: 7, wantPrefix: "read review registration: json: "},
		{path: "request.head_sha", value: 7, wantPrefix: "read review registration: json: "},
		{path: "state.observed_head_sha", value: 7, wantPrefix: "read review registration: json: "},
		{path: "state.evidence.classification", value: []any{}, wantPrefix: invalidClassificationText + "decode review classification: json: "},
	} {
		t.Run(tt.path, func(t *testing.T) {
			fixture, _ := newRetainedEvidenceFixture(t, "sm-retained-")
			fixture.observe(t)
			fixture.edit(t, set(tt.path, tt.value))
			evidence := fixture.session.retainedLifecycleEvidence(t.Context(), fixture.layout.RepoRoot, fixture.pr, "current-sha")
			var decodeErr *json.UnmarshalTypeError
			if !errors.As(evidence.diagnosticErr, &decodeErr) || !strings.HasPrefix(evidence.diagnosticErr.Error(), tt.wantPrefix) {
				t.Fatalf("diagnostic = %v, want a decode error that starts with %q", evidence.diagnosticErr, tt.wantPrefix)
			}
			if !evidence.stateError {
				t.Errorf("%v is stale, want a state error", evidence.diagnosticErr)
			}
		})
	}
}

// The type of the error decides, not its text: a store error with the text of a
// stale head stays a state error.
func TestRetainedLifecycleEvidence_StoreErrorWithTheTextOfAStaleHeadIsAStateError(t *testing.T) {
	fixture, _ := newRetainedEvidenceFixture(t, "sm-retained-")
	fixture.session.reviewRegistrationStore = &registrationStoreStub{readErr: errors.New(headMismatchText)}
	fixture.requireDiagnostic(t, "current-sha", "read review registration: "+headMismatchText, false, false)
}

// This code must ask for the type of an error. It may use the text only as a
// value in a diagnostic, or to implement an Error method.
func TestErrorClassifiers_DoNotReadErrorText(t *testing.T) {
	for _, site := range []struct{ path, function string }{
		{path: "orchestrator_gate.go"},
		{path: "review_registration.go"},
		{path: "../github/status_labels.go"},
		{path: "../github/cli_client.go", function: "CollaboratorPermission"},
	} {
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, filepath.FromSlash(site.path), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", site.path, err)
		}
		checked := 0
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Name.Name == "Error" || (site.function != "" && function.Name.Name != site.function) {
				continue
			}
			checked++
			diagnosticValues := map[ast.Node]bool{}
			ast.Inspect(function, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.KeyValueExpr:
					diagnosticValues[node.Value] = true
				case *ast.CallExpr:
					method, ok := node.Fun.(*ast.SelectorExpr)
					if ok && method.Sel.Name == "Error" && len(node.Args) == 0 && !diagnosticValues[node] {
						t.Errorf("%s reads the text of an error: use errors.Is or errors.As", files.Position(node.Pos()))
					}
				}
				return true
			})
		}
		if checked == 0 {
			t.Errorf("%s has no function %q to check", site.path, site.function)
		}
	}
}
