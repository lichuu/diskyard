#!/usr/bin/env bash
# Mounts an NFS export and an SMB share of this machine on a folder that
# Diskyard holds open: the mount must be listed and unmounted under the
# folder's own path, and land in that folder when the one above it is swapped
# for a link as mount starts. A restore over a folder with a mount in it must be
# refused. See internal/driver/held_mount_realtools_test.go.
#
# Run it as root in the shared test VM; the test binary is built on the
# workstation:
#
#   go test -c -tags realtools -o bin/held-mount.test ./internal/driver
#   .dev/swarm/testvm run heldmount . bash test/held_mount_realtools.sh
#
# A running smbd is stopped for the test and started again.
set -euo pipefail

BIN=bin/held-mount.test
[ "$(id -u)" -eq 0 ] || { echo "run it as root" >&2; exit 2; }
[ -x "$BIN" ] || { echo "build it on the workstation first: go test -c -tags realtools -o $BIN ./internal/driver" >&2; exit 2; }
for t in exportfs mount.nfs mount.cifs smbd mountpoint; do command -v $t >/dev/null || { echo "$t is missing" >&2; exit 2; }; done

dir=$(mktemp -d /var/tmp/dyheldmount.XXXXXX)
smbd_ran=""
cleanup() {
	set +e
	exportfs -u "127.0.0.1:$dir/export" 2>/dev/null
	[ ! -f "$dir/smbd.pid" ] || kill "$(cat "$dir/smbd.pid")"
	[ -z "$smbd_ran" ] || systemctl start smbd
	if grep -q "$dir" /proc/self/mounts; then echo "still mounted below $dir; left in place" >&2; else rm -r "$dir"; fi
}
trap cleanup EXIT

mkdir -p "$dir/export" "$dir/samba" "$dir/tmp"
chmod 755 "$dir" "$dir/export"
echo hello >"$dir/export/hello"
systemctl start nfs-server
exportfs -o rw,no_root_squash,insecure,no_subtree_check,fsid=7341 "127.0.0.1:$dir/export"

if systemctl is-active --quiet smbd; then smbd_ran=1; systemctl stop smbd; fi
cat >"$dir/smb.conf" <<CONF
[global]
  interfaces = 127.0.0.1
  bind interfaces only = yes
  map to guest = Bad User
  pid directory = $dir
  lock directory = $dir/samba
  state directory = $dir/samba
  cache directory = $dir/samba
  private dir = $dir/samba
  log file = $dir/samba/log
[held]
  path = $dir/export
  guest ok = yes
CONF
smbd -D -s "$dir/smb.conf"
for _ in $(seq 50); do (: </dev/tcp/127.0.0.1/445) 2>/dev/null && break; sleep 0.2; done

mount --version
TMPDIR="$dir/tmp" DISKYARD_MOUNT_SOURCES="nfs=127.0.0.1:$dir/export smb=//127.0.0.1/held" \
	"$BIN" -test.run '^TestReal(MountOnAHeldFolder|RestoreLeavesAFolderWithAMount)$' -test.v -test.timeout 5m
echo "OK: shares are mounted on the folder that was opened and listed under its own path; a folder with a mount in it is not swapped."
