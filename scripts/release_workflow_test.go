package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/scaffold"
	"gopkg.in/yaml.v3"
)

func TestReleaseConfigUsesAutomaticRCVersioningAfterRC1(t *testing.T) {
	config := readRepositoryFile(t, "../release-please-config.json")
	var releaseConfig struct {
		Versioning     string `json:"versioning"`
		Prerelease     bool   `json:"prerelease"`
		PrereleaseType string `json:"prerelease-type"`
		Packages       map[string]struct {
			ChangelogPath string `json:"changelog-path"`
			ReleaseAs     string `json:"release-as"`
		} `json:"packages"`
	}
	if err := json.Unmarshal([]byte(config), &releaseConfig); err != nil {
		t.Fatalf("parse release-please-config.json: %v", err)
	}
	if releaseConfig.Versioning != "prerelease" || !releaseConfig.Prerelease || releaseConfig.PrereleaseType != "rc" {
		t.Fatalf("release config prerelease settings = (%q, %t, %q), want (prerelease, true, rc)", releaseConfig.Versioning, releaseConfig.Prerelease, releaseConfig.PrereleaseType)
	}

	root := releaseConfig.Packages["."]
	if root.ChangelogPath != "CHANGELOG.md" {
		t.Fatalf("bootstrap changelog path = %q, want CHANGELOG.md", root.ChangelogPath)
	}
	if root.ReleaseAs != "" {
		t.Fatalf("release-as = %q, want removed after RC1", root.ReleaseAs)
	}

	manifest := readRepositoryFile(t, "../.release-please-manifest.json")
	var versions map[string]string
	if err := json.Unmarshal([]byte(manifest), &versions); err != nil {
		t.Fatalf("parse .release-please-manifest.json: %v", err)
	}
	version := versions["."]
	if len(versions) != 1 || !strings.HasPrefix(version, "1.0.0-rc.") {
		t.Fatalf("release manifest = %#v, want generated 1.0.0-rc.N state", versions)
	}
}

func TestReleaseBaselinePreservesCuratedChangelogAndNoDevNull(t *testing.T) {
	if _, err := os.Stat("../dev/null"); err == nil {
		t.Fatal("release automation must not create repository file dev/null")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat repository file dev/null: %v", err)
	}

	changelog := readRepositoryFile(t, "../CHANGELOG.md")
	for _, required := range []string{
		"## [0.2.0] - 2026-07-22",
		"### Added",
		"`rust` BuildToolsPreset.",
		"### Changed",
		"Standard open-source project files: `CONTRIBUTING.md`",
		"### Fixed",
		"`--continue` no longer carries forward a stale",
		"### Removed",
		"`--ralph` flag",
		"[0.2.0]: https://github.com/rafaelromao/sandman/releases/tag/v0.2.0",
	} {
		if !strings.Contains(changelog, required) {
			t.Errorf("curated changelog missing %q", required)
		}
	}

	releasing := readRepositoryFile(t, "../docs/development/releasing.md")
	if strings.Contains(releasing, "/dev/null") {
		t.Fatal("release guide must not describe /dev/null as the changelog path")
	}
	for _, forbidden := range []string{
		"release-as: 1.0.0-rc.1",
		"The next Release Please run should then advance to `v1.0.0-rc.2`.",
	} {
		if strings.Contains(releasing, forbidden) {
			t.Errorf("release guide must not retain bootstrap-specific versioning guidance %q", forbidden)
		}
	}
	for _, required := range []string{
		"now calculates later RC versions",
		"all four platform archives",
	} {
		if !strings.Contains(releasing, required) {
			t.Errorf("release guide missing automatic-versioning guidance %q", required)
		}
	}
}

func TestReleasePolicyDocumentationDescribesAutomaticVersioningAfterRC1(t *testing.T) {
	documentation := readRepositoryFile(t, "../CONTRIBUTING.md")
	if strings.Contains(documentation, "release-as: 1.0.0-rc.1") {
		t.Error("CONTRIBUTING.md must not retain the RC1 bootstrap override")
	}
	if !strings.Contains(documentation, "subsequent RC versions automatically") {
		t.Error("CONTRIBUTING.md must describe automatic subsequent RC versioning")
	}
}

func TestReleaseWorkflowPublishesConfiguredReleaseArtifacts(t *testing.T) {
	release := readRepositoryFile(t, "../.github/workflows/release.yml")
	for _, required := range []string{
		"skip-github-release: true",
		"uses: actions/setup-go@",
		"go-version-file: .go-version",
		"version: v2.10.1",
		"args: release --clean --draft",
		"GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}",
	} {
		if !strings.Contains(release, required) {
			t.Errorf("release workflow missing %q", required)
		}
	}
	for _, forbidden := range []string{"Remove first-release override", "refs/tags/v1.0.0", "release-as\\\": \\\"1.0.0\\\"", "jq 'del(.packages"} {
		if strings.Contains(release, forbidden) {
			t.Errorf("release workflow still contains bootstrap cleanup %q", forbidden)
		}
	}

	// Ordering contracts follow action identity; SHA pinning is checked separately.
	checkout := strings.Index(release, "uses: actions/checkout@")
	setupGo := strings.Index(release, "uses: actions/setup-go@")
	goreleaserStep := strings.Index(release, "uses: goreleaser/goreleaser-action@")
	if checkout == -1 || setupGo == -1 || goreleaserStep == -1 || checkout > setupGo || setupGo > goreleaserStep {
		t.Fatal("release workflow must set up Go after checkout and before GoReleaser")
	}

	setupGoBlock := release[setupGo:goreleaserStep]
	if !strings.Contains(setupGoBlock, "if: steps.prepare.outputs.complete != 'true'") {
		t.Fatal("release workflow Go setup must be gated on release creation")
	}

	releasing := readRepositoryFile(t, "../docs/development/releasing.md")
	for _, required := range []string{
		"Go `1.26.0` from `go.mod`",
		"GoReleaser `v2.10.1`",
		"production release job explicitly installs",
		"`sandman_<version>_linux_arm64.tar.gz`",
	} {
		if !strings.Contains(releasing, required) {
			t.Errorf("release guide missing %q", required)
		}
	}

	goreleaser := readRepositoryFile(t, "../.goreleaser.yml")
	for _, required := range []string{
		"id: linux-amd64",
		"id: linux-arm64",
		"id: darwin-amd64",
		"id: darwin-arm64",
		"format: tar.gz",
		"checksums.txt",
		"sandman_{{ .Version }}_{{ .Os }}_{{ .Arch }}",
		"prerelease: auto",
	} {
		if !strings.Contains(goreleaser, required) {
			t.Errorf("GoReleaser config missing %q", required)
		}
	}
}

func TestReleaseGuideMatchesVerifiedRC1BinaryOutput(t *testing.T) {
	releasing := readRepositoryFile(t, "../docs/development/releasing.md")
	for _, required := range []string{
		"sandman 1.0.0-rc.1",
		"released binary reports version `1.0.0-rc.1`",
	} {
		if !strings.Contains(releasing, required) {
			t.Errorf("release guide missing verified binary output %q", required)
		}
	}
	if strings.Contains(releasing, "sandman v1.0.0-rc.1") {
		t.Error("release guide must not add a v prefix to release binary output")
	}
}

