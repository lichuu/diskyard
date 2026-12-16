#!/usr/bin/env bash
# Print the Diskyard version, from the one place it is kept.
#
#   packaging/version.sh            the version of this checkout
#   packaging/version.sh --deb [V]  as a Debian package version
#   packaging/version.sh --arch [V] as an Arch Linux pkgver
#   packaging/version.sh --previous the release before HEAD, to test upgrades from
#
# The VERSION file holds the release being worked towards. A release build
# is made from a tag vVERSION or vVERSION-PRERELEASE (RELEASE_TAG, or the tag
# on HEAD); every other build is VERSION-dev.
#
# Debian sorts '~' before anything, so 2.0.0-rc.1 becomes 2.0.0~rc.1 and
# 2.0.0-dev becomes 2.0.0~dev, both before 2.0.0. Arch Linux sorts a letter
# after the last number before the release, so the hyphen goes: 2.0.0rc.1.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SEMVER='^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z][0-9A-Za-z.]*)?$'

fail() { echo "version.sh: $*" >&2; exit 1; }

checkout_version() {
  local base tag
  base="$(tr -d '[:space:]' <"$ROOT/VERSION")"
  [[ "$base" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "VERSION holds '$base', not MAJOR.MINOR.PATCH"
  tag="${RELEASE_TAG:-}"
  if [[ -z "$tag" ]] && git -C "$ROOT" rev-parse --git-dir >/dev/null 2>&1; then
    tag="$(git -C "$ROOT" describe --tags --exact-match --match 'v[0-9]*' HEAD 2>/dev/null || true)"
  fi
  if [[ -z "$tag" ]]; then
    echo "${base}-dev"
    return
  fi
  local v="${tag#v}"
  [[ "$tag" == v* && "$v" =~ $SEMVER ]] || fail "tag '$tag' is not vMAJOR.MINOR.PATCH[-PRERELEASE]"
  [[ "${v%%-*}" == "$base" ]] || fail "tag '$tag' does not match VERSION ($base)"
  [[ "$v" != *-dev* ]] || fail "tag '$tag': -dev marks development builds"
  echo "$v"
}

# Before the first release, upgrades are tested from the last development
# build before release work began.
FIRST_UPGRADE_FROM=4f8cfd45d5c93c414ea759a051a5dc0aab543b85

form="semver"
case "${1:-}" in
  --previous)
    git -C "$ROOT" describe --tags --abbrev=0 --match 'v[0-9]*' HEAD^ 2>/dev/null || echo "$FIRST_UPGRADE_FROM"
    exit 0
    ;;
  --deb)  form="deb"; shift ;;
  --arch) form="arch"; shift ;;
  -*)     fail "usage: $0 [--deb|--arch] [VERSION] | --previous" ;;
esac
v="${1:-$(checkout_version)}"
[[ "$v" =~ $SEMVER ]] || fail "'$v' is not MAJOR.MINOR.PATCH[-PRERELEASE]"
case "$form" in
  semver) echo "$v" ;;
  deb)    echo "${v/-/\~}" ;;
  arch)   echo "${v//-/}" ;;
esac
