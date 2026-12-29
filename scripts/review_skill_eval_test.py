"""Hermetic contracts for scripts/review_skill_eval.py; run with python3 this_file.py."""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import unittest
from contextlib import redirect_stdout
from io import BytesIO, StringIO
from unittest.mock import patch
from urllib.error import HTTPError

import opencode_auth

HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("review_skill_eval", HERE / "review_skill_eval.py")
evals = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(evals)
PRODUCTION_ROOT = evals.PRODUCTION_ROOT

DECISION = """## Summary\n\nOK.\n\n## Standards\n\n0 findings.\n\n## Spec\n\n0 findings.\n\n## Quality check\n\nNone.\n
## Findings\n\nEscalation: Level 0 — none.\n\n## Suggested next steps\n\nNo author changes requested.\n
## Decision\n\n**APPROVED**\n"""

FAKE_OPENCODE = r'''#!/usr/bin/env python3
import json, os, pathlib, sys, time
args = sys.argv[1:]
if args == ["--version"]:
    print("opencode v0.0.0-fake"); sys.exit(0)
# The harness isolates the environment, so the test configures the fake here.
cfg = json.loads(pathlib.Path(__file__).with_name("fake.json").read_text())
mode = cfg.get("FAKE_MODE", "pass")
message = sys.stdin.read()
grading = message.startswith("You are an independent grader")
log = pathlib.Path(cfg["FAKE_LOG"])
with log.open("a") as f:
    login = pathlib.Path(os.environ["HOME"], ".claude", ".credentials.json")
    record = {"grading": grading, "cwd": os.getcwd(), "home": os.environ["HOME"], "args": args,
              "message": message[:200], "config": os.environ.get("OPENCODE_CONFIG_CONTENT", ""),
              "claude_login": oct(login.stat().st_mode & 0o777) if login.exists() else None,
              "opencode_key_present": bool(os.environ.get("OPENCODE_API_KEY"))}
    if mode == "production" and not grading:
        import subprocess
        record["skill"] = pathlib.Path(".agents/skills/sandman/code-review/SKILL.md").read_text()
        record["origin_main"] = subprocess.check_output(["git", "rev-parse", "origin/main"], text=True).strip()
        record["diff"] = pathlib.Path(".sandman/review.diff").read_text()
    f.write(json.dumps(record) + "\n")
def text(t): print(json.dumps({"type": "text", "part": {"text": t}}))
if mode == "hang" and "run" in args and not grading:
    pathlib.Path(cfg["FAKE_PIDFILE"]).write_text(str(os.getpid()))
    time.sleep(60)
if mode == "limit":
    print(json.dumps({"type": "error", "error": {"type": "provider.free-limit", "message": "Free usage limit reached.", "status": 429}}))
    sys.exit(1)
if mode == "auth":
    print(json.dumps({"type": "error", "error": {"type": "provider.auth",
        "message": "rejected " + os.environ.get("OPENCODE_API_KEY", ""), "status": 401}}))
    sys.exit(1)
if mode == "quota":
    print(json.dumps({"type": "error", "error": {"type": "provider.quota", "message": "Quota exceeded."}}))
    sys.exit(1)
if mode == "echo-key":
    key = os.environ["OPENCODE_API_KEY"]
    print(json.dumps({"type": "tool", "part": {"tool": key}}))
    if grading:
        text(json.dumps({"passed": True, "reason": "fake grade " + key}))
    else:
        text(cfg["FAKE_DECISION"] + "\n" + key)
elif grading:
    text(json.dumps({"passed": cfg.get("FAKE_GRADE", "pass") == "pass", "reason": "fake grade"}))
elif mode == "silent":
    pass
elif mode == "production":
    if not cfg.get("FAKE_SKIP_SKILL"):
        print(json.dumps({"type": "tool", "part": {"tool": "skill", "state": {
            "status": "completed", "input": {"name": "sandman-code-review"}}}}))
    pathlib.Path("decision.md").write_text(cfg["FAKE_DECISION"])
    if cfg.get("FAKE_TAMPER"):
        pathlib.Path("README.md").write_text("tampered\n")
    text("done")
else:
    text(cfg["FAKE_DECISION"])
'''

