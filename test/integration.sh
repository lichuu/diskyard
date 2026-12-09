#!/bin/sh
# Runs the integration tests against real Samba on each supported distribution:
# the generated files, share accounts, and the OAuth flow for MCP clients over
# a real listener ending in a share made through MCP that testparm accepts,
# and a restore from a snapshot with the distribution's own cp (Btrfs itself:
# test/restore-btrfs.sh). The test binary is built once, statically, and copied into a throwaway
# container per distribution, where it runs as root so it may create accounts.
set -eu
cd "$(dirname "$0")/.."
mkdir -p .dev/gocache

docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache \
	-e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$PWD":/src -w /src golang:1-bookworm \
	go test -c -tags integration -o .dev/integration.test ./test

apt_install='apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends samba >/dev/null'
pacman_install='pacman -Sy --noconfirm --needed samba >/dev/null'

for image in debian:trixie ubuntu:24.04 archlinux; do
	case "$image" in
	archlinux) install=$pacman_install ;;
	*) install=$apt_install ;;
	esac
	echo "=== $image"
	docker run --rm -e DISKYARD_INTEGRATION_ACCOUNTS=1 \
		-v "$PWD/.dev/integration.test:/usr/local/bin/integration.test:ro" "$image" \
		sh -c "$install && testparm --version && integration.test -test.v"
done
echo "=== all distributions passed"
