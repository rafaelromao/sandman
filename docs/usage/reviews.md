# Reviews

Sandman has two pull-request review paths. With no review command configured, it
uses **blind review**: the implementor runs one fresh, context-free review round
and publishes the decision itself. With a non-empty `review_command`, it uses
**delegated review**: the implementor posts a trigger and an external reviewer,
normally the review daemon, answers on the pull request.

## Blind review (default)

An absent, empty, or whitespace-only `review_command` selects blind review. An
explicitly empty value is a selection, not a missing default. To return to
delegated review, set a non-empty command.

Each blind round works as follows:

- **Fresh reviewer, no context.** The implementor spawns one fresh
  general-purpose subagent in the implementation worktree. Its entire user
  message is the review prompt; it receives no implementation summary, plan,
  conversation history, or extra instructions. It uses the harness's default
  model, not `review_agent`, `review_model`, or `review_variant`.
- **Exact daemon prompt.** One derivation shared with the review daemon renders
  the prompt for the same pull request and head: linked work item acceptance
  criteria, prior-review existence and context, formal reviews, inline comments,
  and the review snapshot header. The subagent reads
  `.sandman/reviews/quality-rules.md` exactly as a daemon reviewer does and
  reports it unavailable when missing. There is no review focus because no
  trigger was posted, so `{{REVIEW_FOCUS}}` is empty.
- **Read-only and same worktree.** The round runs in the current worktree. The
  reviewer may read the pull request and worktree and writes its report to a
  temporary `RUN_DIR` outside the worktree. After the round, the implementor
  requires HEAD, the full worktree status, and the live pull-request head to
  match the pre-review snapshot. A changed worktree or head is a
  `REVIEW_READ_ONLY_VIOLATION`: preserve the report for diagnosis, never publish
  or accept it.
- **Every round is published.** The implementor posts the decision as a
  top-level pull-request comment in the same form as a daemon review:
  `/sandman` redaction, the closed-set verdict trailer, and the publication
  identity last. The identity uses the fixed `blind-review` trigger key and the
  reviewed head, so a report binds to exactly one head. The next round reads
  prior publications from the pull request like any other prior review.
- **No timeout or polling.** A blind round is synchronous. `review_timeout`, the
  trigger prefix, the request envelope, the poll plan, and the 240-second
  minimum belong to delegated review only. The standalone cycle keeps its
  ten-passes-per-head budget and its CI allowance.
- **Fail closed.** A harness that cannot spawn a fresh, context-free subagent
  returns `REVIEW_SUBAGENT_UNAVAILABLE` with the next action to configure
  `review_command`. The implementor never reviews its own change in its own
  context and never silently posts a delegated-review trigger instead.
- **Refused when a review command is configured.** Sandman writes the review
  command of the current start into the Runtime Context of `.sandman/task.md`, on
  a fresh start and on every retry and continuation. When that line names a
  command, the prompt helper makes no GitHub call, prints no prompt and fails with
  `REVIEW_COMMAND_CONFIGURED`. A continuation with another or an empty command
  follows the new value. A standalone cycle passes `--standalone`, so the Task of an
  earlier Run in the same worktree does not decide for it.

### Blind evidence and the runtime

The newest current-head blind publication decides the review outcome. An
`approved` verdict is current-head approval and gives `ready-to-merge` only when
CI is green and the head is mergeable. A `changes_requested` verdict is
actionable feedback and resumes the same RunID. A publication for another head,
an unknown verdict, or no publication yields no evidence. When a review command
is configured, blind publications are ignored.

With no review command configured, green CI and no current-head blind approval
resume the same RunID with reason `BLIND_REVIEW_REQUIRED` (gate
`blind-review-required`). It is recoverable, implementor-owned work, not
`REVIEW_REQUEST_REQUIRED`, an expired request, or the old idle hold. Pending CI
still yields. A relaunch that leaves the head and blind evidence unchanged, or
an exhausted relaunch allowance, ends the Run with
`REMEDIATION_BUDGET_EXHAUSTED` naming the `blind-review-required` gate; the next
action is to fix what blocks the round and run `sandman run --continue`. A Run
an earlier version parked on that hold ends the same way on its next
observation. Explicit abort revokes the resume, and restart rehydrates the
evidence from events.

