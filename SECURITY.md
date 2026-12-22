# Security Policy

## Supported Versions

| Version | Supported          |
| ------- | ------------------ |
| Latest  | :white_check_mark: |
| < Latest| :x:                |

Only the latest released version of Sandman receives security updates. Please ensure you are running the most recent version before reporting a vulnerability.

## Reporting a Vulnerability

**Please do not open public issues for security vulnerabilities.**

Instead, report security issues privately via email to: **sandman.support@gmail.com**

We aim to acknowledge receipt within 48 hours and will work with you to understand and resolve the issue. We follow a 90-day disclosure timeline from the date of acknowledgment.

### What to Include

When reporting a vulnerability, please include:

- A description of the vulnerability and its potential impact
- Steps to reproduce the issue
- The version of Sandman affected
- Any suggested remediation (if you have one)

## Scope

The following are in scope for security reports:

- Arbitrary command execution via malicious agent configuration
- Supply-chain attacks (e.g., via `go install` or dependency compromise)
- Privilege escalation in container sandboxes
- Information disclosure via event logs or worktree artifacts
- Unsafe handling of git credentials or SSH keys in sandboxed environments

## Out of Scope

- Issues in dependencies unless they directly affect Sandman's usage
- Social engineering or phishing attacks against maintainers
- Denial of service via resource exhaustion (unless it causes data loss)

## Security-Related Design Decisions

Sandman executes arbitrary commands configured via YAML and shells out to external tools (`gh`, `git`, and user-configured agent commands). This is an inherently high-trust surface. We mitigate this by:

- Requiring explicit user configuration before any agent is invoked
- Isolating agent execution in dedicated git worktrees
- Supporting optional Docker/Podman sandboxing for additional isolation
- Never executing agent commands without explicit user invocation

## Container Trust Boundary

In container mode the repository root is mounted at `/workspace` and is writable, with these exceptions:

- `.git/hooks/` is mounted read-only, so an agent cannot write into Git's default hook directory.
- `.sandman/` is mounted read-only. Only Sandman on the host writes its configuration, Dockerfile, agent shims, event log and batch state.
- The worktree directory (`worktree_dir`, by default `.sandman/worktrees/`) is mounted writable over `.sandman/`, so agents can edit their worktrees and Tasks.

These read-only mounts apply only when `.git`, `.git/hooks` and `.sandman` are real directories in the repository. A repository whose `.git` is a file (a linked worktree), or whose `.git/hooks` or `.sandman` is a symlink, gets no read-only mount for it.

Everything else stays writable from the container, because agents commit, fetch and push. That includes `.git/config`, the rest of `.git/` (objects, refs, submodules under `.git/modules/`, and each worktree's `config.worktree`) and the main checkout's working tree. `.git` itself is writable, so an agent can also replace it with a copy that holds its own hooks. A container agent can therefore still change what your own Git commands run.

Sandman's own Git commands on the host run with hooks and fsmonitor disabled, do not recurse into submodules, and never let `git gc` prune worktree registrations:

- `core.hooksPath=/dev/null` disables hook files, wherever the configuration points.
- Each hook defined in configuration (`hook.<name>.command`, Git 2.54 and later) is disabled by name, because Git has no switch that disables them all. Sandman reads the names just before each command, from the configuration the command reads and from every file the repository's configuration includes, whatever the include's condition: a Git process the command starts can run where the condition holds, such as the new worktree of `git worktree add`. Sandman opens each included file by the path Git builds for it: Git's own expansion of `~`, `~user` and `%(prefix)/`, and a relative path appended to the including file's directory, never cleaned, so a symbolic link followed by `..` leads where it leads Git. If Sandman cannot tell which file an include names, it refuses to run the command. A hook an agent adds between that read and the command can still run.
- `core.fsmonitor=` disables fsmonitor.
- `submodule.recurse=false` and `fetch.recurseSubmodules=false` keep them out of submodules, whose own configuration an agent can write under `.git/modules/`, so no hook defined there runs. Sandman's fetches therefore no longer fetch submodule commits, and its checkouts and base-branch fast-forward no longer update submodules, even with `submodule.recurse=true`. Your main checkout can show a submodule as modified afterwards; run `git submodule update` to bring it in line. Git also checks each populated submodule for uncommitted changes by starting `git status` inside it, whatever these settings say: from `git status`, the diff commands, and `git checkout` or `git switch` when they report local changes. Sandman stops that check with `--ignore-submodules=dirty` and `-q`, which no repository setting overrides, so it also covers an embedded repository an agent records in the index. Its base-branch fast-forward and pull-request head reconciliation therefore no longer count uncommitted changes inside a submodule as making a checkout dirty; a submodule checked out at another commit than the recorded one still does. Those changes stay as they are, unless the incoming commits put other files in the submodule's place: then the update deletes them, as plain Git does (see [Base branch](docs/usage/configuration.md#base-branch)).
- `gc.worktreePruneExpire=never` keeps worktree registrations.

Sandman's commands still honor the rest of the repository configuration, such as external diff and filter drivers, credential helpers, `core.sshCommand` and remote URLs. Git commands you run yourself honor all of it, including hooks and an fsmonitor an agent set. Before you run Git in a repository that an untrusted container agent used, check that `.git` is the directory you expect, then check `.git/config`, `.git/hooks/`, `.git/modules/*/config`, `.git/modules/*/hooks/` and each `.git/worktrees/*/config.worktree`.

The Git guard that Sandman puts first on the agent's `PATH` prevents accidental worktree pruning. It is not a security boundary: an agent can run another Git executable.

## Attribution

We will publicly credit reporters who responsibly disclose vulnerabilities, unless they prefer to remain anonymous.
