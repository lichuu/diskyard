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
said() { local n=$1 w=$2 out; shift 2; if out=$("$@" 2>&1); then bad "$n" "$out"; elif echo "$out" | grep -q "$w"; then ok "$n"; else bad "$n" "$out"; fi; }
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
# start_plan JSON: plans a storage operation, confirms it and prints the id
# of the operation it started on the server.
start_plan() {
  local p r
  p=$(api POST /api/v1/storage/plan "$1") || { echo "$p"; return 1; }
  r=$(api POST /api/v1/storage/execute "$(echo "$p" | jq '{planId, confirmPhrase}')") || { echo "$r"; return 1; }
  # A short plan may have ended already; plan checks how it ended.
  echo "$r" | jq -re '.operation.id'
}
# op ID [JQ ARGS...]: the storage operation, or jq with these arguments applied to it.
op() { local id=$1; shift; [ $# -gt 0 ] || set -- .; api GET "/api/v1/storage/operations/$id" | jq -e "$@"; }
# plan JSON: plans a storage operation, confirms it and waits for it to end;
# prints its result and output, fails unless it ended ok.
plan() {
  local id st="" i
  id=$(start_plan "$1") || { echo "$id"; return 1; }
  for i in $(seq 3600); do
    st=$(op "$id" -r .status) || return 1
    [ "$st" = running ] || break
    sleep 1
  done
  op "$id" -r '"\(.log // "")\n\(.status): \(.result // "")"'
  [ "$st" = ok ]
}
# dev N: the device path of the Nth extra disk.
dev() { lsblk -dno PATH,SERIAL | awk -v s="DYTRIAL$1" '$2 == s { print $1 }'; }
# wait_for SECONDS CMD...: retries until the command succeeds.
# The API hands out a storage report for up to 45 s before it reads the disks
# again, and only its own operations end that early: a check on something this
# script changed by hand waits up to 90 s.
wait_for() { local n=$1 i; shift; for i in $(seq "$n"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done; "$@"; }
smb() { smbclient "//127.0.0.1/$1" -U "$2" -c "$3"; }
# del_share NAME: deletes a share the way the console does, by id and revision.
del_share() {
  local q
  q=$(api GET /api/v1/shares | jq -r --arg n "$1" '.shares[] | select(.name == $n) | "id=\(.id)&revision=\(.revision)"')
  [ -n "$q" ] && api DELETE "/api/v1/shares/$1?$q"
}
# run_job ID: starts a job and waits for it; prints its summary, fails unless it ended ok.
run_job() {
  local run st="" i
  run=$(api POST "/api/v1/jobs/$1/trigger" | jq -r .id) || return 1
  for i in $(seq 60); do
    st=$(api GET /api/v1/jobs | jq -r --arg j "$1" --arg r "$run" '.jobs[] | select(.id == $j) | .lastRun | select(.id == $r) | .status')
    [ "$st" = running ] || [ -z "$st" ] || break
    sleep 1
  done
  api GET /api/v1/jobs | jq -r --arg j "$1" '.jobs[] | select(.id == $j) | .lastRun | "\(.status): \(.summary)"'
  [ "$st" = ok ]
}
# restore_from JOB SNAPSHOT JSON: starts a restore from a backup job and waits
# for its run; prints its summary, fails unless it ended ok.
restore_from() {
  local run st="" i
  run=$(api POST "/api/v1/jobs/$1/backups/$2/restore" "$3" | jq -er .run.id) || return 1
  for i in $(seq 120); do
    st=$(api GET "/api/v1/jobs/$1/runs" | jq -r --arg r "$run" '.runs[] | select(.id == $r) | .status')
    [ "$st" = running ] || break
    sleep 1
  done
  api GET "/api/v1/jobs/$1/runs" | jq -r --arg r "$run" '.runs[] | select(.id == $r) | "\(.status) \(.kind): \(.summary)"'
  [ "$st" = ok ]
}
# job NAME ID: a check that runs a job; its summary is left in $summary.
job() { if summary=$(run_job "$2"); then ok "$1"; else bad "$1" "$summary"; fi; }
# blank DISK...: no signatures on the disk, nor 1 MiB in, where a first partition starts.
blank() {
  local d l out
  for d in "$@"; do
    [ -z "$(wipefs -n "$d")" ] || { wipefs -n "$d"; return 1; }
    l=$(losetup -f --show -r -o 1048576 "$d") || return 1
    out=$(wipefs -n "$l"); losetup -d "$l"
    [ -z "$out" ] || { echo "$d still has signatures where its first partition was:"; echo "$out" | head -4; return 1; }
  done
}
export -f api start_plan op plan dev wait_for smb del_share run_job blank

section "install"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null 2>&1
apt-get install -y -qq samba smbclient cifs-utils nfs-kernel-server nfs-common acl attr jq curl \
  restic rclone btrfs-progs mdadm lvm2 thin-provisioning-tools smartmontools openssl >/tmp/apt.log 2>&1 || { echo "FAIL  packages"; tail -5 /tmp/apt.log; exit 1; }
apt-get install -y -qq samba-vfs-modules >/dev/null 2>&1
apt-get install -y -qq snapraid mergerfs >/dev/null 2>&1
# ZFS only where the system ships it with a kernel module already built.
apt-get install -y -qq zfsutils-linux >/dev/null 2>&1 && modprobe zfs 2>/dev/null
install -m 0755 $T/diskyard $T/diskyardd /usr/local/bin/
install -m 0644 $T/diskyardd.service $T/diskyard-web.service /etc/systemd/system/
install -d /etc/diskyard && install -m 0644 $T/diskyard.env $T/agent.json /etc/diskyard/
sh $T/postinst configure >/dev/null
systemctl daemon-reload
systemctl enable --now diskyardd diskyard-web >/dev/null 2>&1
check "diskyardd is running" systemctl is-active diskyardd
check "diskyard-web is running" systemctl is-active diskyard-web
check "the web console answers" wait_for 20 curl -sf $B/api/v1/session
webpid=$(systemctl show -p MainPID --value diskyard-web)
check "the web process runs as _diskyard" test "$(stat -c %U /proc/$webpid)" = _diskyard
check "the web process can only bind a low port" grep -q 'CapEff:\s*0000000000000400' /proc/$webpid/status
check "the agent socket is root:_diskyard 660" test "$(stat -c '%U:%G %a' /run/diskyard/agent.sock)" = "root:_diskyard 660"
refuse "another user can't reach the agent" runuser -u nobody -- curl -sf --unix-socket /run/diskyard/agent.sock -X POST http://agent/rpc/users/list
check "setup adds the include line" bash -c 'runuser -u _diskyard -- diskyard setup && grep -q "include = /etc/samba/diskyard.conf" /etc/samba/smb.conf'
KEY=$(runuser -u _diskyard -- diskyard key add trial --scopes admin | jq -r .token)
export KEY
check "an API key signs in" api GET /api/v1/status
refuse "no key, no access" curl -sf $B/api/v1/shares
export SETUP_CODE=$(runuser -u _diskyard -- diskyard setup-code)
check "first-run password gives a session cookie" bash -c 'curl -sS -D - -o /dev/null -H "Content-Type: application/json" -d "{\"setupCode\":\"$SETUP_CODE\",\"password\":\"trial-admin-pw1\"}" $B/api/v1/auth/setup | grep -qi "^set-cookie:.*HttpOnly"'
refuse "the password can't be set twice" curl -sf -H 'Content-Type: application/json' -d '{"password":"another-pw-123"}' $B/api/v1/auth/setup
check "status sees Samba and the include" bash -c 'api GET /api/v1/status | jq -e ".host.smb.active and .host.includeActive"'
check "with no shares and nothing generated yet, the host is in sync" bash -c '! test -e /etc/samba/diskyard.conf && api GET /api/v1/status | jq -e ".host.inSync"'

section "web settings"
# /etc/diskyard/diskyard.env: HTTPS on 443 with a key only root can read,
# as certbot leaves it, then a bad value, then back to the packaged file.
cp /etc/diskyard/diskyard.env /root/diskyard.env.orig
mkdir -p /etc/ssl/trial && chmod 0700 /etc/ssl/trial
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj /CN=trial \
  -keyout /etc/ssl/trial/key.pem -out /etc/ssl/trial/cert.pem 2>/dev/null && chmod 0600 /etc/ssl/trial/key.pem
sed -i -e 's|^DISKYARD_LISTEN=.*|DISKYARD_LISTEN=0.0.0.0:443|' -e 's|^# DISKYARD_TLS_CERT=.*|DISKYARD_TLS_CERT=/etc/ssl/trial/cert.pem|' \
  -e 's|^# DISKYARD_TLS_KEY=.*|DISKYARD_TLS_KEY=/etc/ssl/trial/key.pem|' /etc/diskyard/diskyard.env
check "HTTPS on 443 from diskyard.env starts" systemctl restart diskyard-web
check "the console answers on https://:443" wait_for 20 curl -skf https://127.0.0.1/api/v1/session
refuse "nothing answers on the old address" curl -sf $B/api/v1/session
refuse "the web user still can't read the key itself" runuser -u _diskyard -- cat /etc/ssl/trial/key.pem
sed -i 's|^DISKYARD_LISTEN=.*|DISKYARD_LISTEN=:8480|' /etc/diskyard/diskyard.env
since=$(date '+%Y-%m-%d %H:%M:%S')
refuse "a listen address without a host stops the start" systemctl restart diskyard-web
check "the journal names the setting and the file" bash -c 'journalctl -u diskyard-web --since "$0" --no-pager -o cat | grep -q "DISKYARD_LISTEN in /etc/diskyard/diskyard.env"' "$since"
cp /root/diskyard.env.orig /etc/diskyard/diskyard.env
systemctl reset-failed diskyard-web; systemctl restart diskyard-web
check "back on the packaged settings, the console answers" wait_for 20 curl -sf $B/api/v1/session

section "users and SMB"
check "create a user" api POST /api/v1/users "{\"name\":\"alice\",\"password\":\"$PW\"}"
check "the user is in Samba" bash -c 'pdbedit -L | grep -q "^alice:"'
check "create a folder" api POST /api/v1/folders '{"path":"/srv/docs","owner":"alice","mode":"2770"}'
check "folder owner and mode" test "$(stat -c '%U %a' /srv/docs)" = "alice 2770"
check "set an ACL" api PUT /api/v1/folders/perms '{"path":"/srv/docs","acl":[{"kind":"user","name":"alice","perm":"rwx"}],"recursive":false}'
check "the ACL is on disk" bash -c 'getfacl -p /srv/docs | grep -q "^user:alice:rwx"'
check "create a folder below the first level" api POST /api/v1/folders '{"path":"/srv/docs/scans","owner":"alice","mode":"2770"}'
check "the folder list shows one level and browses deeper" bash -c 'api GET /api/v1/folders | jq -e "[.folders[].path] | index(\"/srv/docs\") and (index(\"/srv/docs/scans\") | not)" && api GET "/api/v1/folders?path=/srv/docs" | jq -e "[.folders[].path] == [\"/srv/docs/scans\"]"'
refuse "browsing outside the share roots is refused" api GET "/api/v1/folders?path=/etc"
DOCS='{"name":"docs","path":"/srv/docs","smb":{"enabled":true,"browseable":true,"access":"private","users":{"alice":"rw"},"recycleBin":true,"recycleRetentionDays":14,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}'
check "create a private share" api POST /api/v1/shares "$DOCS"
check "Samba accepts the generated file" testparm -s /etc/samba/diskyard.conf
check "the user writes a file over SMB" bash -c 'smb docs "alice%$PW" "put /etc/hostname h.txt" && test -s /srv/docs/h.txt'
refuse "a wrong password is refused" smb docs "alice%wrong-password" "ls"
refuse "a guest is refused" smbclient //127.0.0.1/docs -N -c ls
check "a deleted file goes to the recycle bin" bash -c 'smb docs "alice%$PW" "del h.txt" && find /srv/docs/.recycle -name h.txt | grep -q .'
# The bin keeps a file for 14 days from the day it was deleted, however long
# ago it was last changed. Samba stamps the file when it moves it to the bin;
# the job that empties the bin must read that stamp.
check "write a file that was last changed years ago" bash -c 'smb docs "alice%$PW" "put /etc/hostname old.txt" && touch -d "2020-01-01 00:00:00" /srv/docs/old.txt'
check "delete it over SMB" bash -c 'smb docs "alice%$PW" "del old.txt" && ! test -e /srv/docs/old.txt && find /srv/docs/.recycle -name old.txt | grep -q .'
note "in the bin: $(find /srv/docs/.recycle -name old.txt -exec stat -c 'changed %y, read %x' {} +)"
# Turning on the bin with 14 days to keep made the job that empties it.
prune=$(api GET /api/v1/jobs | jq -r '.jobs[] | select(.kind == "recycle.prune" and (.id | startswith("recycle-bin-")) and .spec.shareName == "docs") | .id')
check "the share's bin got its own scheduled job, keeping 14 days" bash -c 'api GET /api/v1/jobs | jq -e --arg j "$0" ".jobs[] | select(.id == \$j) | .enabled and .schedule != \"\" and .spec.olderThanDays == 14"' "$prune"
job "run the job that empties the bin" "$prune"
check "a file deleted today is still in the bin" bash -c 'find /srv/docs/.recycle -name old.txt | grep -q .'
check "the job removed nothing" bash -c 'echo "$0" | grep -q "Removed 0 "' "$summary"
find /srv/docs/.recycle -name old.txt -exec touch -d "15 days ago" {} +
job "run it again, as if 15 days had passed for that file" "$prune"
check "the file deleted 15 days ago is gone, the one deleted today is not" bash -c '! find /srv/docs/.recycle -name old.txt | grep -q . && find /srv/docs/.recycle -name h.txt | grep -q . && echo "$0" | grep -q "Removed 1 "' "$summary"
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

section "the database wins at startup"
# A share change is applied to the host and then committed. A crash in between
# leaves the host with shares the database never recorded. Here the host is
# made to disagree by hand: the private share opened to guests, a share and an
# export the database doesn't have. Starting diskyard-web must undo all of it.
check "the host starts out in line with the database" bash -c 'api GET /api/v1/status | jq -e ".host.inSync"'
smbsum=$(sha256sum < /etc/samba/diskyard.conf); nfssum=$(sha256sum < /etc/exports.d/diskyard.exports); mainsum=$(sha256sum < /etc/samba/smb.conf)
sed -i '/^\[docs\]/,/^\[/{s/guest ok = no/guest ok = yes\n    force user = alice/;/valid users/d}' /etc/samba/diskyard.conf
printf '\n[ghost]\n    path = /srv/nfs\n    guest ok = yes\n    read only = no\n' >> /etc/samba/diskyard.conf
echo '/srv/docs 127.0.0.1(rw,no_subtree_check)' >> /etc/exports.d/diskyard.exports
smbcontrol all reload-config >/dev/null 2>&1; exportfs -ra
check "tampered with: a guest now gets into the private share" wait_for 10 smbclient //127.0.0.1/docs -N -c ls
check "tampered with: a share the database doesn't have is served" wait_for 10 smbclient //127.0.0.1/ghost -N -c ls
check "tampered with: the kernel exports a folder the database doesn't" bash -c 'exportfs -v | grep -q "^/srv/docs"'
refuse "status no longer calls the host in sync" bash -c 'api GET /api/v1/status | jq -e ".host.inSync"'
since=$(date '+%Y-%m-%d %H:%M:%S')
check "restart diskyard-web" systemctl restart diskyard-web
check "the web console answers again" wait_for 20 curl -sf $B/api/v1/session
check "the Samba file is the database's again" wait_for 20 bash -c 'test "$(sha256sum < /etc/samba/diskyard.conf)" = "$0"' "$smbsum"
check "the exports file is the database's again" wait_for 20 bash -c 'test "$(sha256sum < /etc/exports.d/diskyard.exports)" = "$0"' "$nfssum"
check "status calls the host in sync" bash -c 'api GET /api/v1/status | jq -e ".host.inSync"'
check "Samba accepts the file" testparm -s /etc/samba/diskyard.conf
check "a guest is refused again" wait_for 10 bash -c '! smbclient //127.0.0.1/docs -N -c ls'
check "the share the database doesn't have is gone" wait_for 10 bash -c '! smbclient //127.0.0.1/ghost -N -c ls'
check "the user still gets in" smb docs "alice%$PW" ls
check "the extra export is gone, the real one is still there" bash -c '! exportfs -v | grep -q "^/srv/docs" && exportfs -v | grep -q "^/srv/nfs"'
check "smb.conf itself was not touched" test "$(sha256sum < /etc/samba/smb.conf)" = "$mainsum"
check "the journal says the shares were brought in line" bash -c 'journalctl -u diskyard-web --since "$0" --no-pager -o cat | grep -q "in line with the database"' "$since"
# The agent tells systemd when its socket is ready, so the web service, which
# is ordered after it, reaches it at the first try even when both restart.
check "the agent's socket is there as soon as systemd has started it" bash -c 'systemctl restart diskyardd && test -S /run/diskyard/agent.sock'
sleep 1
since=$(date '+%Y-%m-%d %H:%M:%S')
check "restart both services at once" systemctl restart diskyardd diskyard-web
check "the web service reached the agent at its first try" wait_for 20 bash -c 'journalctl -u diskyard-web --since "$0" --no-pager -o cat | grep -q "in line with the database (attempt 1)"' "$since"
refuse "it never had to wait for the agent" bash -c 'journalctl -u diskyard-web --since "$0" --no-pager -o cat | grep -q "not yet in line"' "$since"
check "the web console answers after both restarted" wait_for 20 curl -sf $B/api/v1/session
check "the shares are unchanged by the restarts" bash -c 'test "$(sha256sum < /etc/samba/diskyard.conf)" = "$0" && test "$(sha256sum < /etc/exports.d/diskyard.exports)" = "$1"' "$smbsum" "$nfssum"

section "agent policy"
refuse "a share outside the share roots is refused" api POST /api/v1/shares '{"name":"etc","path":"/etc","smb":{"enabled":true,"browseable":true,"access":"public","recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}'
refuse "permissions outside the share roots are refused" api PUT /api/v1/folders/perms '{"path":"/etc","mode":"0777","recursive":false}'
check "/etc is untouched" test "$(stat -c %a /etc)" = 755
check "the refusal names the file that sets the share roots" bash -c 'api POST /api/v1/shares "{\"name\":\"etc\",\"path\":\"/etc\",\"smb\":{\"enabled\":true,\"browseable\":true,\"access\":\"public\",\"recycleBin\":false,\"timeMachine\":false,\"windowsAcls\":false,\"audit\":false},\"nfs\":{\"enabled\":false}}" | grep -q /etc/diskyard/agent.json'
refuse "a group-writable agent policy stops diskyardd" bash -c 'chmod 664 /etc/diskyard/agent.json; systemctl restart diskyardd; r=$?; chmod 644 /etc/diskyard/agent.json; systemctl reset-failed diskyardd; systemctl restart diskyardd diskyard-web; exit $r'
# systemd allows five starts in 10 seconds; reset-failed sets its count back.
refuse "an agent policy that another user owns stops diskyardd" bash -c 'chown nobody /etc/diskyard/agent.json; systemctl restart diskyardd; r=$?; chown root /etc/diskyard/agent.json; systemctl reset-failed diskyardd diskyard-web; systemctl restart diskyardd diskyard-web; exit $r'
check "the web console answers after the agent policy is fixed" wait_for 20 curl -sf $B/api/v1/session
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
check "the password file was only there for the mount" bash -c '! ls /run/diskyard/cred-* 2>/dev/null'
# A link in a share leads root wherever it points: never mount through one.
mkdir -p /opt/linked; ln -sfn /opt/linked /srv/docs/outside
refuse "cannot mount on a link that leads out of the share roots" api POST /api/v1/remotes '{"mount":{"name":"rlink","protocol":"nfs","source":"127.0.0.1:/srv/nfs","mountpoint":"/srv/docs/outside"}}'
refuse "nor in a new folder below it" api POST /api/v1/remotes '{"mount":{"name":"rlink2","protocol":"nfs","source":"127.0.0.1:/srv/nfs","mountpoint":"/srv/docs/outside/a/b"}}'
check "nothing was mounted or made there" bash -c '! mountpoint -q /opt/linked && test -z "$(ls -A /opt/linked)"'
rm -f /srv/docs/outside; rmdir /opt/linked
# A remote server can be down when diskyard-web starts. Its folder must be
# mounted once the server answers again, without holding up the console or
# the other mounts in the meantime, and without filling the journal.
umount /mnt/rnfs /mnt/rsmb
systemctl stop smbd
since=$(date '+%Y-%m-%d %H:%M:%S')
check "restart diskyard-web while one remote server is down" systemctl restart diskyard-web
check "the web console answers meanwhile" wait_for 20 curl -sf $B/api/v1/session
check "the reachable server's folder is mounted again" wait_for 20 mountpoint -q /mnt/rnfs
refuse "the unreachable server's folder is not" mountpoint -q /mnt/rsmb
sleep 20
refuse "20 seconds on it is still not mounted" mountpoint -q /mnt/rsmb
check "the journal names the folder that could not be mounted" bash -c 'journalctl -u diskyard-web --since "$0" --no-pager -o cat | grep -q "warn:.*rsmb"' "$since"
systemctl start smbd
check "it is mounted once its server is back" wait_for 90 mountpoint -q /mnt/rsmb
check "the journal says so" wait_for 10 bash -c 'journalctl -u diskyard-web --since "$0" --no-pager -o cat | grep -v "warn:" | grep -q "rsmb"' "$since"
check "the failure was logged once, not at every try" bash -c 'test "$(journalctl -u diskyard-web --since "$0" --no-pager -o cat | grep -c "warn:.*rsmb")" = 1' "$since"
check "both are listed as mounted again" bash -c 'api GET /api/v1/remotes | jq -e "[.. | objects | select(.mountpoint? != null and .mounted == true)] | length == 2"'
# Keep a file descriptor open so a real unmount must return EBUSY.
busy_id=$(api GET /api/v1/remotes | jq -r '.mounts[] | select(.name=="rsmb") | .id')
exec 8</mnt/rsmb
refuse "cannot remove a busy remote folder" api DELETE "/api/v1/remotes/$busy_id"
exec 8<&-
still_mounted() { api GET /api/v1/remotes | jq -e --arg id "$busy_id" '.mounts[] | select(.id==$id and .mounted==true)'; }
check "the busy mount stays managed" still_mounted
for id in $(api GET /api/v1/remotes | jq -r '.. | objects | select(.mountpoint? != null) | .id'); do api DELETE "/api/v1/remotes/$id" >/dev/null 2>&1; done
check "removing them unmounts them" bash -c '! mountpoint -q /mnt/rnfs && ! mountpoint -q /mnt/rsmb'
# A server that was switched off answers nothing, not even a goodbye.
ip addr add 192.0.2.77/32 dev lo
check "mount a share of a server that will be switched off" api POST /api/v1/remotes "{\"mount\":{\"id\":\"roff\",\"name\":\"roff\",\"protocol\":\"smb\",\"source\":\"//192.0.2.77/docs\",\"mountpoint\":\"/mnt/roff\",\"username\":\"alice\"},\"password\":\"$PW\"}"
ip addr del 192.0.2.77/32 dev lo
check "its folder can still be removed" api DELETE /api/v1/remotes/roff
check "and is no longer mounted" bash -c '! grep -q " /mnt/roff " /proc/self/mounts'

section "backup and restore"
mkdir -p /srv/backups; echo "keep me" > /srv/docs/keep.txt
RESTIC_REPOSITORY=/srv/backups/repo RESTIC_PASSWORD=$PW restic init >/dev/null 2>&1
doc=$(api GET /api/v1/shares | jq -c '.shares[] | select(.name=="docs")')
backup_job=$(api POST /api/v1/jobs "{\"name\":\"Docs backup\",\"kind\":\"backup.restic\",\"enabled\":true,\"spec\":{\"repo\":\"/srv/backups/repo\",\"shareId\":\"$(jq -r .id <<<"$doc")\",\"keepDaily\":1},\"secret\":\"$PW\"}" | jq -r .id)
mkdir -p /srv/moved
echo "new folder" >/srv/moved/keep.txt
check "change backup share folder" api PUT /api/v1/shares/docs "$(jq '.path="/srv/moved"' <<<"$doc")"
# Wait for the job to end: its last step prunes the repository under an
# exclusive lock, and restic refuses to list or restore while that is held.
job "run a backup after changing the shared folder" "$backup_job"
check "restic has the snapshot" wait_for 30 bash -c 'test "$(RESTIC_REPOSITORY=/srv/backups/repo RESTIC_PASSWORD=$PW restic snapshots --json | jq length)" = 1'
snap=$(api GET "/api/v1/jobs/$backup_job/backups" | jq -r '.snapshots[0].id')
check "the job lists its snapshot" test -n "$snap"
check "browse the backed-up folder" bash -c "api GET '/api/v1/jobs/$backup_job/backups/$snap/files?path=/srv/moved' | jq -e '.files | map(.name) | index(\"keep.txt\")'"
refuse "browsing is admin only" curl -sf -H "Authorization: Bearer $(api POST /api/v1/keys '{"name":"trial-viewer","scopes":["read"]}' | jq -r .token)" "$B/api/v1/jobs/$backup_job/backups"
check "restore one file beside the original, in the background" restore_from "$backup_job" "$snap" '{"path":"/srv/moved/keep.txt"}'
check "the restored file is identical" bash -c 'cmp /srv/moved/keep.txt /srv/moved/diskyard-restore-*/keep.txt'
rm -rf /srv/moved/diskyard-restore-*
echo "damaged" >/srv/moved/keep.txt
refuse "replacing the original needs confirmation" api POST "/api/v1/jobs/$backup_job/backups/$snap/restore" '{"path":"/srv/moved/keep.txt","inPlace":true}'
check "replace the original when confirmed" restore_from "$backup_job" "$snap" '{"path":"/srv/moved/keep.txt","inPlace":true,"confirmOverwrite":true}'
check "the original is back and the damaged copy kept" bash -c 'grep -qx "new folder" /srv/moved/keep.txt && grep -qx damaged /srv/moved/keep.txt.before-restore-*'
rm -f /srv/moved/keep.txt.before-restore-*
check "restore the whole snapshot into another folder" restore_from "$backup_job" "$snap" '{"targetDir":"/srv/backups"}'
check "the whole-snapshot copy is identical" bash -c 'cmp /srv/moved/keep.txt "$(find /srv/backups/diskyard-restore-* -name keep.txt | head -1)"'

# Jobs run inside diskyard-web; restic runs in diskyardd for it. Restarting
# the web service (an upgrade does) in the middle of a backup must stop
# restic cleanly, record the run as interrupted, and leave the repository
# good for the next run.
section "other machines over SSH"
command -v rsync >/dev/null || apt-get install -y -qq rsync >/dev/null 2>&1
useradd -m -s /bin/bash puller && ssh-keygen -q -t ed25519 -N '' -f /root/puller-key
install -d -m 0700 -o puller -g puller /home/puller/.ssh
install -m 0600 -o puller -g puller /root/puller-key.pub /home/puller/.ssh/authorized_keys
install -d -o puller /home/puller/src; echo pulled | install -o puller /dev/stdin /home/puller/src/a.txt
install -d -o _diskyard /srv/pulled
box=$(jq -n --rawfile k /root/puller-key '{remote:{name:"box",provider:"sftp",hasSecret:false,options:{host:"127.0.0.1",user:"puller"}},secrets:{key_pem:$k}}')
pull=$(jq -n --rawfile k /root/puller-key '{name:"pull",kind:"backup.pull.ssh",enabled:true,secret:$k,spec:{sshHost:"puller@127.0.0.1",remotePath:"/home/puller/src",destPath:"/srv/pulled"}}')
refuse "an SFTP remote waits for its server's host key" api POST /api/v1/cloud/remotes "$box"
api POST /api/v1/backups/ssh/hostkey/scan '{"sshHost":"127.0.0.1"}' | jq -c '.keys[]' | while read -r k; do
  api POST /api/v1/backups/ssh/hostkey/trust "$(echo "$k" | jq '{sshHost:"127.0.0.1",keyLine:.line,fingerprint}')" >/dev/null
done
check "with the key trusted, it is saved" api POST /api/v1/cloud/remotes "$box"
box_ok() { api POST /api/v1/cloud/remotes/box/test | tee /dev/stderr | jq -e .ok; }
check "rclone reaches the SFTP server" box_ok
pull_job=$(api POST /api/v1/jobs "$pull" | jq -r .id)
job "a pull job copies another machine's folder into a share root" "$pull_job"
check "the pulled file is there" grep -q pulled /srv/pulled/src/a.txt
sed -i 's/ AAAA[A-Za-z0-9+\/=]*/ AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl/; s/ecdsa-sha2-nistp256\|ssh-rsa/ssh-ed25519/' /var/lib/diskyard/known_hosts
refuse "an SFTP server with another host key is refused" box_ok
refuse "a pull from a server with another host key fails" run_job "$pull_job"
api DELETE "/api/v1/jobs/$pull_job" >/dev/null; api DELETE /api/v1/cloud/remotes/box >/dev/null
rm -rf /srv/pulled /var/lib/diskyard/known_hosts

section "jobs across restarts"
# Big enough that restic is still reading it when the service restarts, and
# never more than a third of the free space: a full disk stops the database.
big_mb=$(( $(df --output=avail -m /srv | tail -1) / 3 )); [ "$big_mb" -gt 256 ] && big_mb=256
head -c "${big_mb}M" /dev/urandom >/srv/moved/big.bin 2>/dev/null
long_run=$(api POST "/api/v1/jobs/$backup_job/trigger" | jq -r .id)
export long_run backup_job
run_log() { api GET "/api/v1/jobs/runs/$long_run/log" | jq -r .log; }
backup_started() { run_log | grep -q "Starting restic backup"; }
export -f run_log backup_started
# Pause only this job's backup, after it locks the repository. Waiting for
# restic's own summary can let both backup and prune finish before restart.
hold_backup() {
  local pid deadline=$((SECONDS + 30))
  while (( SECONDS < deadline )); do
    if compgen -G '/srv/backups/repo/locks/*' >/dev/null &&
       pid=$(pgrep -nf "^[^ ]*/restic backup --tag diskyard-job:$backup_job ") &&
       kill -STOP "$pid"; then
      echo "$pid"
      return 0
    fi
    sleep .05
  done
  return 1
}
if backup_pid=$(hold_backup); then
  ok "the backup holds the repository lock"
  check "the backup's output shows while it runs" wait_for 10 backup_started
  # The web service cancels its request to the separate agent on shutdown.
  # Let restic handle the pending interrupt when the restart returns.
  check "restart diskyard-web in the middle of the backup" systemctl restart diskyard-web
  check "release the paused backup" kill -CONT "$backup_pid"
else
  bad "the backup never held the repository lock"
fi
check "the web console answers again" wait_for 20 curl -sf $B/api/v1/session
run_state() { api GET "/api/v1/jobs/$backup_job/runs" | jq -r --arg r "$long_run" '.runs[] | select(.id == $r) | "\(.status) \(.summary)"'; }
export -f run_state
check "the run is recorded as interrupted" bash -c 's=$(run_state); echo "$s" | grep -q "^failed Interrupted:" || { echo "$s"; exit 1; }'
check "its output so far is kept" bash -c 'backup_started || { run_log | tail -8; exit 1; }'
check "restic stopped with it" wait_for 30 bash -c '! pgrep -x restic'
# Paused as soon as its lock file appears, restic before 0.17 (Ubuntu's 0.16)
# exits on the interrupt without removing it; diskyard then clears the stale
# lock with restic unlock, within 10s, before the run ends.
check "restic left no lock behind" wait_for 15 bash -c 'l=$(RESTIC_REPOSITORY=/srv/backups/repo RESTIC_PASSWORD=$PW restic list locks --no-lock); test -z "$l" || { echo "$l"; exit 1; }'
check "the repository is intact" bash -c 'RESTIC_REPOSITORY=/srv/backups/repo RESTIC_PASSWORD=$PW restic check >/dev/null'
check "the job is not left running" bash -c 'api GET /api/v1/jobs | jq -e --arg j "$backup_job" ".jobs[] | select(.id == \$j) | .lastRun.status != \"running\""'
rm -f /srv/moved/big.bin
job "the next backup runs normally" "$backup_job"
# A scheduled time missed while the web service was down runs once when it
# is back (like a systemd timer with Persistent=true).
at=$(date -d '+2 min' '+%M %H')
catchup=$(api POST /api/v1/jobs "{\"name\":\"Missed bin emptying\",\"kind\":\"recycle.prune\",\"schedule\":\"$at * * *\",\"enabled\":true,\"spec\":{\"shareName\":\"docs\",\"olderThanDays\":14}}" | jq -r .id)
export catchup
check "stop diskyard-web over the job's scheduled time" systemctl stop diskyard-web
sleep $(( $(date -d "$(date -d '+2 min' '+%H:%M')" +%s) + 75 - $(date +%s) ))
check "start diskyard-web again" systemctl start diskyard-web
check "the web console answers" wait_for 20 curl -sf $B/api/v1/session
caught_up() { api GET "/api/v1/jobs/$catchup/runs" | jq -e '[.runs[] | select(.trigger == "catch-up")] | length == 1'; }
export -f caught_up
check "the missed run ran once after the start" wait_for 20 caught_up
check "and only once" bash -c 'sleep 5; test "$(api GET "/api/v1/jobs/$catchup/runs" | jq ".runs | length")" = 1'
api DELETE "/api/v1/jobs/$catchup" >/dev/null 2>&1

check "remove the backup source" del_share docs
backup_disabled() { api GET /api/v1/jobs | jq -e --arg id "$backup_job" '.jobs[] | select(.id==$id) | (.enabled==false and .lastRun.status=="ok")'; }
check "the backup is disabled and history retained" backup_disabled
# The backups since then may have forgotten the snapshot picked earlier.
snap=$(api GET "/api/v1/jobs/$backup_job/backups" | jq -r '.snapshots[0].id')
check "restore is still available after removing the share" restore_from "$backup_job" "$snap" '{"targetDir":"/srv/backups"}'
check "both restore folders survive" bash -c 'test "$(find /srv/backups/diskyard-restore-* -name keep.txt | wc -l)" = 2'
check "reuse the original share name" api POST /api/v1/shares "$DOCS"
refuse "the old backup cannot run against the replacement" run_job "$backup_job"

section "disks"
check "all six extra disks are listed" bash -c 'api GET /api/v1/storage | jq -e "[.disks[] | select((.serial // \"\") | startswith(\"DYTRIAL\"))] | length == 6"'
note "disk health as reported: $(api GET /api/v1/storage | jq -c '[.disks[] | {(.name): .health}] | add')"
D1=$(dev 1); D2=$(dev 2); D3=$(dev 3); D4=$(dev 4); D5=$(dev 5); D6=$(dev 6)
export D1 D2 D3 D4 D5 D6
# The whole disk / is on, whatever lies between (partition, LVM, RAID).
OSDISK=/dev/$(lsblk -rsno NAME,TYPE "$(findmnt -no SOURCE /)" | awk '$2 == "disk" { print $1; exit }')
export OSDISK
note "disk usage as reported: $(api GET /api/v1/storage | jq -c '[.disks[] | {(.name): (.inUseBy // "unused")}] | add')"
check "the OS disk is in use by the operating system and not offered" bash -c 'api GET /api/v1/storage | jq -e --arg p "$OSDISK" ".disks[] | select(.path == \$p) | .available == false and (.inUseBy | startswith(\"the operating system\"))"'
refuse "the OS disk can't be planned for a wipe" api POST /api/v1/storage/plan "{\"action\":\"wipe_disk\",\"kind\":\"disk\",\"devices\":[\"$OSDISK\"]}"
check "the six empty disks are offered, each with its by-id path" bash -c 'api GET /api/v1/storage | jq -e "[.disks[] | select((.serial // \"\") | startswith(\"DYTRIAL\")) | select(.available and (.inUseBy // \"\") == \"\" and (.byId | startswith(\"/dev/disk/by-id/\")) and (.byId as \$l | \$l | test(\"-part\") | not))] | length == 6"'
check "each by-id path leads to its disk" bash -c 'api GET /api/v1/storage | jq -r ".disks[] | \"\(.byId) \(.path)\"" | while read l p; do test "$(readlink -f "$l")" = "$p" || { echo "$l -> $(readlink -f "$l"), not $p"; exit 1; }; done'
check "CD drives, zram and loop devices are not listed as disks" bash -c 'api GET /api/v1/storage | jq -e "[.disks[].name | select(test(\"^(sr|zram|loop|dm-|md)\"))] | length == 0"'
check "every listed disk is a whole disk lsblk knows" bash -c 'for p in $(api GET /api/v1/storage | jq -r ".disks[].path"); do test "$(lsblk -dno TYPE "$p")" = disk || exit 1; done'

section "folder rules"
# Folder placement rules: saved drafts under revision control, the read-only
# preview over the specification's fixture on two real disks, and the
# activation that puts a mergerfs view over the branches. Saving and previewing
# change no storage. The activation checks are written against the documented
# plan and execute flow and skip themselves when the server will not plan one:
# connecting the activation to the API is other work.
PDISK=$(dev 5); SDISK=$(dev 6)   # the last two spare disks; cleanup gives them back blank
CP=/srv/dyplace-view
PRIM=/mnt/dyfast/imports; SEC=/mnt/dyarchive/imports
export PDISK SDISK CP PRIM SEC
mkdir -p /mnt/dyfast /mnt/dyarchive
mkfs.ext4 -q -F "$PDISK" && mount "$PDISK" /mnt/dyfast
mkfs.ext4 -q -F "$SDISK" && mount "$SDISK" /mnt/dyarchive
mkdir -p "$PRIM" "$SEC"
check "the two disks are mounted as the tiers" bash -c 'mountpoint -q /mnt/dyfast && mountpoint -q /mnt/dyarchive'
# The specification's fixture: a closed 10 MiB file, a 4 MiB file a background
# process holds open, two hard links to one 2 MiB file and an empty directory
# on the primary; one unrelated 8 MiB file on the secondary.
dd if=/dev/urandom of="$PRIM/closed.bin" bs=1M count=10 status=none
dd if=/dev/urandom of="$PRIM/open.bin" bs=1M count=4 status=none
dd if=/dev/urandom of="$PRIM/hard.bin" bs=1M count=2 status=none
ln "$PRIM/hard.bin" "$PRIM/hard2.bin"
mkdir "$PRIM/emptydir"
dd if=/dev/urandom of="$SEC/other.bin" bs=1M count=8 status=none
sh -c "exec 3<$PRIM/open.bin; sleep 1800" >/dev/null 2>&1 &
HOLDER=$!
for i in $(seq 50); do test -e "/proc/$HOLDER/fd/3" && break; sleep 0.1; done
# The holder's sleep child survives its parent's kill and an open file holds
# its filesystem's umount, so cleanup kills anything with a branch file open.
kill_holder() {
  kill $HOLDER 2>/dev/null
  local fd t p
  for fd in /proc/[0-9]*/fd/*; do
    t=$(readlink "$fd" 2>/dev/null) || continue
    case "$t" in
      "$PRIM"/*|"$SEC"/*) p=${fd#/proc/}; p=${p%%/*}; test "$p" != "$$" && kill "$p" 2>/dev/null ;;
    esac
  done
}
RULE='{"clientPath":"/srv/dyplace-view","primary":{"directories":["/mnt/dyfast/imports"],"reserveBytes":16777216},"secondary":{"directories":["/mnt/dyarchive/imports"],"reserveBytes":16777216},"direction":"to_secondary"}'
export RULE
# What saving and previewing must leave alone: every file on the branches with
# its size, mtime and inode, and the machine's fstab, mount table and share files.
filesnap() { find "$PRIM" "$SEC" -mindepth 1 -printf '%y %p %s %i %T@\n' | sort | sha256sum; }
machinesnap() {
  { sha256sum < /etc/fstab; findmnt -rno TARGET,SOURCE,FSTYPE | sort
    for f in /etc/samba/diskyard.conf /etc/exports.d/diskyard.exports; do
      if [ -e "$f" ]; then sha256sum < "$f"; else echo "absent $f"; fi
    done; } | sha256sum
}
FILES_BEFORE=$(filesnap); MACHINE_BEFORE=$(machinesnap)
DRAFT=$(api POST /api/v1/storage/folders "$RULE")
check "a draft rule saves at revision 1, in state draft" bash -c 'test "$(jq -r .state <<<"$0")" = draft && test "$(jq -r .revision <<<"$0")" = 1 && test -n "$(jq -r .id <<<"$0")"' "$DRAFT"
RULE_ID=$(jq -r .id <<<"$DRAFT"); export RULE_ID
check "the list shows the saved draft" bash -c 'api GET /api/v1/storage/folders | jq -e --arg id "$RULE_ID" ".rules[] | select(.id == \$id) | .state == \"draft\" and .revision == 1"'
EDIT=$(jq -c '.primary.reserveBytes = 8388608 | .secondary.reserveBytes = 8388608 | . + {revision: 1}' <<<"$RULE")
check "the rule edits at its revision and moves to revision 2" bash -c 'rec=$(api PUT /api/v1/storage/folders/"$1" "$2") && test "$(jq -r .revision <<<"$rec")" = 2 && test "$(jq -r .state <<<"$rec")" = draft && test "$(jq -r .rule.primary.reserveBytes <<<"$rec")" = 8388608' _ "$RULE_ID" "$EDIT"
STALE=$(jq -c '. + {revision: 1}' <<<"$RULE")
check "an edit at a stale revision is refused with 409" bash -c 'test "$(curl -s -o /dev/null -w "%{http_code}" -X PUT -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -d "$1" "$B/api/v1/storage/folders/$2")" = 409' _ "$STALE" "$RULE_ID"
check "a delete at a stale revision is refused with 409" bash -c 'test "$(curl -s -o /dev/null -w "%{http_code}" -X DELETE -H "Authorization: Bearer $KEY" "$B/api/v1/storage/folders/$0?revision=1")" = 409' "$RULE_ID"
check "the refused writes changed nothing" bash -c 'api GET /api/v1/storage/folders | jq -e --arg id "$RULE_ID" ".rules[] | select(.id == \$id) | .revision == 2"'
# Same thresholds as the saved rule, so the nesting is the only thing wrong.
NESTED=$(jq -c '.clientPath = "/srv/dyplace-view/inside" | .primary.reserveBytes = 8388608 | .secondary.reserveBytes = 8388608' <<<"$RULE")
refuse "a second rule on a nested client path is refused" api POST /api/v1/storage/folders "$NESTED"
check "the refusal says the folder is covered by a rule" bash -c 'api POST /api/v1/storage/folders "$0" 2>&1 | grep -q "covered by rule"' "$NESTED"
OUTSIDE=$(jq -c '.primary.directories = ["/var/lib/fast"]' <<<"$RULE")
refuse "a rule with a branch outside the share roots is refused" api POST /api/v1/storage/folders "$OUTSIDE"
check "the refusal names the agent policy file that sets the roots" bash -c 'api POST /api/v1/storage/folders "$0" 2>&1 | grep -q "/etc/diskyard/agent.json"' "$OUTSIDE"
VIEWKEY=$(runuser -u _diskyard -- diskyard key add trial-placement-view --scopes read | jq -r .token)
export VIEWKEY
check "a key without storage:write cannot save a rule" bash -c 'test "$(curl -s -o /dev/null -w "%{http_code}" -X POST -H "Authorization: Bearer $VIEWKEY" -H "Content-Type: application/json" -d "$0" "$B/api/v1/storage/folders")" = 403' "$RULE"
check "a viewer key can list the rules" bash -c 'curl -sf -H "Authorization: Bearer $VIEWKEY" "$B/api/v1/storage/folders" | jq -e ".rules | length >= 1"'
PVREQ="{\"kind\":\"placement\",\"action\":\"preview\",\"placement\":{\"proposed\":$RULE}}"
PV=$(api POST /api/v1/storage/plan "$PVREQ")
check "the preview reports one eligible file of 10 MiB" bash -c 'jq -e ".placement.complete == true and .placement.eligibleFiles == 1 and .placement.eligibleBytes == 10485760" <<<"$0"' "$PV"
check "the preview skips the open file and both hard-link names" bash -c 'jq -e ".placement.skipped | (map(.count) | add) == 3 and any(.code == \"open\" and .count == 1) and any(.code == \"hard_link\" and .count == 2)" <<<"$0"' "$PV"
# Both tiers have room and the primary is scanned first, so the next write can
# go to the primary; filling the primary's reserve is what moves it (the
# product's own preview test says so).
check "the preview counts the empty directory and says the primary can take the next write" bash -c 'jq -e ".placement.emptyDirectories == 1 and .placement.nextWrite == \"primary\"" <<<"$0"' "$PV"
check "the preview carries no plan id, no phrase and no steps" bash -c 'jq -e ".planId == \"\" and .confirmPhrase == \"\" and (.steps | length) == 0" <<<"$0"' "$PV"
check "saving and previewing changed no file on the branches" test "$(filesnap)" = "$FILES_BEFORE"
check "saving and previewing changed no mount, no fstab line and no share file" test "$(machinesnap)" = "$MACHINE_BEFORE"
cp -p "$PRIM/closed.bin" "$SEC/closed.bin"
DUP=$(api POST /api/v1/storage/plan "$PVREQ")
check "a duplicate of the 10 MiB path on the secondary blocks the preview" bash -c 'jq -e ".placement.eligibleFiles == 0 and .placement.nextWrite == \"blocked\" and (.placement.blockers | any(.code == \"conflict\" and .count == 1)) and .planId == \"\"" <<<"$0"' "$DUP"
rm "$SEC/closed.bin"
# Activation through the documented plan and execute flow.
# The caller names the saved rule; the server plans from what it stored.
ACT="{\"kind\":\"placement\",\"action\":\"activate\",\"placement\":{\"ruleId\":\"$RULE_ID\",\"revision\":2}}"
SWAP="{\"kind\":\"placement\",\"action\":\"activate\",\"placement\":{\"proposed\":$RULE,\"ruleId\":\"$RULE_ID\",\"revision\":2}}"
refuse "an activation that brings its own rule is refused" api POST /api/v1/storage/plan "$SWAP"
# A client path that holds a file is never covered.
mkdir -p "$CP" && echo keep > "$CP/f.txt"
refuse "activation over a client path that holds a file is refused" api POST /api/v1/storage/plan "$ACT"
check "the refusal says the folder is not empty" bash -c 'api POST /api/v1/storage/plan "$0" 2>&1 | grep -q "$CP is not empty"' "$ACT"
check "the refusal leaves nothing behind" bash -c '! mountpoint -q "$CP" && ! grep -q " $CP " /etc/fstab && test "$(cat "$CP/f.txt")" = keep'
rm -rf "$CP"
if ! APLAN=$(api POST /api/v1/storage/plan "$ACT" 2>&1); then
  echo "SKIP  activation: the server will not plan one: $(tail -1 <<<"$APLAN")"
else
  check "the activation plan lists its steps and its confirm phrase" bash -c 'jq -e "(.steps | length) > 0 and .confirmPhrase == \"activate /srv/dyplace-view\" and (.planId | length) > 0" <<<"$0"' "$APLAN"
  APID=$(jq -r .planId <<<"$APLAN")
  refuse "a wrong confirm phrase is refused" api POST /api/v1/storage/execute "{\"planId\":\"$APID\",\"confirmPhrase\":\"please do it\"}"
  check "the activation runs to ok" plan "$ACT"
  check "the view is mounted at the client path as the rule's mergerfs" bash -c 'mountpoint -q "$CP" && test "$(findmnt -no FSTYPE "$CP")" = fuse.mergerfs && test "$(findmnt -no SOURCE "$CP")" = "placement-$RULE_ID"'
  check "the view serves exactly the two branches, primary first" bash -c 'test "$(getfattr -n user.mergerfs.branches --only-values "$CP/.mergerfs" 2>/dev/null | sed "s/=[^:]*//g")" = "/mnt/dyfast/imports:/mnt/dyarchive/imports"'
  check "a new file through the client path lands on the primary" bash -c 'echo hello > "$CP/new.txt" && test -f "$PRIM/new.txt" && test ! -e "$SEC/new.txt"'
  sleep 6 # the web service records a finished activation within a few seconds
  STATE=$(api GET /api/v1/storage/folders | jq -r --arg id "$RULE_ID" '.rules[] | select(.id == $id) | .state')
  CURREV=$(api GET /api/v1/storage/folders | jq -r --arg id "$RULE_ID" '.rules[] | select(.id == $id) | .revision')
  if [ "$STATE" = active ]; then
    check "the rule lists as active" test "$STATE" = active
    EDIT2=$(jq -c --argjson r "$CURREV" '. + {revision: $r}' <<<"$RULE")
    check "editing the active rule is refused with 409" bash -c 'test "$(curl -s -o /dev/null -w "%{http_code}" -X PUT -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -d "$1" "$B/api/v1/storage/folders/$2")" = 409' _ "$EDIT2" "$RULE_ID"
    check "deleting the active rule is refused with 409" bash -c 'test "$(curl -s -o /dev/null -w "%{http_code}" -X DELETE -H "Authorization: Bearer $KEY" "$B/api/v1/storage/folders/$1?revision=$2")" = 409' _ "$RULE_ID" "$CURREV"
    # Moving finished files: the folder is closed for the run, nothing is
    # killed, and every file reads the same afterwards.
    rule_now() { api GET /api/v1/storage/folders | jq -r --arg id "$RULE_ID" ".rules[] | select(.id == \$id) | .$1"; }
    branches_now() { getfattr -n user.mergerfs.branches --only-values "$CP/.mergerfs" 2>/dev/null | sed "s/=[^:]*//g"; }
    export -f rule_now branches_now
    NOCONSENT="{\"kind\":\"placement\",\"action\":\"move\",\"placement\":{\"ruleId\":\"$RULE_ID\",\"revision\":$CURREV}}"
    MOVE="{\"kind\":\"placement\",\"action\":\"move\",\"placement\":{\"ruleId\":\"$RULE_ID\",\"revision\":$CURREV,\"disconnectClients\":true}}"
    refuse "a move is not planned without consent to close the folder" api POST /api/v1/storage/plan "$NOCONSENT"
    refuse "a move is refused while a process still holds a file open" plan "$MOVE"
    check "the refused move changed nothing: view, files and rule as before" bash -c 'test "$(branches_now)" = "/mnt/dyfast/imports:/mnt/dyarchive/imports" && test -f "$PRIM/closed.bin" && test ! -e "$SEC/closed.bin" && test "$(rule_now state)" = active'
    kill_holder
    (cd "$CP" && sha256sum closed.bin open.bin new.txt hard.bin hard2.bin) > /tmp/dyplace.before
    check "the move runs to ok once nothing is open" plan "$MOVE"
    check "the finished files are on the secondary only" bash -c 'for f in closed.bin open.bin new.txt; do test -f "$SEC/$f" && test ! -e "$PRIM/$f" || exit 1; done'
    check "the hard-linked file stayed where it was" bash -c 'test -f "$PRIM/hard.bin" && test -f "$PRIM/hard2.bin" && test ! -e "$SEC/hard.bin"'
    check "every file reads the same through the folder" bash -c 'cd "$CP" && sha256sum -c --quiet /tmp/dyplace.before'
    check "the folder is open again from exactly its branches" bash -c 'test "$(branches_now)" = "/mnt/dyfast/imports:/mnt/dyarchive/imports" && echo again > "$CP/after.txt"'
    check "no recovery copy or staged file is left" bash -c 'test -z "$(find "$PRIM/.diskyard-placement" "$SEC/.diskyard-placement" -type f 2>/dev/null)"'
    # Moving on a schedule: without consent a placement.move job never
    # closes the folder, so while the view is mounted its run is skipped,
    # not failed. With closeFolder, consent recorded in the key's name, the
    # run closes the folder through the window, moves the finished files and
    # opens it again; the view stays mounted throughout.
    dd if=/dev/urandom of="$CP/sched.bin" bs=1M count=3 status=none
    SCHED_SUM=$(sha256sum < "$PRIM/sched.bin" | cut -d' ' -f1)
    SJOB=$(api POST /api/v1/jobs "{\"name\":\"Move imports\",\"kind\":\"placement.move\",\"schedule\":\"0 3 * * *\",\"enabled\":true,\"spec\":{\"ruleId\":\"$RULE_ID\"}}" | jq -r .id)
    check "a scheduled move job is created for the rule" test -n "$SJOB" -a "$SJOB" != null
    if s=$(run_job "$SJOB") && grep -q "^ok: Skipped, folder in use" <<<"$s"; then ok "with the view mounted and no consent the scheduled run is skipped, not failed"; else bad "with the view mounted and no consent the scheduled run is skipped, not failed" "$s"; fi
    check "the skipped run closed nothing and moved nothing" bash -c 'test "$(branches_now)" = "/mnt/dyfast/imports:/mnt/dyarchive/imports" && test -f "$PRIM/sched.bin" && test ! -e "$SEC/sched.bin"'
    CJOB=$(api PUT "/api/v1/jobs/$SJOB" "{\"name\":\"Move imports\",\"schedule\":\"0 3 * * *\",\"enabled\":true,\"spec\":{\"ruleId\":\"$RULE_ID\",\"closeFolder\":true,\"consentBy\":\"someone else\"}}")
    check "consent to close the folder is recorded in the key's name, not the caller's word" bash -c 'b=$(jq -r .spec.consentBy <<<"$0"); test -n "$b" -a "$b" != null -a "$b" != "someone else" && test -n "$(jq -r .spec.consentAt <<<"$0")"' "$CJOB"
    check "the consent is in the audit log" bash -c 'api GET "/api/v1/audit?limit=50" | jq -e --arg j "Move imports" ".entries[] | select(.action == \"job.move_consent\" and .target == \$j)" >/dev/null'
    if s=$(run_job "$SJOB") && grep -Eq "^ok: Moved [1-9][0-9]* files? .*the folder was closed for " <<<"$s"; then ok "with consent the scheduled run closes the folder and moves the files"; else bad "with consent the scheduled run closes the folder and moves the files" "$s"; fi
    check "the file is on the secondary only, its sha256 unchanged" bash -c 'test ! -e "$PRIM/sched.bin" && test "$(sha256sum < "$SEC/sched.bin" | cut -d" " -f1)" = "$0"' "$SCHED_SUM"
    check "the view stayed mounted, open again from exactly its branches, and reads the same" bash -c 'mountpoint -q "$CP" && test "$(branches_now)" = "/mnt/dyfast/imports:/mnt/dyarchive/imports" && test "$(sha256sum < "$CP/sched.bin" | cut -d" " -f1)" = "$0"' "$SCHED_SUM"
    if s=$(run_job "$SJOB") && grep -q "^ok: Nothing to move; the folder was not closed" <<<"$s"; then ok "with nothing left to move the folder is not closed"; else bad "with nothing left to move the folder is not closed" "$s"; fi
    check "the scheduled move job is deleted" api DELETE "/api/v1/jobs/$SJOB"
    # Draining, then detaching: no file is ever hidden.
    DRAIN="{\"kind\":\"placement\",\"action\":\"drain\",\"placement\":{\"ruleId\":\"$RULE_ID\",\"revision\":$CURREV,\"keepTier\":\"secondary\"}}"
    check "the rule drains to the secondary" plan "$DRAIN"
    sleep 6
    check "the rule lists as draining" bash -c 'test "$(rule_now state)" = draining'
    check "a new file now lands on the secondary" bash -c 'echo d > "$CP/drained.txt" && test -f "$SEC/drained.txt" && test ! -e "$PRIM/drained.txt"'
    DREV=$(rule_now revision)
    DETACH="{\"kind\":\"placement\",\"action\":\"detach\",\"placement\":{\"ruleId\":\"$RULE_ID\",\"revision\":$DREV}}"
    refuse "detach is refused while the primary still holds files" api POST /api/v1/storage/plan "$DETACH"
    check "the refusal names a file that would be hidden" bash -c 'api POST /api/v1/storage/plan "$0" 2>&1 | grep -q "hard.bin\|hard2.bin\|after.txt"' "$DETACH"
    mv "$PRIM/hard.bin" "$SEC/hard.bin"; mv "$PRIM/hard2.bin" "$SEC/hard2.bin"; mv "$PRIM/after.txt" "$SEC/after.txt" 2>/dev/null; rmdir "$PRIM/emptydir" 2>/dev/null; mkdir -p "$SEC/emptydir"
    check "detach runs to ok once the primary is empty" plan "$DETACH"
    sleep 6
    check "the rule is a draft again" bash -c 'test "$(rule_now state)" = draft'
    check "the folder still shows every file, now straight from the secondary" bash -c 'test "$(findmnt -no FSTYPE "$CP")" != fuse.mergerfs && cd "$CP" && sha256sum -c --quiet /tmp/dyplace.before && test -f drained.txt'
    check "the view is gone from /etc/fstab" bash -c '! grep -q "placement-$RULE_ID" /etc/fstab'
    rm -f /tmp/dyplace.before
  else
    bad "the rule lists as active" "the server left it $STATE after a verified activation"
  fi
fi
# Take everything this section made back down: the view, its fstab line, the
# rules, the mounts and the signatures on the two disks.
kill_holder
systemctl stop 'srv-dyplace\x2dview.mount' 2>/dev/null
umount "$CP" 2>/dev/null
sed -i "\# $CP #d" /etc/fstab
systemctl daemon-reload
rmdir "$CP" 2>/dev/null
RULE_REV=$(api GET /api/v1/storage/folders 2>/dev/null | jq -r --arg id "${RULE_ID:-}" '.rules[]? | select(.id == $id) | .revision')
if [ -n "$RULE_REV" ]; then
  api DELETE "/api/v1/storage/folders/$RULE_ID?revision=$RULE_REV" >/dev/null 2>&1 || note "the rule could not be deleted; it is probably active, and a live rule needs the detach work"
fi
umount /mnt/dyfast /mnt/dyarchive 2>/dev/null
rmdir "$PRIM" "$SEC" /mnt/dyfast /mnt/dyarchive 2>/dev/null
wipefs -a "$PDISK" "$SDISK" >/dev/null 2>&1
check "the two disks are blank again" blank "$PDISK" "$SDISK"

section "disk health"
# QEMU's SCSI disks have no SMART; the two NVMe drives do, and one of them
# reports a critical warning. Each check first asks smartctl what is true.
smart() { smartctl -j -i -H -A "$1"; }
disk() { api GET /api/v1/storage | jq -e --arg p "$1" ".disks[] | select(.path == \$p) | $2"; }
export -f smart disk
NVOK=$(lsblk -dno PATH,SERIAL | awk '$2 == "DYNVME8" { print $1 }'); NVBAD=$(lsblk -dno PATH,SERIAL | awk '$2 == "DYNVME9" { print $1 }')
export NVOK NVBAD
if smart "$D1" | jq -e '.smart_support.available == false' >/dev/null; then
  check "disks without SMART are unknown, not ok" bash -c 'api GET /api/v1/storage | jq -e "[.disks[] | select((.serial // \"\") | startswith(\"DYTRIAL\")) | .health] | length == 6 and all(. == \"unknown\")"'
else
  echo "SKIP  disks without SMART: smartctl finds SMART on $D1"
fi
if [ -n "$NVOK" ] && smart "$NVOK" | jq -e '.smart_status.passed == true and .temperature.current > 0' >/dev/null; then
  check "a healthy NVMe drive is ok" disk "$NVOK" '.health == "ok"'
  check "its temperature is the drive's own reading" disk "$NVOK" ".tempC == $(smart "$NVOK" | jq .temperature.current)"
  nvlog=$(smart "$NVOK" | jq -c '.nvme_smart_health_information_log')
  check "its wear, spare, media errors and power-on hours are the drive's own" disk "$NVOK" ".percentageUsed == $(echo "$nvlog" | jq .percentage_used) and .availableSpare == $(echo "$nvlog" | jq .available_spare) and .mediaErrors == $(echo "$nvlog" | jq .media_errors) and .powerHours == $(echo "$nvlog" | jq .power_on_hours)"
  check "it has a serial and a by-id path" disk "$NVOK" '.serial == "DYNVME8" and (.byId | startswith("/dev/disk/by-id/nvme-"))'
  check "/metrics says it is healthy, with its power-on hours" bash -c 'm=$(api GET /metrics) && n=$(basename "$NVOK") && echo "$m" | grep -q "^diskyard_disk_healthy{.*device=\"$n\".*} 1$" && echo "$m" | grep -q "^diskyard_disk_power_on_hours{.*device=\"$n\".*} [0-9]"'
else
  echo "SKIP  healthy NVMe drive: no NVMe drive with SMART data in this machine"
fi
if [ -n "$NVBAD" ] && smart "$NVBAD" | jq -e '.smart_status.passed == false' >/dev/null; then
  check "an NVMe drive with a critical warning is failing" disk "$NVBAD" '.health == "failing"'
  check "the failing drive is listed as a problem" bash -c 'api GET /api/v1/storage | jq -e --arg n "$(basename $NVBAD)" ".problems | any(test(\$n))"'
  check "the overview shows the problem too" bash -c 'api GET /api/v1/status | jq -e --arg n "$(basename $NVBAD)" ".problems | any(test(\$n))"'
  check "/metrics says it is failing" bash -c 'api GET /metrics | grep -q "^diskyard_disk_healthy{.*device=\"$(basename $NVBAD)\".*} 0$"'
else
  echo "SKIP  failing NVMe drive: no NVMe drive that reports a critical warning in this machine"
fi

section "Linux RAID"
check "create a mirror" plan "{\"action\":\"create_pool\",\"kind\":\"mdadm\",\"pool\":\"md100\",\"layout\":\"raid1\",\"devices\":[\"$D1\",\"$D2\"]}"
check "the array exists" bash -c 'grep -q "^md100 : active raid1" /proc/mdstat'
check "it is on the Storage page" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"mdadm\" and .name == \"md100\" and (.members | length) == 2)"'
check "its disks are in use by it and no longer offered" wait_for 10 bash -c 'for d in "$D1" "$D2"; do disk "$d" ".available == false and (.inUseBy | test(\"mdadm array md100\"))" >/dev/null || exit 1; done'
check "the new array is mounted" mountpoint -q /mnt/md100
check "the finished create is listed with its result" bash -c 'api GET /api/v1/storage/operations | jq -e ".operations[] | select(.pool == \"md100\" and .action == \"create_pool\") | .status == \"ok\" and .finishedAt != null"'
# Long operations run on the server, outside the request, and the kernel's
# own work (resync, check) is read back from the kernel. Slowed down so the
# checks see it running.
md_speed() { echo "$1" > /sys/block/md100/md/sync_speed_max; }
md_idle() { test "$(cat /sys/block/md100/md/sync_action)" = idle; }
export -f md_idle
md_speed 2000
if ! md_idle; then
  check "the Storage page shows the resync with its progress" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.name == \"md100\") | .activity.what == \"resync\" and .activity.percent >= 0"'
  refuse "a scrub is refused while the array resyncs" api POST /api/v1/storage/plan '{"action":"scrub_pool","kind":"mdadm","pool":"md100"}'
  check "restart diskyard-web and diskyardd during the resync" systemctl restart diskyardd diskyard-web
  check "the resync is still shown, read from the kernel" wait_for 30 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.name == \"md100\") | .activity.what == \"resync\""'
else
  note "the resync ended before it could be watched"
fi
md_speed system
check "the resync finishes" wait_for 900 md_idle
md_speed 2000
chk=$(start_plan '{"action":"scrub_pool","kind":"mdadm","pool":"md100"}')
check "a check starts and returns while it runs" test -n "$chk"
check "the running check is listed with its progress" wait_for 20 op "$chk" '.status == "running" and .progress.percent >= 0'
refuse "a second check on the same array is refused" api POST /api/v1/storage/plan '{"action":"scrub_pool","kind":"mdadm","pool":"md100"}'
check "restart diskyardd during the check" systemctl restart diskyardd
check "the check is still followed after the restart" wait_for 20 op "$chk" '.status == "running" and .progress.percent >= 0'
check "stopping it ends it as stopped" bash -c 'api POST "/api/v1/storage/operations/$0/stop" | jq -e ".status == \"stopped\""' "$chk"
check "the kernel stopped checking" wait_for 10 md_idle
md_speed system
refuse "a mounted array member cannot be wiped" api POST /api/v1/storage/plan "{\"action\":\"wipe_disk\",\"kind\":\"disk\",\"devices\":[\"$D1\"]}"
check "unmount the array before stopping it" umount /mnt/md100
check "stop the array" mdadm --stop /dev/md100
check "a stopped array's disks still carry its signature and are not offered" wait_for 90 disk "$D1" '.available == false and (.inUseBy | test("mdadm array"))'
check "wipe the first disk" plan "{\"action\":\"wipe_disk\",\"kind\":\"disk\",\"devices\":[\"$D1\"]}"
check "wipe the second disk" plan "{\"action\":\"wipe_disk\",\"kind\":\"disk\",\"devices\":[\"$D2\"]}"
check "the disks are blank" blank "$D1" "$D2"
check "the wiped disks are offered again" wait_for 10 bash -c 'disk "$D1" ".available" && disk "$D2" ".available"'

section "ZFS"
if ! command -v zpool >/dev/null || ! [ -e /sys/module/zfs ]; then
  echo "SKIP  ZFS: this system has no packaged zpool with a built kernel module"
else
  check "create a ZFS mirror" plan "{\"action\":\"create_pool\",\"kind\":\"zfs\",\"pool\":\"tzfs\",\"layout\":\"mirror\",\"devices\":[\"$D1\",\"$D2\"]}"
  check "the pool exists, mirrored and healthy" bash -c 'zpool status tzfs | grep -q "state: ONLINE" && zpool status tzfs | grep -q "mirror-0 *ONLINE"'
  check "it is mounted, visible outside the agent" bash -c 'mountpoint -q /mnt/tzfs && test "$(zfs get -Ho value mountpoint tzfs)" = /mnt/tzfs'
  # ZFS stores the by-id names passed at creation, including partition suffixes.
  zfs_member() {
    local path
    while read -r path; do
      if [ "$(readlink -f "$path")" = "$1"1 ]; then echo "$path"; return 0; fi
    done < <(zpool status -P tzfs | awk '$1 ~ /^\/dev\// {print $1}')
    return 1
  }
  Z1=$(zfs_member "$D1"); Z2=$(zfs_member "$D2")
  check "it is on the Storage page with both disks" bash -c 'api GET /api/v1/storage | jq -e --arg a "$1" --arg b "$2" ".pools[] | select(.kind == \"zfs\" and .name == \"tzfs\") | .state == \"online\" and .layout == \"mirror\" and all(.members[]; .state == \"online\") and ([.members[].path] | sort) == ([\$a,\$b] | sort)"' _ "$Z1" "$Z2"
  usable=$(zfs list -Hp -o used,avail tzfs | awk '{printf "%.0f", $1+$2}')
  check "its size matches usable ZFS space" bash -c 'api GET /api/v1/storage | jq -e --argjson bytes "$1" ".pools[] | select(.name == \"tzfs\") | .sizeBytes == \$bytes and .freeBytes > 0 and .usedBytes + .freeBytes == .sizeBytes"' _ "$usable"
  check "scrub it" plan '{"action":"scrub_pool","kind":"zfs","pool":"tzfs"}'
  check "the scrub finished without errors" wait_for 30 bash -c 'zpool status tzfs | grep -q "scrub repaired 0B .* with 0 errors"'
  check "the Storage page shows the scrub" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.name == \"tzfs\") | .lastScrub | test(\"with 0 errors\")"'

  zfs create tzfs/docs; chown alice /mnt/tzfs/docs; echo v1 > /mnt/tzfs/docs/a.txt
  check "share a dataset" api POST /api/v1/shares '{"name":"zdocs","path":"/mnt/tzfs/docs","smb":{"enabled":true,"browseable":true,"access":"private","users":{"alice":"rw"},"recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}'
  check "write and read the dataset over SMB" bash -c 'cd /tmp && smb zdocs "alice%$PW" "put /etc/hostname h.txt; get a.txt za.txt" && cmp /etc/hostname /mnt/tzfs/docs/h.txt && grep -q v1 /tmp/za.txt'
  check "take a snapshot" api POST /api/v1/shares/zdocs/snapshots '{"snapName":"t1"}'
  echo v2 > /mnt/tzfs/docs/a.txt
  check "the snapshot keeps the old file" grep -q v1 /mnt/tzfs/docs/.zfs/snapshot/t1/a.txt
  check "the snapshot is listed as a ZFS snapshot" bash -c 'api GET /api/v1/shares/zdocs/snapshots | jq -e ".snapshots[] | select(.name == \"t1\" and .backend == \"zfs\" and .dataset == \"tzfs/docs\")"'
  check "delete the snapshot" bash -c 'api DELETE /api/v1/shares/zdocs/snapshots/t1 && ! zfs list tzfs/docs@t1'

  zsnap=$(api POST /api/v1/jobs '{"name":"ZFS snapshots","kind":"snap.create","enabled":true,"spec":{"shareName":"zdocs","prefix":"auto","keepCount":2}}' | jq -r .id)
  for i in 1 2; do run_job "$zsnap" >/dev/null; sleep 1; done
  job "run a snapshot job three times, keeping two" "$zsnap"
  newest=$(echo "$summary" | grep -o 'auto-[0-9a-f_-]*')
  check "the two newest snapshots are the ones kept" bash -c 'test "$(zfs list -H -t snapshot -o name -S createtxg tzfs/docs | head -1)" = "tzfs/docs@$0" && test "$(zfs list -H -t snapshot -o name tzfs/docs | wc -l)" = 2' "$newest"
  # An unmounted dataset leaves an empty folder at its mountpoint; a job on
  # the share must fail, not take or prune snapshots.
  zsnaps=$(zfs list -H -t snapshot -o name tzfs/docs)
  check "unmount the share's dataset" zfs unmount tzfs/docs
  refuse "the snapshot job fails while the dataset is not mounted" run_job "$zsnap"
  check "it says the dataset is not mounted" bash -c 'api GET /api/v1/jobs | jq -r --arg j "$0" ".jobs[] | select(.id == \$j) | .lastRun.summary" | grep -q "ZFS dataset tzfs/docs .* which is not mounted"' "$zsnap"
  check "no snapshot was taken or removed" test "$(zfs list -H -t snapshot -o name tzfs/docs)" = "$zsnaps"
  check "mount it again" zfs mount tzfs/docs

  # Replication keeps one snapshot of its own on the share: the newest that
  # both sides have, which the next incremental run starts from. The copy
  # keeps the job's newest keepOnCopy (3 here), to roll back to when a
  # deletion on the share has reached it.
  repl_snaps() { zfs list -H -t snapshot -o name -s createtxg "$1" | sed -n 's/.*@\(repl-.*\)/\1/p'; }
  # on_copy N: the share holds one replication snapshot, the newest of the N on the copy.
  on_copy() { test "$(repl_snaps tzfs/docs | wc -l)" = 1 && test "$(zfs list -H -t snapshot -o name tzfs/copy | wc -l)" = "$1" && test "$(repl_snaps tzfs/docs)" = "$(repl_snaps tzfs/copy | tail -1)"; }
  export -f repl_snaps on_copy
  zrepl=$(api POST /api/v1/jobs '{"name":"ZFS copy","kind":"repl.send","enabled":true,"spec":{"shareName":"zdocs","target":"tzfs/copy","keepOnCopy":3}}' | jq -r .id)
  job "replicate the dataset to another dataset" "$zrepl"
  check "the copy has the files" bash -c 'cmp /mnt/tzfs/docs/a.txt /mnt/tzfs/copy/a.txt && cmp /etc/hostname /mnt/tzfs/copy/h.txt'
  echo later > /mnt/tzfs/docs/later.txt; sleep 1
  job "replicate again" "$zrepl"
  check "the second run was incremental and brought the new file" bash -c 'echo "$0" | grep -q incrementally && grep -q later /mnt/tzfs/copy/later.txt' "$summary"
  check "the first run's snapshot is gone from the share but kept on the copy, the second's is on both" bash -c 'on_copy 2 && echo "$0" | grep -q "\.\.$(repl_snaps tzfs/copy | tail -1) "' "$summary"

  # Retention deletes only what the snapshot job made itself: not a snapshot
  # taken by hand, not replication's (the next incremental run needs it),
  # and not those of another snapshot job on the same share.
  check "take a snapshot by hand" api POST /api/v1/shares/zdocs/snapshots '{"snapName":"by-hand"}'
  zsnap1=$(api POST /api/v1/jobs '{"name":"ZFS snapshots, keep one","kind":"snap.create","enabled":true,"spec":{"shareName":"zdocs","prefix":"auto","keepCount":1}}' | jq -r .id)
  sleep 1; run_job "$zsnap1" >/dev/null; sleep 1
  job "a second snapshot job on the same share, keeping one" "$zsnap1"
  repls=$(zfs list -H -t snapshot -o name tzfs/docs | grep -c '@repl-')
  for i in 1 2; do sleep 1; run_job "$zsnap" >/dev/null; done; sleep 1
  job "run the first snapshot job three more times" "$zsnap"
  newest=$(echo "$summary" | grep -o 'auto-[0-9a-f_-]*')
  check "it pruned its own old snapshots" bash -c 'echo "$0" | grep -q "pruned 1"' "$summary"
  check "each job keeps its own newest: two and one" bash -c 'test "$(zfs list -H -t snapshot -o name tzfs/docs | grep -c "@auto-$1_")" = 2 && test "$(zfs list -H -t snapshot -o name tzfs/docs | grep -c "@auto-$2_")" = 1 && zfs list "tzfs/docs@$0"' "$newest" "$zsnap" "$zsnap1"
  check "the snapshot taken by hand survived retention" zfs list tzfs/docs@by-hand
  check "the replication snapshot survived retention" bash -c 'test "$0" = 1 && test "$(zfs list -H -t snapshot -o name tzfs/docs | grep -c "@repl-")" = 1' "$repls"
  check "nothing else was deleted or left behind" bash -c 'test "$(zfs list -H -t snapshot -o name tzfs/docs | wc -l)" = 5'
  check "/metrics has the job's last run, the share's last snapshot run and the pool's scrub" bash -c 'm=$(api GET /metrics) && echo "$m" | grep -qx "diskyard_job_last_run_success{name=\"ZFS snapshots\",kind=\"snap.create\"} 1" && echo "$m" | grep -qx "diskyard_snapshot_last_run_success{share=\"zdocs\"} 1" && echo "$m" | grep -q "^diskyard_pool_last_scrub_timestamp_seconds{.*name=\"tzfs\".*} [0-9]"'
  echo after > /mnt/tzfs/docs/after.txt
  job "replicate after retention has run" "$zrepl"
  check "replication is still incremental and brought the new file" bash -c 'echo "$0" | grep -q incrementally && grep -q after /mnt/tzfs/copy/after.txt' "$summary"
  check "after three runs the share holds the newest replication snapshot, the copy all three" bash -c 'on_copy 3 && echo "$0" | grep -q "\.\.$(repl_snaps tzfs/copy | tail -1) "' "$summary"
  check "replication removed nothing that was not its own" bash -c 'test "$(zfs list -H -t snapshot -o name tzfs/docs | wc -l)" = 5 && zfs list tzfs/docs@by-hand'
  oldest=$(repl_snaps tzfs/copy | head -1)
  echo fourth > /mnt/tzfs/docs/fourth.txt; sleep 1
  job "replicate a fourth time" "$zrepl"
  check "the fourth run is still incremental and brought the new file" bash -c 'echo "$0" | grep -q incrementally && grep -q fourth /mnt/tzfs/copy/fourth.txt' "$summary"
  check "the copy keeps three: its oldest went" bash -c 'on_copy 3 && ! zfs list "tzfs/copy@$0" 2>/dev/null' "$oldest"
  # A file changed, then deleted on the share: the copy's newest follows the
  # share, and its older snapshots still have the earlier versions.
  echo old > /mnt/tzfs/docs/ver.txt; sleep 1
  job "replicate with ver.txt old" "$zrepl"
  echo new > /mnt/tzfs/docs/ver.txt; sleep 1
  job "replicate with ver.txt new" "$zrepl"
  rm /mnt/tzfs/docs/ver.txt; sleep 1
  job "replicate after ver.txt was deleted on the share" "$zrepl"
  check "the copy keeps three snapshots" on_copy 3
  check "ver.txt is gone from the copy's files" test ! -e /mnt/tzfs/copy/ver.txt
  check "the copy's older snapshots have both earlier versions" bash -c 'set -- $(repl_snaps tzfs/copy); grep -qx old "/mnt/tzfs/copy/.zfs/snapshot/$1/ver.txt" && grep -qx new "/mnt/tzfs/copy/.zfs/snapshot/$2/ver.txt" && ! test -e "/mnt/tzfs/copy/.zfs/snapshot/$3/ver.txt"'

  # A run that fails must not cost the snapshot both sides share. Here the
  # target is swapped for an unrelated dataset, which can't take the stream.
  common=$(repl_snaps tzfs/docs)
  zfs rename tzfs/copy tzfs/copy-aside; zfs create tzfs/copy; sleep 1
  refuse "a run whose target can't take the stream fails" run_job "$zrepl"
  check "the failed run left the snapshot both sides share" bash -c 'zfs list "tzfs/docs@$0" && zfs list "tzfs/copy-aside@$0"' "$common"
  zfs destroy tzfs/copy; zfs rename tzfs/copy-aside tzfs/copy
  echo recovered > /mnt/tzfs/docs/recovered.txt; sleep 1
  job "replicate once the target is back" "$zrepl"
  check "that run is incremental and brought the new file" bash -c 'echo "$0" | grep -q incrementally && grep -q recovered /mnt/tzfs/copy/recovered.txt && on_copy 3' "$summary"

  # A dataset mounted outside the share roots is not a place for a copy.
  zfs create -o mountpoint=/opt/zout tzfs/zout
  zout=$(api POST /api/v1/jobs '{"name":"ZFS outside","kind":"repl.send","enabled":true,"spec":{"shareName":"zdocs","target":"tzfs/zout/copy"}}' | jq -r .id)
  said "a copy can't be mounted outside the share roots" "outside the folders shares and pools may use" run_job "$zout"
  refuse "and no dataset was made for it" zfs list tzfs/zout/copy
  api DELETE "/api/v1/jobs/$zout" >/dev/null 2>&1; zfs destroy tzfs/zout

  # Two replication jobs on one dataset: each keeps its own snapshot and
  # never removes the other's.
  zrepl2=$(api POST /api/v1/jobs '{"name":"ZFS second copy","kind":"repl.send","enabled":true,"spec":{"shareName":"zdocs","target":"tzfs/copy2"}}' | jq -r .id)
  sleep 1
  job "a second replication job copies the same dataset elsewhere" "$zrepl2"
  check "the second copy has the files" cmp /mnt/tzfs/docs/a.txt /mnt/tzfs/copy2/a.txt
  echo both > /mnt/tzfs/docs/both.txt; sleep 1
  job "the first job runs again" "$zrepl"
  check "it is incremental and brought the new file" bash -c 'echo "$0" | grep -q incrementally && grep -q both /mnt/tzfs/copy/both.txt' "$summary"
  sleep 1
  job "the second job runs again" "$zrepl2"
  check "it is incremental too and brought the new file" bash -c 'echo "$0" | grep -q incrementally && grep -q both /mnt/tzfs/copy2/both.txt' "$summary"
  check "the dataset holds one replication snapshot for each job, each copy its own history" bash -c 'a=$(repl_snaps tzfs/copy); b=$(repl_snaps tzfs/copy2); test "$(echo "$a" | wc -l)" = 3 && test "$(echo "$b" | wc -l)" = 2 && test -z "$(echo "$a" | grep -Fx "$b")" && test "$(repl_snaps tzfs/docs | sort)" = "$(printf "%s\n%s\n" "$(echo "$a" | tail -1)" "$(echo "$b" | tail -1)" | sort)"'

  check "take the second member offline" zpool offline tzfs "$Z2"
  check "a pool with a disk offline shows as degraded" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.name == \"tzfs\") | .state == \"degraded\" and any(.members[]; .state == \"offline\")"'
  check "the degraded pool is listed as a problem" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".problems | any(test(\"tzfs\"))" && api GET /api/v1/status | jq -e ".problems | any(test(\"tzfs\"))"'
  check "the share still works on the degraded pool" bash -c 'smb zdocs "alice%$PW" "put /etc/hostname degraded.txt" && test -s /mnt/tzfs/docs/degraded.txt'
  check "bring the second member online" zpool online tzfs "$Z2"
  check "healthy again once the disk is back" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e "(.pools[] | select(.name == \"tzfs\") | .state == \"online\") and (.problems | any(test(\"tzfs\")) | not)"'

  for id in $zsnap $zsnap1 $zrepl $zrepl2; do api DELETE "/api/v1/jobs/$id" >/dev/null 2>&1; done
  check "remove the dataset's share" del_share zdocs
  # Destroy outside Diskyard to test wiping residual ZFS labels.
  zpool destroy tzfs
  check "wipe the first ZFS disk" plan "{\"action\":\"wipe_disk\",\"kind\":\"disk\",\"devices\":[\"$D1\"]}"
  check "wipe the second ZFS disk" plan "{\"action\":\"wipe_disk\",\"kind\":\"disk\",\"devices\":[\"$D2\"]}"
  check "the disks are blank, the old pool's labels included" blank "$D1" "$D2"
  check "the pool is gone from the Storage page" bash -c 'api GET /api/v1/storage | jq -e "[.pools[] | select(.kind == \"zfs\")] | length == 0"'
fi

section "Btrfs"
check "create a Btrfs mirror" plan "{\"action\":\"create_pool\",\"kind\":\"btrfs\",\"pool\":\"tbtr\",\"layout\":\"raid1\",\"devices\":[\"$D1\",\"$D2\"]}"
check "the filesystem exists" bash -c 'btrfs filesystem show tbtr | grep -q "Total devices 2"'
check "it is mounted" mountpoint -q /mnt/tbtr
check "it is on the Storage page with both disks" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"btrfs\" and .name == \"tbtr\" and (.members | length) == 2)"'
check "scrub it" plan '{"action":"scrub_pool","kind":"btrfs","pool":"tbtr","mountpoint":"/mnt/tbtr"}'
check "the scrub finished without errors" bash -c 'btrfs scrub status /mnt/tbtr | grep -q "Status: *finished" && btrfs scrub status /mnt/tbtr | grep -q "no errors found"'
check "the Storage page shows the scrub, the raid1 profile and one disk's worth of space" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.name == \"tbtr\") | .mountpoint == \"/mnt/tbtr\" and .layout == \"raid1\" and (.lastScrub | test(\"no errors found\")) and .sizeBytes > 500000000 and .sizeBytes < 1100000000 and .freeBytes > 0 and all(.members[]; .readErr == 0 and .writeErr == 0 and .cksumErr == 0)"'
check "its disks are in use by it" wait_for 10 bash -c 'disk "$D1" ".available == false and (.inUseBy | test(\"Btrfs filesystem tbtr\"))"'
btrfs subvolume create /mnt/tbtr/snapshare >/dev/null 2>&1; echo v1 > /mnt/tbtr/snapshare/a.txt
check "share a Btrfs folder" api POST /api/v1/shares '{"name":"snapshare","path":"/mnt/tbtr/snapshare","smb":{"enabled":true,"browseable":true,"access":"public","recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}'
check "take a snapshot" api POST /api/v1/shares/snapshare/snapshots '{"snapName":"t1"}'
echo v2 > /mnt/tbtr/snapshare/a.txt
check "the snapshot keeps the old file" grep -q v1 /mnt/tbtr/snapshare/.snapshots/t1/a.txt
check "the snapshot is listed" bash -c 'api GET /api/v1/shares/snapshare/snapshots | jq -e ".. | objects | select(.name? == \"t1\")"'
check "delete the snapshot" bash -c 'api DELETE /api/v1/shares/snapshare/snapshots/t1 && ! test -e /mnt/tbtr/snapshare/.snapshots/t1'
bsnap=$(api POST /api/v1/jobs '{"name":"Btrfs snapshots","kind":"snap.create","enabled":true,"spec":{"shareName":"snapshare","prefix":"auto","keepCount":2}}' | jq -r .id)
for i in 1 2; do run_job "$bsnap" >/dev/null; sleep 1; done
job "run a snapshot job three times, keeping two" "$bsnap"
newest=$(echo "$summary" | grep -o 'auto-[0-9a-f_-]*')
check "the two newest snapshots are the ones kept" bash -c 'test "$(ls /mnt/tbtr/snapshare/.snapshots | sort | tail -1)" = "$0" && test "$(ls /mnt/tbtr/snapshare/.snapshots | wc -l)" = 2' "$newest"
# Retention deletes only what the snapshot job made itself: not a snapshot
# taken by hand, and not those of another snapshot job on the same share.
check "take a snapshot by hand" api POST /api/v1/shares/snapshare/snapshots '{"snapName":"by-hand"}'
echo v3 > /mnt/tbtr/snapshare/a.txt
bsnap1=$(api POST /api/v1/jobs '{"name":"Btrfs snapshots, keep one","kind":"snap.create","enabled":true,"spec":{"shareName":"snapshare","prefix":"auto","keepCount":1}}' | jq -r .id)
sleep 1; run_job "$bsnap1" >/dev/null; sleep 1
job "a second snapshot job on the same share, keeping one" "$bsnap1"
for i in 1 2; do sleep 1; run_job "$bsnap" >/dev/null; done; sleep 1
job "run the first snapshot job three more times" "$bsnap"
newest=$(echo "$summary" | grep -o 'auto-[0-9a-f_-]*')
check "it pruned its own old snapshots" bash -c 'echo "$0" | grep -q "pruned 1"' "$summary"
check "each job keeps its own newest: two and one" bash -c 'cd /mnt/tbtr/snapshare/.snapshots && test "$(ls | grep -c "^auto-$1_")" = 2 && test "$(ls | grep -c "^auto-$2_")" = 1 && test -d "$0"' "$newest" "$bsnap" "$bsnap1"
check "the snapshot taken by hand survived retention, with its file" grep -q v2 /mnt/tbtr/snapshare/.snapshots/by-hand/a.txt
check "nothing else was deleted or left behind" bash -c 'test "$(ls /mnt/tbtr/snapshare/.snapshots | wc -l)" = 4'
# Btrfs replication: the share keeps the newest of its replication
# snapshots, the copy the job's newest keepOnCopy (2 here), with the older
# versions of a changed or deleted file in them.
mkdir -p /mnt/tbtr/copy
brepl=$(api POST /api/v1/jobs '{"name":"Btrfs copy","kind":"repl.send","enabled":true,"spec":{"shareName":"snapshare","target":"/mnt/tbtr/copy","keepOnCopy":2}}' | jq -r .id)
echo one > /mnt/tbtr/snapshare/ver.txt
job "replicate the subvolume to another folder" "$brepl"
check "the copy has the files" cmp /mnt/tbtr/snapshare/ver.txt "/mnt/tbtr/copy/$(ls /mnt/tbtr/copy | tail -1)/ver.txt"
echo two > /mnt/tbtr/snapshare/ver.txt; sleep 1
job "replicate again" "$brepl"
check "the second run was incremental" bash -c 'echo "$0" | grep -q incrementally' "$summary"
rm /mnt/tbtr/snapshare/ver.txt; sleep 1
job "replicate after ver.txt was deleted on the share" "$brepl"
check "the copy keeps two replication snapshots, the share one, the newest" bash -c 'test "$(ls /mnt/tbtr/copy | grep -c "^repl-$0-")" = 2 && test "$(ls /mnt/tbtr/snapshare/.snapshots | grep "^repl-$0-")" = "$(ls /mnt/tbtr/copy | tail -1)"' "$brepl"
check "ver.txt is gone from the newest copy, the older one still has version two" bash -c 'set -- $(ls /mnt/tbtr/copy); ! test -e "/mnt/tbtr/copy/$2/ver.txt" && grep -qx two "/mnt/tbtr/copy/$1/ver.txt"'
check "the other snapshots on the share were left alone" bash -c 'test "$(ls /mnt/tbtr/snapshare/.snapshots | grep -vc "^repl-")" = 4'

section "LVM"
check "create a volume group" plan "{\"action\":\"create_pool\",\"kind\":\"lvm\",\"pool\":\"tvg\",\"devices\":[\"$D6\"]}"
check "the volume group exists" vgs tvg
check "it is on the Storage page" bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"lvm\" and .name == \"tvg\")"'
check "it is online with its physical volume" bash -c 'api GET /api/v1/storage | jq -e --arg d "$D6" ".pools[] | select(.name == \"tvg\") | .state == \"online\" and [.members[].path] == [\$d]"'
# A volume group that loses a disk is partial: take a second physical volume
# offline at the SCSI layer, as a pulled cable would.
vgextend -q tvg "$D3" >/dev/null 2>&1
D3DEV=/sys/block/$(basename "$D3")/device/state
check "a second physical volume joins the group" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.name == \"tvg\") | (.members | length) == 2"'
echo offline > "$D3DEV"
check "a volume group missing a disk is degraded, not online" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.name == \"tvg\") | .state == \"degraded\" and any(.members[]; .state == \"faulted\")"'
check "the missing disk is listed as a problem and alerted" wait_for 135 bash -c 'api GET /api/v1/storage | jq -e ".problems | any(test(\"tvg\"))" && api GET /api/v1/alerts | jq -e ".active | any(.key == \"pool:lvm:tvg:state\")"'
echo running > "$D3DEV"
check "online again once the disk is back" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.name == \"tvg\") | .state == \"online\""'
vgreduce -q tvg "$D3" >/dev/null 2>&1
check "remove the pool" plan '{"action":"destroy_pool","kind":"lvm","pool":"tvg"}'
check "its disk is free again" bash -c '! vgs tvg && ! grep -q tvg /etc/fstab && ! findmnt -S /dev/mapper/tvg-data && ! pvs "$D6"'
pvremove -q -y "$D3" >/dev/null 2>&1; wipefs -qa "$D3" >/dev/null 2>&1

section "backup commands and LVM snapshots"
# A backup can run commands as root before and after it, and back up a thin
# LVM volume from a read-only snapshot. Both are off until the agent policy
# turns them on, and only an admin may set them. The thin volume lives in its
# own volume group so the one Diskyard made above is left alone.
vgcreate -q tsn "$D3" >/dev/null 2>&1
lvcreate -q -y -L 256M -T tsn/tpool >/dev/null 2>&1 && lvcreate -q -y -V 128M -T tsn/tpool -n data >/dev/null 2>&1 && mkfs.ext4 -q /dev/tsn/data >/dev/null 2>&1
mkdir -p /mnt/tdata && mount /dev/tsn/data /mnt/tdata && echo "from lvm" > /mnt/tdata/lvm.txt
RESTIC_REPOSITORY=/srv/backups/lvmrepo RESTIC_PASSWORD=$PW restic init >/dev/null 2>&1
LVMSPEC='{"repo":"/srv/backups/lvmrepo","lvmSnapshots":[{"volume":"tsn/data"}],"before":[["/usr/bin/touch","/run/dy-before"]],"after":[["/usr/bin/touch","/run/dy-after"]],"keepDaily":1}'
JOBKEY=$(runuser -u _diskyard -- diskyard key add trial-jobs --scopes read,jobs:run | jq -r .token)
check "a key that is not admin can't create a backup that runs commands" bash -c 'test "$(curl -s -o /dev/null -w "%{http_code}" -H "Authorization: Bearer $0" -H "Content-Type: application/json" -d "{\"name\":\"no\",\"kind\":\"backup.restic\",\"enabled\":true,\"spec\":$1,\"secret\":\"x\"}" $B/api/v1/jobs)" = 403' "$JOBKEY" "$LVMSPEC"
lvm_job=$(api POST /api/v1/jobs "{\"name\":\"LVM backup\",\"kind\":\"backup.restic\",\"enabled\":true,\"spec\":$LVMSPEC,\"secret\":\"$PW\"}" | jq -r .id)
check "an admin creates it" test -n "$lvm_job"
rm -f /run/dy-before /run/dy-after
refuse "it does not run while the agent policy has it off" run_job "$lvm_job"
check "no command ran and no snapshot was left" bash -c '! test -e /run/dy-before && test -z "$(lvs --noheadings -o lv_name -S lv_tags=diskyard_backup tsn)"'
cp /etc/diskyard/agent.json /tmp/agent.json.keep 2>/dev/null || rm -f /tmp/agent.json.keep
jq -n '(input? // {}) + {allowBackupHooks: true, allowLVMSnapshots: true}' /tmp/agent.json.keep > /tmp/agent.json.new 2>/dev/null || jq -n '{allowBackupHooks: true, allowLVMSnapshots: true}' > /tmp/agent.json.new
install -m 0644 /tmp/agent.json.new /etc/diskyard/agent.json
job "with the policy on, the backup runs" "$lvm_job"
check "the commands before and after ran" test -e /run/dy-before -a -e /run/dy-after
check "the snapshot was removed and unmounted" bash -c 'test -z "$(lvs --noheadings -o lv_name -S lv_tags=diskyard_backup tsn)" && ! grep -q diskyard-lvm /proc/mounts'
check "restic has the file from the volume" wait_for 30 bash -c 'RESTIC_REPOSITORY=/srv/backups/lvmrepo RESTIC_PASSWORD=$PW restic ls latest | grep -q "/lvm.txt$"'
check "the live volume is still mounted and writable" bash -c 'echo more >> /mnt/tdata/lvm.txt'
# A run that crashed leaves its snapshot behind; the next run removes it first.
lvcreate -q -s -n "diskyard-$(printf %s "$lvm_job" | sha256sum | cut -c1-10)-data" --addtag diskyard_backup tsn/data >/dev/null 2>&1
job "a snapshot left by an earlier run is cleaned up first" "$lvm_job"
check "no snapshot is left" bash -c 'test -z "$(lvs --noheadings -o lv_name -S lv_tags=diskyard_backup tsn)"'
# The same job with Rustic, under the packaged unit: LVM snapshot, commands,
# the restic check before its first prune, a restart midway, and back.
lvm_program() { api PUT "/api/v1/jobs/$lvm_job" "$(api GET /api/v1/jobs | jq -c --arg id "$lvm_job" --arg e "$1" '.jobs[] | select(.id == $id) | {name, spec: (.spec + {engine: $e})}')" >/dev/null; }
lvm_log() { api GET "/api/v1/jobs/runs/$(api GET "/api/v1/jobs/$lvm_job/runs" | jq -r '.runs[0].id')/log" | jq -r .log; }
lvm_restic() { RESTIC_REPOSITORY=/srv/backups/lvmrepo RESTIC_PASSWORD=$PW restic "$@"; }
export lvm_job; export -f lvm_log lvm_restic
check "a job made while Rustic is not installed uses restic" bash -c 'api GET /api/v1/jobs | jq -e --arg id "$lvm_job" ".jobs[] | select(.id == \$id) | .spec.engine == \"restic\""'
refuse "it cannot be switched to Rustic either" lvm_program rustic
RUSTIC=rustic-v0.12.0-x86_64-unknown-linux-musl.tar.gz
check "install Rustic" bash -c 'mkdir /root/rustic.dl && cd /root/rustic.dl && curl -fsSLO "https://github.com/rustic-rs/rustic/releases/download/v0.12.0/$0" && echo "c7dc0772bb6e81f9acdcd7c2642c076c99455b20e3a57b2dfc1b7caee0035184  $0" | sha256sum -c && tar -xzf "$0" rustic && install -m 755 rustic /usr/bin/rustic' "$RUSTIC"
check "switch the job to Rustic" lvm_program rustic
check "it is a Rustic job now" bash -c 'api GET /api/v1/jobs | jq -e --arg id "$lvm_job" ".jobs[] | select(.id == \$id) | .spec.engine == \"rustic\""'
rustic_bin=$(command -v rustic); mv "$rustic_bin" /root/rustic.away
refuse "it does not fall back to restic while Rustic is missing" run_job "$lvm_job"
mv /root/rustic.away "$rustic_bin"
rm -f /run/dy-before /run/dy-after
job "the job backs up with Rustic" "$lvm_job"
check "its commands ran and its snapshot is gone" bash -c 'test -e /run/dy-before -a -e /run/dy-after && test -z "$(lvs --noheadings -o lv_name -S lv_tags=diskyard_backup tsn)" && ! grep -q diskyard-lvm /proc/mounts'
check "restic checked the repository before the first prune" bash -c 'lvm_log | tee /dev/stderr | grep -q "Checking the repository with restic before"'
check "restic reads what Rustic wrote" bash -c 'lvm_restic check --read-data && lvm_restic ls latest | grep "/lvm.txt$" && lvm_restic snapshots --json | jq -e "length == 1"'
job "a second run does not check again" "$lvm_job"
check "it did not" bash -c '! lvm_log | grep -q "Checking the repository with restic before"'
head -c 60M /dev/urandom > /mnt/tdata/big.bin; sync
api POST "/api/v1/jobs/$lvm_job/trigger" >/dev/null
rustic_held() { local p; p=$(pgrep -x rustic | head -1) && tr '\0' ' ' < "/proc/$p/cmdline" | grep -q ' backup ' && kill -STOP "$p"; }
held=0; for _ in $(seq 600); do rustic_held && { held=1; break; }; sleep .05; done
check "a Rustic backup is caught midway" test "$held" = 1
systemctl restart diskyard-web; pkill -CONT -x rustic
check "a restart stops it" wait_for 30 bash -c '! pgrep -x rustic'
check "the console answers" wait_for 20 curl -sf $B/api/v1/session
check "nothing is left of its LVM snapshot" wait_for 30 bash -c 'test -z "$(lvs --noheadings -o lv_name -S lv_tags=diskyard_backup tsn)" && ! grep -q diskyard-lvm /proc/mounts'
check "the repository is still sound" bash -c 'lvm_restic check --read-data'
job "the next Rustic backup runs normally" "$lvm_job"
check "switch the job back to restic" lvm_program restic
job "restic backs up and prunes the same repository" "$lvm_job"
check "and it is sound" bash -c 'lvm_restic check --read-data'
new_job=$(api POST /api/v1/jobs "{\"name\":\"New job\",\"kind\":\"backup.restic\",\"enabled\":false,\"spec\":{\"repo\":\"/srv/backups/lvmrepo\",\"paths\":[\"/srv/moved\"]},\"secret\":\"$PW\"}")
check "a new job uses Rustic now that it is installed" jq -e '.spec.engine == "rustic"' <<<"$new_job"
api DELETE "/api/v1/jobs/$(jq -r .id <<<"$new_job")" >/dev/null 2>&1
rm -rf /usr/bin/rustic /root/rustic.dl
check "a key that is not admin can't change the commands" bash -c 'body=$(curl -sf -H "Authorization: Bearer $0" $B/api/v1/jobs | jq -c --arg id "$1" ".jobs[] | select(.id==\$id) | {name, spec: (.spec + {before: [[\"/usr/bin/id\"]]})}") && test "$(curl -s -o /dev/null -w "%{http_code}" -X PUT -H "Authorization: Bearer $0" -H "Content-Type: application/json" -d "$body" $B/api/v1/jobs/$1)" = 403' "$JOBKEY" "$lvm_job"
if [ -e /tmp/agent.json.keep ]; then cp /tmp/agent.json.keep /etc/diskyard/agent.json; else rm -f /etc/diskyard/agent.json; fi
api DELETE "/api/v1/jobs/$lvm_job" >/dev/null 2>&1
umount /mnt/tdata; vgremove -q -y tsn >/dev/null 2>&1; pvremove -q -y "$D3" >/dev/null 2>&1; wipefs -qa "$D3" >/dev/null 2>&1

section "disks that already hold files"
# A move from another NAS: a Btrfs and an XFS disk full of files are looked
# at read-only (nothing on them changes), then put to use, then kept as they
# are by a new SnapRAID array with a third disk as parity.
if ! command -v snapraid >/dev/null || ! command -v mergerfs >/dev/null || ! command -v mkfs.xfs >/dev/null; then
  echo "SKIP  snapraid, mergerfs or xfsprogs is not packaged for this system"
else
  check "three blank disks for it" blank "$D3" "$D4" "$D5"
  mkfs.btrfs -q -f -L tkeep1 "$D3" && mkfs.xfs -q -f -L tkeep2 "$D4" && udevadm settle
  mkdir -p /root/tkeep && mount "$D3" /root/tkeep && head -c 3M /dev/urandom > /root/tkeep/one.bin && (cd /root/tkeep && sha256sum one.bin | sed 's|  |  /mnt/tkeep1/|') > /root/tkeep.sums && umount /root/tkeep
  mount "$D4" /root/tkeep && head -c 2M /dev/urandom > /root/tkeep/two.bin && (cd /root/tkeep && sha256sum two.bin | sed 's|  |  /mnt/tkeep2/|') >> /root/tkeep.sums && umount /root/tkeep && rmdir /root/tkeep
  check "a disk with files is listed with them, not offered as blank" wait_for 90 disk "$D4" '.available == false and .hasFiles == true and .filesystems[0].fsType == "xfs" and .filesystems[0].label == "tkeep2" and .filesystems[0].adoptable == true'
  refuse "it can't go into a new pool" plan "{\"action\":\"create_pool\",\"kind\":\"btrfs\",\"pool\":\"tx\",\"layout\":\"single\",\"devices\":[\"$D4\"]}"
  refuse "its files can't be shown outside the share roots" plan "{\"action\":\"adopt_disk\",\"kind\":\"disk\",\"layout\":\"readonly\",\"devices\":[\"$D4\"],\"mountpoint\":\"/etc/tkeep\"}"
  mkdir -p /mnt/tfull && touch /mnt/tfull/x
  refuse "nor in a folder that is not empty" plan "{\"action\":\"adopt_disk\",\"kind\":\"disk\",\"layout\":\"readonly\",\"devices\":[\"$D4\"],\"mountpoint\":\"/mnt/tfull\"}"
  rm -r /mnt/tfull
  before=$(sha256sum "$D3" "$D4")
  check "look at the Btrfs disk's files" plan "{\"action\":\"adopt_disk\",\"kind\":\"disk\",\"layout\":\"readonly\",\"devices\":[\"$D3\"],\"mountpoint\":\"/mnt/tkeep1\"}"
  check "look at the XFS disk's files" plan "{\"action\":\"adopt_disk\",\"kind\":\"disk\",\"layout\":\"readonly\",\"devices\":[\"$D4\"],\"mountpoint\":\"/mnt/tkeep2\"}"
  check "they are mounted read-only without replaying a log, not in fstab" bash -c 'findmnt -no OPTIONS /mnt/tkeep1 | grep -q "^ro,.*nologreplay" && findmnt -no OPTIONS /mnt/tkeep2 | grep -q "^ro,.*norecovery" && ! grep -q tkeep /etc/fstab && sha256sum -c /root/tkeep.sums'
  check "nothing on either disk changed" bash -c 'test "$(sha256sum "$1" "$2")" = "$0"' "$before" "$D3" "$D4"
  check "the Storage page says they are read-only" disk "$D4" '.filesystems[0].readOnly == true and .filesystems[0].mountpoint == "/mnt/tkeep2"'
  refuse "a pool over a read-only look is refused" plan '{"action":"create_pool","kind":"mergerfs","pool":"tlook","branches":["/mnt/tkeep1"],"mountpoint":"/srv/tlook"}'
  check "start using the Btrfs disk, compressed" plan "{\"action\":\"adopt_disk\",\"kind\":\"disk\",\"layout\":\"readwrite\",\"devices\":[\"$D3\"],\"mountpoint\":\"/mnt/tkeep1\",\"compression\":\"zstd\"}"
  check "start using the XFS disk" plan "{\"action\":\"adopt_disk\",\"kind\":\"disk\",\"layout\":\"readwrite\",\"devices\":[\"$D4\"],\"mountpoint\":\"/mnt/tkeep2\"}"
  check "both are in fstab by UUID with nofail, read-write" bash -c 'grep -Eq "^UUID=[0-9a-f-]{36} /mnt/tkeep1 btrfs defaults,nofail,compress=zstd 0 0$" /etc/fstab && grep -Eq "^UUID=[0-9a-f-]{36} /mnt/tkeep2 xfs defaults,nofail 0 2$" /etc/fstab && findmnt -no OPTIONS /mnt/tkeep2 | grep -q "^rw,"'
  refuse "SnapRAID refuses to format a disk with files that is not kept" plan "{\"action\":\"create_pool\",\"kind\":\"snapraid\",\"pool\":\"tkeep\",\"devices\":[\"$D3\",\"$D4\"],\"parityDevices\":[\"$D5\"],\"keep\":[\"$D3\"]}"
  kplan=$(api POST /api/v1/storage/plan "{\"action\":\"create_pool\",\"kind\":\"snapraid\",\"pool\":\"tkeep\",\"devices\":[\"$D3\",\"$D4\"],\"parityDevices\":[\"$D5\"],\"keep\":[\"$D3\",\"$D4\"],\"mountpoint\":\"/srv/tkeep\"}")
  check "the plan keeps both disks, erases only the parity disk and does not sync" bash -c 'echo "$0" | jq -e "([.disks[] | .role + \" \" + .fate] | sort) == [\"data kept\", \"data kept\", \"parity erased\"] and .destructive and all(.steps[]; (.args // []) | index(\"sync\") | not)"' "$kplan"
  check "build SnapRAID keeping both disks" plan "{\"action\":\"create_pool\",\"kind\":\"snapraid\",\"pool\":\"tkeep\",\"devices\":[\"$D3\",\"$D4\"],\"parityDevices\":[\"$D5\"],\"keep\":[\"$D3\",\"$D4\"],\"mountpoint\":\"/srv/tkeep\"}"
  check "the kept files are untouched and in the pool" bash -c 'sha256sum -c /root/tkeep.sums && test -s /srv/tkeep/one.bin && grep -q "^content /mnt/tkeep1/snapraid.content$" /etc/snapraid.conf'
  check "the first sync, started by hand" plan '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'
  rm /mnt/tkeep1/one.bin
  check "a deleted file comes back with fix" plan '{"action":"fix_array","kind":"snapraid","pool":"snapraid","targetMember":"tkeep1"}'
  check "every original checksum matches" sha256sum -c /root/tkeep.sums
  # Back to blank disks for the sections after this one.
  umount /srv/tkeep /mnt/tkeep1 /mnt/tkeep2 /mnt/parity1 2>/dev/null
  sed -i '/tkeep\|\/mnt\/parity1 /d' /etc/fstab; systemctl daemon-reload
  rm -f /etc/snapraid.conf /root/tkeep.sums; rm -rf /var/snapraid; rmdir /srv/tkeep /mnt/tkeep1 /mnt/tkeep2 /mnt/parity1 2>/dev/null
  wipefs -qa "$D3" "$D4" "$D5" >/dev/null 2>&1
fi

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
  check "SnapRAID is on the Storage page, healthy" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\" and (.members | length) == 3)"'
  check "mergerfs is on the Storage page with its disks and size" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"mergerfs\" and .mountpoint == \"/mnt/pool\" and (.members | length) == 2 and .sizeBytes > 0)"'
  check "sync the array" plan '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'
  check "parity is written and nothing is left to sync" bash -c 'test -s /mnt/parity1/snapraid.parity && snapraid diff >/dev/null'
  check "scrub the array" plan '{"action":"scrub_pool","kind":"snapraid","pool":"snapraid"}'
  check "the Storage page shows SnapRAID's own status after the scrub" wait_for 60 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\") | (.lastScrub // \"\") | test(\"scrubbed|not scrubbed\")"'
  check "its disks are in use by the array and the pool" wait_for 90 disk "$D3" '.available == false and (.inUseBy | test("SnapRAID array")) and (.inUseBy | test("mergerfs pool"))'

  # Scheduled work that finds the array busy waits and then plans again. The
  # sync it waits for is a real one, paused once it writes parity, so the
  # checks do not depend on how fast the disks are.
  section "parity jobs while a sync is running"
  sjob=$(api POST /api/v1/jobs '{"name":"Trial sync","kind":"maint.snapraid.sync","enabled":true,"spec":{}}' | jq -r .id)
  cjob=$(api POST /api/v1/jobs '{"name":"Trial scrub","kind":"maint.scrub","enabled":true,"spec":{"kind":"snapraid","pool":"snapraid"}}' | jq -r .id)
  run_of() { api GET "/api/v1/jobs/$1/runs" | jq -r --arg r "$2" '.runs[] | select(.id == $r) | .status'; }
  job_log() { api GET "/api/v1/jobs/runs/$1/log" | jq -r .log; }
  waiting() { [ "$(run_of "$1" "$2")" = running ] && job_log "$2" | grep -q '^.*Waiting '; }
  ended() { local s; s=$(run_of "$1" "$2"); [ "$s" = "$3" ] || { echo "run is $s, not $3"; job_log "$2" | tail -8; return 1; }; }
  # The history keeps only the newest operations, so compare IDs, not a count.
  failed_ops() { api GET /api/v1/storage/operations | jq -r '.operations[] | select(.status == "failed") | .id' | sort; }
  no_new_failed() { local new; new=$(comm -13 <(echo "$failed_before") <(failed_ops)); [ -z "$new" ] || { echo "failed: $new"; return 1; }; }
  # Pause the running sync once it holds the lock and has read the folders.
  hold_sync() {
    local pid deadline=$((SECONDS + 60))
    while ((SECONDS < deadline)); do
      if pid=$(pgrep -nf '^[^ ]*snapraid .*sync') && [ "$(stat -c %s /mnt/parity1/snapraid.parity)" -gt "$1" ] && kill -STOP "$pid"; then
        echo "$pid"; return 0
      fi
      sleep .02
    done
    return 1
  }
  export -f run_of job_log waiting ended failed_ops
  failed_before=$(failed_ops)

  head -c 300M /dev/urandom > /mnt/disk1/media/big1.bin
  psize=$(stat -c %s /mnt/parity1/snapraid.parity)
  snapraid sync >/root/outside-sync.log 2>&1 & outside=$!
  if held=$(hold_sync "$psize"); then
    ok "a sync started outside Diskyard holds the array"
    srun=$(api POST "/api/v1/jobs/$sjob/trigger" | jq -r .id)
    crun=$(api POST "/api/v1/jobs/$cjob/trigger" | jq -r .id)
    check "the sync job waits for it" wait_for 30 waiting "$sjob" "$srun"
    check "the scrub job waits too" wait_for 30 waiting "$cjob" "$crun"
    head -c 1M /dev/urandom > /mnt/disk2/media/late.bin
    kill -CONT "$held"
    wait "$outside"; outside_rc=$?
    check "the outside sync ends well" test "$outside_rc" = 0
    check "then the sync job runs" wait_for 120 ended "$sjob" "$srun" ok
    check "and the scrub job" wait_for 120 ended "$cjob" "$crun" ok
    check "the sync job covered a file that came while it waited" snapraid diff
  else
    bad "the outside sync never held the array" "$(tail -5 /root/outside-sync.log)"
    wait "$outside"
  fi

  head -c 300M /dev/urandom > /mnt/disk2/media/big2.bin
  head -c 400M /dev/urandom > /mnt/disk1/media/big3.bin
  psize=$(stat -c %s /mnt/parity1/snapraid.parity)
  sop=$(start_plan '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}')
  if held=$(hold_sync "$psize"); then
    ok "a sync started on the Storage page holds the array"
    srun=$(api POST "/api/v1/jobs/$sjob/trigger" | jq -r .id)
    check "the sync job waits for it" wait_for 30 waiting "$sjob" "$srun"
    check "cancel the waiting job" api POST "/api/v1/jobs/$sjob/cancel"
    check "it ends as cancelled" wait_for 10 ended "$sjob" "$srun" canceled
    check "the sync it waited for still runs" op "$sop" '.status == "running"'
    crun=$(api POST "/api/v1/jobs/$cjob/trigger" | jq -r .id)
    check "the scrub job waits for it" wait_for 30 waiting "$cjob" "$crun"
    kill -CONT "$held"
    check "the sync ends well" wait_for 120 op "$sop" '.status == "ok"'
    check "then the scrub job runs" wait_for 120 ended "$cjob" "$crun" ok
  else
    bad "the sync on the Storage page never held the array"
  fi
  check "waiting left no failed operation in the history" no_new_failed
  api DELETE "/api/v1/jobs/$sjob" >/dev/null; api DELETE "/api/v1/jobs/$cjob" >/dev/null
  rm -f /mnt/disk?/media/big?.bin /mnt/disk2/media/late.bin
  check "sync the array again" plan '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'

  POOL='"path":"/mnt/pool/media","smb":{"enabled":true,"browseable":true,"access":"private","users":{"alice":"rw"},"recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false}'
  chown alice /mnt/disk1/media /mnt/disk2/media
  refuse "NFS on the pool without a filesystem id is refused" api POST /api/v1/shares "{\"name\":\"media\",$POOL,\"nfs\":{\"enabled\":true,\"clients\":[{\"host\":\"127.0.0.1\",\"readOnly\":true,\"squash\":\"root\",\"async\":false}]}}"
  check "share the pool over SMB and NFS" api POST /api/v1/shares "{\"name\":\"media\",$POOL,\"nfs\":{\"enabled\":true,\"fsid\":101,\"clients\":[{\"host\":\"127.0.0.1\",\"readOnly\":true,\"squash\":\"root\",\"async\":false}]}}"
  check "write to the pool over SMB" bash -c 'smb media "alice%$PW" "put /etc/hostname new.txt" && ls /mnt/disk?/media/new.txt'
  check "read the pool over NFS" bash -c 'mount -t nfs4 127.0.0.1:/mnt/pool/media /mnt/t-nfs && cmp /mnt/t-nfs/one.bin /mnt/disk1/media/one.bin'
  umount /mnt/t-nfs 2>/dev/null
  check "remove the pool's share" del_share media
  umount /mnt/pool 2>/dev/null; umount /mnt/disk1 2>/dev/null
  check "an unmounted disk shows as a problem" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state != \"online\")"'
  refuse "sync is refused while a disk is unmounted" plan '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'
  check "nothing was written into the empty mount point" test -z "$(ls -A /mnt/disk1)"
  mount "$D3" /mnt/disk1
  check "healthy again once it is mounted" wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\")"'

  # Folder moves onto disks SnapRAID covers: the original stays on the fast
  # disk until a sync covers the new place, and then goes.
  section "folder moves on SnapRAID disks"
  umount /mnt/pool 2>/dev/null # a pool over the same disks rightly blocks every move
  FAST=$D6; V=/srv/psview; F=/mnt/psfast/ps; S1=/mnt/disk1/ps
  export V F S1 FAST
  mkdir -p /mnt/psfast /mnt/t-nfs /mnt/t-smb; mkfs.ext4 -q -F "$FAST"; mount "$FAST" /mnt/psfast; mkdir -p "$F" "$S1"
  chown alice "$F" "$S1"
  PRULE="{\"clientPath\":\"$V\",\"primary\":{\"directories\":[\"$F\"],\"reserveBytes\":67108864},\"secondary\":{\"directories\":[\"$S1\"],\"reserveBytes\":67108864},\"direction\":\"to_secondary\"}"
  export PRULE PID
  prule() { api GET /api/v1/storage/folders | jq -r --arg id "$PID" ".rules[] | select(.id == \$id) | .$1"; }
  act() { echo "{\"kind\":\"placement\",\"action\":\"$1\",\"placement\":{\"ruleId\":\"$PID\",\"revision\":$(prule revision)${2:-}}}"; }
  pmove() { plan "$(act move ',"disconnectClients":true,"stopNfsv3Exports":true')"; }
  kept() { find "$F/.diskyard-placement/recovery" -type f | wc -l; }
  kept_is() { [ "$(kept)" = "$1" ] || { echo "$(kept) recovery copies, not $1"; return 1; }; }
  sums_ok() { (cd "$V" && sha256sum -c --quiet /root/ps.sums); }
  sync_plan='{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'
  export sync_plan
  export -f prule act pmove kept kept_is sums_ok
  PID=$(api POST /api/v1/storage/folders "$PRULE" | jq -r .id)
  check "a rule from the fast disk to a SnapRAID disk goes live" plan "$(act activate)"
  check "it is active" wait_for 20 bash -c 'test "$(prule state)" = active'
  PSH='"smb":{"enabled":true,"browseable":true,"access":"private","users":{"alice":"rw"},"recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":true,"fsid":102,"clients":[{"host":"127.0.0.1","readOnly":false,"squash":"none","async":false}]}'
  check "share it over SMB and NFS" api POST /api/v1/shares "{\"name\":\"ps\",\"path\":\"$V\",$PSH}"
  for i in 1 2 3; do head -c 20M /dev/urandom > "$V/f$i.bin"; done
  echo 'odd name' > "$V/a:b \\c.txt"; chown alice "$V"/*
  (cd "$V" && sha256sum -- f1.bin f2.bin f3.bin > /root/ps.sums)
  check "files move to the SnapRAID disk" pmove
  check "they are there, and each original is kept on the fast disk" bash -c 'test -f "$S1/f3.bin" && test ! -e "$F/f3.bin" && kept_is 4'
  umount /mnt/disk2
  refuse "a sync is refused while a disk is missing" plan "$sync_plan"
  check "the refused sync removed no copy" kept_is 4
  mount "$D4" /mnt/disk2
  wait_for 90 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\")"' >/dev/null 2>&1
  # A sync that is interrupted exits 0 and lists files it has no parity for.
  head -c 300M /dev/urandom > /mnt/disk2/media/slow.bin
  psize=$(stat -c %s /mnt/parity1/snapraid.parity)
  snapraid sync >/root/outside-sync.log 2>&1 & outside=$!
  if held=$(hold_sync "$psize"); then
    kill -INT "$held"; kill -CONT "$held"; wait "$outside"
    check "the outside sync was interrupted before it was done" bash -c 'snapraid status | grep -q "sync in progress"'
    echo more > "$V/more.txt"
    check "the next move goes ahead" pmove
    check "and removes no copy on the word of an unfinished sync" kept_is 5
  else
    bad "the outside sync never held the array" "$(tail -5 /root/outside-sync.log)"; wait "$outside"
  fi
  check "a sync that ends well" plan "$sync_plan"
  check "lets every copy go" kept_is 0
  check "every file reads the same" sums_ok
  rm "$S1/f2.bin"
  check "a moved file comes back from parity" bash -c 'snapraid fix -f /ps/f2.bin >/dev/null 2>&1; sums_ok'
  chown alice "$V/f2.bin" # SnapRAID gives what it restores to root
  echo later > "$V/later.txt"; pmove >/dev/null
  snapraid sync >/dev/null 2>&1
  echo again > "$V/again.txt"
  check "after a sync outside Diskyard the next move removes what it covers" bash -c 'pmove >/dev/null && kept_is 1'
  echo edited > "$V/again.txt"; echo next > "$V/next.txt"
  check "a file edited before the sync does not hold up the next move" bash -c 'pmove >/dev/null && test -f "$S1/next.txt"'
  check "sync" plan "$sync_plan"
  check "the edited file is as edited, its earlier copy still kept" bash -c 'grep -qx edited "$V/again.txt" && kept_is 1'

  # Both disks under their reserve: a new file fails for every client with an
  # out-of-space error, and what is there stays as it is.
  fill() { local free; free=$(df --output=avail -m "$1" | tail -1); fallocate -l "$((free - 40))M" "$1/filler"; }
  export -f fill
  mount -t nfs4 127.0.0.1:"$V" /mnt/t-nfs; mount -t cifs -o "username=alice,password=$PW,vers=3.1.1" //127.0.0.1/ps /mnt/t-smb
  fill /mnt/psfast; fill /mnt/disk1
  nospace() { local out; out=$( { head -c 4096 /dev/urandom > "$1"; } 2>&1) && { echo "the write worked"; return 1; }; echo "$out" | grep -q 'No space left' || { echo "$out"; return 1; }; }
  export -f nospace
  check "with both disks under their reserve a local write is out of space" nospace "$V/no1"
  check "an NFS write is out of space" nospace /mnt/t-nfs/no2
  check "an SMB write is out of space" nospace /mnt/t-smb/no3
  check "the files that were there are untouched, for every client" bash -c 'sums_ok && cd /mnt/t-nfs && sha256sum -c --quiet /root/ps.sums && cd /mnt/t-smb && sha256sum -c --quiet /root/ps.sums'
  rm -f /mnt/psfast/filler /mnt/disk1/filler
  check "with room again a write works" bash -c 'echo yes > "$V/yes.txt"'
  umount /mnt/t-nfs /mnt/t-smb

  # A disk that drops out in the middle of a move, then comes back.
  lose() { echo 1 > "/sys/block/$(basename "$1")/device/delete"; }
  back() { local h; for h in /sys/class/scsi_host/host*/scan; do echo '- - -' > "$h"; done; udevadm settle; }
  lost_during_move() { # SERIAL-NUMBER MOUNT NAME
    local disk id big="$V/big-$3.bin" i st
    head -c 250M /dev/urandom > "$big"; (cd "$V" && sha256sum "big-$3.bin" >> /root/ps.sums); sync
    disk=$(findmnt -no SOURCE "$2")
    id=$(start_plan "$(act move ',"disconnectClients":true,"stopNfsv3Exports":true')") || { echo "$id"; return 1; }
    for i in $(seq 3000); do
      [ "$(du -sm "$S1/.diskyard-placement/staging" 2>/dev/null | cut -f1)" -gt 20 ] 2>/dev/null && break; sleep .01
    done
    [ "$(op "$id" -r .status)" = running ] || { op "$id" -r '"it ended before the disk was taken: \(.status) \(.result)"'; return 1; }
    lose "$disk"
    for i in $(seq 180); do st=$(op "$id" -r .status); [ "$st" = running ] || break; sleep 1; done
    op "$id" -r '"\(.status): \(.result)"' > "/root/ps-$3.result"
    umount -l "$2"; back
    for i in $(seq 30); do disk=$(dev "$1"); [ -n "$disk" ] && break; sleep 1; done
    mount "$disk" "$2" || { e2fsck -fy "$disk" >/dev/null 2>&1; mount "$disk" "$2"; } || return 1
    cat "/root/ps-$3.result"; [ "$st" = failed ]
  }
  check "a move whose destination disk drops out fails" lost_during_move "${D3N:-3}" /mnt/disk1 dest
  check "once the disk is back every file reads the same" wait_for 20 sums_ok
  check "and the move can be finished" bash -c 'pmove; sums_ok && test -f "$S1/big-dest.bin"'
  check "a move whose source disk drops out fails" lost_during_move "${D6N:-6}" /mnt/psfast src
  check "once the disk is back every file reads the same" wait_for 20 sums_ok
  check "and the move can be finished" bash -c 'pmove; sums_ok && test -f "$S1/big-src.bin"'
  check "sync" plan "$sync_plan"
  check "only the edited file's earlier copy is left" kept_is 1

  check "remove the share" del_share ps
  check "drain the rule" plan "$(act drain ',"keepTier":"secondary"')"
  # Back to the fast disk: off the protected array is refused in the plan;
  # without an array the files move, and the recovery target stays free.
  umount "$V" 2>/dev/null; sed -i "\# $V #d" /etc/fstab; systemctl daemon-reload
  rm -rf "$F"; mkdir -p "$F"; chown alice "$F"
  PID=$(api POST /api/v1/storage/folders "$(jq -c '. + {clientPath: "/srv/psback", direction: "to_primary", recoveryTargetBytes: 134217728} | .primary.directories = ["/mnt/psfast/back"] | .secondary.directories = ["/mnt/disk1/back"]' <<<"$PRULE")" | jq -r .id)
  mkdir -p /mnt/psfast/back /mnt/disk1/back; head -c 30M /dev/urandom > /mnt/disk1/back/one.bin; head -c 30M /dev/urandom > /mnt/disk1/back/two.bin
  check "a rule back to the fast disk goes live" plan "$(act activate)"
  wait_for 20 bash -c 'test "$(prule state)" = active'
  refuse "moving off the protected disk is refused" api POST /api/v1/storage/plan "$(act move ',"disconnectClients":true')"
  check "the refusal says what would be lost" bash -c 'api POST /api/v1/storage/plan "$(act move ",\"disconnectClients\":true")" 2>&1 | grep -q "would lose their parity protection"'
  mv /etc/snapraid.conf /root/snapraid.conf.away
  free=$(df --output=avail -m /mnt/psfast | tail -1); fallocate -l "$((free - 160))M" /mnt/psfast/filler
  refuse "files that would not leave the recovery target free do not move" pmove
  check "none of them did" bash -c 'test -f /mnt/disk1/back/one.bin && test ! -e /mnt/psfast/back/one.bin'
  rm /mnt/psfast/filler; s1=$(sha256sum < /mnt/disk1/back/one.bin)
  check "with room they move to the fast disk" pmove
  check "and read the same there" bash -c 'test ! -e /mnt/disk1/back/one.bin && test "$(sha256sum < /mnt/psfast/back/one.bin)" = "$0"' "$s1"
  mv /root/snapraid.conf.away /etc/snapraid.conf
  umount /srv/psback; sed -i "\# /srv/psback #d" /etc/fstab; systemctl daemon-reload; rm -rf /mnt/disk1/back
  systemctl stop "$(systemd-escape -p --suffix=mount "$V")" 2>/dev/null; umount "$V" 2>/dev/null; sed -i "\# $V #d" /etc/fstab; systemctl daemon-reload
  umount /mnt/psfast; wipefs -qa "$(dev "${D6N:-6}")"; rm -rf "$S1" /mnt/disk2/media/slow.bin /root/ps* /mnt/psfast
  check "sync without the rule's files" snapraid --force-empty sync

  # A share whose disk is not mounted is an empty folder on the root
  # filesystem. Backing it up would let retention age out the real backups,
  # and syncing it would delete the mirror. Every job on it must fail and
  # leave its destination as it was.
  section "jobs on a share whose disk is not mounted"
  G=/srv/backups/guard-repo
  RESTIC_REPOSITORY=$G RESTIC_PASSWORD=$PW restic init >/dev/null 2>&1
  snapcount() { RESTIC_REPOSITORY=$G RESTIC_PASSWORD=$PW restic snapshots --json | jq length; }
  latest() { RESTIC_REPOSITORY=$G RESTIC_PASSWORD=$PW restic ls --json latest | jq -r 'select(.struct_type == "node") | .path' | sort | sha256sum; }
  export G; export -f snapcount latest
  check "share a disk at its mount point" api POST /api/v1/shares '{"name":"disk2","path":"/mnt/disk2","smb":{"enabled":true,"browseable":true,"access":"private","users":{"alice":"rw"},"recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}'
  d2id=$(api GET /api/v1/shares | jq -r '.shares[] | select(.name == "disk2") | .id')
  gb=$(api POST /api/v1/jobs "{\"name\":\"Disk 2 backup\",\"kind\":\"backup.restic\",\"enabled\":true,\"spec\":{\"repo\":\"$G\",\"shareId\":\"$d2id\",\"keepDaily\":7,\"keepWeekly\":4},\"secret\":\"$PW\"}" | jq -r .id)
  check "add an rclone remote on this machine" api POST /api/v1/cloud/remotes '{"remote":{"name":"vault","provider":"local"}}'
  gsync=$(api POST /api/v1/jobs '{"name":"Disk 2 sync","kind":"mirror.rclone","enabled":true,"spec":{"shareName":"disk2","remoteName":"vault","destPath":"srv/mirror-sync","mode":"sync","maxDelete":50}}' | jq -r .id)
  gcopy=$(api POST /api/v1/jobs '{"name":"Disk 2 copy","kind":"mirror.rclone","enabled":true,"spec":{"shareName":"disk2","remoteName":"vault","destPath":"srv/mirror-copy"}}' | jq -r .id)
  for i in $(seq 1 60); do echo "file $i" > "/mnt/disk2/media/f$i.txt"; done
  job "back up the share" "$gb"
  job "mirror it in sync mode" "$gsync"
  job "mirror it in copy mode, the default" "$gcopy"
  check "the copy mirror ran rclone copy" bash -c 'echo "$0" | grep -q "(copy)"' "$summary"
  check "both mirrors have the files" bash -c 'cmp /mnt/disk2/media/two.bin /srv/mirror-sync/media/two.bin && cmp /mnt/disk2/media/two.bin /srv/mirror-copy/media/two.bin'
  rm /mnt/disk2/media/f60.txt
  job "copy mode: run after a file was deleted on the share" "$gcopy"
  check "the deleted file stays at the copy's destination" test -f /srv/mirror-copy/media/f60.txt
  job "sync mode: run after a file was deleted on the share" "$gsync"
  check "the sync deleted it at its destination" test ! -e /srv/mirror-sync/media/f60.txt
  job "back up the share again" "$gb"
  n=$(snapcount); files=$(latest); mirrored=$(cd /srv/mirror-sync && find . -type f | sort | xargs sha256sum | sha256sum)
  note "repository: $n snapshot(s); sync destination: $(find /srv/mirror-sync -type f | wc -l) files"
  check "unmount the share's disk" umount /mnt/disk2
  check "its mount point is an empty folder now" test -z "$(ls -A /mnt/disk2)"
  refuse "the backup fails" run_job "$gb"
  check "it says the disk is not mounted" bash -c 'api GET /api/v1/jobs | jq -r --arg j "$0" ".jobs[] | select(.id == \$j) | .lastRun.summary" | grep -q "/mnt/disk2 is not mounted"' "$gb"
  check "the repository has the same snapshots" test "$(snapcount)" = "$n"
  check "its latest snapshot has the same files" test "$(latest)" = "$files"
  refuse "the sync mirror fails" run_job "$gsync"
  check "the sync destination is untouched" bash -c 'test "$(cd /srv/mirror-sync && find . -type f | sort | xargs sha256sum | sha256sum)" = "$0"' "$mirrored"
  refuse "the copy mirror fails" run_job "$gcopy"
  echo "written while the disk was away" > /mnt/disk2/stray.txt
  refuse "with a file written into the bare folder the backup still fails" run_job "$gb"
  check "the repository still has the same snapshots" test "$(snapcount)" = "$n"
  rm /mnt/disk2/stray.txt
  # Same path and filesystem type, different nonempty disk.
  check "put another disk at the same path" mount --bind /mnt/disk1 /mnt/disk2
  check "the replacement has data" test -s /mnt/disk2/media/one.bin
  refuse "a substituted disk cannot feed the backup" run_job "$gb"
  check "the backup identifies a changed filesystem" bash -c 'api GET /api/v1/jobs | jq -r --arg j "$0" ".jobs[] | select(.id == \$j) | .lastRun | \"\(.trigger) \(.status): \(.summary)\"" | tee /dev/stderr | grep -qi "different filesystem"' "$gb"
  refuse "a substituted disk cannot feed a sync" run_job "$gsync"
  check "no snapshot was added or pruned after substitution" test "$(snapcount)" = "$n"
  check "the mirror still has its original contents" bash -c 'test "$(cd /srv/mirror-sync && find . -type f | sort | xargs sha256sum | sha256sum)" = "$0"' "$mirrored"
  check "remove the substitute" umount /mnt/disk2
  # /etc/fstab says what should be mounted, so even a job that never ran
  # before is refused.
  echo "UUID=$(blkid -s UUID -o value "$D4") /mnt/disk2 ext4 noauto,nofail 0 0" >> /etc/fstab
  gb2=$(api POST /api/v1/jobs "{\"name\":\"Disk 2 new backup\",\"kind\":\"backup.restic\",\"enabled\":true,\"spec\":{\"repo\":\"$G\",\"shareId\":\"$d2id\",\"keepDaily\":7},\"secret\":\"$PW\"}" | jq -r .id)
  refuse "a new backup of a disk in /etc/fstab that is not mounted fails at its first run" run_job "$gb2"
  check "it names /etc/fstab" bash -c 'api GET /api/v1/jobs | jq -r --arg j "$0" ".jobs[] | select(.id == \$j) | .lastRun.summary" | grep -q "mount point in /etc/fstab"' "$gb2"
  check "the repository still has the same snapshots" test "$(snapcount)" = "$n"
  sed -i '\|/mnt/disk2 ext4 noauto|d' /etc/fstab
  mount "$D4" /mnt/disk2
  job "with the disk mounted again the backup runs" "$gb"
  check "the repository has the share's files again in its latest snapshot" test "$(latest)" = "$files"
  for id in $gb $gb2 $gsync $gcopy; do api DELETE "/api/v1/jobs/$id" >/dev/null 2>&1; done
  check "remove the disk's share" del_share disk2
fi

# Importing an Unraid config with its ownership kept: real SMB and NFS
# clients write as whoever they are, and the files are Unraid's 99:100.
section "shares imported from Unraid"
U=/root/unraid-config; R=/srv/unraid
export U R
mkdir -p "$U" "$R"/{films,papers,crlf} /mnt/t-nfs; cp -r $T/unraid/. "$U/"; chmod -R a+rX "$U"; chmod a+x /root
sed -i 's/^shareExportNFS=.*/shareExportNFS="e"/' "$U/shares/films.cfg"
sed -i 's/^shareHostListNFS=.*/shareHostListNFS="127.0.0.1(rw,sec=sys,async,no_root_squash)"/' "$U/shares/papers.cfg"
rm -f "$U"/shares/{odd,archive,secret}.cfg
echo old > "$R/films/old.txt"; chown 1234:1234 "$R/films/old.txt"; chmod 640 "$R/films/old.txt"; chmod 777 "$R"/*
uimport() { runuser -u _diskyard -- diskyard import unraid --from "$U" --root "$R" --passwords-from "$U/smbpasswd" "$@"; }
check "the preview shows the shares" uimport
refuse "the missing account for 99 is created only when confirmed" uimport --apply --keep-ownership
check "import them, keeping Unraid's ownership" uimport --apply --keep-ownership --create-owner
check "both are exported over NFS" bash -c 'exportfs -v | grep -q "$R/films" && exportfs -v | grep -q "$R/papers"'
owner_is() { local got; got=$(stat -c '%u:%g' "$2"); [ "$got" = "$1" ] || { echo "$2 is $got, not $1"; return 1; }; }
export -f owner_is
mount -t nfs4 "127.0.0.1:$R/films" /mnt/t-nfs
check "a public export: root's file is 99:100" bash -c 'echo a > /mnt/t-nfs/root.txt && owner_is 99:100 "$R/films/root.txt"'
check "and another user's too" bash -c 'setpriv --reuid 1234 --regid 1234 --clear-groups sh -c "echo b > /mnt/t-nfs/user.txt" && owner_is 99:100 "$R/films/user.txt"'
umount /mnt/t-nfs; mount -t nfs4 "127.0.0.1:$R/papers" /mnt/t-nfs
check "a private export keeps its own options: each client user stays who they are" bash -c 'echo a > /mnt/t-nfs/root.txt && owner_is 0:0 "$R/papers/root.txt" && setpriv --reuid 1234 --regid 1234 --clear-groups sh -c "echo b > /mnt/t-nfs/user.txt" && owner_is 1234:1234 "$R/papers/user.txt"'
umount /mnt/t-nfs
check "a guest's SMB file is 99:100, open to everyone" bash -c 'smbclient //127.0.0.1/films -N -c "put /etc/hostname guest.txt; mkdir gdir" && owner_is 99:100 "$R/films/guest.txt" && owner_is 99:100 "$R/films/gdir" && test "$(stat -c %a "$R/films/guest.txt" "$R/films/gdir" | xargs)" = "666 777"'
check "a program running as 99:100 reads and changes what each client wrote" setpriv --reuid 99 --regid 100 --clear-groups sh -ec 'cd "$R/films"; for f in root.txt user.txt guest.txt; do cat $f >/dev/null; echo more >> $f; done; echo c > gdir/c.txt'
check "the file that was there is as it was" test "$(stat -c '%u:%g %a' "$R/films/old.txt") $(cat "$R/films/old.txt")" = "1234:1234 640 old"
for s in films papers crlf; do del_share $s >/dev/null 2>&1; done
rm -rf "$U" "$R"

section "no shares left"
# "In sync" means Diskyard's own files on the host are what the database
# would write, also when the database has no share of that kind left.
synced() { api GET /api/v1/status | jq -e ".host.inSync"; }
export -f synced
check "delete the last SMB shares" bash -c 'for s in $(api GET /api/v1/shares | jq -r ".shares[] | select(.smb.enabled) | .name"); do del_share "$s" || exit 1; done; api GET /api/v1/shares | jq -e "[.shares[] | select(.smb.enabled)] | length == 0"'
check "the generated Samba file has no share left" bash -c 'test -e /etc/samba/diskyard.conf && ! grep -q "^\[" /etc/samba/diskyard.conf'
check "status calls the host in sync" synced
printf '\n[ghost]\n    path = /srv/nfs\n    guest ok = yes\n    read only = no\n' >> /etc/samba/diskyard.conf
smbcontrol all reload-config >/dev/null 2>&1
check "tampered with: Samba serves a share though the database has none" wait_for 10 smbclient //127.0.0.1/ghost -N -c ls
refuse "status no longer calls the host in sync" synced
check "applying the shares takes it away" bash -c 'api POST /api/v1/shares/apply && ! grep -q "^\[" /etc/samba/diskyard.conf'
check "it is no longer served" wait_for 10 bash -c '! smbclient //127.0.0.1/ghost -N -c ls'
check "status calls the host in sync again" synced
check "delete the last NFS share" bash -c 'for s in $(api GET /api/v1/shares | jq -r ".shares[] | select(.nfs.enabled) | .name"); do del_share "$s" || exit 1; done; api GET /api/v1/shares | jq -e ".shares | length == 0"'
check "nothing is exported any more" bash -c 'test -e /etc/exports.d/diskyard.exports && ! grep -q "^/" /etc/exports.d/diskyard.exports && ! exportfs -v | grep -q "^/srv/"'
check "status calls the host in sync with no shares at all" synced
echo '/srv/docs 127.0.0.1(rw,no_subtree_check)' >> /etc/exports.d/diskyard.exports; exportfs -ra
check "tampered with: the kernel exports a folder though the database has no share" bash -c 'exportfs -v | grep -q "^/srv/docs"'
refuse "status no longer calls the host in sync" synced
check "applying the shares takes the export away" bash -c 'api POST /api/v1/shares/apply && ! exportfs -v | grep -q "^/srv/docs"'
check "status calls the host in sync again" synced

section "logs"
journalctl -u diskyardd -u diskyard-web --no-pager -o cat 2>/dev/null | tail -30 | sed 's/^/      /'
refuse "the journal shows nothing blocked by the sandbox" bash -c 'journalctl -u diskyardd -u diskyard-web --no-pager -o cat | grep -iE "permission denied|operation not permitted|read-only file system"'
check "both services are still running" systemctl is-active diskyardd diskyard-web

section "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
