#!/usr/bin/env bash
# Reads one restic repository with both of Diskyard's engines, restic and
# Rustic, and compares snapshots, listings, restored files and checks, also
# of damaged copies, in a throwaway Debian container as root. The
# repository is read from a local folder, through an rclone remote and
# through S3 (rclone serve s3). A rustic.toml with hooks is planted where
# Rustic looks for its profile; none may run. See
# internal/driver/rustic_compare_realtools_test.go.
#
# Then both engines write to one repository in turn, in the same three
# places: backups, exclude patterns, git ignore files (Rustic must store
# what they name, as restic does), retention, pruning, stopped runs and
# restic's locks, with restic checking and restoring after each. See
# internal/driver/rustic_write_realtools_test.go. DISKYARD_TEST=<name> runs
# one test, such as TestRealRepositorySize, which compares what a repository
# is measured at with the files on the disk.
#
# The remote backends (internal/driver/rustic_remotes_realtools_test.go) run
# against throwaway servers: sshd with the right, an unknown and a changed
# host key, rest-server with login and TLS, Azurite, fake-gcs-server and
# OpenStack Swift, on a Docker network of their own with a CA made for the
# run. TestRealRusticCheckFinds compares what the two programs' checks find
# in damaged copies. At the end restic is removed from the container, and
# TestAloneRustic goes through backup, first prune, check, browse, restore,
# watch and measure with Rustic only.
#
# Rustic and rclone are downloaded inside the container only, and checked
# against the SHA-256 sums pinned here (Rustic's is the one its GitHub
# release lists; rclone's is from its signed SHA256SUMS).
#
# Last passed with: restic 0.18.0 (Debian), Rustic 0.12.0, rclone 1.76.1
# (and Debian's 1.60.1 for SFTP), rest-server 0.15.0, and restic's own build
# of 0.18.0 for Azure, which Debian's leaves out.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# The servers of the remote backends, by digest.
AZURITE_SHA=sha256:647c63a91102a9d8e8000aab803436e1fc85fbb285e7ce830a82ee5d6661cf37
GCS_SHA=sha256:d47b4cf8b87006cab8fbbecfa5f06a2a3c5722e464abddc0d107729663d40ec4
SWIFT_SHA=sha256:41ab851f030b94da9a97f6f870d6e4018769d3ca31b3813573c26276902b28f5

mkdir -p "$ROOT/.dev/gocache" "$ROOT/.dev/gomodcache" "$ROOT/bin"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
  -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 -v "$ROOT":/src -w /src golang:1.27-bookworm \
  go test -c -tags realtools -o bin/rustic-compare-realtools.test ./internal/driver

