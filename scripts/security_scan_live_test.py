"""Run the production secret scan with the real pinned Gitleaks in disposable repositories.

Fixture IDs that follow the convention must pass, while credential-shaped
values in the same paths and contexts must still fail. Every credential-shaped
value is assembled at runtime so this file never holds a literal that the
full-history gate would have to review, and none may reach the public output.

Set SANDMAN_REQUIRE_GITLEAKS=1 (the security workflow does) to fail instead of
skip when the scanner is missing or is not the pinned version.
"""
import functools
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

try:
    import tomllib  # Python 3.11 and later; older interpreters skip the one test that reads TOML.
except ModuleNotFoundError:
    tomllib = None

from security_report import PATH, RULE
from security_testkit import ROOT, Workspace, git

REQUIRED = os.environ.get("SANDMAN_REQUIRE_GITLEAKS") == "1"
GENERIC_SECRET = "Zq8vN2xT" + "5pLw9RkD3sYh"
AWS_TOKEN = "AKIA" + "ABCDEFGHIJKLMNOP"
# The credential-shaped run identifier the old fixtures used, split so it never appears whole.
LEGACY_RUN_ID = "-".join(("260618113825", "abcd", "42"))

# Contexts mirror where the audited fixtures lived: Go test code and Portal JS inside Go raw strings.
# NAME is the key-like identifier next to the value; the third element is the one the audited fixtures used.
CONTEXTS = {
    "go-variable": ("internal/cmd/portal_canary_test.go", 'package cmd\n\nfunc fixture() {\n\tNAME := "VALUE"\n}\n', "runKey"),
    "go-struct-field": ("internal/cmd/portal_rows_test.go", 'package cmd\n\nvar rows = []portalRun{{NAME: "VALUE", Kind: "completed"}}\n', "Key"),
    "embedded-js-const": ("internal/cmd/portal_canary_script_test.go", "package cmd\n\nconst script = `\n  const NAME = 'VALUE';\n`\n", "runKey"),
    "embedded-js-property": ("internal/cmd/portal_row_script_test.go", "package cmd\n\nconst script = `\n  const body = { NAME: 'VALUE' };\n`\n", "batchKey"),
}
CONVENTION_FIXTURES = {
    "internal/cmd/fixture_ids_test.go": 'package cmd\n\nfunc fixtureBatchID(subject string) string { return batchTS + "-" + batchShortID + "-" + subject }\n',
    "internal/cmd/portal_rows_test.go": 'package cmd\n\nvar rows = []portalRun{{Key: fixtureRunID("42"), RunID: fixtureRunID("42"), BatchKey: fixtureBatchID("42")}}\n',
    "internal/cmd/portal_script_test.go": "package cmd\n\nconst script = `\n  const row = { key: fixtureIds.run('42'), batchKey: fixtureIds.batch('42') };\n  const label = { key: 'run-alpha', batchKey: 'batch-alpha' };\n`\n",
}


def scanner_path():
    return shutil.which("gitleaks")


@functools.lru_cache(maxsize=None)
def installed_version(scanner):
    reported = subprocess.run([scanner, "version"], capture_output=True, text=True).stdout.strip()
    if re.fullmatch(r"v?\d+\.\d+\.\d+", reported):
        return "v" + reported.lstrip("v")
    described = subprocess.run(["go", "version", "-m", scanner], capture_output=True, text=True).stdout
    match = re.search(r"mod\s+github\.com/zricethezav/gitleaks/v8\s+(v\S+)", described)
    return match.group(1) if match else None


def pinned_version():
    workflow = (ROOT / ".github/workflows/security-check.yml").read_text()
    return re.search(r"gitleaks/v8@(v\d+\.\d+\.\d+)", workflow).group(1)


def line_of(content, needle):
    return next(number for number, line in enumerate(content.splitlines(), 1) if needle in line)


def context(kind, value, name=None):
    path, template, audited_name = CONTEXTS[kind]
    return path, template.replace("NAME", name or audited_name).replace("VALUE", value)


def export_working_tree(destination):
    """Copy every tracked and unignored file, so uncommitted fixtures are ratcheted too."""
    listing = subprocess.run(
        ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
        cwd=ROOT, check=True, capture_output=True,
    ).stdout
    for raw in filter(None, listing.split(b"\0")):
        source = ROOT / os.fsdecode(raw)
        if source.is_file() and not source.is_symlink():
            target = destination / os.fsdecode(raw)
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(source, target)


def scan_tree(directory):
    """Scan one directory with the canonical config and no exceptions.

    Returns (exit code, path:rule:line fingerprints). Nothing else from the
    report is read, so a failure can be shown without revealing a value.
    """
    report = directory.parent / "tree-report.json"
    result = subprocess.run(
        [scanner_path(), "dir", str(directory), "--config", str(ROOT / ".gitleaks.toml"),
         "--redact=100", "--no-banner", "--ignore-gitleaks-allow", "--exit-code", "1",
         "--report-format", "json", "--report-path", str(report)],
        capture_output=True, text=True,
    )
    found = []
    if result.returncode == 1 and report.exists():
        for entry in json.loads(report.read_text()):
            path = os.path.relpath(entry["File"], directory)
            rule, line = entry["RuleID"], entry["StartLine"]
            safe = PATH.fullmatch(path) and RULE.fullmatch(rule) and isinstance(line, int)
            found.append(f"{path}:{rule}:{line}" if safe else "<location failed validation>")
    return result.returncode, found


