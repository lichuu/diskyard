#!/usr/bin/env bash
# Reads one restic repository with both of Diskyard's engines, restic and
# Rustic, and compares snapshots, listings, restored files and checks, also
# of damaged copies, in a throwaway Debian container as root. The
# repository is read from a local folder, through an rclone remote and
# through S3 (rclone serve s3). A rustic.toml with hooks is planted where
# Rustic looks for its profile; none may run. See
# internal/driver/rustic_compare_realtools_test.go.
#
# Then both engines write to one repository in turn, in the same three
# places: backups, exclude patterns, git ignore files (Rustic must store
# what they name, as restic does), retention, pruning, stopped runs and
# restic's locks, with restic checking and restoring after each. See
# internal/driver/rustic_write_realtools_test.go. DISKYARD_TEST=<name> runs
# one test, such as TestRealRepositorySize, which compares what a repository
# is measured at with the files on the disk.
#
# Rustic and rclone are downloaded inside the container only, and checked
# against the SHA-256 sums pinned here (Rustic's is the one its GitHub
# release lists; rclone's is from its signed SHA256SUMS).
#
# Last passed with: restic 0.18.0 (Debian), Rustic 0.12.0, rclone 1.76.1.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/rustic-compare-realtools.test ./internal/driver

docker run --rm -i -e DISKYARD_TEST="${DISKYARD_TEST:-}" --name "diskyard-rustic-$$" \
  -v "$ROOT/bin/rustic-compare-realtools.test:/opt/rustic.test:ro" debian:trixie bash -euo pipefail <<'IN'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq restic curl ca-certificates unzip >/dev/null 2>&1

RUSTIC=0.12.0
RUSTIC_SHA=c7dc0772bb6e81f9acdcd7c2642c076c99455b20e3a57b2dfc1b7caee0035184
RCLONE=1.76.1
RCLONE_SHA=76e009a1d5d9325eeec3f9e0f6140c48f7b06a8cc66cec4d8ce8f1024ffa6c31
mkdir -p /opt/dl/rustic /opt/dl/rclone
curl -fsSL -o /opt/dl/rustic.tar.gz \
  "https://github.com/rustic-rs/rustic/releases/download/v$RUSTIC/rustic-v$RUSTIC-x86_64-unknown-linux-musl.tar.gz"
echo "$RUSTIC_SHA  /opt/dl/rustic.tar.gz" | sha256sum -c --quiet
tar -xzf /opt/dl/rustic.tar.gz -C /opt/dl/rustic rustic
install -m 755 /opt/dl/rustic/rustic /usr/bin/rustic
curl -fsSL -o /opt/dl/rclone.zip "https://downloads.rclone.org/v$RCLONE/rclone-v$RCLONE-linux-amd64.zip"
echo "$RCLONE_SHA  /opt/dl/rclone.zip" | sha256sum -c --quiet
unzip -q -j /opt/dl/rclone.zip "rclone-v$RCLONE-linux-amd64/rclone" -d /opt/dl/rclone
install -m 755 /opt/dl/rclone/rclone /usr/bin/rclone

export DISKYARD_RUSTIC_REALTOOLS=1
mkdir -p /work && cd /work
/opt/rustic.test -test.v -test.count=1 -test.timeout=30m -test.run "${DISKYARD_TEST:-TestRealRustic}"
IN
