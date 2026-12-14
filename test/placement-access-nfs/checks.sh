#!/usr/bin/env bash
# checks.sh — runs as root inside a fresh, throwaway Debian 13 VM
# (only the coordinator runs it there, per .dev/swarm/RULES.md). It
# exercises the NFS half of internal/driver/placement_access.go
# (scanNFS) against a real kernel NFS server and prints PASS/FAIL per
# case. Exit code is non-zero if any case failed.
#
# It changes the machine it runs on: it installs nfs-kernel-server and
# mergerfs, publishes runtime NFS exports with exportfs, mounts them
# and writes test files under /srv/nfs. Never run it on a host you
# want to keep.
#
# Invocation inside the VM:
#   bash checks.sh /path/to/placement-access
# The binary is the one built from test/placement-access/main.go:
#   CGO_ENABLED=0 go build -o placement-access ./test/placement-access
# The client is the same host mounting its own export over loopback;
# if a future kernel cannot mount its own export reliably, the
# server-side and mount-side steps below separate cleanly enough to
# run two VMs, passing the mount addresses in.
set -u
export LC_ALL=C
BIN=${1:?usage: bash checks.sh /path/to/placement-access}
[ -x "$BIN" ] || { echo "not executable: $BIN" >&2; exit 2; }

pass=0
fail=0
ok() { pass=$((pass + 1)); echo "ok    $*"; }
bad() {
  fail=$((fail + 1))
  echo "FAIL  $*"
}
note() { echo "note  $*" }

BASE=/srv/nfs
EXP=$BASE/exported
SYN=$BASE/syncdir
ASY=$BASE/asyncdir
VIEWDIR=$BASE/viewdir
M4=/mnt/v4
M3=/mnt/v3
VIEW=/srv/view

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null
apt-get install -y -qq --no-install-recommends nfs-kernel-server mergerfs nfs-common >/dev/null
mkdir -p "$EXP" "$SYN" "$ASY" "$VIEWDIR" "$M4" "$M3" "$VIEW"
echo seed >"$EXP/seed.txt"
systemctl enable --now nfs-server >/dev/null 2>&1 || systemctl start nfs-server

echo "kernel: $(uname -r)"
echo "nfs-utils: nfs-kernel-server $(dpkg-query -W -f='${Version}' nfs-kernel-server 2>/dev/null), nfs-common $(dpkg-query -W -f='${Version}' nfs-common 2>/dev/null)"
echo "nfsd versions: $(tr '\n' ' ' </proc/fs/nfsd/versions 2>/dev/null)"
exportfs -o rw,sync,no_subtree_check "$EXP" 2>/dev/null
note "/proc/fs/nfsd/clients layout (empty until a v4 client connects):"
ls -laR /proc/fs/nfsd/clients 2>/dev/null | head -30 | sed 's/^/      | /'

# client_states: open/lock/delegation state lines held by all clients.
client_states() {
	cat /proc/fs/nfsd/clients/*/states 2>/dev/null | grep -c '^- ' || true
}

wait_states_gone() {
	local i
	for i in $(seq 60); do
		[ "$(client_states)" -eq 0 ] && return 0
		sleep 2
	done
	return 1
}

# run_case NAME WANT_NFS_STATUS [placement-access args...]
# PASS requires the wanted NFS category verdict and exit 0 (every
# -assert pattern matched a reported item).
run_case() {
	local name=$1 want=$2 reason
	shift 2
	local log=/tmp/out-$name.txt got rc
	"$BIN" -json "$@" >"$log" 2>&1
	rc=$?
	got=$(sed -n 's/^nfs=\([a-z_]*\).*/\1/p' "$log" | head -1)
	reason=$(grep -o 'reason="[^"]*"' "$log" | head -1)
	if [ "$rc" -eq 0 ] && [ "$got" = "$want" ]; then
		ok "$name: nfs=$got $reason"
	else
		bad "$name: got nfs=${got:-?} rc=$rc (want $want)"
		sed 's/^/      | /' "$log"
	fi
}

# Case 1: published export, no client connected. The export must be
# reported and the verdict must never be clear: an active
# NFSv3-capable export cannot prove anyone stopped writing.
run_case exported-no-client unknown -dirs "$EXP" -assert "nfs_export,$EXP"

