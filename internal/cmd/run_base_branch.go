package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/github"
)

// resolveRequestBase gives the request the Base branch that rows without a
// saved Base are cut from and merged into. A flag, a configured base and a
// continuation have already set it. Otherwise:
//
//   - when every row already carries the Base saved by its earlier Run (ready
//     continuations, promoted continuations), the request keeps that Base and
//     needs no repository metadata;
//   - else a configured base, which only continuations have not yet consulted;
//   - else the repository's default branch as GitHub reports it.
//
// An unreadable default fails the command: the Run must not guess a Base,
// because a merge into another branch cannot be undone.
func resolveRequestBase(ctx context.Context, req *batch.Request, configuredBase string, client github.Client) error {
	if strings.TrimSpace(req.BaseBranch) != "" {
		return nil
	}
	if saved := savedBaseOfEveryRow(req); saved != "" {
		req.BaseBranch = saved
		return nil
	}
	if base := strings.TrimSpace(configuredBase); base != "" {
		req.BaseBranch = base
		return nil
	}
	base, err := repositoryDefaultBranch(ctx, client)
	if err != nil {
		return fmt.Errorf("repository default branch is unknown: %w; set git.base_branch or pass --base-branch", err)
	}
	req.BaseBranch = base
	return nil
}

// savedBaseOfEveryRow returns the Base of the first row when every row in the
// request has one, and "" when any row (or a request with no rows) lacks it.
func savedBaseOfEveryRow(req *batch.Request) string {
	first := ""
	for _, issue := range req.Issues {
		base := strings.TrimSpace(req.BaseBranches[issue])
		if base == "" {
			return ""
		}
		if first == "" {
			first = base
		}
	}
	return first
}

func repositoryDefaultBranch(ctx context.Context, client github.Client) (string, error) {
	fetcher, ok := client.(github.DefaultBranchFetcher)
	if !ok {
		return "", errors.New("the GitHub client cannot report it")
	}
	base, err := fetcher.FetchDefaultBranch(ctx)
	if err != nil {
		return "", err
	}
	if base = strings.TrimSpace(base); base == "" {
		return "", errors.New("GitHub reported none")
	}
	return base, nil
}
