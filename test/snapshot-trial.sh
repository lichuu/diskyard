#!/bin/sh
# A trial of shares on their own dataset or subvolume, with limits and
# snapshots, on a real machine: Btrfs subvolumes (with and without quotas) on
# every system, a ZFS dataset with refquota on Ubuntu; snapshots taken by
# hand, by the schedule (through the sandboxed service and
# diskyard-snapshot@.service) and pruned by retention; Previous Versions
# through real Samba; and the snapshots read over NFS v4 and v3.
#
# Run as root on a FRESH throwaway VM, with the diskyard binary and the unit
# files next to this script; never on a machine you keep. It makes loop
# devices, Btrfs filesystems and a ZFS pool, installs Samba and the NFS
# server, and makes accounts.
#
#   DISKYARD_TRIAL_SCRIPT=snapshot-trial.sh DISKYARD_TRIAL_MEMORY=2048 \
#   DISKYARD_TRIAL_PVE=root@host ./test/proxmox-trial.sh debian ubuntu arch
set -u
here=$(cd "$(dirname "$0")" && pwd)
fails=0 passes=0
ok() { echo "PASS  $1"; passes=$((passes + 1)); }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
skip() { echo "SKIP  $1"; }
check() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then ok "$name"; else bad "$name"; sed 's/^/      /' /tmp/trial.out | tail -12; fi
}
refuse() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then bad "$name (it succeeded)"; sed 's/^/      /' /tmp/trial.out | tail -6; else ok "$name"; fi
}
note() { sed 's/^/      /'; }

. /etc/os-release
echo "=== $PRETTY_NAME, kernel $(uname -r)"
ZFS=no
case "$ID" in
debian | ubuntu)
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq >/dev/null
	apt-get install -y -qq --no-install-recommends samba smbclient nfs-kernel-server rpcbind curl python3 btrfs-progs e2fsprogs attr acl >/dev/null
	apt-get install -y -qq --no-install-recommends samba-vfs-modules >/dev/null 2>&1 || true
	smb=smbd
	if [ "$ID" = ubuntu ]; then
		ZFS=yes
		apt-get install -y -qq --no-install-recommends zfsutils-linux >/dev/null 2>&1
		modprobe zfs 2>/dev/null || { apt-get install -y -qq "linux-modules-extra-$(uname -r)" >/dev/null 2>&1; modprobe zfs; }
	fi
	;;
arch)
	pacman -Sy --noconfirm --needed samba smbclient nfs-utils curl python btrfs-progs e2fsprogs attr acl >/dev/null
	smb=smb
	;;
*) echo "unknown system $ID"; exit 2 ;;
esac
echo "=== $(smbd --version), $(btrfs --version | head -1)${ZFS:+, zfs: $ZFS}"
[ "$ZFS" = yes ] || skip "ZFS: only Ubuntu ships the module with its kernel; DKMS builds are not tried here"

# --- filesystems
# /srv/btr: Btrfs, quotas off (the usual case). /srv/btrq: Btrfs, quotas on.
for fs in btr btrq; do
	truncate -s 1G /srv/$fs.img
	mkfs.btrfs -q -f /srv/$fs.img >/dev/null
	mkdir -p /srv/$fs
	mount -o loop /srv/$fs.img /srv/$fs
done
check "btrfs: quotas on for /srv/btrq only" sh -c 'btrfs quota enable /srv/btrq && btrfs qgroup show /srv/btrq >/dev/null && ! btrfs qgroup show /srv/btr >/dev/null 2>&1'
# /srv/plain: ext4, for the folders that cannot have snapshots (Arch's own
# root is Btrfs, so a folder there would not do).
truncate -s 256M /srv/plain.img
mkfs.ext4 -q -F /srv/plain.img
mkdir -p /srv/plain
mount -o loop /srv/plain.img /srv/plain
if [ "$ZFS" = yes ]; then
	truncate -s 1G /srv/z.img
	check "zfs: pool ttank at /mnt/ttank" zpool create -f -m /mnt/ttank ttank /srv/z.img
fi

# --- diskyard
install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
install -m 0644 "$here/diskyard.service" "$here/diskyard-volume@.service" "$here/diskyard-snapshot@.service" "$here/diskyard-replicate@.service" "$here/diskyard-restore@.service" /etc/systemd/system/
check "passwd writes the config" sh -c 'echo trial-admin-pass | diskyard passwd'
sed -i 's/"secure_cookies": true/"secure_cookies": false/' /etc/diskyard/config.json
check "setup adds the include line" diskyard setup
systemctl daemon-reload
check "samba starts" systemctl enable --now "$smb"
systemctl enable --now rpcbind >/dev/null 2>&1 || true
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
	[ "$c" = "$1" ] || { echo "got $c: $(cat /tmp/resp.json)"; return 1; }
	[ -z "${5:-}" ] || grep -q -- "$5" /tmp/resp.json || { cat /tmp/resp.json; return 1; }
}
# jv PATH EXPR: GET PATH, then python over its JSON "d"
jv() {
	curl -s -H "Authorization: Bearer $KA" "$A/$1" >/tmp/jv.json
	python3 - "$2" <<'PY'
import json, sys
d = json.load(open("/tmp/jv.json"))
ok = eval(sys.argv[1])
if not ok:
    print(json.dumps(d, indent=1)[:3000])
sys.exit(0 if ok else 1)
PY
}
revision() { curl -s -H "Authorization: Bearer $KA" "$A/state" | python3 -c 'import json,sys; print(json.load(sys.stdin)["revision"])'; }
# share NAME PATH PV BROWSE [FSID]: a share for alice (rw) over SMB and to
# 127.0.0.1 over NFS with root not squashed, as JSON
share() {
	echo "{\"name\":\"$1\",\"path\":\"$2\",\"comment\":\"\",\"smb\":{\"enabled\":true,\"browseable\":true,\"access\":\"private\",\"users\":{\"alice\":\"rw\"},\"forceUser\":\"\",\"forceGroup\":\"\",\"createMask\":\"\",\"directoryMask\":\"\",\"previousVersions\":$3},\"nfs\":{\"enabled\":true,\"clients\":[{\"host\":\"127.0.0.1\",\"readOnly\":false,\"squash\":\"none\",\"anonUid\":null,\"anonGid\":null,\"async\":false}],\"fsid\":${5:-0},\"browseSnapshots\":$4}}"
}
put_share() { want "$1" PUT "shares/$2" "{\"revision\":$(revision),\"share\":$(share "$2" "$3" "$4" "$5" "${6:-0}")}" "${7:-}"; }
add_share() { want "$1" POST shares "{\"revision\":$(revision),\"share\":$(share "$2" "$3" "$4" "$5" "${6:-0}")}" "${7:-}"; }
# gmt SNAPSHOT: the @GMT token Samba gives a diskyard snapshot name
gmt() { echo "$1" | sed -E 's/^diskyard-[a-z]+_([0-9]{4})-([0-9]{2})-([0-9]{2})_([0-9.]{8})Z$/@GMT-\1.\2.\3-\4/'; }
# take SHARE: a snapshot by hand through the API; its name on stdout
take() { c=$(code POST "shares/$1/snapshots"); [ "$c" = 201 ] || { echo "got $c: $(cat /tmp/resp.json)" >&2; return 1; }; python3 -c 'import json; print(json.load(open("/tmp/resp.json"))["snapshot"])'; }

