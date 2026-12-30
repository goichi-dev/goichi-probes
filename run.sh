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

retry() {
  local i
  for i in 1 2; do
    "$@" && return
    echo "failed, trying again in $((i * 10)) s: $*"
    sleep $((i * 10))
  done
  "$@"
}

if [ -n "$ref" ]; then
  case "$ref" in
    *[!A-Za-z0-9._/-]*) echo "invalid GOICHI_REF: $ref"; exit 2 ;;
  esac
  sha=$(git ls-remote https://github.com/goichi-dev/goichi "refs/heads/$ref" | cut -f1)
  if [ -n "$sha" ]; then
    echo "goichi $ref = $sha"
    ref=$sha
  fi
  retry go get "github.com/goichi-dev/goichi@$ref"
  for m in session/redisstore middleware/redislimit pubsub/redisbroker middleware/redisidempotency middleware/rediscache middleware/mongolog autotls; do
    go get "github.com/goichi-dev/goichi/$m@$ref" 2>/dev/null ||
      echo "$m has no $ref, keeping the pinned version"
  done
  retry go mod tidy
fi
if [ -n "$local_dir" ]; then
  go mod edit -replace "github.com/goichi-dev/goichi=$local_dir"
  for m in session/redisstore middleware/redislimit pubsub/redisbroker middleware/redisidempotency middleware/rediscache middleware/mongolog autotls; do
    go mod edit -replace "github.com/goichi-dev/goichi/$m=$local_dir/$m"
  done
  retry go mod tidy
fi
retry go mod download
echo "goichi $(go list -m -f '{{.Version}}{{with .Replace}} => {{.Path}}{{end}}' github.com/goichi-dev/goichi)"

probes="${PROBES:-release ipv6 mcphttp errors panics shutdown http websocket proxy crosstalk logs docs httpclient ratelimit cors session upload options nethttp pubsub sentinel idempotency webhook cachestore requestlog mongolog autotls typed workers fuzz}"
kept=""
for p in $probes; do
  [[ " ${SKIP:-} " == *" $p "* ]] || kept="$kept $p"
done
probes=${kept# }
if [ -z "$probes" ]; then
  echo "SKIP leaves no probe to run"
  exit 2
fi
exe=$(go env GOEXE)
mkdir -p "$work/bin"
if [[ " $probes " =~ \ (release|ipv6|mcphttp)\  ]]; then
  for c in release quick ipv6 mcpserver mcpclient; do
    go build -o "$work/bin/$c$exe" "./cmd/$c"
  done
fi

dir="$work"
if command -v cygpath >/dev/null; then
  dir=$(cygpath -m "$work")
fi
export PROBE_BIN="$dir/bin" PROBE_WORK="$dir" PROBE_EXE="$exe"
python="${PYTHON:-python3}"

run_fuzz() {
  if [ -z "${FUZZTIME:-}" ]; then
    go test -count=1 ./fuzz
    return
  fi
  local failed=0 ran=0 t targets
  targets=$(go test -list '^Fuzz' ./fuzz | grep '^Fuzz') || return 1
  for t in $targets; do
    case " ${FUZZ:-$t} " in
      *" $t "*) ;;
      *) continue ;;
    esac
    echo "-- $t"
    ran=$((ran + 1))
    go test -run '^$' -fuzz "^$t\$" -fuzztime "$FUZZTIME" ./fuzz || failed=1
  done
  if [ "$ran" -eq 0 ]; then
    echo "no fuzz target matches FUZZ=${FUZZ:-}"
    return 1
  fi
  return $failed
}

status=0
for p in $probes; do
  echo "== $p"
  if [ "$p" = fuzz ]; then
    run_fuzz || status=1
  elif [ "$p" = session ]; then
    REDIS_ADDR="" go test -count=1 ./session || status=1
    if [ -n "${REDIS_ADDR:-}" ]; then
      echo "-- with Redis"
      go test -count=1 ./session || status=1
    fi
  elif [ "$p" = panics ] || [ "$p" = shutdown ] || [ "$p" = crosstalk ] || [ "$p" = docs ] || [ "$p" = httpclient ] || [ "$p" = ratelimit ] || [ "$p" = logs ] || [ "$p" = cors ] || [ "$p" = upload ] || [ "$p" = options ] || [ "$p" = nethttp ] || [ "$p" = pubsub ] || [ "$p" = sentinel ] || [ "$p" = idempotency ] || [ "$p" = webhook ] || [ "$p" = cachestore ] || [ "$p" = requestlog ] || [ "$p" = mongolog ] || [ "$p" = autotls ] || [ "$p" = typed ]; then
    go test -count=1 "./$p" || status=1
  elif [ "$p" = workers ]; then
    [ -d workers/node_modules/wrangler ] || (cd workers && retry npm ci --ignore-scripts --no-audit --no-fund)
    go test -count=1 ./workers || status=1
  elif [ "$p" = http ]; then
    go test -count=1 ./httpbasics || status=1
  elif [ "$p" = websocket ]; then
    go test -count=1 ./wsroute ./wsserver || status=1
  elif [ "$p" = proxy ]; then
    go test -count=1 ./proxypath ./proxyselect ./proxystream ./wsproxy || status=1
  elif [ "$p" = errors ]; then
    go test -count=1 ./errorflow || status=1
  else
    "$python" -I -X utf8 "probes/$p.py" || status=1
  fi
done
exit $status
