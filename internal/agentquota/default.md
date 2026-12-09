# Agent quota phrases
#
# Sandman reads this file before every agent launch and every review
# classification, so edits take effect on the next launch without a restart.
#
# Each bullet line (`-`, `*` or `+`, then a space) is one phrase. A phrase is
# matched as a literal, case-insensitive substring of a built-in agent's
# terminal error:
# Claude Code's final `result` record with `is_error: true`, and OpenCode's
# `Error:` line or `error` record. Assistant text, tool output, and custom
# agent commands are never classified.
#
# A recognised phrase makes the Run wait for the provider's usage limit to
# reset instead of spending an ordinary retry. List only limits that reset
# within hours or days; spend and budget limits do not.
#
# Lines starting with `#` are comments and blank lines are ignored. Empty
# phrases, duplicate phrases, and a file without phrases are rejected.
# Delete this file to restore the defaults shipped with Sandman.

# Claude Code 2.1.337 and later name the limit by its window.
- hit your 5-hour limit
- hit your session limit
- hit your weekly limit
- hit your opus limit
- hit your sonnet limit
- fable limit reached

# Wording of earlier Claude Code releases, still seen on older installs.
- claude ai usage limit reached

# OpenCode providers (for example a ChatGPT subscription).
- usage limit has been reached