# Case 2: an idle NFSv4.2 mount holds no open state on the server;
# with the export still published the verdict is still not clear.
if mount -t nfs -o vers=4.2 127.0.0.1:"$EXP" "$M4"; then
	note "idle v4.2 mount: client state lines on the server = $(client_states)"
	run_case v4-idle unknown -dirs "$EXP" -assert "nfs_export,$EXP"

	# Case 3: the v4.2 client holds one file open. exec keeps the
	# open fd owned by the PID we can kill.
	(exec 3<>"$M4/held.bin"; printf x >&3; exec sleep 900) &
	holdpid=$!
	sleep 2
	note "after one open file:"
	cat /proc/fs/nfsd/clients/*/info 2>/dev/null | head -6 | sed 's/^/      info | /'
	cat /proc/fs/nfsd/clients/*/states 2>/dev/null | sed 's/^/      states | /'
	run_case v4-open in_use -dirs "$EXP" \
		-assert "nfs_client,127.0.0.1" -assert "open/lock/delegation state"

	# Case 4: that client is writing.
	(exec 4<>"$M4/writing.bin"; while :; do printf 'x%.0s' {1..4096} >&4; sleep 0.2 4>&-; done) &
	writepid=$!
	sleep 2
	run_case v4-writing in_use -dirs "$EXP" -assert "nfs_client,127.0.0.1"

	kill "$holdpid" "$writepid" 2>/dev/null
	wait_states_gone || note "state still held after closing the files"
else
	bad "could not mount its own export over NFSv4.2 (overload a second VM with this step)"
fi

# Case 5: an NFSv3 client mounted and writing. NFSv3 keeps no open
# state on the server, so this must be "cannot tell", never "clear".
if mount -t nfs -o vers=3,nolock 127.0.0.1:"$EXP" "$M3"; then
	(exec 5<>"$M3/writing-v3.bin"; while :; do printf 'y%.0s' {1..4096} >&5; sleep 0.2 5>&-; done) &
	v3pid=$!
	sleep 2
	note "while the v3 client writes: client state lines = $(client_states)"
	run_case v3-writing unknown -dirs "$EXP" -assert "nfs_export,$EXP"
	if grep -q '"nfs_client"' "/tmp/out-v3-writing.txt"; then
		note "the v3 writer appeared as an nfs_client item (not expected Linux behaviour)"
	else
		note "the v3 writer is invisible as client state, as expected for NFSv3"
	fi
	kill "$v3pid" 2>/dev/null
	umount "$M3" 2>/dev/null || umount -l "$M3"
else
	bad "could not mount over NFSv3"
fi

# Case 6: the export is withdrawn with `exportfs -u` while the v4
# client still holds state. The state survives the withdrawal, so the
# directories are not proven quiet.
if mountpoint -q "$M4"; then
	(exec 3<>"$M4/held2.bin"; printf x >&3; exec sleep 900) &
	holdpid=$!
	sleep 2
	exportfs -u "$EXP"
	if exportfs -s 2>/dev/null | grep -q "^$EXP"; then
		note "export still present in exportfs -s after -u"
	else
		note "export gone from exportfs -s and the kernel table; state lines still held = $(client_states)"
	fi
	run_case withdrawn-export-with-state in_use -dirs "$EXP" -assert "nfs_client,127.0.0.1"
	if grep -q '"nfs_export"' "/tmp/out-withdrawn-export-with-state.txt"; then
		note "an nfs_export item was still reported after exportfs -u"
	fi

	# Case 7: the state is gone and the export is gone, but nfsd is
	# still running. Nothing can reach the directories now: clear.
	kill "$holdpid" 2>/dev/null
	umount "$M4" 2>/dev/null || umount -l "$M4"
	if wait_states_gone; then
		note "nfs-server unit still $(systemctl is-active nfs-server 2>/dev/null); no exports, no state"
		run_case withdrawn-state-gone clear -dirs "$EXP"
	else
		bad "client state never cleared after umount; cannot test the clear case"
	fi
else
	bad "the v4 mount was not available for the exportfs -u case"
fi

# Case 8: sync and async exports are both published exports and both
# must be reported; the verdict does not depend on the sync mode.
exportfs -o rw,sync,no_subtree_check "$SYN" 2>/dev/null
exportfs -o rw,async,no_subtree_check "$ASY" 2>/dev/null
run_case sync-export unknown -dirs "$SYN" -assert "nfs_export,$SYN,sync"
run_case async-export unknown -dirs "$ASY" -assert "nfs_export,$ASY,async"
exportfs -ua

# Case 9: the directory is not exported directly; a mergerfs view
# over it is. The export of the view path must be attributed to the
# directory through the view.
if mount -t fuse.mergerfs "$BASE:/var/tmp" "$VIEW"; then
	exportfs -o rw,sync,no_subtree_check "$VIEW/viewdir" 2>/dev/null
	run_case export-through-view unknown -dirs "$VIEWDIR" \
		-assert "nfs_export,$VIEW/viewdir" -assert "mergerfs_view,$VIEW"
	exportfs -u "$VIEW/viewdir" 2>/dev/null
	umount "$VIEW" 2>/dev/null || umount -l "$VIEW"
else
	bad "could not mount a mergerfs view over $BASE"
fi

# Case 10: every export removed with nfsd still running → clear.
# Then nfsd stopped → clear.
run_case all-removed-nfsd-running clear -dirs "$EXP"
systemctl stop nfs-server
run_case nfsd-stopped clear -dirs "$EXP"

echo
echo "pass=$pass fail=$fail"
[ "$fail" -eq 0 ]
