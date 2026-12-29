package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// runAdmission decides, once per `sandman run` invocation, how each candidate
// work item would run and whether it is admitted. Selection, Batch preparation
// (through batch.CandidateClassifier) and launch all read the same answers:
//
//   - Classification is read-only and memoized: a fresh row, a ready
//     continuation, a continued row (with or without its own pull request
//     merged), or a row --continue promotes to --override. Worktree pointers
//     are normalized only at launch, for the rows the batch owns.
//   - Each row's effective Base follows its classification: a ready
//     continuation keeps the Base of its Run, a continued row keeps its saved
//     Base unless --base-branch replaces it, and every other row executes on
//     the request Base.
//   - The request Base is decided once, after Base-independent filtering, from
//     the flag, the configuration, the saved Bases of the selected candidates
//     and the repository default, in the order launch has always used. It is
//     then pinned through preparation and launch.
//   - Satisfaction evidence and the rejections selection made are kept, so no
//     later stage judges a candidate from older information or re-admits it.
type runAdmission struct {
	live         github.Client
	warnings     io.Writer
	flagBase     string
	configBase   string
	continuing   bool
	repoRoot     string
	worktreeBase string
	lastRuns     map[int]events.Event
	ready        map[int]batch.ReadyContinuation
	readyOrder   []int
	rows         map[int]*admissionRow
	candidates   []int
	pinned       bool
	defaultBase  string
	defaultKnown bool
	evidence     *batch.SatisfactionEvidence
	excluded     map[int]struct{}
}

type rowDisposition int

const (
	// rowFresh is new work on the request Base.
	rowFresh rowDisposition = iota
	// rowContinued resumes a preserved worktree on its saved Base.
	rowContinued
	// rowPromoted is a --continue row that becomes --override: it has no
	// prior Run, or its preserved worktree cannot be continued.
	rowPromoted
)

type admissionRow struct {
	disposition rowDisposition
	// ready marks a ready continuation, which is never filtered.
	ready bool
	// branch and savedBase identify the earlier Run.
	branch    string
	savedBase string
	// priorRun is false when --continue finds no earlier Run.
	priorRun bool
	// promotion explains why a prior Run is promoted to --override.
	promotion string
	// launchErr is why launch must refuse this continuation; classification
	// never fails a candidate selection would skip.
	launchErr error
	merged    bool
	checked   bool
}

func newRunAdmission(live github.Client, warnings io.Writer, flagBase, configBase string, continuing bool, log []events.Event, ready []batch.ReadyContinuation, repoRoot, worktreeDir string) *runAdmission {
	worktreeBase := strings.TrimSpace(worktreeDir)
	if worktreeBase == "" {
		worktreeBase = config.DefaultWorktreeDir
	}
	a := &runAdmission{
		live: live, warnings: warnings,
		flagBase: strings.TrimSpace(flagBase), configBase: strings.TrimSpace(configBase),
		continuing: continuing, repoRoot: repoRoot, worktreeBase: worktreeBase,
		lastRuns: map[int]events.Event{}, ready: map[int]batch.ReadyContinuation{},
		rows: map[int]*admissionRow{}, excluded: map[int]struct{}{},
	}
	for _, continuation := range ready {
		if _, seen := a.ready[continuation.IssueNumber]; !seen {
			a.readyOrder = append(a.readyOrder, continuation.IssueNumber)
		}
		a.ready[continuation.IssueNumber] = continuation
	}
	if continuing {
		for _, event := range log {
			if event.StartsExecution() && event.Issue > 0 {
				a.lastRuns[event.Issue] = event
			}
		}
	}
	a.evidence = batch.NewSatisfactionEvidence(live, a.decideRequestBase)
	return a
}

// row classifies a work item read-only and remembers the answer.
func (a *runAdmission) row(number int) *admissionRow {
	if r, ok := a.rows[number]; ok {
		return r
	}
	r := &admissionRow{}
	a.rows[number] = r
	continuation, ready := a.ready[number]
	if a.continuing {
		a.classifyContinuation(number, r)
	}
	if ready {
		r.ready = true
		if r.disposition != rowPromoted {
			// The ready continuation's own Run decides its Base.
			r.savedBase = strings.TrimSpace(continuation.BaseBranch)
		}
	}
	return r
}