func TestBinaryInstallationDocumentationMatchesReleaseContract(t *testing.T) {
	install := readRepositoryFile(t, "../docs/get-started/install.md")
	for _, required := range []string{
		"https://github.com/rafaelromao/sandman/releases/download/v${VERSION}",
		"sandman_<version>_<os>_<arch>.tar.gz",
		"checksums.txt",
		"TARGET_ARCHIVE=\"sandman_${VERSION}_linux_amd64.tar.gz\"",
		"`sandman_<version>_linux_amd64.tar.gz`",
		"`sandman_<version>_linux_arm64.tar.gz`",
		"`sandman_<version>_darwin_amd64.tar.gz`",
		"`sandman_<version>_darwin_arm64.tar.gz`",
		"grep -F \"  ${TARGET_ARCHIVE}\" checksums.txt | sha256sum -c -",
		"grep -F \"  ${TARGET_ARCHIVE}\" checksums.txt | shasum -a 256 -c -",
		"VERSION=$(curl -fsSL https://api.github.com/repos/rafaelromao/sandman/releases",
		"sandman --version",
		"go install github.com/rafaelromao/sandman/cmd/sandman@latest",
		"curl -fsSL https://raw.githubusercontent.com/rafaelromao/sandman/main/scripts/install.sh | sh -s -- --include-prerelease",
		"--install-dir DIRECTORY",
		"Build from a checkout",
	} {
		if !strings.Contains(install, required) {
			t.Errorf("installation guide missing %q", required)
		}
	}
}

func TestPublicGoInstallationExamplesSelectLatestRelease(t *testing.T) {
	for _, path := range []string{"../README.md", "../docs/get-started/install.md", "../docs/get-started/quickstart.md"} {
		content := readRepositoryFile(t, path)
		if !strings.Contains(content, "go install github.com/rafaelromao/sandman/cmd/sandman@latest") {
			t.Errorf("%s must install the latest release", path)
		}
		if strings.Contains(content, "go install github.com/rafaelromao/sandman/cmd/sandman@v") {
			t.Errorf("%s still contains a fixed release install command", path)
		}
	}
}

func TestReleaseWorkflowUsesCredentialThatTriggersReleasePRChecks(t *testing.T) {
	release := readRepositoryFile(t, "../.github/workflows/release.yml")
	ci := readRepositoryFile(t, "../.github/workflows/go.yml")
	ruleset := readMainRuleset(t)
	contributing := readRepositoryFile(t, "../CONTRIBUTING.md")

	for _, required := range []string{
		"contents: write",
		"issues: write",
		"pull-requests: write",
		"name: Verify release credential",
		"RELEASE_PLEASE_TOKEN secret in the release environment is required",
		"RELEASE_PLEASE_TOKEN: ${{ secrets.RELEASE_PLEASE_TOKEN }}",
		"token: ${{ secrets.RELEASE_PLEASE_TOKEN }}",
	} {
		if !strings.Contains(release, required) {
			t.Errorf("release workflow missing %q", required)
		}
	}

	for _, required := range []string{
		"  pull_request:",
		"semantic-pull-request:",
		"build-linux:",
	} {
		if !strings.Contains(ci, required) {
			t.Errorf("CI workflow missing %q", required)
		}
	}

	for _, required := range []string{
		"build (ubuntu-latest)",
		"portal-continuity-browser",
		"semantic-pull-request",
	} {
		if !ruleset.requires(required) {
			t.Errorf("main ruleset missing required check %q", required)
		}
	}

	for _, required := range []string{
		"RELEASE_PLEASE_TOKEN",
		"Contents",
		"Issues",
		"Pull requests",
		"do not start `pull_request` workflows",
	} {
		if !strings.Contains(contributing, required) {
			t.Errorf("maintainer documentation missing %q", required)
		}
	}
}

func TestReleaseWorkflowRefreshesUnchangedPendingBranch(t *testing.T) {
	release := readRepositoryFile(t, "../.github/workflows/release.yml")
	checkout := strings.Index(release, "name: Checkout release automation")
	refresh := strings.Index(release, "name: Refresh pending release branch")
	setupGo := strings.Index(release, "uses: actions/setup-go@")
	if checkout < 0 || refresh < checkout || setupGo < refresh {
		t.Fatal("release branch refresh must run after checkout and before release publication")
	}
	block := release[checkout:strings.Index(release, "\n  candidate:")]
	for _, required := range []string{"GH_TOKEN: ${{ secrets.RELEASE_PLEASE_TOKEN }}", "run: sh scripts/refresh_release_pr.sh", "timeout-minutes: 5", "persist-credentials: false"} {
		if !strings.Contains(block, required) {
			t.Errorf("release refresh missing %q", required)
		}
	}
	if strings.Contains(block, "if:") {
		t.Fatal("release refresh must also run when release content is unchanged")
	}
}

func TestReleaseValidationWorkflowsRunOnlyForReleasePleaseBranch(t *testing.T) {
	for _, path := range []string{
		"../.github/workflows/full-regression-linux.yml",
		"../.github/workflows/native-compatibility.yml",
	} {
		workflow := readRepositoryFile(t, path)
		for _, required := range []string{
			"  push:",
			"branches: [release-please--branches--main]",
		} {
			if !strings.Contains(workflow, required) {
				t.Errorf("%s missing %q", path, required)
			}
		}
		if strings.Contains(workflow, "  pull_request:") {
			t.Errorf("%s must not run on every pull request", path)
		}
		if strings.Contains(workflow, "Real-agent Preset Matrix") {
			t.Errorf("%s must run the real-agent matrix as part of E2E", path)
		}
	}

	linux := withLocalActions(t, readRepositoryFile(t, "../.github/workflows/full-regression-linux.yml")+readRepositoryFile(t, "../.github/workflows/release-regression-tier.yml"))
	for _, required := range []string{
		`SANDMAN_FULL_REGRESSION: "1"`,
		"tier: unit", "tier: smoke", "tier: integration", "tier: scripted", "tier: scripted-host",
		"name: Install pinned OpenCode CLI", "uses: ./.github/actions/install-opencode\n", "unshare --net",
		"name: Set up Node", "name: Set up Chromium",
		"name: Validate prerequisites and record versions",
		"python3 scripts/release_report.py", "if: ${{ always() }}",
		"needs: [unit, smoke, integration, scripted, scripted-host, review-smoke]", `test "$SCRIPTED_RESULT" = success`, `test "$SCRIPTED_HOST_RESULT" = success`,
		`export CONTAINERS_CONF="$RUNNER_TEMP/containers.conf"`,
		`echo "CONTAINERS_CONF=$CONTAINERS_CONF" >> "$GITHUB_ENV"`,
		"name: Configure Podman runtime", `runtime = "runc"`,
		`test "$(podman info --format '{{.Host.OCIRuntime.Name}}')" = "runc"`,
	} {
		if !strings.Contains(linux, required) {
			t.Errorf("Linux full regression workflow missing %q", required)
		}
	}
	runner := readRepositoryFile(t, "release_tier.sh")
	for _, required := range []string{"SANDMAN_RUN_AGENT_E2E=1", "-tags e2e", "-skip", "-run", "--kill-after=30s", "PIPESTATUS[0]", "exit-code", "-count=1"} {
		if !strings.Contains(runner, required) {
			t.Errorf("release tier runner missing %q", required)
		}
	}
}

