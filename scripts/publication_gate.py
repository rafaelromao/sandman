"""Consume only same-invocation reusable workflow results, never named statuses."""
import json
import os
import re


def validate(needs, context):
    sha = context['GITHUB_SHA']
    if not re.fullmatch('[0-9a-f]{40}', sha):
        raise ValueError('invalid SHA')
    if context['GITHUB_REPOSITORY'] != 'rafaelromao/sandman':
        raise ValueError('invalid repository')
    if context['GITHUB_REF'] != 'refs/heads/main':
        raise ValueError('invalid ref')
    if context['GITHUB_EVENT_NAME'] not in ('push', 'workflow_dispatch'):
        raise ValueError('invalid event')
    if context['GITHUB_WORKFLOW_REF'] != 'rafaelromao/sandman/.github/workflows/release.yml@refs/heads/main':
        raise ValueError('invalid provenance')
    if context['GITHUB_WORKFLOW_SHA'] != sha:
        raise ValueError('stale workflow source')
    if set(needs) != {'candidate', 'quality', 'regression', 'native'}:
        raise ValueError('missing validation')
    if not all(job['result'] == 'success' for job in needs.values()):
        raise ValueError('incomplete validation')
    if needs['candidate']['outputs']['sha'] != sha:
        raise ValueError('source mismatch')
    if not re.fullmatch(r'v\d+\.\d+\.\d+(?:-rc\.\d+)?', needs['candidate']['outputs']['tag']):
        raise ValueError('invalid tag')


if __name__ == '__main__':
    validate(json.loads(os.environ['NEEDS_JSON']), os.environ)
