package main

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

const mainRulesetPath = "../.github/rulesets/main.json"

// githubActionsIntegrationID identifies the GitHub Actions app, which reports
// the status of every workflow job.
const githubActionsIntegrationID = 15368

type mainRuleset struct {
	Enforcement string `json:"enforcement"`
	Conditions  struct {
		RefName struct {
			Include []string `json:"include"`
			Exclude []string `json:"exclude"`
		} `json:"ref_name"`
	} `json:"conditions"`
	Rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			Strict bool            `json:"strict_required_status_checks_policy"`
			Checks []requiredCheck `json:"required_status_checks"`
		} `json:"parameters"`
	} `json:"rules"`
}

type requiredCheck struct {
	Context       string `json:"context"`
	IntegrationID int    `json:"integration_id"`
}

func readMainRuleset(t *testing.T) mainRuleset {
	t.Helper()
	var ruleset mainRuleset
	if err := json.Unmarshal([]byte(readRepositoryFile(t, mainRulesetPath)), &ruleset); err != nil {
		t.Fatalf("parse %s: %v", mainRulesetPath, err)
	}
	return ruleset
}

// requiredChecks returns the status checks that main requires and whether a
// pull request must also be up to date with main.
func (r mainRuleset) requiredChecks() (checks []requiredCheck, strict bool) {
	for _, rule := range r.Rules {
		if rule.Type == "required_status_checks" {
			return rule.Parameters.Checks, rule.Parameters.Strict
		}
	}
	return nil, false
}

func (r mainRuleset) requires(context string) bool {
	checks, _ := r.requiredChecks()
	return slices.ContainsFunc(checks, func(check requiredCheck) bool { return check.Context == context })
}

// GitHub's API also returns identifiers, timestamps, links and the reader's own
// bypass state. They are not settings, so the export leaves them out. When
// GitHub adds a field, decide here whether it is one.
func TestMainRulesetHoldsOnlyTheSettingsGitHubAccepts(t *testing.T) {
	var ruleset map[string]any
	if err := json.Unmarshal([]byte(readRepositoryFile(t, mainRulesetPath)), &ruleset); err != nil {
		t.Fatalf("parse %s: %v", mainRulesetPath, err)
	}
	want := []string{"bypass_actors", "conditions", "enforcement", "name", "rules", "target"}
	if got := slices.Sorted(maps.Keys(ruleset)); !slices.Equal(got, want) {
		t.Errorf("%s has the fields %q, want %q", mainRulesetPath, got, want)
	}
}

func TestMainRulesetProtectsTheDefaultBranch(t *testing.T) {
	ruleset := readMainRuleset(t)
	if ruleset.Enforcement != "active" {
		t.Errorf("enforcement = %q, want active", ruleset.Enforcement)
	}
	if refs := ruleset.Conditions.RefName; !slices.Equal(refs.Include, []string{"~DEFAULT_BRANCH"}) || len(refs.Exclude) != 0 {
		t.Errorf("ruleset covers %q except %q, want the default branch", refs.Include, refs.Exclude)
	}
	var rules []string
	for _, rule := range ruleset.Rules {
		rules = append(rules, rule.Type)
	}
	for _, want := range []string{"pull_request", "required_status_checks", "non_fast_forward", "deletion"} {
		if !slices.Contains(rules, want) {
			t.Errorf("ruleset has the rules %q, want %s among them", rules, want)
		}
	}
	if _, strict := ruleset.requiredChecks(); !strict {
		t.Error("main must require up-to-date validation")
	}
}

// A required check that no job reports blocks every pull request, and one that
// is not bound to GitHub Actions can be satisfied by any other status reporter.
func TestMainRulesetRequiresOnlyChecksThatPullRequestCIReports(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/go.yml")
	if err != nil {
		t.Fatal(err)
	}
	var ci struct {
		Jobs map[string]struct {
			Name     string `yaml:"name"`
			Uses     string `yaml:"uses"`
			Strategy any    `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &ci); err != nil {
		t.Fatal(err)
	}
	var reported []string
	for key, job := range ci.Jobs {
		// Reusable workflow and matrix jobs report under composed names.
		if job.Uses != "" || job.Strategy != nil {
			continue
		}
		if job.Name != "" {
			key = job.Name
		}
		reported = append(reported, key)
	}
	slices.Sort(reported)

	checks, _ := readMainRuleset(t).requiredChecks()
	if len(checks) == 0 {
		t.Fatal("main ruleset requires no status checks")
	}
	for _, check := range checks {
		if !slices.Contains(reported, check.Context) {
			t.Errorf("main ruleset requires %q, but pull request CI reports %q", check.Context, reported)
		}
		if check.IntegrationID != githubActionsIntegrationID {
			t.Errorf("required check %q is bound to integration %d, want GitHub Actions (%d)", check.Context, check.IntegrationID, githubActionsIntegrationID)
		}
	}
}
