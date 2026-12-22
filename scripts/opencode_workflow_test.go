package main

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// commentAuthorGate is the condition claude.yml applies: only the owner,
// organization members and collaborators can start a comment-triggered agent.
const commentAuthorGate = `contains(fromJSON('["OWNER","MEMBER","COLLABORATOR"]'), github.event.comment.author_association)`

const openCodeWorkflowPath = "../.github/workflows/opencode.yml"

type openCodeStep struct {
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

type openCodeJob struct {
	If          string `yaml:"if"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress *bool  `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Steps []openCodeStep `yaml:"steps"`
}

type openCodeWorkflow struct {
	Concurrency any                    `yaml:"concurrency"`
	Jobs        map[string]openCodeJob `yaml:"jobs"`
}

func readOpenCodeWorkflow(t *testing.T) openCodeWorkflow {
	t.Helper()
	data, err := os.ReadFile(openCodeWorkflowPath)
	if err != nil {
		t.Fatal(err)
	}
	var workflow openCodeWorkflow
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if _, ok := workflow.Jobs["opencode"]; !ok {
		t.Fatal("opencode.yml lacks the opencode job")
	}
	return workflow
}

func readOpenCodeJob(t *testing.T) openCodeJob {
	t.Helper()
	return readOpenCodeWorkflow(t).Jobs["opencode"]
}

// splitTopLevel splits a GitHub expression on operator ("&&" or "||") where it
// appears outside parentheses and single-quoted strings, collapsing whitespace
// in each operand. A doubled quote inside a string toggles twice, so the
// string stays quoted.
func splitTopLevel(expression, operator string) []string {
	var operands []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(expression); i++ {
		switch c := expression[i]; {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && strings.HasPrefix(expression[i:], operator):
			operands = append(operands, strings.Join(strings.Fields(expression[start:i]), " "))
			start = i + len(operator)
			i += len(operator) - 1
		}
	}
	return append(operands, strings.Join(strings.Fields(expression[start:]), " "))
}

func TestSplitTopLevel(t *testing.T) {
	for _, tc := range []struct {
		expression, operator string
		want                 []string
	}{
		{"a", "&&", []string{"a"}},
		{"a && b", "&&", []string{"a", "b"}},
		{"a && b || c", "||", []string{"a && b", "c"}},
		{"a && b || c", "&&", []string{"a", "b || c"}},
		{"(a || b) && c", "||", []string{"(a || b) && c"}},
		{"f('x && y') && (z)", "&&", []string{"f('x && y')", "(z)"}},
		{"f('it''s || so') || g", "||", []string{"f('it''s || so')", "g"}},
		{"a &&\n  (b ||\n  c)\n", "&&", []string{"a", "(b || c)"}},
	} {
		if got := splitTopLevel(tc.expression, tc.operator); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("splitTopLevel(%q, %q) = %q, want %q", tc.expression, tc.operator, got, tc.want)
		}
	}
}

func TestOpenCodeWorkflowRunsOnlyForTrustedCommenters(t *testing.T) {
	job := readOpenCodeJob(t)
	// One disjunct of exactly two conjuncts, the gate and the triggers: no
	// trigger path skips the gate.
	disjuncts := splitTopLevel(job.If, "||")
	if len(disjuncts) != 1 {
		t.Fatalf("opencode job if must be the gate ANDed with the triggers; got %q", job.If)
	}
	conjuncts := splitTopLevel(disjuncts[0], "&&")
	gate := slices.Index(conjuncts, commentAuthorGate)
	if len(conjuncts) != 2 || gate < 0 {
		t.Fatalf("opencode job if must AND %s with the triggers; got %q", commentAuthorGate, conjuncts)
	}
	triggers := strings.TrimSuffix(strings.TrimPrefix(conjuncts[1-gate], "("), ")")
	want := []string{
		"contains(github.event.comment.body, ' /oc')",
		"startsWith(github.event.comment.body, '/oc')",
		"contains(github.event.comment.body, ' /opencode')",
		"startsWith(github.event.comment.body, '/opencode')",
	}
	if got := splitTopLevel(triggers, "||"); !reflect.DeepEqual(got, want) {
		t.Errorf("opencode triggers = %q, want %q", got, want)
	}
}

func TestOpenCodeWorkflowPassesOnlyInputsTheActionDefines(t *testing.T) {
	// The inputs of action.yml in anomalyco/opencode/github at the pinned
	// github-v1.2.19 commit. Revisit this list when the pin moves.
	defined := []string{"model", "agent", "share", "prompt", "use_github_token", "mentions", "variant", "oidc_base_url"}
	step := openCodeActionStep(t, readOpenCodeJob(t))
	for input := range step.With {
		if !slices.Contains(defined, input) {
			t.Errorf("the opencode action does not define input %s", input)
		}
	}
	if step.With["model"] != "opencode/big-pickle" {
		t.Errorf("model = %q, want opencode/big-pickle", step.With["model"])
	}
}

func TestOpenCodeWorkflowExposesOnlyTheModelProviderSecret(t *testing.T) {
	// The opencode provider of the configured opencode/ model reads this key.
	want := map[string]string{"OPENCODE_API_KEY": "${{ secrets.OPENCODE_API_KEY }}"}
	if env := openCodeActionStep(t, readOpenCodeJob(t)).Env; !reflect.DeepEqual(env, want) {
		t.Errorf("opencode step env = %v, want only %v", env, want)
	}
	data, err := os.ReadFile(openCodeWorkflowPath)
	if err != nil {
		t.Fatal(err)
	}
	// Any other use of the secrets context, such as secrets['X'] or
	// toJSON(secrets), matches as a bare "secrets" and fails.
	secret := regexp.MustCompile(`\bsecrets\b(\.\w+)?`)
	for _, expression := range regexp.MustCompile(`\$\{\{[^}]*\}\}`).FindAllString(string(data), -1) {
		for _, reference := range secret.FindAllString(expression, -1) {
			if reference != "secrets.OPENCODE_API_KEY" {
				t.Errorf("opencode.yml uses %s in %s", reference, expression)
			}
		}
	}
}

func TestOpenCodeWorkflowNeverRunsTwoJobsForOneIssueOrPullRequest(t *testing.T) {
	workflow := readOpenCodeWorkflow(t)
	// A workflow-level group would also take runs whose job is skipped, so an
	// unrelated comment could cancel a pending OpenCode job.
	if workflow.Concurrency != nil {
		t.Error("opencode.yml must not set workflow-level concurrency")
	}
	concurrency := workflow.Jobs["opencode"].Concurrency
	// Groups are repository-wide: the prefix keeps them apart from claude.yml's.
	if want := "opencode-${{ github.event.issue.number || github.event.pull_request.number }}"; concurrency.Group != want {
		t.Errorf("opencode job concurrency group = %q, want %q", concurrency.Group, want)
	}
	if concurrency.CancelInProgress == nil || *concurrency.CancelInProgress {
		t.Error("opencode job must set cancel-in-progress: false so a running job finishes")
	}
}

// openCodeActionStep finds the step by action path, not by SHA or comment, so
// a pin bump does not break the contract.
func openCodeActionStep(t *testing.T, job openCodeJob) openCodeStep {
	t.Helper()
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, "anomalyco/opencode/github@") {
			return step
		}
	}
	t.Fatal("the opencode job does not run anomalyco/opencode/github")
	return openCodeStep{}
}
