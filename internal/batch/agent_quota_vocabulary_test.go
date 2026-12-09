package batch

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/agentquota"
)

var builtInQuotaPresets = []string{"opencode", "opencode-v2", "claude"}

func shippedQuotaVocabulary(t *testing.T) agentquota.Vocabulary {
	t.Helper()
	vocabulary, err := agentquota.Parse("default", []byte(agentquota.DefaultMarkdown()))
	if err != nil {
		t.Fatalf("parse shipped default: %v", err)
	}
	return vocabulary
}

// quotaTerminalError renders text as the preset's raw terminal error, the
// stream the agent CLI writes before Sandman parses it.
func quotaTerminalError(t *testing.T, preset, text string) string {
	t.Helper()
	var record map[string]any
	switch preset {
	case "claude":
		record = map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": text}
	default:
		record = map[string]any{"type": "error", "sessionID": "ses_quota", "error": map[string]any{"name": "APIError", "data": map[string]any{"message": text}}}
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

// classifiesUsageLimit runs raw agent stdout through the strategy's own
// parsers and usage-limit rule the way an AgentRun launch does, and reports
// whether the launch would be classified as a usage limit.
func classifiesUsageLimit(t *testing.T, strategy agentStrategy, quota agentquota.Vocabulary, raw string) bool {
	t.Helper()
	stdout, stderr := strategy.NewOutputParsers(io.Discard, quota)
	rendered := raw
	if stdout != nil {
		var out bytes.Buffer
		stdout.setDestination(&out)
		stderr.setDestination(io.Discard)
		if _, err := io.WriteString(stdout, raw); err != nil {
			t.Fatalf("write stream: %v", err)
		}
		if err := stdout.Flush(); err != nil {
			t.Fatalf("flush stream: %v", err)
		}
		rendered = out.String()
	}
	triggered := parsersReachedUsageLimit(stdout, stderr)
	for _, rule := range []func(string) bool{strategy.UsageLimitRule(quota), strategy.UsageLimitRecordRule(quota)} {
		if rule == nil {
			continue
		}
		detector := newUsageLimitDetector(rule)
		_, _ = detector.Write([]byte(rendered))
		_, _ = detector.Write([]byte(raw))
		detector.Flush()
		triggered = triggered || detector.Triggered()
	}
	return triggered
}

func TestEveryShippedQuotaPhraseTriggersEveryBuiltInPreset(t *testing.T) {
	quota := shippedQuotaVocabulary(t)
	if len(quota.Phrases()) == 0 {
		t.Fatal("shipped default has no phrases")
	}
	for _, phrase := range quota.Phrases() {
		for _, preset := range builtInQuotaPresets {
			t.Run(preset+"/"+phrase, func(t *testing.T) {
				strategy := strategyForPreset(preset)
				if !strategy.AwaitsUsageLimit() {
					t.Fatalf("%s does not await usage limits", preset)
				}
				text := "Provider refused the request: " + strings.ToUpper(phrase) + " · try later"
				if !classifiesUsageLimit(t, strategy, quota, quotaTerminalError(t, preset, text)) {
					t.Fatalf("%s did not recognise shipped phrase %q", preset, phrase)
				}
				if !IsUsageLimitOutput(preset, renderedTerminalError(t, strategy, quota, quotaTerminalError(t, preset, text)), quota) {
					t.Fatalf("IsUsageLimitOutput(%s) did not recognise shipped phrase %q", preset, phrase)
				}
			})
		}
	}
}

// renderedTerminalError returns what a failed launch's error text holds: the
// parsed rendering for OpenCode, whose rule matches the `Error:` line, and the
// raw record for Claude, whose rule matches the result record.
func renderedTerminalError(t *testing.T, strategy agentStrategy, quota agentquota.Vocabulary, raw string) string {
	t.Helper()
	if _, ok := strategy.(claudeStrategy); ok {
		return raw
	}
	stdout, stderr := strategy.NewOutputParsers(io.Discard, quota)
	var out bytes.Buffer
	stdout.setDestination(&out)
	stderr.setDestination(io.Discard)
	_, _ = io.WriteString(stdout, raw)
	_ = stdout.Flush()
	return out.String()
}

func TestShippedQuotaPhrasesKeepEachPresetsStructuralGate(t *testing.T) {
	quota := shippedQuotaVocabulary(t)
	for _, phrase := range quota.Phrases() {
		echoes := map[string][]string{
			"claude": {
				mustJSON(t, map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": phrase}}}}),
				mustJSON(t, map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "is_error": true, "content": phrase}}}}),
				mustJSON(t, map[string]any{"type": "result", "is_error": false, "result": phrase}),
				phrase,
			},
			"opencode": {
				mustJSON(t, map[string]any{"type": "text", "part": map[string]any{"text": "The log says: " + phrase}}),
				mustJSON(t, map[string]any{"type": "text", "part": map[string]any{"text": mustJSON(t, map[string]any{"type": "error", "error": map[string]any{"message": phrase}})}}),
				mustJSON(t, map[string]any{"type": "tool_use", "part": map[string]any{"tool": "bash", "state": map[string]any{"status": "completed", "output": "Error: " + phrase}}}),
			},
		}
		echoes["opencode-v2"] = echoes["opencode"]
		for _, preset := range builtInQuotaPresets {
			for _, echo := range echoes[preset] {
				if classifiesUsageLimit(t, strategyForPreset(preset), quota, echo+"\n") {
					t.Errorf("%s recognised an echo of %q outside its terminal error: %s", preset, phrase, echo)
				}
			}
		}
	}
}

