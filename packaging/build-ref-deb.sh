#!/usr/bin/env bash
# Build the amd64 Debian package of an earlier commit or tag, with that
# commit's own Makefile, to upgrade from in test/deb_upgrade.sh.
#
#   packaging/build-ref-deb.sh REF OUT_DIR   prints the path of the .deb
#
# The build is kept in .dev/ref-build/<commit> and reused.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
if [[ $# -ne 2 ]]; then
  echo "usage: $0 REF OUT_DIR" >&2
  exit 2
fi
REF="$1"
OUT_DIR="$2"
SHA="$(git -C "$ROOT" rev-parse --verify "${REF}^{commit}")"
WORK="$ROOT/.dev/ref-build/$SHA"

shopt -s nullglob
debs=("$WORK"/dist/diskyard_*_amd64.deb)
if [[ ${#debs[@]} -ne 1 ]]; then
  rm -rf "$WORK"
  mkdir -p "$WORK/.dev"
  git -C "$ROOT" archive "$SHA" | tar -x -C "$WORK"
  # Start from this checkout's Go caches instead of downloading again.
  for c in gomodcache gocache; do
    [[ -d "$ROOT/.dev/$c" ]] && cp -al "$ROOT/.dev/$c" "$WORK/.dev/$c"
  done
  # A tag builds as the release it names; a commit as its Makefile says.
  args=()
  if [[ "$REF" =~ ^v[0-9] ]]; then
    args+=("VERSION=${REF#v}")
  fi
  make -C "$WORK" package "${args[@]}" >&2
  debs=("$WORK"/dist/diskyard_*_amd64.deb)
  if [[ ${#debs[@]} -ne 1 ]]; then
    echo "error: building $REF gave ${#debs[@]} amd64 packages" >&2
    exit 1
  fi
fi
mkdir -p "$OUT_DIR"
cp "${debs[0]}" "$OUT_DIR/"
echo "$OUT_DIR/$(basename "${debs[0]}")"
