#!/usr/bin/env bash
# Disposable Debian clean-install verification for a built amd64 .deb package.
# Installs the actual package via apt-get (resolving Depends: samba), verifies
# real amd64 ELF binaries, conffiles, systemd units, shipped agent.json and
# diskyard.env defaults, embedded web UI, and 2-process privilege-separated
# runtime over SO_PEERCRED.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DEB_PATH="${1:-$ROOT/dist/diskyard_2.0.0-dev_amd64.deb}"

if [[ ! -f "$DEB_PATH" ]]; then
  echo "error: Debian package not found: $DEB_PATH" >&2
  exit 1
fi

DEB_ABS="$(cd "$(dirname "$DEB_PATH")" && pwd)/$(basename "$DEB_PATH")"

docker run --rm -i \
  -v "$DEB_ABS:/opt/pkg/diskyard.deb:ro" \
  debian:bookworm bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive

fail() {
  echo "FAIL: $*" >&2
  for f in /tmp/diskyardd.log /tmp/web.log; do
    [[ -f "$f" ]] && { echo "--- $f" >&2; cat "$f" >&2; }
  done
  exit 1
}

PID_D=""
PID_W=""
cleanup() {
  [[ -n "$PID_W" ]] && kill "$PID_W" 2>/dev/null || true
  [[ -n "$PID_D" ]] && kill "$PID_D" 2>/dev/null || true
}
trap cleanup EXIT

# 1. Inspect .deb metadata before installation
PKG_NAME="$(dpkg-deb -f /opt/pkg/diskyard.deb Package)"
PKG_ARCH="$(dpkg-deb -f /opt/pkg/diskyard.deb Architecture)"
PKG_VER="$(dpkg-deb -f /opt/pkg/diskyard.deb Version)"
test "$PKG_NAME" = "diskyard" || fail "unexpected Package: $PKG_NAME"
test "$PKG_ARCH" = "amd64" || fail "unexpected Architecture: $PKG_ARCH (expected amd64)"
test -n "$PKG_VER" || fail "empty package Version"
echo "✓ Package metadata verified (${PKG_NAME} ${PKG_VER} ${PKG_ARCH})"

# 2. Clean install via apt-get (resolves Depends: samba without --force-depends)
apt-get update -qq
apt-get install -y -qq /opt/pkg/diskyard.deb >/dev/null
apt-get install -y -qq curl jq >/dev/null

test "$(dpkg-query -W -f='${Status}' diskyard)" = "install ok installed" || fail "diskyard not installed cleanly"
test "$(dpkg-query -W -f='${Version}' diskyard)" = "$PKG_VER" || fail "installed version mismatch"
command -v testparm >/dev/null || fail "samba dependency (testparm) was not installed"
echo "✓ Clean apt-get install succeeded with dependencies"

# 3. Verify postinst account, state dir, conffiles, units, and real amd64 ELF binaries
getent group _diskyard >/dev/null || fail "_diskyard group missing"
getent passwd _diskyard >/dev/null || fail "_diskyard user missing"
test "$(stat -c '%U:%G %a' /var/lib/diskyard)" = "_diskyard:_diskyard 700" || fail "unexpected /var/lib/diskyard ownership/mode"

check_amd64_elf() {
  local bin="$1"
  test "$(stat -c '%U:%G %a' "$bin")" = "root:root 755" || fail "unexpected ownership/mode on $bin"
  local hdr machine
  hdr="$(od -An -tx1 -N5 "$bin" | tr -d ' \n')"
  machine="$(od -An -tx1 -j18 -N2 "$bin" | tr -d ' \n')"
  test "$hdr" = "7f454c4602" || fail "$bin is not a 64-bit ELF binary (header=$hdr)"
  test "$machine" = "3e00" || fail "$bin is not x86-64/amd64 ELF (e_machine=$machine)"
}
check_amd64_elf /usr/local/bin/diskyard
check_amd64_elf /usr/local/bin/diskyardd

for f in diskyard.env agent.json; do
  test "$(stat -c '%U:%G %a' "/etc/diskyard/$f")" = "root:root 644" || fail "unexpected /etc/diskyard/$f ownership/mode"
  grep -qx "/etc/diskyard/$f" /var/lib/dpkg/info/diskyard.conffiles || fail "/etc/diskyard/$f missing from conffiles"
done

for u in diskyardd.service diskyard-web.service; do
  test "$(stat -c '%U:%G %a' "/lib/systemd/system/$u")" = "root:root 644" || fail "unexpected /lib/systemd/system/$u ownership/mode"
done

jq -e '
  (.shareRoots == ["/srv", "/mnt"]) and
  (.sambaMain == "/etc/samba/smb.conf") and
  (.sambaInclude == "/etc/samba/diskyard.conf") and
  (.nfsExports == "/etc/exports.d/diskyard.exports")
