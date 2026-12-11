// Package agentquota owns the user-editable vocabulary that recognises a
// built-in agent's provider usage-limit (quota) response. The phrases live in
// a repository's .sandman/agent-quota.md, materialized from the embedded
// default when missing and read again on every use, so edits take effect
// without a restart. The package holds no mutable state: callers load a
// Vocabulary and pass it to the agent strategy that applies its structural
// gates.
package agentquota

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rafaelromao/sandman/internal/atomicfs"
)

//go:embed default.md
var defaultMarkdown string

// DefaultMarkdown returns the phrase file shipped with Sandman.
func DefaultMarkdown() string { return defaultMarkdown }

// Default returns the vocabulary of the shipped phrase file. It panics if the
// embedded default is invalid, which its own test rules out.
func Default() Vocabulary {
	vocabulary, err := Parse("embedded default", []byte(defaultMarkdown))
	if err != nil {
		panic(err)
	}
	return vocabulary
}

// Vocabulary is a validated list of normalized quota phrases. The zero value
// matches nothing.
type Vocabulary struct {
	phrases []string
}

// Phrases returns a copy of the normalized phrases in file order.
func (v Vocabulary) Phrases() []string {
	return append([]string(nil), v.phrases...)
}

// Matches reports whether text contains any phrase, compared literally and
// case-insensitively.
func (v Vocabulary) Matches(text string) bool {
	lower := strings.ToLower(text)
	for _, phrase := range v.phrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// Load reads the phrase file at path, first writing the shipped default when
// no file exists. An existing file is never replaced: the default is published
// without overwriting, so a file that appears meanwhile (an edit, another
// launch, the review daemon) is read instead.
func Load(path string) (Vocabulary, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := materialize(path); err != nil {
			return Vocabulary{}, err
		}
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return Vocabulary{}, fmt.Errorf("agent quota phrases: read %s: %w", path, err)
	}
	return Parse(path, data)
}

// materialize writes the shipped default to path unless a file exists there.
// The default appears complete or not at all. Where the file system cannot
// hard-link, it falls back to an atomic rename after a fresh existence check.
func materialize(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("agent quota phrases: create %s: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("agent quota phrases: open %s: %w", dir, err)
	}
	defer root.Close()
	err = atomicfs.WriteAtomicNew(root, filepath.Base(path), []byte(defaultMarkdown), 0o644)
	if err == nil || errors.Is(err, os.ErrExist) {
		return nil
	}
	if _, statErr := os.Stat(path); statErr == nil {
		return nil
	}
	if err := atomicfs.WriteAtomic(path, []byte(defaultMarkdown), 0o644); err != nil {
		return fmt.Errorf("agent quota phrases: write default %s: %w", path, err)
	}
	return nil
}

// Parse validates phrase file content. name identifies the source in errors.
//
// Lines whose first non-blank character is `#` are comments and blank lines
// are ignored. Every other line must be a bullet (`-`, `*` or `+`) holding one
// phrase, which is trimmed and lowercased. Empty phrases, duplicate
// normalized phrases, and a file with no phrases are rejected.
func Parse(name string, data []byte) (Vocabulary, error) {
	var phrases []string
	firstLine := map[string]int{}
	for index, line := range strings.Split(string(data), "\n") {
		number := index + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// A bullet is its marker followed by a space, so a markdown rule
		// (`---`) or emphasis never becomes a short phrase that would match
		// unrelated errors.
		if !strings.ContainsRune("-*+", rune(trimmed[0])) || len(trimmed) > 1 && trimmed[1] != ' ' && trimmed[1] != '\t' {
			return Vocabulary{}, invalid(name, number, "expected a bullet (`-`, `*` or `+`) and a space followed by a phrase, or a `#` comment")
		}
		phrase := strings.ToLower(strings.TrimSpace(trimmed[1:]))
		if phrase == "" {
			return Vocabulary{}, invalid(name, number, "empty phrase; write the phrase after the bullet or delete the line")
		}
		if first, ok := firstLine[phrase]; ok {
			return Vocabulary{}, invalid(name, number, fmt.Sprintf("duplicate phrase %q (first listed on line %d); delete one of them", phrase, first))
		}
		firstLine[phrase] = number
		phrases = append(phrases, phrase)
	}
	if len(phrases) == 0 {
		return Vocabulary{}, fmt.Errorf("agent quota phrases: %s: no phrases; add at least one `- phrase` line, or delete the file to restore the defaults", name)
	}
	return Vocabulary{phrases: phrases}, nil
}

func invalid(name string, line int, reason string) error {
	return fmt.Errorf("agent quota phrases: %s:%d: %s", name, line, reason)
}
