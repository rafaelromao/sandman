#!/usr/bin/env python3
"""Validate reviewed, exact secret exceptions and render a temporary ignore file."""
import datetime
import json
import re
import sys
from pathlib import Path

WARNING_DAYS = 30
GUIDE = "docs/development/testing.md#secret-scan-exceptions"


def validate(entries, today):
    if not isinstance(entries, list):
        raise ValueError("exceptions must be a list")
    fingerprints = []
    for entry in entries:
        if set(entry) != {"fingerprint", "owner", "rationale", "expires"}:
            raise ValueError("exception requires fingerprint, owner, rationale, expires")
        if not all(isinstance(value, str) and value.strip() for value in entry.values()):
            raise ValueError("exception fields must be nonempty strings")
        if not re.fullmatch(r"[a-f0-9]{40}:[^\s:*?\[\]#]+:[\w-]+:[1-9][0-9]*", entry["fingerprint"]):
            raise ValueError("exception must match one exact Gitleaks fingerprint")
        if datetime.date.fromisoformat(entry["expires"]) <= today:
            raise ValueError("security exception expired")
        if entry["fingerprint"] in fingerprints:
            raise ValueError("duplicate exception")
        fingerprints.append(entry["fingerprint"])
    return "\n".join(fingerprints) + "\n"


def expiry_warning(entries, today):
    """Warn about exceptions that expire within WARNING_DAYS; call only after validate succeeds."""
    lines = []
    for position, entry in enumerate(entries, 1):
        expires = datetime.date.fromisoformat(entry["expires"])
        days = (expires - today).days
        if days <= WARNING_DAYS:
            lines.append(f"  exception {position} ({entry['fingerprint']}) expires on {expires.isoformat()}, in {days} day(s)")
    if not lines:
        return ""
    summary = f"::warning::{len(lines)} security exception(s) expire within {WARNING_DAYS} days. Renew them as described in {GUIDE}."
    return "\n".join([summary, *lines])


if __name__ == "__main__":
    today = datetime.datetime.now(datetime.timezone.utc).date()
    try:
        entries = json.loads(Path(".github/security-exceptions.json").read_text())
        result = validate(entries, today)
        Path(sys.argv[1]).write_text(result)
    except (ValueError, TypeError, KeyError, OSError, IndexError):
        raise SystemExit("Invalid or expired security policy; review exceptions locally") from None
    warning = expiry_warning(entries, today)
    if warning:
        print(warning)
