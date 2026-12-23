package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
)

// init sets up the CLI, so it must never write standalone_merge: the key
// switches merging on for the standalone skill, which is the operator's
// choice, not part of scaffolding.
func TestScaffoldDoesNotWriteStandaloneMerge(t *testing.T) {
	dir := t.TempDir()
	scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})

	if strings.Contains(string(readStatusLabelsConfig(t, dir)), "standalone_merge") {
		t.Fatalf("a fresh init wrote standalone_merge:\n%s", readStatusLabelsConfig(t, dir))
	}
}

// A re-init preserves the operator's merge mode the same way it preserves any
// other config value.
func TestScaffoldReInitPreservesStandaloneMerge(t *testing.T) {
	dir := t.TempDir()
	scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})

	path := filepath.Join(dir, ".sandman", "config.yaml")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if err := cfg.SetValue("standalone_merge", "auto"); err != nil {
		t.Fatalf("set standalone_merge: %v", err)
	}
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	scaffoldWithOffer(t, dir, nil, &fakePrompter{confirm: true})

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(data), "standalone_merge: auto") {
		t.Fatalf("a re-init dropped standalone_merge: auto:\n%s", data)
	}
}
