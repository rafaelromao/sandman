package prompt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRender_BuiltInDefaultRendersIssueData(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{}
	data := IssueData{
		Number:       42,
		Title:        "Fix login bug",
		Body:         "Users cannot log in with OAuth.",
		SourceBranch: "main",
		BaseBranch:   "main",
	}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := DefaultPrompt()
	want = strings.ReplaceAll(want, "{{ISSUE_NUMBER}}", fmt.Sprintf("%d", data.Number))
	want = strings.ReplaceAll(want, "{{ISSUE_TITLE}}", data.Title)
	want = strings.ReplaceAll(want, "{{ISSUE_BODY}}", data.Body)
	want = strings.ReplaceAll(want, "{{SOURCE_BRANCH}}", data.SourceBranch)
	want = strings.ReplaceAll(want, "{{BASE_BRANCH}}", data.BaseBranch)
	want = strings.ReplaceAll(want, "{{BRANCH}}", data.SourceBranch)
	want = strings.ReplaceAll(want, "{{REVIEW_COMMAND}}", "")
	want = strings.ReplaceAll(want, "{{REVIEW_TIMEOUT}}", "1800")

	if result != want {
		t.Errorf("unexpected rendered prompt\nwant:\n%s\ngot:\n%s", want, result)
	}
}

func TestRender_ReviewTimeoutSubstitutionUsesEffectiveValue(t *testing.T) {
	result, err := (&Engine{}).Render(RenderConfig{
		PromptFlag:    "Budget: {{REVIEW_TIMEOUT}} seconds",
		ReviewTimeout: 600,
	}, IssueData{})
	if err != nil {
		t.Fatalf("render prompt: %v", err)
	}
	if result != "Budget: 600 seconds" {
		t.Fatalf("rendered prompt = %q, want effective review timeout", result)
	}
}

func TestDefaultPrompt_ContainsReviewTimeoutContext(t *testing.T) {
	if !strings.Contains(DefaultPrompt(), "Delegated review response timeout: `{{REVIEW_TIMEOUT}}` seconds") {
		t.Fatalf("default prompt must expose REVIEW_TIMEOUT runtime context:\n%s", DefaultPrompt())
	}
}

func TestDefaultTaskPrompt_DoesNotMentionDecisionMdOrRunDir(t *testing.T) {
	// The implementor bot's prompt is out of scope for issue #1845:
	// it still posts its trigger comment via `gh pr comment` from its
	// worktree, and it has no run folder to write a decision.md to.
	// This pins that the implementor-side prompt is not contaminated
	// by the review-side prompt contract.
	prompt := DefaultPrompt()
	if strings.Contains(prompt, "decision.md") {
		t.Error("implementor-side default task prompt must not mention `decision.md` (issue #1845)")
	}
	if strings.Contains(prompt, "{{RUN_DIR}}") {
		t.Error("implementor-side default task prompt must not reference `{{RUN_DIR}}` (issue #1845)")
	}
}

func TestDefaultPrompt_AFKContractDefinesAutonomousFallback(t *testing.T) {
	prompt := DefaultPrompt()

	for _, phrase := range []string{
		"Skill stop/report language never authorizes an operator question",
		"bounded retry",
		"at most 3 retries when no budget is documented",
		"after the bounded retry budget is exhausted",
		"at most 3 retries when no budget is documented",
		"documented remote or alternative execution path",
		"workflow-dispatch or remote CI alternative",
		"dispatch it and poll its result",
		"For Sandman-created runs, follow the Runtime-managed waits rule",
		"Outside a Sandman-managed run, poll within the documented budget",
		"Before any terminal exit, checkpoint green work",
		"structured failure reason",
		"Terminal exits remain valid only for explicit stop conditions",
		"A test that fails or times out twice is not transient",
		"exhausted bounded retries of a transient failure",
	} {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("AFK contract must contain %q, got:\n%s", phrase, prompt)
		}
	}

	for _, forbidden := range []string{
		"ask the user what should happen",
		"what should I do?",
	} {
		if strings.Contains(prompt, forbidden) {
			t.Errorf("AFK contract must not contain operator-dependent fallback %q", forbidden)
		}
	}
	if strings.Contains(prompt, "poll for the full documented budget") {
		t.Error("AFK contract must not keep a Sandman-managed run polling a managed wait")
	}
}

func TestDefaultPrompt_RequiresPersistedBlockerRevalidation(t *testing.T) {
	prompt := DefaultPrompt()
	for _, phrase := range []string{
		"## Continuation Freshness Guard",
		"Treat every persisted blocker and next action as historical evidence",
		"Re-check its authoritative live source",
		"### Runtime-managed waits",
		"This overrides persisted instructions to keep polling",
		"Sandman's runtime owns admitted non-terminal waits",
		"without an authorized resolver, fail with a specific next action instead of waiting",
		"remove or mark it resolved",
		"Never stop or exit solely because an earlier attempt recorded a blocker",
	} {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default prompt must contain continuation freshness rule %q", phrase)
		}
	}
}

func TestRender_MissingLocalPrerequisiteUsesDocumentedAlternative(t *testing.T) {
	const issueBody = "The browser gate requires Docker; repository docs define a workflow-dispatch fallback."

	result, err := (&Engine{}).Render(RenderConfig{}, IssueData{
		Number: 2455,
		Title:  "AFK fallback",
		Body:   issueBody,
	})
	if err != nil {
		t.Fatalf("render prompt: %v", err)
	}

	for _, phrase := range []string{
		issueBody,
		"after the bounded retry budget is exhausted",
		"workflow-dispatch or remote CI alternative",
		"dispatch it and poll its result",
		"do not repeatedly attempt an impossible local path",
	} {
		if !strings.Contains(result, phrase) {
			t.Errorf("rendered missing-prerequisite scenario must contain %q, got:\n%s", phrase, result)
		}
	}
}