func TestNativeCompatibilityCoversAllFourArches(t *testing.T) {
	jobs := nativePlatformJobs(t)
	for _, platform := range []struct{ goos, goarch, machine, runner, label string }{
		{"darwin", "amd64", "x86_64", "macos-15-intel", "Intel"},
		{"darwin", "arm64", "arm64", "macos-15", "Apple Silicon"},
		{"linux", "arm64", "aarch64", "ubuntu-24.04-arm", "Linux arm64"},
		{"linux", "amd64", "x86_64", "ubuntu-latest", "Linux amd64"},
	} {
		name := "Native Compatibility (" + platform.goos + "/" + platform.goarch + ")"
		for _, required := range []string{
			"runs-on: " + platform.runner + "\n",
			"timeout-minutes: 45",
			"name: Build native Sandman (" + platform.label + ")\n",
			`test "$(uname -m)" = "` + platform.machine + `"`,
			`test "$(go env GOOS)" = "` + platform.goos + `"`,
			`test "$(go env GOARCH)" = "` + platform.goarch + `"`,
			`go build -o "$RUNNER_TEMP/sandman" ./cmd/sandman`,
			"name: Test native socket compatibility",
			"TestResolvePortalPeerPIDReturnsCallerPID",
			"TestDiscoverPortalInstances_LongPathBindsAndDials",
			"TestPortal_RunStream_BridgesControlSocketToSSE",
			"TestAttach_(ReadsFromSocket|ExitsOnEOF|FindsLongPathReviewSock)",
			"name: Test native portal process",
			"TestPortal_E2E_TwoLiveRuns",
			"name: Test native portal abort endpoint",
			"TestPortal_E2E_AbortReturns404ForUnknownRun",
			"name: native-" + platform.goos + "-" + platform.goarch + "-${{ github.sha }}\n",
		} {
			if !strings.Contains(jobs[name], required) {
				t.Errorf("%s missing %q", name, required)
			}
		}
	}

	portalE2ETests := readRepositoryFile(t, "../internal/cmd/portal_e2e_test.go")
	for _, funcName := range []string{
		"TestPortal_E2E_TwoLiveRuns",
		"TestPortal_E2E_AbortReturns404ForUnknownRun",
	} {
		body, start := extractGoFunction(t, portalE2ETests, funcName)
		if start == -1 {
			t.Fatalf("native compatibility contract requires %s in portal_e2e_test.go", funcName)
		}
		if strings.Contains(body, `t.Skip("skip e2e in CI")`) || strings.Contains(body, `t.Skip("no container runtime available in CI")`) {
			t.Errorf("%s must not self-skip on CI; it is one of the hermetic cases the native compatibility suite must run", funcName)
		}
	}
}

func extractGoFunction(t *testing.T, source, name string) (string, int) {
	t.Helper()
	header := "func " + name + "("
	start := strings.Index(source, header)
	if start == -1 {
		return "", -1
	}
	body := source[start:]
	next := strings.Index(body, "\nfunc ")
	if next == -1 {
		return body, start
	}
	return body[:next], start
}

func TestNativeCompatibilityDoesNotDuplicateLinuxFullRegression(t *testing.T) {
	workflow := withLocalActions(t, readRepositoryFile(t, "../.github/workflows/native-compatibility.yml"))

	for _, forbidden := range []string{
		"Run full regression suite",
		"go test -race -v ./...",
		"SANDMAN_RUN_SMOKE_E2E=1",
		"SANDMAN_RUN_AGENT_E2E=1",
		"SANDMAN_E2E_GATES=all",
		"TestPresetMatrixHarness_",
		"name: Install Podman",
		"podman machine",
	} {
		if strings.Contains(workflow, forbidden) {
			t.Errorf("native compatibility workflow must leave exhaustive coverage to Linux and the native boundary to Darwin; found %q", forbidden)
		}
	}
}

func TestCIWorkflowKeepsOptInSuitesDisabled(t *testing.T) {
	workflow := withLocalActions(t, readRepositoryFile(t, "../.github/workflows/go.yml"))
	for _, required := range []string{
		`SANDMAN_TEST_PROVIDERS: ""`,
		`SANDMAN_RUN_SMOKE_E2E: "0"`,
		`SANDMAN_RUN_AGENT_E2E: "0"`,
		`SANDMAN_E2E_GATES: ""`,
		"run: bash scripts/ci_report.sh race-linux make build-check test-ci",
	} {
		if !strings.Contains(workflow, required) {
			t.Errorf("regular CI workflow missing opt-in suite exclusion %q", required)
		}
	}
	if strings.Contains(workflow, "SANDMAN_FULL_REGRESSION") {
		t.Fatal("regular CI must not set SANDMAN_FULL_REGRESSION; only the full-regression workflow disables CI skips")
	}
	// The credential-free fixtures use the real container startup path.
	// Keep their selection exact; broad smoke/provider E2Es must remain disabled.
	fakePermissionsStep := `      - name: Container home isolation and build secret
        run: bash scripts/ci_report.sh container-permissions go test -tags e2e -json -count=1 -timeout=12m ./internal/cmd ./internal/batch -run '^Test(PermissionFakeAgentHomeIsolatedFromHostState|PythonBuildSecretIsTransient|ContainerReadsOwnerOnlyRunFiles)$'

`
	if strings.Count(workflow, fakePermissionsStep) != 1 {
		t.Fatal("regular Linux CI must run exactly the credential-free container home isolation, build secret and file mode fixtures")
	}
	workflow = strings.Replace(workflow, fakePermissionsStep, "", 1)
	blindReviewContainerStep := `      - name: Blind-review default container compatibility
        env:
          GH_TOKEN: ""
          GITHUB_TOKEN: ""
          OPENCODE_API_KEY: ""
        run: bash scripts/ci_report.sh blind-review-container go test -tags e2e -json -count=1 -timeout=12m ./internal/skill/sandman/blind-review -run '^TestBlindReviewDefaultContainerCompatibility$'

`
	if strings.Count(workflow, blindReviewContainerStep) != 1 {
		t.Fatal("regular Linux CI must run exactly the credential-free blind-review container compatibility fixture")
	}
	workflow = strings.Replace(workflow, blindReviewContainerStep, "", 1)
	if strings.Contains(workflow, "-tags smoke") || strings.Contains(workflow, "-tags e2e") {
		t.Fatal("regular CI must not select broader smoke/e2e suites")
	}
	for _, required := range []string{
		`export CONTAINERS_CONF="$RUNNER_TEMP/containers.conf"`,
		`echo "CONTAINERS_CONF=$CONTAINERS_CONF" >> "$GITHUB_ENV"`,
		"name: Configure Podman runtime",
		`runtime = "runc"`,
		`test "$(podman info --format '{{.Host.OCIRuntime.Name}}')" = "runc"`,
	} {
		if !strings.Contains(workflow, required) {
			t.Errorf("regular CI workflow missing Podman runtime configuration %q", required)
		}
	}
}

func TestLinuxCIGatesPortalLogContinuityOnRequiredBrowserCoverage(t *testing.T) {
	workflow := readRepositoryFile(t, "../.github/workflows/go.yml")
	browserTests := readRepositoryFile(t, "../internal/portal/portal_log_continuity_browser_test.go")
	for _, required := range []string{
		"portal-continuity-browser:\n    runs-on: ubuntu-latest",
		"uses: actions/setup-node@",
		"node-version: ",
		"uses: ./.github/actions/setup-chrome\n",
		"name: Portal continuity browser gate",
		`SANDMAN_REQUIRE_PORTAL_BROWSER: "1"`,
		"SANDMAN_PORTAL_CHROMIUM: ${{ steps.setup-chrome.outputs.chrome-path }}",
		"run: bash scripts/ci_report.sh portal-browser make test-browser",
	} {
		if !strings.Contains(workflow, required) {
			t.Errorf("CI workflow is missing required Portal browser gate contract %q", required)
		}
	}
	if !readMainRuleset(t).requires("portal-continuity-browser") {
		t.Fatal("main ruleset must require the Portal continuity browser status")
	}
	if !strings.Contains(browserTests, "func TestPortalLogContinuityBrowser_TabRoundTrips") ||
		!strings.Contains(browserTests, `for _, tab := range []string{"events", "details"}`) ||
		!strings.Contains(readRepositoryFile(t, "../internal/portal/portal_subject_switch_repro_test.go"), "func TestPortalReviewSubjectSwitch_PreservesPendingPerRunOutputAcrossRoundTrip") {
		t.Fatal("Linux CI must include actual-page tab continuity and pending per-RunID subject round-trip cases")
	}
}

