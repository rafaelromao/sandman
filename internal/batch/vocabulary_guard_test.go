package batch

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// vocabularyFile declares every gate and reason of the package.
const vocabularyFile = "vocabulary.go"

// A gate or reason is typed inside the package and a plain string in a payload.
// A typed value in a map[string]any encodes to the same JSON, but .(string),
// events.PayloadString and a comparison with a string no longer see it, so a
// Run could take the wrong recovery path with no error. Tests are checked too:
// payload["gate"] == gateReadyToMerge is never true.
func TestCentralizedVocabulary_TypedValuesNeverBecomeInterfaces(t *testing.T) {
	t.Parallel()
	if found := interfaceLeaks(batchSource(t)); len(found) > 0 {
		t.Errorf("a gate or reason becomes an interface value; convert it with string(...) first:\n%s", strings.Join(found, "\n"))
	}
}

// A second spelling of a name can drift from the one the events use, and
// nothing else would notice. Tests are free to use literals: that is how they
// pin the names.
func TestCentralizedVocabulary_EveryNameIsSpelledOnce(t *testing.T) {
	t.Parallel()
	found, unused := secondSpellings(batchSource(t))
	if len(found) > 0 {
		t.Errorf("a gate or reason is spelled outside %s; use its constant, or add a word with another meaning to sharedWords:\n%s",
			vocabularyFile, strings.Join(found, "\n"))
	}
	if len(unused) > 0 {
		t.Errorf("sharedWords or checkDetails lists %q, which no longer needs an exception", unused)
	}
}

// Every line of the planted package that a guard must report names that guard
// in a comment. A guard that reports any other line fails too.
func TestCentralizedVocabularyGuards_ReportThePlantedLines(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "vocabulary_guard")
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("planted files = %v, %v", paths, err)
	}
	source, err := checkSource(batchPackagePath, paths)
	if err != nil {
		t.Fatal(err)
	}
	spellings, _ := secondSpellings(source)
	for guard, found := range map[string][]string{
		"leak":     interfaceLeaks(source),
		"spelling": spellings,
	} {
		mark := "// " + guard
		var want []string
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for index, line := range strings.Split(string(data), "\n") {
				for range strings.Count(line, mark) {
					want = append(want, fmt.Sprintf("%s:%d", filepath.Base(path), index+1))
				}
			}
		}
		var got []string
		for _, report := range found {
			got = append(got, strings.Join(strings.SplitN(report, ":", 3)[:2], ":"))
		}
		slices.Sort(want)
		slices.Sort(got)
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("%s guard:\ngot  %v\nwant %v", guard, got, want)
		}
	}
}

// checkedSource is a type-checked package.
type checkedSource struct {
	fset  *token.FileSet
	files []*ast.File
	info  *types.Info
	scope *types.Scope
}

// The source importer would run cgo for net, which needs a C compiler. The
// pure Go files declare the same types.
func init() { build.Default.CgoEnabled = false }

// checkSource type-checks the files as the package with that import path.
// Dependencies are read from source, so the types other packages declare are
// known.
func checkSource(packagePath string, paths []string) (checkedSource, error) {
	source := checkedSource{fset: token.NewFileSet(), info: &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{},
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
	}}
	for _, path := range paths {
		file, err := parser.ParseFile(source.fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return source, err
		}
		source.files = append(source.files, file)
	}
	config := types.Config{Importer: importer.ForCompiler(source.fset, "source", nil)}
	checked, err := config.Check(packagePath, source.fset, source.files, source.info)
	if err != nil {
		return source, err
	}
	source.scope = checked.Scope()
	return source, nil
}

func (s checkedSource) report(expr ast.Expr) string {
	position := s.fset.Position(expr.Pos())
	return fmt.Sprintf("%s:%d: %s", filepath.Base(position.Filename), position.Line, types.ExprString(expr))
}

// loadSource type-checks the package in dir with its tests and the ones behind
// the e2e tag. The external test package is left out: it cannot name anything
// unexported.
func loadSource(packagePath, dir string) (checkedSource, error) {
	context := build.Default
	context.BuildTags = append(slices.Clone(context.BuildTags), "e2e")
	found, err := context.ImportDir(dir, 0)
	if err != nil {
		return checkedSource{}, err
	}
	if len(found.IgnoredGoFiles) > 0 {
		return checkedSource{}, fmt.Errorf("a build constraint hides %v of %s from the guards; load them too", found.IgnoredGoFiles, packagePath)
	}
	var paths []string
	for _, name := range slices.Concat(found.GoFiles, found.TestGoFiles) {
		paths = append(paths, filepath.Join(dir, name))
	}
	return checkSource(packagePath, paths)
}

// loadBatchSource type-checks this package once.
var loadBatchSource = sync.OnceValues(func() (checkedSource, error) {
	return loadSource(batchPackagePath, ".")
})