func TestDefaultPrompt_EmbeddedPromptMatchesTemplate(t *testing.T) {
	data, err := os.ReadFile("default-task-prompt.md")
	if err != nil {
		t.Fatalf("read default prompt template: %v", err)
	}

	want := strings.TrimSpace(string(data))
	got := strings.TrimSpace(DefaultPrompt())
	if got != want {
		t.Fatalf("default prompt drifted\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestRender_PromptFileOverridesBuiltIn(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, "prompt.md")
	customTemplate := "Custom: {{ISSUE_NUMBER}} - {{ISSUE_TITLE}}\n{{ISSUE_BODY}}"
	if err := os.WriteFile(promptPath, []byte(customTemplate), 0644); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	engine := &Engine{}
	cfg := RenderConfig{PromptFile: promptPath}
	data := IssueData{
		Number: 7,
		Title:  "Refactor auth",
		Body:   "Split auth into modules.",
	}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(result, "Custom: 7 - Refactor auth") {
		t.Errorf("result missing custom header, got:\n%s", result)
	}
	if strings.Contains(result, "Work in the current Sandman-created worktree") {
		t.Errorf("result should not contain built-in template text, got:\n%s", result)
	}
}

func TestRender_TemplateFlagOverridesPromptFile(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(promptPath, []byte("prompt file"), 0644); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}
	templatePath := filepath.Join(dir, "template.md")
	flagTemplate := "flag: {{ISSUE_NUMBER}} - {{ISSUE_TITLE}}"
	if err := os.WriteFile(templatePath, []byte(flagTemplate), 0644); err != nil {
		t.Fatalf("write template file: %v", err)
	}

	engine := &Engine{}
	cfg := RenderConfig{
		PromptFile:   promptPath,
		TemplateFlag: templatePath,
	}
	data := IssueData{Number: 3, Title: "Add tests"}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(result, "flag: 3 - Add tests") {
		t.Errorf("result missing flag template text, got:\n%s", result)
	}
	if strings.Contains(result, "prompt file") {
		t.Errorf("result should not contain prompt file text, got:\n%s", result)
	}
}

func TestRender_PromptFlagOverridesAll(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(promptPath, []byte("prompt file"), 0644); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}
	templatePath := filepath.Join(dir, "template.md")
	if err := os.WriteFile(templatePath, []byte("template file"), 0644); err != nil {
		t.Fatalf("write template file: %v", err)
	}

	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag:   "inline: {{ISSUE_NUMBER}} - {{ISSUE_TITLE}}",
		PromptFile:   promptPath,
		TemplateFlag: templatePath,
	}
	data := IssueData{Number: 5, Title: "Optimize"}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(result, "inline: 5 - Optimize") {
		t.Errorf("result missing inline prompt text, got:\n%s", result)
	}
	if strings.Contains(result, "prompt file") || strings.Contains(result, "template file") {
		t.Errorf("result should not contain file text, got:\n%s", result)
	}
}

func TestRender_AllBuiltInKeysSubstituted(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "#{{ISSUE_NUMBER}} {{ISSUE_TITLE}}\n{{ISSUE_BODY}}\n{{SOURCE_BRANCH}}->{{BASE_BRANCH}}",
	}
	data := IssueData{
		Number:       99,
		Title:        "Title",
		Body:         "Body",
		SourceBranch: "develop",
		BaseBranch:   "main",
	}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := "#99 Title\nBody\ndevelop->main"
	if result != want {
		t.Errorf("got:\n%s\nwant:\n%s", result, want)
	}
}

func TestRender_LegacyBranchTokensError(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{PromptFlag: "{{TARGET_BRANCH}} {{DEFAULT_BRANCH}}"}

	_, err := engine.Render(cfg, IssueData{})
	if err == nil {
		t.Fatal("expected error for legacy branch tokens")
	}
	if !strings.Contains(err.Error(), "TARGET_BRANCH") || !strings.Contains(err.Error(), "DEFAULT_BRANCH") {
		t.Fatalf("expected missing key error for legacy tokens, got %v", err)
	}
}

func TestRender_MissingKeyReturnsError(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "{{ISSUE_NUMBER}} {{UNKNOWN_KEY}}",
	}
	data := IssueData{Number: 1}

	_, err := engine.Render(cfg, data)
	if err == nil {
		t.Fatal("expected error for missing key, got nil")
	}
	if !strings.Contains(err.Error(), "UNKNOWN_KEY") {
		t.Errorf("error should mention missing key, got: %v", err)
	}
}

func TestRender_PromptArgsSubstituted(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "{{CUSTOM_VAR}} and {{ISSUE_NUMBER}}",
		PromptArgs: map[string]string{"CUSTOM_VAR": "hello"},
	}
	data := IssueData{Number: 2}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := "hello and 2"
	if result != want {
		t.Errorf("got: %q, want: %q", result, want)
	}
}

func TestRender_ReviewCommandPromptArgOverridesDefault(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "review={{REVIEW_COMMAND}}",
		PromptArgs: map[string]string{"REVIEW_COMMAND": "/custom review"},
	}
	data := IssueData{Number: 1}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result != "review=/custom review" {
		t.Fatalf("expected custom review command, got:\n%s", result)
	}
}

func TestRender_ReviewCommandFieldOverridesDefault(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag:    "review={{REVIEW_COMMAND}}",
		ReviewCommand: "/field review",
	}
	data := IssueData{Number: 1}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result != "review=/field review" {
		t.Fatalf("expected field review command, got:\n%s", result)
	}
}

func TestRender_ReviewCommandFieldWinsOverPromptArgs(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag:    "review={{REVIEW_COMMAND}}",
		ReviewCommand: "/field review",
		PromptArgs:    map[string]string{"REVIEW_COMMAND": "/from-prompt-arg"},
	}
	data := IssueData{Number: 1}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result != "review=/field review" {
		t.Fatalf("expected cfg.ReviewCommand to win over PromptArgs, got:\n%s", result)
	}
}

func TestRender_SetEmptyReviewCommandRendersEmpty(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag:       "review=[{{REVIEW_COMMAND}}]",
		ReviewCommand:    "",
		ReviewCommandSet: true,
		PromptArgs:       map[string]string{"REVIEW_COMMAND": "/from-prompt-arg"},
	}

	result, err := engine.Render(cfg, IssueData{Number: 1})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "review=[]" {
		t.Fatalf("a configured empty review command (blind review) must render empty, got:\n%s", result)
	}
}

func TestRender_EmptyValues(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "{{ISSUE_NUMBER}}|{{ISSUE_TITLE}}|{{ISSUE_BODY}}",
	}
	data := IssueData{
		Number: 0,
		Title:  "",
		Body:   "",
	}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := "0||"
	if result != want {
		t.Errorf("got: %q, want: %q", result, want)
	}
}

func TestRender_SpecialCharacters(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "{{ISSUE_TITLE}}\n{{ISSUE_BODY}}",
	}
	data := IssueData{
		Title: "<script>alert('xss')</script>",
		Body:  "Line 1\nLine 2\tTabbed\r\nWindows",
	}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := "<script>alert('xss')</script>\nLine 1\nLine 2\tTabbed\r\nWindows"
	if result != want {
		t.Errorf("got:\n%q\nwant:\n%q", result, want)
	}
}

func TestRender_MissingTemplateFlagReturnsError(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		TemplateFlag: "/nonexistent/template.md",
	}
	data := IssueData{Number: 1}

	_, err := engine.Render(cfg, data)
	if err == nil {
		t.Fatal("expected error for missing template file, got nil")
	}
	if !strings.Contains(err.Error(), "read template file") {
		t.Errorf("error should mention template file, got: %v", err)
	}
}