func TestPodmanInstallIsBoundedAcrossLinuxWorkflows(t *testing.T) {
	for _, workflowPath := range []string{
		"../.github/workflows/go.yml",
		"../.github/workflows/release-regression-tier.yml",
	} {
		// Only the calling step can bound an action, so its limit covers the whole setup.
		workflow := withLocalActions(t, readRepositoryFile(t, workflowPath))
		for _, required := range []string{
			"        timeout-minutes: 5\n        uses: ./.github/actions/setup-podman\n",
			"if command -v podman >/dev/null 2>&1; then",
			"sudo env DEBIAN_FRONTEND=noninteractive timeout --signal=TERM --kill-after=30s 3m bash -e -c '",
			"apt-get -o Acquire::Retries=2 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 update",
			"apt-get -o Acquire::Retries=2 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 -o DPkg::Lock::Timeout=120 install -y --no-install-recommends podman",
		} {
			if !strings.Contains(workflow, required) {
				t.Errorf("%s: Podman setup must contain bounded command %q", workflowPath, required)
			}
		}
	}
}

func TestPlatformCoverageMapMatchesWorkflowsAndGoReleaser(t *testing.T) {
	ci := readRepositoryFile(t, "../.github/workflows/go.yml")
	linuxFull := readRepositoryFile(t, "../.github/workflows/full-regression-linux.yml") + readRepositoryFile(t, "../.github/workflows/release-regression-tier.yml")
	nativeCompat := readRepositoryFile(t, "../.github/workflows/native-compatibility.yml")
	goreleaser := readRepositoryFile(t, "../.goreleaser.yml")
	if strings.Contains(ci, "build-macos") || strings.Contains(ci, "runs-on: macos") ||
		readMainRuleset(t).requires("build (macos-latest)") {
		t.Fatal("macOS validation must not run or be required in ordinary CI")
	}
	if !strings.Contains(nativeCompat, "branches: [release-please--branches--main]") ||
		strings.Contains(nativeCompat, "\n  pull_request:") {
		t.Fatal("native validation must run on release branches rather than pull requests")
	}
	if !strings.Contains(extractCIJob(t, nativeCompat, "build-macos"), "bash scripts/ci_report.sh race-macos make build-check test-ci") {
		t.Fatal("release validation must retain the macOS build and race suite")
	}

	for job, runner := range map[string]string{"build-linux": "ubuntu-latest", "build-macos": "macos-latest"} {
		workflow := ci
		if job == "build-macos" {
			workflow = nativeCompat
		}
		block := extractCIJob(t, workflow, job)
		for _, required := range []string{"name: build (" + runner + ")", "runs-on: " + runner} {
			if !strings.Contains(block, required) {
				t.Errorf("%s must preserve %q", job, required)
			}
		}
	}

	nativePlatforms := strings.Join(slices.Collect(maps.Values(nativePlatformJobs(t))), "")
	for _, required := range []string{
		"runs-on: macos-15-intel",
		"runs-on: macos-15\n",
		"runs-on: ubuntu-24.04-arm",
		`test "$(go env GOOS)" = "darwin"`,
		`test "$(go env GOOS)" = "linux"`,
		`test "$(go env GOARCH)" = "amd64"`,
		`test "$(go env GOARCH)" = "arm64"`,
		`test "$(uname -m)" = "x86_64"`,
		`test "$(uname -m)" = "arm64"`,
		`test "$(uname -m)" = "aarch64"`,
		"TestPortal_E2E_TwoLiveRuns",
		"TestPortal_E2E_AbortReturns404ForUnknownRun",
	} {
		if !strings.Contains(nativePlatforms, required) {
			t.Errorf("native compatibility workflow must include %q so the four-platform coverage claim holds", required)
		}
	}

	if !strings.Contains(readRepositoryFile(t, "release_tier.sh"), "SANDMAN_RUN_AGENT_E2E=1") || !strings.Contains(linuxFull, "SANDMAN_E2E_GATES: all") {
		t.Error("Full Regression - Linux must remain the exhaustive release regression authority (real-agent + all e2e gates)")
	}

	for _, required := range []string{
		"id: linux-amd64",
		"id: linux-arm64",
		"id: darwin-amd64",
		"id: darwin-arm64",
		"goos:\n      - linux",
		"goos:\n      - darwin",
	} {
		if !strings.Contains(goreleaser, required) {
			t.Errorf(".goreleaser.yml must declare %q so all four Sandman platforms match the four OpenCode CLI platforms", required)
		}
	}
}

func TestCIWorkflowRunsOnPullRequestsToAnyBranch(t *testing.T) {
	ci := readRepositoryFile(t, "../.github/workflows/go.yml")

	pullRequestBlock := extractOnSubBlock(t, ci, "pull_request")
	for _, forbidden := range []string{
		"branches: [main]",
		"branches-ignore:",
	} {
		if strings.Contains(pullRequestBlock, forbidden) {
			t.Errorf("CI workflow pull_request trigger must not restrict by base branch; found %q in pull_request block:\n%s", forbidden, pullRequestBlock)
		}
	}

	pushBlock := extractOnSubBlock(t, ci, "push")
	if !strings.Contains(pushBlock, "branches: [main]") {
		t.Errorf("CI workflow push trigger must remain restricted to [main] so direct pushes to feature branches do not start CI independently of a PR; push block was:\n%s", pushBlock)
	}
}

func TestContributorDocumentationDescribesCIPullRequestScope(t *testing.T) {
	contributing := readRepositoryFile(t, "../CONTRIBUTING.md")

	if !strings.Contains(contributing, "CI runs on pull requests to any branch") {
		t.Error("CONTRIBUTING.md must state that CI runs on pull requests to any branch, not only on pull requests targeting main")
	}
}

func extractOnSubBlock(t *testing.T, workflow, key string) string {
	t.Helper()
	headerRe := regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(key) + `:\n`)
	match := headerRe.FindStringIndex(workflow)
	if match == nil {
		t.Fatalf("could not find %q block under on: in workflow", key)
	}
	rest := workflow[match[1]:]
	nextTopRe := regexp.MustCompile(`(?m)^[^ ]`)
	nextMatch := nextTopRe.FindStringIndex(rest)
	if nextMatch == nil {
		return rest
	}
	return rest[:nextMatch[0]]
}

func readRepositoryFile(t *testing.T, path string) string {
	t.Helper()

	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	// Keep behavior contracts independent of Dependabot's verified SHA updates.
	return regexp.MustCompile(`(?m)(uses: [\w/-]+)@[a-f0-9]{40} # (v[^\s]+|latest)`).ReplaceAllString(string(contents), "$1@$2")
}