class LiveScannerCase(unittest.TestCase):
    def setUp(self):
        # Findings and fingerprints depend on the scanner's rules, so a different
        # version proves nothing about the pinned gate. CI requires the match; a
        # developer machine with another build skips instead of reporting noise.
        scanner = scanner_path()
        if scanner is None:
            problem = "pinned gitleaks is not on PATH"
        elif installed_version(scanner) != pinned_version():
            problem = f"gitleaks on PATH is not the pinned {pinned_version()}"
        else:
            problem = None
        if problem:
            if REQUIRED:
                self.fail(problem)
            self.skipTest(problem)
        self.workspace = self.fresh_workspace()

    def fresh_workspace(self, exceptions="[]"):
        workspace = Workspace(exceptions)
        self.addCleanup(workspace.close)
        return workspace

    def scan(self, *arguments, **options):
        result = self.workspace.run(*arguments, scanner="real", **options)
        return result, result.stdout + result.stderr

    def assert_finding(self, result, public, commit, path, rule, line, secret):
        self.assertEqual(result.returncode, 1, public)
        self.assertIn("Secret scan reported 1 finding(s).", public)
        self.assertIn(f"  {commit}:{path}:{rule}:{line}", public)
        self.assertNotIn(secret, public)


class PinnedScannerTest(LiveScannerCase):
    def test_scanner_matches_the_version_the_workflow_installs(self):
        # setUp already skips or fails on a mismatch; this names the contract.
        self.assertEqual(installed_version(scanner_path()), pinned_version())

    @unittest.skipIf(tomllib is None, "tomllib needs Python 3.11 or later")
    def test_policy_adds_no_exclusions_to_the_upstream_rules(self):
        config = tomllib.loads((ROOT / ".gitleaks.toml").read_text())
        self.assertEqual(set(config), {"title", "extend"})
        self.assertEqual(config["extend"], {"useDefault": True})


class ConventionFixtureTest(LiveScannerCase):
    def test_fixtures_that_follow_the_convention_pass_the_full_history_scan(self):
        for path, content in CONVENTION_FIXTURES.items():
            self.workspace.commit(path, content)
        result, public = self.scan("secrets")
        self.assertEqual(result.returncode, 0, public)


class CredentialShapedValueTest(LiveScannerCase):
    def commit_canary(self, path, content, message="canary"):
        """Commit the canary into its own repository so each case reports exactly one finding."""
        self.workspace = self.fresh_workspace()
        return self.workspace.commit(path, content, message)

    def test_generic_keys_are_still_detected_in_every_fixture_context(self):
        for kind in CONTEXTS:
            for name in ("key", "api_key"):
                with self.subTest(context=kind, name=name):
                    path, content = context(kind, GENERIC_SECRET, name)
                    commit = self.commit_canary(path, content)
                    result, public = self.scan("secrets")
                    self.assert_finding(result, public, commit, path, "generic-api-key", line_of(content, GENERIC_SECRET), GENERIC_SECRET)

    def test_provider_rules_are_still_detected(self):
        path = "internal/cmd/portal_provider_test.go"
        content = 'package cmd\n\nfunc fixture() {\n\tawsAccessKeyID := "' + AWS_TOKEN + '"\n}\n'
        commit = self.commit_canary(path, content)
        result, public = self.scan("secrets")
        self.assert_finding(result, public, commit, path, "aws-access-token", line_of(content, AWS_TOKEN), AWS_TOKEN)

    def test_the_legacy_run_identifier_literal_is_still_detected(self):
        # Control: the scanner was not weakened, so the pre-convention fixture form keeps failing.
        for kind in ("go-struct-field", "embedded-js-property"):
            with self.subTest(context=kind):
                path, content = context(kind, LEGACY_RUN_ID)
                commit = self.commit_canary(path, content)
                result, public = self.scan("secrets")
                self.assert_finding(result, public, commit, path, "generic-api-key", line_of(content, LEGACY_RUN_ID), LEGACY_RUN_ID)

