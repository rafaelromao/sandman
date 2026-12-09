package agentquota_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/agentquota"
)

func TestLoadMaterializesTheShippedDefaultWhenTheFileIsMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".sandman", "agent-quota.md")

	vocabulary, err := agentquota.Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read materialized file: %v", err)
	}
	if string(written) != agentquota.DefaultMarkdown() {
		t.Fatalf("materialized file differs from the shipped default")
	}
	if !vocabulary.Matches("Error: The USAGE LIMIT HAS BEEN REACHED for your plan") {
		t.Fatalf("default vocabulary does not match a shipped phrase case-insensitively")
	}
	if vocabulary.Matches("ordinary failure") {
		t.Fatalf("default vocabulary matched text without a phrase")
	}
}

func TestLoadRejectsAnInvalidPhraseFileWithAnActionableError(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    []string
	}{
		{name: "empty phrase", content: "- usage limit\n-   \n", want: []string{":2:", "empty phrase"}},
		{name: "duplicate phrase", content: "- Usage Limit\n\n- usage limit \n", want: []string{":3:", "duplicate phrase", `"usage limit"`, "line 1"}},
		{name: "no phrases", content: "# only comments\n\n", want: []string{"no phrases"}},
		{name: "unbulleted text", content: "- usage limit\nusage cap\n", want: []string{":2:", "bullet"}},
		{name: "markdown rule line", content: "- usage limit\n---\n", want: []string{":2:", "bullet"}},
		{name: "bullet without a space", content: "- usage limit\n*usage cap\n", want: []string{":2:", "bullet"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "agent-quota.md")
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}

			_, err := agentquota.Load(path)
			if err == nil {
				t.Fatal("Load() error = nil, want a validation error")
			}
			message := err.Error()
			for _, want := range append([]string{path}, tc.want...) {
				if !strings.Contains(message, want) {
					t.Errorf("error %q does not contain %q", message, want)
				}
			}
			if got, _ := os.ReadFile(path); string(got) != tc.content {
				t.Fatalf("Load() rewrote an invalid file")
			}
		})
	}
}

func TestShippedDefaultIsAValidPhraseFile(t *testing.T) {
	vocabulary, err := agentquota.Parse("default", []byte(agentquota.DefaultMarkdown()))
	if err != nil {
		t.Fatalf("Parse(default) error = %v", err)
	}
	if len(vocabulary.Phrases()) == 0 {
		t.Fatal("shipped default has no phrases")
	}
}

func TestLoadReadsAnEditedFileWithoutReplacingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-quota.md")
	edited := "# my provider\n\n-   Weekly Allowance EXHAUSTED  \n* out of credits\n+ try again later\n"
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}

	vocabulary, err := agentquota.Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatalf("Load() replaced an edited file:\n%s", got)
	}
	for _, text := range []string{"error: weekly allowance exhausted", "You are OUT OF CREDITS", "please try again later"} {
		if !vocabulary.Matches(text) {
			t.Errorf("Matches(%q) = false, want true", text)
		}
	}
	if vocabulary.Matches("usage limit has been reached") {
		t.Fatalf("edited vocabulary still matches a default phrase it no longer lists")
	}
	want := []string{"weekly allowance exhausted", "out of credits", "try again later"}
	if got := vocabulary.Phrases(); !slices.Equal(got, want) {
		t.Fatalf("Phrases() = %q, want %q", got, want)
	}
}
