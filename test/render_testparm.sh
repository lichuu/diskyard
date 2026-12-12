#!/usr/bin/env bash
# Runs the render package's testparm test against real Samba in Debian 12 and
# 13 containers: every generated share section must load without an unknown
# parameter, and every vfs module a share loads must come with the plain
# samba package.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/.dev/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp \
  -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 \
  -v "$ROOT":/src -w /src golang:1.27-bookworm go test -c -o .dev/bin/render.test ./internal/render
for image in debian:bookworm debian:trixie; do
  docker run --rm -v "$ROOT/.dev/bin/render.test:/render.test:ro" "$image" bash -euo pipefail -c '
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq && apt-get install -y -qq --no-install-recommends samba >/dev/null
    /render.test -test.run TestRenderedSambaPassesTestparm -test.v
  '
  echo "✓ generated Samba config passes testparm on $image"
done
