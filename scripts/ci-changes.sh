#!/usr/bin/env bash
# Decides which CI jobs a change needs and prints one `job=true|false` line per
# filter, for $GITHUB_OUTPUT.
#
#   scripts/ci-changes.sh <event-name>
#
# Only pull requests are filtered; every other event runs everything. On a pull
# request, HEAD must be GitHub's merge commit (checkout with fetch-depth: 2), so
# that HEAD^1..HEAD is exactly what the PR changes. When in doubt (no merge
# commit, empty diff, a path no rule knows), everything runs.
set -euo pipefail

go=false python=false typescript=false ui=false e2e=false chaos=false site=false

all() { go=true python=true typescript=true ui=true e2e=true chaos=true site=true; }
# Whatever is built from the Go runtime.
runtime() { go=true e2e=true chaos=true; }

classify() {
  # In a `case` pattern, * also matches "/". The first match wins.
  case $1 in
    # These decide what runs, so a change to them runs everything.
    .github/workflows/* | scripts/ci-*.sh | scripts/test-ci-changes.sh) all ;;
    # Other repository settings no job reads.
    .github/*) ;;
    # The built UI is embedded in the binary: the Go tests read it.
    internal/ui/dist/*) go=true ui=true ;;
    *.go | go.mod | go.sum | .golangci.yml | migrations/*) runtime ;;
    ui/* | scripts/check-ui-dist.sh) ui=true ;;
    sdk/python/* | scripts/check-python-package.sh) python=true e2e=true ;;
    sdk/typescript/*) typescript=true e2e=true ;;
    # The site is built from these files too, and fails if it cannot read them.
    site/* | docs/* | examples/README.md | CHANGELOG.md | CONTRIBUTING.md) site=true ;;
    LICENSE) ;;
    # Markdown at the root only: elsewhere it may be packaged or tested.
    */*) all ;;
    *.md) ;;
    *) all ;;
  esac
}

if [ "${1:?usage: $0 <event-name>}" != pull_request ] || ! git rev-parse -q --verify 'HEAD^2' >/dev/null; then
  all
else
  list=$(mktemp)
  trap 'rm -f "$list"' EXIT
  # --no-renames lists both ends of a rename, so moving a file out of a
  # directory counts as a change to it. A file, not a pipe: a failing git diff
  # must fail this script.
  git diff --no-renames --name-only -z 'HEAD^1' HEAD >"$list"
  [ -s "$list" ] || all
  while IFS= read -r -d '' path; do
    echo "changed: $path" >&2
    classify "$path"
  done <"$list"
fi

printf '%s=%s\n' site "$site" go "$go" python "$python" typescript "$typescript" ui "$ui" e2e "$e2e" chaos "$chaos"
