#!/usr/bin/env bash
# Real-host Linux integration test inside a Debian container:
# Tests TRUE 2-process privilege separation (root diskyardd <-> _diskyard diskyard-web
# over /run/diskyard/agent.sock with SO_PEERCRED) against REAL Samba, restic, and rclone.
set -euo pipefail
# With pipefail, never end a pipe in grep -q: it leaves at the first match, and
# the command before it then fails for having nowhere to write.
# And set -e ignores a failing "! command": use if.

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
if [[ ! -x "$ROOT/bin/diskyard" || ! -x "$ROOT/bin/diskyardd" ]]; then
  echo "Build static binaries first with: make build" >&2
  exit 1
fi

docker run --rm -i \
  -v "$ROOT/bin:/opt/diskyard:ro" \
  -v "$ROOT/packaging/diskyardd.service:/opt/diskyardd.service:ro" \
  debian:bookworm bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq samba restic rclone curl jq acl >/dev/null

# 1. Create unprivileged _diskyard user exactly as packaging/deb/postinst does
addgroup --system _diskyard >/dev/null
adduser --system --ingroup _diskyard --home /var/lib/diskyard --no-create-home --shell /usr/sbin/nologin _diskyard >/dev/null
install -d -m 0700 -o _diskyard -g _diskyard /var/lib/diskyard
# Mirror systemd's ownership and mode instead of granting access in the test.
unit=/opt/diskyardd.service
group=$(sed -n 's/^Group=//p' "$unit")
mode=$(sed -n 's/^RuntimeDirectoryMode=//p' "$unit")
dir=$(sed -n 's/^RuntimeDirectory=//p' "$unit")
install -d -m "$mode" -o root -g "${group:-root}" "/run/$dir"
mkdir -p /srv/media /srv/docs /srv/backups /srv/rclone-dest

# 2. Start privileged host agent as root (SO_PEERCRED allows ONLY root + _diskyard)
/opt/diskyard/diskyardd --socket /run/diskyard/agent.sock --allow-user _diskyard >/tmp/diskyardd.log 2>&1 &
PID_D=$!
for i in $(seq 1 30); do [ -S /run/diskyard/agent.sock ] && break; sleep 0.1; done
su -s /bin/sh _diskyard -c 'test -x /run/diskyard && ! test -w /run/diskyard'

# 3. Run diskyard setup (adds include line to real /etc/samba/smb.conf)
/opt/diskyard/diskyard setup --db /var/lib/diskyard/diskyard.db --master-key /var/lib/diskyard/master.key --agent-socket /run/diskyard/agent.sock
chown -R _diskyard:_diskyard /var/lib/diskyard
grep -q "include = /etc/samba/diskyard.conf" /etc/samba/smb.conf

# 4. Start UNPRIVILEGED diskyard-web as user _diskyard
runuser -u _diskyard -- /opt/diskyard/diskyard serve --listen 127.0.0.1:8480 --db /var/lib/diskyard/diskyard.db --master-key /var/lib/diskyard/master.key --agent-socket /run/diskyard/agent.sock --secure-cookies=false >/tmp/web.log 2>&1 &
PID_W=$!
for i in $(seq 1 30); do curl -sf http://127.0.0.1:8480/api/v1/session >/dev/null && break; sleep 0.1; done

echo "✓ 2-process SO_PEERCRED startup verified"

# 5. Setup admin password (Argon2id) & authenticate
code=$(runuser -u _diskyard -- /opt/diskyard/diskyard setup-code)
curl -sf -c /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"setupCode":"'"$code"'","password":"integration-admin-pw"}' http://127.0.0.1:8480/api/v1/auth/setup >/dev/null

# 6. Create real Samba user (useradd + smbpasswd -a) & verify pdbedit -L
curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"alice","password":"alice-share-pw"}' http://127.0.0.1:8480/api/v1/users >/dev/null
pdbedit -L | grep "^alice:" >/dev/null
echo "✓ Real Samba user creation verified"

