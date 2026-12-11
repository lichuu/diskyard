#!/bin/sh
# A full trial of diskyard on a real, disposable machine: installs Samba and the
# NFS server, installs diskyard the way the README says (sandboxed systemd unit
# included), then creates users and shares through the API and connects to them
# for real over SMB and NFS.
#
# Run as root on a FRESH throwaway VM, with the diskyard binary and
# diskyard.service next to this script. It installs packages, creates accounts
# and writes Samba and NFS configuration; never run it on a machine you keep.
#
#   sh trial.sh        prints one line per check and exits non-zero on any FAIL
set -u
here=$(cd "$(dirname "$0")" && pwd)
fails=0
ok() { echo "PASS  $1"; }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
check() { # check "name" command...
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then ok "$name"; else bad "$name"; sed 's/^/      /' /tmp/trial.out | tail -8; fi
}
refuse() { # refuse "name" command...   passes when the command fails
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then bad "$name (it succeeded)"; else ok "$name"; fi
}

. /etc/os-release
echo "=== $PRETTY_NAME, kernel $(uname -r)"
case "$ID" in
debian | ubuntu)
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq >/dev/null
	apt-get install -y -qq --no-install-recommends samba smbclient nfs-kernel-server curl restic borgbackup python3 smartmontools attr acl >/dev/null
	# The recycle bin module: a separate package before Samba 4.20.
	apt-get install -y -qq --no-install-recommends samba-vfs-modules >/dev/null 2>&1 || true
	smb=smbd
	;;
arch)
	pacman -Sy --noconfirm --needed samba smbclient nfs-utils curl restic borg python smartmontools acl >/dev/null
	smb=smb
	;;
*) echo "unsupported distribution $ID"; exit 2 ;;
esac
echo "=== $(smbd --version)"

install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
install -m 0644 "$here/diskyard.service" /etc/systemd/system/diskyard.service
install -m 0644 "$here/diskyard-smart.service" /etc/systemd/system/diskyard-smart.service
mkdir -p /srv/scans /srv/media
chgrp users /srv/scans /srv/media && chmod 2775 /srv/scans /srv/media

check "passwd writes the config" sh -c 'echo trial-admin-pass | diskyard passwd'
# Plain HTTP on loopback for curl; a real install keeps secure cookies on.
sed -i 's/"secure_cookies": true/"secure_cookies": false/' /etc/diskyard/config.json
check "setup adds the include line" diskyard setup
check "setup is idempotent" sh -c 'diskyard setup | grep -q "already includes"'
check "testparm accepts smb.conf with the include" testparm -s
systemctl daemon-reload
check "samba starts" systemctl enable --now "$smb"
check "nfs server starts" systemctl enable --now nfs-server
check "diskyard starts under the sandboxed unit" systemctl enable --now diskyard
sleep 1

A=http://127.0.0.1:8480/api
J=/tmp/trial.jar
rm -f $J
# api METHOD PATH [JSON]  -> prints "<status> <body>"
api() {
	if [ $# -ge 3 ]; then
		curl -s -b $J -c $J -X "$1" -H 'Content-Type: application/json' -d "$3" -w '\n%{http_code}' "$A/$2"
	else
		curl -s -b $J -c $J -X "$1" -w '\n%{http_code}' "$A/$2"
	fi | awk '{a[NR]=$0} END {printf "%s ", a[NR]; for (i=1;i<NR;i++) printf "%s", a[i]; print ""}'
}
expect() { # expect "name" STATUS METHOD PATH [JSON]
	name=$1; want=$2; shift 2
	got=$(api "$@")
	case "$got" in "$want "*) ok "$name" ;; *) bad "$name: wanted $want, got $got" ;; esac
}
revision() { api GET state | sed 's/^[0-9]* //; s/.*"revision":\([0-9]*\).*/\1/'; }

expect "state needs a session" 401 GET state
expect "wrong password is refused" 401 POST login '{"password":"nope-nope"}'
expect "login" 204 POST login '{"password":"trial-admin-pass"}'
check "status sees the services" sh -c "curl -s -b $J $A/state | grep -q '\"samba\":{\"installed\":true,\"active\":\"active\",\"unit\":\"$smb\",\"enabled\":\"enabled\",\"canStart\":false}' && curl -s -b $J $A/state | grep -q '\"nfs\":{\"installed\":true,\"active\":\"active\"' && curl -s -b $J $A/state | grep -q '\"includePresent\":true'"

expect "add user scanner" 204 POST users '{"name":"scanner","password":"scan-pass-1"}'
expect "add user reader" 204 POST users '{"name":"reader","password":"read-pass-1"}'
check "system account cannot log in" sh -c 'getent passwd scanner | grep -q "diskyard share user" && getent passwd scanner | grep -q nologin'
check "samba knows the user" sh -c 'pdbedit -L | grep -q "^scanner:"'
expect "root cannot be made a share user" 422 POST users '{"name":"root","password":"long-enough-1"}'

# Share accounts for people who sign in: the link an admin makes, kept beside
# the state file. There is no provider here, so nobody takes it.
expect "link a share user to an address" 204 PUT users/reader/person '{"email":"reader@example.com"}'
check "the links file is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/people.json)" = "root 600"'
check "the user list says who it waits for" sh -c "curl -s -b $J $A/state | grep -q '\"person\":{\"email\":\"reader@example.com\",\"signedIn\":false'"
expect "a second link to the same address is refused" 422 PUT users/scanner/person '{"email":"reader@example.com"}'
expect "the admin password is not a person" 404 GET me/share-account
check "command line unlinks" diskyard user unlink reader
check "command line links" diskyard user link reader reader@example.com
check "command line lists the person" sh -c 'diskyard user list | grep -q "reader@example.com"'
expect "unlink" 204 DELETE users/reader/person

share='{"name":"scans","path":"/srv/scans","comment":"Trial share","smb":{"enabled":true,"browseable":true,"access":"private","users":{"scanner":"rw","reader":"ro"},"forceUser":"","forceGroup":"users","createMask":"0664","directoryMask":"0775"},"nfs":{"enabled":true,"clients":[{"host":"127.0.0.1","readOnly":false,"squash":"none","anonUid":null,"anonGid":null,"async":false}],"fsid":0}}'
expect "path outside the share roots is refused" 422 POST shares '{"revision":0,"share":{"name":"etc","path":"/etc","comment":"","smb":{"enabled":true,"browseable":true,"access":"public","users":{},"forceUser":"","forceGroup":"","createMask":"","directoryMask":""},"nfs":{"enabled":false,"clients":[],"fsid":0}}}'
expect "create share over SMB and NFS" 200 POST shares "{\"revision\":0,\"share\":$share}"
expect "stale revision is refused" 409 POST shares "{\"revision\":0,\"share\":$share}"
check "generated samba file has the section" grep -q '^\[scans\]' /etc/samba/diskyard.conf
check "generated exports file has the path" grep -q '^/srv/scans 127.0.0.1(rw' /etc/exports.d/diskyard.exports
check "kernel exports the path" sh -c 'exportfs -v | grep -q /srv/scans'

echo hello-from-smb >/tmp/up.txt
check "SMB: writer signs in and writes" smbclient //127.0.0.1/scans -U 'scanner%scan-pass-1' -c 'put /tmp/up.txt up.txt'
check "SMB: file landed with the forced group" sh -c 'test "$(stat -c %G /srv/scans/up.txt)" = users && grep -q hello-from-smb /srv/scans/up.txt'
check "SMB: reader signs in and reads" smbclient //127.0.0.1/scans -U 'reader%read-pass-1' -c 'get up.txt /tmp/down.txt'
refuse "SMB: reader cannot write" smbclient //127.0.0.1/scans -U 'reader%read-pass-1' -c 'put /tmp/up.txt nope.txt'
refuse "SMB: wrong password is refused" smbclient //127.0.0.1/scans -U 'scanner%wrong-pass' -c ls
refuse "SMB: guest is refused on a private share" smbclient //127.0.0.1/scans -N -c ls

mkdir -p /mnt/trial
check "NFS: mounts" mount -t nfs -o vers=4,timeo=50,retrans=2 127.0.0.1:/srv/scans /mnt/trial
check "NFS: reads the file written over SMB" grep -q hello-from-smb /mnt/trial/up.txt
check "NFS: writes" sh -c 'echo hello-from-nfs > /mnt/trial/nfs.txt && grep -q hello-from-nfs /srv/scans/nfs.txt'
umount /mnt/trial 2>/dev/null

