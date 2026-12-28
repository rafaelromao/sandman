package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const modulePath = "github.com/rafaelromao/sandman/"

// go test passes when -run matches nothing, so a test that moves to another
// package can leave the gate that names it without anyone noticing. Every test
// a selector names must be defined in a package that selector runs.
func TestSelectorsRunThePackagesOfTheTestsTheyName(t *testing.T) {
	defined := testFunctionsByPackage(t)
	browser := "^(" + strings.Join(strings.Fields(readRepositoryFile(t, "portal_browser_tests.txt")), "|") + ")$"
	workflows, err := filepath.Glob("../.github/workflows/*.yml")
	if err != nil {
		t.Fatal(err)
	}
	command := regexp.MustCompile(`go test (.*) -run '(\^[^']*\$)'`)
	selectors := 0
	for _, path := range append(workflows, "../Makefile") {
		source := strings.ReplaceAll(withLocalActions(t, readRepositoryFile(t, path)), "\\\n", " ")
		source = strings.ReplaceAll(source, "$(PORTAL_BROWSER_TESTS)", browser)
		source = strings.ReplaceAll(source, "$$", "$")
		for _, match := range command.FindAllStringSubmatch(source, -1) {
			selectors++
			var packages []string
			for _, word := range strings.Fields(match[1]) {
				if strings.HasPrefix(word, "./") {
					packages = append(packages, strings.TrimPrefix(word, "./"))
				}
			}
			for _, name := range namesInPattern(t, match[2]) {
				if !definedInAny(defined, packages, name) {
					t.Errorf("%s: %s is not defined in %s", filepath.Base(path), name, strings.Join(packages, ", "))
				}
			}
		}
	}
	if selectors == 0 {
		t.Fatal("no go test selector found in the workflows and the Makefile")
	}
}

// The release report fails a scenario it cannot find in its package, but only
// during release validation.
func TestReleaseScenariosNameThePackageThatDefinesThem(t *testing.T) {
	var manifest struct {
		Scenarios []struct{ Package, Test, Tier string }
	}
	if err := json.Unmarshal([]byte(readRepositoryFile(t, "release_scenarios.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	defined := testFunctionsByPackage(t)
	for _, scenario := range manifest.Scenarios {
		name, _, _ := strings.Cut(scenario.Test, "/")
		if !defined[strings.TrimPrefix(scenario.Package, modulePath)][name] {
			t.Errorf("%s scenario %s is not defined in %s", scenario.Tier, name, scenario.Package)
		}
	}
}

// testFunctionsByPackage maps each package directory below the repository root
// to its test functions, whatever build tags their files carry.
func testFunctionsByPackage(t *testing.T) map[string]map[string]bool {
	t.Helper()
	defined := make(map[string]map[string]bool)
	for _, root := range []string{"../cmd", "../internal", "../scripts"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			dir := strings.TrimPrefix(filepath.ToSlash(filepath.Dir(path)), "../")
			if defined[dir] == nil {
				defined[dir] = make(map[string]bool)
			}
			for _, declaration := range file.Decls {
				if fn, ok := declaration.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") {
					defined[dir][fn.Name.Name] = true
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return defined
}

func definedInAny(defined map[string]map[string]bool, packages []string, name string) bool {
	for _, pattern := range packages {
		parent, recursive := strings.CutSuffix(pattern, "...")
		for dir, names := range defined {
			if names[name] && (dir == pattern || recursive && strings.HasPrefix(dir+"/", parent)) {
				return true
			}
		}
	}
	return false
}

// namesInPattern lists the test names an anchored -run pattern spells out with
// groups and alternation, for example ^Test(A|B_(C|D))$.
func namesInPattern(t *testing.T, pattern string) []string {
	t.Helper()
	rest := strings.TrimSuffix(strings.TrimPrefix(pattern, "^"), "$")
	var alternatives func() []string
	alternatives = func() []string {
		var names []string
		current := []string{""}
		for rest != "" && rest[0] != ')' {
			next := rest[0]
			rest = rest[1:]
			suffixes := []string{string(next)}
			switch {
			case next == '|':
				names, current = append(names, current...), []string{""}
				continue
			case next == '(':
				suffixes = alternatives()
				if rest == "" {
					t.Fatalf("-run pattern %s has an open group", pattern)
				}
				rest = rest[1:]
			case regexp.QuoteMeta(string(next)) != string(next):
				t.Fatalf("-run pattern %s does not spell out test names", pattern)
			}
			var longer []string
			for _, prefix := range current {
				for _, suffix := range suffixes {
					longer = append(longer, prefix+suffix)
				}
			}
			current = longer
		}
		return append(names, current...)
	}
	names := alternatives()
	if rest != "" {
		t.Fatalf("-run pattern %s closes a group it did not open", pattern)
	}
	return names
}
