#!/usr/bin/env bash
# The verdict of the CI workflow: each job must have succeeded, or have been
# skipped because the `changes` job said it was not needed. Reads the workflow's
# `toJSON(needs)` from $NEEDS.
set -euo pipefail

failed=$(jq -r '
  # job id -> the output of `changes` that switches it on
  {go: "go", lint: "go", "python-sdk": "python", "typescript-sdk": "typescript",
   "sdk-e2e": "e2e", ui: "ui", chaos: "chaos", site: "site"} as $filter
  | .changes as $changes
  | if $changes.result != "success" then "changes: \($changes.result)"
    else
      (($filter | keys) - keys | map("\(.): missing from needs")[]),
      (to_entries[] | select(.key != "changes")
       | .key as $job | .value.result as $result
       | ($filter[$job] // "") as $name
       | select(($result == "success"
                 or ($result == "skipped" and $changes.outputs[$name] == "false")) | not)
       | "\($job): \($result)")
    end
' <<<"${NEEDS:?}")

if [ -n "$failed" ]; then
  echo "$failed"
  echo "::error::CI failed"
  exit 1
fi
echo "All needed jobs succeeded."
