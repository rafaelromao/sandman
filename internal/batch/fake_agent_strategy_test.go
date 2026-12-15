package batch

import (
	"io"
	"time"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/config"
)

// fakeAgentStrategy is the strategy of the fake agent commands that the
// orchestrator tests launch (`config.Agent{Command: "true"}`, no preset). No
// built-in preset can produce such an agent, so production has no strategy for
// it: tests that drive a launch with a fake command register this inert one
// at the strategy registry seam, under the empty preset name.
//
// The tests that prove an unregistered preset fails a launch use a name that
// is not registered here.
type fakeAgentStrategy struct{}

func (fakeAgentStrategy) ModelFlag(string, string) string      { return "" }
func (fakeAgentStrategy) VariantFlag(string) string            { return "" }
func (fakeAgentStrategy) PermissionFlag(string, string) string { return "" }

func (fakeAgentStrategy) PrepareLaunch(*AgentRun) (string, bool) { return "", false }

func (fakeAgentStrategy) RetryAfterMissingSession(*AgentRun, string, error, outputParser, outputParser) bool {
	return false
}

func (fakeAgentStrategy) PersistSession(*AgentRun, outputParser, outputParser) {}

func (fakeAgentStrategy) NewOutputParsers(io.Writer, agentquota.Vocabulary) (outputParser, outputParser) {
	return nil, nil
}

func (fakeAgentStrategy) CIRerunAction(outputParser, outputParser) *ciRerunActionEvidence {
	return nil
}

func (fakeAgentStrategy) ContextRolloverDetector([]string, func()) *contextRolloverDetector {
	return nil
}

func (fakeAgentStrategy) UsageLimitRule(agentquota.Vocabulary) func(string) bool { return nil }
func (fakeAgentStrategy) AwaitsUsageLimit() bool                                 { return false }
func (fakeAgentStrategy) UsageLimitResetAt(outputParser, outputParser, time.Time) time.Time {
	return time.Time{}
}

// fakeAgentPreset is the registry key of fakeAgentStrategy.
const fakeAgentPreset = ""

func init() {
	agentStrategies[fakeAgentPreset] = func(config.AgentPreset) agentStrategy { return fakeAgentStrategy{} }
}