TEST="${DISKYARD_TEST:-}"
NAME="diskyard-rustic-$$"
NET=() REMOTES=""
case "$TEST" in
"" | *Remotes* | *Alone*)
  # The servers, each under the name of the real one, with a certificate of
  # a CA that lives as long as this run.
  REMOTES=1
  CERTS="$(mktemp -d)"
  cleanup() {
    docker rm -f "$NAME-azure" "$NAME-gcs" "$NAME-swift" >/dev/null 2>&1 || true
    docker network rm "$NAME" >/dev/null 2>&1 || true
    rm -rf "$CERTS"
  }
  trap cleanup EXIT
  docker run --rm --user "$(id -u):$(id -g)" -v "$CERTS":/certs -w /certs golang:1.27-bookworm bash -euc '
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=throwaway test CA" -keyout ca.key -out ca.pem 2>/dev/null
    for n in nasbackups.blob.core.windows.net storage.googleapis.com oauth2.googleapis.com rest.example; do
      openssl req -newkey rsa:2048 -nodes -subj "/CN=$n" -keyout "$n.key" -out "$n.csr" 2>/dev/null
      printf "subjectAltName=DNS:%s\n" "$n" >"$n.ext"
      openssl x509 -req -in "$n.csr" -CA ca.pem -CAkey ca.key -CAcreateserial -days 2 -extfile "$n.ext" -out "$n.pem" 2>/dev/null
    done
    chmod 644 ./*'
  docker network create "$NAME" >/dev/null
  docker run -d --name "$NAME-azure" --network "$NAME" --network-alias nasbackups.blob.core.windows.net \
    -v "$CERTS":/certs:ro -e AZURITE_ACCOUNTS="nasbackups:Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==" \
    "mcr.microsoft.com/azure-storage/azurite:3.35.0@$AZURITE_SHA" \
    azurite-blob --blobHost 0.0.0.0 --blobPort 443 --skipApiVersionCheck --inMemoryPersistence \
    --cert /certs/nasbackups.blob.core.windows.net.pem --key /certs/nasbackups.blob.core.windows.net.key >/dev/null
  docker run -d --name "$NAME-gcs" --network "$NAME" --network-alias storage.googleapis.com -v "$CERTS":/certs:ro \
    "fsouza/fake-gcs-server:1.52.2@$GCS_SHA" -scheme https -port 443 -backend memory -public-host storage.googleapis.com \
    -external-url https://storage.googleapis.com \
    -cert-location /certs/storage.googleapis.com.pem -private-key-location /certs/storage.googleapis.com.key >/dev/null
  docker run -d --name "$NAME-swift" --network "$NAME" --network-alias swift.example "openstackswift/saio@$SWIFT_SHA" >/dev/null
  NET=(--network "$NAME" --add-host oauth2.googleapis.com:127.0.0.1 --add-host rest.example:127.0.0.1 --add-host sftp.example:127.0.0.1 -v "$CERTS":/certs:ro)
  ;;
esac

docker run --rm -i -e DISKYARD_TEST="$TEST" -e REMOTES="$REMOTES" --name "$NAME" "${NET[@]}" \
  -v "$ROOT/bin/rustic-compare-realtools.test:/opt/rustic.test:ro" debian:trixie bash -euo pipefail <<'IN'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq restic curl ca-certificates unzip >/dev/null 2>&1

RUSTIC=0.12.0
RUSTIC_SHA=c7dc0772bb6e81f9acdcd7c2642c076c99455b20e3a57b2dfc1b7caee0035184
RCLONE=1.76.1
RCLONE_SHA=76e009a1d5d9325eeec3f9e0f6140c48f7b06a8cc66cec4d8ce8f1024ffa6c31
mkdir -p /opt/dl/rustic /opt/dl/rclone
curl -fsSL -o /opt/dl/rustic.tar.gz \
  "https://github.com/rustic-rs/rustic/releases/download/v$RUSTIC/rustic-v$RUSTIC-x86_64-unknown-linux-musl.tar.gz"
echo "$RUSTIC_SHA  /opt/dl/rustic.tar.gz" | sha256sum -c --quiet
tar -xzf /opt/dl/rustic.tar.gz -C /opt/dl/rustic rustic
install -m 755 /opt/dl/rustic/rustic /usr/bin/rustic
curl -fsSL -o /opt/dl/rclone.zip "https://downloads.rclone.org/v$RCLONE/rclone-v$RCLONE-linux-amd64.zip"
echo "$RCLONE_SHA  /opt/dl/rclone.zip" | sha256sum -c --quiet
unzip -q -j /opt/dl/rclone.zip "rclone-v$RCLONE-linux-amd64/rclone" -d /opt/dl/rclone
install -m 755 /opt/dl/rclone/rclone /usr/bin/rclone

if [ -n "$REMOTES" ]; then
  apt-get install -y -qq openssh-server openssl bzip2 >/dev/null 2>&1
  REST=0.15.0
  REST_SHA=822e3d7211077305ec358a8c6548ef46307ae53f71bc6a4a6da72ac53e35e007
  mkdir -p /opt/dl/rest /opt/dl/old
  curl -fsSL -o /opt/dl/rest.tar.gz "https://github.com/restic/rest-server/releases/download/v$REST/rest-server_${REST}_linux_amd64.tar.gz"
  echo "$REST_SHA  /opt/dl/rest.tar.gz" | sha256sum -c --quiet
  tar -xzf /opt/dl/rest.tar.gz -C /opt/dl/rest --strip-components=1
  install -m 755 /opt/dl/rest/rest-server /usr/bin/rest-server
  # Debian's own rclone, which is older.
  (cd /opt/dl/old && apt-get download -qq rclone >/dev/null 2>&1 && dpkg -x ./rclone_*.deb .)
  # Debian builds restic without Azure: the same version from its makers.
  RESTIC=0.18.0
  RESTIC_SHA=98f6dd8bf5b59058d04bfd8dab58e196cc2a680666ccee90275a3b722374438e
  curl -fsSL -o /opt/dl/restic.bz2 "https://github.com/restic/restic/releases/download/v$RESTIC/restic_${RESTIC}_linux_amd64.bz2"
  echo "$RESTIC_SHA  /opt/dl/restic.bz2" | sha256sum -c --quiet
  bunzip2 -k /opt/dl/restic.bz2
  chmod 755 /opt/dl/restic
  # Without a tier restic sends an empty one, which Azurite refuses.
  printf '#!/bin/sh\nexec /opt/dl/restic -o azure.access-tier=Hot "$@"\n' >/opt/dl/restic-azure
  chmod 755 /opt/dl/restic-azure
  export DISKYARD_UPSTREAM_RESTIC=/opt/dl/restic-azure
  export DISKYARD_OLD_RCLONE=/opt/dl/old/usr/bin/rclone DISKYARD_RUSTIC_REMOTES=1
  cp /certs/ca.pem /usr/local/share/ca-certificates/throwaway.crt
  update-ca-certificates >/dev/null 2>&1
  curl -s --retry 30 --retry-connrefused --retry-delay 1 -o /dev/null http://swift.example:8080/info
  # The buckets: restic makes none on Azure, and needs one to exist on
  # Google Cloud Storage.
  curl -fsS -o /dev/null -X POST -H 'Content-Type: application/json' -d '{"name":"nasrepos"}' 'https://storage.googleapis.com/storage/v1/b?project=nas'
fi

export DISKYARD_RUSTIC_REALTOOLS=1
mkdir -p /work && cd /work
run() { /opt/rustic.test -test.v -test.count=1 -test.timeout=30m -test.run "$1"; }
case "$DISKYARD_TEST" in
*Alone*) ;;
*) run "${DISKYARD_TEST:-TestReal(Rustic|Remotes)}" ;;
esac
# The same places without restic.
if [ -z "$DISKYARD_TEST" ] || [[ "$DISKYARD_TEST" == *Alone* ]]; then
  apt-get purge -y -qq restic >/dev/null 2>&1
  if command -v restic; then exit 1; fi
  # restic makes the container on Azure, Rustic does not: another repository
  # in it, made by the copy that is not in the PATH.
  AZURE_ACCOUNT_NAME=nasbackups RESTIC_PASSWORD=x \
    AZURE_ACCOUNT_KEY='Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==' \
    /opt/dl/restic-azure -q -r azure:nasrepos:/other init
  run "${DISKYARD_TEST:-TestAloneRustic}"
fi
IN
