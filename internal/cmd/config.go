package cmd

import (
	"fmt"
	"path/filepath"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/spf13/cobra"
)

// NewConfigCmd creates the config command with get/set subcommands.
func NewConfigCmd(store config.Store) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage Sandman configuration",
	}
	cmd.AddCommand(NewConfigGetCmd(store))
	cmd.AddCommand(NewConfigListCmd(store))
	cmd.AddCommand(NewConfigSetCmd(store))
	return cmd
}

// NewConfigGetCmd creates the config get subcommand.
func NewConfigGetCmd(store config.Store) *cobra.Command {
	return &cobra.Command{
		Use:   "get <key>",
		Short: "Get a config value",
		Args:  wrapArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(cmd, store)
			if err != nil {
				return err
			}

			value, err := cfg.GetValue(args[0])
			if err != nil {
				return err
			}

			fmt.Fprintln(cmd.OutOrStdout(), value)
			return nil
		},
	}
}

// NewConfigListCmd creates the config list subcommand.
func NewConfigListCmd(store config.Store) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List supported config keys and values",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(cmd, store)
			if err != nil {
				return err
			}

			for _, key := range config.SupportedKeys() {
				value, err := cfg.GetValue(key)
				if err != nil {
					return fmt.Errorf("get %s: %w", key, err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", key, value)
			}

			return nil
		},
	}
}

// NewConfigSetCmd creates the config set subcommand.
func NewConfigSetCmd(store config.Store) *cobra.Command {
	return &cobra.Command{
		Use:                "set <key> <value>",
		Short:              "Set a config value",
		Args:               wrapArgs(cobra.ExactArgs(2)),
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(cmd, store)
			if err != nil {
				return err
			}
			if err := cfg.SetValue(args[0], args[1]); err != nil {
				return err
			}
			// An agent or model the image does not support is refused before
			// anything is saved. Only the pairing the key changes is checked,
			// so the fix is never blocked by a setting it does not touch, and
			// worktree mode skips the check.
			if err := cfg.ValidateInstalledKey(args[0], installedAgentsOfStore(store, cfg)); err != nil {
				return err
			}

			// The shared skill tree is repository-independent: skills read
			// review_command from the Task or this configuration at run
			// time, so saving the value is all a change needs.
			if err := store.Save(cfg); err != nil {
				return err
			}

			return nil
		},
	}
}

// configLocator is implemented by a store whose configuration lives in a file,
// so the image that sits beside it in .sandman/ can be found without knowing
// the concrete store.
type configLocator interface {
	ConfigPath() string
}

// installedAgentsOfStore reads the agents the sandbox image installs from the
// Dockerfile next to the config file, as the scaffold lays them out in
// .sandman/. A store that does not live in a file has no image to check
// against.
func installedAgentsOfStore(store config.Store, cfg *config.Config) config.InstalledAgents {
	locator, ok := store.(configLocator)
	if !ok {
		return config.InstalledAgents{}
	}
	dockerfile := filepath.Join(filepath.Dir(locator.ConfigPath()), "Dockerfile")
	return scaffold.InstalledAgentsAt(dockerfile, effectiveSandboxMode("", cfg))
}
