#!/usr/bin/env bash
# Exercise both install hooks without network, real services or host state.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
for image in debian:bookworm archlinux:latest; do
  docker run --network none --rm -i -v "$root/packaging:/pkg:ro" "$image" bash -eu <<'TEST'
if [[ -f /etc/debian_version ]]; then
  post_install() { sh /pkg/deb/postinst configure; }
else
  source /pkg/arch/diskyard.install
fi
mkdir -m 755 /tmp/unrelated
ln -s /tmp/unrelated /var/lib/diskyard
if post_install; then
  echo "Accepted symlinked state directory" >&2
  exit 1
fi
test "$(stat -c '%u:%g %a' /tmp/unrelated)" = '0:0 755'
unlink /var/lib/diskyard
post_install
touch /var/lib/diskyard/sentinel
post_install
test -f /var/lib/diskyard/sentinel
test "$(stat -c '%U:%G %a' /var/lib/diskyard)" = '_diskyard:_diskyard 700'
TEST
done
