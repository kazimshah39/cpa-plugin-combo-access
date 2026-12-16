#!/usr/bin/env python3
"""Check six store archives, their library formats and their sha256sum manifest."""
import argparse
import hashlib
import pathlib
import re
import struct
import zipfile


def verify_library(file, os_name, arch):
    header = file.read(64)
    if os_name == 'linux':
        assert header.startswith(b'\x7fELF\x02\x01'), 'expected little-endian ELF64'
        library, machine = struct.unpack_from('<HH', header, 16)
        assert library == 3 and machine == {'amd64': 62, 'arm64': 183}[arch], 'wrong ELF library or CPU'
    elif os_name == 'darwin':
        assert header.startswith(b'\xcf\xfa\xed\xfe'), 'expected little-endian Mach-O 64'
        machine, _, library = struct.unpack_from('<III', header, 4)
        assert library == 6 and machine == {'amd64': 0x01000007, 'arm64': 0x0100000C}[arch], 'wrong Mach-O library or CPU'
    else:
        assert header.startswith(b'MZ'), 'expected PE library'
        file.seek(struct.unpack_from('<I', header, 60)[0])
        pe = file.read(24)
        assert pe.startswith(b'PE\x00\x00'), 'expected PE signature'
        machine, flags = struct.unpack_from('<H16xH', pe, 4)
        assert flags & 0x2000 and machine == {'amd64': 0x8664, 'arm64': 0xAA64}[arch], 'wrong PE library or CPU'


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('directory', type=pathlib.Path)
    parser.add_argument('--write-checksums', action='store_true')
    args = parser.parse_args()
    source = (pathlib.Path(__file__).resolve().parents[1] / 'plugin.go').read_text()
    version = re.search(r'^const version = "(\d+\.\d+\.\d+)"$', source, re.M).group(1)
    expected = {f'cpa-combo-access_{version}_{os_name}_{arch}.zip': (os_name, arch, ext)
                for os_name, ext in [('darwin', 'dylib'), ('linux', 'so'), ('windows', 'dll')]
                for arch in ('amd64', 'arm64')}
    paths = {path.name: path for path in args.directory.glob('*.zip')}
    assert paths.keys() == expected.keys(), f'Wrong archive set: {sorted(paths)}'
    lines = []
    for name, path in sorted(paths.items()):
        os_name, arch, ext = expected[name]
        library = f'cpa-combo-access.{ext}'
        with zipfile.ZipFile(path) as package:
            names = package.namelist()
            assert len(names) == len(set(names)) and all(
                n and not n.startswith('/') and not {'', '.', '..'}.intersection(n.split('/')) and '\\' not in n and ':' not in n for n in names
            ), f'Unsafe ZIP paths in {name}'
            assert [n for n in names if pathlib.PurePosixPath(n).suffix in ('.so', '.dll', '.dylib')] == [library], name
            assert {'LICENSE', 'THIRD_PARTY_NOTICES.md', 'licenses/CLIProxyAPI-LICENSE', 'licenses/go-sqlite3-LICENSE', 'licenses/yaml.v3-NOTICE'} <= set(names), name
            assert package.testzip() is None, name
            with package.open(library) as file:
                verify_library(file, os_name, arch)
        with path.open('rb') as stream:
            lines.append(f'{hashlib.file_digest(stream, "sha256").hexdigest()}  {name}\n')
    manifest = args.directory / 'checksums.txt'
    if args.write_checksums:
        manifest.write_text(''.join(lines), encoding='ascii')
    assert manifest.read_text(encoding='ascii') == ''.join(lines), 'Checksum manifest does not match'
    print(f'Verified {len(paths)} archives (ZIP contents, target CPU/library format, and SHA-256).')


if __name__ == '__main__':
    main()