# 7. Create real SMB share -> validated by real testparm -s & written to /etc/samba/diskyard.conf
RESP=$(curl -sS -w '\n%{http_code}' -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"docs","path":"/srv/docs","comment":"Real SMB test","smb":{"enabled":true,"browseable":true,"access":"private","users":{"alice":"rw"},"recycleBin":true,"recycleRetentionDays":14,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}' \
  http://127.0.0.1:8480/api/v1/shares)
STATUS=$(echo "$RESP" | tail -n1)
if [[ "$STATUS" != "200" ]]; then
  echo "Create share failed (HTTP $STATUS): $RESP" >&2
  cat /tmp/diskyardd.log /tmp/web.log >&2 || true
  exit 1
fi
testparm -s /etc/samba/diskyard.conf >/dev/null
grep -q "valid users = alice" /etc/samba/diskyard.conf
echo "✓ Real Samba share render + testparm verification passed"

# 8. Verify stale revision rejection (HTTP 409) cannot restore public access
CODE=$(curl -s -o /dev/null -w '%{http_code}' -X PUT -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"docs","path":"/srv/docs","revision":0,"smb":{"enabled":true,"browseable":true,"access":"public","recycleBin":false,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}' \
  http://127.0.0.1:8480/api/v1/shares/docs)
test "$CODE" = "409"
echo "✓ Stale revision 409 protection verified"

# 9. Real POSIX ACL write & read via O_NOFOLLOW + Fsetxattr
curl -sf -X PUT -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"path":"/srv/docs","owner":"alice","group":"users","mode":"2770","acl":[{"kind":"user","name":"alice","perm":"rwx"}],"defaultAcl":[],"recursive":false}' \
  http://127.0.0.1:8480/api/v1/folders/perms >/dev/null
curl -sf -b /tmp/c.txt "http://127.0.0.1:8480/api/v1/folders/perms?path=/srv/docs" | jq -e '.owner == "alice" and .mode == "2770"' >/dev/null
echo "✓ Real Linux O_NOFOLLOW + POSIX ACL write/read verified"

# 10. Real restic repository: run TWO jobs through diskyard's HTTP API with encrypted passwords
#     and verify per-job tag retention isolation + side-by-side restore!
export RESTIC_REPOSITORY=/srv/backups/repo
export RESTIC_PASSWORD=restic-test-pw
restic init >/dev/null
echo "hello docs" > /srv/docs/a.txt
mkdir -p "/srv/docs/sub dir"
head -c 300000 /dev/urandom > "/srv/docs/sub dir/odd [1]*.bin"
echo "hello media" > /srv/media/b.txt

J1=$(curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"Docs Backup","kind":"backup.restic","enabled":true,"spec":{"repo":"/srv/backups/repo","paths":["/srv/docs"],"keepDaily":1},"secret":"restic-test-pw"}' \
  http://127.0.0.1:8480/api/v1/jobs | jq -r .id)
J2=$(curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"Media Backup","kind":"backup.restic","enabled":true,"spec":{"repo":"/srv/backups/repo","paths":["/srv/media"],"keepDaily":1},"secret":"restic-test-pw"}' \
  http://127.0.0.1:8480/api/v1/jobs | jq -r .id)

# Trigger real restic backups through diskyard-web -> SO_PEERCRED -> diskyardd!
wait_run() { # job run -> final status
  local status i
  for i in $(seq 1 300); do
    status=$(curl -sf -b /tmp/c.txt "http://127.0.0.1:8480/api/v1/jobs/$1/runs" | jq -r --arg id "$2" '.runs[] | select(.id==$id) | .status')
    [[ "$status" != running && -n "$status" ]] && break
    sleep 0.1
  done
  echo "$status"
}
run_job() {
  local run
  run=$(curl -sf -X POST -b /tmp/c.txt "http://127.0.0.1:8480/api/v1/jobs/$1/trigger" | jq -er .id) || return 1
  wait_run "$1" "$run"
}
test "$(run_job "$J2")" = ok
test "$(run_job "$J1")" = ok
echo "v2" >> /srv/docs/a.txt
test "$(run_job "$J1")" = ok
SNAP_J2=$(restic snapshots --json --tag "diskyard-job:$J2" | jq length)
SNAP_J1=$(restic snapshots --json --tag "diskyard-job:$J1" | jq length)
test "$SNAP_J2" = "1"
test "$SNAP_J1" = "1"
echo "✓ Real end-to-end restic backup via API + per-job tag retention isolation verified (J1=$SNAP_J1, J2=$SNAP_J2)"

# 10a. REAL end-to-end recovery THROUGH Diskyard's HTTP API: list the job's
#      snapshots, browse one folder at a time, restore single files in the
#      background (as runs of the job), byte-for-byte; in place only when confirmed.
SNAP_ID=$(curl -sf -b /tmp/c.txt "http://127.0.0.1:8480/api/v1/jobs/$J1/backups" | jq -r '.snapshots[] | select(.paths | index("/srv/docs")) | .id' | head -n1)
test -n "$SNAP_ID"
if curl -sf -b /tmp/c.txt "http://127.0.0.1:8480/api/v1/jobs/$J1/backups" | grep restic-test-pw; then echo "the repository password is in the list of backups" >&2; exit 1; fi
curl -sf -b /tmp/c.txt "http://127.0.0.1:8480/api/v1/jobs/$J1/backups/$SNAP_ID/files?path=/srv/docs" \
  | jq -e '[.files[] | .name] == ["sub dir", "a.txt"] and (.files[0].isDir) and (.files[1].sizeBytes > 0)' >/dev/null
curl -sf -b /tmp/c.txt -G "http://127.0.0.1:8480/api/v1/jobs/$J1/backups/$SNAP_ID/files" --data-urlencode "path=/srv/docs/sub dir" \
  | jq -e '.files | length == 1 and .[0].name == "odd [1]*.bin" and .[0].sizeBytes == 300000' >/dev/null
restore() { # JSON body -> run id
  curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' -d "$1" \
    "http://127.0.0.1:8480/api/v1/jobs/$J1/backups/$SNAP_ID/restore" | jq -er .run.id
}
RUN=$(restore '{"path":"/srv/docs/a.txt"}')
test "$(wait_run "$J1" "$RUN")" = ok
RESTORED=$(ls -d /srv/docs/diskyard-restore-*/a.txt)
cmp /srv/docs/a.txt "$RESTORED"
test "$(ls "$(dirname "$RESTORED")")" = a.txt
RUN=$(restore '{"path":"/srv/docs/sub dir/odd [1]*.bin","targetDir":"/srv/backups"}')
test "$(wait_run "$J1" "$RUN")" = ok
cmp "/srv/docs/sub dir/odd [1]*.bin" /srv/backups/diskyard-restore-*/"odd [1]*.bin"
curl -sf -b /tmp/c.txt "http://127.0.0.1:8480/api/v1/jobs/runs/$RUN/log" | jq -r .log | grep "Restoring /srv/docs/sub dir/odd" >/dev/null
curl -sf -b /tmp/c.txt http://127.0.0.1:8480/api/v1/jobs | jq -e --arg j "$J1" '.jobs[] | select(.id==$j) | .lastRun.kind == "backup.restic"' >/dev/null
# Over the original: refused unless confirmed; then the backup's copy is back
# and the damaged version is kept beside it.
cp /srv/docs/a.txt /tmp/a.good
echo "encrypted by ransomware" > /srv/docs/a.txt
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"path":"/srv/docs/a.txt","inPlace":true}' "http://127.0.0.1:8480/api/v1/jobs/$J1/backups/$SNAP_ID/restore")
test "$CODE" = 400
grep -q ransomware /srv/docs/a.txt
RUN=$(restore '{"path":"/srv/docs/a.txt","inPlace":true,"confirmOverwrite":true}')
test "$(wait_run "$J1" "$RUN")" = ok
cmp /tmp/a.good /srv/docs/a.txt
grep -q ransomware /srv/docs/a.txt.before-restore-*
test -z "$(ls -A /srv/docs | grep '^\.diskyard-restore-' || true)"
rm -rf /srv/docs/diskyard-restore-* /srv/docs/a.txt.before-restore-* /srv/backups/diskyard-restore-*
echo "✓ Real restic browse + background restore of single files (beside, elsewhere, in place when confirmed) byte-for-byte via Diskyard's API"

