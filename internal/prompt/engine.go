package prompt

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/skill"
)

//go:embed default-task-prompt.md
var defaultPrompt string

//go:embed default_pr_review_prompt.md
var defaultPRReviewPrompt string

//go:embed quality_rules.md
var defaultQualityRules string

//go:embed badge_prompt.md
var badgePrompt string

// promptVersion is the hex-encoded SHA-256 digest of the embedded
// default-task-prompt.md. When the embedded template changes between sandman
// versions the digest changes, signalling that MaterializePromptFile should
// overwrite the project's .sandman/prompt.md.
var promptVersion string

// promptVersionFile is the sidecar file that records the version of the
// materialized prompt template under .sandman/state/. It is interpreted
// relative to filepath.Dir(cfg.PromptFile), which resolves to
// <repo>/.sandman when cfg.PromptFile ends in .sandman/prompt.md.
const promptVersionFile = "state/.prompt-version"

// reviewTemplates is the inventory of built-in review prompt generations,
// newest first. It ships with the blind reviewer so both renderers recognise
// the same generations: the first digest is the current default and every
// later digest is an earlier default that is upgraded in place.
var reviewTemplates = skill.ReviewTemplateDigests()

// ReviewPromptContract lists what every review prompt template must contain
// for the reviewer to receive Sandman's review contract: the authoritative
// acceptance criteria, the prior-review flag and history, the decision
// destination, and the instruction to load the code-review skill, which owns
// the review procedure and the architectural escalation policy.
var ReviewPromptContract = []string{
	"{{ACCEPTANCE_CRITERIA}}",
	"{{PRIOR_REVIEW_EXISTS}}",
	"{{PRIOR_REVIEW_CONTEXT}}",
	"{{RUN_DIR}}",
	"sandman-code-review",
}

// Review prompt origins reported by ReviewPromptOrigin.
const (
	ReviewPromptDefault    = "default"
	ReviewPromptGenerated  = "generated"
	ReviewPromptCustomized = "customized"
)

func init() {
	sum := sha256.Sum256([]byte(defaultPrompt))
	promptVersion = hex.EncodeToString(sum[:])
}

// DefaultPrompt returns Sandman's canonical prompt template.
func DefaultPrompt() string { return defaultPrompt }

// DefaultPRReviewPrompt returns the built-in prompt template used by
// `sandman review` daemon.
func DefaultPRReviewPrompt() string { return defaultPRReviewPrompt }

// IsLegacyDefaultPRReviewPrompt reports whether data is an earlier generated
// review prompt, unedited, and can therefore be upgraded without overwriting
// user edits.
func IsLegacyDefaultPRReviewPrompt(data []byte) bool {
	return ReviewPromptOrigin(data) == ReviewPromptGenerated
}

// ReviewPromptOrigin classifies a review prompt template as the current
// default, an unedited earlier default, or a customization.
func ReviewPromptOrigin(data []byte) string {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	switch {
	case len(reviewTemplates) > 0 && digest == reviewTemplates[0]:
		return ReviewPromptDefault
	case len(reviewTemplates) > 1 && slices.Contains(reviewTemplates[1:], digest):
		return ReviewPromptGenerated
	}
	return ReviewPromptCustomized
}

// ReviewPromptGaps returns the ReviewPromptContract elements template lacks.
func ReviewPromptGaps(template string) []string {
	var missing []string
	for _, element := range ReviewPromptContract {
		if !strings.Contains(template, element) {
			missing = append(missing, element)
		}
	}
	return missing
}

// IncompatibleReviewPromptError reports a customized review prompt template
// that would withhold part of the review contract from the reviewer. Sandman
// refuses to render it instead of silently reviewing without that context.
type IncompatibleReviewPromptError struct {
	Path    string
	Missing []string
}

