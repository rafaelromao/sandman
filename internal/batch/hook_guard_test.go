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
		if !slices.ContainsFunc(importers.files, func(file *ast.File) bool { return importName(file, checked.packagePath) != "" }) {
			t.Errorf("no file imports %s; the guard would miss writes from other packages", checked.packagePath)
		}
		if found := packageHooks(checked.packagePath, checked.source, importers); len(found) > 0 {
			t.Errorf("%s has package variables that act as hooks; inject a field instead, or use a plain function:\n%s",
				checked.packagePath, strings.Join(found, "\n"))
		}
	}
}

// Every variable of the planted package that the guard must report carries the
// mark on the line that declares it, and so does the file with a dot import.
// Reporting any other line fails too.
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
	importers, err := filepath.Glob(filepath.Join(dir, "importer", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, path := range slices.Concat(paths, importers) {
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
// to such a package. A call of a method with a pointer receiver is a write when
// a test or another package makes it: that turns shared state into a hook.
//
// A write through a copy of a pointer, map or slice is not seen, and neither is
// a method called on a variable that is itself a pointer.
//
// Adding a key to a map in an init function is not reported. It registers a
// value, and it is over before the first test starts. Replacing a key is
// reported, and so is a closure that adds one.
//
// A dot import of the package is reported too, because it hides what that file
// writes.
func packageHooks(packagePath string, source checkedSource, importers parsedFiles) (found []string) {
	inTest := func(pos token.Pos) bool {
		return strings.HasSuffix(source.fset.Position(pos).Filename, "_test.go")
	}
	written := map[types.Object]token.Position{}
	write := func(object types.Object, position token.Position) {
		if _, known := written[object]; !known {
			written[object] = position
		}
	}
	keys := declaredKeys(source)
	for _, file := range source.files {
		test := inTest(file.Package)
		variable := func(expr ast.Expr) types.Object {
			if name, ok := expr.(*ast.Ident); ok {
				return source.info.Uses[name]
			}
			return nil
		}
		registers := func(target ast.Expr) bool {
			index, ok := target.(*ast.IndexExpr)
			if !ok {
				return false
			}
			_, isMap := source.info.TypeOf(index.X).Underlying().(*types.Map)
			key := source.info.Types[index.Index].Value
			object := rootVariable(target, variable)
			if !isMap || key == nil || slices.Contains(keys[object], key.ExactString()) {
				return false
			}
			keys[object] = append(keys[object], key.ExactString())
			return true
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			initializes := ok && function.Recv == nil && function.Name.Name == "init"
			var closureEnd token.Pos
			ast.Inspect(declaration, func(node ast.Node) bool {
				if closure, ok := node.(*ast.FuncLit); ok {
					closureEnd = max(closureEnd, closure.End())
				}
				for _, target := range writeTargets(node) {
					if initializes && target.Pos() >= closureEnd && registers(target) {
						continue
					}
					write(rootVariable(target, variable), source.fset.Position(node.Pos()))
				}
				if selector, ok := node.(*ast.SelectorExpr); ok && test && writesReceiver(source.info.TypeOf(selector.X), selector.Sel.Name) {
					write(rootVariable(selector.X, variable), source.fset.Position(node.Pos()))
				}
				return true
			})
		}
	}
	for _, file := range importers.files {
		imported := importName(file, packagePath)
		if imported == "" {
			continue
		}
		if imported == "." {
			position := importers.fset.Position(file.Package)
			found = append(found, fmt.Sprintf("%s:%d: imports the package with a dot", filepath.Base(position.Filename), position.Line))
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
				write(rootVariable(target, variable), importers.fset.Position(node.Pos()))
			}
			if selector, ok := node.(*ast.SelectorExpr); ok && writesReceiver(typeOfPart(selector.X, variable), selector.Sel.Name) {
				write(rootVariable(selector.X, variable), importers.fset.Position(node.Pos()))
			}
			return true
		})
	}
	for _, name := range source.scope.Names() {
		variable, ok := source.scope.Lookup(name).(*types.Var)
		if !ok || inTest(variable.Pos()) {
			continue
		}
		reason := "has a function type"
		if _, function := variable.Type().Underlying().(*types.Signature); !function {
			position, ok := written[variable]
			if !ok {
				continue
			}
			reason = "is written at " + position.String()
		}
		position := source.fset.Position(variable.Pos())
		found = append(found, fmt.Sprintf("%s:%d: %s %s", filepath.Base(position.Filename), position.Line, name, reason))
	}
	return found
}

// writesReceiver reports whether calling the method of that name on a value of
// the type can write the value: the receiver is a pointer and the value is not.
// A pointer to a pointer has no methods.
func writesReceiver(value types.Type, name string) bool {
	if value == nil {
		return false
	}
	methods := types.NewMethodSet(types.NewPointer(value))
	for index := range methods.Len() {
		method := methods.At(index).Obj().(*types.Func)
		if method.Name() == name {
			_, pointerReceiver := method.Signature().Recv().Type().(*types.Pointer)
			return pointerReceiver
		}
	}
	return false
}

// typeOfPart returns the type of a variable that variable resolves, or of a
// field, element or key of one. It returns nil for any other expression.
func typeOfPart(expr ast.Expr, variable func(ast.Expr) types.Object) types.Type {
	if found := variable(expr); found != nil {
		return found.Type()
	}
	switch part := expr.(type) {
	case *ast.ParenExpr:
		return typeOfPart(part.X, variable)
	case *ast.SelectorExpr:
		if whole := typeOfPart(part.X, variable); whole != nil {
			if field, _, _ := types.LookupFieldOrMethod(whole, true, nil, part.Sel.Name); field != nil {
				return field.Type()
			}
		}
	case *ast.IndexExpr:
		if whole := typeOfPart(part.X, variable); whole != nil {
			if list, ok := whole.Underlying().(interface{ Elem() types.Type }); ok {
				return list.Elem()
			}
		}
	}
	return nil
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

// parsedFiles are files that are parsed but not type-checked.
type parsedFiles struct {
	fset  *token.FileSet
	files []*ast.File
}

// parseGoFiles parses every Go file under the directories, for any platform and
// build tag. Like the go tool, it skips testdata below them.
func parseGoFiles(t *testing.T, dirs ...string) parsedFiles {
	t.Helper()
	parsed := parsedFiles{fset: token.NewFileSet()}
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
			file, err := parser.ParseFile(parsed.fset, path, nil, parser.SkipObjectResolution)
			parsed.files = append(parsed.files, file)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(parsed.files) == 0 {
		t.Fatalf("no Go file under %v", dirs)
	}
	return parsed
}
