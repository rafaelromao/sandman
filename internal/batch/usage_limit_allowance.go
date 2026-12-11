package batch

import (
	"fmt"
	"time"
)

const (
	usageLimitPollInterval         = 10 * time.Minute
	usageLimitRetryWindow          = 5 * time.Hour
	usageLimitProviderResetHorizon = 7 * 24 * time.Hour
)

// usageLimitAllowance owns the state and policy for implementation quota
// recovery. Its deadline is an exhaustion estimate, not an operation bound.
type usageLimitAllowance struct {
	probe bool
	// probeFirst is the claim a new continuation holds on a recovered quota
	// wait: its first attempt runs at once instead of honoring the recorded
	// schedule. The row driver consumes it before that attempt.
	probeFirst            bool
	waited                time.Duration
	deadline              time.Time
	providerReset         time.Time
	accountingUnavailable bool
}

type usageLimitAllowancePolicy struct {
	quotaWaitAllowed    bool
	sessionReuseAllowed bool
}

func restoreUsageLimitAllowance(evidence map[string]any) (usageLimitAllowance, error) {
	return (usageLimitAllowance{}).restore(evidence)
}

func (a usageLimitAllowance) restore(evidence map[string]any) (usageLimitAllowance, error) {
	waited, ok := quotaPollingWaited(evidence["usage_limit_waited_seconds"])
	if evidence == nil || !ok {
		return a.withoutAccounting(), fmt.Errorf("quota probe has no valid completed-poll accounting")
	}
	a.probe = true
	a.waited = max(a.waited, waited)
	if seconds, ok := lifecycleDeadlineSeconds(evidence["usage_limit_deadline_unix_seconds"]); ok {
		a.deadline = time.Unix(seconds, 0)
	}
	if seconds, ok := lifecycleDeadlineSeconds(evidence["usage_limit_provider_reset_unix_seconds"]); ok {
		a.providerReset = time.Unix(seconds, 0).UTC()
	}
	return a, nil
}

func (a usageLimitAllowance) restoreCheckpoint(evidence map[string]any, accountingUnavailable bool) (usageLimitAllowance, error) {
	if accountingUnavailable {
		a = a.withoutAccounting()
	}
	return a.restore(evidence)
}

func (a usageLimitAllowance) canWait() bool {
	return a.policy().quotaWaitAllowed
}

func (a usageLimitAllowance) probing() bool {
	return a.probe
}

func (a usageLimitAllowance) withProbe(probe bool) usageLimitAllowance {
	a.probe = probe
	return a
}

// withProbeFirst grants a recovered quota wait its probe-first attempt.
func (a usageLimitAllowance) withProbeFirst() usageLimitAllowance {
	a.probeFirst = a.probe
	return a
}

func (a usageLimitAllowance) probeFirstPending() bool {
	return a.probeFirst
}

// consumeProbeFirst spends the probe-first claim on the attempt about to run.
func (a usageLimitAllowance) consumeProbeFirst() usageLimitAllowance {
	a.probeFirst = false
	return a
}

func (a usageLimitAllowance) deadlineEstimate() time.Time {
	return a.deadline
}

func (a usageLimitAllowance) exhausted() bool {
	return a.waited >= usageLimitRetryWindow
}

func (a usageLimitAllowance) allowSessionReuse(requested bool) bool {
	return requested && a.policy().sessionReuseAllowed
}

func (a usageLimitAllowance) policy() usageLimitAllowancePolicy {
	accountingAvailable := !a.accountingUnavailable
	return usageLimitAllowancePolicy{
		quotaWaitAllowed:    accountingAvailable && a.waited >= 0 && !a.exhausted(),
		sessionReuseAllowed: accountingAvailable,
	}
}

func (a usageLimitAllowance) withoutAccounting() usageLimitAllowance {
	a.accountingUnavailable = true
	return a
}

func (a usageLimitAllowance) accountingUnavailableForCheckpoint() bool {
	return a.accountingUnavailable
}

func (a usageLimitAllowance) withDeadline(now time.Time) usageLimitAllowance {
	remaining := max(0, usageLimitRetryWindow-a.waited)
	a.deadline = now.Add(remaining)
	return a
}

func (a usageLimitAllowance) startProbe(now time.Time) usageLimitAllowance {
	a.probe = true
	return a.withDeadline(now)
}

func (a usageLimitAllowance) continueProbe(deadline time.Time) usageLimitAllowance {
	a.probe = true
	a.deadline = deadline
	return a
}

func (a usageLimitAllowance) withProviderReset(reset time.Time) usageLimitAllowance {
	a.providerReset = reset.UTC()
	return a
}

func (a usageLimitAllowance) nextWait(now time.Time) time.Duration {
	remaining := max(0, usageLimitRetryWindow-a.waited)
	if remaining == 0 {
		return 0
	}
	wait := usageLimitPollInterval
	if a.providerReset.After(now) && a.providerReset.Sub(now) <= usageLimitProviderResetHorizon {
		wait = a.providerReset.Sub(now)
	}
	return min(wait, remaining)
}

func (a usageLimitAllowance) clear() usageLimitAllowance {
	return usageLimitAllowance{}
}

// completedWait accrues the scheduled wait only after it returns successfully.
// The elapsed time between scheduling and re-entry is not charged.
func (a usageLimitAllowance) completedWait(interval time.Duration) usageLimitAllowance {
	if interval <= 0 || a.waited >= usageLimitRetryWindow {
		return a
	}
	if a.waited < 0 {
		a.waited = 0
	}
	if interval >= usageLimitRetryWindow-a.waited {
		a.waited = usageLimitRetryWindow
	} else {
		a.waited += interval
	}
	return a
}

func (a usageLimitAllowance) persistedEvidence() map[string]any {
	evidence := map[string]any{
		"usage_limit_waited_seconds": int(a.waited / time.Second),
	}
	if !a.deadline.IsZero() {
		evidence["usage_limit_deadline_unix_seconds"] = a.deadline.Unix()
	}
	if !a.providerReset.IsZero() {
		evidence["usage_limit_provider_reset_unix_seconds"] = a.providerReset.Unix()
	}
	return evidence
}

func (a usageLimitAllowance) quotaReadyEvidence() map[string]any {
	evidence := a.persistedEvidence()
	evidence["usage_limit_probe"] = a.probe
	return evidence
}

func quotaPollingWaited(value any) (time.Duration, bool) {
	var seconds int64
	switch typed := value.(type) {
	case int:
		seconds = int64(typed)
	case int64:
		seconds = typed
	case float64:
		if typed < 0 || typed > float64(usageLimitRetryWindow/time.Second) || typed != float64(int64(typed)) {
			return 0, false
		}
		seconds = int64(typed)
	default:
		return 0, false
	}
	if seconds < 0 || seconds > int64(usageLimitRetryWindow/time.Second) {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}