func (a *runAdmission) classifyContinuation(number int, r *admissionRow) {
	r.disposition = rowPromoted
	last, ok := a.lastRuns[number]
	if !ok || last.RunID == "" {
		return
	}
	r.priorRun = true
	branch, _ := events.PayloadString(last.Payload, "branch")
	saved, _ := events.PayloadString(last.Payload, "base_branch")
	r.branch, r.savedBase = strings.TrimSpace(branch), strings.TrimSpace(saved)
	switch {
	case r.branch == "":
		r.launchErr = fmt.Errorf("missing branch in previous run for issue #%d", number)
		return
	case r.savedBase == "":
		r.launchErr = fmt.Errorf("missing base branch in previous run for issue #%d", number)
		return
	}
	worktreePath := filepath.Join(a.worktreeBase, r.branch)
	if info, err := os.Stat(worktreePath); err != nil {
		if os.IsNotExist(err) {
			r.launchErr = fmt.Errorf("worktree %q is missing; use \"sandman run\" instead", worktreePath)
		} else {
			r.launchErr = fmt.Errorf("check worktree %q: %w", worktreePath, err)
		}
		return
	} else if !info.IsDir() {
		r.launchErr = fmt.Errorf("worktree %q is missing; use \"sandman run\" instead", worktreePath)
		return
	}
	state, actualRef := sandbox.ContinuationWorktreeStatusReadOnly(a.repoRoot, a.worktreeBase, r.branch)
	if r.promotion = continuationPromotionReason(state, actualRef, r.branch); r.promotion == "" {
		r.disposition = rowContinued
	}
}

// mergedContinuation reports whether a continued row's own pull request
// already merged at its head: the Run lifecycle must verify that merge, so
// satisfied-item filtering never drops it. A failed lookup is an error.
func (a *runAdmission) mergedContinuation(ctx context.Context, number int) (bool, error) {
	r := a.row(number)
	if r.disposition != rowContinued || r.launchErr != nil {
		return false, nil
	}
	if !r.checked {
		merged, err := batch.CheckPRMergedAtHead(ctx, a.live, r.branch, "")
		if err != nil {
			return false, fmt.Errorf("check merged status for issue #%d: %w", number, err)
		}
		r.merged, r.checked = merged, true
	}
	return r.merged, nil
}

// exempt reports whether a candidate must reach the Run lifecycle whatever
// its satisfied state: a ready continuation or a merged continuation.
func (a *runAdmission) exempt(ctx context.Context, number int) (bool, error) {
	if a.row(number).ready {
		return true, nil
	}
	return a.mergedContinuation(ctx, number)
}

// ownBase is the Base a row executes on when it has one of its own; "" means
// it executes on the request Base.
func (a *runAdmission) ownBase(number int) string {
	r := a.row(number)
	switch {
	case r.ready && r.disposition != rowPromoted:
		return r.savedBase
	case r.disposition == rowContinued:
		if a.flagBase != "" {
			return a.flagBase
		}
		return r.savedBase
	default:
		return ""
	}
}

// ClassifyCandidate answers Batch preparation for the work items discovery or
// dependency expansion introduces, exactly as selection answers for its own.
func (a *runAdmission) ClassifyCandidate(ctx context.Context, number int) (batch.Candidate, error) {
	exempt, err := a.exempt(ctx, number)
	if err != nil {
		return batch.Candidate{}, err
	}
	return batch.Candidate{Continuation: exempt, Base: a.ownBase(number)}, nil
}

// pin fixes the candidates the request Base is decided from: the selected
// work items left after Base-independent filtering, and every ready
// continuation. Only the first call counts.
func (a *runAdmission) pin(candidates []int) {
	if a.pinned {
		return
	}
	a.pinned = true
	a.candidates = append([]int(nil), candidates...)
}

// decideRequestBase is the request Base: --base-branch; else, for fresh
// work, git.base_branch; else the one Base every selected row already carries
// from its earlier Run; else git.base_branch; else, when every selected row
// executes on a Base of its own, the first one's, which needs no repository
// metadata; else the repository default. Rows that Batch preparation adds
// later execute on it too.
func (a *runAdmission) decideRequestBase(ctx context.Context) (string, error) {
	if !a.pinned {
		return "", errors.New("request Base decided before selection settled its candidates")
	}
	if a.flagBase != "" {
		return a.flagBase, nil
	}
	if !a.continuing && a.configBase != "" {
		return a.configBase, nil
	}
	if saved := a.savedBaseOfEveryCandidate(); saved != "" {
		return saved, nil
	}
	if a.configBase != "" {
		return a.configBase, nil
	}
	if first := a.ownBaseOfEveryCandidate(); first != "" {
		return first, nil
	}
	return a.repositoryDefault(ctx)
}

