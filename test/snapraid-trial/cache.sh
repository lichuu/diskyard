#!/bin/bash
# Only inside the disposable guest. The VM teardown owns all mounts.
set -euo pipefail
case $(systemd-detect-virt) in kvm|qemu) ;; *) exit 1;; esac
case $(hostname -s) in
  diskyard-snapraid-trial-debian|diskyard-cache-lab) ;;
  *) echo "Refusing to run outside a Diskyard test VM" >&2; exit 1 ;;
esac
probe=$(dirname "$(realpath "$0")")/cache_writer.py
work=$(mktemp -d /srv/cache-trial.XXXXXXXX)
chmod 755 "$work"
cd "$work"
dpkg-query -W mergerfs snapraid
modprobe loop
for branch in fast slow other; do
  mkdir "$branch"
  truncate -s 192M "$branch.img"
  mkfs.ext4 -q "$branch.img"
  mount -o loop "$branch.img" "$branch"
  install -d -o nobody -g nogroup -m 0770 "$branch/files"
done
mkdir pool smb nfs
mergerfs -o allow_other,category.create=ff,minfreespace=16M,cache.files=off,inodecalc=path-hash,noforget \
  "$work/fast/files:$work/slow/files:$work/other/files" "$work/pool"
mountpoint -q pool
cat >smb.conf <<CONF
[global]
interfaces = lo
bind interfaces only = yes
smb ports = 1445
map to guest = Bad User
[cachetest]
path = $work/pool
guest only = yes
guest ok = yes
read only = no
CONF
systemctl stop smbd
smbd --configfile="$work/smb.conf" --daemon
mount_clients() {
  mount -t cifs //127.0.0.1/cachetest smb -o guest,port=1445,vers=3.1.1,cache=none,actimeo=0
  mount -t nfs -o vers=4.2,actimeo=0,lookupcache=none "127.0.0.1:$work/pool" nfs
}
mkdir -p /etc/exports.d
set -C
echo "$work/pool 127.0.0.1(rw,sync,no_subtree_check,fsid=97,all_squash)" > /etc/exports.d/diskyard-cache-trial.exports
systemctl restart nfs-server
mount_clients
trap 'umount nfs; umount smb; systemctl stop nfs-server' EXIT
python3 "$probe"
umount smb
umount nfs
mount_clients
python3 "$probe" check
