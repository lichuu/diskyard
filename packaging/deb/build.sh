#!/usr/bin/env bash
# Build the Diskyard Debian package from already-compiled binaries.
# Used by both `make package` and CI so the exact tested binaries and shipped
# packaging files are assembled in one place.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
VERSION="${VERSION:-2.0.0-dev}"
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
    -e "s/^Version:.*/Version: ${VERSION}/" \
    "$ROOT/packaging/deb/control" > "$STAGE/DEBIAN/control"

install -m 0644 "$ROOT/packaging/deb/conffiles" "$STAGE/DEBIAN/conffiles"
install -m 0755 "$ROOT/packaging/deb/postinst" "$ROOT/packaging/deb/prerm" "$ROOT/packaging/deb/postrm" "$STAGE/DEBIAN/"
install -m 0755 "$BIN_DIR/diskyard" "$BIN_DIR/diskyardd" "$STAGE/usr/local/bin/"
install -m 0644 "$ROOT/packaging/diskyardd.service" "$ROOT/packaging/diskyard-web.service" "$STAGE/lib/systemd/system/"
install -m 0644 "$ROOT/packaging/diskyard.env" "$ROOT/packaging/agent.json" "$STAGE/etc/diskyard/"

OUT_FILE="$OUT_DIR/diskyard_${VERSION}_${ARCH}.deb"
dpkg-deb --root-owner-group --build "$STAGE" "$OUT_FILE"
echo "$OUT_FILE"