### Who can approve

A review response counts only when its author has write access to the
repository (permission `admin`, `maintain` or `write`). This applies to blind
publications, review daemon publications, formal reviews, inline comments and
informal approval or feedback in conversation comments. Sandman reads each
author's permission from GitHub once per Run. A response from another account
is ignored: it cannot approve the Run, request changes or put text in front of
the implementor, and it appears only as an ignored response in the Run's review
evidence, without its body. If the permission lookup fails, the Run waits for
GitHub to recover (`lookup_error` `review-author-lookup-failed` or
`blind-review-lookup-failed`) and never approves.

Blind review needs nothing extra when `gh` signs in as your own user account:
the implementor publishes with it, and it pushes and merges, so it has write
access. If `gh` uses an app or bot token instead, the blind publications come
from that app, which has no collaborator permission, so the Run can never see
its own blind approval. Sign `gh` in as a user with write access. For delegated review,
the reviewer's account needs write access. A reviewer account with only read or
triage access, or an app or bot account (GitHub reports no collaborator
permission for those), is ignored, and the request waits until its deadline. Give
that reviewer write access, or use blind review. See
[ADR-0072](../adr/0072-review-evidence-only-from-authors-with-write-access.md).

## Review daemon

Run this command to start the daemon:

```bash
sandman review
```

Set an independent review model variant in project configuration or override
it for one daemon process:

```bash
sandman config set review_variant "provider/foo bar"
sandman review --variant "provider/other"
```

The CLI value wins when supplied. Both configured and CLI values are trimmed
but otherwise treated as opaque provider-specific text. Empty values do not
add a variant flag to the OpenCode command.

The daemon watches open pull requests for `/sandman` commands whether or not
the project has a `review_command`. From the GitHub account authenticated to
the daemon, post this comment on a pull request to request a review:

```text
/sandman review
```

To have implementation runs request daemon reviews automatically, configure
the project to use delegated review:

```bash
sandman config set review_command "/sandman review"
```

The daemon answers any comment that starts with the `/sandman` command,
optionally after one `@mention`: `/sandman review`, `/sandman check the parser`,
or `@bot /sandman`. So a `review_command` such as `/sandman check` works as
well as the default. A comment that contains `/sandman review` anywhere is
still a trigger too. The command token must be exactly `/sandman`:
`/sandmanreview` and `/sandman-check` are not triggers.

The implementor-side delegated review request uses the project `review_timeout`
setting (default `1800` seconds, minimum `240`). The value is carried in the
current AgentRun Task and is independent of the review daemon's reviewer
AgentRun lifetime and lifecycle re-evaluation. Use
`sandman config set review_timeout <seconds>` for repository policy or
`sandman run --review-timeout <seconds>` for one run or continuation.
For requests handled by the Sandman review daemon, a recorded reviewer quota
pause stops the managed response clock. A successful probe resumes the same
request with its remaining time, not a fresh timeout.

While this request is active, the implementation AgentRun retains logical row
ownership but releases the execution slot and container lease between
observations. Sandman repeats the final observation interval and holds
dependents rather than starting another attempt. Matching current-request
feedback may resume the AgentRun; stale, mismatched, malformed, or invalid
evidence is diagnostics-only and leaves observation active. Explicit
cancellation produces the normal aborted outcome and does not launch a
dependent.

After a configured trigger is posted and confirmed for the current head, the
managed runtime owns the canonical request record, observation, evidence,
waiting, resume, and terminal decision. The managed agent does not invoke the
standalone cycle. A standalone `sandman-run` session instead invokes
`sandman-review-request` through `sandman-review-cycle`, keeps cycle state in
memory, and starts fresh from live pull-request state after a restart. It
returns structured transport state and raw response evidence plus a
request-scoped `review-classification/v1` envelope. That envelope preserves the
existing top-level, formal-review, and inline sources while associating them
with one trigger and head; existing approval and feedback rules consume it
without adding natural-language inference.

