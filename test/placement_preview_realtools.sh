#!/usr/bin/env bash
# Qualifies the read-only placement preview on real filesystems. A
# throwaway privileged Debian container loop-mounts primary and secondary
# branches, and the Go test
# (internal/driver/placement_preview_realtools_test.go) lays out the
# specification's Preview test fixture on ext4, XFS and Btrfs with each
# filesystem as primary and as secondary, then adds one at a time: a
# duplicate path, an unreadable subtree, a loop-backed file, a file held
# open by a stopped process, a nested mount and a bind mount inside the
# folder, a symlink out of the root, Btrfs subvolumes and a snapshot, the
# reverse direction, a file larger than the destination and a fixed policy.
# Every scan must return the exact counts, no executable plan, and change
# nothing on either branch.
#
# Loop devices belong to the host kernel: the container removes every one it
# made when it exits.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/placement-realtools.test ./internal/driver

docker run --rm -i --privileged --name diskyard-placement-realtools -v "$ROOT/bin/placement-realtools.test:/opt/placement.test:ro" debian:trixie bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq e2fsprogs xfsprogs btrfs-progs util-linux >/dev/null 2>&1
for n in $(seq 0 127); do [ -e /dev/loop$n ] || mknod /dev/loop$n b 7 $n; done
# The scanner treats an fstab entry with nothing mounted on it as a defect;
# the fixture mounts live loop devices and must not inherit the image's
# fstab.
: > /etc/fstab
mkdir -p /img
loops=()
cleanup() {
  set +e
  for m in $(findmnt -rno TARGET | grep -E '^/mnt/pv-' | sort -r); do umount -l "$m"; done
  # Only this test's own devices: loop devices belong to the host kernel
  # and other tests may be using theirs.
  for l in "${loops[@]}"; do losetup -d "$l"; done
  for l in $(losetup -a | cut -d: -f1); do
    case "$(losetup -nl --output BACK-FILE "$l")" in
      /img/pv-* | /mnt/pv-*) losetup -d "$l" ;;
    esac
  done
}
trap cleanup EXIT
# Primary, secondary, the filesystem the test mounts inside the folder, and
# the small destination for the too-large-file case; the loop-backed case
# attaches a free device to a file itself and detaches it again.
truncate -s 512M /img/pv-prim /img/pv-sec
truncate -s 64M /img/pv-nested
truncate -s 256M /img/pv-dest
for f in pv-prim pv-sec pv-nested pv-dest; do
  loops+=("$(losetup -f --show "/img/$f")")
done
echo "loop devices: ${loops[*]}"
DISKYARD_LOOPS="${loops[*]}" /opt/placement.test -test.v -test.timeout 25m -test.run '^TestPlacementPreviewRealTools$'
EOF
