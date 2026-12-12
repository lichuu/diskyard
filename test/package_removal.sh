#!/usr/bin/env bash
# Disposable Debian package remove/purge regression test.
# Verifies that `dpkg -r` and `dpkg --purge` preserve /var/lib/diskyard
# (sentinel state, keys, migration rollback archives) and configuration files.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

docker run --rm -i \
  -v "$ROOT/packaging:/opt/packaging:ro" \
  debian:bookworm bash -euo pipefail <<'EOF'
ARCH="$(dpkg --print-architecture)"
STAGE="/tmp/pkg-stage"
DEB="/tmp/diskyard-test.deb"

rm -rf "$STAGE" "$DEB"
mkdir -p "$STAGE/DEBIAN" "$STAGE/usr/local/bin" "$STAGE/lib/systemd/system"

sed -e "s/^Architecture:.*/Architecture: ${ARCH}/" /opt/packaging/deb/control > "$STAGE/DEBIAN/control"
cp /opt/packaging/deb/postinst /opt/packaging/deb/prerm /opt/packaging/deb/postrm "$STAGE/DEBIAN/"
chmod 0755 "$STAGE/DEBIAN/postinst" "$STAGE/DEBIAN/prerm" "$STAGE/DEBIAN/postrm"

printf '#!/bin/sh\nexit 0\n' > "$STAGE/usr/local/bin/diskyard"
printf '#!/bin/sh\nexit 0\n' > "$STAGE/usr/local/bin/diskyardd"
chmod 0755 "$STAGE/usr/local/bin/diskyard" "$STAGE/usr/local/bin/diskyardd"

cp /opt/packaging/diskyardd.service /opt/packaging/diskyard-web.service "$STAGE/lib/systemd/system/"

dpkg-deb --build "$STAGE" "$DEB" >/dev/null

# Install package inside disposable container (skip samba dep so no network is needed).
dpkg --force-depends -i "$DEB" >/dev/null

test -d /var/lib/diskyard
getent passwd _diskyard >/dev/null

# Populate sentinel state, keys, rollback archive, and configuration files.
ROLLBACK_DIR="/var/lib/diskyard/v1-backup-20260101T000000Z"
mkdir -p "$ROLLBACK_DIR" /etc/diskyard /etc/samba

printf 'sentinel-db-v2\n' > /var/lib/diskyard/diskyard.db
printf 'sentinel-master-key\n' > /var/lib/diskyard/master.key
printf '{"version":1,"sentinel":"rollback"}\n' > "$ROLLBACK_DIR/manifest.json"
printf 'sentinel-v1-db\n' > "$ROLLBACK_DIR/diskyard.db"
printf '{"shareRoots":["/srv"]}\n' > /etc/diskyard/agent.json
printf '# sentinel samba include\n' > /etc/samba/diskyard.conf
chown -R _diskyard:_diskyard /var/lib/diskyard

assert_preserved() {
  local phase="$1"
  test -d /var/lib/diskyard
  test "$(cat /var/lib/diskyard/diskyard.db)" = "sentinel-db-v2"
  test "$(cat /var/lib/diskyard/master.key)" = "sentinel-master-key"
  test "$(cat "$ROLLBACK_DIR/manifest.json")" = '{"version":1,"sentinel":"rollback"}'
  test "$(cat "$ROLLBACK_DIR/diskyard.db")" = "sentinel-v1-db"
  test "$(cat /etc/diskyard/agent.json)" = '{"shareRoots":["/srv"]}'
  test "$(cat /etc/samba/diskyard.conf)" = '# sentinel samba include'
  echo "✓ State, rollback archive, and config preserved after ${phase}"
}

# 1. Remove package
dpkg -r diskyard >/dev/null
test ! -e /usr/local/bin/diskyard
test ! -e /usr/local/bin/diskyardd
assert_preserved "dpkg -r"

# 2. Purge already-removed package
dpkg --purge diskyard >/dev/null
assert_preserved "dpkg --purge (after remove)"

# 3. Reinstall and purge directly from installed state
dpkg --force-depends -i "$DEB" >/dev/null
test -x /usr/local/bin/diskyard
dpkg --purge diskyard >/dev/null
test ! -e /usr/local/bin/diskyard
test ! -e /usr/local/bin/diskyardd
assert_preserved "dpkg --purge (direct)"

echo "✓ Package removal and purge regression test passed"
EOF
