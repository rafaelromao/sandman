package review

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

// These tests pin the review daemon's authorization boundary: only a
// /sandman review comment written by the daemon's own GitHub account may
// launch a review. Anyone else's comment, and any comment seen while that
// account is unknown, must never spend review quota or model credentials.

func TestTriggerSelection_FailsClosedWithoutAuthenticatedLogin(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	comments := []github.PRComment{
		{ID: "owner", Body: "/sandman review", AuthorLogin: "sandman", CreatedAt: now},
		{ID: "stranger", Body: "/sandman review", AuthorLogin: "stranger", CreatedAt: now.Add(time.Minute)},
		{ID: "anonymous", Body: "/sandman review", CreatedAt: now.Add(2 * time.Minute)},
	}
	for _, login := range []string{"", "   "} {
		t.Run("login="+strings.ReplaceAll(login, " ", "_"), func(t *testing.T) {
			headLookups := 0
			selection, err := selectReviewTriggers(context.Background(), triggerSelectionInput{
				Comments:           comments,
				AuthenticatedLogin: login,
				Now:                now,
				CurrentHead: func(context.Context) (string, error) {
					headLookups++
					return "head", nil
				},
			})
			if !errors.Is(err, errMissingAuthenticatedLogin) {
				t.Fatalf("error = %v, want errMissingAuthenticatedLogin", err)
			}
			if selection.Launch != nil || len(selection.Eligible) != 0 {
				t.Fatalf("selection launched %+v / eligible %+v without a login", selection.Launch, selection.Eligible)
			}
			if headLookups != 0 {
				t.Fatalf("head lookups = %d, want none before authorization", headLookups)
			}
		})
	}
}

func TestTriggerSelection_OnlyTheAuthenticatedAuthorCanLaunch(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		author string
		launch bool
	}{
		{name: "daemon account", author: "sandman", launch: true},
		{name: "daemon account, other case", author: "SandMan", launch: true},
		{name: "daemon account with padding", author: " sandman ", launch: true},
		{name: "stranger", author: "stranger", launch: false},
		{name: "look-alike login", author: "sandman-bot", launch: false},
		{name: "blank author", author: "", launch: false},
		{name: "whitespace author", author: "  ", launch: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			comment := github.PRComment{ID: "request", Body: "/sandman review", AuthorLogin: tc.author, CreatedAt: now}
			selection, err := selectReviewTriggers(context.Background(), triggerSelectionInput{
				Comments:           []github.PRComment{comment},
				AuthenticatedLogin: "sandman",
				Now:                now,
				CurrentHead:        func(context.Context) (string, error) { return "head", nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := selection.Launch != nil; got != tc.launch {
				t.Fatalf("launch = %v, want %v (dispositions %v)", got, tc.launch, selection.Dispositions)
			}
			if !tc.launch && selection.Dispositions[reviewTriggerKey(comment)] != triggerDispositionFilteredAuthor {
				t.Fatalf("disposition = %q, want %q", selection.Dispositions[reviewTriggerKey(comment)], triggerDispositionFilteredAuthor)
			}
		})
	}
}

func TestDaemon_TickResolvesLoginBeforeHonoringAnyRequest(t *testing.T) {
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "stranger", AuthorLogin: "stranger", Body: "/sandman review"}},
		},
	}
	runner := newDecisionRunner()
	d, _, _ := newDaemonForTest(t, gh, runner, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"})
	if d.authenticatedLogin != "" {
		t.Fatalf("precondition: login = %q, want unresolved", d.authenticatedLogin)
	}

	tickAndWait(t, d, context.Background())

	if d.authenticatedLogin != "sandman" {
		t.Fatalf("login = %q, want the daemon account resolved before scanning", d.authenticatedLogin)
	}
	if got := runner.Calls(); got != 0 {
		t.Fatalf("review launches = %d, want 0 for a stranger's request", got)
	}
	gh.mu.Lock()
	defer gh.mu.Unlock()
	if len(gh.reactionCalls) != 0 {
		t.Fatalf("reactions = %#v, want none for a stranger's request", gh.reactionCalls)
	}
}

func TestDaemon_TickFailsClosedWhenLoginCannotBeResolved(t *testing.T) {
	cases := []struct {
		name  string
		login string
		err   error
	}{
		{name: "lookup error", err: errors.New("gh: not authenticated")},
		{name: "blank login", login: "   "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gh := &fakeGH{
				authenticatedLogin:    tc.login,
				authenticatedLoginErr: tc.err,
				prs:                   []github.PR{{Number: 42, State: "open"}},
				comments: map[int][]github.PRComment{
					42: {{ID: "stranger", AuthorLogin: "stranger", Body: "/sandman review"}},
				},
			}
			runner := newDecisionRunner()
			d, _, _ := newDaemonForTest(t, gh, runner, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"})

			err := d.tick(context.Background())
			if err == nil || !strings.Contains(err.Error(), "authenticated GitHub login") {
				t.Fatalf("tick error = %v, want authenticated-login failure", err)
			}
			if waitErr := d.WaitForIdle(context.Background()); waitErr != nil {
				t.Fatal(waitErr)
			}
			if got := runner.Calls(); got != 0 {
				t.Fatalf("review launches = %d, want 0 without a login", got)
			}
			gh.mu.Lock()
			defer gh.mu.Unlock()
			if gh.listCalls != 0 {
				t.Fatalf("ListOpenPRs calls = %d, want 0 before the login is known", gh.listCalls)
			}
		})
	}
}

func TestPublicationPosted_RequiresTheDaemonLogin(t *testing.T) {
	trigger := github.PRComment{ID: "request", Body: "/sandman review", AuthorLogin: "sandman"}
	body := publicationBody("## Summary\nok\n\n## Decision\n**APPROVED**", reviewTriggerKey(trigger), "head")
	comments := []github.PRComment{{ID: "copy", Body: body, AuthorLogin: "stranger"}}

	if publicationPosted(comments, reviewTriggerKey(trigger), "head", "") {
		t.Fatal("a publication must not be recognised when the daemon login is unknown")
	}
	if publicationPosted(comments, reviewTriggerKey(trigger), "head", "sandman") {
		t.Fatal("a copy posted by another account must not count as the daemon's publication")
	}
	comments[0].AuthorLogin = "sandman"
	if !publicationPosted(comments, reviewTriggerKey(trigger), "head", "sandman") {
		t.Fatal("the daemon's own publication must be recognised")
	}
}