// batchSource returns this package. It fails without the types, because a guard
// that looks for a renamed type would find nothing.
func batchSource(t *testing.T) checkedSource {
	t.Helper()
	source, err := loadBatchSource()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gate", "reason"} {
		if source.scope.Lookup(name) == nil {
			t.Fatalf("the package declares no type %s", name)
		}
	}
	return source
}

// isGateOrReason reports whether t is the gate or reason type, or a slice,
// array or map of one. A container may have a name of its own; seen holds the
// names already looked through, because a type can contain itself.
func isGateOrReason(t types.Type, seen ...types.Type) bool {
	switch t := types.Unalias(t).(type) {
	case *types.Named:
		object := t.Obj()
		if object.Pkg() == nil || object.Pkg().Path() != batchPackagePath || slices.Contains(seen, types.Type(t)) {
			return false
		}
		return object.Name() == "gate" || object.Name() == "reason" || isGateOrReason(t.Underlying(), append(seen, t)...)
	case *types.Slice:
		return isGateOrReason(t.Elem(), seen...)
	case *types.Array:
		return isGateOrReason(t.Elem(), seen...)
	case *types.Map:
		return isGateOrReason(t.Key(), seen...) || isGateOrReason(t.Elem(), seen...)
	}
	return false
}

// acceptsGate reports whether t is a type parameter that a caller can set to
// gate.
func (s checkedSource) acceptsGate(t types.Type) bool {
	parameter, ok := types.Unalias(t).(*types.TypeParam)
	return ok && types.Satisfies(s.scope.Lookup("gate").Type(), parameter.Underlying().(*types.Interface))
}

func isInterface(t types.Type) bool {
	if t == nil {
		return false
	}
	_, generic := types.Unalias(t).(*types.TypeParam)
	return !generic && types.IsInterface(t)
}

// interfaceLeaks returns every expression with a gate or reason that is stored
// in, passed to, returned as or compared with an interface, and every type
// assertion that expects one there.
//
// The ...any arguments of a formatting call are left alone: their text is the
// same. A generic function of this package is reported where it stores its own
// argument; one of another package is not seen.
func interfaceLeaks(source checkedSource) (found []string) {
	typeOf := source.info.TypeOf
	// Each value of an assignment, call or return meets one target.
	meet := func(targets []types.Type, values []ast.Expr) {
		for index, target := range targets {
			value := values[0]
			var valueType types.Type
			if len(values) == len(targets) {
				value = values[index]
				valueType = typeOf(value)
			} else if tuple, ok := typeOf(value).(*types.Tuple); ok && index < tuple.Len() {
				valueType = tuple.At(index).Type()
			}
			if isInterface(target) && valueType != nil && (isGateOrReason(valueType) || source.acceptsGate(valueType)) {
				found = append(found, source.report(value))
			}
		}
	}
	typesOf := func(exprs []ast.Expr) (list []types.Type) {
		for _, expr := range exprs {
			list = append(list, typeOf(expr))
		}
		return list
	}
	compare := func(left, right ast.Expr) {
		meet([]types.Type{typeOf(left)}, []ast.Expr{right})
		meet([]types.Type{typeOf(right)}, []ast.Expr{left})
	}
	for _, file := range source.files {
		ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
			switch node := node.(type) {
			case *ast.AssignStmt:
				meet(typesOf(node.Lhs), node.Rhs)
			case *ast.ValueSpec:
				if node.Type != nil && len(node.Values) > 0 {
					meet(slices.Repeat([]types.Type{typeOf(node.Type)}, len(node.Names)), node.Values)
				}
			case *ast.RangeStmt:
				for _, variable := range []ast.Expr{node.Key, node.Value} {
					// The range clause can only assign an element of X.
					if variable != nil && node.Tok == token.ASSIGN && isInterface(typeOf(variable)) && isGateOrReason(typeOf(node.X)) {
						found = append(found, source.report(node.X))
					}
				}
			case *ast.CompositeLit:
				for index, element := range node.Elts {
					pair, keyed := element.(*ast.KeyValueExpr)
					if keyed {
						element = pair.Value
					}
					switch literal := literalType(typeOf(node)).(type) {
					case *types.Map:
						meet([]types.Type{literal.Key(), literal.Elem()}, []ast.Expr{pair.Key, element})
					case *types.Slice:
						meet([]types.Type{literal.Elem()}, []ast.Expr{element})
					case *types.Array:
						meet([]types.Type{literal.Elem()}, []ast.Expr{element})
					case *types.Struct:
						field := literal.Field(index).Type()
						if keyed {
							field = typeOf(pair.Key)
						}
						meet([]types.Type{field}, []ast.Expr{element})
					}
				}
			case *ast.CallExpr:
				function := source.info.Types[node.Fun]
				if function.IsType() {
					meet([]types.Type{function.Type}, node.Args)
				} else if signature, ok := function.Type.Underlying().(*types.Signature); ok && len(node.Args) > 0 {
					passed := len(node.Args)
					if tuple, ok := typeOf(node.Args[0]).(*types.Tuple); ok {
						passed = tuple.Len()
					}
					meet(parameterTypes(signature, passed, node.Ellipsis.IsValid(), source.formats(node)), node.Args)
				}
			case *ast.ReturnStmt:
				if len(node.Results) > 0 {
					meet(resultTypes(source.info, stack), node.Results)
				}
			case *ast.SendStmt:
				if channel, ok := typeOf(node.Chan).Underlying().(*types.Chan); ok {
					meet([]types.Type{channel.Elem()}, []ast.Expr{node.Value})
				}
			case *ast.IndexExpr:
				if indexed, ok := typeOf(node.X).Underlying().(*types.Map); ok {
					meet([]types.Type{indexed.Key()}, []ast.Expr{node.Index})
				}
			case *ast.BinaryExpr:
				if node.Op == token.EQL || node.Op == token.NEQ {
					compare(node.X, node.Y)
				}
			case *ast.CaseClause:
				switch statement := stack[len(stack)-2].(type) {
				case *ast.SwitchStmt:
					for _, value := range node.List {
						if statement.Tag != nil {
							compare(statement.Tag, value)
						}
					}
				case *ast.TypeSwitchStmt:
					for _, target := range node.List {
						if isGateOrReason(typeOf(target)) {
							found = append(found, source.report(target))
						}
					}
				}
			case *ast.TypeAssertExpr:
				if node.Type != nil && isGateOrReason(typeOf(node.Type)) {
					found = append(found, source.report(node))
				}
			}
			return true
		})
	}
	return found
}

