package batch

import (
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/shellenv"
)

// agentStrategy is the per-preset behaviour bundle the run loop selects once
// per launch. Every agent-specific decision (command flags, launch
// environment, session reuse, output parsing, and failure classification) is
// a method here, so adding or removing an agent touches a registry entry and
// one strategy type instead of the run loop.
//
// strategyFor is the only place in this package that inspects a preset name
// or compares a command to a preset template; a source-scanning test enforces
// that no agent-name comparison appears anywhere else.
type agentStrategy interface {
	// ModelFlag renders the model selector passed to the command template as
	// {{.ModelFlag}}, or "" when the model is empty or not wired for the launch.
	ModelFlag(model, variant string) string
	// VariantFlag renders the model-variant selector passed to the command
	// template as {{.VariantFlag}}, or "".
	VariantFlag(variant string) string
	// PermissionFlag renders, as {{.PermissionFlag}}, the launch's
	// command-line permission: the scope that lets an unattended launch edit
	// files under editDir (relative to its working directory) without
	// prompting, else the operator-configured permission mode. It returns ""
	// when neither is set or the agent takes no such permission from its
	// command line. A non-empty flag replaces the skip-permissions flag.
	PermissionFlag(mode, editDir string) string
	// LaunchEnv returns the environment exported in front of renderedCmd.
	// permissionMode is the resolved agent's OpencodePermissionMode.
	LaunchEnv(env map[string]string, permissionMode, renderedCmd string) map[string]string

	// PrepareLaunch chooses how the first launch selects a prior session: an
	// exact session ID rendered as {{.SessionFlag}}, the agent's own continue
	// flag rendered as {{.ContinueFlag}}, or neither.
	PrepareLaunch(run *AgentRun) (sessionID string, continueFlag bool)
	// RetryAfterMissingSession reports whether a failed launch that selected
	// priorSession is relaunched once with only the continue flag.
	RetryAfterMissingSession(run *AgentRun, priorSession string, execErr error, stdout, stderr outputParser) bool
	// PersistSession records the session identity observed by the parsers of
	// the launch that counts for the Run.
	PersistSession(run *AgentRun, stdout, stderr outputParser)

	// NewOutputParsers returns the stdout and stderr parsers that rewrite the
	// agent's structured stream into readable output, or nil parsers to keep
	// the raw stream. quota is the launch's usage-limit vocabulary, which
	// parsers that classify the raw stream apply.
	NewOutputParsers(warnings io.Writer, quota agentquota.Vocabulary) (stdout, stderr outputParser)
	// CIRerunAction returns CI recovery evidence captured by this strategy's
	// structured output parsers during the current launch, if any.
	CIRerunAction(stdout, stderr outputParser) *ciRerunActionEvidence

	// ContextRolloverDetector returns the detector that stops an attempt on a
	// repeated context-limit failure, or nil when the agent handles context
	// limits itself.
	ContextRolloverDetector(literals []string, onTrigger func()) *contextRolloverDetector
	// UsageLimitRule returns the per-line rule that recognises the agent's
	// usage-limit response in a failed launch's output, or nil when the agent
	// has none. The strategy owns the structural gate (which record or line
	// may carry the response); quota supplies the phrases.
	UsageLimitRule(quota agentquota.Vocabulary) func(line string) bool
	// UsageLimitRecordRule returns the per-line rule that recognises the
	// agent's structured usage-limit record when the launch's output is not
	// parsed, or nil when the output is parsed or the agent prints no such
	// record. The record holds whatever status the launch exits with.
	UsageLimitRecordRule(quota agentquota.Vocabulary) func(line string) bool
	// AwaitsUsageLimit reports whether a recognised usage limit enters
	// run.await with usage-limit polling instead of the ordinary retry path.
	AwaitsUsageLimit() bool
	// UsageLimitResetAt extracts authoritative reset evidence from this
	// strategy's output parser. Unsupported strategies return the zero time.
	UsageLimitResetAt(stdout, stderr outputParser, now time.Time) time.Time
}

// outputParser is a structured-output parser placed between the sandbox and
// the prefixed terminal/run.log writers. It writes readable lines to its
// destination and captures session facts on the way.
type outputParser interface {
	io.Writer
	Flush() error
	SessionID() string
	SessionNotFound() bool
	// UsageLimitReached reports a usage-limit response the parser recognised
	// in the raw stream before rendering it away.
	UsageLimitReached() bool
	setDestination(dst io.Writer)
}

// progressObserver is implemented by parsers that drop progress-only records.
// The run loop hands them a callback that keeps the run log's modification
// time, which the idle-timeout heartbeat watches, advancing for dropped
// records, so rendering never changes liveness.
type progressObserver interface {
	setProgress(progress func())
}

