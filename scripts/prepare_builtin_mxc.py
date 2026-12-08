#!/usr/bin/env python3
"""Stage the pinned Microsoft MXC native library or verify final Windows releases."""

import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import tarfile
import urllib.request
import zipfile


ROOT = Path(__file__).resolve().parent.parent
OWNER = ROOT / 'agent-sdk/sandbox/mxc'
CACHE = ROOT / '.tmp/cache/builtin-mxc'
MANIFEST = json.loads((OWNER / 'package.json').read_text(encoding='utf-8'))


def checked(data, digest, label):
    if hashlib.sha256(data).hexdigest() != digest:
        raise ValueError(f'MXC checksum mismatch for {label}')
    return data


def write(path, data):
    if path.exists() and path.read_bytes() == data:
        return
    temporary = path.with_suffix(path.suffix + '.tmp')
    temporary.write_bytes(data)
    temporary.replace(path)


def prepare(arches, release_dir):
    version = MANIFEST['version']
    name = f'microsoft.mxc.sdk.{version}.nupkg'
    package = CACHE / name
    CACHE.mkdir(parents=True, exist_ok=True)
    if not package.exists():
        url = f'https://api.nuget.org/v3-flatcontainer/microsoft.mxc.sdk/{version}/{name}'
        with urllib.request.urlopen(url, timeout=60) as response:
            data = response.read(32 << 20)
        write(package, checked(data, MANIFEST['sha256'], name))
    checked(package.read_bytes(), MANIFEST['sha256'], name)
    generated = OWNER / 'generated'
    if release_dir is None:
        generated.mkdir(exist_ok=True)
    with zipfile.ZipFile(package) as archive:
        license_bytes = archive.read('LICENSE.md')
        if release_dir is None:
            write(generated / 'LICENSE.md', license_bytes)
        for arch in arches:
            entry = MANIFEST['libraries'][arch]
            library = checked(archive.read(entry['member']), entry['sha256'], entry['member'])
            if release_dir is None:
                write(generated / f'mxc_{arch}.dll', library)
            else:
                verify_archive(release_dir, arch, library, license_bytes)
            print(f'MXC {version}: windows/{arch} {entry["sha256"]}')


def verify_archive(directory, arch, library, license_bytes):
    paths = list(directory.glob(f'caelis_*_windows_{arch}.tar.gz'))
    if len(paths) != 1:
        raise ValueError(f'expected one Windows {arch} release archive')
    with tarfile.open(paths[0], 'r:gz') as archive:
        binaries = [item for item in archive if item.isfile() and Path(item.name).name == 'caelis.exe']
        if len(binaries) != 1:
            raise ValueError(f'expected one Windows {arch} release executable')
        with archive.extractfile(binaries[0]) as handle:
            executable = handle.read()
    if library not in executable or license_bytes not in executable:
        raise ValueError(f'Windows {arch} executable is missing the verified MXC library or license')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--all', action='store_true')
    parser.add_argument('--verify-archives', type=Path)
    args = parser.parse_args()
    if args.all or args.verify_archives:
        arches = MANIFEST['libraries']
    else:
        goos, goarch = subprocess.check_output(['go', 'env', 'GOOS', 'GOARCH'], text=True).split()
        arches = [goarch] if goos == 'windows' and goarch in MANIFEST['libraries'] else []
    if arches:
        prepare(arches, args.verify_archives)


if __name__ == '__main__':
    main()
