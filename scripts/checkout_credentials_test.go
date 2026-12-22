package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// credentialPersistingJobs lists the only jobs, as "<workflow file>/<job>",
// whose checkout may leave its token in the Git configuration for later steps.
// Each entry gives the reason. A job that only reads the repository or calls
// the GitHub API does not belong here.
var credentialPersistingJobs = map[string]string{
	"claude.yml/claude": "the Claude Code action pushes from this checkout",
}

// jobsPersistingCheckoutCredentials returns the sorted names of the jobs with
// an actions/checkout step that does not set persist-credentials to false.
func jobsPersistingCheckoutCredentials(workflow []byte) ([]string, error) {
	var parsed struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses string            `yaml:"uses"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(workflow, &parsed); err != nil {
		return nil, err
	}
	var jobs []string
	for name, job := range parsed.Jobs {
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["persist-credentials"] != "false" {
				jobs = append(jobs, name)
				break
			}
		}
	}
	slices.Sort(jobs)
	return jobs, nil
}

func TestCheckoutsDoNotPersistCredentials(t *testing.T) {
	paths, err := filepath.Glob("../.github/workflows/*.y*ml")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := jobsPersistingCheckoutCredentials(data)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, job := range jobs {
			key := filepath.Base(path) + "/" + job
			if credentialPersistingJobs[key] == "" {
				t.Errorf("%s: set persist-credentials: false on actions/checkout, or add the job to credentialPersistingJobs with the reason it needs the token", key)
			}
		}
	}
}
