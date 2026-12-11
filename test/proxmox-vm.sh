#!/bin/bash
# proxmox-vm.sh ID NAME IMAGE [SCRIPT]: runs on the Proxmox host (copied there by
# proxmox-trial.sh). Creates a throwaway VM, runs trial.sh in it, destroys it.
set -u
id=$1; name=$2; img=$3; script=${4:-trial.sh}; dir=/root/diskyard-trial
echo 1 > $dir/last-exit
cleanup() { qm stop $id --skiplock 1 >/dev/null 2>&1; qm destroy $id --purge 1 >/dev/null 2>&1; echo "vm $id destroyed"; }
trap cleanup EXIT
qm create $id --name $name --memory ${DISKYARD_TRIAL_MEMORY:-1024} --cores 2 --cpu host --net0 virtio,bridge=vmbr0 --scsihw virtio-scsi-single --serial0 socket --vga serial0 --agent 1 --ostype l26 >/dev/null || exit 1
qm importdisk $id $img local-lvm >/dev/null 2>&1 || { echo "import failed"; exit 1; }
qm set $id --scsi0 local-lvm:vm-$id-disk-0,discard=on --ide2 local-lvm:cloudinit --boot order=scsi0 --ipconfig0 ip=dhcp --ciuser root --sshkeys /root/.ssh/id_rsa.pub --cicustom vendor=local:snippets/diskyard-trial.yaml >/dev/null || exit 1
qm resize $id scsi0 +4G >/dev/null
# DISKYARD_TRIAL_DISKS empty 1 GB disks, for the trials that build arrays.
for n in $(seq 1 ${DISKYARD_TRIAL_DISKS:-0}); do
  qm set $id --scsi$n local-lvm:1,serial=DYTRIAL$n,discard=on >/dev/null || exit 1
done
qm start $id || exit 1
ip=""
for i in $(seq 90); do
  ip=$(qm guest cmd $id network-get-interfaces 2>/dev/null | grep -o "\"ip-address\" *: *\"[0-9.]*\"" | grep -o "[0-9][0-9.]*" | grep -v "^127\." | head -1)
  [ -n "$ip" ] && break; sleep 4
done
[ -n "$ip" ] || { echo "no guest agent / address after 6 minutes"; exit 1; }
echo "vm $id up at $ip"
S="-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10"
for i in $(seq 20); do ssh $S root@$ip true 2>/dev/null && break; sleep 3; done
ssh $S root@$ip "cloud-init status --wait >/dev/null 2>&1; mkdir -p /root/t"
# First boot may have upgraded the kernel; its modules are then gone until a reboot.
if ! ssh $S root@$ip "test -d /lib/modules/\$(uname -r)"; then
  echo "running kernel has no modules on disk; rebooting the vm"
  ssh $S root@$ip reboot 2>/dev/null; sleep 15
  for i in $(seq 40); do ssh $S root@$ip true 2>/dev/null && break; sleep 3; done
  ssh $S root@$ip "mkdir -p /root/t; uname -r"
fi
scp $S -q $dir/diskyard $dir/diskyard.service "$dir/diskyard-backup@.service" "$dir/diskyard-backup-verify@.service" "$dir/diskyard-backup-ssh@.service" "$dir/diskyard-maintenance@.service" "$dir/diskyard-volume@.service" "$dir/diskyard-snapshot@.service" "$dir/diskyard-replicate@.service" "$dir/diskyard-restore@.service" $dir/diskyard-smart.service $dir/$script root@$ip:/root/t/ || exit 1
ssh $S root@$ip "sh /root/t/$script"
rc=$?
echo "trial exit $rc"
echo $rc > $dir/last-exit
exit $rc
