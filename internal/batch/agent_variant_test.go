package batch

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
)

// The public variant is the same input for implementation and review. Only
// the selected strategy translates it into the agent CLI's native syntax.
func TestAgentRun_VariantTranslationAcrossPresets(t *testing.T) {
	for _, tc := range []struct {
		name, preset, model, variant, want, forbidden string
		custom                                        bool
	}{
		{name: "opencode", preset: "opencode", model: "provider/model", variant: "high", want: "--model 'provider/model#high'", forbidden: "--variant"},
		{name: "claude", preset: "claude", model: "sonnet", variant: "high", want: "--model 'sonnet' --effort 'high'", forbidden: "--variant"},
		{name: "opencode-variant-only", preset: "opencode", variant: "high", want: "--model '" + config.DefaultModel + "#high'", forbidden: "--variant"},
		{name: "opencode-no-model-or-variant", preset: "opencode", forbidden: "--model"},
		{name: "opencode-replace-suffix", preset: "opencode", model: "provider/model#old", variant: "high", want: "--model 'provider/model#high'", forbidden: "#old"},
		{name: "opencode-retain-suffix", preset: "opencode", model: "provider/model#old", want: "--model 'provider/model#old'", forbidden: "--variant"},
		{name: "opencode-quote-variant", preset: "opencode", model: "provider/model", variant: "high effort", want: "--model 'provider/model#high effort'", forbidden: "--variant"},
		{name: "opencode-custom-command", preset: "opencode", variant: "high", custom: true, forbidden: "--model"},
	} {
		for _, review := range []bool{false, true} {
			phase := "run"
			if review {
				phase = "review"
			}
			t.Run(tc.name+"/"+phase, func(t *testing.T) {
				root := t.TempDir()
				sb := &fakeSandbox{workDir: root}
				run := NewAgentRunWithLayout(nil, "", sb, paths.NewLayout(&config.Config{}, root))
				run.preset, run.model, run.variant, run.review = tc.preset, tc.model, tc.variant, review
				run.runFolder, run.outputWriter = filepath.Join(root, "run"), &bytes.Buffer{}
				command := config.BuiltInAgentPresets[tc.preset].Command
				if tc.custom {
					command = "custom-agent {{.ModelFlag}} {{.VariantFlag}}"
				}
				if result := run.Run(context.Background(), &spyRenderer{}, command, prompt.RenderConfig{TaskPrompt: "task"}); result.Status != "success" {
					t.Fatalf("run failed: %+v", result)
				}
				if !strings.Contains(sb.execCommand, tc.want) || strings.Contains(sb.execCommand, tc.forbidden) {
					t.Fatalf("wrong native invocation: %s; want %q, excluding %q", sb.execCommand, tc.want, tc.forbidden)
				}
			})
		}
	}
}
