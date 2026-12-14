#!/usr/bin/env bash
# Proves what a placement view means with real mergerfs: two small tmpfs
# branches in a throwaway privileged Debian container, mounted with exactly the
# fstab line and the mount arguments internal/driver/placement_view.go
# generates (a test binary in the same package prints them), then: a new file
# goes to the primary while it has its reserve free, a new file goes to the
# secondary once it has not, appending to a file already on the primary stays
# on the primary, and a write that fills the primary fails with ENOSPC and
# leaves its partial file there. A second rule with one reserve for both tiers
# is then mounted from /etc/fstab the way the machine mounts it at boot.
#
# Debian's mergerfs build reports no version of its own ("mergerfs vunknown"),
# so the first round tells the generator the installed package version and the
# script prints both. The second round needs no version: one floor for every
# branch is what any mergerfs can do.
#
# The container removes itself and every mount it made when it exits.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/placement-view.test ./internal/driver

docker run --rm -i --privileged --name "diskyard-placement-view-$$" \
  -v "$ROOT/bin/placement-view.test:/opt/placement.test:ro" debian:trixie bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq mergerfs fuse3 util-linux >/dev/null 2>&1
[ -e /dev/fuse ] || mknod /dev/fuse c 10 229
pkgver=$(dpkg-query -W -f '${Version}' mergerfs)
echo "mergerfs $pkgver installed; it reports: $(mergerfs --version | head -1)"

# 64 MiB per branch: 8 MiB files, a 16 MiB floor on the primary and an 8 MiB
# one on the secondary, so a file that would still fit is refused on the
# primary only because of its reserve.
RES_PRIMARY=$((16 * 1024 * 1024))
RES_SECONDARY=$((8 * 1024 * 1024))
MIB=1048576

fail() { echo "FAIL: $*" >&2; exit 1; }
on_branch() { [ -e "$1/$2" ] || fail "$2 is not on $1 ($(ls "$1" | tr '\n' ' '))"; }
not_on_branch() { [ -e "$1/$2" ] && fail "$2 is on $1, where it must not be" || true; }
free_mib() { df -m --output=avail "$1" | tail -1 | tr -d ' '; }

mkdir -p /srv/fast /srv/slow /srv/view
mount -t tmpfs -o size=64M tmpfs /srv/fast
mount -t tmpfs -o size=64M tmpfs /srv/slow
mkdir -p /srv/fast/data /srv/slow/data

export DISKYARD_PLACEMENT_CLIENT=/srv/view
export DISKYARD_PLACEMENT_PRIMARY=/srv/fast/data
export DISKYARD_PLACEMENT_SECONDARY=/srv/slow/data
export DISKYARD_PLACEMENT_RESERVE_PRIMARY=$RES_PRIMARY

echo
echo "== the rule with a different reserve per tier"
DISKYARD_PLACEMENT_ID=trial1 DISKYARD_PLACEMENT_RESERVE_SECONDARY=$RES_SECONDARY \
	DISKYARD_PLACEMENT_VERSION="$pkgver" \
	/opt/placement.test -test.run '^TestPlacementViewSpec$' | tee /tmp/spec
grep -q "RW,$RES_PRIMARY:.*=RW,$RES_SECONDARY" /tmp/spec || fail "the generated branches carry no per-tier floors"
grep -q 'category.create=ff' /tmp/spec || fail "the generated options do not create on the first branch"
grep -q 'moveonenospc=false' /tmp/spec || fail "the generated options let mergerfs move a file mid-write"
sed -n 's/^FSTAB //p' /tmp/spec >> /etc/fstab
read -r -a MOUNT_ARGS <<<"$(sed -n 's/^MOUNT //p' /tmp/spec)"
"${MOUNT_ARGS[@]}"
findmnt -t fuse.mergerfs /srv/view || fail "the view did not mount"

echo
echo "== 1. a new file goes to the primary while it has its reserve free"
[ "$(free_mib /srv/fast)" -ge 60 ] || fail "the primary did not start empty"
dd if=/dev/zero of=/srv/view/one.bin bs=1M count=8 status=none
on_branch /srv/fast/data one.bin
not_on_branch /srv/slow/data one.bin

echo "== 2. once the primary is below its reserve a new file goes to the secondary"
dd if=/dev/zero of=/srv/fast/filler bs=1M count=48 status=none
[ "$(free_mib /srv/fast)" -lt 16 ] || fail "the primary is still above its reserve"
dd if=/dev/zero of=/srv/view/two.bin bs=1M count=4 status=none
on_branch /srv/slow/data two.bin
not_on_branch /srv/fast/data two.bin

echo "== 3. appending to a file that is on the primary keeps it there"
before=$(stat -c %s /srv/fast/data/one.bin)
dd if=/dev/zero of=/srv/view/one.bin bs=1M count=1 oflag=append conv=notrunc status=none
[ "$(stat -c %s /srv/fast/data/one.bin)" = "$((before + MIB))" ] || fail "the append did not land on the primary"
not_on_branch /srv/slow/data one.bin

echo "== 4. filling the primary mid-write returns ENOSPC and keeps the partial file"
size=$(stat -c %s /srv/fast/data/one.bin)
free=$(free_mib /srv/fast)
[ "$free" -ge 2 ] && [ "$free" -le 7 ] || fail "the primary has $free MiB free, want room for a first write and not for eight"
set +e
err=$(dd if=/dev/zero of=/srv/view/one.bin bs=1M count=8 oflag=append conv=notrunc 2>&1 >/dev/null)
rc=$?
set -e
echo "dd exited $rc: $err"
[ "$rc" -ne 0 ] || fail "the write succeeded although the branch could not hold it"
grep -q 'No space left on device' <<<"$err" || fail "the write did not fail with ENOSPC"
after=$(stat -c %s /srv/fast/data/one.bin)
[ "$after" -gt "$size" ] || fail "nothing of the failed write reached the primary"
[ "$after" -lt "$((size + 8 * MIB))" ] || fail "the whole write landed, so the branch was not full"
not_on_branch /srv/slow/data one.bin
umount /srv/view

echo
echo "== the same rule with one reserve for both tiers, mounted from /etc/fstab"
rm -f /srv/fast/filler /srv/fast/data/* /srv/slow/data/*
[ "$(free_mib /srv/fast)" -ge 60 ] || fail "the primary did not come back to empty"
sed -i '/fuse.mergerfs/d' /etc/fstab
# No DISKYARD_PLACEMENT_VERSION: what mergerfs reports for itself is enough here.
DISKYARD_PLACEMENT_ID=trial2 DISKYARD_PLACEMENT_RESERVE_SECONDARY=$RES_PRIMARY \
	/opt/placement.test -test.run '^TestPlacementViewSpec$' | tee /tmp/spec2
grep -q "minfreespace=$RES_PRIMARY" /tmp/spec2 || fail "one floor for every branch is not a global minfreespace"
! grep -q '=RW,' /tmp/spec2 || fail "per-branch floors are used where one global floor would do"
sed -n 's/^FSTAB //p' /tmp/spec2 >> /etc/fstab
mount /srv/view
dd if=/dev/zero of=/srv/view/three.bin bs=1M count=8 status=none
on_branch /srv/fast/data three.bin
not_on_branch /srv/slow/data three.bin
umount /srv/view

echo
echo "OK: mergerfs $pkgver (${pkgver%%-*}) behaved as the generated mount describes"
EOF