check "add user alice" want 204 POST users '{"name":"alice","password":"alice-pass-1"}'

echo "--- what a new folder can be"
check "Btrfs without quotas: a subvolume, without a limit, and why" jv 'folders/options?path=/srv/btr/archive' \
	'[o["kind"] for o in d["options"]] == ["directory","dataset","subvolume"] and d["options"][2]["available"] and not d["options"][2]["canLimit"] and "To set limits, turn them on" in d["options"][2]["limitReason"] and not d["options"][1]["available"]'
check "Btrfs with quotas: a subvolume that can be limited" jv 'folders/options?path=/srv/btrq/data' 'd["options"][2]["available"] and d["options"][2]["canLimit"]'
check "ext4: only a plain folder, and why" jv 'folders/options?path=/srv/plain/x' 'not d["options"][1]["available"] and not d["options"][2]["available"] and "not ZFS" in d["options"][1]["reason"]'
[ "$ZFS" = yes ] && check "ZFS: a dataset, with its name" jv 'folders/options?path=/mnt/ttank/media' 'd["options"][1]["available"] and d["options"][1]["dataset"] == "ttank/media"'

echo "--- new folders as subvolumes and datasets, made by diskyard-volume@.service"
check "API: a subvolume" want 204 POST folders '{"path":"/srv/btr/archive","group":"users","mode":"2775","kind":"subvolume"}'
check "it is a subvolume, with the group and mode asked for" sh -c 'btrfs subvolume show /srv/btr/archive >/dev/null && test "$(stat -c "%G %a %i" /srv/btr/archive)" = "users 2775 256"'
check "a subvolume with a limit at creation is refused" want 422 POST folders '{"path":"/srv/btrq/data","kind":"subvolume","limitBytes":268435456}' ''
check "API: a subvolume on the quota filesystem" want 204 POST folders '{"path":"/srv/btrq/data","group":"users","mode":"2775","kind":"subvolume"}'
check "a subvolume where Btrfs is not is refused" want 422 POST folders '{"path":"/srv/plain/sub","kind":"subvolume"}' 'not Btrfs'
refuse "and nothing was made" test -e /srv/plain/sub
if [ "$ZFS" = yes ]; then
	check "API: a dataset with a 256 MiB limit" want 204 POST folders '{"path":"/mnt/ttank/media","group":"users","mode":"2775","kind":"dataset","limitBytes":268435456}'
	check "it is mounted, with refquota and the mode asked for" sh -c 'findmnt -n -o SOURCE /mnt/ttank/media | grep -qx ttank/media && test "$(zfs get -Hp -o value refquota ttank/media)" = 268435456 && test "$(stat -c "%G %a" /mnt/ttank/media)" = "users 2775"'
	check "the sandboxed service sees the new mount" sh -c "nsenter -t \$(systemctl show -p MainPID --value diskyard) -m findmnt /mnt/ttank/media"
	# folder permissions: a dataset without POSIX access lists, then with them
	groupadd -f permz
	zfs create -o acltype=off ttank/perms && chgrp users /mnt/ttank/perms
	check "ZFS acltype=off: no access lists, and the note names the dataset" jv 'folders/permissions?path=/mnt/ttank/perms' 'not d["acls"] and "ttank/perms" in d["aclNote"] and "acltype=posixacl" in d["aclNote"]'
	check "ZFS acltype=off: a grant is refused with the reason" want 422 PUT folders/permissions '{"path":"/mnt/ttank/perms","change":{"grant":[{"kind":"group","name":"permz","can":"r"}]}}' acltype
	check "ZFS acltype=off: the mode still changes" want 200 PUT folders/permissions '{"path":"/mnt/ttank/perms","change":{"othersCan":"none"}}'
	zfs set acltype=posixacl ttank/perms && zfs set xattr=sa ttank/perms
	check "ZFS acltype=posixacl: access lists are on" jv 'folders/permissions?path=/mnt/ttank/perms' 'd["acls"] and not d["aclNote"]'
	check "ZFS acltype=posixacl: a grant is written" want 200 PUT folders/permissions '{"path":"/mnt/ttank/perms","change":{"grant":[{"kind":"group","name":"permz","can":"r"}]}}'
	check "getfacl reads it" sh -c 'getfacl -cp /mnt/ttank/perms | grep -qx "group:permz:r-x"'
	zfs destroy ttank/perms
fi
journalctl -u 'diskyard-volume@*' --no-pager | grep -E 'Deactivated|Failed|denied' | cut -d' ' -f5- | tail -4 | note

echo "--- shares, and the switches that need a volume"
mkdir -p /srv/plain/docs
check "a share on a plain folder" add_share 200 docs /srv/plain/docs false false
check "Previous Versions on a plain folder are refused with the reason" put_share 422 docs /srv/plain/docs true false 0 'plain folder'
check "NFS snapshot browsing on a plain folder is refused with the reason" put_share 422 docs /srv/plain/docs false true 0 'NFS snapshot browsing'
check "the archive share (Btrfs), Previous Versions on, NFS browsing off" add_share 200 archive /srv/btr/archive true false
check "the data share (Btrfs with quotas)" add_share 200 data /srv/btrq/data false false
[ "$ZFS" = yes ] && check "the media share (ZFS), Previous Versions on, NFS browsing off" add_share 200 media /mnt/ttank/media true false
check "the volume view says what each is" jv 'volumes?refresh=1' '{v["share"]: v["kind"] for v in d["volumes"]}.get("archive") == "subvolume" and {v["share"]: v["kind"] for v in d["volumes"]}.get("docs") == "directory"'
check "archive: no limit without quotas, and why; .snapshots, always visible over NFS" jv shares/archive/volume \
	'not d["canSetLimit"] and "quotas" in d["limitReason"] and d["snapshotDir"] == ".snapshots" and d["nfsSnapshots"]["alwaysVisible"] and d["nfsSnapshots"]["canEnable"]'
