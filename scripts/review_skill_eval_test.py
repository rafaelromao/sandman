"""Hermetic contracts for scripts/review_skill_eval.py; run with python3 this_file.py."""
import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("review_skill_eval", HERE / "review_skill_eval.py")
evals = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(evals)
PRODUCTION_ROOT = evals.PRODUCTION_ROOT
SMOKE_MANIFEST = evals.SMOKE_MANIFEST

DECISION = """## Summary\n\nOK.\n\n## Standards\n\n0 findings.\n\n## Spec\n\n0 findings.\n\n## Quality check\n\nNone.\n
## Findings\n\nEscalation: Level 0 — none.\n\n## Suggested next steps\n\nNo author changes requested.\n
## Decision\n\n**APPROVED**\n"""

FAKE_OPENCODE = r'''#!/usr/bin/env python3
import json, os, pathlib, re, sys, time
args = sys.argv[1:]
if args == ["--version"]:
    print("opencode v0.0.0-fake"); sys.exit(0)
# The harness isolates the environment, so the test configures the fake here.
cfg = json.loads(pathlib.Path(__file__).with_name("fake.json").read_text())
mode = cfg.get("FAKE_MODE", "pass")
message = sys.stdin.read()
grading = message.startswith("You are an independent grader")
log = pathlib.Path(cfg["FAKE_LOG"])
decision, passed = cfg["FAKE_DECISION"], cfg.get("FAKE_GRADE", "pass") == "pass"
case = attempt = None
if cfg.get("FAKE_SCRIPT"):
    # Each scenario follows its own list of attempt outcomes. The reviewer is recognised by its prompt
    # and signs its decision, so the grader of the same attempt can follow the same outcome.
    script = cfg["FAKE_SCRIPT"]
    if grading:
        case, attempt = re.search(r"scripted ([a-z0-9-]+) attempt ([0-9]+)", message).groups()
        attempt = int(attempt)
    else:
        case = next(name for name, entry in script.items() if message.endswith(entry["scenario"]))
        earlier = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
        attempt = 1 + sum(call["case"] == case and not call["grading"] for call in earlier)
        decision = decision.replace("OK.", f"scripted {case} attempt {attempt}")
    outcomes = script[case]["attempts"]
    outcome = outcomes[attempt - 1] if attempt <= len(outcomes) else "UNSCRIPTED"
    passed = outcome != "FAIL"
    if outcome == "GAP":
        decision = decision.replace("## Standards", "## Norms")
    elif outcome.startswith("GRADER_") == grading:
        mode = {"SILENT": "silent", "HANG": "hang", "LIMIT": "limit", "AUTH": "auth",
                "GARBLED": "garbled"}.get(outcome.removeprefix("GRADER_"), mode)
with log.open("a") as f:
    login = pathlib.Path(os.environ["HOME"], ".claude", ".credentials.json")
    record = {"grading": grading, "cwd": os.getcwd(), "home": os.environ["HOME"], "args": args,
              "message": message[:200], "config": os.environ.get("OPENCODE_CONFIG_CONTENT", ""),
              "claude_login": oct(login.stat().st_mode & 0o777) if login.exists() else None,
              "opencode_key_present": bool(os.environ.get("OPENCODE_API_KEY")),
              "case": case, "attempt": attempt}
    if mode == "production" and not grading:
        import subprocess
        record["skill"] = pathlib.Path(".agents/skills/sandman/code-review/SKILL.md").read_text()
        record["origin_main"] = subprocess.check_output(["git", "rev-parse", "origin/main"], text=True).strip()
        record["diff"] = pathlib.Path(".sandman/review.diff").read_text()
    f.write(json.dumps(record) + "\n")
def text(t): print(json.dumps({"type": "text", "part": {"text": t}}))
if cfg.get("FAKE_SPANS"):
    import atexit
    spans = pathlib.Path(cfg["FAKE_SPANS"])
    def span(event):
        with spans.open("a") as f:
            f.write(f"{event} {case}\n")
    span("start")
    atexit.register(span, "end")
    alone = spans.with_suffix(".alone")  # once one call waited in vain, no other call waits
    deadline = time.monotonic() + 10
    while not alone.exists() and time.monotonic() < deadline:
        live = most = 0
        for line in spans.read_text().splitlines():
            live += 1 if line.startswith("start") else -1
            most = max(most, live)
        if most >= cfg["FAKE_MEET"]:
            break
        time.sleep(0.02)
    else:
        alone.touch()
    time.sleep(0.05)  # leave room for a call beyond the worker bound to show
if mode == "hang" and "run" in args:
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
elif mode == "garbled":
    text("I would rather not grade this.")
elif mode == "silent":
    pass
elif grading:
    text(json.dumps({"passed": passed, "reason": "fake grade"}))
elif mode == "production":
    if not cfg.get("FAKE_SKIP_SKILL"):
        print(json.dumps({"type": "tool", "part": {"tool": "skill", "state": {
            "status": "completed", "input": {"name": "sandman-code-review"}}}}))
    pathlib.Path("decision.md").write_text(cfg["FAKE_DECISION"])
    if cfg.get("FAKE_TAMPER"):
        pathlib.Path("README.md").write_text("tampered\n")
    text("done")
else:
    text(decision)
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


class HarnessContractTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.opencode = executable(self.tmp / "opencode", FAKE_OPENCODE)
        self.helper = executable(self.tmp / "helper", FAKE_HELPER)
        self.log = self.tmp / "calls.jsonl"
        self.fake = {"FAKE_LOG": str(self.log), "FAKE_DECISION": DECISION, "FAKE_PIDFILE": str(self.tmp / "pid")}
        self.configure()
        self.saved = dict(os.environ)
        # These runs cost nothing and belong in the test's temporary directory.
        self.volatile_roots, evals.VOLATILE_ROOTS = evals.VOLATILE_ROOTS, ()
        for key in ("CI", "GITHUB_ACTIONS"):
            os.environ.pop(key, None)

    def configure(self, **values):
        self.fake.update(values)
        (self.tmp / "fake.json").write_text(json.dumps(self.fake))

    def tearDown(self):
        evals.PRODUCTION_ROOT = PRODUCTION_ROOT
        evals.SMOKE_MANIFEST = SMOKE_MANIFEST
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

    def script_smoke(self, scripts):
        """Select exactly these smoke scenarios, each following its scripted attempt outcomes."""
        evals.SMOKE_MANIFEST = self.tmp / "smoke.txt"
        evals.SMOKE_MANIFEST.write_text("\n".join(scripts) + "\n")
        cases = {case.name: case for _, case in evals.discover("isolated", set(scripts))}
        self.configure(FAKE_SCRIPT={name: {"scenario": evals.compose_isolated(cases[name])[0], "attempts": outcomes}
                                    for name, outcomes in scripts.items()})
        self.log.unlink(missing_ok=True)

    def run_smoke(self, scripts, *extra):
        """Run the scripted smoke suite; what it printed is left in self.printed."""
        self.script_smoke(scripts)
        with contextlib.redirect_stdout(io.StringIO()) as stdout:
            code, report = self.run_suite("--suite", "smoke", *extra)
        self.printed = stdout.getvalue()
        return code, report

    def calls(self, case, grading):
        """The attempt numbers of this scenario that reached the reviewer or the grader, in order."""
        return [call["attempt"] for call in map(json.loads, self.log.read_text().splitlines())
                if call["case"] == case and call["grading"] == grading]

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

    def test_two_equal_votes_decide_a_smoke_scenario(self):
        for votes, outcome in ((["PASS", "PASS"], "PASS"), (["FAIL", "FAIL"], "FAIL"),
                               (["PASS", "FAIL", "PASS"], "PASS"), (["FAIL", "PASS", "PASS"], "PASS"),
                               (["PASS", "FAIL", "FAIL"], "FAIL"), (["FAIL", "PASS", "FAIL"], "FAIL")):
            with self.subTest(votes=votes):
                # The script continues past the decision, so an extra attempt would show in the calls.
                code, report = self.run_smoke({"localized-defect": votes + ["PASS", "PASS"]})
                self.assertEqual(0 if outcome == "PASS" else 1, code)
                attempts = list(range(1, len(votes) + 1))
                self.assertEqual(attempts, self.calls("localized-defect", grading=False))
                self.assertEqual(attempts, self.calls("localized-defect", grading=True))
                scenario = report["scenarios"]["isolated/localized-defect"]
                self.assertEqual((outcome, votes), (scenario["outcome"], scenario["votes"]))

    def test_a_passing_vote_needs_the_grade_and_the_contract_of_one_attempt(self):
        # Attempt 1 satisfies only the grader and attempt 2 only the contract: together they are no pass.
        code, report = self.run_smoke({"localized-defect": ["GAP", "FAIL"]})
        self.assertEqual(1, code)
        self.assertEqual([(True, ["missing section ## Standards"]), (False, [])],
                         [(result["grade"]["passed"], result["contract"]["gaps"]) for result in report["results"]])
        self.assertEqual({"outcome": "FAIL", "votes": ["FAIL", "FAIL"]},
                         {key: report["scenarios"]["isolated/localized-defect"][key] for key in ("outcome", "votes")})

    def assert_incomplete(self, outcomes, status, *extra):
        """The scenario ends at the last of these outcomes, with the earlier votes and without a retry."""
        code, report = self.run_smoke({"localized-defect": outcomes + ["PASS", "PASS"]}, *extra)
        self.assertEqual(1, code)
        self.assertEqual(list(range(1, len(outcomes) + 1)), self.calls("localized-defect", grading=False))
        self.assertEqual(outcomes[:-1] + [status], [result["status"] for result in report["results"]])
        scenario = report["scenarios"]["isolated/localized-defect"]
        self.assertEqual(("INCOMPLETE", outcomes[:-1]), (scenario["outcome"], scenario["votes"]))
        self.assertIn(f"attempt {len(outcomes)} ended {status}", scenario["reason"])

    def test_an_incomplete_evaluation_is_no_vote_and_ends_the_scenario(self):
        for outcome, status in (("SILENT", "NO_DECISION"), ("LIMIT", "PROVIDER_LIMIT"), ("AUTH", "ERROR"),
                                ("GRADER_LIMIT", "PROVIDER_LIMIT"), ("GRADER_AUTH", "ERROR"),
                                ("GRADER_GARBLED", "ERROR"), ("GRADER_SILENT", "ERROR")):
            with self.subTest(outcome=outcome):
                self.assert_incomplete(["PASS", outcome], status)
        for outcome in ("HANG", "GRADER_HANG"):
            with self.subTest(outcome=outcome):
                self.assert_incomplete([outcome], "TIMEOUT", "--timeout", "3")

    def test_an_incomplete_evaluation_ends_the_scenario_wherever_it_comes(self):
        for earlier in ([], ["PASS"], ["FAIL"], ["PASS", "FAIL"], ["FAIL", "PASS"]):
            with self.subTest(earlier=earlier):
                self.assert_incomplete(earlier + ["LIMIT"], "PROVIDER_LIMIT")

    def test_every_smoke_scenario_must_pass_on_its_own(self):
        code, report = self.run_smoke({"failed-architectural-remediation": ["FAIL", "PASS", "PASS"],
                                       "localized-defect": ["PASS", "PASS"]})
        self.assertEqual(0, code, "an outvoted attempt must not fail the suite")
        self.assertEqual({"scenarios": {"passed": 2, "total": 2}, "attempts": {"passed": 4, "total": 5}},
                         report["totals"])
        # Most attempts pass here, but two scenarios did not.
        code, report = self.run_smoke({
            "failed-architectural-remediation": ["PASS", "FAIL", "PASS"], "first-review-systemic-defect": ["PASS", "PASS"],
            "localized-defect": ["PASS", "FAIL", "FAIL"], "resolved-finding": ["PASS", "LIMIT"],
            "successful-architectural-remediation": ["PASS", "PASS"]})
        self.assertEqual(1, code)
        self.assertEqual({"isolated/failed-architectural-remediation": "PASS", "isolated/localized-defect": "FAIL",
                          "isolated/first-review-systemic-defect": "PASS", "isolated/resolved-finding": "INCOMPLETE",
                          "isolated/successful-architectural-remediation": "PASS"},
                         {name: scenario["outcome"] for name, scenario in report["scenarios"].items()})
        self.assertEqual({"scenarios": {"passed": 3, "total": 5}, "attempts": {"passed": 8, "total": 12}},
                         report["totals"])

    def test_an_outvoted_attempt_stays_visible(self):
        code, report = self.run_smoke({"localized-defect": ["GAP", "PASS", "PASS"]})
        self.assertEqual(0, code)
        outvoted = report["results"][0]
        self.assertEqual(("FAIL", 1), (outvoted["status"], outvoted["attempt"]))
        self.assertEqual("contract: missing section ## Standards", outvoted["reason"])
        self.assertEqual((True, ["missing section ## Standards"]),
                         (outvoted["grade"]["passed"], outvoted["contract"]["gaps"]))
        self.assertEqual({"attempts": 3, "passed": 2, "statuses": {"FAIL": 1, "PASS": 2}},
                         report["summary"]["isolated/localized-defect"])
        attempts = self.tmp / f"suite-{self.runs}/isolated/localized-defect"
        for number in (1, 2, 3):
            for name in ("prompt.md", "decision.md", "reviewer.json", "grader.json", "result.json"):
                self.assertTrue((attempts / f"attempt-{number}" / name).is_file(), (number, name))
        self.assertEqual(outvoted, json.loads((attempts / "attempt-1/result.json").read_text()))
        self.assertIsNone(report["repeat"], "voting decides the number of attempts")
        for line in ("FAIL isolated/localized-defect attempt 1: contract: missing section ## Standards",
                     "scenario PASS isolated/localized-defect (votes: FAIL, PASS, PASS): 2 of 3 votes agree",
                     "1/1 review smoke scenarios passed", "2/3 code-review evaluation attempts passed"):
            self.assertIn(line, self.printed.splitlines())

    def test_smoke_scenarios_share_the_workers_and_never_overlap_themselves(self):
        names = ["failed-architectural-remediation", "first-review-systemic-defect", "localized-defect",
                 "resolved-finding"]
        # Calls wait for a second one, so a run that never overlaps scenarios is caught without timing luck.
        self.configure(FAKE_MEET=2, FAKE_SPANS=str(self.tmp / "spans"))
        code, _ = self.run_smoke({name: ["PASS", "FAIL", "PASS"] for name in names}, "--workers", "2")
        self.assertEqual(0, code)
        live, most = [], 0
        for line in (self.tmp / "spans").read_text().splitlines():
            event, name = line.split()
            if event == "end":
                live.remove(name)
                continue
            self.assertNotIn(name, live, "attempts of one scenario must follow each other")
            live.append(name)
            most = max(most, len(live))
        self.assertEqual(2, most)
        homes = [call["home"] for call in map(json.loads, self.log.read_text().splitlines())]
        self.assertEqual(len(names) * 3 * 2, len(set(homes)), "every reviewer and grader session is fresh")

    def test_a_stop_between_attempts_leaves_the_scenario_incomplete(self):
        attempt = evals.Runner.attempt

        def attempt_then_stop(runner, *args):
            result = attempt(runner, *args)
            runner.stop()
            return result

        with mock.patch.object(evals.Runner, "attempt", attempt_then_stop):
            code, report = self.run_smoke({"localized-defect": ["PASS", "PASS"]})
        self.assertEqual(1, code)
        self.assertEqual([1], self.calls("localized-defect", grading=False))
        scenario = report["scenarios"]["isolated/localized-defect"]
        self.assertEqual(("INCOMPLETE", ["PASS"]), (scenario["outcome"], scenario["votes"]))
        self.assertIn("run stopped before this attempt", scenario["reason"])

    def test_a_stopped_smoke_run_keeps_only_the_outcomes_already_decided(self):
        names = ["failed-architectural-remediation", "localized-defect", "resolved-finding"]
        for hanging in ("HANG", "GRADER_HANG"):
            with self.subTest(hanging=hanging):
                self.script_smoke(dict(zip(names, (["PASS", "PASS"], ["PASS", hanging], ["PASS", "PASS"]))))
                (self.tmp / "pid").unlink(missing_ok=True)
                output = self.tmp / f"stopped-{hanging}"
                self.assertEqual(1, self.stop_while_hanging("--output", str(output), "--suite", "smoke",
                                                            "--workers", "1"))
                report = json.loads((output / "results.json").read_text())
                self.assertEqual(dict(zip(names, ("PASS", "INCOMPLETE", "INCOMPLETE"))),
                                 {name: report["scenarios"][f"isolated/{name}"]["outcome"] for name in names})
                self.assertEqual([[1, 2], [1, 2], []], [self.calls(name, grading=False) for name in names])
                # The attempt that was cut off and the one that never started both stay on record.
                self.assertEqual(["PASS", "PASS", "PASS", "ERROR", "ERROR"],
                                 [result["status"] for result in report["results"]])
                self.assertEqual({"scenarios": {"passed": 1, "total": 3}, "attempts": {"passed": 3, "total": 5}},
                                 report["totals"])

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
        self.assertEqual(2, report["repeat"])
        # Outside the smoke suite every attempt runs and counts: nothing is voted.
        self.configure(FAKE_GRADE="fail")
        code, report = self.run_cases("--repeat", "3")
        self.assertEqual(1, code)
        self.assertEqual({"attempts": 3, "passed": 0, "statuses": {"FAIL": 3}},
                         report["summary"]["isolated/localized-defect"])
        self.assertEqual({"model", "grader_model", "opencode", "template", "layer", "repeat", "summary", "results"},
                         set(report))

    def test_repeat_is_refused_for_the_smoke_suite(self):
        for count in ("1", "3"):
            with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()) as stderr:
                self.run_suite("--suite", "smoke", "--repeat", count)
            self.assertIn("--repeat", stderr.getvalue())
        self.assertFalse(self.log.exists(), "no model may be called")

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

    def stop_while_hanging(self, *args):
        """Send SIGTERM once the fake reviewer hangs, and return the exit code."""
        # A real process, because only a real SIGTERM shows what survives it.
        program = ("import importlib.util, pathlib, sys\n"
                   f"spec = importlib.util.spec_from_file_location('e', {str(HERE / 'review_skill_eval.py')!r})\n"
                   "evals = importlib.util.module_from_spec(spec); spec.loader.exec_module(evals)\n"
                   "evals.VOLATILE_ROOTS = ()\n"
                   f"evals.SMOKE_MANIFEST = pathlib.Path({str(evals.SMOKE_MANIFEST)!r})\n"
                   "sys.exit(evals.main(sys.argv[1:]))\n")
        process = subprocess.Popen(
            [sys.executable, "-c", program, *args, "--opencode", self.opencode, "--helper", self.helper],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=dict(os.environ, TMPDIR=str(self.tmp)))
        deadline = time.monotonic() + 30
        while not (self.tmp / "pid").exists() and time.monotonic() < deadline:
            time.sleep(0.05)
        process.terminate()
        return process.wait(timeout=30)

    def test_a_stopped_run_removes_the_login_copies_and_keeps_its_results(self):
        self.host_login(5)
        self.configure(FAKE_MODE="hang")
        output = self.tmp / "stopped"
        self.assertEqual(1, self.stop_while_hanging(
            "--output", str(output), "--case", "localized-defect", "--repeat", "2", "--workers", "1",
            "--model", "claude-agent/haiku", "--import-host-credentials"))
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
        self.log.unlink()
        code, _ = self.run_suite("--suite", "smoke", "--use-opencode-api-key")
        self.assertEqual(0, code)
        calls = [json.loads(line) for line in self.log.read_text().splitlines()]
        self.assertEqual({False, True}, {call["grading"] for call in calls})
        self.assertTrue(all(call["opencode_key_present"] for call in calls))

    def test_authenticated_smoke_refuses_missing_key_or_other_suite(self):
        os.environ["GITHUB_ACTIONS"] = "true"
        os.environ.pop("OPENCODE_API_KEY", None)
        with self.assertRaises(SystemExit):
            self.run_suite("--suite", "smoke", "--use-opencode-api-key")
        os.environ["OPENCODE_API_KEY"] = "sentinel-fake-opencode-key"
        with self.assertRaises(SystemExit):
            self.run_cases("--use-opencode-api-key")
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
