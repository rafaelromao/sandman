package skill

import (
	"bufio"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/rafaelromao/sandman/internal/atomicfs"
)

const embeddedSkillRoot = "sandman"

const manifestFileName = ".sandman-sync-manifest.json"

//go:embed sandman/**
var embeddedSkills embed.FS

// ReviewTemplateDigests returns the SHA-256 digests of every built-in review
// prompt generation, newest first. The inventory ships with the blind reviewer
// so its helper and Sandman recognise the same generations.
func ReviewTemplateDigests() []string {
	data, err := embeddedSkills.ReadFile(embeddedSkillRoot + "/blind-review/review-templates.sha256")
	if err != nil {
		panic(fmt.Sprintf("read review template inventory: %v", err))
	}
	return strings.Fields(string(data))
}

// These inventories record complete file sets from before the review skill
// rename (00ee6c44419a) and before the code-review evals (10761840bbd4).
// Legacy installs may contain rendered settings, so only paths are compared.
//
//go:embed legacy-layouts/pre-code-review.txt
var preCodeReviewLayout string

//go:embed legacy-layouts/pre-code-review-evals.txt
var preCodeReviewEvalsLayout string

// sessionExportHelpers are the retired files that listed and exported agent
// sessions. An installation without a sync manifest may still carry them beside
// an otherwise current tree.
var sessionExportHelpers = []string{
	"blind-review/opencode-parent-v2.jq",
	"blind-review/permission-v1.jq",
	"blind-review/spawn-opencode-v2.sh",
	"blind-review/test_transport.py",
}

// DefaultSkill returns the embedded Sandman skill definition.
func DefaultSkill() string {
	data, err := fs.ReadFile(embeddedSkills, embeddedSkillRoot+"/SKILL.md")
	if err != nil {
		panic(fmt.Sprintf("read embedded skill: %v", err))
	}
	return string(data)
}

type SyncOptions struct {
	HomeDir     string
	In          io.Reader
	Out         io.Writer
	Interactive bool
}