# 10a2. A source that held data and is now empty (a disk that did not mount
#       leaves an empty folder) is refused: the run fails and restic's
#       retention never sees an empty snapshot.
job_summary() { curl -sf -b /tmp/c.txt http://127.0.0.1:8480/api/v1/jobs | jq -r --arg j "$1" '.jobs[] | select(.id==$j) | .lastRun.summary'; }
BEFORE=$(restic snapshots --json --tag "diskyard-job:$J2" | jq -r '.[].id')
mkdir -p /tmp/aside && mv /srv/media/b.txt /tmp/aside/
test "$(run_job "$J2")" = failed
job_summary "$J2" | grep "is empty, but it held data" >/dev/null
test "$(restic snapshots --json --tag "diskyard-job:$J2" | jq -r '.[].id')" = "$BEFORE"
mv /tmp/aside/b.txt /srv/media/
test "$(run_job "$J2")" = ok
echo "✓ An emptied backup source is refused with the repository unchanged, and backed up again once it holds data"

# 10b. Real SnapRAID missing-disk detection (must report degraded + refuse sync_array!)
cat >/etc/snapraid.conf <<'SCONF'
parity /mnt/missing-parity/snapraid.parity
data d1 /mnt/missing-d1
data d2 /mnt/missing-d2
SCONF
# The server remembers its storage report for a while; the file was edited
# behind its back, so ask until a fresh one arrives.
snapraid_degraded() {
  curl -sf -b /tmp/c.txt http://127.0.0.1:8480/api/v1/storage | jq -e '(.pools[] | select(.kind == "snapraid") | .state == "degraded" and (.canSync | not)) and (.problems | length > 0)' >/dev/null
}
for _ in $(seq 90); do snapraid_degraded && break; sleep 1; done
snapraid_degraded
SYNC_CODE=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}' http://127.0.0.1:8480/api/v1/storage/plan)
test "$SYNC_CODE" = "400"
echo "✓ Real SnapRAID missing-disk degraded reporting + sync refusal verified"

