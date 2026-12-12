#!/usr/bin/env bash
# V1 -> V2 upgrade test inside a Debian container, with real Samba (testparm)
# and the same two processes as test/integration.sh (root diskyardd and
# unprivileged diskyard-web over /run/diskyard/agent.sock).
#
# It proves that on a host still set up by Diskyard V1, with a "photos" share
# served over SMB and NFS:
#   1. starting V2 before migrating leaves the Samba include, the NFS exports
#      and the V1 state untouched (no empty configs written over them);
#   2. `diskyard migrate --dry-run` reports the shares, settings and schedules
#      and changes nothing;
#   3. `diskyard migrate --apply` brings them into V2, which then serves them;
#   4. V1's listen address, HTTPS certificate (with a root-only key) and
#      trusted proxies land in /etc/diskyard/diskyard.env, its share roots in
#      the agent's /etc/diskyard/agent.json, and diskyard-web started the way
#      its unit starts it answers where V1 did;
#   5. `diskyard migrate --rollback <dir>` puts every original file back,
#      owned as before, and V2 leaves them alone again.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
if [[ ! -x "$ROOT/bin/diskyard" || ! -x "$ROOT/bin/diskyardd" ]]; then
  echo "Build static binaries first with: make build" >&2
  exit 1
fi

docker run --rm -i \
  -v "$ROOT/bin:/opt/diskyard:ro" \
  -v "$ROOT/packaging/diskyardd.service:/opt/diskyardd.service:ro" \
  -v "$ROOT/packaging/diskyard.env:/opt/diskyard.env:ro" \
  -v "$ROOT/packaging/agent.json:/opt/agent.json:ro" \
  debian:bookworm bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq samba curl jq openssl >/dev/null

fail() {
  echo "FAIL: $*" >&2
  for f in /tmp/diskyardd.log /tmp/web.log; do
    [[ -f $f ]] && { echo "--- $f" >&2; cat "$f" >&2; }
  done
  exit 1
}

DB=/var/lib/diskyard/diskyard.db
KEY=/var/lib/diskyard/master.key
SOCK=/run/diskyard/agent.sock
FLAGS="--db $DB --master-key $KEY --agent-socket $SOCK"
SMB_INC=/etc/samba/diskyard.conf
NFS_EXP=/etc/exports.d/diskyard.exports

# --- 1. A populated V1 install ------------------------------------------------
# V1 ran as root: its config, state and secrets are root-only files.
useradd -M -s /usr/sbin/nologin alice
printf "%s\n" trial-alice trial-alice | smbpasswd -s -a alice >/dev/null
mkdir -p /srv/photos /srv/backups /etc/diskyard /etc/exports.d /var/lib/diskyard/secrets
echo "holiday" >/srv/photos/beach.jpg

# V1 served HTTPS itself on every interface, with a key only root can read
# (as certbot keeps it), behind nothing but a trusted local proxy.
mkdir -p /etc/ssl/v1
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj /CN=nas.home.arpa \
  -keyout /etc/ssl/v1/privkey.pem -out /etc/ssl/v1/fullchain.pem 2>/dev/null
chmod 0700 /etc/ssl/v1; chmod 0600 /etc/ssl/v1/privkey.pem

cat >/etc/diskyard/config.json <<'JSON'
{
  "listen": ":8481",
  "tls_cert": "/etc/ssl/v1/fullchain.pem",
  "tls_key": "/etc/ssl/v1/privkey.pem",
  "trusted_proxies": ["127.0.0.1"],
  "share_roots": ["/srv"],
  "state_file": "/var/lib/diskyard/state.json",
  "samba_main": "/etc/samba/smb.conf",
  "samba_include": "/etc/samba/diskyard.conf",
  "nfs_exports": "/etc/exports.d/diskyard.exports",
  "share_host": "nas.home.arpa",
  "public_url": "https://nas.home.arpa",
  "admin_password_hash": "pbkdf2-sha256$600000$c2FsdA$aGFzaA",
  "snapshots": [
    {"share": "photos", "at": "01:15", "keep": {"daily": 7, "weekly": 4}}
  ],
  "alerts": {
    "webhooks": [
      {"name": "phone", "format": "ntfy", "url_file": "/var/lib/diskyard/secrets/ntfy.url"}
    ]
  },
  "heartbeat": {"kind": "healthchecks", "url_file": "/var/lib/diskyard/secrets/heartbeat.url", "interval_minutes": 5}
}
JSON

