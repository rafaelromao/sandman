# ADR-0066: Compact the continuation Task above a size budget

## Status

accepted

## Context

Every continuation, retry, context recovery and runtime re-entry sends the Task
(`.sandman/task.md`) back to the agent as its prompt. The Task is the
agent-owned checkpoint, and Sandman preserved all of it except the runtime
sections it composes. Nothing bounded its size. One Run reached 119 KB:

- the agent appended a new checkpoint section on every attempt and prepended to
  `## Next Step` instead of rewriting it (57 KB);
- `## Review Evidence` stored the reviewer's 11 KB report three times (38 KB).

Measured on real sessions of one model, Task text costs about 4.4 bytes per
token, and each session starts with about 22.9k tokens of fixed overhead. That
Run's implementation session began at 48.7k tokens, about 19% of a 250k-token
window, before any work. The agent also rereads the whole Task each time it
updates it.

## Decision

- **Budget.** Implementation launches compact a Task larger than
  `task_compact_bytes` (default 48 KiB, about 11k tokens or 4.5% of a 250k
  window), aiming for three quarters of it. Startup plus one full reread then
  stays under about a quarter of the window. `0` disables the automatic rule;
  other values must be at least 32 KiB because the built-in template alone is
  about 24 KB. A useful guide is about 0.2 bytes per token of context window.
- **Deterministic and lossless.** Sandman never asks an agent to summarise the
  Task. It writes the complete Task to a new file under
  `.sandman/task-history/` in the worktree before writing the compacted one,
  and names that file in a `## Sandman Task History` section. An archive is
  published by hard-linking a complete temp file and never replaces an
  existing file; a second compaction in the same second takes the next free
  name, and a file system without hard links fails the archive. The section
  ends with a marker, so a later compaction replaces only what Sandman wrote
  and treats text after it as the agent's. Archives are created and removed
  only inside the worktree, so a symlinked directory that leads out of it is
  an archive failure. An archive failure launches the Task unchanged. An abort
  before the launcher starts commits nothing, whether compaction was automatic
  or requested: neither sandbox spawns a process for a cancelled caller, a
  compacted Task is restored and its archive removed, and a `--compact`
  request is not spent.
- **Structure is marked, not inferred.** Telling template, issue and agent text
  apart from headings alone is ambiguous: issue bodies, agent checkpoints and
  edited sections can all reuse template titles. A fresh implementation render
  therefore writes comment markers into the template before substituting
  anything into it, carrying a per-render nonce recorded in
  `.sandman/task-anchors`: above and below the heading of the template's `##
  Next Step`, after the heading of the section that follows it (or with a
  distinct marker when it is last), and after the template and everything
  substituted into it. Only sections Sandman removes and rewrites at launches
  may follow the end marker; it finds them by their `##` text, so an underlined
  title is never one of them. The nonce is written and read inside the worktree
  only, like the archive: a sidecar reached through a symlink leading out of it
  is not written, and it or anything there other than a small regular file
  reads as no markers, without waiting on it. Issue text cannot forge the
  nonce. A Next Step with a placeholder anywhere from its heading to the next
  one is not marked: what it expands to is unknown, and it can be the issue
  body. Neither is one holding or ending at an H1 or underlined heading, in a
  list or quote or not, nor one whose own heading is underlined: where such a
  step ends is not established, and a marker would break an underlined heading
  apart. A marked step keeps its bounds whatever headings the agent adds to it.
  The marker is written twice around the Next Step heading because launches
  rewrite sections: rewriting the one above takes only the upper copy, and an
  agent rewriting the step takes only the lower one. The lower marker names the
  heading right above it; the upper one names the first such heading after it,
  so neither reaches back into the issue. Composing a launch does not read the
  markers, and a marker with another nonce is text.
