package main

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const nativeWorkflowPath = "../.github/workflows/native-compatibility.yml"

// nativePlatformJobs returns the text of the job that each matrix entry of the
// native workflow starts, with the matrix values filled in, keyed by job name.
func nativePlatformJobs(t *testing.T) map[string]string {
	t.Helper()
	source := readRepositoryFile(t, nativeWorkflowPath)
	var workflow struct {
		Jobs map[string]struct {
			Name     string `yaml:"name"`
			Strategy struct {
				Matrix struct {
					Include []map[string]string `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(source), &workflow); err != nil {
		t.Fatal(err)
	}
	jobs := make(map[string]string)
	for id, job := range workflow.Jobs {
		for _, entry := range job.Strategy.Matrix.Include {
			var values []string
			for key, value := range entry {
				values = append(values, "${{ matrix."+key+" }}", value)
			}
			fill := strings.NewReplacer(values...)
			name := fill.Replace(job.Name)
			if jobs[name] != "" {
				t.Fatalf("two matrix entries report as %q", name)
			}
			jobs[name] = fill.Replace(extractCIJob(t, source, id))
			if strings.Contains(jobs[name], "matrix.") {
				t.Errorf("%s uses a value that its matrix entry does not set", name)
			}
		}
	}
	return jobs
}

func TestNativePlatformsRunIndependently(t *testing.T) {
	want := []string{
		"Native Compatibility (darwin/amd64)",
		"Native Compatibility (darwin/arm64)",
		"Native Compatibility (linux/amd64)",
		"Native Compatibility (linux/arm64)",
	}
	if got := slices.Sorted(maps.Keys(nativePlatformJobs(t))); !slices.Equal(got, want) {
		t.Errorf("native platform jobs = %q, want %q", got, want)
	}

	var workflow struct {
		Jobs map[string]struct {
			Needs    any            `yaml:"needs"`
			Strategy map[string]any `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepositoryFile(t, nativeWorkflowPath)), &workflow); err != nil {
		t.Fatal(err)
	}
	for id, job := range workflow.Jobs {
		if job.Strategy == nil {
			continue
		}
		if job.Needs != nil {
			t.Errorf("%s must not wait for another job: needs = %v", id, job.Needs)
		}
		// By default, the first failed platform cancels the others.
		if job.Strategy["fail-fast"] != false {
			t.Errorf("%s must keep the other platforms running when one fails", id)
		}
		// Another axis would multiply the platforms by something this suite leaves to Linux.
		if matrix, _ := job.Strategy["matrix"].(map[string]any); len(matrix) != 1 || matrix["include"] == nil {
			t.Errorf("%s may list only platforms in its matrix: %v", id, job.Strategy["matrix"])
		}
	}
}
