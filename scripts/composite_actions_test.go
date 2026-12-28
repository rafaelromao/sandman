package main

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const localActionsDir = "../.github/actions"

var (
	localActionCall = regexp.MustCompile(`uses: \./(\.github/actions/[\w-]+)`)
	scriptCall      = regexp.MustCompile(`^bash (scripts/[\w-]+\.sh)(?: (?:[a-z-]+|"\$[A-Z_]+"))*$`)
	inputReference  = regexp.MustCompile(`\binputs\.([\w-]+)`)
)

// automationFiles lists every workflow and every composite action definition,
// for the contracts that no step may escape by moving into an action.
func automationFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("../.github/workflows/*.y*ml")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("found no workflow files")
	}
	return append(files, actionFiles(t)...)
}

func actionFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(localActionsDir + "/*/action.y*ml")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("found no composite actions")
	}
	return files
}

// automationName is the short name of a workflow or action file in findings,
// for example go.yml or actions/publish-reports/action.yml.
func automationName(file string) string {
	return strings.TrimPrefix(strings.TrimPrefix(file, "../.github/"), "workflows/")
}

type compositeAction struct {
	Inputs map[string]any `yaml:"inputs"`
	Runs   struct {
		Using string `yaml:"using"`
		Steps []struct {
			Uses            string `yaml:"uses"`
			Run             string `yaml:"run"`
			Shell           string `yaml:"shell"`
			ContinueOnError any    `yaml:"continue-on-error"`
		} `yaml:"steps"`
	} `yaml:"runs"`
}

func parseCompositeAction(t *testing.T, source string) compositeAction {
	t.Helper()
	var action compositeAction
	if err := yaml.Unmarshal([]byte(source), &action); err != nil {
		t.Fatal(err)
	}
	return action
}

// withLocalActions returns workflow text followed by the local actions it calls
// and the scripts that those run, for contracts on what a workflow does.
func withLocalActions(t *testing.T, workflow string) string {
	t.Helper()
	text := workflow
	for _, call := range localActionCall.FindAllStringSubmatch(workflow, -1) {
		source := readRepositoryFile(t, "../"+call[1]+"/action.yml")
		text += source
		for _, step := range parseCompositeAction(t, source).Runs.Steps {
			if script := scriptCall.FindStringSubmatch(strings.TrimSpace(step.Run)); script != nil {
				text += readRepositoryFile(t, "../"+script[1])
			}
		}
	}
	return text
}

// compositeActionFindings returns what would hide a step of an action from the
// checks that cover workflows. Actionlint checks how a workflow calls a local
// action, but none of the steps inside it.
func compositeActionFindings(t *testing.T, source string) []string {
	t.Helper()
	action := parseCompositeAction(t, source)
	var findings []string
	if action.Runs.Using != "composite" {
		findings = append(findings, "use a composite action, not "+action.Runs.Using)
	}
	for i, step := range action.Runs.Steps {
		if step.Run != "" && (step.Shell != "bash" || !scriptCall.MatchString(strings.TrimSpace(step.Run))) {
			findings = append(findings, fmt.Sprintf("step %d: run one scripts/*.sh file with shell: bash, so that ShellCheck sees the commands", i+1))
		}
		if strings.HasPrefix(step.Uses, "./") {
			findings = append(findings, fmt.Sprintf("step %d: call %s from the workflow, because contracts follow only one level of local actions", i+1, step.Uses))
		}
		if step.ContinueOnError != nil {
			findings = append(findings, fmt.Sprintf("step %d: do not use continue-on-error, because the workflow does not show it", i+1))
		}
	}
	if strings.Contains(source, "secrets.") {
		findings = append(findings, "take credentials as inputs, because an action cannot read secrets")
	}
	for _, reference := range inputReference.FindAllStringSubmatch(source, -1) {
		if _, declared := action.Inputs[reference[1]]; !declared {
			findings = append(findings, "declare the input "+reference[1])
		}
	}
	return findings
}

