#!/bin/sh
# Runs the integration tests against real Samba on each supported distribution:
# the generated files, share accounts, a Time Machine share served by real
# smbd and announced through Avahi, and the OAuth flow for MCP clients over
# a real listener ending in a share made through MCP that testparm accepts.
# The test binary is built once, statically, and copied into a throwaway
# container per distribution, where it runs as root so it may create accounts.
set -eu
cd "$(dirname "$0")/.."
mkdir -p .dev/gocache

docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache \
	-e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$PWD":/src -w /src golang:1-bookworm \
	go test -c -tags integration -o .dev/integration.test ./test

# Besides Samba: smbclient, Avahi and D-Bus for the Time Machine test, which
# signs in to a share and reads what Samba announces. Ubuntu 24.04 keeps
# fruit.so and streams_xattr.so in samba-vfs-modules (a Recommends, which
# --no-install-recommends leaves out); Debian 13 ships them in samba itself.
apt_pkgs='samba smbclient avahi-daemon avahi-utils dbus'
apt_install() { echo "apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends $apt_pkgs $1 >/dev/null"; }
pacman_install='pacman -Sy --noconfirm --needed samba smbclient avahi dbus >/dev/null'
# No systemd in the container: a private system bus and avahi-daemon are
# started by hand, as root.
daemons='mkdir -p /run/dbus && dbus-daemon --system --fork && avahi-daemon -D --no-drop-root --no-rlimits'

for image in debian:trixie ubuntu:24.04 archlinux; do
	case "$image" in
	archlinux) install=$pacman_install ;;
	ubuntu:*) install=$(apt_install samba-vfs-modules) ;;
	*) install=$(apt_install "") ;;
	esac
	echo "=== $image"
	docker run --rm -e DISKYARD_INTEGRATION_ACCOUNTS=1 \
		-v "$PWD/.dev/integration.test:/usr/local/bin/integration.test:ro" "$image" \
		sh -c "$install && $daemons && testparm --version && integration.test -test.v"
done
echo "=== all distributions passed"
