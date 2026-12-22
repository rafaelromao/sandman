package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

// initLabeler is the label-creating seam `sandman init` uses. It records the
// definitions it was asked to ensure and the config.yaml as it stood at each
// call, so a test can tell the opt-in was persisted before any GitHub write.
type initLabeler struct {
	ensured        []github.StatusLabel
	configAtEnsure []string
	configPath     string
	ensureErr      error
	otherCalls     int
}

func (l *initLabeler) EnsureLabel(_ context.Context, label github.StatusLabel) error {
	l.ensured = append(l.ensured, label)
	data, _ := os.ReadFile(l.configPath)
	l.configAtEnsure = append(l.configAtEnsure, string(data))
	return l.ensureErr
}

func (l *initLabeler) AddIssueLabel(context.Context, int, string) error {
	l.otherCalls++
	return nil
}

func (l *initLabeler) RemoveIssueLabel(context.Context, int, string) error {
	l.otherCalls++
	return nil
}

// labelingGitHubClient is a github.Client that also offers the label
// capability, the way the real CLI client does.
type labelingGitHubClient struct {
	*fakeGitHubClient
	*initLabeler
}

type initRun struct {
	dir     string
	out     string
	errOut  string
	err     error
	labeler *initLabeler
}

func runInit(t *testing.T, dir, stdin string, labeler *initLabeler, args ...string) initRun {
	t.Helper()
	t.Chdir(dir)
	if labeler != nil {
		labeler.configPath = filepath.Join(dir, ".sandman", "config.yaml")
	}
	var opts []InitOption
	if labeler != nil {
		opts = append(opts, WithLabelEnsurer(labeler))
	}
	installInitHostVersion(t, "2.1.2")
	opts = append(opts, WithHostVersion(hermeticHostVersion), WithAssetAvailable(hermeticAssetAvailable), WithReleaseChecksums(hermeticReleaseChecksums), WithHostAgentOnPath(hermeticHostAgentOnPath))

	var out, errOut bytes.Buffer
	cmd := NewInitCmd(opts...)
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append([]string{"--build-tools", "generic"}, args...))
	err := cmd.Execute()
	return initRun{dir: dir, out: out.String(), errOut: errOut.String(), err: err, labeler: labeler}
}

func (r initRun) config(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	return string(data)
}

