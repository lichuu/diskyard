#!/usr/bin/env bash
# Runs as root in the shared Debian 13 test VM (never on a workstation:
# it makes a loop device, mounts filesystems, starts Samba and the NFS
# server). ../run builds the validator and brings it here with testvm.
#
# The checked directory is a Btrfs subvolume on a throwaway loop image,
# so device numbers differ per subvolume and from the filesystem's own.
# Every way a file can be held is built for real and must be reported,
# and the look-alikes that are not under the directory must not be:
# a file on a second subvolume, a file reached through a bind of that
# second subvolume. With placement-access-broken present (a build whose
# mount-root step says "outside" for every mount) the bind and namespace
# cases must fail, proving they test that step. Everything is taken
# down again and the directory must then be exclusive.
set -euo pipefail
[ "$(id -u)" = 0 ] || { echo "needs root: run it through ../run (testvm)" >&2; exit 2; }
HERE=$PWD
BIN=$HERE/placement-access
B=/mnt/dyacc
IMG=/var/tmp/dyacc.img
SMBCONF_BACKUP=/var/tmp/dyacc-smb.conf.orig
PIDS=()
fail() { echo "FAIL: $*" >&2; exit 1; }

cleanup() {
	set +e
	smbcontrol smbd shutdown 2>/dev/null
	for p in "${PIDS[@]}"; do kill -CONT "$p" 2>/dev/null; kill -9 "$p" 2>/dev/null; done
	wait 2>/dev/null
	if [ "${EXPORTED:-0}" = 1 ]; then
		umount -f -l $B/nfsview 2>/dev/null
		exportfs -u '*:'$B/import 2>/dev/null
		[ "${NFS_WAS_ACTIVE:-1}" = 0 ] && systemctl stop nfs-server 2>/dev/null
	fi
	swapoff $B/import/sw/swapfile 2>/dev/null
	[ -n "${LOOP2:-}" ] && losetup -d "$LOOP2"
	for m in $B/view /srv/dyacc-bind /srv/dyacc-deepbind /srv/dyacc-otherbind $B/import/sub/tmp $B/second $B/import $B/fsroot; do
		mountpoint -q "$m" && umount -l "$m"
	done
	[ -n "${LOOP:-}" ] && losetup -d "$LOOP"
	[ -f "$SMBCONF_BACKUP" ] && mv "$SMBCONF_BACKUP" /etc/samba/smb.conf
	pdbedit -x dyaccuser >/dev/null 2>&1
	userdel dyaccuser 2>/dev/null
	rm -f "$IMG" /tmp/dyacc-report.json
	rm -rf $B /srv/dyacc-bind /srv/dyacc-deepbind /srv/dyacc-otherbind /tmp/dyacc-ns
	cd /
	rm -rf "$HERE"
}
trap cleanup EXIT

echo "== a Btrfs filesystem with the checked directory as a subvolume"
truncate -s 1G "$IMG"
mkfs.btrfs -q -f "$IMG"
LOOP=$(losetup -f --show "$IMG")
mkdir -p $B/fsroot $B/import $B/second $B/view $B/other $B/nfsview /srv/dyacc-bind /srv/dyacc-deepbind /srv/dyacc-otherbind
mount "$LOOP" $B/fsroot
btrfs -q subvolume create $B/fsroot/import
btrfs -q subvolume create $B/fsroot/second
mount -o subvol=/import "$LOOP" $B/import
mount -o subvol=/second "$LOOP" $B/second
mkdir -p $B/import/sub/tmp $B/import/sub/deep $B/import/wd
btrfs -q subvolume create $B/import/nested
for f in data.bin gone.bin sub/deep/nested.bin sub/deep/viabind.bin sub/deep/nsgone.bin nested/in-nested.bin; do
	echo x >$B/import/$f
done
echo x >$B/second/other.bin
cp /bin/sleep $B/import/hold
cp /bin/sleep $B/import/hold-gone
[ "$(stat -c %d $B/import)" != "$(stat -c %d $B/import/nested)" ] || fail "the nested subvolume shares a device number"

hold() { "$@" & PIDS+=($!); }

