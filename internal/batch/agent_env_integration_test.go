package batch

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/shellenv"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// A Run with a real worktree and a real shell: the agent sees the configured
// value on the launch that fails and on the retry, and the value is in no
// event, log or other file Sandman writes.
func TestRunExecutor_ConfiguredEnvironmentReachesOnlyTheAgent(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	if err := os.WriteFile(".gitignore", []byte(".sandman/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".gitignore")
	runGit(t, dir, "commit", "-m", "exclude runtime state")

	const value = "invented token with 'quotes'\nand a second line"
	seen := filepath.Join(t.TempDir(), "seen")
	script := filepath.Join(t.TempDir(), "agent.sh")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
printf '%s\n--\n' "$DEMO_TOKEN" >> "$1"
echo agent-ran
[ "$(grep -c '^--$' "$1")" -gt 1 ]
`), 0o755); err != nil {
		t.Fatal(err)
	}

	cleanup := false
	eventsPath := filepath.Join(dir, ".sandman", "events.jsonl")
	if err := os.MkdirAll(filepath.Dir(eventsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	var errorLog, output bytes.Buffer
	o := newTestOrchestrator(&fakeGitHubClient{}, &prompt.Engine{}, nil, &events.JSONLLogger{Path: eventsPath}, WithErrorLog(&errorLog))
	row := RowSpec{
		BatchID: orchTestRunTS + "-" + orchTestRunShortID, RunID: orchTestRunTS + "-" + orchTestRunShortID + "-prompt",
		BaseBranch: "main", Branches: map[int]string{0: "agent-env"},
		RenderCfg:    prompt.RenderConfig{PromptFlag: "# Task\n\nPrint the environment"},
		OutputWriter: &output,
	}
	bc := BatchConfig{
		Cfg:              &config.Config{WorktreeDir: filepath.Join(dir, ".sandman", "worktrees"), CleanupWorktrees: &cleanup},
		IdentityResolver: newPromptOnlyIdentityResolver(dir), AgentName: "demo", SandboxMode: "worktree", Retries: 1,
		AgentCfg: config.Agent{
			Command: shellenv.Quote(script) + " " + shellenv.Quote(seen),
			Env:     map[string]string{"DEMO_TOKEN": value},
		},
	}

	result, started := o.newRunExecutor(t.Context(), bc, defaultSandboxFactory{}, nil).Execute(t.Context(), row)

	if !started || result.Status != "success" || result.RetriesTotal != 2 {
		t.Fatalf("result = %+v, started = %v, want success on the retry", result, started)
	}
	launches, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat(value+"\n--\n", 2); string(launches) != want {
		t.Errorf("the agent saw %q, want %q", launches, want)
	}

	for name, text := range map[string]string{"result": fmt.Sprintf("%+v", result), "error log": errorLog.String(), "output": output.String()} {
		if strings.Contains(text, "invented token") {
			t.Errorf("the %s shows the value: %s", name, text)
		}
	}
	files := 0
	err = filepath.WalkDir(filepath.Join(dir, ".sandman"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		if bytes.Contains(data, []byte("invented token")) {
			t.Errorf("%s shows the value", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(o.layout.RunLogPath(row.BatchID, row.RunID))
	if err != nil || !strings.Contains(string(log), "agent-ran") {
		t.Fatalf("run log = %q (err: %v), want the agent's output", log, err)
	}
	if data, err := os.ReadFile(eventsPath); err != nil || !bytes.Contains(data, []byte(`"run.finished"`)) || files < 3 {
		t.Fatalf("events = %s (err: %v), files = %d, want a finished Run on disk", data, err, files)
	}
}