class GateCannotBeWeakenedTest(LiveScannerCase):
    def setUp(self):
        super().setUp()
        self.path, self.content = context("go-variable", GENERIC_SECRET)
        self.commit = self.workspace.commit(self.path, self.content)
        self.line = line_of(self.content, GENERIC_SECRET)

    def assert_still_caught(self, result, public):
        self.assert_finding(result, public, self.commit, self.path, "generic-api-key", self.line, GENERIC_SECRET)

    def test_a_credential_committed_then_removed_is_caught_by_the_full_history_gate(self):
        git(self.workspace.repo, "rm", "-q", "--", self.path)
        git(self.workspace.repo, "commit", "-q", "-m", "remove the credential")
        self.assertFalse((self.workspace.repo / self.path).exists())
        for arguments in ((), ("secrets",)):
            with self.subTest(arguments=arguments):
                result, public = self.scan(*arguments)
                self.assert_still_caught(result, public)

    def test_gitleaks_allow_comments_do_not_suppress_the_finding(self):
        self.workspace = self.fresh_workspace()
        content = self.content.replace(f'"{GENERIC_SECRET}"', f'"{GENERIC_SECRET}" // gitleaks:allow')
        self.commit = self.workspace.commit(self.path, content)
        result, public = self.scan()
        self.assert_still_caught(result, public)

    def test_scanner_environment_variables_cannot_weaken_the_gate(self):
        weakening = {
            "GITLEAKS_CONFIG_TOML": "[allowlist]\nregexes = ['.*']\n",
            "GITLEAKS_EXIT_CODE": "0",
            "GITLEAKS_BASELINE_PATH": "/dev/null",
            "GITLEAKS_ENABLE_RULE": "no-such-rule",
            "GITLEAKS_IGNORE_GITLEAKS_ALLOW": "false",
            "GITLEAKS_REDACT": "0",
        }
        result, public = self.scan(env=weakening)
        self.assert_still_caught(result, public)

    def test_benign_fixtures_beside_a_credential_do_not_hide_it(self):
        self.workspace = self.fresh_workspace()
        lines = [
            "package cmd",
            "",
            'var rows = []portalRun{{Key: fixtureRunID("42"), BatchKey: fixtureBatchID("42")}}',
            "",
            f'func fixture() {{ api_key := "{GENERIC_SECRET}" }}',
        ]
        self.commit = self.workspace.commit(self.path, "\n".join(lines) + "\n")
        self.line = 5
        result, public = self.scan("secrets")
        self.assert_still_caught(result, public)

    def test_a_corrupt_scanner_configuration_fails_instead_of_passing(self):
        self.workspace = self.fresh_workspace()
        self.workspace.commit("README.md", "no credential here\n")
        (self.workspace.repo / ".gitleaks.toml").write_text("[[[ not toml")
        result, public = self.scan()
        self.assertEqual(result.returncode, 1, public)
        self.assertIn("Secret scan failed", public)


class WorkingTreeRatchetTest(LiveScannerCase):
    """The tree itself must hold no credential-shaped value, with no exceptions applied.

    The full-history gate stays authoritative; this ratchet gives the same
    upstream rules a fast answer about what is checked out right now, so a
    fixture that reads as a credential is caught before it is committed.
    """

    def setUp(self):
        super().setUp()
        self.tree = Path(tempfile.mkdtemp()) / "tree"
        self.tree.mkdir()
        self.addCleanup(shutil.rmtree, self.tree.parent, True)

    def test_the_checked_out_tree_reads_as_no_credential(self):
        export_working_tree(self.tree)
        code, found = scan_tree(self.tree)
        self.assertEqual((code, found), (0, []), "credential-shaped values in the tree; build fixture IDs from components (see docs/development/testing.md)")

    def test_the_ratchet_detects_credential_shaped_values_in_the_same_contexts(self):
        # Sensitivity: the ratchet must not pass vacuously, including for the legacy run ID literal.
        export_working_tree(self.tree)
        expected = []
        for kind, value in (("go-variable", GENERIC_SECRET), ("embedded-js-property", LEGACY_RUN_ID)):
            path, content = context(kind, value)
            target = self.tree / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(content)
            expected.append(f"{path}:generic-api-key:{line_of(content, value)}")
        code, found = scan_tree(self.tree)
        self.assertEqual(code, 1)
        self.assertEqual(sorted(found), sorted(expected))


class ExceptionPolicyTest(LiveScannerCase):
    def exception(self, fingerprint):
        return json.dumps([{"fingerprint": fingerprint, "owner": "owner", "rationale": "reviewed fixture", "expires": "2999-01-01"}])

    def test_an_exception_covers_exactly_one_reviewed_fingerprint(self):
        path, content = context("go-variable", GENERIC_SECRET)
        first = self.workspace.commit(path, content)
        line = line_of(content, GENERIC_SECRET)
        Workspace.install_tooling(self.workspace.repo, self.exception(f"{first}:{path}:generic-api-key:{line}"))

        result, public = self.scan()
        self.assertEqual(result.returncode, 0, public)

        # Raw reconciliation: dropping the exceptions reveals the finding again.
        result, public = self.scan("secrets", "--no-exceptions")
        self.assert_finding(result, public, first, path, "generic-api-key", line, GENERIC_SECRET)

        # The same value added again, in another commit and path, is a new fingerprint and is not covered.
        other_path, other_content = context("go-struct-field", GENERIC_SECRET)
        second = self.workspace.commit(other_path, other_content)
        result, public = self.scan()
        self.assert_finding(result, public, second, other_path, "generic-api-key", line_of(other_content, GENERIC_SECRET), GENERIC_SECRET)
        self.assertNotIn(first, public)


if __name__ == "__main__":
    unittest.main()
