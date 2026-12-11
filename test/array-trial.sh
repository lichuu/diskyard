#!/bin/sh
# A trial of diskyard on a SnapRAID and mergerfs array, on a real machine:
# three Btrfs data disks and two parity disks (each a GPT disk with one
# partition), pooled by mergerfs. It checks what the storage report says as
# root and inside the sandboxed service, shares a folder of the pool over
# SMB and NFS and a folder of one disk over NFS, syncs and scrubs through
# diskyard-maintenance@.service, then wipes a data disk and rebuilds it from
# parity by hand. Before any of that it mounts the data disks read-only with
# the block devices set read-only, shares one, and checks nothing was written
# to them: the way to look at disks another system still owns.
#
# Run as root on a FRESH throwaway VM with five empty extra disks whose
# serial numbers start with DYTRIAL (proxmox-trial.sh makes them), with the
# diskyard binary and the unit files next to this script; never on a machine
# you keep. It partitions and formats those disks.
#
#   DISKYARD_TRIAL_SCRIPT=array-trial.sh DISKYARD_TRIAL_DISKS=5 DISKYARD_TRIAL_MEMORY=2048 \
#   DISKYARD_TRIAL_PVE=root@host ./test/proxmox-trial.sh debian ubuntu
set -u
here=$(cd "$(dirname "$0")" && pwd)
fails=0 passes=0
ok() { echo "PASS  $1"; passes=$((passes + 1)); }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
skip() { echo "SKIP  $1"; }
check() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then ok "$name"; else bad "$name"; sed 's/^/      /' /tmp/trial.out | tail -14; fi
}
refuse() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then bad "$name (it succeeded)"; sed 's/^/      /' /tmp/trial.out | tail -6; else ok "$name"; fi
}
note() { sed 's/^/      /'; }

. /etc/os-release
echo "=== $PRETTY_NAME, kernel $(uname -r)"
case "$ID" in
debian | ubuntu)
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq >/dev/null
	apt-get install -y -qq --no-install-recommends samba smbclient nfs-kernel-server curl python3 btrfs-progs gdisk e2fsprogs snapraid mergerfs smartmontools attr acl >/dev/null
	apt-get install -y -qq --no-install-recommends samba-vfs-modules >/dev/null 2>&1 || true
	smb=smbd
	;;
*)
	skip "SnapRAID and mergerfs are packaged only on Debian and Ubuntu; nothing is built from source here"
	echo "=== $PRETTY_NAME: 0 passed, 0 failed"
	exit 0
	;;
esac
check "snapraid and mergerfs are installed" sh -c 'snapraid --version && mergerfs --version'
echo "=== $(snapraid --version | head -1), $(mergerfs --version 2>&1 | head -1), $(btrfs --version | head -1)"
modprobe btrfs 2>/dev/null; modprobe fuse 2>/dev/null