expect "change the password" 204 PUT users/scanner/password '{"password":"scan-pass-2"}'
refuse "SMB: old password stops working" smbclient //127.0.0.1/scans -U 'scanner%scan-pass-1' -c ls
check "SMB: new password works" smbclient //127.0.0.1/scans -U 'scanner%scan-pass-2' -c ls

public='{"name":"media","path":"/srv/media","comment":"","smb":{"enabled":true,"browseable":true,"access":"public","users":{},"forceUser":"","forceGroup":"","createMask":"","directoryMask":""},"nfs":{"enabled":false,"clients":[],"fsid":0}}'
expect "create a public share" 200 POST shares "{\"revision\":$(revision),\"share\":$public}"
check "SMB: guest lists a public share" smbclient //127.0.0.1/media -N -c ls

expect "user on a share cannot be deleted" 409 DELETE users/scanner
echo '# edited by hand' >>/etc/samba/diskyard.conf
check "drift is reported" sh -c "curl -s -b $J $A/state | grep -q '\"inSync\":false'"
expect "re-apply rewrites the files" 200 POST apply "{\"revision\":$(revision)}"
refuse "hand edit is gone" grep -q 'edited by hand' /etc/samba/diskyard.conf

# --- folders, created by the service inside its sandbox
expect "API: create a folder under a share root" 204 POST folders '{"path":"/srv/projects","group":"users","mode":"2775"}'
check "folder exists with the group and mode asked for" sh -c 'test "$(stat -c "%G %a" /srv/projects)" = "users 2775"'
got=$(api POST folders '{"path":"/etc/diskyard-nope","group":"users","mode":"2775"}')
case "$got" in 4*) ok "API: a folder outside the share roots is refused" ;; *) bad "API: folder outside the share roots: got $got" ;; esac
refuse "nothing was created outside the share roots" test -e /etc/diskyard-nope

# --- folder permissions, changed by the service inside its sandbox, and a
# share user gaining and losing access over SMB because of them
groupadd -f permtrial
check "CLI: folder add for the permissions trial" diskyard folder add /srv/permtest --group users --mode 2775
perm='{"name":"permtest","path":"/srv/permtest","comment":"","smb":{"enabled":true,"browseable":true,"access":"private","users":{"reader":"rw"},"forceUser":"","forceGroup":"","createMask":"","directoryMask":""},"nfs":{"enabled":false,"clients":[],"fsid":0}}'
expect "a private share for reader" 200 POST shares "{\"revision\":$(revision),\"share\":$perm}"
check "SMB: reader lists the share at first" smbclient //127.0.0.1/permtest -U 'reader%read-pass-1' -c ls
expect "API: give the folder to group permtrial, nothing for everyone else" 200 PUT folders/permissions '{"path":"/srv/permtest","change":{"group":"permtrial","groupCan":"rw","othersCan":"none"}}'
check "the folder has the group and mode asked for" sh -c 'test "$(stat -c "%G %a" /srv/permtest)" = "permtrial 2770"'
refuse "SMB: reader is locked out by the folder" smbclient //127.0.0.1/permtest -U 'reader%read-pass-1' -c ls
check "the page warns that the share allows reader but the folder does not" sh -c "curl -s -b $J '$A/folders/permissions?path=/srv/permtest' | grep -q 'reader is allowed into share permtest, but this folder does not let reader in.'"
expect "API: give reader read and write, and what is made inside" 200 PUT folders/permissions '{"path":"/srv/permtest","change":{"grant":[{"kind":"user","name":"reader","can":"rw"}],"defaultGrant":[{"kind":"user","name":"reader","can":"rw"}]}}'
check "getfacl reads what the sandboxed service wrote" sh -c 'getfacl -cp /srv/permtest | grep -qx "user:reader:rwx" && getfacl -cp /srv/permtest | grep -qx "default:user:reader:rwx" && getfacl -cp /srv/permtest | grep -qx "mask::rwx"'
check "SMB: reader is back in, and writes" smbclient //127.0.0.1/permtest -U 'reader%read-pass-1' -c 'put /tmp/up.txt reader.txt'
check "the new file inherited reader's entry" sh -c 'getfacl -cp /srv/permtest/reader.txt | grep -q "^user:reader:rw-"'
expect "API: take reader off again" 200 PUT folders/permissions '{"path":"/srv/permtest","change":{"revoke":[{"kind":"user","name":"reader"}]}}'
refuse "SMB: reader is locked out again" smbclient //127.0.0.1/permtest -U 'reader%read-pass-1' -c ls
mkdir -p /srv/permtest/sub && echo x >/srv/permtest/sub/a.txt && ln -sf /etc/hostname /srv/permtest/host-link && ln -sfn /etc /srv/permtest/etc-link
# A file with a second name outside the folder (a hard link): left alone
# unless asked for.
echo x >/srv/permtest/sub/linked.txt && chmod 640 /srv/permtest/sub/linked.txt && ln -f /srv/permtest/sub/linked.txt /srv/linked-outside.txt
check "API: the preview counts the hard link" sh -c "curl -s -b $J -H 'Content-Type: application/json' -d '{\"path\":\"/srv/permtest\",\"change\":{\"othersCan\":\"r\"},\"recursive\":true}' $A/folders/permissions/preview | grep -q '\"hardLinks\":1'"
expect "API: the same change to everything inside" 200 PUT folders/permissions '{"path":"/srv/permtest","change":{"othersCan":"r"},"recursive":true}'
for i in $(seq 20); do api GET folders/permissions/run | grep -q '"outcome":"running"' || break; sleep 1; done
check "the run finished" sh -c "curl -s -b $J $A/folders/permissions/run | grep -q '\"outcome\":\"done\"'"
check "everything inside changed; the links and what they point to did not" sh -c 'stat -c %a /srv/permtest/sub | grep -q "5$" && stat -c %a /srv/permtest/sub/a.txt | grep -q "4$" && test "$(stat -c %a /etc)" = 755 && test "$(stat -c %G /etc/hostname)" = root && ! getfacl -cp /etc | grep -q reader'
check "the hard-linked file was left as it was, under both names" sh -c 'test "$(stat -c %a /srv/permtest/sub/linked.txt)" = 640 && test "$(stat -c %a /srv/linked-outside.txt)" = 640'
check "an admin reads which file was left" sh -c "curl -s -b $J $A/folders/permissions/run | grep -q 'sub/linked.txt'"
KP=$(diskyard key add trial-perms-viewer 2>/dev/null)
check "a viewer key reads how many, not which" sh -c "curl -s -H 'Authorization: Bearer $KP' $A/folders/permissions/run >/tmp/perms-viewer.json && grep -q '\"hardLinks\":1' /tmp/perms-viewer.json && ! grep -q linked /tmp/perms-viewer.json"
check "nor in the audit log" sh -c "curl -s -H 'Authorization: Bearer $KP' '$A/audit?limit=20' | grep -q 'admins can see them' && ! curl -s -H 'Authorization: Bearer $KP' '$A/audit?limit=20' | grep -q linked.txt"
diskyard key rm trial-perms-viewer >/dev/null
expect "API: the same change, hard links too" 200 PUT folders/permissions '{"path":"/srv/permtest","change":{"othersCan":"r"},"recursive":true,"hardLinks":true}'
for i in $(seq 20); do api GET folders/permissions/run | grep -q '"outcome":"running"' || break; sleep 1; done
check "now the file changed, under its other name too" sh -c 'test "$(stat -c %a /srv/linked-outside.txt)" = 644'
rm -f /srv/linked-outside.txt
expect "API: a link is refused" 422 PUT folders/permissions '{"path":"/srv/permtest/etc-link","change":{"othersCan":"none"}}'
expect "API: a share root is refused" 422 PUT folders/permissions '{"path":"/srv","change":{"othersCan":"none"}}'
expect "API: root is never given a folder" 422 PUT folders/permissions '{"path":"/srv/permtest","change":{"owner":"root"}}'
check "CLI: folder perms says it in words" sh -c 'diskyard folder perms /srv/permtest | grep -q "group permtrial: read and write"'
check "the audit log has the before and after" sh -c 'grep "\"action\":\"folder.perms\"" /var/lib/diskyard/audit.log | grep -q "before: owner root"'
expect "delete the permissions trial share" 200 DELETE "shares/permtest?revision=$(revision)"

