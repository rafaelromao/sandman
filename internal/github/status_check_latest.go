package github

import (
	"strings"
	"time"
)

// latestStatusChecks drops check runs that a later run of the same check has
// superseded, the way GitHub's own merge state does.
//
// A workflow that re-runs for one head (a PR-title check that fires on every
// edit, a concurrency group with cancel-in-progress) leaves each earlier
// attempt in statusCheckRollup next to the newest one. Those stale entries are
// usually CANCELLED, and folding them into the rollup makes a PR that GitHub
// reports as clean look failed. Entries are never reordered, and the result
// is never greener than the evidence:
//
//   - only a completed entry can be superseded, so a still-running one keeps
//     the rollup pending;
//   - only a CheckRun with both a workflow name and a check name takes part,
//     so a legacy StatusContext or an unnamed entry is always kept;
//   - an entry is superseded only when another entry of the same workflow and
//     check is provably newer (see statusCheckProvablyNewer); unproven order
//     keeps both.
func latestStatusChecks(checks []statusCheckRun) []statusCheckRun {
	if len(checks) < 2 {
		return checks
	}
	groups := make(map[string][]int, len(checks))
	for i, check := range checks {
		if key, ok := statusCheckIdentity(check); ok {
			groups[key] = append(groups[key], i)
		}
	}
	superseded := make(map[int]struct{})
	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		for _, older := range members {
			if !statusCheckCompleted(checks[older]) {
				continue
			}
			for _, newer := range members {
				if newer != older && statusCheckProvablyNewer(checks[newer], checks[older]) {
					superseded[older] = struct{}{}
					break
				}
			}
		}
	}
	if len(superseded) == 0 {
		return checks
	}
	latest := make([]statusCheckRun, 0, len(checks)-len(superseded))
	for i, check := range checks {
		if _, drop := superseded[i]; !drop {
			latest = append(latest, check)
		}
	}
	return latest
}

func statusCheckIdentity(check statusCheckRun) (string, bool) {
	workflow := strings.ToLower(strings.TrimSpace(check.WorkflowName))
	name := strings.ToLower(strings.TrimSpace(check.Name))
	if workflow == "" || name == "" {
		return "", false
	}
	return workflow + "\x00" + name, true
}

func statusCheckCompleted(check statusCheckRun) bool {
	return strings.EqualFold(strings.TrimSpace(check.Status), "COMPLETED")
}

// statusCheckProvablyNewer reports whether candidate was created after
// existing. Actions job ids grow with creation, and a queued replacement has
// one before it has a start time, so they decide first. A start time decides
// only when both entries have a real one: GitHub reports a check that has not
// started with the zero time. Anything else is unproven.
func statusCheckProvablyNewer(candidate, existing statusCheckRun) bool {
	candidateRepository, candidateJob, candidateLinked := managedActionsJobURLIdentity(candidate.DetailsURL)
	existingRepository, existingJob, existingLinked := managedActionsJobURLIdentity(existing.DetailsURL)
	if candidateLinked && existingLinked && strings.EqualFold(candidateRepository, existingRepository) &&
		candidateJob.JobID != existingJob.JobID {
		return candidateJob.JobID > existingJob.JobID
	}
	candidateStart, candidateStarted := statusCheckStartedAt(candidate)
	existingStart, existingStarted := statusCheckStartedAt(existing)
	return candidateStarted && existingStarted && candidateStart.After(existingStart)
}

func statusCheckStartedAt(check statusCheckRun) (time.Time, bool) {
	started, err := time.Parse(time.RFC3339, strings.TrimSpace(check.StartedAt))
	if err != nil || started.IsZero() || started.Year() <= 1 {
		return time.Time{}, false
	}
	return started, true
}