func TestQualityGateRejectsUnsuccessfulDependencies(t *testing.T) {
	for _, event := range []string{"pull_request", "push"} {
		base := map[string]string{"OPENCODE_RESULT": "success", "SECURITY_RESULT": "success", "WORKFLOW_RESULT": "success", "STATIC_RESULT": "success", "CONTRACT_RESULT": "success", "LINUX_BUILD_RESULT": "success", "PORTAL_RESULT": "success", "PACKAGING_RESULT": "success", "TITLE_RESULT": "success"}
		if event == "push" {
			base["TITLE_RESULT"] = "skipped"
		}
		run := func(t *testing.T, values map[string]string, wantSuccess bool) {
			t.Helper()
			cmd := exec.Command("bash", "quality_gate.sh")
			// Isolate the evaluator from ambient job results and provider credentials.
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "EVENT_NAME=" + event}
			for key, value := range values {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			output, err := cmd.CombinedOutput()
			if (err == nil) != wantSuccess {
				t.Fatalf("success=%t, want %t: %v\n%s", err == nil, wantSuccess, err, output)
			}
		}
		t.Run(event+"/all-required-pass", func(t *testing.T) { run(t, base, true) })
		for key := range base {
			for _, result := range []string{"failure", "cancelled", "skipped", "", "unknown"} {
				t.Run(fmt.Sprintf("%s/%s/%s", event, key, result), func(t *testing.T) {
					values := make(map[string]string)
					for k, v := range base {
						values[k] = v
					}
					if result == "" {
						delete(values, key)
					} else {
						values[key] = result
					}
					run(t, values, event == "push" && key == "TITLE_RESULT" && result == "skipped")
				})
			}
		}
	}
}

func TestCIQualityGateWorkflowContract(t *testing.T) {
	ci := readRepositoryFile(t, "../.github/workflows/go.yml")
	for _, required := range []string{
		"types: [opened, synchronize, reopened, edited]",
		"group: ${{ github.workflow }}-${{ github.event.pull_request.number || github.run_id }}",
		"cancel-in-progress: ${{ github.event_name == 'pull_request' }}",
		"needs: [opencode-canary, security, workflow-validation, static-analysis, contracts, build-linux, portal-continuity-browser, goreleaser, semantic-pull-request]",
		"if: ${{ always() }}", "run: bash scripts/quality_gate.sh",
		"LINUX_BUILD_RESULT: ${{ needs.build-linux.result }}",
		"PORTAL_RESULT: ${{ needs.portal-continuity-browser.result }}",
		"PACKAGING_RESULT: ${{ needs.goreleaser.result }}",
		"TITLE_RESULT: ${{ needs.semantic-pull-request.result }}",
		"EVENT_NAME: ${{ github.event_name }}",
		"STATIC_RESULT: ${{ needs.static-analysis.result }}",
		"CONTRACT_RESULT: ${{ needs.contracts.result }}",
	} {
		if !strings.Contains(ci, required) {
			t.Errorf("CI missing %q", required)
		}
	}
	for job, minutes := range map[string]int{"static-analysis": 15, "contracts": 15, "build-linux": 25, "goreleaser": 20, "portal-continuity-browser": 15, "semantic-pull-request": 5, "quality-gate": 2} {
		block := extractCIJob(t, ci, job)
		if !strings.Contains(block, fmt.Sprintf("timeout-minutes: %d", minutes)) {
			t.Errorf("%s missing bounded timeout", job)
		}
		if strings.Contains(block, "continue-on-error:") {
			t.Errorf("%s must not tolerate failures", job)
		}
		if job != "semantic-pull-request" && regexp.MustCompile(`(?m)^    if:`).MatchString(block) && job != "quality-gate" {
			t.Errorf("%s must run for PRs and main pushes", job)
		}
	}
	gate := extractCIJob(t, ci, "quality-gate")
	if !strings.Contains(gate, "if: ${{ always() }}") || !strings.Contains(gate, "needs: [opencode-canary, security, workflow-validation, static-analysis, contracts, build-linux, portal-continuity-browser, goreleaser, semantic-pull-request]") {
		t.Fatal("aggregate must always evaluate all mandatory dependencies")
	}
	title := extractCIJob(t, ci, "semantic-pull-request")
	if !strings.Contains(title, "if: github.event_name == 'pull_request'") {
		t.Fatal("title check must skip only events without a PR title")
	}
	// Independent jobs avoid GitHub's partial-rerun matrix aggregation limitation.
	linux := extractCIJob(t, ci, "build-linux")
	if strings.Contains(ci, "needs.build.result") || strings.Contains(linux, "matrix:") {
		t.Fatal("aggregate must use independent platform results")
	}
	for job, category := range map[string]string{"build-linux": "race-linux"} {
		block := extractCIJob(t, ci, job)
		if !strings.Contains(block, "bash scripts/ci_report.sh "+category+" make build-check test-ci") {
			t.Errorf("%s must use shared build/race validation", job)
		}
		if strings.Contains(block, "setup-chrome") || strings.Contains(block, "make staticcheck") {
			t.Errorf("%s duplicates separately owned validation", job)
		}
	}
	packaging := extractCIJob(t, ci, "goreleaser")
	setup, release := strings.Index(packaging, "uses: actions/setup-go@"), strings.Index(packaging, "uses: goreleaser/goreleaser-action@")
	if setup < 0 || release < setup || !strings.Contains(packaging, "go-version-file: .go-version") || !strings.Contains(packaging, "version: v2.10.1") || !strings.Contains(packaging, "args: release --snapshot --clean") {
		t.Fatal("mandatory snapshot must explicitly set up Go and use the release tool version")
	}
	if !readMainRuleset(t).requires("quality-gate") {
		t.Fatal("main ruleset must require the aggregate gate")
	}
}

func extractCIJob(t *testing.T, workflow, job string) string {
	t.Helper()
	header := "\n  " + job + ":\n"
	start := strings.Index(workflow, header)
	if start < 0 {
		t.Fatalf("missing job %s", job)
	}
	rest := workflow[start+len(header):]
	next := regexp.MustCompile(`(?m)^  [a-z][a-z-]*:`).FindStringIndex(rest)
	if next != nil {
		return rest[:next[0]]
	}
	return rest
}

func TestQualityGatePartialPlatformReruns(t *testing.T) {
	for _, results := range []struct {
		name, linux, browser string
		pass                 bool
	}{
		{"both-failed", "failure", "failure", false},
		{"only-build-rerun-passed", "success", "failure", false},
		{"only-browser-rerun-passed", "failure", "success", false},
		{"both-passed", "success", "success", true},
	} {
		t.Run(results.name, func(t *testing.T) {
			cmd := exec.Command("bash", "quality_gate.sh")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "EVENT_NAME=pull_request", "LINUX_BUILD_RESULT=" + results.linux, "PORTAL_RESULT=" + results.browser, "OPENCODE_RESULT=success", "SECURITY_RESULT=success", "WORKFLOW_RESULT=success", "STATIC_RESULT=success", "CONTRACT_RESULT=success", "PACKAGING_RESULT=success", "TITLE_RESULT=success"}
			output, err := cmd.CombinedOutput()
			if (err == nil) != results.pass {
				t.Fatalf("success=%t, want %t: %v\n%s", err == nil, results.pass, err, output)
			}
		})
	}
}

