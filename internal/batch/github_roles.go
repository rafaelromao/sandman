package batch

import "github.com/rafaelromao/sandman/internal/github"

// githubRoles is what a Run needs from GitHub.
type githubRoles struct {
	client github.Client
}

func resolveGitHubRoles(client github.Client) githubRoles {
	return githubRoles{client: client}
}
