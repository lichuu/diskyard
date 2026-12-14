#!/usr/bin/env bash
# Watches a placement rule's branches on a whole real machine as its storage
# moves under it: the approved assignments are recorded once with the real
# observer, then each phase checks that the watch reports exactly the verdict
# the machine now deserves — not-mounted, wrong, read-only, same again — and
# never claims the view that is never mounted. The Go test
# (internal/driver/placement_watch_realtools_test.go) builds and runs the real
# watch against two of the test VM's spare disks, so the approved assignments
# carry the real blkid UUIDs and disk serials.
#
# Run it in the shared test VM (the test binary is built on the workstation
# and copied in with the directory):
#
#   go test -c -tags realtools -o bin/placement-watch.test ./internal/driver
#   .dev/swarm/testvm run placement-watch . bash test/placement_watch_realtools.sh
#
# It mounts two spare disks and changes nothing else on the machine: no fstab,
# no services, no view. The VM's spares are shared, so it takes the first two
# that are not already mounted. It leaves the machine as it found it: disks
# unmounted and wiped, the recorded assignments removed.
set -euo pipefail

BIN=bin/placement-watch.test
[ -x "$BIN" ] || { echo "build it on the workstation first: go test -c -tags realtools -o $BIN ./internal/driver" >&2; exit 2; }
command -v mkfs.ext4 >/dev/null || { apt-get update -qq && apt-get install -y -qq e2fsprogs >/dev/null; }

DISKS=()
for serial in DYAGENT1 DYAGENT2 DYAGENT3 DYAGENT4; do
	path=$(lsblk -dno PATH,SERIAL | awk -v s="$serial" '$2==s {print $1}')
	[ -n "$path" ] || continue
	[ -z "$(lsblk -nro MOUNTPOINTS "$path" | tr -d '[:space:]')" ] || continue
	DISKS+=("$path")
	[ ${#DISKS[@]} -ge 2 ] && break
done
if [ ${#DISKS[@]} -ne 2 ]; then
	echo "this machine does not have two unmounted spare disks (${DISKS[*]:-none})" >&2
	exit 2
fi

cleanup() {
	set +e
	for i in 1 2; do
		umount -l "/mnt/dywatch$i" 2>/dev/null
		rmdir "/mnt/dywatch$i/imports" "/mnt/dywatch$i" 2>/dev/null
	done
	rm -f /tmp/dywatch-approved.json
	for d in "${DISKS[@]}"; do wipefs -a "$d" >/dev/null 2>&1; done
}
trap cleanup EXIT

echo "== two spare disks, formatted and mounted as the branches"
for i in 1 2; do
	eval d=\${DISKS[$((i - 1))]}
	mkfs.ext4 -q -F -L "dyw$i" "$d"
	mkdir -p "/mnt/dywatch$i"
	mount "-L" "dyw$i" "/mnt/dywatch$i"
	mkdir -p "/mnt/dywatch$i/imports"
	lsblk "$d" | sed 's/^/  /'
done

run_watch() {
	DISKYARD_WATCH_PRIMARY=/mnt/dywatch1/imports DISKYARD_WATCH_SECONDARY=/mnt/dywatch2/imports \
		DISKYARD_WATCH_MODE="$1" DISKYARD_WATCH_EXPECT="${2:-}" \
		"$BIN" -test.run '^TestRealPlacementWatch$' -test.v
}

echo
echo "== recording the approved assignments with the real observer"
run_watch record

echo
echo "== (baseline) both branches are the approved storage"
run_watch check same

echo
echo "== (a) the primary branch's mount goes away: not-mounted"
umount /mnt/dywatch1
mkdir -p /mnt/dywatch1/imports
run_watch check not-mounted

echo
echo "== (b) another filesystem at the branch path itself: wrong"
rmdir /mnt/dywatch1/imports
mkdir -p /mnt/dywatch1/imports
mount -L dyw2 /mnt/dywatch1/imports
run_watch check wrong

echo
echo "== (c) the approved filesystem, read-only: read-only"
umount /mnt/dywatch1/imports
mount -o ro -L dyw1 /mnt/dywatch1
run_watch check read-only

echo
echo "== (d) the original filesystem, back read-write: same"
umount /mnt/dywatch1
mount -L dyw1 /mnt/dywatch1
run_watch check same

echo
echo "OK: the watch reported the machine honestly at every phase: not-mounted,"
echo "wrong, read-only and same again, and never claimed the view it never saw."