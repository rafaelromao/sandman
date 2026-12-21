#!/usr/bin/env python3
"""Validate reviewed, exact secret exceptions and render a temporary ignore file.

Errors and warnings reach public logs, so they hold only text this module
composes: an entry's position, its fingerprint when it passes the same strict
whitelist as reported findings, and a parsed date. Raw field values never do.
"""
import datetime
import json
import re
import sys
from pathlib import Path

from security_report import fingerprint as report_fingerprint

FIELDS = {"fingerprint", "owner", "rationale", "expires"}
WARNING_DAYS = 30
GUIDE = "docs/development/testing.md#secret-scan-exceptions"


class PolicyError(ValueError):
    """A policy violation whose message holds only text this module composes, safe for public logs."""


def public_fingerprint(value):
    """Return value when it is a fingerprint that public output may show, else None."""
    if not isinstance(value, str):
        return None
    parts = value.split(":")
    if len(parts) != 4 or not re.fullmatch(r"[1-9][0-9]*", parts[3]):
        return None
    commit, path, rule, line = parts
    printable = report_fingerprint({"Commit": commit, "File": path, "RuleID": rule, "StartLine": int(line)})
    return value if printable == value else None


def name(position, entry):
    """exception <position>, with its fingerprint when public output may show it."""
    fingerprint = public_fingerprint(entry.get("fingerprint")) if isinstance(entry, dict) else None
    return f"exception {position} ({fingerprint})" if fingerprint else f"exception {position}"


def expiry(position, entry):
    try:
        return datetime.date.fromisoformat(entry["expires"])
    except ValueError:
        # The parser's own message repeats the raw value.
        raise PolicyError(f"{name(position, entry)} expires is not an ISO date (YYYY-MM-DD)") from None


def validate(entries, today):
    if not isinstance(entries, list):
        raise PolicyError("exceptions must be a list")
    fingerprints = []
    for position, entry in enumerate(entries, 1):
        if not isinstance(entry, dict):
            raise PolicyError(f"exception {position} must be an object with fingerprint, owner, rationale and expires")
        if set(entry) != FIELDS:
            raise PolicyError(f"{name(position, entry)} must have exactly fingerprint, owner, rationale and expires")
        if not all(isinstance(value, str) and value.strip() for value in entry.values()):
            raise PolicyError(f"{name(position, entry)} fields must be nonempty strings")
        if not re.fullmatch(r"[a-f0-9]{40}:[^\s:*?\[\]#]+:[\w-]+:[1-9][0-9]*", entry["fingerprint"]):
            raise PolicyError(f"exception {position} must match one exact Gitleaks fingerprint")
        expires = expiry(position, entry)
        if expires <= today:
            raise PolicyError(f"{name(position, entry)} expired on {expires.isoformat()}")
        if entry["fingerprint"] in fingerprints:
            raise PolicyError(f"{name(position, entry)} duplicates an earlier exception")
        fingerprints.append(entry["fingerprint"])
    return "\n".join(fingerprints) + "\n"


def expiry_warning(entries, today):
    """Warn about exceptions that expire within WARNING_DAYS; call only after validate succeeds."""
    lines = []
    for position, entry in enumerate(entries, 1):
        expires = expiry(position, entry)
        days = (expires - today).days
        if days <= WARNING_DAYS:
            lines.append(f"  {name(position, entry)} expires on {expires.isoformat()}, in {days} day(s)")
    if not lines:
        return ""
    summary = f"::warning::{len(lines)} security exception(s) expire within {WARNING_DAYS} days. Renew them as described in {GUIDE}."
    return "\n".join([summary, *lines])


def main(argv):
    today = datetime.datetime.now(datetime.timezone.utc).date()
    try:
        entries = json.loads(Path(".github/security-exceptions.json").read_text())
        result = validate(entries, today)
        Path(argv[1]).write_text(result)
    except PolicyError as error:
        print(f"::error::Invalid or expired security policy: {error}. See {GUIDE}.")
        return 1
    except (ValueError, TypeError, KeyError, OSError, IndexError):
        # Parser and system messages may quote the file, so they are never printed.
        print(f"::error::Invalid or expired security policy: .github/security-exceptions.json could not be loaded or applied. See {GUIDE}.")
        return 1
    warning = expiry_warning(entries, today)
    if warning:
        print(warning)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
