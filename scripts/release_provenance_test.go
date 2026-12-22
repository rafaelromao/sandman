package main

import (
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const releaseWorkflowPath = "../.github/workflows/release.yml"

type publishStep struct {
	If              string            `yaml:"if"`
	Uses            string            `yaml:"uses"`
	Run             string            `yaml:"run"`
	With            map[string]string `yaml:"with"`
	ContinueOnError any               `yaml:"continue-on-error"`
}

func readPublishSteps(t *testing.T) []publishStep {
	t.Helper()
	var workflow struct {
		Jobs map[string]struct {
			Steps []publishStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readFileText(t, releaseWorkflowPath)), &workflow); err != nil {
		t.Fatal(err)
	}
	steps := workflow.Jobs["publish"].Steps
	if len(steps) == 0 {
		t.Fatal("release.yml lacks the publish job's steps")
	}
	return steps
}

// onlyStep returns the position of the single step that matches.
func onlyStep(t *testing.T, steps []publishStep, name string, matches func(publishStep) bool) int {
	t.Helper()
	found := -1
	for i, step := range steps {
		if !matches(step) {
			continue
		}
		if found >= 0 {
			t.Fatalf("publish has more than one %s step", name)
		}
		found = i
	}
	if found < 0 {
		t.Fatalf("publish has no %s step", name)
	}
	return found
}

func usesAction(action string) func(publishStep) bool {
	return func(step publishStep) bool { return strings.HasPrefix(step.Uses, action+"@") }
}

func TestPublishSignsPackagedAssetsBeforeTheyArePublic(t *testing.T) {
	steps := readPublishSteps(t)
	packaging := onlyStep(t, steps, "GoReleaser", usesAction("goreleaser/goreleaser-action"))
	signing := onlyStep(t, steps, "attestation", usesAction("actions/attest"))
	finalizing := onlyStep(t, steps, "finalization", func(step publishStep) bool {
		return strings.Contains(step.Run, "scripts/publication_finalize.py")
	})
	if packaging > signing || signing > finalizing {
		t.Errorf("provenance must be signed after packaging and before publication: packaging %d, signing %d, finalizing %d", packaging, signing, finalizing)
	}

	attest := steps[signing]
	if attest.If != "steps.prepare.outputs.complete != 'true'" {
		t.Errorf("a rerun of a public release must not sign again: if = %q", attest.If)
	}
	if attest.ContinueOnError != nil {
		t.Error("an unsigned release must stay private")
	}
	// Decoding drops comments, and TestSecurityWorkflowContract checks only the SHA.
	if !regexp.MustCompile(`(?m)uses: actions/attest@[a-f0-9]{40} # v\d+\.\d+\.\d+$`).MatchString(readFileText(t, releaseWorkflowPath)) {
		t.Error("the attestation action must be pinned by full commit SHA with a version comment")
	}

	patterns := strings.Fields(attest.With["subject-path"])
	signed := func(name string) bool {
		return slices.ContainsFunc(patterns, func(pattern string) bool {
			matched, err := path.Match(pattern, name)
			if err != nil {
				t.Fatal(err)
			}
			return matched
		})
	}
	for _, asset := range []string{
		"dist/sandman_1.0.0_linux_amd64.tar.gz",
		"dist/sandman_1.0.0_linux_arm64.tar.gz",
		"dist/sandman_1.0.0_darwin_amd64.tar.gz",
		"dist/sandman_1.0.0_darwin_arm64.tar.gz",
		"dist/checksums.txt",
	} {
		if !signed(asset) {
			t.Errorf("release asset %s has no provenance", asset)
		}
	}
	for _, internal := range []string{
		"dist/artifacts.json",
		"dist/metadata.json",
		"dist/config.yaml",
		"dist/CHANGELOG.md",
		"dist/linux-amd64_linux_amd64_v1/sandman",
	} {
		if signed(internal) {
			t.Errorf("%s is not a release asset and must not be signed", internal)
		}
	}
	if len(attest.With) != 1 {
		t.Errorf("only subject-path may be set, so the action generates build provenance: %v", attest.With)
	}

	granted := readPermissionWorkflow(t, releaseWorkflowPath).Jobs["publish"].Permissions
	for _, scope := range []string{"id-token", "attestations"} {
		if granted[scope] != "write" {
			t.Errorf("publish cannot sign provenance without %s: write", scope)
		}
	}
}

func TestOnlyPublishMaySignProvenance(t *testing.T) {
	release := readPermissionWorkflow(t, releaseWorkflowPath)
	want := map[string]string{"contents": "write", "id-token": "write", "attestations": "write"}
	if got := release.Jobs["publish"].Permissions; !maps.Equal(got, want) {
		t.Errorf("publish permissions = %v, want %v", got, want)
	}
	// The snapshot job packages unmerged pull requests, so it must never sign.
	ci := readPermissionWorkflow(t, "../.github/workflows/go.yml")
	for _, workflow := range []struct {
		name string
		permissionWorkflow
	}{{"release.yml", release}, {"go.yml", ci}} {
		grants := map[string]map[string]string{"workflow": workflow.Permissions}
		for job, definition := range workflow.Jobs {
			if workflow.name != "release.yml" || job != "publish" {
				grants["job "+job] = definition.Permissions
			}
		}
		for owner, permissions := range grants {
			for _, scope := range []string{"id-token", "attestations"} {
				if level, ok := permissions[scope]; ok {
					t.Errorf("%s %s requests %s: %s; only publish signs releases", workflow.name, owner, scope, level)
				}
			}
		}
	}
	if strings.Contains(readFileText(t, "../.github/workflows/go.yml"), "actions/attest") {
		t.Error("pull-request packaging must not create attestations")
	}
}

func TestReleaseDocsShowProvenanceCheckAndPinnedInstaller(t *testing.T) {
	for _, path := range []string{"../README.md", "../docs/development/releasing.md"} {
		commands := strings.Split(strings.ReplaceAll(readFileText(t, path), "\\\n", " "), "\n")
		for name, parts := range map[string][]string{
			// Without the source ref, an edited release.yml on any branch would pass.
			"provenance check": {
				"gh attestation verify ",
				"--repo rafaelromao/sandman ",
				"--signer-workflow rafaelromao/sandman/.github/workflows/release.yml",
				"--source-ref refs/heads/main",
			},
			"installer pinned to the release tag": {
				"https://raw.githubusercontent.com/rafaelromao/sandman/${TAG}/scripts/install.sh",
				`--version "$TAG"`,
			},
		} {
			if !slices.ContainsFunc(commands, func(command string) bool {
				return !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(command, part) })
			}) {
				t.Errorf("%s lacks one command for the %s with %q", path, name, parts)
			}
		}
	}
}

func readFileText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