func (e *IncompatibleReviewPromptError) Error() string {
	// The remedy comes before the path: console summaries are truncated.
	return fmt.Sprintf("incompatible review prompt (missing %s; delete it and run `sandman init` to restore the current template, or add them to the customization): %s",
		strings.Join(e.Missing, ", "), e.Path)
}

// DefaultQualityRules returns the built-in PR review quality rules template.
// The rules are embedded at compile time and materialised alongside the
// review prompt so the reviewer can read them at runtime.
func DefaultQualityRules() string { return defaultQualityRules }

// DefaultBadgePrompt returns the built-in prompt template used by the
// post-batch badge-suggestion hook.
func DefaultBadgePrompt() string { return badgePrompt }

var keyPattern = regexp.MustCompile(`\{\{[^{}]+\}\}`)

// issueMapping composes the operator-controlled substitution values for
// the issue keys. ISSUE_BODY is intentionally NOT included here — the
// body is passed as a separate argument to Renderer.Render so the
// body-inert rule applies.
func issueMapping(data IssueData) map[string]string {
	return map[string]string{
		"ISSUE_NUMBER":  fmt.Sprintf("%d", data.Number),
		"ISSUE_TITLE":   data.Title,
		"SOURCE_BRANCH": data.SourceBranch,
		"BASE_BRANCH":   data.BaseBranch,
		"BRANCH":        data.SourceBranch,
	}
}

// configMapping composes the operator-controlled substitution values for
// the render-config keys. REVIEW_COMMAND resolution preserves the
// historical precedence: cfg.ReviewCommand (including a configured empty
// command, cfg.ReviewCommandSet) wins over PromptArgs["REVIEW_COMMAND"] wins
// over config.DefaultReviewCommand.
// The other keys come straight from cfg.
func configMapping(cfg RenderConfig) map[string]string {
	mapping := map[string]string{
		"REVIEW_COMMAND": config.DefaultReviewCommand,
		"REVIEW_TIMEOUT": strconv.Itoa(config.DefaultReviewTimeout),
	}
	for k, v := range cfg.PromptArgs {
		if k == "REVIEW_COMMAND" || k == "REVIEW_TIMEOUT" {
			continue
		}
		mapping[k] = v
	}
	if v, ok := cfg.PromptArgs["REVIEW_COMMAND"]; ok {
		mapping["REVIEW_COMMAND"] = v
	}
	if reviewCommand := strings.TrimSpace(cfg.ReviewCommand); reviewCommand != "" || cfg.ReviewCommandSet {
		// A configured command wins, even when empty: an empty configured
		// command selects blind review and renders as an empty value.
		mapping["REVIEW_COMMAND"] = reviewCommand
	}
	if cfg.ReviewTimeout > 0 {
		mapping["REVIEW_TIMEOUT"] = strconv.Itoa(cfg.ReviewTimeout)
	}
	return mapping
}

func loadTemplate(cfg RenderConfig) (string, error) {
	template := defaultPrompt
	if cfg.PromptFlag != "" {
		template = cfg.PromptFlag
	} else if cfg.TemplateFlag != "" {
		content, err := os.ReadFile(cfg.TemplateFlag)
		if err != nil {
			return "", fmt.Errorf("read template file: %w", err)
		}
		template = string(content)
	} else if cfg.PromptFile != "" {
		content, err := os.ReadFile(cfg.PromptFile)
		if err == nil {
			template = string(content)
		}
		// Missing prompt file silently falls back to default — .sandman/prompt.md is optional.
	}
	return template, nil
}

// ApplySubstitutions renders non-issue placeholders in a prompt template.
// It is a thin wrapper that builds the operator mapping from cfg and
// runs it against the template. The portal/selection/run call sites
// that pre-compute a prompt for issue-selection detection have no issue
// body on this path; the body-inert rule does not apply. The wrapper
// preserves the historical "always return the partial result" contract
// so callers can still detect unfilled placeholders in the returned
// string, even though Renderer.Render returns "" on missing keys.
func ApplySubstitutions(template string, cfg RenderConfig) string {
	intermediate := template
	for k, v := range configMapping(cfg) {
		intermediate = strings.ReplaceAll(intermediate, "{{"+k+"}}", v)
	}
	return intermediate
}

