#!/bin/sh
# Builds the release files into dist/, using nothing but Docker:
#
#   packaging/release/build.sh 1.2.3        (what "make package VERSION=1.2.3" runs)
#
#   diskyard_<version>_linux_<arch>.tar.gz   amd64 and arm64: the static binary,
#                                            the units, the example configs,
#                                            README.md, LICENSE and INSTALL
#   diskyard_<version>_<arch>.deb            Debian 12+, Ubuntu 24.04+, Proxmox VE
#   diskyard-<version>-1-<arch>.pkg.tar.zst  Arch Linux (x86_64 and aarch64)
#   SHA256SUMS                               over all of the above
#
# The units in packaging/ run /usr/local/bin/diskyard, where the from-source
# install and the tarball put it. The packages install /usr/bin/diskyard and
# rewrite ExecStart as they are built (packaging/release/assemble.sh and
# packaging/arch/PKGBUILD); the units in the repository are never changed.
set -eu
cd "$(dirname "$0")/../.."
version=${1:-}
# x.y.z, optionally with a pre-release such as 1.2.0-rc1. "dev" is refused:
# a release must say which one it is.
if ! printf '%s\n' "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$'; then
	echo "package: VERSION must look like 1.2.3 or 1.2.3-rc1, got \"$version\"; run: make package VERSION=1.2.3" >&2
	exit 2
fi
uid=$(id -u)
gid=$(id -g)
go_image=${IMAGE:-golang:1-bookworm}
# One timestamp for every file in every archive: the last commit's, so two
# builds of the same commit give the same tarballs.
epoch=$(git log -1 --format=%ct 2>/dev/null || echo 0)

rm -rf dist
mkdir -p dist/build .dev/gocache .dev/gomodcache

echo "=== binaries"
for arch in amd64 arm64; do
	docker run --rm --user "$uid:$gid" -e HOME=/tmp \
		-e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
		-e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH="$arch" \
		-v "$PWD":/src -w /src "$go_image" \
		go build -trimpath -ldflags "-s -w -X main.version=$version" -o "dist/build/$arch/diskyard" ./cmd/diskyard
done

echo "=== tarballs and .deb"
docker run --rm --user "$uid:$gid" -e SOURCE_DATE_EPOCH="$epoch" \
	-v "$PWD":/src -w /src debian:12 sh packaging/release/assemble.sh "$version"

echo "=== Arch packages"
docker run --rm -e SOURCE_DATE_EPOCH="$epoch" -e HOST_UID="$uid" -e HOST_GID="$gid" \
	-v "$PWD":/src -w /src archlinux:latest sh packaging/release/arch.sh "$version"

echo "=== SHA256SUMS"
docker run --rm --user "$uid:$gid" -v "$PWD":/src -w /src/dist debian:12 \
	sh -c 'rm -rf build && sha256sum -- *.tar.gz *.deb *.pkg.tar.zst > SHA256SUMS && cat SHA256SUMS'
