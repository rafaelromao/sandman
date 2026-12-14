---
name: sandman-review-cycle
description: "Runs one standalone in-memory review cycle after a pull request is published: wait for CI, deliver a guarded review request, observe request-scoped feedback, apply fixes, and repeat until approval or a structured terminal diagnostic."
---

# Review Cycle

Remain AFK throughout the cycle: apply owned fixes and continue or record a
structured diagnostic without requesting operator input.

## Select the review path

Resolve the review command from the caller, then the repository configuration,
then the default in the context table below. An explicitly supplied empty or
whitespace-only value is a real selection, not a missing value.

**Empty command:** follow [Blind cycle](blind-cycle.md) in full instead of the
delegated workflow below. Load `sandman-blind-review` for each round. Its fresh
subagent is the reviewer; never review the change in this implementor session.

**Configured command:** follow the delegated workflow below unchanged. Its
trigger, deadline, observation and clarification rules apply only to that path.
For example, `/sandman review` explicitly selects the review daemon.

## Hard rules

1. **You must NOT review the PR yourself in this session.**
   Your only job is to delegate through `sandman-review-request`, then wait for the review agent's feedback and act on it. Under no circumstances should you read the diff and provide your own review comments.

2. **You must NOT finish on ambiguous feedback.** If the reviewer's intent cannot be reduced to a concrete, actionable code change, do not guess, do not change code, and do not stop the loop. Post a new PR comment that begins with `$review_command` plus a freeform request asking the reviewer to clarify the intended actionable change, then continue polling. The loop only ends on approval (formal case A or informal case C), an explicit skill-defined irrecoverable stop condition, or max passes reached — never on ambiguity.

3. **You must NOT finish before the review timeout or max attempts when no feedback has been provided.** If `reviewDecision` is still `REVIEW_REQUIRED` (or absent), no reviews exist yet, no inline file comments exist, and only boilerplate setup comments are present, keep polling. Do not declare done or stop the loop. The only acceptable reasons to exit early are: approval (formal case A or informal case C), an explicit skill-defined irrecoverable stop condition, or 10 passes reached.

4. **You must NOT exit the polling loop on a `0/0` count of (formal reviews, inline comments) when the top-level PR conversation has a new non-trigger comment.** A reviewer who only posts a top-level PR conversation comment (no formal review event, no inline file comments) is still a real reviewer response. Re-classify the state, run the self-check (Step 4), and continue polling — do not give up.

5. **You must NOT request another review while a previous review request is still waiting for a response AND the PR head SHA has not changed.** Only post `$review_command` again after either: (a) the reviewer has responded to the previous request, OR (b) a new commit has landed on the PR branch (head SHA changed), and the read-only trigger guard permits delivery. If the SHA changed and a trusted prior request proves which trigger is stale, re-request regardless of feedback state. If SHA is unchanged but a response arrived, act on it before re-requesting.

6. **You must NOT request another review before the previous one has produced a response, UNLESS a new commit has landed.** Every iteration that would post a new `$review_command` trigger must first check whether the head SHA has changed since the last request and run the read-only trigger guard. If SHA changed, treat the matching trusted prior request as consumed and allow re-requesting. If SHA is unchanged, only re-request after a response has arrived.

7. **You must NOT request review until CI is green.** If CI is still pending, keep polling within the standalone budget. If CI is failing, keep working through Step 2's bounded remediation loop. Do not post `$review_command` yet.

8. **You must NOT give up on a `CHANGES_REQUESTED` review when the reviewer's request maps to the open work item's acceptance criteria.** When the reviewer flags a requirement that comes from the work-item context or its acceptance criteria (the same criteria the implementor agent was asked to satisfy), you have exactly two acceptable paths:
   - **Implement the requested change.** Read the work-item context and its acceptance criteria, confirm the reviewer's interpretation is consistent with them, then make the change, commit, push, and re-request review.
   - **Convince the reviewer the requirement is out of scope.** Post a PR comment that quotes the work item's acceptance criteria verbatim, explains why the requested change falls outside the stated scope, and asks the reviewer to either accept the narrowed scope or correct the implementor's interpretation. Then **wait for the reviewer's explicit agreement** before considering the `CHANGES_REQUESTED` resolved. If the reviewer reaffirms the change is required, you must implement it on the next pass — you cannot keep asserting your own interpretation against theirs.

   It is NEVER acceptable to assert "this is out of scope" unilaterally and exit the loop with a `CHANGES_REQUESTED` still pending. If max passes are reached with the deadlock unresolved, exit the loop with a clearly-documented `CHANGES_REQUESTED_UNRESOLVED` reason in `.sandman/task.md` and the run log so the failure and next executable action are durable — do not silently terminate as if the work were complete.

