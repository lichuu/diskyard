#!/bin/sh
# Run by build.sh inside a debian:12 container, as the invoking user: makes
# the tarball and the .deb for each architecture from the binaries in
# dist/build/<arch>/. Every file in them is owned by root and dated
# SOURCE_DATE_EPOCH.
set -eu
version=$1
epoch=${SOURCE_DATE_EPOCH:-0}
# Debian sorts "~" before anything, so 1.2.0~rc1 comes before 1.2.0.
debversion=$(printf '%s' "$version" | tr - '~')
units="diskyard.service diskyard-smart.service diskyard-maintenance@.service diskyard-volume@.service diskyard-remote@.service
diskyard-snapshot@.service diskyard-restore@.service diskyard-backup@.service diskyard-backup-verify@.service
diskyard-backup-ssh@.service diskyard-backup-restore@.service diskyard-mirror@.service diskyard-replicate@.service"

for arch in amd64 arm64; do
	# The tarball: a directory named like the file, for the from-source
	# layout (/usr/local/bin), units unchanged.
	name="diskyard_${version}_linux_${arch}"
	top="dist/build/$name"
	mkdir -p "$top/systemd" "$top/examples"
	install -m 0755 "dist/build/$arch/diskyard" "$top/diskyard"
	for u in $units; do install -m 0644 "packaging/$u" "$top/systemd/$u"; done
	install -m 0644 packaging/config*.example.json "$top/examples/"
	install -m 0644 README.md LICENSE "$top/"
	install -m 0644 packaging/release/INSTALL "$top/INSTALL"
	tar -C dist/build --sort=name --mtime="@$epoch" --owner=0 --group=0 --numeric-owner \
		-cf - "$name" | gzip -9n >"dist/$name.tar.gz"

	# The .deb: the same files in the places Debian keeps them, the units
	# rewritten to run /usr/bin/diskyard.
	root="dist/build/deb-$arch"
	mkdir -p "$root/DEBIAN" "$root/usr/bin" "$root/usr/lib/systemd/system" "$root/usr/share/doc/diskyard"
	install -m 0755 "$top/diskyard" "$root/usr/bin/diskyard"
	for u in $units; do
		sed 's|/usr/local/bin/diskyard|/usr/bin/diskyard|g' "$top/systemd/$u" >"$root/usr/lib/systemd/system/$u"
		chmod 0644 "$root/usr/lib/systemd/system/$u"
	done
	install -m 0644 "$top"/examples/* "$top/README.md" "$top/INSTALL" "$root/usr/share/doc/diskyard/"
	install -m 0644 packaging/deb/copyright "$root/usr/share/doc/diskyard/copyright"
	for s in postinst prerm postrm; do install -m 0755 "packaging/deb/$s" "$root/DEBIAN/$s"; done
	size=$(du -sk --exclude=DEBIAN "$root" | cut -f1)
	sed -e "s/@VERSION@/$debversion/" -e "s/@ARCH@/$arch/" -e "s/@SIZE@/$size/" \
		packaging/deb/control >"$root/DEBIAN/control"
	find "$root" -exec touch -h -d "@$epoch" {} +
	dpkg-deb --root-owner-group -Zxz --build "$root" "dist/diskyard_${debversion}_${arch}.deb" >/dev/null
	dpkg-deb --info "dist/diskyard_${debversion}_${arch}.deb" | sed -n 's/^ \(Package\|Version\|Architecture\|Depends\|Recommends\):/  \1:/p'
done
ls -l dist
