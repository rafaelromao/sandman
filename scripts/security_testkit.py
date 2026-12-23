"""Disposable-repository harness for the secret-scan gate tests.

The production scripts and scanner configuration are copied into a throwaway
Git repository, so the real gate runs against fixtures instead of this
checkout. Stub scanners record how they were invoked without ever scanning.
"""
import json
import os
import shutil
import subprocess
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
PRODUCTION_FILES = (
    "scripts/security_check.sh",
    "scripts/security_policy.py",
    "scripts/security_report.py",
    ".gitleaks.toml",
)
AUTHOR = ("-c", "user.name=Security test", "-c", "user.email=test@example.invalid")

STUB_GITLEAKS = """#!/usr/bin/env python3
import json, os, sys
stub = os.environ["STUB_DIR"]
config = json.load(open(stub + "/gitleaks.json"))
args = sys.argv[1:]
call = {"argv": args, "env": {k: v for k, v in os.environ.items() if k.startswith("GITLEAKS_")}}
if "--gitleaks-ignore-path" in args:
    call["ignore"] = open(args[args.index("--gitleaks-ignore-path") + 1]).read()
with open(stub + "/gitleaks.calls", "a") as calls:
    calls.write(json.dumps(call) + "\\n")
if config.get("report") is not None and "--report-path" in args:
    open(args[args.index("--report-path") + 1], "w").write(config["report"])
sys.stdout.write(config.get("output", ""))
sys.stderr.write(config.get("output", ""))
sys.exit(config.get("exit", 0))
"""

# The toolchain the fixture's .go-version names, and a newer Go that a contributor has on PATH.
# Both are synthetic, so nothing passes by naming the repository's real version.
PINNED_GO = "1.90.2"
NEWER_GO = "1.91.0"

# Selects a toolchain as the real command does: GOTOOLCHAIN picks one unless modules are off, and an
# inherited GOROOT survives only when no switch happens.
STUB_GO = """#!/bin/sh
own=go@VERSION@
goroot=${GOROOT:-$STUB_DIR/toolchains/$own}
case "$GO111MODULE/$GOTOOLCHAIN" in
  off/* | */ | */auto | */local | */"$own") ;;
  *)
    goroot=$STUB_DIR/toolchains/$GOTOOLCHAIN
    if [ ! -d "$goroot" ]; then
      echo "go: download $GOTOOLCHAIN: toolchain not available" >&2
      exit 1
    fi
    ;;
esac
[ "$*" = "env GOROOT" ] || exit 2
echo "$goroot"
"""

STUB_GOVULNCHECK = """#!/bin/sh
echo govulncheck >> "$STUB_DIR/govulncheck.calls"
basename "$(go env GOROOT)" >> "$STUB_DIR/govulncheck.libraries"
echo "$STUB_OUTPUT" >&2
exit "$STUB_GOVULNCHECK_EXIT"
"""

STUB_GOFMT = """#!/bin/sh
echo "@VERSION@ $*" >> "$STUB_DIR/gofmt.calls"
@FLAGGED@
"""


def git(directory, *args):
    return subprocess.run(["git", *AUTHOR, *args], cwd=directory, check=True, capture_output=True, text=True).stdout