# --- the disks
set -- $(lsblk -dn -o NAME,SERIAL | awk '$2 ~ /^DYTRIAL/ {print $2, $1}' | sort | awk '{print $2}')
[ $# -eq 5 ] || { bad "five extra disks with DYTRIAL serial numbers (found: $*)"; lsblk -d -o NAME,SIZE,SERIAL | note; exit 1; }
D1=$1 D2=$2 D3=$3 P1=$4 P2=$5
echo "=== data on $D1 $D2 $D3, parity on $P1 $P2"
for d in $D1 $D2 $D3 $P1 $P2; do
	# One partition from sector 64, as some NAS systems lay a disk out.
	sgdisk -Z /dev/$d >/dev/null 2>&1
	sgdisk -a 1 -n 1:64:0 -t 1:8300 /dev/$d >/dev/null || bad "partition $d"
done
partprobe 2>/dev/null; udevadm settle
n=1
for d in $D1 $D2 $D3; do
	check "disk$n: a Btrfs filesystem on ${d}1" mkfs.btrfs -q -f -L disk$n /dev/${d}1
	mkdir -p /mnt/disk$n
	n=$((n + 1))
done
n=1
for d in $P1 $P2; do
	check "parity$n: an ext4 filesystem on ${d}1" mkfs.ext4 -q -F -m 0 -L parity$n /dev/${d}1
	mkdir -p /mnt/parity$n
	n=$((n + 1))
done
udevadm settle
mount_data() { # mount_data [OPTIONS]
	mount ${1:+-o "$1"} /dev/${D1}1 /mnt/disk1 && mount ${1:+-o "$1"} /dev/${D2}1 /mnt/disk2 && mount ${1:+-o "$1"} /dev/${D3}1 /mnt/disk3
}
check "the data disks mount" mount_data
# What another system left behind: plain folders, no subvolumes.
mkdir -p /mnt/disk1/media/films /mnt/disk1/photos /mnt/disk2/media/shows
for i in $(seq 40); do head -c 300000 /dev/urandom >/mnt/disk1/media/films/f$i.mkv; done
for i in $(seq 60); do head -c 40000 /dev/urandom >/mnt/disk1/photos/p$i.jpg; done
for i in $(seq 20); do head -c 200000 /dev/urandom >/mnt/disk2/media/shows/s$i.mkv; done
chgrp -R users /mnt/disk1/media /mnt/disk1/photos /mnt/disk2/media
chmod -R g+rwX /mnt/disk1/media /mnt/disk1/photos /mnt/disk2/media
chmod 2775 /mnt/disk1/media /mnt/disk1/photos /mnt/disk2/media /mnt/disk1/media/films /mnt/disk2/media/shows
sums() { (cd "$1" && find . -type f ! -name 'snapraid.content*' -exec sha256sum {} + | sort -k2); }
# A scrub each, so that "never scrubbed" is not among the problems below.
for n in 1 2 3; do btrfs scrub start -B /mnt/disk$n >/dev/null 2>&1 || bad "scrub of disk$n"; done
umount /mnt/disk1 /mnt/disk2 /mnt/disk3

# --- diskyard, installed the way the README says
install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
install -m 0644 "$here/diskyard.service" "$here/diskyard-smart.service" "$here/diskyard-maintenance@.service" "$here/diskyard-volume@.service" /etc/systemd/system/
check "passwd writes the config" sh -c 'echo trial-admin-pass | diskyard passwd'
sed -i 's/"secure_cookies": true/"secure_cookies": false/' /etc/diskyard/config.json
check "setup adds the include line" diskyard setup
systemctl daemon-reload
check "samba starts" systemctl enable --now "$smb"
check "nfs server starts" systemctl enable --now nfs-server
check "diskyard starts under the sandboxed unit" systemctl enable --now diskyard
sleep 2
A=http://127.0.0.1:8480/api
KA=$(diskyard key add trial-admin --role admin 2>/dev/null)
code() { # code METHOD PATH [BODY]: the HTTP status; the body in /tmp/resp.json
	curl -s -o /tmp/resp.json -w '%{http_code}' -X "$1" -H "Authorization: Bearer $KA" -H 'Content-Type: application/json' ${3:+--data "$3"} "$A/$2"
}
want() { # want STATUS METHOD PATH [BODY] [TEXT]: that status, and TEXT in the body
	c=$(code "$2" "$3" "${4:-}")
	[ "$c" = "$1" ] || { echo "got $c: $(cut -c1-600 /tmp/resp.json)"; return 1; }
	[ -z "${5:-}" ] || grep -qi "$5" /tmp/resp.json || { cut -c1-600 /tmp/resp.json; return 1; }
}
revision() { code GET state >/dev/null; python3 -c 'import json; print(json.load(open("/tmp/resp.json"))["revision"])'; }
# js FILE EXPR: python over the JSON in FILE as "d"; fails and prints it when EXPR is false
js() {
	python3 - "$1" "$2" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
pools = d.get("pools") or [] if isinstance(d, dict) else []
pool = lambda kind, name: next((p for p in pools if p["kind"] == kind and p["name"] == name), None)
kind = lambda k: [p for p in pools if p["kind"] == k]
src = lambda name: next(s for s in d["sources"] if s["name"] == name)
disk = lambda name: next(x for x in d["disks"] if x["name"] == name)
keys = [a["key"] for a in d.get("alerts") or []] if isinstance(d, dict) else []
ok = eval(sys.argv[2])
if not ok:
    print(json.dumps(d, indent=1)[:5000])
sys.exit(0 if ok else 1)
PY
}
storage_cli() { diskyard storage --json >"$1" 2>/tmp/trial.err || { cat /tmp/trial.err; return 1; }; }
storage_svc() { sleep 11; curl -s -f -H "Authorization: Bearer $KA" "$A/storage?refresh=1" >"$1"; } # a read within 10 s is reused
share() { # share NAME PATH FSID NFS(true|false): the JSON of a share for alice (read and write) and bob (read-only)
	echo "{\"name\":\"$1\",\"path\":\"$2\",\"comment\":\"\",\"smb\":{\"enabled\":true,\"browseable\":true,\"access\":\"private\",\"users\":{\"alice\":\"rw\",\"bob\":\"ro\"},\"forceUser\":\"\",\"forceGroup\":\"users\",\"createMask\":\"0664\",\"directoryMask\":\"0775\"},\"nfs\":{\"enabled\":$4,\"clients\":[{\"host\":\"127.0.0.1\",\"readOnly\":false,\"squash\":\"none\",\"anonUid\":null,\"anonGid\":null,\"async\":false}],\"fsid\":$3}}"
}
check "add user alice" want 204 POST users '{"name":"alice","password":"alice-pass-1"}'
check "add user bob" want 204 POST users '{"name":"bob","password":"bob-pass-1"}'

echo "--- a read-only look at disks another system owns"
super() { dd if=/dev/${1}1 bs=4096 skip=16 count=1 status=none | sha256sum | cut -d' ' -f1; }
gen() { btrfs inspect-internal dump-super /dev/${1}1 | awk '$1 == "generation" {print $2}'; }
S1=$(super $D1) G1=$(gen $D1)
for d in $D1 $D2 $D3; do blockdev --setro /dev/${d}1 /dev/$d; done
check "the data disks mount read-only with the devices set read-only" mount_data ro
refuse "nothing can be written there" touch /mnt/disk1/media/x
check "service: storage reads" storage_svc /tmp/ro.json
check "service: the three Btrfs filesystems are healthy, their devices named, on their disks" js /tmp/ro.json \
	'all((p := pool("btrfs", "disk%d" % (i + 1))) and p["state"] == "healthy" and [(m["name"], m["disk"]) for m in p["members"]] == [(x + "1", x)] for i, x in enumerate(["'$D1'", "'$D2'", "'$D3'"])) and not src("btrfs")["error"]'
check "service: no problems from the read-only disks" js /tmp/ro.json 'not d.get("problems")'
check "a share of a read-only folder is made" want 200 POST shares "{\"revision\":$(revision),\"share\":$(share look /mnt/disk1/media 0 false)}"
check "SMB: a file reads from it" sh -c 'smbclient //127.0.0.1/look -U "alice%alice-pass-1" -c "get films/f1.mkv /tmp/f1.mkv" && cmp /tmp/f1.mkv /mnt/disk1/media/films/f1.mkv'
refuse "SMB: a write is refused" smbclient //127.0.0.1/look -U 'alice%alice-pass-1' -c 'put /tmp/f1.mkv x.mkv'
check "the share is deleted" want 200 DELETE "shares/look?revision=$(revision)"
umount /mnt/disk1 /mnt/disk2 /mnt/disk3
check "the superblock is byte for byte what it was" sh -c "[ '$(super $D1)' = '$S1' ] && [ '$(gen $D1)' = '$G1' ]"
for d in $D1 $D2 $D3; do blockdev --setrw /dev/${d}1 /dev/$d; done

echo "--- the array"
check "the data disks mount" mount_data
check "the parity disks mount" sh -c "mount /dev/${P1}1 /mnt/parity1 && mount /dev/${P2}1 /mnt/parity2"
mkdir -p /mnt/pool /var/snapraid
# minfreespace is small because the disks are; the rest is what mergerfs's
# documentation asks for under an NFS export.
MOPTS=cache.files=off,category.create=mfs,minfreespace=20M,inodecalc=path-hash,noforget,allow_other
check "mergerfs pools the three data disks at /mnt/pool" mergerfs -o "$MOPTS" /mnt/disk1:/mnt/disk2:/mnt/disk3 /mnt/pool
grep fuse.mergerfs /proc/mounts | cut -c1-200 | note
cat >/etc/snapraid.conf <<'EOF'
parity /mnt/parity1/snapraid.parity
2-parity /mnt/parity2/snapraid.2-parity
content /var/snapraid/snapraid.content
content /mnt/disk2/snapraid.content
content /mnt/disk3/snapraid.content
data d1 /mnt/disk1/
data d2 /mnt/disk2/
data d3 /mnt/disk3/
exclude /lost+found/
EOF
array() { # the checks of the report in FILE, named for WHO read it
	check "$1: the five disks are listed with their partition tables" js "$2" \
		'all(disk(x)["partTable"] == "gpt" for x in ["'$D1'", "'$D2'", "'$D3'", "'$P1'", "'$P2'"])'
	check "$1: SnapRAID has three data and two parity members, each on its disk" js "$2" \
		'(p := pool("snapraid", "snapraid")) and [(m["name"], m["role"], m["disk"]) for m in p["members"]] == [("parity", "parity", "'$P1'"), ("2-parity", "parity", "'$P2'"), ("d1", "data", "'$D1'"), ("d2", "data", "'$D2'"), ("d3", "data", "'$D3'")]'
	check "$1: the mergerfs pool is listed with its three branches, each on its disk" js "$2" \
		'(p := pool("mergerfs", "/mnt/pool")) and sorted(m["disk"] for m in p["members"]) == sorted(["'$D1'", "'$D2'", "'$D3'"]) and all(m["role"] == "branch" for m in p["members"])'
	check "$1: the pool's size and free space are read" js "$2" \
		'(p := pool("mergerfs", "/mnt/pool")) and p["sizeBytes"] and p["freeBytes"]'
	check "$1: every disk names the pools it is in" js "$2" \
		'all({"snapraid", "mergerfs", "btrfs"} <= {r["kind"] for r in disk(x)["pools"]} for x in ["'$D1'", "'$D2'", "'$D3'"]) and all({r["kind"] for r in disk(x)["pools"]} == {"snapraid"} for x in ["'$P1'", "'$P2'"])'
	check "$1: nothing is reported wrong" js "$2" \
		'not d.get("problems") and not src("snapraid")["error"] and not src("mergerfs")["error"] and not src("btrfs")["error"]'
}
check "cli: storage --json" storage_cli /tmp/cli.json
array cli /tmp/cli.json
check "service: storage reads" storage_svc /tmp/svc.json
array service /tmp/svc.json
python3 -c 'import json; d=json.load(open("/tmp/svc.json")); [print(p["kind"], p["name"], p["state"], [(m["name"], m["disk"]) for m in p["members"]], "|", p["summary"]) for p in d["pools"]]' | note

echo "--- a share of the pool, over SMB and NFS"
c=$(code POST shares "{\"revision\":$(revision),\"share\":$(share media /mnt/pool/media 0 true)}")
echo "      NFS on the pool without an fsid: $c $(cut -c1-300 /tmp/resp.json)"
check "NFS on a mergerfs folder without a filesystem id is refused, and says to set one" sh -c "[ '$c' = 422 ] && grep -q 'Set one under Filesystem id' /tmp/resp.json"
check "nothing was exported by the refused change" sh -c '! exportfs -v | grep -q /mnt/pool'
[ "$c" != 200 ] || code DELETE "shares/media?revision=$(revision)" >/dev/null
check "with an fsid the share is made" want 200 POST shares "{\"revision\":$(revision),\"share\":$(share media /mnt/pool/media 101 true)}"
check "the kernel exports it" sh -c 'exportfs -v | grep -q /mnt/pool/media'
head -c 500000 /dev/urandom >/tmp/up.bin
check "SMB: alice writes into the pool" smbclient //127.0.0.1/media -U 'alice%alice-pass-1' -c 'put /tmp/up.bin films/new.mkv'
check "the file is on exactly one data disk, whole" sh -c 'n=$(ls /mnt/disk[123]/media/films/new.mkv | wc -l); [ "$n" = 1 ] && cmp /tmp/up.bin /mnt/disk[123]/media/films/new.mkv'
check "SMB: bob reads a file that is on another disk" sh -c 'smbclient //127.0.0.1/media -U "bob%bob-pass-1" -c "get shows/s1.mkv /tmp/s1.mkv" && cmp /tmp/s1.mkv /mnt/disk2/media/shows/s1.mkv'
refuse "SMB: bob cannot write" smbclient //127.0.0.1/media -U 'bob%bob-pass-1' -c 'put /tmp/up.bin nope.mkv'
mkdir -p /mnt/nfs4 /mnt/nfs3
check "NFS v4: mounts" mount -t nfs -o vers=4,timeo=50,retrans=2 127.0.0.1:/mnt/pool/media /mnt/nfs4
check "NFS v4: reads files from two disks" sh -c 'cmp /mnt/nfs4/films/f1.mkv /mnt/disk1/media/films/f1.mkv && cmp /mnt/nfs4/shows/s1.mkv /mnt/disk2/media/shows/s1.mkv'
check "NFS v4: writes, renames and deletes" sh -c 'echo hello >/mnt/nfs4/films/n.txt && mv /mnt/nfs4/films/n.txt /mnt/nfs4/films/m.txt && grep -q hello /mnt/pool/media/films/m.txt && rm /mnt/nfs4/films/m.txt && ! test -e /mnt/pool/media/films/m.txt'
check "NFS v3: mounts and reads" sh -c 'mount -t nfs -o vers=3,timeo=50,retrans=2 127.0.0.1:/mnt/pool/media /mnt/nfs3 && cmp /mnt/nfs3/films/f2.mkv /mnt/disk1/media/films/f2.mkv'
exec 9</mnt/nfs4/films/f3.mkv
sync; echo 3 >/proc/sys/vm/drop_caches
check "NFS: an open file and a listing survive the server dropping its caches" sh -c 'cat <&9 | cmp - /mnt/disk1/media/films/f3.mkv && ls /mnt/nfs4/films >/dev/null && ls /mnt/nfs3/shows >/dev/null'
exec 9<&-

echo "--- a share of one disk's folder, over NFS, with no fsid"
check "the share is made" want 200 POST shares "{\"revision\":$(revision),\"share\":$(share photos /mnt/disk1/photos 0 true)}"
mkdir -p /mnt/nfsd
check "NFS: mounts, reads and writes" sh -c 'mount -t nfs -o vers=4,timeo=50,retrans=2 127.0.0.1:/mnt/disk1/photos /mnt/nfsd && cmp /mnt/nfsd/p1.jpg /mnt/disk1/photos/p1.jpg && echo x >/mnt/nfsd/new.txt && test -s /mnt/disk1/photos/new.txt'

echo "--- what the console says about those folders"
vol() { # vol SHARE EXPR: python over the share's folder "v"
	want 200 GET "shares/$1/volume" || return 1
	python3 -c 'import json, sys; v = json.load(open("/tmp/resp.json")); print(v); sys.exit(0 if eval(sys.argv[1]) else 1)' "$2"
}
check "the pool share is a plain folder on the mergerfs pool" vol media \
	'v["kind"] == "directory" and v["pool"] == {"kind": "mergerfs", "name": "/mnt/pool"} and not v["error"]'
check "the page says why it has no snapshots or limit" vol media \
	'not v["snapshots"]["canSnapshot"] and v["snapshots"]["reason"] and not v["canSetLimit"] and v["limitReason"]'
nosnap() { c=$(code POST shares/media/snapshots '{}'); echo "$c $(cat /tmp/resp.json)"; [ "$c" = 422 ] || [ "$c" = 409 ]; }
check "a snapshot of it is refused" nosnap
check "the disk share is a plain folder on Btrfs, in the array" vol photos \
	'v["kind"] == "directory" and v["filesystem"] == "btrfs" and v["pool"]["kind"] in ("snapraid", "btrfs") and not v["error"]'
check "the folder picker lists the pool" want 200 GET 'folders?path=/mnt/pool' "" media
check "folder permissions read on the pool" want 200 GET 'folders/permissions?path=/mnt/pool/media' "" users

echo "--- SnapRAID: sync and scrub through diskyard"
python3 - <<'PY'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["maintenance"] = [
    {"pool": "snapraid", "operation": "sync", "schedule": {"at": "01:30"}},
    {"pool": "snapraid", "operation": "scrub", "schedule": {"at": "04:00", "days": ["sun"]}, "scrub_percent": 100, "scrub_older_than_days": 0},
]
json.dump(c, open(p, "w"), indent=2)
PY
systemctl restart diskyard; sleep 3
start() { c=$(code POST "storage/pools/snapraid/$1" "${2:-}"); [ "$c" = 202 ] || { echo "$c $(cat /tmp/resp.json)"; return 1; }; }
wait_unit() {
	sleep 2
	for i in $(seq 150); do
		s=$(systemctl show -p ActiveState --value "diskyard-maintenance@$1.service")
		[ "$s" = activating ] || [ "$s" = deactivating ] || { sleep 1; return 0; }
		sleep 2
	done
	return 1
}
pv() { # pv OP EXPR: python over the SnapRAID pool "p", its operation "o" and o's last run "r"
	curl -s -H "Authorization: Bearer $KA" "$A/storage" >/tmp/storage.json
	python3 - "$1" "$2" <<'PY'
import json, sys
d = json.load(open("/tmp/storage.json"))
p = next(x for x in d["pools"] if x["kind"] == "snapraid")
o = ([x for x in p.get("operations") or [] if x["name"] == sys.argv[1]] or [{}])[0]
r = o.get("lastRun") or {}
print("state:", p.get("state"), "| last:", r.get("outcome"), r.get("numbers"), r.get("result"), "| canStart:", o.get("canStart"), o.get("reason"), "| errors:", o.get("startError"), p.get("maintenanceError"))
sys.exit(0 if eval(sys.argv[2]) else 1)
PY
}
check "the first sync is accepted" start sync
wait_unit snapraid-sync-snapraid
check "it synced every file, the one written over SMB included" pv sync 'r.get("outcome") == "ok" and r.get("numbers", {}).get("added", 0) >= 121'
check "both parity files and all three content files exist" sh -c 'test -s /mnt/parity1/snapraid.parity && test -s /mnt/parity2/snapraid.2-parity && test -s /var/snapraid/snapraid.content && test -s /mnt/disk2/snapraid.content && test -s /mnt/disk3/snapraid.content'
check "the array reads healthy" pv sync 'p.get("state") == "healthy"'
check "a scrub is accepted" start scrub
wait_unit snapraid-scrub-snapraid
check "the scrub found nothing wrong" pv scrub 'r.get("outcome") == "ok" and "no errors" in r.get("result", "")'
journalctl -u 'diskyard-maintenance@snapraid-sync-snapraid' --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -5 | note

echo "--- a data disk is lost and rebuilt from parity (by hand, as the guide says)"
sums /mnt/disk1 >/root/disk1.synced
umount /mnt/nfsd /mnt/nfs4 /mnt/nfs3 2>/dev/null
check "the share on the lost disk is removed first" want 200 DELETE "shares/photos?revision=$(revision)"
check "and the share of the pool" want 200 DELETE "shares/media?revision=$(revision)"
exportfs -f 2>/dev/null
umount /mnt/pool 2>/dev/null || umount -l /mnt/pool
check "disk1 is unmounted and wiped" sh -c "umount /mnt/disk1 && wipefs -qa /dev/${D1}1"
check "service: storage reads with the disk gone" storage_svc /tmp/lost.json
python3 -c 'import json; d=json.load(open("/tmp/lost.json")); [print(p["kind"], p["name"], p["state"], [(m["name"], m["disk"], m["state"]) for m in p["members"]], "|", p["summary"]) for p in d["pools"]]; [print(" problem:", x) for x in d["problems"]]' | note
check "service: the unmounted data disk is a problem on the page, and on no disk" js /tmp/lost.json \
	'"pool:snapraid:snapraid:unmounted" in keys and (p := pool("snapraid", "snapraid")) and p["state"] == "degraded" and [(m["state"], m["disk"]) for m in p["members"] if m["name"] == "d1"] == [("missing", "")]'
check "a sync is accepted" start sync
wait_unit snapraid-sync-snapraid
check "and refused before snapraid runs, as the disk is not mounted" pv sync 'r.get("outcome") == "refused" and "isn\x27t mounted" in r.get("result", "")'
check "a new filesystem on the disk" sh -c "mkfs.btrfs -q -f -L disk1 /dev/${D1}1 && mount /dev/${D1}1 /mnt/disk1"
check "snapraid fix rebuilds the disk from parity" sh -c 'snapraid -d d1 -l /root/fix.log fix >/root/fix.out 2>&1; rc=$?; tail -5 /root/fix.out; exit $rc'
sums /mnt/disk1 >/root/disk1.fixed
btrfs scrub start -B /mnt/disk1 >/dev/null 2>&1
check "every file is back, byte for byte" sh -c 'diff /root/disk1.synced /root/disk1.fixed && [ "$(wc -l </root/disk1.fixed)" -ge 101 ]'
check "the pool mounts again, with the same files" sh -c "mergerfs -o $MOPTS,fsname=tank '/mnt/disk*' /mnt/pool && cmp /mnt/pool/media/films/new.mkv /tmp/up.bin"
grep fuse.mergerfs /proc/mounts | cut -c1-200 | note
check "service: storage reads" storage_svc /tmp/again.json
check "service: a pool mounted by pattern and given a name still shows its three branches and disks" js /tmp/again.json \
	'(p := pool("mergerfs", "/mnt/pool")) and sorted(m["disk"] for m in p["members"]) == sorted(["'$D1'", "'$D2'", "'$D3'"])'
check "service: nothing is reported wrong after the rebuild" js /tmp/again.json 'not d.get("problems")'
check "a sync after the rebuild is accepted" start sync
wait_unit snapraid-sync-snapraid
check "and works" pv sync 'r.get("outcome") == "ok"'

check "service still running" systemctl is-active diskyard
refuse "no internal error in any journal" sh -c 'journalctl --no-pager -u diskyard -u "diskyard-maintenance@*" -u diskyard-smart | grep -i "internal error"'
refuse "no sandbox denials in the diskyard journal" sh -c 'journalctl -u diskyard -u diskyard-smart --no-pager | grep -Ei "permission denied|operation not permitted|read-only file system"'
echo "--- diskyard journal"
journalctl -u diskyard --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -14 | note
echo "=== $PRETTY_NAME: $passes passed, $fails failed"
[ "$fails" -eq 0 ]
