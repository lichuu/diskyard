#!/usr/bin/env bash
# Takes over two real disks that already hold files, as a move from Unraid
# does, and builds SnapRAID over them without formatting them: a Btrfs disk
# and an XFS disk whose log still holds its last changes are looked at
# read-only (nothing on either disk may change), then put to use, then kept
# as SnapRAID data disks with a third disk as parity; after the first sync a
# deleted file is rebuilt with fix and every original checksum is checked.
# The Go test (internal/driver/adopt_disks_realtools_test.go) runs the real
# plans; this script finds the spare disks and puts the machine back.
#
# Run it in the shared test VM (the test binary is built on the workstation
# and copied in with the directory):
#
#   CGO_ENABLED=0 go test -c -tags realtools -o bin/adopt-disks.test ./internal/driver
#   .dev/swarm/testvm run adopt-disks DIR bash test/adopt_disks_realtools.sh
#
# where DIR holds bin/adopt-disks.test and test/adopt_disks_realtools.sh.
# It uses three spare disks (DYAGENT1..3), changes /etc/fstab and writes
# /etc/snapraid.conf, and leaves the machine as it found it: mounts gone,
# fstab and snapraid.conf as they were, the three disks wiped.
set -euo pipefail

BIN=bin/adopt-disks.test
[ -x "$BIN" ] || { echo "build it on the workstation first: CGO_ENABLED=0 go test -c -tags realtools -o $BIN ./internal/driver" >&2; exit 2; }
need=()
command -v snapraid >/dev/null || need+=(snapraid)
command -v mergerfs >/dev/null || need+=(mergerfs fuse3)
command -v mkfs.xfs >/dev/null || need+=(xfsprogs)
command -v mkfs.btrfs >/dev/null || need+=(btrfs-progs)
if [ ${#need[@]} -gt 0 ]; then apt-get update -qq && apt-get install -y -qq "${need[@]}" >/dev/null; fi

DISKS=()
for serial in DYAGENT1 DYAGENT2 DYAGENT3; do
	path=$(lsblk -dno PATH,SERIAL | awk -v s="$serial" '$2==s {print $1}')
	[ -n "$path" ] || { echo "no spare disk $serial on this machine" >&2; exit 2; }
	[ -z "$(lsblk -nro MOUNTPOINTS "$path" | tr -d '[:space:]')" ] || { echo "$path is mounted; unmount it first" >&2; exit 2; }
	DISKS+=("$path")
done
[ ! -e /var/snapraid ] || { echo "/var/snapraid exists; another run left it" >&2; exit 2; }

HERE=$PWD
cp -a /etc/fstab /root/dyadopt.fstab
had_conf=0
if [ -e /etc/snapraid.conf ]; then had_conf=1; cp -a /etc/snapraid.conf /root/dyadopt.snapraid.conf; fi

cleanup() {
	set +e
	echo
	echo "== putting the machine back"
	cp -a /root/dyadopt.fstab /etc/fstab && rm -f /root/dyadopt.fstab
	if [ $had_conf = 1 ]; then mv /root/dyadopt.snapraid.conf /etc/snapraid.conf; else rm -f /etc/snapraid.conf; fi
	systemctl daemon-reload
	for mp in /srv/dyadopt /srv/dylook; do findmnt "$mp" >/dev/null && umount "$mp"; rmdir "$mp" 2>/dev/null; done
	for d in "${DISKS[@]}"; do
		for mp in $(findmnt -rno TARGET -S "$d"); do umount "$mp"; done
	done
	for mp in /mnt/dyadopt1 /mnt/dyadopt2 /mnt/dyadopt3 /mnt/parity1 /root/dyadopt-prep; do
		findmnt "$mp" >/dev/null && umount -l "$mp"
		rmdir "$mp" 2>/dev/null
	done
	rm -rf /var/snapraid
	rm -f /root/dyadopt.sums /root/dyadopt.late /root/dyadopt.repair
	for d in "${DISKS[@]}"; do wipefs -aq "$d"; done
	udevadm settle
	case $HERE in /root/agents/?*) cd / && rm -rf "$HERE" ;; esac
	findmnt -rn | grep -E 'dyadopt|parity1' && echo "LEFT MOUNTED" >&2
	lsblk -o NAME,SERIAL,FSTYPE,MOUNTPOINTS "${DISKS[@]}" | sed 's/^/  /'
}
trap cleanup EXIT

echo "== spare disks: ${DISKS[*]}"
DISKYARD_ADOPT_DISKS="${DISKS[*]}" "$BIN" -test.run '^TestRealAdoptDisks$' -test.v -test.timeout 20m
