#!/usr/bin/env bash
# Runs Diskyard's storage plans with the real tools (mdadm, LVM, Btrfs,
# SnapRAID, mergerfs) on six loop devices inside a throwaway privileged
# Debian container: create each kind of pool, check it is mounted and in
# /etc/fstab (and mdadm.conf), survive umount + mount -a (and an md stop and
# reassemble), then add, replace, re-add, scrub and destroy; and follow long
# operations (resync, check, scrub) with their progress, a restart and a stop.
#
# Loop devices and md/dm devices belong to the host kernel: the container
# removes every one it made when it exits.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/storage-realtools.test ./internal/driver

docker run --rm -i --privileged -v "$ROOT/bin/storage-realtools.test:/opt/storage.test:ro" debian:trixie bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq mdadm lvm2 btrfs-progs e2fsprogs xfsprogs snapraid mergerfs fuse3 attr util-linux >/dev/null 2>&1
# No udev in a container: LVM makes its own /dev nodes.
sed -i 's/^\(\s*\)# *udev_sync = 1/\1udev_sync = 0/; s/^\(\s*\)# *udev_rules = 1/\1udev_rules = 0/' /etc/lvm/lvm.conf
grep -q '^\s*udev_sync = 0' /etc/lvm/lvm.conf || sed -i 's/^activation {/activation {\n\tudev_sync = 0\n\tudev_rules = 0/' /etc/lvm/lvm.conf
# Nor for md: mdadm must make /dev/mdN itself. The tests write udev's
# records for lsblk from blkid, which would make mdadm wait for a udev that
# is not there; Diskyard runs tools with a clean environment, so the
# variable that says so goes in a wrapper.
mv /usr/sbin/mdadm /usr/sbin/mdadm.real
printf '#!/bin/sh\nMDADM_NO_UDEV=1 exec /usr/sbin/mdadm.real "$@"\n' > /usr/sbin/mdadm
chmod 755 /usr/sbin/mdadm
for n in $(seq 0 127); do [ -e /dev/loop$n ] || mknod /dev/loop$n b 7 $n; done
mkdir -p /img /etc/mdadm
loops=()
cleanup() {
  set +e
  for m in $(findmnt -rno TARGET | grep -E '^/(srv|mnt)/' | sort -r); do umount -l "$m"; done
  vgchange -an tvg >/dev/null 2>&1
  # The tests' arrays, found in sysfs: a failed step can leave one without
  # its /dev node.
  for n in md100 md101; do
    [ -e /sys/block/$n ] || continue
    [ -b /dev/$n ] || mknod /dev/$n b $(tr : ' ' < /sys/block/$n/dev)
    mdadm --stop /dev/$n >/dev/null 2>&1
  done
  for l in "${loops[@]}"; do losetup -d "$l"; done
}
trap cleanup EXIT
for i in 1 2 3 4 5 6; do
  truncate -s 320M /img/d$i
  loops+=("$(losetup -f --show /img/d$i)")
done
echo "loop devices: ${loops[*]}"
# Long operations first (an md resync and check, a Btrfs scrub, slowed down
# to watch them); they leave their disks blank for the plans after them.
DISKYARD_LOOPS="${loops[*]}" /opt/storage.test -test.v -test.run '^TestRealToolsOperations$' 2>&1 | tail -60
test "${PIPESTATUS[0]}" -eq 0
DISKYARD_LOOPS="${loops[*]}" /opt/storage.test -test.v -test.run '^TestRealTools$' 2>&1 | tail -150
test "${PIPESTATUS[0]}" -eq 0
EOF
