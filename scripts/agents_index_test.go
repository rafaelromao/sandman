package main

import (
	"bytes"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"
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
	var rendered bytes.Buffer
	markdown := goldmark.New(goldmark.WithRendererOptions(goldmarkhtml.WithUnsafe()))
	if err := markdown.Convert(content, &rendered); err != nil {
		t.Fatal(err)
	}
	// Rendering resolves Markdown reference links and retains literal HTML links.
	// Skip comments and consume entire quoted attributes before matching href.
	tags := regexp.MustCompile(`(?is)<!--.*?-->|<a\s+((?:[^"'<>]|"[^"]*"|'[^']*')*)>`)
	attributes := regexp.MustCompile(`([^\s=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s]+)))?`)
	for _, tag := range tags.FindAllStringSubmatch(rendered.String(), -1) {
		for _, attribute := range attributes.FindAllStringSubmatch(tag[1], -1) {
			if strings.EqualFold(attribute[1], "href") {
				checkAgentsIndexLink(t, index, html.UnescapeString(attribute[2]+attribute[3]+attribute[4]))
				break
			}
		}
	}
}

func checkAgentsIndexLink(t *testing.T, index, link string) {
	t.Helper()
	destination, err := url.Parse(link)
	if err != nil {
		t.Errorf("invalid link %q: %v", link, err)
		return
	}
	if destination.IsAbs() || destination.Host != "" || strings.HasPrefix(destination.Path, "/") {
		return
	}
	target := index
	if destination.Path != "" {
		target = filepath.Join(filepath.Dir(index), filepath.FromSlash(destination.Path))
	}
	source, err := os.ReadFile(target)
	if err != nil {
		t.Errorf("link %q: %v", link, err)
	} else if destination.Fragment != "" && !hasHeadingAnchor(source, destination.Fragment) {
		t.Errorf("link %q: no matching heading in %s", link, target)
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
					raw := string(value.Segment.Value(source))
					if _, code := value.Parent().(*ast.CodeSpan); !code {
						raw = html.UnescapeString(raw)
					}
					label.WriteString(raw)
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