- **Unmarked Tasks.** A Task without markers, such as one rendered before this
  decision, is never compacted automatically; the run log says that `--continue
  --compact` can. On request it is located only for the built-in layout: the
  template puts the issue body alone under `## Issue Context` before `##
  Runtime Context` and ends with the built-in `## Completion Requirements`, and
  the Task holds the current issue body and those requirements verbatim. Only
  its `## Next Step` section is capped, and only when the Task holds exactly
  one H2 named Next Step before the requirements, however it is written and
  whatever holds it, that one and the template's are written as `##`, neither
  holds or ends at an H1 or underlined heading, and the template's holds no
  placeholder: nothing proves that the sections after it were added by the
  agent rather than the template. This cannot prove that an older template had
  no section after the requirements, which would move into the archive; the
  operator accepts that by asking. Anything else is left unchanged.
- **What moves.** Only what follows the structure is history. The fewest oldest
  sections move for the Task, with a pointer naming exactly what moved, to fit;
  a result that would not be smaller is not written. The located Next Step
  keeps its first 4 KiB, a prefix that never resumes past the cut. It is cut at
  a line break outside code and HTML blocks; when a long line or block would
  leave less than half the limit of text that way, it is cut inside and an open
  block closed, unless the block's delimiter and its closer do not both fit. No
  line is cut so that it opens a fence the whole line did not. An underlined
  heading is such a block, closed with its underline: it is otherwise moved
  whole, never parted from it. A cut whose result, as read back, would keep
  less than half the limit of text leaves the step whole, whatever stops it
  there (a block or heading that cannot be cut inside, or a kept list item), so
  a short lead-in is never all that stays of it. Text is what the Markdown
  blocks hold: quote and list markers, blank lines, rules, empty items, link
  reference definitions and comments are not, though what follows a comment's
  end is. So a comment is never cut into: the step is cut before it, or left
  whole. A cut may still stop short of the limit once half of it holds text.
  The rest of the structure, every `## Plan`, execution checklists, status
  lines and Sandman's sections are kept byte for byte. Those headings are
  recognised indented, with a tab or closing number signs, underlined, inside a
  list item or block quote, in any capitalisation, and with a suffix after
  `Plan` or `Execution Checklist`. An underline is easily written under a line
  by accident, so an underlined one of those that starts a section keeps the
  section above it too. So is a section that holds one of those where it is not
  read as a heading, as in a code or HTML block that swallowed it, in a quote
  or list or not, unless the block is clearly a language-tagged code example
  that starts with that heading while a real one exists. Any section with a
  line a continuation takes for a Runtime Context heading, even inside a code
  block, is also kept, so compaction never moves review settings. How a
  continuation picks the section it writes them to is unchanged: that is
  composition, which reads lines, and compaction does not depend on it.
  Composition and compaction do not read every heading alike, so every section
  that span runs into, as composition reads it, is kept, the pointer goes after
  it, and a compaction that would still change the span is not applied. If an
  agent removes the Next Step markers the step is kept whole; if it removes the
  closing marker and the layout cannot be verified, the Task is left unchanged.
- **Reading.** A CommonMark parser (goldmark, block parsing only) reads the
  Task for the byte offsets of its headings, lists and code and HTML blocks.
  Nothing is rendered: what is written is sliced from the original bytes, and
  reading takes time in proportion to the Task's size. A section starts at
  every H2 written as `##` and indented by at most three spaces, inside a list
  item too, and at every underlined H2 outside lists and block quotes, however
  it is indented. An underlined one following link definitions in their
  paragraph starts at them, because its title may read as a heading only there.
  A line inside a code block, HTML comment or HTML block starts none. A list
  item holding sections counts from its first line, the outermost item's when
  items nest: one that must be kept is kept from that line, and what precedes
  it is moved or cut like any other text, while any other stays with the
  section it begins in. A heading of a section compaction keeps also keeps what
  holds it when it is inside a list item or block quote and starts no section,
  such as an underlined or quoted one, in the same way. Nothing before the
  first section heading of the history is parted, so the pointer never goes
  inside a list there. A code block that crosses the end of the structure stays
  whole, with the pointer after it, and a Next Step whose bounds fall inside a
  code or HTML block is not capped. Next Step is cut by the block ranges of
  that one reading, never by reading a section again, so text read as outside
  any block gets no closing line.
