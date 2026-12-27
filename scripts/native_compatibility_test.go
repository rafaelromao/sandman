package main

import (
	"encoding/json"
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

// runNativeGate gives every platform of the matrix a passing report, lets edit
// change them, and runs the gate on the result.
func runNativeGate(t *testing.T, matrixResult string, edit func(reports map[string]map[string]any)) (string, error) {
	t.Helper()
	const sha = "0123456789abcdef0123456789abcdef01234567"
	reports := make(map[string]map[string]any)
	for name := range nativePlatformJobs(t) {
		platform := strings.TrimSuffix(strings.TrimPrefix(name, "Native Compatibility ("), ")")
		reports[platform] = map[string]any{"platform": platform, "sha": sha, "success": true}
	}
	if edit != nil {
		edit(reports)
	}
	evidence := t.TempDir()
	for platform, report := range reports {
		dir := filepath.Join(evidence, "native-"+strings.ReplaceAll(platform, "/", "-")+"-"+sha)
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
	cmd.Env = append(os.Environ(), "GITHUB_SHA="+sha)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestNativeGateAcceptsOnlyAPassFromEveryPlatform(t *testing.T) {
	if output, err := runNativeGate(t, "success", nil); err != nil {
		t.Fatalf("the gate rejects four passing platforms: %v\n%s", err, output)
	}
	for _, result := range []string{"failure", "cancelled", "skipped", ""} {
		output, err := runNativeGate(t, result, nil)
		if err == nil || !strings.Contains(output, "::error::") {
			t.Errorf("the gate accepts the matrix result %q:\n%s", result, output)
		}
	}
	for name := range nativePlatformJobs(t) {
		platform := strings.TrimSuffix(strings.TrimPrefix(name, "Native Compatibility ("), ")")
		for problem, edit := range map[string]func(map[string]map[string]any){
			// A partial rerun can leave these behind a successful matrix result.
			"failed report":              func(reports map[string]map[string]any) { reports[platform]["success"] = false },
			"missing report":             func(reports map[string]map[string]any) { delete(reports, platform) },
			"report without a verdict":   func(reports map[string]map[string]any) { delete(reports[platform], "success") },
			"report of another commit":   func(reports map[string]map[string]any) { reports[platform]["sha"] = "other" },
			"report of another platform": func(reports map[string]map[string]any) { reports[platform]["platform"] = "other" },
		} {
			output, err := runNativeGate(t, "success", edit)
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
