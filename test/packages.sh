#!/bin/sh
# Proves the packages in dist/ (make package VERSION=x.y.z first): in fresh
# debian:12, ubuntu:24.04 and archlinux containers, installs the package,
# checks it, removes it and checks that nothing is left but what the docs
# say stays. The checks themselves are test/package-check.sh, run inside
# each container as root. Only the x86_64 packages can run here; the arm64
# and aarch64 ones are checked for their contents only.
#
#   make package-test              all three
#   ./test/packages.sh archlinux   one
set -eu
cd "$(dirname "$0")/.."
[ -s dist/SHA256SUMS ] || { echo "no packages in dist/: run make package VERSION=x.y.z first" >&2; exit 1; }
version=$(sed -n 's/.*  diskyard_\(.*\)_linux_amd64\.tar\.gz$/\1/p' dist/SHA256SUMS)
[ -n "$version" ] || { echo "dist/SHA256SUMS names no amd64 tarball" >&2; exit 1; }
[ $# -gt 0 ] || set -- debian:12 ubuntu:24.04 archlinux
failed=""
for image in "$@"; do
	echo "=== $image, diskyard $version"
	if docker run --rm -v "$PWD/dist:/dist:ro" -v "$PWD/test/package-check.sh:/package-check.sh:ro" \
		"$image" sh /package-check.sh "$version"; then
		echo "PASS $image"
	else
		echo "FAIL $image"
		failed="$failed $image"
	fi
done
if [ -n "$failed" ]; then
	echo "=== failed:$failed"
	exit 1
fi
echo "=== all distributions passed"
