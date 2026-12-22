package hostgit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every git command Sandman runs on the host must carry the hardening
// options, so production code builds it only through this package.
func TestProductionCodeBuildsHostGitCommandsOnlyThroughHostgit(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	self, err := filepath.Abs("hostgit.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, offender := range productionRawGitCommands(t, root, self) {
		t.Error(offender)
	}
}

// The guard reads the files the go tool builds, so a checkout left under a
// gitignored directory such as .sandman/worktrees is not production code.
func TestProductionRawGitCommandsSkipsWhatTheGoToolIgnores(t *testing.T) {
	root := t.TempDir()
	raw := "package p\n\nimport \"os/exec\"\n\nvar _ = exec.Command(\"git\", \"status\")\n\nvar _ = []string{\"fetch\", \"--recurse-submodules=yes\"}\n\nvar _ = []string{\"status\", \"--ignore-submodules=none\", \"--no-quiet\", \"--submodule=log\", \"--no-force\", \"--checkout\", \"--stat\", \"--autostash\"}\n"
	for _, rel := range []string{
		"internal/pkg/a.go",
		"internal/pkg/a_test.go",
		"internal/pkg/testdata/b.go",
		"internal/.sandman/worktrees/x/internal/c.go",
		"internal/_scratch/d.go",
		"cmd/.hidden/e.go",
	} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := productionRawGitCommands(t, root, "")
	a := filepath.FromSlash("internal/pkg/a.go")
	const overrides = ", which overrides an option hostgit adds to keep Git out of submodules and other worktrees"
	want := []string{
		a + ":7 passes --recurse-submodules, which overrides hostgit's submodule.recurse=false and fetch.recurseSubmodules=false",
		a + ":9 passes --ignore-submodules=none" + overrides,
		a + ":9 passes --no-quiet" + overrides,
		a + ":9 passes --submodule=log" + overrides,
		a + ":9 passes --no-force" + overrides,
		a + ":9 passes --checkout" + overrides,
		a + ":9 passes --stat" + overrides,
		a + ":9 passes --autostash" + overrides,
		a + ":5 builds a git command without hostgit.Command or hostgit.CommandContext",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("offenders = %q, want %q", got, want)
	}
}

// productionRawGitCommands reports the raw git commands and the flags that
// override hostgit's in the production Go files under root's
// internal and cmd directories, other than self. Like the go tool, it skips
// testdata and directories whose names start with . or _.
func productionRawGitCommands(t *testing.T, root, self string) []string {
	t.Helper()
	var offenders []string
	for _, dir := range []string{"internal", "cmd"} {
		top := filepath.Join(root, dir)
		err := filepath.WalkDir(top, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				name := entry.Name()
				if path != top && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || path == self {
				return nil
			}
			offenders = append(offenders, rawGitCommands(t, root, path)...)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return offenders
}

// rawGitCommands reports each exec.Command("git", ...) and
// exec.CommandContext(ctx, "git", ...) call in the file at path, and each
// string that is a flag overriding the configuration and options hostgit sets
// to keep Sandman's commands out of submodules and other worktrees.
func rawGitCommands(t *testing.T, root, path string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	rel, _ := filepath.Rel(root, path)
	var found []string
	ast.Inspect(file, func(node ast.Node) bool {
		if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING {
			value, _ := strconv.Unquote(literal.Value)
			at := rel + ":" + strconv.Itoa(fset.Position(literal.Pos()).Line)
			switch {
			case strings.HasPrefix(value, "--recurse-submodules"):
				found = append(found, at+" passes --recurse-submodules, which overrides hostgit's submodule.recurse=false and fetch.recurseSubmodules=false")
			case strings.HasPrefix(value, "--ignore-submodules"), strings.HasPrefix(value, "--submodule="),
				slices.Contains([]string{"--submodule", "--no-quiet", "--no-force", "--checkout", "--stat", "--summary", "--autostash"}, value):
				found = append(found, at+" passes "+value+", which overrides an option hostgit adds to keep Git out of submodules and other worktrees")
			}
		}
		return true
	})
	execName := ""
	for _, spec := range file.Imports {
		if importPath, _ := strconv.Unquote(spec.Path.Value); importPath == "os/exec" {
			execName = "exec"
			if spec.Name != nil {
				execName = spec.Name.Name
			}
		}
	}
	if execName == "" {
		return found
	}
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := selector.X.(*ast.Ident)
		if !ok || pkg.Name != execName {
			return true
		}
		program := -1
		switch selector.Sel.Name {
		case "Command":
			program = 0
		case "CommandContext":
			program = 1
		}
		if program < 0 || len(call.Args) <= program {
			return true
		}
		if literal, ok := call.Args[program].(*ast.BasicLit); ok && literal.Kind == token.STRING {
			if name, _ := strconv.Unquote(literal.Value); name == "git" {
				found = append(found, rel+":"+strconv.Itoa(fset.Position(call.Pos()).Line)+" builds a git command without hostgit.Command or hostgit.CommandContext")
			}
		}
		return true
	})
	return found
}
