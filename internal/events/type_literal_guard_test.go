package events

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A second spelling of an event type can drift from the one the log uses, and
// nothing else would notice. Production code names types through the constants
// of this package. Tests are free to use literals: that is how they pin them.
func TestEventTypes_NoLiteralsOutsideThisPackage(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("locate the repository root: %v", err)
	}
	found, scanned, err := eventTypeLiterals(root)
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("the guard scanned no file")
	}
	if len(found) > 0 {
		t.Errorf("event types spelled outside internal/events; use the events.Type* constants, or list a file name in eventTypeFileNames:\n%s", strings.Join(found, "\n"))
	}
}

// eventTypeFileNames share the run. namespace with the event types: they are
// the files of a Run's directory.
var eventTypeFileNames = []string{"run.json", "run.log", "run.sock"}

// eventTypeText matches the run. or ci. namespace at the start of a string, or
// quoted inside a longer one such as embedded JSON. It covers undeclared types
// and bare prefixes too, because both spell a type outside this package.
var eventTypeText = regexp.MustCompile("(?:^|[\"'`])((?:run|ci)\\.[A-Za-z0-9_.*-]*)")

// eventTypeLiterals returns the string literals that spell an event type in
// the production Go files under root, and how many files it read. It parses
// each file by itself, so build tags hide nothing.
func eventTypeLiterals(root string) (found []string, scanned int, err error) {
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			// Hidden directories hold nested worktrees of other sessions.
			hidden := rel != "." && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_"))
			if hidden || name == "testdata" || rel == filepath.Join("internal", "events") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		scanned++
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(literal.Value)
			if err != nil {
				return true
			}
			for _, match := range eventTypeText.FindAllStringSubmatch(text, -1) {
				if !slices.Contains(eventTypeFileNames, match[1]) {
					found = append(found, fmt.Sprintf("%s:%d: %q", filepath.ToSlash(rel), fset.Position(literal.Pos()).Line, match[1]))
				}
			}
			return true
		})
		return nil
	})
	return found, scanned, err
}

// The guard reports a literal however it is quoted, declared or tagged. It does
// not join split strings, and it leaves prose that mentions a type alone.
func TestEventTypeLiterals(t *testing.T) {
	t.Parallel()
	planted := map[string]string{
		"internal/batch/a.go":             "package batch\n\nvar t = \"run.started\"\n",
		"internal/batch/raw.go":           "package batch\n\nvar t = `run.await`\n",
		"internal/cmd/const.go":           "package cmd\n\nconst t = \"ci.recovery.status_check\"\n",
		"internal/cmd/undeclared.go":      "package cmd\n\nvar t = \"run.paused\"\n",
		"internal/cmd/prefix.go":          "package cmd\n\nvar t = \"ci.\" + \"recovery\"\n",
		"internal/daemon/tagged.go":       "//go:build windows && e2e\n\npackage daemon\n\nvar t = \"run.retry\"\n",
		"internal/daemon/json.go":         "package daemon\n\nvar t = `{\"type\":\"run.queued\"}`\n",
		"internal/brandnew/deep/x.go":     "package deep\n\nfunc f(s string) bool { return s == \"run.blocked\" }\n",
		"internal/x/internal/events/x.go": "package events\n\nvar t = \"run.resumed\"\n",
		"scripts/tool.go":                 "package main\n\nvar t = \"run.warning\"\n",
		"main.go":                         "package main\n\nvar t = map[string]int{\"run.finished\": 1, \"run.aborted\": 2}\n",
	}
	want := []string{
		`internal/batch/a.go:3: "run.started"`,
		`internal/batch/raw.go:3: "run.await"`,
		`internal/brandnew/deep/x.go:3: "run.blocked"`,
		`internal/cmd/const.go:3: "ci.recovery.status_check"`,
		`internal/cmd/prefix.go:3: "ci."`,
		`internal/cmd/undeclared.go:3: "run.paused"`,
		`internal/daemon/json.go:3: "run.queued"`,
		`internal/daemon/tagged.go:5: "run.retry"`,
		`internal/x/internal/events/x.go:3: "run.resumed"`,
		`main.go:3: "run.finished"`,
		`main.go:3: "run.aborted"`,
		`scripts/tool.go:3: "run.warning"`,
	}
	allowed := map[string]string{
		"internal/events/types.go":            "package events\n\nconst t = \"run.started\"\n",
		"internal/batch/a_test.go":            "package batch\n\nvar u = \"run.started\"\n",
		"internal/batch/testdata/fixture.go":  "package fixture\n\nvar t = \"run.started\"\n",
		".claude/worktrees/other/a.go":        "package other\n\nvar t = \"run.started\"\n",
		"_scratch/a.go":                       "package scratch\n\nvar t = \"run.started\"\n",
		"internal/paths/names.go":             "package paths\n\nvar names = []string{\"run.json\", \"run.log\", \"run.sock\"}\n",
		"internal/paths/prose.go":             "package paths\n\n// \"run.started\" in a comment.\nvar message = \"failed to emit run.aborted event\"\n",
		"internal/paths/neighbours.go":        "package paths\n\nvar other = []string{\"batch.sock\", \"prerun.started\", \"ci-recovery\", \"running\"}\n",
		"internal/paths/run.started/notes.md": "run.started\n",
	}

	root := t.TempDir()
	for _, files := range []map[string]string{planted, allowed} {
		for name, source := range files {
			path := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	found, scanned, err := eventTypeLiterals(root)
	if err != nil {
		t.Fatal(err)
	}
	// The three allowed files under internal/paths are read too.
	if want := len(planted) + 3; scanned != want {
		t.Errorf("scanned %d files, want %d", scanned, want)
	}
	slices.Sort(found)
	slices.Sort(want)
	if !slices.Equal(found, want) {
		t.Errorf("found:\n%s\nwant:\n%s", strings.Join(found, "\n"), strings.Join(want, "\n"))
	}
}