// ownBaseOfEveryCandidate returns the Base of the first candidate when every
// candidate, ready continuations last, executes on a Base of its own, and ""
// otherwise. Such a selection only resumes earlier Runs, so the default branch
// would serve none of its rows.
func (a *runAdmission) ownBaseOfEveryCandidate() string {
	first := ""
	for _, number := range append(append([]int(nil), a.candidates...), a.readyOrder...) {
		base := a.ownBase(number)
		if base == "" {
			return ""
		}
		if first == "" {
			first = base
		}
	}
	return first
}

// savedBaseOfEveryCandidate returns the Base every candidate, ready
// continuations included, saved from its earlier Run, and "" when one of them
// has none or two of them disagree: rows without a Base of their own cannot
// follow two Bases, and picking one would depend on the order of the
// arguments.
func (a *runAdmission) savedBaseOfEveryCandidate() string {
	shared := ""
	for _, number := range append(append([]int(nil), a.candidates...), a.readyOrder...) {
		r := a.row(number)
		base := r.savedBase
		if r.disposition == rowPromoted && !r.priorRun {
			base = ""
		}
		switch {
		case base == "":
			return ""
		case shared == "":
			shared = base
		case base != shared:
			return ""
		}
	}
	return shared
}

func (a *runAdmission) repositoryDefault(ctx context.Context) (string, error) {
	if a.defaultKnown {
		return a.defaultBase, nil
	}
	base, err := batch.RepositoryDefaultBranch(ctx, a.live)
	if err != nil {
		return "", batch.UnknownDefaultBranchError(err)
	}
	a.defaultBase, a.defaultKnown = base, true
	return base, nil
}

// requestBase resolves the pinned request Base.
func (a *runAdmission) requestBase(ctx context.Context) (string, error) {
	return a.evidence.RequestBase(ctx)
}

// freshBase is the Base a row without one of its own would get in a request
// that has at least one such row. The picker judges what it offers against
// it before the operator has chosen, and so before the request Base exists.
func (a *runAdmission) freshBase(ctx context.Context) (string, error) {
	if a.flagBase != "" {
		return a.flagBase, nil
	}
	if a.configBase != "" {
		return a.configBase, nil
	}
	return a.repositoryDefault(ctx)
}

// splitMerged separates the continued candidates whose own pull request
// already merged; they go straight to the Run lifecycle, even when GitHub
// already closed the issue. Ready continuations stay in rest: they reach the
// lifecycle as ready rows already.
func (a *runAdmission) splitMerged(ctx context.Context, numbers []int) (merged, rest []int, err error) {
	for _, number := range numbers {
		if a.row(number).ready {
			rest = append(rest, number)
			continue
		}
		isMerged, err := a.mergedContinuation(ctx, number)
		if err != nil {
			return nil, nil, err
		}
		if isMerged {
			merged = append(merged, number)
		} else {
			rest = append(rest, number)
		}
	}
	return merged, rest, nil
}

// filterClosed drops closed candidates with their own message, records what
// it confirms, and remembers every candidate it did not keep.
func (a *runAdmission) filterClosed(ctx context.Context, numbers []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error)) ([]int, error) {
	open, err := a.evidence.FilterClosedIssues(ctx, numbers, search, fetch, a.warnings)
	kept := make(map[int]struct{}, len(open))
	for _, number := range open {
		kept[number] = struct{}{}
	}
	for _, number := range numbers {
		if _, ok := kept[number]; !ok {
			a.excluded[number] = struct{}{}
		}
	}
	return open, err
}

// admit drops the open candidates already Implemented into the Base each
// would execute on, one grouped lookup per Base, and keeps continuations
// unjudged. It returns the kept candidates in order and how many it skipped.
func (a *runAdmission) admit(ctx context.Context, numbers []int) ([]int, int, error) {
	return a.admitAgainst(ctx, numbers, func(context.Context) (string, error) { return "", nil }, true)
}