class Workspace:
    """A temporary repository with the production gate copied in and stub scanners on PATH."""

    def __init__(self, exceptions="[]"):
        self._tmp = tempfile.TemporaryDirectory()
        base = Path(self._tmp.name)
        self.repo = base / "repo"
        self.stubs = base / "stubs"
        self.repo.mkdir()
        self.stubs.mkdir()
        git(self.repo, "init", "-q", "-b", "main")
        self.install_tooling(self.repo, exceptions)
        self.configure_gitleaks()
        self.configure_govulncheck()
        self.configure_go(NEWER_GO)

    def close(self):
        self._tmp.cleanup()

    @staticmethod
    def install_tooling(repo, exceptions="[]"):
        for relative in PRODUCTION_FILES:
            target = Path(repo, relative)
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy(ROOT / relative, target)
        Path(repo, ".go-version").write_text(PINNED_GO + "\n")
        Path(repo, ".github").mkdir(exist_ok=True)
        Path(repo, ".github/security-exceptions.json").write_text(exceptions)

    def commit(self, relative, content, message="fixture"):
        target = self.repo / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content)
        git(self.repo, "add", "--", relative)
        git(self.repo, "commit", "-q", "-m", message)
        return git(self.repo, "rev-parse", "HEAD").strip()

    def configure_gitleaks(self, **config):
        scanner = self.stubs / "gitleaks"
        scanner.write_text(STUB_GITLEAKS)
        scanner.chmod(0o755)
        (self.stubs / "gitleaks.json").write_text(json.dumps(config))

    def configure_govulncheck(self, exit_code=0, output=""):
        tool = self.stubs / "govulncheck"
        tool.write_text(STUB_GOVULNCHECK)
        tool.chmod(0o755)
        self._govulncheck = {"STUB_GOVULNCHECK_EXIT": str(exit_code), "STUB_OUTPUT": output}

    def configure_go(self, version, available=(PINNED_GO,)):
        """Put a Go of this version on PATH, with its gofmt, that can switch to the available toolchains.

        Every gofmt but the pinned one flags a file, as a newer release does here.
        """
        shutil.rmtree(self.stubs / "toolchains", ignore_errors=True)
        for toolchain in {version, *available}:
            (self.stubs / "toolchains" / f"go{toolchain}" / "bin").mkdir(parents=True)
            self.configure_gofmt(toolchain, flagged="" if toolchain == PINNED_GO else "formatted_differently.go")
        go = self.stubs / "go"
        go.write_text(STUB_GO.replace("@VERSION@", version))
        go.chmod(0o755)
        (self.stubs / "gofmt").unlink(missing_ok=True)
        (self.stubs / "gofmt").symlink_to(self.stubs / "toolchains" / f"go{version}" / "bin/gofmt")

    def configure_gofmt(self, version, flagged=""):
        formatter = self.stubs / "toolchains" / f"go{version}" / "bin/gofmt"
        output = f"echo {flagged}" if flagged else ""
        formatter.write_text(STUB_GOFMT.replace("@VERSION@", version).replace("@FLAGGED@", output))
        formatter.chmod(0o755)

    def inherited_go_settings(self):
        """Settings in a contributor's environment that steer the real go command to another toolchain."""
        return {
            "local toolchain only": {"GOTOOLCHAIN": "local"},
            "another toolchain": {"GOTOOLCHAIN": f"go{NEWER_GO}"},
            "modules off": {"GO111MODULE": "off"},
            "another GOROOT": {"GOROOT": str(self.stubs / "toolchains" / f"go{NEWER_GO}")},
        }

    def scanner_calls(self):
        path = self.stubs / "gitleaks.calls"
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def govulncheck_calls(self):
        path = self.stubs / "govulncheck.calls"
        return path.read_text().splitlines() if path.exists() else []

    def scanned_libraries(self):
        """The toolchain whose standard library each govulncheck run loaded."""
        path = self.stubs / "govulncheck.libraries"
        return path.read_text().splitlines() if path.exists() else []

    def gofmt_calls(self):
        """Each gofmt run as its Go version and arguments."""
        path = self.stubs / "gofmt.calls"
        return path.read_text().splitlines() if path.exists() else []

    def _without_scanner(self, entry):
        """A PATH entry that offers everything the directory does except gitleaks.

        A package manager installs the scanner beside bash and git, so dropping the
        whole directory would hide the shell the gate needs. Mirror the directory
        with symlinks and leave the scanner out instead.
        """
        if not entry or not shutil.which("gitleaks", path=entry):
            return entry
        mirror = self.stubs.parent / f"path-without-gitleaks-{len(os.listdir(self.stubs.parent))}"
        mirror.mkdir()
        for name in os.listdir(entry):
            if name != "gitleaks":
                (mirror / name).symlink_to(Path(entry, name))
        return str(mirror)

    def run(self, *args, env=None, scanner="stub", repo=None):
        """Run the production script. scanner is "stub", "real" (whatever is on PATH) or "absent"."""
        environment = dict(os.environ)
        for name in [name for name in environment if name.startswith(("GITLEAKS_", "SECRET_", "STUB_"))]:
            del environment[name]
        search = environment["PATH"].split(os.pathsep)
        if scanner in ("real", "absent"):
            (self.stubs / "gitleaks").unlink(missing_ok=True)
        if scanner == "absent":
            search = [self._without_scanner(entry) for entry in search]
        # The stub directory comes first so the recorded govulncheck always wins; it
        # supplies gitleaks only for "stub", and otherwise leaves the search to PATH.
        search.insert(0, str(self.stubs))
        environment["PATH"] = os.pathsep.join(search)
        environment["STUB_DIR"] = str(self.stubs)
        environment.update(self._govulncheck)
        environment.update(env or {})
        return subprocess.run(
            ["bash", "scripts/security_check.sh", *args],
            cwd=repo or self.repo,
            env=environment,
            capture_output=True,
            text=True,
        )
