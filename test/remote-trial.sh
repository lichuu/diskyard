#!/bin/sh
# A trial of folders from other servers on a real machine: this machine is
# both ends. Real Samba and the real NFS server offer a share and an export;
# the sandboxed service mounts them through diskyard-remote@.service, with
# the units systemd really loads, a wrong password, an edit that keeps the
# password, on-demand mounting, the server going away and coming back,
# shares on a remote folder, refusals for fstab and by-hand units, and
# removal. The password is looked for everywhere it must not be.
#
# Run as root on a FRESH throwaway VM, with the diskyard binary and the unit
# files next to this script; never on a machine you keep. It installs Samba,
# the NFS server, cifs-utils, makes accounts and edits /etc/fstab.
#
#   DISKYARD_TRIAL_SCRIPT=remote-trial.sh DISKYARD_TRIAL_PVE=root@host \
#   ./test/proxmox-trial.sh debian ubuntu arch
set -u
here=$(cd "$(dirname "$0")" && pwd)
fails=0 passes=0
ok() { echo "PASS  $1"; passes=$((passes + 1)); }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
check() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then ok "$name"; else bad "$name"; sed 's/^/      /' /tmp/trial.out | tail -12; fi
}
refuse() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then bad "$name (it succeeded)"; sed 's/^/      /' /tmp/trial.out | tail -6; else ok "$name"; fi
}
note() { sed 's/^/      /'; }

PW=remote-trial-pass-7
. /etc/os-release
echo "=== $PRETTY_NAME, kernel $(uname -r)"
case "$ID" in
debian | ubuntu)
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq >/dev/null
	apt-get install -y -qq --no-install-recommends samba smbclient nfs-kernel-server rpcbind curl python3 >/dev/null
	smb=smbd smbpkg=cifs-utils nfspkg=nfs-common
	;;
arch)
	pacman -Sy --noconfirm --needed samba smbclient nfs-utils curl python >/dev/null
	smb=smb smbpkg=cifs-utils nfspkg=nfs-utils
	[ -f /etc/samba/smb.conf ] || printf '[global]\n   workgroup = WORKGROUP\n' >/etc/samba/smb.conf
	;;
*) echo "unknown system $ID"; exit 2 ;;
esac

# --- diskyard
install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
install -m 0644 "$here/diskyard.service" "$here/diskyard-volume@.service" /etc/systemd/system/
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
	curl -s -m 60 -o /tmp/resp.json -w '%{http_code}' -X "$1" -H "Authorization: Bearer $KA" -H 'Content-Type: application/json' ${3:+--data "$3"} "$A/$2"
}
want() { # want STATUS METHOD PATH [BODY] [TEXT]: that status, and TEXT in the body
	c=$(code "$2" "$3" "${4:-}")
	[ "$c" = "$1" ] || { echo "got $c: $(cat /tmp/resp.json)"; return 1; }
	[ -z "${5:-}" ] || grep -q -- "$5" /tmp/resp.json || { cat /tmp/resp.json; return 1; }
}
jv() { # jv PATH EXPR: GET PATH, then python over its JSON "d"
	curl -s -m 60 -H "Authorization: Bearer $KA" "$A/$1" >/tmp/jv.json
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
# share NAME PATH SMB NFS: alice rw over SMB, 127.0.0.1 rw over NFS (root not squashed)
share() {
	echo "{\"revision\":$(revision),\"share\":{\"name\":\"$1\",\"path\":\"$2\",\"comment\":\"\",\"smb\":{\"enabled\":$3,\"browseable\":true,\"access\":\"private\",\"users\":{\"alice\":\"rw\"},\"forceUser\":\"\",\"forceGroup\":\"\",\"createMask\":\"\",\"directoryMask\":\"\"},\"nfs\":{\"enabled\":$4,\"clients\":[{\"host\":\"127.0.0.1\",\"readOnly\":false,\"squash\":\"none\",\"anonUid\":null,\"anonGid\":null,\"async\":false}],\"fsid\":0}}}"
}
ID_SMB='srv-remote\x2dsmb'
ID_NFS='srv-remote\x2dnfs'
enc() { python3 -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1], safe=""))' "$1"; }
smbbody() { # smbbody PASSWORD [extra JSON]
	echo "{\"protocol\":\"smb\",\"server\":\"127.0.0.1\",\"share\":\"nasphotos\",\"subfolder\":\"\",\"user\":\"alice\",\"domain\":\"\",\"password\":\"$1\",\"mountPoint\":\"/srv/remote-smb\",\"readOnly\":false,\"allowExec\":false,\"onDemand\":false,\"version\":\"\",\"owner\":\"alice\",\"group\":\"users\"${2:-}}"
}
nothing_left() { # nothing_left FOLDER UNIT: no unit, no credentials file, no folder
	! ls /etc/systemd/system | grep -q "^$2\.\(auto\)\?mount$" && ! ls /var/lib/diskyard/secrets 2>/dev/null | grep -q '^remote-' && ! test -e "$1"
}

