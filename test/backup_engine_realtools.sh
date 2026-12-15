#!/usr/bin/env bash
# Runs Diskyard's backup engine against a real restic repository, through a
# real agent on a socket, in a throwaway unprivileged Debian container: once
# with the restic Debian stable ships, once with the latest upstream
# release. Backup with excludes, a second backup, snapshot and file
# listings, restores of a file, a folder and over the original, verify,
# retention with prune, a wrong password, and a backup stopped and one
# killed midway, each followed by a good one. See
# internal/agent/backup_engine_realtools_test.go.
#
# Last passed with: restic 0.18.0 (Debian) and 0.20.0. Each run prints the
# version it used.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/backup-engine-realtools.test ./internal/agent

docker run --rm -i --name "diskyard-engine-$$" \
  -v "$ROOT/bin/backup-engine-realtools.test:/opt/engine.test:ro" debian:trixie bash -euo pipefail <<'IN'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq restic curl ca-certificates bzip2 >/dev/null 2>&1

mkdir -p /opt/dl /opt/debian /opt/upstream
curl -fsSL -o /opt/dl/restic.bz2 https://github.com/restic/restic/releases/download/v0.20.0/restic_0.20.0_linux_amd64.bz2
echo "0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7  /opt/dl/restic.bz2" | sha256sum -c --quiet
cp /usr/bin/restic /opt/debian/
bzip2 -dc /opt/dl/restic.bz2 >/opt/upstream/restic
chmod 755 /opt/debian/restic /opt/upstream/restic

export DISKYARD_ENGINE_REALTOOLS=1
status=0
for round in debian upstream; do
  install -m 755 "/opt/$round/restic" /usr/bin/restic
  echo "=== $round restic"
  (cd /tmp && /opt/engine.test -test.v -test.count=1 -test.run TestRealBackupEngine) || status=1
done
exit $status
IN
