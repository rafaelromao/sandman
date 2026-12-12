"""Public-log safety of the secret-scan report sanitizer.

Hostile report content is assembled at runtime so this file never carries a
credential-shaped literal that the secret gate would have to review.
"""
import json
import unittest

import security_report

COMMIT = "a" * 40


def finding(**overrides):
    entry = {"Commit": COMMIT, "File": "internal/cmd/portal_test.go", "RuleID": "generic-api-key", "StartLine": 12}
    entry.update(overrides)
    return entry


def render(entries):
    return security_report.summarize(json.dumps(entries))


class SanitizedSummaryTest(unittest.TestCase):
    def test_lists_count_and_validated_fingerprints(self):
        out = render([finding(), finding(File="internal/cmd/portal_index_test.go", StartLine=268)])
        self.assertEqual(
            out.splitlines(),
            [
                "Secret scan reported 2 finding(s).",
                f"  {COMMIT}:internal/cmd/portal_test.go:generic-api-key:12",
                f"  {COMMIT}:internal/cmd/portal_index_test.go:generic-api-key:268",
            ],
        )


    def test_counts_but_never_echoes_unsafe_paths(self):
        hostile = [
            "a\nb.go",
            "::error::injected.go",
            "x%0Ay.go",
            "\x1b[31mred.go",
            "../../etc/passwd" + chr(0),
            "with space.go",
            "",
        ]
        out = render([finding(File=path) for path in hostile] + [finding()])
        self.assertEqual(
            out.splitlines(),
            [
                "Secret scan reported 8 finding(s).",
                f"  {COMMIT}:internal/cmd/portal_test.go:generic-api-key:12",
                "  7 finding(s) omitted: location failed validation.",
            ],
        )
        for fragment in ("injected", "%0A", "\x1b", "passwd", "with space"):
            self.assertNotIn(fragment, out)

    def test_unreadable_reports_yield_a_fixed_message_without_echoing_input(self):
        marker = "report-body-marker"
        for text in ("", "not json " + marker, json.dumps({"RuleID": marker}), json.dumps(marker), "null"):
            with self.subTest(text=text):
                out = security_report.summarize(text)
                self.assertEqual(out, "Secret scan report was unavailable or malformed.")
                self.assertNotIn(marker, out)

    def test_source_fragments_and_commit_metadata_are_never_echoed(self):
        # Runtime-assembled so this file holds no credential-shaped literal.
        sensitive = {
            "Match": "api" + "_key = " + "S3NTINEL" + "x" * 12,
            "Secret": "S3NTINEL" + "y" * 12,
            "Message": "commit message S3NTINEL",
            "Author": "S3NTINEL author",
            "Email": "s3ntinel@example.invalid",
            "Description": "S3NTINEL description",
        }
        out = render([finding(**sensitive)])
        self.assertNotIn("S3NTINEL", out.upper())
        self.assertEqual(out.splitlines()[1], f"  {COMMIT}:internal/cmd/portal_test.go:generic-api-key:12")

    def test_output_is_capped_but_still_reports_the_full_count(self):
        out = render([finding(StartLine=n) for n in range(1, 101)])
        lines = out.splitlines()
        self.assertEqual(lines[0], "Secret scan reported 100 finding(s).")
        self.assertEqual(len(lines), 1 + security_report.MAX_LISTED + 1)
        self.assertEqual(lines[-1], f"  {100 - security_report.MAX_LISTED} more finding(s) not listed.")


if __name__ == "__main__":
    unittest.main()