func TestCustomCommandsAndPassthroughProvidersDoNotAwaitQuotaPhrases(t *testing.T) {
	for _, strategy := range []agentStrategy{
		strategyFor("opencode", "opencode-wrapper {{.PromptFile}}"),
		strategyFor("opencode-v2", "opencode2-wrapper {{.PromptFile}}"),
		strategyFor("claude", "claude -p {{.PromptFile}}"),
		strategyFor("custom", "custom-agent"),
	} {
		if strategy.AwaitsUsageLimit() {
			t.Errorf("%T with a custom command awaits usage limits", strategy)
		}
	}
}

func TestAnEditedQuotaVocabularyReplacesTheShippedPhrasesForEveryPreset(t *testing.T) {
	edited, err := agentquota.Parse("edited", []byte("- provider credits exhausted\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, preset := range builtInQuotaPresets {
		strategy := strategyForPreset(preset)
		if !classifiesUsageLimit(t, strategy, edited, quotaTerminalError(t, preset, "Provider CREDITS exhausted for today")) {
			t.Errorf("%s ignored a phrase added to the vocabulary", preset)
		}
		if classifiesUsageLimit(t, strategy, edited, quotaTerminalError(t, preset, "The usage limit has been reached")) {
			t.Errorf("%s still recognises a shipped phrase the vocabulary no longer lists", preset)
		}
	}
}

func TestOpenCodeCustomCommandRecordRuleUsesTheVocabulary(t *testing.T) {
	quota := shippedQuotaVocabulary(t)
	for _, preset := range []string{"opencode", "opencode-v2"} {
		rule := strategyFor(preset, "opencode-wrapper {{.PromptFile}}").UsageLimitRecordRule(quota)
		if rule == nil {
			t.Fatalf("%s custom command has no record rule", preset)
		}
		for _, phrase := range quota.Phrases() {
			if !rule(strings.TrimSpace(quotaTerminalError(t, preset, phrase))) {
				t.Errorf("%s record rule missed %q", preset, phrase)
			}
		}
	}
}

// TestNoQuotaPhraseLiteralsRemainInGoCode keeps the shipped markdown default
// the only source of quota-limit phrases.
func TestNoQuotaPhraseLiteralsRemainInGoCode(t *testing.T) {
	quota := shippedQuotaVocabulary(t)
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", ".sandman", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lower := strings.ToLower(string(data))
		for _, phrase := range quota.Phrases() {
			if strings.Contains(lower, phrase) {
				t.Errorf("%s contains quota phrase %q; phrases belong in internal/agentquota/default.md", path, phrase)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
