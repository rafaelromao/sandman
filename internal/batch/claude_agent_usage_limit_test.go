package batch

import (
	"testing"

	"github.com/rafaelromao/sandman/internal/agentquota"
)

// A claude-agent model under OpenCode runs through the OpenCode strategy, so
// its usage limit is recognised by the OpenCode rule over the shared Agent
// quota phrases: nothing in the Claude strategy applies. Claude's reset
// instant is read from the same record (see opencode_reset_test.go); without
// one the run polls like any recognised limit.
func TestOpenCodeStrategy_RecognisesAClaudeAgentUsageLimitThroughTheSharedQuotaPhrases(t *testing.T) {
	if !AwaitsUsageLimit("opencode") {
		t.Fatal("an OpenCode run must wait for a recognised usage limit, claude-agent models included")
	}
	quota := agentquota.Default()
	for _, tt := range []struct {
		name   string
		output string
		want   bool
	}{
		{"claude session limit", "Error: You've hit your session limit · resets 3pm (America/Sao_Paulo)", true},
		{"claude weekly limit", "Error: You've hit your weekly limit", true},
		{"legacy claude wording", "Error: Claude AI usage limit reached|1790434800", true},
		{"phrase without the Error prefix", "You've hit your session limit", false},
		{"spend limit is not a usage limit", "Error: You've hit your monthly spend limit", false},
		{"unrelated provider error", "Error: model not found", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsUsageLimitOutput("opencode", tt.output, quota); got != tt.want {
				t.Fatalf("IsUsageLimitOutput(opencode, %q) = %t, want %t", tt.output, got, tt.want)
			}
		})
	}
}
