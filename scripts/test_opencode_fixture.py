"""Contract checks for the scripted OpenCode model endpoint."""
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import unittest
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from opencode_fixture import MODEL_REF, Script, Tool, Turn, cli_version_matches, serve


class FixtureTest(unittest.TestCase):
    def test_subagent_completion_is_bound_to_the_launch_not_the_ack_order(self):
        parent = [{"role": "user", "content": "Delegate review"}]
        tools = [{"function": {"name": name}} for name in ("subagent", "read")]
        child = [{"role": "user", "content": "Review the fixture"}]
        child_read = [*child, {"role": "assistant", "tool_calls": [
            {"id": "call_2", "function": {"name": "read"}}]},
            {"role": "tool", "tool_call_id": "call_2", "content": "Review criteria"}]
        launched = [*parent, {"role": "assistant", "tool_calls": [
            {"id": "call_1", "function": {"name": "subagent"}}]},
            {"role": "tool", "tool_call_id": "call_1", "content":
             "The subagent is working in the background (sessionID: child-session)."}]

        def exchange(script, messages):
            return script.exchange({"model": "scripted", "stream": True,
                                    "messages": messages, "tools": tools})[1]

        def completion(session):
            return [*launched, {"role": "user", "content":
                f'<background-result kind="subagent" sessionID="{session}" state="completed">'
                '\nChild complete\n</background-result>'}]

        turns = [Turn("user", "Delegate review", Tool("subagent", {})),
                 Turn("user", "Review the fixture", Tool("read", {})),
                 Turn("tool", "Review criteria", "Child complete"),
                 Turn("subagent-result", "Child complete", "Parent complete")]
        for ack_timing in ("before child", "after child", "history only"):
            with self.subTest(ack_timing=ack_timing):
                script = Script(turns)
                exchange(script, parent)
                if ack_timing == "before child":
                    exchange(script, launched)
                exchange(script, child)
                if ack_timing == "after child":
                    exchange(script, launched)
                exchange(script, child_read)
                self.assertEqual(exchange(script, completion("child-session")), "Parent complete")
                script.verify()

        script = Script(turns)
        exchange(script, parent)
        exchange(script, child)
        exchange(script, child_read)
        with self.assertRaisesRegex(ValueError, "expected completion from the launched subagent session"):
            exchange(script, completion("another-session"))
        with self.assertRaisesRegex(AssertionError, "subagent completion outstanding"):
            script.verify()

    def test_version_requires_the_v2_cli_version(self):
        self.assertTrue(cli_version_matches("opencode v2.1.2\n", "2.1.2"))
        self.assertFalse(cli_version_matches("2.1.2", "2.1.2"))
        self.assertFalse(cli_version_matches("opencode v2.1.20", "2.1.2"))

    def test_config_uses_v2_provider_and_permission_rules(self):
        with serve([]) as fixture:
            config = json.loads(fixture.config({"bash": "allow", "task": "deny"}))
            self.assertEqual(config["model"], MODEL_REF)
            self.assertEqual(config["providers"]["fixture"]["settings"]["baseURL"], fixture.url)
            self.assertEqual(config["providers"]["fixture"]["package"],
                             "@opencode/ai/providers/openai-compatible")
            self.assertEqual(config["permissions"], [
                {"action": "bash", "resource": "*", "effect": "allow"},
                {"action": "task", "resource": "*", "effect": "deny"},
            ])
            self.assertNotIn("enabled_providers", config)
            self.assertNotIn("permission", config)
            self.assertNotIn("provider", config)

    def test_optional_authorization_header_is_checked_without_disclosing_it(self):
        body = {"model": "scripted", "stream": True,
                "messages": [{"role": "user", "content": "Expected input"}]}
        for key in (None, "wrong-synthetic-secret"):
            with self.subTest(key_present=key is not None), serve(
                    [Turn("user", "Expected input", "OK")],
                    expected_authorization="Bearer synthetic-secret") as fixture:
                with self.assertRaises(HTTPError) as error:
                    send(fixture.url, body, authorization=key)
                self.assertEqual(error.exception.code, 400)
                error.exception.close()
                with self.assertRaisesRegex(AssertionError, "incorrect Authorization header") as exc:
                    fixture.verify()
                self.assertNotIn("synthetic-secret", str(exc.exception))
                self.assertEqual(fixture.position, 0)
                send(fixture.url, body, authorization="Bearer synthetic-secret")
                with self.assertRaises(AssertionError):
                    fixture.verify()
        with serve([Turn("user", "Expected input", "OK")],
                   expected_authorization="Bearer synthetic-secret") as fixture:
            self.assertIn('"content":"OK"', send(fixture.url, body, authorization="Bearer synthetic-secret"))
            fixture.verify()

    def test_streams_a_tool_then_checks_its_result(self):
        with serve([
            Turn("user", "Run the local build", Tool("bash", {"command": "make"})),
            Turn("tool", "BUILD_OK", "Done"),
        ]) as fixture:
            request = {
                "model": "scripted", "stream": True,
                "messages": [{"role": "user", "content": "Run the local build"}],
                "tools": [{"type": "function", "function": {"name": "bash"}}],
            }
            stream = send(fixture.url, request)
            self.assertIn('"finish_reason":"tool_calls"', stream)
            self.assertIn(r'{\"command\":\"make\"}', stream)
            request["messages"].extend([
                {"role": "assistant", "tool_calls": [
                    {"id": "call_1", "function": {"name": "bash"}}]},
                {"role": "tool", "tool_call_id": "call_1", "content": "BUILD_OK"},
            ])
            self.assertIn('"content":"Done"', send(fixture.url, request))
            fixture.verify()

    def test_wrong_request_cannot_pass_even_after_a_successful_request(self):
        with serve([Turn("user", "Expected input", "OK")]) as fixture:
            request = {"model": "scripted", "stream": True,
                       "messages": [{"role": "user", "content": "Wrong input"}]}
            with self.assertRaises(HTTPError) as error:
                send(fixture.url, request)
            self.assertEqual(error.exception.code, 400)
            error.exception.close()
            request["messages"][0]["content"] = "Expected input"
            send(fixture.url, request)
            with self.assertRaisesRegex(AssertionError, "expected user message"):
                fixture.verify()

    def test_missing_required_request_cannot_pass(self):
        with serve([Turn("user", "Expected input", "OK")]) as fixture:
            with self.assertRaisesRegex(AssertionError, "0 of 1"):
                fixture.verify()

    def test_unexpected_method_cannot_be_ignored(self):
        with serve([Turn("user", "Expected input", "OK")]) as fixture:
            with self.assertRaises(HTTPError) as error:
                urlopen(fixture.url + "/models", timeout=5)
            error.exception.close()
            send(fixture.url, {"model": "scripted", "stream": True,
                               "messages": [{"role": "user", "content": "Expected input"}]})
            with self.assertRaisesRegex(AssertionError, "unsupported model request method 'GET'"):
                fixture.verify()

    def test_tool_has_to_be_offered_by_the_cli(self):
        with serve([Turn("user", "Run build", Tool("bash", {"command": "make"}))]) as fixture:
            with self.assertRaises(HTTPError) as error:
                send(fixture.url, {"model": "scripted", "stream": True,
                                   "messages": [{"role": "user", "content": "Run build"}],
                                   "tools": [{"function": {"name": "read"}}]})
            error.exception.close()
            with self.assertRaisesRegex(AssertionError, "expected offered tool 'bash'"):
                fixture.verify()

    def test_tool_result_must_belong_to_the_scripted_call(self):
        with serve([Turn("user", "Run build", Tool("bash", {})),
                    Turn("tool", "BUILD_OK", "Done")]) as fixture:
            request = {"model": "scripted", "stream": True,
                       "messages": [{"role": "user", "content": "Run build"}],
                       "tools": [{"function": {"name": "bash"}}]}
            send(fixture.url, request)
            request["messages"].extend([
                {"role": "assistant", "tool_calls": [
                    {"id": "call_1", "function": {"name": "bash"}}]},
                {"role": "tool", "tool_call_id": "unrelated", "content": "BUILD_OK"},
            ])
            with self.assertRaises(HTTPError) as error:
                send(fixture.url, request)
            error.exception.close()
            with self.assertRaisesRegex(AssertionError, "expected result for 'bash' call 'call_1'"):
                fixture.verify()

    @unittest.skipUnless(os.environ.get("SANDMAN_OPENCODE_FIXTURE_TRACER") == "1",
                         "enable inside the pinned OpenCode image with --network none")
    def test_pinned_cli_executes_a_real_build_tool(self):
        manifest = json.loads(Path(__file__).with_name("release_scenarios.json").read_text())
        pin = manifest["providers"]["opencode"]["cli"]
        self.assertTrue(cli_version_matches(subprocess.check_output(["opencode", "--version"], text=True), pin))
        with tempfile.TemporaryDirectory() as root, serve([
            Turn("user", "Run the local tracer build", Tool("shell", {
                "command": "make", "timeout": 10000,
            })),
            Turn("tool", "TRACER_BUILD_OK", "Tracer complete"),
        ]) as fixture:
            workspace = Path(root, "workspace")
            workspace.mkdir()
            (workspace / "Makefile").write_text("all:\n\t@printf 'TRACER_BUILD_OK\\n' | tee result.txt\n")
            self.run_cli(root, workspace, fixture, "Run the local tracer build", "Tracer complete")
            self.assertEqual((workspace / "result.txt").read_text(), "TRACER_BUILD_OK\n")

    @unittest.skipUnless(os.environ.get("SANDMAN_OPENCODE_FIXTURE_TRACER") == "1",
                         "enable with the pinned OpenCode CLI")
    def test_pinned_cli_creates_a_real_child_session(self):
        with tempfile.TemporaryDirectory() as root:
            repo = Path(root, "repo")
            subprocess.run(["git", "init", "-q", str(repo)], check=True)
            subprocess.run(["git", "-C", str(repo), "-c", "user.name=Fixture", "-c",
                            "user.email=fixture@example.invalid", "commit", "--allow-empty",
                            "-qm", "fixture"], check=True)
            workspace = Path(root, "worktree")
            subprocess.run(["git", "-C", str(repo), "worktree", "add", "-q", "--detach",
                            str(workspace)], check=True)
            prompt = render_review_prompt(root, workspace)
            with serve([
                Turn("user", "Delegate the tracer review", Tool("subagent", {
                    "description": "Review fixture", "prompt": prompt, "agent": "general",
                })),
                Turn("user", prompt, "Child reviewed the fixture"),
                Turn("subagent-result", "Child reviewed the fixture", "Parent complete"),
            ]) as fixture:
                self.run_cli(root, workspace, fixture, "Delegate the tracer review", "Parent complete")
            db = Path(root, "data", "opencode", "opencode.db")
            with sqlite3.connect(db.as_uri() + "?mode=ro", uri=True) as connection:
                children = connection.execute(
                    "select id from session_v2 where parent_id is not null"
                ).fetchall()
                self.assertEqual(len(children), 1)
                first_user = connection.execute(
                    "select data from session_message where session_id = ? and type = 'user' order by seq limit 1",
                    (children[0][0],),
                ).fetchone()
            self.assertIsNotNone(first_user)
            text = json.loads(first_user[0])["text"]
            self.assertEqual(text, "You are a subagent spawned by another session.\n" + prompt)

    def run_cli(self, root, workspace, fixture, prompt, result):
        env = fixture.environment(root, {"shell": "allow", "subagent": "allow"})
        cli = subprocess.run(
            ["opencode", "run", "--standalone", "--format", "json", "--title", "tracer",
             "--model", MODEL_REF, prompt],
            cwd=workspace, env=env, capture_output=True, text=True, timeout=45,
        )
        fixture.verify()
        self.assertEqual(cli.returncode, 0, cli.stdout + cli.stderr)
        self.assertIn(result, cli.stdout)
        return env