echo "--- the other server: a Samba share and an NFS export on this machine"
check "add user alice" want 204 POST users "{\"name\":\"alice\",\"password\":\"$PW\"}"
mkdir -p /srv/nas/photos /srv/nas/export
echo "from the nas" >/srv/nas/photos/hello.txt
printf '#!/bin/sh\necho ran\n' >/srv/nas/photos/run.sh; chmod 755 /srv/nas/photos/run.sh
chown -R alice /srv/nas/photos
echo "exported" >/srv/nas/export/data.txt
check "share nasphotos over SMB" want 200 POST shares "$(share nasphotos /srv/nas/photos true false)"
check "share nasexport over NFS" want 200 POST shares "$(share nasexport /srv/nas/export false true)"

echo "--- before the helper unit and the mount helpers"
check "the page says the helper unit is missing" jv remotes 'not d["helper"]["installed"] and "diskyard-remote@.service" in d["helper"]["message"]'
if ! command -v mount.cifs >/dev/null; then
	check "the page names $smbpkg for SMB" jv remotes "not d['tools']['smb']['installed'] and '$smbpkg' in d['tools']['smb']['package']"
fi
install -m 0644 "$here/diskyard-remote@.service" /etc/systemd/system/
systemctl daemon-reload
check "systemd-analyze verify: the helper unit" systemd-analyze verify /etc/systemd/system/diskyard-remote@.service
case "$ID" in
debian | ubuntu) apt-get install -y -qq --no-install-recommends cifs-utils nfs-common >/dev/null ;;
arch) pacman -S --noconfirm --needed cifs-utils nfs-utils >/dev/null ;;
esac
check "both helpers are now found" jv remotes 'd["helper"]["installed"] and d["tools"]["smb"]["installed"] and d["tools"]["nfs"]["installed"]'

echo "--- SMB: a wrong password, then the right one"
check "a wrong password is refused with the hint" want 422 POST remotes "$(smbbody wrong-password)" 'refused the user name or password'
check "and nothing is left behind" nothing_left /srv/remote-smb "$ID_SMB"
check "add the SMB folder" want 201 POST remotes "$(smbbody "$PW")"
check "it is a cifs mount of //127.0.0.1/nasphotos" sh -c 'findmnt -n -o FSTYPE,SOURCE /srv/remote-smb | grep -Eq "^(cifs|smb3) +//127.0.0.1/nasphotos$"'
check "its options are the fixed ones" sh -c 'findmnt -n -o OPTIONS /srv/remote-smb | tee /dev/stderr | grep -q nosuid && findmnt -n -o OPTIONS /srv/remote-smb | grep -q nodev && findmnt -n -o OPTIONS /srv/remote-smb | grep -q noexec'
check "the unit says it is diskyard's and uses a credentials file" sh -c "head -1 '/etc/systemd/system/$ID_SMB.mount' | grep -q 'Generated by diskyard' && grep -q 'credentials=/var/lib/diskyard/secrets/remote-' '/etc/systemd/system/$ID_SMB.mount'"
check "systemd-analyze verify: the generated unit" systemd-analyze verify "/etc/systemd/system/$ID_SMB.mount"
check "systemd-escape agrees with the unit's name" sh -c "test \"\$(systemd-escape --path /srv/remote-smb)\" = '$ID_SMB'"
check "the credentials file is root's alone" sh -c 'f=$(ls /var/lib/diskyard/secrets/remote-*); test "$(stat -c "%U %a" $f)" = "root 600"'
check "files read here, belonging to alice" sh -c 'grep -q "from the nas" /srv/remote-smb/hello.txt && test "$(stat -c %U /srv/remote-smb/hello.txt)" = alice'
check "a write here reaches the other server" sh -c 'echo new >/srv/remote-smb/written.txt && grep -q new /srv/nas/photos/written.txt'
refuse "noexec: a program there does not run" /srv/remote-smb/run.sh
check "the sandboxed service sees the mount" sh -c "nsenter -t \$(systemctl show -p MainPID --value diskyard) -m findmnt /srv/remote-smb"
check "the API shows it connected, with its size" jv remotes '[r for r in d["remotes"] if r["mountPoint"] == "/srv/remote-smb"][0]["state"] == "connected" and [r for r in d["remotes"] if r["mountPoint"] == "/srv/remote-smb"][0]["sizeBytes"] > 0'