The managed sequence is request, wait, current-head feedback resume, renewed
request, current-head approval, merge verification, and dependent release.
Waiting preserves the RunID and dependency ownership while releasing execution
capacity; it does not consume a generic retry. A restart rehydrates the event
and wait records, while cancellation terminalizes unfinished owned rows and
prevents later probes or launches. Failed publication is recovered from the
durable redacted decision body, and legacy evidence is accepted only at the
validated request/head boundary.

The review command and the delegated review timeout are supplied per managed
Run by its Task, or resolved from `.sandman/config.yaml` in a standalone
session. They are never stored in the shared skill tree.

When it sees a matching comment authored by the GitHub user authenticated to the daemon, it launches a review AgentRun and posts the result back to the pull request. Requests from other users are ignored. Use direct review for manual or CI-driven reviews that should not be tied to the daemon's authenticated user.

The terminal running `sandman review` shows two streams:

- **stderr** carries the daemon's own decisions: failed launches with a short
  cause and the time the request is retried, health repairs being launched,
  paused, or out of budget, and other operational errors.
- **stdout** carries the transcripts of the review and repair agents it runs.

While the daemon works on a request, it adds a 👀 reaction to the comment and
the pull request, and removes it when the launch ends. If the reaction
disappears without a decision being posted, the stderr line for that request
says why. `sandman attach` streams the same daemon lines from another terminal.
Errors remain visible on stderr. Locally repairable failures are also kept in
`.sandman/reviews/health-repair.json`.