// prefilter is admit for the picker, which judges rows without a Base of
// their own against the fresh Base: the request Base is decided from what the
// operator picks, so it does not exist yet. A fresh row picked forces that
// Base, so its answer is exact. A promoted row with an earlier Run may instead
// run on its saved Base, so it is offered unjudged rather than hidden. The
// answer is advisory; admit judges the picked rows again once the request
// Base is pinned.
func (a *runAdmission) prefilter(ctx context.Context, numbers []int) ([]int, error) {
	kept, _, err := a.admitAgainst(ctx, numbers, a.freshBase, false)
	return kept, err
}

func (a *runAdmission) admitAgainst(ctx context.Context, numbers []int, unnamed func(context.Context) (string, error), authoritative bool) ([]int, int, error) {
	groups := map[string][]int{}
	var bases []string
	keep := make(map[int]struct{}, len(numbers))
	for _, number := range numbers {
		exempt, err := a.exempt(ctx, number)
		if err != nil {
			return nil, 0, err
		}
		if exempt || (!authoritative && a.row(number).disposition == rowPromoted && a.row(number).priorRun) {
			keep[number] = struct{}{}
			continue
		}
		base := a.ownBase(number)
		if base == "" {
			if _, ok := a.live.(github.ImplementedPRFinder); ok {
				if base, err = unnamed(ctx); err != nil {
					return nil, 0, err
				}
			}
		}
		if _, seen := groups[base]; !seen {
			bases = append(bases, base)
		}
		groups[base] = append(groups[base], number)
	}
	skipped := 0
	for _, base := range bases {
		kept, count, err := a.evidence.SkipImplemented(ctx, base, groups[base], a.warnings)
		if err != nil {
			return nil, 0, err
		}
		skipped += count
		for _, number := range kept {
			keep[number] = struct{}{}
		}
	}
	result := make([]int, 0, len(numbers))
	for _, number := range numbers {
		if _, ok := keep[number]; ok {
			result = append(result, number)
		} else if authoritative {
			a.excluded[number] = struct{}{}
		}
	}
	return result, skipped, nil
}

// continuationRoute is how launch runs one row of a --continue batch.
type continuationRoute struct {
	// continued is true when the row resumes its preserved worktree;
	// otherwise it is promoted to --override for promotion.
	continued bool
	promotion string
	// priorRun, branch, savedBase and lastRun describe the earlier Run.
	priorRun  bool
	branch    string
	savedBase string
	lastRun   events.Event
	// worktreePath is the preserved worktree of a continued row.
	worktreePath string
}

// routeContinuation is the launch half of --continue classification, for a
// row the batch now owns. It normalizes the preserved worktree's Git
// pointers, which classification never does, and then holds launch to what
// selection decided: a row selection promoted stays promoted, and a row
// selection judged continuable that no longer is fails the command instead of
// running on a different Base from the one it was admitted for.
func (a *runAdmission) routeContinuation(number int) (continuationRoute, error) {
	r := a.row(number)
	if !r.priorRun {
		return continuationRoute{promotion: "no prior started/continued run"}, nil
	}
	if r.launchErr != nil {
		return continuationRoute{}, r.launchErr
	}
	route := continuationRoute{priorRun: true, branch: r.branch, savedBase: r.savedBase, lastRun: a.lastRuns[number]}
	worktreePath := filepath.Join(a.worktreeBase, r.branch)
	if err := sandbox.RestoreWorktreeGitPaths(a.repoRoot, worktreePath); err != nil {
		return continuationRoute{}, fmt.Errorf("normalize preserved worktree git paths for issue #%d: %w", number, err)
	}
	if r.disposition == rowPromoted {
		route.promotion = r.promotion + "; override will reconcile it"
		return route, nil
	}
	state, actualRef := sandbox.ContinuationWorktreeStatus(a.repoRoot, a.worktreeBase, r.branch)
	if reason := continuationPromotionReason(state, actualRef, r.branch); reason != "" {
		return continuationRoute{}, fmt.Errorf("preserved worktree for issue #%d changed after selection (%s); run the command again", number, reason)
	}
	route.continued, route.worktreePath = true, worktreePath
	return route, nil
}