# --- the command line, while the service is running (both take the same lock)
check "CLI: status" sh -c 'diskyard status | grep -qi samba'
check "CLI: share list shows the share made in the browser" sh -c 'diskyard share list | grep -q scans'
check "CLI: folder add" diskyard folder add /srv/bin-test --group users --mode 2770
check "CLI: folder has the mode asked for" sh -c 'test "$(stat -c "%G %a" /srv/bin-test)" = "users 2770"'
check "CLI: share add with a recycle bin" diskyard share add bin --path /srv/bin-test --rw scanner --force-group users --recycle-bin
check "the service sees the share the CLI made" sh -c "curl -s -b $J $A/state | grep -q '\"name\":\"bin\"'"
check "testparm accepts the recycle bin share" sh -c 'testparm -s 2>/dev/null | grep -q "recycle:repository"'
check "SMB: write then delete on the recycle bin share" smbclient //127.0.0.1/bin -U 'scanner%scan-pass-2' -c 'put /tmp/up.txt gone.txt; del gone.txt'
check "SMB: the deleted file is in the recycle bin" sh -c 'find /srv/bin-test/.recycle -name "gone.txt*" | grep -q .'

# --- Time Machine (beta): the share, real smbd, and the announcement to Macs
# through Avahi, read by the sandboxed service (D-Bus to avahi-daemon).
check "CLI: folder add for Time Machine" diskyard folder add /srv/tm --group users --mode 2770
refuse "CLI: Time Machine on a public share is refused" diskyard share add tm2 --path /srv/media --public --time-machine
refuse "CLI: Time Machine with a recycle bin is refused" diskyard share set bin --time-machine
check "CLI: share add for Time Machine" diskyard share add tm --path /srv/tm --rw scanner --force-group users --time-machine --time-machine-max-gb 5
check "testparm accepts the Time Machine share" sh -c 'testparm -s 2>/dev/null | grep -q "fruit:time machine max size = 5G"'
check "SMB: the Time Machine share takes a file and a stream" sh -c "smbclient //127.0.0.1/tm -U 'scanner%scan-pass-2' -c 'put /tmp/up.txt tm.txt; put /tmp/up.txt tm.txt:extra; allinfo tm.txt' | grep -q ':extra:'"
check "SMB: the Time Machine share reports the 5G cap as its size" sh -c "smbclient //127.0.0.1/tm -U 'scanner%scan-pass-2' -c ls | grep -q '5242880 blocks of size 1024'"
check "API: without Avahi running the service says what to do" sh -c "curl -s -b $J '$A/smb/timemachine?share=tm' | tee /dev/stderr | grep -q '\"state\":\"blocked\"'"
case "$ID" in
debian | ubuntu) apt-get install -y -qq --no-install-recommends avahi-daemon avahi-utils >/dev/null ;;
arch) pacman -S --noconfirm --needed avahi >/dev/null ;;
esac
check "avahi-daemon starts" systemctl enable --now avahi-daemon
check "samba restarts, as the service told us" systemctl restart "$smb"
sleep 3
check "mDNS: Samba announces the Time Machine share" sh -c 'avahi-browse --resolve --parsable --terminate _adisk._tcp | tee /dev/stderr | grep -q "adVN=tm,"'
check "API: the sandboxed service sees the announcement" sh -c "curl -s -b $J '$A/smb/timemachine?share=tm' | tee /dev/stderr | grep -q '\"state\":\"advertised\"'"
check "CLI: share time-machine says it is announced" sh -c 'diskyard share time-machine tm | grep -q "is announcing tm"'
check "CLI: folder add for a second Time Machine share" diskyard folder add /srv/tm3 --group users --mode 2770
check "CLI: a second Time Machine share while Samba runs" diskyard share add tm3 --path /srv/tm3 --rw scanner --time-machine
check "API: Samba has not announced it, and the service says to restart" sh -c "curl -s -b $J $A/smb/timemachine | tee /dev/stderr | grep -q '\"state\":\"restart\"'"
check "CLI: share rm the second Time Machine share" diskyard share rm tm3
check "CLI: dry run changes nothing" sh -c 'diskyard share add dry --path /srv/media --public --dry-run >/dev/null && ! diskyard share list | grep -q "^dry"'

# --- who is connected, read by the sandboxed service
# smbclient stays connected for as long as its input stays open.
# The list is read at most once every 10 seconds, so wait past that.
(echo ls; sleep 25) | smbclient //127.0.0.1/scans -U 'scanner%scan-pass-2' >/dev/null 2>&1 &
sleep 12
check "API: connected clients shows the open SMB session" sh -c "curl -s -b $J $A/clients | tee /dev/stderr | grep -q scanner"
check "CLI: clients shows the open SMB session" sh -c '{ diskyard clients; smbstatus --json | head -c 1500; } | tee /dev/stderr | grep -q scanner'
wait

# --- disk health: the sandboxed service cannot open a disk, so a refresh
# starts diskyard-smart.service, which reads them in its own sandbox and
# writes /var/lib/diskyard/smart.json. QEMU disks have no SMART, so each
# disk reads "unsupported" with no error: a definite answer, never a missing
# device or a refusal, and not a fault in /api/health.
# A finished oneshot forgets its exit time, so count its runs in the journal.
smartruns() { journalctl -u diskyard-smart.service --no-pager | grep -c "diskyard-smart.service: Deactivated successfully"; }
before=$(smartruns)
sleep 11 # a refresh within 10 s of the last read reuses it
expect "API: storage" 200 GET 'storage?refresh=1'
sleep 1
check "the refresh ran diskyard-smart.service, and it succeeded" sh -c "test \"\$(journalctl -u diskyard-smart.service --no-pager | grep -c 'diskyard-smart.service: Deactivated successfully')\" -gt '$before' && systemctl show -p Result --value diskyard-smart.service | grep -qx success"
check "its report is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/smart.json)" = "root 600"'
check "so is its LVM report, written in the same run" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/lvm.json)" = "root 600" && ! test /var/lib/diskyard/lvm.json -nt /var/lib/diskyard/smart.json'
curl -s -b $J "$A/storage" >/tmp/storage.json
cat >/tmp/smart.py <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
bad = ("No such device", "No such file", "ermission denied", "not permitted", "could not open",
       "has not reported", "not installed", "could not be started", "does not list", "could not be read",
       "hasn't reported", "couldn't start", "doesn't list", "couldn't read", "couldn't list")
ok = bool(d["disks"])
for x in d["disks"] or []:
    h = x["health"]
    print(x["path"], x["transport"] or "-", "|", h and h["status"], "|", h and h["error"])
    ok = ok and h is not None and not any(b in h["error"] for b in bad)
    # A QEMU disk has no SMART: unsupported, no reason, no numbers.
    ok = ok and h is not None and h["status"] == "unsupported" and h["error"] == "" and h["temperatureC"] is None
for s in d["sources"]:
    if s["name"] == "smartctl":
        print("smartctl source:", s)
        ok = ok and s["error"] == ""
for a in d["alerts"] or []:
    print("alert:", a["key"], a["text"])
    ok = ok and not a["key"].startswith("storage:smart-reader:")
sys.exit(0 if ok else 1)
PY
check "API: every QEMU disk reads unsupported (no SMART), read through the helper" python3 /tmp/smart.py /tmp/storage.json
python3 /tmp/smart.py /tmp/storage.json | sed 's/^/      /'
# smartctl's own output for the first disk, for the parser's fixtures.
first=$(lsblk -dno PATH,TYPE | awk '$2 == "disk" {print $1; exit}')
smartctl --json=c --nocheck=standby --info --health --attributes "$first" | cut -c1-1500 | sed 's/^/      /'
echo "      exit status: $(smartctl --json=c --nocheck=standby --info --health --attributes "$first" >/dev/null; echo $?)"
curl -s -b $J "$A/health" >/tmp/health.json
check "API: health does not call storage unreadable because of disks without SMART" python3 -c "
import json
d = json.load(open('/tmp/health.json'))
for p in d['problems']:
    print(p['key'], '|', p['message'])
