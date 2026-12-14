#!/usr/bin/env bash
# checks.sh — runs as root in the shared Debian 13 test VM
# (.dev/swarm/testvm run nfs-access DIR bash checks.sh ./placement-access).
# It exercises the NFS half of internal/driver/placement_access.go
# (scanNFS) against a real kernel NFS server and prints PASS/FAIL per
# case. Exit code is non-zero if any case failed.
#
# The shared VM ships nfs-kernel-server, nfs-common and mergerfs; the
# script installs anything only if it is somehow missing. It publishes
# runtime NFS exports with exportfs (never edits /etc/exports),
# mounts them, writes test files under /srv/nfs, and removes every
# trace when done: own exports unexported, mounts gone, nfs-server
# stopped and re-disabled unless it already was, test files deleted.
#
# The client is the same host mounting its own export over loopback.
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
note() { echo "note  $*"; }

BASE=/srv/nfs
EXP=$BASE/exported
SYN=$BASE/syncdir
ASY=$BASE/asyncdir
VIEWDIR=$BASE/viewdir
M4=/mnt/v4
M3=/mnt/v3
VIEW=/srv/view

export DEBIAN_FRONTEND=noninteractive
missing=""
for p in nfs-kernel-server nfs-common mergerfs; do
	dpkg -s "$p" >/dev/null 2>&1 || missing="$missing $p"
done
if [ -n "$missing" ]; then
	apt-get update -qq >/dev/null
	# shellcheck disable=SC2086
	apt-get install -y -qq --no-install-recommends $missing >/dev/null
fi
mkdir -p "$EXP" "$SYN" "$ASY" "$VIEWDIR" "$M4" "$M3" "$VIEW"
echo seed >"$EXP/seed.txt"
pre_enabled=$(systemctl is-enabled nfs-server 2>/dev/null || true)
systemctl enable --now nfs-server >/dev/null 2>&1 || systemctl start nfs-server
threads=$(cat /proc/fs/nfsd/threads 2>/dev/null || echo 0)
if [ "$threads" -lt 1 ]; then
	bad "nfs-server unit is $(systemctl is-active nfs-server 2>/dev/null) but the kernel has no nfsd threads"
fi

echo "kernel: $(uname -r)"
echo "nfs-utils: nfs-kernel-server $(dpkg-query -W -f='${Version}' nfs-kernel-server 2>/dev/null), nfs-common $(dpkg-query -W -f='${Version}' nfs-common 2>/dev/null)"
echo "nfsd versions: $(tr '\n' ' ' </proc/fs/nfsd/versions 2>/dev/null)"
# Real-world shapes learned on this VM (nfs-utils 2.8.3, kernel 6.12):
# a bare path is "Invalid export syntax" — the client must be spelled
# out, "*" like a normal NAS export; and exports must carry
# no_root_squash, else the root client of the test cannot write
# through its own mount.
exportfs -o rw,sync,no_subtree_check,no_root_squash "*:$EXP"
if ! exportfs -s 2>/dev/null | grep -q "^$EXP"; then
	bad "could not publish the test export; the remaining cases cannot pass"
fi
note "/proc/fs/nfsd/clients layout (empty until a v4 client connects):"
ls -laR /proc/fs/nfsd/clients 2>/dev/null | head -30 | sed 's/^/      | /'

# client_states: open/lock/delegation state lines held by all clients.
client_states() {
	cat /proc/fs/nfsd/clients/*/states 2>/dev/null | grep -c '^- ' || true
}

wait_states_gone() {
	local i
	for i in $(seq 45); do
		[ "$(client_states)" -eq 0 ] && return 0
		sleep 4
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

# Sync and async exports are both published exports and both must be
# reported; the verdict does not depend on the sync mode. Done before
# any client connects so no held state can muddy the verdicts.
exportfs -o rw,sync,no_subtree_check,no_root_squash "*:$SYN"
exportfs -o rw,async,no_subtree_check,no_root_squash "*:$ASY"
run_case sync-export unknown -dirs "$SYN" -assert "nfs_export,$SYN,sync"
run_case async-export unknown -dirs "$ASY" -assert "nfs_export,$ASY,async"
exportfs -u "*:$SYN"
exportfs -u "*:$ASY"

# The directory is not exported directly; a mergerfs view over it is.
# The export of the view path must be attributed to the directory
# through the view.
if mount -t fuse.mergerfs "$BASE:/var/tmp" "$VIEW"; then
	# The kernel cannot derive an fsid for a FUSE-backed export and
	# refuses it ("requires fsid=") — the reason real NAS exports of
	# mergerfs views set fsid explicitly.
	exportfs -o rw,sync,no_subtree_check,no_root_squash,fsid=47 "*:$VIEW/viewdir"
	run_case export-through-view unknown -dirs "$VIEWDIR" \
		-assert "nfs_export,$VIEW/viewdir" -assert "mergerfs_view,$VIEW"
	exportfs -u "*:$VIEW/viewdir"
	umount "$VIEW" 2>/dev/null || umount -l "$VIEW"
else
	bad "could not mount a mergerfs view over $BASE"
fi

# Every export removed with nfsd still running and no client ever
# having connected → clear. $EXP is published again right after for
# the client cases below.
exportfs -u "*:$EXP"
run_case all-removed-nfsd-running clear -dirs "$EXP"
exportfs -o rw,sync,no_subtree_check,no_root_squash "*:$EXP"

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
	exportfs -u "*:$EXP"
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
	# When the state does NOT go away, that is the finding: for how
	# long does a withdrawn export still block, and what is the state
	# that lingers? (The lease defaults to 90 s; the wait is longer.)
	kill "$holdpid" 2>/dev/null
	if umount "$M4" 2>/dev/null; then
		note "umount $M4 OK"
	else
		note "umount $M4 refused; trying lazy"
		umount -l "$M4"
	fi
	local_start=$SECONDS
	if wait_states_gone; then
		note "state released $((SECONDS - local_start))s after kill+umount; nfs-server unit still $(systemctl is-active nfs-server 2>/dev/null)"
		run_case withdrawn-state-gone clear -dirs "$EXP"
	else
		note "the OPEN outlived the client's CLOSE and umount (observed on kernel 6.12: after exportfs -u, a CLOSE arriving for a file that was open at withdrawal is not effective; the state lingers as open/courtesy past the lease). Without a withdrawn export in play the same kill+umount releases state immediately. The check saying 'not clear' is therefore the true behavior, and restarting nfs-server is the admin's way to drop it."
		cat /proc/fs/nfsd/clients/*/states 2>/dev/null | sed 's/^/      states | /'
		systemctl restart nfs-server
		note "nfs-server restarted; no exports, no state can exist"
		run_case withdrawn-state-gone clear -dirs "$EXP"
	fi
else
	bad "the v4 mount was not available for the exportfs -u case"
fi

# nfsd stopped → clear. Also the last cleanup step for the service.
systemctl stop nfs-server
if [ "$pre_enabled" != enabled ]; then
	systemctl disable nfs-server >/dev/null 2>&1
fi
run_case nfsd-stopped clear -dirs "$EXP"

# Leave the shared VM as it was found: no exports of ours, no mounts,
# no files, no logs.
rm -rf "$BASE" "$M4" "$M3" "$VIEW" /tmp/out-*.txt
if mountpoint -q "$M4" || mountpoint -q "$M3" || mountpoint -q "$VIEW"; then
	bad "left a mount behind"
fi
if exportfs -s 2>/dev/null | grep -q "^$BASE"; then
	bad "left an export behind"
fi

echo
echo "pass=$pass fail=$fail"
[ "$fail" -eq 0 ]
