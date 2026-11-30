#!/usr/bin/env bash
# Build an isolated Go toolchain for the Intel Mac CPA plugin. Do not change
# the Go installation used to build the host or other targets.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ $(go env GOHOSTOS)/$(go env GOHOSTARCH) != darwin/amd64 ]]; then
  echo 'Run this script on an Intel Mac.' >&2
  exit 1
fi

stock=$(go env GOROOT)
target="${1:?Pass a new directory for the plugin-only Go toolchain.}"
mkdir "$target"
cp -R "$stock/." "$target/"
chmod -R u+w "$target"

# Stock host and plugin runtimes both use GS:0x30. As in the workaround
# documented by cpa-codex-weight-balancer, put the plugin's g at GS:0x58.
# Fail if an updated Go release changes either patch anchor.
python3 - "$target" <<'PY'
from pathlib import Path
import sys

root = Path(sys.argv[1])
for rel, before, after in (
    ('src/cmd/link/internal/ld/sym.go', 'ctxt.Tlsoffset = 0x30', 'ctxt.Tlsoffset = 0x58'),
    ('src/runtime/sys_darwin_amd64.s', 'MOVQ\tDX, 0x30(GS)', 'MOVQ\tDX, 0x58(GS)'),
):
    path = root / rel
    source = path.read_text()
    if source.count(before) != 1:
        raise RuntimeError(f'Expected one Intel Mac TLS slot in {rel}')
    path.write_text(source.replace(before, after))
PY
(cd "$target/src" && env -u GOROOT GOROOT_BOOTSTRAP="$stock" GOTOOLCHAIN=local ./make.bash)
if [[ -n ${GITHUB_PATH:-} ]]; then printf '%s\n' "$target/bin" >> "$GITHUB_PATH"; fi
