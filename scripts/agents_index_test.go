package main

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/yuin/goldmark"
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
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
	rendered, err := renderAgentsMarkdown(content)
	if err != nil {
		t.Fatal(err)
	}
	// Rendering resolves Markdown reference links and retains literal HTML links.
	for _, link := range renderedLinks(rendered) {
		if err := checkAgentsIndexLink(index, link); err != nil {
			t.Errorf("link %q: %v", link, err)
		}
	}
}

func renderAgentsMarkdown(source []byte) (*html.Node, error) {
	var rendered bytes.Buffer
	markdown := goldmark.New(goldmark.WithRendererOptions(goldmarkhtml.WithUnsafe()))
	if err := markdown.Convert(source, &rendered); err != nil {
		return nil, err
	}
	// A structured parse keeps attribute values and comments out of the
	// link and heading passes.
	return html.Parse(&rendered)
}

func walkElements(node *html.Node, visit func(*html.Node)) {
	if node.Type == html.ElementNode {
		visit(node)
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		walkElements(child, visit)
	}
}

func renderedLinks(document *html.Node) []string {
	var links []string
	walkElements(document, func(node *html.Node) {
		if node.DataAtom != atom.A {
			return
		}
		for _, attribute := range node.Attr {
			if attribute.Namespace == "" && strings.EqualFold(attribute.Key, "href") {
				links = append(links, attribute.Val)
				return
			}
		}
	})
	return links
}

func nodeText(node *html.Node) string {
	var text strings.Builder
	var collect func(*html.Node)
	collect = func(n *html.Node) {
		if n.Type == html.TextNode {
			text.WriteString(n.Data)
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			collect(child)
		}
	}
	collect(node)
	return text.String()
}

func checkAgentsIndexLink(index, link string) error {
	destination, err := url.Parse(link)
	if err != nil {
		return err
	}
	if destination.IsAbs() || destination.Host != "" {
		return nil
	}
	target := index
	if destination.Path != "" {
		// The index is at the repository root, including for leading-slash links.
		target = filepath.Join(filepath.Dir(index), filepath.FromSlash(strings.TrimPrefix(destination.Path, "/")))
	}
	source, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	if destination.Fragment == "" {
		return nil
	}
	rendered, err := renderAgentsMarkdown(source)
	if err != nil {
		return err
	}
	if !hasHeadingAnchor(rendered, destination.Fragment) {
		return fmt.Errorf("no matching heading in %s", target)
	}
	return nil
}

func headingLabels(document *html.Node) []string {
	var labels []string
	walkElements(document, func(node *html.Node) {
		switch node.DataAtom {
		case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
			labels = append(labels, nodeText(node))
		}
	})
	return labels
}

func hasHeadingAnchor(rendered *html.Node, fragment string) bool {
	used := make(map[string]bool)
	for _, label := range headingLabels(rendered) {
		base := strings.Map(func(r rune) rune {
			switch {
			case r == ' ':
				return '-'
			case unicode.IsLetter(r), unicode.IsDigit(r), unicode.IsMark(r), r == '-', r == '_':
				return unicode.ToLower(r)
			default:
				return -1
			}
		}, label)
		anchor := base
		for suffix := 1; used[anchor]; suffix++ {
			anchor = base + "-" + strconv.Itoa(suffix)
		}
		used[anchor] = true
		if anchor == fragment {
			return true
		}
	}
	return false
}

func TestAgentsIndexRootLinksAndHeadingEntities(t *testing.T) {
	root := t.TempDir()
	index := filepath.Join(root, "AGENTS.md")
	source := "<!-- <h2>Hidden</h2><h2>Build</h2> -->\n\n<div title=\"<h2>Retired</h2>\">Example</div>\n\n## Build\n\n## Copyright &copy Notice\n\n## A &amp; B\n"
	if err := os.WriteFile(filepath.Join(root, "copyright.md"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		link  string
		valid bool
	}{
		{"/copyright.md#copyright-copy-notice", true},
		{"/copyright.md#copyright--notice", false},
		{"/copyright.md#a--b", true},
		{"/copyright.md#build", true},
		{"/copyright.md#build-1", false},
		{"/copyright.md#hidden", false},
		{"/copyright.md#retired", false},
		{"/missing.md#heading", false},
	} {
		t.Run(test.link, func(t *testing.T) {
			if err := checkAgentsIndexLink(index, test.link); (err == nil) != test.valid {
				t.Fatalf("valid = %v, got %v", test.valid, err)
			}
		})
	}
}

func TestAgentsIndexLinksIgnoreAttributeText(t *testing.T) {
	source := "<div title='<a href=\"missing.md\">'>Example</div>\n\n<a href=\"real.md\">Real</a>\n\n[Doc](doc.md#part)\n"
	document, err := renderAgentsMarkdown([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(renderedLinks(document), ",")
	if got != "real.md,doc.md#part" {
		t.Fatalf("links = %q, want real.md,doc.md#part", got)
	}
}