cat >/var/lib/diskyard/state.json <<'JSON'
{
  "revision": 3,
  "shares": [
    {
      "name": "photos",
      "path": "/srv/photos",
      "comment": "Family photos",
      "smb": {"enabled": true, "browseable": true, "access": "private", "users": {"alice": "rw"}},
      "nfs": {"enabled": true, "clients": [{"host": "192.168.1.0/24", "readOnly": false, "squash": "root"}]}
    }
  ]
}
JSON

cat >/var/lib/diskyard/settings.json <<'JSON'
{
  "version": 1,
  "backups": [
    {
      "name": "offsite",
      "kind": "restic",
      "repository": "/srv/backups/repo",
      "env_file": "/var/lib/diskyard/secrets/offsite.env",
      "job": {
        "schedule": {"at": "02:30", "days": ["mon", "thu"]},
        "sources": [{"path": "/srv/photos"}],
        "retention": {"keep_daily": 7, "keep_weekly": 4},
        "verify": {"schedule": {"at": "04:00", "day_of_month": 1}, "read_data_subset": "5%", "restore_sample": true}
      }
    }
  ]
}
JSON
echo "https://ntfy.sh/v1-upgrade-secret-topic" >/var/lib/diskyard/secrets/ntfy.url
echo "RESTIC_PASSWORD=v1-restic-secret" >/var/lib/diskyard/secrets/offsite.env
echo "https://hc.example.invalid/ping/v1-upgrade-heartbeat-uuid" >/var/lib/diskyard/secrets/heartbeat.url

# What V1 rendered for that share.
cat >"$SMB_INC" <<'SMB'
# Managed by diskyard v1. Do not edit.

[photos]
    path = /srv/photos
    comment = Family photos
    browseable = yes
    read only = no
    guest ok = no
    valid users = alice
SMB
echo "/srv/photos 192.168.1.0/24(rw,sync,no_subtree_check,root_squash)" >"$NFS_EXP"
printf '\n# Added by diskyard\ninclude = %s\n' "$SMB_INC" >>/etc/samba/smb.conf
testparm -s "$SMB_INC" >/dev/null 2>&1

