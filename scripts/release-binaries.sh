#!/usr/bin/env bash
# Cross-compiles the runtime for every released platform and writes the
# archives and their checksums to dist/. Used by the release workflow; run it
# locally to check a release build.
#
#   scripts/release-binaries.sh 1.2.3
set -euo pipefail

version=${1:?usage: $0 <version without the v>}
cd "$(dirname "$0")/.."
out=$PWD/dist
rm -rf "$out"
mkdir -p "$out"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for os in linux darwin windows; do
  for arch in amd64 arm64; do
    name=sinuelo_${version}_${os}_${arch}
    exe=sinuelo
    [ "$os" = windows ] && exe=sinuelo.exe
    mkdir -p "$work/$name"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
      -ldflags "-s -w -X main.version=$version" -o "$work/$name/$exe" ./cmd/sinuelo
    cp LICENSE README.md "$work/$name/"
    if [ "$os" = windows ]; then
      (cd "$work/$name" && zip -q "$out/$name.zip" "$exe" LICENSE README.md)
    else
      tar -C "$work/$name" -czf "$out/$name.tar.gz" "$exe" LICENSE README.md
    fi
  done
done

(cd "$out" && sha256sum sinuelo_* >checksums.txt)
