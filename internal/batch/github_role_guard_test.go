package batch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	batchPackagePath  = "github.com/rafaelromao/sandman/internal/batch"
	githubPackagePath = "github.com/rafaelromao/sandman/internal/github"

	// githubRoleResolver is the one function that may ask a GitHub client for
	// an optional capability.
	githubRoleResolver = "githubRole"
)

// githubResolverCallers are the functions that may use each resolver, a method
// with the type of its receiver. The
// roles are resolved where a client enters the package, not where they are
// used, so add a constructor here and never a call site.
// RepositoryDefaultBranch is no constructor, but it takes a client.
var githubResolverCallers = map[string][]string{
	githubRoleResolver: {"resolveGitHubRoles"},
	"resolveGitHubRoles": {
		"Orchestrator.newRunExecutorWith", "NewSatisfactionEvidence", "NewSpecificationResolver", "RepositoryDefaultBranch",
	},
}

// Asking the client again at a call site hides what the site needs and lets a
// missing capability degrade in a way nobody chose. A role is resolved once,
// in resolveGitHubRoles, and says there what happens without it.
func TestGitHubCapabilitiesAreResolvedOnlyInTheResolver(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	files := parseProductionFiles(t, fset, ".")
	if len(files) == 0 {
		t.Fatal("the guard scanned no file")
	}
	found, resolverFound := githubAssertions(t, fset, files)
	if !resolverFound {
		t.Errorf("function %s is gone; point the guard at the function that resolves the GitHub roles", githubRoleResolver)
	}
	if len(found) > 0 {
		t.Errorf("a GitHub client is asked for a capability in %d places that should use a role of githubRoles instead:\n%s",
			len(found), strings.Join(found, "\n"))
	}
}

func TestGitHubCapabilityGuardSeesEveryForm(t *testing.T) {
	t.Parallel()
	const header = `package batch

import (
	"context"

	"github.com/rafaelromao/sandman/internal/github"
)

type deps struct{ client github.Client }

type session struct{ deps deps }

type wrapper struct{ github.Client }

type lookup interface {
	FindManagedCIReplacement(context.Context, github.ManagedCIExecution) (*github.ManagedCIExecution, error)
}

type labeler = github.IssueLabeler

type observer interface{ OnProgress(string) }

func githubRole[T any](client github.Client) (T, bool) {
	role, ok := any(client).(T)
	return role, ok
}

func resolveGitHubRoles(client github.Client) (github.IssueLabeler, bool) {
	return githubRole[github.IssueLabeler](client)
}

func RepositoryDefaultBranch(client github.Client) { _, _ = resolveGitHubRoles(client) }

`
	for _, test := range []struct {
		name, code string
		want       int
	}{
		{"field", `func f(s *session) { _, _ = s.deps.client.(github.IssueLabeler) }`, 1},
		{"without comma-ok", `func f(s *session) { _ = s.deps.client.(github.IssueLabeler) }`, 1},
		{"local variable", `func f(s *session) { c := s.deps.client; _, _ = c.(github.IssueLabeler) }`, 1},
		{"parenthesized conversion", `func f(s *session) { _, _ = (any)((s.deps.client)).(observer) }`, 1},
		{"variable of type any", `func f(s *session) { var c any = s.deps.client; _, _ = c.(github.IssueLabeler) }`, 1},
		{"inline interface", `func f(c any) { _, _ = c.(interface{ RepoName(context.Context) (string, error) }) }`, 1},
		{"package interface", `func f(c any) { _, _ = c.(lookup) }`, 1},
		{"alias", `func f(c any) { _, _ = c.(labeler) }`, 1},
		{"concrete client", `func f(c any) { _, _ = c.(*github.CLIClient) }`, 1},
		{"wrapped client", `func f(c any) { _, _ = c.(wrapper) }`, 1},
		{"type parameter", `func f[T any](c any) { _, _ = c.(T) }`, 1},
		{"type switch on a client", `func f(s *session) { switch s.deps.client.(type) { case observer: } }`, 1},
		{"type switch case", `func f(c any) { switch c := c.(type) { case string, github.IssueLabeler: _ = c } }`, 1},
		{"function literal", `var f = func(s *session) bool { _, ok := s.deps.client.(github.IssueLabeler); return ok }`, 1},
		{"method named like the resolver", `func (s *session) githubRole() { _, _ = s.deps.client.(github.IssueLabeler) }`, 1},
		{"direct call of the resolver", `func f(s *session) { _, _ = githubRole[github.IssueLabeler](s.deps.client) }`, 1},
		{"resolver as a value", `var ask = githubRole[github.IssueLabeler]`, 1},
		{"roles resolved at a call site", `func f(s *session) { _, _ = resolveGitHubRoles(s.deps.client) }`, 1},
		{"operand from another package", `func f(ctx context.Context) { _, _ = ctx.Value("client").(github.IssueLabeler) }`, 1},
		{"operand of unknown type and local target", `func f(ctx context.Context) { type local interface{ lookup }; _, _ = ctx.Value("client").(local) }`, 1},
		{"operand of unknown type and inline target", `func f(ctx context.Context) { _, _ = ctx.Value("client").(interface{ RepoName(context.Context) (string, error) }) }`, 1},
		{"chained assertions of unknown type", `func f(ctx context.Context) { _, _ = ctx.Value("a").(lookup).Unknown().(labeler) }`, 2},
		{"argument of an unknown function", `func f(c any) { context.Unknown(func() { _, _ = c.(labeler) }) }`, 1},
		{"type switch on a value from another package", `func f(ctx context.Context) { switch ctx.Value("client").(type) { case labeler: } }`, 1},
		{"type parameter in a type switch", `func f[T any](c any) { switch c.(type) { case T: } }`, 1},
		{"method named like a caller of the resolver", `func (s *session) RepositoryDefaultBranch() { _, _ = resolveGitHubRoles(s.deps.client) }`, 1},
		{"two in one function", `func f(s *session) { _, _ = s.deps.client.(lookup); _, _ = s.deps.client.(labeler) }`, 2},

		{"other interface", `func f(p any) { _, _ = p.(observer) }`, 0},
		{"other interface on a value from another package", `func f(ctx context.Context) { _, _ = ctx.Value("p").(observer) }`, 0},
		{"error detail", `func f(err error) { _, _ = err.(interface{ Timeout() bool }); _, _ = err.(*github.RateLimitError) }`, 0},
		{"plain value", `func f(v any) { switch v.(type) { case string, []any, map[string]any: } }`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "planted.go", header+test.code, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			found, resolverFound := githubAssertions(t, fset, []*ast.File{file})
			if !resolverFound || len(found) != test.want {
				t.Errorf("found %d (resolver %t), want %d:\n%s", len(found), resolverFound, test.want, strings.Join(found, "\n"))
			}
		})
	}
}

