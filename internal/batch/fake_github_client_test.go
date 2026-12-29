package batch

import (
	"context"
	"sync"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/github/githubtest"
)

// fakeGitHubClient is the shared fake under the name this package's tests use.
type fakeGitHubClient = githubtest.Client

// findPRsInTurn answers each lookup of a branch with its next pull request, and
// from client.PRs when they are used up. Nothing may change client.PRs while a
// lookup runs.
func findPRsInTurn(client *fakeGitHubClient, turns map[string][]*github.PR) {
	var mu sync.Mutex
	client.FindPRByBranchFunc = func(_ context.Context, branch string) (*github.PR, error) {
		mu.Lock()
		defer mu.Unlock()
		if turn := turns[branch]; len(turn) > 0 {
			turns[branch] = turn[1:]
			return turn[0], nil
		}
		return client.PRs[branch], nil
	}
}
