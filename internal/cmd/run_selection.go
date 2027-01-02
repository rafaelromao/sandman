package cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/github"
)

type runCandidates struct {
	issues       []int
	resultStates map[int]string
	readySet     map[int]struct{}
	// The lifecycle verifies the merge even after GitHub closed the issue.
	mergedContinuations []int
}

func (r *runInvocation) selectIssues(args []string, s *runCandidates) error {
	cmd, deps := r.cmd, r.deps
	var err error
	if r.overridePrompt && !r.issueSelectionProvided {
		if r.promptNeedsIssueSelection {
			return MarkUsage(fmt.Errorf("prompt requires issue selection but no issue selection was provided"))
		}
	} else {
		if len(args) > 0 {
			if err := r.selectIssueArgs(args, s); err != nil {
				return err
			}
		} else if r.label != "" || r.query != "" {
			searchQuery := buildIssueQuery(r.label, r.query)
			searchResults, err := searchIssues(cmd.Context(), r.githubClient, searchQuery)
			if err != nil {
				return err
			}
			recordIssueStates(s.resultStates, searchResults)
			s.issues = extractIssueNumbers(searchResults)
		} else {
			if !(r.runID != "" && r.continueFlag) {
				if r.runID != "" {
					return MarkUsage(fmt.Errorf("--run-id requires --prompt or --template for prompt-only mode"))
				}
				if deps.IsTTY != nil && deps.IsTTY() {
					s.issues, err = pickIssues(cmd.Context(), r.githubClient, r.admission, deps.IssuePicker)
					if err != nil {
						return err
					}
				} else if len(r.readyContinuations) == 0 {
					return MarkUsage(fmt.Errorf("no issues provided"))
				}
			}
		}
	}

	// A continued row whose own pull request already merged goes to the
	// Run lifecycle as a ready row, whichever selection reached it.
	if r.continueFlag {
		var merged []int
		merged, s.issues, err = r.admission.splitMerged(cmd.Context(), s.issues)
		if err != nil {
			return err
		}
		for _, n := range merged {
			if !containsIssue(s.mergedContinuations, n) {
				s.mergedContinuations = append(s.mergedContinuations, n)
			}
		}
	}

	if r.label != "" || r.query != "" {
		if err := r.admitSearchResults(s); err != nil {
			return err
		}
	}
	// Selection without its own candidates (prompt-only, --run-id) still
	// settles the request Base before preparation reads it.
	r.admission.pin(slices.Concat(s.issues, s.mergedContinuations))

	// A selection that found nothing still resumes ready continuations;
	// the final batch is checked once it is resolved.
	if r.compactFlag && r.overridePrompt && len(s.issues) == 0 && len(s.mergedContinuations) == 0 && !(r.runID == "" && r.issueSelectionProvided && len(r.readyContinuations) > 0) {
		return MarkUsage(fmt.Errorf("--compact applies to issue Runs, not prompt-only continuations"))
	}
	if len(s.issues) == 0 && (r.issueSelectionProvided || !r.overridePrompt || r.promptNeedsIssueSelection) && !(r.continueFlag && r.runID != "") && len(r.readyContinuations) == 0 && len(s.mergedContinuations) == 0 {
		return MarkUsage(fmt.Errorf("no issues selected"))
	}
	return nil
}

func (r *runInvocation) selectIssueArgs(args []string, s *runCandidates) error {
	cmd := r.cmd
	selection, orderedIssues, _, hasUnboundedEnd, err := parseIssueSelection(args)
	if err != nil {
		return MarkUsage(err)
	}

	if r.label == "" && r.query == "" {
		return r.selectExplicitIssues(s, selection, orderedIssues, hasUnboundedEnd)
	} else if querySupportsLocalFiltering(r.query) {
		resolved, err := resolveIssuesLocally(cmd.Context(), r.githubClient, orderedIssues, r.label, r.query)
		if err != nil {
			return err
		}
		s.issues = append(s.issues, resolved...)
		if hasUnboundedEnd {
			searchResults, err := r.searchPositionalIssues(buildIssueQuery(r.label, r.query))
			if err != nil {
				return err
			}
			recordIssueStates(s.resultStates, searchResults)
			for _, issue := range searchResults {
				if !selection.matches(issue.Number) || !issueMatchesFilters(&issue, r.label, r.query) {
					continue
				}
				if !containsIssue(s.issues, issue.Number) {
					s.issues = append(s.issues, issue.Number)
				}
			}
		}
	} else {
		searchQuery := buildIssueQuery(r.label, r.query)
		if r.label == "" && r.query == "" {
			searchQuery = "is:open"
		}
		searchResults, err := r.searchPositionalIssues(searchQuery)
		if err != nil {
			return err
		}
		recordIssueStates(s.resultStates, searchResults)
		s.issues = filterIssuesBySelection(searchResults, selection, orderedIssues, hasUnboundedEnd)
	}
	return nil
}

// searchPositionalIssues rejects a potentially truncated result set before
// applying positional selection. Label/query-only selection keeps its existing
// search behavior.
func (r *runInvocation) searchPositionalIssues(query string) ([]github.Issue, error) {
	results, err := searchIssues(r.cmd.Context(), r.githubClient, query)
	if err != nil {
		return nil, err
	}
	const githubSearchResultCap = 1000
	if len(results) >= githubSearchResultCap {
		return nil, MarkUsage(fmt.Errorf("issue selection exceeds search result limit"))
	}
	return results, nil
}

