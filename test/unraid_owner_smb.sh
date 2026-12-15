#!/usr/bin/env bash
# Keeps Unraid's file ownership through a real Samba in a throwaway Debian
# container (internal/driver/unraid_owner_smb_test.go), then checks that a
# container running as 99:100 can read, change and add to what SMB clients
# wrote. Nothing runs on the workstation itself.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/.dev/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp \
  -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 \
  -v "$ROOT":/src -w /src golang:1.27-bookworm go test -c -tags smbcontainer -o .dev/bin/driver-smb.test ./internal/driver
VOL="diskyard-unraid-owner-$$"
docker volume create "$VOL" >/dev/null
trap 'docker volume rm -f "$VOL" >/dev/null' EXIT
for image in debian:bookworm debian:trixie; do
  docker run --rm -v "$ROOT/.dev/bin/driver-smb.test:/driver.test:ro" -v "$ROOT/internal/unraid/testdata:/src/internal/unraid/testdata:ro" \
    -v "$VOL:/srv/unraid" -w /src/internal/driver "$image" bash -euo pipefail -c '
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq && apt-get install -y -qq --no-install-recommends samba smbclient passwd >/dev/null
    rm -rf /srv/unraid/*
    /driver.test -test.run TestContainerUnraidOwnershipOverSMB -test.v
  '
  # A container as Unraid containers run: user 99, group 100.
  docker run --rm --user 99:100 -v "$VOL:/srv/unraid" "$image" sh -euc '
    cat /srv/unraid/films/guest /srv/unraid/papers/ann >/dev/null
    echo more >> /srv/unraid/films/ann
    echo new > /srv/unraid/films/guest.d/from-container
    echo new > /srv/unraid/papers/from-container
    rm /srv/unraid/films/guest
    if cat /srv/unraid/films/old.txt 2>/dev/null; then echo "read a file it should not"; exit 1; fi
  '
  echo "✓ Unraid ownership kept over SMB and usable by a 99:100 container on $image"
done
