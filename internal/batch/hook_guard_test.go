package batch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const sandboxPackagePath = "github.com/rafaelromao/sandman/internal/sandbox"

// A package variable that a test replaces is shared by every test and Run of
// the process: it needs a careful restore, races with a Run that is still
// ending, and rules out t.Parallel. Tests pass their fake to the value they
// build instead: a runDeps or runSessionOptions field, an Orchestrator field,
// or a field of the sandbox. A nil field is the production default.
func TestNoPackageLevelHooks(t *testing.T) {
	t.Parallel()
	batchFiles := batchSource(t)
	sandboxFiles, err := loadSource(sandboxPackagePath, filepath.Join("..", "sandbox"))
	if err != nil {
		t.Fatal(err)
	}
	importers := parseGoFiles(t, filepath.Join("..", "..", "internal"), filepath.Join("..", "..", "cmd"))
	for _, checked := range []struct {
		packagePath string
		source      checkedSource
	}{{batchPackagePath, batchFiles}, {sandboxPackagePath, sandboxFiles}} {
		if !slices.ContainsFunc(importers, func(file *ast.File) bool { return importName(file, checked.packagePath) != "" }) {
			t.Errorf("no file imports %s; the guard would miss writes from other packages", checked.packagePath)
		}
		if found := packageHooks(checked.packagePath, checked.source, importers); len(found) > 0 {
			t.Errorf("%s has package variables that act as hooks; inject a field instead, or use a plain function:\n%s",
				checked.packagePath, strings.Join(found, "\n"))
		}
	}
}

// Every variable of the planted package that the guard must report carries the
// mark on the line that declares it. Reporting any other line fails too.
func TestPackageHookGuard_ReportsThePlantedVariables(t *testing.T) {
	t.Parallel()
	const plantedPath = "example.com/planted/hooks"
	dir := filepath.Join("testdata", "hook_guard")
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := checkSource(plantedPath, paths)
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for index, line := range strings.Split(string(data), "\n") {
			for range strings.Count(line, "// hook") {
				want = append(want, fmt.Sprintf("%s:%d", filepath.Base(path), index+1))
			}
		}
	}
	for _, report := range packageHooks(plantedPath, source, parseGoFiles(t, filepath.Join(dir, "importer"))) {
		got = append(got, strings.Join(strings.SplitN(report, ":", 3)[:2], ":"))
	}
	slices.Sort(want)
	slices.Sort(got)
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

// A build constraint must not hide a hook: the loader refuses a package with a
// file it would skip.
func TestPackageHookGuard_RefusesAPackageWithAHiddenFile(t *testing.T) {
	t.Parallel()
	_, err := loadSource("example.com/planted/hidden", filepath.Join("testdata", "hidden_file"))
	if err == nil || !strings.Contains(err.Error(), "hidden.go") {
		t.Errorf("err = %v, want one that names hidden.go", err)
	}
}

// Production code must keep the check for leftover branches: starting on one
// can lose the work of an earlier Run. The field is unexported, so only this
// package could turn the check off.
func TestNoProductionCodeSkipsTheBranchCheck(t *testing.T) {
	t.Parallel()
	source := batchSource(t)
	field, _, _ := types.LookupFieldOrMethod(source.scope.Lookup("Orchestrator").Type(), true, source.scope.Lookup("Orchestrator").Pkg(), "skipBranchValidation")
	if field == nil {
		t.Fatal("Orchestrator has no field skipBranchValidation; point the guard at the field that turns the check off")
	}
	for _, file := range source.files {
		if strings.HasSuffix(source.fset.Position(file.Package).Filename, "_test.go") {
			continue
		}
		ast.Inspect(file, func(node ast.Node) bool {
			targets := writeTargets(node)
			if pair, ok := node.(*ast.KeyValueExpr); ok {
				targets = []ast.Expr{pair.Key}
			}
			for _, target := range targets {
				name, _ := target.(*ast.Ident)
				if selector, ok := target.(*ast.SelectorExpr); ok {
					name = selector.Sel
				}
				if name != nil && source.info.Uses[name] == field {
					t.Errorf("production code sets skipBranchValidation: %s", source.report(target))
				}
			}
			return true
		})
	}
}