// Sync writes the embedded Sandman skill into the shared agent skills directory
// and links it into Claude Code's skills directory (see
// syncClaudeCodeSkillLinks). The tree is one copy per user, shared by every
// repository on the machine, so files are installed byte for byte: skills
// resolve repository and run values at run time instead (ADR-0058).
func Sync(opts SyncOptions) error {
	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" {
		return fmt.Errorf("home dir required")
	}

	targetDir := filepath.Join(homeDir, ".agents", "skills", embeddedSkillRoot)
	exists, err := pathExists(targetDir)
	if err != nil {
		return fmt.Errorf("check skill directory: %w", err)
	}
	if exists {
		managed, err := matchesManagedTree(targetDir)
		if err != nil {
			return err
		}
		if !managed {
			if !opts.Interactive {
				return fmt.Errorf("shared sandman skill at %q has local edits; rerun in a TTY to confirm overwrite", targetDir)
			}
			ok, err := confirmOverwrite(opts.In, opts.Out, fmt.Sprintf("Shared sandman skill at %s has local edits. Overwrite?", targetDir))
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("skill sync cancelled")
			}
		}
		if err := os.RemoveAll(targetDir); err != nil {
			return fmt.Errorf("remove existing skill tree %q: %w", targetDir, err)
		}
	}

	if err := fs.WalkDir(embeddedSkills, embeddedSkillRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("walk embedded skill %q: %w", path, err)
		}

		rel := strings.TrimPrefix(path, embeddedSkillRoot)
		rel = strings.TrimPrefix(rel, "/")

		targetPath := targetDir
		if rel != "" {
			targetPath = filepath.Join(targetDir, filepath.FromSlash(rel))
		}

		if d.IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return fmt.Errorf("create skill directory %q: %w", targetPath, err)
			}
			return nil
		}

		data, err := fs.ReadFile(embeddedSkills, path)
		if err != nil {
			return fmt.Errorf("read embedded skill file %q: %w", path, err)
		}
		mode := fs.FileMode(0o644)
		if strings.HasSuffix(path, ".sh") {
			mode = 0o755
		}
		if err := os.WriteFile(targetPath, data, mode); err != nil {
			return fmt.Errorf("write skill file %q: %w", targetPath, err)
		}
		// WriteFile preserves an existing file's mode. Upgrade helpers copied
		// by older installations too; embedded assets do not retain exec bits.
		if mode&0o111 != 0 {
			if err := os.Chmod(targetPath, mode); err != nil {
				return fmt.Errorf("make skill helper executable %q: %w", targetPath, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := writeManifest(targetDir); err != nil {
		return err
	}
	syncClaudeCodeSkillLinks(homeDir, targetDir, opts.Out)
	return nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func matchesManagedTree(targetDir string) (bool, error) {
	manifest, err := readManifest(targetDir)
	if err != nil {
		return false, err
	}
	if manifest != nil {
		return matchesManifest(targetDir, manifest)
	}
	return matchesLegacyManagedTree(targetDir)
}

func matchesLegacyManagedTree(targetDir string) (bool, error) {
	expectedFiles, err := embeddedFileSet()
	if err != nil {
		return false, err
	}
	actualFiles, err := diskFileSet(targetDir)
	if err != nil {
		return false, fmt.Errorf("walk installed skill tree: %w", err)
	}
	// Unmanifested installations predate the template inventory.
	delete(actualFiles, filepath.FromSlash("blind-review/review-templates.sha256"))
	var previousFiles []string
	for _, path := range expectedFiles {
		if filepath.ToSlash(path) != "blind-review/review-templates.sha256" {
			previousFiles = append(previousFiles, path)
		}
	}
	layouts := [][]string{
		previousFiles,
		slices.Concat(previousFiles, sessionExportHelpers),
		strings.Fields(preCodeReviewEvalsLayout),
		strings.Fields(preCodeReviewLayout),
	}
	for _, layout := range layouts {
		if matchesLegacyLayout(actualFiles, layout, false) || matchesLegacyLayout(actualFiles, layout, true) {
			return true, nil
		}
	}
	return false, nil
}

func matchesLegacyLayout(actualFiles map[string]struct{}, layout []string, useSelfReview bool) bool {
	if len(actualFiles) != len(layout) {
		return false
	}
	for _, path := range layout {
		// Apply the old name to the entire directory so the tree cannot
		// mix files from both names.
		if useSelfReview {
			if rest, ok := strings.CutPrefix(filepath.ToSlash(path), "code-review/"); ok {
				path = "self-review/" + rest
			}
		}
		if _, ok := actualFiles[filepath.FromSlash(path)]; !ok {
			return false
		}
	}
	return true
}

func embeddedFileSet() ([]string, error) {
	var files []string
	err := fs.WalkDir(embeddedSkills, embeddedSkillRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, embeddedSkillRoot+"/")
		files = append(files, filepath.FromSlash(rel))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk embedded skill tree: %w", err)
	}
	sort.Strings(files)
	return files, nil
}

func diskFileSet(targetDir string) (map[string]struct{}, error) {
	files := map[string]struct{}{}
	err := filepath.WalkDir(targetDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(targetDir, path)
		if err != nil {
			return err
		}
		if rel == manifestFileName {
			return nil
		}
		files[rel] = struct{}{}
		return nil
	})
	return files, err
}

type manifest struct {
	Files map[string]string `json:"files"`
}

func readManifest(targetDir string) (*manifest, error) {
	path := filepath.Join(targetDir, manifestFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read installed skill manifest: %w", err)
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse installed skill manifest: %w", err)
	}
	if m.Files == nil {
		m.Files = map[string]string{}
	}
	return &m, nil
}

func writeManifest(targetDir string) error {
	files, err := diskFileSet(targetDir)
	if err != nil {
		return fmt.Errorf("walk installed skill tree for manifest: %w", err)
	}
	m := manifest{Files: map[string]string{}}
	for rel := range files {
		hash, err := fileHash(filepath.Join(targetDir, rel))
		if err != nil {
			return fmt.Errorf("hash installed skill file %q: %w", rel, err)
		}
		m.Files[rel] = hash
	}
	return atomicfs.WriteAtomicJSON(filepath.Join(targetDir, manifestFileName), m, 0o644)
}

func matchesManifest(targetDir string, m *manifest) (bool, error) {
	actualFiles, err := diskFileSet(targetDir)
	if err != nil {
		return false, fmt.Errorf("walk installed skill tree: %w", err)
	}
	if len(actualFiles) != len(m.Files) {
		return false, nil
	}
	for rel := range actualFiles {
		expectedHash, ok := m.Files[rel]
		if !ok {
			return false, nil
		}
		actualHash, err := fileHash(filepath.Join(targetDir, rel))
		if err != nil {
			return false, fmt.Errorf("hash installed skill file %q: %w", rel, err)
		}
		if actualHash != expectedHash {
			return false, nil
		}
	}
	return true, nil
}

func fileHash(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func confirmOverwrite(in io.Reader, out io.Writer, msg string) (bool, error) {
	if out == nil {
		out = io.Discard
	}
	fmt.Fprintf(out, "%s [y/N]: ", msg)
	if in == nil {
		return false, fmt.Errorf("interactive confirmation requires input")
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && err != io.EOF {
		return false, err
	}
	line = strings.TrimSpace(strings.ToLower(line))
	return line == "y" || line == "yes", nil
}