assert not any(p['key'] == 'storage:unreadable' or p['key'].startswith('disk:') for p in d['problems'])"
check "CLI: storage" diskyard storage
check "the terminal's own read and the helper's agree" sh -c 'diskyard storage --json >/tmp/storage-cli.json && python3 -c "
import json
a, b = (json.load(open(f)) for f in (\"/tmp/storage.json\", \"/tmp/storage-cli.json\"))
h = lambda d: [(x[\"path\"], x[\"health\"] and x[\"health\"][\"status\"], x[\"health\"] and x[\"health\"][\"error\"]) for x in d[\"disks\"]]
print(h(a)); print(h(b)); assert h(a) == h(b)"'
refuse "no permission errors in the helper's journal" sh -c 'journalctl -u diskyard-smart.service --no-pager | grep -Ei "permission denied|operation not permitted|read-only file system"'
journalctl -u diskyard-smart.service --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -6 | sed 's/^/      /'
mv /etc/systemd/system/diskyard-smart.service /root/smart.away && systemctl daemon-reload
sleep 11
check "API: without the helper unit, storage says it is not installed" sh -c "curl -s -b $J '$A/storage?refresh=1' | grep -q 'The unit diskyard-smart.service is not installed'"
mv /root/smart.away /etc/systemd/system/diskyard-smart.service && systemctl daemon-reload

# --- storage, alerts, the audit log, MCP
check "CLI: alerts" diskyard alerts
expect "API: audit log" 200 GET 'audit?limit=20'
check "audit log is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/audit.log)" = "root 600"'
check "audit log has the browser and the CLI changes" sh -c 'diskyard log -n 100 --json | grep -q scans && diskyard log -n 100 --json | grep -q "\"cli\""'
refuse "audit log holds no password" grep -q 'scan-pass\|trial-admin-pass' /var/lib/diskyard/audit.log
check "MCP: lists its tools and reads the status" sh -c 'printf "%s\n%s\n%s\n" "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\",\"capabilities\":{},\"clientInfo\":{\"name\":\"trial\",\"version\":\"0\"}}}" "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}" "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}" | diskyard mcp | grep -q get_status'
refuse "MCP: no changing tools without --allow-changes" sh -c 'printf "%s\n%s\n" "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\",\"capabilities\":{},\"clientInfo\":{\"name\":\"trial\",\"version\":\"0\"}}}" "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}" | diskyard mcp | grep -q "\"name\":\"create_share\""'
check "CLI: share rm" diskyard share rm bin
check "CLI: share rm leaves the files" test -d /srv/bin-test/.recycle
check "CLI: share rm the Time Machine share" diskyard share rm tm
check "CLI: share rm leaves the backups" test -f /srv/tm/tm.txt

# --- extra Samba options and the two presets, with the audit log read
# from the journal by the sandboxed service
check "CLI: an extra option, Windows permissions and the audit log" diskyard share set scans --option "veto files=/*.tmp/" --windows-acls --audit
check "testparm accepts them, in diskyard's module order" sh -c 'testparm -s 2>/dev/null | tee /dev/stderr | grep -q "vfs objects = full_audit acl_xattr" && testparm -s 2>/dev/null | grep -q "veto files = /\*.tmp/"'
check "SMB: writes still work with Windows permissions" smbclient //127.0.0.1/scans -U 'scanner%scan-pass-2' -c 'put /tmp/up.txt audited.txt'
refuse "SMB: a vetoed name cannot be written" smbclient //127.0.0.1/scans -U 'scanner%scan-pass-2' -c 'put /tmp/up.txt junk.tmp'
check "the file kept a Windows access list" sh -c 'getfattr -n security.NTACL /srv/scans/audited.txt >/dev/null 2>&1 || python3 -c "import os; os.getxattr(\"/srv/scans/audited.txt\", \"security.NTACL\")"'
# The audit log records folders made, renames and deletions (not a file
# written: Samba has no operation for that apart from every open).
check "SMB: make a folder, rename a file, delete both" smbclient //127.0.0.1/scans -U 'scanner%scan-pass-2' -c 'mkdir audit-dir; rename audited.txt audit-renamed.txt; del audit-renamed.txt; rmdir audit-dir'
check "the journal has the audit lines, as smbd_audit" sh -c 'for i in 1 2 3 4 5 6 7 8 9 10; do journalctl -q --no-pager -t smbd_audit | grep -q "scanner|[^|]*|scans|renameat|ok|" && { journalctl -q --no-pager -t smbd_audit | tail -4; exit 0; }; sleep 1; done; echo "nothing under smbd_audit; the journal of the last two minutes says:"; journalctl -q --no-pager --since -2min -o short | grep -i -e audit -e scans | tail -6; exit 1'
# Paths relative to the share; a folder Samba makes under a temporary name
# and renames (newer Samba does) is one mkdirat line of its real name.
curl -s -b $J "$A/shares/scans/audit?lines=50" >/tmp/audit.json
check "API: the share's audit log shows the folder made and the rename" sh -c 'cat /tmp/audit.json; grep -q "\"operation\":\"mkdirat\",\"result\":\"ok\",\"path\":\"audit-dir\"" /tmp/audit.json && grep -q "\"operation\":\"renameat\",\"result\":\"ok\",\"path\":\"audited.txt|audit-renamed.txt\"" /tmp/audit.json && ! grep -q TMPNAME /tmp/audit.json'
check "API: the command it gives finds the same lines by hand" sh -c "curl -s -b $J '$A/shares/scans/audit?lines=50' | python3 -c 'import json, sys; print(json.load(sys.stdin)[\"command\"])' >/tmp/auditcmd; cat /tmp/auditcmd; sh /tmp/auditcmd | grep -q 'scans|unlinkat|ok|.*audit-dir'"
check "CLI: share audit" sh -c 'diskyard share audit scans | tee /dev/stderr | grep -q "scanner .*mkdirat .*audit-dir"'
expect "API: an option outside the list is refused" 422 POST preview '{"share":{"name":"scans","path":"/srv/scans","smb":{"enabled":true,"browseable":true,"access":"public","users":{},"extra":{"root preexec":"/bin/true"}},"nfs":{"enabled":false,"clients":[]}},"original":"scans"}'
check "CLI: options and presets off again" diskyard share set scans --no-option "veto files" --windows-acls=false --audit=false

# --- disconnect: the sandboxed service closes open sessions with smbcontrol
(echo ls; sleep 30) | smbclient //127.0.0.1/scans -U 'scanner%scan-pass-2' >/dev/null 2>&1 &
smbpid=$!
sleep 3
check "API: the share's clients name the open session" sh -c "curl -s -b $J $A/shares/scans/clients | tee /dev/stderr | grep -q '\"users\":\[\"scanner\"\]'"
python3 - "$A" "$J" <<'PY' >/tmp/put.json
import json, sys, http.cookiejar, urllib.request
jar = http.cookiejar.MozillaCookieJar(sys.argv[2]); jar.load()
o = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))
st = json.load(o.open(sys.argv[1] + "/state"))
sh = [s for s in st["shares"] if s["name"] == "scans"][0]
sh["comment"] = "closed for a while"
print(json.dumps({"revision": st["revision"], "share": sh, "disconnect": True}))
PY
api PUT shares/scans "$(cat /tmp/put.json)" >/tmp/put.out
check "API: change the share and close its sessions" sh -c 'cat /tmp/put.out; grep -q "\"closed\":true" /tmp/put.out'
sleep 2
refuse "the session no longer has the share open" sh -c 'smbstatus -S 2>/dev/null | grep -q "^scans "'
check "the disconnect is in the audit log" sh -c 'diskyard log -n 20 --json | grep -q share.disconnect'
kill $smbpid 2>/dev/null; wait $smbpid 2>/dev/null

# --- start a stopped service from the API
systemctl disable --now nfs-server >/dev/null 2>&1
check "status says NFS is stopped, and that it can be started" sh -c "curl -s -b $J $A/state | grep -q '\"canStart\":true'"
expect "API: start NFS" 200 POST services/nfs/start
check "NFS runs and starts at boot" sh -c 'systemctl is-active nfs-server && systemctl is-enabled nfs-server'
check "the kernel exports the share again" sh -c 'exportfs -v | grep -q /srv/scans'
expect "API: an unknown service is refused" 404 POST services/ftp/start

# --- import a share written by hand in smb.conf and /etc/exports
mkdir -p /srv/handmade && chgrp users /srv/handmade && chmod 2775 /srv/handmade
cp /etc/samba/smb.conf /tmp/smb.conf.before
python3 - <<'PY'
p = "/etc/samba/smb.conf"
lines = open(p).read().split("\n")
i = next(n for n, l in enumerate(lines) if l.strip().startswith("include") and "diskyard.conf" in l)
lines[i:i] = ["[handmade]", "\tpath = /srv/handmade", "\tvalid users = scanner", "\tread only = no", "\thide dot files = no", ""]
open(p, "w").write("\n".join(lines))
PY
echo '/srv/handmade 127.0.0.1(rw,sync,no_subtree_check)' >>/etc/exports
exportfs -ra; systemctl reload "$smb" 2>/dev/null || systemctl restart "$smb"
api GET import >/tmp/import.out
check "API: import preview finds the hand-written share, ready" python3 -c "
import json; d = json.loads(open('/tmp/import.out').read().split(' ', 1)[1]); print(d)
it = [x for x in d['items'] if x['name'] == 'handmade'][0]
assert it['status'] == 'ready' and it['nfs'] and it['share']['smb']['extra'].get('hide dot files') == 'no', it"
check "CLI: import --dry-run" sh -c 'diskyard import --dry-run | grep -q "handmade: ready"'
expect "API: import it" 200 POST import "{\"revision\":$(revision),\"names\":[\"handmade\"]}"
check "the generated file has it" grep -q '^\[handmade\]' /etc/samba/diskyard.conf
check "status names the lines to remove" sh -c 'diskyard status | grep -q "still defined by hand: handmade"'
cp /tmp/smb.conf.before /etc/samba/smb.conf
sed -i '\|^/srv/handmade |d' /etc/exports
check "re-apply after removing the hand-written lines" diskyard apply
check "status is clean again" sh -c 'diskyard status | grep -q "no share is also defined by hand"'
check "SMB: the imported share works" smbclient //127.0.0.1/handmade -U 'scanner%scan-pass-2' -c 'put /tmp/up.txt imported.txt'
check "NFS: the kernel exports it once" sh -c 'test "$(exportfs -v | grep -c "^/srv/handmade")" = 1'
check "CLI: share rm handmade" diskyard share rm handmade

# --- a line added by hand for a folder diskyard exports: exportfs reports a
# duplicate, saves go on, and status names the line
mkdir -p /srv/twice
echo '/srv/twice 127.0.0.1(rw,sync,no_subtree_check)' >>/etc/exports
check "CLI: an NFS share of a folder /etc/exports exports too" diskyard share add twice --path /srv/twice --no-smb --nfs 127.0.0.1
check "status names the hand-written line" sh -c 'diskyard status | tee /dev/stderr | grep -q "still defined by hand: twice"'
check "a later save goes on while the line stays" diskyard share set twice --comment "exported twice"
check "NFS: the kernel exports it" sh -c 'exportfs -v | grep -q "^/srv/twice"'
sed -i '\|^/srv/twice |d' /etc/exports
check "CLI: share rm twice" diskyard share rm twice

# --- hand-written exports lines exportfs refuses (a folder that is gone, an
# unknown option): exportfs -ra exits 1 on every reload, yet diskyard's saves
# go on with a warning, and status and health name the file and line
echo '/srv/gone-by-hand 127.0.0.1(rw,sync,no_subtree_check)' >>/etc/exports
echo '/srv/handmade 127.0.0.2(rw,bogus)' >>/etc/exports
refuse "exportfs -ra fails on the hand-written lines" exportfs -ra
check "CLI: a save goes on beside them, with a warning naming the line" sh -c 'diskyard share set scans --comment "beside broken lines" 2>&1 | tee /dev/stderr | grep -q "exportfs refuses line [0-9]* of /etc/exports, a file diskyard did not write"'
check "NFS: the kernel still exports the share" sh -c 'exportfs -v | grep -q /srv/scans'
check "status names the missing folder's line" sh -c 'diskyard status | tee /dev/stderr | grep -q "exports /srv/gone-by-hand, which does not exist"'
check "status keeps exportfs's word on the bad option" sh -c 'diskyard status | grep -q "unknown keyword"'
check "health has them as problems" sh -c "curl -s -b $J $A/health | tee /dev/stderr | grep -q 'files:exports:/etc/exports:'"
sed -i '\|^/srv/gone-by-hand |d; \|^/srv/handmade 127.0.0.2|d' /etc/exports
check "status drops both once the lines are gone" sh -c '! diskyard status | grep -q -e gone-by-hand -e "unknown keyword"'
check "a save after the fix is clean" sh -c '! diskyard share set scans --comment "Trial share" 2>&1 | grep -q warning'

# --- trusted_proxies: X-Forwarded-For names the client in the journal only
# when the peer is a listed proxy
curl -s -o /dev/null -H 'X-Forwarded-For: 192.0.2.50' -H 'Content-Type: application/json' -d '{"password":"nope-nope"}' $A/login
refuse "without trusted_proxies the header is ignored" sh -c 'journalctl -u diskyard --no-pager | grep -q "login from 192.0.2.50"'
python3 - <<'PY2'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["trusted_proxies"] = ["127.0.0.1", "::1"]
json.dump(c, open(p, "w"), indent=2)
PY2
systemctl restart diskyard; sleep 1
check "login through a trusted proxy" sh -c "curl -s -c $J -o /dev/null -w '%{http_code}' -H 'X-Forwarded-For: 203.0.113.9, 192.0.2.51' -H 'Content-Type: application/json' -d '{\"password\":\"trial-admin-pass\"}' $A/login | grep -q 204"
check "the journal names the client, not the proxy or the forged entry" sh -c 'journalctl -u diskyard --no-pager | grep -q "login from 192.0.2.51: ok" && ! journalctl -u diskyard --no-pager | grep -q "login from 203.0.113.9"'
python3 - <<'PY2'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c.pop("trusted_proxies", None)
json.dump(c, open(p, "w"), indent=2)
PY2
systemctl restart diskyard; sleep 1
expect "login again" 204 POST login '{"password":"trial-admin-pass"}'

# --- live updates: a stream from the sandboxed service sees the next change
curl -s -N -b $J --max-time 30 $A/events >/tmp/events.out 2>/dev/null &
evpid=$!
sleep 1
expect "delete share scans" 200 DELETE "shares/scans?revision=$(revision)"
sleep 1
kill $evpid 2>/dev/null; wait $evpid 2>/dev/null
check "live updates: hello, then a state event after the change" sh -c 'cat /tmp/events.out; grep -q "^event: hello" /tmp/events.out && grep -q "^event: state" /tmp/events.out'
refuse "SMB: deleted share is gone" smbclient //127.0.0.1/scans -U 'scanner%scan-pass-2' -c ls
refuse "kernel no longer exports the path" sh -c 'exportfs -v | grep -q /srv/scans'
check "files in the folder were left alone" test -f /srv/scans/up.txt
expect "delete user scanner" 204 DELETE users/scanner
refuse "system account is removed" getent passwd scanner
# --- Web Push: the key, a subscription, and a real send to Google's push
# service (the endpoint is no real device, so it answers with an HTTP error;
# any HTTP answer proves the sandboxed service reaches it over HTTPS)
check "push: available, with a public key" sh -c "curl -s -b $J $A/push | tee /dev/stderr | grep -q '\"available\":true,\"publicKey\":\"B'"
check "push: the key file is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/push-vapid.key)" = "root 600"'
pushsub='{"endpoint":"https://fcm.googleapis.com/fcm/send/diskyard-trial-not-a-device","expirationTime":null,"keys":{"p256dh":"BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4","auth":"BTBZMqHH6r4Tts7J_aSIgg"},"label":"Trial"}'
expect "push: subscribe" 201 POST push/subscriptions "$pushsub"
expect "push: the same subscription again changes nothing" 200 POST push/subscriptions "$pushsub"
expect "push: an endpoint on an unknown host is refused" 422 POST push/subscriptions "$(echo "$pushsub" | sed 's#fcm.googleapis.com#push.example.com#')"
check "push: subscriptions file is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/push.json)" = "root 600"'
check "push: a test reaches the push service" sh -c "curl -s -b $J -X POST $A/push/test | tee /dev/stderr | grep -q '\"ok\":true\|HTTP [0-9]'"
pushid=$(curl -s -b $J $A/push | sed -n 's/.*"subscriptions":\[{"id":"\([^"]*\)".*/\1/p')
if [ -n "$pushid" ]; then
	expect "push: unsubscribe" 204 DELETE "push/subscriptions/$pushid"
else
	ok "push: the push service said the trial subscription is gone, and it was forgotten"
fi
check "push: subscribe and test are in the audit log" sh -c 'diskyard log -n 100 --json | grep -q push.subscribe && diskyard log -n 100 --json | grep -q push.test'
refuse "push: the endpoint is not in the journal" sh -c 'journalctl -u diskyard --no-pager | grep -q diskyard-trial-not-a-device'
refuse "push: the endpoint is not in the audit log" grep -q diskyard-trial-not-a-device /var/lib/diskyard/audit.log

expect "logout" 204 POST logout
expect "session is gone" 401 GET state
expect "live updates need a session" 401 GET events

# --- API keys and MCP over HTTP, against the running service
# code METHOD PATH [CURL ARGS...]  -> prints the HTTP status only
code() { m=$1; p=$2; shift 2; curl -s -o /tmp/trial.body -w '%{http_code}' -X "$m" "$@" "http://127.0.0.1:8480$p"; }
K=$(diskyard key add trial-viewer 2>/dev/null)
check "CLI: key add prints a key" sh -c "echo '$K' | grep -q '^dy_'"
check "keys file is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/keys.json)" = "root 600"'
refuse "keys file holds no key" grep -q "$K" /var/lib/diskyard/keys.json
check "API: a viewer key reads the state" test "$(code GET /api/state -H "Authorization: Bearer $K")" = 200
check "API: a viewer key cannot apply" test "$(code POST /api/apply -H "Authorization: Bearer $K" -H 'Content-Type: application/json' -d '{"revision":0}')" = 403
mcplist='{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
check "MCP over HTTP: tools/list with the key" test "$(code POST /mcp -H "Authorization: Bearer $K" -H 'Content-Type: application/json' -d "$mcplist")" = 200
check "MCP over HTTP: get_status is offered" grep -q '"name":"get_status"' /tmp/trial.body
refuse "MCP over HTTP: create_share is not offered to a viewer key" grep -q '"name":"create_share"' /tmp/trial.body
check "MCP over HTTP: no key is 401" test "$(code POST /mcp -H 'Content-Type: application/json' -d "$mcplist")" = 401
check "CLI: key rm" diskyard key rm trial-viewer
check "API: a revoked key is refused" test "$(code GET /api/state -H "Authorization: Bearer $K")" = 401
check "audit log has the key's lifecycle" sh -c 'diskyard log -n 100 --json | grep -q key.create && diskyard log -n 100 --json | grep -q key.revoke'
refuse "audit log holds no key" grep -q "$K" /var/lib/diskyard/audit.log

# --- OAuth for MCP clients, against the running service: off without a
# public URL, then the whole flow a client and a person go through (the
# person's approval is the UI's API call), the token on /mcp, and revoking
check "OAuth: off without public_url" test "$(code GET /.well-known/oauth-authorization-server)" = 404
python3 - <<'PY2'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["public_url"] = "http://127.0.0.1:8480"
json.dump(c, open(p, "w"), indent=2)
PY2
systemctl restart diskyard; sleep 1
check "OAuth: discovery names the issuer" sh -c "test \"\$(curl -s -o /tmp/trial.body -w '%{http_code}' http://127.0.0.1:8480/.well-known/oauth-authorization-server)\" = 200 && grep -q '\"issuer\":\"http://127.0.0.1:8480\"' /tmp/trial.body"
check "OAuth: a 401 on /mcp points at the resource metadata" sh -c "curl -s -D - -o /dev/null -X POST -H 'Content-Type: application/json' -d '$mcplist' http://127.0.0.1:8480/mcp | grep -qi 'resource_metadata=\"http://127.0.0.1:8480/.well-known/oauth-protected-resource/mcp\"'"
cat >/tmp/oauth-trial.py <<'PY2'
# register, authorize, sign in, approve as a viewer, redeem the code with
# PKCE, then list the tools with the token; leaves the token in a file
import base64, hashlib, http.cookiejar, json, secrets, sys, urllib.error, urllib.parse, urllib.request
B = "http://127.0.0.1:8480"
class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *a): return None
op = urllib.request.build_opener(NoRedirect, urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
def call(method, path, body=None, ctype=None, headers=None):
    req = urllib.request.Request(B + path, data=body.encode() if body is not None else None, method=method)
    if ctype: req.add_header("Content-Type", ctype)
    for k, v in (headers or {}).items(): req.add_header(k, v)
    try:
        r = op.open(req)
    except urllib.error.HTTPError as e:
        r = e
    return r.code, r.headers, r.read().decode()
def need(ok, what):
    if not ok: sys.exit("oauth trial: " + what)
redirect = "http://127.0.0.1:9/callback"
st, _, body = call("POST", "/oauth/register", json.dumps({"client_name": "Trial", "redirect_uris": [redirect]}), "application/json")
need(st == 201, "register %s %s" % (st, body))
cid = json.loads(body)["client_id"]
verifier = secrets.token_urlsafe(32)
challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()
q = urllib.parse.urlencode({"client_id": cid, "redirect_uri": redirect, "response_type": "code", "state": "s1",
    "code_challenge": challenge, "code_challenge_method": "S256", "resource": B + "/mcp"})
st, h, _ = call("GET", "/oauth/authorize?" + q)
loc = h.get("Location", "")
need(st == 302 and loc.startswith("../#/authorize/"), "authorize %s %s" % (st, loc))
rid = loc.rsplit("/", 1)[1]
st, _, body = call("POST", "/api/login", json.dumps({"password": "trial-admin-pass"}), "application/json", {"Origin": B})
need(st == 204, "login %s %s" % (st, body))
st, _, body = call("POST", "/api/oauth/requests/%s/approve" % rid, json.dumps({"role": "viewer"}), "application/json", {"Origin": B})
need(st == 200, "approve %s %s" % (st, body))
back = urllib.parse.urlparse(json.loads(body)["redirect"])
got = urllib.parse.parse_qs(back.query)
need(got.get("state") == ["s1"] and got.get("iss") == [B], "redirect %s" % back.geturl())
form = urllib.parse.urlencode({"grant_type": "authorization_code", "code": got["code"][0], "redirect_uri": redirect,
    "client_id": cid, "code_verifier": verifier, "resource": B + "/mcp"})
st, _, body = call("POST", "/oauth/token", form, "application/x-www-form-urlencoded")
need(st == 200, "token %s %s" % (st, body))
tok = json.loads(body)
need(tok["access_token"].startswith("dya_") and tok["refresh_token"].startswith("dyr_") and tok["scope"] == "viewer", "token shape %s" % sorted(tok))
st, _, body = call("POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/list"}), "application/json",
    {"Authorization": "Bearer " + tok["access_token"]})
need(st == 200 and '"name":"get_status"' in body and '"name":"create_share"' not in body, "tools/list %s" % st)
st, _, _ = call("GET", "/api/state", headers={"Authorization": "Bearer " + tok["access_token"]})
need(st == 401, "an /mcp token on /api gave %s, want 401" % st)
open("/tmp/oauth-trial.token", "w").write(tok["access_token"])
PY2
check "OAuth: register, approve as a viewer, token, tools/list without create_share" python3 /tmp/oauth-trial.py
T=$(cat /tmp/oauth-trial.token 2>/dev/null)
check "OAuth: the file is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/oauth.json)" = "root 600"'
refuse "OAuth: the file holds no token" grep -q "${T:-no-token}" /var/lib/diskyard/oauth.json
check "CLI: oauth list names the app" sh -c 'diskyard oauth list | grep -q "\"Trial\""'
check "audit log has the approval" sh -c 'diskyard log -n 100 --json | grep -q oauth.approve'
G=$(diskyard oauth list --json | python3 -c 'import json, sys; print(json.load(sys.stdin)[0]["id"])')
check "CLI: oauth revoke" diskyard oauth revoke "$G"
check "OAuth: a revoked app's token is refused" test "$(code POST /mcp -H "Authorization: Bearer $T" -H 'Content-Type: application/json' -d "$mcplist")" = 401
check "audit log has the revocation" sh -c 'diskyard log -n 100 --json | grep -q oauth.revoke'
refuse "audit log holds no token" grep -q "${T:-no-token}" /var/lib/diskyard/audit.log
rm -f /tmp/oauth-trial.token
python3 - <<'PY2'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c.pop("public_url", None)
json.dump(c, open(p, "w"), indent=2)
PY2
systemctl restart diskyard; sleep 1
check "OAuth: off again once public_url is gone" test "$(code POST /oauth/register -H 'Content-Type: application/json' -d '{}')" = 404

# --- real backups and a real alert, checked by the sandboxed service
mkdir -p /srv/restic-repo /srv/restic-empty /srv/borg-repo /srv/borg-plain /srv/payload && echo data >/srv/payload/file.txt
printf 'RESTIC_PASSWORD=trial-restic-pass\n' >/etc/diskyard/restic.env
printf 'BORG_PASSPHRASE=trial-borg-pass\n' >/etc/diskyard/borg.env
chmod 600 /etc/diskyard/restic.env /etc/diskyard/borg.env
check "restic: make a repository and a snapshot" sh -c 'export RESTIC_PASSWORD=trial-restic-pass; restic -q -r /srv/restic-repo init && restic -q -r /srv/restic-repo backup /srv/payload && restic -q -r /srv/restic-empty init'
check "borg: make a repository and an archive" sh -c 'export BORG_PASSPHRASE=trial-borg-pass; borg init -e repokey /srv/borg-repo && borg create /srv/borg-repo::first /srv/payload'
check "borg: make an unencrypted repository" sh -c 'borg init -e none /srv/borg-plain && BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes borg create /srv/borg-plain::first /srv/payload'
# A webhook receiver that appends every body it is sent to a file.
cat >/tmp/hook.py <<'PY'
import http.server
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        open("/tmp/hook.out", "ab").write(body + b"\n")
        self.send_response(200); self.end_headers()
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", 9911), H).serve_forever()
PY
python3 /tmp/hook.py &
hookpid=$!
# A mail server that accepts anything and appends each message to a file.
cat >/tmp/smtp.py <<'PY'
import socketserver
class H(socketserver.StreamRequestHandler):
    def say(self, t): self.wfile.write((t + "\r\n").encode())
    def handle(self):
        self.say("220 trial ESMTP")
        data = False
        for raw in self.rfile:
            line = raw.decode("utf-8", "replace").rstrip("\r\n")
            if data:
                if line == ".":
                    data = False; self.say("250 queued")
                else:
                    open("/tmp/mail.out", "a").write(line + "\n")
                continue
            cmd = line.upper()
            if cmd.startswith("EHLO") or cmd.startswith("HELO"): self.say("250 trial")
            elif cmd.startswith("DATA"): data = True; self.say("354 go on")
            elif cmd.startswith("QUIT"): self.say("221 bye"); return
            else: self.say("250 ok")
socketserver.TCPServer.allow_reuse_address = True
socketserver.TCPServer(("127.0.0.1", 2525), H).serve_forever()
PY
python3 /tmp/smtp.py &
smtppid=$!
printf 'http://127.0.0.1:9911/trial-secret-token\n' >/etc/diskyard/hook.url && chmod 600 /etc/diskyard/hook.url
check "config: add backups and alerts" python3 - <<'PY'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["backups"] = [
    {"name": "good", "kind": "restic", "repository": "/srv/restic-repo", "env_file": "/etc/diskyard/restic.env"},
    {"name": "empty", "kind": "restic", "repository": "/srv/restic-empty", "env_file": "/etc/diskyard/restic.env"},
    {"name": "borg", "kind": "borg", "repository": "/srv/borg-repo", "env_file": "/etc/diskyard/borg.env"},
    {"name": "plain", "kind": "borg", "repository": "/srv/borg-plain"},
    {"name": "wrongpass", "kind": "borg", "repository": "/srv/borg-repo", "env_file": "/etc/diskyard/restic.env"},
]
c["alerts"] = {
    "webhooks": [{"name": "trial", "format": "json", "url_file": "/etc/diskyard/hook.url"}],
    "email": {"host": "127.0.0.1", "port": 2525, "tls": "none", "from": "nas@example.com", "to": ["you@example.com"]},
}
json.dump(c, open(p, "w"), indent=2)
PY
check "diskyard restarts with backups and alerts configured" systemctl restart diskyard
sleep 2
KA=$(diskyard key add trial-admin --role admin 2>/dev/null)
bk() { curl -s -H "Authorization: Bearer $KA" "$A/$1"; }
check "API: the service runs the backup checks" sh -c "curl -s -o /dev/null -w '%{http_code}' -X POST -H 'Authorization: Bearer $KA' $A/backups/check | grep -q '^2'"
for i in $(seq 30); do bk backups | grep -q '"checking":true' || break; sleep 2; done
bk backups >/tmp/backups.json
check "restic repository with a fresh snapshot is ok" sh -c "$(command -v python3) -c 'import json,sys; d=json.load(open(\"/tmp/backups.json\")); b=[x for x in d[\"backups\"] if x[\"name\"]==\"good\"][0]; print(b); sys.exit(0 if b[\"state\"]==\"ok\" and b[\"snapshotCount\"]==1 else 1)'"
check "empty restic repository is reported as never backed up" sh -c "$(command -v python3) -c 'import json,sys; d=json.load(open(\"/tmp/backups.json\")); b=[x for x in d[\"backups\"] if x[\"name\"]==\"empty\"][0]; print(b); sys.exit(0 if b[\"state\"]==\"never\" else 1)'"
check "borg repository with a fresh archive is ok" sh -c "$(command -v python3) -c 'import json,sys; d=json.load(open(\"/tmp/backups.json\")); b=[x for x in d[\"backups\"] if x[\"name\"]==\"borg\"][0]; print(b); sys.exit(0 if b[\"state\"]==\"ok\" else 1)'"
check "unencrypted borg repository is refused with advice, not a hang" sh -c "$(command -v python3) -c 'import json,sys; d=json.load(open(\"/tmp/backups.json\")); b=[x for x in d[\"backups\"] if x[\"name\"]==\"plain\"][0]; print(b); sys.exit(0 if b[\"state\"]==\"failed\" and \"BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes\" in b[\"error\"] else 1)'"
check "borg with the wrong passphrase is reported as failed" sh -c "$(command -v python3) -c 'import json,sys; d=json.load(open(\"/tmp/backups.json\")); b=[x for x in d[\"backups\"] if x[\"name\"]==\"wrongpass\"][0]; print(b); sys.exit(0 if b[\"state\"]==\"failed\" else 1)'"
refuse "no backup password in the API answer" grep -q 'trial-restic-pass\|trial-borg-pass' /tmp/backups.json
check "CLI: backups" sh -c 'diskyard backups | grep -q good'
check "API: send a test alert" sh -c "curl -s -X POST -H 'Authorization: Bearer $KA' $A/alerts/test | tee /dev/stderr | grep -q '\"ok\":true'"
check "the webhook received the test alert" sh -c 'sleep 1; grep -qi test /tmp/hook.out'
check "the mail server received the test alert" sh -c 'cat /tmp/mail.out; grep -qi "^Subject:.*" /tmp/mail.out && grep -q "you@example.com" /tmp/mail.out'
# A problem is announced once two checks in a row have seen it: one minute
# after the service starts, then five minutes later.
echo "waiting up to 8 minutes for the alert about the failing backup"
for i in $(seq 96); do grep -q wrongpass /tmp/hook.out 2>/dev/null && break; sleep 5; done
check "the webhook was told about the failing backups" sh -c 'cat /tmp/hook.out; grep -q wrongpass /tmp/hook.out'
refuse "the webhook address is not in the journal or the audit log" sh -c 'journalctl -u diskyard --no-pager | grep -q trial-secret-token || grep -q trial-secret-token /var/lib/diskyard/audit.log'
kill $hookpid $smtppid 2>/dev/null
# --- harder Borg cases, each read by the sandboxed service: a key-file
# repository, one reached over SSH, an unencrypted one once allowed, and one
# that moves. Three rounds, because some only show on a second look.
cat >/tmp/b.py <<'PY'
import json, sys
name, want = sys.argv[1], sys.argv[2]
b = [x for x in json.load(open("/tmp/backups.json"))["backups"] if x["name"] == name][0]
print(b["state"], "|", b["summary"], "|", b["error"])
ok = b["state"] == want and all(t in b["error"] + b["summary"] for t in sys.argv[3:])
sys.exit(0 if ok else 1)
PY
setbackups() { # setbackups 'JSON list'
	python3 - "$1" <<'PY'
import json, sys
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["backups"] = json.loads(sys.argv[1])
json.dump(c, open(p, "w"), indent=2)
PY
}
recheck() {
	systemctl restart diskyard; sleep 2
	curl -s -o /dev/null -X POST -H "Authorization: Bearer $KA" $A/backups/check
	for i in $(seq 40); do bk backups | grep -q '"checking":true' || break; sleep 2; done
	bk backups >/tmp/backups.json
}
envfile() { printf '%s\n' "$@" >"/etc/diskyard/$name.env"; chmod 600 "/etc/diskyard/$name.env"; }
mkdir -p /srv/borg-keyfile /srv/borg-loc1 /srv/borg-ssh /root/.ssh
ssh-keygen -q -t ed25519 -N '' -f /etc/diskyard/borg_ssh_key
cat /etc/diskyard/borg_ssh_key.pub >>/root/.ssh/authorized_keys
ssh-keyscan -t ed25519 127.0.0.1 2>/dev/null >/etc/diskyard/known_hosts
RSH='ssh -i /etc/diskyard/borg_ssh_key -o UserKnownHostsFile=/etc/diskyard/known_hosts -o BatchMode=yes'
check "borg: key-file repository" sh -c 'export BORG_PASSPHRASE=trial-borg-pass; borg init -e keyfile /srv/borg-keyfile && borg create /srv/borg-keyfile::first /srv/payload'
check "borg: repository that will move" sh -c 'export BORG_PASSPHRASE=trial-borg-pass; borg init -e repokey /srv/borg-loc1 && borg create /srv/borg-loc1::first /srv/payload'
check "borg: repository over SSH" env BORG_PASSPHRASE=trial-borg-pass BORG_RSH="$RSH" sh -c 'borg init -e repokey ssh://root@127.0.0.1/srv/borg-ssh && borg create ssh://root@127.0.0.1/srv/borg-ssh::first /srv/payload'
name=plain; envfile 'BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes'
# restic takes its ssh settings only from ssh's own config, so the key and
# known hosts for this one host name go in the system-wide config. It is
# "localhost" here so the Borg check to 127.0.0.1 without a key still has none.
mkdir -p /etc/ssh/ssh_config.d /srv/restic-sftp
ssh-keyscan -t ed25519 localhost 2>/dev/null >>/etc/diskyard/known_hosts
printf 'Host localhost\n\tIdentityFile /etc/diskyard/borg_ssh_key\n\tUserKnownHostsFile /etc/diskyard/known_hosts\n\tBatchMode yes\n' >/etc/ssh/ssh_config.d/diskyard-trial.conf
check "restic: repository over SFTP" env RESTIC_PASSWORD=trial-restic-pass sh -c 'restic -q -r sftp:root@localhost:/srv/restic-sftp init && restic -q -r sftp:root@localhost:/srv/restic-sftp backup /srv/payload'
name=ssh; envfile 'BORG_PASSPHRASE=trial-borg-pass' "BORG_RSH=$RSH"
E=/etc/diskyard
setbackups '[
 {"name":"keyfile","kind":"borg","repository":"/srv/borg-keyfile","env_file":"'$E'/borg.env"},
 {"name":"moved","kind":"borg","repository":"/srv/borg-loc1","env_file":"'$E'/borg.env"},
 {"name":"sshbare","kind":"borg","repository":"ssh://root@127.0.0.1/srv/borg-ssh","env_file":"'$E'/borg.env"},
 {"name":"ssh","kind":"borg","repository":"ssh://root@127.0.0.1/srv/borg-ssh","env_file":"'$E'/ssh.env"},
 {"name":"sftp","kind":"restic","repository":"sftp:root@localhost:/srv/restic-sftp","env_file":"'$E'/restic.env"},
 {"name":"plain","kind":"borg","repository":"/srv/borg-plain","env_file":"'$E'/plain.env"}]'
