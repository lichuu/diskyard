#!/usr/bin/env bash
# A Btrfs filesystem with no unallocated space and nearly full metadata, on
# a real kernel: shows what the inventory reads for the alert (unallocated
# space, metadata use, what metadata can still allocate), then the balance
# plan freeing room, stopped once and then run to its end. Then RAID1 on two
# devices of unequal size with room on one only, which can allocate no
# metadata however much room that one has. The Go test
# (internal/driver/btrfs_balance_realtools_test.go) fills the filesystems
# and runs the real plans.
#
# Run it in the shared test VM (the test binary is built on the workstation
# and copied in with the directory):
#
#   go test -c -tags realtools -o bin/btrfs-balance.test ./internal/driver
#   .dev/swarm/testvm run balance . bash test/btrfs_balance_realtools.sh
#
# It formats two spare disks, found by serial only (DYAGENT1, DYAGENT2, or
# the serials in DISKYARD_SPARE_SERIALS), and refuses a disk that is mounted,
# holds partitions or anything built on it, or holds the running system. It
# leaves them as it found them: unmounted and wiped.
set -euo pipefail

BIN=bin/btrfs-balance.test
[ "$(id -u)" -eq 0 ] || { echo "run it as root" >&2; exit 2; }
[ -x "$BIN" ] || { echo "build it on the workstation first: go test -c -tags realtools -o $BIN ./internal/driver" >&2; exit 2; }
command -v mkfs.btrfs >/dev/null || { apt-get update -qq && apt-get install -y -qq btrfs-progs; }

root_disk=$(lsblk -no PKNAME "$(findmnt -no SOURCE /)" 2>/dev/null | head -1)
DISKS=()
for serial in ${DISKYARD_SPARE_SERIALS:-DYAGENT1 DYAGENT2}; do
	path=$(lsblk -dno PATH,SERIAL | awk -v s="$serial" '$2==s {print $1}')
	[ -n "$path" ] || { echo "no spare disk with serial $serial on this machine" >&2; exit 2; }
	[ "$(lsblk -dno TYPE "$path")" = disk ] || { echo "$path is not a whole disk" >&2; exit 2; }
	[ "$(basename "$path")" != "$root_disk" ] || { echo "$path holds the running system" >&2; exit 2; }
	[ -z "$(lsblk -nro MOUNTPOINTS "$path" | tr -d '[:space:]')" ] || { echo "$path is mounted; unmount it first" >&2; exit 2; }
	[ "$(lsblk -nro NAME "$path" | wc -l)" -eq 1 ] || { echo "$path has partitions or something built on it" >&2; exit 2; }
	[ "$(lsblk -bdno SIZE "$path")" -ge $((4 << 30)) ] || { echo "$path is smaller than 4 GiB" >&2; exit 2; }
	DISKS+=("$path")
done
[ "${#DISKS[@]}" -eq 2 ] || { echo "two spare disks are needed" >&2; exit 2; }

cleanup() {
	set +e
	for m in /mnt/dybal /mnt/dyraid; do
		btrfs balance cancel "$m" 2>/dev/null
		umount "$m" 2>/dev/null
		rmdir "$m" 2>/dev/null
	done
	for d in "${DISKS[@]}"; do wipefs -a "$d" >/dev/null 2>&1; done
}
trap cleanup EXIT

echo "== a 3 GiB filesystem on ${DISKS[0]}: single data, DUP metadata"
wipefs -a "${DISKS[0]}" >/dev/null
mkfs.btrfs -q -f -L dybal -d single -m dup -b 3G "${DISKS[0]}"
mkdir -p /mnt/dybal
mount -o noatime "${DISKS[0]}" /mnt/dybal
btrfs filesystem usage -b /mnt/dybal | sed 's/^/  /'

echo
echo "== filled until nothing is unallocated and metadata is nearly full, then balanced"
DISKYARD_BTRFS_BALANCE=/mnt/dybal "$BIN" -test.run '^TestRealBtrfsBalance$' -test.v -test.timeout 30m
umount /mnt/dybal
wipefs -a "${DISKS[0]}" >/dev/null

echo
echo "== RAID1 over ${DISKS[*]}: devid 1 at 1 GiB, devid 2 at 3 GiB"
mkfs.btrfs -q -f -L dyraid -d raid1 -m raid1 -b 1G "${DISKS[@]}"
mkdir -p /mnt/dyraid
mount -o noatime "${DISKS[0]}" /mnt/dyraid
btrfs filesystem resize 2:3G /mnt/dyraid
btrfs filesystem usage -b /mnt/dyraid | sed 's/^/  /'
DISKYARD_BTRFS_RAID1=/mnt/dyraid "$BIN" -test.run '^TestRealBtrfsRAID1OneDeviceRoom$' -test.v -test.timeout 10m

echo
echo "OK: with no unallocated space and metadata nearly full the inventory read"
echo "what the alert needs, the balance plan freed room and could be stopped, and"
echo "RAID1 with room on one device only was judged unable to allocate metadata."