def send(url, body, authorization=None):
    headers = {"Content-Type": "application/json"}
    if authorization is not None:
        headers["Authorization"] = authorization
    request = Request(url + "/chat/completions", data=json.dumps(body).encode(), headers=headers)
    with urlopen(request, timeout=5) as response:
        return response.read().decode()


def render_review_prompt(root, workspace):
    helper = Path(__file__).resolve().parents[1] / "internal/skill/sandman/blind-review/review-prompt-v1.sh"
    head = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=workspace, text=True).strip()
    gh = Path(root, "gh")
    gh.write_text("""#!/bin/sh
case "$1 $2" in
  'pr view')
    printf '{"number":17,"title":"Fixture review","body":"Closes #42","state":"OPEN","headRefOid":"%s","baseRefName":"main"}\\n' "$FIXTURE_HEAD";;
  'api graphql')
    printf '%s\\n' '{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":42}],"pageInfo":{"hasNextPage":false}}}}}}';;
  'issue view') printf '%s\\n' '{"body":"Exercise the native child tool."}';;
  'api --paginate') printf '%s\\n' '[]';;
  *) exit 1;;
esac
""")
    gh.chmod(0o700)
    return subprocess.check_output(
        ["sh", helper, "--repository", "owner/repo", "--pull-request", "17",
         "--head-sha", head, "--run-dir", root],
        cwd=workspace, env={**os.environ, "PATH": root + os.pathsep + os.environ["PATH"],
                            "FIXTURE_HEAD": head}, text=True, timeout=10,
    )


if __name__ == "__main__":
    unittest.main()
