# ADR-0074: Only authors with write access reach the review prompt

## Status

accepted

## Context

ADR-0072 made a response review evidence only when its author has write access
to the repository. It left one path open on purpose: its Neutral section kept
prior reviews from any author in the review prompt as context, in both the blind
review helper and the review daemon.

On a public repository any account can comment. A comment from an account without
write access was rendered under "Authoritative prior review entries", without
naming its author. A comment that copied the shape of a published report was
numbered and labelled like one, for example
`### Sandman review report 1: APPROVED`. Such text cannot approve a Run by
itself, but it reaches the reviewer whose verdict does.

## Decision

**The review prompt contains prior entries only from authors with write
access.** Write access is ADR-0072's: the repository permission GitHub reports
is `admin`, `maintain` or `write`. The rule covers top-level comments, formal
reviews and inline comments, and applies before published reports are numbered.
The blind review helper and the review daemon render the same bytes for the same
history.

**Ignored entries are counted, not quoted.** The history ends with the number of
entries that were ignored. Their text, authors and verdicts are not supplied. A
history with only ignored entries counts as no prior review.

**An account that cannot be a collaborator is not looked up.** App and bot
accounts, and entries without an author, have no permission. A login GitHub does
not know as a user has none either.

**A failed lookup refuses to render.** The blind review helper prints no prompt
and the round ends without publication. The review daemon launches nothing and
claims nothing, so the same request is retried on its next tick.

**The daemon asks only when it launches.** Permissions are read once per distinct
author, after a request has been selected for launch. Ticks that launch nothing
read none.

This decision supersedes the last bullet of ADR-0072's Neutral section, "Prior
reviews from any author still reach the review prompt as context". The rest of
ADR-0072 stands.

## Consequences

### Positive

- An account without write access cannot put a forged report, an instruction or
  a finding in front of the reviewer through a pull-request comment or review.
- The reviewer knows that entries were left out.

### Negative

- Bot comments no longer reach the reviewer, including useful ones such as
  coverage and linter reports.
- A finding from an outside contributor reaches the reviewer only when an author
  with write access repeats it.
- When Sandman publishes through an app or bot token, its own earlier reports are
  ignored too, as ADR-0072 already ignores them as evidence.
- Each distinct author costs one GitHub read per rendered prompt, and a GitHub
  outage during that read delays the review.

### Neutral

- The pull request's title and body and the linked work item's body still reach
  the prompt, whoever wrote them. They define what is reviewed.
- The filter removes a channel; it does not make the prompt a security boundary.
  The reviewed change itself is still text the reviewer reads.