func TestCIValidationOwnershipAndReports(t *testing.T) {
	ci := readRepositoryFile(t, "../.github/workflows/go.yml")
	makefile := readRepositoryFile(t, "../Makefile")
	for _, required := range []string{
		"check: fmt-check build-check vet staticcheck contracts test",
		"go test -race -covermode=atomic -coverprofile=reports/coverage.out -json -skip '$(PORTAL_BROWSER_TESTS)' -timeout=20m ./...",
		"SANDMAN_REQUIRE_PORTAL_BROWSER=1 go test -tags visual -json ./internal/portal -run '$(PORTAL_BROWSER_TESTS)' -count=1 -timeout=10m",
		"go run scripts/check_adr_index.go",
		"AgentSelection", "Ownership", "Lifecycle", "Cancellation",
		"ProductionGoDoesNotInvokeRepositoryWideWorktreePrune",
		"go test -json ./scripts ./internal/skill/...",
	} {
		if !strings.Contains(makefile, required) {
			t.Errorf("shared validation missing %q", required)
		}
	}
	for job, command := range map[string]string{"static-analysis": "make fmt-check vet staticcheck", "contracts": "make contracts", "portal-continuity-browser": "make test-browser", "build-linux": "make build-check test-ci"} {
		// TestValidationJobsPublishTheirReports covers the upload.
		block := extractCIJob(t, ci, job)
		for _, required := range []string{command, "bash scripts/ci_report.sh"} {
			if !strings.Contains(block, required) {
				t.Errorf("%s missing %q", job, required)
			}
		}
	}
	if strings.Count(ci, "uses: ./.github/actions/setup-chrome\n") != 1 {
		t.Fatal("dedicated browser job must be the only Chromium owner")
	}
	for _, job := range []string{"build-linux"} {
		if !strings.Contains(extractCIJob(t, ci, job), "uses: actions/setup-node@") {
			t.Errorf("%s must preserve Node production-module coverage", job)
		}
	}
}

// Tests that read repository history, such as the review prompt generation
// inventory, skip in a shallow checkout. The job that runs the whole suite must
// keep full history so they cannot silently stop running (#3124).
func TestLinuxTestJobChecksOutFullHistory(t *testing.T) {
	ci := readRepositoryFile(t, "../.github/workflows/go.yml")
	if block := extractCIJob(t, ci, "build-linux"); !strings.Contains(block, "fetch-depth: 0") {
		t.Fatal("build-linux must check out full history: history tests skip in a shallow checkout")
	}
}

// Every test that reaches a Chromium helper belongs to the sole browser job.
// Parse all test files, including the visual build tag, so new page assertions
// cannot silently skip after being left in a job without a browser.
func TestPortalBrowserInventoryMatchesChromiumScenarios(t *testing.T) {
	inventory := strings.Fields(readRepositoryFile(t, "portal_browser_tests.txt"))
	selected := make(map[string]bool)
	for _, name := range inventory {
		if selected[name] {
			t.Errorf("duplicate browser test %s", name)
		}
		selected[name] = true
	}
	files, err := filepath.Glob("../internal/*/*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[string]bool)
	for _, path := range files {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range file.Decls {
			fn, ok := declaration.(*ast.FuncDecl)
			if !ok || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Body == nil {
				continue
			}
			// This separately opted-in binary/restart scenario was never a default
			// PR gate; do not turn on additional tiers while classifying coverage.
			if fn.Name.Name == "TestPortalBuiltBinary_BrowserContinuityReloadsAndRecoversAfterRestart" {
				continue
			}
			browser := false
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				callee, ok := call.Fun.(*ast.Ident)
				if !ok {
					return true
				}
				switch callee.Name {
				case "runPortalChromium", "runPortalChromiumWithVirtualTimeBudget", "renderVisual", "runPortalContinuityBrowser", "runPortalWaitingDurationBrowser", "runPortalWaitingAbortBrowser":
					browser = true
				case "requirePortalContinuityTool":
					if len(call.Args) == 2 {
						if literal, ok := call.Args[1].(*ast.BasicLit); ok && literal.Value == `"chromium"` {
							browser = true
						}
					}
				}
				return true
			})
			if browser {
				found[fn.Name.Name] = true
				if !selected[fn.Name.Name] {
					t.Errorf("Chromium scenario %s missing from shared browser inventory", fn.Name.Name)
				}
			}
		}
	}
	for name := range selected {
		if !found[name] {
			t.Errorf("browser inventory contains unknown or non-browser test %s", name)
		}
	}
	makefile := readRepositoryFile(t, "../Makefile")
	if !strings.Contains(makefile, "PORTAL_BROWSER_TESTS := ^($(shell paste -sd '|' scripts/portal_browser_tests.txt))$$") {
		t.Fatal("race and browser selectors must derive from the shared browser inventory")
	}
}

// Runs the title step of CI as GitHub does: with bash -e, and the title only in
// the environment.
func TestTitleCheckAcceptsOnlyConventionalTitles(t *testing.T) {
	var ci struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepositoryFile(t, "../.github/workflows/go.yml")), &ci); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range ci.Jobs["semantic-pull-request"].Steps {
		script += step.Run
	}
	if script == "" {
		t.Fatal("semantic-pull-request has no title step")
	}
	for title, accepted := range map[string]bool{
		"feat: add a flag":                 true,
		"fix(batch-run)!: keep the row":    true,
		"perf!: read once":                 true,
		"docs: quote \"$HOME\" and `x` \\": true,
		"":                                 false,
		"-n":                               false,
		"add a flag":                       false,
		"feature: add a flag":              false,
		"fix(Batch): keep the row":         false,
		"fix:keep the row":                 false,
		" fix: keep the row":               false,
	} {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Env = append(os.Environ(), "TITLE="+title)
		if output, err := cmd.CombinedOutput(); (err == nil) != accepted {
			t.Errorf("title %q: accepted = %t, want %t\n%s", title, err == nil, accepted, output)
		}
	}
}

func TestSecurityWorkflowContract(t *testing.T) {
	version := strings.TrimSpace(readRepositoryFile(t, "../.go-version"))
	if !strings.Contains(readRepositoryFile(t, "../go.mod"), "toolchain go"+version) {
		t.Fatal("CI and local patched toolchains must match")
	}
	external := regexp.MustCompile(`uses: ([^\s]+)`)
	pinned := regexp.MustCompile(`^[\w/-]+@[a-f0-9]{40}$`)
	// Local actions sit one level below .github/actions, where contracts and Dependabot look for them.
	local := regexp.MustCompile(`^\./\.github/(?:workflows/[\w-]+\.yml|actions/[\w-]+)$`)
	for _, path := range automationFiles(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range external.FindAllStringSubmatch(string(data), -1) {
			if !local.MatchString(match[1]) && !pinned.MatchString(match[1]) {
				t.Errorf("%s: %s is neither pinned by commit SHA nor under .github/workflows or .github/actions", path, match[1])
			}
		}
		// The calling job, not an action, sets the permissions.
		if !strings.HasPrefix(path, localActionsDir) && !strings.Contains(string(data), "\npermissions:") {
			t.Errorf("%s lacks explicit permissions", path)
		}
	}
	ci := readRepositoryFile(t, "../.github/workflows/go.yml")
	for _, required := range []string{"SECURITY_RESULT: ${{ needs.security.result }}", "WORKFLOW_RESULT: ${{ needs.workflow-validation.result }}", "uses: ./.github/workflows/security-check.yml", "run: bash scripts/pinned_tools.sh install actionlint shellcheck", "make workflow-check"} {
		if !strings.Contains(ci, required) {
			t.Errorf("missing %s", required)
		}
	}
	scan := readRepositoryFile(t, "../.github/workflows/security-check.yml")
	for _, required := range []string{"fetch-depth: 0", "persist-credentials: false", "run: bash scripts/pinned_tools.sh install govulncheck gitleaks", "make security-check", "timeout-minutes: 15"} {
		if !strings.Contains(scan, required) {
			t.Errorf("missing %s", required)
		}
	}
	if scan := withLocalActions(t, scan); strings.Contains(scan, "upload-artifact") || strings.Contains(scan, "continue-on-error") {
		t.Fatal("security must fail closed without uploading secret diagnostics")
	}
}