// literalType returns the type a composite literal is built from. The type of
// an elided &T{...} is a pointer.
func literalType(t types.Type) types.Type {
	if pointer, ok := t.Underlying().(*types.Pointer); ok {
		t = pointer.Elem()
	}
	return t.Underlying()
}

// formats reports whether a call only turns its ...any arguments into text: one
// of fmt or testing, or of a function named like fmt.Printf.
func (s checkedSource) formats(call *ast.CallExpr) bool {
	var name *ast.Ident
	switch function := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		name = function
	case *ast.SelectorExpr:
		name = function.Sel
	default:
		return false
	}
	function := s.info.Uses[name]
	return strings.HasSuffix(name.Name, "f") ||
		function.Pkg() != nil && slices.Contains([]string{"fmt", "testing"}, function.Pkg().Path())
}

// parameterTypes returns the type that each of the passed arguments meets. It
// has none for the ...any arguments of a formatting call.
func parameterTypes(signature *types.Signature, passed int, spread, formats bool) []types.Type {
	list := make([]types.Type, passed)
	last := signature.Params().Len() - 1
	for index := range list {
		if !signature.Variadic() || index < last || spread {
			list[index] = signature.Params().At(index).Type()
		} else if element := signature.Params().At(last).Type().Underlying().(*types.Slice).Elem(); !formats || !isInterface(element) {
			list[index] = element
		}
	}
	return list
}

// resultTypes returns the result types of the innermost function on the stack.
func resultTypes(info *types.Info, stack []ast.Node) (list []types.Type) {
	for _, node := range slices.Backward(stack) {
		var function types.Type
		switch node := node.(type) {
		case *ast.FuncDecl:
			function = info.TypeOf(node.Name)
		case *ast.FuncLit:
			function = info.TypeOf(node)
		default:
			continue
		}
		for result := range function.(*types.Signature).Results().Variables() {
			list = append(list, result.Type())
		}
		return list
	}
	return nil
}

// sharedWords are the gates and reasons whose text also has another meaning in
// this package. A literal of one fails only where it is directly used as a gate
// or a reason: one that reaches a payload through a string variable is not seen,
// and neither is a new name that the vocabulary does not declare.
var sharedWords = map[string]string{
	"none":                 "a formal review decision",
	"pending":              "a review state, a check status and a to-do status",
	"failed":               "a detail of the verifier's decision check",
	"capacity":             "a scheduler operation",
	"ci-recovery":          "the prefix of a scheduler operation",
	"ci-shortage-recovery": "the prefix of a scheduler operation",
	"approval":             "the outcome of a retained review",
}

// checkDetails are the values that the already-resolved verifier stores under
// "reason" to explain a check. They are not reasons of a Run.
var checkDetails = []string{"no-pr", "no-issue", "no-ac", "unsupported-ac-line", "no-execution-place"}

