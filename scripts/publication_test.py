import copy
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from publication_candidate import candidate
from publication_finalize import verify
from publication_gate import validate

# Python drops assert statements under -O, and a gate must refuse there too.
INTERPRETER_FLAGS = ((), ('-O',))


def run_script(name, flags, inputs, cwd=None):
    """Run a script as the release workflow does. It sees only the given release inputs, not CI's own."""
    inherited = {key: value for key, value in os.environ.items()
                 if not key.startswith(('GITHUB_', 'RELEASE_', 'NEEDS_JSON', 'PYTHONOPTIMIZE'))}
    return subprocess.run([sys.executable, *flags, str(Path(__file__).with_name(name))],
                          cwd=cwd, env=dict(inherited, **inputs), capture_output=True, text=True)


def changed(values, changes):
    """Copy values with the changes applied; None removes the key."""
    return {key: value for key, value in dict(values, **changes).items() if value is not None}


class PublicationTests(unittest.TestCase):
    def setUp(self):
        self.context = dict(GITHUB_SHA='a' * 40, GITHUB_WORKFLOW_SHA='a' * 40,
                            GITHUB_REF='refs/heads/main', GITHUB_EVENT_NAME='push',
                            GITHUB_REPOSITORY='rafaelromao/sandman',
                            GITHUB_WORKFLOW_REF='rafaelromao/sandman/.github/workflows/release.yml@refs/heads/main')
        self.needs = {name: dict(result='success') for name in
                      ('candidate', 'quality', 'regression', 'native')}
        self.needs['candidate']['outputs'] = dict(sha='a' * 40, tag='v1.0.0-rc.7')

    def assert_refused(self, result, error):
        self.assertNotEqual(result.returncode, 0, 'the gate accepted the input')
        self.assertEqual(result.stderr.splitlines()[-1], error)

    def run_gate(self, flags, context, needs):
        inputs = dict(changed(self.context, context), NEEDS_JSON=json.dumps(changed(self.needs, needs)))
        return run_script('publication_gate.py', flags, inputs)

    def test_gate_accepts_validated_events(self):
        for event in ('push', 'workflow_dispatch'):
            for flags in INTERPRETER_FLAGS:
                with self.subTest(event=event, flags=flags):
                    result = self.run_gate(flags, dict(GITHUB_EVENT_NAME=event), {})
                    self.assertEqual(result.returncode, 0, result.stderr)

    def test_gate_refuses_each_condition_on_its_own(self):
        cases = (
            ('ValueError: incomplete validation', {}, dict(regression=dict(result='failure'))),
            ('ValueError: invalid SHA', dict(GITHUB_SHA='A' * 40, GITHUB_WORKFLOW_SHA='A' * 40),
             dict(candidate=dict(result='success', outputs=dict(sha='A' * 40, tag='v1.0.0')))),
            ('ValueError: invalid repository', dict(GITHUB_REPOSITORY='attacker/sandman'), {}),
            ('ValueError: invalid ref', dict(GITHUB_REF='refs/heads/release-please--branches--main'), {}),
            ('ValueError: invalid event', dict(GITHUB_EVENT_NAME='pull_request'), {}),
            ('ValueError: invalid provenance', dict(GITHUB_WORKFLOW_REF='spoofed-status'), {}),
            ('ValueError: stale workflow source', dict(GITHUB_WORKFLOW_SHA='b' * 40), {}),
            ('ValueError: missing validation', {}, dict(quality=None)),
            ('ValueError: missing validation', {}, dict(regression=None)),
            ('ValueError: missing validation', {}, dict(native=None)),
            ('ValueError: missing validation', {}, dict(unknown=dict(result='success'))),
            ('ValueError: source mismatch', {},
             dict(candidate=dict(result='success', outputs=dict(sha='b' * 40, tag='v1.0.0')))),
            ('ValueError: invalid tag', {},
             dict(candidate=dict(result='success', outputs=dict(sha='a' * 40, tag='v1.0')))),
            # Missing input is refused too.
            ("KeyError: 'GITHUB_SHA'", dict(GITHUB_SHA=None), {}),
            ("KeyError: 'GITHUB_REPOSITORY'", dict(GITHUB_REPOSITORY=None), {}),
            ("KeyError: 'GITHUB_REF'", dict(GITHUB_REF=None), {}),
            ("KeyError: 'GITHUB_EVENT_NAME'", dict(GITHUB_EVENT_NAME=None), {}),
            ("KeyError: 'GITHUB_WORKFLOW_REF'", dict(GITHUB_WORKFLOW_REF=None), {}),
            ("KeyError: 'GITHUB_WORKFLOW_SHA'", dict(GITHUB_WORKFLOW_SHA=None), {}),
            ("KeyError: 'result'", {}, dict(native={})),
            ("KeyError: 'outputs'", {}, dict(candidate=dict(result='success'))),
            ("KeyError: 'sha'", {}, dict(candidate=dict(result='success', outputs=dict(tag='v1.0.0')))),
            ("KeyError: 'tag'", {}, dict(candidate=dict(result='success', outputs=dict(sha='a' * 40)))),
        )
        for error, context, needs in cases:
            for flags in INTERPRETER_FLAGS:
                with self.subTest(error=error, context=context, needs=needs, flags=flags):
                    self.assert_refused(self.run_gate(flags, context, needs), error)

    def test_validated_path(self):
        validate(self.needs, self.context)
        self.context['GITHUB_EVENT_NAME'] = 'workflow_dispatch'
        validate(self.needs, self.context)

    def test_incomplete_jobs(self):
        for name in self.needs:
            for state in ('failure', 'cancelled', 'skipped', '', 'in_progress'):
                with self.subTest(name=name, state=state):
                    needs = copy.deepcopy(self.needs)
                    needs[name]['result'] = state
                    with self.assertRaisesRegex(ValueError, '^incomplete validation$'):
                        validate(needs, self.context)
            needs = copy.deepcopy(self.needs)
            del needs[name]
            with self.assertRaisesRegex(ValueError, '^missing validation$'):
                validate(needs, self.context)

    def test_mismatched_source(self):
        self.needs['candidate']['outputs']['sha'] = 'b' * 40
        with self.assertRaisesRegex(ValueError, '^source mismatch$'):
            validate(self.needs, self.context)

    def test_stale_and_invalid_provenance(self):
        for key, value, message in (
            ('GITHUB_WORKFLOW_SHA', 'b' * 40, 'stale workflow source'),
            ('GITHUB_WORKFLOW_REF', 'spoofed-status', 'invalid provenance'),
            ('GITHUB_EVENT_NAME', 'pull_request', 'invalid event'),
            ('GITHUB_REF', 'refs/heads/release-please--branches--main', 'invalid ref'),
            ('GITHUB_REPOSITORY', 'attacker/sandman', 'invalid repository'),
        ):
            context = dict(self.context, **{key: value})
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, f'^{message}$'):
                validate(self.needs, context)

    def test_candidate(self):
        self.assertEqual(candidate({'.': '1.0.0-rc.7'}, {'.': '1.0.0-rc.6'}), 'v1.0.0-rc.7')
        self.assertEqual(candidate({'.': '1.0.0'}, {'.': '1.0.0'}), '')
        with self.assertRaises(ValueError):
            candidate({'.': '../wrong'}, {'.': '1.0.0'})

    def run_candidate(self, flags, inputs, version='1.0.0-rc.7', previous='1.0.0-rc.6'):
        """Select the candidate of a checkout at commit 'a' * 40; return the result and the job output."""
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            git = directory / 'git'
            git.write_text('#!/bin/sh\ncase "$1" in\nrev-parse) echo "$HEAD_SHA";;\nshow) echo "$PREVIOUS";;\nesac\n')
            git.chmod(0o755)
            (directory / '.release-please-manifest.json').write_text(json.dumps({'.': version}))
            output = directory / 'output'
            output.touch()
            result = run_script('publication_candidate.py', flags, dict(
                inputs, PATH=tmp + ':' + os.environ['PATH'], HEAD_SHA='a' * 40,
                PREVIOUS=json.dumps({'.': previous}), GITHUB_OUTPUT=str(output)), cwd=tmp)
            return result, output.read_text()

    def test_candidate_writes_the_checked_out_source(self):
        for previous, tag in (('1.0.0-rc.6', 'v1.0.0-rc.7'), ('1.0.0-rc.7', '')):
            for flags in INTERPRETER_FLAGS:
                with self.subTest(previous=previous, flags=flags):
                    result, output = self.run_candidate(flags, dict(GITHUB_SHA='a' * 40), previous=previous)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(output, f'tag={tag}\nsha={"a" * 40}\n')

    def test_candidate_refuses_each_condition_on_its_own(self):
        source = dict(GITHUB_SHA='a' * 40)
        for error, inputs, version in (
            ('ValueError: checkout does not match GITHUB_SHA', dict(GITHUB_SHA='b' * 40), '1.0.0-rc.7'),
            ("KeyError: 'GITHUB_SHA'", {}, '1.0.0-rc.7'),
            ('ValueError: invalid release version', source, '../wrong'),
        ):
            for flags in INTERPRETER_FLAGS:
                with self.subTest(error=error, flags=flags):
                    result, output = self.run_candidate(flags, inputs, version)
                    self.assert_refused(result, error)
                    self.assertEqual(output, '')

    def test_prepare_never_overwrites_or_moves_tags(self):
        for case, tag_sha, draft, assets, succeeds in (
            ('new', 'a' * 40, None, [], True),
            ('missing-tag', 'a' * 40, None, [], True),
            ('api-error', 'a' * 40, None, [], False),
            ('empty-draft', 'a' * 40, True, [], True),
            ('published', 'a' * 40, False, [{'name': 'archive'}], True),
            ('partial-draft', 'a' * 40, True, [{'name': 'archive'}], False),
            ('wrong-sha', 'b' * 40, True, [], False),
        ):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as tmp:
                directory = Path(tmp)
                (directory / 'git').write_text('#!/bin/sh\ncase "$1" in\nshow-ref) if [ "$CASE" = missing-tag ]; then exit 1; fi;;\nrev-parse) if [ "$2" = HEAD ]; then echo "$RELEASE_SHA"; else echo "$TAG_SHA"; fi;;\nesac\n')
                (directory / 'gh').write_text('#!/bin/sh\necho "$*" >> "$CALLS"\nif [ "$CASE" = api-error ]; then exit 1; fi\ncase "$*" in\n*--paginate*) echo "$RELEASES";;\nesac\n')
                for name in ('git', 'gh'):
                    (directory / name).chmod(0o755)
                releases = [] if draft is None else [dict(tag_name='v1.0.0', draft=draft, assets=assets)]
                environment = dict(os.environ, PATH=tmp + ':' + os.environ['PATH'],
                                   CASE=case, RELEASE_SHA='a' * 40, TAG_SHA=tag_sha, RELEASE_TAG='v1.0.0',
                                   GITHUB_REPOSITORY='rafaelromao/sandman', GITHUB_OUTPUT=tmp + '/output',
                                   CALLS=tmp + '/calls', RELEASES=json.dumps([releases]))
                result = subprocess.run(['bash', str(Path(__file__).with_name('publication_prepare.sh'))],
                                        env=environment, capture_output=True, text=True)
                self.assertEqual(result.returncode == 0, succeeds, result.stderr)
                calls = (directory / 'calls').read_text() if (directory / 'calls').exists() else ''
                self.assertNotIn('--clobber', calls)
                self.assertNotIn('PATCH', calls)
                if case == 'missing-tag':
                    self.assertIn('POST', calls)
                if case == 'published':
                    self.assertEqual((directory / 'output').read_text(), 'complete=true\n')
                    self.assertNotIn('release create', calls)

    def test_finalization_checks_complete_assets(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            names = [f'sandman_1.0.0_{platform}.tar.gz' for platform in
                     ('linux_amd64', 'linux_arm64', 'darwin_amd64', 'darwin_arm64')]
            for name in names:
                (directory / name).write_bytes(b'archive')
            digest = hashlib.sha256(b'archive').hexdigest()
            (directory / 'checksums.txt').write_text(''.join(f'{digest}  {name}\n' for name in names))
            verify(directory, '1.0.0')
            (directory / names[0]).write_bytes(b'corrupt')
            with self.assertRaisesRegex(ValueError, '^invalid checksum$'):
                verify(directory, '1.0.0')
            (directory / names[0]).unlink()
            with self.assertRaisesRegex(ValueError, '^unexpected assets$'):
                verify(directory, '1.0.0')

    def finalize(self, flags, signed, published):
        """Finalize a draft that holds the published files; return the result and the gh calls."""
        with tempfile.TemporaryDirectory() as tmp:
            workspace, draft = Path(tmp) / 'workspace', Path(tmp) / 'draft'
            (workspace / 'dist').mkdir(parents=True)
            draft.mkdir()
            if signed is not None:
                (workspace / 'dist' / 'checksums.txt').write_bytes(signed)
            for name, content in published.items():
                (draft / name).write_bytes(content)
            gh = Path(tmp) / 'gh'
            gh.write_text('#!/bin/sh\necho "$*" >> "$CALLS"\ncase "$1 $2" in\n"release download") cp "$DRAFT"/* "$5";;\nesac\n')
            gh.chmod(0o755)
            calls = Path(tmp) / 'calls'
            result = run_script('publication_finalize.py', flags, dict(
                PATH=tmp + ':' + os.environ['PATH'], RELEASE_TAG='v1.0.0-rc.7',
                DRAFT=str(draft), CALLS=str(calls)), cwd=workspace)
            return result, calls.read_text().splitlines()

    @staticmethod
    def release_assets(content):
        """Four archives and the checksum file that matches them."""
        assets = {f'sandman_1.0.0-rc.7_{platform}.tar.gz': content for platform in
                  ('linux_amd64', 'linux_arm64', 'darwin_amd64', 'darwin_arm64')}
        digest = hashlib.sha256(content).hexdigest()
        return dict(assets, **{'checksums.txt': ''.join(f'{digest}  {name}\n' for name in assets).encode()})

    def test_finalization_publishes_a_signed_draft(self):
        built = self.release_assets(b'built')
        for flags in INTERPRETER_FLAGS:
            with self.subTest(flags=flags):
                result, calls = self.finalize(flags, built['checksums.txt'], built)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(calls[-1], 'release edit v1.0.0-rc.7 --draft=false --prerelease=true')

    def test_finalization_refuses_each_condition_on_its_own(self):
        built = self.release_assets(b'built')
        signed = built['checksums.txt']
        first = signed.splitlines(keepends=True)[0]
        repeated, shortened = signed + first, signed.replace(first, b'')
        for error, signed_file, changes in (
            ('ValueError: duplicate checksum', repeated, {'checksums.txt': repeated}),
            ('ValueError: incomplete artifacts', shortened, {'checksums.txt': shortened}),
            ('ValueError: unexpected assets', signed, {'notes.txt': b'unlisted'}),
            ('ValueError: invalid checksum', signed, {'sandman_1.0.0-rc.7_linux_amd64.tar.gz': b'corrupt'}),
            # Replaced assets that still match each other were never signed.
            ('ValueError: unsigned checksums', signed, self.release_assets(b'replaced')),
            ("FileNotFoundError: [Errno 2] No such file or directory: 'dist/checksums.txt'", None, {}),
        ):
            for flags in INTERPRETER_FLAGS:
                with self.subTest(error=error, flags=flags):
                    result, calls = self.finalize(flags, signed_file, dict(built, **changes))
                    self.assert_refused(result, error)
                    self.assertEqual([call.split()[1] for call in calls], ['download'])


if __name__ == '__main__':
    unittest.main()
