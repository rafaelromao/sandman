package scaffold

import (
	"strings"
	"testing"
)

// init sets up the CLI, so it must never write standalone_pr_footer: the key
// turns the promotional footer on for the standalone skill, which is the
// operator's choice, not part of scaffolding.
func TestScaffoldDoesNotWriteStandalonePRFooter(t *testing.T) {
	dir := t.TempDir()
	scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})

	if strings.Contains(string(readStatusLabelsConfig(t, dir)), "standalone_pr_footer") {
		t.Fatalf("a fresh init wrote standalone_pr_footer:\n%s", readStatusLabelsConfig(t, dir))
	}
}
