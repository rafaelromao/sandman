// Package opencode owns the small set of helpers that the opencode CLI
// requires across multiple consumers in the Sandman codebase. Today the
// package is a single package-level seam, VersionProbe, used by:
//   - internal/cmd/opencode_version.go: the run/review mismatch warning.
//   - internal/scaffold/scaffolder.go: the host-current version picker
//     during sandman init.
//
// Both consumers want the same probe (opencode --version), and the
// package exists so neither consumer needs to import the other (cmd
// already imports scaffold, so a cmd import from scaffold would
// create a cycle). Mirrors the role of internal/atomicfs and
// internal/paths: a tiny utility package shared across the rest of the
// repo.
package opencode

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/hostprobe"
)

// versionProbeTimeout bounds one host `opencode --version` probe. A
// healthy host answers in well under a second (about 0.7 s cold and
// 0.3 s warm on a developer laptop), so five seconds leaves room for a
// cold cache on a slow host while capping how long a hung binary can
// delay `sandman run`, `sandman review` and `sandman init`, which all
// probe synchronously before doing any work.
const versionProbeTimeout = 5 * time.Second

// versionProbeWaitDelay bounds pipe draining after the probe exits or its
// process group is killed; the shared probe boundary owns it.
const versionProbeWaitDelay = hostprobe.WaitDelay

// VersionProbe shells `opencode --version` and returns a validated,
// normalized version. Production wires the bounded host probe at
// package init time; tests inject a stub via the package-level var.
// Returning (empty, err) is the documented "host has no usable opencode
// binary" signal — callers should not warn in that case. A probe that
// does not finish within five seconds, or that the operator interrupts,
// returns that signal too.
//
// An operator signal that arrives during the probe is re-delivered once
// the probe's process group is gone. A caller that registered its own
// handler before probing therefore receives that signal twice.
//
// Both bare V1 output and the named `opencode v2.1.2` format are
// recognized. The executable name must never become an npm version.
var VersionProbe = func() (string, error) {
	return probeVersionWithin(versionProbeTimeout)
}

// probeVersionWithin runs `opencode --version` through the shared host-probe
// boundary, which owns the process group, the deadline, pipe draining and
// operator-signal handling, and parses what it printed.
func probeVersionWithin(timeout time.Duration) (string, error) {
	out, err := hostprobe.Output(timeout, "opencode", "--version")
	if err != nil {
		return "", err
	}
	fields := strings.Fields(versionPrefix.ReplaceAllString(strings.TrimSpace(string(out)), ""))
	if len(fields) == 0 {
		return "", fmt.Errorf("opencode --version returned no version")
	}
	version := strings.TrimPrefix(fields[0], "v")
	if !versionPattern.MatchString(version) {
		return "", fmt.Errorf("opencode --version returned an invalid version")
	}
	return version, nil
}

const versionNumber = `(0|[1-9][0-9]*)`
const prereleaseIdentifier = `(` + versionNumber + `|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)`

var versionPattern = regexp.MustCompile(`^` + versionNumber + `\.` + versionNumber + `\.` + versionNumber +
	`(-` + prereleaseIdentifier + `(\.` + prereleaseIdentifier + `)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
var versionPrefix = regexp.MustCompile(`^opencode\s+`)
