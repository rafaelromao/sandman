package batch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/shellenv"
)

// PreFilterOracle is the L1 + DiffSubset pre-filter. It runs the cheap
// `git merge-base --is-ancestor B M` check first; on L1-true it
// abstains. On L1-false it computes the DiffSubset between the branch
// HEAD and origin/main; if the branch's diff is not a subset of
// origin/main's, the oracle rejects. Sub-second, zero REST.
type PreFilterOracle struct {
	// RepoDir is the git working copy whose refs the oracle queries.
	// The orchestrator wires this to the same worktree the run executes
	// in.
	RepoDir string
	// BaseRef is the local ref for the base branch. Empty means
	// origin/<VerifyInput.BaseBranch> (origin/main when the Run has no base
	// branch). It must be resolvable in RepoDir; the orchestrator keeps it
	// in sync via SyncBaseBranch.
	BaseRef string
	// HeadRef is the local ref for the issue's branch (typically
	// `HEAD` after WorktreeSandbox.Start).
	HeadRef string
}

// Run executes the PreFilter oracle. See the issue body for the full
// contract; the high-level outcome is:
//
//   - L1 true (base is ancestor of head) → OracleAbstain (the change
//     is exactly on main, so further verification is unnecessary; the
//     Decision oracle will abstain too because it only runs on diffs).
//   - L1 false + subset of main → OracleAbstain (the change is part
//     of main; no proof either way).
//   - L1 false + not a subset → OracleReject (the branch has lines
//     that are not in main; the Decision oracle cannot prove).
//   - L1 error → OracleAbstain with a logged warning (transient
//     network / git errors must not block the run).
func (p *PreFilterOracle) Run(in VerifyInput) (OracleResult, OracleCheck, error) {
	dir := p.repoDir(in)
	if dir == "" {
		return OracleAbstain, OracleCheck{Name: "pre-filter"}, nil
	}
	base := p.baseRef(in)
	head := p.headRef(in)
	if base == "" || head == "" {
		return OracleAbstain, OracleCheck{Name: "pre-filter"}, nil
	}
	ancestor, err := sandbox.GitMergeBaseIsAncestor(dir, head, base)
	if err != nil {
		return OracleAbstain, OracleCheck{Name: "pre-filter", Details: map[string]any{"error": err.Error()}}, nil
	}
	if ancestor {
		// head is a descendant of base → the change is on main.
		return OracleAbstain, OracleCheck{Name: "pre-filter", Details: map[string]any{"l1": true}}, nil
	}
	subset, err := sandbox.DiffSubset(dir, head, base)
	if err != nil {
		return OracleAbstain, OracleCheck{Name: "pre-filter", Details: map[string]any{"error": err.Error()}}, nil
	}
	mainSet, err := sandbox.DiffSubset(dir, base, head)
	if err != nil {
		return OracleAbstain, OracleCheck{Name: "pre-filter", Details: map[string]any{"error": err.Error()}}, nil
	}
	if isSubset(subset, mainSet) {
		return OracleAbstain, OracleCheck{Name: "pre-filter", Details: map[string]any{"l1": false, "subset": true}}, nil
	}
	return OracleReject, OracleCheck{Name: "pre-filter", Details: map[string]any{"l1": false, "subset": false, "files": fileNames(subset)}}, nil
}

func (p *PreFilterOracle) repoDir(in VerifyInput) string {
	if p.RepoDir != "" {
		return p.RepoDir
	}
	return in.WorkDir
}

func (p *PreFilterOracle) baseRef(in VerifyInput) string {
	if p.BaseRef != "" {
		return p.BaseRef
	}
	if base := strings.TrimSpace(in.BaseBranch); base != "" {
		return "origin/" + base
	}
	return "origin/main"
}

func (p *PreFilterOracle) headRef(in VerifyInput) string {
	if p.HeadRef != "" {
		return p.HeadRef
	}
	return "HEAD"
}

