#!/usr/bin/env bash
# Moves finished files of a placement rule between two real filesystems (ext4
# primary, XFS secondary) and kills the mover with SIGKILL at several points
# of a handoff. After each kill the agent's host starts on the state
# directory as diskyardd does (NewLinux().UseStateDir), first with the view
# mounted, when it may do only private work and must leave a note for the
# rest, then twice with the view unmounted, when it must finish or undo every
# interrupted move. Files carry owners, POSIX ACLs, user
# xattrs, nested folders and holes. They are written through a real mergerfs
# view built with placementViewFor's options, and checked through that view
# and on the branches: the SHA-256, size, owner, mode, mtime, ACL and xattrs
# of every file must be the same before and after, after every kill.
#
# The view is unmounted while the mover runs: the mover's own access gate is
# only the check-only one, which refuses while anything (the view included)
# can reach the branches. Withdrawing and restoring access is separate work.
#
# Run it in the shared test VM (the test binary is built on the workstation):
#
#   CGO_ENABLED=0 go test -c -tags realtools -o bin/placement-move.test ./internal/driver
#   .dev/swarm/testvm run dymove . bash test/placement_move_realtools.sh
#
# It uses the spare disks DYAGENT1 and DYAGENT2 and leaves the machine as it
# found it: view and filesystems unmounted, folders removed, disks wiped.
set -euo pipefail

BIN=$PWD/bin/placement-move.test
[ -x "$BIN" ] || { echo "build it first: CGO_ENABLED=0 go test -c -tags realtools -o bin/placement-move.test ./internal/driver" >&2; exit 2; }
command -v mergerfs >/dev/null || { apt-get update -qq && apt-get install -y -qq mergerfs fuse3; }
command -v setfacl >/dev/null || apt-get install -y -qq acl
command -v setfattr >/dev/null || apt-get install -y -qq attr

DISKS=()
for serial in DYAGENT1 DYAGENT2; do
	path=$(lsblk -dno PATH,SERIAL | awk -v s="$serial" '$2==s {print $1}')
	[ -n "$path" ] || { echo "no spare disk $serial on this machine" >&2; exit 2; }
	[ -z "$(lsblk -nro MOUNTPOINTS "$path" | tr -d '[:space:]')" ] || { echo "$path is mounted; unmount it first" >&2; exit 2; }
	DISKS+=("$path")
done

M1=/mnt/dymove1 M2=/mnt/dymove2 VIEW=/srv/dymove-view STATE=/var/tmp/dymove-state
P=$M1/imports S=$M2/imports
export DISKYARD_MOVE_PRIMARY=$P DISKYARD_MOVE_SECONDARY=$S DISKYARD_MOVE_VIEW=$VIEW DISKYARD_MOVE_STATE=$STATE DISKYARD_MOVE_JOURNAL=$STATE/placement-handoffs/dymove

cleanup() {
	set +e
	umount "$VIEW" 2>/dev/null
	rmdir "$VIEW" 2>/dev/null
	for m in "$M1" "$M2"; do umount "$m" 2>/dev/null; rmdir "$m" 2>/dev/null; done
	for d in "${DISKS[@]}"; do wipefs -a "$d" >/dev/null 2>&1; done
	rm -rf "$STATE"
}
trap cleanup EXIT

echo "== ext4 primary on ${DISKS[0]}, XFS secondary on ${DISKS[1]}"
mkfs.ext4 -q -F -L dymove1 "${DISKS[0]}"
mkfs.xfs -q -f -L dymove2 "${DISKS[1]}"
mkdir -p "$M1" "$M2" "$VIEW"
mount "${DISKS[0]}" "$M1"
mount "${DISKS[1]}" "$M2"
mkdir -p "$P" "$S"

echo "== the view, as placementViewFor builds it"
eval "$(DISKYARD_MOVE_MODE=view "$BIN" -test.run '^TestRealPlacementMove$' | grep -E '^(OPTIONS|BRANCHES)=')"
echo "  mergerfs -o $OPTIONS $BRANCHES $VIEW"
mount -t fuse.mergerfs -o "$OPTIONS" "$BRANCHES" "$VIEW"