# A stopped process with one file open and one open after unlink.
hold sh -c "exec 3< $B/import/data.bin 4< $B/import/gone.bin; rm $B/import/gone.bin; exec sleep 600"
STOPPED=${PIDS[-1]}
# A file in a subvolume nested under the target: its own device number.
hold sh -c "exec 3< $B/import/nested/in-nested.bin; exec sleep 600"
# Running from under the directory maps the file; one is unlinked while running.
hold $B/import/hold 600
hold $B/import/hold-gone 600
# A filesystem mounted under the directory holds files there too.
mount -t tmpfs -o size=8M tmpfs $B/import/sub/tmp
echo x >$B/import/sub/tmp/live.bin
hold sh -c "exec 3< $B/import/sub/tmp/live.bin; exec sleep 600"
# A bind of a subdirectory: the path the holder sees never passes the target.
mount --bind $B/import/sub /srv/dyacc-deepbind
hold sh -c "exec 3< /srv/dyacc-deepbind/deep/viabind.bin; cd /srv/dyacc-deepbind/deep; exec sleep 600"
# Another mount namespace that reaches the directory through a bind only
# it has: an open file, a working directory and an unlinked file.
mkdir -p /tmp/dyacc-ns
hold unshare -m sh -c "mount --make-rprivate /; mount --bind $B/import/sub /tmp/dyacc-ns;
	exec 5< /tmp/dyacc-ns/deep/nested.bin 6< /tmp/dyacc-ns/deep/nsgone.bin; rm /tmp/dyacc-ns/deep/nsgone.bin
	cd /tmp/dyacc-ns/deep; exec sleep 600"
# Look-alikes that are not under the directory: the second subvolume of
# the same filesystem, directly and through a bind.
mount --bind $B/second /srv/dyacc-otherbind
hold sh -c "exec 3< $B/second/other.bin 4< /srv/dyacc-otherbind/other.bin; cd /srv/dyacc-otherbind; exec sleep 600"
sleep 1
kill -STOP "$STOPPED"

mount --bind $B/import /srv/dyacc-bind
mergerfs $B/import:$B/other $B/view
truncate -s 8M $B/import/loop.img
LOOP2=$(losetup -f --show $B/import/loop.img)

useradd -M dyaccuser
printf 'pw\npw\n' | smbpasswd -s -a dyaccuser >/dev/null
cp /etc/samba/smb.conf "$SMBCONF_BACKUP"
cat >>/etc/samba/smb.conf <<CONF
[dyaccimport]
   path = $B/import
   writeable = yes
   valid users = dyaccuser
[dyaccview]
   path = $B/view
   writeable = yes
   valid users = dyaccuser
CONF
smbd -D
hold sh -c "(printf 'open data.bin r\n'; sleep 600) | smbclient //localhost/dyaccimport -U dyaccuser%pw >/dev/null 2>&1"
hold sh -c "sleep 600 | smbclient //localhost/dyaccview -U dyaccuser%pw >/dev/null 2>&1"
for _ in $(seq 40); do [ "$(smbstatus -j 2>/dev/null | grep -c '"service"')" -ge 2 ] && break; sleep 0.5; done

NFS_WAS_ACTIVE=1
systemctl is-active -q nfs-server || NFS_WAS_ACTIVE=0
EXPORTED=1
systemctl start nfs-server
exportfs -o rw,sync,no_subtree_check,no_root_squash,fsid=4711 '*:'$B/import
NFS=0
if timeout 60 mount -t nfs4 localhost:$B/import $B/nfsview; then
	hold sh -c "exec 5>> $B/nfsview/nfs-writer.bin; echo x >&5; exec sleep 600"
	NFS=1
fi

SWAP=0
mkdir -p $B/import/sw && chattr +C $B/import/sw
if dd if=/dev/zero of=$B/import/sw/swapfile bs=1M count=64 status=none && chmod 600 $B/import/sw/swapfile &&
	mkswap $B/import/sw/swapfile >/dev/null && swapon $B/import/sw/swapfile; then
	SWAP=1
fi
sleep 1
echo "== exercised: nfs=$NFS swap=$SWAP"

