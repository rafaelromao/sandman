package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

func TestAgentsIndexSize(t *testing.T) {
	const limit = 8192
	content, err := os.ReadFile("../AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(content) > limit {
		t.Errorf("AGENTS.md is %d bytes; maximum is %d", len(content), limit)
	}
}

func TestAgentsIndexLinks(t *testing.T) {
	const index = "../AGENTS.md"
	content, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	parser := goldmark.DefaultParser()
	err = ast.Walk(parser.Parse(text.NewReader(content)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		link, ok := node.(*ast.Link)
		if !entering || !ok {
			return ast.WalkContinue, nil
		}
		destination, err := url.Parse(string(link.Destination))
		if err != nil {
			t.Errorf("invalid link %q: %v", link.Destination, err)
			return ast.WalkContinue, nil
		}
		if destination.IsAbs() || destination.Host != "" || strings.HasPrefix(destination.Path, "/") {
			return ast.WalkContinue, nil
		}
		target := index
		if destination.Path != "" {
			target = filepath.Join(filepath.Dir(index), filepath.FromSlash(destination.Path))
		}
		source, err := os.ReadFile(target)
		if err != nil {
			t.Errorf("link %q: %v", link.Destination, err)
		} else if destination.Fragment != "" && !hasHeadingAnchor(source, destination.Fragment) {
			t.Errorf("link %q: no matching heading in %s", link.Destination, target)
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func hasHeadingAnchor(source []byte, fragment string) bool {
	used := make(map[string]bool)
	_ = ast.Walk(goldmark.DefaultParser().Parse(text.NewReader(source)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		heading, ok := node.(*ast.Heading)
		if !entering || !ok {
			return ast.WalkContinue, nil
		}
		var label strings.Builder
		_ = ast.Walk(heading, func(inline ast.Node, entering bool) (ast.WalkStatus, error) {
			if entering {
				switch value := inline.(type) {
				case *ast.Text:
					label.Write(value.Segment.Value(source))
				case *ast.String:
					label.Write(value.Value)
				}
			}
			return ast.WalkContinue, nil
		})
		base := strings.Map(func(r rune) rune {
			switch {
			case r == ' ':
				return '-'
			case unicode.IsLetter(r), unicode.IsDigit(r), unicode.IsMark(r), r == '-', r == '_':
				return unicode.ToLower(r)
			default:
				return -1
			}
		}, label.String())
		anchor := base
		for suffix := 1; used[anchor]; suffix++ {
			anchor = base + "-" + strconv.Itoa(suffix)
		}
		used[anchor] = true
		if anchor == fragment {
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return used[fragment]
}