echo "--- an edit keeps the password"
check "read-only, without the password" want 200 PUT "remotes/$(enc "$ID_SMB")" "$(smbbody '' ',"readOnly":true' | sed 's/"password":"",//')"
check "it is mounted again, read-only" sh -c 'findmnt -n -o OPTIONS /srv/remote-smb | grep -Eq "(^|,)ro(,|$)"'
refuse "a write now fails" sh -c 'echo x >/srv/remote-smb/ro.txt'
check "connect when first used: an automount point" want 200 PUT "remotes/$(enc "$ID_SMB")" "$(smbbody '' ',"onDemand":true' | sed 's/"password":"",//')"
check "only autofs until it is used" sh -c 'findmnt -n -o FSTYPE /srv/remote-smb | grep -qx autofs'
check "opening it connects" sh -c 'grep -q "from the nas" /srv/remote-smb/hello.txt && findmnt -n -o FSTYPE /srv/remote-smb | grep -Eq "cifs|smb3"'
check "a server change without a password is refused" want 422 PUT "remotes/$(enc "$ID_SMB")" "$(smbbody '' ',"server":"localhost"' | sed 's/"password":"",//')" 'typed again'

echo "--- NFS"
check "an export this server may not mount is refused with the hint" want 422 POST remotes '{"protocol":"nfs","server":"127.0.0.1","export":"/srv/nas/nothere","mountPoint":"/srv/remote-nfs","readOnly":false,"allowExec":false,"onDemand":false,"version":""}' "Couldn't connect"
check "and nothing is left behind" nothing_left /srv/remote-nfs "$ID_NFS"
check "add the NFS folder, version 4.2" want 201 POST remotes '{"protocol":"nfs","server":"127.0.0.1","export":"/srv/nas/export","mountPoint":"/srv/remote-nfs","readOnly":false,"allowExec":false,"onDemand":false,"version":"4.2"}'
check "an nfs4 mount, hard, nosuid, nodev, noexec" sh -c 'findmnt -n -o FSTYPE,OPTIONS /srv/remote-nfs | tee /dev/stderr | grep -Eq "^nfs4? .*vers=4.2.*hard" && findmnt -n -o OPTIONS /srv/remote-nfs | grep -q noexec'
check "its file reads here" grep -q exported /srv/remote-nfs/data.txt

echo "--- shares on a remote folder"
check "SMB on the NFS folder is allowed, with the warning" want 200 POST shares "$(share onremote /srv/remote-nfs true false)" 'travels twice'
check "NFS on it is refused, with the reason" want 422 PUT shares/onremote "$(share onremote /srv/remote-nfs true true)" 're-export it'
check "removing it while shared is refused, naming the share" want 409 DELETE "remotes/$(enc "$ID_NFS")" '' 'onremote'

echo "--- the server goes away"
systemctl stop "$smb"
umount -l /srv/remote-smb 2>/dev/null; systemctl stop "$ID_SMB.mount" 2>/dev/null
start=$(date +%s)
check "the API answers within 15 seconds" jv 'remotes?refresh=1' 'True'
check "and it took that long at most" sh -c "test \$((\$(date +%s) - $start)) -le 15"
check "opening the folder fails instead of hanging" sh -c 'timeout 90 cat /srv/remote-smb/hello.txt; test $? -ne 124'
check "diskyard remote check exits 1" sh -c '! diskyard remote check >/dev/null'
systemctl start "$smb"
check "connect brings it back" want 200 POST "remotes/$(enc "$ID_SMB")/connect"
check "and it reads again" grep -q "from the nas" /srv/remote-smb/hello.txt
systemctl stop nfs-server
check "with NFS down, the problem is failed: share onremote cannot be reached" sh -c 'sleep 1; curl -s -m 60 -H "Authorization: Bearer '"$KA"'" "'"$A"'/remotes?refresh=1" >/dev/null; curl -s -m 60 -H "Authorization: Bearer '"$KA"'" "'"$A"'/health" | grep -q "shares-down"'
systemctl start nfs-server
want 200 POST "remotes/$(enc "$ID_NFS")/connect" >/dev/null