- **Scope.** Only Sandman and the agents it launches read the Task, as text:
  nothing renders it as a page. Compaction therefore preserves its CommonMark
  structure (headings, lists, code blocks and HTML blocks) and does not read
  the HTML inside it. How a browser would show that HTML is out of scope: an
  element such as `<details>`, opened in text that stays and closed in text
  that moves, is left open.
- **Departures from CommonMark.** A top-level fenced code block, or HTML
  comment, raw-text, processing-instruction, declaration or CDATA block, that
  nothing closes is read as text, so a truncated log swallows nothing; a line
  holding only a Sandman marker comment never closes a comment it did not open,
  and the history pointer's closing line closes no block it did not open. An
  ATX heading indented inside a list item still starts a section. Block quotes
  and lists nest at most 64 deep, and link reference definitions are read only
  in paragraphs of at most 64 lines, because both otherwise cost quadratic
  time.
- **Joining what is left.** A blank line is added before a kept underlined
  title, kept list item or quote, or note left after an earlier pointer, whose
  predecessor moved or was cut, so it cannot continue the paragraph, list or
  quote now above it. An indented one, which a list would still take in, also
  gets a `***` rule above it, as does a list that would join a list other than
  its own; items following others of their own list get none. A cut before a
  kept list item backs up as far as needed, even to the start of its list, for
  the item not to end up part of an item left above it, within the half-limit
  rule above. A compaction is not applied unless its result reads as it was put
  together: sections starting, inside a list or not and as deep, lists
  starting, H1 and underlined headings at their levels, headings kept in lists
  and quotes, and code and HTML blocks starting and ending, exactly where they
  were written, and no block left open that was not. Before giving up it cuts
  Next Step only between blocks, then leaves it whole. Titles the pointer lists
  are escaped, so they read as text there: none can open a block or end one
  left open above it. A parser failure leaves the Task unchanged.
- **Where.** Compaction happens once, where the composed Task is written before
  an implementation launch, so every continuation path shares it. Reviews,
  quota probes of the reviewer, health repairs and other prompt-only launches
  are never compacted.
- **On request.** `sandman run --continue --compact` asks the first
  implementation launch of each continued issue the operator selected to
  compact its Task, even under the threshold, aiming for the same size.
  Selecting a Specification selects the issues it expands to. The request
  travels with the admitted row and is spent by its first launch, so a start
  refused before then changes no Task, and retries and later re-entries follow
  the threshold. Ready continuations and dependencies added to the batch are
  left to the automatic rule. The CLI itself writes no Task. A restart before
  the first launch drops the request. Command and environment validation and
  opening the required run log all happen before the continuation Task or
  archive is written. If the sandbox definitively refuses to spawn that
  launch, Sandman restores the previous Task, whether or not anything moved,
  and removes any unused archive. An automatic compaction is not rolled back:
  like the uncompacted Task, the compacted one stays with its archive, and the
  next attempt reads from it what was composed, such as review evidence or the
  recovery guard. It retains the archive if restoration fails or the launcher
  started. A failed atomic Task write also removes the unused archive; the run
  log reports success only once the launch is no longer subject to this
  rollback.
- **At the source.** Review evidence stores each long repeated string once,
  referring later copies to the first by JSON pointer. The shared skills ask
  the agent to keep the Task a current-state checkpoint.

This amends the continuation Task ownership rule: Sandman preserves all Task
content except what compaction moves into the archive.

## Consequences

Long Runs keep a bounded prompt, and nothing is lost. The heuristics (later
sections are newer, the beginning of `## Next Step` is current) can keep an
older checkpoint or move a newer one; the archive and the live repository
cover both cases. A line of `---` written directly under text makes that text a
heading, as it renders, even inside a `## Plan`: the plan ends there, and what
follows is history.

The built-in template and a current review report are kept, so a Task with a
large report can stay above the target. A replay with that Task's shape,
marked as a fresh render (98 KB once its review report is stored once),
launches at about 46 KB. The real 119 KB Task predates the markers: it is
compacted only on request, to 93 KB, of which 38 KB is review evidence the old
code stored three times. With session reuse, the agent's earlier conversation
still holds the old Task; compaction shrinks only the file and the new prompt.
