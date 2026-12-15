package batch

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
)

func TestStrategyFor_SelectsByPreset(t *testing.T) {
	tests := []struct {
		name   string
		preset string
		want   agentStrategy
	}{
		{name: "opencode", preset: "opencode", want: opencodeStrategy{defaultModel: config.DefaultModel}},
		{name: "claude", preset: "claude", want: claudeStrategy{readOnlyModes: []string{"plan"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strategyFor(tt.preset); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("strategyFor(%q) = %#v, want %#v", tt.preset, got, tt.want)
			}
		})
	}
}

// A preset without a registered strategy has no launch behaviour at all:
// there is no passthrough to fall back to. The run loop fails such a launch,
// and the by-name helpers report no usage-limit awaiting.
func TestStrategyFor_UnregisteredPresetHasNoStrategy(t *testing.T) {
	for _, preset := range []string{"custom", "opencode-wrapper", " opencode"} {
		if got := strategyFor(preset); got != nil {
			t.Errorf("strategyFor(%q) = %#v, want nil", preset, got)
		}
	}
}

// Adding an agent means a preset entry and a strategy registry entry; this
// keeps the two registries from drifting apart.
func TestAgentStrategies_CoverEveryBuiltInPreset(t *testing.T) {
	var presets, strategies []string
	for name := range config.BuiltInAgentPresets {
		presets = append(presets, name)
	}
	for name := range agentStrategies {
		if name == fakeAgentPreset {
			continue // the test-only strategy of fake agent commands
		}
		strategies = append(strategies, name)
	}
	sort.Strings(presets)
	sort.Strings(strategies)
	if !reflect.DeepEqual(presets, strategies) {
		t.Fatalf("strategy registry %v does not match built-in presets %v", strategies, presets)
	}
	for name := range config.BuiltInAgentPresets {
		if strategyFor(name) == nil {
			t.Fatalf("built-in preset %q has no strategy", name)
		}
	}
}

func TestAgentStrategy_Contract(t *testing.T) {
	type contract struct {
		modelFlag             string
		emptyModelFlag        string
		variantFlag           string
		reuseContinue         bool
		freshContinue         bool
		parsers               bool
		rolloverDetector      bool
		usageRule             bool
		awaitsUsageLimit      bool
		retriesMissingSession bool
	}
	tests := []struct {
		name     string
		strategy agentStrategy
		want     contract
	}{
		{
			name:     "opencode",
			strategy: opencodeStrategy{},
			want: contract{
				modelFlag: "--model 'provider/model'", variantFlag: "",
				reuseContinue: true, parsers: true, rolloverDetector: true, usageRule: true,
				awaitsUsageLimit: true, retriesMissingSession: true,
			},
		},
		{
			name:     "claude",
			strategy: claudeStrategy{},
			want: contract{
				modelFlag: "--model 'provider/model'", variantFlag: "--effort 'high'",
				// No recorded session: reuse starts fresh, never --continue.
				parsers: true, usageRule: true, awaitsUsageLimit: true, retriesMissingSession: true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.strategy
			if got := s.ModelFlag("provider/model", ""); got != tt.want.modelFlag {
				t.Errorf("ModelFlag = %q, want %q", got, tt.want.modelFlag)
			}
			if got := s.ModelFlag("", ""); got != tt.want.emptyModelFlag {
				t.Errorf("ModelFlag(empty) = %q, want %q", got, tt.want.emptyModelFlag)
			}
			if got := s.VariantFlag("high"); got != tt.want.variantFlag {
				t.Errorf("VariantFlag = %q, want %q", got, tt.want.variantFlag)
			}
			if got := s.VariantFlag(""); got != "" {
				t.Errorf("VariantFlag(empty) = %q, want empty", got)
			}

			run := NewAgentRunWithLayout(&github.Issue{Number: 1}, "1-branch", &fakeSandbox{workDir: t.TempDir()}, paths.NewLayout(&config.Config{}, t.TempDir()))
			run.previousBatchID = "prior-batch"
			run.previousRunID = "prior-run"
			run.reuseSession = true
			if session, cont := s.PrepareLaunch(run); session != "" || cont != tt.want.reuseContinue {
				t.Errorf("PrepareLaunch(reuse) = (%q, %t), want (\"\", %t)", session, cont, tt.want.reuseContinue)
			}
			run.reuseSession = false
			if session, cont := s.PrepareLaunch(run); session != "" || cont != tt.want.freshContinue {
				t.Errorf("PrepareLaunch(fresh) = (%q, %t), want (\"\", %t)", session, cont, tt.want.freshContinue)
			}

			stdout, stderr := s.NewOutputParsers(&bytes.Buffer{}, agentquota.Default())
			if got := stdout != nil && stderr != nil; got != tt.want.parsers {
				t.Errorf("NewOutputParsers present = %t, want %t", got, tt.want.parsers)
			}
			if !tt.want.parsers && (stdout != nil || stderr != nil) {
				t.Errorf("NewOutputParsers = (%#v, %#v), want untyped nil parsers", stdout, stderr)
			}
			if got := s.ContextRolloverDetector(nil, nil) != nil; got != tt.want.rolloverDetector {
				t.Errorf("ContextRolloverDetector present = %t, want %t", got, tt.want.rolloverDetector)
			}
			if got := s.UsageLimitRule(agentquota.Default()) != nil; got != tt.want.usageRule {
				t.Errorf("UsageLimitRule present = %t, want %t", got, tt.want.usageRule)
			}
			if got := s.AwaitsUsageLimit(); got != tt.want.awaitsUsageLimit {
				t.Errorf("AwaitsUsageLimit = %t, want %t", got, tt.want.awaitsUsageLimit)
			}

			run.reuseSession = true
			missing := newOpenCodeOutput(&bytes.Buffer{}, nil, true)
			_, _ = missing.Write([]byte("Session not found\n"))
			if got := s.RetryAfterMissingSession(run, "ses-old", errors.New("exit 1"), missing, nil); got != tt.want.retriesMissingSession {
				t.Errorf("RetryAfterMissingSession = %t, want %t", got, tt.want.retriesMissingSession)
			}
			if s.RetryAfterMissingSession(run, "ses-old", nil, missing, nil) {
				t.Error("RetryAfterMissingSession retried a successful launch")
			}
		})
	}
}

