#!/usr/bin/env bash
# Test what packaging/release.sh built, before it is published:
# checksums, file names, release notes, the contents of every package and
# tarball, a clean install and an upgrade from FROM_DEB on each supported
# Debian and Ubuntu release, the arm64 package under emulation when Docker
# here runs arm64 images, and the Arch package.
#
#   test/release_artifacts.sh --from FROM_DEB [DIST_DIR]   (default dist)
#
# DEB_TEST_IMAGES overrides the releases tested (space separated).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
FROM_DEB=""
DIST="$ROOT/dist"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --from) FROM_DEB="$2"; shift 2 ;;
    *) DIST="$1"; shift ;;
  esac
done
if [[ ! -f "$FROM_DEB" ]]; then
  echo "usage: $0 --from FROM_DEB [DIST_DIR]" >&2
  exit 2
fi
fail() { echo "FAIL: $*" >&2; exit 1; }
REL="$DIST/release"
# shellcheck disable=SC1091
. "$DIST/release.env"
IMAGES="${DEB_TEST_IMAGES:-debian:bookworm debian:trixie ubuntu:24.04 ubuntu:26.04}"
ARCH_VERSION="$("$ROOT/packaging/version.sh" --arch "$VERSION")"

# 1. The files, their checksums and the notes.
want="SHA256SUMS
diskyard-${ARCH_VERSION}-1-x86_64.pkg.tar.zst
diskyard_${VERSION}_amd64.deb
diskyard_${VERSION}_arm64.deb
diskyard_${VERSION}_linux_amd64.tar.gz
diskyard_${VERSION}_linux_arm64.tar.gz"
got="$(cd "$REL" && ls | LC_ALL=C sort)"
test "$got" = "$(LC_ALL=C sort <<<"$want")" || fail "dist/release holds:
$got
expected:
$want"
! grep -q '[^A-Za-z0-9._-]' <<<"$(ls "$REL")" || fail "GitHub would rename a file: $got"
(cd "$REL" && sha256sum --quiet -c SHA256SUMS) || fail "SHA256SUMS does not match"
test "$(wc -l <"$REL/SHA256SUMS")" -eq 5 || fail "SHA256SUMS does not list every file"
case "$VERSION" in
  *-*) test "$PRERELEASE" = true ;;
  *)   test "$PRERELEASE" = false ;;
esac || fail "PRERELEASE=$PRERELEASE for $VERSION"
[[ -s "$DIST/release-notes.md" && "$(head -c 3 "$DIST/release-notes.md")" != "## " ]] || fail "release notes are empty or start with a heading"
echo "✓ Files, SHA256SUMS and release notes of $VERSION"

# 2. Package and tarball contents, both architectures.
for arch in amd64 arm64; do
  bash "$ROOT/test/deb_contents.sh" "$REL/diskyard_${VERSION}_${arch}.deb" "$arch" "$VERSION" \
    "$REL/diskyard_${VERSION}_linux_${arch}.tar.gz"
done

# 3. Install, upgrade and remove on each supported release (amd64).
NEW_DEB="$REL/diskyard_${VERSION}_amd64.deb"
for image in $IMAGES; do
  DEB_TEST_IMAGE="$image" bash "$ROOT/test/deb_clean_install.sh" "$NEW_DEB"
  DEB_TEST_IMAGE="$image" bash "$ROOT/test/deb_upgrade.sh" "$FROM_DEB" "$NEW_DEB"
done

# 4. The arm64 package installed and run under emulation, when Docker here
#    runs arm64 images (binfmt_misc with qemu-aarch64).
if [[ -e /proc/sys/fs/binfmt_misc/qemu-aarch64 ]] && grep -qx enabled /proc/sys/fs/binfmt_misc/qemu-aarch64; then
  ARM_DEB="$REL/diskyard_${VERSION}_arm64.deb"
  docker run --rm -i --platform linux/arm64 -e VERSION="$VERSION" \
    -v "$ARM_DEB:/opt/pkg/diskyard.deb:ro" "${ARM64_TEST_IMAGE:-arm64v8/debian:bookworm}" bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive
test "$(uname -m)" = aarch64
apt-get update -qq
apt-get install -y -qq /opt/pkg/diskyard.deb >/dev/null
test "$(/usr/local/bin/diskyard --version)" = "diskyard version $VERSION"
/usr/local/bin/diskyard openapi >/tmp/openapi.json && grep -q '"openapi"' /tmp/openapi.json
install -d -m 0750 /run/diskyard
/usr/local/bin/diskyardd --socket /run/diskyard/agent.sock --policy /etc/diskyard/agent.json --state-dir /var/lib/diskyardd >/tmp/d.log 2>&1 &
for _ in $(seq 1 100); do [[ -S /run/diskyard/agent.sock ]] && break; sleep 0.2; done
test -S /run/diskyard/agent.sock || { cat /tmp/d.log; exit 1; }
su -s /bin/sh _diskyard -c '/usr/local/bin/diskyard setup' >/dev/null
test -s /var/lib/diskyard/diskyard.db
echo "✓ arm64 package installed and ran under emulation (aarch64)"
EOF
else
  echo "- arm64 not run: Docker here does not run arm64 images; checked by its contents only"
fi

# 5. The Arch Linux package.
bash "$ROOT/test/arch_clean_install.sh" "$REL/diskyard-${ARCH_VERSION}-1-x86_64.pkg.tar.zst"

echo "✓ Release artifacts of $VERSION passed"