recheck
check "borg key-file repository: refused with advice about the key file" python3 /tmp/b.py keyfile failed BORG_KEY_FILE
check "borg repository before it moves: ok" python3 /tmp/b.py moved ok
check "borg over SSH with a key outside root's home: ok" python3 /tmp/b.py ssh ok
check "borg over SSH with no key the service can read: failed, not a hang" python3 /tmp/b.py sshbare failed
check "unencrypted borg repository once allowed: ok" python3 /tmp/b.py plain ok
check "restic over SFTP with a key from the system ssh config: ok" python3 /tmp/b.py sftp ok
# Round two: give the key file, move the repository.
check "borg: export the key" env BORG_PASSPHRASE=trial-borg-pass borg key export /srv/borg-keyfile /etc/diskyard/borg-keyfile.key
chmod 600 /etc/diskyard/borg-keyfile.key
name=keyfile; envfile 'BORG_PASSPHRASE=trial-borg-pass' 'BORG_KEY_FILE=/etc/diskyard/borg-keyfile.key'
mv /srv/borg-loc1 /srv/borg-loc2
setbackups '[
 {"name":"keyfile","kind":"borg","repository":"/srv/borg-keyfile","env_file":"'$E'/keyfile.env"},
 {"name":"moved","kind":"borg","repository":"/srv/borg-loc2","env_file":"'$E'/borg.env"}]'
