#!/usr/bin/env bash
# Check a Debian package by its contents, for any architecture: control
# fields, the file list, and that both binaries are static ELF files for
# that architecture. Runs in an amd64 Debian container; installs nothing.
#
#   test/deb_contents.sh DEB ARCH VERSION [TGZ]
#
# ARCH is amd64 or arm64, VERSION as the binaries report it. With TGZ, the
# release tarball of the same build must hold the same binaries.
set -euo pipefail

if [[ $# -lt 3 || $# -gt 4 || ! -f "$1" ]]; then
  echo "usage: $0 DEB amd64|arm64 VERSION [TGZ]" >&2
  exit 2
fi
abs() { echo "$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"; }
mounts=(-v "$(abs "$1"):/opt/pkg/diskyard.deb:ro")
[[ $# -eq 4 ]] && mounts+=(-v "$(abs "$4"):/opt/pkg/diskyard.tar.gz:ro" -e TGZ_NAME="$(basename "$4")")

docker run --rm -i -e ARCH="$2" -e VERSION="$3" -e DEB_NAME="$(basename "$1")" \
  "${mounts[@]}" \
  "${DEB_TEST_IMAGE:-debian:bookworm}" bash -euo pipefail <<'EOF'
fail() { echo "FAIL: $*" >&2; exit 1; }
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq && apt-get install -y -qq file >/dev/null
deb=/opt/pkg/diskyard.deb
field() { dpkg-deb -f "$deb" "$1"; }
test "$(field Package)" = diskyard || fail "Package: $(field Package)"
test "$(field Architecture)" = "$ARCH" || fail "Architecture: $(field Architecture), expected $ARCH"
test "$(field Version)" = "${VERSION/-/\~}" || fail "Version: $(field Version), expected ${VERSION/-/\~}"
grep -qw samba <<<"$(field Depends)" || fail "Depends: $(field Depends)"

want="./etc/diskyard/agent.json
./etc/diskyard/diskyard.env
./lib/systemd/system/diskyard-web.service
./lib/systemd/system/diskyardd.service
./usr/local/bin/diskyard
./usr/local/bin/diskyardd"
got="$(dpkg-deb -c "$deb" | awk '$1 !~ /^d/ {print $6}' | sort)"
test "$got" = "$want" || fail "files: $got"
dpkg-deb -c "$deb" | awk '{print $2}' | grep -vqx root/root && fail "files not owned by root: $(dpkg-deb -c "$deb")"

mkdir -p /tmp/x/control
dpkg-deb -x "$deb" /tmp/x
dpkg-deb -e "$deb" /tmp/x/control
test "$(cat /tmp/x/control/conffiles)" = $'/etc/diskyard/diskyard.env\n/etc/diskyard/agent.json' || fail "conffiles: $(cat /tmp/x/control/conffiles)"
case "$ARCH" in
  amd64) machine='x86-64' ;;
  arm64) machine='ARM aarch64' ;;
  *) fail "unknown ARCH $ARCH" ;;
esac
for b in diskyard diskyardd; do
  desc="$(file -b /tmp/x/usr/local/bin/$b)"
  [[ "$desc" == "ELF 64-bit LSB executable, $machine"* && "$desc" == *"statically linked"* ]] || fail "$b: $desc"
  grep -aqF "$VERSION" /tmp/x/usr/local/bin/$b || fail "$b does not hold its version $VERSION"
done
if [[ -f /opt/pkg/diskyard.tar.gz ]]; then
  name="${TGZ_NAME%.tar.gz}"
  files="$(tar -tzf /opt/pkg/diskyard.tar.gz | grep -v '/$' | LC_ALL=C sort)"
  want="$(printf "$name/%s\n" CHANGELOG.md LICENSE README.md diskyard diskyardd etc/agent.json etc/diskyard.env systemd/diskyard-web.service systemd/diskyardd.service | LC_ALL=C sort)"
  test "$files" = "$want" || fail "$TGZ_NAME holds: $files"
  tar --numeric-owner -tvzf /opt/pkg/diskyard.tar.gz | awk '{print $2}' | grep -vqx 0/0 && fail "$TGZ_NAME: files not owned by root"
  mkdir -p /tmp/t && tar -xzf /opt/pkg/diskyard.tar.gz -C /tmp/t
  for b in diskyard diskyardd; do
    cmp -s "/tmp/t/$name/$b" "/tmp/x/usr/local/bin/$b" || fail "$b in $TGZ_NAME differs from the package's"
  done
  echo "✓ $TGZ_NAME: files, and the binaries of the package"
fi
echo "✓ $DEB_NAME: $ARCH control fields, files, conffiles and static $machine binaries"
EOF
