"""Verify all four archives and their signed checksums before exposing the draft."""
import hashlib
import os
import subprocess
import tempfile
from pathlib import Path


def verify(directory, version):
    expected = {f'sandman_{version}_{platform}.tar.gz' for platform in
                ('linux_amd64', 'linux_arm64', 'darwin_amd64', 'darwin_arm64')}
    entries = {}
    for line in (directory / 'checksums.txt').read_text().splitlines():
        digest, filename = line.split()
        if filename in entries:
            raise ValueError('duplicate checksum')
        entries[filename] = digest
    if set(entries) != expected:
        raise ValueError('incomplete artifacts')
    if {p.name for p in directory.iterdir()} != expected | {'checksums.txt'}:
        raise ValueError('unexpected assets')
    for name, digest in entries.items():
        if hashlib.sha256((directory / name).read_bytes()).hexdigest() != digest:
            raise ValueError('invalid checksum')


if __name__ == '__main__':
    tag = os.environ['RELEASE_TAG']
    with tempfile.TemporaryDirectory() as temporary:
        subprocess.run(['gh', 'release', 'download', tag, '--dir', temporary], check=True)
        verify(Path(temporary), tag.removeprefix('v'))
        # The publish job signed dist/. An identical checksum file, which pins every
        # archive, means that each published asset has provenance.
        if (Path(temporary) / 'checksums.txt').read_bytes() != Path('dist/checksums.txt').read_bytes():
            raise ValueError('unsigned checksums')
    subprocess.run(['gh', 'release', 'edit', tag, '--draft=false', '--prerelease=' + str('-rc.' in tag).lower()], check=True)
