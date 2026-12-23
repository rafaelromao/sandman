package batch

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/rafaelromao/sandman/internal/config"
)

// withPassedHostEnv returns agent with the host values of its pass_env
// variables in its launch environment, where they replace a value the preset
// sets itself. The sandbox delivers that environment outside the command line.
// A listed variable that is unset or blank is an error, so a batch stops
// before it starts anything instead of failing later as a sign-in problem.
// agent is never mutated, because resolved agents share state with the
// configuration, which must not hold the values.
func withPassedHostEnv(agent config.Agent, lookupEnv func(string) (string, bool)) (config.Agent, error) {
	if len(agent.PassEnv) == 0 {
		return agent, nil
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	env := maps.Clone(agent.Env)
	if env == nil {
		env = make(map[string]string, len(agent.PassEnv))
	}
	var keys []string
	missing := map[string][]string{}
	for _, name := range agent.PassEnv {
		value, ok := lookupEnv(name)
		if ok && strings.TrimSpace(value) != "" {
			env[name] = value
			continue
		}
		key := passEnvKey(agent, name)
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
		if !slices.Contains(missing[key], name) {
			missing[key] = append(missing[key], name)
		}
	}
	if len(keys) > 0 {
		lists := make([]string, 0, len(keys))
		for _, key := range keys {
			lists = append(lists, key+" lists "+strings.Join(missing[key], ", "))
		}
		return agent, fmt.Errorf("%s, but the environment Sandman runs in does not set it; export every listed variable in the shell that starts Sandman, and restart the review daemon if it is running", strings.Join(lists, "; "))
	}
	agent.Env = env
	return agent, nil
}

// passEnvKey is the config key that lists name: the owner's for a variable the
// launch borrows with the owner's auth.
func passEnvKey(agent config.Agent, name string) string {
	for _, owner := range agent.Borrows {
		if slices.Contains(owner.PassEnv, name) {
			return "agents." + owner.Preset + ".pass_env"
		}
	}
	return "agents." + agent.Preset + ".pass_env"
}
