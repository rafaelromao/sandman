package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rafaelromao/sandman/internal/shellenv"
	"gopkg.in/yaml.v3"
)

// ErrCredentialInConfig marks a config file that stores a credential. It is
// deliberately not an ErrBreakingContract: init offers to replace the file on
// that error, and the operator's other settings are still good.
var ErrCredentialInConfig = errors.New("the config file must not store a credential")

// credentialNameSuffixes end the names of variables that hold a credential.
var credentialNameSuffixes = []string{"_TOKEN", "_KEY", "_SECRET", "_PASSWORD"}

// credentialValuePrefixes start the credentials of common providers, whatever
// the variable is called.
var credentialValuePrefixes = []string{
	"sk-ant-", "sk-proj-", "sk-or-",
	"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-",
	"xoxb-", "xoxp-",
	"AKIA", "AIza",
}

func hasCredentialPrefix(value string) bool {
	value = strings.TrimSpace(value)
	return slices.ContainsFunc(credentialValuePrefixes, func(prefix string) bool {
		return strings.HasPrefix(value, prefix)
	})
}

// isCredential reports whether an env entry looks like a credential. A blank
// value is none: it blanks a variable on purpose.
func isCredential(name, value string) bool {
	if strings.TrimSpace(value) == "" {
		return false
	}
	name = strings.ToUpper(name)
	return hasCredentialPrefix(value) || slices.ContainsFunc(credentialNameSuffixes, func(suffix string) bool {
		return strings.HasSuffix(name, suffix)
	})
}

// validateAgentVariables refuses credentials in agents.<name>.env and
// malformed agents.<name>.pass_env entries. It reads the agents map as
// written, before Load checks the config contract, so a file that has both
// problems reports this one. No error repeats a value or a malformed entry,
// because either can be the credential itself.
func validateAgentVariables(nodes map[string]yaml.Node) error {
	for _, agent := range slices.Sorted(maps.Keys(nodes)) {
		var vars struct {
			Env     map[string]string `yaml:"env"`
			PassEnv []string          `yaml:"pass_env"`
		}
		node := nodes[agent]
		// What does not decode is reported by parseAgents; the entries that
		// do are checked here regardless.
		_ = node.Decode(&vars)

		for _, name := range slices.Sorted(maps.Keys(vars.Env)) {
			if isCredential(name, vars.Env[name]) {
				return fmt.Errorf("%w: agents.%s.env.%s looks like one; %s", ErrCredentialInConfig, agent, name, credentialRemedy(agent, name))
			}
		}
		for i, name := range vars.PassEnv {
			if shellenv.ValidateKey(name) != nil || hasCredentialPrefix(name) {
				return fmt.Errorf("agents.%s.pass_env[%d] is not the name of an environment variable; list names only, never values", agent, i)
			}
			if _, ok := vars.Env[name]; ok {
				return fmt.Errorf("agents.%s sets %s in both env and pass_env; keep one of them", agent, name)
			}
		}
	}
	return nil
}

// credentialRemedy tells the operator how to supply the variable instead. A
// preset passes its own credential variable without being told to.
func credentialRemedy(agent, name string) string {
	remedy := fmt.Sprintf("remove it and export %s in the shell that starts Sandman", name)
	if BuiltInAgentPresets[CanonicalAgentName(agent)].CredentialEnv == name {
		return remedy
	}
	return fmt.Sprintf("%s, then add %s to agents.%s.pass_env", remedy, name, agent)
}
