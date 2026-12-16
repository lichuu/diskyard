#!/usr/bin/env bash
# Build everything a release publishes into dist/release:
#
#   diskyard_<version>_amd64.deb, diskyard_<version>_arm64.deb
#   diskyard_<version>_linux_amd64.tar.gz, diskyard_<version>_linux_arm64.tar.gz
#   diskyard-<arch version>-x86_64.pkg.tar.zst
#   SHA256SUMS
#
# and beside it dist/release-notes.md (the CHANGELOG.md section of the
# version) and dist/release.env (VERSION, DEB_VERSION, PRERELEASE).
#
#   RELEASE_TAG=v2.0.0 packaging/release.sh   a release
#   packaging/release.sh                      the version of this checkout
#
# The UI must be built already (make ui). Go builds run in Docker as the
# Makefile does; the Arch package in an Arch container.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"
VERSION="$(packaging/version.sh)"
DEB_VERSION="$(packaging/version.sh --deb "$VERSION")"
PRERELEASE=false
[[ "$VERSION" == *-* ]] && PRERELEASE=true
OUT="$ROOT/dist/release"
WORK="$ROOT/.dev/release"

# changelog_section VERSION: the CHANGELOG.md section headed "## VERSION",
# or for a pre-release without its own section, the one of its release.
changelog_section() {
  local v
  for v in "$1" "${1%%-*}"; do
    if grep -qx "## ${v}\( .*\)\?" CHANGELOG.md; then
      awk -v h="## ${v}" '
        $0 == h || index($0, h " ") == 1 { on = 1; next }
        on && /^## / { exit }
        on { print }
      ' CHANGELOG.md | sed -e '/./,$!d'
      return
    fi
  done
  echo "error: CHANGELOG.md has no section '## $1' or '## ${1%%-*}'" >&2
  return 1
}

if [[ ! -f internal/web/static/index.html ]]; then
  echo "error: build the UI first (make ui)" >&2
  exit 1
fi
NOTES="$(changelog_section "$VERSION")"

echo "== Diskyard $VERSION (Debian $DEB_VERSION, pre-release: $PRERELEASE)" >&2
rm -rf "$OUT" "$WORK"
mkdir -p "$OUT" "$WORK"
export SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct 2>/dev/null || date +%s)}"

for arch in amd64 arm64; do
  make --no-print-directory build ARCH="$arch" VERSION="$VERSION" >&2
  bin="$WORK/bin-$arch"
  mkdir -p "$bin"
  cp bin/diskyard bin/diskyardd "$bin/"

  make --no-print-directory deb ARCH="$arch" VERSION="$VERSION" BIN_DIR="${bin#"$ROOT"/}" OUT_DIR="${OUT#"$ROOT"/}" >&2
  # GitHub turns the ~ of a pre-release's Debian version into a dot, and the
  # download would no longer match its line in SHA256SUMS.
  if [[ "$DEB_VERSION" != "$VERSION" ]]; then
    mv "$OUT/diskyard_${DEB_VERSION}_${arch}.deb" "$OUT/diskyard_${VERSION}_${arch}.deb"
  fi

  name="diskyard_${VERSION}_linux_${arch}"
  stage="$WORK/$name"
  mkdir -p "$stage/systemd" "$stage/etc"
  cp "$bin/diskyard" "$bin/diskyardd" LICENSE README.md CHANGELOG.md "$stage/"
  cp packaging/diskyardd.service packaging/diskyard-web.service "$stage/systemd/"
  cp packaging/diskyard.env packaging/agent.json "$stage/etc/"
  tar -C "$WORK" --sort=name --owner=0 --group=0 --numeric-owner \
    --mtime="@$SOURCE_DATE_EPOCH" -cf - "$name" | gzip -n -9 >"$OUT/$name.tar.gz"
done

bash packaging/arch/build.sh --version "$VERSION" --bin-dir "$WORK/bin-amd64" --out-dir "$OUT" >&2

(cd "$OUT" && sha256sum -- * >"$WORK/SHA256SUMS" && mv "$WORK/SHA256SUMS" SHA256SUMS)
printf '%s\n' "$NOTES" >"$ROOT/dist/release-notes.md"
printf 'VERSION=%s\nDEB_VERSION=%s\nPRERELEASE=%s\n' "$VERSION" "$DEB_VERSION" "$PRERELEASE" >"$ROOT/dist/release.env"

echo "== dist/release" >&2
(cd "$OUT" && ls -l) >&2