// githubAssertions returns the position of every type assertion or type switch
// that asks for a GitHub client capability outside the resolver, and of every
// use of a resolver outside its callers. It also reports whether it found the
// resolver.
//
// Only internal/github is type-checked from source. Every other import is an
// empty package, so the check reports errors, which are ignored. What another
// package declares has no known type here: the guard cannot tell that such an
// interface asks for a capability. Files of every platform are read together,
// so build tags hide nothing.
func githubAssertions(t *testing.T, fset *token.FileSet, files []*ast.File) (found []string, resolverFound bool) {
	t.Helper()
	githubPackage := checkPackage(fset, githubPackagePath, parseProductionFiles(t, fset, filepath.Join("..", "github")), nil, nil)
	client, ok := githubPackage.Scope().Lookup("CLIClient").(*types.TypeName)
	if !ok {
		t.Fatal("internal/github no longer declares CLIClient")
	}
	methods := exportedMethods(client.Type())
	if len(methods) == 0 {
		t.Fatal("CLIClient has no exported method")
	}

	operands := boxOperands(files)
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	checkPackage(fset, batchPackagePath, files, githubPackage, info)
	asksGitHub := func(expr ast.Expr) bool {
		checked, ok := info.Types[expr]
		return ok && isGitHubClientType(checked.Type, methods)
	}
	// A type parameter can stand for a capability, so it counts as one.
	targetsGitHub := func(target ast.Expr) bool {
		if _, checked := info.Types[target]; !checked {
			t.Errorf("%s: the type checker skipped this target, so the guard cannot judge it", fset.Position(target.Pos()))
		}
		_, generic := typeOf(info, target).(*types.TypeParam)
		return generic || asksGitHub(target)
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			caller := ""
			if fn, ok := decl.(*ast.FuncDecl); ok {
				caller = funcName(fn)
				if caller == githubRoleResolver {
					resolverFound = true
					continue
				}
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.Ident:
					use, ok := info.Uses[node].(*types.Func)
					if !ok || use.Signature().Recv() != nil {
						break
					}
					if callers, resolver := githubResolverCallers[use.Name()]; resolver && !slices.Contains(callers, caller) {
						found = append(found, fset.Position(node.Pos()).String())
					}
				case *ast.TypeAssertExpr:
					operand, boxed := operands[node]
					if !boxed {
						operand = node.X // of a type switch, whose cases are below
					}
					if asksGitHub(withoutConversions(info, operand)) || node.Type != nil && targetsGitHub(node.Type) {
						found = append(found, fset.Position(node.Pos()).String())
					}
				case *ast.TypeSwitchStmt:
					for _, clause := range node.Body.List {
						for _, target := range clause.(*ast.CaseClause).List {
							if targetsGitHub(target) {
								found = append(found, fset.Position(target.Pos()).String())
							}
						}
					}
				}
				return true
			})
		}
	}
	return found, resolverFound
}