func TestAwaitsUsageLimit_ResolvesStrategyFromAgentName(t *testing.T) {
	for _, tt := range []struct {
		agent string
		want  bool
	}{
		{agent: "opencode", want: true},
		{agent: " claude ", want: true},
		{agent: "custom", want: false},
		{agent: "", want: false},
	} {
		if got := AwaitsUsageLimit(tt.agent); got != tt.want {
			t.Errorf("AwaitsUsageLimit(%q) = %t, want %t", tt.agent, got, tt.want)
		}
	}
}

func TestIsUsageLimitOutput_UsesTheAgentsOwnRule(t *testing.T) {
	const opencodeLimit = "Error: The usage limit has been reached"
	const claudeLimit = `{"type":"result","subtype":"success","is_error":true,"result":"You've hit your session limit · resets 3pm"}`
	for _, tt := range []struct {
		agent  string
		output string
		want   bool
	}{
		{agent: "opencode", output: opencodeLimit, want: true},
		{agent: "opencode", output: claudeLimit, want: false},
		{agent: "claude", output: claudeLimit, want: true},
		{agent: "claude", output: opencodeLimit, want: false},
		{agent: "custom", output: opencodeLimit + "\n" + claudeLimit, want: false},
	} {
		if got := IsUsageLimitOutput(tt.agent, tt.output, agentquota.Default()); got != tt.want {
			t.Errorf("IsUsageLimitOutput(%q, %q, agentquota.Default()) = %t, want %t", tt.agent, tt.output, got, tt.want)
		}
	}
}

func TestAgentRun_UnregisteredPresetFailsTheLaunch(t *testing.T) {
	root := t.TempDir()
	sb := &opencodeSequenceSandbox{fakeSandbox: fakeSandbox{workDir: filepath.Join(root, "worktree")}}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42, Title: "Unregistered"}, "42-unregistered", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = "unregistered"
	run.runID = "run-1"
	run.batchID = "batch-1"
	run.runFolder = filepath.Join(root, "run")
	run.outputWriter = &bytes.Buffer{}

	result := run.Run(context.Background(), &spyRenderer{result: "task"}, "true", prompt.RenderConfig{})

	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	if result.OperationalError == nil || !strings.Contains(result.OperationalError.Error(), `"unregistered"`) {
		t.Fatalf("operational error = %v, want it to name the preset", result.OperationalError)
	}
	if len(sb.commands) != 0 {
		t.Fatalf("launched %v, want no launch without a strategy", sb.commands)
	}
}
