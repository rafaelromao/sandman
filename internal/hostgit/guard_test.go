package hostgit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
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
	var offenders []string
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "testdata" {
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
	for _, offender := range offenders {
		t.Errorf("%s builds a git command without hostgit.Command or hostgit.CommandContext", offender)
	}
}

// rawGitCommands reports each exec.Command("git", ...) and
// exec.CommandContext(ctx, "git", ...) call in the file at path.
func rawGitCommands(t *testing.T, root, path string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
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
		return nil
	}
	var found []string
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
				rel, _ := filepath.Rel(root, path)
				found = append(found, rel+":"+strconv.Itoa(fset.Position(call.Pos()).Line))
			}
		}
		return true
	})
	return found
}
