# Security Policy

## Supported Versions

| Version          | Supported          |
| ---------------- | ------------------ |
| Latest release   | :white_check_mark: |
| Earlier releases | :x:                |

Only the latest released version of Sandman receives security updates. There is no stable release yet: every [release](https://github.com/rafaelromao/sandman/releases) is a release candidate (`v1.0.0-rc.<n>`), and until the first stable one the newest release candidate is the supported version. Please ensure you are running the most recent version before reporting a vulnerability.

## Reporting a Vulnerability

**Please do not open public issues for security vulnerabilities.**

Instead, report security issues privately via email to: **sandman.support@gmail.com**

You can also [report them privately on GitHub](https://github.com/rafaelromao/sandman/security/advisories/new).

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
- Unsafe handling of credentials in sandboxed environments, including everything a container is given: git credentials, SSH keys, `gh` and agent configuration, OpenCode's data directory, and environment variables passed to the agent
- The installer (`scripts/install.sh`)
- Image scaffolding: the Dockerfile that `sandman init` generates, and what it downloads and installs

[Container Trust Boundary](#container-trust-boundary) describes what a container can read and change by design, and which limitations Sandman accepts.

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

Sandman's own Git commands on the host run with hooks and fsmonitor disabled, start no Git process in a submodule, and never let `git gc` prune worktree registrations:

- `core.hooksPath=/dev/null` disables hook files, wherever the configuration points.
- Each hook defined in configuration (`hook.<name>.command`, Git 2.54 and later) is disabled by name, because Git has no switch for all of them that an agent cannot bypass. Just before each command that can start a hook, Sandman has Git list the names in the configuration of the repository and worktree the command runs in. If that fails, Sandman refuses to run the command. A hook that becomes visible after that can still run; see the accepted limitation below.
- `core.fsmonitor=` disables fsmonitor.
- `gc.worktreePruneExpire=never` keeps worktree registrations.

A Git process that a command starts in another worktree or in a submodule, or after it has switched branches or written files, can read other configuration, whose hooks these settings do not disable. Sandman therefore runs only a fixed list of Git commands on the host, each with the options that keep it from starting such a process, and refuses any other:

- `git worktree add` runs with `--no-checkout`. Sandman checks the branch out with a second command in the new worktree, after listing the hooks configured there.
- `-q` (`git checkout`), `--no-stat` and `--no-autostash` (`git merge --ff-only`) stop Git from reading more commits or starting other work once the branch or the files have changed. `maintenance.auto=false` stops a fast-forward from starting Git's automatic maintenance; the fetch before it still does.
- Git applies a merge autostash that is already there whatever these options say, which starts Git in each populated submodule. Sandman therefore looks for one just before a fast-forward and does not update that checkout while it is there: base sync leaves the base branch alone and warns, and pull-request head reconciliation fails. `git merge --quit` moves the autostash to the stash list.
- `submodule.recurse=false` and `fetch.recurseSubmodules=false` stop recursion into submodules. Sandman's fetches therefore no longer fetch submodule commits, and its checkouts and base-branch fast-forward no longer update submodules, even with `submodule.recurse=true`. Your main checkout can show a submodule as modified afterwards; run `git submodule update` to bring it in line.
- `--ignore-submodules=dirty` (`git status`, `git diff`), `-q` (`git checkout --detach`) and `-f` (`git rm --cached`, in `sandman init`) stop Git from looking for uncommitted changes inside each populated submodule, and `diff.submodule=short` from reading a changed submodule's commits. No repository setting overrides them, so they also cover an embedded repository an agent records in the index. The base-branch fast-forward and pull-request head reconciliation therefore no longer count uncommitted changes inside a submodule as making a checkout dirty; a submodule checked out at another commit than the recorded one still does. Those changes stay as they are, unless the incoming commits put other files in the submodule's place: then the update deletes them, as plain Git does (see [Base branch](docs/usage/configuration.md#base-branch)).

A fetch also starts Git in a repository that this one borrows objects from (`objects/info/alternates`) and in one that a remote names by its path. Those two processes only list refs and send objects, which runs no hook in current Git versions.

**Accepted limitation:** any hook that becomes visible while a host Git command is already running can still run on the host, in a Git process that command starts. A hook can become visible because an agent changes the configuration at that moment, or because the command itself switches to a branch or writes a file that the configuration includes, which an agent can prepare in advance. Git has no option that stops every such process. Examples are the `git fetch` of a missing object during a checkout in a partial clone, the `git stash` that saves an existing merge autostash, and the `git gc` that a fetch can leave running in the background. Sandman's maintainer accepted this for every case that fits the rule, because an agent that can prepare one can already name a filter driver in `.git/config`, which the same checkouts run. An autostash that an agent adds between Sandman's check and the fast-forward has the same effect.

Sandman's commands still honor the rest of the repository configuration, such as external diff and filter drivers, credential helpers, `core.sshCommand`, `gc.recentObjectsHook` and remote URLs. Each of these can name a program that Git runs. Git commands you run yourself honor all of it, including hooks and an fsmonitor an agent set. Before you run Git in a repository that an untrusted container agent used, check that `.git` is the directory you expect, then check `.git/config`, `.git/hooks/`, `.git/modules/*/config`, `.git/modules/*/hooks/` and each `.git/worktrees/*/config.worktree`.

### Credential snapshots

A container gets copies of your agent config, Git and `gh` configuration (with the `gh` token filled in) and, for an SSH remote, `~/.ssh`. The copies are in `.sandman/batches/<batch-id>/config/`, or `config/` in the Run's folder for a review.

- Only your user can read them on the host: directories are `0700` and files `0600` from the moment they are created. A file that its owner can execute keeps that bit (`0700`), because agents run hook and plugin scripts from their config.
- The copy of `~/.ssh` leaves out `authorized_keys`, `authorized_keys2`, `environment` and `rc`, which only an SSH server reads. The rest is copied, not just the key of the current remote. Which key, certificate, `known_hosts` or included file a connection needs depends on your SSH configuration, `core.sshCommand` and the other hosts an agent reaches, and signing commits with SSH needs a key that no remote names. Leaving out a file that one of these needs would break the Run.
- The copies are deleted when the batch or review ends. After a crash, the next `sandman run`, `sandman clean --stale`, `sandman clean --all` or review daemon start deletes them once the process that made them is gone. If the host name has changed since, or the crash was on another host, it takes `sandman clean --stale` or `--all`, which first records the crashed Runs as ended. A copy it cannot prove unused or cannot delete is named in a warning; see [Config snapshot sweep](docs/architecture/disk-layout.md#config-snapshot-sweep).
- A crash while the review daemon probes whether a usage limit has ended leaves copies in a `sandman-config-*` folder in the system's temporary directory. They are private to your user, but no command deletes them yet.
- File modes do not separate containers from each other. The repository is mounted at `/workspace`, so an agent can read the snapshots of other batches that are running. Give the agents of one repository only credentials that all of them may use.

The Git guard that Sandman puts first on the agent's `PATH` prevents accidental worktree pruning. It is not a security boundary: an agent can run another Git executable.

## Attribution

We will publicly credit reporters who responsibly disclose vulnerabilities, unless they prefer to remain anonymous.
