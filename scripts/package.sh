#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

version=$(awk -F '"' '/^const version = / {print $2}' plugin.go)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
if [[ ${1:-$version} != "$version" ]]; then
  echo "Release version must match plugin.go ($version)." >&2
  exit 1
fi
export CGO_ENABLED=1
os=$(go env GOOS)
arch=$(go env GOARCH)
case "$os/$arch" in
  linux/amd64|linux/arm64) ext=so ;;
  darwin/amd64|darwin/arm64) ext=dylib ;;
  windows/amd64|windows/arm64) ext=dll ;;
  *) echo "Unsupported release target $os/$arch." >&2; exit 1 ;;
esac
lib="cpa-combo-access.$ext"
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir -p dist "$stage/licenses"
go mod download
go build -mod=readonly -trimpath -buildvcs=false -buildmode=c-shared -o "$stage/$lib" .
cp LICENSE THIRD_PARTY_NOTICES.md "$stage/"
cp "$(go env GOROOT)/LICENSE" "$stage/licenses/go-LICENSE"
cp "$(go env GOROOT)/PATENTS" "$stage/licenses/go-PATENTS"
deps=$(go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' . | awk 'NF' | sort -u)
while read -r path dir; do
  case "$path" in
    github.com/router-for-me/CLIProxyAPI/v8) name=CLIProxyAPI ;;
    github.com/MoeForge/moego) name=moego ;;
    github.com/mattn/go-sqlite3) name=go-sqlite3 ;;
    gopkg.in/yaml.v3) name=yaml.v3 ;;
    *) echo "Review license for dependency $path before packaging." >&2; exit 1 ;;
  esac
  cp "$dir/LICENSE" "$stage/licenses/$name-LICENSE"
  if [[ -f "$dir/NOTICE" ]]; then cp "$dir/NOTICE" "$stage/licenses/$name-NOTICE"; fi
done <<< "$deps"

archive="cpa-combo-access_${version}_${os}_${arch}.zip"
python3 - "$stage" "dist/$archive" <<'PY'
import hashlib
import pathlib
import sys
import zipfile

stage, archive = map(pathlib.Path, sys.argv[1:])
with zipfile.ZipFile(archive, 'w', zipfile.ZIP_DEFLATED) as package:
    for file in sorted(stage.rglob('*')):
        if file.is_file() and file.suffix != '.h':
            package.write(file, file.relative_to(stage))
with archive.open('rb') as stream:
    digest = hashlib.file_digest(stream, 'sha256').hexdigest()
archive.with_name('checksums.txt').write_bytes(f'{digest}  {archive.name}\n'.encode('ascii'))
PY
cp "$stage/$lib" "dist/cpa-combo-access-v${version}.$ext"
printf 'dist/%s\ndist/checksums.txt\n' "$archive"
