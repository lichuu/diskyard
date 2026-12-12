#!/usr/bin/env bash
# Build the Diskyard x86_64 Arch Linux package from already-compiled binaries
# using packaging/arch/PKGBUILD as a non-root user inside a disposable Arch
# Linux container (no host installation or repo tree writes).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
VERSION="${VERSION:-}"
PKGREL="${PKGREL:-1}"
BIN_DIR="${BIN_DIR:-$ROOT/bin}"
OUT_DIR="${OUT_DIR:-$ROOT/dist}"
IMAGE="${ARCH_BUILD_IMAGE:-archlinux:base-devel}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version) VERSION="$2"; shift 2 ;;
    --pkgrel)  PKGREL="$2"; shift 2 ;;
    --bin-dir) BIN_DIR="$2"; shift 2 ;;
    --out-dir) OUT_DIR="$2"; shift 2 ;;
    --image)   IMAGE="$2"; shift 2 ;;
    *)
      echo "usage: $0 [--version VER] [--pkgrel REL] [--bin-dir DIR] [--out-dir DIR] [--image IMAGE]" >&2
      exit 2
      ;;
  esac
done

for bin in diskyard diskyardd; do
  if [[ ! -x "$BIN_DIR/$bin" ]]; then
    echo "error: expected executable $BIN_DIR/$bin" >&2
    exit 1
  fi
done

if [[ ! "$PKGREL" =~ ^[0-9]+(\.[0-9]+)*$ ]]; then
  echo "error: invalid Arch pkgrel: $PKGREL" >&2
  exit 1
fi

BIN_ABS="$(cd "$BIN_DIR" && pwd)"
mkdir -p "$OUT_DIR"
OUT_ABS="$(cd "$OUT_DIR" && pwd)"

PKG_NAME="$(
  docker run --rm -i \
    -e HOST_UID="$(id -u)" \
    -e HOST_GID="$(id -g)" \
    -e REQ_VERSION="$VERSION" \
    -e REQ_PKGREL="$PKGREL" \
    -v "$ROOT/packaging:/src/packaging:ro" \
    -v "$BIN_ABS:/src/bin:ro" \
    -v "$OUT_ABS:/out" \
    "$IMAGE" bash -euo pipefail <<'EOF'
cli_out="$(/src/bin/diskyard --version)"
bin_ver="${cli_out#diskyard version }"
if [[ "$bin_ver" == "$cli_out" || -z "$bin_ver" ]]; then
  echo "error: unexpected /src/bin/diskyard --version output: $cli_out" >&2
  exit 1
fi

expected_pkgver="${bin_ver//-}"
if [[ -n "$REQ_VERSION" ]]; then
  req_pkgver="${REQ_VERSION//-}"
  if [[ "$req_pkgver" != "$expected_pkgver" ]]; then
    echo "error: requested version ${REQ_VERSION} (Arch pkgver ${req_pkgver}) does not match binary version ${bin_ver} (expected Arch pkgver ${expected_pkgver})" >&2
    exit 1
  fi
  pkgver="$req_pkgver"
else
  pkgver="$expected_pkgver"
fi

if [[ ! "$pkgver" =~ ^[A-Za-z0-9._+]+$ ]]; then
  echo "error: invalid Arch pkgver derived from version: $pkgver" >&2
  exit 1
fi

if [[ "$bin_ver" == *-* ]]; then
  stable_base="${bin_ver%%-*}"
  if [[ "$(vercmp "${pkgver}-${REQ_PKGREL}" "${stable_base}-1")" != "-1" ]]; then
    echo "error: prerelease Arch version ${pkgver}-${REQ_PKGREL} does not sort before ${stable_base}-1" >&2
    exit 1
  fi
fi

useradd -m builder
mkdir -p /tmp/work /tmp/makepkg-build /tmp/pkgdest
cp -a /src/packaging /tmp/work/packaging
ln -s /src/bin /tmp/work/bin
sed -i \
  -e "s/^pkgver=.*/pkgver=${pkgver}/" \
  -e "s/^pkgrel=.*/pkgrel=${REQ_PKGREL}/" \
  /tmp/work/packaging/arch/PKGBUILD
chown -R builder:builder /tmp/work /tmp/makepkg-build /tmp/pkgdest

su -s /bin/bash builder -c '
  set -euo pipefail
  cd /tmp/work/packaging/arch
  BUILDDIR=/tmp/makepkg-build PKGDEST=/tmp/pkgdest makepkg -fc --noconfirm --nodeps >&2
'

shopt -s nullglob
pkgs=(/tmp/pkgdest/diskyard-*-x86_64.pkg.tar.*)
if [[ ${#pkgs[@]} -ne 1 ]]; then
  echo "error: expected 1 x86_64 package, found ${#pkgs[@]}: ${pkgs[*]}" >&2
  exit 1
fi

pkg_base="$(basename "${pkgs[0]}")"
install -m 0644 "${pkgs[0]}" "/out/${pkg_base}"
if [[ "${HOST_UID:-0}" != "0" ]]; then
  chown "${HOST_UID}:${HOST_GID}" "/out/${pkg_base}"
fi
echo "$pkg_base"
EOF
)"

echo "$OUT_DIR/$PKG_NAME"
