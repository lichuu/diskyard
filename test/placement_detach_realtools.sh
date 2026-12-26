#!/usr/bin/env bash
# Drains and detaches an active placement rule on a whole real machine. The
# Go test (internal/driver/placement_operate_realtools_test.go) activates a
# rule over two of the test VM's spare disks with the real plan, writes files
# to both tiers, shows a detach is refused and names the file it would hide,
# drains to the secondary tier and shows a new file lands there, empties the
# departing tier by hand, fails a detach step on purpose and shows the undo
# puts the view back, then detaches for real and reads every file back at the
# client path with the view and its fstab line gone.
#
# Run it in the shared test VM (the test binary is built on the workstation
# and copied in with the directory):
#
#   CGO_ENABLED=0 go test -c -tags realtools -o bin/placement-detach.test ./internal/driver
#   .dev/swarm/testvm run detach . bash test/placement_detach_realtools.sh
#
# DYDET_FS=btrfs runs it on Btrfs instead of ext4.
#
# It mounts two spare disks (DYAGENT1, DYAGENT2), changes /etc/fstab and the
# mount unit for its own folder only, and leaves the machine as it found it:
# mounts stopped, fstab lines gone, folders removed, the two disks wiped.
set -euo pipefail

BIN=bin/placement-detach.test
[ -x "$BIN" ] || { echo "build it on the workstation first: CGO_ENABLED=0 go test -c -tags realtools -o $BIN ./internal/driver" >&2; exit 2; }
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
	chattr -i /etc/fstab 2>/dev/null
	systemctl stop 'srv-dydet\x2dview.mount' 2>/dev/null
	sed -i '\#/srv/dydet-view #d' /etc/fstab
	systemctl daemon-reload
	rmdir /srv/dydet-view 2>/dev/null
	for i in 1 2; do umount "/mnt/dydet$i" 2>/dev/null || umount -l "/mnt/dydet$i" 2>/dev/null; rmdir "/mnt/dydet$i" 2>/dev/null; done
	for d in "${DISKS[@]}"; do wipefs -a "$d" >/dev/null 2>&1; done
}
trap cleanup EXIT

echo "== two spare disks, formatted and mounted as the tiers"
for i in 1 2; do
	d=${DISKS[$((i - 1))]}
	case ${DYDET_FS:-ext4} in
	btrfs) mkfs.btrfs -q -f -L "dydet$i" "$d" ;;
	*) mkfs.ext4 -q -F -L "dydet$i" "$d" ;;
	esac
	mkdir -p "/mnt/dydet$i"
	mount -L "dydet$i" "/mnt/dydet$i"
	mkdir -p "/mnt/dydet$i/imports"
done

echo
echo "== activate, refuse, drain, fail and undo, detach"
DISKYARD_DET_PRIMARY=/mnt/dydet1/imports DISKYARD_DET_SECONDARY=/mnt/dydet2/imports \
	"$BIN" -test.run '^TestRealPlacementDrainAndDetach$' -test.v

echo
echo "OK: a detach that would hide a file was refused by name, a drained view"
echo "sent a new file to the kept tier, a failed detach put the view back, and"
echo "the real detach left every file readable at the client path."
