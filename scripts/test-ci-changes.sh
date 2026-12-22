#!/usr/bin/env bash
# Tests ci-changes.sh against real merge commits in a throwaway repository, and
# ci-ok.sh against sample job results.
set -euo pipefail

scripts=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
failures=0

git init -q -b main .
git config user.name test
git config user.email test@example.com
git config commit.gpgsign false

mkdir -p internal/engine sdk/python docs ui/src
echo 'package engine' >internal/engine/engine.go
# Long enough for git to detect the rename below as one.
seq 1 50 >sdk/python/client.py
echo doc >docs/a.md
echo app >ui/src/App.tsx
git add -A
git commit -qm base

expect() { # name, wanted jobs that run (space separated), actual output
  local got
  got=$(sed -n 's/=true$//p' <<<"$3" | tr '\n' ' ')
  if [ "${got% }" = "$2" ]; then
    echo "ok   $1"
  else
    echo "FAIL $1: want [$2], got [${got% }]"
    failures=$((failures + 1))
  fi
}

# pr <name> <wanted jobs> <shell commands that change the tree>
pr() {
  git checkout -q -B pr main
  eval "$3"
  git add -A
  git commit -qm "$1" --allow-empty
  git checkout -q -B merge main
  git merge -q --no-ff pr -m merge
  expect "$1" "$2" "$("$scripts/ci-changes.sh" pull_request 2>/dev/null)"
}
add() { mkdir -p "$(dirname "$1")" && echo x >>"$1"; }

everything="site go python typescript ui e2e chaos"

pr "docs only" "site" "add docs/b.md; add README.md; add CONTRIBUTING.md"
pr "site only" "site" "add site/src/client.tsx"
pr "changelog" "site" "add CHANGELOG.md"
pr "readme only" "" "add README.md"
pr "issue templates only" "" "add .github/ISSUE_TEMPLATE/bug.yml"
pr "ui only" "go ui" "add ui/src/App.tsx; add internal/ui/dist/assets/index-1.js"
pr "ui source without dist" "ui" "add ui/src/App.tsx"
pr "ui handler is Go" "go e2e chaos" "add internal/ui/ui.go"
pr "Go code" "go e2e chaos" "add internal/engine/engine.go"
pr "migration" "go e2e chaos" "add migrations/9.up.sql"
pr "go.mod" "go e2e chaos" "add go.mod"
pr "Python SDK" "python e2e" "add sdk/python/README.md"
pr "TypeScript SDK" "typescript e2e" "add sdk/typescript/src/client.ts"
pr "two areas" "python typescript e2e" "add sdk/python/a.py; add sdk/typescript/a.ts"
pr "workflow" "$everything" "add .github/workflows/ci.yml"
pr "the classifier" "$everything" "add scripts/ci-changes.sh"
pr "unknown path" "$everything" "add bench/run.py"
pr "unknown root file" "$everything" "add .gitattributes"
pr "unknown among docs" "$everything" "add docs/b.md; add Dockerfile"
pr "nested markdown" "$everything" "add internal/x/testdata/a.md"
pr "path with a space and newline" "$everything" "add \$'odd dir\\nx/a b'"
pr "deleted Go file" "go e2e chaos" "git rm -q internal/engine/engine.go"
pr "deleted doc" "site" "git rm -q docs/a.md"
pr "rename from SDK to docs" "site python e2e" "git mv sdk/python/client.py docs/client.py"
pr "rename from docs to SDK" "site python e2e" "git mv docs/a.md sdk/python/a.md"
pr "empty diff" "$everything" ":"

expect "push runs everything" "$everything" "$("$scripts/ci-changes.sh" push)"
git checkout -q main
expect "no merge commit runs everything" "$everything" "$("$scripts/ci-changes.sh" pull_request)"
if (cd / && GIT_DIR=/nonexistent "$scripts/ci-changes.sh") >/dev/null 2>&1; then
  echo "FAIL missing event name must fail"
  failures=$((failures + 1))
fi

# ci-ok.sh
needs() { # changes result, go flag, go result, chaos flag, chaos result
  jq -n --arg c "$1" --arg gf "$2" --arg g "$3" --arg cf "$4" --arg ch "$5" '
    {changes: {result: $c, outputs: {go: $gf, chaos: $cf, python: "false", typescript: "false", ui: "false", e2e: "false", site: "false"}},
     go: {result: $g}, lint: {result: $g}, chaos: {result: $ch},
     "python-sdk": {result: "skipped"}, "typescript-sdk": {result: "skipped"},
     "sdk-e2e": {result: "skipped"}, ui: {result: "skipped"}, site: {result: "skipped"}}'
}
verdict() { # name, pass|fail, needs JSON
  local got=pass
  NEEDS=$3 "$scripts/ci-ok.sh" >/dev/null || got=fail
  if [ "$got" = "$2" ]; then
    echo "ok   ci-ok: $1"
  else
    echo "FAIL ci-ok: $1: want $2, got $got"
    failures=$((failures + 1))
  fi
}
verdict "needed jobs succeeded, others skipped" pass "$(needs success true success false skipped)"
verdict "nothing needed" pass "$(needs success false skipped false skipped)"
verdict "a job failed" fail "$(needs success true failure true success)"
verdict "a job was cancelled" fail "$(needs success true success true cancelled)"
verdict "a needed job was skipped" fail "$(needs success true success true skipped)"
verdict "changes failed, all skipped" fail "$(needs failure '' skipped '' skipped)"
verdict "changes cancelled" fail "$(needs cancelled '' skipped '' skipped)"
verdict "a job is missing from needs" fail "$(needs success true success true success | jq 'del(.ui)')"
verdict "a job with no filter is skipped" fail "$(needs success true success true success | jq '.extra = {result: "skipped"}')"

[ "$failures" = 0 ] || { echo "$failures failed"; exit 1; }
