#!/usr/bin/env bash
# The exclusive-access gate (internal/driver/placement_gate.go) on a whole
# real machine: a mergerfs view over two ext4 filesystems, mounted by systemd
# from its fstab line; a real Samba share and NFS v4.2 export of it; a local
# process, a CIFS client and an NFS client each holding a file open and
# writing. The Go test (internal/driver/placement_gate_realtools_test.go)
# drives the gate; this script prepares the machine and puts it back. Then
# TestRealScheduledClosingMove (placement_move_window_realtools_test.go)
# runs a scheduled move that closes the folder through that gate, on the
# same mounted view, shares and clients: it moves a file, the clients read
# it at the same path with the same sha256, and with an SMB client holding
# a file open the run ends skipped with the share still served. Last,
# TestRealPlacementGatePool (placement_gate_pool_realtools_test.go) mounts a
# mergerfs pool over both whole disks, shares and exports it, and binds it
# into a private mount namespace: a file open through it keeps the window
# shut, a held window shows the folder empty and read-only through every way
# into the pool while its other folders work, a real move runs, and after a
# kill -9 the next start takes the covers off.
#
# Build on the workstation and run in the shared test VM:
#
#   go test -c -tags realtools -o bin/placement-gate.test ./internal/driver
#   mkdir -p .dev/gate-run && cp bin/placement-gate.test test/placement_gate_realtools.sh .dev/gate-run/
#   .dev/swarm/testvm run dygate .dev/gate-run bash placement_gate_realtools.sh
#
# It uses the spare disks DYAGENT1 and DYAGENT2 and wipes them afterwards,
# appends one include line to smb.conf (restored from a copy), writes
# /etc/samba/dygate.conf and /etc/exports.d/dygate.exports (removed), starts
# smbd and nfs-server (stopped again unless they were running) and adds one
# fstab line (removed). The CIFS client is mounted with closetimeo=0: with
# the default deferred close, smbd keeps a closed file's leased handle open
# and the gate (correctly) refuses the window.
#
# The gate and pool tests also have an NFS client read, or write, and close a
# file just before the window, through the rule's export and through the
# pool's, trying new files for up to 90 s until nfsd has kept the client a
# delegation, and fail if it never does: the window recalls the delegation
# and opens at the first attempt, and the delegation is gone while it is
# held. The scheduled-move test moves such a file at the first run (the run
# recalls it before deciding what is idle). The pool test gives the pool's
# network clients up to 90 s to show the folder again after a window, and
# logs how long they took: an NFS client that looked up a file while the
# folder was closed caches that it is missing until it next checks the
# folder's attributes, which the window changes when it ends.
#
# Both also run five rounds in which an NFS client (of the rule's export, and
# of the pool's) lists the folder and a subfolder and looks a file up in
# each just before the window, and keeps doing so while it closes and for 2 s
# after it is held. After the release both files must be listed and readable
# again within 90 s with nothing in the folder changed; how long each took is
# logged. The rule's export is withdrawn once the drain is over, so its
# client sees the closed folder only until then.
#
# Last run (2026-12-16, kernel 6.12.121, mergerfs 2.40.2, Samba 4.22.11,
# nfs-utils 2.8.3): every group passes on ext4 and on Btrfs. After a closing
# run an SMB client's first open fails once with "remote address changed"
# while it reconnects; the next succeeds. An NFS client that looked while the
# folder was closed shows it again within about 30 s.
set -euo pipefail
cd "$(dirname "$0")"
BIN=./placement-gate.test
[ -x "$BIN" ] || { echo "copy placement-gate.test next to this script" >&2; exit 2; }
for t in mergerfs smbd exportfs mount.cifs smbclient unshare nsenter findmnt; do command -v $t >/dev/null || { echo "$t is missing" >&2; exit 2; }; done

DISKS=()
for serial in DYAGENT1 DYAGENT2; do
	path=$(lsblk -dno PATH,SERIAL | awk -v s="$serial" '$2==s {print $1}')
	[ -n "$path" ] || { echo "no spare disk $serial" >&2; exit 2; }
	[ -z "$(lsblk -nro MOUNTPOINTS "$path" | tr -d '[:space:]')" ] || { echo "$path is mounted" >&2; exit 2; }
	DISKS+=("$path")
