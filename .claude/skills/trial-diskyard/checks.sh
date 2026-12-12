#!/bin/bash
# checks.sh: runs as root inside a throwaway VM (see ./trial). It installs
# diskyard the way the README says, under the packaged systemd units, and then
# uses it the way a person would: real Samba and NFS clients, real disks.
# It changes the machine it runs on. Never run it anywhere you want to keep.
set -u
export LC_ALL=C
T=/root/t
B=http://127.0.0.1:8480
PW=trial-share-pw1
pass=0; fail=0
export B PW

section() { echo "=== $*"; }
note() { echo "      $*"; }
ok() { pass=$((pass + 1)); echo "ok    $1"; }
bad() { fail=$((fail + 1)); echo "FAIL  $1"; [ -n "${2:-}" ] && echo "$2" | tail -12 | sed 's/^/      /'; }
# check NAME CMD...: passes when the command succeeds.
check() { local n=$1 out; shift; if out=$("$@" 2>&1); then ok "$n"; else bad "$n" "$out"; fi; }
# refuse NAME CMD...: passes when the command fails.
refuse() { local n=$1 out; shift; if out=$("$@" 2>&1); then bad "$n" "$out"; else ok "$n"; fi; }
# api METHOD PATH [JSON]: prints the body; fails on HTTP 400 and above.
api() {
  local m=$1 p=$2; shift 2
  if [ $# -gt 0 ]; then
    curl -sS --fail-with-body -X "$m" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d "$1" "$B$p"
  else
    curl -sS --fail-with-body -X "$m" -H "Authorization: Bearer $KEY" "$B$p"
  fi
}
# plan JSON: plans a storage operation, confirms it and runs it.
plan() {
  local p
  p=$(api POST /api/v1/storage/plan "$1") || { echo "$p"; return 1; }
  api POST /api/v1/storage/execute "$(echo "$p" | jq '{planId, confirmPhrase}')"
}
# dev N: the device path of the Nth extra disk.
dev() { lsblk -dno PATH,SERIAL | awk -v s="DYTRIAL$1" '$2 == s { print $1 }'; }
# wait_for SECONDS CMD...: retries until the command succeeds.
wait_for() { local n=$1 i; shift; for i in $(seq "$n"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done; "$@"; }
smb() { smbclient "//127.0.0.1/$1" -U "$2" -c "$3"; }
export -f api plan dev wait_for smb

section "install"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null 2>&1
apt-get install -y -qq samba smbclient cifs-utils nfs-kernel-server nfs-common acl attr jq curl \
  restic btrfs-progs mdadm lvm2 smartmontools >/tmp/apt.log 2>&1 || { echo "FAIL  packages"; tail -5 /tmp/apt.log; exit 1; }
apt-get install -y -qq samba-vfs-modules >/dev/null 2>&1
apt-get install -y -qq snapraid mergerfs >/dev/null 2>&1
install -m 0755 $T/diskyard $T/diskyardd /usr/local/bin/
install -m 0644 $T/diskyardd.service $T/diskyard-web.service /etc/systemd/system/
sh $T/postinst configure >/dev/null
systemctl daemon-reload
systemctl enable --now diskyardd diskyard-web >/dev/null 2>&1
check "diskyardd is running" systemctl is-active diskyardd
check "diskyard-web is running" systemctl is-active diskyard-web
check "the web console answers" wait_for 20 curl -sf $B/api/v1/session
webpid=$(systemctl show -p MainPID --value diskyard-web)
check "the web process runs as _diskyard" test "$(stat -c %U /proc/$webpid)" = _diskyard
check "the web process has no capabilities" grep -q 'CapEff:\s*0000000000000000' /proc/$webpid/status
check "the agent socket is root:_diskyard 660" test "$(stat -c '%U:%G %a' /run/diskyard/agent.sock)" = "root:_diskyard 660"
refuse "another user can't reach the agent" runuser -u nobody -- curl -sf --unix-socket /run/diskyard/agent.sock -X POST http://agent/rpc/users/list
check "setup adds the include line" bash -c 'runuser -u _diskyard -- diskyard setup && grep -q "include = /etc/samba/diskyard.conf" /etc/samba/smb.conf'
KEY=$(runuser -u _diskyard -- diskyard key add trial --scopes admin | jq -r .token)
export KEY
check "an API key signs in" api GET /api/v1/status
refuse "no key, no access" curl -sf $B/api/v1/shares
check "first-run password gives a session cookie" bash -c 'curl -sS -D - -o /dev/null -H "Content-Type: application/json" -d "{\"password\":\"trial-admin-pw1\"}" $B/api/v1/auth/setup | grep -qi "^set-cookie:.*HttpOnly"'
refuse "the password can't be set twice" curl -sf -H 'Content-Type: application/json' -d '{"password":"another-pw-123"}' $B/api/v1/auth/setup
check "status sees Samba and the include" bash -c 'api GET /api/v1/status | jq -e ".host.smb.active and .host.includeActive"'

section "users and SMB"
check "create a user" api POST /api/v1/users "{\"name\":\"alice\",\"password\":\"$PW\"}"
check "the user is in Samba" bash -c 'pdbedit -L | grep -q "^alice:"'
check "create a folder" api POST /api/v1/folders '{"path":"/srv/docs","owner":"alice","mode":"2770"}'
check "folder owner and mode" test "$(stat -c '%U %a' /srv/docs)" = "alice 2770"
check "set an ACL" api PUT /api/v1/folders/perms '{"path":"/srv/docs","acl":[{"kind":"user","name":"alice","perm":"rwx"}],"recursive":false}'
check "the ACL is on disk" bash -c 'getfacl -p /srv/docs | grep -q "^user:alice:rwx"'
DOCS='{"name":"docs","path":"/srv/docs","smb":{"enabled":true,"browseable":true,"access":"private","users":{"alice":"rw"},"recycleBin":true,"recycleRetentionDays":14,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}'
check "create a private share" api POST /api/v1/shares "$DOCS"
check "Samba accepts the generated file" testparm -s /etc/samba/diskyard.conf
check "the user writes a file over SMB" bash -c 'smb docs "alice%$PW" "put /etc/hostname h.txt" && test -s /srv/docs/h.txt'
refuse "a wrong password is refused" smb docs "alice%wrong-password" "ls"
refuse "a guest is refused" smbclient //127.0.0.1/docs -N -c ls
check "a deleted file goes to the recycle bin" bash -c 'smb docs "alice%$PW" "del h.txt" && find /srv/docs/.recycle -name h.txt | grep -q .'
check "an old revision is refused" bash -c 'test "$(curl -s -o /dev/null -w "%{http_code}" -X PUT -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -d "{\"name\":\"docs\",\"path\":\"/srv/docs\",\"revision\":0,\"smb\":{\"enabled\":true,\"browseable\":true,\"access\":\"public\",\"recycleBin\":false,\"timeMachine\":false,\"windowsAcls\":false,\"audit\":false},\"nfs\":{\"enabled\":false}}" $B/api/v1/shares/docs)" = 409'
(sleep 8 | smbclient //127.0.0.1/docs -U "alice%$PW" >/dev/null 2>&1 &)
clients() { api GET /api/v1/clients | jq -e '[.. | objects | select(.protocol? == "smb" and .share? == "docs" and .username? == "alice")] | length > 0'; }
export -f clients
if wait_for 6 clients; then ok "the connected client is listed"; else bad "the connected client is listed" "$(api GET /api/v1/clients; smbstatus -j 2>&1 | head -40)"; fi

section "NFS"
mkdir -p /srv/nfs /mnt/t-nfs; echo "hello nfs" > /srv/nfs/hello.txt
NFS='{"name":"nfsdata","path":"/srv/nfs","smb":{"enabled":false,"browseable":false,"access":"public","recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":true,"clients":[{"host":"127.0.0.1","readOnly":false,"squash":"none","async":false}]}}'
check "create an NFS share" api POST /api/v1/shares "$NFS"
check "the kernel exports it" bash -c 'exportfs -v | grep -q "^/srv/nfs"'
check "mount it over NFS v4 and read" bash -c 'mount -t nfs4 127.0.0.1:/srv/nfs /mnt/t-nfs && grep -q "hello nfs" /mnt/t-nfs/hello.txt'
check "write over NFS" bash -c 'echo w > /mnt/t-nfs/w.txt && test -s /srv/nfs/w.txt'
umount /mnt/t-nfs 2>/dev/null

section "agent policy"
refuse "a share outside the share roots is refused" api POST /api/v1/shares '{"name":"etc","path":"/etc","smb":{"enabled":true,"browseable":true,"access":"public","recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}'
refuse "permissions outside the share roots are refused" api PUT /api/v1/folders/perms '{"path":"/etc","mode":"0777","recursive":false}'
check "/etc is untouched" test "$(stat -c %a /etc)" = 755
cfg=$(api GET /api/v1/config)
api PUT /api/v1/config "$(echo "$cfg" | jq '{config: (. + {sambaInclude: "/root/evil.conf", shareRoots: ["/srv", "/mnt", "/root"]})}')" >/dev/null 2>&1
api POST /api/v1/shares/apply >/dev/null 2>&1
check "the web config can't move the Samba file" bash -c '! test -e /root/evil.conf && grep -q "^\[docs\]" /etc/samba/diskyard.conf'
refuse "the web config can't widen the share roots" api POST /api/v1/folders '{"path":"/root/widened"}'
api PUT /api/v1/config "$(echo "$cfg" | jq '{config: .}')" >/dev/null 2>&1

section "remote folders"
# The agent makes these mounts. They must be visible here, outside its unit,
# or Samba can't share them; and it must reach the network to make them.
check "mount another server's NFS export" api POST /api/v1/remotes '{"mount":{"name":"rnfs","protocol":"nfs","source":"127.0.0.1:/srv/nfs","mountpoint":"/mnt/rnfs"}}'
check "the NFS mount is visible outside the agent" bash -c 'mountpoint -q /mnt/rnfs && grep -q "hello nfs" /mnt/rnfs/hello.txt'
check "mount another server's SMB share" api POST /api/v1/remotes "{\"mount\":{\"name\":\"rsmb\",\"protocol\":\"smb\",\"source\":\"//127.0.0.1/docs\",\"mountpoint\":\"/mnt/rsmb\",\"username\":\"alice\"},\"password\":\"$PW\"}"
check "the SMB mount is visible outside the agent" mountpoint -q /mnt/rsmb
check "both are listed as mounted" bash -c 'api GET /api/v1/remotes | jq -e "[.. | objects | select(.mountpoint? != null and .mounted == true)] | length == 2"'
for id in $(api GET /api/v1/remotes | jq -r '.. | objects | select(.mountpoint? != null) | .id'); do api DELETE "/api/v1/remotes/$id" >/dev/null 2>&1; done
check "removing them unmounts them" bash -c '! mountpoint -q /mnt/rnfs && ! mountpoint -q /mnt/rsmb'

section "backup and restore"
mkdir -p /srv/backups; echo "keep me" > /srv/docs/keep.txt
RESTIC_REPOSITORY=/srv/backups/repo RESTIC_PASSWORD=$PW restic init >/dev/null 2>&1
job=$(api POST /api/v1/jobs "{\"name\":\"Docs backup\",\"kind\":\"backup.restic\",\"enabled\":true,\"spec\":{\"repo\":\"/srv/backups/repo\",\"paths\":[\"/srv/docs\"],\"keepDaily\":1},\"secret\":\"$PW\"}" | jq -r .id)
check "run a backup job" api POST "/api/v1/jobs/$job/trigger"
check "restic has the snapshot" wait_for 30 bash -c 'test "$(RESTIC_REPOSITORY=/srv/backups/repo RESTIC_PASSWORD=$PW restic snapshots --json | jq length)" = 1'
snap=$(api GET '/api/v1/backups/snapshots?repo=/srv/backups/repo' | jq -r '.snapshots[0].id')
check "restore beside the original" api POST /api/v1/backups/restore "{\"repo\":\"/srv/backups/repo\",\"snapshotId\":\"$snap\",\"targetDir\":\"/srv/backups\"}"
check "the restored file is identical" bash -c 'cmp /srv/docs/keep.txt "$(find /srv/backups/diskyard-restore-* -name keep.txt | head -1)"'

section "disks"
check "all six extra disks are listed" bash -c 'api GET /api/v1/storage | jq -e "[.disks[] | select((.serial // \"\") | startswith(\"DYTRIAL\"))] | length == 6"'
note "disk health as reported: $(api GET /api/v1/storage | jq -c '[.disks[] | {(.name): .health}] | add')"
D1=$(dev 1); D2=$(dev 2); D3=$(dev 3); D4=$(dev 4); D5=$(dev 5); D6=$(dev 6)
export D1 D2 D3 D4 D5 D6

section "Linux RAID"
check "create a mirror" plan "{\"action\":\"create_pool\",\"kind\":\"mdadm\",\"pool\":\"md100\",\"layout\":\"raid1\",\"devices\":[\"$D1\",\"$D2\"]}"
check "the array exists" bash -c 'grep -q "^md100 : active raid1" /proc/mdstat'
check "it is on the Storage page" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"mdadm\" and .name == \"md100\" and (.members | length) == 2)"'
mdadm --stop /dev/md100 >/dev/null 2>&1
check "wipe the first disk" plan "{\"action\":\"wipe_disk\",\"kind\":\"disk\",\"devices\":[\"$D1\"]}"
check "wipe the second disk" plan "{\"action\":\"wipe_disk\",\"kind\":\"disk\",\"devices\":[\"$D2\"]}"
check "the disks are blank" bash -c 'test -z "$(wipefs -n $D1 $D2)"'

section "Btrfs"
check "create a Btrfs mirror" plan "{\"action\":\"create_pool\",\"kind\":\"btrfs\",\"pool\":\"tbtr\",\"layout\":\"raid1\",\"devices\":[\"$D1\",\"$D2\"]}"
check "the filesystem exists" bash -c 'btrfs filesystem show tbtr | grep -q "Total devices 2"'
mkdir -p /mnt/tbtr; mountpoint -q /mnt/tbtr || mount LABEL=tbtr /mnt/tbtr 2>/dev/null
check "it is mounted" mountpoint -q /mnt/tbtr
check "it is on the Storage page with both disks" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"btrfs\" and .name == \"tbtr\" and (.members | length) == 2)"'
check "scrub it" plan '{"action":"scrub_pool","kind":"btrfs","pool":"tbtr","mountpoint":"/mnt/tbtr"}'
check "the scrub finished without errors" bash -c 'btrfs scrub status /mnt/tbtr | grep -q "Status: *finished" && btrfs scrub status /mnt/tbtr | grep -q "no errors found"'
btrfs subvolume create /mnt/tbtr/snapshare >/dev/null 2>&1; echo v1 > /mnt/tbtr/snapshare/a.txt
check "share a Btrfs folder" api POST /api/v1/shares '{"name":"snapshare","path":"/mnt/tbtr/snapshare","smb":{"enabled":true,"browseable":true,"access":"public","recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}'
check "take a snapshot" api POST /api/v1/shares/snapshare/snapshots '{"snapName":"t1"}'
echo v2 > /mnt/tbtr/snapshare/a.txt
check "the snapshot keeps the old file" grep -q v1 /mnt/tbtr/snapshare/.snapshots/t1/a.txt
check "the snapshot is listed" bash -c 'api GET /api/v1/shares/snapshare/snapshots | jq -e ".. | objects | select(.name? == \"t1\")"'
check "delete the snapshot" bash -c 'api DELETE /api/v1/shares/snapshare/snapshots/t1 && ! test -e /mnt/tbtr/snapshare/.snapshots/t1'

section "LVM"
check "create a volume group" plan "{\"action\":\"create_pool\",\"kind\":\"lvm\",\"pool\":\"tvg\",\"devices\":[\"$D6\"]}"
check "the volume group exists" vgs tvg
check "it is on the Storage page" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"lvm\" and .name == \"tvg\")"'

section "SnapRAID and mergerfs"
if ! command -v snapraid >/dev/null || ! command -v mergerfs >/dev/null; then
  echo "SKIP  snapraid or mergerfs is not packaged for this system"
else
  mkdir -p /mnt/disk1 /mnt/disk2 /mnt/parity1 /mnt/pool
  for p in "$D3 /mnt/disk1" "$D4 /mnt/disk2" "$D5 /mnt/parity1"; do set -- $p; mkfs.ext4 -q -F "$1" && mount "$1" "$2"; done
  mkdir -p /mnt/disk1/media /mnt/disk2/media
  head -c 3M /dev/urandom > /mnt/disk1/media/one.bin; head -c 2M /dev/urandom > /mnt/disk2/media/two.bin
  printf '%s\n' 'parity /mnt/parity1/snapraid.parity' 'content /var/snapraid.content' 'content /mnt/disk1/snapraid.content' \
    'data d1 /mnt/disk1/' 'data d2 /mnt/disk2/' 'exclude /lost+found/' > /etc/snapraid.conf
  mergerfs -o allow_other,cache.files=off,category.create=mfs,minfreespace=20M,inodecalc=path-hash,noforget /mnt/disk1:/mnt/disk2 /mnt/pool
  check "the pool is mounted" mountpoint -q /mnt/pool
  check "SnapRAID is on the Storage page, healthy" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\" and (.members | length) == 3)"'
  check "mergerfs is on the Storage page with its disks and size" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"mergerfs\" and .mountpoint == \"/mnt/pool\" and (.members | length) == 2 and .sizeBytes > 0)"'
  check "sync the array" plan '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'
  check "parity is written and nothing is left to sync" bash -c 'test -s /mnt/parity1/snapraid.parity && snapraid diff >/dev/null'
  check "scrub the array" plan '{"action":"scrub_pool","kind":"snapraid","pool":"snapraid"}'
  POOL='"path":"/mnt/pool/media","smb":{"enabled":true,"browseable":true,"access":"private","users":{"alice":"rw"},"recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false}'
  chown alice /mnt/disk1/media /mnt/disk2/media
  refuse "NFS on the pool without a filesystem id is refused" api POST /api/v1/shares "{\"name\":\"media\",$POOL,\"nfs\":{\"enabled\":true,\"clients\":[{\"host\":\"127.0.0.1\",\"readOnly\":true,\"squash\":\"root\",\"async\":false}]}}"
  check "share the pool over SMB and NFS" api POST /api/v1/shares "{\"name\":\"media\",$POOL,\"nfs\":{\"enabled\":true,\"fsid\":101,\"clients\":[{\"host\":\"127.0.0.1\",\"readOnly\":true,\"squash\":\"root\",\"async\":false}]}}"
  check "write to the pool over SMB" bash -c 'smb media "alice%$PW" "put /etc/hostname new.txt" && ls /mnt/disk?/media/new.txt'
  check "read the pool over NFS" bash -c 'mount -t nfs4 127.0.0.1:/mnt/pool/media /mnt/t-nfs && cmp /mnt/t-nfs/one.bin /mnt/disk1/media/one.bin'
  umount /mnt/t-nfs 2>/dev/null
  api DELETE /api/v1/shares/media >/dev/null 2>&1
  umount /mnt/pool 2>/dev/null; umount /mnt/disk1 2>/dev/null
  check "an unmounted disk shows as a problem" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state != \"online\")"'
  refuse "sync is refused while a disk is unmounted" plan '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'
  check "nothing was written into the empty mount point" test -z "$(ls -A /mnt/disk1)"
  mount "$D3" /mnt/disk1
  check "healthy again once it is mounted" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\")"'
fi

section "logs"
journalctl -u diskyardd -u diskyard-web --no-pager -o cat 2>/dev/null | tail -30 | sed 's/^/      /'
refuse "the journal shows nothing blocked by the sandbox" bash -c 'journalctl -u diskyardd -u diskyard-web --no-pager -o cat | grep -iE "permission denied|operation not permitted|read-only file system"'
check "both services are still running" systemctl is-active diskyardd diskyard-web

section "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