' /etc/diskyard/agent.json >/dev/null || fail "shipped /etc/diskyard/agent.json did not match expected defaults"

grep -qx 'DISKYARD_LISTEN=127.0.0.1:8480' /etc/diskyard/diskyard.env || fail "shipped diskyard.env missing default DISKYARD_LISTEN"
grep -qx 'DISKYARD_SECURE_COOKIES=true' /etc/diskyard/diskyard.env || fail "shipped diskyard.env missing default DISKYARD_SECURE_COOKIES"
grep -q 'ExecStart=/usr/local/bin/diskyardd .*--policy /etc/diskyard/agent.json' /lib/systemd/system/diskyardd.service || fail "diskyardd.service ExecStart mismatch"
grep -q 'EnvironmentFile=-/etc/diskyard/diskyard.env' /lib/systemd/system/diskyard-web.service || fail "diskyard-web.service EnvironmentFile mismatch"
grep -q 'ExecStart=/usr/local/bin/diskyard serve ' /lib/systemd/system/diskyard-web.service || fail "diskyard-web.service ExecStart mismatch"

CLI_VER="$(/usr/local/bin/diskyard --version)"
grep -Fq "$PKG_VER" <<<"$CLI_VER" || fail "diskyard --version ($CLI_VER) does not match package version ($PKG_VER)"
echo "✓ Real amd64 binaries, conffiles, systemd units, and CLI version verified"

# 4. Prepare runtime/state directories using the shipped unit modes
unit_val() {
  sed -n "s/^$2=//p" "$1" | head -n1
}
D_RUN_DIR="$(unit_val /lib/systemd/system/diskyardd.service RuntimeDirectory)"
D_RUN_MODE="$(unit_val /lib/systemd/system/diskyardd.service RuntimeDirectoryMode)"
D_STATE_DIR="$(unit_val /lib/systemd/system/diskyardd.service StateDirectory)"
D_STATE_MODE="$(unit_val /lib/systemd/system/diskyardd.service StateDirectoryMode)"
W_RUN_DIR="$(unit_val /lib/systemd/system/diskyard-web.service RuntimeDirectory)"
W_RUN_MODE="$(unit_val /lib/systemd/system/diskyard-web.service RuntimeDirectoryMode)"

install -d -m "$D_RUN_MODE" -o root -g root "/run/$D_RUN_DIR"
install -d -m "$D_STATE_MODE" -o root -g root "/var/lib/$D_STATE_DIR"
install -d -m "$W_RUN_MODE" -o _diskyard -g _diskyard "/run/$W_RUN_DIR"

# 5. Start diskyardd as root with shipped /etc/diskyard/agent.json
/usr/local/bin/diskyardd \
  --socket /run/diskyard/agent.sock \
  --allow-user _diskyard \
  --policy /etc/diskyard/agent.json \
  --state-dir /var/lib/diskyardd >/tmp/diskyardd.log 2>&1 &
PID_D=$!

for _ in $(seq 1 50); do
  [[ -S /run/diskyard/agent.sock ]] && break
  sleep 0.1
done
[[ -S /run/diskyard/agent.sock ]] || fail "diskyardd did not create /run/diskyard/agent.sock"
su -s /bin/sh _diskyard -c 'test -x /run/diskyard && ! test -w /run/diskyard' || fail "unexpected /run/diskyard permissions for _diskyard"

# 6. Run documented clean-install CLI setup as _diskyard
su -s /bin/sh _diskyard -c '/usr/local/bin/diskyard setup' >/dev/null
grep -q 'include = /etc/samba/diskyard.conf' /etc/samba/smb.conf || fail "diskyard setup did not add include to /etc/samba/smb.conf"
test "$(stat -c '%U' /var/lib/diskyard/diskyard.db)" = "_diskyard" || fail "diskyard.db not owned by _diskyard"
test "$(stat -c '%U' /var/lib/diskyard/master.key)" = "_diskyard" || fail "master.key not owned by _diskyard"

printf 'clean-install-admin-pw\n' | su -s /bin/sh _diskyard -c '/usr/local/bin/diskyard passwd' >/dev/null
su -s /bin/sh _diskyard -c '/usr/local/bin/diskyard status' | jq -e . >/dev/null || fail "diskyard status failed"
echo "✓ Clean-install setup, passwd, and status verified"

# 7. Run ExecStartPre (copy-tls) and start diskyard-web with shipped /etc/diskyard/diskyard.env
(
  set -a
  # shellcheck disable=SC1091
  . /etc/diskyard/diskyard.env
  set +a
  RUNTIME_DIRECTORY="/run/$W_RUN_DIR" /usr/local/bin/diskyard serve copy-tls
)

