package main

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// commentAuthorGate is the condition claude.yml applies: only the owner,
// organization members and collaborators can start a comment-triggered agent.
const commentAuthorGate = `contains(fromJSON('["OWNER","MEMBER","COLLABORATOR"]'), github.event.comment.author_association)`

type openCodeJob struct {
	If string `yaml:"if"`
}

type openCodeWorkflow struct {
	Jobs map[string]openCodeJob `yaml:"jobs"`
}

func readOpenCodeJob(t *testing.T) openCodeJob {
	t.Helper()
	data, err := os.ReadFile("../.github/workflows/opencode.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow openCodeWorkflow
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	job, ok := workflow.Jobs["opencode"]
	if !ok {
		t.Fatal("opencode.yml lacks the opencode job")
	}
	return job
}

// splitTopLevel splits a GitHub expression on operator ("&&" or "||") where it
// appears outside parentheses and single-quoted strings, collapsing whitespace
// in each operand. A quoted quote ('') toggles twice and so stays quoted.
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
	// One disjunct whose conjuncts include the gate: no trigger path skips it.
	disjuncts := splitTopLevel(job.If, "||")
	if len(disjuncts) != 1 || !slices.Contains(splitTopLevel(disjuncts[0], "&&"), commentAuthorGate) {
		t.Fatalf("opencode job if must AND %s with every trigger; got %q", commentAuthorGate, job.If)
	}
	for _, trigger := range []string{
		"contains(github.event.comment.body, ' /oc')",
		"startsWith(github.event.comment.body, '/oc')",
		"contains(github.event.comment.body, ' /opencode')",
		"startsWith(github.event.comment.body, '/opencode')",
	} {
		if !strings.Contains(job.If, trigger) {
			t.Errorf("opencode job if lost trigger %s", trigger)
		}
	}
}