FAKE_HELPER = r'''#!/usr/bin/env python3
import json, os, pathlib, sys
command, args = sys.argv[1], sys.argv[2:]
opts = dict(zip(args[::2], args[1::2]))
if command == "check":
    body = pathlib.Path(opts["--decision"]).read_text()
    gaps = [] if "## Standards" in body else ["missing section ## Standards"]
    print(json.dumps({"verdict": "approved", "escalation_level": 0, "gaps": gaps}))
elif command == "install-skills":
    path = pathlib.Path(opts["--home"], ".agents/skills/sandman/code-review")
    path.mkdir(parents=True)
    (path / "SKILL.md").write_text("installed skill\n")
elif command == "materialize":
    path = pathlib.Path(opts["--worktree"], ".sandman/reviews")
    path.mkdir(parents=True)
    (path / "quality-rules.md").write_text("rules\n")
elif command == "render":
    print("rendered prompt for " + pathlib.Path(opts["--case"]).name + " template=" + opts["--template"])
'''


def executable(path, body):
    path.write_text(body)
    path.chmod(0o755)
    return str(path)


def git(*args, cwd=None):
    subprocess.run(["git", *args], cwd=cwd, check=True, capture_output=True)


class CredentialCheckTest(unittest.TestCase):
    def test_valid_key_is_sent_only_to_official_credential_endpoint(self):
        for kind in ("personal_key", "service_key"):
            with self.subTest(kind=kind), patch("opencode_auth.request.build_opener") as build:
                opener = build.return_value
                opener.open.return_value = BytesIO(json.dumps({
                    "credential": {"kind": kind, "key_prefix": "private-prefix"},
                    "workspace": {"name": "private-workspace"},
                }).encode())
                self.assertEqual(opencode_auth.inspect_api_key("synthetic-key"), kind)
                req = opener.open.call_args.args[0]
                self.assertEqual(req.full_url, opencode_auth.CONSOLE_ME)
                self.assertEqual(req.get_method(), "GET")
                self.assertEqual(req.get_header("Authorization"), "Bearer synthetic-key")
                self.assertEqual(opener.open.call_args.kwargs, {"timeout": 15})
                self.assertIsInstance(build.call_args.args[0], opencode_auth.NoRedirect)
                self.assertIsNone(build.call_args.args[0].redirect_request(
                    req, None, 302, "redirect", {}, "https://other.example"))

    def test_refusal_or_malformed_response_cannot_leak_identity_or_pass(self):
        for body in (b'{"credential":{"kind":"session"},"secret":"synthetic-key"}',
                     b'not-json synthetic-key', b'[]',
                     b' ' * (opencode_auth.MAX_RESPONSE_BYTES + 1)):
            with self.subTest(body=body[:20]), patch("opencode_auth.request.build_opener") as build:
                build.return_value.open.return_value = BytesIO(body)
                with self.assertRaises(opencode_auth.CredentialCheckError) as exc:
                    opencode_auth.inspect_api_key("synthetic-key")
                self.assertNotIn("synthetic-key", str(exc.exception))
        for status in (302, 401, 403, 429, 503):
            with self.subTest(status=status), patch("opencode_auth.request.build_opener") as build:
                build.return_value.open.side_effect = HTTPError(
                    opencode_auth.CONSOLE_ME, status, "synthetic-key", {}, BytesIO(b"synthetic-key"))
                with self.assertRaisesRegex(opencode_auth.CredentialCheckError, f"HTTP {status}") as exc:
                    opencode_auth.inspect_api_key("synthetic-key")
                self.assertNotIn("synthetic-key", str(exc.exception))
        with patch("opencode_auth.request.build_opener") as build:
            build.return_value.open.side_effect = OSError("synthetic-key")
            with self.assertRaisesRegex(opencode_auth.CredentialCheckError, "unavailable or malformed"):
                opencode_auth.inspect_api_key("synthetic-key")
            for key in ("", "public"):
                with self.assertRaisesRegex(opencode_auth.CredentialCheckError, "non-anonymous"):
                    opencode_auth.inspect_api_key(key)
            for key in (" synthetic-key", "synthetic-key\n"):
                with self.assertRaisesRegex(opencode_auth.CredentialCheckError, "whitespace") as exc:
                    opencode_auth.inspect_api_key(key)
                self.assertNotIn("synthetic-key", str(exc.exception))
            self.assertEqual(build.call_count, 1)


class HarnessContractTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.opencode = executable(self.tmp / "opencode", FAKE_OPENCODE)
        self.helper = executable(self.tmp / "helper", FAKE_HELPER)
        self.log = self.tmp / "calls.jsonl"
        self.fake = {"FAKE_LOG": str(self.log), "FAKE_DECISION": DECISION, "FAKE_PIDFILE": str(self.tmp / "pid")}
        self.configure()
        self.saved = dict(os.environ)
        # Never contact the Console in hermetic harness tests.
        preflight = patch.object(evals, "inspect_api_key", return_value="personal_key")
        self.inspect_key = preflight.start()
        self.addCleanup(preflight.stop)
        # These runs cost nothing and belong in the test's temporary directory.
        self.volatile_roots, evals.VOLATILE_ROOTS = evals.VOLATILE_ROOTS, ()
        for key in ("CI", "GITHUB_ACTIONS"):
            os.environ.pop(key, None)

    def configure(self, **values):
        self.fake.update(values)
        (self.tmp / "fake.json").write_text(json.dumps(self.fake))

    def tearDown(self):
        evals.PRODUCTION_ROOT = PRODUCTION_ROOT
        evals.VOLATILE_ROOTS = self.volatile_roots
        os.environ.clear()
        os.environ.update(self.saved)

    def run_cases(self, *extra, case="localized-defect", layer="isolated"):
        # Earlier results are never overwritten, so every run gets its own directory.
        self.runs = getattr(self, "runs", 0) + 1
        output = self.tmp / ("out" if self.runs == 1 else f"out-{self.runs}")
        code = evals.main(["--output", str(output), "--layer", layer, "--case", case, "--opencode", self.opencode,
                           "--helper", self.helper, *extra])
        return code, json.loads((output / "results.json").read_text())

    def run_suite(self, *extra):
        self.runs = getattr(self, "runs", 0) + 1
        output = self.tmp / f"suite-{self.runs}"
        code = evals.main(["--output", str(output), "--opencode", self.opencode, "--helper", self.helper, *extra])
        return code, json.loads((output / "results.json").read_text())

    def test_every_case_is_complete(self):
        cases = evals.discover("all", set())
        isolated = [case for kind, case in cases if kind == "isolated"]
        production = [case for kind, case in cases if kind == "production"]
        self.assertGreaterEqual(len(isolated), 17)
        self.assertIn("pr-3083-round-2", {case.name for case in isolated})
        self.assertEqual({"pr-3083-round-2", "pr-3083-round-8"}, {case.name for case in production})
        for case in isolated:
            scenario, prior = evals.compose_isolated(case)
            self.assertIsInstance(prior, bool, case.name)
            self.assertIn("Decision", scenario, case.name)
            self.assertTrue((case / "graders/01-review-decision.md").is_file(), case.name)
        for case in production:
            spec = json.loads((case / "case.json").read_text())
            self.assertTrue((case / "grader.md").is_file())
            for rel in [spec["pull_request"]["body_file"], spec["work_item"]["body_file"]] + [
                    entry["file"] for entry in spec["history"]]:
                self.assertTrue((case / rel).is_file(), rel)

    def test_history_note_and_entries_are_rendered_in_order(self):
        scenario, prior = evals.compose_isolated(evals.ROOT / "scripts/review-evals/isolated/pr-3083-incomplete-history")
        self.assertTrue(prior)
        self.assertIn("Earlier review entries were not retained", scenario)
        self.assertIn("### Prior entry 1 (2026-12-14T04:40:54Z)", scenario)
        self.assertNotIn("### Prior entry 2", scenario)

    def test_pass_requires_grade_and_contract(self):
        code, report = self.run_cases()
        self.assertEqual((0, "PASS"), (code, report["results"][0]["status"]))
        self.configure(FAKE_GRADE="fail")
        code, report = self.run_cases()
        self.assertEqual((1, "FAIL"), (code, report["results"][0]["status"]))
        self.configure(FAKE_GRADE="pass")
        self.configure(FAKE_DECISION=DECISION.replace("## Standards", "## Norms"))
        code, report = self.run_cases()
        self.assertEqual("FAIL", report["results"][0]["status"])
        self.assertIn("missing section ## Standards", report["results"][0]["reason"])

    def test_outcomes_without_a_decision_never_pass(self):
        self.configure(FAKE_MODE="limit")
        code, report = self.run_cases()
        self.assertEqual((1, "PROVIDER_LIMIT"), (code, report["results"][0]["status"]))
        self.configure(FAKE_MODE="quota")
        code, report = self.run_cases()
        self.assertEqual((1, "PROVIDER_LIMIT"), (code, report["results"][0]["status"]))
        self.configure(FAKE_MODE="silent")
        code, report = self.run_cases()
        self.assertEqual((1, "NO_DECISION"), (code, report["results"][0]["status"]))

    def test_timeout_kills_the_reviewer_and_keeps_its_logs(self):
        self.configure(FAKE_MODE="hang")
        started = time.monotonic()
        code, report = self.run_cases("--timeout", "2")
        self.assertLess(time.monotonic() - started, 30)
        self.assertEqual((1, "TIMEOUT"), (code, report["results"][0]["status"]))
        pid = int((self.tmp / "pid").read_text())
        time.sleep(0.2)
        with self.assertRaises(ProcessLookupError):
            os.kill(pid, 0)
        attempt = self.tmp / "out/isolated/localized-defect/attempt-1"
        trace = json.loads((attempt / "reviewer.json").read_text())
        self.assertIn("exit", trace)
        self.assertIn("seconds", trace)

    def test_error_events_keep_a_truncated_message_in_the_trace(self):
        self.configure(FAKE_MODE="quota")
        self.run_cases()
        trace = json.loads((self.tmp / "out/isolated/localized-defect/attempt-1/reviewer.json").read_text())
        errors = [event for event in trace["events"] if event["event"] == "error"]
        self.assertEqual("provider.quota", errors[0]["error"])
        self.assertEqual("Quota exceeded.", errors[0]["message"])
        for event in trace["events"]:
            if event["event"] != "error":
                self.assertNotIn("message", event)

    def test_text_only_calls_list_read_without_allowing_any_real_file(self):
        # The free tier refuses requests whose `read` tool is denied outright, and the temporary HOME
        # of these calls can hold credentials, so exactly one path that never exists may be allowed.
        self.run_cases()
        runs = [call for call in map(json.loads, self.log.read_text().splitlines()) if "run" in call["args"]]
        self.assertEqual({True, False}, {call["grading"] for call in runs})  # reviewer and grader
        for call in runs:
            rules = json.loads(call["config"])["permissions"]
            self.assertEqual({"action": "*", "resource": "*", "effect": "deny"}, rules[0])
            self.assertEqual([("read", "eval-placeholder-never-created", "allow")],
                             [(r["action"], r["resource"], r["effect"]) for r in rules[1:]])

    def test_smoke_suite_runs_exactly_the_listed_isolated_cases(self):
        listed = evals.smoke_cases()
        self.assertTrue(listed)
        code, report = self.run_suite("--suite", "smoke")
        self.assertEqual({("isolated", name) for name in listed},
                         {(result["layer"], result["case"]) for result in report["results"]})
        for extra in (["--case", "localized-defect"], ["--layer", "all"]):
            with self.assertRaises(SystemExit):
                self.run_suite("--suite", "smoke", *extra)

    def test_results_are_refused_in_temporary_directories(self):
        evals.VOLATILE_ROOTS = self.volatile_roots
        for output in ("/tmp/review-evals", "/var/tmp/review-evals", str(self.tmp / "out"), "/dev/shm",
                       "/run/user/1000/review-evals"):
            with self.assertRaisesRegex(SystemExit, "temporary directory"):
                evals.main(["--output", output, "--case", "localized-defect",
                            "--opencode", self.opencode, "--helper", self.helper])
        self.assertFalse(self.log.exists(), "no model may be called for a refused output")

    def test_results_default_to_a_new_durable_directory(self):
        os.environ["XDG_DATA_HOME"] = str(self.tmp / "data")
        code = evals.main(["--case", "localized-defect", "--opencode", self.opencode, "--helper", self.helper])
        self.assertEqual(0, code)
        reports = list((self.tmp / "data/sandman-review-evals").glob("*/results.json"))
        self.assertEqual(1, len(reports))
        self.assertTrue(list(reports[0].parent.glob("isolated/localized-defect/attempt-1/decision.md")))

    def test_repeat_counts_every_attempt(self):
        code, report = self.run_cases("--repeat", "2")
        self.assertEqual(0, code)
        self.assertEqual({"attempts": 2, "passed": 2, "statuses": {"PASS": 2}},
                         report["summary"]["isolated/localized-defect"])

    def host_login(self, hours):
        """A host HOME whose Claude Code login expires in the given number of hours."""
        host = self.tmp / "host-home"
        (host / ".claude").mkdir(parents=True, exist_ok=True)
        (host / ".claude" / ".credentials.json").write_text(json.dumps(
            {"claudeAiOauth": {"accessToken": "host-secret", "expiresAt": int((time.time() + hours * 3600) * 1000)}}))
        os.environ["HOME"] = str(host)

    def test_claude_agent_models_are_declared_for_the_isolated_config(self):
        self.assertEqual({}, evals.claude_agent_models("opencode/big-pickle", "openai/gpt-6.2-sol#high", ""))
        high = {"variants": [{"id": "high", "settings": {"effort": "high"}}]}
        self.assertEqual({"claude-agent": {"models": {"haiku": {}, "opus": high}}},
                         evals.claude_agent_models("claude-agent/haiku", "claude-agent/opus#high",
                                                   "claude-agent/opus#high", "openai/x"))

    def test_claude_agent_runs_with_a_private_copy_of_the_host_login(self):
        self.host_login(5)
        code, report = self.run_cases("--model", "claude-agent/haiku", "--import-host-credentials")
        self.assertEqual((0, "PASS"), (code, report["results"][0]["status"]))
        runs = [call for call in map(json.loads, self.log.read_text().splitlines()) if "run" in call["args"]]
        self.assertEqual({True, False}, {call["grading"] for call in runs})  # reviewer and grader
        for call in runs:
            self.assertNotEqual(os.environ["HOME"], call["home"])
            self.assertEqual("0o600", call["claude_login"])
            self.assertEqual({"claude-agent": {"models": {"haiku": {}}}}, json.loads(call["config"])["providers"])
        for artifact in (self.tmp / "out").rglob("*"):
            if artifact.is_file():
                self.assertNotIn("host-secret", artifact.read_text(errors="replace"), artifact)

    def test_other_models_never_receive_the_claude_login(self):
        self.host_login(5)
        code, _ = self.run_cases("--model", "openai/gpt-6.2-sol", "--import-host-credentials")
        self.assertEqual(0, code)
        runs = [call for call in map(json.loads, self.log.read_text().splitlines()) if "run" in call["args"]]
        self.assertTrue(runs)
        for call in runs:
            self.assertIsNone(call["claude_login"])
            self.assertNotIn("providers", json.loads(call["config"]))

    def test_the_claude_login_reaches_only_the_claude_side_of_a_mixed_run(self):
        self.host_login(5)
        code, _ = self.run_cases("--model", "openai/gpt-6.2-sol", "--grader-model", "claude-agent/haiku",
                                 "--import-host-credentials")
        self.assertEqual(0, code)
        runs = [call for call in map(json.loads, self.log.read_text().splitlines()) if "run" in call["args"]]
        self.assertEqual({(False, None), (True, "0o600")},
                         {(call["grading"], call["claude_login"]) for call in runs})

    def test_an_earlier_run_is_never_overwritten(self):
        self.run_cases()
        earlier = (self.tmp / "out/results.json").read_text()
        self.log.unlink()
        with self.assertRaisesRegex(SystemExit, "already holds results"):
            evals.main(["--output", str(self.tmp / "out"), "--case", "resolved-finding",
                        "--opencode", self.opencode, "--helper", self.helper])
        self.assertEqual(earlier, (self.tmp / "out/results.json").read_text())
        self.assertFalse(self.log.exists(), "no model may be called for a refused output")

    def test_a_stopped_run_removes_the_login_copies_and_keeps_its_results(self):
        self.host_login(5)
        self.configure(FAKE_MODE="hang")
        output = self.tmp / "stopped"
        # A real process, because only a real SIGTERM shows what survives it.
        program = ("import importlib.util, sys\n"
                   f"sys.path.insert(0, {str(HERE)!r})\n"
                   f"spec = importlib.util.spec_from_file_location('e', {str(HERE / 'review_skill_eval.py')!r})\n"
                   "evals = importlib.util.module_from_spec(spec); spec.loader.exec_module(evals)\n"
                   "evals.VOLATILE_ROOTS = ()\n"
                   "sys.exit(evals.main(sys.argv[1:]))\n")
        process = subprocess.Popen(
            [sys.executable, "-c", program, "--output", str(output), "--case", "localized-defect",
             "--repeat", "2", "--workers", "1", "--model", "claude-agent/haiku", "--import-host-credentials",
             "--opencode", self.opencode, "--helper", self.helper],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=dict(os.environ, TMPDIR=str(self.tmp)))
        deadline = time.monotonic() + 30
        while not (self.tmp / "pid").exists() and time.monotonic() < deadline:
            time.sleep(0.05)
        process.terminate()
        self.assertEqual(1, process.wait(timeout=30))
        calls = [call for call in map(json.loads, self.log.read_text().splitlines()) if "run" in call["args"]]
        self.assertEqual(1, len(calls), "no further model call may start after the stop")
        self.assertFalse(Path(calls[0]["home"]).exists(), "the login copy must not survive the run")
        report = json.loads((output / "results.json").read_text())
        self.assertEqual(["ERROR", "ERROR"], [result["status"] for result in report["results"]])
        self.assertIn("run stopped", report["results"][1]["reason"])

    def test_claude_agent_needs_a_usable_login_and_the_local_flag(self):
        self.host_login(5)
        with self.assertRaisesRegex(SystemExit, "--import-host-credentials"):
            self.run_cases("--model", "claude-agent/haiku")
        self.host_login(0.5)
        with self.assertRaisesRegex(SystemExit, "expires in 29 minutes"):
            self.run_cases("--model", "claude-agent/haiku", "--import-host-credentials")
        (Path(os.environ["HOME"]) / ".claude" / ".credentials.json").write_text("{}")
        with self.assertRaisesRegex(SystemExit, "claude auth login"):
            self.run_cases("--model", "claude-agent/haiku", "--import-host-credentials")

    def test_host_credentials_are_refused_in_ci(self):
        os.environ["GITHUB_ACTIONS"] = "true"
        with self.assertRaises(SystemExit) as raised:
            self.run_cases("--import-host-credentials")
        self.assertIn("local runs only", str(raised.exception))

    def test_opencode_key_is_opt_in_for_ci_smoke(self):
        os.environ["GITHUB_ACTIONS"] = "true"
        os.environ["OPENCODE_API_KEY"] = "sentinel-fake-opencode-key"
        code, _ = self.run_cases()
        self.assertEqual(0, code)
        calls = [json.loads(line) for line in self.log.read_text().splitlines()]
        self.assertFalse(any(call["opencode_key_present"] for call in calls))
        self.assertTrue(all("providers" not in json.loads(call["config"]) for call in calls))
        self.inspect_key.assert_not_called()
        self.log.unlink()
        messages = StringIO()
        with redirect_stdout(messages):
            code, _ = self.run_suite("--suite", "smoke", "--use-opencode-api-key")
        self.assertEqual(0, code)
        self.assertIn("OpenCode Console credential verified: personal_key", messages.getvalue())
        self.assertNotIn("sentinel-fake-opencode-key", messages.getvalue())
        calls = [json.loads(line) for line in self.log.read_text().splitlines()]
        self.assertEqual({False, True}, {call["grading"] for call in calls})
        self.assertTrue(all(call["opencode_key_present"] for call in calls))
        self.inspect_key.assert_called_once_with("sentinel-fake-opencode-key")
        for call in calls:
            provider = json.loads(call["config"])["providers"]["opencode"]
            self.assertEqual(provider, {"env": ["OPENCODE_API_KEY"],
                                       "settings": {"apiKey": "{env:OPENCODE_API_KEY}"}})
            self.assertNotIn("sentinel-fake-opencode-key", call["config"])

    def test_authenticated_smoke_refuses_missing_key_or_other_suite(self):
        os.environ["GITHUB_ACTIONS"] = "true"
        os.environ.pop("OPENCODE_API_KEY", None)
        with self.assertRaises(SystemExit):
            self.run_suite("--suite", "smoke", "--use-opencode-api-key")
        os.environ["OPENCODE_API_KEY"] = "sentinel-fake-opencode-key"
        with self.assertRaises(SystemExit):
            self.run_cases("--use-opencode-api-key")
        self.assertFalse(self.log.exists())

    def test_authenticated_smoke_stops_before_inference_if_console_rejects_key(self):
        os.environ["GITHUB_ACTIONS"] = "true"
        os.environ["OPENCODE_API_KEY"] = "sentinel-fake-opencode-key"
        self.inspect_key.side_effect = opencode_auth.CredentialCheckError("Console credential check returned HTTP 401")
        with self.assertRaises(SystemExit):
            self.run_suite("--suite", "smoke", "--use-opencode-api-key")
        self.inspect_key.assert_called_once_with("sentinel-fake-opencode-key")
        self.assertFalse(self.log.exists())

    def test_authenticated_smoke_does_not_store_provider_error_messages(self):
        os.environ["GITHUB_ACTIONS"] = "true"
        os.environ["OPENCODE_API_KEY"] = "sentinel-fake-opencode-key"
        self.configure(FAKE_MODE="auth")
        code, report = self.run_suite("--suite", "smoke", "--use-opencode-api-key")
        self.assertEqual(1, code)
        self.assertTrue(all(result["status"] == "ERROR" for result in report["results"]))
        traces = list((self.tmp / "suite-1").rglob("reviewer.json"))
        self.assertTrue(traces)
        for trace in traces:
            data = trace.read_text()
            self.assertIn("provider.auth", data)
            self.assertNotIn("sentinel-fake-opencode-key", data)

    def test_authenticated_smoke_redacts_echoes_from_artifacts(self):
        os.environ["GITHUB_ACTIONS"] = "true"
        key = 'sentinel-fake-key-"with-escape'
        os.environ["OPENCODE_API_KEY"] = key
        self.configure(FAKE_MODE="echo-key")
        code, report = self.run_suite("--suite", "smoke", "--use-opencode-api-key")
        self.assertEqual(0, code, report["results"])
        output = self.tmp / "suite-1"
        for filename in ("decision.md", "reviewer.json", "grader.json", "results.json"):
            files = list(output.rglob(filename))
            self.assertTrue(files, filename)
            for artifact in files:
                data = artifact.read_text()
                self.assertNotIn("sentinel-fake-key-", data)
                self.assertIn("[redacted]", data)

    def make_source_repo(self):
        source = self.tmp / "source"
        source.mkdir()
        git("init", "-q", "-b", "main", cwd=source)
        git("config", "user.email", "eval@example.invalid", cwd=source)
        git("config", "user.name", "Eval", cwd=source)
        (source / "README.md").write_text("base\n")
        (source / "internal/skill/sandman/code-review").mkdir(parents=True)
        (source / "internal/skill/sandman/code-review/SKILL.md").write_text("checkout skill\n")
        (source / ".agents/skills").mkdir(parents=True)
        os.symlink("../../internal/skill/sandman", source / ".agents/skills/sandman")
        (source / ".gitignore").write_text(".sandman/\n")
        git("add", "-A", cwd=source)
        git("commit", "-qm", "base", cwd=source)
        base = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=source, text=True).strip()
        (source / "README.md").write_text("head\n")
        git("commit", "-qam", "head", cwd=source)
        head = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=source, text=True).strip()
        return source, base, head

    def production_case(self, base, head):
        root = self.tmp / "production"
        case = root / "fake-case"
        case.mkdir(parents=True)
        (case / "grader.md").write_text("---\ntype: llm\n---\n\nApprove.\n")
        (case / "case.json").write_text(json.dumps({
            "description": "fake", "repository": {"url": "file:///nonexistent", "refspecs": []},
            "head": head, "base": base, "base_branch": "main", "prior_review": False,
            "pull_request": {"number": 1, "title": "t", "body_file": "grader.md"},
            "work_item": {"number": 2, "body_file": "grader.md"}, "history": []}))
        evals.PRODUCTION_ROOT = root
        return case

    def test_production_reviews_a_pinned_checkout_with_installed_skills(self):
        source, base, head = self.make_source_repo()
        self.production_case(base, head)
        self.configure(FAKE_MODE="production")
        code, report = self.run_cases("--source-repo", str(source), case="fake-case", layer="production")
        self.assertEqual((0, "PASS"), (code, report["results"][0]["status"]), report["results"][0])
        attempt = self.tmp / "out/production/fake-case/attempt-1"
        reviewer = [json.loads(line) for line in self.log.read_text().splitlines() if not json.loads(line)["grading"]][0]
        self.assertEqual("rendered prompt for fake-case template=", reviewer["message"].splitlines()[0])
        self.assertEqual("installed skill\n", reviewer["skill"])
        self.assertEqual(base, reviewer["origin_main"])
        self.assertIn("-base\n+head", reviewer["diff"])
        self.assertFalse(Path(reviewer["cwd"]).exists(), "the production sandbox must be removed")
        inputs = json.loads((attempt / "inputs.json").read_text())
        self.assertEqual((head, base), (inputs["head"], inputs["base"]))

    def test_production_reports_reviewer_edits_and_missing_skill_load(self):
        source, base, head = self.make_source_repo()
        self.production_case(base, head)
        self.configure(FAKE_MODE="production", FAKE_TAMPER="1", FAKE_SKIP_SKILL="1")
        code, report = self.run_cases("--source-repo", str(source), case="fake-case", layer="production")
        self.assertEqual("FAIL", report["results"][0]["status"])
        self.assertIn("read-only: the reviewer changed README.md", report["results"][0]["reason"])
        self.assertIn("the reviewer did not load sandman-code-review", report["results"][0]["reason"])


if __name__ == "__main__":
    unittest.main(verbosity=2)