check "docs: no snapshots, and why" jv shares/docs/volume 'not d["snapshots"]["canSnapshot"] and "plain folder" in d["snapshots"]["reason"] and not d["nfsSnapshots"]["canEnable"]'
check "samba: shadow_copy2 for archive, from .snapshots" sh -c 'testparm -s 2>/dev/null | python3 -c "import sys; t=sys.stdin.read().split(\"[archive]\")[1].split(\"\\n[\")[0]; assert \"shadow_copy2\" in t and \"shadow:snapdir = .snapshots\" in t, t"'

echo "--- limits"
check "API: a 128 MiB limit on the quota subvolume" want 200 PUT shares/data/limit '{"limitBytes":134217728}'
check "Btrfs has it as the quota group limit" sh -c 'btrfs qgroup show -re --raw /srv/btrq | tee /dev/stderr | grep -E "^0/[0-9]+ .* 134217728 " '
refuse "a write past the limit fails" sh -c 'dd if=/dev/urandom of=/srv/btrq/data/big bs=1M count=200 conv=fsync status=none'
rm -f /srv/btrq/data/big; sync
check "the view shows the limit and what is used" jv shares/data/volume 'd["limitBytes"] == 134217728 and d["usedBytes"] is not None'
check "API: no limit on the subvolume without quotas" want 422 PUT shares/archive/limit '{"limitBytes":134217728}' 'quotas'
check "and diskyard did not turn quotas on" sh -c '! btrfs qgroup show /srv/btr >/dev/null 2>&1'
check "API: remove the limit" want 200 PUT shares/data/limit '{"limitBytes":null}'
check "Btrfs has no limit now" sh -c '! btrfs qgroup show -re --raw /srv/btrq | grep -q 134217728'
if [ "$ZFS" = yes ]; then
	refuse "ZFS: a write past the 256 MiB refquota fails" sh -c 'dd if=/dev/urandom of=/mnt/ttank/media/big bs=1M count=300 conv=fsync status=none'
	rm -f /mnt/ttank/media/big; sync
	check "API: raise the limit to 512 MiB" want 200 PUT shares/media/limit '{"limitBytes":536870912}'
	check "ZFS has it as refquota" sh -c 'test "$(zfs get -Hp -o value refquota ttank/media)" = 536870912'
fi

echo "--- snapshots by hand"
echo v1 >/srv/btr/archive/doc.txt; chmod 644 /srv/btr/archive/doc.txt
S1=$(take archive) && ok "API: a snapshot of archive ($S1)" || bad "API: a snapshot of archive"
check "a read-only subvolume in .snapshots" sh -c "btrfs subvolume show /srv/btr/archive/.snapshots/$S1 >/dev/null && btrfs property get -ts /srv/btr/archive/.snapshots/$S1 ro | grep -qx ro=true"
check "listed by the API, as manual" jv shares/archive/snapshots "[(s['name'], s['origin'], s['canDelete']) for s in d['snapshots']] == [('$S1', 'manual', True)]"
check "another tool's snapshot, and a snapshot of another subvolume put there" sh -c 'btrfs subvolume snapshot -r /srv/btr/archive /srv/btr/archive/.snapshots/before-upgrade && btrfs subvolume create /srv/btr/other && btrfs subvolume snapshot -r /srv/btr/other /srv/btr/archive/.snapshots/stray'
check "the API shows the first as other, not deletable, and leaves out the stray" jv shares/archive/snapshots "sorted((s['name'], s['origin'], s['canDelete']) for s in d['snapshots']) == sorted([('$S1', 'manual', True), ('before-upgrade', 'other', False)])"
check "deleting it is refused" want 422 DELETE shares/archive/snapshots/before-upgrade '' "wasn't made by diskyard"
check "and it is still there" btrfs subvolume show /srv/btr/archive/.snapshots/before-upgrade
check "a name that is not there is not found" want 404 DELETE "shares/archive/snapshots/diskyard-manual_2020-01-01_00.00.00Z"
echo v2 >/srv/btr/archive/doc.txt
if [ "$ZFS" = yes ]; then
	echo v1 >/mnt/ttank/media/doc.txt
	Z1=$(take media) && ok "API: a snapshot of media ($Z1)" || bad "API: a snapshot of media"
	check "zfs lists it" sh -c "zfs list -H -t snapshot -o name ttank/media | grep -qx 'ttank/media@$Z1'"
	zfs snapshot ttank/media@autosnap_2026-01-01_00:00:00_daily
	check "the API shows zfs's own as other" jv shares/media/snapshots "sorted(s['origin'] for s in d['snapshots']) == ['manual', 'other']"
	check "deleting another tool's ZFS snapshot is refused" want 422 DELETE 'shares/media/snapshots/autosnap_2026-01-01_00:00:00_daily'
	echo v2 >/mnt/ttank/media/doc.txt
fi

echo "--- Previous Versions through Samba"
# pv SHARE SNAPSHOT: allinfo lists the version, and the @GMT path reads v1
pv() {
	t=$(gmt "$2")
	smbclient "//127.0.0.1/$1" -U 'alice%alice-pass-1' -c 'allinfo doc.txt' >/tmp/allinfo.txt 2>&1
	note </tmp/allinfo.txt | grep -i -E 'gmt|create_time' | head -4
	grep -q -- "$t" /tmp/allinfo.txt || { echo "no $t in allinfo"; return 1; }
	rm -f /tmp/old.txt
	smbclient "//127.0.0.1/$1" -U 'alice%alice-pass-1' -c "get $t/doc.txt /tmp/old.txt" && grep -qx v1 /tmp/old.txt && echo "read v1 through $t"
}
check "archive: allinfo lists the snapshot, and its @GMT path reads the old file" pv archive "$S1"
check "archive: the file itself reads v2" sh -c "smbclient //127.0.0.1/archive -U 'alice%alice-pass-1' -c 'get doc.txt /tmp/now.txt' && grep -qx v2 /tmp/now.txt"
check "archive: before-upgrade is not offered (only diskyard's snapshots are)" sh -c "smbclient //127.0.0.1/archive -U 'alice%alice-pass-1' -c 'allinfo doc.txt' | grep -c '@GMT' | grep -qx 1"
[ "$ZFS" = yes ] && check "media (ZFS): allinfo lists the snapshot, and its @GMT path reads the old file" pv media "$Z1"

