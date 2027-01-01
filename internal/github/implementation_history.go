package github

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/rafaelromao/sandman/internal/hostgit"
)

func validGitOID(oid string) bool {
	_, err := hex.DecodeString(oid)
	return len(oid) == 40 && err == nil && oid != strings.Repeat("0", 40)
}

// An ExitError's text is only the status. Output keeps Git's stderr, which
// says what the user has to fix.
func withStderr(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	return err
}

// Ignore local replace refs when judging the remote history.
func historyGit(ctx context.Context, args ...string) *exec.Cmd {
	cmd := hostgit.CommandContext(ctx, "", args...)
	cmd.Env = append(cmd.Environ(), "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0")
	return cmd
}

// Selection can run before the worktree's first fetch. Fetch only missing
// objects by their GitHub identities, leaving tracking refs and FETCH_HEAD alone.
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
	if _, err := historyGit(ctx, append(args, missing...)...).Output(); err != nil {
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
	_, err := historyGit(ctx, "merge-base", "--is-ancestor", merged, tip).Output()
	if err == nil {
		return true, nil
	}
	if !exitOne(err) {
		return false, fmt.Errorf("check merge ancestry: %w", err)
	}
	if present, err := pr.equivalentChange(ctx, tip); present || err != nil {
		return present, err
	}
	// A shallow boundary can hide a merge followed by a revert. In that
	// case a negative replay would wrongly schedule the work again.
	shallow, err := historyGit(ctx, "rev-parse", "--is-shallow-repository").Output()
	if err != nil {
		return false, fmt.Errorf("check history completeness: %w", err)
	}
	if strings.TrimSpace(string(shallow)) != "false" {
		return false, errors.New("cannot rule out ancestry in a shallow repository; fetch the full history")
	}
	return false, nil
}

// Replay the pull request's own commits since it forked from the branch it
// merged into. The fork point is the merge base of the merge result's first
// parent and the pull request head, which holds for merge commits, squashes
// and rebase merges alike; the PR's baseRefOid goes stale when the base moved.
func (pr implementingPRNode) equivalentChange(ctx context.Context, tip string) (bool, error) {
	head, merged := pr.HeadRefOID, pr.MergeCommit.OID
	if head == merged {
		return false, errors.New("cannot determine where the change starts: the merge result is the pull request head")
	}
	if err := ensureCommits(ctx, head); err != nil {
		return false, fmt.Errorf("read pull request head: %w", err)
	}
	fork, err := mergeBase(ctx, merged+"^1", head)
	if err != nil {
		return false, fmt.Errorf("find where the change starts: %w", err)
	}
	out, err := historyGit(ctx, "rev-parse", fork+"^{tree}", head+"^{tree}", tip+"^{tree}").Output()
	if err != nil {
		return false, fmt.Errorf("read implementation trees: %w", err)
	}
	trees := strings.Fields(string(out))
	if len(trees) != 3 {
		return false, errors.New("incomplete implementation trees")
	}
	if trees[0] == trees[1] {
		return false, nil
	}
	out, err = replayTree(ctx, fork, tip, head)
	if exitOne(err) {
		return false, nil // A merge conflict is not proof of inclusion.
	}
	if err != nil {
		return false, fmt.Errorf("replay implementation (needs Git 2.40 or newer, and the changed files' contents in a partial clone): %w", err)
	}
	return strings.TrimSpace(string(out)) == trees[2], nil
}

// rev-parse prints the merge bases of a...b with a leading ^.
func mergeBase(ctx context.Context, a, b string) (string, error) {
	out, err := historyGit(ctx, "rev-parse", a+"..."+b).Output()
	if err != nil {
		return "", err
	}
	for _, rev := range strings.Fields(string(out)) {
		if base, ok := strings.CutPrefix(rev, "^"); ok {
			return base, nil
		}
	}
	return "", errors.New("no common ancestor")
}

// Local merge drivers can report success while discarding the incoming
// change. Replay in a private bare repository that borrows only the objects.
// This also keeps the temporary merge result out of the user's object store.
func replayTree(ctx context.Context, before, tip, merged string) ([]byte, error) {
	out, err := historyGit(ctx, "rev-parse", "--path-format=absolute", "--git-path", "objects").Output()
	if err != nil {
		return nil, fmt.Errorf("locate Git objects: %w", err)
	}
	objects := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(objects) || strings.ContainsAny(objects, "\r\n") {
		return nil, errors.New("invalid Git object directory")
	}
	dir, err := os.MkdirTemp("", "sandman-replay-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"objects/info", "refs", "info"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			return nil, err
		}
	}
	for name, data := range map[string]string{
		"HEAD":                    "ref: refs/heads/replay\n",
		"objects/info/alternates": objects + "\n",
		"info/attributes":         "* !merge\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			return nil, err
		}
	}
	cmd := hostgit.CommandContext(ctx, dir, "merge-tree", "--write-tree", "--merge-base="+before, tip, merged)
	cmd.Env = append(cmd.Environ(), "GIT_DIR="+dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_CONFIG_COUNT=0", "GIT_NO_REPLACE_OBJECTS=1")
	return cmd.Output()
}
