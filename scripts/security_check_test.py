"""Exercise the secret-scan gate and diagnostic through the production script.

Stub scanners record argv and exit codes; nothing here scans real secrets, and
no synthetic diagnostic may ever reach the script's public output.
"""
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from security_testkit import NEWER_GO, PINNED_GO, ROOT, Workspace, git

PRIVATE_DIAGNOSTIC = "SYNTHETIC_PRIVATE_DIAGNOSTIC"


def option(call, name):
    return call["argv"][call["argv"].index(name) + 1]


class WorkspaceCase(unittest.TestCase):
    def setUp(self):
        self.workspace = Workspace()
        self.addCleanup(self.workspace.close)
        self.workspace.commit("README.md", "fixture\n")

    def unavailable_toolchains(self):
        """Put the fixture in each state where the pinned toolchain cannot be used, with only that cause."""
        version_file = self.workspace.repo / ".go-version"
        self.workspace.configure_go(NEWER_GO, available=())
        yield "not downloaded"
        self.workspace.configure_go(NEWER_GO)
        version_file.write_text(f"{PINNED_GO} or later\n")
        yield "malformed version"
        version_file.unlink()
        yield "no version file"


class GateTest(WorkspaceCase):
    def test_gate_scans_full_history_with_fixed_arguments(self):
        result = self.workspace.run(env={"SECRET_SCOPE": "HEAD~1..HEAD", "GITLEAKS_CONFIG_TOML": "[allowlist]"})
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        (call,) = self.workspace.scanner_calls()
        self.assertEqual(call["argv"][0], "git")
        self.assertIn("--no-banner", call["argv"])
        self.assertEqual(option(call, "--config"), ".gitleaks.toml")
        self.assertEqual(option(call, "--exit-code"), "1")
        self.assertEqual(option(call, "--report-format"), "json")
        self.assertIn("--redact=100", call["argv"])
        self.assertIn("--ignore-gitleaks-allow", call["argv"])
        self.assertIn("--log-opts=--all", call["argv"])
        self.assertEqual(call["env"], {})
        self.assertEqual(self.workspace.govulncheck_calls(), ["govulncheck"])

    def test_findings_fail_with_sanitized_metadata_and_the_real_reproduction_command(self):
        commit = "b" * 40
        report = json.dumps(
            [{"Commit": commit, "File": "internal/cmd/x_test.go", "RuleID": "generic-api-key", "StartLine": 7, "Match": "MATCH_FRAGMENT", "Secret": "REDACTED"}]
        )
        self.workspace.configure_gitleaks(exit=1, report=report, output=PRIVATE_DIAGNOSTIC)
        result = self.workspace.run()
        public = result.stdout + result.stderr
        self.assertEqual(result.returncode, 1)
        self.assertIn("make security-secrets", public)
        self.assertNotIn("gitleaks git", public)
        self.assertIn("Secret scan reported 1 finding(s).", public)
        self.assertIn(f"  {commit}:internal/cmd/x_test.go:generic-api-key:7", public)
        for private in (PRIVATE_DIAGNOSTIC, "MATCH_FRAGMENT"):
            self.assertNotIn(private, public)

    def test_only_the_scanner_exit_code_decides_the_verdict(self):
        findings = json.dumps([{"Commit": "c" * 40, "File": "a.go", "RuleID": "r", "StartLine": 1}])
        cases = {
            "clean": (dict(exit=0, report="[]"), 0),
            "clean exit ignores a report that claims findings": (dict(exit=0, report=findings), 0),
            "clean exit ignores a malformed report": (dict(exit=0, report="not json"), 0),
            "findings": (dict(exit=1, report=findings), 1),
            "findings exit with an empty report still fails": (dict(exit=1, report="[]"), 1),
            "fatal error without a report": (dict(exit=1), 1),
            "scanner error": (dict(exit=2, report="[]"), 1),
            "killed scanner": (dict(exit=137), 1),
        }
        for name, (config, expected) in cases.items():
            with self.subTest(name):
                self.workspace.configure_gitleaks(output=PRIVATE_DIAGNOSTIC, **config)
                result = self.workspace.run()
                self.assertEqual(result.returncode, expected, result.stdout + result.stderr)
                self.assertNotIn(PRIVATE_DIAGNOSTIC, result.stdout + result.stderr)

    def test_missing_scanner_fails_instead_of_passing(self):
        result = self.workspace.run(scanner="absent")
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn("gitleaks is not installed", result.stdout)

    def test_a_missing_scanner_is_reported_when_it_was_installed_beside_the_other_tools(self):
        # A package manager puts gitleaks in the directory that also holds bash and git.
        # Hiding the scanner must not hide them, or the gate fails for the wrong reason.
        shared = Path(self.workspace.stubs).parent / "shared-bin"
        shared.mkdir()
        tool_dirs = {Path(shutil.which(tool)).parent for tool in ("bash", "git", "python3", "mktemp")}
        for directory in tool_dirs:
            for name in os.listdir(directory):
                if not os.path.lexists(shared / name):
                    (shared / name).symlink_to(directory / name)
        (shared / "gitleaks").unlink(missing_ok=True)
        (shared / "gitleaks").write_text("#!/bin/sh\nexit 0\n")
        (shared / "gitleaks").chmod(0o755)
        with mock.patch.dict(os.environ, {"PATH": str(shared)}):
            result = self.workspace.run(scanner="absent")
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn("gitleaks is not installed", result.stdout)

    def test_vulnerability_scan_failures_propagate_without_echoing_output(self):
        for govulncheck_exit, scanner_exit, expected in ((0, 0, 0), (2, 0, 1), (0, 2, 1), (2, 2, 1)):
            with self.subTest(govulncheck=govulncheck_exit, gitleaks=scanner_exit):
                self.workspace.configure_govulncheck(exit_code=govulncheck_exit, output=PRIVATE_DIAGNOSTIC)
                self.workspace.configure_gitleaks(exit=scanner_exit, output=PRIVATE_DIAGNOSTIC)
                result = self.workspace.run()
                self.assertEqual(result.returncode, expected, result.stdout + result.stderr)
                self.assertNotIn(PRIVATE_DIAGNOSTIC, result.stdout + result.stderr)

    def test_vulnerability_scan_uses_the_pinned_go_whichever_newer_go_is_on_path(self):
        for on_path in (PINNED_GO, NEWER_GO, "2.0.1"):
            with self.subTest(on_path=on_path):
                self.workspace.configure_go(on_path)
                result = self.workspace.run()
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(self.workspace.scanned_libraries()[-1], f"go{PINNED_GO}")

    def test_inherited_go_settings_cannot_change_the_scanned_library(self):
        for on_path in (PINNED_GO, NEWER_GO):
            self.workspace.configure_go(on_path, available=(PINNED_GO, NEWER_GO))
            for name, settings in self.workspace.inherited_go_settings().items():
                with self.subTest(on_path=on_path, inherited=name):
                    result = self.workspace.run(env=settings)
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertEqual(self.workspace.scanned_libraries()[-1], f"go{PINNED_GO}")

    def test_an_unavailable_toolchain_is_named_instead_of_reported_as_a_vulnerability(self):
        for cause in self.unavailable_toolchains():
            with self.subTest(cause):
                scans = len(self.workspace.scanner_calls())
                result = self.workspace.run()
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                self.assertIn("::error::Go vulnerability scan could not run", result.stdout)
                self.assertIn(".go-version", result.stdout)
                self.assertNotIn("reachable vulnerabilities", result.stdout)
                self.assertEqual(self.workspace.govulncheck_calls(), [])
                self.assertEqual(len(self.workspace.scanner_calls()), scans + 1, "the secret scan still runs")

                diagnostic = self.workspace.run("secrets")
                self.assertEqual(diagnostic.returncode, 0, diagnostic.stdout + diagnostic.stderr)

    def test_gate_accepts_no_arguments_so_it_cannot_be_narrowed(self):
        for arguments in (("HEAD~1..HEAD",), ("--no-exceptions",), ("secrets-scope", "x"), ("--all",)):
            with self.subTest(arguments=arguments):
                result = self.workspace.run(*arguments)
                self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
                self.assertIn("Usage:", result.stderr)
        self.assertEqual(self.workspace.scanner_calls(), [])
        self.assertEqual(self.workspace.govulncheck_calls(), [])