func (r *runInvocation) selectExplicitIssues(s *runCandidates, selection issueSelection, orderedIssues []int, hasUnboundedEnd bool) error {
	cmd := r.cmd
	var err error
	numbersForFilter := orderedIssues
	if hasUnboundedEnd {
		numbersForFilter = explicitIssueNumbers(selection)
	}
	var selectedReady []int
	for _, n := range numbersForFilter {
		if _, ok := s.readySet[n]; ok {
			selectedReady = append(selectedReady, n)
		}
	}
	numbersForFilter = withoutReadyIssues(numbersForFilter, s.readySet)
	if r.continueFlag {
		s.mergedContinuations, numbersForFilter, err = r.admission.splitMerged(cmd.Context(), numbersForFilter)
		if err != nil {
			return err
		}
	}
	// A fully satisfied remainder is not an error while an unbounded
	// range, a merged continuation or a selected ready continuation
	// still carries the selection.
	carried := hasUnboundedEnd || len(s.mergedContinuations) > 0 || len(selectedReady) > 0
	open, err := r.admission.filterClosed(cmd.Context(), numbersForFilter, r.githubClient.SearchIssues, r.deps.GitHubClient.FetchIssue)
	if err != nil && !(carried && errors.Is(err, errAllExplicitClosed)) {
		return err
	}
	var extension []int
	if hasUnboundedEnd {
		searchResults, err := r.searchPositionalIssues("is:open")
		if err != nil {
			return err
		}
		// The explicit numbers were judged above, and the merged
		// continuations are ready ones: neither joins twice.
		seen := make(map[int]struct{}, len(numbersForFilter)+len(s.mergedContinuations)+len(selectedReady))
		for _, number := range slices.Concat(numbersForFilter, s.mergedContinuations, selectedReady) {
			seen[number] = struct{}{}
		}
		for _, issue := range searchResults {
			if !selection.matches(issue.Number) {
				continue
			}
			if _, ok := seen[issue.Number]; ok {
				continue
			}
			seen[issue.Number] = struct{}{}
			extension = append(extension, issue.Number)
		}
	}
	// The request Base is decided from the candidates closure left,
	// before any is judged against it.
	r.admission.pin(slices.Concat(open, s.mergedContinuations, selectedReady, extension))
	kept, skipped, err := r.admission.admit(cmd.Context(), slices.Concat(open, extension))
	if err != nil {
		return err
	}
	if len(kept) == 0 && skipped > 0 && !carried {
		return errAllExplicitClosed
	}
	explicit := make(map[int]struct{}, len(open))
	for _, number := range open {
		explicit[number] = struct{}{}
	}
	var keptExtension []int
	for _, number := range kept {
		if _, ok := explicit[number]; ok {
			s.issues = append(s.issues, number)
		} else {
			keptExtension = append(keptExtension, number)
		}
	}
	s.issues = append(s.issues, selectedReady...)
	s.issues = append(s.issues, keptExtension...)
	return nil
}

// Closed results of an explicit state query remain selectable, but
// quoted query text can contain a misleading is:closed token.
func (r *runInvocation) admitSearchResults(s *runCandidates) error {
	cmd := r.cmd
	var eligible, judged []int
	for _, n := range s.issues {
		if _, ready := s.readySet[n]; ready {
			eligible = append(eligible, n)
			continue
		}
		state, ok := s.resultStates[n]
		if queryAsksForClosed(r.query) && (!ok || strings.TrimSpace(state) == "") {
			issue, fetchErr := r.githubClient.FetchIssue(cmd.Context(), n)
			if fetchErr != nil {
				return fmt.Errorf("fetch issue #%d: %w", n, fetchErr)
			}
			if issue == nil || strings.TrimSpace(issue.State) == "" {
				return fmt.Errorf("fetch issue #%d: missing issue state", n)
			}
			state = issue.State
		}
		if strings.EqualFold(strings.TrimSpace(state), "closed") {
			if queryAsksForClosed(r.query) {
				eligible = append(eligible, n)
			}
			continue
		}
		eligible = append(eligible, n)
		judged = append(judged, n)
	}
	r.admission.pin(slices.Concat(eligible, s.mergedContinuations))
	kept, _, err := r.admission.admit(cmd.Context(), judged)
	if err != nil {
		return err
	}
	admitted := make(map[int]struct{}, len(kept))
	for _, n := range kept {
		admitted[n] = struct{}{}
	}
	s.issues = s.issues[:0]
	for _, n := range eligible {
		_, ok := admitted[n]
		if ok || !containsIssue(judged, n) {
			s.issues = append(s.issues, n)
		}
	}
	return nil
}

type preparedRun struct {
	batch               *batch.ResolvedBatch
	selectedBeforeReady []int
	continueIssues      []int
}

func (r *runInvocation) prepareBatch(s *runCandidates) (*preparedRun, error) {
	cmd := r.cmd
	var readyIssues []int
	if r.runID == "" && (!r.overridePrompt || r.issueSelectionProvided) {
		for _, continuation := range r.readyContinuations {
			readyIssues = append(readyIssues, continuation.IssueNumber)
		}
	}
	readyIssues = append(readyIssues, s.mergedContinuations...)
	selectedBeforeReady := slices.Clone(s.issues)

	resolvedBatch, err := batch.NewPreparer(r.githubClient, r.deps.GitHubClient, cmd.ErrOrStderr()).Prepare(cmd.Context(), batch.Preparation{
		Issues: s.issues, ReadyIssues: readyIssues, IncludeDependencies: r.includeDependencies,
		Evidence: r.admission.evidence, Candidates: r.admission, ExcludedIssues: r.admission.excluded,
	})
	if err != nil {
		return nil, err
	}
	if r.issueSelectionProvided && len(resolvedBatch.Issues) == 0 {
		return nil, MarkUsage(fmt.Errorf("no issues selected"))
	}
	return &preparedRun{batch: resolvedBatch, selectedBeforeReady: selectedBeforeReady}, nil
}