// isSubset reports whether every (path, hunk) in `a` appears in `b`.
// The L1 check covers the simple case; this is the L2 fallback.
func isSubset(a, b sandbox.DiffSet) bool {
	if len(a.Files) == 0 {
		return true
	}
	index := map[string]map[string]struct{}{}
	for _, f := range b.Files {
		hunks := map[string]struct{}{}
		for _, h := range f.Hunks {
			hunks[h] = struct{}{}
		}
		index[f.Path] = hunks
	}
	for _, f := range a.Files {
		hunks, ok := index[f.Path]
		if !ok {
			return false
		}
		for _, h := range f.Hunks {
			if _, ok := hunks[h]; !ok {
				return false
			}
		}
	}
	return true
}

func fileNames(ds sandbox.DiffSet) []string {
	out := make([]string, 0, len(ds.Files))
	for _, f := range ds.Files {
		out = append(out, f.Path)
	}
	return out
}

// CheapGateOracle is the API-side pre-check. It reads reviewDecision /
// mergeStateStatus / statusCheckRollup off the supplied PR and returns
// OracleDeferDecision when all three are positive (the Decision oracle
// should make the final call) or OracleAbstain otherwise.
// CHANGES_REQUESTED abstains — sandman-pr-review Hard Rule 8 owns that path.
type CheapGateOracle struct{}

// Run executes the CheapGate oracle. It is pure: it does not shell out
// and does not call any GitHub API; the orchestrator fetches the PR
// once and reuses the result across the oracles.
func (c *CheapGateOracle) Run(in VerifyInput) (OracleResult, OracleCheck, error) {
	if in.PR == nil {
		return OracleAbstain, OracleCheck{Name: "cheap-gate", Details: map[string]any{"reason": "no-pr"}}, nil
	}
	if strings.EqualFold(in.PR.ReviewDecision, "CHANGES_REQUESTED") {
		return OracleAbstain, OracleCheck{Name: "cheap-gate", Details: map[string]any{"review": in.PR.ReviewDecision}}, nil
	}
	if !strings.EqualFold(in.PR.ReviewDecision, "APPROVED") {
		return OracleAbstain, OracleCheck{Name: "cheap-gate", Details: map[string]any{"review": in.PR.ReviewDecision}}, nil
	}
	if !strings.EqualFold(in.PR.MergeStateStatus, "CLEAN") {
		return OracleAbstain, OracleCheck{Name: "cheap-gate", Details: map[string]any{"merge": in.PR.MergeStateStatus}}, nil
	}
	if !strings.EqualFold(in.PR.StatusCheckRollup, "success") {
		return OracleAbstain, OracleCheck{Name: "cheap-gate", Details: map[string]any{"checks": in.PR.StatusCheckRollup}}, nil
	}
	return OracleDeferDecision, OracleCheck{Name: "cheap-gate", Details: map[string]any{"review": in.PR.ReviewDecision, "merge": in.PR.MergeStateStatus, "checks": in.PR.StatusCheckRollup}}, nil
}

// DecisionOracle runs the structured `## Acceptance criteria` test plan
// where the Run's agent executed. It is the only oracle that can produce
// `Verified`; see the issue body for the full architecture summary.
type DecisionOracle struct {
	// Runner executes one acceptance-criteria command, given as an argument
	// vector, and returns its combined output. Nil selects the runner for
	// VerifyInput.Sandbox; tests inject a fake that records the calls and
	// returns a canned output.
	Runner func(ctx context.Context, argv []string) (string, error)
}

