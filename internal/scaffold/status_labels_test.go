package scaffold

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
)

// statusLabelOffer records how often init asked and answers with a fixed
// result.
type statusLabelOffer struct {
	calls  int
	answer bool
	err    error
}

func (o *statusLabelOffer) offer() (bool, error) {
	o.calls++
	return o.answer, o.err
}

func statusLabelsConfigPath(dir string) string {
	return filepath.Join(dir, ".sandman", "config.yaml")
}

func scaffoldWithOffer(t *testing.T, dir string, offer func() (bool, error), p Prompter) string {
	t.Helper()
	var out bytes.Buffer
	opts := Options{BuildTools: "generic", Writer: &out}
	if offer != nil {
		opts.OfferStatusLabels = offer
	}
	if err := (&Scaffolder{}).Scaffold(dir, opts, p); err != nil {
		t.Fatalf("scaffold: %v", err)
	}
	return out.String()
}

func readStatusLabelsConfig(t *testing.T, dir string) []byte {
	t.Helper()
	data, err := os.ReadFile(statusLabelsConfigPath(dir))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	return data
}

// setStatusLabelsInConfig writes status_labels into an existing config.yaml
// the way an operator would, so a later init sees a preserved config that
// already carries the key.
func setStatusLabelsInConfig(t *testing.T, dir, value string) {
	t.Helper()
	path := statusLabelsConfigPath(dir)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if err := cfg.SetValue("status_labels", value); err != nil {
		t.Fatalf("set status_labels: %v", err)
	}
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
}

func TestScaffold_StatusLabelsOptInIsPersistedInANewConfig(t *testing.T) {
	dir := t.TempDir()
	offer := &statusLabelOffer{answer: true}

	scaffoldWithOffer(t, dir, offer.offer, &fakePrompter{confirm: true})

	if offer.calls != 1 {
		t.Fatalf("init offered status labels %d times, want once", offer.calls)
	}
	cfg, err := config.Load(statusLabelsConfigPath(dir))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !cfg.EffectiveStatusLabels() {
		t.Fatalf("status_labels not enabled after opting in, config:\n%s", readStatusLabelsConfig(t, dir))
	}
	if !strings.Contains(string(readStatusLabelsConfig(t, dir)), "status_labels: true") {
		t.Fatalf("config does not record status_labels: true:\n%s", readStatusLabelsConfig(t, dir))
	}
}

// Declining, failing to answer and having nobody to ask all leave the key out,
// so the default (off) stays the single source of truth.
func TestScaffold_StatusLabelsWithoutOptInWriteNoKey(t *testing.T) {
	cases := map[string]*statusLabelOffer{
		"declined":     {answer: false},
		"unanswerable": {answer: true, err: errors.New("EOF")},
	}
	for name, offer := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			scaffoldWithOffer(t, dir, offer.offer, &fakePrompter{confirm: true})

			if offer.calls != 1 {
				t.Fatalf("init offered status labels %d times, want once", offer.calls)
			}
			if strings.Contains(string(readStatusLabelsConfig(t, dir)), "status_labels") {
				t.Fatalf("config names status_labels without an opt-in:\n%s", readStatusLabelsConfig(t, dir))
			}
		})
	}

	t.Run("nobody to ask", func(t *testing.T) {
		dir := t.TempDir()
		scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})

		if strings.Contains(string(readStatusLabelsConfig(t, dir)), "status_labels") {
			t.Fatalf("config names status_labels without an opt-in:\n%s", readStatusLabelsConfig(t, dir))
		}
	})
}

// A re-init never re-asks a question the operator's config already answers,
// whichever way it was answered.
func TestScaffold_StatusLabelsAreOnlyOfferedWhenTheConfigDoesNotSetThem(t *testing.T) {
	cases := []struct {
		name      string
		preset    string
		wantAsked int
		wantValue string
	}{
		{name: "key absent", preset: "", wantAsked: 1, wantValue: "status_labels: true"},
		{name: "key true", preset: "true", wantAsked: 0, wantValue: "status_labels: true"},
		{name: "key false", preset: "false", wantAsked: 0, wantValue: "status_labels: false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})
			if tc.preset != "" {
				setStatusLabelsInConfig(t, dir, tc.preset)
			}

			offer := &statusLabelOffer{answer: true}
			scaffoldWithOffer(t, dir, offer.offer, &fakePrompter{confirm: true})

			if offer.calls != tc.wantAsked {
				t.Fatalf("init offered status labels %d times, want %d", offer.calls, tc.wantAsked)
			}
			if got := string(readStatusLabelsConfig(t, dir)); !strings.Contains(got, tc.wantValue) {
				t.Fatalf("config = \n%s\nwant it to contain %q", got, tc.wantValue)
			}
		})
	}
}

func TestScaffold_StatusLabelsOptInPatchesAPreservedConfig(t *testing.T) {
	dir := t.TempDir()
	scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})
	before, err := config.Load(statusLabelsConfigPath(dir))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	out := scaffoldWithOffer(t, dir, (&statusLabelOffer{answer: true}).offer, &fakePrompter{confirm: true})

	after, err := config.Load(statusLabelsConfigPath(dir))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !after.EffectiveStatusLabels() {
		t.Fatalf("preserved config did not gain status_labels: true:\n%s", readStatusLabelsConfig(t, dir))
	}
	if after.DefaultAgent != before.DefaultAgent || after.DefaultModel != before.DefaultModel || after.Git.BaseBranch != before.Git.BaseBranch {
		t.Fatalf("opting in changed unrelated settings: before %+v, after %+v", before, after)
	}
	if !strings.Contains(out, "Updated .sandman/config.yaml: status_labels=true") {
		t.Fatalf("init output does not report the config change:\n%s", out)
	}
}

func TestScaffold_DecliningStatusLabelsLeavesAPreservedConfigUntouched(t *testing.T) {
	dir := t.TempDir()
	scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})
	before := readStatusLabelsConfig(t, dir)

	out := scaffoldWithOffer(t, dir, (&statusLabelOffer{answer: false}).offer, &fakePrompter{confirm: true})

	if after := readStatusLabelsConfig(t, dir); !bytes.Equal(before, after) {
		t.Fatalf("declining rewrote the preserved config:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if strings.Contains(out, "status_labels") {
		t.Fatalf("init reported a status_labels change after a decline:\n%s", out)
	}
}

// Scripted answers keep their meaning: the opt-in is the last question init
// asks, after the overwrite confirmation, so `echo y | sandman init` still
// answers the overwrite prompt first.
func TestScaffold_StatusLabelsAreOfferedAfterTheOtherPrompts(t *testing.T) {
	dir := t.TempDir()
	scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})

	prompter := &fakePrompter{confirm: true}
	var askedAfter int
	scaffoldWithOffer(t, dir, func() (bool, error) {
		askedAfter = len(prompter.confirmMsgs)
		return false, nil
	}, prompter)

	if len(prompter.confirmMsgs) == 0 {
		t.Fatal("expected the overwrite confirmation on a re-init")
	}
	if askedAfter != len(prompter.confirmMsgs) {
		t.Fatalf("status labels were offered after %d of %d confirmations, want after all of them", askedAfter, len(prompter.confirmMsgs))
	}
}