// ApplyPRSubstitutions renders {{PR_NUMBER}}, {{PR_TITLE}}, {{PR_BODY}},
// {{REVIEW_FOCUS}}, {{RUN_DIR}}, and {{PRIOR_REVIEW_EXISTS}} in a review
// prompt template. The substitution set is deliberately separate from
// ApplySubstitutions so the issue-running render path does not consume PR
// keys and so the review path stays decoupled from the issue metadata
// shape.
//
// {{PRIOR_REVIEW_EXISTS}} renders to the literal token "YES" or "NO"
// (issue #1892). The prompt's `## Previous review progress — hard rule`
// block reads the token verbatim and treats NO as authoritative — when
// NO is rendered the review agent must omit the conditional section
// entirely.
//
// Body-inert rule (issue #2023): PR title, PR body, and review focus
// arrive from outside the operator trust boundary. Their {{ and }}
// substrings are neutralised via NeutraliseBodyPlaceholders before
// substitution so a PR that legitimately documents another placeholder
// (e.g. "docs: prompt template keys — add {{CANDIDATE_ISSUES}} and
// {{MAX_COUNT}}") does not produce a false-positive "missing
// substitution keys" error from the unfilled-key check that follows.
func ApplyPRSubstitutions(template string, data PRData) string {
	result := template
	result = strings.ReplaceAll(result, "{{PR_NUMBER}}", fmt.Sprintf("%d", data.Number))
	result = strings.ReplaceAll(result, "{{PR_TITLE}}", NeutraliseBodyPlaceholders(data.Title))
	result = strings.ReplaceAll(result, "{{PR_BODY}}", NeutraliseBodyPlaceholders(data.Body))
	result = strings.ReplaceAll(result, "{{ACCEPTANCE_CRITERIA}}", NeutraliseBodyPlaceholders(data.AcceptanceCriteria))
	result = strings.ReplaceAll(result, "{{REVIEW_FOCUS}}", NeutraliseBodyPlaceholders(data.ReviewFocus))
	result = strings.ReplaceAll(result, "{{RUN_DIR}}", data.RunDir)
	result = strings.ReplaceAll(result, "{{PRIOR_REVIEW_EXISTS}}", priorReviewExistsToken(data.PriorReviewExists))
	result = strings.ReplaceAll(result, "{{PRIOR_REVIEW_CONTEXT}}", NeutraliseBodyPlaceholders(data.PriorReviewContext))
	return result
}

// priorReviewExistsToken renders the deterministic YES/NO token used by
// the review prompt to gate the `## Previous review progress` section
// (issue #1892). YES means at least one prior review exists (after the
// IsReviewRequest filter); NO means none exist.
func priorReviewExistsToken(exists bool) string {
	if exists {
		return "YES"
	}
	return "NO"
}

// Engine renders prompt templates with issue metadata.
type Engine struct{}

// Render produces a prompt string from a template. It is a thin wrapper
// over Renderer.Render that composes the operator mapping from
// IssueData and RenderConfig and returns the renderer's error string
// unchanged so the historical "missing substitution keys" contract is
// preserved.
func (e *Engine) Render(cfg RenderConfig, data IssueData) (string, error) {
	return e.render(cfg, data, "")
}

// RenderMarked renders a Task like Render, marking the template's structure
// with nonce so that compaction can tell it from what the agent adds later.
func (e *Engine) RenderMarked(cfg RenderConfig, data IssueData, nonce string) (string, error) {
	return e.render(cfg, data, nonce)
}

