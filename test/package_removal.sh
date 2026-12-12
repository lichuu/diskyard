#!/usr/bin/env bash
# Disposable Debian package upgrade/remove/purge regression test.
# Verifies that the settings files the package ships (/etc/diskyard/diskyard.env
# and agent.json) are root-owned conffiles: an upgrade keeps a changed one,
# `dpkg -r` keeps them, `dpkg --purge` removes them (Debian policy), and both
# preserve /var/lib/diskyard (sentinel state, keys, migration rollback
# archives) and configuration the package does not own (V1's config.json).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

docker run --rm -i \
  -v "$ROOT/packaging:/opt/packaging:ro" \
  debian:bookworm bash -euo pipefail <<'EOF'
ARCH="$(dpkg --print-architecture)"
STAGE="/tmp/pkg-stage"
DEB="/tmp/diskyard-test.deb"

# build VERSION: stages the package as `make package` does, as a user that
# is not root (the files are owned by that user until dpkg-deb is told).
build() {
  rm -rf "$STAGE"
  mkdir -p "$STAGE/DEBIAN" "$STAGE/usr/local/bin" "$STAGE/lib/systemd/system" "$STAGE/etc/diskyard"
  sed -e "s/^Architecture:.*/Architecture: ${ARCH}/" -e "s/^Version:.*/Version: $1/" /opt/packaging/deb/control > "$STAGE/DEBIAN/control"
  cp /opt/packaging/deb/conffiles /opt/packaging/deb/postinst /opt/packaging/deb/prerm /opt/packaging/deb/postrm "$STAGE/DEBIAN/"
  chmod 0755 "$STAGE/DEBIAN/postinst" "$STAGE/DEBIAN/prerm" "$STAGE/DEBIAN/postrm"
  printf '#!/bin/sh\nexit 0\n' > "$STAGE/usr/local/bin/diskyard"
  printf '#!/bin/sh\nexit 0\n' > "$STAGE/usr/local/bin/diskyardd"
  chmod 0755 "$STAGE/usr/local/bin/diskyard" "$STAGE/usr/local/bin/diskyardd"
  cp /opt/packaging/diskyardd.service /opt/packaging/diskyard-web.service "$STAGE/lib/systemd/system/"
  install -m 0644 /opt/packaging/diskyard.env /opt/packaging/agent.json "$STAGE/etc/diskyard/"
  chown -R 1000:1000 "$STAGE"
  dpkg-deb --root-owner-group --build "$STAGE" "$DEB" >/dev/null
}

build 2.0.0
# Install package inside disposable container (skip samba dep so no network is needed).
dpkg --force-depends -i "$DEB" >/dev/null </dev/null

test -d /var/lib/diskyard
getent passwd _diskyard >/dev/null
for f in diskyard.env agent.json; do
  test "$(stat -c '%U:%G %a' /etc/diskyard/$f)" = "root:root 644" || { stat /etc/diskyard/$f; exit 1; }
  grep -qx "/etc/diskyard/$f" /var/lib/dpkg/info/diskyard.conffiles
done
test "$(stat -c %U /usr/local/bin/diskyardd)" = root
grep -qx 'DISKYARD_LISTEN=127.0.0.1:8480' /etc/diskyard/diskyard.env
echo "✓ Settings files installed root-owned, as conffiles"

# An upgrade keeps the settings someone changed, without asking.
sed -i 's/^DISKYARD_LISTEN=.*/DISKYARD_LISTEN=0.0.0.0:443/' /etc/diskyard/diskyard.env
build 2.0.1
dpkg --force-depends -i "$DEB" >/dev/null </dev/null
grep -qx 'DISKYARD_LISTEN=0.0.0.0:443' /etc/diskyard/diskyard.env
test "$(dpkg-query -W -f='${Version}' diskyard)" = 2.0.1
echo "✓ Upgrade kept the changed diskyard.env"

# Populate sentinel state, keys, rollback archive, and configuration files.
ROLLBACK_DIR="/var/lib/diskyard/v1-backup-20260101T000000Z"
mkdir -p "$ROLLBACK_DIR" /etc/diskyard /etc/samba

printf 'sentinel-db-v2\n' > /var/lib/diskyard/diskyard.db
printf 'sentinel-master-key\n' > /var/lib/diskyard/master.key
printf '{"version":1,"sentinel":"rollback"}\n' > "$ROLLBACK_DIR/manifest.json"
printf 'sentinel-v1-db\n' > "$ROLLBACK_DIR/diskyard.db"
printf '{"shareRoots":["/srv"]}\n' > /etc/diskyard/agent.json
printf '{"listen":"127.0.0.1:8480"}\n' > /etc/diskyard/config.json
printf '# sentinel samba include\n' > /etc/samba/diskyard.conf
chown -R _diskyard:_diskyard /var/lib/diskyard

assert_preserved() {
  local phase="$1"
  test -d /var/lib/diskyard
  test "$(cat /var/lib/diskyard/diskyard.db)" = "sentinel-db-v2"
  test "$(cat /var/lib/diskyard/master.key)" = "sentinel-master-key"
  test "$(cat "$ROLLBACK_DIR/manifest.json")" = '{"version":1,"sentinel":"rollback"}'
  test "$(cat "$ROLLBACK_DIR/diskyard.db")" = "sentinel-v1-db"
  test "$(cat /etc/diskyard/config.json)" = '{"listen":"127.0.0.1:8480"}'
  test "$(cat /etc/samba/diskyard.conf)" = '# sentinel samba include'
  echo "✓ State, rollback archive, and config preserved after ${phase}"
}

# 1. Remove package
dpkg -r diskyard >/dev/null
test ! -e /usr/local/bin/diskyard
test ! -e /usr/local/bin/diskyardd
assert_preserved "dpkg -r"
test "$(cat /etc/diskyard/agent.json)" = '{"shareRoots":["/srv"]}'
grep -qx 'DISKYARD_LISTEN=0.0.0.0:443' /etc/diskyard/diskyard.env
echo "✓ dpkg -r kept the settings files"

# 2. Purge already-removed package
dpkg --purge diskyard >/dev/null
assert_preserved "dpkg --purge (after remove)"
test ! -e /etc/diskyard/agent.json
test ! -e /etc/diskyard/diskyard.env
echo "✓ dpkg --purge removed the package's settings files"

# 3. Reinstall and purge directly from installed state
dpkg --force-depends -i "$DEB" >/dev/null </dev/null
test -x /usr/local/bin/diskyard
dpkg --purge diskyard >/dev/null
test ! -e /usr/local/bin/diskyard
test ! -e /usr/local/bin/diskyardd
assert_preserved "dpkg --purge (direct)"

echo "✓ Package removal and purge regression test passed"
EOF
