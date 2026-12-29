package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A pull request opened by a standalone run carries no promotional footer
// unless the user opted in.
func TestPRFooterIsOptInForStandaloneRuns(t *testing.T) {
	raw := readEmbeddedSkill(t, "implement/SKILL.md")
	requireAll(t, "implement skill", flatten(raw),
		"**Attribution footer.** Off by default.",
		"It is on only when the managed Task requires a final linked Sandman footer, when the caller supplies the pull-request footer as on, or, when neither says, when `standalone_pr_footer` is `true` in `.sandman/config.yaml`.",
		"When it is off, add no footer and no other promotional text, and leave a footer already present in an existing body as it is.",
		"when the attribution footer is on, move an existing footer to the end rather than duplicating it.",
	)
	_, rest, ok := strings.Cut(raw, "cat <<'PR_BODY'\n")
	if !ok {
		t.Fatal("implement skill has no pull-request body example")
	}
	example, _, _ := strings.Cut(rest, "PR_BODY")
	if strings.Contains(example, "Built with Sandman") {
		t.Errorf("the body example carries the footer by default:\n%s", example)
	}

	run := flatten(readEmbeddedSkill(t, "run/SKILL.md"))
	requireAll(t, "run skill", run,
		"| Pull-request footer | the caller → `standalone_pr_footer` in `.sandman/config.yaml` → off |",
		"it adds the linked Sandman footer only when that is on.",
	)
	if strings.Contains(run, "keep one final linked Sandman footer") {
		t.Error("run skill still requires the footer unconditionally")
	}
}

// The CLI keeps the footer: its Task asks for it, which is what turns the
// footer on in the shared implementation skill.
func TestManagedPromptStillRequiresPRFooter(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "prompt", "default-task-prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "exactly one final linked Sandman footer") {
		t.Error("the managed Task no longer asks for the footer")
	}
}