chown -R root:root /etc/diskyard /var/lib/diskyard
chmod 0600 /etc/diskyard/config.json /var/lib/diskyard/*.json /var/lib/diskyard/secrets/*

V1_FILES="$SMB_INC $NFS_EXP /etc/samba/smb.conf /etc/diskyard/config.json /var/lib/diskyard/state.json /var/lib/diskyard/settings.json"
snapshot() { for f in $V1_FILES; do stat -c '%n %U:%G %a' "$f"; sha256sum "$f"; done; }
snapshot >/tmp/v1.before
echo "✓ Populated V1 install: SMB+NFS share photos, settings, schedules, secrets"

# --- 2. Install V2 next to it and start it BEFORE migrating ------------------
# The way packaging/deb/postinst does: _diskyard owns the state directory.
addgroup --system _diskyard >/dev/null
adduser --system --ingroup _diskyard --home /var/lib/diskyard --no-create-home --shell /usr/sbin/nologin _diskyard >/dev/null
chown _diskyard:_diskyard /var/lib/diskyard
chmod 0700 /var/lib/diskyard
# The package's settings files, root-owned, as dpkg installs them.
install -m 0644 /opt/diskyard.env /opt/agent.json /etc/diskyard/
unit=/opt/diskyardd.service
group=$(sed -n 's/^Group=//p' "$unit")
mode=$(sed -n 's/^RuntimeDirectoryMode=//p' "$unit")
dir=$(sed -n 's/^RuntimeDirectory=//p' "$unit")
install -d -m "$mode" -o root -g "${group:-root}" "/run/$dir"

/opt/diskyard/diskyardd --socket "$SOCK" --allow-user _diskyard >/tmp/diskyardd.log 2>&1 &
PID_D=$!
for i in $(seq 1 30); do [ -S "$SOCK" ] && break; sleep 0.1; done
[ -S "$SOCK" ] || fail "diskyardd did not start"
/opt/diskyard/diskyard setup $FLAGS >/dev/null
chown _diskyard:_diskyard "$DB"* "$KEY"

# setpriv execs the server as _diskyard, so $PID_W is the server itself and
# stop_web returns only once it has exited and freed the port.
start_web() {
  setpriv --reuid=_diskyard --regid=_diskyard --init-groups \
    /opt/diskyard/diskyard serve --listen 127.0.0.1:8480 $FLAGS --secure-cookies=false >>/tmp/web.log 2>&1 &
  PID_W=$!
  for i in $(seq 1 50); do
    kill -0 "$PID_W" 2>/dev/null || fail "diskyard-web exited while starting"
    curl -sf http://127.0.0.1:8480/api/v1/session >/dev/null && return 0
    sleep 0.1
  done
  fail "diskyard-web did not start"
}
stop_web() {
  kill -0 "$PID_W" 2>/dev/null || fail "diskyard-web exited on its own"
  kill "$PID_W"; wait "$PID_W" 2>/dev/null || true
}
wait_log() {
  for i in $(seq 1 100); do grep -q "$1" /tmp/web.log && return 0; sleep 0.1; done
  fail "diskyard-web never logged: $1"
}

start_web
wait_log "not touching the host's shares"
sleep 1 # give a would-be apply every chance to happen
snapshot >/tmp/v1.after-start
diff -u /tmp/v1.before /tmp/v1.after-start || fail "starting V2 before migrating changed V1's files"
grep -q '^\[photos\]' "$SMB_INC" || fail "the photos Samba share was wiped"
grep -q '^/srv/photos ' "$NFS_EXP" || fail "the photos NFS export was wiped"
grep -q "in line with the database" /tmp/web.log && fail "V2 reconciled an uninitialized database over V1's shares"
echo "✓ V2 started before migration: Samba include, NFS exports and V1 state untouched"

# First login must not make a fresh database authoritative over V1.
api=http://127.0.0.1:8480/api/v1
code=$(runuser -u _diskyard -- /opt/diskyard/diskyard setup-code)
curl -sf -c /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"setupCode":"'"$code"'","password":"upgrade-admin-pw"}' "$api/auth/setup" >/dev/null
mkdir -p /srv/new
expect_blocked() {
  local code
  code=$(curl -sS -o /tmp/error.json -w '%{http_code}' -b /tmp/c.txt \
    -X POST -H 'Content-Type: application/json' "$api/$1" "${@:2}")
  [[ $code == 409 ]] && grep -q 'diskyard migrate' /tmp/error.json || {
    cat /tmp/error.json
    fail "$1 did not return a migration conflict (HTTP $code)"
  }
}
expect_blocked shares -d '{"name":"new","path":"/srv/new","smb":{"enabled":true,"access":"public","browseable":true,"audit":false,"recycleBin":false,"timeMachine":false,"windowsAcls":false},"nfs":{"enabled":false,"clients":[]}}'
expect_blocked shares/apply
if /opt/diskyard/diskyard share apply $FLAGS >/tmp/apply.log 2>&1; then
  fail "local CLI applied unmigrated shares"
fi
grep -q 'diskyard migrate' /tmp/apply.log || fail "CLI did not explain how to migrate"
curl -sf -b /tmp/c.txt "$api/shares" | jq -e '(.shares | length) == 0' >/dev/null || fail "blocked save persisted a share"
snapshot >/tmp/v1.after-write
diff -u /tmp/v1.before /tmp/v1.after-write || fail "blocked writes modified V1 files"
echo "✓ Unmigrated V1 shares survived first login, share creation and API/CLI apply attempts"

# --- 3. Dry run --------------------------------------------------------------
/opt/diskyard/diskyard migrate --dry-run $FLAGS >/tmp/dry.txt
cat /tmp/dry.txt
grep -q "Shares (1):" /tmp/dry.txt || fail "dry run did not report 1 share"
grep -q "photos .*SMB:private, NFS:1 client(s)" /tmp/dry.txt || fail "dry run did not report photos over SMB and NFS"
grep -q "Share host:    nas.home.arpa" /tmp/dry.txt || fail "dry run did not report settings"
grep -q "Backup offsite (restic) .*schedule=\"30 2 \* \* 1,4\"" /tmp/dry.txt || fail "dry run did not report the backup schedule"
grep -q "Snapshot photos (daily)" /tmp/dry.txt || fail "dry run did not report the snapshot schedule"
grep -q "Dry run complete" /tmp/dry.txt || fail "dry run did not finish"
grep -q "DISKYARD_LISTEN=0.0.0.0:8481" /tmp/dry.txt || fail "dry run did not report the listen address it will write"
grep -q "/etc/diskyard/agent.json" /tmp/dry.txt || fail "dry run did not report the agent policy it will write"
cmp -s /opt/diskyard.env /etc/diskyard/diskyard.env || fail "dry run changed diskyard.env"
! grep -q "v1-restic-secret\|v1-upgrade-secret-topic\|v1-upgrade-heartbeat-uuid" /tmp/dry.txt || fail "dry run printed a secret"
/opt/diskyard/diskyard migrate --dry-run --json $FLAGS >/tmp/dry.json
jq -e '
  (.shares | length == 1) and .shares[0].name == "photos" and .shares[0].smb.enabled and .shares[0].nfs.enabled
  and .settings.systemConfig.shareHost == "nas.home.arpa"
  and .settings.systemConfig.shareRoots == ["/srv"]
  and ([.jobs[].job.kind] | sort == ["backup.restic", "backup.verify", "snap.create", "snap.create"])
  and ([.alertRoutes[].kind] | sort == ["heartbeat", "ntfy"])
  and ([.credentials[] | select(.status == "will_copy")] | length == 4)
  and ([.credentials[] | select(.name == "admin_password")][0].status == "reentry_required")
' /tmp/dry.json >/dev/null || { cat /tmp/dry.json; fail "dry run JSON report is wrong"; }
snapshot >/tmp/v1.after-dry
diff -u /tmp/v1.before /tmp/v1.after-dry || fail "dry run changed V1's files"
[[ ! -e /var/lib/diskyard/migration-backup ]] || fail "dry run created a backup"
echo "✓ migrate --dry-run reported shares, settings, schedules and credentials, and changed nothing"

# --- 4. Apply (with diskyard-web still running, as an admin would) ----------
/opt/diskyard/diskyard migrate --apply --json $FLAGS >/tmp/apply.json || { cat /tmp/apply.json; fail "migrate --apply failed"; }
jq -e '
  .sharesMigrated == 1 and .jobsMigrated == 4 and .alertRoutesMigrated == 2
  and .secretsCopied == 2 and .sharesInitialized
  and (.hostSynced | not) and (.hostSyncNote | test("restart diskyardd"))
  and .agentPolicyWritten == "/etc/diskyard/agent.json" and .envWritten == "/etc/diskyard/diskyard.env"
' /tmp/apply.json >/dev/null || { cat /tmp/apply.json; fail "migrate --apply result is wrong"; }
BACKUP=$(jq -r .backupDir /tmp/apply.json)
test -f "$BACKUP/manifest.json"

# V1's share roots changed the agent's policy, so the migration leaves the
# host to diskyard-web, after the agent has been restarted to read it.
kill "$PID_D"; wait "$PID_D" 2>/dev/null || true
/opt/diskyard/diskyardd --socket "$SOCK" --allow-user _diskyard >>/tmp/diskyardd.log 2>&1 &
PID_D=$!
for i in $(seq 1 30); do [ -S "$SOCK" ] && break; sleep 0.1; done
stop_web
: >/tmp/web.log
start_web
wait_log "shares on the host are in line with the database"

# V2 now writes the share files, and they still serve photos over SMB and NFS.
testparm -s "$SMB_INC" >/dev/null 2>&1 || fail "testparm rejects the migrated Samba include"
awk '/^\[photos\]/{f=1} f && /^\[/ && !/^\[photos\]/{f=0} f' "$SMB_INC" >/tmp/photos.smb
grep -q "path = /srv/photos" /tmp/photos.smb || fail "migrated Samba share has the wrong path"
grep -q "valid users = alice" /tmp/photos.smb || fail "migrated Samba share lost its private access"
grep -q "^/srv/photos .*192.168.1.0/24(rw" "$NFS_EXP" || fail "migrated NFS export is wrong"
# The web user must still be able to open what root just wrote.
for f in "$DB" "$KEY"; do
  [[ $(stat -c %U "$f") == _diskyard ]] || fail "$f is owned by $(stat -c %U "$f") after migrate --apply"
done

curl -sf -c /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"password":"upgrade-admin-pw"}' http://127.0.0.1:8480/api/v1/auth/login >/dev/null
curl -sf -b /tmp/c.txt http://127.0.0.1:8480/api/v1/shares | jq -e '
  (.shares | length == 1) and .shares[0].name == "photos" and .shares[0].path == "/srv/photos"
  and .shares[0].smb.enabled and .shares[0].smb.access == "private" and .shares[0].smb.users.alice == "rw"
  and .shares[0].nfs.enabled and .shares[0].nfs.clients[0].host == "192.168.1.0/24"
' >/dev/null || fail "V2 does not list the migrated photos share"
curl -sf -b /tmp/c.txt http://127.0.0.1:8480/api/v1/config | jq -e '
  .shareHost == "nas.home.arpa" and .publicUrl == "https://nas.home.arpa" and .shareRoots == ["/srv"]
' >/dev/null || fail "V2 did not take V1's settings"
curl -sf -b /tmp/c.txt http://127.0.0.1:8480/api/v1/jobs | jq -e '
  ([.jobs[] | select(.kind == "backup.restic" and .schedule == "30 2 * * 1,4" and .enabled)] | length == 1)
  and ([.jobs[] | select(.kind == "snap.create")] | length == 2)
  and ([.jobs[] | select(.kind == "backup.verify" and .schedule == "0 4 1 * *" and .enabled)] | length == 1)
' >/dev/null || fail "V2 did not take V1's scheduled jobs"
curl -sf -b /tmp/c.txt http://127.0.0.1:8480/api/v1/alerts | jq -e '
  [.routes[] | select(.kind == "heartbeat" and .endpoint == "https://hc.example.invalid/…" and (.secretFields | index("endpoint")) and .enabled)] | length == 1
' >/dev/null || fail "V2 did not take V1's heartbeat"
echo "✓ migrate --apply brought shares, settings, schedules, alert route and secrets into V2, which serves them"

# --- 4b. diskyard-web as its unit starts it, from diskyard.env ---------------
stop_web
env_file=/etc/diskyard/diskyard.env
grep -q '^# Diskyard web console settings' $env_file || fail "the migration dropped the comments of diskyard.env"
for want in DISKYARD_LISTEN=0.0.0.0:8481 DISKYARD_TLS_CERT=/etc/ssl/v1/fullchain.pem DISKYARD_TLS_KEY=/etc/ssl/v1/privkey.pem DISKYARD_TRUSTED_PROXIES=127.0.0.1; do
  [[ $(grep -c "^${want%%=*}=" $env_file) == 1 ]] && grep -qx "$want" $env_file || { cat $env_file; fail "diskyard.env does not say $want once"; }
done
jq -e '.shareRoots == ["/srv"]' /etc/diskyard/agent.json >/dev/null || fail "agent.json did not get V1's share roots"
[[ $(stat -c '%U %a' /etc/diskyard/agent.json) == "root 644" ]] || fail "agent.json is not root-owned 644"
# What diskyard-web.service does: EnvironmentFile=, RuntimeDirectory=, then
# ExecStartPre=+ (root) serve copy-tls, then serve as _diskyard.
unit_env() { env $(grep -E '^DISKYARD_[A-Z_]+=' $env_file) RUNTIME_DIRECTORY=/run/diskyard-web "$@"; }
install -d -m 0700 -o _diskyard -g _diskyard /run/diskyard-web
if runuser -u _diskyard -- cat /etc/ssl/v1/privkey.pem >/dev/null 2>&1; then fail "test setup: the key must be root-only"; fi
unit_env /opt/diskyard/diskyard serve copy-tls || fail "serve copy-tls failed"
unit_env setpriv --reuid=_diskyard --regid=_diskyard --init-groups /opt/diskyard/diskyard serve $FLAGS >>/tmp/web.log 2>&1 &
PID_U=$!
for i in $(seq 1 50); do curl -skf https://127.0.0.1:8481/api/v1/session >/dev/null && break; sleep 0.1; done
curl -skf https://127.0.0.1:8481/api/v1/session >/dev/null || fail "V2 does not answer at V1's address https://*:8481"
curl -sf http://127.0.0.1:8480/api/v1/session >/dev/null 2>&1 && fail "V2 still answers on the default address too"
grep -q "listening on https://0.0.0.0:8481" /tmp/web.log || fail "diskyard-web did not log its migrated address"
echo "✓ V1's listen address, root-only HTTPS key and proxies work from diskyard.env"

# A bad value stops the start with the setting and the file to fix.
if env DISKYARD_LISTEN=:8482 RUNTIME_DIRECTORY=/run/diskyard-web /opt/diskyard/diskyard serve copy-tls 2>/tmp/bad.txt; then fail "a listen address without a host was accepted"; fi
grep -q "DISKYARD_LISTEN in /etc/diskyard/diskyard.env" /tmp/bad.txt || { cat /tmp/bad.txt; fail "the error does not name the setting and file"; }

# The agent enforces the migrated policy: a share outside V1's roots names it.
curl -skf -c /tmp/c.txt -H 'Content-Type: application/json' -d '{"password":"upgrade-admin-pw"}' https://127.0.0.1:8481/api/v1/auth/login >/dev/null || fail "sign-in over migrated HTTPS failed"
mkdir -p /mnt/outside
code=$(curl -sk -o /tmp/error.json -w '%{http_code}' -b /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"name":"outside","path":"/mnt/outside","smb":{"enabled":true,"access":"public","browseable":true,"audit":false,"recycleBin":false,"timeMachine":false,"windowsAcls":false},"nfs":{"enabled":false,"clients":[]}}' \
  https://127.0.0.1:8481/api/v1/shares)
[[ $code -ge 400 ]] && grep -q '/etc/diskyard/agent.json' /tmp/error.json || { cat /tmp/error.json; fail "a share outside the roots was not refused naming agent.json (HTTP $code)"; }
echo "✓ The agent uses V1's share roots; a share outside them is refused naming /etc/diskyard/agent.json"
kill "$PID_U"; wait "$PID_U" 2>/dev/null || true
start_web

# --- 5. Roll back --------------------------------------------------------------
stop_web
/opt/diskyard/diskyard migrate --rollback "$BACKUP" $FLAGS | tee /tmp/rollback.txt
grep -q "Rollback verified" /tmp/rollback.txt || fail "rollback did not verify"
snapshot >/tmp/v1.after-rollback
diff -u /tmp/v1.before /tmp/v1.after-rollback || fail "rollback did not restore V1's files byte for byte, with their owners"
cmp -s /opt/diskyard.env /etc/diskyard/diskyard.env || fail "rollback did not restore diskyard.env"
cmp -s /opt/agent.json /etc/diskyard/agent.json || fail "rollback did not restore agent.json"
[[ $(stat -c %U "$DB") == _diskyard ]] || fail "rollback left the database owned by $(stat -c %U "$DB")"

# The restored database is the pre-migration one: V2 must leave V1 alone again.
: >/tmp/web.log
start_web
wait_log "not touching the host's shares"
sleep 1
snapshot >/tmp/v1.after-restart
diff -u /tmp/v1.before /tmp/v1.after-restart || fail "V2 changed V1's files after the rollback"
echo "✓ migrate --rollback restored the original configs and V1 state; V2 leaves them alone again"

kill "$PID_W" "$PID_D" 2>/dev/null || true
echo "=== ALL V1 -> V2 UPGRADE CHECKS PASSED ==="
EOF
