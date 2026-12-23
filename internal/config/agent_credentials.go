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
// because either can be the credential itself. That includes the YAML library's
// type errors, which quote the value, so a wrong shape is reported here.
func validateAgentVariables(nodes map[string]yaml.Node) error {
	for _, agent := range slices.Sorted(maps.Keys(nodes)) {
		var settings struct {
			Env     yaml.Node `yaml:"env"`
			PassEnv yaml.Node `yaml:"pass_env"`
		}
		node := nodes[agent]
		// An entry that is no mapping holds neither setting and is reported
		// by parseAgents.
		_ = node.Decode(&settings)

		// The variables that decode are checked even when another does not.
		var env map[string]string
		envErr := settings.Env.Decode(&env)
		for _, name := range slices.Sorted(maps.Keys(env)) {
			if isCredential(name, env[name]) {
				return fmt.Errorf("%w: agents.%s.env.%s looks like one; %s", ErrCredentialInConfig, agent, name, credentialRemedy(agent, name))
			}
		}
		if envErr != nil {
			return fmt.Errorf("agents.%s.env must map each variable name, listed once, to one text value (line %d)", agent, settings.Env.Line)
		}
		var passEnv []string
		if settings.PassEnv.Decode(&passEnv) != nil {
			return fmt.Errorf("agents.%s.pass_env must be a list of variable names (line %d)", agent, settings.PassEnv.Line)
		}
		for i, name := range passEnv {
			if shellenv.ValidateKey(name) != nil || hasCredentialPrefix(name) {
				return fmt.Errorf("agents.%s.pass_env[%d] is not the name of an environment variable; list names only, never values", agent, i)
			}
			if _, ok := env[name]; ok {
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
