#!/bin/sh
# Run by build.sh inside an archlinux container, as root: builds the Arch
# package for x86_64 and aarch64 from the tarballs in dist/ with makepkg,
# as a user with the invoking user's id so dist/ stays theirs.
set -eu
version=$1
# pacman's version order puts 1.2.0rc1 before 1.2.0, as Debian's "~" does.
pkgver=$(printf '%s' "$version" | tr -d -)
pacman -Sy --noconfirm --needed fakeroot >/dev/null
groupadd -o -g "$HOST_GID" builder 2>/dev/null || true
useradd -o -u "$HOST_UID" -g "$HOST_GID" -M -d /tmp builder

work=/tmp/arch
mkdir -p "$work"
cp packaging/arch/PKGBUILD packaging/arch/diskyard.install "$work/"
for a in amd64 arm64; do
	cp "dist/diskyard_${version}_linux_$a.tar.gz" "$work/"
done
sum() { sha256sum "$work/diskyard_${version}_linux_$1.tar.gz" | cut -d' ' -f1; }
sed -i -e "s/^pkgver=.*/pkgver=$pkgver/" -e "s/^_version=.*/_version=$version/" \
	-e "s/^sha256sums_x86_64=.*/sha256sums_x86_64=('$(sum amd64)')/" \
	-e "s/^sha256sums_aarch64=.*/sha256sums_aarch64=('$(sum arm64)')/" "$work/PKGBUILD"
chown -R builder "$work"

for carch in x86_64 aarch64; do
	# makepkg takes the architecture from its config; a copy says which.
	sed "s/^CARCH=.*/CARCH=\"$carch\"/" /etc/makepkg.conf >"$work/makepkg-$carch.conf"
	(cd "$work" && runuser -u builder -- env PKGDEST=/src/dist BUILDDIR="$work/build-$carch" PACKAGER="diskyard release build" \
		makepkg --config "$work/makepkg-$carch.conf" --nodeps --clean --cleanbuild --force --noconfirm >/dev/null)
done
ls -l /src/dist/*.pkg.tar.zst