func TestCompositeActionsStayWithinReachOfTheChecks(t *testing.T) {
	for _, file := range actionFiles(t) {
		source := readRepositoryFile(t, file)
		for _, finding := range compositeActionFindings(t, source) {
			t.Errorf("%s: %s", automationName(file), finding)
		}
		// Reading every script that the action runs also shows that they exist.
		dir := strings.TrimPrefix(filepath.ToSlash(filepath.Dir(file)), "../")
		withLocalActions(t, "uses: ./"+dir+"\n")
	}
}

func TestCompositeActionFindings(t *testing.T) {
	const checkInput = "inputs: {check: {required: true}}\n"
	for _, tc := range []struct {
		name, steps string
		want        []string
	}{
		{"script", `[{run: bash scripts/a.sh, shell: bash}]`, nil},
		{"script with arguments", `[{run: 'bash scripts/a.sh install "$CHECK"', shell: bash, env: {CHECK: '${{ inputs.check }}'}}]`, nil},
		{"external action", `[{uses: actions/upload-artifact@v7}]`, nil},
		{"inline shell", `[{run: echo $CHECK, shell: bash}]`, []string{"step 1: run one"}},
		{"inline shell after a script", `[{run: bash scripts/a.sh && echo $CHECK, shell: bash}]`, []string{"step 1: run one"}},
		{"second command line", `[{run: "bash scripts/a.sh\necho $CHECK", shell: bash}]`, []string{"step 1: run one"}},
		{"expression in the command", `[{run: 'bash scripts/a.sh ${{ inputs.check }}', shell: bash}]`, []string{"step 1: run one"}},
		{"missing shell", `[{run: bash scripts/a.sh}]`, []string{"step 1: run one"}},
		{"nested local action", `[{uses: actions/cache@v5}, {uses: ./.github/actions/b}]`, []string{"step 2: call ./.github/actions/b"}},
		{"tolerated failure", `[{run: bash scripts/a.sh, shell: bash, continue-on-error: true}]`, []string{"step 1: do not use continue-on-error"}},
		{"secret", `[{run: bash scripts/a.sh, shell: bash, env: {KEY: '${{ secrets.KEY }}'}}]`, []string{"take credentials"}},
		{"undeclared input", `[{uses: actions/upload-artifact@v7, with: {name: '${{ inputs.chek }}'}}]`, []string{"declare the input chek"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := checkInput + "runs:\n  using: composite\n  steps: " + tc.steps + "\n"
			if got := compositeActionFindings(t, source); !slices.EqualFunc(got, tc.want, strings.HasPrefix) {
				t.Errorf("findings = %q, want prefixes %q for\n%s", got, tc.want, source)
			}
		})
	}
	if got := compositeActionFindings(t, "runs: {using: node24, main: index.js}\n"); len(got) != 1 {
		t.Errorf("findings for a JavaScript action = %q, want one", got)
	}
}

// Dependabot reads .github/workflows for the directory "/", but an action
// directory only when the configuration names it.
func TestDependabotUpdatesEveryPinnedAction(t *testing.T) {
	var config struct {
		Updates []struct {
			Ecosystem   string   `yaml:"package-ecosystem"`
			Directory   string   `yaml:"directory"`
			Directories []string `yaml:"directories"`
		} `yaml:"updates"`
	}
	if err := yaml.Unmarshal([]byte(readRepositoryFile(t, "../.github/dependabot.yml")), &config); err != nil {
		t.Fatal(err)
	}
	var patterns []string
	for _, update := range config.Updates {
		if update.Ecosystem != "github-actions" {
			continue
		}
		patterns = append(patterns, update.Directories...)
		if update.Directory != "" {
			patterns = append(patterns, update.Directory)
		}
	}
	pinned := regexp.MustCompile(`uses: [\w-]+/`)
	for _, file := range automationFiles(t) {
		if !pinned.MatchString(readRepositoryFile(t, file)) {
			continue
		}
		dir := strings.TrimPrefix(filepath.ToSlash(filepath.Dir(file)), "..")
		if dir == "/.github/workflows" {
			dir = "/"
		}
		covered := slices.ContainsFunc(patterns, func(pattern string) bool {
			matched, err := path.Match(pattern, dir)
			return err == nil && matched
		})
		if !covered {
			t.Errorf("%s pins actions, but the github-actions entry in dependabot.yml covers %q", automationName(file), patterns)
		}
	}
}