func TestMaterializePromptFile_EmptyPromptFileIsNoOp(t *testing.T) {
	cfg := RenderConfig{}
	err := MaterializePromptFile(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMaterializePromptFile_ExistingFileWithoutVersionSidecar_Overwritten(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, ".sandman", "prompt.md")
	versionPath := filepath.Join(dir, ".sandman", "state", ".prompt-version")
	if err := os.MkdirAll(filepath.Dir(promptPath), 0755); err != nil {
		t.Fatalf("create dir: %v", err)
	}
	existingContent := "existing content"
	if err := os.WriteFile(promptPath, []byte(existingContent), 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	cfg := RenderConfig{PromptFile: promptPath}

	err := MaterializePromptFile(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	data, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("file should still exist: %v", err)
	}
	if got := string(data); got != DefaultPrompt() {
		t.Fatalf("stale file (no version sidecar) should be overwritten\nwant:\n%s\ngot:\n%s", DefaultPrompt(), got)
	}

	versionData, err := os.ReadFile(versionPath)
	if err != nil {
		t.Fatalf("version sidecar not created: %v", err)
	}
	if got := string(versionData); got != promptVersion {
		t.Fatalf("version sidecar mismatch\nwant:\n%s\ngot:\n%s", promptVersion, got)
	}
}

func TestMaterializePromptFile_NoCreateWhenTemplateFlagSet(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, ".sandman", "prompt.md")
	cfg := RenderConfig{
		TemplateFlag: "/path/to/template.md",
		PromptFile:   promptPath,
	}

	err := MaterializePromptFile(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Stat(promptPath); err == nil {
		t.Fatal("file should not have been created when TemplateFlag is set")
	}
}

func TestMaterializePromptFile_NoCreateWhenPromptFlagSet(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, ".sandman", "prompt.md")
	cfg := RenderConfig{
		PromptFlag: "inline template",
		PromptFile: promptPath,
	}

	err := MaterializePromptFile(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Stat(promptPath); err == nil {
		t.Fatal("file should not have been created when PromptFlag is set")
	}
}

func TestMaterializePromptFile_CreatesMissingFile(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, ".sandman", "prompt.md")
	versionPath := filepath.Join(dir, ".sandman", "state", ".prompt-version")
	cfg := RenderConfig{PromptFile: promptPath}

	err := MaterializePromptFile(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	data, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("file not created: %v", err)
	}
	if got := string(data); got != DefaultPrompt() {
		t.Fatalf("content mismatch\nwant:\n%s\ngot:\n%s", DefaultPrompt(), got)
	}

	versionData, err := os.ReadFile(versionPath)
	if err != nil {
		t.Fatalf("version sidecar not created: %v", err)
	}
	if got := string(versionData); got != promptVersion {
		t.Fatalf("version sidecar mismatch\nwant:\n%s\ngot:\n%s", promptVersion, got)
	}
}

func TestMaterializePromptFile_ExistingFileWithMatchingVersion_Preserved(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, ".sandman", "prompt.md")
	versionPath := filepath.Join(dir, ".sandman", "state", ".prompt-version")
	if err := os.MkdirAll(filepath.Dir(promptPath), 0755); err != nil {
		t.Fatalf("create dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(versionPath), 0755); err != nil {
		t.Fatalf("create state dir: %v", err)
	}
	existingContent := "existing content"
	if err := os.WriteFile(promptPath, []byte(existingContent), 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.WriteFile(versionPath, []byte(promptVersion), 0644); err != nil {
		t.Fatalf("write version sidecar: %v", err)
	}

	cfg := RenderConfig{PromptFile: promptPath}

	err := MaterializePromptFile(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	data, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("file should still exist: %v", err)
	}
	if got := string(data); got != existingContent {
		t.Fatalf("matching version should preserve content\nwant:\n%s\ngot:\n%s", existingContent, got)
	}
}

func TestMaterializePromptFile_ExistingFileWithMismatchedVersion_Overwritten(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, ".sandman", "prompt.md")
	versionPath := filepath.Join(dir, ".sandman", "state", ".prompt-version")
	if err := os.MkdirAll(filepath.Dir(promptPath), 0755); err != nil {
		t.Fatalf("create dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(versionPath), 0755); err != nil {
		t.Fatalf("create state dir: %v", err)
	}
	existingContent := "existing content"
	if err := os.WriteFile(promptPath, []byte(existingContent), 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.WriteFile(versionPath, []byte("old-version-hash"), 0644); err != nil {
		t.Fatalf("write version sidecar: %v", err)
	}

	cfg := RenderConfig{PromptFile: promptPath}

	err := MaterializePromptFile(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	data, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("file should still exist: %v", err)
	}
	if got := string(data); got != DefaultPrompt() {
		t.Fatalf("mismatched version should overwrite\nwant:\n%s\ngot:\n%s", DefaultPrompt(), got)
	}

	versionData, err := os.ReadFile(versionPath)
	if err != nil {
		t.Fatalf("version sidecar should exist: %v", err)
	}
	if got := string(versionData); got != promptVersion {
		t.Fatalf("version sidecar should be updated\nwant:\n%s\ngot:\n%s", promptVersion, got)
	}
}

func TestMaterializePromptFile_PromptPathIsDirectory_Error(t *testing.T) {
	dir := t.TempDir()
	cfg := RenderConfig{PromptFile: dir}

	err := MaterializePromptFile(cfg)
	if err == nil {
		t.Fatal("expected error for directory prompt path")
	}
	if !strings.Contains(err.Error(), "directory") {
		t.Fatalf("expected directory error, got: %v", err)
	}
}

func TestRender_MissingPromptFileFallsBack(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFile: "/nonexistent/prompt.md",
	}
	data := IssueData{Number: 1, Title: "T"}

	result, err := engine.Render(cfg, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(result, "T") {
		t.Errorf("expected built-in fallback, got:\n%s", result)
	}
}

func TestDefaultPRReviewPrompt_EmbeddedTemplate(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}

	want := strings.TrimSpace(string(data))
	got := strings.TrimSpace(DefaultPRReviewPrompt())
	if got != want {
		t.Fatalf("default PR review prompt drifted\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestIsLegacyDefaultPRReviewPrompt(t *testing.T) {
	legacy := []byte("legacy generated review prompt")
	sum := sha256.Sum256(legacy)
	current := sha256.Sum256([]byte(DefaultPRReviewPrompt()))
	if reviewTemplates[0] != hex.EncodeToString(current[:]) {
		t.Fatal("prepend the current default SHA-256 to review-templates.sha256; retain older generations")
	}
	original := reviewTemplates
	reviewTemplates = append(reviewTemplates, hex.EncodeToString(sum[:]))
	t.Cleanup(func() { reviewTemplates = original })

	if !IsLegacyDefaultPRReviewPrompt(legacy) {
		t.Fatal("exact legacy prompt should be eligible for upgrade")
	}
	if IsLegacyDefaultPRReviewPrompt([]byte("user-edited review prompt")) {
		t.Fatal("user-edited prompt must not be eligible for upgrade")
	}
}

func TestDefaultQualityRules_EmbeddedTemplate(t *testing.T) {
	data, err := os.ReadFile("quality_rules.md")
	if err != nil {
		t.Fatalf("read quality rules template: %v", err)
	}

	want := strings.TrimSpace(string(data))
	got := strings.TrimSpace(DefaultQualityRules())
	if got != want {
		t.Fatalf("default quality rules drifted\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestDefaultQualityRules_ContainsConstructTagsAndMetrics pins the
// canonical phrasings introduced by issue #2332: construct tags replace
// the old `[all]`/`[OOP]` labels, cognitive and cyclomatic complexity
// appear with their default thresholds, the unavailable-rules verdict is
// pinned verbatim, and the obsolete Object Calisthenics numerics are
// gone.
func TestDefaultQualityRules_ContainsConstructTagsAndMetrics(t *testing.T) {
	body := DefaultQualityRules()

	for _, tag := range []string{"[control-flow]", "[functional]", "[OOP]", "[public-api]"} {
		if !strings.Contains(body, tag) {
			t.Errorf("quality rules template must contain construct tag %q (issue #2332)", tag)
		}
	}

	for _, phrase := range []string{
		"Cognitive complexity",
		"Cyclomatic complexity",
		"threshold **15**",
		"threshold **20**",
		"tool precedence",
		"Quality rules unavailable in this repository; no built-in quality-rule evaluation was applied.",
		"flag a class/module whose purpose cannot be stated in one short sentence without \"and\"",
		"flag conditionals only when an established, repeated contract is already present",
		"flag an override or public interface only with a concrete caller-visible contract violation",
		"flag a class implementing an interface whose methods it does not use",
		"flag a high-level module importing or constructing a concrete low-level dependency directly",
	} {
		if !strings.Contains(body, phrase) {
			t.Errorf("quality rules template must contain %q (issue #2332)", phrase)
		}
	}

	for _, forbidden := range []string{
		"[all]",
		"Applies to: [OOP]",
		"Object Calisthenics",
		"One level of indentation per method",
		"wrap all primitives",
		"One dot per line",
		"Don't abbreviate",
		"Keep entities small",
		"No classes with more than two instance variables",
		"No getters/setters/properties/public fields",
		"n / t",
		"0.75",
		"75%",
		"75 %",
		"three or more boolean operators",
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("quality rules template must not retain obsolete wording %q (issue #2332)", forbidden)
		}
	}
}

func TestDefaultPRReviewPrompt_ContainsRequiredKeys(t *testing.T) {
	prompt := DefaultPRReviewPrompt()
	for _, key := range []string{"{{PR_NUMBER}}", "{{PR_TITLE}}", "{{PR_BODY}}", "{{ACCEPTANCE_CRITERIA}}", "{{REVIEW_FOCUS}}", "{{RUN_DIR}}"} {
		if !strings.Contains(prompt, key) {
			t.Errorf("review prompt missing key %s", key)
		}
	}
	if strings.Contains(prompt, "<RUN_DIR>") {
		t.Error("review prompt must not contain literal `<RUN_DIR>` — use `{{RUN_DIR}}` so the renderer substitutes the actual path")
	}
	required := []string{
		"sandman-code-review",
		"pull-request review context",
		"supplied above and are authoritative",
		"decision.md",
		"atomically write",
		"Do not trigger, poll, fetch, post to, merge, commit to, push to, or remediate",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must retain canonical decision.md posting phrase %q", phrase)
		}
	}
}

func TestDefaultPRReviewPrompt_DelegatesPostingToDaemon(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	required := []string{
		"the surrounding workflow owns those actions",
		"posts the decision artifact",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must retain canonical daemon-redaction note phrase %q", phrase)
		}
	}
}

func TestDefaultPRReviewPrompt_EndsWithDecisionWrite(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	if !strings.Contains(prompt, "atomically write `{{RUN_DIR}}/decision.md` and exit") {
		t.Error("default PR review prompt must direct the daemon reviewer to write the decision artifact and exit")
	}
}

func TestDefaultPRReviewPrompt_ContainsOmitPreviousReviewProgressRule(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	required := []string{
		"**omit** the `## Previous review progress` section from the posted comment",
		"Do not render this section if there are no prior reviews",
		"Do not write a placeholder such as \"No previous reviews found.\"",
		"## Previous review progress — hard rule",
		"deterministic prior-review flag is `{{PRIOR_REVIEW_EXISTS}}`",
		"render **no heading, no placeholder, no default body**",
		"Treat `NO` as authoritative",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must retain canonical omit-previous-review-progress phrase %q", phrase)
		}
	}
}

func TestDefaultPRReviewPrompt_ForbidsDaemonSideOrchestration(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	for _, phrase := range []string{"gh pr view", "gh pr checks", "gh pr diff", "gh api", "git push", "gh pr comment"} {
		if strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must not direct daemon-side pull-request orchestration %q", phrase)
		}
	}
}

func TestDefaultPRReviewPrompt_ContainsQualityCheckSection(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	required := []string{
		"After applying the rules, **render a `## Quality check` section**",
		"`### Scope`",
		"`### Metrics`",
		"`### Findings`",
		"`### Tools used`",
		"focused — <one-line justification>",
		"mixed scope — <one-line justification>",
		"cross-cutting — <one-line justification>",
		"Quality rules unavailable in this repository; no built-in quality-rule evaluation was applied.",
		"Do not restate the threshold literal; refer to `.sandman/reviews/quality-rules.md`",
		"7. When you find an issue, cite the file and line range, quote the offending snippet, and describe the concrete fix.",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must retain canonical quality-check phrase %q (issue #2332)", phrase)
		}
	}

	buggyInstructional := []string{
		"0.75",
		"75%",
		"complexity signals, OC, SOLID",
		"all rules skipped — no language-tagged rules matched the diff",
		"Cite n/t, the ratio, the threshold verdict",
	}
	for _, phrase := range buggyInstructional {
		if strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must not retain obsolete quality-check wording %q (issue #2332)", phrase)
		}
	}
}

func TestDefaultPRReviewPrompt_ContainsDaemonRedactionNote(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	required := []string{
		"## Note",
		"the daemon redacts every `/sandman` substring",
		"case-insensitive",
		"Open review requests",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must retain canonical daemon-redaction note phrase %q", phrase)
		}
	}
}

func TestDefaultPRReviewPrompt_ForbidsImplementorReviewLoopSkill(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	for _, phrase := range []string{
		"Do not load `sandman-pr-review`",
		"implementor-side review loop",
	} {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must explicitly forbid sandman-pr-review via %q", phrase)
		}
	}
}