// boxOperands turns every assertion x.(T) into []interface{}{x}[0].(T) and
// returns each x. The type checker skips T when it does not know the type of x,
// but it knows the type of the box, whatever is in it.
func boxOperands(files []*ast.File) map[*ast.TypeAssertExpr]ast.Expr {
	operands := map[*ast.TypeAssertExpr]ast.Expr{}
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			assertion, ok := node.(*ast.TypeAssertExpr)
			if !ok || assertion.Type == nil {
				return true
			}
			operand, at := assertion.X, assertion.X.Pos()
			operands[assertion] = operand
			anything := &ast.InterfaceType{Interface: at, Methods: &ast.FieldList{Opening: at, Closing: at}}
			assertion.X = &ast.IndexExpr{
				X: &ast.CompositeLit{
					Type:   &ast.ArrayType{Lbrack: at, Elt: anything},
					Lbrace: at, Elts: []ast.Expr{operand}, Rbrace: at,
				},
				Lbrack: at, Index: &ast.BasicLit{ValuePos: at, Kind: token.INT, Value: "0"}, Rbrack: at,
			}
			return true
		})
	}
	return operands
}

// funcName returns the name of a function, or "Receiver.Name" of a method.
func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return fn.Name.Name
	}
	receiver := fn.Recv.List[0].Type
	if pointer, ok := receiver.(*ast.StarExpr); ok {
		receiver = pointer.X
	}
	return types.ExprString(receiver) + "." + fn.Name.Name
}

func typeOf(info *types.Info, expr ast.Expr) types.Type {
	return types.Unalias(info.Types[expr].Type)
}

// withoutConversions returns the value inside parentheses and conversions such
// as any(client).
func withoutConversions(info *types.Info, expr ast.Expr) ast.Expr {
	for {
		expr = ast.Unparen(expr)
		call, ok := expr.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 || !info.Types[call.Fun].IsType() {
			return expr
		}
		expr = call.Args[0]
	}
}

// isGitHubClientType reports whether t is a GitHub client or one of its
// capabilities: a type that declares or embeds a method CLIClient exports.
func isGitHubClientType(t types.Type, clientMethods []string) bool {
	return slices.ContainsFunc(exportedMethods(t), func(name string) bool { return slices.Contains(clientMethods, name) })
}

func exportedMethods(t types.Type) []string {
	if t == nil {
		return nil
	}
	if _, pointer := types.Unalias(t).(*types.Pointer); !pointer && !types.IsInterface(t) {
		t = types.NewPointer(t)
	}
	var names []string
	for method := range types.NewMethodSet(t).Methods() {
		if method.Obj().Exported() {
			names = append(names, method.Obj().Name())
		}
	}
	return names
}

func parseProductionFiles(t *testing.T, fset *token.FileSet, dir string) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	return files
}

func checkPackage(fset *token.FileSet, pkgPath string, files []*ast.File, githubPackage *types.Package, info *types.Info) *types.Package {
	config := types.Config{
		Importer:         githubImporter{githubPackage},
		IgnoreFuncBodies: info == nil,
		Error:            func(error) {},
	}
	checked, _ := config.Check(pkgPath, fset, files, info)
	return checked
}

type githubImporter struct{ github *types.Package }

func (i githubImporter) Import(importPath string) (*types.Package, error) {
	if importPath == githubPackagePath {
		if i.github == nil {
			return nil, fmt.Errorf("%s cannot import itself", importPath)
		}
		return i.github, nil
	}
	empty := types.NewPackage(importPath, path.Base(importPath))
	empty.MarkComplete()
	return empty, nil
}