echo "--- refusals"
mkdir -p /srv/fstabbed /srv/byhand
echo '//192.0.2.10/x /srv/fstabbed cifs noauto 0 0' >>/etc/fstab
check "an fstab line for the folder is refused, naming its line" want 422 POST remotes "$(smbbody "$PW" | sed 's|/srv/remote-smb|/srv/fstabbed|')" 'line'
sed -i '\|/srv/fstabbed|d' /etc/fstab
printf '[Mount]\nWhat=//192.0.2.10/x\nWhere=/srv/byhand\nType=cifs\n' >'/etc/systemd/system/srv-byhand.mount'
check "a unit written by hand is refused, naming it" want 422 POST remotes "$(smbbody "$PW" | sed 's|/srv/remote-smb|/srv/byhand|')" 'srv-byhand.mount'
check "and the by-hand unit is untouched" grep -q 192.0.2.10 /etc/systemd/system/srv-byhand.mount
rm /etc/systemd/system/srv-byhand.mount
mkdir -p /srv/full && echo x >/srv/full/f
check "a folder with files in it is refused" want 422 POST remotes "$(smbbody "$PW" | sed 's|/srv/remote-smb|/srv/full|')" 'not empty'
check "an exec switch with an option smuggled in the share is refused" want 422 POST remotes "$(smbbody "$PW" | sed 's|"nasphotos"|"nasphotos,exec"|; s|/srv/remote-smb|/srv/other|')" 'share name'

echo "--- the command line"
check "remote list shows both" sh -c 'diskyard remote list | grep -q /srv/remote-smb && diskyard remote list | grep -q /srv/remote-nfs'
check "remote add reads the password from stdin" sh -c "echo '$PW' | diskyard remote add /srv/cli-smb --smb //127.0.0.1/nasphotos --user alice --owner alice --group users --read-only"
check "remote rm" diskyard remote rm /srv/cli-smb
check "remote add refuses a password as an argument" sh -c "! diskyard remote add /srv/cli-x --smb //127.0.0.1/nasphotos --user alice --password '$PW' 2>/dev/null"

echo "--- removal"
check "delete share onremote" want 200 DELETE shares/onremote
check "remove the NFS folder" want 204 DELETE "remotes/$(enc "$ID_NFS")"
check "remove the SMB folder" want 204 DELETE "remotes/$(enc "$ID_SMB")"
check "no units, credentials or folders are left" sh -c "nothing_left() { ! ls /etc/systemd/system | grep -q 'remote' && ! ls /var/lib/diskyard/secrets 2>/dev/null | grep -q '^remote-' && ! test -e \$1; }; nothing_left /srv/remote-smb && nothing_left /srv/remote-nfs"
check "the other server's files are untouched" sh -c 'grep -q "from the nas" /srv/nas/photos/hello.txt && grep -q exported /srv/nas/export/data.txt'

echo "--- the password is nowhere it must not be"
check "not in the audit log, the record, the state, the journal or a unit" sh -c "! grep -rqs -- '$PW' /var/lib/diskyard/audit.log /var/lib/diskyard/remotes.json /var/lib/diskyard/state.json /etc/systemd/system && ! journalctl --no-pager -q | grep -q -- '$PW'"
check "the audit log has add, change, connect and remove" sh -c 'for a in remote.add remote.change remote.connect remote.remove; do grep -q "$a" /var/lib/diskyard/audit.log || exit 1; done'
journalctl -u 'diskyard-remote@*' --no-pager | grep -E 'Failed|denied' | cut -d' ' -f5- | tail -4 | note

echo "=== $passes passed, $fails failed"
[ "$fails" -eq 0 ]
