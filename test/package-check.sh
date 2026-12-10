#!/bin/sh
# Run by test/packages.sh inside a fresh container, as root, with the
# release files at /dist. Prints one line per check and exits non-zero on
# any FAIL.
set -u
version=$1
fails=0
ok() { echo "  ok    $1"; }
bad() { echo "  FAIL  $1"; fails=$((fails + 1)); }
check() { # check "name" command...
	name=$1; shift
	if "$@" >/tmp/check.out 2>&1; then ok "$name"; else bad "$name"; sed 's/^/        /' /tmp/check.out | tail -15; fi
}
units="diskyard.service diskyard-smart.service diskyard-maintenance@.service diskyard-volume@.service diskyard-remote@.service
diskyard-snapshot@.service diskyard-restore@.service diskyard-backup@.service diskyard-backup-verify@.service
diskyard-backup-ssh@.service diskyard-backup-restore@.service diskyard-mirror@.service diskyard-replicate@.service"

# Every file on the system but the package managers' own books, caches,
# logs and the pseudo file systems.
snapshot() {
	find / -xdev \( -path /proc -o -path /sys -o -path /dev -o -path /run -o -path /tmp \
		-o -path /var/cache -o -path /var/log -o -path /var/lib/apt -o -path /var/lib/dpkg \
		-o -path /var/lib/pacman -o -path /var/lib/systemd -o -path /dist -o -path /package-check.sh \
		-o -path /etc/ld.so.cache -o -path /root \) -prune -o -print | sort
}

. /etc/os-release
echo "  $PRETTY_NAME"
check "SHA256SUMS matches every file" sh -c 'cd /dist && sha256sum -c --quiet SHA256SUMS'

case "$ID" in
debian | ubuntu)
	export DEBIAN_FRONTEND=noninteractive
	debversion=$(printf '%s' "$version" | tr - '~')
	pkg=/dist/diskyard_${debversion}_amd64.deb
	# The dependencies and recommendations first, so that what the package
	# itself adds and leaves behind is all the snapshots differ by.
	apt-get update -qq >/dev/null
	apt-get install -y -qq --no-install-recommends samba nfs-kernel-server smartmontools samba-vfs-modules systemd >/dev/null 2>&1 ||
		{ echo "  could not install the dependencies"; exit 1; }
	check "the arm64 .deb is for arm64" sh -c "dpkg-deb -f /dist/diskyard_${debversion}_arm64.deb Architecture | grep -qx arm64"
	install() { apt-get install -y -qq --no-install-recommends "$pkg"; }
	files="dpkg -L diskyard"
	remove() { apt-get remove -y -qq diskyard && apt-get purge -y -qq diskyard; }
	;;
arch)
	pkgver=$(printf '%s' "$version" | tr -d -)
	pkg=/dist/diskyard-${pkgver}-1-x86_64.pkg.tar.zst
	pacman -Sy --noconfirm --needed samba nfs-utils smartmontools systemd >/dev/null 2>&1 ||
		{ echo "  could not install the dependencies"; exit 1; }
	check "the aarch64 package is for aarch64" sh -c "pacman -Qip /dist/diskyard-${pkgver}-1-aarch64.pkg.tar.zst 2>/dev/null | grep -q '^Architecture *: aarch64'"
	install() { pacman -U --noconfirm "$pkg"; }
	files="pacman -Qlq diskyard"
	remove() { pacman -R --noconfirm diskyard; }
	;;
*)
	echo "  unknown distribution $ID"
	exit 1
	;;
esac

snapshot >/tmp/before
check "the package installs" install
snapshot >/tmp/installed
check "the file list sees what the package installed" grep -qx /usr/lib/systemd/system/diskyard.service /tmp/installed
check "diskyard is /usr/bin/diskyard" sh -c '[ -x /usr/bin/diskyard ] && [ /usr/bin/diskyard -ef "$(command -v diskyard)" ]'
check "diskyard version prints $version" sh -c "[ \"\$(diskyard version)\" = '$version' ]"
for u in $units; do
	check "$u is in /usr/lib/systemd/system" grep -q '^ExecStart=/usr/bin/diskyard ' "/usr/lib/systemd/system/$u"
done
check "no unit names /usr/local/bin" sh -c '! grep -l /usr/local/bin /usr/lib/systemd/system/diskyard*'
# Without systemd running, ask where it would look.
check "systemd looks where the units are" sh -c 'for d in $(systemd-analyze unit-paths); do [ -e "$d/diskyard.service" ] && exit 0; done; exit 1'
check "diskyard.service is not enabled" sh -c '[ "$(systemctl is-enabled diskyard.service 2>/dev/null)" = disabled ]'
check "no config was written" test ! -e /etc/diskyard/config.json
# From the package's list: the Ubuntu and Arch images skip installing docs.
check "the examples are in /usr/share/doc/diskyard" sh -c "$files | grep -qx /usr/share/doc/diskyard/config.example.json"
if command -v systemd-analyze >/dev/null; then
	# Templates are verified as an instance. verify exits 0 on a line it
	# ignores ("Failed to parse ..."), so any output at all is a failure.
	check "systemd-analyze verify accepts the units, silently" sh -c 'out=$(systemd-analyze verify \
		diskyard.service diskyard-smart.service diskyard-maintenance@zfs-scrub-tank.service \
		diskyard-volume@a.service diskyard-remote@a.service diskyard-snapshot@a.service diskyard-backup@a.service \
		diskyard-backup-verify@a.service diskyard-backup-ssh@a.service diskyard-backup-restore@a.service \
		diskyard-mirror@a.service diskyard-replicate@a.service 2>&1); printf "%s\n" "$out"; [ -z "$out" ]'
else
	echo "  skip  systemd-analyze is not installed"
fi
check "diskyard passwd writes the config" sh -c 'printf "a long admin password\n" | diskyard passwd && test -s /etc/diskyard/config.json'

check "the package is removed" remove
check "diskyard is gone" sh -c '! command -v diskyard'
snapshot >/tmp/after
# What stays, as docs/install.md says: /etc/diskyard and /var/lib/diskyard.
comm -3 /tmp/before /tmp/after | tr -d '\t' | grep -Ev '^/etc/diskyard(/|$)|^/var/lib/diskyard(/|$)' >/tmp/left || true
check "nothing left behind but /etc/diskyard and /var/lib/diskyard" test ! -s /tmp/left
[ -s /tmp/left ] && sed 's/^/        /' /tmp/left | head -20
check "the config stays" test -s /etc/diskyard/config.json
echo "  left, as documented: $(comm -13 /tmp/before /tmp/after | tr '\n' ' ')"

[ "$fails" -eq 0 ]