func TestCoverageCollectionAndPolicyOwnership(t *testing.T) {
	ci := readRepositoryFile(t, "../.github/workflows/go.yml")
	native := readRepositoryFile(t, "../.github/workflows/native-compatibility.yml")
	for platform, workflow := range map[string]string{"linux": ci, "macos": native} {
		job := extractCIJob(t, workflow, "build-"+platform)
		for _, required := range []string{"fetch-depth: 0", "COVERAGE_TEST_RESULT: ${{ steps.race.outcome }}", "python3 scripts/coverage_report.py --platform " + platform, "name: coverage-" + platform, "reports/coverage.out"} {
			if !strings.Contains(job, required) {
				t.Errorf("%s coverage contract missing %q", platform, required)
			}
		}
	}
	makefile := readRepositoryFile(t, "../Makefile")
	if !strings.Contains(makefile, "-race -covermode=atomic -coverprofile=reports/coverage.out") || !strings.Contains(makefile, "python3 scripts/coverage_report_test.py") {
		t.Fatal("coverage must reuse atomic race collection and test policy in contracts")
	}
}

func TestReleaseManifestInventoriesTaggedScenarios(t *testing.T) {
	var manifest struct {
		Scenarios []struct{ Package, Test, Tier string }
	}
	if err := json.Unmarshal([]byte(readRepositoryFile(t, "release_scenarios.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	required := make(map[string]string)
	for _, scenario := range manifest.Scenarios {
		key := scenario.Tier + ":" + scenario.Package + ":" + scenario.Test
		if required[key] != "" {
			t.Errorf("duplicate manifest scenario %s", key)
		}
		required[key] = scenario.Test
	}
	const portalBinaryScenario = "unit:github.com/rafaelromao/sandman/internal/portal:TestPortalBuiltBinary_BrowserContinuityReloadsAndRecoversAfterRestart"
	if required[portalBinaryScenario] == "" {
		t.Fatal("release coverage must reject a skipped built-binary Portal continuity scenario")
	}
	err := filepath.WalkDir("../internal", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source := readRepositoryFile(t, path)
		if !strings.HasPrefix(source, "//go:build e2e") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		pkg := "github.com/rafaelromao/sandman/" + strings.TrimPrefix(filepath.ToSlash(filepath.Dir(path)), "../")
		for _, declaration := range file.Decls {
			fn, ok := declaration.(*ast.FuncDecl)
			if !ok || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			invokesScripted := false
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				name, ok := call.Fun.(*ast.Ident)
				if ok && (name.Name == "requireSandmanAgentE2E" || name.Name == "requirePresetMatrixE2E" ||
					name.Name == "requireScriptedOpenCodeE2E" || name.Name == "runE2ERun") {
					invokesScripted = true
				}
				return true
			})
			if invokesScripted && required["scripted:"+pkg+":"+fn.Name.Name] == "" &&
				required["scripted-host:"+pkg+":"+fn.Name.Name] == "" {
				t.Errorf("OpenCode scenario must belong to a scripted tier: %s:%s", pkg, fn.Name.Name)
			}
			found := false
			for _, tier := range []string{"integration", "scripted", "scripted-host", "local-live"} {
				if required[tier+":"+pkg+":"+fn.Name.Name] != "" {
					found = true
				}
			}
			if !found {
				t.Errorf("tagged release scenario missing from manifest: %s:%s", pkg, fn.Name.Name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, job := range nativePlatformJobs(t) {
		for _, required := range []string{"python3 scripts/release_report.py native", "if: ${{ always() }}", "-json -count=1", "source-sha.txt", "versions.txt"} {
			if !strings.Contains(job, required) {
				t.Errorf("%s missing %s", name, required)
			}
		}
	}
}

func TestReleaseTierJobsRemainIndependent(t *testing.T) {
	workflow := readRepositoryFile(t, "../.github/workflows/full-regression-linux.yml")
	for _, tier := range []string{"unit", "smoke", "integration", "scripted", "scripted-host"} {
		block := extractCIJob(t, workflow, tier)
		if !strings.Contains(block, "uses: ./.github/workflows/release-regression-tier.yml") || strings.Contains(block, "needs:") {
			t.Errorf("release tier %s must run independently", tier)
		}
		if strings.Contains(block, "secrets:") {
			t.Errorf("%s must receive no provider secrets", tier)
		}
		gate := extractCIJob(t, workflow, "release-gate")
		if !strings.Contains(gate, "needs."+tier+".result") {
			t.Errorf("release gate must inspect %s explicitly", tier)
		}
	}
	if strings.Contains(workflow, "matrix:") {
		t.Fatal("separate jobs must preserve per-tier outcomes on partial reruns")
	}
}

// Only the trusted release step may send the repository key to the pinned smoke.
func TestReviewSkillSmokeGatesReleaseWithScopedCredentials(t *testing.T) {
	workflow := readRepositoryFile(t, "../.github/workflows/full-regression-linux.yml")
	smoke := extractCIJob(t, workflow, "review-smoke")
	before, anonymous, found := strings.Cut(smoke, "      - name: Run anonymous reviewer and grader\n")
	if !found {
		t.Fatal("review smoke must keep a separate anonymous step for PR validation")
	}
	for _, required := range []string{
		"id: authenticated-review",
		"(github.event_name == 'push' || github.event_name == 'workflow_dispatch') &&",
		"(github.ref == 'refs/heads/main' || github.ref == 'refs/heads/release-please--branches--main')",
		"OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}",
		"--suite smoke --use-opencode-api-key",
		"uses: ./.github/actions/install-opencode\n",
	} {
		if !strings.Contains(before, required) {
			t.Errorf("authenticated review smoke missing %q", required)
		}
	}
	if !strings.Contains(anonymous, "if: steps.authenticated-review.outcome == 'skipped'") ||
		!strings.Contains(anonymous, "--suite smoke") || strings.Contains(anonymous, "OPENCODE_API_KEY") ||
		strings.Contains(anonymous, "--use-opencode-api-key") {
		t.Error("anonymous review smoke must run without the key and only when authenticated smoke was skipped")
	}
	// Without a condition of its own, the job is skipped when a tier fails, and
	// the release gate below rejects a skipped run.
	if !strings.Contains(smoke, "\n    needs: [unit, smoke, integration, scripted, scripted-host]\n") ||
		strings.Count(smoke, "needs:") != 1 || regexp.MustCompile(`(?m)^    if:`).MatchString(smoke) {
		t.Error("review smoke must start only after every tier passed")
	}
	for _, forbidden := range []string{"--model", "--import-host-credentials", "--layer", "--repeat", "continue-on-error", "|| true"} {
		if strings.Contains(smoke, forbidden) {
			t.Errorf("review smoke must keep the pinned model and fail closed: found %q", forbidden)
		}
	}
	if strings.Count(workflow, "secrets.OPENCODE_API_KEY") != 1 {
		t.Error("only the authenticated review step may receive the key")
	}
	gate := extractCIJob(t, workflow, "release-gate")
	for _, required := range []string{"REVIEW_SMOKE_RESULT: ${{ needs.review-smoke.result }}", `test "$REVIEW_SMOKE_RESULT" = success`} {
		if !strings.Contains(gate, required) {
			t.Errorf("release gate must require the review smoke to succeed: missing %q", required)
		}
	}
	validation := readRepositoryFile(t, "../.github/workflows/pr-release-validation.yml")
	if strings.Contains(validation, "review_skill_eval") || strings.Contains(validation, "secrets:") {
		t.Error("PR release validation must use the reusable workflow without forwarding provider secrets")
	}
	release := readRepositoryFile(t, "../.github/workflows/release.yml")
	if !strings.Contains(extractCIJob(t, release, "regression"), "OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}") ||
		strings.Count(release, "secrets.OPENCODE_API_KEY") != 1 {
		t.Error("publication must forward only the OpenCode secret to its regression job")
	}
}

func TestPRReleaseValidationIgnoresUnrelatedLabels(t *testing.T) {
	source := readRepositoryFile(t, "../.github/workflows/pr-release-validation.yml")
	var workflow struct {
		On map[string]struct {
			Types []string `yaml:"types"`
		} `yaml:"on"`
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress bool   `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		Jobs map[string]struct {
			If   string `yaml:"if"`
			Uses string `yaml:"uses"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(source), &workflow); err != nil {
		t.Fatal(err)
	}
	types := workflow.On["pull_request"].Types
	slices.Sort(types)
	if len(workflow.On) != 1 || !slices.Equal(types, []string{"labeled", "reopened", "synchronize"}) {
		t.Errorf("unexpected PR release validation triggers: %v", workflow.On)
	}
	job := workflow.Jobs["regression"]
	if job.Uses != "./.github/workflows/full-regression-linux.yml" {
		t.Errorf("unexpected regression workflow: %q", job.Uses)
	}
	const relevantEvent = "(github.event.action != 'labeled' || github.event.label.name == 'release-validation')"
	const condition = "github.event.pull_request.head.repo.full_name == github.repository && " +
		"contains(github.event.pull_request.labels.*.name, 'release-validation') && " + relevantEvent
	if got := strings.Join(strings.Fields(job.If), " "); got != condition {
		t.Errorf("regression condition = %q, want %q", got, condition)
	}

	// After opt-out, synchronize and reopened still cancel a stale regression.
	// Only unrelated labels must leave both running and pending work alone.
	const group = "pr-release-validation-${{ " + relevantEvent +
		" && github.event.pull_request.number || format('ignored-{0}', github.run_id) }}"
	if got := strings.Join(strings.Fields(workflow.Concurrency.Group), " "); got != group {
		t.Errorf("workflow concurrency group = %q, want %q", got, group)
	}
	if !workflow.Concurrency.CancelInProgress {
		t.Error("PR release validation must cancel superseded runs")
	}
}

func TestPublicationUsesSameRunValidatedSource(t *testing.T) {
	release := readRepositoryFile(t, "../.github/workflows/release.yml")
	for _, job := range []string{"quality", "regression", "native"} {
		block := extractCIJob(t, release, job)
		if !strings.Contains(block, "needs: candidate") || !strings.Contains(block, "uses: ./.github/workflows/") {
			t.Errorf("%s must validate the caller source through a local reusable workflow", job)
		}
	}
	// The release branch push and the post-merge publication must both run
	// the same mandatory browser scenario, not just separate green suites.
	regression := extractCIJob(t, release, "regression")
	if !strings.Contains(regression, "uses: ./.github/workflows/full-regression-linux.yml") {
		t.Fatal("publication must reuse the release-branch Linux regression workflow")
	}
	tier := readRepositoryFile(t, "../.github/workflows/release-regression-tier.yml")
	if !strings.Contains(tier, `SANDMAN_RUN_PORTAL_BINARY_E2E: "1"`) {
		t.Fatal("release regression must enable the built-binary Portal continuity test")
	}
	gate := extractCIJob(t, release, "publication-gate")
	for _, required := range []string{"always()", "needs: [candidate, quality, regression, native]", "toJSON(needs)", "python3 scripts/publication_gate.py"} {
		if !strings.Contains(gate, required) {
			t.Errorf("publication gate missing %s", required)
		}
	}
	config := readRepositoryFile(t, "../.goreleaser.yml")
	for _, required := range []string{"use_existing_draft: true", "draft: true"} {
		if !strings.Contains(config, required) {
			t.Errorf("GoReleaser must reuse and retain the prepared draft: missing %s", required)
		}
	}
	publish := extractCIJob(t, release, "publish")
	for _, required := range []string{"needs: [candidate, publication-gate]", "ref: ${{ needs.candidate.outputs.sha }}", "release --clean --draft", "python3 scripts/publication_finalize.py"} {
		if !strings.Contains(publish, required) {
			t.Errorf("publisher missing %s", required)
		}
	}
	maintenance := extractCIJob(t, release, "release-please")
	if strings.Contains(maintenance, "needs:") || !strings.Contains(maintenance, "skip-github-release: true") {
		t.Fatal("release PR maintenance must be independent and cannot publish")
	}
}

func TestHostedProviderValidationIsLocalOnly(t *testing.T) {
	for _, path := range []string{"go.yml", "full-regression-linux.yml", "release-regression-tier.yml", "release.yml", "pr-release-validation.yml"} {
		source := withLocalActions(t, readRepositoryFile(t, "../.github/workflows/"+path))
		forbiddenValues := []string{"secrets.CLAUDE_CODE_OAUTH_TOKEN", "run_claude:", "tier: local-live", "tier: live", "tier: claude"}
		if path != "full-regression-linux.yml" && path != "release.yml" {
			forbiddenValues = append(forbiddenValues, "secrets.OPENCODE_API_KEY")
		}
		for _, forbidden := range forbiddenValues {
			if strings.Contains(source, forbidden) {
				t.Errorf("%s must not select or authenticate a live provider: %s", path, forbidden)
			}
		}
	}
	var manifest struct{ Scenarios []struct{ Test, Tier string } }
	if err := json.Unmarshal([]byte(readRepositoryFile(t, "release_scenarios.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range manifest.Scenarios {
		if (scenario.Test == "TestPresetMatrixHarness_RealClaudeAgentReuseSession" ||
			scenario.Test == "TestPresetMatrixHarness_RealOpenCodeClaudeAgent") && scenario.Tier != "local-live" {
			t.Fatalf("%s provider scenario must belong only to local validation", scenario.Test)
		}
	}
}

func TestReleaseOpenCodePinsMatchCanaryAndScriptedTiers(t *testing.T) {
	var manifest struct {
		Providers map[string]struct {
			CLI   string `json:"cli"`
			Model string `json:"scripted_model"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(readRepositoryFile(t, "release_scenarios.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	pin := manifest.Providers["opencode"].CLI
	if pin != scaffold.DefaultBuiltInAgentVersion("opencode") {
		t.Fatalf("release OpenCode %q differs from scaffold fallback %q", pin, scaffold.DefaultBuiltInAgentVersion("opencode"))
	}
	tier := readRepositoryFile(t, "../.github/workflows/release-regression-tier.yml")
	for _, required := range []string{
		"id: agents\n",
		"OPENCODE_PIN: ${{ steps.agents.outputs.version }}\n",
		`test "$(opencode --version)" = "opencode v$OPENCODE_PIN"`,
	} {
		if !strings.Contains(tier, required) {
			t.Errorf("the release prerequisite check must compare the CLI with the installed pin: missing %q", required)
		}
	}
	// TestOpenCodeInstallUsesTheReleasePin covers what the action installs.
	for _, path := range []string{"go.yml", "full-regression-linux.yml", "release-regression-tier.yml"} {
		source := readRepositoryFile(t, "../.github/workflows/"+path)
		if !strings.Contains(source, "uses: ./.github/actions/install-opencode\n") || strings.Contains(source, "npm install") {
			t.Errorf("%s must install OpenCode only through the action that reads the manifest pin", path)
		}
	}
	if model := manifest.Providers["opencode"].Model; model != "fixture/scripted" {
		t.Fatalf("release OpenCode model %q must match the scripted model", model)
	}
	canary := readRepositoryFile(t, "opencode_canary.py")
	if !strings.Contains(canary, "release_scenarios.json") || !strings.Contains(canary, "MODEL_REF") ||
		strings.Contains(canary, "OPENCODE_API_KEY") {
		t.Fatal("OpenCode canary must use the pinned CLI and scripted model without credentials")
	}
}
