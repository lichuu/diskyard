#!/bin/sh
# Restoring from a real Btrfs snapshot with each distribution's own cp: a
# loop-mounted Btrfs in a throwaway PRIVILEGED container per distribution
# (privileged for the loop device, the mount and security.* attributes).
# Proves that a file comes back sharing its blocks with the snapshot
# (reflink), that owner, mode, times, user.DOSATTRIB and security.NTACL are
# kept, that links stay links, the refusals, and that without
# CAP_SYS_ADMIN the restore fails rather than drop the Windows ACL.
#
# It borrows one of the host's loop devices for the length of each run and
# gives it back. Not part of "make check"; run it by hand:
#
#   ./test/restore-btrfs.sh [debian:trixie ubuntu:24.04 archlinux]
set -eu
cd "$(dirname "$0")/.."
mkdir -p .dev/gocache

docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache \
	-e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$PWD":/src -w /src golang:1-bookworm \
	go test -c -tags integration -o .dev/integration.test ./test

# Run inside the container. A loop device node may be missing from a
# container's /dev, so it is made from the number the kernel hands out.
inside='
set -eu
truncate -s 512M /btr.img
mkfs.btrfs -q /btr.img
d=$(losetup -f)
[ -e "$d" ] || mknod "$d" b 7 "${d#/dev/loop}"
losetup "$d" /btr.img
trap "umount /mnt/btr 2>/dev/null; losetup -d $d" EXIT
mkdir -p /mnt/btr
mount "$d" /mnt/btr
cp --version | head -1
DISKYARD_INTEGRATION_BTRFS=/mnt/btr integration.test -test.v -test.run "^TestRestoreBtrfs$"
DISKYARD_INTEGRATION_NO_SYS_ADMIN=/mnt/btr/archive setpriv --inh-caps -sys_admin --bounding-set -sys_admin \
	integration.test -test.v -test.run "^TestRestoreWithoutSysAdmin$"
'
apt_install='apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends btrfs-progs util-linux >/dev/null'
pacman_install='pacman -Sy --noconfirm --needed btrfs-progs util-linux >/dev/null'

[ $# -gt 0 ] || set -- debian:trixie ubuntu:24.04 archlinux
for image in "$@"; do
	case "$image" in
	archlinux) install=$pacman_install ;;
	*) install=$apt_install ;;
	esac
	echo "=== $image"
	docker run --rm --privileged \
		-v "$PWD/.dev/integration.test:/usr/local/bin/integration.test:ro" "$image" \
		sh -c "$install && $inside"
done
echo "=== Btrfs restore passed on: $*"