su -s /bin/sh _diskyard -c '
  set -a
  . /etc/diskyard/diskyard.env
  set +a
  exec /usr/local/bin/diskyard serve \
    --db /var/lib/diskyard/diskyard.db \
    --master-key /var/lib/diskyard/master.key \
    --agent-socket /run/diskyard/agent.sock
' >/tmp/web.log 2>&1 &
PID_W=$!

for _ in $(seq 1 50); do
  curl -sf http://127.0.0.1:8480/api/v1/session >/dev/null && break
  sleep 0.1
done

SESSION_JSON="$(curl -sf http://127.0.0.1:8480/api/v1/session)"
jq -e --arg ver "$PKG_VER" '.setupRequired == false and .authenticated == false and .mode == "linux" and .version == $ver' <<<"$SESSION_JSON" >/dev/null \
  || fail "unexpected /api/v1/session response: $SESSION_JSON"

# Verify embedded Svelte UI is served from the packaged binary
INDEX_HTML="$(curl -sf http://127.0.0.1:8480/)"
grep -Fq '<title>diskyard</title>' <<<"$INDEX_HTML" || fail "embedded console HTML missing title"
grep -Fq '/assets/' <<<"$INDEX_HTML" || fail "embedded console HTML missing built /assets/ bundle"
echo "✓ Shipped diskyard.env listener and embedded console verified"

# 8. Sign in and verify DISKYARD_SECURE_COOKIES=true and shipped agent.json enforcement
LOGIN_HEADERS="$(mktemp)"
LOGIN_STATUS="$(curl -sS -D "$LOGIN_HEADERS" -o /dev/null -w '%{http_code}' \
  -H 'Content-Type: application/json' \
  -d '{"password":"clean-install-admin-pw"}' \
  http://127.0.0.1:8480/api/v1/auth/login)"
test "$LOGIN_STATUS" = "200" || fail "admin login failed with HTTP $LOGIN_STATUS"
grep -qi '^set-cookie:.*secure' "$LOGIN_HEADERS" || fail "login Set-Cookie missing Secure attribute despite shipped DISKYARD_SECURE_COOKIES=true"

COOKIE_PAIR="$(grep -i '^set-cookie:' "$LOGIN_HEADERS" | head -n1 | sed -E 's/^[^:]+:[[:space:]]*([^;]+).*/\1/' | tr -d '\r')"
test -n "$COOKIE_PAIR" || fail "failed to extract session cookie"

# Share outside shipped shareRoots (/srv, /mnt) must be rejected by diskyardd
mkdir -p /tmp/outside-policy /srv/clean-share
DENY_BODY="$(mktemp)"
DENY_STATUS="$(curl -sS -o "$DENY_BODY" -w '%{http_code}' \
  -H "Cookie: $COOKIE_PAIR" \
  -H 'Content-Type: application/json' \
  -d '{"name":"forbidden","path":"/tmp/outside-policy","comment":"Must fail","smb":{"enabled":true,"browseable":true,"access":"public","users":{},"recycleBin":false,"recycleRetentionDays":0,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}' \
  http://127.0.0.1:8480/api/v1/shares)"
[[ "$DENY_STATUS" == 4* || "$DENY_STATUS" == 5* ]] || fail "expected share outside shareRoots to fail, got HTTP $DENY_STATUS"
grep -qi 'agent\.json\|shareRoots' "$DENY_BODY" || fail "policy rejection did not reference agent.json/shareRoots: $(cat "$DENY_BODY")"

# Share inside shipped shareRoots (/srv) must succeed and pass real testparm
ALLOW_BODY="$(mktemp)"
ALLOW_STATUS="$(curl -sS -o "$ALLOW_BODY" -w '%{http_code}' \
  -H "Cookie: $COOKIE_PAIR" \
  -H 'Content-Type: application/json' \
  -d '{"name":"clean","path":"/srv/clean-share","comment":"Clean install test","smb":{"enabled":true,"browseable":true,"access":"public","users":{},"recycleBin":false,"recycleRetentionDays":0,"timeMachine":false,"windowsAcls":false,"audit":false},"nfs":{"enabled":false}}' \
  http://127.0.0.1:8480/api/v1/shares)"
test "$ALLOW_STATUS" = "200" || fail "allowed share creation failed (HTTP $ALLOW_STATUS): $(cat "$ALLOW_BODY")"
testparm -s /etc/samba/diskyard.conf >/dev/null || fail "testparm validation failed for /etc/samba/diskyard.conf"
grep -q 'path = /srv/clean-share' /etc/samba/diskyard.conf || fail "created share missing from /etc/samba/diskyard.conf"
echo "✓ Shipped diskyard.env secure cookies and agent.json policy enforcement verified"

# 9. Clean shutdown
kill -TERM "$PID_W" "$PID_D"
wait "$PID_W" || true
wait "$PID_D" || true
PID_W=""
PID_D=""
echo "✓ Clean-install Debian package verification passed"
EOF