// modelProgressObserver reports positive model output independently of the
// human-readable log. Quota recovery must not infer provider health from
// startup, tool, error, or usage-limit output.
type modelProgressObserver interface {
	setModelProgress(progress func())
}

// usageLimitObserver reports a strategy-owned usage-limit record before the
// parser renders it into human-readable output.
type usageLimitObserver interface {
	setUsageLimit(onUsageLimit func())
}

// agentStrategies maps each built-in agent preset to its strategy
// constructor. The constructor receives the preset's data and learns whether
// the launch runs the preset's own command template: a custom command under a
// built-in preset keeps the preset's failure classification and environment
// rules, but receives no agent flags, session selection, output parsing, or
// usage-limit awaiting.
var agentStrategies = map[string]func(preset config.AgentPreset, builtInCommand bool) agentStrategy{
	"opencode": func(_ config.AgentPreset, builtInCommand bool) agentStrategy {
		return opencodeStrategy{builtInCommand: builtInCommand}
	},
	"opencode-v2": func(preset config.AgentPreset, builtInCommand bool) agentStrategy {
		return opencodeV2Strategy{opencodeStrategy: opencodeStrategy{builtInCommand: builtInCommand}, defaultModel: preset.DefaultModel}
	},
	"claude": func(preset config.AgentPreset, builtInCommand bool) agentStrategy {
		return claudeStrategy{builtInCommand: builtInCommand, readOnlyModes: preset.ReadOnlyPermissionModes}
	},
}

// strategyFor returns the behaviour bundle for a launch of command under
// preset. Presets without a registered strategy, including preset-less custom
// providers, get the passthrough strategy.
func strategyFor(preset, command string) agentStrategy {
	newStrategy, ok := agentStrategies[preset]
	if !ok {
		return passthroughStrategy{}
	}
	builtIn, ok := config.BuiltInAgentPresets[preset]
	if !ok {
		return passthroughStrategy{}
	}
	return newStrategy(builtIn, command == builtIn.Command)
}

// strategyForPreset returns the strategy of a preset running its own built-in
// command. Callers that know only an agent name use it.
func strategyForPreset(preset string) agentStrategy {
	builtIn, ok := config.BuiltInAgentPresets[preset]
	if !ok {
		return passthroughStrategy{}
	}
	return strategyFor(preset, builtIn.Command)
}

// AwaitsUsageLimit reports whether a run of the named built-in agent preset
// waits for a recognised usage limit to reset instead of retrying. The review
// daemon, which knows only the review agent's name, uses it to gate its
// daemon-wide quota pause with the same rule as the run loop.
func AwaitsUsageLimit(agentName string) bool {
	return strategyForPreset(strings.TrimSpace(agentName)).AwaitsUsageLimit()
}

// IsUsageLimitOutput reports whether the text of an error contains the named
// agent's usage-limit response under quota, for callers that receive an error
// instead of an AgentRunResult. Structured records are classified on a
// launch's output, not here.
func IsUsageLimitOutput(agentName, output string, quota agentquota.Vocabulary) bool {
	rule := strategyForPreset(strings.TrimSpace(agentName)).UsageLimitRule(quota)
	if rule == nil {
		return false
	}
	detector := newUsageLimitDetector(rule)
	_, _ = detector.Write([]byte(output))
	detector.Flush()
	return detector.Triggered()
}

// passthroughStrategy runs custom commands and preset-less providers exactly
// as configured: no injected flags, no session handling, no parsing, and no
// agent-specific failure classification.
type passthroughStrategy struct{}

func (passthroughStrategy) ModelFlag(string, string) string      { return "" }
func (passthroughStrategy) VariantFlag(string) string            { return "" }
func (passthroughStrategy) PermissionFlag(string, string) string { return "" }

func (passthroughStrategy) LaunchEnv(env map[string]string, _, _ string) map[string]string {
	return env
}

func (passthroughStrategy) PrepareLaunch(*AgentRun) (string, bool) { return "", false }

func (passthroughStrategy) RetryAfterMissingSession(*AgentRun, string, error, outputParser, outputParser) bool {
	return false
}

func (passthroughStrategy) PersistSession(*AgentRun, outputParser, outputParser) {}

func (passthroughStrategy) NewOutputParsers(io.Writer, agentquota.Vocabulary) (outputParser, outputParser) {
	return nil, nil
}

func (passthroughStrategy) CIRerunAction(outputParser, outputParser) *ciRerunActionEvidence {
	return nil
}

func (passthroughStrategy) ContextRolloverDetector([]string, func()) *contextRolloverDetector {
	return nil
}