A failed launch is retried after 10 seconds, then 20, doubling up to 10 minutes.
The count belongs to the request comment as it currently reads: it carries
across launches and daemon restarts, and editing the comment starts it over.
There is no attempt limit. A reviewer usage limit instead pauses all launches
without advancing the count. The daemon probes the review agent again at the
reset time the agent reported, when it is trustworthy, otherwise every ten
minutes, and records the reset as `provider_reset` in
`.sandman/reviews/quota-pause.json`. A daemon restarted during a pause probes
once right away, so quota you restored meanwhile is used at once. The limit is
recognised from the phrases in `.sandman/agent-quota.md`, read for every
classification; see [Usage-limit phrases](agent-compatibility.md#usage-limit-phrases).
If that file is invalid, the failed review is retried as an ordinary launch
failure and the daemon logs the file's error.

### Architectural review and escalation

The reviewer reads the current diff in its review worktree. The daemon supplies
the linked work item's acceptance criteria, any focus supplied in the request,
and prior review feedback. The default prompt loads `sandman-code-review` for
both daemon and blind reviews. The skill assesses the specification and
repository standards separately and checks correctness and safety.

The reviewer traces the behavior that must hold across affected paths,
including unchanged callers. It checks state ownership, validation boundaries,
and relevant failure modes. It derives verification scenarios independently
from the specification and identifies which failures it reproduced, which it
established by reading the code, and where evidence is incomplete.

| Review level | When it applies | What the reviewer does |
| --- | --- | --- |
| Normal review | A localized finding or a routine change | Checks the change against the specification and reports concrete findings. |
| Root-cause remediation | A finding recurs or appears in a related path | Groups symptoms by shared cause and identifies which callers and consumers need the correction. |
| Architectural remediation | A defect persists across two reviewed revisions, survives root-cause remediation, or is already systemic on the first review | Reassesses the design assumptions and recommends where to enforce the required behavior. |
| Design reconsideration | Architectural remediation leaves the defect unresolved | Evaluates viable alternatives and recommends the smallest structural change that would prevent recurrence. |

The reviewer assesses escalation explicitly in every report. The first line of
**Findings** states the highest current level, the defect family and the
decisive evidence, for example
`Escalation: Level 2 — row admission: the Base defect recurred in three selectors`.
A defect family is a set of findings that share the decision that should
enforce one invariant, even across files, execution paths and reviewed
revisions. Level 3 requires that an architectural remediation for that family
was actually implemented and failed; the number of review rounds never
justifies it on its own. Repairs that patch the reported paths one by one are
partial coverage, so the family stays at Level 2 until the remediation that
moves the decision to one owning boundary has been implemented. A Level 3
report names that remediation, its owning boundary and the counterexample that
defeats it. A family keeps its level when the head changes until
the current change enforces the invariant on the affected paths; resolving one
manifestation does not de-escalate it. Once the invariant holds, the reviewer
records the family as resolved and approves when nothing else blocks.

The same mechanical omission repeated across tests, fixtures, documentation or
configuration, fixed by the same local edit at each site, stays one localized
finding. Findings that one boundary deciding once would prevent belong to one
family, and an earlier finding counts as resolved only when the rule it broke
holds on every path, not just in the example it cited: the reviewer also traces
the other value sources and routes that reach the same decision. A blocking finding needs
a demonstrated defect: a reproduction, or a concrete input traced through the
code to the wrong result.

Architectural remediation that an acceptance criterion or a correctness or
safety invariant requires is in scope. The smallest acceptable remediation is
the smallest coherent correction that removes the whole defect family, not the
patch with the fewest changed lines. Architectural preferences, complexity
metrics and unrelated technical debt stay non-blocking.

For a Level 2 or Level 3 finding the report labels its **Root cause**,
**Violated invariant**, **Blast radius**, **Remediation strategy**,
**Verification matrix** and **Completion evidence**. The remediation strategy
names the single boundary that should own the decision, so that every affected
path consults it. The reviewer owns that
diagnosis. The implementor validates it, implements one coherent correction
for every affected path (or an equivalent design that keeps the invariant),
turns the verification matrix into tests, and posts a pull-request comment
with the completion evidence before requesting another review. That comment is
part of the history the next reviewer receives. The daemon publishes the
reviewer's decision. The delivery workflow checks current-head approval, CI,
and mergeability before merging.

The prior-review history supplied to the reviewer labels each earlier comment.
Sandman review reports are numbered in order with their verdict, for example
`### Sandman review report 2: CHANGES_REQUESTED (2026-12-13T23:45:28Z)`; other
comments appear as `### Comment (<time>)`. The history contains only comments
and reviews whose author has write access to the repository (permission `admin`,
`maintain` or `write`). It ends with the number of entries that were ignored, and
never quotes them. App and bot comments, such as coverage reports, are ignored
too. If GitHub cannot report an author's permission, no review starts: the daemon
retries on its next scan, and a blind round ends without publishing.

The reviewer uses the evidence across revisions and leaves round counts
unspecified when the history is incomplete. History alone never justifies
requesting changes.

### Review contract diagnostics

After a delegated review, the daemon checks the decision mechanically against
the default report contract and records the result in the run folder as
`review-contract.json`, with the reviewer agent and model and the identity of
the review prompt template. It checks for:

- the Summary, Standards, Spec, Quality check, Findings, Suggested next steps
  and Decision sections;
- a Previous review progress section exactly when prior review exists;
- a verdict alone on its line;
- the escalation assessment line, and the six labelled elements of a Level 2
  or Level 3 change request;
- the invisible marker that the `sandman-code-review` skill adds, whose absence
  suggests that the reviewer did not load the skill.

The daemon logs one line per decision, naming any gap. The check is
diagnostic: the daemon publishes the reviewer's decision unchanged, never
approves, discards or retries a review because of it, and cannot judge whether
the reasoning is sound. A customized template with a different report format
also reports gaps.

## Review command guard

By default, `sandman init` writes this config:

```yaml
review_command: ""
```

An empty command selects blind review and does not require the review daemon.

Setting a command that contains `/sandman`, such as `/sandman review`, selects
delegated review through the daemon. `sandman run` then requires the daemon to
be available: start `sandman review` before launching implementation runs for
the full delegated loop.

To delegate to another reviewer whose command does not contain `/sandman`:

```bash
sandman config set review_command "/oc review"
```

That reviewer's responses count only when it answers from an account with write
access to the repository. A reviewer that answers as a GitHub App or bot, such
as a GitHub Action, is ignored; see [Who can approve](#who-can-approve).

To return to blind review, set it back to an empty value:

```bash
sandman config set review_command ""
```

Changing `review_command` only updates the project configuration; the next Run's Task, and any standalone skill session, uses the new command. The installed shared skill tree does not change.

## Concurrency and sandboxing

Review runs have their own concurrency setting:

```bash
sandman config set parallel_reviews 2
```

Or override it for the daemon invocation:

```bash
sandman review --parallel 2
```

The review command also accepts the usual sandbox controls:

```bash
sandman review \
  --sandbox podman \
  --container-capacity 1 \
  --max-containers 2
```

## Health repair

When a locally repairable operation fails (for example a broken credential helper,
container image, review worktree, or decision artifact), the daemon records the
failure in `.sandman/reviews/health-repair.json` and launches a diagnostic repair
agent. The agent gets the failed operation, its error output, and the paths to the
event log and run artifacts.

GitHub connection errors, call timeouts, and temporary server failures use bounded
read retries and normal daemon re-observation; they launch no local repair agent.
Each read allows at most three attempts, each capped by the GitHub call timeout
and the caller's unchanged deadline. Read recovery does not renew CI or review
deadlines, spend implementation retries, or authorize a merge from stale facts.
Writes such as posting review decisions are not automatically retried after an
availability failure: their durable publication recovery checks for an existing
post before trying again. GitHub rate limits, agent usage limits, and operator
cancellation retain their separate recovery behavior and launch no health repair.

The repair agent differs from the reviewer:

- **It runs on the host**, at the repository root, with the configured review
  agent and model. It does not run in a container, because the container image
  or sandbox may be what is broken. The agent's binary and its authentication
  must be available on the host; for Claude Code, see
  [Agent Compatibility > Authentication](agent-compatibility.md#authentication).
- **It may change operational files.** The reviewer only reads the pull request
  and writes its decision. The repair agent is told to change only
  operator-owned files under `.sandman/` (the Dockerfile, `config.yaml`, prompt
  templates), never Sandman-owned state such as `events.jsonl` or `batches/`,
  and to report the command for you when a step is not permitted.
  - Claude Code: the launch allows edits under `.sandman/` and keeps every
    other prompting call denied (`--allowedTools 'Edit(/.sandman/**)'
    --permission-mode dontAsk`), with no permission bypass. The repair cannot
    run shell commands that need approval, such as an image rebuild; the daemon
    rebuilds the image on the next review attempt. Managed Claude Code settings
    with `allowManagedPermissionRulesOnly` ignore this rule, so there the repair
    can only diagnose and you apply its reported fix. Do not loosen managed
    policy to work around it.
    - The repair scope replaces a configured `permission_mode`, including a
      read-only mode such as `plan`: the repair always launches with
      `dontAsk` and the `.sandman/` edit rule.
  - OpenCode: the repair follows your own OpenCode permission configuration. It
    is not narrowed to `.sandman/`, and Sandman cannot detect refused actions.

Each failure episode allows three repairs, with a cooldown that grows after each.
A repair whose actions were refused is recorded as `unresolved: repair actions
denied (<tools>)`, never as a successful repair. The daemon does not relaunch a
repair for the same failures with the same agent and model; it logs `health
repair paused: ...` once and waits for you. A changed failure, a new review
request, or a different review agent or model admits a repair again. The record
resets once every failed operation succeeds.

A repair whose agent cannot start on the host, for example because its binary is
not on the daemon's `PATH` or it is not authenticated there, is recorded as
`unresolved: prompt-only run failed`. The cause is in the repair Run's log under
`.sandman/batches/<repair-run-id>/runs/<repair-run-id>/` (the daemon log names
the repair Run ID), not in the daemon log itself. It counts toward the three
repairs of the episode.

Whatever the repair did, the daemon retries the original operation through its
normal path. If review launches fail with `mise: not found`, see
[Troubleshooting](../help/troubleshooting.md#container-image-build-fails-with-mise-not-found).

## Review output

This handoff and its run artifacts belong to delegated review runs. A blind
round publishes directly from its temporary `RUN_DIR` and writes no managed
review run, `pending-publication.json`, or review registration state.

The delegated review agent writes its response to the review worktree's `decision.md`; that file is only a handoff. The daemon copies it into the review's run folder, removes self-triggering review-command text, and saves the exact text it will post as the run's pending publication (`pending-publication.json`) before posting it as a pull-request comment. If posting fails or the daemon restarts, it posts that saved text later, first checking that it was not already posted, and removes the pending publication only once the post is confirmed. Deleting the worktree's `decision.md` does not cancel a saved publication.

Review runs appear in:

- `sandman status`
- `sandman history`
- `sandman portal`
- `.sandman/batches/<batch-id>/runs/<run-id>/` (including the copied `decision.md` and, until the post is confirmed, `pending-publication.json`)

## Review prompt

`.sandman/reviews/review-prompt.md` is the **live review template** for pull-request reviews, used by the daemon and by blind review alike. `sandman init` writes it into `.sandman/reviews/` alongside `.sandman/reviews/quality-rules.md`; the review daemon reads it back for every review run and renders each launched reviewer request from it. Blind review renders the same template for each fresh subagent. Edit the file in the repository to make repository-specific prompt instructions govern reviewer behavior — later reviews pick up the change without a daemon restart.

The template is PR-agnostic. PR context is injected per run through these placeholders:

| Placeholder | Meaning |
|-------------|---------|
| `{{PR_NUMBER}}` | Pull-request number |
| `{{PR_TITLE}}` | Pull-request title |
| `{{PR_BODY}}` | Pull-request body |
| `{{ACCEPTANCE_CRITERIA}}` | Linked work item's acceptance criteria |
| `{{REVIEW_FOCUS}}` | The review focus: the text after `/sandman review`, or after `/sandman` for any other `/sandman` command; empty for a blind round |
| `{{RUN_DIR}}` | The review worktree directory (where `decision.md` is written); a temporary directory outside the worktree for a blind round |
| `{{PRIOR_REVIEW_EXISTS}}` | `YES`/`NO` — whether a prior review from an author with write access exists |
| `{{PRIOR_REVIEW_CONTEXT}}` | Prior review entries from authors with write access, and how many others were ignored |

A blind round renders the same placeholders from the same pull-request data. It
has no trigger, so `{{REVIEW_FOCUS}}` is empty, and its `{{RUN_DIR}}` is the
round's temporary directory outside the worktree.

The file is preserved across re-runs of `sandman init`. When it is missing, the daemon atomically re-materializes it from the built-in default before rendering the next review, so the shared template always exists on disk. An empty or whitespace-only template is treated as if it were missing and renders the built-in default.

Sandman recognises every earlier built-in template by its digest. `sandman init`
and the daemon replace an unedited earlier template with the current one, and
both renderers use the current template in its place, so generated templates
never go stale.

A customized template is never overwritten, but it must keep the review
contract: `{{ACCEPTANCE_CRITERIA}}`, `{{PRIOR_REVIEW_EXISTS}}`,
`{{PRIOR_REVIEW_CONTEXT}}`, `{{RUN_DIR}}` and the instruction to load
`sandman-code-review`. Without them the reviewer would silently lose the
acceptance criteria, the review history or the escalation policy. Sandman
refuses to render such a template instead: the daemon logs
`incompatible review prompt (missing …)` for each launch attempt, a blind round
fails with `REVIEW_PROMPT_TEMPLATE_INCOMPATIBLE`, and `sandman init` prints the
same warning. To recover, delete the file and run `sandman init` to restore the
current template, then reapply your edits, or add the missing elements to the
customization.

### Reviewer versus implementor roles

The default prompt requires the `sandman-code-review` skill for daemon and blind reviews and explicitly forbids `sandman-pr-review`, `sandman-review-cycle`, and `sandman-run`. `sandman-pr-review` is only a compatibility facade over the standalone cycle; both the daemon reviewer and the blind subagent are **read-only** and must not enter either standalone workflow. They report mergeability or CI problems as findings but never fix code, push, merge, post GitHub comments, or request another review. A blind subagent writes only its report; the implementor publishes it. Health repairs are different: they are separate modifying prompt-only runs on the host (see [Health repair](#health-repair)). Keep that boundary when you edit the template — a review prompt that tells the reviewer to orchestrate the pull request will conflict with the caller's own posting workflow.

The template must not contain stray `{{...}}` literals beyond the placeholders above: an unknown key fails the render and the review is not launched.

## Complexity analyzers

Every built-in build-tools preset provisions a pinned, non-interactive complexity analyzer for the reviewer's `### Metrics` step. The inventory is recorded in the scaffolded `.sandman/Dockerfile` metadata line `# sandman analyzers: <name>@<version>,...`; presets with no analyzers render `# sandman analyzers: manual`. The reviewer reads that line, verifies each tool with `command -v <tool>` / `<tool> --version` (for `clippy`, `cargo clippy --version`, since the standalone binary is `cargo-clippy`), and runs the analyzer matching the PR's language.

| Preset | Analyzer | Version | Provisioning | Version floor | Invocation |
|--------|----------|---------|--------------|---------------|------------|
| `go` | gocognit | v1.2.1 | `go install` | go >= 1.24 (omitted below, cognitive manual) | `gocognit -over 0 -avg <dir>` |
| `go` | gocyclo | v0.6.0 | `go install` | none | `gocyclo -over 0 <dir>` |
| `dotnet` | dotnet-crap | 0.1.1 | `dotnet tool install -g` | dotnet >= 8.0 (omitted below, manual) | `dotnet-crap analyze <dir>` |
| `node` | eslint | 10.8.0 | `npm install -g` | node >= 20.19 (omitted below, manual) | `eslint --no-config-lookup --rule 'complexity: [warn, {max: 0}]' <dir>` |
| `python` | radon | 6.0.1 | `pip3 install` | none | `radon cc -s <dir>` |
| `elixir` | credo | 1.7.19 | `mix escript.install` | none | `credo suggest` |
| `ruby` | flog | 4.9.4 | `gem install` | none | `flog <dir>` |
| `rust` | clippy | bundled toolchain | `rustup component add clippy` | none | `cargo clippy -- -W clippy::cognitive_complexity` |
| `java` | pmd | 7.27.0 | release zip under `/opt` | none | `pmd check -d <dir> -R "category/java/design.xml/CyclomaticComplexity,category/java/design.xml/CognitiveComplexity" -f text` |
| `generic` | — | — | none | — | manual |

Ecosystem limitations and fallbacks:

- **go < 1.24** — gocognit requires a go 1.24 toolchain and is omitted; the reviewer uses gocyclo for cyclomatic complexity and assesses cognitive complexity manually.
- **.NET < 8.0** — dotnet-crap targets .NET 8.0+ and is omitted; the whole complexity step falls back to manual assessment.
- **node < 20.19** — eslint 10 requires Node 20.19+ and is omitted; complexity falls back to manual assessment.
- **node / python / ruby / elixir** — the provisioned tools are cyclomatic analyzers; cognitive complexity is assessed manually.
- **rust** — clippy only reports `clippy::cognitive_complexity` in a cargo project; a non-cargo rust repo falls back to manual assessment.
- **generic** — never provisioned; complexity is always manual.

Complexity analyzers are a **reviewer-only** capability. They are not invoked anywhere else in the pipeline — no CI status check, no pre-commit hook, and no build-time validation depends on them.

## See also

- [Commands Reference](commands.md#sandman-review) — full `sandman review` flags
- [Configuration](configuration.md) — `review_command`, `review_agent`, `review_model`, `review_variant`, and `parallel_reviews`
- [Portal](portal.md) — watching review runs in the browser
- [Sandman Skills](skills.md) — how skills resolve the review command and run a blind round
- [ADR-0059](../adr/0059-blind-review-as-the-default-pull-request-review.md) — blind review as the default pull-request review