PLACEMENT=(
	-assert "kind:process_open, $B/import/data.bin"
	-assert "kind:process_deleted, $B/import/gone.bin"
	-assert "kind:process_open, $B/import/nested/in-nested.bin"
	-assert "kind:process_map, $B/import/hold "
	-assert "kind:process_map, $B/import/hold-gone"
	-assert "kind:process_open, $B/import/sub/tmp/live.bin"
	-assert "kind:process_open, /srv/dyacc-deepbind/deep/viabind.bin, under $B/import"
	-assert "kind:process_cwd, /srv/dyacc-deepbind/deep, under $B/import"
	-assert "kind:process_open, /tmp/dyacc-ns/deep/nested.bin, under $B/import"
	-assert "kind:process_cwd, /tmp/dyacc-ns/deep, under $B/import"
	-assert "kind:process_deleted, /tmp/dyacc-ns/deep/nsgone.bin, under $B/import"
)
CHANNELS=(
	-assert "kind:bind_mount, mountpoint:/srv/dyacc-bind"
	-assert "kind:bind_mount, mountpoint:$B/fsroot" # the whole filesystem shows it as fsroot/import
	-assert "kind:bind_mount, mountpoint:/srv/dyacc-deepbind"
	-assert "kind:container_mount, mountpoint:/tmp/dyacc-ns"
	-assert "kind:mergerfs_view, mountpoint:$B/view"
	-assert "kind:loop_backed, $B/import/loop.img"
	-assert "kind:smb_session, share:dyaccimport"
	-assert "kind:smb_open_file, $B/import/data.bin"
	-assert "kind:smb_session, share:dyaccview"
)
[ "$SWAP" = 1 ] && CHANNELS+=(-assert "kind:swap_file, $B/import/sw/swapfile")
[ "$NFS" = 1 ] && CHANNELS+=(-assert "kind:nfs_export, $B/import" -assert "kind:nfs_client")

echo "== observing $B/import"
"$BIN" -stats -dirs $B/import "${PLACEMENT[@]}" "${CHANNELS[@]}"
"$BIN" -dirs $B/import -json >/tmp/dyacc-report.json
if grep -q 'other\.bin\|dyacc-otherbind' /tmp/dyacc-report.json; then
	fail "the second subvolume was reported: $(grep -o '[^"]*other[^"]*' /tmp/dyacc-report.json | sort -u | tr '\n' ' ')"
fi
grep -o '"notes":\[[^]]*\]' /tmp/dyacc-report.json || true

if [ -x "$HERE/placement-access-broken" ]; then
	echo "== a build whose mount-root step says outside must miss the bind and namespace cases"
	if "$HERE/placement-access-broken" -dirs $B/import "${PLACEMENT[@]}" >/tmp/dyacc-broken.txt; then
		cat /tmp/dyacc-broken.txt
		fail "the broken build passed: these cases do not test the mount-root step"
	fi
	grep MISSING /tmp/dyacc-broken.txt
	rm -f /tmp/dyacc-broken.txt
fi

echo "== the second subvolume, checked itself, sees its own holder and nothing of the first"
"$BIN" -dirs $B/second -assert "kind:process_open, /srv/dyacc-otherbind/other.bin" -assert "kind:process_cwd, /srv/dyacc-otherbind"

echo "== 200,000 files under the checked directory"
mkdir $B/import/bulk
(cd $B/import/bulk && seq -f 'f%06g' 1 200000 | xargs touch)
sync
echo 3 >/proc/sys/vm/drop_caches
"$BIN" -stats -dirs $B/import "${PLACEMENT[@]}"
[ -x "$HERE/placement-access-old" ] && { echo 3 >/proc/sys/vm/drop_caches; "$HERE/placement-access-old" -stats -dirs $B/import || true; }
rm -rf $B/import/bulk

echo "== taking everything down: the directory must become exclusive"
smbcontrol smbd shutdown 2>/dev/null || true
for p in "${PIDS[@]}"; do kill -CONT "$p" 2>/dev/null; kill -9 "$p" 2>/dev/null || true; done
wait 2>/dev/null || true
umount -f -l $B/nfsview 2>/dev/null || true
exportfs -u '*:'$B/import
[ "$NFS_WAS_ACTIVE" = 0 ] && systemctl stop nfs-server
EXPORTED=0
swapoff $B/import/sw/swapfile 2>/dev/null || true
losetup -d "$LOOP2"; LOOP2=
umount $B/view /srv/dyacc-bind /srv/dyacc-deepbind /srv/dyacc-otherbind $B/import/sub/tmp $B/fsroot
mv "$SMBCONF_BACKUP" /etc/samba/smb.conf
for _ in $(seq 40); do smbstatus -j 2>/dev/null | grep -q '"service"' || break; sleep 0.5; done
"$BIN" -dirs $B/import -want-exclusive
echo "== PASS"
