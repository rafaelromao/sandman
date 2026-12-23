package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

func TestBlindPromptTemplateMatchesDaemon(t *testing.T) {
	body, err := os.ReadFile("../skill/sandman/blind-review/review-prompt.md")
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != prompt.DefaultPRReviewPrompt() {
		t.Fatal("bundled blind review template differs from daemon template")
	}
}

func TestBlindPromptHelperMatchesDaemon(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq unavailable")
	}
	helper, err := filepath.Abs("../skill/sandman/blind-review/review-prompt-v1.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(helper); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		prior          bool
		noIssue        bool
		bodyLink       int
		nativeIssue    int
		nativePage2    bool
		linkageError   bool
		linkageBad     bool
		linkagePartial bool
		override       string
		emptyOverride  bool
		historyError   bool
		incompatible   bool
		outsiders      bool
	}{
		{name: "first"},
		{name: "prior", prior: true},
		{name: "authors without write access", prior: true, outsiders: true},
		{name: "only authors without write access", outsiders: true},
		{name: "unlinked", noIssue: true},
		{name: "native-link-precedes-body-fallback", bodyLink: 99, nativeIssue: 42},
		{name: "native-link-on-later-page", bodyLink: 99, nativeIssue: 42, nativePage2: true},
		{name: "linkage-lookup-failure-does-not-fall-back", bodyLink: 99, linkageError: true},
		{name: "linkage-invalid-response-does-not-fall-back", bodyLink: 99, linkageBad: true},
		{name: "linkage-incomplete-pagination-does-not-fall-back", bodyLink: 99, linkagePartial: true},
		{name: "override", override: "Custom: {{PR_TITLE}}\nLoad sandman-code-review.\n{{ACCEPTANCE_CRITERIA}}\n{{PRIOR_REVIEW_EXISTS}}\n{{PRIOR_REVIEW_CONTEXT}}\n{{RUN_DIR}}\n"},
		{name: "override-with-history", prior: true, override: "Custom: {{PR_TITLE}}\nLoad sandman-code-review.\n{{ACCEPTANCE_CRITERIA}}\n{{PRIOR_REVIEW_EXISTS}}\n{{PRIOR_REVIEW_CONTEXT}}\n{{RUN_DIR}}\n"},
		{name: "incompatible-override", override: "Custom: {{PR_TITLE}}\n{{ACCEPTANCE_CRITERIA}}\n{{PRIOR_REVIEW_CONTEXT}}\n", incompatible: true},
		{name: "earlier-generation", prior: true, override: priorGeneration(t)},
		{name: "empty-override", emptyOverride: true},
		{name: "whitespace-override", override: " \t\r\n"},
		{name: "unicode-whitespace-override", override: "\u0085\u00a0\u1680\u2000\u2028\u2029\u202f\u205f\u3000"},
		{name: "history-error", historyError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			git := exec.Command("git", "init", "-q", dir)
			if output, err := git.CombinedOutput(); err != nil {
				t.Fatalf("git init: %v\n%s", err, output)
			}
			gh := `#!/bin/sh
set -eu
case "$*" in
  "pr view "*)
    body="Closes #${BODY_LINK:-42}"
    [ "$NO_ISSUE" = false ] || body="No linked work item."
    jq -cn --arg body "$body" '{number:17,title:"A {{key}}",body:$body,state:"OPEN",headRefOid:"abc",baseRefName:"main",closingIssuesReferences:[]}' ;;
  "api graphql "*)
    [ "$GRAPHQL_ERROR" = false ] || exit 11
    printf '%s\n' "$GRAPHQL_RESPONSE" ;;
  "issue view "*)
    [ "$3" != 99 ] || { printf '%s\n' '{"body":"Wrong issue"}'; exit 0; }
    printf '%s\n' '{"body":"Meet {{criteria}}"}' ;;
  *"issues/17/comments")
    [ "$HISTORY_ERROR" = false ] || exit 11
    printf '%s\n' "$COMMENTS" ;;
  *"pulls/17/reviews")
    printf '%s\n' "$REVIEWS" ;;
  *"pulls/17/comments")
    printf '%s\n' "$INLINE" ;;
  "api repos/owner/repo/collaborators/maintainer/permission") printf '{"permission":"write"}\n' ;;
  "api repos/owner/repo/collaborators/stranger/permission") printf '{"permission":"read"}\n' ;;
  "api repos/owner/repo/collaborators/deleted/permission") printf 'gh: Not Found (HTTP 404)\n' >&2; exit 1 ;;
  *) exit 10 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0755); err != nil {
				t.Fatal(err)
			}
			bodyLink := tc.bodyLink
			if bodyLink == 0 {
				bodyLink = 42
			}
			body := fmt.Sprintf("Closes #%d", bodyLink)
			if tc.noIssue {
				body = "No linked work item."
			}
			graphqlResponse := `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}}`
			if tc.nativeIssue > 0 && tc.nativePage2 {
				graphqlResponse = fmt.Sprintf("{\"data\":{\"repository\":{\"pullRequest\":{\"closingIssuesReferences\":{\"nodes\":[],\"pageInfo\":{\"hasNextPage\":true,\"endCursor\":\"cursor-1\"}}}}}}\n{\"data\":{\"repository\":{\"pullRequest\":{\"closingIssuesReferences\":{\"nodes\":[{\"number\":%d}],\"pageInfo\":{\"hasNextPage\":false,\"endCursor\":null}}}}}}", tc.nativeIssue)
			} else if tc.nativeIssue > 0 {
				graphqlResponse = fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":%d}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}}`, tc.nativeIssue)
			} else if tc.linkageBad {
				graphqlResponse = `{"errors":[{"message":"partial data"}],"data":{"repository":null}}`
			} else if tc.linkagePartial {
				graphqlResponse = `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"cursor-1"}}}}}}`
			}
			cfg := prompt.RenderConfig{}
			if tc.override != "" || tc.emptyOverride {
				cfg.ReviewPromptFile = filepath.Join(dir, ".sandman", "reviews", "review-prompt.md")
				if err := os.MkdirAll(filepath.Dir(cfg.ReviewPromptFile), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cfg.ReviewPromptFile, []byte(tc.override), 0600); err != nil {
					t.Fatal(err)
				}
			}
			comments, reviews, inline := blindPromptHistory(tc.prior, tc.outsiders)
			cmd := exec.Command("sh", helper, "--repository", "owner/repo", "--pull-request", "17", "--head-sha", "abc", "--run-dir", "/outside/report")
			cmd.Dir = dir
			boolString := func(b bool) string {
				if b {
					return "true"
				}
				return "false"
			}
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"NO_ISSUE="+boolString(tc.noIssue), "HISTORY_ERROR="+boolString(tc.historyError),
				fmt.Sprintf("BODY_LINK=%d", bodyLink), "GRAPHQL_ERROR="+boolString(tc.linkageError),
				"GRAPHQL_RESPONSE="+graphqlResponse)
			cmd.Env = append(cmd.Env, blindPromptHistoryEnv(t, comments, reviews, inline)...)
			got, err := cmd.CombinedOutput()
			if tc.linkageError || tc.linkageBad || tc.linkagePartial {
				want := "REVIEW_PROMPT_LINKAGE_INVALID"
				if tc.linkageError {
					want = "REVIEW_PROMPT_LINKAGE_LOOKUP_FAILED"
				}
				if err == nil || !strings.Contains(string(got), want) {
					t.Fatalf("linkage failure must preserve %s diagnostic: err=%v\n%s", want, err, got)
				}
				return
			}
			if tc.incompatible {
				if err == nil || !strings.Contains(string(got), "REVIEW_PROMPT_TEMPLATE_INCOMPATIBLE") ||
					!strings.Contains(string(got), "sandman-code-review") {
					t.Fatalf("helper must refuse an incompatible template and name what it lacks: err=%v\n%s", err, got)
				}
				_, renderErr := (&prompt.Engine{}).RenderReview(cfg, prompt.PRData{})
				var incompatible *prompt.IncompatibleReviewPromptError
				if !errors.As(renderErr, &incompatible) {
					t.Fatalf("daemon render error = %v, want IncompatibleReviewPromptError", renderErr)
				}
				return
			}
			if tc.historyError {
				if err == nil {
					t.Fatal("history lookup failure must refuse to render")
				}
				return
			}
			if err != nil {
				t.Fatalf("render: %v\n%s", err, got)
			}
			exists, history, err := PriorReviewContext(context.Background(), comments, reviews, inline, blindPromptPermissions)
			if err != nil {
				t.Fatal(err)
			}
			if exists != tc.prior {
				t.Fatalf("prior review exists = %t, want %t", exists, tc.prior)
			}
			pr := &github.PR{Number: 17, Title: "A {{key}}", Body: body}
			criteria := "Meet {{criteria}}"
			if tc.noIssue {
				pr.Body, criteria = "No linked work item.", ""
			}
			want, err := (&prompt.Engine{}).RenderReview(cfg, ReviewPromptData(pr, &github.Issue{Number: 42, Body: criteria}, "", "/outside/report", exists, history))
			if err != nil {
				t.Fatal(err)
			}
			want = ReviewSnapshotHeader("abc", "main") + want
			if string(got) != want {
				t.Fatalf("helper render differs from daemon\n%s", firstPromptDifference(string(got), want))
			}
			if strings.Contains(string(got), "OUTSIDER") {
				t.Fatalf("text from an author without write access reached the reviewer:\n%s", got)
			}
			if tc.outsiders && !strings.Contains(string(got), "\n6 entries from authors without write access were ignored.\n") {
				t.Fatalf("prompt does not state how many entries were ignored:\n%s", got)
			}
			if tc.prior && !strings.Contains(string(got), "### Sandman review report 1: CHANGES_REQUESTED (2026-01-03T00:00:00Z)") {
				t.Fatalf("an ignored report shifted the review rounds:\n%s", got)
			}
		})
	}
}

