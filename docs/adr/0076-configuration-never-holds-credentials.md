# ADR-0076: Configuration never holds credentials

## Status

accepted

## Context

A container receives only the host variables Sandman names. The `claude` preset
names `CLAUDE_CODE_OAUTH_TOKEN`; for any other credential, and in the documented
macOS setup even for that one, operators wrote the value into
`agents.<name>.env` in `.sandman/config.yaml`.

The file is gitignored and owner-only, which keeps the value out of Git and away
from other users. It does not protect it from being read for an ordinary reason:
an agent or a person who prints the configuration copies the credential into a
transcript, a log or a chat. Containers can also read `.sandman/`, so every
agent of the repository could read the credentials of all of them.

## Decision

**The configuration names credentials and never holds them.**
`agents.<name>.pass_env` lists host environment variables. Sandman reads the
values when a batch starts and hands them to the agent through the environment
delivery that already keeps values off command lines. Nothing writes them.

**A credential in `agents.<name>.env` makes the configuration fail to load.** It
is recognized by the variable's name (`_TOKEN`, `_KEY`, `_SECRET`,
`_PASSWORD`) or by a known prefix of the value. The error names the key and the
fix. No error repeats a value, or a `pass_env` entry that is not a valid name,
because operators may paste the credential there.

**This is not a config-contract error.** `sandman init` offers to replace a file
that breaks the contract, which would cost the operator every other setting. The
check also runs before the contract checks, so a file with both problems reports
the credential first and init stops.

**A missing variable stops the batch before it starts anything.** Otherwise the
Run would fail later with the agent's own sign-in error.

## Alternatives considered

- **Only warn.** The credential would stay in the file, and warnings of
  unattended runs are rarely read.
- **Pass well-known keys whenever the host exports them.** `ANTHROPIC_API_KEY`
  takes precedence over a Claude subscription, so a forgotten export would
  silently move container runs to API billing.
- **A secrets file outside the repository.** It is one more file that holds
  plain-text credentials, with its own location, permissions and precedence.
- **A command that prints the secret, or a keychain lookup.** The shell already
  does this: `export NAME="$(command)"`.

## Consequences

- Configurations that hold a credential stop loading until the operator moves
  it. This is a breaking change, made while 1.0.0 is a release candidate.
- Recognition is by name and prefix, so it misses some credentials and flags
  some harmless values. A flagged variable can always move to `pass_env`.
- The review daemon reads its environment when it starts and must be restarted
  to see a new value.
- An agent can still read its own environment, which it needs to sign in.
  Protecting credentials from a hostile agent is out of scope.
- Config snapshots under `.sandman/` still copy credential files for containers
  (ADR-0014). This decision covers the configuration file only.
