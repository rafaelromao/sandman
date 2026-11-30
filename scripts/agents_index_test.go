package main

import (
	"bytes"
	"fmt"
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
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"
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
	// Consume entire quoted attributes before matching href.
	tags := regexp.MustCompile(`(?is)<a\s+((?:[^"'<>]|"[^"]*"|'[^']*')*)>`)
	attributes := regexp.MustCompile(`([^\s=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s]+)))?`)
	for _, tag := range tags.FindAllStringSubmatch(rendered, -1) {
		for _, attribute := range attributes.FindAllStringSubmatch(tag[1], -1) {
			if strings.EqualFold(attribute[1], "href") {
				link := html.UnescapeString(attribute[2] + attribute[3] + attribute[4])
				if err := checkAgentsIndexLink(index, link); err != nil {
					t.Errorf("link %q: %v", link, err)
				}
				break
			}
		}
	}
}

func renderAgentsMarkdown(source []byte) (string, error) {
	var rendered bytes.Buffer
	markdown := goldmark.New(goldmark.WithRendererOptions(goldmarkhtml.WithUnsafe()))
	err := markdown.Convert(source, &rendered)
	comments := regexp.MustCompile(`(?s)<!--.*?-->`)
	return comments.ReplaceAllString(rendered.String(), ""), err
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

func hasHeadingAnchor(rendered, fragment string) bool {
	used := make(map[string]bool)
	headings := regexp.MustCompile(`(?is)<h[1-6](?:\s[^>]*)?>(.*?)</h[1-6]>`)
	tags := regexp.MustCompile(`(?s)<(?:[^"'<>]|"[^"]*"|'[^']*')+>`)
	for _, heading := range headings.FindAllStringSubmatch(rendered, -1) {
		label := html.UnescapeString(tags.ReplaceAllString(heading[1], ""))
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
	source := "<!-- <h2>Hidden</h2><h2>Build</h2> -->\n\n## Build\n\n## Copyright &copy Notice\n\n## A &amp; B\n"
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
		{"/missing.md#heading", false},
	} {
		t.Run(test.link, func(t *testing.T) {
			if err := checkAgentsIndexLink(index, test.link); (err == nil) != test.valid {
				t.Fatalf("valid = %v, got %v", test.valid, err)
			}
		})
	}
}