// runCIScript runs a script of this directory with bash, as an action does, in
// the working directory dir and with env added to the environment.
func runCIScript(t *testing.T, dir string, env []string, script string, args ...string) (string, error) {
	t.Helper()
	path, err := filepath.Abs(script)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{path}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestInterruptedValidationLeavesASetupNote(t *testing.T) {
	const note = "## race-linux: cancelled; validation did not complete\n" +
		"See setup/validation step logs; artifact: race-linux-Linux.\n"
	for _, tc := range []struct {
		name     string
		reported bool
		want     string
	}{
		{"before the report", false, note},
		{"after the report", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.reported {
				if err := os.Mkdir(filepath.Join(dir, "reports"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "reports/race-linux.json"), []byte("{}"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			summary := filepath.Join(dir, "summary.md")
			if err := os.WriteFile(summary, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			env := []string{"RUNNER_OS=Linux", "GITHUB_STEP_SUMMARY=" + summary}
			if output, err := runCIScript(t, dir, env, "interrupted_report.sh", "race-linux", "cancelled"); err != nil {
				t.Fatalf("%v\n%s", err, output)
			}
			if got := readFileText(t, summary); got != tc.want {
				t.Errorf("step summary = %q, want %q", got, tc.want)
			}
			uploaded, err := os.ReadFile(filepath.Join(dir, "reports/race-linux-setup.md"))
			if tc.want == "" && !os.IsNotExist(err) {
				t.Errorf("a finished validation must not get a setup note: %q, %v", uploaded, err)
			}
			if string(uploaded) != tc.want {
				t.Errorf("setup note = %q, want %q", uploaded, tc.want)
			}
		})
	}
}

func TestValidationJobsPublishTheirReports(t *testing.T) {
	action := readRepositoryFile(t, localActionsDir+"/publish-reports/action.yml")
	for _, part := range []string{`
      if: ${{ always() }}
      shell: bash
      env:
        CHECK: ${{ inputs.check }}
        RESULT: ${{ inputs.result }}
      run: bash scripts/interrupted_report.sh "$CHECK" "$RESULT"
`, `
      if: ${{ always() }}
      uses: actions/upload-artifact@`, `
      with:
        name: ${{ inputs.check }}-${{ runner.os }}
        path: reports/
        if-no-files-found: warn
`} {
		if !strings.Contains(action, part) {
			t.Errorf("publish-reports missing\n%s", part)
		}
	}

	workflows := map[string]string{"build-macos": nativeWorkflowPath}
	for job, check := range map[string]string{
		"build-linux":               "race-linux",
		"build-macos":               "race-macos",
		"contracts":                 "contracts",
		"portal-continuity-browser": "portal-browser",
		"static-analysis":           "static-analysis",
	} {
		path := workflows[job]
		if path == "" {
			path = "../.github/workflows/go.yml"
		}
		block := extractCIJob(t, readRepositoryFile(t, path), job)
		publish := "        if: ${{ always() }}\n" +
			"        uses: ./.github/actions/publish-reports\n" +
			"        with:\n" +
			"          check: " + check + "\n" +
			"          result: ${{ job.status }}\n"
		if !strings.Contains(block, publish) {
			t.Errorf("%s must publish its %s reports whatever its result", job, check)
		}
		if !strings.Contains(block, "bash scripts/ci_report.sh "+check+" ") {
			t.Errorf("%s must report under the name it publishes, %s", job, check)
		}
	}
}

func TestOpenCodeInstallUsesTheReleasePin(t *testing.T) {
	const manifest = `{"providers": {"claude": {"cli": "9.9.9"}, "opencode": {"cli": "1.2.3"}}}`
	for _, tc := range []struct{ name, manifest, installed, output string }{
		{"pinned", manifest, "install -g @opencode/cli@1.2.3\n", "version=1.2.3\n"},
		// Without a version, npm would install the latest one.
		{"no pin", `{"providers": {"opencode": {}}}`, "", ""},
		{"empty pin", `{"providers": {"opencode": {"cli": ""}}}`, "", ""},
		{"no manifest", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for path, content := range map[string]string{
				"bin/npm":                        "#!/bin/sh\necho \"$@\" >> npm.log\n",
				"scripts/release_scenarios.json": tc.manifest,
				"npm.log":                        "",
				"output":                         "",
			} {
				if path == "scripts/release_scenarios.json" && content == "" {
					continue
				}
				if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(path)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{
				"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
				"GITHUB_OUTPUT=" + filepath.Join(dir, "output"),
			}
			output, err := runCIScript(t, dir, env, "install_opencode.sh")
			if (err == nil) != (tc.installed != "") {
				t.Errorf("exit = %v\n%s", err, output)
			}
			if got := readFileText(t, filepath.Join(dir, "npm.log")); got != tc.installed {
				t.Errorf("npm ran %q, want %q", got, tc.installed)
			}
			if got := readFileText(t, filepath.Join(dir, "output")); got != tc.output {
				t.Errorf("step output = %q, want %q", got, tc.output)
			}
		})
	}
}

// pinnedChromeFindings returns what would let a new Chrome release reach the
// browser tests without a change in this repository.
func pinnedChromeFindings(name, source string) []string {
	if name != "actions/setup-chrome/action.yml" {
		if strings.Contains(source, "uses: browser-actions/setup-chrome@") {
			return []string{"install Chrome with ./.github/actions/setup-chrome, which holds the only Chrome version"}
		}
		return nil
	}
	pins := regexp.MustCompile(`(?m)^ +chrome-version: \d+(\.\d+){3}$`).FindAllString(source, -1)
	if len(pins) == 0 || len(pins) != strings.Count(source, "uses: browser-actions/setup-chrome@") {
		return []string{"pin all four parts of chrome-version in every step"}
	}
	return nil
}

func TestBrowserJobsUseOnePinnedChrome(t *testing.T) {
	callers := make(map[string]int)
	for _, file := range automationFiles(t) {
		name, source := automationName(file), readRepositoryFile(t, file)
		for _, finding := range pinnedChromeFindings(name, source) {
			t.Errorf("%s: %s", name, finding)
		}
		if calls := strings.Count(source, "uses: ./.github/actions/setup-chrome\n"); calls > 0 {
			callers[name] = calls
		}
	}
	if want := map[string]int{"go.yml": 1, "release-regression-tier.yml": 1}; !maps.Equal(callers, want) {
		t.Errorf("setup-chrome calls = %v, want %v", callers, want)
	}
}

func TestPinnedChromeFindings(t *testing.T) {
	const action, step = "actions/setup-chrome/action.yml", "      uses: browser-actions/setup-chrome@v2\n"
	version := func(value string) string { return step + "      with:\n        chrome-version: " + value + "\n" }
	for _, tc := range []struct{ name, file, source, want string }{
		{"exact version", action, version("120.0.6099.109"), ""},
		{"channel", action, version("stable"), "pin all four parts"},
		{"major version", action, version("120"), "pin all four parts"},
		{"build without its patch", action, version("120.0.6099"), "pin all four parts"},
		{"default channel", action, step, "pin all four parts"},
		{"second step without a version", action, version("120.0.6099.109") + step, "pin all four parts"},
		{"shared action", "go.yml", "        uses: ./.github/actions/setup-chrome\n", ""},
		{"direct call", "go.yml", "        uses: browser-actions/setup-chrome@v2\n", "install Chrome with"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(pinnedChromeFindings(tc.file, tc.source), "\n")
			if (got == "") != (tc.want == "") || !strings.HasPrefix(got, tc.want) {
				t.Errorf("findings = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSetupChromePassesOnTheInstalledBrowser(t *testing.T) {
	// readRepositoryFile would hide the commit of the pinned action.
	action := readFileText(t, localActionsDir+"/setup-chrome/action.yml")
	for _, required := range []string{
		`(?m)^      id: install\n      uses: browser-actions/setup-chrome@[a-f0-9]{40} # v\d+\.\d+\.\d+$`,
		`(?m)^        install-dependencies: true$`,
		`(?m)^  chrome-path:\n.*\n    value: \$\{\{ steps\.install\.outputs\.chrome-path \}\}$`,
	} {
		if !regexp.MustCompile(required).MatchString(action) {
			t.Errorf("setup-chrome does not match %s", required)
		}
	}
}

// nodeVersionFindings returns what would let a Node-run test pass in one job and
// fail in another. It takes the text of all workflows and actions.
func nodeVersionFindings(source string) []string {
	var findings []string
	versions := make(map[string]bool)
	matches := regexp.MustCompile(`(?m)^ +node-version: (\d+(?:\.\d+\.\d+)?)$`).FindAllStringSubmatch(source, -1)
	for _, match := range matches {
		versions[match[1]] = true
	}
	if steps := strings.Count(source, "uses: actions/setup-node@"); len(matches) != steps {
		findings = append(findings, fmt.Sprintf("%d setup-node steps, but %d name a version", steps, len(matches)))
	}
	if len(versions) > 1 {
		findings = append(findings, fmt.Sprintf("several Node versions: %q", slices.Sorted(maps.Keys(versions))))
	}
	return findings
}

func TestNodeJobsUseOneVersion(t *testing.T) {
	var source string
	for _, file := range automationFiles(t) {
		source += readRepositoryFile(t, file)
	}
	for _, finding := range nodeVersionFindings(source) {
		t.Error(finding)
	}
}

func TestNodeVersionFindings(t *testing.T) {
	const step = "        uses: actions/setup-node@v7\n"
	version := func(value string) string { return step + "        with:\n          node-version: " + value + "\n" }
	for _, tc := range []struct {
		name, source string
		want         []string
	}{
		{"one major version", version("20") + version("20"), nil},
		{"one exact version", version("20.1.0") + version("20.1.0"), nil},
		{"two versions", version("20") + version("18"), []string{"several Node versions"}},
		{"major and exact version", version("20") + version("20.1.0"), []string{"several Node versions"}},
		{"no version", version("20") + step, []string{"2 setup-node steps, but 1 name"}},
		{"alias", version("lts/*"), []string{"1 setup-node steps, but 0 name"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nodeVersionFindings(tc.source); !slices.EqualFunc(got, tc.want, strings.HasPrefix) {
				t.Errorf("findings = %q, want prefixes %q", got, tc.want)
			}
		})
	}
}

// podmanSetup runs one phase of the Podman setup with stubs for the host tools
// and returns the commands they received.
func podmanSetup(t *testing.T, dir, phase, runtime string) (string, error) {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stubs := map[string]string{"sudo": "#!/bin/sh\necho \"sudo $*\" >> \"$TOOL_LOG\"\nif [ \"$1\" = tee ]; then /bin/cat >> \"$TOOL_LOG\"; fi\n"}
	if runtime != "" {
		stubs["podman"] = "#!/bin/sh\necho \"podman $*\" >> \"$TOOL_LOG\"\nif [ \"$1\" = info ]; then echo " + runtime + "; fi\n"
	}
	for name, stub := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(dir, "tools.log")
	if err := os.WriteFile(log, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Only the stubs: a Podman of the host must not answer.
	output, err := runCIScript(t, dir, []string{
		"PATH=" + bin,
		"TOOL_LOG=" + log,
		"RUNNER_TEMP=" + dir,
		"GITHUB_ENV=" + filepath.Join(dir, "env"),
	}, "setup_podman.sh", phase)
	if err != nil {
		t.Logf("%s: %v\n%s", phase, err, output)
	}
	return readFileText(t, log), err
}

func TestPodmanSetupSelectsRuncAndProvesAContainer(t *testing.T) {
	dir := t.TempDir()
	if _, err := podmanSetup(t, dir, "configure", ""); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "containers.conf")
	if got, want := readFileText(t, filepath.Join(dir, "env")), "CONTAINERS_CONF="+config+"\n"; got != want {
		t.Errorf("job environment = %q, want %q", got, want)
	}
	if got, want := readFileText(t, config), "[engine]\nruntime = \"runc\"\n"; got != want {
		t.Errorf("containers.conf = %q, want %q", got, want)
	}

	commands, err := podmanSetup(t, t.TempDir(), "validate", "runc")
	if err != nil || !strings.HasSuffix(commands, "podman run --rm alpine true\n") {
		t.Errorf("validation must start a container: %v\n%s", err, commands)
	}
	commands, err = podmanSetup(t, t.TempDir(), "validate", "crun")
	if err == nil || strings.Contains(commands, "podman run") {
		t.Errorf("validation must reject another runtime before it starts a container: %v\n%s", err, commands)
	}
}

func TestPodmanSetupInstallsOnlyWhatTheRunnerLacks(t *testing.T) {
	commands, err := podmanSetup(t, t.TempDir(), "install", "runc")
	if err != nil || commands != "podman --version\n" {
		t.Errorf("an installed Podman must be kept: %v\n%s", err, commands)
	}
	commands, err = podmanSetup(t, t.TempDir(), "install", "")
	if err != nil || !strings.HasPrefix(commands, "sudo env DEBIAN_FRONTEND=noninteractive timeout --signal=TERM --kill-after=30s 3m bash -e -c") ||
		!strings.Contains(commands, "install -y --no-install-recommends podman") {
		t.Errorf("a missing Podman must be installed within the time limit: %v\n%s", err, commands)
	}
}

func TestPodmanSetupMirrorsOnlyLibraryImages(t *testing.T) {
	commands, err := podmanSetup(t, t.TempDir(), "mirror", "")
	const want = "sudo mkdir -p /etc/containers/registries.conf.d\n" +
		"sudo tee /etc/containers/registries.conf.d/90-library-mirror.conf\n" +
		"[[registry]]\nlocation = \"docker.io/library\"\n" +
		"[[registry.mirror]]\nlocation = \"mirror.gcr.io/library\"\n"
	if err != nil || commands != want {
		t.Errorf("mirror commands = %v\n%s\nwant\n%s", err, commands, want)
	}
}

func TestOnlyRegularCIUsesTheLibraryMirror(t *testing.T) {
	const step = `
      if: ${{ inputs.library-mirror == 'true' }}
      shell: bash
      run: bash scripts/setup_podman.sh mirror
`
	if action := readRepositoryFile(t, localActionsDir+"/setup-podman/action.yml"); strings.Count(action, "setup_podman.sh mirror") != 1 || !strings.Contains(action, step) {
		t.Errorf("setup-podman must configure the mirror only on request:\n%s", step)
	}
	for path, input := range map[string]string{"go.yml": `library-mirror: "true"` + "\n", "release-regression-tier.yml": ""} {
		source := readRepositoryFile(t, "../.github/workflows/"+path)
		if strings.Count(source, "library-mirror:") != strings.Count(input, "library-mirror:") || !strings.Contains(source, input) {
			t.Errorf("%s must pass %q to setup-podman", path, input)
		}
	}
}

// The release report keeps the outcome of each phase. When the action did not
// run, it has no outputs, and its own outcome (skipped) stands for all phases.
func TestReleaseEvidenceRecordsEachPodmanPhase(t *testing.T) {
	action := readRepositoryFile(t, localActionsDir+"/setup-podman/action.yml")
	tier := readRepositoryFile(t, "../.github/workflows/release-regression-tier.yml")
	for phase, evidence := range map[string]struct{ output, command string }{
		"podman":    {"install", "install"},
		"runtime":   {"runtime", "configure"},
		"container": {"container", "validate"},
	} {
		if required := `"` + phase + `":"${{ steps.podman.outputs.` + evidence.output + ` || steps.podman.outcome }}"`; !strings.Contains(tier, required) {
			t.Errorf("release evidence missing %s", required)
		}
		if required := "value: ${{ steps." + evidence.output + ".outcome }}\n"; !strings.Contains(action, required) {
			t.Errorf("setup-podman missing %q", required)
		}
		if required := "id: " + evidence.output + "\n      shell: bash\n      run: bash scripts/setup_podman.sh " + evidence.command + "\n"; !strings.Contains(action, required) {
			t.Errorf("setup-podman missing %q", required)
		}
	}
}
