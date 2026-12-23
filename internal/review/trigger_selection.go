package review

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
)

type reviewTrigger struct {
	comment github.PRComment
	focus   string
	key     string
}

type triggerDisposition string

const (
	triggerDispositionRehydrated      triggerDisposition = "rehydrated"
	triggerDispositionFilteredAuthor  triggerDisposition = "filtered-author"
	triggerDispositionFilteredBotBody triggerDisposition = "filtered-bot-body"
	triggerDispositionTerminal        triggerDisposition = "terminal-seen"
	triggerDispositionBackoff         triggerDisposition = "backoff"
	triggerDispositionAnswered        triggerDisposition = "answered"
	triggerDispositionLaunch          triggerDisposition = "launch"
	triggerDispositionSuperseded      triggerDisposition = "superseded"
)

type triggerSelectionInput struct {
	Comments                   []github.PRComment
	FormalReviews              []github.PRReview
	InlineReviewComments       []github.PRReviewComment
	Permissions                github.CollaboratorPermissionReader
	AuthenticatedLogin         string
	CurrentHead                func(context.Context) (string, error)
	Now                        time.Time
	TerminalSeen               map[string]bool
	NextAttemptAt              map[string]time.Time
	PendingPublications        map[string]bool
	PendingPublicationSnapshot func([]reviewTrigger) map[string]bool
	DurableStateSnapshot       func([]reviewTrigger) triggerDurableState
	ReconcileRevision          func(context.Context, github.PRComment, string) error
	RehydratePublication       func(context.Context, github.PRComment) bool
}

type triggerDurableState struct {
	TerminalSeen  map[string]bool
	NextAttemptAt map[string]time.Time
}

type triggerSelection struct {
	// The prior review history is rendered only for a request to launch.
	PriorReviewExists  bool
	PriorReviewContext string
	Launch             *reviewTrigger
	Eligible           []reviewTrigger
	Answered           []triggerResponseEvidence
	Superseded         []reviewTrigger
	Dispositions       map[string]triggerDisposition
}

type triggerResponseEvidence struct {
	Trigger  reviewTrigger
	Response github.PRComment
}

// errMissingAuthenticatedLogin is returned when trigger selection runs
// without the daemon's own GitHub login. Without it the author filter cannot
// tell the daemon's requests from anyone else's, so selection refuses to run.
var errMissingAuthenticatedLogin = errors.New("select review triggers: authenticated GitHub login is required")