9. **Any PR comment intended to be read by the reviewer MUST start with the review command.** A comment that does not begin with the review command is treated as boilerplate by the daemon and ignored — it does not reach the reviewer and does not advance the loop. Concretely:
    - When posting the trigger comment (Step 4), the body must be exactly the review command on its own (e.g. via the platform's "post change-request comment" CLI, passing the change-request identifier and the review-command body).
    - When posting a clarification request, a follow-up after a stalled poll, or any other reviewer-facing message, the body must begin with the review command and may include additional freeform text afterwards (e.g. the review command followed by `— please clarify which file you mean`). The leading review-command substring is what the daemon's trigger filter matches on; the trailing freeform text is read by the reviewer but ignored by the trigger filter.
    - When posting the bot's own review-body, do NOT prefix it with the review command. The review-body is the substance the reviewer writes back to you — prefixing it would cause the daemon to mis-classify the body as a duplicate trigger on the next tick and drop the actual review content.

10. **You must NOT dismiss a review-shaped response based on who posted it, and you must NOT investigate how the reviewer is hosted.** Any comment that arrives after your review request and contains review content — a summary, findings, an approval, change requests, or substantive feedback on the diff — is a valid reviewer response. Accept it, classify it per Step 6, and act on it. Do not filter it out because the author shares your GitHub login, because `viewerDidAuthor` is true, or because you cannot identify a separate reviewer account. Do not inspect `.github/workflows/`, branch protection rules, collaborator lists, or any repository configuration to determine who will respond to the review request — the reviewer may be a local process, a CI action, a bot, a separate user, or the same operator under the same credentials. The skill does not assume any of these, and neither should you.

## Workflow

### Prerequisites

- `gh` CLI authenticated with repo access
- PR is already open, branch is pushed
- Working directory at the repo root

### Resolve the review context

This skill is shared by every repository on the machine, so it carries no
repository values. Resolve them once, before the first pass, and keep them for
the whole cycle. For each value, use the first source that provides it, such
as a value supplied by the caller (the composing `sandman-run` workflow):

| Value | Sources, in order |
|---|---|
| Review command | the caller → `review_command` in `.sandman/config.yaml` → empty (blind review) |
| Review timeout | the caller → `review_timeout` in `.sandman/config.yaml`, in seconds → 1800 seconds |
| Base branch | the caller → the pull request's base → `git.base_branch` in `.sandman/config.yaml` → the repository's default branch |
| Current branch | the caller → the checked-out branch, which is the pull request's branch |

Read the live pull request's base and head branches with the platform CLI;
confirm the checkout is its implementation branch before any mutation.

The review command is the trigger the repository's reviewer answers. Every
reviewer-facing comment begins with it, verbatim; never abbreviate it or
replace it with another command. Write it inside single quotes, replacing each
`'` in it with `'\''`, and always pass `"$review_command"` as one argument.
Commit and push every fix on the current branch; back-merge merges
`origin/$base_branch` into it. Confirm `git branch --show-current` equals `$current_branch` before committing or pushing. Never switch to another branch.

The helper scripts ship with this skill. Use `SANDMAN_SKILL_ROOT` when it is
set; otherwise use the repository's `.agents/skills/sandman`, then
`~/.agents/skills/sandman`, whichever contains the helpers.

Every later block that uses these values starts with a guard that stops when
one is missing. If your shell does not keep variables between commands, run
this block again, with the same values, before each of those blocks:

```bash
repo='<owner/repo>'
pr_number='<pull request number>'
record() { printf '%s\n' "$*" >&2; exit 1; }
review_command='<resolved review command>'
review_timeout='<resolved review timeout in seconds>'
base_branch='<resolved base branch>'
current_branch='<resolved current branch>'
skill_root=${SANDMAN_SKILL_ROOT:-}
if [ -z "$skill_root" ]; then
  for candidate in "$(git rev-parse --show-toplevel 2>/dev/null)/.agents/skills/sandman" "${HOME}/.agents/skills/sandman"; do
    if [ -f "$candidate/review-request/review-request-v1.sh" ]; then
      skill_root=$candidate
      break
    fi
  done
fi
[ -n "$skill_root" ] || { echo REVIEW_HELPERS_MISSING; exit 1; }
```

### State tracked across passes

   - The current head SHA, confirmed request envelope, addressed comment IDs, pass count, CI allowance, and poll deadline live in memory for this standalone session.
   - A fresh standalone invocation reconstructs its starting point from the live pull request. It does not read, trust, create, or update managed lifecycle files or prior cycle artifacts.
   - Disposable process transport may carry one request between the request-delivery capability and the portable observer, but it is not restartable state and is removed before the session ends.

```bash
cycle_tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/sandman-review-cycle.XXXXXX") || exit 1
cycle_request_file="$cycle_tmp_dir/request.json"
cycle_head_file="$cycle_tmp_dir/head.sha"
cycle_addressed_file="$cycle_tmp_dir/addressed-comments"
trap 'rm -rf "$cycle_tmp_dir"' EXIT HUP INT TERM
```

### Iteration loop (max 10 passes)

#### Step 1: Get current PR state

```bash
pr_data=$(gh pr view "$pr_number" --repo "$repo" --json headRefOid,comments,reviewDecision,mergeStateStatus)
mergeStateStatus=$(echo "$pr_data" | jq -r '.mergeStateStatus')
headRefOid=$(echo "$pr_data" | jq -r '.headRefOid')
head_sha="$headRefOid"
reviewDecision=$(echo "$pr_data" | jq -r '.reviewDecision')
comments=$(echo "$pr_data" | jq -r '.comments')
```

#### Step 2: Wait for CI to pass

Standalone CI has a 60-minute budget per PR head SHA and at most 3 fix-and-push attempts for the current head within this invocation. After that window or those attempts are exhausted, record `CI_TIMEOUT` or `CI_FAILURE_UNRESOLVED` in `.sandman/task.md` and the run log with the exact failure and next executable action, then leave the PR open for the next standalone session. A fresh standalone invocation receives its own allowance; obsolete persisted CI repair-budget files do not authorize or prevent execution. Review-request deadlines remain independent.

Standalone runs keep the CI window and fix count in the current invocation.
Re-observing the same head preserves both; a changed head starts a new window and
counter. Confirm the live head before polling. Existing review-request artifacts
retain their separate identity and deadline rules.

```bash
ci_budget_head=""
ci_deadline=0
ci_fix_attempts=0
load_ci_budget() {
  local fetched_head
  fetched_head=$(gh pr view "$pr_number" --repo "$repo" --json headRefOid --jq .headRefOid) || return 1
  [[ "$fetched_head" =~ ^[0-9a-fA-F]{40}$ ]] || return 1
  if [ "$ci_budget_head" != "$fetched_head" ]; then
    ci_budget_head="$fetched_head"
    ci_deadline=$(( $(date +%s) + 3600 ))
    ci_fix_attempts=0
  fi
  head_sha="$fetched_head"
}
check_ci_deadline() {
  if [ "$(date +%s)" -ge "$ci_deadline" ]; then
    echo CI_TIMEOUT
    return 1
  fi
}
reserve_ci_fix() {
  if [ "$ci_fix_attempts" -ge 3 ]; then
    echo CI_FAILURE_UNRESOLVED
    return 1
  fi
  ci_fix_attempts=$((ci_fix_attempts + 1))
}
load_ci_budget || { echo CI_STATE_ERROR; exit 1; }
```

Before each CI poll, compare the current time with `ci_deadline`. On a failed check, if `ci_fix_attempts` is already 3, record `CI_FAILURE_UNRESOLVED` and exit the review attempt; otherwise increment `ci_fix_attempts` before applying the fix and pushing. When the deadline is reached, record `CI_TIMEOUT` and exit the review attempt. A new head SHA starts a fresh deadline and counter.

> **Prerequisite**: `gh` ≥ 2.0 (released 2021) for `gh pr checks --json ... --jq`. Verify with `gh --version | awk '{print $1, $3}'` before relying on the loop. On older `gh` the `--json` flag is unknown; fall back to plain `gh pr checks "$pr_number" --repo "$repo"` and parse the first column instead.

Before polling, if `mergeStateStatus` is `DIRTY` or `CONFLICTING`, load
`sandman-back-merge` with `$base_branch`, resolve the conflicts, and push.
After a successful back-merge, refresh the live PR state and restart Step 1.
A `BEHIND` pull request is left to finish its CI and any unanswered request.
`REVIEW_BACK_MERGE_REQUIRED` from a request block then means the base must be
merged before this head can be reviewed. It is not a stop condition:
back-merge, push, and restart Step 1.
If conflicts remain, record `REVIEW_CONFLICT_UNRESOLVED` and stop the cycle.
A skill load is an agent action, not a shell command.

```bash
# gh pr checks --json returns state values in uppercase:
#   SUCCESS, FAILURE, PENDING, IN_PROGRESS, QUEUED, NEUTRAL,
#   CANCELLED, TIMED_OUT, ACTION_REQUIRED, STARTUP_FAILURE, STALE, SKIPPED.
# We classify each state into "fail", "pending", or "pass" and loop until
# no "pending" remains (with "fail" taking priority).
while true; do
  load_ci_budget || { echo CI_STATE_ERROR; exit 1; }
  check_ci_deadline || exit 1
  states=$(gh pr checks "$pr_number" --repo "$repo" --json name,state \
    --jq '.[] | select(.state != "SKIPPED") | .state' 2>/dev/null)
  if [ -z "$states" ]; then sleep 20; continue; fi
  # Fail: read logs, fix, push, then continue waiting for the new CI run.
  if echo "$states" | grep -qE '^(FAILURE|STARTUP_FAILURE|TIMED_OUT|ACTION_REQUIRED|CANCELLED)$'; then
    reserve_ci_fix || { echo CI_FAILURE_UNRESOLVED; exit 1; }
    echo "CI failed:"; gh pr checks "$pr_number" --repo "$repo"
    # Inspect only failed checks attached to this PR, not the latest repo run.
    failed_checks=$(gh pr checks "$pr_number" --repo "$repo" --json name,bucket,link) || record CI_STATE_ERROR
    printf '%s\n' "$failed_checks" | jq -r '.[] | select(.bucket == "fail") | .link' |
      while IFS= read -r check_link; do
        run_id=$(printf '%s\n' "$check_link" | sed -n 's|.*/actions/runs/\([0-9][0-9]*\).*|\1|p')
        if [ -n "$run_id" ]; then
          gh run view "$run_id" --repo "$repo" --log-failed || exit 1
        else
          printf 'Inspect external check: %s\n' "$check_link"
        fi
      done || record CI_LOG_LOOKUP_FAILED
    # If the failure looks like base-branch drift, use sandman-back-merge to pull in fixes before retrying.
    # This can recover fixes that landed after the task started.
    # Fix it. Read relevant source files, make minimal changes.
    git add -A && git commit -m "fix: resolve CI failure on $pr_number" && git push
    # After pushing, the old CI run is irrelevant.
    # Continue to wait for the NEW CI run triggered by the push.
    continue
  fi
  # Pending: standalone use keeps waiting here.
  if echo "$states" | grep -qE '^(PENDING|IN_PROGRESS|QUEUED)$'; then
    sleep 20; continue
  fi
  if echo "$states" | grep -qE '^STALE$'; then
    sleep 20
    continue
  fi
  # All remaining states are terminal non-fail (SUCCESS, NEUTRAL).
  break
done
```

On CI failure, `continue` the polling loop to wait for the newly-triggered CI run after pushing the fix — not `exit 1`, which would fall through to posting a review on a broken PR. If `mergeStateStatus` is `DIRTY`/`CONFLICTING` (the PR has merge conflicts), CI cannot run at all: Step 2 detects that upfront and delegates to `sandman-back-merge` to resolve the conflict before waiting for CI. This prevents the agent from spinning forever on empty check results or declaring the PR "requires manual resolution."

#### Step 3: Check if SHA changed (stale request check)

Before using `$cycle_head_file`, validate the confirmed request pair. The request envelope is the authoritative identity record; the head-SHA sidecar is only a derived compatibility record for stale-approval rules:

```bash
 request_file="$cycle_request_file"
 head_file="$cycle_head_file"
if [ -e "$request_file" ] || [ -e "$head_file" ]; then
  [ -f "$request_file" ] && [ -f "$head_file" ] || record REVIEW_TIMEOUT_STATE_ERROR
  jq -e --arg repository "$repo" --argjson pull_request "$pr_number" '
    .protocol == "review-wait/v1" and
    .repository == $repository and .pull_request == $pull_request and
    (.head_sha | type == "string" and length > 0) and
    (.trigger_id | type == "string" and length > 0) and
    (.trigger_created_at | type == "string" and length > 0) and
    (.confirmed_at | type == "string" and length > 0) and
    (.started_at | type == "string" and length > 0) and
    (.deadline_at | type == "string" and length > 0) and
    (.effective_timeout_seconds | type == "number" and floor == . and . > 0) and
    (.deadline_unix_seconds == ((.started_unix_seconds // (.deadline_unix_seconds - .effective_timeout_seconds)) + .effective_timeout_seconds)) and
    ((.started_unix_seconds // (.deadline_unix_seconds - .effective_timeout_seconds)) >= 0)
  ' "$request_file" >/dev/null 2>&1 || record REVIEW_TIMEOUT_STATE_ERROR
  persisted_head_sha=$(jq -er '.head_sha' "$request_file") || record REVIEW_TIMEOUT_STATE_ERROR
  recorded_head_sha=$(tr -d '\r\n' <"$head_file") || record REVIEW_TIMEOUT_STATE_ERROR
  [ "$persisted_head_sha" = "$recorded_head_sha" ] || record REVIEW_TIMEOUT_STATE_ERROR
fi
```

If either artifact is missing, malformed, or mismatched, fail closed. Do not
silently repair it by posting another trigger or by calculating a new deadline.
Only a fully trusted pair may be re-entered.

Read the trusted `$cycle_head_file` if it exists and compare it
against the current head SHA from Step 1. If neither request artifact exists,
this is the first request and no deadline exists yet.

- **SHA changed** (new commit landed since last request): mark all previous review state stale. Delete `$cycle_addressed_file` if it exists, because inline comment IDs from the old commit are no longer relevant. A fresh review request is always permitted. The pass counter resets to 0 — a new commit is a new review cycle on a new diff, and any exhausted 10-pass budget against the prior SHA does not apply. **All prior approvals are stale** for the purposes of Step 6 Case C — the new SHA requires a fresh APPROVED comment (formal or informal) against the new diff, not a re-application of an approval that was issued against the prior SHA. This is the symmetric counterpart of the pass-counter reset: if the budget must reset, the approval window must reset too.
- **SHA unchanged**: apply the "previous request still pending" logic before posting again.

#### Step 4: Delegate review to the PR Review Agent (trigger post)

If SHA changed since the last trusted request, the matching request is stale and
may be re-requested after the trigger guard permits delivery. If SHA is
unchanged, skip this step if no review response has arrived yet.
The existing "always allow re-requesting" rule still applies when that trusted
identity matches the newest trigger and proves the prior head is stale.

Only post `$review_command` after CI has reached a green terminal state in Step 2.

Before every command-prefixed post, run the read-only trigger guard immediately
before the post. This includes the Step 5 reviewer clarification/follow-up and
the primary request in this step. The guard re-queries the current PR
head, finds the newest `$review_command` trigger by strictly normalized
server timestamps, and checks the response surfaces after that trigger. It does
not trust a local record as a substitute for the remote pull-request state.

The guard either permits delivery, refuses because the newest request is still
unanswered, or refuses because the remote evidence is uncertain. An unanswered
newest trigger is refused even when the local request record is absent. Missing,
malformed, incomplete, or ambiguously ordered remote evidence also refuses
delivery. A trusted prior request may use the existing stale-head exception
only when it proves that the newest unanswered trigger belongs to an older head.

The guard is read-only. On either refusal, record the delivery reason
and stop before posting. This is a retryable request-delivery refusal: do not
change the active review wait, terminal review result, or terminal gate state,
and do not silently repair the uncertainty by posting another trigger. Leave
any existing recorded request details unchanged.

Define the shared guard call once and use it before every command-prefixed
post:

```bash
: "${review_command:?resolve the review context first}" "${skill_root:?resolve the review context first}"
request_file="$cycle_request_file"

check_review_trigger_delivery() {
  if [ -f "$request_file" ]; then
    sh "$skill_root/pr-review/review-trigger-guard-v1.sh" \
      --repository "$repo" \
      --pull-request "$pr_number" \
      --head-sha "$head_sha" \
      --trigger-prefix "$review_command" \
      --request-file "$request_file"
  else
    sh "$skill_root/pr-review/review-trigger-guard-v1.sh" \
      --repository "$repo" \
      --pull-request "$pr_number" \
      --head-sha "$head_sha" \
      --trigger-prefix "$review_command"
  fi
}

require_review_trigger_delivery() {
  guard_reason=REVIEW_TRIGGER_GUARD_UNCERTAIN
  guard_result=$(check_review_trigger_delivery) || return 1
  guard_decision=$(printf '%s' "$guard_result" | jq -er '
    if .protocol == "review-trigger/v1" and
       (.decision | IN("allow", "block", "uncertain"))
    then .decision
    else error("invalid trigger guard result")
    end
  ') || return 1
  guard_reason=$(printf '%s' "$guard_result" | jq -er '.reason | strings | select(length > 0)') || return 1
  # "unanswered-trigger" and uncertainty are delivery refusals; do not write terminal lifecycle state.
  case "$guard_decision" in
    allow) return 0 ;;
    block|uncertain) return 1 ;;
    *) return 1 ;;
  esac
}

require_review_trigger_delivery || record REVIEW_TRIGGER_GUARD_BLOCKED "$guard_reason"
```

The post result is not a request until the trigger is confirmed against the
current PR head. The delegated helper returns a `review-request/v1` envelope.
Re-read the PR comments and capture the exact server
`createdAt` for the returned comment ID:

```bash
: "${review_command:?resolve the review context first}" "${skill_root:?resolve the review context first}"
request_result=$(sh "$skill_root/review-request/review-request-v1.sh" \
  --repository "$repo" --pull-request "$pr_number" --head-sha "$head_sha" \
  --trigger-prefix "$review_command" --request-file "$request_file") || {
  [ "$(printf '%s' "$request_result" | jq -r '.reason? // ""')" != "back-merge-required" ] ||
    record REVIEW_BACK_MERGE_REQUIRED
  record REVIEW_TIMEOUT_STATE_ERROR
}
trigger_url=$(printf '%s' "$request_result" | jq -er '.comment_url') || record REVIEW_TIMEOUT_STATE_ERROR
trigger_id="$trigger_url"
trigger_created_at=$(gh pr view "$pr_number" --repo "$repo" --json headRefOid,comments |
  jq -er --arg head "$head_sha" --arg trigger_url "$trigger_url" --arg prefix "$review_command" '
    def valid_timestamp:
      if type != "string" or (test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]{1,9})?Z$") | not) then false
      else capture("^(?<base>[0-9]{4}-[0-9]{2}-[0-9]{2})(?<time>T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\\.(?<fraction>[0-9]{1,9}))?Z$") as $parts |
        (try (($parts.base + $parts.time + "Z") | fromdateiso8601) catch null) != null
      end;
    select(.headRefOid == $head) |
    first(.comments[] | select((.url // "") == $trigger_url) |
      select((.body // "") | startswith($prefix)) |
      select((.createdAt // "") | valid_timestamp) | .createdAt)
  ') || record REVIEW_TIMEOUT_STATE_ERROR
```

Only after this confirmation, atomically write the request envelope used by the
versioned wait. The caller supplies the absolute deadline and polling plan;
the compatibility form below materializes those fields from the already
resolved effective timeout. It does not choose defaults, minimums, or a
pull-request-wide budget:

```bash
: "${review_command:?resolve the review context first}" "${review_timeout:?resolve the review context first}"
request_started_unix=$(date +%s) || record REVIEW_TIMEOUT_STATE_ERROR
request_deadline_unix=$((request_started_unix + review_timeout))
request_started_at=$(date -u +%Y-%m-%dT%H:%M:%SZ) || record REVIEW_TIMEOUT_STATE_ERROR
 request_file="$cycle_request_file"
mkdir -p "${request_file%/*}" || record REVIEW_TIMEOUT_STATE_ERROR
request_tmp=$(mktemp "${request_file}.tmp.XXXXXX") || record REVIEW_TIMEOUT_STATE_ERROR
jq -n \
  --arg repository "$repo" \
  --arg head_sha "$head_sha" \
  --arg trigger_id "$trigger_id" \
  --arg trigger_prefix "$review_command" \
  --arg trigger_created_at "$trigger_created_at" \
  --arg confirmed_at "$request_started_at" \
  --arg started_at "$request_started_at" \
  --arg deadline_at "unix:$request_deadline_unix" \
  --argjson pull_request "$pr_number" \
  --argjson started_unix_seconds "$request_started_unix" \
  --argjson deadline_unix_seconds "$request_deadline_unix" \
  --argjson effective_timeout_seconds "$review_timeout" \
  --argjson poll_plan '[120,60,60,30]' \
  '{protocol:"review-wait/v1",repository:$repository,pull_request:$pull_request,
    head_sha:$head_sha,trigger_id:$trigger_id,trigger_prefix:$trigger_prefix,
    trigger_created_at:$trigger_created_at,confirmed_at:$confirmed_at,
    started_unix_seconds:$started_unix_seconds,
    started_at:$started_at,deadline_at:$deadline_at,
    deadline_unix_seconds:$deadline_unix_seconds,
    effective_timeout_seconds:$effective_timeout_seconds,poll_plan:$poll_plan}' \
  >"$request_tmp" && mv -f "$request_tmp" "$request_file" || {
    rm -f "$request_tmp"
    record REVIEW_TIMEOUT_STATE_ERROR
  }
 head_tmp=$(mktemp "${cycle_head_file}.tmp.XXXXXX") || record REVIEW_TIMEOUT_STATE_ERROR
 printf '%s\n' "$head_sha" >"$head_tmp" && mv -f "$head_tmp" "$cycle_head_file" || {
  rm -f "$head_tmp"
  record REVIEW_TIMEOUT_STATE_ERROR
}
```

The request envelope is the atomic request record. The atomic head-SHA sidecar
remains available to the existing stale-approval rules and subsequent passes,
but a failure to persist either artifact is a state error. A later continuation
must fail closed on that pair rather than silently reposting or resetting.

#### Step 5: Wait for this confirmed request (versioned coordinator)

The effective `REVIEW_TIMEOUT` value is `$review_timeout`, the integer number of
seconds resolved in "Resolve the review context": the caller's value, then
`review_timeout` in `.sandman/config.yaml`, then the default of
**1800 seconds**. It is never a value stored in this shared skill.
The request envelope fixes that value, its
absolute deadline, and the existing polling plan for one confirmed trigger.
Retries and continuations invoke the same request again; they do not create a
new deadline. A later confirmed trigger replaces the request envelope and is a
new request, even when the pull request and head are unchanged.

### Observe the confirmed request

After a review request is confirmed against the current pull-request head,
invoke the installed coordinator exactly once for this standalone wait. It is a portable
POSIX-shell entry point shipped with the shared skill, so it works in a
worktree and in a container where the skill is visible at `/.agents`; it does
not require a host `sandman` binary:

```bash
: "${skill_root:?resolve the review context first}"
wait_result=$(sh "$skill_root/pr-review/review-wait-v1.sh" \
  --request-file "$request_file" --json) || record REVIEW_TIMEOUT_STATE_ERROR
wait_state=$(printf '%s' "$wait_result" | jq -r '.state // "unavailable"')
wait_reason=$(printf '%s' "$wait_result" | jq -r '.reason // "unknown"')
```

The result is one structured request-scoped envelope. `responded` means that
raw evidence is available for the existing Step 6 classifier and that the
request-scoped classification is present; it does not mean approval. The raw
evidence includes the complete top-level, formal-review, and inline-comment
snapshot plus `top`, `reviews`, and `inline` counters. The additive
`classification` object is the only decision input: it records the confirmed
request identity, the current head, the active-to-next-trigger window, filtered
source arrays, canonical event timestamps, head status, and formal precedence.
Its `boundary_evidence` section carries the same request identity, deadline,
and source timestamps for an exact-deadline decision.
Handle the transport state before classification:

- `responded`: validate `classification.protocol == "review-classification/v1"`,
  then read its request-scoped sources and
  continue to Step 6 without adding response formats or author filters. The
  raw snapshot is audit evidence only; if classification is missing or
  malformed, fail closed as `unavailable`.
- A continuation of the same persisted `timed_out` request performs one
  approval-only re-observation. It keeps the original trigger, head, deadline,
  and polling history; it does not restart the polling plan or post a trigger.
  Only request-scoped approval can be returned this way. If no eligible
  approval is found, the result remains `timed_out`; later retries replay that
  result rather than repeatedly reopening the observer.
- `pending`: no eligible response was observed and the request remains active;
  re-enter this same request, never post a duplicate trigger. A result whose
  classification has `request_state == "superseded"` is transported as
  `responded` even when its response counts are zero, so the later trigger can
  be handed off without extending the older request.
- `timed_out`: after the same-request approval-only re-observation finds no
  eligible approval, record `REVIEW_TIMEOUT` with the request identity,
  configured budget, deadline, `elapsed_seconds`, counters, and next executable
  action. Do not restart polling or create a replacement request solely because
  the deadline elapsed.
- `unavailable`: record the structured reason and fail closed. Do not approve,
  reset the deadline, or post another trigger to recover it.

These standalone diagnostics remain in the caller's in-memory session context;
do not translate them into managed runtime events or terminal state.

The coordinator preserves the existing `120, 60, 60, then 30` poll plan and
observed-response fast path as data. It owns the polling control and deadline
boundary for this request; the skill no longer tracks cumulative sleep or
open-codes the three GitHub response calls. A new request starts a fresh plan;
ordinary polls, pending-trigger checks, retries, and continuations reuse the
same request. The first intervals remain 120 seconds, 60 seconds, and 60
seconds; later intervals remain 30 seconds. The existing 240-second minimum
and boundary rule are unchanged: every operation uses the remaining absolute wall-clock budget, a final interval is shortened to that remainder, and sleep that lands exactly on the configured budget is permitted. A new review request starts a fresh counter; it also receives a full deadline, while the same request retains its original start/deadline and observed response counts.

The response snapshot retains the existing source contract: author-agnostic
top-level non-trigger comments, formal `COMMENTED`/`APPROVED`/
`CHANGES_REQUESTED` reviews, and inline file comments. The current
same-credential, stale-head, pending-trigger, requested-changes, informal
approval, and concrete-feedback rules remain owned by Step 6. The bundled
`review-observe-v1.sh` observer returns a response whose body does not begin with `$review_command` regardless of author; it excludes a top-level response only when that body begins with the configured prefix. Do not filter by author. Preserve observed response counts, and use only the active request's window in the classification.
An envelope with `state:"unavailable"` is structured failure, never approval.

The standalone coordinator keeps dependent work queued while it observes the
confirmed request through the configured deadline. Only current, matching
evidence from this request can be classified as approval or feedback. Stale,
mismatched, malformed, or otherwise unusable responses cannot authorize merge
or resume. The cycle continues the configured observation plan through its
absolute deadline; the final interval repeats.
Such responses are kept for inspection but never authorize a decision.
The cycle preserves formal requested-changes precedence, current-head matching,
pending-trigger protection, approval recency, and the minimum poll window.

Before Step 6, retain the existing self-check: when `top > 0`, `reviews == 0`,
and `inline == 0`, and no previous `$review_command` request is already
pending, run the same delivery check again immediately before you
post a follow-up beginning with `$review_command` asking the reviewer to clarify.
This is a reviewer-directed follow-up; the guard still runs before posting. Do
not post when the newest trigger is unanswered or its ordering cannot be
established. If a request is already pending, do not pile on another trigger.
This is reviewer communication, not a new response classification. The guarded
post does not create a second request lifecycle authority.

When the follow-up is allowed and posted, confirm its returned comment URL,
current head, configured prefix, and exact server creation timestamp with the same
confirmation check as Step 4. A confirmed follow-up is a new request: start a
fresh absolute deadline and poll plan from its confirmation time. Replace the
complete request envelope atomically; do not patch only the trigger identity and
do not carry over `started_*`, `deadline_*`, `confirmed_at`, or response counters
from the previous request. Do not create another managed request or wait-state
file. If confirmation or the atomic update fails, record the delivery state and
stop without posting a repair trigger. The latest confirmed trigger details and
its new deadline are the ones used by the next request-scoped wait.

```bash
: "${review_command:?resolve the review context first}" "${review_timeout:?resolve the review context first}" "${skill_root:?resolve the review context first}"
[ -f "$request_file" ] || record REVIEW_TRIGGER_GUARD_BLOCKED "request-envelope-missing"
require_review_trigger_delivery || record REVIEW_TRIGGER_GUARD_BLOCKED "$guard_reason"
[ "$guard_reason" != "head-changed" ] || record REVIEW_TRIGGER_GUARD_BLOCKED "$guard_reason"
clarification_result=$(sh "$skill_root/review-request/review-request-v1.sh" \
  --repository "$repo" --pull-request "$pr_number" --head-sha "$head_sha" \
  --trigger-prefix "$review_command" \
  --request-file "$request_file" \
  --context "please clarify which finding is actionable") || {
  [ "$(printf '%s' "$clarification_result" | jq -r '.reason? // ""')" != "back-merge-required" ] ||
    record REVIEW_BACK_MERGE_REQUIRED
  record REVIEW_TRIGGER_GUARD_UNCERTAIN
}
clarification_url=$(printf '%s' "$clarification_result" | jq -er '.comment_url') ||
  record REVIEW_TRIGGER_GUARD_UNCERTAIN
clarification_created_at=$(printf '%s' "$clarification_result" | jq -er '.created_at') ||
  record REVIEW_TRIGGER_GUARD_UNCERTAIN
clarification_confirmed_at=$(printf '%s' "$clarification_result" | jq -er '.confirmed_at') ||
  record REVIEW_TRIGGER_GUARD_UNCERTAIN
request_started_unix=$(date +%s) || record REVIEW_TRIGGER_GUARD_UNCERTAIN
request_deadline_unix=$((request_started_unix + review_timeout))
request_started_at=$(date -u +%Y-%m-%dT%H:%M:%SZ) || record REVIEW_TRIGGER_GUARD_UNCERTAIN
clarification_tmp=$(mktemp "${request_file}.tmp.XXXXXX") || record REVIEW_TRIGGER_GUARD_UNCERTAIN
jq -n \
  --arg repository "$repo" \
  --arg head_sha "$head_sha" \
  --arg trigger_id "$clarification_url" \
  --arg trigger_prefix "$review_command" \
  --arg trigger_created_at "$clarification_created_at" \
  --arg confirmed_at "$clarification_confirmed_at" \
  --arg started_at "$request_started_at" \
  --arg deadline_at "unix:$request_deadline_unix" \
  --argjson pull_request "$pr_number" \
  --argjson started_unix_seconds "$request_started_unix" \
  --argjson deadline_unix_seconds "$request_deadline_unix" \
  --argjson effective_timeout_seconds "$review_timeout" \
  --argjson poll_plan '[120,60,60,30]' \
  '{protocol:"review-wait/v1",repository:$repository,pull_request:$pull_request,
    head_sha:$head_sha,trigger_id:$trigger_id,trigger_prefix:$trigger_prefix,
    trigger_created_at:$trigger_created_at,confirmed_at:$confirmed_at,
    started_unix_seconds:$started_unix_seconds,started_at:$started_at,
    deadline_at:$deadline_at,deadline_unix_seconds:$deadline_unix_seconds,
    effective_timeout_seconds:$effective_timeout_seconds,poll_plan:$poll_plan}' \
  >"$clarification_tmp" && mv -f "$clarification_tmp" "$request_file" || {
  rm -f "$clarification_tmp"
  record REVIEW_TRIGGER_GUARD_UNCERTAIN
}
head_tmp=$(mktemp "${cycle_head_file}.tmp.XXXXXX") || record REVIEW_TRIGGER_GUARD_UNCERTAIN
printf '%s\n' "$head_sha" >"$head_tmp" && mv -f "$head_tmp" "$cycle_head_file" || {
  rm -f "$head_tmp"
  record REVIEW_TRIGGER_GUARD_UNCERTAIN
}
```

#### Step 5a: Back-merge handling — every coordinator result

> **Prerequisite**: a DIRTY (`mergeable == CONFLICTING`) PR cannot run CI, cannot be reviewed on its diff cleanly, and cannot be merged. The Step 2 pre-check catches the initial state, but a PR can drift to DIRTY while the coordinator is waiting. This section remains the per-result guard.

On every `responded` or `pending` result, inspect the `mergeStateStatus` field
in the returned snapshot (do **not** make a separate change-request view call).
If `mergeStateStatus == "DIRTY"`, or it is `"BEHIND"` on a `responded` result
that leaves no feedback to address:

1. Stop polling for review feedback. The PR is unmergeable until the base branch is merged in; an approval of the current head cannot be used.
2. Load `sandman-back-merge` (see the `sandman-back-merge` skill). Run it on the current branch with `$base_branch` as its base branch. It performs the disciplined 3-way merge of the base branch into the working branch and resolves conflicts without history rewrites.
3. If back-merge succeeds, push the updated branch with `git push`. Preserve the
   confirmed request envelope and its matching `$cycle_head_file`;
   do not rewrite either record to the new head. Step 1 observes the live head
   change, Step 3 marks the old request stale, and Step 4 replaces both records
   atomically only after a fresh guarded request is confirmed.
4. Restart from Step 1 — a fresh CI run will be triggered by the push, and the review agent may have already posted feedback on the prior SHA that the next request result should classify.
5. If back-merge fails to resolve conflicts (e.g. semantic conflict, merge helper rejected a hunk), exit the loop with a distinct `REVIEW_CONFLICT_UNRESOLVED` reason in `.sandman/task.md` and the run log. This is **never** a `REVIEW_TIMEOUT`. It is also **never** a silent success — the PR remains unmergeable and a future run must continue from this state.

**Hard rule — DIRTY is not REVIEW_TIMEOUT.** A DIRTY PR that back-merge cannot resolve is a structured failure with a downstream signal in the run payload. Do not collapse it into the generic review-timeout bucket: the two failures have different remediation paths and different downstream tooling.

**Hard rule — DIRTY is not silent success.** Observing a DIRTY PR and continuing to poll for reviewer comments is the failure mode the skill exists to prevent. The fix is action, not observation.

#### Step 6: Read and classify feedback

**A. Formal approval detected?**
- `classification.request_state == "active"`, AND
- `classification.formal.decision == "approved"`, with a non-empty
  `classification.formal.approval_evidence` containing current-head formal
  `APPROVED` records. Approval found by the one-time continuation after timeout
  is eligible only for the same confirmed request and unchanged current head,
  when it arrived after the original deadline and no newer trigger supersedes it.
→ **Approve** — done, exit the loop and document the approval in the run log.

The pull-request-wide `reviewDecision` aggregate and the unfiltered formal
review array are audit evidence only. They cannot create request-scoped
approval, especially when an approval has a stale or unknown commit identity.

**B. Formal changes requested?**
- `classification.formal.requested_changes` contains any formal
  `CHANGES_REQUESTED` record in the active request window. This includes a
  record whose explicit commit is stale, preserving requested-changes
  precedence over unrelated approval evidence.
→ **Blockers** — must fix before continuing. Apply Hard Rule 7 (work-item acceptance criteria): if the reviewer's request maps to a requirement from the open work item or its acceptance criteria, you must either implement the change or get the reviewer's explicit agreement that the scope is narrower. Posting a "this is out of scope" comment and exiting the loop is NOT an acceptable resolution — it leaves the `CHANGES_REQUESTED` pending and the PR unmerged.

**C. Informal approval (implicit approval without formal review)?**
- `classification.request_state == "active"`, AND
- No pending `classification.formal.requested_changes`, AND
- `classification.formal.decision == "none"` and
  `classification.formal.ambiguous_approval_evidence` is empty, AND
- A request-scoped `COMMENTED` review OR top-level comment with approval keywords, AND
- If found by the one-time continuation after timeout, it is eligible only for
  the same confirmed request/head, after the original deadline, with no newer
  trigger or contradictory blocking feedback, AND
- For a request-scoped formal `COMMENTED` review, the source is not marked
  `head_status: "stale"`; `head_status: "unknown"` remains eligible when the
  review has no commit identity. Top-level sources remain current, and only
  current-head formal `APPROVED` records create mechanical approval evidence, AND
- **The approval is for the current diff** — its `createdAt` is **after** the SHA recorded in `$cycle_head_file` (the SHA at which the most recent `$review_command` was posted), AND
- **No unanswered `$review_command` trigger is sitting above the approval** — the most recent top-level comment by `createdAt` is not an implementor trigger that has not yet received a response, AND
- **The minimum polling cycle has elapsed** — at least 240 s of cumulative sleep (one full `120 + 60 + 60` cycle from Step 5) has passed since the most recent trigger post. A single 120 s first poll cannot have observed a meaningful response window. The late-approval-only continuation is exempt because the original bounded cycle already expired; it does not create a new polling budget.
→ **Approve — DONE. Stop the loop.** An informal approval is sufficient.

Approval keywords: `lgtm`, `looks good`, `looks great`, `nice work`, `good work`, `approved`, `ship it`, `+1`, `thumbs up`, `all good`, `all set`, `good to go`, `no major issues`, `minor issues only`, etc.

**Hard rule — stale approval after a SHA change.** When Step 3 detects that the head SHA has changed since the last `$review_command` post, every prior approval timestamp is stale. The new diff requires a fresh approval against the new SHA, not a re-application of an approval that was issued against the prior diff. Treat any pre-SHA-change APPROVED comment as **not approved** until a new APPROVED comment arrives after the new SHA — even if `reviewDecision` would otherwise be empty and the comment list otherwise looks clean. The pass-counter reset on SHA change implies the approval window resets too; do not infer that a stale APPROVED carries forward across a SHA change.

**Hard rule — pending trigger beats older approval.** When the most recent top-level comment on the PR is an implementor `$review_command` trigger that has not yet received a response, do not classify an older APPROVED comment below it as Case C. The trigger is itself a fresh request; the loop must continue polling until either the trigger receives a response or the confirmed request's absolute `REVIEW_TIMEOUT` deadline is exhausted. This is the symmetric counterpart of Hard Rule 5 / Hard Rule 6 (which prevent *posting* a duplicate trigger before the previous one is answered) and closes the same race at the *exit* side of the loop.

The structured equivalent is `classification.request_state == "superseded"`:
an older request may retain its response evidence for audit, but its decision is
`pending` and it cannot approve. Only the later confirmed request may classify
responses in the interval after its own trigger.

**Hard rule — minimum poll budget before Case C.** Even when the other Case C gates (no CHANGES_REQUESTED, approval keywords, post-SHA-change, no pending trigger) all pass, the agent MUST NOT exit the loop on a single 120-second poll. Step 5 requires the absolute request deadline to remain in force across multiple polls. Exiting after one poll provides only a 120-second response window for the fresh trigger — far short of what the polling schedule is designed to give the reviewer. Require at least one full `120 + 60 + 60 = 240 seconds` cycle before classification, and treat the 120-second-first-poll short-circuit as a hard violation of the skill contract.

**D. Still pending?**
- `classification.decision == "pending"`, AND
- `classification.response_counts.top_level == 0`, AND
- No request-scoped formal `APPROVED` / `CHANGES_REQUESTED` records, AND
- No request-scoped inline comments with concrete requested changes, AND
- All bodies are boilerplate-only
→ **Still waiting** — continue polling

**E. Real feedback detected?**
An entry in `classification.sources.inline_comments`,
`classification.sources.top_level`, or `classification.sources.formal_reviews`
contains concrete code feedback (specific file paths, function names, variable
names, line numbers):
→ **Has blockers or suggestions** — apply fixes, commit, push. Only re-request after fix+push if previous `$review_command` already received a response. If no response yet, keep polling.

**F. Ambiguous feedback with unclear actionable intent only?**
- Request-scoped comments exist but none specify a concrete code change
→ **Clarification** — post a reviewer-directed clarification with `$review_command` if no request is pending; otherwise keep polling.

**G. Only nits or suggestions?**
- Request-scoped comments are nits or optional improvements, with no
  `CHANGES_REQUESTED`
→ **Suggestions** — fix if straightforward; skip if redesign required. Only re-request after fix+push if previous request received a response.

#### Step 7: Apply fixes

**Hard rule — never exit after pushing a fix.** After `git push` in Step 7, the agent MUST continue to Step 5 to poll for the reviewer's next response.

**Hard rule — never exit with `CHANGES_REQUESTED` unresolved.** If a `CHANGES_REQUESTED` review exists after applying fixes, do not declare the run done. Re-request review (Step 4) and continue the loop. Only approval (formal case A or informal case C), an explicit skill-defined irrecoverable stop condition, or max passes reached may end the loop. Applying a fix that you believe addresses the reviewer's concern does NOT close the loop — the reviewer must explicitly approve.

- Read `$cycle_addressed_file` — skip any inline comment IDs already present.
- Read relevant source files, make minimal changes.
- Run project tests and formatting (e.g., `go test ./...`, `gofmt -w .`).
- Commit: `git add -A && git commit -m "refactor: address review feedback on #$pr_number"`
- Push: `git push`
- Append acted-on inline comment IDs to `$cycle_addressed_file`.
- **After pushing, loop back to Step 2 to wait for the new CI run triggered by the push.** Do not proceed to Step 8 until CI reaches a terminal state.

#### Step 8: Repeat

Go to Step 1 for the next pass. Before re-requesting in Step 4: if head SHA changed → always allow re-request; if SHA unchanged and previous request received no response → keep polling.

### State files

- `$cycle_head_file` — rewritten on every new review request post. SHA change = all prior review state stale, fresh request always permitted.
- `$cycle_addressed_file` — cleared when head SHA changes (new commit invalidates old inline comment IDs). One inline comment ID per line.

### Same comment ID 3+ passes without resolution

If an inline comment ID appears in 3+ consecutive passes without resolution, treat it as unresolvable without a larger redesign:
- Do not keep looping on the same comment ID
- Re-request review instead, noting the comment ID

## Never give up conditions

Stop only when:
- Formal approval (A or C) — the **only** condition that completes the PR-Review phase. "Exhausted after 10 passes" or any other non-approval signal is **never** a reason to mark PR-Review complete; only Approval is.
- An explicit skill-defined irrecoverable condition prevents further autonomous progress
- Max 10 passes reached with unresolved blockers AND no new commit has landed on the PR branch since the last `$review_command` post (i.e., the prior exhausted budget is still on the latest SHA). This ends the loop with a `REVIEW_TIMEOUT` documented in `.sandman/task.md` and the run log, not a completion — the run-level checklist item stays unchecked until Approval is observed.
- **`REVIEW_CONFLICT_UNRESOLVED` — back-merge failed to resolve a DIRTY PR; not a `REVIEW_TIMEOUT`, never silent**

Continue polling when:
- Review pending / no reviews yet
- Only boilerplate comments exist
- Only nits/suggestions remain
- CI is still running
- **The PR is DIRTY mid-poll — Step 5a triggers `sandman-back-merge`, then restarts polling from Step 1 after a successful push. Keep going while back-merge is making progress; exit with `REVIEW_CONFLICT_UNRESOLVED` only when back-merge itself fails.**
- Any `CHANGES_REQUESTED` review exists but is addressable
- Only already-addressed inline comment IDs remain
- Top-level PR conversation has a new non-trigger comment
- **A new commit has landed (head SHA changed) — re-request always permitted regardless of prior response state, and the 10-pass counter resets to 0 for the new SHA (intra- or inter-session)**
- **A `CHANGES_REQUESTED` review references the open work item's acceptance criteria and you have not yet implemented the change OR obtained the reviewer's explicit agreement on the narrowed scope (Hard Rule 7)**

## Tips

- Use the change-request view's `state` and `mergeStateStatus` JSON fields to check merge readiness after approval.
- Always include `top=<count> reviews=<count> inline=<count>` in the final report.
- Never force-push or amend commits.
- Keep commits focused: one commit per review round.
- When feedback is ambiguous, post a reviewer-directed clarification with `$review_command` in the same comment.
- Review agents may post feedback as: top-level comments, inline diff comments, or formal `COMMENT` reviews. Always check all three sources.
- When CI is broken and the failure may be base-branch drift, load `sandman-back-merge` first so any fix that landed on the base branch can be merged before retrying.
- When CI is failing, fix it first — CI must be green before any review feedback can be meaningfully addressed.
- **DIRTY PR handling is a hard per-poll guard.** If `mergeable == CONFLICTING` is observed on ANY poll iteration, Step 5a triggers `sandman-back-merge` automatically. Do not treat a DIRTY PR as a manual-resolution situation, do not classify it as `REVIEW_TIMEOUT`, and do not exit the loop with silent success. The only acceptable outcomes are: (a) back-merge succeeded → push → restart polling; (b) back-merge failed → exit with `REVIEW_CONFLICT_UNRESOLVED`.