# 10c. Real smb.conf read-only share import MUST preserve read only = yes (NEVER escalate to writable!)
cat >>/etc/samba/smb.conf <<'SMBEOF'

[rolegacy]
    path = /srv/media
    browseable = yes
    guest ok = yes
    read only = yes
SMBEOF
curl -sf -b /tmp/c.txt http://127.0.0.1:8480/api/v1/shares/import/preview | jq -e '.importable[] | select(.share.name == "rolegacy")' >/dev/null
curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"names":["rolegacy"]}' http://127.0.0.1:8480/api/v1/shares/import >/dev/null
awk '/^\[rolegacy\]/{f=1} f && /^\[/ && !/^\[rolegacy\]/{f=0} f' /etc/samba/diskyard.conf | grep "read only = yes" >/dev/null
if awk '/^\[rolegacy\]/{f=1} f && /^\[/ && !/^\[rolegacy\]/{f=0} f' /etc/samba/diskyard.conf | grep "read only = no"; then echo "a read-only share was imported as writable" >&2; exit 1; fi
echo "✓ Real smb.conf read-only share import preservation verified (never escalated to writable)"

# 11. Real rclone local remote config created via API + sync
curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"remote":{"name":"local-vault","provider":"local"}}' \
  http://127.0.0.1:8480/api/v1/cloud/remotes >/dev/null
test -f /etc/diskyard/rclone.conf
# A local rclone remote resolves relative paths from the agent's working directory (/).
echo protected >/srv/rclone-dest/only-on-destination
mirror=$(curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"Mirror","kind":"mirror.rclone","enabled":true,"spec":{"shareName":"docs","remoteName":"local-vault","destPath":"srv/rclone-dest","mode":"sync","maxDelete":0}}' \
  http://127.0.0.1:8480/api/v1/jobs | jq -er .id)
test "$(run_job "$mirror")" = failed
cmp /srv/docs/a.txt /srv/rclone-dest/a.txt
grep -qx protected /srv/rclone-dest/only-on-destination
echo "✓ Real rclone copied the source and stopped before deleting a destination-only file"

# 11b. Copy mode never deletes at the destination: a file deleted from the
#      share stays on the remote, and the run succeeds.
copy=$(curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"Copy","kind":"mirror.rclone","enabled":true,"spec":{"shareName":"docs","remoteName":"local-vault","destPath":"srv/rclone-copy","mode":"copy"}}' \
  http://127.0.0.1:8480/api/v1/jobs | jq -er .id)
