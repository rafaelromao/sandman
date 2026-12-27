"""Require a successful native matrix and a passing report from every platform.

After a partial rerun GitHub may compute the matrix result from the rerun
platforms alone, so a platform that is still failed shows only in its report.
"""
import json
import os
import sys
from pathlib import Path

PLATFORMS = ('darwin/amd64', 'darwin/arm64', 'linux/amd64', 'linux/arm64')


def problems(matrix_result, evidence, sha):
    if matrix_result != 'success':
        yield f'native matrix: {matrix_result or "no result"}'
    for platform in PLATFORMS:
        path = evidence / f'native-{platform.replace("/", "-")}-{sha}' / 'report.json'
        try:
            report = json.loads(path.read_text())
        except (OSError, ValueError):
            yield f'{platform}: no readable report'
            continue
        if report.get('platform') != platform or report.get('sha') != sha:
            yield f'{platform}: report is for {report.get("platform")} at {report.get("sha")}'
        elif report.get('success') is not True:
            yield f'{platform}: report does not say that the platform passed'


if __name__ == '__main__':
    found = list(problems(sys.argv[1], Path(sys.argv[2]), os.environ['GITHUB_SHA']))
    for problem in found:
        print('::error::' + problem)
    sys.exit(1 if found else 0)