func selectReviewTriggers(ctx context.Context, input triggerSelectionInput) (triggerSelection, error) {
	selection := triggerSelection{Dispositions: make(map[string]triggerDisposition)}
	login := strings.TrimSpace(input.AuthenticatedLogin)
	if login == "" {
		return selection, errMissingAuthenticatedLogin
	}
	comments := append([]github.PRComment(nil), input.Comments...)
	sort.Slice(comments, func(i, j int) bool {
		return comments[i].CreatedAt.Before(comments[j].CreatedAt)
	})

	var candidates []reviewTrigger
	for _, comment := range comments {
		if author := strings.TrimSpace(comment.AuthorLogin); author == "" || !strings.EqualFold(author, login) {
			if _, ok := ParseTrigger(comment.Body); ok {
				selection.Dispositions[reviewTriggerKey(comment)] = triggerDispositionFilteredAuthor
			}
			continue
		}
		if LooksLikeBotReviewBody(comment.Body) {
			if _, ok := ParseTrigger(comment.Body); ok {
				selection.Dispositions[reviewTriggerKey(comment)] = triggerDispositionFilteredBotBody
			}
			continue
		}
		focus, ok := ParseTrigger(comment.Body)
		if !ok {
			continue
		}
		candidates = append(candidates, reviewTrigger{comment: comment, focus: focus, key: reviewTriggerKey(comment)})
	}

	for _, candidate := range candidates {
		if input.ReconcileRevision != nil {
			if err := input.ReconcileRevision(ctx, candidate.comment, candidate.key); err != nil {
				return selection, err
			}
		}
	}
	pendingPublications := input.PendingPublications
	if input.PendingPublicationSnapshot != nil {
		pendingPublications = input.PendingPublicationSnapshot(candidates)
	}
	var unresolved []reviewTrigger
	for _, candidate := range candidates {
		pending := pendingPublications[candidate.key]
		if pending && input.RehydratePublication != nil && input.RehydratePublication(ctx, candidate.comment) {
			selection.Dispositions[candidate.key] = triggerDispositionRehydrated
			continue
		}
		unresolved = append(unresolved, candidate)
	}
	durableState := triggerDurableState{TerminalSeen: input.TerminalSeen, NextAttemptAt: input.NextAttemptAt}
	if input.DurableStateSnapshot != nil {
		durableState = input.DurableStateSnapshot(unresolved)
	}
	var eligible []reviewTrigger
	for _, candidate := range unresolved {
		if durableState.TerminalSeen[candidate.key] {
			selection.Dispositions[candidate.key] = triggerDispositionTerminal
			continue
		}
		stamp := durableState.NextAttemptAt[candidate.key]
		if !stamp.IsZero() && stamp.After(input.Now) {
			selection.Dispositions[candidate.key] = triggerDispositionBackoff
			continue
		}
		eligible = append(eligible, candidate)
	}
	if len(eligible) > 0 {
		if input.CurrentHead == nil {
			return selection, fmt.Errorf("observe response head: current-head lookup is unavailable")
		}
		head, err := input.CurrentHead(ctx)
		if err != nil {
			return selection, fmt.Errorf("observe response head: %w", err)
		}
		unanswered := eligible[:0]
		for _, candidate := range eligible {
			response, answered := matchingDaemonReviewResponse(candidate.comment, comments, login, head)
			if answered {
				selection.Dispositions[candidate.key] = triggerDispositionAnswered
				selection.Answered = append(selection.Answered, triggerResponseEvidence{Trigger: candidate, Response: response})
				continue
			}
			unanswered = append(unanswered, candidate)
		}
		eligible = unanswered
	}
	if len(eligible) == 0 {
		return selection, nil
	}
	// Author permissions cost a GitHub read each, so they are looked up only
	// now that a review will launch. A failed lookup launches nothing and
	// claims nothing: the request stays eligible for the next tick.
	var err error
	selection.PriorReviewExists, selection.PriorReviewContext, err = PriorReviewContext(ctx, comments, input.FormalReviews, input.InlineReviewComments, input.Permissions)
	if err != nil {
		return selection, fmt.Errorf("derive prior review history: %w", err)
	}
	selection.Eligible = append(selection.Eligible, eligible...)

	newest := eligible[len(eligible)-1]
	selection.Launch = &newest
	selection.Dispositions[newest.key] = triggerDispositionLaunch
	for _, candidate := range eligible[:len(eligible)-1] {
		selection.Superseded = append(selection.Superseded, candidate)
		selection.Dispositions[candidate.key] = triggerDispositionSuperseded
	}
	return selection, nil
}

func reviewTriggerTimestamp(comment github.PRComment) time.Time {
	if !comment.UpdatedAt.IsZero() {
		return comment.UpdatedAt
	}
	return comment.CreatedAt
}

func hasLaterDaemonReviewResponse(trigger github.PRComment, comments []github.PRComment, authenticatedLogin, head string) bool {
	_, ok := matchingDaemonReviewResponse(trigger, comments, authenticatedLogin, head)
	return ok
}

func matchingDaemonReviewResponse(trigger github.PRComment, comments []github.PRComment, authenticatedLogin, head string) (github.PRComment, bool) {
	if strings.TrimSpace(authenticatedLogin) == "" {
		return github.PRComment{}, false
	}
	triggeredAt := reviewTriggerTimestamp(trigger)
	for _, comment := range comments {
		if !comment.CreatedAt.After(triggeredAt) || !strings.EqualFold(strings.TrimSpace(comment.AuthorLogin), strings.TrimSpace(authenticatedLogin)) {
			continue
		}
		if hasMarkdownHeading(comment.Body, "Summary") && hasMarkdownHeading(comment.Body, "Decision") && publicationIdentified(comment.Body, reviewTriggerKey(trigger), head) {
			return comment, true
		}
	}
	return github.PRComment{}, false
}

func hasMarkdownHeading(body, heading string) bool {
	want := "## " + heading
	for _, line := range strings.Split(body, "\n") {
		if strings.EqualFold(strings.TrimSpace(line), want) {
			return true
		}
	}
	return false
}