// Run executes the Decision oracle. The contract is:
//
//   - No `## Acceptance criteria` section → OracleNoSignal.
//   - AC section present but no parseable `go test -run` lines → OracleNoSignal.
//   - Any `go test -run` line outside the accepted grammar (see
//     ParseGoTestLine) → OracleNoSignal, and no line runs.
//   - No place where the lines may run (see decisionRunnerFor) →
//     OracleNoSignal.
//   - All lines pass (exit 0) → OracleVerified.
//   - Any line fails (exit non-zero) → OracleFailed.
//
// A line is never handed to a shell on the host: it runs as the argument
// vector ParseGoTestLine returns.
func (d *DecisionOracle) Run(in VerifyInput) (OracleResult, OracleCheck, error) {
	if in.Issue == nil {
		return OracleNoSignal, OracleCheck{Name: "decision", Details: map[string]any{"reason": "no-issue"}}, nil
	}
	lines := ParseAcceptanceCriteria(in.Issue.Body)
	if len(lines) == 0 {
		return OracleNoSignal, OracleCheck{Name: "decision", Details: map[string]any{"reason": "no-ac"}}, nil
	}
	// Every bullet is checked before the first one runs: a section the
	// oracle can only partly execute proves nothing.
	commands := make([][]string, 0, len(lines))
	for _, line := range lines {
		argv, err := ParseGoTestLine(line)
		if err != nil {
			return OracleNoSignal, OracleCheck{Name: "decision", Details: map[string]any{"reason": "unsupported-ac-line", "line": truncate(line, 512), "error": err.Error()}}, nil
		}
		commands = append(commands, argv)
	}
	runner := d.Runner
	if runner == nil {
		runner = decisionRunnerFor(in.Sandbox)
	}
	if runner == nil {
		return OracleNoSignal, OracleCheck{Name: "decision", Details: map[string]any{"reason": "no-execution-place"}}, nil
	}
	ctx := in.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ran := 0
	for i, line := range lines {
		ran++
		out, err := runner(ctx, commands[i])
		if err != nil {
			return OracleFailed, OracleCheck{Name: "decision", Details: map[string]any{"ran": ran, "total": len(lines), "failed": line, "output": truncate(out, 512)}}, fmt.Errorf("decision line %q: %w", line, err)
		}
	}
	return OracleVerified, OracleCheck{Name: "decision", Details: map[string]any{"ran": ran, "total": len(lines)}}, nil
}

// decisionRunnerFor returns the runner that executes acceptance-criteria
// commands where sb's agent ran: on the host, in the worktree, for a
// WorktreeSandbox, and inside the container for a ContainerSandbox. It
// returns nil for anything else (no sandbox, a nil one, a kind it has no rule
// for, a worktree sandbox without a directory): the oracle then runs nothing,
// so an unrecognised sandbox can never mean "run it on the host".
func decisionRunnerFor(sb sandbox.Sandbox) func(context.Context, []string) (string, error) {
	switch sb := sb.(type) {
	case *sandbox.WorktreeSandbox:
		if sb == nil || sb.WorkDir() == "" {
			return nil
		}
		return func(ctx context.Context, argv []string) (string, error) {
			return runGoInWorktree(ctx, sb.WorkDir(), argv)
		}
	case *sandbox.ContainerSandbox:
		if sb == nil {
			return nil
		}
		return func(ctx context.Context, argv []string) (string, error) {
			return runInContainer(ctx, sb, argv)
		}
	default:
		return nil
	}
}

// runInContainer runs argv inside sb's container through the sandbox's exec
// seam, so neither the work item's text nor the agent's test code runs on the
// host. That seam takes a shell command, which a shell inside the container
// reads; every argument is single-quoted, so that shell can only start the
// program argv names. Exec leaves the worktree's .git pointer addressed
// inside the container, so the host paths are restored afterwards.
func runInContainer(ctx context.Context, sb *sandbox.ContainerSandbox, argv []string) (string, error) {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellenv.Quote(arg)
	}
	var buf bytes.Buffer
	execErr := sb.Exec(ctx, strings.Join(quoted, " "), &buf, &buf)
	return buf.String(), errors.Join(execErr, sb.RestoreHostPaths())
}

// runGoInWorktree starts the `go` program itself, never a shell, in dir, with
// the arguments of argv. argv[0] is always "go": ParseGoTestLine accepts no
// other program.
func runGoInWorktree(ctx context.Context, dir string, argv []string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", argv[1:]...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
