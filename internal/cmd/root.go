package cmd

import (
	"errors"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/review"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// IssuePicker selects issues interactively from a list.
type IssuePicker interface {
	Select(issues []github.Issue) ([]int, error)
}

type CleanupRemover interface {
	RemoveAll(path string) error
}

// Dependencies holds the domain adapters injected into CLI commands.
type Dependencies struct {
	BatchRunner batch.Runner
	ConfigStore config.Store
	EventLog    events.EventLog
	// EventLogForRoot binds the default runtime log when a command resolves
	// a different repository root from the invocation directory.
	EventLogForRoot  func(string) events.EventLog
	GitHubClient     github.Client
	CommentPoster    review.CommentPoster
	Renderer         prompt.IssueRenderer
	IssuePicker      IssuePicker
	IsTTY            func() bool
	GitRunner        gitRunner
	RunActivityProbe runActivityProbe
	TempCleaner      TempCleaner
	CleanupRemover   CleanupRemover
	// Version returns the build/version string for `sandman --version` and
	// the `version` subcommand. Production wires the three-layer fallback
	// chain from cmd/sandman/main.go; tests inject a deterministic value.
	Version func() string
	// HostVersion reports the version of a tool installed on this machine
	// (rtk, mise, claude, the language toolchains and analyzers) for
	// `sandman init`, which pins the host's version when it can read a safe
	// one. Nil uses the real probes; tests inject a deterministic one so
	// the output never depends on what the machine has installed.
	HostVersion func(tool string) (string, error)
	// AssetAvailable reports whether a release asset exists at a URL, so
	// `sandman init` pins a host Elixir/OTP pair only when the builds its
	// Dockerfile installs are confirmed. Nil asks the real server; tests
	// inject a deterministic one so nothing reaches the network.
	AssetAvailable func(url string) (bool, error)
	// ReleaseChecksums returns the SHA-256 checksum published for each file of
	// a GitHub release, so `sandman init` pins a host mise, RTK or PMD only
	// with the checksums its Dockerfile verifies. Nil asks GitHub; tests
	// inject a deterministic one so nothing reaches the network.
	ReleaseChecksums func(urls []string) ([]string, error)
	// HostAgentOnPath reports whether a built-in agent's CLI is on this
	// machine's PATH, so `sandman init` without --install-agents installs it
	// in the image. Nil looks on the real PATH; tests inject a deterministic
	// one so the scaffold never depends on what the machine has installed.
	HostAgentOnPath func(binary string) bool
	// RepoRoot is the repository root the CLI commands operate on. When
	// empty, commands fall back to the current working directory, matching
	// the pre-Layout behaviour for callers that have not migrated.
	RepoRoot string
}

// NewRootCmd constructs the command tree with injected dependencies.
func NewRootCmd(deps Dependencies) *cobra.Command {
	root := &cobra.Command{
		Use:   "sandman",
		Short: "Sandman orchestrates AFK coding agents in isolated sandboxes",
		Long: `Sandman is a CLI tool for orchestrating AFK coding agents
in isolated sandboxes. It manages issue tracking, worktrees, containerized
execution, and event logging for automated coding workflows.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if errors.Is(err, pflag.ErrHelp) {
			return err
		}
		return MarkUsage(err)
	})

	initOpts := []InitOption{WithHostVersion(deps.HostVersion), WithAssetAvailable(deps.AssetAvailable), WithReleaseChecksums(deps.ReleaseChecksums), WithHostAgentOnPath(deps.HostAgentOnPath)}
	if ensurer, ok := deps.GitHubClient.(labelEnsurer); ok {
		initOpts = append(initOpts, WithLabelEnsurer(ensurer))
	}
	root.AddCommand(NewInitCmd(initOpts...))
	root.AddCommand(NewRunCmd(deps))
	root.AddCommand(NewStatusCmd(deps.EventLog))
	root.AddCommand(NewHistoryCmd(deps.EventLog))
	root.AddCommand(NewCleanCmd(deps))
	root.AddCommand(NewConfigCmd(deps.ConfigStore))
	root.AddCommand(NewAttachCmd())
	root.AddCommand(NewPortalCmd(deps))
	root.AddCommand(NewReviewCmd(deps))
	root.AddCommand(NewArchiveCmd(deps))
	root.AddCommand(NewStrandedCmd(deps))

	if deps.Version != nil {
		root.Version = deps.Version()
		root.SetVersionTemplate("sandman {{.Version}}\n")
		root.AddCommand(NewVersionCmd(deps.Version))
	}

	return root
}
