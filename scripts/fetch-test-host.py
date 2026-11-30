#!/usr/bin/env python3
"""Download and verify the pinned CLIProxyAPI host, extracting only its executable."""
import hashlib
import io
import os
import pathlib
import sys
import tarfile
import urllib.request
import zipfile

version = '8.1.8'
digests = {
    'darwin_amd64.tar.gz': 'e03306c2017953cb7b02324aa458af180da1c8c8615f6c2c762d6dcf81be2137',
    'darwin_aarch64.tar.gz': 'ce345e8aca90dc76620fedeffd4eb1b6114d6d407474c52df4eff038ab9c34a6',
    'linux_amd64.tar.gz': '3043da238fe86cd336dc8d30eed727a0ce3e0d30c7f9ee014a50576b2f11c6c8',
    'linux_aarch64.tar.gz': 'e0e3da2c044b26639165970d4486650477fd39ec492351542c3dc354944f8b41',
    'windows_amd64.zip': '78fefd68b21400da168c1f647a4679b3e4896a0165addca92e1d589e926e568b',
    'windows_aarch64.zip': '8fdbe4c961292304cd30bfa9fc0edf097ac69dc03d80b07cd7da13a71de4bf5e',
}


def main():
    os_name, arch, output = sys.argv[1:]
    windows = os_name == 'windows'
    suffix = 'zip' if windows else 'tar.gz'
    label = f"{os_name}_{'aarch64' if arch == 'arm64' else arch}.{suffix}"
    executable = 'cli-proxy-api.exe' if windows else 'cli-proxy-api'
    url = f'https://github.com/router-for-me/CLIProxyAPI/releases/download/v{version}/CLIProxyAPI_{version}_{label}'
    with urllib.request.urlopen(url, timeout=90) as response:
        archive = response.read()
    if hashlib.sha256(archive).hexdigest() != digests[label]:
        raise ValueError(f'Incorrect checksum for {label}')
    if windows:
        with zipfile.ZipFile(io.BytesIO(archive)) as package:
            binary = package.read(executable)
    else:
        with tarfile.open(fileobj=io.BytesIO(archive), mode='r:gz') as package:
            with package.extractfile(executable) as member:
                binary = member.read()
    target = pathlib.Path(output) / executable
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(binary)
    target.chmod(0o755)
    if os.environ.get('GITHUB_ENV'):
        with open(os.environ['GITHUB_ENV'], 'a', encoding='utf-8') as env:
            env.write(f'CPA_TEST_HOST={target.resolve().as_posix()}\n')
    print(target)


if __name__ == '__main__':
    main()