// packageHooks returns the package variables, declared outside the tests, that
// have a function type or are written after their declaration: by the package,
// by its tests or by another package. importers are the files that may belong
// to such a package.
//
// A write through a copy of a pointer, map or slice is not seen, and neither is
// a method called on a variable that is itself a pointer.
//
// Adding a key to a map in an init function is not reported. It registers a
// value, and it is over before the first test starts. Replacing a key that the
// declaration has is reported.
func packageHooks(packagePath string, source checkedSource, importers []*ast.File) (found []string) {
	inTest := func(pos token.Pos) bool {
		return strings.HasSuffix(source.fset.Position(pos).Filename, "_test.go")
	}
	written := map[types.Object]bool{}
	declared := declaredKeys(source)
	for _, file := range source.files {
		test := inTest(file.Package)
		variable := func(expr ast.Expr) types.Object {
			if name, ok := expr.(*ast.Ident); ok {
				return source.info.Uses[name]
			}
			return nil
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			registers := ok && function.Recv == nil && function.Name.Name == "init"
			ast.Inspect(declaration, func(node ast.Node) bool {
				for _, target := range writeTargets(node) {
					object := rootVariable(target, variable)
					if index, ok := target.(*ast.IndexExpr); ok && registers {
						_, isMap := source.info.TypeOf(index.X).Underlying().(*types.Map)
						key := source.info.Types[index.Index].Value
						if isMap && key != nil && !slices.Contains(declared[object], key.ExactString()) {
							continue
						}
					}
					written[object] = true
				}
				// A method with a pointer receiver can write the variable. Only a
				// test that calls one turns shared state into a hook.
				if selector, ok := node.(*ast.SelectorExpr); ok && test {
					if method, ok := source.info.Uses[selector.Sel].(*types.Func); ok && method.Signature().Recv() != nil {
						_, pointerReceiver := method.Signature().Recv().Type().(*types.Pointer)
						_, pointer := source.info.TypeOf(selector.X).Underlying().(*types.Pointer)
						if pointerReceiver && !pointer {
							written[rootVariable(selector.X, variable)] = true
						}
					}
				}
				return true
			})
		}
	}
	for _, file := range importers {
		imported := importName(file, packagePath)
		if imported == "" {
			continue
		}
		variable := func(expr ast.Expr) types.Object {
			if selector, ok := expr.(*ast.SelectorExpr); ok {
				if name, ok := selector.X.(*ast.Ident); ok && name.Name == imported {
					return source.scope.Lookup(selector.Sel.Name)
				}
			}
			return nil
		}
		ast.Inspect(file, func(node ast.Node) bool {
			for _, target := range writeTargets(node) {
				written[rootVariable(target, variable)] = true
			}
			return true
		})
	}
	for _, name := range source.scope.Names() {
		variable, ok := source.scope.Lookup(name).(*types.Var)
		if !ok || inTest(variable.Pos()) {
			continue
		}
		_, function := variable.Type().Underlying().(*types.Signature)
		if !function && !written[variable] {
			continue
		}
		position := source.fset.Position(variable.Pos())
		found = append(found, fmt.Sprintf("%s:%d: %s", filepath.Base(position.Filename), position.Line, name))
	}
	return found
}

// declaredKeys returns the constant keys of each package variable that is
// declared with a map literal.
func declaredKeys(source checkedSource) map[types.Object][]string {
	keys := map[types.Object][]string{}
	for _, file := range source.files {
		for _, declaration := range file.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || general.Tok != token.VAR {
				continue
			}
			for _, spec := range general.Specs {
				spec := spec.(*ast.ValueSpec)
				for index, value := range spec.Values {
					literal, ok := value.(*ast.CompositeLit)
					if !ok {
						continue
					}
					object := source.info.Defs[spec.Names[index]]
					for _, element := range literal.Elts {
						if pair, ok := element.(*ast.KeyValueExpr); ok {
							if key := source.info.Types[pair.Key].Value; key != nil {
								keys[object] = append(keys[object], key.ExactString())
							}
						}
					}
				}
			}
		}
	}
	return keys
}

// writeTargets returns the expressions that a node writes or takes the address
// of. The new variables of a := are among them; they are never package
// variables.
func writeTargets(node ast.Node) []ast.Expr {
	switch node := node.(type) {
	case *ast.AssignStmt:
		return node.Lhs
	case *ast.IncDecStmt:
		return []ast.Expr{node.X}
	case *ast.RangeStmt:
		if node.Tok == token.ASSIGN {
			return []ast.Expr{node.Key, node.Value}
		}
	case *ast.UnaryExpr:
		if node.Op == token.AND {
			return []ast.Expr{node.X}
		}
	case *ast.CallExpr:
		name, ok := node.Fun.(*ast.Ident)
		if ok && len(node.Args) > 0 && slices.Contains([]string{"clear", "copy", "delete"}, name.Name) {
			return node.Args[:1]
		}
	}
	return nil
}

// rootVariable returns the variable that expr is, or is a part of. variable
// resolves an expression that may name one.
func rootVariable(expr ast.Expr, variable func(ast.Expr) types.Object) types.Object {
	for {
		if found := variable(expr); found != nil {
			return found
		}
		switch part := expr.(type) {
		case *ast.ParenExpr:
			expr = part.X
		case *ast.SelectorExpr:
			expr = part.X
		case *ast.IndexExpr:
			expr = part.X
		case *ast.SliceExpr:
			expr = part.X
		case *ast.StarExpr:
			expr = part.X
		default:
			return nil
		}
	}
}

// importName returns the name that file uses for a package, or "" when it does
// not import it.
func importName(file *ast.File, packagePath string) string {
	for _, spec := range file.Imports {
		if path, _ := strconv.Unquote(spec.Path.Value); path == packagePath {
			if spec.Name != nil {
				return spec.Name.Name
			}
			return packagePath[strings.LastIndex(packagePath, "/")+1:]
		}
	}
	return ""
}

// parseGoFiles parses every Go file under the directories, for any platform and
// build tag. Like the go tool, it skips testdata below them.
func parseGoFiles(t *testing.T, dirs ...string) (files []*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if path != dir && (entry.Name() == "testdata" || strings.HasPrefix(entry.Name(), ".")) {
					return filepath.SkipDir
				}
				return nil
			}
			if filepath.Ext(path) != ".go" {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			files = append(files, file)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) == 0 {
		t.Fatalf("no Go file under %v", dirs)
	}
	return files
}
