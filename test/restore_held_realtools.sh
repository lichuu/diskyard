#!/usr/bin/env bash
# Restores with the real programs into folders that Diskyard holds open, in a
# throwaway Debian container as root: over the original, beside it and a whole
# snapshot, with owner, mode and times compared, each also with the folder or
# the one above it swapped for a link while the program starts. Runs with the
# restic Debian ships, the latest upstream one, and Rustic. See
# internal/driver/restore_held_realtools_test.go.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --memory 3g --memory-swap 3g --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/restore-held-realtools.test ./internal/driver

docker run --rm -i --memory 2g --memory-swap 2g --name "diskyard-restore-held-$$" \
  -v "$ROOT/bin/restore-held-realtools.test:/opt/restore.test:ro" debian:trixie bash -euo pipefail <<'IN'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq restic curl ca-certificates bzip2 >/dev/null 2>&1
mkdir -p /opt/dl /opt/debian /opt/upstream
cp /usr/bin/restic /opt/debian/
curl -fsSL -o /opt/dl/restic.bz2 https://github.com/restic/restic/releases/download/v0.20.0/restic_0.20.0_linux_amd64.bz2
echo "0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7  /opt/dl/restic.bz2" | sha256sum -c --quiet
bzip2 -dc /opt/dl/restic.bz2 >/opt/upstream/restic
curl -fsSL -o /opt/dl/rustic.tar.gz \
  https://github.com/rustic-rs/rustic/releases/download/v0.12.0/rustic-v0.12.0-x86_64-unknown-linux-musl.tar.gz
echo "c7dc0772bb6e81f9acdcd7c2642c076c99455b20e3a57b2dfc1b7caee0035184  /opt/dl/rustic.tar.gz" | sha256sum -c --quiet
tar -xzf /opt/dl/rustic.tar.gz -C /opt/dl rustic
install -m 755 /opt/dl/rustic /usr/bin/rustic

status=0
run() { DISKYARD_RESTORE_ENGINES="$1" /opt/restore.test -test.v -test.count=1 -test.timeout 10m -test.run '^TestRealRestoreIntoHeldFolders$' || status=1; }
for round in debian upstream; do
  install -m 755 "/opt/$round/restic" /usr/bin/restic
  echo "=== $round restic"
  run restic
done
echo "=== Rustic"
run rustic
# What needs root and no program.
/opt/restore.test -test.v -test.run '^TestRestoreRefusesAFolderPutInPlaceOfItsOwn$' || status=1
exit $status
IN
