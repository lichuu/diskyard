#!/usr/bin/env bash
# Disposable Debian clean-install verification for a built amd64 .deb package.
# Installs the actual package via apt-get (resolving Depends: samba), verifies
# Debian package metadata/conffiles, and runs shared installed-runtime
# verification.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${DEB_TEST_IMAGE:-debian:bookworm}"
DEB_PATH="${1:-$ROOT/dist/diskyard_$("$ROOT/packaging/version.sh" --deb)_amd64.deb}"

if [[ ! -f "$DEB_PATH" ]]; then
  echo "error: Debian package not found: $DEB_PATH" >&2
  exit 1
fi

DEB_ABS="$(cd "$(dirname "$DEB_PATH")" && pwd)/$(basename "$DEB_PATH")"

docker run --rm -i \
  -v "$DEB_ABS:/opt/pkg/diskyard.deb:ro" \
  -v "$ROOT/test/clean_install_verify.sh:/opt/test/clean_install_verify.sh:ro" \
  "$IMAGE" bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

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

for f in diskyard.env agent.json; do
  grep -qx "/etc/diskyard/$f" /var/lib/dpkg/info/diskyard.conffiles || fail "/etc/diskyard/$f missing from conffiles"
done
echo "✓ Clean apt-get install succeeded with dependencies and conffiles"

# 3. Shared installed runtime verification
bash /opt/test/clean_install_verify.sh \
  --unit-dir /lib/systemd/system \
  --pkg-format deb \
  --pkg-version "$PKG_VER"

echo "✓ Clean-install Debian package verification passed"
EOF
