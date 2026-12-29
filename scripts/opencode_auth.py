"""Explicit API-key binding and non-inference credential validation for Review Smoke."""
import json
from http.client import HTTPException
from urllib import error, request

CONSOLE_ME = "https://opencode.ai/console/api/v2/me"
CREDENTIAL_KINDS = ("personal_key", "service_key")
MAX_RESPONSE_BYTES = 64 * 1024


def provider_key_binding(variable):
    """Declare the v2 env credential and a native-provider key reference, never the key."""
    return {"env": [variable], "settings": {"apiKey": "{env:" + variable + "}"}}


class CredentialCheckError(Exception):
    """Safe diagnostic: never include the key, response body, or workspace identity."""


class NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        # Do not forward a secret to a redirect target.
        return None


def inspect_api_key(api_key):
    """Verify Console recognizes an API key, without consuming model quota.

    This does not establish how the inference gateway attributes later requests.
    """
    if not api_key or api_key == "public":
        raise CredentialCheckError("a non-anonymous API key is required")
    if api_key != api_key.strip():
        raise CredentialCheckError("API key has leading or trailing whitespace")
    try:
        req = request.Request(CONSOLE_ME, headers={
            "Authorization": "Bearer " + api_key,
            "Accept": "application/json",
        })
        with request.build_opener(NoRedirect()).open(req, timeout=15) as response:
            data = response.read(MAX_RESPONSE_BYTES + 1)
        if len(data) > MAX_RESPONSE_BYTES:
            raise ValueError("oversized credential response")
        payload = json.loads(data)
        kind = payload["credential"]["kind"]
    except error.HTTPError as exc:
        # Never print the HTTP error text, URL, headers or body.
        raise CredentialCheckError(f"Console credential check returned HTTP {exc.code}") from None
    except (OSError, HTTPException, ValueError, KeyError, TypeError, RecursionError):
        raise CredentialCheckError("Console credential check unavailable or malformed") from None
    if kind not in CREDENTIAL_KINDS:
        raise CredentialCheckError("Console did not identify a personal or service API key")
    return kind
