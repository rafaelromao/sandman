# AFK exit regression baseline

The comparison for tracking issue #2774 is the last pre-week first-parent commit,
[`d7f3799fd8ccd47133327289057bf9df004252e7`](https://github.com/rafaelromao/sandman/commit/d7f3799fd8ccd47133327289057bf9df004252e7)
(2026-10-03). Introducing commit
[`622fcb6802369b5c1f09edb977c062007f050bf9`](https://github.com/rafaelromao/sandman/commit/622fcb6802369b5c1f09edb977c062007f050bf9)
(2026-10-06) added cumulative repair/launch reservations and tightened standalone
CI. Later quota hardening also turned counted polling into absolute expiry.
The canonical [state machine](../architecture/run-state-machine.md) describes
the restored current contract; the [waiting audit](waiting-state-machine-audit.md)
remains historical evidence.

| Area | Retained historical boundary | Removed restriction |
| --- | --- | --- |
| Implementation recovery | Three in-session lifecycle relaunches, entry excluded; fresh executor gets a fresh allowance; configured ordinary retries | Durable per-head/request repair exhaustion and entry-launch reservation; obsolete `lifecycle-budget.json` cannot veto execution |
| Reviewer recovery | Launch backoff starting at 10 seconds and doubling to a 10-minute cap, request/head advisory artifact claims, durable single decision publication; parent's configured request deadline | Cumulative three-launch gate, including unknown-head preparation failures; no new reviewer request-age cutoff |
| Parent review-request expiry | Configured deadline is a bound; current-head CI, a matching active review Run with a live daemon, or a live-daemon quota pause may keep the expired request waiting; eligible late current-head approval/actionable feedback can resolve it before terminal observation | Waiting indefinitely on the expired request alone; unanswered expiry without an active resolver now ends `REVIEW_REQUEST_EXPIRED` |
| Managed CI | Durable 30-minute hard deadline per current-head check execution; new head or verified rerun starts a new CI generation; same-execution observation/restart preserves its deadline | Cumulative remediation count as a launch prerequisite; expired prior execution forcing repeated repair of an actively resolving rerun |
| Standalone CI | 60 minutes and three fixes per current head within an invocation; same-head polling preserves both; new head or fresh invocation resets | 30-minute tightening and persisted standalone reservation ledgers |
| Implementation quota | Five hours of accumulated completed scheduled waits (validated provider reset or ten-minute fallback), final boundary probe, configured fresh-session ordinary retries | Absolute wall-clock expiry consuming downtime/capacity delay or preempting ordinary retries; sibling failure inherited solely from another quota owner |

Quota consumption is restored into both executor and scheduler. A validated
provider reset schedules implementation recovery; absent or untrusted evidence
uses ten-minute fallback. The scheduled duration is charged only after a
successful complete wait, capped by the remaining five-hour allowance; an
interrupted wait, capacity delay, or downtime consumes none. A continuation that
takes over another batch's quota wait probes once immediately, charging no
skipped wait and spending no ordinary retry; within the claiming batch the
durable due checkpoint is retained across restart or reconstructed from current
event evidence if absent. The recomputed exhaustion estimate is diagnostic; the
stable run-scoped quota schedule has no hard operation deadline. Missing/malformed/
unreadable accounting disables new quota waits but permits configured bounded
execution. The reviewer daemon keeps its separate daemon-wide schedule: the
review agent's trusted provider reset or ten-minute probes, and one probe after
a daemon restart.
Legacy estimate normalization preserves existing ownerless grace; discovery does
not renew it.

Other historical exits remain: ten review passes under the existing head/session
reset rules, authentication/authorization failures, unresolved conflicts,
verification failures, closed-without-merge PRs, invalid approval evidence, and
ordinary retry exhaustion. This is not a blanket removal of exit policies.

Retained hardening includes action-based dispatch, identity-valid CI/review waits,
current-request/current-head delegated approval, pending CLEAN requests remaining
waiting, capacity release, cumulative RunID duration, exclusive ownership and
atomic persistence, five-minute ownerless grace, durable publication recovery,
verified merged completion precedence, and explicit-abort fencing. Terminal
payloads strip active await/gate markers, preserving diagnostics as `external_gate`.
Review expiry is request-specific: stale CI, unrelated or terminal review Runs,
orphan Runs after daemon shutdown, stale quota pauses and unknown verdicts do not
extend the wait. A parked expiry from an earlier binary is revalidated on
observation rather than preserved as an indefinite hold.