// blindPromptHistory is one pull-request history: entries from an author with
// write access, and entries from every kind of author without it.
func blindPromptHistory(prior, outsiders bool) (comments []github.PRComment, reviews []github.PRReview, inline []github.PRReviewComment) {
	at := func(day int) time.Time { return time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC) }
	if prior {
		comments = []github.PRComment{
			{Body: "/sandman review", AuthorLogin: "maintainer", CreatedAt: at(1)},
			{Body: "Human review", AuthorLogin: "Maintainer", CreatedAt: at(2)},
			{Body: blindPromptReport, AuthorLogin: "maintainer", CreatedAt: at(3)},
			{Body: "Implementor evidence", AuthorLogin: "maintainer", CreatedAt: at(4)},
			{Body: blindPromptUnknownReport, AuthorLogin: "maintainer", CreatedAt: at(5)},
			{Body: blindPromptApprovedReport, AuthorLogin: "maintainer", CreatedAt: at(6)},
		}
		reviews = []github.PRReview{{State: "COMMENTED", Body: "Formal", AuthorLogin: "maintainer"}}
		inline = []github.PRReviewComment{{Path: "file.go", Line: 7, Body: "Inline", AuthorLogin: "maintainer"}}
	}
	if outsiders {
		comments = append(comments,
			// A request is never history, whoever wrote it, so it is not counted.
			github.PRComment{Body: "/sandman review OUTSIDER", AuthorLogin: "stranger", CreatedAt: at(1)},
			github.PRComment{Body: "OUTSIDER\n" + blindPromptApprovedReport, AuthorLogin: "stranger", CreatedAt: at(2)},
			github.PRComment{Body: "OUTSIDER bot", AuthorLogin: "lint[bot]", CreatedAt: at(3)},
			github.PRComment{Body: "OUTSIDER without account", CreatedAt: at(4)},
		)
		reviews = append(reviews,
			github.PRReview{State: "APPROVED", Body: "OUTSIDER formal", AuthorLogin: "stranger"},
			github.PRReview{State: "APPROVED", Body: "OUTSIDER deleted", AuthorLogin: "deleted"},
		)
		inline = append(inline, github.PRReviewComment{Path: "OUTSIDER.go", Line: 1, Body: "OUTSIDER inline", AuthorLogin: "Stranger"})
	}
	return comments, reviews, inline
}