func TestDefaultPRReviewPrompt_DefinesReadOnlyReviewer(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	required := []string{
		"You are read-only.",
		"Report mergeability or CI problems as findings",
		"never fix the code, push, merge, post GitHub comments, or request another review",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must define the daemon reviewer as read-only via %q", phrase)
		}
	}
}

// TestReviewTemplateInventoryRecordsEveryCommittedGeneration pins #3124: every
// default review prompt that has shipped stays in review-templates.sha256, so a
// repository holding any of them keeps upgrading. Replacing the newest digest
// instead of adding one above it would silently drop a generation.
func TestReviewTemplateInventoryRecordsEveryCommittedGeneration(t *testing.T) {
	const template = "default_pr_review_prompt.md"
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", args...).Output()
		return string(out), err
	}
	shallow, err := git("rev-parse", "--is-shallow-repository")
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	if strings.TrimSpace(shallow) != "false" {
		t.Skip("shallow checkout: earlier generations are unavailable")
	}
	// First parent: the versions this branch shipped, not the drafts of merged branches.
	commits, err := git("log", "--first-parent", "--format=%H", "--", template)
	if err != nil {
		t.Fatalf("list committed generations: %v", err)
	}
	if len(strings.Fields(commits)) == 0 {
		t.Fatalf("a full checkout has no committed version of %s", template)
	}
	for _, commit := range strings.Fields(commits) {
		body, err := git("show", commit+":./"+template)
		if err != nil {
			t.Fatalf("read the generation committed in %s: %v", commit, err)
		}
		sum := sha256.Sum256([]byte(body))
		if digest := hex.EncodeToString(sum[:]); !slices.Contains(reviewTemplates, digest) {
			t.Errorf("the generation committed in %s is missing from review-templates.sha256: add %s", commit, digest)
		}
	}
}

