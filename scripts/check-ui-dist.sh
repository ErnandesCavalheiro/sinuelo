#!/usr/bin/env bash
# Fails when the committed internal/ui/dist is not what the last UI build wrote.
# Run it after `npm run build` in ui/ (CI does).
set -euo pipefail

cd "$(dirname "$0")/.."
status=$(git status --porcelain --untracked-files=all -- internal/ui/dist)
if [ -n "$status" ]; then
  echo "$status"
  echo "::error::internal/ui/dist does not match ui/. Run \`make ui\` and commit internal/ui/dist."
  exit 1
fi
echo "internal/ui/dist matches ui/."
