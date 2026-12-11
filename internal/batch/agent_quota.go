package batch

import (
	"errors"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/paths"
)

// ErrAgentQuotaVocabulary marks a launch refused because the repository's
// agent quota phrase file (.sandman/agent-quota.md) could not be loaded.
var ErrAgentQuotaVocabulary = errors.New("agent quota phrases unavailable")

// QuotaVocabularyLoader returns the loader of layout's phrase file. Each call
// reads the file again (writing the shipped default when it is missing), so
// a long-lived batch or daemon sees edits on its next launch or
// classification. A layout without a .sandman directory uses the shipped
// default.
func QuotaVocabularyLoader(layout paths.Layout) func() (agentquota.Vocabulary, error) {
	if layout.SandmanDir == "" {
		return func() (agentquota.Vocabulary, error) { return agentquota.Default(), nil }
	}
	path := layout.AgentQuotaPath()
	return func() (agentquota.Vocabulary, error) { return agentquota.Load(path) }
}