// TestIsLegacyDefaultPRReviewPrompt_PriorDefaultIsUpgradeable pins the
// upgrade contract with a frozen earlier generation. Every generation in
// review-templates.sha256 stays upgradeable, so repositories that materialized
// any of them get the current default while user edits (any other bytes) are
// preserved, and this fixture never needs rotating. When the embedded default
// changes, prepend its new digest to the inventory:
// TestIsLegacyDefaultPRReviewPrompt fails until you do (#3124).
func TestIsLegacyDefaultPRReviewPrompt_PriorDefaultIsUpgradeable(t *testing.T) {
	frozen, err := os.ReadFile(filepath.Join("fixtures", "prior_default_pr_review_prompt.md"))
	if err != nil {
		t.Fatalf("read frozen prior default: %v", err)
	}
	if !IsLegacyDefaultPRReviewPrompt(frozen) {
		t.Fatal("frozen prior generated default must be eligible for upgrade to the current default")
	}
	if IsLegacyDefaultPRReviewPrompt([]byte(DefaultPRReviewPrompt())) {
		t.Fatal("current default must not be classified as legacy")
	}
	if IsLegacyDefaultPRReviewPrompt([]byte("user-edited review prompt")) {
		t.Fatal("user-edited prompt must not be eligible for upgrade")
	}
}

func TestDefaultPRReviewPrompt_DelegatesToCodeReviewSkill(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	if !strings.Contains(prompt, "Load `sandman-code-review` and use its pull-request review context") {
		t.Error("default PR review prompt must instruct the agent to load sandman-code-review")
	}
}

func TestDefaultPRReviewPrompt_ContainsAnalyzerContract(t *testing.T) {
	data, err := os.ReadFile("default_pr_review_prompt.md")
	if err != nil {
		t.Fatalf("read default PR review prompt template: %v", err)
	}
	prompt := string(data)

	for _, phrase := range []string{
		"# sandman analyzers:",
		"`command -v <tool>`",
		"`<tool> --version`",
		"`gocognit -over 0 -avg <dir>`",
		"`gocyclo -over 0 <dir>`",
		"`dotnet-crap analyze <dir>`",
		"`eslint --no-config-lookup --rule 'complexity: [warn, {max: 0}]' <dir>`",
		"`radon cc -s <dir>`",
		"`credo suggest`",
		"`flog <dir>`",
		"`cargo clippy -- -W clippy::cognitive_complexity`",
		"`pmd check -d <dir> -R \"category/java/design.xml/CyclomaticComplexity,category/java/design.xml/CognitiveComplexity\" -f text`",
		"Manual review of diff, no static analyzer configured for this PR.",
		"Do not invoke `mix credo`",
		"do not pass a project config to `eslint`",
		"quickstart.xml",
	} {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("default PR review prompt must contain analyzer-contract phrase %q", phrase)
		}
	}
}

func TestRenderReview_PreservesQualityCheckAndSkillDelegation(t *testing.T) {
	engine := &Engine{}
	data := PRData{
		Number:            17,
		Title:             "Revise quality rules",
		Body:              "Refs #2332.",
		ReviewFocus:       "",
		RunDir:            "/abs/path/to/worktree",
		PriorReviewExists: true,
	}
	result, err := engine.RenderReview(RenderConfig{}, data)
	if err != nil {
		t.Fatalf("render review prompt: %v", err)
	}

	for _, phrase := range []string{
		"sandman-code-review",
		"pull-request review context",
		"supplied above and are authoritative",
		"atomically write `/abs/path/to/worktree/decision.md` and exit",
		"`### Scope`",
		"`### Metrics`",
		"`### Findings`",
		"`### Tools used`",
	} {
		if !strings.Contains(result, phrase) {
			t.Errorf("rendered review prompt must contain %q", phrase)
		}
	}

	for _, forbidden := range []string{"gh pr view", "gh pr checks", "gh pr diff", "gh api", "git push", "gh pr comment"} {
		if strings.Contains(result, forbidden) {
			t.Errorf("rendered review prompt must not orchestrate the pull request with %q", forbidden)
		}
	}
}

