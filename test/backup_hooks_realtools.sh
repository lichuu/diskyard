#!/usr/bin/env bash
# Takes, mounts, backs up (with real restic) and removes LVM snapshots the way
# a restic backup job does, on a thin pool on a loop device inside a
# throwaway privileged Debian container; and runs commands before/after a
# backup as root. See internal/driver/backup_hooks_realtools_test.go.
#
# Loop and dm devices belong to the host kernel: the container removes every
# one it made when it exits. Thin volumes need the host's dm-thin-pool
# module: the container loads it (it stays loaded) when the host has not.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/backup-hooks-realtools.test ./internal/driver

docker run --rm -i --privileged --name "diskyard-lvm-snap-$$" \
  -v /lib/modules:/lib/modules:ro \
  -v "$ROOT/bin/backup-hooks-realtools.test:/opt/backup.test:ro" debian:trixie bash -euo pipefail <<'IN'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq lvm2 thin-provisioning-tools e2fsprogs util-linux restic kmod >/dev/null 2>&1
dmsetup targets | grep -q '^thin-pool' || modprobe dm_thin_pool
# No udev in a container: LVM makes its own /dev nodes.
sed -i 's/^\(\s*\)# *udev_sync = 1/\1udev_sync = 0/; s/^\(\s*\)# *udev_rules = 1/\1udev_rules = 0/' /etc/lvm/lvm.conf
grep -q '^\s*udev_sync = 0' /etc/lvm/lvm.conf || sed -i 's/^activation {/activation {\n\tudev_sync = 0\n\tudev_rules = 0/' /etc/lvm/lvm.conf
for n in $(seq 0 127); do [ -e /dev/loop$n ] || mknod /dev/loop$n b 7 $n; done
VG=dyvg$$
mkdir -p /img
truncate -s 600M /img/pv
LOOP=$(losetup -f --show /img/pv)
cleanup() {
  set +e
  for m in $(findmnt -rno TARGET | grep -E '^/(run/diskyard-lvm|mnt)/' | sort -r); do umount -l "$m"; done
  vgchange -an "$VG" >/dev/null 2>&1
  vgremove -ff "$VG" >/dev/null 2>&1
  losetup -d "$LOOP"
}
trap cleanup EXIT
pvcreate -qq "$LOOP"
vgcreate -qq "$VG" "$LOOP"
lvcreate -qq -L 300M -T "$VG/pool"
lvcreate -qq -V 200M -T "$VG/pool" -n thin1
lvcreate -qq -V 200M -T "$VG/pool" -n thin2
lvcreate -qq -L 40M -n thick "$VG"
for lv in thin1 thin2; do mkfs.ext4 -q "/dev/$VG/$lv"; done
mkdir -p /mnt/live1
mount "/dev/$VG/thin1" /mnt/live1
echo hello >/mnt/live1/hello.txt
sync
# The volume stays mounted and in use, as a VM disk or database volume would.
DISKYARD_LVM_VG="$VG" /opt/backup.test -test.v -test.run 'TestRealLVMSnapshots|TestRunBackupHooks' 2>&1 | tail -80
test "${PIPESTATUS[0]}" -eq 0
umount /mnt/live1
IN
