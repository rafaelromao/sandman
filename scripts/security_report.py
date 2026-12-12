#!/usr/bin/env python3
"""Render a Gitleaks JSON report as sanitized metadata that is safe for public logs.

Only the commit, path, rule and line of each finding can be printed, and only
when every field passes a strict whitelist. Matches, secrets, commit messages,
authors and any other report field are never read, so a malformed or hostile
report cannot smuggle source fragments or workflow commands into a log.
"""
import json
import re
import sys

COMMIT = re.compile(r"[a-f0-9]{40}")
PATH = re.compile(r"[A-Za-z0-9_./@+-]+")
RULE = re.compile(r"[A-Za-z0-9_-]+")
MAX_LISTED = 50


def fingerprint(entry):
    """Return commit:path:rule:line for a fully valid finding, else None."""
    if not isinstance(entry, dict):
        return None
    commit, path, rule, line = (entry.get(key) for key in ("Commit", "File", "RuleID", "StartLine"))
    if not (isinstance(commit, str) and isinstance(path, str) and isinstance(rule, str)):
        return None
    if not (isinstance(line, int) and not isinstance(line, bool) and line > 0):
        return None
    if not (COMMIT.fullmatch(commit) and PATH.fullmatch(path) and RULE.fullmatch(rule)):
        return None
    return f"{commit}:{path}:{rule}:{line}"


UNAVAILABLE = "Secret scan report was unavailable or malformed."


def summarize(report_text):
    try:
        entries = json.loads(report_text)
    except ValueError:
        return UNAVAILABLE
    if not isinstance(entries, list):
        return UNAVAILABLE
    prints = [fingerprint(entry) for entry in entries]
    valid = [print_ for print_ in prints if print_]
    lines = [f"Secret scan reported {len(entries)} finding(s)."]
    lines += [f"  {print_}" for print_ in valid[:MAX_LISTED]]
    if len(valid) > MAX_LISTED:
        lines.append(f"  {len(valid) - MAX_LISTED} more finding(s) not listed.")
    if len(valid) < len(entries):
        lines.append(f"  {len(entries) - len(valid)} finding(s) omitted: location failed validation.")
    return "\n".join(lines)


def main(argv):
    try:
        with open(argv[1], encoding="utf-8") as handle:
            text = handle.read()
    except (IndexError, OSError, UnicodeDecodeError):
        text = ""
    print(summarize(text))


if __name__ == "__main__":
    main(sys.argv)