echo "--- restore from a snapshot, through diskyard-restore@.service"
KV=$(diskyard key add trial-viewer --role viewer 2>/dev/null)
# waitrestore SHARE: until the share's latest restore is no longer running;
# the record is left in /tmp/jv.json
waitrestore() {
	for i in $(seq 60); do jv "shares/$1/restore" 'd["restore"] and d["restore"]["outcome"] != "running"' >/dev/null 2>&1 && return 0; sleep 1; done
	echo "still running: $(cat /tmp/jv.json)"; return 1
}
# restored: the name the latest restore was given
restored() { python3 -c 'import json; print(json.load(open("/tmp/jv.json"))["restore"]["name"])'; }
# same A B: owner, group, mode, size, modification time and every extended
# attribute (security.* included) of A and B are the same, and B has the
# Windows ACL Samba keeps in security.NTACL
same() {
	a=$(stat -c '%U %G %a %s %Y' "$1") b=$(stat -c '%U %G %a %s %Y' "$2")
	[ "$a" = "$b" ] || { echo "stat: $a / $b"; return 1; }
	a=$(getfattr -h -d -m - -e hex "$1" 2>/dev/null | grep -v '^# file') b=$(getfattr -h -d -m - -e hex "$2" 2>/dev/null | grep -v '^# file')
	[ "$a" = "$b" ] || { printf 'xattrs differ:\n%s\n--\n%s\n' "$a" "$b"; return 1; }
	echo "$b" | grep -q '^security.NTACL=' || { echo "no security.NTACL on $2: $b"; return 1; }
	echo "$b" | grep -q '^user.DOSATTRIB=' || { echo "no user.DOSATTRIB on $2: $b"; return 1; }
}
# restore_trial SHARE FOLDER SNAPDIR: the whole round on one share
restore_trial() {
	s=$1 root=$2 top=$3
	mkdir -p "$root/proj/sub" /srv/outside
	echo report-v1 >"$root/proj/report.docx"
	echo nested >"$root/proj/sub/deep.txt"
	echo dash >"$root/-rf"
	echo gone >"$root/gone.txt"
	ln -s report.docx "$root/proj/link"
	ln -s /etc/shadow "$root/proj/shadow"
	chown -R alice:users "$root/proj"
	chmod 640 "$root/proj/report.docx"
	chmod 2750 "$root/proj"
	for f in "$root/proj" "$root/proj/report.docx"; do
		setfattr -n user.DOSATTRIB -v 0x0011 "$f"
		setfattr -n security.NTACL -v 0x04000400000002000400 "$f"
	done
	touch -h -d '2020-01-02 03:04:05' "$root/proj/link" "$root/proj/report.docx" "$root/proj/sub/deep.txt" "$root/proj/sub" "$root/proj"
	R=$(take "$s") && ok "$s: a snapshot to restore from ($R)" || { bad "$s: a snapshot to restore from"; return; }
	snap=$root/$top/$R
	echo report-v2 >"$root/proj/report.docx"
	rm -f "$root/gone.txt"

	check "$s: browse the top of the snapshot" jv "shares/$s/snapshots/$R/files" \
		'{e["name"]: e["kind"] for e in d["entries"]}.get("proj") == "folder" and {e["name"]: e["kind"] for e in d["entries"]}.get("gone.txt") == "file" and d["entries"][0]["kind"] == "folder"'
	check "$s: browse a folder: links are shown as links, with their targets" jv "shares/$s/snapshots/$R/files?path=proj" \
		'{e["name"]: (e["kind"], e.get("target")) for e in d["entries"]} == {"sub": ("folder", None), "link": ("link", "report.docx"), "shadow": ("link", "/etc/shadow"), "report.docx": ("file", None)}'
	check "$s: a viewer may not browse a snapshot" sh -c "test \"\$(curl -s -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer $KV' '$A/shares/$s/snapshots/$R/files')\" = 403"
	check "$s: nor restore" sh -c "test \"\$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'Authorization: Bearer $KV' -H 'Content-Type: application/json' --data '{\"path\":\"gone.txt\"}' '$A/shares/$s/snapshots/$R/restore')\" = 403"

	check "$s: restore a deleted file: 202, running" want 202 POST "shares/$s/snapshots/$R/restore" '{"path":"gone.txt"}' '"running"'
	waitrestore "$s" >/tmp/trial.out 2>&1
	check "$s: ok, under its own name, by that unit" jv "shares/$s/restore" "d['restore']['outcome'] == 'ok' and d['restore']['name'] == 'gone.txt' and d['restore']['unit'] == 'diskyard-restore@$s.service'"
	check "$s: the file is back" grep -qx gone "$root/gone.txt"

	check "$s: restore a file that is there now" want 202 POST "shares/$s/snapshots/$R/restore" '{"path":"proj/report.docx"}'
	waitrestore "$s" >/tmp/trial.out 2>&1
	n=$(restored)
	check "$s: it goes beside it, as $n" sh -c "case '$n' in 'report (from '*').docx') grep -qx report-v1 '$root/proj/$n' ;; *) exit 1 ;; esac"
	check "$s: the file there now is unchanged" grep -qx report-v2 "$root/proj/report.docx"
	check "$s: owner, group, mode, time and extended attributes (Windows ACL too) kept" same "$snap/proj/report.docx" "$root/proj/$n"
	check "$s: the result says where it went" jv "shares/$s/restore" "'next to the existing one' in d['restore']['result']"

	rm -rf "$root/proj"
	check "$s: restore a folder" want 202 POST "shares/$s/snapshots/$R/restore" '{"path":"proj"}'
	waitrestore "$s" >/tmp/trial.out 2>&1
	check "$s: the folder is back under its own name" jv "shares/$s/restore" "d['restore']['outcome'] == 'ok' and d['restore']['name'] == 'proj' and d['restore']['kind'] == 'folder'"
	check "$s: the folder keeps its owner, mode, time and attributes" same "$snap/proj" "$root/proj"
	check "$s: and so does the file in it" same "$snap/proj/report.docx" "$root/proj/report.docx"
	check "$s: a link inside is copied as a link" sh -c "test -L '$root/proj/link' && test \"\$(readlink '$root/proj/link')\" = report.docx && test \"\$(stat -c %Y '$root/proj/link')\" = \"\$(stat -c %Y '$snap/proj/link')\""
	check "$s: a link to /etc/shadow is copied as a link, not as the file" sh -c "test -L '$root/proj/shadow' && test \"\$(readlink '$root/proj/shadow')\" = /etc/shadow"
	check "$s: the folder in it came too" grep -qx nested "$root/proj/sub/deep.txt"
	refuse "$s: no private copy is left behind" sh -c "ls -a '$root' '$root/proj' | grep -F .diskyard-restore-"

	rm -f -- "$root/-rf"
	check "$s: CLI: snapshot ls" sh -c "diskyard snapshot ls $s $R proj | tee /dev/stderr | grep -q 'report.docx'"
	check "$s: CLI: restore a name that starts with a dash" sh -c "diskyard snapshot restore $s $R -- -rf && grep -qx dash -- '$root/-rf'"

	echo "--- $s: what must be refused"
	check "$s: a path with .. is refused" want 422 POST "shares/$s/snapshots/$R/restore" '{"path":"../etc/passwd"}'
	check "$s: an absolute path is refused" want 422 POST "shares/$s/snapshots/$R/restore" '{"path":"/etc/passwd"}'
	check "$s: a path through a link in the snapshot is refused" want 422 POST "shares/$s/snapshots/$R/restore" '{"path":"proj/shadow/x"}' 'symbolic link'
	check "$s: browsing through a link is refused" want 422 GET "shares/$s/snapshots/$R/files?path=proj/shadow"
	check "$s: the snapshots themselves are refused" want 422 POST "shares/$s/snapshots/$R/restore" "{\"path\":\"$top\"}"
	check "$s: a whole share (no path) is refused, and why" want 422 POST "shares/$s/snapshots/$R/restore" '{"path":""}' 'roll'
	check "$s: a snapshot that is not there is not found" want 404 POST "shares/$s/snapshots/diskyard-manual_2020-01-01_00.00.00Z/restore" '{"path":"gone.txt"}'
	# A hostile link: the folder the file goes back to is now a link out of
	# the share. Refused at once (422), or failed in the unit; either way
	# nothing is written where the link points.
	rm -rf "$root/proj/sub"
	ln -s /srv/outside "$root/proj/sub"
	c=$(code POST "shares/$s/snapshots/$R/restore" '{"path":"proj/sub/deep.txt"}')
	if [ "$c" = 202 ]; then
		waitrestore "$s" >/tmp/trial.out 2>&1
		check "$s: a destination swapped for a link out of the share fails" jv "shares/$s/restore" "d['restore']['outcome'] == 'failed'"
	else
		check "$s: a destination swapped for a link out of the share is refused ($c)" sh -c "test '$c' = 422 && grep -q 'symbolic link' /tmp/resp.json && cat /tmp/resp.json"
	fi
	refuse "$s: and nothing was written through the link" sh -c 'ls -A /srv/outside | grep .'
	rm -f "$root/proj/sub"
}
restore_trial archive /srv/btr/archive .snapshots
[ "$ZFS" = yes ] && restore_trial media /mnt/ttank/media .zfs/snapshot
check "the audit log says who restored what from which snapshot to where" sh -c 'grep -rh "\"action\":\"snapshot.restore\"" /var/lib/diskyard/ | tee /dev/stderr | grep -q "archive@"'
refuse "no denials in the restore units" sh -c 'journalctl --no-pager -u "diskyard-restore@*" | grep -Ei "permission denied|operation not permitted|bad system call"'
journalctl --no-pager -u 'diskyard-restore@*' | cut -d' ' -f5- | cut -c1-170 | tail -8 | note

