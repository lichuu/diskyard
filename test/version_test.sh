#!/usr/bin/env bash
# packaging/version.sh: which version a build gets, its Debian and Arch
# forms, and that Debian sorts them in release order.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
V="$ROOT/packaging/version.sh"
base="$(tr -d '[:space:]' <"$ROOT/VERSION")"
fail() { echo "FAIL: $*" >&2; exit 1; }
eq() { [[ "$1" == "$2" ]] || fail "$3: got '$1', want '$2'"; }

if ! git -C "$ROOT" describe --tags --exact-match --match 'v[0-9]*' HEAD >/dev/null 2>&1; then
  eq "$(RELEASE_TAG= "$V")" "${base}-dev" "untagged checkout"
fi
eq "$(RELEASE_TAG="v${base}" "$V")" "$base" "release tag"
eq "$(RELEASE_TAG="v${base}-rc.1" "$V")" "${base}-rc.1" "pre-release tag"
eq "$(RELEASE_TAG="v${base}-rc.1" "$V" --deb)" "${base}~rc.1" "pre-release tag, Debian"
for bad in "v9.9.9" "${base}" "v${base}-dev" "v${base}.1" "v${base}-"; do
  if RELEASE_TAG="$bad" "$V" >/dev/null 2>&1; then fail "tag '$bad' was accepted"; fi
done
eq "$("$V" --deb 2.0.0)" "2.0.0" "Debian, release"
eq "$("$V" --deb 2.0.0-rc.1)" "2.0.0~rc.1" "Debian, pre-release"
eq "$("$V" --deb 2.0.0-dev)" "2.0.0~dev" "Debian, development"
eq "$("$V" --arch 2.0.0-rc.1)" "2.0.0rc.1" "Arch, pre-release"
eq "$("$V" --arch 2.0.0)" "2.0.0" "Arch, release"
[[ -n "$("$V" --previous)" ]] || fail "--previous is empty"
echo "✓ packaging/version.sh maps tags and versions"

# Debian must install them in this order, each an upgrade of the one before.
docker run --rm "${DEB_TEST_IMAGE:-debian:bookworm}" sh -euc '
  set -- 2.0.0~dev 2.0.0~rc.1 2.0.0~rc.2 2.0.0 2.0.1~dev 2.0.1
  prev=$1; shift
  for v in "$@"; do
    dpkg --compare-versions "$prev" lt "$v" || { echo "FAIL: dpkg sorts $prev after $v" >&2; exit 1; }
    prev=$v
  done
'
echo "✓ Debian sorts development, pre-release and release versions in order"
