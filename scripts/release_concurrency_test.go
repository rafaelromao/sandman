package main

import (
	"fmt"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestReleaseValidationCancelsOnlyDirectPushes(t *testing.T) {
	for _, name := range []string{"full-regression-linux", "native-compatibility"} {
		t.Run(name, func(t *testing.T) {
			data := readRepositoryFile(t, "../.github/workflows/"+name+".yml")
			var workflow struct {
				On          map[string]yaml.Node `yaml:"on"`
				Concurrency map[string]string    `yaml:"concurrency"`
			}
			if err := yaml.Unmarshal([]byte(data), &workflow); err != nil {
				t.Fatal(err)
			}
			for _, event := range []string{"push", "workflow_call", "workflow_dispatch"} {
				if _, ok := workflow.On[event]; !ok {
					t.Errorf("missing %s trigger", event)
				}
			}

			// Publication can inherit a push event. Only this file's own push
			// may share a group by ref, even when the caller uses the same ref.
			directPush := fmt.Sprintf("github.event_name == 'push' && "+
				"github.workflow_ref == format('{0}/.github/workflows/%s.yml@{1}', github.repository, github.ref)", name)
			group := name + "-${{ " + directPush + " && github.ref || github.run_id }}"
			if got := workflow.Concurrency["group"]; got != group {
				t.Errorf("group = %q, want %q", got, group)
			}
			if got, want := workflow.Concurrency["cancel-in-progress"], "${{ "+directPush+" }}"; got != want {
				t.Errorf("cancel-in-progress = %q, want %q", got, want)
			}
		})
	}
}
