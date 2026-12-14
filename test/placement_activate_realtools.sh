#!/usr/bin/env bash
# Activates a saved placement rule on a whole real machine: systemd brings the
# mergerfs view up from the fstab line the plan wrote, the view serves files
# to the primary branch, the lost mount is found again after the view goes
# away, and a run that cannot finish leaves nothing behind. The Go test
# (internal/driver/placement_activate_realtools_test.go) builds and runs the
# real plans against two of the test VM's spare disks, so the approved
# assignments carry the real blkid UUIDs and disk serials.
#
# Run it in the shared test VM (the test binary is built on the workstation
# and copied in with the directory):
#
#   go test -c -tags realtools -o bin/placement-activate.test ./internal/driver
#   .dev/swarm/testvm run activate . bash test/placement_activate_realtools.sh
#
# It mounts two spare disks (DYAGENT1, DYAGENT2), changes /etc/fstab and the
# mount unit for its own view only, and leaves the machine as it found it:
# view stopped, its fstab line gone, folders removed, the two disks wiped.
set -euo pipefail

BIN=bin/placement-activate.test
[ -x "$BIN" ] || { echo "build it on the workstation first: go test -c -tags realtools -o $BIN ./internal/driver" >&2; exit 2; }
command -v mergerfs >/dev/null || { apt-get update -qq && apt-get install -y -qq mergerfs fuse3; }

DISKS=()
for serial in DYAGENT1 DYAGENT2; do
	path=$(lsblk -dno PATH,SERIAL | awk -v s="$serial" '$2==s {print $1}')
	[ -n "$path" ] || { echo "no spare disk $serial on this machine" >&2; exit 2; }
	[ -z "$(lsblk -nro MOUNTPOINTS "$path" | tr -d '[:space:]')" ] || { echo "$path is mounted; unmount it first" >&2; exit 2; }
	DISKS+=("$path")
done

cleanup() {
	set +e
	systemctl stop 'srv-dyact\x2dview.mount' 2>/dev/null
	sed -i '/placement-dyact1/d' /etc/fstab
	systemctl daemon-reload
	rmdir /srv/dyact-view 2>/dev/null
	chattr -i /srv 2>/dev/null
	for i in 1 2; do umount -l "/mnt/dyact$i" 2>/dev/null; rmdir "/mnt/dyact$i" 2>/dev/null; done
	for d in "${DISKS[@]}"; do wipefs -a "$d" >/dev/null 2>&1; done
}
trap cleanup EXIT

echo "== two spare disks, formatted and mounted as the tiers"
for i in 1 2; do
	eval d=\${DISKS[$((i - 1))]}
	mkfs.ext4 -q -F -L "dyact$i" "$d"
	mkdir -p "/mnt/dyact$i"
	mount "-L" "dyact$i" "/mnt/dyact$i"
	mkdir -p "/mnt/dyact$i/imports"
	lsblk "$d" | sed 's/^/  /'
done

echo
echo "== activating a saved rule through the real plan builder and systemd"
DISKYARD_ACT_PRIMARY=/mnt/dyact1/imports DISKYARD_ACT_SECONDARY=/mnt/dyact2/imports \
	"$BIN" -test.run '^TestRealPlacementActivate$' -test.v

echo
echo "OK: a saved placement rule activated for real: systemd mounted the view"
echo "from the plan's fstab line, files landed on the primary branch, and an"
echo "interrupted run left the machine as it found it."
