package batch

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every line of the planted package that a guard must report names that guard
// in a comment. A guard that reports any other line fails too.
func TestCentralizedVocabularyGuards_ReportThePlantedLines(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "vocabulary_guard")
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("planted files = %v, %v", paths, err)
	}
	source, err := checkSource(paths)
	if err != nil {
		t.Fatal(err)
	}
	for guard, found := range map[string][]string{
		"leak": interfaceLeaks(source),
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
}

// checkSource type-checks the files as one package. Dependencies are read from
// source, so the types other packages declare are known.
func checkSource(paths []string) (checkedSource, error) {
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
	_, err := config.Check(batchPackagePath, source.fset, source.files, source.info)
	return source, err
}

func (s checkedSource) report(node ast.Node) string {
	position := s.fset.Position(node.Pos())
	expr, _ := node.(ast.Expr)
	return fmt.Sprintf("%s:%d: %s", filepath.Base(position.Filename), position.Line, types.ExprString(expr))
}

// isGateOrReason reports whether t is the gate or reason type, or holds one as
// an element.
func isGateOrReason(t types.Type) bool {
	switch t := types.Unalias(t).(type) {
	case *types.Named:
		object := t.Obj()
		return object.Pkg() != nil && object.Pkg().Path() == batchPackagePath && (object.Name() == "gate" || object.Name() == "reason")
	case *types.Slice:
		return isGateOrReason(t.Elem())
	case *types.Array:
		return isGateOrReason(t.Elem())
	case *types.Map:
		return isGateOrReason(t.Key()) || isGateOrReason(t.Elem())
	}
	return false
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
// same. A generic function that stores its own argument in an interface is not
// seen.
func interfaceLeaks(source checkedSource) (found []string) {
	typeOf := source.info.TypeOf
	// Each value of an assignment, call or return meets one target.
	meet := func(targets []types.Type, values []ast.Expr) {
		for index, target := range targets {
			value, valueType := values[0], types.Type(nil)
			if len(values) == len(targets) {
				value = values[index]
				valueType = typeOf(value)
			} else if tuple, ok := typeOf(value).(*types.Tuple); ok && index < tuple.Len() {
				valueType = tuple.At(index).Type()
			}
			if isInterface(target) && valueType != nil && isGateOrReason(valueType) {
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