func TestInit_OptingInEnablesStatusLabelsAndCreatesBothLabels(t *testing.T) {
	labeler := &initLabeler{}
	run := runInit(t, t.TempDir(), "y\n", labeler)
	if run.err != nil {
		t.Fatalf("init: %v", run.err)
	}

	cfg, err := config.Load(filepath.Join(run.dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !cfg.EffectiveStatusLabels() {
		t.Fatalf("status_labels not enabled after opting in:\n%s", run.config(t))
	}
	if !reflect.DeepEqual(labeler.ensured, github.StatusLabels()) {
		t.Fatalf("init ensured %+v, want both fixed status labels %+v", labeler.ensured, github.StatusLabels())
	}
	for i, snapshot := range labeler.configAtEnsure {
		if !strings.Contains(snapshot, "status_labels: true") {
			t.Fatalf("label %d was created before the opt-in was persisted; config then:\n%s", i, snapshot)
		}
	}
	if labeler.otherCalls != 0 {
		t.Fatalf("init touched issues (%d add/remove calls); it may only create labels", labeler.otherCalls)
	}
	if !strings.Contains(run.out, "status_labels") {
		t.Fatalf("init output never offered the setting:\n%s", run.out)
	}
}

// Declining, a blank answer and an exhausted stdin all mean "no": the default
// stays off and GitHub is never touched.
func TestInit_NotOptingInMakesNoLabelCalls(t *testing.T) {
	cases := map[string]string{
		"declined":     "n\n",
		"blank answer": "\n",
		"empty stdin":  "",
	}
	for name, stdin := range cases {
		t.Run(name, func(t *testing.T) {
			labeler := &initLabeler{}
			run := runInit(t, t.TempDir(), stdin, labeler)
			if run.err != nil {
				t.Fatalf("init: %v", run.err)
			}
			if len(labeler.ensured) != 0 || labeler.otherCalls != 0 {
				t.Fatalf("init made label calls without an opt-in: %+v", labeler)
			}
			if strings.Contains(run.config(t), "status_labels") {
				t.Fatalf("config names status_labels without an opt-in:\n%s", run.config(t))
			}
		})
	}
}

// Creating the labels is a convenience, not a requirement: the runtime creates
// a missing label on first use, so a GitHub failure never fails init and never
// undoes the opt-in.
func TestInit_LabelCreationFailureOnlyWarns(t *testing.T) {
	labeler := &initLabeler{ensureErr: errors.New("gh label create: HTTP 403")}
	run := runInit(t, t.TempDir(), "y\n", labeler)

	if run.err != nil {
		t.Fatalf("a label creation failure must not fail init, got %v", run.err)
	}
	if !strings.Contains(run.config(t), "status_labels: true") {
		t.Fatalf("the opt-in was lost after a label failure:\n%s", run.config(t))
	}
	if !strings.Contains(run.errOut, "HTTP 403") || !strings.Contains(strings.ToLower(run.errOut), "warning") {
		t.Fatalf("init did not warn about the failed label creation; stderr:\n%s", run.errOut)
	}
}

func TestInit_OptingInWithoutALabelerStillEnablesTheSetting(t *testing.T) {
	run := runInit(t, t.TempDir(), "y\n", nil)
	if run.err != nil {
		t.Fatalf("init: %v", run.err)
	}
	if !strings.Contains(run.config(t), "status_labels: true") {
		t.Fatalf("status_labels not enabled:\n%s", run.config(t))
	}
}

// A re-init never re-asks a question the existing config already answers, so
// it does not touch GitHub again either.
func TestInit_ReinitWhoseConfigAlreadySetsStatusLabelsAsksNothing(t *testing.T) {
	for _, existing := range []string{"true", "false"} {
		t.Run(existing, func(t *testing.T) {
			dir := t.TempDir()
			if run := runInit(t, dir, "", nil); run.err != nil {
				t.Fatalf("first init: %v", run.err)
			}
			path := filepath.Join(dir, ".sandman", "config.yaml")
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.SetValue("status_labels", existing); err != nil {
				t.Fatal(err)
			}
			if err := config.Save(path, cfg); err != nil {
				t.Fatal(err)
			}

			labeler := &initLabeler{}
			// The only prompt left is the overwrite confirmation.
			run := runInit(t, dir, "y\ny\n", labeler)
			if run.err != nil {
				t.Fatalf("re-init: %v", run.err)
			}
			if len(labeler.ensured) != 0 {
				t.Fatalf("re-init created labels although status_labels is already %s: %+v", existing, labeler.ensured)
			}
			if !strings.Contains(run.config(t), "status_labels: "+existing) {
				t.Fatalf("re-init changed status_labels away from %s:\n%s", existing, run.config(t))
			}
		})
	}
}

// Scripted answers keep their meaning: the overwrite confirmation is still the
// first prompt of a re-init, and the opt-in is the last.
func TestInit_ReinitKeepsTheOverwritePromptFirst(t *testing.T) {
	dir := t.TempDir()
	if run := runInit(t, dir, "", nil); run.err != nil {
		t.Fatalf("first init: %v", run.err)
	}

	labeler := &initLabeler{}
	run := runInit(t, dir, "y\nn\n", labeler)
	if run.err != nil {
		t.Fatalf("re-init: %v", run.err)
	}
	if strings.Contains(run.config(t), "status_labels") || len(labeler.ensured) != 0 {
		t.Fatalf("the second answer (n) should have declined the opt-in; config:\n%s", run.config(t))
	}

	labeler = &initLabeler{}
	run = runInit(t, dir, "y\ny\n", labeler)
	if run.err != nil {
		t.Fatalf("re-init: %v", run.err)
	}
	if !strings.Contains(run.config(t), "status_labels: true") || len(labeler.ensured) != 2 {
		t.Fatalf("the second answer (y) should have opted in; config:\n%s\nensured %+v", run.config(t), labeler.ensured)
	}
}

// Production wires the label capability from the injected GitHub client, and a
// client without it still lets init finish.
func TestInitViaRoot_CreatesLabelsThroughTheInjectedGitHubClient(t *testing.T) {
	cases := map[string]struct {
		client      func(*initLabeler) github.Client
		wantEnsured int
	}{
		"client with label capability": {
			client: func(l *initLabeler) github.Client {
				return &labelingGitHubClient{fakeGitHubClient: &fakeGitHubClient{}, initLabeler: l}
			},
			wantEnsured: 2,
		},
		"client without label capability": {
			client:      func(*initLabeler) github.Client { return &fakeGitHubClient{} },
			wantEnsured: 0,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			installInitHostVersion(t, "2.1.2")
			labeler := &initLabeler{configPath: filepath.Join(dir, ".sandman", "config.yaml")}
			deps := newTestDeps(t)
			deps.GitHubClient = tc.client(labeler)

			root := NewRootCmd(deps)
			var buf bytes.Buffer
			root.SetOut(&buf)
			root.SetErr(&buf)
			root.SetIn(strings.NewReader("y\n"))
			root.SetArgs([]string{"init", "--build-tools", "generic"})
			if err := root.Execute(); err != nil {
				t.Fatalf("init: %v\n%s", err, buf.String())
			}

			if len(labeler.ensured) != tc.wantEnsured {
				t.Fatalf("ensured %d labels, want %d", len(labeler.ensured), tc.wantEnsured)
			}
			data, err := os.ReadFile(labeler.configPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "status_labels: true") {
				t.Fatalf("status_labels not enabled:\n%s", data)
			}
		})
	}
}