func (passthroughStrategy) UsageLimitRule(agentquota.Vocabulary) func(string) bool       { return nil }
func (passthroughStrategy) UsageLimitRecordRule(agentquota.Vocabulary) func(string) bool { return nil }
func (passthroughStrategy) AwaitsUsageLimit() bool                                       { return false }
func (passthroughStrategy) UsageLimitResetAt(outputParser, outputParser, time.Time) time.Time {
	return time.Time{}
}

// opencodeStrategy runs the OpenCode CLI (`opencode run --format json`). It
// owns exact session reuse through session.json with one narrow --continue
// fallback, the JSON event parser, context-rollover detection, and the
// OpenCode usage-limit rule.
type opencodeStrategy struct {
	builtInCommand bool
}

func (s opencodeStrategy) ModelFlag(model, _ string) string {
	if model == "" || !s.builtInCommand {
		return ""
	}
	return "-m " + model
}

func (s opencodeStrategy) VariantFlag(variant string) string {
	if variant == "" || !s.builtInCommand {
		return ""
	}
	return "--variant " + shellenv.Quote(variant)
}

// PermissionFlag renders nothing: OpenCode reads permissions from its own
// configuration (OPENCODE_PERMISSION, see LaunchEnv), not from the command
// line.
func (opencodeStrategy) PermissionFlag(string, string) string { return "" }

// LaunchEnv drops the preset's OPENCODE_PERMISSION allow-list ("builtin"
// mode) unless the rendered command skips permission prompts. A value the
// operator configured ("custom" mode) is always exported.
func (opencodeStrategy) LaunchEnv(env map[string]string, permissionMode, renderedCmd string) map[string]string {
	applyPermission := strings.Contains(renderedCmd, "--dangerously-skip-permissions")
	filtered := make(map[string]string, len(env))
	for key, value := range env {
		if key == "OPENCODE_PERMISSION" && permissionMode == "builtin" && !applyPermission {
			continue
		}
		filtered[key] = value
	}
	return filtered
}

// PrepareLaunch selects the exact prior session recorded in session.json.
func (s opencodeStrategy) PrepareLaunch(run *AgentRun) (string, bool) {
	return s.prepareSession(run, opencodeSessionKind)
}

// prepareSession selects the exact prior session of kind. When reuse is
// requested but the previous Run recorded no identity, the launch falls back
// to OpenCode's own --continue; so does a record written by another agent
// kind, except that v2 must not continue an incompatible v1 conversation.
// Any other lookup failure cannot prove the session missing, so it starts a
// fresh session instead.
func (s opencodeStrategy) prepareSession(run *AgentRun, kind agentSessionKind) (string, bool) {
	if !s.builtInCommand || !run.reuseSession {
		return "", false
	}
	identity, found, err := priorAgentSession(run.layout, run.previousBatchID, run.previousRunID, kind)
	if err != nil {
		run.warnSession(err)
		if kind == opencodeV2SessionKind && identity.Protocol == "opencode-session/v1" {
			return "", false
		}
		return "", errors.Is(err, errForeignSession)
	}
	if found {
		return identity.SessionID, false
	}
	return "", true
}

func (s opencodeStrategy) RetryAfterMissingSession(run *AgentRun, priorSession string, execErr error, stdout, stderr outputParser) bool {
	return execErr != nil && s.builtInCommand && run.reuseSession && priorSession != "" && sessionNotFound(stdout, stderr)
}

func (opencodeStrategy) PersistSession(run *AgentRun, stdout, stderr outputParser) {
	run.persistSession(opencodeSessionKind, firstSessionID(stdout, stderr))
}

func (opencodeStrategy) CIRerunAction(stdout, stderr outputParser) *ciRerunActionEvidence {
	return ciRerunActionFromParsers(stdout, stderr)
}

func (s opencodeStrategy) NewOutputParsers(warnings io.Writer, quota agentquota.Vocabulary) (outputParser, outputParser) {
	return s.newOutputParsers(warnings, false, quota)
}

func (s opencodeStrategy) newOutputParsers(warnings io.Writer, includeFilter bool, quota agentquota.Vocabulary) (outputParser, outputParser) {
	if !s.builtInCommand {
		return nil, nil
	}
	capture := &opencodeSessionCapture{quota: quota}
	return newSharedOpenCodeOutputWithIncludeFilter(nil, warnings, false, capture, includeFilter), newSharedOpenCodeOutputWithIncludeFilter(nil, warnings, true, capture, includeFilter)
}

func (opencodeStrategy) ContextRolloverDetector(literals []string, onTrigger func()) *contextRolloverDetector {
	return newContextRolloverDetector(time.Now, literals, onTrigger)
}

func (opencodeStrategy) UsageLimitRule(quota agentquota.Vocabulary) func(string) bool {
	return func(line string) bool { return opencodeUsageLimitLine(quota, line) }
}

