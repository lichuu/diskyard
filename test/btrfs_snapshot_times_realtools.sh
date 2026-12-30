#!/usr/bin/env bash
# Real Btrfs snapshots, several of them made in the same second: the creation
# times and order read from the kernel must be those of `btrfs subvolume
# show`, for the share itself and for the same share through mergerfs, where
# the kernel call does not reach Btrfs. Then snapshots, replications and new
# subvolumes in folders that a share user swaps for links. See
# internal/driver/btrfs_time_realtools_test.go and held_realtools_test.go.
#
# Run it in the shared test VM (the test binary is built on the workstation
# and copied in with the directory):
#
#   go test -c -tags realtools -o bin/btrfs-snapshot-times.test ./internal/driver
#   .dev/swarm/testvm run snaptimes . bash test/btrfs_snapshot_times_realtools.sh
#
# It formats one spare disk, found by serial only (DYAGENT1, or
# DISKYARD_SPARE_SERIAL), refuses one that is in use, and leaves it wiped.
set -euo pipefail

BIN=bin/btrfs-snapshot-times.test
[ "$(id -u)" -eq 0 ] || { echo "run it as root" >&2; exit 2; }
[ -x "$BIN" ] || { echo "build it on the workstation first: go test -c -tags realtools -o $BIN ./internal/driver" >&2; exit 2; }
command -v mkfs.btrfs >/dev/null && command -v mergerfs >/dev/null || { echo "btrfs-progs and mergerfs are needed" >&2; exit 2; }

serial=${DISKYARD_SPARE_SERIAL:-DYAGENT1}
disk=$(lsblk -dno PATH,SERIAL | awk -v s="$serial" '$2==s {print $1}')
[ -n "$disk" ] || { echo "no spare disk with serial $serial on this machine" >&2; exit 2; }
[ "$(lsblk -dno TYPE "$disk")" = disk ] || { echo "$disk is not a whole disk" >&2; exit 2; }
[ -z "$(lsblk -nro MOUNTPOINTS "$disk" | tr -d '[:space:]')" ] || { echo "$disk is mounted; unmount it first" >&2; exit 2; }
[ "$(lsblk -nro NAME "$disk" | wc -l)" -eq 1 ] || { echo "$disk has partitions or something built on it" >&2; exit 2; }

fs=/mnt/dysnaps pool=/mnt/dypool
cleanup() {
	set +e
	umount "$pool" "$fs" 2>/dev/null
	rmdir "$pool" "$fs" 2>/dev/null
	wipefs -a "$disk" >/dev/null 2>&1
}
trap cleanup EXIT

wipefs -a "$disk" >/dev/null
mkfs.btrfs -q -f "$disk"
mkdir -p "$fs" "$pool"
mount -o noatime "$disk" "$fs"
btrfs -q subvolume create "$fs/photos"
mkdir "$fs/photos/.snapshots"
for round in 1 2 3; do
	# Names against the order they are made in, many in one second.
	for n in 9 4 7 1 8 2; do
		echo "$round$n" >"$fs/photos/file"
		btrfs -q subvolume snapshot -r "$fs/photos" "$fs/photos/.snapshots/s$n-$round"
	done
	sleep 1.1
done
btrfs -q subvolume snapshot "$fs/photos" "$fs/photos/.snapshots/writable"
mkdir "$fs/photos/.snapshots/plain"
mergerfs "$fs" "$pool"

DISKYARD_BTRFS_SNAPS="$fs/photos" DISKYARD_BTRFS_SNAPS_POOL="$pool/photos" \
	"$BIN" -test.run '^TestRealBtrfsSnapshotTimes$' -test.v -test.timeout 5m
DISKYARD_BTRFS_FS="$fs" "$BIN" -test.run '^TestRealBtrfsReplicationIntoAHeldFolder$' -test.v -test.timeout 5m
DISKYARD_BTRFS_FS="$fs" "$BIN" -test.run '^TestRealBtrfsEnsureSubvolumeInAHeldFolder$' -test.v -test.timeout 5m
echo "OK: the kernel and btrfs agree on every creation time and on the order, and replication and new subvolumes keep to the folders they opened."
