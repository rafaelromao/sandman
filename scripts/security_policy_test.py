import datetime
import json
import unittest
from security_policy import PolicyError, expiry_warning, validate
from security_testkit import Workspace

TODAY = datetime.date(2026, 1, 1)
FINGERPRINT = "a" * 40 + ":fixture.txt:generic-api-key:1"


def exception(expires, fingerprint=FINGERPRINT):
    return dict(fingerprint=fingerprint, owner="rafaelromao", rationale="Reviewed synthetic fixture", expires=expires)


def days_from(today, days):
    return (today + datetime.timedelta(days=days)).isoformat()


class SecurityPolicyTest(unittest.TestCase):
    def test_empty_baseline(self):
        self.assertEqual(validate([], datetime.date(2026, 1, 1)), "\n")

    def test_exact_exception_and_expiry(self):
        entry = dict(fingerprint="a" * 40 + ":fixture.txt:generic-api-key:1", owner="rafaelromao", rationale="Reviewed synthetic fixture", expires="2026-02-01")
        self.assertIn(entry["fingerprint"], validate([entry], datetime.date(2026, 1, 1)))
        for change in [{"expires": "2026-01-01"}, {"owner": ""}, {"rationale": ""}, {"fingerprint": "*"}, {"expires": "invalid"}]:
            with self.assertRaises(ValueError):
                validate([entry | change], datetime.date(2026, 1, 1))
        with self.assertRaises(ValueError):
            validate([entry, entry], datetime.date(2026, 1, 1))


class NamedErrorTest(unittest.TestCase):
    def test_an_expired_exception_is_rejected_and_named(self):
        for expires in ("2026-01-01", "2025-12-31"):
            with self.subTest(expires=expires):
                with self.assertRaises(PolicyError) as raised:
                    validate([exception("2026-06-01", "b" * 40 + ":other.txt:generic-api-key:9"), exception(expires)], TODAY)
                self.assertEqual(str(raised.exception), f"exception 2 ({FINGERPRINT}) expired on {expires}")


class ExpiryWarningTest(unittest.TestCase):
    def test_an_exception_expiring_within_30_days_warns_without_failing(self):
        entries = [exception(days_from(TODAY, 30))]
        self.assertIn(FINGERPRINT, validate(entries, TODAY))
        warning = expiry_warning(entries, TODAY).splitlines()
        self.assertTrue(warning[0].startswith("::warning::1 security exception(s) expire within 30 days."), warning)
        self.assertIn("docs/development/testing.md#secret-scan-exceptions", warning[0])
        self.assertEqual(warning[1:], [f"  exception 1 ({FINGERPRINT}) expires on 2026-01-31, in 30 day(s)"])

    def test_the_window_covers_the_next_30_days_only(self):
        quiet = exception(days_from(TODAY, 31), "b" * 40 + ":quiet.txt:generic-api-key:2")
        soon = exception(days_from(TODAY, 1), "c" * 40 + ":soon.txt:generic-api-key:3")
        self.assertEqual(expiry_warning([], TODAY), "")
        self.assertEqual(expiry_warning([quiet], TODAY), "")
        warning = expiry_warning([quiet, soon], TODAY).splitlines()
        self.assertTrue(warning[0].startswith("::warning::1 security exception(s)"), warning)
        self.assertEqual(warning[1:], ["  exception 2 (" + soon["fingerprint"] + ") expires on 2026-01-02, in 1 day(s)"])


class GatePolicyTest(unittest.TestCase):
    """The production gate with stub scanners, dated by the real UTC day as the script is.

    Margins survive a midnight rollover between computing the dates and running the gate.
    """

    def gate(self, entries):
        workspace = Workspace(json.dumps(entries))
        self.addCleanup(workspace.close)
        workspace.commit("README.md", "fixture\n")
        workspace.configure_gitleaks(exit=0, report="[]")
        return workspace, workspace.run()

    def today(self):
        return datetime.datetime.now(datetime.timezone.utc).date()

    def test_the_gate_warns_about_a_soon_expiring_exception_and_still_scans(self):
        workspace, result = self.gate([exception(days_from(self.today(), 10))])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        warning = [line for line in result.stdout.splitlines() if line.startswith("::warning::")]
        self.assertEqual(len(warning), 1, result.stdout)
        self.assertIn(f"  exception 1 ({FINGERPRINT}) expires on ", result.stdout)
        (call,) = workspace.scanner_calls()
        self.assertEqual(call["ignore"], FINGERPRINT + "\n")

    def test_the_gate_names_an_expired_exception_and_scans_nothing(self):
        today = self.today()
        workspace, result = self.gate([exception(today.isoformat())])
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        expected = f"::error::Invalid or expired security policy: exception 1 ({FINGERPRINT}) expired on "
        (error,) = [line for line in result.stdout.splitlines() if line.startswith("::error::")]
        self.assertTrue(error.startswith(expected), result.stdout)
        self.assertTrue(error.endswith(". See docs/development/testing.md#secret-scan-exceptions."), error)
        self.assertEqual(result.stderr, "")
        self.assertEqual(workspace.scanner_calls(), [])
        self.assertEqual(workspace.govulncheck_calls(), [], "the policy runs before any scan")

    def test_the_gate_is_quiet_when_no_exception_expires_soon(self):
        workspace, result = self.gate([exception(days_from(self.today(), 60))])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn("::warning::", result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