echo "== files written through the view"
(
	cd "$VIEW"
	mkdir -p projects/2026/raw docs empty
	chown 1234:2345 projects projects/2026
	chmod 2775 projects/2026
	setfacl -m u:1234:rwx -d -m u:1234:rwx projects/2026
	setfattr -n user.folder -v "2026 work" projects/2026
	for i in $(seq 1 14); do head -c $((i * 300000 + i)) /dev/urandom >"projects/2026/raw/shot$i.raw"; done
	head -c 3000000 /dev/urandom >docs/report.pdf
	chown 1234:2345 docs/report.pdf
	chmod 640 docs/report.pdf
	setfacl -m u:4321:r docs/report.pdf
	setfattr -n user.note -v "quarterly" docs/report.pdf
	truncate -s 64M projects/disk.img
	head -c 100000 /dev/urandom | dd of=projects/disk.img bs=1M seek=40 conv=notrunc status=none
	head -c 2000000 /dev/urandom >docs/linked
	ln docs/linked docs/alias
	touch -d '2024-05-06 07:08:09.123456789' projects/2026/raw/shot1.raw docs/report.pdf
)
manifest() {
	(
		cd "$1"
		find . -path ./.diskyard-placement -prune -o -type f -printf '%P\n' | LC_ALL=C sort | while IFS= read -r f; do
			printf '%s %s %s\n' "$(sha256sum <"$f" | cut -d' ' -f1)" "$(stat -c '%s %u:%g %a %.9Y' "$f")" "$f"
			printf '  acl %s\n' "$(getfacl -cp -- "$f" 2>/dev/null | grep -v '^$' | tr '\n' ' ')"
			printf '  xattr %s\n' "$(getfattr -h -d -m '^user\.' -- "$f" 2>/dev/null | grep -Ev '^(#|$)' | tr '\n' ' ')"
		done
	)
}
manifest "$VIEW" >/tmp/dymove-before
echo "  $(grep -c '^[0-9a-f]\{64\} ' /tmp/dymove-before) files, all on the primary: $(find "$P" -type f | wc -l)"

check_view() {
	mount -t fuse.mergerfs -o "$OPTIONS" "$BRANCHES" "$VIEW"
	manifest "$VIEW" >/tmp/dymove-now
	umount "$VIEW"
	if ! diff -u /tmp/dymove-before /tmp/dymove-now; then
		echo "FAIL: what clients see changed ($1)" >&2
		exit 1
	fi
	# Nothing partial outside the private areas: every file on a branch is one of ours, whole.
	for b in "$P" "$S"; do
		(cd "$b" && find . -path ./.diskyard-placement -prune -o -type f -printf '%P\n') | while IFS= read -r f; do
			sum=$(sha256sum <"$b/$f" | cut -d' ' -f1)
			grep -q "^$sum [0-9]* [0-9:]* [0-7]* [0-9.]* $f\$" /tmp/dymove-before || { echo "FAIL: $b/$f is not a whole file of ours ($1)" >&2; exit 1; }
		done
	done
	echo "  through the view: every file the same ($1)"
}

umount "$VIEW"
run() { DISKYARD_MOVE_MODE=run "$BIN" -test.run '^TestRealPlacementMove$' -test.v "$@"; }
restart() {
	local out rc=0
	out=$(DISKYARD_MOVE_MODE=restart DISKYARD_MOVE_EXPECT=$1 "$BIN" -test.run '^TestRealPlacementMove$' -test.v 2>&1) || rc=$?
	echo "$out" | grep -E '^(RESTARTED|UNRESOLVED)|placement moves:' | sed 's/^/    /'
	if [ "$rc" -ne 0 ]; then
		echo "$out" >&2
		echo "FAIL: the start ($1) did not do what it must ($2)" >&2
		exit 1
	fi
}