done
STATE=/var/lib/dygate-state
UNIT='srv-dygate\x2dview.mount'
smb_was=$(systemctl is-active smbd || true)
nfs_was=$(systemctl is-active nfs-server || true)
cp /etc/samba/smb.conf /root/smb.conf.dygate

cleanup() {
	set +e
	pkill -f placement-gate.test
	pkill -xf 'sleep 3601' # the namespace that stands in for a container
	sleep 1
	for m in /mnt/dygate-cifs /mnt/dygate-nfs /mnt/dygate-alias /mnt/dygate-pool-cifs /mnt/dygate-pool-nfs; do umount "$m" 2>/dev/null; rmdir "$m" 2>/dev/null; done
	# Covers a window left on the folders, then the pools over the disks.
	for d in /mnt/dygate1/imports /mnt/dygate2/imports; do while mountpoint -q "$d"; do umount -l "$d" || break; done; done
	for m in /mnt/dygate-whole /mnt/dygate-pool; do umount "$m" 2>/dev/null || umount -l "$m" 2>/dev/null; rmdir "$m" 2>/dev/null; done
	rmdir /run/dygate-ctr 2>/dev/null
	rm -f /etc/samba/dygate.conf /etc/exports.d/dygate.exports
	exportfs -ra 2>/dev/null
	cp /root/smb.conf.dygate /etc/samba/smb.conf && rm -f /root/smb.conf.dygate
	[ "$smb_was" = active ] || systemctl stop smbd nmbd 2>/dev/null
	[ "$nfs_was" = active ] || systemctl stop nfs-server 2>/dev/null
	systemctl stop "$UNIT" 2>/dev/null
	sed -i '/placement-dygate1/d' /etc/fstab
	systemctl daemon-reload
	rmdir /srv/dygate-view 2>/dev/null
	rm -rf "$STATE"
	for i in 1 2; do umount "/mnt/dygate$i" 2>/dev/null; rmdir "/mnt/dygate$i" 2>/dev/null; done
	for d in "${DISKS[@]}"; do wipefs -a "$d" >/dev/null 2>&1; done
	echo "== left behind (expect nothing):"
	findmnt -rn | grep dygate; grep dygate /etc/fstab /etc/samba/smb.conf; exportfs -s | grep dygate; ls -d "$STATE" 2>/dev/null
	true
}
trap cleanup EXIT

for i in 1 2; do
	case ${DYGATE_FS:-ext4} in
	btrfs) mkfs.btrfs -q -f -L "dygate$i" "${DISKS[$((i - 1))]}" ;;
	*) mkfs.ext4 -q -F -L "dygate$i" "${DISKS[$((i - 1))]}" ;;
	esac
	mkdir -p "/mnt/dygate$i"
	mount -L "dygate$i" "/mnt/dygate$i"
	mkdir -p "/mnt/dygate$i/imports"
done
mkdir -p /etc/exports.d "$STATE"
chmod 700 "$STATE"
printf '\n[global]\n   include = /etc/samba/dygate.conf\n' >>/etc/samba/smb.conf
touch /etc/samba/dygate.conf
systemctl start smbd nfs-server
echo "kernel $(uname -r); $(dpkg-query -W -f='mergerfs ${Version}, ' mergerfs)$(dpkg-query -W -f='samba ${Version}, ' samba)$(dpkg-query -W -f='nfs-kernel-server ${Version}' nfs-kernel-server); nfsd versions: $(cat /proc/fs/nfsd/versions)"

# The pool test runs on its own, last, so that NFS state the gate tests leave
# behind does not decide its outcome. Every group runs even when an earlier
# one failed; the script then exits nonzero.
export DYGATE_PRIMARY=/mnt/dygate1/imports DYGATE_SECONDARY=/mnt/dygate2/imports DYGATE_STATE=$STATE
failed=()
group() {
	"$BIN" -test.run "$1" -test.v -test.timeout 25m || failed+=("$1")
}
if [ -n "${DYGATE_TESTS:-}" ]; then
	group "$DYGATE_TESTS"
else
	group '^(TestRealPlacementGate|TestRealScheduledClosingMove)$'
	group '^TestRealPlacementGatePool$'
fi
echo "== audit log"
cut -c1-240 "$STATE/placement-gate-audit.log" || true
if [ ${#failed[@]} -gt 0 ]; then
	echo "== failed: ${failed[*]}" >&2
	exit 1
fi
echo "== every group passed"
