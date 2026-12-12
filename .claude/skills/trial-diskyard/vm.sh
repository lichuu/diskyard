#!/bin/bash
# vm.sh ID NAME IMAGE: runs on the Proxmox host (copied there by ./trial).
# Makes a throwaway VM with six empty 1 GB disks, runs checks.sh in it as
# root, and destroys the VM.
set -u
id=$1; name=$2; img=$3; dir=/root/diskyard-trial/v2
echo 1 > $dir/last-exit
cleanup() {
  if [ "${DISKYARD_TRIAL_KEEP:-0}" = 1 ]; then echo "vm $id kept; destroy it with: qm stop $id; qm destroy $id --purge 1"; return; fi
  qm stop $id --skiplock 1 >/dev/null 2>&1; qm destroy $id --purge 1 >/dev/null 2>&1; echo "vm $id destroyed"
}
trap cleanup EXIT
qm create $id --name $name --memory ${DISKYARD_TRIAL_MEMORY:-2048} --cores 2 --cpu host --net0 virtio,bridge=vmbr0 --scsihw virtio-scsi-single --serial0 socket --vga serial0 --agent 1 --ostype l26 >/dev/null || exit 1
qm importdisk $id $img local-lvm >/dev/null 2>&1 || { echo "import failed"; exit 1; }
qm set $id --scsi0 local-lvm:vm-$id-disk-0,discard=on --ide2 local-lvm:cloudinit --boot order=scsi0 --ipconfig0 ip=dhcp --ciuser root --sshkeys /root/.ssh/id_rsa.pub --cicustom vendor=local:snippets/diskyard-trial.yaml >/dev/null || exit 1
qm resize $id scsi0 +4G >/dev/null
for n in 1 2 3 4 5 6; do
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
scp $S -q $dir/diskyard $dir/diskyardd $dir/diskyardd.service $dir/diskyard-web.service $dir/postinst $dir/checks.sh root@$ip:/root/t/ || exit 1
ssh $S root@$ip "bash /root/t/checks.sh"
rc=$?
echo "trial exit $rc"
echo $rc > $dir/last-exit
exit $rc
