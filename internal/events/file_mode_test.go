package events

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestJSONLLoggerCreatesOwnerOnlyFiles(t *testing.T) {
	testenv.ClearUmask(t)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log := &JSONLLogger{Path: path}

	logThenQuarantine(t, log)

	for _, file := range []string{path, path + ".lock", path + ".malformed"} {
		testenv.RequireMode(t, file, 0o600)
	}
}

// Modes apply when a file is created. A file that already exists keeps the mode
// its owner gave it, and a symlinked log keeps working without any chmod of
// its target.
func TestJSONLLoggerKeepsModesOfExistingFiles(t *testing.T) {
	testenv.ClearUmask(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	target := filepath.Join(dir, "linked.jsonl")
	existing := map[string]os.FileMode{target: 0o644, path + ".lock": 0o640, path + ".malformed": 0o644}
	for file, mode := range existing {
		if err := os.WriteFile(file, nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}

	logThenQuarantine(t, &JSONLLogger{Path: path})

	for file, mode := range existing {
		testenv.RequireMode(t, file, mode)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("event log link was replaced: %v, %v", info, err)
	}
}

// logThenQuarantine appends an event and a torn line, then reads, which writes
// the torn line to the sidecar.
func logThenQuarantine(t *testing.T, log *JSONLLogger) {
	t.Helper()
	if err := log.Log(Event{Type: "run.started", RunID: "run-1"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(log.Path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{torn\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	events, err := log.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].RunID != "run-1" {
		t.Fatalf("events = %+v, want the one logged", events)
	}
}
