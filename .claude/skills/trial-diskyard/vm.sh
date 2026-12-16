#!/bin/bash
# vm.sh ID NAME IMAGE: runs on the Proxmox host (copied there by ./trial).
# Makes a throwaway VM with six empty 1 GB disks and two small NVMe drives, runs
# checks.sh in it as root, and destroys the VM.
set -u
id=$1; name=$2; img=$3; dir=/root/diskyard-trial/v2
echo 1 > $dir/last-exit-$id
cleanup() {
  if [ "${DISKYARD_TRIAL_KEEP:-0}" = 1 ]; then echo "${rc:-1}" > "$dir/last-exit-$id"; echo "vm $id kept; destroy it with: qm stop $id; qm destroy $id --purge 1 --destroy-unreferenced-disks 1"; return; fi
  if ! qm config "$id" | grep -Fxq "name: $name"; then echo "VM $id identity changed; refusing cleanup"; exit 1; fi
  qm stop "$id" >/dev/null 2>&1
  qm destroy "$id" --purge 1 --destroy-unreferenced-disks 1 || exit 1
  # The NVMe volumes aren't in the VM's config, so make sure they went too.
  for n in 8 9; do pvesm free local-lvm:vm-$id-disk-$n >/dev/null 2>&1; done
  remaining=$(pvesm list local-lvm --vmid "$id") || exit 1
  if grep -q "vm-$id-" <<<"$remaining"; then echo "VM $id disks remain"; exit 1; fi
  echo "vm $id destroyed"
  echo "${rc:-1}" > "$dir/last-exit-$id"
}
volumes=$(pvesm list local-lvm --vmid "$id") || exit 1
if grep -q "vm-$id-" <<<"$volumes"; then echo "VM $id has existing disks; refusing trial"; exit 1; fi
qm create $id --name $name --memory ${DISKYARD_TRIAL_MEMORY:-2048} --cores 2 --cpu host --net0 virtio,bridge=vmbr0 --scsihw virtio-scsi-single --serial0 socket --vga serial0 --agent 1 --ostype l26 >/dev/null || exit 1
trap cleanup EXIT
qm importdisk $id $img local-lvm >/dev/null 2>&1 || { echo "import failed"; exit 1; }
qm set $id --scsi0 local-lvm:vm-$id-disk-0,discard=on --ide2 local-lvm:cloudinit --boot order=scsi0 --ipconfig0 ip=dhcp --ciuser root --sshkeys /root/.ssh/id_rsa.pub --cicustom vendor=local:snippets/diskyard-trial.yaml >/dev/null || exit 1
qm resize $id scsi0 +4G >/dev/null
for n in 1 2 3 4 5 6; do
  qm set $id --scsi$n local-lvm:1,serial=DYTRIAL$n,discard=on >/dev/null || exit 1
done
# QEMU's SCSI disks have no SMART data, but its emulated NVMe drive answers
# the health log. Proxmox has no NVMe disk type, so two drives are passed to
# QEMU directly, on volumes that are freed with the VM: one healthy, one that
# reports a critical warning (spare space below its threshold).
args=""
for n in 8 9; do
  pvesm alloc local-lvm $id vm-$id-disk-$n 1G >/dev/null 2>&1 || { echo "import failed (nvme volume)"; exit 1; }
  path=$(pvesm path local-lvm:vm-$id-disk-$n); lvchange -ay "$path" >/dev/null 2>&1
  args="$args -drive file=$path,if=none,id=dynvme$n,format=raw -device nvme,drive=dynvme$n,serial=DYNVME$n"
done
qm set $id --args "${args# },smart_critical_warning=1" >/dev/null || exit 1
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
scp $S -qr $dir/basic $dir/diskyard $dir/diskyardd $dir/diskyardd.service $dir/diskyard-web.service $dir/diskyard.env $dir/agent.json $dir/postinst $dir/checks.sh root@$ip:/root/t/ || exit 1
ssh $S root@$ip "mv /root/t/basic /root/t/unraid; bash /root/t/checks.sh"
rc=$?
echo "trial exit $rc"
exit $rc
