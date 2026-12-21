# ADR-0072: Review evidence only from authors with write access

## Status

accepted

## Context

ADR-0059 accepted that anyone able to comment on a pull request could approve it:
its Trust model section did not filter the author of a blind publication,
consistent with informal approval, and named the cost ("operators must treat
pull-request comment permission as review permission"). ADR-0052 kept the
delegated-review classification free of an author filter for the same reason.

On a public repository any GitHub account can comment. A comment that says
"approved", a copied blind publication bound to the current head, or a
`CHANGES_REQUESTED` review from an unrelated account could then approve the Run
for merge or steer the implementor with text that reaches its resume prompt.
Required checks and a clean merge state still gate the merge, but the review
gate itself did not mean "a reviewer approved this".

## Decision

**A response is review evidence only when its author has write access to the
repository.** Write access means the repository permission GitHub reports for
the author is `admin`, `maintain` or `write`. The rule applies to every surface a
decision reads: top-level comments (informal approval and informal feedback),
formal reviews, inline comments, review daemon publications answering a
delegated request, and blind-review publications.

**Permissions come from GitHub, once per author per Run.** The runtime asks
GitHub for the author's repository permission through the GitHub client and
keeps the answer for the Run, so later polls and the sessions of a
released-capacity wait do not ask again. A login GitHub does not know as a user
has no permission. An app or bot account has no collaborator permission, so its
responses do not count.

**Other authors' responses are diagnostics only.** They never enter the sources a
decision reads, so they cannot approve, request changes, relay feedback, change
response counts or settle a request. The classification lists them as ignored
responses with their source, id, author, permission and timestamp, never their
body, so nothing such an author wrote reaches a resume prompt.

**A failed lookup never approves.** When an author's permission cannot be read,
the observation persists nothing and the Run waits under the existing
`github-unavailable` recovery, with its bounded attempts and terminal
`GATE_LOOKUP_FAILED`. The next successful lookup decides as normal.

**Classifications from before the check cannot decide.** Every classification
written after the check carries a marker. A retained classification without it,
persisted by an earlier binary or imported from legacy sidecars, yields no
approval, requested changes or feedback until a live observation replaces it.

**Blind review selects the newest writer's publication.** The newest
current-head blind publication whose author has write access decides. A newer
publication from another author neither approves nor overrides it. The Run's own
publication qualifies when `gh` signs in as the operator's user account, which
pushes and merges and so has write access. An app or bot token publishes as an
app, which has no collaborator permission, so its blind publications never
count.

**The standalone review skills follow the same rule.** The standalone observer
looks up each in-window author and drops other authors' responses from its
classification, and the review-cycle, blind-review, merge and run skills judge
approval and feedback only from authors with write access.

This decision supersedes the Trust model section of ADR-0059 and ADR-0052's
statement that classification adds no author-based response filter. The rest of
both ADRs stands.

## Consequences

### Positive

- An account without write access can no longer approve a Run, request changes
  on it, or put text in front of the implementor through a review response.
- A copied blind publication from another account is not evidence.
- The decision is visible: ignored responses stay in the retained
  classification as diagnostics.

### Negative

- A reviewer account without write access stops counting. A delegated review
  answered only by such an account waits until the request deadline and then
  follows the review-timeout path. Remedy: give the reviewer account write
  access, or use blind review.
- App and bot reviewers stop counting, including a GitHub Action that answers a
  configured review command, because GitHub reports no collaborator permission
  for them. Remedy: a reviewer user account with write access, or blind review.
- Each new author costs one GitHub read per Run, and a GitHub outage during that
  read delays the decision.
- A permission change applies to a Run after a restart or `--continue`.

### Neutral

- A trigger-prefixed comment from an account without write access is still
  registered as a new review request. It cannot approve or relay feedback.
- Prior reviews from any author still reach the review prompt as context, in
  both the blind review helper and the review daemon.