class DiagnosticTest(WorkspaceCase):
    def test_secrets_mode_scans_only_secrets_with_the_gate_arguments(self):
        self.workspace.configure_gitleaks(exit=0, report="[]")
        gate = self.workspace.run()
        (gate_call,) = self.workspace.scanner_calls()
        self.assertEqual(gate.returncode, 0)

        diagnostic = self.workspace.run("secrets")
        gate_call_again, diagnostic_call = self.workspace.scanner_calls()
        self.assertEqual(diagnostic.returncode, 0, diagnostic.stdout + diagnostic.stderr)
        self.assertEqual(self.workspace.govulncheck_calls(), ["govulncheck"], "diagnostic must not run govulncheck")
        self.assertEqual(normalized(diagnostic_call), normalized(gate_call_again))
        self.assertEqual(diagnostic_call["ignore"], gate_call["ignore"])
        self.assertIn("not the CI gate", diagnostic.stdout)

    def test_scope_narrows_the_diagnosis_only(self):
        self.workspace.configure_gitleaks(exit=0, report="[]")
        self.workspace.commit("second.md", "second\n")
        result = self.workspace.run("secrets", "HEAD~1..HEAD")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        (call,) = self.workspace.scanner_calls()
        self.assertIn("--log-opts=HEAD~1..HEAD", call["argv"])
        self.assertNotIn("--log-opts=--all", call["argv"])
        self.assertIn("scope HEAD~1..HEAD", result.stdout)

    def test_no_exceptions_only_removes_the_exception_list(self):
        fingerprint = "d" * 40 + ":internal/cmd/x_test.go:generic-api-key:7"
        self.workspace.install_tooling(
            self.workspace.repo,
            json.dumps([{"fingerprint": fingerprint, "owner": "o", "rationale": "r", "expires": "2999-01-01"}]),
        )
        self.workspace.configure_gitleaks(exit=0, report="[]")
        self.workspace.run("secrets")
        self.workspace.run("secrets", "--no-exceptions")
        with_exceptions, without = self.workspace.scanner_calls()
        self.assertEqual(with_exceptions["ignore"], fingerprint + "\n")
        self.assertEqual(without["ignore"], "")
        self.assertEqual(normalized(without), normalized(with_exceptions))

    def test_unsafe_or_unknown_scopes_are_rejected_before_any_scan(self):
        rejected = [
            ("--output=/tmp/escape",),
            ("-n1",),
            ("--all",),
            ("HEAD HEAD~1",),
            ("HEAD;id",),
            ("$(id)",),
            ("HEAD\nHEAD",),
            ("no-such-revision",),
            ("",),
            ("HEAD", "HEAD"),
            ("HEAD", "--no-exceptions"),
            ("--no-exceptions", "--no-exceptions"),
            ("--unknown",),
        ]
        for arguments in rejected:
            with self.subTest(arguments=arguments):
                result = self.workspace.run("secrets", *arguments)
                self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
                self.assertIn("Usage:", result.stderr)
        self.assertEqual(self.workspace.scanner_calls(), [])

    def test_real_refs_that_look_like_options_or_shell_text_are_rejected(self):
        for name in ("-n1", "a;b", "a$b"):
            git(self.workspace.repo, "update-ref", f"refs/tags/{name}", "HEAD")
            with self.subTest(name=name):
                result = self.workspace.run("secrets", name)
                self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertEqual(self.workspace.scanner_calls(), [])

    def test_shallow_clones_fail_closed_unless_the_diagnosis_is_scoped(self):
        self.workspace.commit("second.md", "second\n")
        shallow = self.workspace.repo.parent / "shallow"
        git(self.workspace.repo.parent, "clone", "-q", "--depth", "1", f"file://{self.workspace.repo}", str(shallow))
        Workspace.install_tooling(shallow)
        self.workspace.configure_gitleaks(exit=0, report="[]")

        for arguments in ((), ("secrets",), ("secrets", "--no-exceptions")):
            with self.subTest(arguments=arguments):
                result = self.workspace.run(*arguments, repo=shallow)
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                self.assertIn("shallow", result.stdout)
                self.assertIn("git fetch --unshallow", result.stdout)
        self.assertEqual(self.workspace.scanner_calls(), [], "a shallow history must never be scanned as complete")

        scoped = self.workspace.run("secrets", "HEAD", repo=shallow)
        self.assertEqual(scoped.returncode, 0, scoped.stdout + scoped.stderr)
        self.assertEqual(len(self.workspace.scanner_calls()), 1)