// vocabularyKeys are the payload keys that hold a gate or a reason.
var vocabularyKeys = []string{"gate", "external_gate", "await_reason", "reason", stalledReasonKey}

// vocabularyConstants returns the string constants that the vocabulary file
// declares.
func vocabularyConstants(source checkedSource) (constants []*types.Const) {
	for identifier, object := range source.info.Defs {
		if declared, ok := object.(*types.Const); ok && declared.Val().Kind() == constant.String &&
			filepath.Base(source.fset.Position(identifier.Pos()).Filename) == vocabularyFile {
			constants = append(constants, declared)
		}
	}
	return constants
}

// secondSpellings returns the constant expressions in non-test files, other
// than the vocabulary file, that name a gate or a reason without its constant:
//
//   - a literal with the text of a declared name; one split with + counts;
//   - a constant of type gate or reason that the vocabulary does not declare;
//   - a constant beside a gate or reason key that is not a converted name.
//
// It also returns the entries of sharedWords and checkDetails that exempted
// nothing.
func secondSpellings(source checkedSource) (found, unused []string) {
	constants := vocabularyConstants(source)
	names := map[string]bool{}
	for _, declared := range constants {
		names[constant.StringVal(declared.Val())] = true
	}
	// isDeclared reports whether expr is a gate or reason of the vocabulary, or
	// one converted to a string.
	var isDeclared func(expr ast.Expr) bool
	isDeclared = func(expr ast.Expr) bool {
		switch expr := ast.Unparen(expr).(type) {
		case *ast.Ident:
			object, ok := source.info.Uses[expr].(*types.Const)
			return ok && isGateOrReason(object.Type()) && slices.Contains(constants, object)
		case *ast.CallExpr:
			return len(expr.Args) == 1 && types.Identical(source.info.TypeOf(expr), types.Typ[types.String]) && isDeclared(expr.Args[0])
		}
		return false
	}
	exempted := map[string]bool{}
	for _, file := range source.files {
		if name := filepath.Base(source.fset.Position(file.Package).Filename); name == vocabularyFile || strings.HasSuffix(name, "_test.go") {
			continue
		}
		ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
			expr, ok := node.(ast.Expr)
			if !ok {
				return true
			}
			checked := source.info.Types[expr]
			if checked.Value == nil || checked.Value.Kind() != constant.String {
				return true
			}
			text := constant.StringVal(checked.Value)
			if text == "" || isDeclared(expr) {
				return false
			}
			spelled, exempt := false, false
			key := source.vocabularyKeyBeside(expr, stack)
			switch {
			case isGateOrReason(checked.Type):
				spelled = true
			case key != "":
				spelled, exempt = true, key == "reason" && slices.Contains(checkDetails, text)
			case names[text]:
				_, literal := expr.(*ast.BasicLit)
				_, joined := expr.(*ast.BinaryExpr)
				_, shared := sharedWords[text]
				spelled, exempt = literal || joined, shared
			}
			if spelled && exempt {
				exempted[text] = true
			} else if spelled {
				found = append(found, source.report(expr))
			}
			return !spelled
		})
	}
	for _, text := range slices.Concat(slices.Sorted(maps.Keys(sharedWords)), checkDetails) {
		if !exempted[text] {
			unused = append(unused, text)
		}
	}
	return found, unused
}

// vocabularyKeyBeside returns the gate or reason key that a value is stored
// under, follows as an argument, or is compared with a reading of, or "".
func (s checkedSource) vocabularyKeyBeside(value ast.Expr, stack []ast.Node) string {
	keyIn := func(node ast.Expr) (key string) {
		ast.Inspect(node, func(node ast.Node) bool {
			if expr, ok := node.(ast.Expr); ok && key == "" {
				text := s.info.Types[expr].Value
				if text != nil && text.Kind() == constant.String && slices.Contains(vocabularyKeys, constant.StringVal(text)) {
					key = constant.StringVal(text)
				}
			}
			return key == ""
		})
		return key
	}
	switch parent := stack[len(stack)-1].(type) {
	case *ast.KeyValueExpr:
		if parent.Value == value {
			return keyIn(parent.Key)
		}
	case *ast.AssignStmt:
		if index := slices.Index(parent.Rhs, value); index >= 0 && index < len(parent.Lhs) {
			return keyIn(parent.Lhs[index])
		}
	case *ast.CallExpr:
		if index := slices.Index(parent.Args, value); index > 0 {
			return keyIn(parent.Args[index-1])
		}
	case *ast.BinaryExpr:
		if parent.X == value {
			return keyIn(parent.Y)
		}
		return keyIn(parent.X)
	case *ast.CaseClause:
		if statement, ok := stack[len(stack)-3].(*ast.SwitchStmt); ok && statement.Tag != nil {
			return keyIn(statement.Tag)
		}
	}
	return ""
}