// blindPromptHistoryEnv supplies a history to the fake gh as GitHub's REST API
// returns it.
func blindPromptHistoryEnv(t *testing.T, comments []github.PRComment, reviews []github.PRReview, inline []github.PRReviewComment) []string {
	t.Helper()
	user := func(login string) any {
		if login == "" {
			return nil
		}
		kind := "User"
		if strings.HasSuffix(login, "[bot]") {
			kind = "Bot"
		}
		return map[string]string{"login": login, "type": kind}
	}
	encode := func(name string, entries []map[string]any) string {
		if entries == nil {
			entries = []map[string]any{}
		}
		data, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		return name + "=" + string(data)
	}
	var rawComments, rawReviews, rawInline []map[string]any
	for _, c := range comments {
		rawComments = append(rawComments, map[string]any{"body": c.Body, "created_at": c.CreatedAt.Format(time.RFC3339), "user": user(c.AuthorLogin)})
	}
	for _, r := range reviews {
		rawReviews = append(rawReviews, map[string]any{"state": r.State, "body": r.Body, "user": user(r.AuthorLogin)})
	}
	for _, c := range inline {
		rawInline = append(rawInline, map[string]any{"path": c.Path, "line": c.Line, "body": c.Body, "user": user(c.AuthorLogin)})
	}
	return []string{encode("COMMENTS", rawComments), encode("REVIEWS", rawReviews), encode("INLINE", rawInline)}
}

