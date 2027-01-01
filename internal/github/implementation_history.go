package github

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/rafaelromao/sandman/internal/hostgit"
)

func validGitOID(oid string) bool {
	_, err := hex.DecodeString(oid)
	return len(oid) == 40 && err == nil && oid != strings.Repeat("0", 40)
}

// Selection can run before the worktree's first fetch. Fetch only missing
// objects by their GitHub identities, leaving tracking refs and FETCH_HEAD
// alone. Ignore local replace refs when judging the remote history.
func historyGit(ctx context.Context, args ...string) *exec.Cmd {
	cmd := hostgit.CommandContext(ctx, "", args...)
	cmd.Env = append(cmd.Environ(), "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0")
	return cmd
}

func ensureCommits(ctx context.Context, oids ...string) error {
	var missing []string
	for _, oid := range oids {
		if !validGitOID(oid) {
			return errors.New("missing or invalid commit ID")
		}
		if err := historyGit(ctx, "rev-parse", "--verify", "--quiet", oid+"^{commit}").Run(); err != nil {
			if !exitOne(err) {
				return fmt.Errorf("locate commit %s: %w", oid, err)
			}
			missing = append(missing, oid)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	args := []string{"fetch", "--no-tags", "--no-write-fetch-head", "--refmap=", "origin"}
	if err := historyGit(ctx, append(args, missing...)...).Run(); err != nil {
		return fmt.Errorf("fetch implementation history from origin: %w", err)
	}
	return nil
}

func exitOne(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1
}

func (pr implementingPRNode) included(ctx context.Context, tip string) (bool, error) {
	merged := pr.MergeCommit.OID
	if !validGitOID(tip) || !validGitOID(merged) {
		return false, fmt.Errorf("missing or invalid remote tip or merge commit")
	}
	if tip == merged {
		return true, nil
	}
	if err := ensureCommits(ctx, tip, merged); err != nil {
		return false, err
	}
	err := historyGit(ctx, "merge-base", "--is-ancestor", merged, tip).Run()
	if err == nil {
		return true, nil
	}
	if exitOne(err) {
		return false, nil
	}
	return false, fmt.Errorf("check merge ancestry: %w", err)
}
