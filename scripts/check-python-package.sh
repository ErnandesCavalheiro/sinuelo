#!/usr/bin/env bash
# Builds the Python SDK's wheel and sdist into sdk/python/dist, checks their
# metadata, and imports the SDK from each in a clean environment. Needs the
# `build` and `twine` packages in the current Python.
set -euo pipefail

cd "$(dirname "$0")/../sdk/python"
rm -rf dist
python -m build
python -m twine check --strict dist/*

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
for artifact in dist/*.whl dist/*.tar.gz; do
  rm -rf "$work/venv"
  python -m venv "$work/venv"
  bin=$work/venv/bin
  "$bin/pip" install --quiet "$artifact"
  # -I: import the installed package, never the checkout's sources.
  (cd "$work" && "$bin/python" -I -c '
import importlib.resources
from sinuelo import Agent, Sinuelo, tool
assert importlib.resources.files("sinuelo").joinpath("py.typed").is_file()
print("installed SDK import OK")')
done
