#!/usr/bin/env bash
# Disposable Arch Linux clean-install verification for a built x86_64 package.
# Initializes a disposable pacman keyring (keeping signature checks), installs
# the actual .pkg.tar.* via pacman (resolving depends=(samba)), verifies Arch
# package metadata/backup files, runs shared installed-runtime verification,
# and verifies clean removal preserves /var/lib/diskyard.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${ARCH_TEST_IMAGE:-archlinux:latest}"

if [[ $# -ge 1 ]]; then
  PKG_PATH="$1"
else
  shopt -s nullglob
  matches=("$ROOT"/dist/diskyard-*-x86_64.pkg.tar.*)
  if [[ ${#matches[@]} -ne 1 ]]; then
    echo "error: expected 1 x86_64 Arch package in $ROOT/dist (found ${#matches[@]}); pass path as argument" >&2
    exit 1
  fi
  PKG_PATH="${matches[0]}"
fi

if [[ ! -f "$PKG_PATH" ]]; then
  echo "error: Arch package not found: $PKG_PATH" >&2
  exit 1
fi

PKG_ABS="$(cd "$(dirname "$PKG_PATH")" && pwd)/$(basename "$PKG_PATH")"
PKG_BASE="$(basename "$PKG_ABS")"

docker run --rm -i \
  -e PKG_BASE="$PKG_BASE" \
  -v "$PKG_ABS:/opt/pkg/$PKG_BASE:ro" \
  -v "$ROOT/test/clean_install_verify.sh:/opt/test/clean_install_verify.sh:ro" \
  "$IMAGE" bash -euo pipefail <<'EOF'
PKG_FILE="/opt/pkg/${PKG_BASE}"

fail() {
  echo "FAIL: $*" >&2
  [[ -f /tmp/pacman-keyring.log ]] && { echo "--- /tmp/pacman-keyring.log" >&2; cat /tmp/pacman-keyring.log >&2; }
  exit 1
}

# 1. Inspect package metadata before installation
PKG_INFO="$(pacman -Qip "$PKG_FILE")"
pkg_field() {
  awk -F' : ' -v key="$1" '$1 ~ ("^" key "[[:space:]]*$") {print $2; exit}' <<<"$PKG_INFO"
}
PKG_NAME="$(pkg_field "Name")"
PKG_ARCH="$(pkg_field "Architecture")"
PKG_VER="$(pkg_field "Version")"
PKG_URL="$(pkg_field "URL")"
PKG_DEPS="$(pkg_field "Depends On")"

test "$PKG_NAME" = "diskyard" || fail "unexpected Name: $PKG_NAME"
test "$PKG_ARCH" = "x86_64" || fail "unexpected Architecture: $PKG_ARCH (expected x86_64)"
test -n "$PKG_VER" || fail "empty package Version"
test "$PKG_URL" = "https://github.com/lichuu/diskyard" || fail "unexpected package URL: $PKG_URL"
grep -qw 'samba' <<<"$PKG_DEPS" || fail "expected samba in Depends On, got: $PKG_DEPS"
echo "✓ Package metadata verified (${PKG_NAME} ${PKG_VER} ${PKG_ARCH})"

# 2. Initialize disposable pacman keyring (keeping signature checks) and clean install
{
  pacman-key --init
  pacman-key --populate archlinux
  pacman -Sy --noconfirm archlinux-keyring
} >/tmp/pacman-keyring.log 2>&1 || fail "failed to initialize disposable pacman keyring"
! grep -qi 'no secret key available to sign with' /tmp/pacman-keyring.log \
  || fail "pacman keyring initialization reported missing secret key"

pacman -Syu --noconfirm >/dev/null
pacman -U --noconfirm "$PKG_FILE" >/dev/null
pacman -S --noconfirm --needed curl jq >/dev/null

test "$(pacman -Q diskyard)" = "diskyard ${PKG_VER}" || fail "installed diskyard version mismatch"
pacman -Q samba >/dev/null || fail "samba dependency was not installed"
command -v testparm >/dev/null || fail "samba binary (testparm) was not installed"

BACKUP_INFO="$(pacman -Qii diskyard)"
for f in diskyard.env agent.json; do
  grep -Fq "/etc/diskyard/$f" <<<"$BACKUP_INFO" || fail "/etc/diskyard/$f missing from pacman backup files"
done
echo "✓ Clean pacman install succeeded with dependencies and backup files"

# 3. Shared installed runtime verification
bash /opt/test/clean_install_verify.sh \
  --unit-dir /usr/lib/systemd/system \
  --pkg-format arch \
  --pkg-version "$PKG_VER"

# 4. Clean package removal preserving /var/lib/diskyard
pacman -R --noconfirm diskyard >/dev/null
test ! -e /usr/local/bin/diskyard || fail "diskyard binary left behind after pacman -R"
test ! -e /usr/local/bin/diskyardd || fail "diskyardd binary left behind after pacman -R"
test -f /var/lib/diskyard/diskyard.db || fail "/var/lib/diskyard/diskyard.db not preserved after pacman -R"
echo "✓ Clean-install Arch Linux package verification passed"
EOF
