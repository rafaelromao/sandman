package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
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

// nativePlatform returns the platform in the name of a native job, for example
// linux/amd64.
func nativePlatform(job string) string {
	return strings.TrimSuffix(strings.TrimPrefix(job, "Native Compatibility ("), ")")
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
		// Another axis, such as the agent presets, belongs to Full Regression - Linux.
		if matrix, _ := job.Strategy["matrix"].(map[string]any); len(matrix) != 1 || matrix["include"] == nil {
			t.Errorf("%s may list only platforms in its matrix: %v", id, job.Strategy["matrix"])
		}
	}
}

const nativeTestSHA = "0123456789abcdef0123456789abcdef01234567"

// passingNativeReports returns the report that release_report.py writes for each
// platform of the matrix when all its scenarios pass, keyed by platform.
func passingNativeReports(t *testing.T) map[string]map[string]any {
	t.Helper()
	var manifest struct {
		Scenarios []struct{ Tier, Package, Test string }
	}
	if err := json.Unmarshal([]byte(readRepositoryFile(t, "release_scenarios.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	var events strings.Builder
	for _, scenario := range manifest.Scenarios {
		if scenario.Tier != "native" {
			continue
		}
		for _, action := range []string{"run", "pass"} {
			fmt.Fprintf(&events, `{"Action":%q,"Package":%q,"Test":%q}`+"\n", action, scenario.Package, scenario.Test)
		}
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(log, []byte(events.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	reports := make(map[string]map[string]any)
	for name := range nativePlatformJobs(t) {
		platform := nativePlatform(name)
		path := filepath.Join(dir, "report.json")
		cmd := exec.Command("python3", "scripts/release_report.py", "native", log, "0", path)
		cmd.Dir = ".."
		cmd.Env = append(os.Environ(), "GITHUB_SHA="+nativeTestSHA, "RELEASE_PLATFORM="+platform, "GITHUB_STEP_SUMMARY=")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", platform, err, output)
		}
		var report map[string]any
		if err := json.Unmarshal([]byte(readFileText(t, path)), &report); err != nil {
			t.Fatal(err)
		}
		reports[platform] = report
	}
	return reports
}

// runNativeGate runs the gate on the reports, laid out as the workflow downloads them.
func runNativeGate(t *testing.T, matrixResult string, reports map[string]map[string]any) (string, error) {
	t.Helper()
	evidence := t.TempDir()
	for platform, report := range reports {
		dir := filepath.Join(evidence, "native-"+strings.ReplaceAll(platform, "/", "-")+"-"+nativeTestSHA)
		data, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "report.json"), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("python3", "native_gate.py", matrixResult, evidence)
	cmd.Env = append(os.Environ(), "GITHUB_SHA="+nativeTestSHA)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestNativeGateAcceptsOnlyAPassFromEveryPlatform(t *testing.T) {
	passing := passingNativeReports(t)
	if output, err := runNativeGate(t, "success", passing); err != nil {
		t.Fatalf("the gate rejects four passing platforms: %v\n%s", err, output)
	}
	for _, result := range []string{"failure", "cancelled", "skipped", ""} {
		output, err := runNativeGate(t, result, passing)
		if err == nil || !strings.Contains(output, "::error::") {
			t.Errorf("the gate accepts the matrix result %q:\n%s", result, output)
		}
	}
	for platform := range passing {
		// A partial rerun can leave these behind a successful matrix result.
		for problem, edit := range map[string]func(report map[string]any){
			"failed report":              func(report map[string]any) { report["success"] = false },
			"report without a verdict":   func(report map[string]any) { delete(report, "success") },
			"report of another commit":   func(report map[string]any) { report["sha"] = "other" },
			"report of another platform": func(report map[string]any) { report["platform"] = "other" },
			"missing report":             nil,
		} {
			reports := maps.Clone(passing)
			if edit == nil {
				delete(reports, platform)
			} else {
				reports[platform] = maps.Clone(passing[platform])
				edit(reports[platform])
			}
			output, err := runNativeGate(t, "success", reports)
			if err == nil || !strings.Contains(output, "::error::"+platform) {
				t.Errorf("the gate accepts a %s for %s:\n%s", problem, platform, output)
			}
		}
	}
}

func TestNativeGateJudgesTheMatrixAndItsReports(t *testing.T) {
	gate := extractCIJob(t, readRepositoryFile(t, nativeWorkflowPath), "native-gate")
	for _, required := range []string{
		"name: Native Compatibility gate\n",
		"if: ${{ always() }}\n",
		"needs: compatibility\n",
		"timeout-minutes: 5\n",
		"pattern: native-*-${{ github.sha }}\n",
		"path: native-evidence\n",
		"MATRIX_RESULT: ${{ needs.compatibility.result }}\n",
		`run: python3 scripts/native_gate.py "$MATRIX_RESULT" native-evidence` + "\n",
	} {
		if !strings.Contains(gate, required) {
			t.Errorf("native gate missing %q", required)
		}
	}
	// Merged downloads would keep one report.json for all platforms.
	for _, forbidden := range []string{"merge-multiple", "continue-on-error"} {
		if strings.Contains(gate, forbidden) {
			t.Errorf("native gate must not use %s", forbidden)
		}
	}
}
