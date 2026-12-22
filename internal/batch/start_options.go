package batch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// requiredDockerfileAgents returns the agent presets a container run needs the
// image to install: the preset of the run's agent, and the owner of the model's
// provider when another preset owns it, because that launch borrows the owner's
// CLI and credentials.
func requiredDockerfileAgents(runAgentCfg config.Agent) []string {
	var required []string
	if runAgentCfg.Preset != "" {
		required = append(required, runAgentCfg.Preset)
	}
	if owner, ok := config.ModelProviderOwner(runAgentCfg.Model); ok && owner != runAgentCfg.Preset {
		required = append(required, owner)
	}
	return required
}

// buildStartOptions resolves container start options for agentCfg.
// lookupEnv reads the host environment; it only decides whether a preset
// credential variable is present, and its value is never copied.
func buildStartOptions(agentCfg config.Agent, lookupEnv func(string) (string, bool)) (sandbox.StartOptions, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	opts := sandbox.StartOptions{}

	if uid := os.Getuid(); uid >= 0 {
		opts.UserID = fmt.Sprintf("%d", uid)
	}

	if home, err := os.UserHomeDir(); err == nil {
		gitConfig := filepath.Join(home, ".gitconfig")
		if _, err := os.Stat(gitConfig); err == nil {
			opts.GitConfigPath = gitConfig
		}

		gitConfigDir := filepath.Join(home, ".config", "git")
		if _, err := os.Stat(gitConfigDir); err == nil {
			opts.AgentConfigDirs = append(opts.AgentConfigDirs, gitConfigDir)
		}

		ghConfig := filepath.Join(home, ".config", "gh")
		if _, err := os.Stat(ghConfig); err == nil {
			opts.AgentConfigDirs = append(opts.AgentConfigDirs, ghConfig)
		}
	}

	for _, dir := range agentCfg.ConfigDirs {
		expanded, err := expandPath(dir)
		if err != nil {
			return sandbox.StartOptions{}, fmt.Errorf("expand config dir %q: %w", dir, err)
		}
		if expanded != "" {
			opts.AgentConfigDirs = append(opts.AgentConfigDirs, expanded)
		}
	}

	for _, file := range agentCfg.ConfigFiles {
		expanded, err := expandPath(file)
		if err != nil {
			return sandbox.StartOptions{}, fmt.Errorf("expand config file %q: %w", file, err)
		}
		if expanded != "" {
			opts.AgentConfigFiles = append(opts.AgentConfigFiles, expanded)
		}
	}

	if err := addPresetStartOptions(&opts, agentCfg.Preset, lookupEnv); err != nil {
		return sandbox.StartOptions{}, err
	}

	// A launch that borrows another agent's auth (a model of a provider that
	// agent owns) gets that agent's config, live mounts and credential
	// handling, exactly as its own launch would; nothing else does.
	for _, owner := range agentCfg.Borrows {
		if err := addBorrowedStartOptions(&opts, owner, lookupEnv); err != nil {
			return sandbox.StartOptions{}, err
		}
	}

	return opts, nil
}

// addPresetStartOptions adds what the built-in preset itself contributes to a
// container launch: snapshot excludes, live mounts, and the credential env by
// name with its credential files kept out of the snapshot. A name that is not
// a built-in preset adds nothing.
func addPresetStartOptions(opts *sandbox.StartOptions, presetName string, lookupEnv func(string) (string, bool)) error {
	preset, ok := config.BuiltInAgentPresets[presetName]
	if !ok {
		return nil
	}
	expanded, err := expandPaths(preset.SnapshotExcludes, "snapshot exclude")
	if err != nil {
		return err
	}
	opts.AgentConfigExcludes = append(opts.AgentConfigExcludes, expanded...)

	expanded, err = expandPaths(preset.LiveMounts, "live mount")
	if err != nil {
		return err
	}
	opts.LiveMounts = append(opts.LiveMounts, expanded...)

	expanded, err = expandPaths(preset.LiveMountDirs, "live mount directory")
	if err != nil {
		return err
	}
	opts.LiveMounts = append(opts.LiveMounts, expanded...)
	opts.LiveMountDirs = append(opts.LiveMountDirs, expanded...)

	if name := preset.CredentialEnv; name != "" {
		if value, ok := lookupEnv(name); ok && strings.TrimSpace(value) != "" {
			expanded, err = expandPaths(preset.CredentialFiles, "credential file")
			if err != nil {
				return err
			}
			opts.PassEnv = append(opts.PassEnv, name)
			opts.AgentConfigExcludes = append(opts.AgentConfigExcludes, expanded...)
		}
	}
	return nil
}

// addBorrowedStartOptions adds the container auth of an owner agent whose
// model provider the launch uses: its resolved config dirs and files, which
// the launch's own agent may already mount, and its preset's contribution.
func addBorrowedStartOptions(opts *sandbox.StartOptions, owner config.Agent, lookupEnv func(string) (string, bool)) error {
	dirs, err := expandPaths(owner.ConfigDirs, "config dir")
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		if !slices.Contains(opts.AgentConfigDirs, dir) {
			opts.AgentConfigDirs = append(opts.AgentConfigDirs, dir)
		}
	}
	files, err := expandPaths(owner.ConfigFiles, "config file")
	if err != nil {
		return err
	}
	for _, file := range files {
		if !slices.Contains(opts.AgentConfigFiles, file) {
			opts.AgentConfigFiles = append(opts.AgentConfigFiles, file)
		}
	}
	return addPresetStartOptions(opts, owner.Preset, lookupEnv)
}

// credentialFiles returns the host credential files of agentCfg's preset, and
// of the agents whose auth the launch borrows, whose snapshot copies are
// reconciled with the host.
func credentialFiles(agentCfg config.Agent) []string {
	var files []string
	for _, presetName := range append([]string{agentCfg.Preset}, borrowedPresets(agentCfg)...) {
		preset, ok := config.BuiltInAgentPresets[presetName]
		if !ok {
			continue
		}
		expanded, err := expandPaths(preset.CredentialFiles, "credential file")
		if err != nil {
			continue
		}
		for _, file := range expanded {
			if !slices.Contains(files, file) {
				files = append(files, file)
			}
		}
	}
	return files
}

func borrowedPresets(agentCfg config.Agent) []string {
	presets := make([]string, 0, len(agentCfg.Borrows))
	for _, owner := range agentCfg.Borrows {
		presets = append(presets, owner.Preset)
	}
	return presets
}

func expandPaths(paths []string, label string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		expanded, err := expandPath(p)
		if err != nil {
			return nil, fmt.Errorf("expand %s %q: %w", label, p, err)
		}
		if expanded != "" {
			out = append(out, expanded)
		}
	}
	return out, nil
}

func expandPath(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, path[1:]), nil
}