func TestApplyPRSubstitutions(t *testing.T) {
	template := "PR #{{PR_NUMBER}}: {{PR_TITLE}}\n\n{{PR_BODY}}\n\nfocus: {{REVIEW_FOCUS}}"
	data := PRData{
		Number:      42,
		Title:       "Add review command",
		Body:        "Implements the one-shot review.",
		ReviewFocus: "focus on config",
	}

	got := ApplyPRSubstitutions(template, data)
	want := "PR #42: Add review command\n\nImplements the one-shot review.\n\nfocus: focus on config"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestApplyPRSubstitutions_RendersAcceptanceCriteria(t *testing.T) {
	got := ApplyPRSubstitutions("criteria={{ACCEPTANCE_CRITERIA}}", PRData{AcceptanceCriteria: "- [ ] review both contexts"})
	if got != "criteria=- [ ] review both contexts" {
		t.Errorf("got %q", got)
	}
}

func TestApplyPRSubstitutions_EmptyFocusBecomesEmpty(t *testing.T) {
	template := "PR #{{PR_NUMBER}} focus={{REVIEW_FOCUS}}"
	data := PRData{Number: 1, ReviewFocus: ""}

	got := ApplyPRSubstitutions(template, data)
	if got != "PR #1 focus=" {
		t.Errorf("expected empty focus to render as empty, got %q", got)
	}
}

func TestApplyPRSubstitutions_RunDirSubstituted(t *testing.T) {
	template := "RunDir: {{RUN_DIR}}"
	data := PRData{RunDir: "/abs/path/to/run"}

	got := ApplyPRSubstitutions(template, data)
	want := "RunDir: /abs/path/to/run"
	if got != want {
		t.Errorf("got: %q, want: %q", got, want)
	}
}

func TestApplyPRSubstitutions_DefaultReviewPromptHasNoRawRunDirToken(t *testing.T) {
	rendered := ApplyPRSubstitutions(DefaultPRReviewPrompt(), PRData{RunDir: "/abs/path/to/worktree"})
	if strings.Contains(rendered, "<RUN_DIR>") {
		t.Errorf("rendered review prompt must not contain literal `<RUN_DIR>` after substitution, got it in:\n%s", rendered)
	}
	if !strings.Contains(rendered, "/abs/path/to/worktree/decision.md") {
		t.Errorf("rendered review prompt must contain the substituted run dir path in decision.md instructions")
	}
}

func TestApplyPRSubstitutions_EmptyRunDirBecomesEmpty(t *testing.T) {
	template := "RunDir: {{RUN_DIR}}"
	data := PRData{RunDir: ""}

	got := ApplyPRSubstitutions(template, data)
	if got != "RunDir: " {
		t.Errorf("expected empty RunDir to render as empty, got %q", got)
	}
}

func TestRenderReview_BuiltInDefaultRendersPRData(t *testing.T) {
	engine := &Engine{}
	data := PRData{
		Number:      17,
		Title:       "Refactor daemon",
		Body:        "Splits the orchestrator.",
		ReviewFocus: "",
		RunDir:      "/abs/path/to/run",
	}

	result, err := engine.RenderReview(RenderConfig{}, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := DefaultPRReviewPrompt()
	want = strings.ReplaceAll(want, "{{PR_NUMBER}}", "17")
	want = strings.ReplaceAll(want, "{{PR_TITLE}}", "Refactor daemon")
	want = strings.ReplaceAll(want, "{{PR_BODY}}", "Splits the orchestrator.")
	want = strings.ReplaceAll(want, "{{ACCEPTANCE_CRITERIA}}", "")
	want = strings.ReplaceAll(want, "{{REVIEW_FOCUS}}", "")
	want = strings.ReplaceAll(want, "{{RUN_DIR}}", "/abs/path/to/run")
	// Issue #1892: zero-value PRData.PriorReviewExists is false -> "NO".
	want = strings.ReplaceAll(want, "{{PRIOR_REVIEW_EXISTS}}", "NO")
	want = strings.ReplaceAll(want, "{{PRIOR_REVIEW_CONTEXT}}", "")

	if result != want {
		t.Errorf("unexpected rendered review prompt\nwant:\n%s\ngot:\n%s", want, result)
	}
}

func TestRenderReview_PromptFlagOverridesDefault(t *testing.T) {
	engine := &Engine{}
	data := PRData{Number: 7, Title: "T", Body: "B", ReviewFocus: "F"}

	result, err := engine.RenderReview(RenderConfig{
		PromptFlag: "PR #{{PR_NUMBER}} focus={{REVIEW_FOCUS}}",
	}, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result != "PR #7 focus=F" {
		t.Errorf("expected prompt-flag override, got %q", result)
	}
}

func TestRenderReview_ReadsReviewPromptFile(t *testing.T) {
	engine := &Engine{}
	templatePath := filepath.Join(t.TempDir(), "review-prompt.md")
	custom := "# repo review prompt\nReview #{{PR_NUMBER}}: {{PR_TITLE}}\nFocus: {{REVIEW_FOCUS}}\n" + reviewContractLines
	if err := os.WriteFile(templatePath, []byte(custom), 0644); err != nil {
		t.Fatalf("write review prompt file: %v", err)
	}
	data := PRData{
		Number:      42,
		Title:       "Render the project review prompt",
		ReviewFocus: "focus on prompt",
	}

	result, err := engine.RenderReview(RenderConfig{ReviewPromptFile: templatePath}, data)
	if err != nil {
		t.Fatalf("render review prompt: %v", err)
	}

	for _, want := range []string{
		"# repo review prompt",
		"Review #42: Render the project review prompt",
		"Focus: focus on prompt",
	} {
		if !strings.Contains(result, want) {
			t.Errorf("rendered review prompt must contain %q, got:\n%s", want, result)
		}
	}
}

func TestRenderReview_EmptyReviewPromptFileFallsBackToDefault(t *testing.T) {
	engine := &Engine{}
	templatePath := filepath.Join(t.TempDir(), "review-prompt.md")
	if err := os.WriteFile(templatePath, []byte("  \n\t\n"), 0644); err != nil {
		t.Fatalf("write review prompt file: %v", err)
	}
	data := PRData{Number: 1, Title: "T"}

	result, err := engine.RenderReview(RenderConfig{ReviewPromptFile: templatePath}, data)
	if err != nil {
		t.Fatalf("render review prompt: %v", err)
	}
	if !strings.Contains(result, "sandman-code-review") {
		t.Errorf("empty persisted prompt must fall back to the built-in default, got:\n%s", result)
	}
}

func TestRenderReview_UnknownKeyInReviewPromptFileReturnsError(t *testing.T) {
	engine := &Engine{}
	templatePath := filepath.Join(t.TempDir(), "review-prompt.md")
	custom := "PR #{{PR_NUMBER}} unknown={{UNKNOWN}}" + reviewContractLines
	if err := os.WriteFile(templatePath, []byte(custom), 0644); err != nil {
		t.Fatalf("write review prompt file: %v", err)
	}
	data := PRData{Number: 1}

	_, err := engine.RenderReview(RenderConfig{ReviewPromptFile: templatePath}, data)
	if err == nil {
		t.Fatal("expected error for missing key in persisted review prompt")
	}
	if !strings.Contains(err.Error(), "UNKNOWN") {
		t.Errorf("error should mention missing key, got: %v", err)
	}
}

func TestRenderReview_MissingReviewPromptFileFallsBackToDefault(t *testing.T) {
	engine := &Engine{}
	data := PRData{Number: 1, Title: "T"}

	result, err := engine.RenderReview(RenderConfig{ReviewPromptFile: filepath.Join(t.TempDir(), "does-not-exist.md")}, data)
	if err != nil {
		t.Fatalf("render review prompt: %v", err)
	}
	if !strings.Contains(result, "sandman-code-review") {
		t.Errorf("missing persisted prompt must fall back to the built-in default, got:\n%s", result)
	}
}

func TestRenderReview_PromptFlagOverridesReviewPromptFile(t *testing.T) {
	engine := &Engine{}
	templatePath := filepath.Join(t.TempDir(), "review-prompt.md")
	if err := os.WriteFile(templatePath, []byte("PR #{{PR_NUMBER}} from-file"), 0644); err != nil {
		t.Fatalf("write review prompt file: %v", err)
	}
	data := PRData{Number: 7, Title: "T", Body: "B", ReviewFocus: "F"}

	result, err := engine.RenderReview(RenderConfig{
		PromptFlag:       "PR #{{PR_NUMBER}} focus={{REVIEW_FOCUS}}",
		ReviewPromptFile: templatePath,
	}, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "PR #7 focus=F" {
		t.Errorf("PromptFlag must override the persisted review prompt, got %q", result)
	}
}

func TestRenderReview_MissingKeyReturnsError(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "PR #{{PR_NUMBER}} unknown={{UNKNOWN}}",
	}
	data := PRData{Number: 1}

	_, err := engine.RenderReview(cfg, data)
	if err == nil {
		t.Fatal("expected error for missing key")
	}
	if !strings.Contains(err.Error(), "UNKNOWN") {
		t.Errorf("error should mention missing key, got: %v", err)
	}
}

func TestRenderReview_DoesNotConsumeIssueKeys(t *testing.T) {
	engine := &Engine{}
	// Use a template that mentions issue keys. The PR review path must not
	// attempt to substitute ISSUE_NUMBER, so this is expected to fail.
	cfg := RenderConfig{
		PromptFlag: "issue={{ISSUE_NUMBER}} pr={{PR_NUMBER}}",
	}
	data := PRData{Number: 1}

	_, err := engine.RenderReview(cfg, data)
	if err == nil {
		t.Fatal("expected error because ISSUE_NUMBER is not substituted by the review path")
	}
	if !strings.Contains(err.Error(), "ISSUE_NUMBER") {
		t.Errorf("error should mention ISSUE_NUMBER, got: %v", err)
	}
}

func TestRender_IssuePathDoesNotConsumePRKeys(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "pr={{PR_NUMBER}} issue={{ISSUE_NUMBER}}",
	}
	data := IssueData{Number: 5}

	_, err := engine.Render(cfg, data)
	if err == nil {
		t.Fatal("expected error because PR_NUMBER is not substituted by the issue path")
	}
	if !strings.Contains(err.Error(), "PR_NUMBER") {
		t.Errorf("error should mention PR_NUMBER, got: %v", err)
	}
}

func TestApplyPRSubstitutions_PriorReviewExistsTrueRendersYES(t *testing.T) {
	template := "PRIOR_REVIEW_EXISTS={{PRIOR_REVIEW_EXISTS}}"
	data := PRData{PriorReviewExists: true}

	got := ApplyPRSubstitutions(template, data)
	if got != "PRIOR_REVIEW_EXISTS=YES" {
		t.Errorf("got %q, want %q", got, "PRIOR_REVIEW_EXISTS=YES")
	}
}

func TestApplyPRSubstitutions_PriorReviewExistsFalseRendersNO(t *testing.T) {
	template := "PRIOR_REVIEW_EXISTS={{PRIOR_REVIEW_EXISTS}}"
	data := PRData{PriorReviewExists: false}

	got := ApplyPRSubstitutions(template, data)
	if got != "PRIOR_REVIEW_EXISTS=NO" {
		t.Errorf("got %q, want %q", got, "PRIOR_REVIEW_EXISTS=NO")
	}
}

func TestApplyPRSubstitutions_RendersAuthoritativePriorReviewContext(t *testing.T) {
	template := "prior={{PRIOR_REVIEW_CONTEXT}}"
	data := PRData{PriorReviewContext: "## Authoritative prior review entries\n\n- prior finding: add coverage"}

	got := ApplyPRSubstitutions(template, data)
	want := "prior=## Authoritative prior review entries\n\n- prior finding: add coverage"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestDefaultPRReviewPrompt_ContainsPriorReviewExistsKey(t *testing.T) {
	prompt := DefaultPRReviewPrompt()
	if !strings.Contains(prompt, "{{PRIOR_REVIEW_EXISTS}}") {
		t.Errorf("review prompt must include {{PRIOR_REVIEW_EXISTS}} placeholder (issue #1892)")
	}
}

// TestApplyPRSubstitutions_NeutralisesBodyPlaceholdersInTitle is the
// regression test for issue #2023: a PR whose title contains a
// literal {{KEY}} substring (e.g. "docs: prompt template keys — add
// {{CANDIDATE_ISSUES}} and {{MAX_COUNT}}") must not produce an
// unfilled-key false positive. The title substring is escaped to
// &#123;&#123;...&#125;&#125; so the unfilled-key check cannot match
// it, while the visible text is preserved for the review agent.
func TestApplyPRSubstitutions_NeutralisesBodyPlaceholdersInTitle(t *testing.T) {
	template := "#{{PR_NUMBER}} {{PR_TITLE}}"
	data := PRData{
		Number: 2011,
		Title:  "docs: prompt template keys — add {{CANDIDATE_ISSUES}} and {{MAX_COUNT}}",
	}

	got := ApplyPRSubstitutions(template, data)
	if strings.Contains(got, "{{CANDIDATE_ISSUES}}") || strings.Contains(got, "{{MAX_COUNT}}") {
		t.Fatalf("title {{...}} placeholders must be neutralised, got:\n%s", got)
	}
	if !strings.Contains(got, "&#123;&#123;CANDIDATE_ISSUES&#125;&#125;") {
		t.Errorf("expected neutralised {{CANDIDATE_ISSUES}} in output, got:\n%s", got)
	}
	if !strings.Contains(got, "&#123;&#123;MAX_COUNT&#125;&#125;") {
		t.Errorf("expected neutralised {{MAX_COUNT}} in output, got:\n%s", got)
	}
}

// TestApplyPRSubstitutions_NeutralisesBodyPlaceholdersInBody covers
// the body-inert rule for the PR body as well as the title.
func TestApplyPRSubstitutions_NeutralisesBodyPlaceholdersInBody(t *testing.T) {
	template := "body={{PR_BODY}}"
	data := PRData{
		Number: 1,
		Body:   "This PR documents {{NEW_KEY}} and {{OTHER_KEY}} placeholders.",
	}

	got := ApplyPRSubstitutions(template, data)
	if strings.Contains(got, "{{NEW_KEY}}") || strings.Contains(got, "{{OTHER_KEY}}") {
		t.Fatalf("body {{...}} placeholders must be neutralised, got:\n%s", got)
	}
	if !strings.Contains(got, "&#123;&#123;NEW_KEY&#125;&#125;") {
		t.Errorf("expected neutralised {{NEW_KEY}} in output, got:\n%s", got)
	}
}

// TestApplyPRSubstitutions_NeutralisesBodyPlaceholdersInFocus covers
// the same rule for the operator-supplied review focus string.
func TestApplyPRSubstitutions_NeutralisesBodyPlaceholdersInFocus(t *testing.T) {
	template := "focus={{REVIEW_FOCUS}}"
	data := PRData{
		ReviewFocus: "audit the {{FOO}} path",
	}

	got := ApplyPRSubstitutions(template, data)
	if strings.Contains(got, "{{FOO}}") {
		t.Fatalf("focus {{...}} placeholders must be neutralised, got:\n%s", got)
	}
	if !strings.Contains(got, "&#123;&#123;FOO&#125;&#125;") {
		t.Errorf("expected neutralised {{FOO}} in output, got:\n%s", got)
	}
}

// TestRenderReview_AcceptsLiteralPlaceholdersInPRTitle is the
// end-to-end regression test for issue #2023. PR 2011 (the case that
// surfaced the bug) carries a title that includes literal
// {{CANDIDATE_ISSUES}} and {{MAX_COUNT}} — RenderReview must not
// return a "missing substitution keys" error for that PR.
func TestRenderReview_AcceptsLiteralPlaceholdersInPRTitle(t *testing.T) {
	engine := &Engine{}
	data := PRData{
		Number: 2011,
		Title:  "docs: prompt template keys — add {{CANDIDATE_ISSUES}} and {{MAX_COUNT}}",
		Body:   "Fixes #1992",
	}

	result, err := engine.RenderReview(RenderConfig{}, data)
	if err != nil {
		t.Fatalf("RenderReview returned an error for a PR with literal {{...}} in title: %v", err)
	}
	// The title's literal placeholders must still appear (in
	// neutralised form) so the review agent can read them.
	if !strings.Contains(result, "&#123;&#123;CANDIDATE_ISSUES&#125;&#125;") {
		t.Errorf("expected neutralised {{CANDIDATE_ISSUES}} in rendered review prompt, got:\n%s", result)
	}
	if !strings.Contains(result, "&#123;&#123;MAX_COUNT&#125;&#125;") {
		t.Errorf("expected neutralised {{MAX_COUNT}} in rendered review prompt, got:\n%s", result)
	}
}

// TestRenderReview_StillErrorsOnUnknownTemplateKey guards the
// pre-existing typo-detection contract: a real {{UNKNOWN}} in the
// template (not in the title/body) must still produce the
// "missing substitution keys" error so a misspelt key is not silently
// swallowed by the new neutralisation rule.
func TestRenderReview_StillErrorsOnUnknownTemplateKey(t *testing.T) {
	engine := &Engine{}
	cfg := RenderConfig{
		PromptFlag: "PR #{{PR_NUMBER}} unknown={{NOPE}}",
	}
	data := PRData{Number: 1, Title: "Plain title"}

	_, err := engine.RenderReview(cfg, data)
	if err == nil {
		t.Fatal("expected error for unknown template key")
	}
	if !strings.Contains(err.Error(), "NOPE") {
		t.Errorf("error should mention NOPE, got: %v", err)
	}
}

// reviewContractLines carries every ReviewPromptContract element, as a
// customized review prompt must.
const reviewContractLines = "\nLoad `sandman-code-review`. Criteria: {{ACCEPTANCE_CRITERIA}} Prior: {{PRIOR_REVIEW_EXISTS}} {{PRIOR_REVIEW_CONTEXT}} Decision: {{RUN_DIR}}/decision.md\n"

func TestRenderReview_RefusesACustomizationWithoutTheReviewContract(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-prompt.md")
	// The section order of the stale customization that #3124 found in
	// production: no acceptance criteria, no history and no skill.
	stale := "# PR Review\nReview pull request #{{PR_NUMBER}}: {{PR_TITLE}}\n{{PR_BODY}}\nThe flag is `{{PRIOR_REVIEW_EXISTS}}`.\nWrite {{RUN_DIR}}/decision.md.\n"
	if err := os.WriteFile(path, []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := (&Engine{}).RenderReview(RenderConfig{ReviewPromptFile: path}, PRData{Number: 1})
	var incompatible *IncompatibleReviewPromptError
	if !errors.As(err, &incompatible) {
		t.Fatalf("RenderReview() error = %v, want IncompatibleReviewPromptError", err)
	}
	want := []string{"{{ACCEPTANCE_CRITERIA}}", "{{PRIOR_REVIEW_CONTEXT}}", "sandman-code-review"}
	if incompatible.Path != path || !reflect.DeepEqual(incompatible.Missing, want) {
		t.Fatalf("error = %+v, want path %s missing %q", incompatible, path, want)
	}
	for _, text := range append(want, path, "sandman init") {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("error %q must mention %q", err, text)
		}
	}
	// An explicit prompt is the caller's own text and is not checked.
	if _, err := (&Engine{}).RenderReview(RenderConfig{PromptFlag: stale}, PRData{Number: 1}); err != nil {
		t.Fatalf("prompt flag render: %v", err)
	}
}

func TestRenderReview_UpgradesAnEarlierGenerationInMemory(t *testing.T) {
	frozen, err := os.ReadFile(filepath.Join("fixtures", "prior_default_pr_review_prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "review-prompt.md")
	if err := os.WriteFile(path, frozen, 0o644); err != nil {
		t.Fatal(err)
	}
	data := PRData{Number: 3, Title: "T", AcceptanceCriteria: "Criteria", RunDir: "/run"}
	got, err := (&Engine{}).RenderReview(RenderConfig{ReviewPromptFile: path}, data)
	if err != nil {
		t.Fatal(err)
	}
	want, err := (&Engine{}).RenderReview(RenderConfig{}, data)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatal("an unedited earlier generation must render as the current default")
	}
}

func TestReviewPromptOrigin(t *testing.T) {
	frozen, err := os.ReadFile(filepath.Join("fixtures", "prior_default_pr_review_prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"current default", []byte(DefaultPRReviewPrompt()), ReviewPromptDefault},
		{"earlier generation", frozen, ReviewPromptGenerated},
		{"edited earlier generation", append(frozen, "\nLocal edit.\n"...), ReviewPromptCustomized},
	} {
		if got := ReviewPromptOrigin(tc.data); got != tc.want {
			t.Errorf("%s: ReviewPromptOrigin() = %q, want %q", tc.name, got, tc.want)
		}
	}
	if gaps := ReviewPromptGaps(DefaultPRReviewPrompt()); len(gaps) != 0 {
		t.Fatalf("the default review prompt lacks %q", gaps)
	}
}
