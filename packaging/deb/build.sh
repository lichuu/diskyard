#!/usr/bin/env bash
# Build the Diskyard Debian package from already-compiled binaries.
# Used by both `make package` and CI so the exact tested binaries and shipped
# packaging files are assembled in one place.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
VERSION="${VERSION:-}"
ARCH="${ARCH:-amd64}"
BIN_DIR="${BIN_DIR:-$ROOT/bin}"
OUT_DIR="${OUT_DIR:-$ROOT/dist}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version) VERSION="$2"; shift 2 ;;
    --arch)    ARCH="$2"; shift 2 ;;
    --bin-dir) BIN_DIR="$2"; shift 2 ;;
    --out-dir) OUT_DIR="$2"; shift 2 ;;
    *)
      echo "usage: $0 [--version VER] [--arch ARCH] [--bin-dir DIR] [--out-dir DIR]" >&2
      exit 2
      ;;
  esac
done

VERSION="${VERSION:-$("$ROOT/packaging/version.sh")}"
DEB_VERSION="$("$ROOT/packaging/version.sh" --deb "$VERSION")"

for bin in diskyard diskyardd; do
  if [[ ! -x "$BIN_DIR/$bin" ]]; then
    echo "error: expected executable $BIN_DIR/$bin" >&2
    exit 1
  fi
done

STAGE="$(mktemp -d "${TMPDIR:-/tmp}/diskyard-deb-stage.XXXXXX")"
trap 'rm -rf "$STAGE"' EXIT

mkdir -p "$STAGE/DEBIAN" "$STAGE/usr/local/bin" "$STAGE/lib/systemd/system" "$STAGE/etc/diskyard" "$OUT_DIR"

sed -e "s/^Architecture:.*/Architecture: ${ARCH}/" \
    -e "s/^Version:.*/Version: ${DEB_VERSION}/" \
    "$ROOT/packaging/deb/control" > "$STAGE/DEBIAN/control"

install -m 0644 "$ROOT/packaging/deb/conffiles" "$STAGE/DEBIAN/conffiles"
install -m 0755 "$ROOT/packaging/deb/postinst" "$ROOT/packaging/deb/prerm" "$ROOT/packaging/deb/postrm" "$STAGE/DEBIAN/"
install -m 0755 "$BIN_DIR/diskyard" "$BIN_DIR/diskyardd" "$STAGE/usr/local/bin/"
install -m 0644 "$ROOT/packaging/diskyardd.service" "$ROOT/packaging/diskyard-web.service" "$STAGE/lib/systemd/system/"
install -m 0644 "$ROOT/packaging/diskyard.env" "$ROOT/packaging/agent.json" "$STAGE/etc/diskyard/"

OUT_FILE="$OUT_DIR/diskyard_${DEB_VERSION}_${ARCH}.deb"
dpkg-deb --root-owner-group --build "$STAGE" "$OUT_FILE"
echo "$OUT_FILE"
