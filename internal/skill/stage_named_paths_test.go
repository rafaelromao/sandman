package skill

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// broadStagingRe matches staging forms that sweep every pending change into
// one command: `git add -A`/`--all`/`-u`/`--update`, `git add .`, and
// `git commit -a`-style flags. Such commands can commit credentials, build
// output, or dependency directories that are not part of the change, so
// shipped skills must stage named, reviewed paths instead. Long-form flags
// such as `--amend` stage nothing and are not matched.
var broadStagingRe = regexp.MustCompile(
	"git[[:space:]]+(-C[[:space:]]+[^[:space:]]+[[:space:]]+)?" +
		"(add[[:space:]]+(-A|--all|-u|--update|\\.(\\s|$|\\x60))|" +
		"commit[[:space:]]+-[a-zA-Z]*a[a-zA-Z]*([[:space:]]|$))",
)

// TestShippedSkillsStageNamedPaths asserts that no shipped skill or prompt
// template stages every pending change at once, and that the skills which
// commit work tell the agent to review the working tree first.
func TestShippedSkillsStageNamedPaths(t *testing.T) {
	var files []string
	for _, root := range []string{"sandman", filepath.Join("..", "prompt")} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if ext := filepath.Ext(path); ext == ".md" || ext == ".sh" {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	if len(files) == 0 {
		t.Fatal("no shipped skill or prompt files found")
	}

	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if loc := broadStagingRe.FindStringIndex(line); loc != nil {
				t.Errorf("%s:%d stages every pending path at once (%q); stage only named, reviewed paths",
					filepath.ToSlash(file), i+1, line[loc[0]:loc[1]])
			}
		}
	}

	for _, file := range []string{"sandman/implement/SKILL.md", "sandman/review-cycle/SKILL.md"} {
		data, err := os.ReadFile(filepath.FromSlash(file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if !strings.Contains(string(data), "git status --porcelain") {
			t.Errorf("%s must tell the agent to review `git status --porcelain` output before staging", file)
		}
	}
}