echo
echo "== moves killed with SIGKILL at points of a handoff, each followed by three agent starts"
for kill in "after copy:1" "after journal copied:2" "after publish:1" "after fsync publish:2" "after journal published:1" "after retire:2" "after journal retired:1" "after journal released:2" "after release:1" "before forget:2"; do
	point=${kill%:*} nth=${kill##*:}
	rc=0
	out=$(DISKYARD_MOVE_FAULT=$point DISKYARD_MOVE_FAULT_NTH=$nth run 2>&1) || rc=$?
	if [ "$rc" -ne 137 ]; then
		echo "$out" >&2
		echo "FAIL: the mover was not killed at '$point' (exit $rc)" >&2
		exit 1
	fi
	echo "  killed at '$point' (hit $nth)"
	check_view "after the kill at '$point'"
	echo "  start with the view mounted"
	mount -t fuse.mergerfs -o "$OPTIONS" "$BRANCHES" "$VIEW"
	restart deferred "$point"
	umount "$VIEW"
	check_view "after a start with the view mounted, '$point'"
	echo "  two starts with the view unmounted"
	for _ in 1 2; do restart done "$point"; done
	[ ! -e "$STATE/placement-handoffs/dymove/unresolved.json" ] || { echo "FAIL: the review note outlived the handoffs ($point)" >&2; exit 1; }
	check_view "after the starts, '$point'"
done

echo
echo "== a full run finishes the batch"
run | grep -E 'REPORT|FAIL|ok' | sed 's/^/  /'
check_view "after the full run"

echo
echo "== on the branches"
fail=0
for f in projects/2026/raw/shot{1..14}.raw docs/report.pdf projects/disk.img; do
	[ -e "$P/$f" ] && { echo "FAIL: $f is still on the primary" >&2; fail=1; }
	[ -e "$S/$f" ] || { echo "FAIL: $f is not on the secondary" >&2; fail=1; }
done
for f in docs/linked docs/alias; do
	[ -e "$P/$f" ] && [ ! -e "$S/$f" ] || { echo "FAIL: hard-linked $f moved" >&2; fail=1; }
done
for b in "$P" "$S"; do
	for area in staging recovery; do
		left=$(ls -A "$b/.diskyard-placement/$area")
		[ -z "$left" ] || { echo "FAIL: $b/.diskyard-placement/$area holds $left" >&2; fail=1; }
	done
	stat -c '  private area on %n: %U %a' "$b/.diskyard-placement"
done
alloc=$(du -k "$S/projects/disk.img" | cut -f1)
echo "  sparse file: 65536 KiB long, $alloc KiB allocated on XFS"
[ "$alloc" -lt 4096 ] || { echo "FAIL: the hole was filled in" >&2; fail=1; }
for d in projects projects/2026 projects/2026/raw; do
	a=$(stat -c '%u:%g %a' "$P/$d") b=$(stat -c '%u:%g %a' "$S/$d")
	[ "$a" = "$b" ] || { echo "FAIL: folder $d is $b on the secondary, $a on the primary" >&2; fail=1; }
done
[ "$(getfacl -cp "$P/projects/2026" 2>/dev/null)" = "$(getfacl -cp "$S/projects/2026" 2>/dev/null | sed "s#$S#$P#")" ] || { echo "FAIL: folder ACL differs" >&2; fail=1; }
[ "$(getfattr -h --only-values -n user.folder "$S/projects/2026")" = "2026 work" ] || { echo "FAIL: folder xattr lost" >&2; fail=1; }
[ "$fail" = 0 ] || exit 1

echo
echo "OK: ten killed moves, each finished by agent starts (the one with the view"
echo "mounted doing only private work), and a full run left every file, through the view and"
echo "on the branches, with the same contents, owner, mode, mtime, ACL and xattrs;"
echo "eligible files ended on the XFS secondary only, hard links stayed put, holes"
echo "stayed holes, and nothing was left staged or in recovery."
