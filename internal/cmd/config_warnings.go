package cmd

import (
	"fmt"
	"strings"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/spf13/cobra"
)

// loadConfig loads the configuration and prints the warnings the load
// collected, one line each, to the command's error stream. Every command that
// reads config.yaml loads it through here, so a deprecated setting is reported
// once per invocation.
func loadConfig(cmd *cobra.Command, store config.Store) (*config.Config, error) {
	cfg, err := store.Load()
	if err != nil {
		return nil, err
	}
	for _, warning := range cfg.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
	}
	return cfg, nil
}

// canonicalAgentFlag maps a deprecated agent name given to --agent to the
// preset that replaced it, warning once, and returns any other value as given.
func canonicalAgentFlag(cmd *cobra.Command, name string) string {
	canonical := config.CanonicalAgentName(name)
	if canonical != name {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: agent %q is deprecated; use %q\n", strings.TrimSpace(name), canonical)
	}
	return canonical
}
