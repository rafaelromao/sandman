package main

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestClaudeWorkflowScopesConcurrencyToConditionalJob(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/claude.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Concurrency yaml.Node `yaml:"concurrency"`
		Jobs        map[string]struct {
			If          string         `yaml:"if"`
			Concurrency map[string]any `yaml:"concurrency"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if !workflow.Concurrency.IsZero() {
		t.Error("claude.yml must not set workflow-level concurrency")
	}
	job, ok := workflow.Jobs["claude"]
	if !ok || strings.TrimSpace(job.If) == "" {
		t.Fatal("claude.yml must gate the claude job with an if condition")
	}
	const group = "claude-${{ github.event.issue.number || github.event.pull_request.number }}"
	if got := job.Concurrency["group"]; got != group {
		t.Errorf("claude job concurrency group = %v, want %q", got, group)
	}
	if got := job.Concurrency["cancel-in-progress"]; got != false {
		t.Errorf("claude job cancel-in-progress = %v, want false", got)
	}
}
