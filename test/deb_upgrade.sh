#!/usr/bin/env bash
# Upgrade and removal of the Debian package in a disposable container:
# install FROM_DEB, set it up the way a NAS runs it (database, admin, a
# share, changed settings files), upgrade to NEW_DEB with apt, check that
# all of it is kept and used, then remove, purge and install again.
#
#   test/deb_upgrade.sh FROM_DEB NEW_DEB      (DEB_TEST_IMAGE, default debian:bookworm)
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${DEB_TEST_IMAGE:-debian:bookworm}"
if [[ $# -ne 2 || ! -f "$1" || ! -f "$2" ]]; then
  echo "usage: $0 FROM_DEB NEW_DEB" >&2
  exit 2
fi
abs() { echo "$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"; }

docker run --rm -i \
  -v "$(abs "$1"):/opt/pkg/from.deb:ro" \
  -v "$(abs "$2"):/opt/pkg/new.deb:ro" \
  "$IMAGE" bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive
. /etc/os-release
echo "== ${PRETTY_NAME}"

PID_D=""; PID_W=""; LISTEN=127.0.0.1:8480; COOKIE=""
fail() {
  echo "FAIL: $*" >&2
  for f in /tmp/diskyardd.log /tmp/web.log /tmp/apt.log; do
    [[ -f "$f" ]] && { echo "--- $f" >&2; tail -n 40 "$f" >&2; }
  done
  exit 1
}
stop() {
  [[ -n "$PID_W" ]] && { kill "$PID_W" 2>/dev/null || true; wait "$PID_W" 2>/dev/null || true; }
  [[ -n "$PID_D" ]] && { kill "$PID_D" 2>/dev/null || true; wait "$PID_D" 2>/dev/null || true; }
  PID_W=""; PID_D=""
}
trap stop EXIT

# start runs both processes the way the systemd units do: diskyardd as root,
# diskyard serve as _diskyard with /etc/diskyard/diskyard.env.
start() {
  install -d -m 0750 -o root -g root /run/diskyard
  install -d -m 0700 -o root -g root /var/lib/diskyardd
  install -d -m 0700 -o _diskyard -g _diskyard /run/diskyard-web
  /usr/local/bin/diskyardd --socket /run/diskyard/agent.sock --allow-user _diskyard \
    --policy /etc/diskyard/agent.json --state-dir /var/lib/diskyardd >/tmp/diskyardd.log 2>&1 &
  PID_D=$!
  for _ in $(seq 1 50); do [[ -S /run/diskyard/agent.sock ]] && break; sleep 0.1; done
  [[ -S /run/diskyard/agent.sock ]] || fail "diskyardd did not start"
  if [[ "${1:-}" == setup ]]; then
    su -s /bin/sh _diskyard -c '/usr/local/bin/diskyard setup' >/dev/null || fail "diskyard setup"
    printf 'upgrade-admin-pw\n' | su -s /bin/sh _diskyard -c '/usr/local/bin/diskyard passwd' >/dev/null || fail "diskyard passwd"
  fi
  (set -a; . /etc/diskyard/diskyard.env; set +a; RUNTIME_DIRECTORY=/run/diskyard-web /usr/local/bin/diskyard serve copy-tls)
  su -s /bin/sh _diskyard -c 'set -a; . /etc/diskyard/diskyard.env; set +a
    exec /usr/local/bin/diskyard serve --db /var/lib/diskyard/diskyard.db \
      --master-key /var/lib/diskyard/master.key --agent-socket /run/diskyard/agent.sock' >/tmp/web.log 2>&1 &
  PID_W=$!
  for _ in $(seq 1 100); do curl -sf "http://$LISTEN/api/v1/session" >/dev/null && break; sleep 0.1; done
  curl -sf "http://$LISTEN/api/v1/session" >/dev/null || fail "diskyard-web is not answering on $LISTEN"
  local headers
  headers="$(curl -sS -D - -o /dev/null -H 'Content-Type: application/json' \
    -d '{"password":"upgrade-admin-pw"}' "http://$LISTEN/api/v1/auth/login")"
  COOKIE="$(grep -i '^set-cookie: diskyard_session=' <<<"$headers" | head -n1 | sed -E 's/^[^:]+:[[:space:]]*([^;]+).*/\1/' | tr -d '\r')"
  [[ -n "$COOKIE" ]] || fail "sign-in with the admin password failed"
}
api() { curl -sS -H "Cookie: $COOKIE" -H 'Content-Type: application/json' "$@"; }
installed() { dpkg-query -W -f='${Version}' diskyard 2>/dev/null; }
apt_install() {
  local deb="$1" from new
  from="$(installed || true)"; new="$(dpkg-deb -f "$deb" Version)"
  local opts=()
  if [[ -n "$from" ]] && dpkg --compare-versions "$new" lt "$from"; then
    echo "  note: $new sorts before $from, so apt needs --allow-downgrades"
    opts+=(--allow-downgrades)
  fi
  apt-get install -y "${opts[@]}" "$deb" </dev/null >/tmp/apt.log 2>&1 || fail "apt-get install $deb"
  test "$(installed)" = "$new" || fail "installed $(installed), expected $new"
}

apt-get update -qq
apt-get install -y -qq curl jq >/dev/null

FROM_VER="$(dpkg-deb -f /opt/pkg/from.deb Version)"
NEW_VER="$(dpkg-deb -f /opt/pkg/new.deb Version)"

# 1. The earlier package, in use.
apt_install /opt/pkg/from.deb
start setup
mkdir -p /srv/kept /data
code="$(api -o /tmp/share.json -w '%{http_code}' -d '{"name":"kept","path":"/srv/kept","comment":"Kept across upgrades","smb":{"enabled":true,"browseable":true,"access":"public","users":{},"recycleBin":false,"recycleRetentionDays":0,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}' "http://$LISTEN/api/v1/shares")"
test "$code" = 200 || fail "creating a share on $FROM_VER: HTTP $code $(cat /tmp/share.json)"
stop
# Settings someone changed: another listen address, another share root.
sed -i 's/^DISKYARD_LISTEN=.*/DISKYARD_LISTEN=127.0.0.1:8481/' /etc/diskyard/diskyard.env
jq '.shareRoots += ["/data"]' /etc/diskyard/agent.json >/tmp/agent.json && cat /tmp/agent.json >/etc/diskyard/agent.json
cp /etc/diskyard/diskyard.env /tmp/diskyard.env.kept
cp /etc/diskyard/agent.json /tmp/agent.json.kept
echo "✓ ${FROM_VER} installed, set up, with a share and changed settings files"

# 2. Upgrade, without a question about the changed settings files.
apt_install /opt/pkg/new.deb
cmp -s /etc/diskyard/diskyard.env /tmp/diskyard.env.kept || fail "upgrade changed diskyard.env"
cmp -s /etc/diskyard/agent.json /tmp/agent.json.kept || fail "upgrade changed agent.json"
ls /etc/diskyard/*.dpkg-* >/dev/null 2>&1 && fail "upgrade left $(ls /etc/diskyard/*.dpkg-*)"
LISTEN=127.0.0.1:8481
start
NEW_CLI="$(/usr/local/bin/diskyard --version)"; NEW_CLI="${NEW_CLI#diskyard version }"
test "${NEW_CLI/-/\~}" = "$NEW_VER" || fail "diskyard --version is $NEW_CLI after upgrading to $NEW_VER"
api "http://$LISTEN/api/v1/session" | jq -e --arg v "$NEW_CLI" '.authenticated and .version == $v' >/dev/null \
  || fail "session after upgrade: $(api "http://$LISTEN/api/v1/session")"
api "http://$LISTEN/api/v1/shares" | jq -e 'any(.shares[]; .name == "kept" and .path == "/srv/kept")' >/dev/null \
  || fail "the share is gone after the upgrade: $(api "http://$LISTEN/api/v1/shares")"
grep -q 'path = /srv/kept' /etc/samba/diskyard.conf || fail "the share is gone from /etc/samba/diskyard.conf"
mkdir -p /data/new
code="$(api -o /tmp/share.json -w '%{http_code}' -d '{"name":"data","path":"/data/new","smb":{"enabled":true,"browseable":true,"access":"public","users":{},"recycleBin":false,"recycleRetentionDays":0,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}' "http://$LISTEN/api/v1/shares")"
test "$code" = 200 || fail "a share under the added share root /data: HTTP $code $(cat /tmp/share.json)"
stop
echo "✓ Upgraded ${FROM_VER} → ${NEW_VER}: database, share, changed settings files kept and used"

# 3. Remove keeps the state and the settings; purge removes the package's
#    own settings files only.
apt-get remove -y diskyard </dev/null >/tmp/apt.log 2>&1 || fail "apt-get remove"
test ! -e /usr/local/bin/diskyard && test ! -e /usr/local/bin/diskyardd || fail "binaries left after remove"
test -s /var/lib/diskyard/diskyard.db && test -s /var/lib/diskyard/master.key || fail "state removed by remove"
cmp -s /etc/diskyard/diskyard.env /tmp/diskyard.env.kept || fail "remove changed diskyard.env"
apt-get purge -y diskyard </dev/null >/tmp/apt.log 2>&1 || fail "apt-get purge"
test ! -e /etc/diskyard/diskyard.env && test ! -e /etc/diskyard/agent.json || fail "purge left the settings files"
test -s /var/lib/diskyard/diskyard.db || fail "purge removed the database"
grep -q 'path = /srv/kept' /etc/samba/diskyard.conf || fail "purge removed /etc/samba/diskyard.conf"
echo "✓ Remove kept state and settings; purge removed only the package's settings files"

# 4. Installing again picks up the kept database.
apt_install /opt/pkg/new.deb
LISTEN=127.0.0.1:8480
start
api "http://$LISTEN/api/v1/shares" | jq -e 'any(.shares[]; .name == "kept")' >/dev/null || fail "the kept database was not used after installing again"
stop
echo "✓ ${PRETTY_NAME}: upgrade, remove, purge and install again passed"
EOF
