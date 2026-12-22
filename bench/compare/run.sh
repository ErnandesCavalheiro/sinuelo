#!/bin/sh
# Build the runtime, install the pinned requirements and run the comparison.
# The Python SDK is read from sdk/python/src of this checkout.
#   ./bench/compare/run.sh --quick     about a minute
#   ./bench/compare/run.sh             the full matrix (see README.md)
#   ./bench/compare/run.sh crash       the crash-guarantee checks
set -eu
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
venv=${BENCH_VENV:-$here/.venv}
[ -x "$venv/bin/python" ] || python3 -m venv "$venv"
"$venv/bin/pip" install -q --disable-pip-version-check -r "$here/requirements.txt"
(cd "$root" && go build -o bin/sinuelo ./cmd/sinuelo)
[ -d "$root/sdk/typescript/node_modules" ] || (cd "$root/sdk/typescript" && npm ci --silent --ignore-scripts)
(cd "$root/sdk/typescript" && npm run --silent build)
cd "$here"
if [ "${1:-}" = crash ]; then
  shift
  exec "$venv/bin/python" crash.py "$@"
fi
exec "$venv/bin/python" compare.py "$@"