// fakePermissions reports repository permissions by login. A login it does not
// list fails the lookup.
type fakePermissions map[string]string

func (p fakePermissions) CollaboratorPermission(_ context.Context, login string) (string, error) {
	permission, ok := p[login]
	if !ok {
		return "", fmt.Errorf("HTTP 502: no permission for %q", login)
	}
	return permission, nil
}

var blindPromptPermissions = fakePermissions{"maintainer": "write", "stranger": "read", "deleted": "none"}

// A permission that cannot be read leaves the author's text neither trusted nor
// ignored, so the helper prints no prompt at all.
func TestBlindPromptHelperRefusesFailedAuthorLookup(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq unavailable")
	}
	helper, err := filepath.Abs("../skill/sandman/blind-review/review-prompt-v1.sh")
	if err != nil {
		t.Fatal(err)
	}
	for name, response := range map[string]string{
		"server error":  `printf 'gh: Server Error (HTTP 502)\n' >&2; exit 1`,
		"no permission": `printf '{}\n'`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if output, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v\n%s", err, output)
			}
			gh := `#!/bin/sh
case "$*" in
  "pr view "*) printf '%s\n' '{"number":17,"title":"T","body":"","state":"OPEN","headRefOid":"abc","baseRefName":"main"}' ;;
  "api graphql "*) printf '%s\n' '{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}}' ;;
  *"issues/17/comments") printf '%s\n' "$COMMENTS" ;;
  *"pulls/17/reviews") printf '%s\n' "$REVIEWS" ;;
  *"pulls/17/comments") printf '%s\n' "$INLINE" ;;
  *"collaborators/maintainer/permission") ` + response + ` ;;
  *) exit 10 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", helper, "--repository", "owner/repo", "--pull-request", "17", "--head-sha", "abc", "--run-dir", "/outside/report")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			comments, reviews, inline := blindPromptHistory(true, false)
			cmd.Env = append(cmd.Env, blindPromptHistoryEnv(t, comments, reviews, inline)...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err == nil {
				t.Fatal("a failed author lookup must refuse to render")
			}
			if stdout.Len() != 0 {
				t.Errorf("a refused render printed a prompt:\n%s", stdout.String())
			}
			if !strings.Contains(stderr.String(), "REVIEW_PROMPT_AUTHOR_LOOKUP_FAILED") {
				t.Errorf("refusal does not name its reason: %q", stderr.String())
			}
		})
	}
}

// Published Sandman review reports, one per verdict a history can carry: both
// renderers number them in order and label each with its verdict.
var (
	blindPromptReport         = reviewpub.Body("## Decision\n\n**CHANGES_REQUESTED**\n", "7@1", "abc")
	blindPromptUnknownReport  = reviewpub.Body("## Decision\n\nPending.\n", "8@1", "abc")
	blindPromptApprovedReport = reviewpub.Body("## Decision\n\n**APPROVED**\n", "9@1", "abc")
)

// priorGeneration is an unedited earlier default review prompt, which both
// renderers replace with the current default.
func priorGeneration(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("../prompt/fixtures/prior_default_pr_review_prompt.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func firstPromptDifference(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := 0; i < len(g) && i < len(w); i++ {
		if g[i] != w[i] {
			return "got: " + g[i] + "\nwant: " + w[i]
		}
	}
	return "line counts differ"
}
