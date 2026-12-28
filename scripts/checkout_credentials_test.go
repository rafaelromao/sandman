package main

import (
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// credentialPersistingJobs lists the only jobs, as "<workflow file>/<job>",
// whose checkout may leave its token available to Git in later steps. Each entry
// gives the reason. A job that only reads the repository or calls the GitHub API
// does not belong here.
var credentialPersistingJobs = map[string]string{
	"claude.yml/claude": "the Claude Code action pushes from this checkout",
}

// jobsPersistingCheckoutCredentials returns the sorted names of the jobs with
// an actions/checkout step that does not set persist-credentials to an explicit
// false. The steps of a composite action count as one job named "runs".
func jobsPersistingCheckoutCredentials(automation []byte) ([]string, error) {
	type stepList struct {
		Steps []struct {
			Uses string            `yaml:"uses"`
			With map[string]string `yaml:"with"`
		} `yaml:"steps"`
	}
	var parsed struct {
		Jobs map[string]stepList `yaml:"jobs"`
		Runs *stepList           `yaml:"runs"`
	}
	if err := yaml.Unmarshal(automation, &parsed); err != nil {
		return nil, err
	}
	if parsed.Runs != nil {
		parsed.Jobs = map[string]stepList{"runs": *parsed.Runs}
	}
	var jobs []string
	for name, job := range parsed.Jobs {
		for _, step := range job.Steps {
			// GitHub ignores letter case and extra slashes in action names.
			action, _, _ := strings.Cut(step.Uses, "@")
			checkout := path.Clean(strings.ToLower(action)) == "actions/checkout"
			if checkout && step.With["persist-credentials"] != "false" {
				jobs = append(jobs, name)
				break
			}
		}
	}
	slices.Sort(jobs)
	return jobs, nil
}

// checkoutCredentialFindings compares the jobs whose checkout keeps credentials
// with the allowlist and returns what to fix, one message per job.
func checkoutCredentialFindings(persisting []string, allowed map[string]string) []string {
	var findings []string
	for _, job := range persisting {
		if allowed[job] == "" {
			findings = append(findings, job+": set persist-credentials: false on actions/checkout, or give the reason the job needs the token in credentialPersistingJobs")
		}
	}
	for _, job := range slices.Sorted(maps.Keys(allowed)) {
		if !slices.Contains(persisting, job) {
			findings = append(findings, job+": remove the job from credentialPersistingJobs, because it has no checkout that keeps credentials")
		}
	}
	return findings
}

func TestCheckoutsDoNotPersistCredentials(t *testing.T) {
	var persisting []string
	for _, file := range automationFiles(t) {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := jobsPersistingCheckoutCredentials(data)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, job := range jobs {
			persisting = append(persisting, automationName(file)+"/"+job)
		}
	}
	for _, finding := range checkoutCredentialFindings(persisting, credentialPersistingJobs) {
		t.Error(finding)
	}
}

func TestCheckoutCredentialFindings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		persisting []string
		allowed    map[string]string
		want       []string
	}{
		{"explained job", []string{"a.yml/push"}, map[string]string{"a.yml/push": "pushes a tag"}, nil},
		{"unlisted job", []string{"a.yml/build"}, nil, []string{"a.yml/build: set persist-credentials: false"}},
		{"job without a reason", []string{"a.yml/push"}, map[string]string{"a.yml/push": ""}, []string{"a.yml/push: set persist-credentials: false"}},
		{"entries that outlived their reason", nil, map[string]string{"b.yml/push": "pushes", "a.yml/push": "pushes"}, []string{"a.yml/push: remove", "b.yml/push: remove"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := checkoutCredentialFindings(tc.persisting, tc.allowed)
			if !slices.EqualFunc(got, tc.want, strings.HasPrefix) {
				t.Errorf("findings = %q, want prefixes %q", got, tc.want)
			}
		})
	}
}

func TestJobsPersistingCheckoutCredentials(t *testing.T) {
	const safe = "{uses: actions/checkout@v7, with: {persist-credentials: false}}"
	for _, tc := range []struct {
		name     string
		steps    string
		persists bool
	}{
		{"no inputs", "[{uses: actions/checkout@v7}]", true},
		{"other inputs only", "[{uses: actions/checkout@v7, with: {fetch-depth: 0}}]", true},
		{"enabled", "[{uses: actions/checkout@v7, with: {persist-credentials: true}}]", true},
		{"expression", "[{uses: actions/checkout@v7, with: {persist-credentials: '${{ inputs.push }}'}}]", true},
		// An empty input turns persistence off, but the contract accepts only
		// an explicit, lowercase false.
		{"empty value", "[{uses: actions/checkout@v7, with: {persist-credentials: }}]", true},
		{"commented-out option", "\n      - uses: actions/checkout@v7\n        with:\n          fetch-depth: 0\n          # persist-credentials: false\n", true},
		{"action name in another letter case", "[{uses: Actions/Checkout@v7}]", true},
		{"action name with a trailing slash", "[{uses: actions/checkout/@v7}]", true},
		{"second checkout", "[" + safe + ", {uses: actions/checkout@v7}]", true},
		{"disabled", "[" + safe + "]", false},
		{"disabled with a quoted value", "[{uses: actions/checkout@v7, with: {persist-credentials: 'false'}}]", false},
		{"other steps", "[{uses: actions/setup-go@v7}, {run: make}]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflow := "jobs:\n  called:\n    uses: ./.github/workflows/other.yml\n  job:\n    steps: " + tc.steps + "\n"
			got, err := jobsPersistingCheckoutCredentials([]byte(workflow))
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			if tc.persists {
				want = []string{"job"}
			}
			if !slices.Equal(got, want) {
				t.Errorf("jobs = %q, want %q for\n%s", got, want, workflow)
			}

			action := "runs:\n  using: composite\n  steps: " + tc.steps + "\n"
			got, err = jobsPersistingCheckoutCredentials([]byte(action))
			if err != nil {
				t.Fatal(err)
			}
			if tc.persists {
				want = []string{"runs"}
			}
			if !slices.Equal(got, want) {
				t.Errorf("jobs = %q, want %q for\n%s", got, want, action)
			}
		})
	}
}