recheck
check "borg key-file repository with BORG_KEY_FILE: ok" python3 /tmp/b.py keyfile ok
check "borg repository that moved: refused with advice" python3 /tmp/b.py moved failed BORG_RELOCATED_REPO_ACCESS_IS_OK
# Round three: say the move was meant, then take the answer away again.
name=moved; envfile 'BORG_PASSPHRASE=trial-borg-pass' 'BORG_RELOCATED_REPO_ACCESS_IS_OK=yes'
setbackups '[{"name":"moved","kind":"borg","repository":"/srv/borg-loc2","env_file":"'$E'/moved.env"}]'
recheck
check "borg repository that moved, once allowed: ok" python3 /tmp/b.py moved ok
setbackups '[{"name":"moved","kind":"borg","repository":"/srv/borg-loc2","env_file":"'$E'/borg.env"}]'
recheck
check "borg remembers the new address after one yes" python3 /tmp/b.py moved ok
refuse "no borg passphrase in the journal" sh -c 'journalctl -u diskyard --no-pager | grep -q trial-borg-pass'
# --- Kopia: a real repository, read through diskyard's own read-only
# connection file. The binary comes from Kopia's release page because no
# distribution packages it.
KV=$(curl -fsSIL -o /dev/null -w '%{url_effective}' https://github.com/kopia/kopia/releases/latest | sed 's|.*/v||')
check "kopia: install $KV" sh -c "curl -fsSL https://github.com/kopia/kopia/releases/download/v$KV/kopia-$KV-linux-x64.tar.gz | tar -xz -C /tmp && install -m 755 /tmp/kopia-$KV-linux-x64/kopia /usr/bin/kopia && kopia --version"
mkdir -p /srv/kopia-repo
export KOPIA_CHECK_FOR_UPDATES=false
check "kopia: make a repository and a snapshot" env KOPIA_PASSWORD=trial-kopia-pass sh -c 'kopia repository create filesystem --path /srv/kopia-repo --config-file /etc/kopia-maker.config >/dev/null 2>&1 && kopia snapshot create /srv/payload --config-file /etc/kopia-maker.config >/dev/null 2>&1'
check "kopia: diskyard's read-only connection" env KOPIA_PASSWORD=trial-kopia-pass sh -c 'kopia repository connect filesystem --path /srv/kopia-repo --config-file /etc/diskyard/kopia.config --readonly --no-persist-credentials >/dev/null 2>&1'
ls -la /etc/diskyard/ | grep -i kopia
name=kopia; envfile 'KOPIA_PASSWORD=trial-kopia-pass'
name=kopiawrong; envfile 'KOPIA_PASSWORD=not-the-password'
name=kopianone; envfile 'KOPIA_CHECK_FOR_UPDATES=false'
KH=$(hostname)
setbackups '[
 {"name":"kgood","kind":"kopia","repository":"'$E'/kopia.config","env_file":"'$E'/kopia.env"},
 {"name":"khost","kind":"kopia","repository":"'$E'/kopia.config","env_file":"'$E'/kopia.env","host":"'$KH'"},
 {"name":"kother","kind":"kopia","repository":"'$E'/kopia.config","env_file":"'$E'/kopia.env","host":"some-other-host"},
 {"name":"kwrong","kind":"kopia","repository":"'$E'/kopia.config","env_file":"'$E'/kopiawrong.env"},
 {"name":"knone","kind":"kopia","repository":"'$E'/kopia.config","env_file":"'$E'/kopianone.env"},
 {"name":"kmissing","kind":"kopia","repository":"'$E'/kopia-absent.config","env_file":"'$E'/kopia.env"}
]'
recheck
check "kopia repository with a fresh snapshot: ok" python3 /tmp/b.py kgood ok
check "kopia, this host only: ok" python3 /tmp/b.py khost ok
check "kopia, a host with no snapshots: never backed up" python3 /tmp/b.py kother never
check "kopia with the wrong password: failed with advice" python3 /tmp/b.py kwrong failed KOPIA_PASSWORD
check "kopia with no password: failed with advice, not a prompt" python3 /tmp/b.py knone failed KOPIA_PASSWORD
check "kopia connection file that does not exist: failed with advice" python3 /tmp/b.py kmissing failed "kopia repository connect"
check "kopia: the folder it holds is listed" sh -c 'grep -o "\"paths\":\[[^]]*\]" /tmp/backups.json | grep -q /srv/payload'
recheck
check "kopia: still ok on a second look" python3 /tmp/b.py kgood ok
refuse "no kopia password in the journal" sh -c 'journalctl -u diskyard --no-pager | grep -q trial-kopia-pass'
check "kopia: the maker can still snapshot after diskyard looked" env KOPIA_PASSWORD=trial-kopia-pass sh -c 'kopia snapshot create /srv/payload --config-file /etc/kopia-maker.config >/dev/null 2>&1'
setbackups '[]'
systemctl restart diskyard; sleep 1
check "CLI: key rm the admin key" diskyard key rm trial-admin

check "service still running" systemctl is-active diskyard
refuse "no sandbox denials or errors in the journal" sh -c 'journalctl -u diskyard --no-pager | grep -Ei "permission denied|operation not permitted|read-only file system|internal:"'
echo "--- diskyard journal"
journalctl -u diskyard --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -25
echo "=== $PRETTY_NAME: $fails failed"
[ "$fails" -eq 0 ]
