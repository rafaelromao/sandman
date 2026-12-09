package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
)

func TestRun_InvalidPhraseFileFailsBeforeAnyBatch(t *testing.T) {
	spy := &spyBatchRunner{result: &batch.Result{}}
	deps := newRunDeps(t, spy)
	quotaPath := filepath.Join(".sandman", "agent-quota.md")
	if err := os.WriteFile(quotaPath, []byte("- usage cap\nusage cap without a bullet\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd := NewRunCmd(deps)
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"42"})

	err := cmd.Execute()

	if err == nil {
		t.Fatal("run succeeded with an invalid phrase file")
	}
	for _, want := range []string{"agent-quota.md:2:", "bullet"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	if spy.called {
		t.Fatal("batch started with an invalid phrase file")
	}
}

func TestReviewCmd_InvalidPhraseFileFailsBeforeTheDaemonStarts(t *testing.T) {
	root := t.TempDir()
	quotaPath := filepath.Join(root, ".sandman", "agent-quota.md")
	if err := os.MkdirAll(filepath.Dir(quotaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(quotaPath, []byte("- usage cap\n- Usage Cap\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deps := Dependencies{ConfigStore: &fakeStore{config: &config.Config{DefaultReviewAgent: "opencode"}}, RepoRoot: root}
	reached := false
	prev := reviewDaemonRunner
	reviewDaemonRunner = func(context.Context, Dependencies, *config.Config, reviewDaemonOptions, io.Writer) error {
		reached = true
		return nil
	}
	t.Cleanup(func() { reviewDaemonRunner = prev })
	cmd := NewReviewCmd(deps)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true

	err := cmd.Execute()

	if err == nil || !strings.Contains(err.Error(), quotaPath+":2:") || !strings.Contains(err.Error(), "duplicate phrase") {
		t.Fatalf("error = %v, want the phrase file's validation error", err)
	}
	if reached {
		t.Fatal("review daemon started with an invalid phrase file")
	}
}

func TestRun_MaterializesTheShippedPhraseFileWhenMissing(t *testing.T) {
	spy := &spyBatchRunner{result: &batch.Result{}}
	deps := newRunDeps(t, spy)
	cmd := NewRunCmd(deps)
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"42"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("run: %v\n%s", err, output.String())
	}

	data, err := os.ReadFile(filepath.Join(".sandman", "agent-quota.md"))
	if err != nil || string(data) != agentquota.DefaultMarkdown() {
		t.Fatalf("phrase file not materialized from the shipped default: %v", err)
	}
}
