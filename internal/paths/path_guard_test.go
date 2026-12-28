package paths

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// definitions are the only expressions that may spell the path of a worktree's
// Task or of the default worktree directory.
var definitions = []string{
	`internal/config/config.go: ".sandman/worktrees"`,
	`internal/paths/paths.go: filepath.Join(worktreeDir, ".sandman", "task.md")`,
}

// A path that is built by hand can drift from the one that every other reader
// uses, and nothing else would notice. Tests are free to spell it: that is how
// they pin it.
func TestTaskAndWorktreePaths_AreSpelledOnce(t *testing.T) {
	missing := slices.Clone(definitions)
	for _, built := range handBuiltPaths(t, filepath.Join("..", ".."), "github.com/rafaelromao/sandman") {
		if index := slices.Index(missing, built.file+": "+built.expr); index >= 0 {
			missing = slices.Delete(missing, index, index+1)
			continue
		}
		t.Errorf("%s:%d: %s builds a path by hand; use WorktreeTaskPath, RelativeTaskPath or DefaultWorktreeDir of internal/paths, or config.DefaultWorktreeDir",
			built.file, built.line, built.expr)
	}
	if len(missing) > 0 {
		t.Errorf("the guard does not find %q; if you moved, renamed or removed it on purpose, update definitions in this file, otherwise repair the guard, because it misses copies too", missing)
	}
}

// Every line of the planted module that the guard must report carries the
// mark. Reporting any other line fails too.
func TestPathGuard_ReportsThePlantedLines(t *testing.T) {
	root := filepath.Join("testdata", "path_guard")
	var want, got []string
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(file)
		for index, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "// built") {
				relative, _ := filepath.Rel(root, file)
				want = append(want, fmt.Sprintf("%s:%d", filepath.ToSlash(relative), index+1))
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, built := range handBuiltPaths(t, root, "example.com/planted") {
		got = append(got, fmt.Sprintf("%s:%d", built.file, built.line))
	}
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

// handBuilt is an expression that spells a guarded path.
type handBuilt struct {
	file string // relative to the module, with slashes
	line int
	expr string
}

// handBuiltPaths returns every expression in the non-test code of the module
// at root that builds .sandman/task.md or .sandman/worktrees, on its own or as
// part of a longer path. It reads every file, whatever its build tags. Like the
// go tool, it skips testdata and the directories whose names start with . or _.
//
// A name counts as the value it is declared with. These copies are not seen:
//   - one with a part from a parameter, a function result, a later assignment
//     or a field other than Layout.SandmanDir and Daemon.BaseDir;
//   - one that strings.Join or the arguments of a format string put together;
//   - one inside a command line, because a literal with spaces is prose.
func handBuiltPaths(t *testing.T, root, modulePath string) (found []handBuilt) {
	t.Helper()
	module := parseModule(t, root, modulePath)
	for _, file := range module.files {
		ast.Inspect(file, func(node ast.Node) bool {
			expr, ok := node.(ast.Expr)
			if !ok || !isGuarded(module.text(expr)) {
				return true
			}
			position := module.fset.Position(expr.Pos())
			relative, err := filepath.Rel(root, position.Filename)
			if err != nil {
				t.Fatal(err)
			}
			found = append(found, handBuilt{filepath.ToSlash(relative), position.Line, types.ExprString(expr)})
			return false
		})
	}
	return found
}

// isGuarded reports whether the path has a guarded path in it.
func isGuarded(text string) bool {
	text = "/" + path.Clean(text) + "/"
	return strings.Contains(text, "/.sandman/task.md/") || strings.Contains(text, "/.sandman/worktrees/")
}

// unknown stands for the part of a path that the source does not tell. It is an
// element of its own, so it never completes a guarded path.
const unknown = "/\x00/"

// goModule is the non-test code of a Go module.
type goModule struct {
	fset     *token.FileSet
	files    []*ast.File
	packages map[string][]*ast.File // by import path
	checked  map[string]*types.Package
	names    types.Info
	declared map[types.Object]ast.Expr // the value a constant or variable is declared with
}

func parseModule(t *testing.T, root, modulePath string) *goModule {
	t.Helper()
	module := &goModule{
		fset:     token.NewFileSet(),
		packages: map[string][]*ast.File{},
		checked:  map[string]*types.Package{},
		names:    types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}},
		declared: map[types.Object]ast.Expr{},
	}
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name != root && (entry.Name() == "testdata" || strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(module.fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		directory, err := filepath.Rel(root, filepath.Dir(name))
		importPath := path.Join(modulePath, filepath.ToSlash(directory))
		if file.Name.Name == "main" {
			// A command cannot be imported, and it can share the directory
			// of a library behind a build tag.
			importPath += " main"
		}
		module.files = append(module.files, file)
		module.packages[importPath] = append(module.packages[importPath], file)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for importPath := range module.packages {
		if _, err := module.Import(importPath); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range module.files {
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.AssignStmt:
				if node.Tok == token.DEFINE {
					module.declare(node.Lhs, node.Rhs)
				}
			case *ast.ValueSpec:
				var names []ast.Expr
				for _, name := range node.Names {
					names = append(names, name)
				}
				module.declare(names, node.Values)
			}
			return true
		})
	}
	return module
}

// Import type-checks a package of the module, only to learn what its names
// refer to. Any other package is an empty stand-in, and the type errors that
// follow do not matter, so neither a C compiler nor the dependencies are
// needed. Files for different platforms are checked together.
func (m *goModule) Import(importPath string) (*types.Package, error) {
	if m.checked[importPath] == nil {
		checked := types.NewPackage(importPath, path.Base(importPath))
		if files := m.packages[importPath]; files != nil {
			config := types.Config{Importer: m, Error: func(error) {}}
			checked, _ = config.Check(importPath, m.fset, files, &m.names)
		}
		checked.MarkComplete()
		m.checked[importPath] = checked
	}
	return m.checked[importPath], nil
}

func (m *goModule) declare(names, values []ast.Expr) {
	if len(names) != len(values) {
		return
	}
	for index, name := range names {
		name, _ := name.(*ast.Ident)
		if object := m.names.Defs[name]; object != nil {
			m.declared[object] = values[index]
		}
	}
}

// text returns the path that expr builds, with unknown for every part that the
// source does not tell.
func (m *goModule) text(expr ast.Expr) string {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		// Messages and prompts that mention a path have spaces.
		if value, err := strconv.Unquote(expr.Value); err == nil && !strings.ContainsFunc(value, unicode.IsSpace) {
			return value
		}
	case *ast.BinaryExpr:
		if expr.Op == token.ADD {
			return m.text(expr.X) + m.text(expr.Y)
		}
	case *ast.CallExpr:
		called := expr.Fun
		if selector, ok := called.(*ast.SelectorExpr); ok {
			called = selector.Sel
		}
		// string(filepath.Separator) is a conversion.
		if name, ok := called.(*ast.Ident); ok && (name.Name == "Join" || name.Name == "string") {
			var elements []string
			for _, argument := range expr.Args {
				elements = append(elements, m.text(argument))
			}
			return strings.Join(elements, "/")
		}
	case *ast.Ident:
		// The declaration of a name that holds a whole path is reported
		// itself, or is the definition.
		if value := m.declared[m.names.Uses[expr]]; value != nil {
			if text := m.text(value); !isGuarded(text) {
				return text
			}
		}
	case *ast.SelectorExpr:
		switch expr.Sel.Name {
		case "SandmanDir", "BaseDir":
			return unknown + ".sandman"
		case "Separator", "PathSeparator":
			return "/"
		}
		return m.text(expr.Sel)
	}
	return unknown
}
