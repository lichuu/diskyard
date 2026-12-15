#!/usr/bin/env bash
# Runs backup.watch jobs against real restic, Borg, Kopia and Proxmox Backup
# Server repositories made for the run, in a throwaway unprivileged Debian
# container: once with the versions Debian stable ships (Kopia and the
# Proxmox client are not in Debian: an older Kopia release and Proxmox's
# client), once with the latest upstream releases. Each round runs in a
# different time zone, far from UTC. Proxmox Backup Server runs in the same
# container from Proxmox's public no-subscription repository. See
# internal/jobs/watch_realtools_test.go.
#
# Last passed with: restic 0.18.0 (Debian) and 0.20.0, Borg 1.4.0 (Debian)
# and 1.4.5, Kopia 0.22.3 and 0.23.1, Proxmox Backup Server and client
# 4.2.15. Each run prints the versions it used.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/backup-watch-realtools.test ./internal/jobs

# The Proxmox Backup Server daemons insist on a tmpfs here; uid 34 is backup.
docker run --rm -i --name "diskyard-watch-$$" --tmpfs /run/proxmox-backup:uid=34,gid=34,mode=755 \
  -v "$ROOT/bin/backup-watch-realtools.test:/opt/watch.test:ro" debian:trixie bash -euo pipefail <<'IN'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq restic borgbackup openssh-client tzdata curl ca-certificates bzip2 >/dev/null 2>&1

# Pinned downloads: name, sha256, URL.
fetch() {
  curl -fsSL -o "/opt/dl/$1" "$3"
  echo "$2  /opt/dl/$1" | sha256sum -c --quiet
}
mkdir -p /opt/dl /opt/debian /opt/upstream
fetch proxmox-archive-keyring-trixie.gpg 136673be77aba35dcce385b28737689ad64fd785a797e57897589aed08db6e45 \
  https://enterprise.proxmox.com/debian/proxmox-archive-keyring-trixie.gpg
fetch restic.bz2 0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7 \
  https://github.com/restic/restic/releases/download/v0.20.0/restic_0.20.0_linux_amd64.bz2
fetch borg c8457f70660064d0f45b38283ab4cc65b342970012013201d3aec713a75898fb \
  https://github.com/borgbackup/borg/releases/download/1.4.5/borg-linux-glibc231-x86_64
fetch kopia-old.tar.gz d9e906e0813fc73addca7caa91c6ee33641e49e4fabe3462cd221445cc790c2d \
  https://github.com/kopia/kopia/releases/download/v0.22.3/kopia-0.22.3-linux-x64.tar.gz
fetch kopia.tar.gz 416d0f84a3dbb321a8b2d8f0997b1a0a6e915babe79ee76fa6e4d2bd1e1c5178 \
  https://github.com/kopia/kopia/releases/download/v0.23.1/kopia-0.23.1-linux-x64.tar.gz
cp /usr/bin/restic /usr/bin/borg /opt/debian/
tar -xzf /opt/dl/kopia-old.tar.gz -O kopia-0.22.3-linux-x64/kopia >/opt/debian/kopia
bzip2 -dc /opt/dl/restic.bz2 >/opt/upstream/restic
cp /opt/dl/borg /opt/upstream/borg
tar -xzf /opt/dl/kopia.tar.gz -O kopia-0.23.1-linux-x64/kopia >/opt/upstream/kopia
chmod 755 /opt/debian/* /opt/upstream/*

cp /opt/dl/proxmox-archive-keyring-trixie.gpg /usr/share/keyrings/proxmox-archive-keyring.gpg
cat >/etc/apt/sources.list.d/pbs.sources <<EOF
Types: deb
URIs: http://download.proxmox.com/debian/pbs
Suites: trixie
Components: pbs-no-subscription
Signed-By: /usr/share/keyrings/proxmox-archive-keyring.gpg
EOF
apt-get update -qq
apt-get install -y -qq --no-install-recommends proxmox-backup-server proxmox-backup-client >/dev/null 2>&1
dpkg-query -W proxmox-backup-server proxmox-backup-client restic borgbackup

# No systemd here: start the two daemons as their units would.
# proxmox-backup-manager talks to them, so both must answer first.
wait_for() {
  local what=$1
  shift
  for _ in $(seq 300); do "$@" 2>/dev/null && return; sleep 0.2; done
  echo "Proxmox Backup Server: $what did not come up" >&2
  cat /var/log/pbs-*.log >&2
  return 1
}
PBS=/usr/lib/x86_64-linux-gnu/proxmox-backup
$PBS/proxmox-backup-api >/var/log/pbs-api.log 2>&1 &
wait_for 'the API' bash -c 'exec 3<>/dev/tcp/127.0.0.1/82'
setpriv --reuid=backup --regid=backup --init-groups $PBS/proxmox-backup-proxy >/var/log/pbs-proxy.log 2>&1 &
wait_for 'the proxy' bash -c 'exec 3<>/dev/tcp/127.0.0.1/8007'
for ds in debian upstream empty; do
  mkdir -p /pbs/$ds
  chown backup:backup /pbs/$ds
  proxmox-backup-manager datastore create $ds /pbs/$ds >/dev/null
done
DISKYARD_PBS_PASSWORD="pbs-$(head -c 18 /dev/urandom | base64 | tr -dc 'A-Za-z0-9')"
proxmox-backup-manager user create watch@pbs --password "$DISKYARD_PBS_PASSWORD" >/dev/null
for ds in debian upstream empty; do proxmox-backup-manager acl update /datastore/$ds DatastoreBackup --auth-id watch@pbs; done
export DISKYARD_PBS_PASSWORD
export DISKYARD_PBS_FINGERPRINT="$(proxmox-backup-manager cert info | awk '/Fingerprint/{print $NF}')"
export DISKYARD_WATCH_REALTOOLS=1

status=0
for round in "debian Pacific/Kiritimati" "upstream America/Adak"; do
  set -- $round
  for t in restic borg kopia; do install -m 755 "/opt/$1/$t" "/usr/bin/$t"; done
  ln -sf "/usr/share/zoneinfo/$2" /etc/localtime
  # Each round backs up to a datastore of its own.
  export DISKYARD_PBS_REPO="watch@pbs@localhost:$1" DISKYARD_PBS_EMPTY_REPO="watch@pbs@localhost:empty"
  echo "=== $1 tools, time zone $2"
  (cd /tmp && /opt/watch.test -test.v -test.count=1 -test.run TestRealBackupWatch) || status=1
done
exit $status
IN
