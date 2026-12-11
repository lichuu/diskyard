#!/bin/sh
# Runs test/trial.sh in throwaway VMs on a Proxmox VE host, one at a time:
# Debian 13, Ubuntu 24.04 and Arch. Each VM is created from a cloud image,
# given 1 GB of memory, and destroyed when its trial ends, pass or fail.
#
#   DISKYARD_TRIAL_PVE=root@your-pve-host ./test/proxmox-trial.sh [debian|ubuntu|arch]...
#
# DISKYARD_TRIAL_SCRIPT names another trial to run, DISKYARD_TRIAL_MEMORY the
# VM's memory in MB, and DISKYARD_TRIAL_DISKS a number of empty 1 GB disks to
# add (array-trial.sh wants five).
#
# Needs: ssh access to the host as root, a root ssh key on the host
# (/root/.ssh/id_rsa.pub), storage "local" with snippets enabled, "local-lvm"
# for disks, bridge vmbr0 with DHCP, and VM ids 9101-9103 free. Images are
# cached in /root/diskyard-trial on the host. Nothing is installed on the host.
set -eu
: "${DISKYARD_TRIAL_PVE:?set DISKYARD_TRIAL_PVE=root@your-pve-host}"
cd "$(dirname "$0")/.."
[ -x ./diskyard ] || { echo "build first: make build" >&2; exit 1; }
[ $# -gt 0 ] || set -- debian ubuntu arch

ssh -o BatchMode=yes "$DISKYARD_TRIAL_PVE" 'mkdir -p /root/diskyard-trial /var/lib/vz/snippets
cat > /var/lib/vz/snippets/diskyard-trial.yaml <<"YAML"
#cloud-config
package_update: true
packages:
  - qemu-guest-agent
runcmd:
  - systemctl enable --now qemu-guest-agent
YAML
cd /root/diskyard-trial
get() { [ -s "$1" ] || wget -q -O "$1" "$2"; }
get debian.qcow2 https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2
get ubuntu.img https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
get arch.qcow2 https://geo.mirror.pkgbuild.com/images/latest/Arch-Linux-x86_64-cloudimg.qcow2'
scp -q diskyard packaging/diskyard.service packaging/diskyard-backup@.service packaging/diskyard-backup-verify@.service packaging/diskyard-backup-ssh@.service packaging/diskyard-maintenance@.service packaging/diskyard-volume@.service packaging/diskyard-snapshot@.service packaging/diskyard-restore@.service packaging/diskyard-backup-restore@.service packaging/diskyard-remote@.service packaging/diskyard-mirror@.service packaging/diskyard-replicate@.service packaging/diskyard-smart.service test/trial.sh test/pbs-trial.sh test/job-trial.sh test/monitor-trial.sh test/maintenance-trial.sh test/snapshot-trial.sh test/storage-trial.sh test/array-trial.sh test/proxmox-vm.sh "$DISKYARD_TRIAL_PVE":/root/diskyard-trial/

failed=0
for os in "$@"; do
	case "$os" in
	debian) id=9101 img=debian.qcow2 ;;
	ubuntu) id=9102 img=ubuntu.img ;;
	arch) id=9103 img=arch.qcow2 ;;
	*) echo "unknown system $os" >&2; exit 2 ;;
	esac
	echo "##### $os"
	ssh -o BatchMode=yes "$DISKYARD_TRIAL_PVE" "DISKYARD_TRIAL_MEMORY=${DISKYARD_TRIAL_MEMORY:-1024} DISKYARD_TRIAL_DISKS=${DISKYARD_TRIAL_DISKS:-0} bash /root/diskyard-trial/proxmox-vm.sh $id diskyard-trial-$os /root/diskyard-trial/$img ${DISKYARD_TRIAL_SCRIPT:-trial.sh}" 2>&1 |
		grep -E '^===|^FAIL|^SKIP|^      |^trial exit|^vm [0-9]|no guest agent|import failed' || true
	# The VM script prints "trial exit 0" only when every check passed.
	ssh -o BatchMode=yes "$DISKYARD_TRIAL_PVE" "cat /root/diskyard-trial/last-exit" | grep -qx 0 || failed=1
done
[ "$failed" -eq 0 ] && echo "##### every system passed" || { echo "##### FAILED"; exit 1; }
