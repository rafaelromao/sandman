package socketpath

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A Unix socket that production code opens on its own skips the private
// directory and the peer check, so Dial and Listen are the only way to one.
func TestProductionCodeOpensUnixSocketsOnlyThroughThisPackage(t *testing.T) {
	exempt := []string{"../socketpath", "../testenv"}
	files := 0
	for _, root := range []string{"..", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				// Tests of other packages can check out this repository
				// below a hidden .sandman directory while this one runs.
				hidden := path != root && strings.HasPrefix(entry.Name(), ".")
				if hidden || slices.Contains(exempt, filepath.ToSlash(path)) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			files++
			set := token.NewFileSet()
			file, err := parser.ParseFile(set, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				if namesUnixSocket(node) {
					t.Errorf("%s opens a Unix socket directly; use socketpath.Dial or socketpath.Listen", set.Position(node.Pos()))
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files == 0 {
		t.Fatal("found no production files to check")
	}
}

// namesUnixSocket reports whether the node names a Unix network, in whatever
// way the name reaches a dialer, or a function that opens only such sockets.
func namesUnixSocket(node ast.Node) bool {
	switch node := node.(type) {
	case *ast.BasicLit:
		return slices.Contains([]string{`"unix"`, `"unixgram"`, `"unixpacket"`}, node.Value)
	case *ast.SelectorExpr:
		return slices.Contains([]string{"DialUnix", "ListenUnix", "ListenUnixgram"}, node.Sel.Name)
	}
	return false
}

func TestNamesUnixSocket_FindsEveryWayToOpenOne(t *testing.T) {
	cases := map[string]bool{
		`net.Dial("unix", path)`:                             true,
		`dialer.DialContext(ctx, "unix", path)`:              true,
		`net.ListenUnix(network, address)`:                   true,
		`func() { network := "unix"; net.Dial(network, p) }`: true,
		`net.Dial("tcp", address)`:                           false,
		`socketpath.Dial(ctx, address, 0)`:                   false,
	}
	for source, want := range cases {
		expr, err := parser.ParseExpr(source)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		ast.Inspect(expr, func(node ast.Node) bool {
			found = found || namesUnixSocket(node)
			return true
		})
		if found != want {
			t.Errorf("%s: found = %t, want %t", source, found, want)
		}
	}
}
