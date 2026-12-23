package skill

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// digestBlockRe matches a fenced bash block; the digest block is the one that
// mentions sha256 and the "### Plan review" record.
var digestBlockRe = regexp.MustCompile("(?s)```bash\n(.*?)```")

func extractDigestBlock(t *testing.T, text, source string) string {
	t.Helper()
	var found []string
	for _, m := range digestBlockRe.FindAllStringSubmatch(text, -1) {
		if strings.Contains(m[1], "sha256") && strings.Contains(m[1], "Plan review") {
			found = append(found, m[1])
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s: expected exactly one digest block, found %d", source, len(found))
	}
	return found[0]
}

func TestPlanReviewRecordGatesTheReviewSkip(t *testing.T) {
	planText := readEmbeddedSkill(t, "plan/SKILL.md")
	tddText := readEmbeddedSkill(t, "tdd/SKILL.md")

	planBlock := extractDigestBlock(t, planText, "plan/SKILL.md")
	tddBlock := extractDigestBlock(t, tddText, "tdd/SKILL.md")
	if planBlock != tddBlock {
		t.Error("plan/SKILL.md and tdd/SKILL.md do not embed identical digest blocks")
	}

	dir := t.TempDir()
	sandman := filepath.Join(dir, ".sandman")
	if err := os.MkdirAll(sandman, 0o755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}
	script := filepath.Join(dir, "digest.sh")
	if err := os.WriteFile(script, []byte(planBlock), 0o600); err != nil {
		t.Fatalf("write digest script: %v", err)
	}
	taskPath := filepath.Join(sandman, "task.md")

	writeTask := func(checkbox, planLine, record, nextStep string) {
		task := "# Task\n\nIssue text\n\n## Plan\n### Behaviors to test\n- [" + checkbox + "] " + planLine +
			"\n\n### Assumptions / risks\n- none\n\n" + record + "## Next Step\n" + nextStep + "\n"
		if err := os.WriteFile(taskPath, []byte(task), 0o600); err != nil {
			t.Fatalf("write task.md: %v", err)
		}
	}
	digest := func() string {
		cmd := exec.Command("sh", script)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("run digest script: %v", err)
		}
		m := regexp.MustCompile(`[0-9a-f]{64}`).FindString(string(out))
		if m == "" {
			t.Fatalf("digest script printed no sha256: %q", out)
		}
		return m
	}

	writeTask(" ", "parses input", "", "Start")
	base := digest()

	record := "### Plan review\n- Work item: 42\n- Plan digest: " + base + "\n- Outcome: approved\n"

	writeTask(" ", "parses input", "\n"+record, "Start")
	if got := digest(); got != base {
		t.Errorf("adding the review record changed the digest: got %s, want %s", got, base)
	}

	writeTask("x", "parses input", "\n"+record, "Other step")
	if got := digest(); got != base {
		t.Errorf("ticking a checkbox or changing ## Next Step changed the digest: got %s, want %s", got, base)
	}

	writeTask(" ", "parses input and runs a new command", "\n"+record, "Start")
	if got := digest(); got == base {
		t.Error("editing a plan line did not change the digest")
	}

	lower := strings.ToLower(tddText)
	for _, want := range []string{"work item", "digest", "approved"} {
		if !strings.Contains(lower, want) {
			t.Errorf("tdd/SKILL.md does not state the review-record condition %q", want)
		}
	}
}