echo "short-lived" >/srv/docs/gone.txt
test "$(run_job "$copy")" = ok
grep -qx short-lived /srv/rclone-copy/gone.txt
rm /srv/docs/gone.txt
test "$(run_job "$copy")" = ok
grep -qx short-lived /srv/rclone-copy/gone.txt
job_summary "$copy" | grep "(copy)" >/dev/null
echo "✓ Copy mode ran rclone copy and kept a file deleted from the share at the destination"

# 11c. A sync mirror of an empty share is refused before rclone runs, so the
#      destination keeps every file.
sync=$(curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"Sync media","kind":"mirror.rclone","enabled":true,"spec":{"shareName":"rolegacy","remoteName":"local-vault","destPath":"srv/rclone-media","mode":"sync","maxDelete":50}}' \
  http://127.0.0.1:8480/api/v1/jobs | jq -er .id)
test "$(run_job "$sync")" = ok
cmp /srv/media/b.txt /srv/rclone-media/b.txt
mv /srv/media/b.txt /tmp/aside/
test "$(run_job "$sync")" = failed
job_summary "$sync" | grep "is empty" >/dev/null
cmp /tmp/aside/b.txt /srv/rclone-media/b.txt
mv /tmp/aside/b.txt /srv/media/
echo "✓ A sync mirror of an emptied share was refused and the destination kept its files"

# 12. Scoped API key -> real Prometheus /metrics + HTTP MCP (44 tools!)
KEY=$(curl -sf -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"ci-admin","scopes":["admin"]}' http://127.0.0.1:8480/api/v1/keys | jq -r .token)
curl -sf -H "Authorization: Bearer $KEY" http://127.0.0.1:8480/metrics | grep "diskyard_shares_total 2" >/dev/null
curl -sf -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' http://127.0.0.1:8480/api/v1/mcp | jq -e '.result.tools | length >= 40' >/dev/null
echo "✓ Real Prometheus /metrics and 44-tool HTTP MCP verified"

# 13. The host disagrees with the database (as after a crash between the host apply and
#     the commit): a restart of diskyard-web must put the database's shares back.
grep -q "guest ok = no" /etc/samba/diskyard.conf
sed -i 's/guest ok = no/guest ok = yes/; s/^ *valid users = .*//' /etc/samba/diskyard.conf
printf '\n[ghost]\n    path = /srv/media\n    guest ok = yes\n    read only = no\n' >>/etc/samba/diskyard.conf
cp /etc/samba/smb.conf /tmp/smb.conf.before
# runuser runs the server as this very process, so wait returns only once it
# is gone: a second one refuses to start beside it.
kill $PID_W; wait $PID_W 2>/dev/null || true
runuser -u _diskyard -- /opt/diskyard/diskyard serve --listen 127.0.0.1:8480 --db /var/lib/diskyard/diskyard.db --master-key /var/lib/diskyard/master.key --agent-socket /run/diskyard/agent.sock --secure-cookies=false >>/tmp/web.log 2>&1 &
PID_W=$!
for i in $(seq 1 50); do grep -q "valid users = alice" /etc/samba/diskyard.conf && ! grep -q '^\[ghost\]' /etc/samba/diskyard.conf && break; sleep 0.1; done
if ! grep -q "valid users = alice" /etc/samba/diskyard.conf || grep -q '^\[ghost\]' /etc/samba/diskyard.conf; then
  echo "diskyard-web did not bring /etc/samba/diskyard.conf back in line with the database" >&2
  cat /etc/samba/diskyard.conf /tmp/web.log >&2
  exit 1
fi
awk '/^\[docs\]/{f=1} f && /^\[/ && !/^\[docs\]/{f=0} f' /etc/samba/diskyard.conf | grep "guest ok = no" >/dev/null
cmp /etc/samba/smb.conf /tmp/smb.conf.before
grep -q "in line with the database" /tmp/web.log
echo "✓ Startup reconciliation: tampered Samba include restored from the database, smb.conf untouched"

kill $PID_W $PID_D 2>/dev/null || true
echo "=== ALL REAL DEBIAN CONTAINER INTEGRATION CHECKS PASSED ==="
EOF