// UsageLimitRecordRule covers a custom command, which has no parser to render
// OpenCode's error record as an `Error:` line.
func (s opencodeStrategy) UsageLimitRecordRule(quota agentquota.Vocabulary) func(string) bool {
	if s.builtInCommand {
		return nil
	}
	return func(line string) bool { return opencodeUsageLimitRecord(quota, line) }
}

func (s opencodeStrategy) AwaitsUsageLimit() bool { return s.builtInCommand }

// UsageLimitResetAt reads the reset from the built-in command's parsers,
// which share the launch's terminal error record.
func (s opencodeStrategy) UsageLimitResetAt(stdout, _ outputParser, now time.Time) time.Time {
	if !s.builtInCommand {
		return time.Time{}
	}
	parser, ok := stdout.(interface{ UsageLimitResetAt(time.Time) time.Time })
	if !ok {
		return time.Time{}
	}
	return parser.UsageLimitResetAt(now)
}

// opencodeV2Strategy shares OpenCode's JSON stream and failure detectors, but
// owns the v2 model selector and session identity. Selecting a preset determines
// the protocol; launch rendering never guesses from the host version.
type opencodeV2Strategy struct {
	opencodeStrategy
	defaultModel string
}

func (s opencodeV2Strategy) ModelFlag(model, variant string) string {
	if !s.builtInCommand {
		return ""
	}
	// V2 encodes variants inside the model selector. A variant-only Sandman
	// request needs a model to attach it to; use the preset default without
	// changing launches that leave both choices to the agent CLI.
	if model == "" && variant != "" {
		model = s.defaultModel
	}
	if model == "" {
		return ""
	}
	if variant != "" {
		model, _, _ = strings.Cut(model, "#")
		model += "#" + variant
	}
	return "--model " + shellenv.Quote(model)
}
func (opencodeV2Strategy) VariantFlag(string) string                                      { return "" }
func (opencodeV2Strategy) LaunchEnv(env map[string]string, _, _ string) map[string]string { return env }
func (s opencodeV2Strategy) NewOutputParsers(warnings io.Writer, quota agentquota.Vocabulary) (outputParser, outputParser) {
	return s.opencodeStrategy.newOutputParsers(warnings, true, quota)
}

var opencodeV2SessionKind = agentSessionKind{protocol: "opencode-session/v2", provider: "opencode", providerAlias: "opencode-v2"}

func (s opencodeV2Strategy) PrepareLaunch(run *AgentRun) (string, bool) {
	return s.prepareSession(run, opencodeV2SessionKind)
}
func (opencodeV2Strategy) PersistSession(run *AgentRun, stdout, stderr outputParser) {
	run.persistSession(opencodeV2SessionKind, firstSessionID(stdout, stderr))
}

// sessionObserver is implemented by parsers that report the first session
// they observe while the agent is still running. Parsers of one invocation
// share their session state, so the callback runs once per invocation.
type sessionObserver interface {
	setSessionObserved(onSession func())
}

// persistSessionsAsObserved makes the strategy record the invocation's
// session as soon as its parsers observe it, so a live Run's details already
// name the session to resume. The post-exit PersistSession still runs.
func persistSessionsAsObserved(strategy agentStrategy, run *AgentRun, stdout, stderr outputParser) {
	for _, parser := range []outputParser{stdout, stderr} {
		if observer, ok := parser.(sessionObserver); ok {
			observer.setSessionObserved(func() { strategy.PersistSession(run, stdout, stderr) })
		}
	}
}

func firstSessionID(outputs ...outputParser) string {
	for _, output := range outputs {
		if output != nil && output.SessionID() != "" {
			return output.SessionID()
		}
	}
	return ""
}

func sessionNotFound(outputs ...outputParser) bool {
	for _, output := range outputs {
		if output != nil && output.SessionNotFound() {
			return true
		}
	}
	return false
}

// permissionDenialReporter is implemented by parsers that recognise the
// agent's refused tool calls in its structured stream.
type permissionDenialReporter interface {
	PermissionDenials() []string
}

// parsersPermissionDenials merges the parsers' refused tools, first-seen order.
func parsersPermissionDenials(outputs ...outputParser) []string {
	var denials []string
	for _, output := range outputs {
		reporter, ok := output.(permissionDenialReporter)
		if !ok {
			continue
		}
		for _, tool := range reporter.PermissionDenials() {
			if !slices.Contains(denials, tool) {
				denials = append(denials, tool)
			}
		}
	}
	return denials
}

func parsersReachedUsageLimit(outputs ...outputParser) bool {
	for _, output := range outputs {
		if output != nil && output.UsageLimitReached() {
			return true
		}
	}
	return false
}

func flushOutputParsers(outputs ...outputParser) {
	for _, output := range outputs {
		if output != nil {
			_ = output.Flush()
		}
	}
}
