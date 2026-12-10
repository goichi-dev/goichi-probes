#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

ref="${GOICHI_REF:-}"
local_dir="${GOICHI_DIR:-}"
work=$(mktemp -d)
mkdir -p "$work/backup"
cp go.mod go.sum "$work/backup/"
cleanup() {
  cp "$work/backup/go.mod" "$work/backup/go.sum" .
  rm -rf "$work"
}
trap cleanup EXIT

if [ -n "$ref" ]; then
  case "$ref" in
    *[!A-Za-z0-9._/-]*) echo "invalid GOICHI_REF: $ref"; exit 2 ;;
  esac
  go get "github.com/goichi-dev/goichi@$ref"
  go mod tidy
fi
if [ -n "$local_dir" ]; then
  go mod edit -replace "github.com/goichi-dev/goichi=$local_dir"
  go mod tidy
fi
echo "goichi $(go list -m -f '{{.Version}}{{with .Replace}} => {{.Path}}{{end}}' github.com/goichi-dev/goichi)"

exe=$(go env GOEXE)
mkdir -p "$work/bin"
for c in release quick ipv6 mcpserver mcpclient; do
  go build -o "$work/bin/$c$exe" "./cmd/$c"
done

dir="$work"
if command -v cygpath >/dev/null; then
  dir=$(cygpath -m "$work")
fi
export PROBE_BIN="$dir/bin" PROBE_WORK="$dir" PROBE_EXE="$exe"
python="${PYTHON:-python3}"

status=0
for p in ${PROBES:-release ipv6 mcphttp}; do
  echo "== $p"
  "$python" -I -X utf8 "probes/$p.py" || status=1
done
exit $status