func (e *Engine) render(cfg RenderConfig, data IssueData, nonce string) (string, error) {
	template, err := loadTemplate(cfg)
	if err != nil {
		return "", err
	}

	if nonce != "" {
		template = markTemplate(template, nonce)
	}

	mapping := issueMapping(data)
	for k, v := range configMapping(cfg) {
		mapping[k] = v
	}

	result, _, err := (&Renderer{}).Render(template, data.Body, mapping)
	return result, err
}

// RenderReview produces a review prompt string. The template is taken from
// cfg (PromptFlag overrides the embedded default; TemplateFlag reads a file;
// ReviewPromptFile reads the project's live review-prompt.md template); PR
// substitutions are then applied. The issue-running render path never sees
// these keys.
func (e *Engine) RenderReview(cfg RenderConfig, data PRData) (string, error) {
	template := defaultPRReviewPrompt
	source := ""
	switch {
	case strings.TrimSpace(cfg.PromptFlag) != "":
		template = cfg.PromptFlag
	case strings.TrimSpace(cfg.TemplateFlag) != "":
		content, err := os.ReadFile(cfg.TemplateFlag)
		if err != nil {
			return "", fmt.Errorf("read template file: %w", err)
		}
		template, source = string(content), cfg.TemplateFlag
	case cfg.ReviewPromptFile != "":
		content, err := os.ReadFile(cfg.ReviewPromptFile)
		if err == nil {
			template, source = string(content), cfg.ReviewPromptFile
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("read review prompt file: %w", err)
		}
	}
	// A missing or empty/whitespace-only persisted template falls back to
	// the embedded default so a user can never launch an empty or partial
	// review request. Missing files are materialised by the daemon's
	// initPromptTemplate before rendering (issue #2501).
	if strings.TrimSpace(template) == "" {
		template, source = defaultPRReviewPrompt, ""
	}
	if source != "" {
		// An unedited earlier default renders as the current one, and a
		// customization must still carry the whole review contract: a stale
		// template silently dropped the acceptance criteria, the prior-review
		// history and the skill instruction (#3124).
		if IsLegacyDefaultPRReviewPrompt([]byte(template)) {
			template = defaultPRReviewPrompt
		} else if missing := ReviewPromptGaps(template); len(missing) > 0 {
			return "", &IncompatibleReviewPromptError{Path: source, Missing: missing}
		}
	}
	result := ApplyPRSubstitutions(template, data)

	if unmatched := keyPattern.FindAllString(result, -1); len(unmatched) > 0 {
		return "", fmt.Errorf("missing substitution keys: %s", strings.Join(unmatched, ", "))
	}

	return result, nil
}

// MaterializePromptFile creates the project prompt template when no
// prompt/template override is active. If the template already exists it is
// overwritten when the embedded default-task-prompt.md has changed since the last
// materialization (detected via a version sidecar).
func MaterializePromptFile(cfg RenderConfig) error {
	if cfg.PromptFlag != "" || cfg.TemplateFlag != "" {
		return nil
	}
	if cfg.PromptFile == "" {
		return nil
	}
	dir := filepath.Dir(cfg.PromptFile)
	versionPath := filepath.Join(dir, promptVersionFile)

	needsWrite := true
	if info, err := os.Stat(cfg.PromptFile); err == nil {
		if info.IsDir() {
			return fmt.Errorf("prompt path is a directory: %s", cfg.PromptFile)
		}
		if versionData, err := os.ReadFile(versionPath); err == nil {
			needsWrite = string(versionData) != promptVersion
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("check prompt file: %w", err)
	}

	if !needsWrite {
		return nil
	}

	if err := atomicfs.WriteAtomic(cfg.PromptFile, []byte(DefaultPrompt()), 0644); err != nil {
		return fmt.Errorf("write prompt file: %w", err)
	}
	return atomicfs.WriteAtomic(versionPath, []byte(promptVersion), 0644)
}

// Ensure Engine implements IssueRenderer.
var _ IssueRenderer = (*Engine)(nil)