echo "--- snapshots over NFS"
mkdir -p /mnt/n
# nfs VERS SHARE_PATH: mount it at /mnt/n
nfs() {
	umount /mnt/n 2>/dev/null
	o="vers=$1,timeo=50,retrans=2"
	[ "$1" = 3 ] && o="$o,nolock"
	mount -t nfs -o "$o" "127.0.0.1:$2" /mnt/n
}
# nfsread DIR: the snapshot dir under the mount lists doc.txt, reads v1,
# and refuses a write even to a client whose root is root
nfsread() {
	ls -la "/mnt/n/$1" | head -5
	grep -qx v1 "/mnt/n/$1/doc.txt" || { echo "doc.txt in $1 does not read v1"; return 1; }
	if touch "/mnt/n/$1/new.txt" 2>/tmp/touch.err; then echo "a write into the snapshot worked"; return 1; fi
	cat /tmp/touch.err
}
# nfsat VERS PATH DIR: mount PATH, then nfsread DIR
nfsat() { nfs "$1" "$2" && nfsread "$3"; }
V3=yes
nfs 3 /srv/btr/archive 2>/tmp/v3.err || { V3=no; skip "NFSv3: this system's NFS server does not serve version 3 here: $(head -1 /tmp/v3.err)"; }
umount /mnt/n 2>/dev/null
for v in 4 3; do
	[ "$v" = 3 ] && [ "$V3" = no ] && continue
	check "v$v Btrfs, browsing off: mounts" nfs $v /srv/btr/archive
	check "v$v Btrfs, browsing off: .snapshots is still there (snapshots are inside the folder), read-only" nfsread ".snapshots/$S1"
	umount /mnt/n 2>/dev/null
done
check "API: browsing on for archive" put_share 200 archive /srv/btr/archive true true
check "Btrfs needs no crossmnt" sh -c '! grep "^/srv/btr/archive " /etc/exports.d/diskyard.exports | grep -q crossmnt'
check "the view says where" jv shares/archive/volume 'd["nfsSnapshots"]["enabled"] and d["nfsSnapshots"]["path"] == ".snapshots"'
for v in 4 3; do
	[ "$v" = 3 ] && [ "$V3" = no ] && continue
	check "v$v Btrfs, browsing on: lists and reads a snapshot, refuses a write" nfsat $v /srv/btr/archive ".snapshots/$S1"
	check "v$v Btrfs: st_dev of the share and the snapshot (informational)" sh -c "stat -c '%d %i %n' /mnt/n /mnt/n/.snapshots/$S1"
	note </tmp/trial.out
	umount /mnt/n 2>/dev/null