class MakeAndWorkflowWiringTest(WorkspaceCase):
    def make(self, *arguments, env=None):
        environment = os.environ | {"PATH": f"{self.workspace.stubs}{os.pathsep}{os.environ['PATH']}", "STUB_DIR": str(self.workspace.stubs)}
        environment.update(self.workspace._govulncheck)
        for name in [name for name in environment if name.startswith(("GITLEAKS_", "SECRET_"))]:
            del environment[name]
        environment.update(env or {})
        return subprocess.run(
            ["make", "-s", "-f", str(ROOT / "Makefile"), "-C", str(self.workspace.repo), *arguments],
            env=environment,
            capture_output=True,
            text=True,
        )

    def test_fmt_check_gives_the_verdict_of_the_pinned_gofmt(self):
        for on_path in (PINNED_GO, NEWER_GO):
            self.workspace.configure_go(on_path, available=(PINNED_GO, NEWER_GO))
            for name, settings in {"nothing": {}, **self.workspace.inherited_go_settings()}.items():
                with self.subTest(on_path=on_path, inherited=name):
                    result = self.make("fmt-check", env=settings)
                    self.assertEqual((result.returncode, result.stdout), (0, ""), result.stderr)
                    self.assertEqual(self.workspace.gofmt_calls()[-1], f"{PINNED_GO} -l .")

        self.workspace.configure_gofmt(PINNED_GO, flagged="unformatted.go")
        result = self.make("fmt-check")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "unformatted.go\n")

    def test_fmt_rewrites_with_the_pinned_gofmt(self):
        result = self.make("fmt")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.workspace.gofmt_calls(), [f"{PINNED_GO} -w ."])

    def test_formatting_fails_when_the_pinned_toolchain_is_unavailable(self):
        for cause in self.unavailable_toolchains():
            for target in ("fmt", "fmt-check"):
                with self.subTest(target, cause=cause):
                    result = self.make(target)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("toolchain not available", result.stderr)
                    # An empty GOROOT would make the shell look for a distribution's /bin/gofmt.
                    self.assertNotIn("/bin/gofmt", result.stderr)
                    self.assertEqual(self.workspace.gofmt_calls(), [], "no other gofmt may stand in")

    def test_make_variables_cannot_narrow_the_gate(self):
        self.workspace.configure_gitleaks(exit=0, report="[]")
        result = self.make("security-check", "SECRET_SCOPE=HEAD", "SECRET_NO_EXCEPTIONS=1")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        (call,) = self.workspace.scanner_calls()
        self.assertIn("--log-opts=--all", call["argv"])
        self.assertEqual(call["ignore"], "\n")

    def test_security_secrets_target_passes_scope_and_exceptions_choice(self):
        self.workspace.configure_gitleaks(exit=0, report="[]")
        self.assertEqual(self.make("security-secrets").returncode, 0)
        self.assertEqual(self.make("security-secrets", "SECRET_SCOPE=HEAD", "SECRET_NO_EXCEPTIONS=1").returncode, 0)
        unscoped, scoped = self.workspace.scanner_calls()
        self.assertIn("--log-opts=--all", unscoped["argv"])
        self.assertIn("--log-opts=HEAD", scoped["argv"])
        self.assertEqual(scoped["ignore"], "")
        self.assertEqual(self.workspace.govulncheck_calls(), [])

    def test_security_secrets_target_rejects_a_hostile_scope(self):
        # Git ref names may hold quotes, semicolons, dollars and backticks, so the scope reaches
        # the script as data: the shell must never re-parse it and the script's whitelist rejects it.
        shell_text = (
            "HEAD; touch pwned",
            "x'; touch pwned; '",
            'x"; touch pwned; "',
            "`touch pwned`",
            "$$(touch pwned)",
            "x\ntouch pwned",
        )
        for scope in shell_text:
            with self.subTest(scope=scope):
                result = self.hostile_scope(scope)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(self.workspace.scanner_calls(), [])

    def test_make_syntax_in_the_scope_never_runs_or_narrows_the_scan(self):
        # Make resolves its own syntax before the recipe runs. Whatever it leaves, the shell must not
        # execute it and no scan may be narrower than the full history. Only space-free payloads are
        # ref-shaped; whoever controls make's own command line can already run any command.
        for scope in ("$(touch)", "${IFS}"):
            with self.subTest(scope=scope):
                self.hostile_scope(scope)
                for call in self.workspace.scanner_calls():
                    self.assertIn("--log-opts=--all", call["argv"])

    def hostile_scope(self, scope):
        (self.workspace.repo / "pwned").unlink(missing_ok=True)
        (self.workspace.stubs / "gitleaks.calls").unlink(missing_ok=True)
        self.workspace.configure_gitleaks(exit=0, report="[]")
        result = self.make("security-secrets", f"SECRET_SCOPE={scope}")
        self.assertFalse((self.workspace.repo / "pwned").exists(), f"scope {scope!r} ran a command")
        return result

    def test_ci_never_reaches_the_diagnostic(self):
        workflows = sorted((ROOT / ".github/workflows").glob("*.yml"))
        actions = sorted((ROOT / ".github/actions").glob("*/action.yml"))
        self.assertTrue(workflows)
        self.assertTrue(actions)
        for definition in workflows + actions:
            with self.subTest(definition=str(definition.relative_to(ROOT))):
                text = definition.read_text()
                for script in re.findall(r"bash (scripts/[\w-]+\.sh)", text):
                    text += (ROOT / script).read_text()
                for diagnostic in ("security-secrets", "SECRET_SCOPE", "SECRET_NO_EXCEPTIONS", "--no-exceptions", "security_check.sh secrets"):
                    self.assertNotIn(diagnostic, text)
        security = (ROOT / ".github/workflows/security-check.yml").read_text()
        self.assertIn("make security-check", security)
        self.assertIn("python3 scripts/security_report_test.py", security)
        self.assertIn("python3 scripts/security_check_test.py", security)

    def test_the_security_workflow_cannot_skip_the_live_scanner_tests(self):
        security = (ROOT / ".github/workflows/security-check.yml").read_text()
        # An environment entry, not a comment or a quoted string that merely mentions it.
        self.assertRegex(security, re.compile(r'^\s+SANDMAN_REQUIRE_GITLEAKS:\s*"1"\s*$', re.M))
        self.assertIn("python3 scripts/security_scan_live_test.py", security)
        contracts = subprocess.run(["make", "-n", "contracts"], cwd=ROOT, capture_output=True, text=True).stdout
        for script in ("security_report_test.py", "security_check_test.py", "security_scan_live_test.py"):
            self.assertIn(f"python3 scripts/{script}", contracts)

    def test_the_live_scanner_tests_require_the_pinned_version(self):
        pinned = re.search(r"^gitleaks\s+v(\S+)$", (ROOT / "scripts/pinned_tools.txt").read_text(), re.M).group(1)
        for version, passes in ((pinned, True), ("0.0.1", False)):
            with self.subTest(version=version), tempfile.TemporaryDirectory() as stubs:
                scanner = Path(stubs, "gitleaks")
                scanner.write_text(f"#!/bin/sh\necho {version}\n")
                scanner.chmod(0o755)
                result = subprocess.run(
                    [sys.executable, "scripts/security_scan_live_test.py", "PinnedScannerTest.test_scanner_matches_the_version_the_workflow_installs"],
                    cwd=ROOT, capture_output=True, text=True,
                    env={**os.environ, "PATH": f"{stubs}{os.pathsep}{os.environ['PATH']}", "SANDMAN_REQUIRE_GITLEAKS": "1"},
                )
                self.assertEqual(result.returncode == 0, passes, result.stderr)
                if not passes:
                    self.assertIn(f"gitleaks on PATH is not the pinned v{pinned}", result.stderr)


def normalized(call):
    """The scanner arguments minus per-run temporary paths."""
    return [arg for arg in call["argv"] if not arg.startswith("/")]


if __name__ == "__main__":
    unittest.main()