done
if [ "$ZFS" = yes ]; then
	for v in 4 3; do
		[ "$v" = 3 ] && [ "$V3" = no ] && continue
		umount /mnt/ttank/media/.zfs/snapshot/* 2>/dev/null
		check "v$v ZFS, browsing off: mounts" nfs $v /mnt/ttank/media
		refuse "v$v ZFS, browsing off: the snapshot is not reachable" grep -qx v1 "/mnt/n/.zfs/snapshot/$Z1/doc.txt"
		umount /mnt/n 2>/dev/null
	done
	check "API: browsing on for media" put_share 200 media /mnt/ttank/media true true
	check "ZFS gets crossmnt" sh -c 'grep "^/mnt/ttank/media " /etc/exports.d/diskyard.exports | grep -q crossmnt'
	check "the view says where, and that .zfs is hidden from listings" jv shares/media/volume 'd["nfsSnapshots"]["path"] == ".zfs/snapshot" and not d["nfsSnapshots"]["listed"] and "snapdir=hidden" in d["nfsSnapshots"]["where"]'
	for v in 4 3; do
		[ "$v" = 3 ] && [ "$V3" = no ] && continue
		umount /mnt/ttank/media/.zfs/snapshot/* 2>/dev/null
		check "v$v ZFS, browsing on: lists and reads a snapshot, refuses a write" nfsat $v /mnt/ttank/media ".zfs/snapshot/$Z1"
		umount /mnt/n 2>/dev/null
	done
	check "API: browsing with an explicit fsid" put_share 200 media /mnt/ttank/media true true 4242
	umount /mnt/ttank/media/.zfs/snapshot/* 2>/dev/null
	check "v4 ZFS with fsid=4242 and crossmnt: reads a snapshot" nfsat 4 /mnt/ttank/media ".zfs/snapshot/$Z1"
	umount /mnt/n 2>/dev/null
	check "API: fsid back to none" put_share 200 media /mnt/ttank/media true true 0
	zfs set snapdir=disabled ttank/media 2>/dev/null && {
		check "snapdir=disabled: Previous Versions and browsing are refused with the reason" put_share 422 media /mnt/ttank/media true true 0 'snapdir=disabled'
		zfs set snapdir=hidden ttank/media
	} || skip "snapdir=disabled: this OpenZFS does not have it"
fi

echo "--- the schedule, through diskyard-snapshot@.service"
# Old scheduled snapshots, as if the schedule had run for a while.
for t in 2026-01-01_00.00.00Z 2026-01-01_00.15.00Z 2026-01-01_00.30.00Z; do
	btrfs subvolume snapshot -r /srv/btr/archive "/srv/btr/archive/.snapshots/diskyard-frequent_$t" >/dev/null
	[ "$ZFS" = yes ] && zfs snapshot "ttank/media@diskyard-frequent_$t"
done
python3 - "$ZFS" <<'PY'
import json, sys
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["snapshots"] = [{"share": "archive", "keep": {"frequent": 2}}, {"share": "docs", "keep": {"frequent": 1}}]
if sys.argv[1] == "yes":
    c["snapshots"].append({"share": "media", "keep": {"frequent": 2, "daily": 1}})
json.dump(c, open(p, "w"), indent=2)
PY
systemctl restart diskyard; sleep 3
check "the schedule shows in the view" jv shares/archive/volume 'd["snapshots"]["schedule"]["text"] == "every 15 minutes (keep 2)" and d["snapshots"]["nextRun"] is not None'
# The daemon waits for a new schedule's first time; make it look an hour
# old, so the last quarter hour is due now and the daemon starts the unit.
systemctl stop diskyard
for s in archive docs media; do
	d=/var/lib/diskyard/snapshots/$s
	mkdir -p $d
	python3 -c 'import json,sys,datetime; t=(datetime.datetime.now(datetime.timezone.utc)-datetime.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ"); json.dump({"since":t,"lastStart":t,"startError":""}, open(sys.argv[1],"w"))' $d/scheduler.json
done
systemctl start diskyard
for i in $(seq 40); do jv shares/archive/volume 'd["snapshots"]["lastRun"] and d["snapshots"]["lastRun"]["outcome"] not in ("running",)' >/dev/null 2>&1 && break; sleep 2; done
check "the daemon started diskyard-snapshot@archive.service, and it ran" jv shares/archive/volume 'd["snapshots"]["lastRun"]["outcome"] == "ok" and d["snapshots"]["lastRun"]["unit"] == "diskyard-snapshot@archive.service" and d["snapshots"]["lastRun"]["period"] == "frequent"'
check "retention kept the two newest frequent snapshots, and the manual and other ones" sh -c "ls /srv/btr/archive/.snapshots | tee /dev/stderr | grep -c '^diskyard-frequent_' | grep -qx 2 && test -d /srv/btr/archive/.snapshots/$S1 && test -d /srv/btr/archive/.snapshots/before-upgrade && ! test -e /srv/btr/archive/.snapshots/diskyard-frequent_2026-01-01_00.00.00Z"
check "the run says what it did" jv shares/archive/snapshots/history 'len(d["runs"]) == 1 and d["runs"][0]["removed"] == ["diskyard-frequent_2026-01-01_00.00.00Z", "diskyard-frequent_2026-01-01_00.15.00Z"]'
if [ "$ZFS" = yes ]; then
	for i in $(seq 20); do jv shares/media/volume 'd["snapshots"]["lastRun"] and d["snapshots"]["lastRun"]["outcome"] != "running"' >/dev/null 2>&1 && break; sleep 2; done
	# The daily time (00:00) is before the schedule was first seen, so only
	# the quarter hour is due.
	check "media: the run took one snapshot and pruned to keep 2, the others untouched" sh -c "zfs list -H -t snapshot -o name ttank/media | tee /dev/stderr | grep -c '@diskyard-frequent_' | grep -qx 2 && ! zfs list -H -t snapshot -o name ttank/media | grep -q '@diskyard-frequent_2026-01-01_00.00.00Z' && zfs list -H -t snapshot -o name ttank/media | grep -q autosnap && zfs list -H -t snapshot -o name ttank/media | grep -q '@$Z1'"
	check "media: the run is ok" jv shares/media/volume 'd["snapshots"]["lastRun"]["outcome"] == "ok" and d["snapshots"]["lastRun"]["period"] == "frequent"'
fi
for i in $(seq 20); do jv shares/docs/volume 'd["snapshots"]["lastRun"] and d["snapshots"]["lastRun"]["outcome"] != "running"' >/dev/null 2>&1 && break; sleep 2; done
check "a schedule on a plain folder fails, and says why" jv shares/docs/volume 'd["snapshots"]["lastRun"]["outcome"] == "failed" and "plain folder" in d["snapshots"]["lastRun"]["result"]'
for i in $(seq 25); do curl -s -H "Authorization: Bearer $KA" "$A/health" | grep -q 'snapshot:docs:failed' && break; sleep 2; done
check "and that is an alert" sh -c "curl -s -H 'Authorization: Bearer $KA' $A/health | python3 -c 'import json,sys; k=[p[\"key\"] for p in json.load(sys.stdin)[\"problems\"]]; print(k); sys.exit(0 if \"snapshot:docs:failed\" in k else 1)'"
check "metrics: newest snapshot time per share" sh -c "curl -s -H 'Authorization: Bearer $KA' http://127.0.0.1:8480/metrics | grep -E '^diskyard_snapshot_newest_timestamp_seconds\{share=\"archive\"\} [0-9]'"
check "a run by hand while the lock is free works the same" sh -c 'diskyard snapshot run archive && diskyard snapshot history archive | head -3'
check "the audit log has the changes and the runs" sh -c 'for a in folder.create share.limit snapshot.create snapshot.delete snapshot.run; do grep -rq "\"action\":\"$a\"" /var/lib/diskyard/ || { echo "no $a"; exit 1; }; done'

echo "--- a schedule set on the page, run by diskyard-snapshot@.service"
check "a share the config schedules cannot be changed on the page" want 422 PUT shares/archive/snapshots/schedule '{"keep":{"frequent":1}}' 'set in the config file'
check "API: a schedule for data, set on the page" want 200 PUT shares/data/snapshots/schedule '{"keep":{"frequent":2}}'
check "the view says it is the page's" jv shares/data/volume 'd["snapshots"]["scheduleSource"] == "page" and d["snapshots"]["nextRun"] is not None'
check "settings.json holds it, 0600, and the config does not" sh -c 'stat -c %a /var/lib/diskyard/settings.json | grep -qx 600 && grep -q "\"share\": *\"data\"" /var/lib/diskyard/settings.json && ! grep -q "\"data\"" /etc/diskyard/config.json'
# As above: make the new schedule look an hour old so the unit starts now.
systemctl stop diskyard
mkdir -p /var/lib/diskyard/snapshots/data
python3 -c 'import json,sys,datetime; t=(datetime.datetime.now(datetime.timezone.utc)-datetime.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ"); json.dump({"since":t,"lastStart":t,"startError":""}, open(sys.argv[1],"w"))' /var/lib/diskyard/snapshots/data/scheduler.json
systemctl start diskyard
for i in $(seq 40); do jv shares/data/volume 'd["snapshots"]["lastRun"] and d["snapshots"]["lastRun"]["outcome"] != "running"' >/dev/null 2>&1 && break; sleep 2; done
check "the unit read the page's schedule from settings.json and took a snapshot" jv shares/data/volume 'd["snapshots"]["lastRun"]["outcome"] == "ok" and d["snapshots"]["lastRun"]["unit"] == "diskyard-snapshot@data.service" and d["snapshots"]["lastRun"]["period"] == "frequent"'
check "API: turn it off" want 204 DELETE shares/data/snapshots/schedule
check "the view has no schedule, and the snapshot is kept" jv shares/data/volume 'd["snapshots"]["schedule"] is None and d["snapshots"]["count"] >= 1'
check "CLI: snapshot unschedule of a schedule that is off says so" sh -c '! diskyard snapshot unschedule data >/tmp/unsched.out 2>&1 && grep -q "no snapshot schedule set on this page" /tmp/unsched.out'
check "the audit log has the page's changes" sh -c 'for a in snapshot.schedule.set snapshot.schedule.remove; do grep -rq "\"action\":\"$a\"" /var/lib/diskyard/ || { echo "no $a"; exit 1; }; done'

echo "--- replication to another pool or disk, through diskyard-replicate@.service"
# replrun NAME: run a replication now through the API, and wait for it
replrun() {
	want 202 POST "replications/$1/run" '' '' || return 1
	for i in $(seq 60); do jv "replications/$1" 'd["lastRun"] and d["lastRun"]["outcome"] != "running" and not d["running"]' >/dev/null 2>&1 && return 0; sleep 2; done
	echo "the run of $1 did not finish" >&2; return 1
}
export A KA
btrfs subvolume create /srv/btr/copies >/dev/null
check "API: replicate data (Btrfs, no snapshot schedule) to a folder on another filesystem" want 201 POST settings/replications '{"share":"data","target":{"path":"/srv/btr/copies"},"schedule":null,"limitKiB":0,"keep":null}'
mkdir -p /srv/plain/copies
check "Check it: a folder that is not a Btrfs subvolume is not ok, and says why" sh -c 'c=$(curl -s -o /tmp/rt.json -w "%{http_code}" -X POST -H "Authorization: Bearer $KA" -H "Content-Type: application/json" --data "{\"share\":\"data\",\"target\":{\"path\":\"/srv/plain/copies\"}}" $A/settings/replications/test); cat /tmp/rt.json >&2; test "$c" != 200 || python3 -c "import json,sys; sys.exit(1 if json.load(open(\"/tmp/rt.json\"))[\"ok\"] else 0)"'
check "API: run it" replrun data
check "the unit ran, and the run is ok" jv replications/data 'd["lastRun"]["outcome"] == "ok" and d["lastRun"]["unit"] == "diskyard-replicate@data.service" and len(d["lastRun"]["sent"]) >= 1'
check "what it sent is a received, read-only subvolume in the copy's folder" sh -c 'n=$(curl -s -H "Authorization: Bearer $KA" $A/replications/data | python3 -c "import json,sys; print(json.load(sys.stdin)[\"lastRun\"][\"sent\"][-1])") && btrfs subvolume show "/srv/btr/copies/$n" | tee /dev/stderr | grep -E "Received UUID: +[0-9a-f-]{36}" && btrfs property get -ts "/srv/btr/copies/$n" ro | grep -qx ro=true'
check "the snapshot it took to send is a daily one on the share" sh -c 'ls /srv/btrq/data/.snapshots | grep -q "^diskyard-daily_"'
replrun data
check "a second run is ok, and the copy is known" jv replications/data 'd["lastRun"]["outcome"] == "ok" and d["there"] is not None'
# A subvolume of the next name that this share did not send: the run must
# refuse and change nothing.
n=$(date -u -d '+1 day' +diskyard-daily_%Y-%m-%d_00.00.00Z)
btrfs subvolume create "/srv/btr/copies/$n" >/dev/null
btrfs subvolume snapshot -r /srv/btrq/data "/srv/btrq/data/.snapshots/$n" >/dev/null
before=$(ls /srv/btr/copies | sort | tr '\n' ' ')
replrun data
check "a subvolume on the copy that this share did not send: the run fails and says why" jv replications/data 'd["lastRun"]["outcome"] == "failed" and "was not received from this share" in d["lastRun"]["result"]'
check "and nothing in the copy's folder changed" sh -c "test \"\$(ls /srv/btr/copies | sort | tr '\n' ' ')\" = '$before' && test \"\$(btrfs subvolume show /srv/btr/copies/$n | awk '/Received UUID/{print \$3}')\" = -"
btrfs subvolume delete "/srv/btr/copies/$n" >/dev/null
replrun data
check "with it gone, the next run sends it and is ok again" jv replications/data "d['lastRun']['outcome'] == 'ok' and '$n' in d['lastRun']['sent']"

if [ "$ZFS" = yes ]; then
	zfs create ttank/copies
	check "API: replicate media (ZFS) to ttank/copies/media" want 201 POST settings/replications '{"share":"media","target":{"dataset":"ttank/copies/media"},"schedule":null,"limitKiB":0,"keep":{"daily":3}}'
	check "API: run it" replrun media
	check "the first run is a full send through the unit, and ok" jv replications/media 'd["lastRun"]["outcome"] == "ok" and d["lastRun"]["unit"] == "diskyard-replicate@media.service" and len(d["lastRun"]["sent"]) >= 1'
	check "the copy has the share's diskyard snapshots and is not mounted (-u)" sh -c 'zfs list -H -t snapshot -o name ttank/copies/media | tee /dev/stderr | grep -q "@diskyard-" && test "$(zfs get -H -o value mounted ttank/copies/media)" = no'
	check "the share keeps a bookmark of what it sent" sh -c 'zfs list -H -t bookmark -o name ttank/media | tee /dev/stderr | grep -q "#diskyard-"'
	check "the copy's other snapshots (not diskyard's) were not sent" sh -c '! zfs list -H -t snapshot -o name ttank/copies/media | grep -q autosnap'
	s=$(take media) || s=
	check "a snapshot by hand, then a run" replrun media
	check "the run sent just that one, incrementally" jv replications/media "d['lastRun']['outcome'] == 'ok' and d['lastRun']['sent'] == ['$s']"
	# Delete the snapshot the copy last got from the share: the bookmark is
	# what the next incremental starts from.
	zfs destroy "ttank/media@$s"
	s2=$(take media) || s2=
	replrun media
	check "after the shared snapshot is deleted here, the bookmark carries the next incremental" jv replications/media "d['lastRun']['outcome'] == 'ok' and d['lastRun']['sent'] == ['$s2']"
	# Write to the copy: the next run must refuse, never roll it back (-F).
	zfs set mountpoint=/mnt/ttank/copies/media ttank/copies/media
	zfs mount ttank/copies/media && echo changed >/mnt/ttank/copies/media/written-there && zfs umount ttank/copies/media
	before=$(zfs list -H -t snapshot -o name ttank/copies/media | tr '\n' ' ')
	take media >/dev/null
	replrun media
	check "a copy changed there: the run fails, says why and the ways out" jv replications/media 'd["lastRun"]["outcome"] == "failed" and "was changed" in d["lastRun"]["result"]'
	check "and the copy was not rolled back: same snapshots, the file still there" sh -c "test \"\$(zfs list -H -t snapshot -o name ttank/copies/media | tr '\n' ' ')\" = '$before' && zfs mount ttank/copies/media && test -e /mnt/ttank/copies/media/written-there && zfs umount ttank/copies/media"
	for i in $(seq 25); do curl -s -H "Authorization: Bearer $KA" "$A/health" | grep -q 'replication:media:failed' && break; sleep 2; done
	check "and that is an alert" sh -c "curl -s -H 'Authorization: Bearer $KA' $A/health | grep -q 'replication:media:failed'"
	zfs rollback "$(zfs list -H -t snapshot -o name -s creation ttank/copies/media | tail -1)"
	replrun media
	check "rolled back by hand, the next run is ok" jv replications/media 'd["lastRun"]["outcome"] == "ok"'
	check "CLI: replicate list and show" sh -c 'diskyard replicate list | tee /dev/stderr | grep -q media && diskyard replicate show media | head -8'
fi
check "the audit log has the replication changes and runs" sh -c 'for a in replication.settings.add replication.run; do grep -rq "\"action\":\"$a\"" /var/lib/diskyard/ || { echo "no $a"; exit 1; }; done'
journalctl --no-pager -u 'diskyard-replicate@*' | cut -d' ' -f5- | cut -c1-170 | tail -12 | note

echo "--- the CLI"
check "CLI: volume list" sh -c 'diskyard volume list | tee /dev/stderr | grep -q "archive *subvolume"'
check "CLI: snapshot take and rm" sh -c 'n=$(diskyard snapshot take archive | grep -o "diskyard-manual_[0-9._-]*Z") && diskyard snapshot rm archive "$n" && ! test -e "/srv/btr/archive/.snapshots/$n"'
check "CLI: snapshot list says where clients find them" sh -c 'diskyard snapshot list archive | tee /dev/stderr | grep -q "browse snapshots (NFS): on. Under the mount, in .snapshots"'

echo "--- deleting a share keeps its subvolume"
check "API: delete the archive share" want 200 DELETE "shares/archive?revision=$(revision)"
check "the subvolume and its snapshots are still there" sh -c "btrfs subvolume show /srv/btr/archive >/dev/null && test -d /srv/btr/archive/.snapshots/$S1"

check "service still running" systemctl is-active diskyard
refuse "no internal error in any journal" sh -c 'journalctl --no-pager -u diskyard -u "diskyard-volume@*" -u "diskyard-snapshot@*" -u "diskyard-restore@*" | grep -i "internal error"'
refuse "no sandbox denials in the diskyard journal" sh -c 'journalctl -u diskyard --no-pager | grep -Ei "permission denied|operation not permitted|read-only file system"'
refuse "no denials in the helper units" sh -c 'journalctl --no-pager -u "diskyard-volume@*" -u "diskyard-snapshot@*" -u "diskyard-restore@*" | grep -Ei "permission denied|operation not permitted|bad system call"'
echo "--- helper journals"
journalctl --no-pager -u 'diskyard-snapshot@*' | cut -d' ' -f5- | cut -c1-170 | tail -12 | note
echo "--- diskyard journal"
journalctl -u diskyard --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -15 | note
echo "=== $PRETTY_NAME: $passes passed, $fails failed"
[ "$fails" -eq 0 ]
