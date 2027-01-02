#!/bin/bash
# vm.sh ID VERSION FOLDER... < LOGIN: runs on the Proxmox host (copied there by
# ./practice). Makes a throwaway VM, has rebuild.sh fetch the backup, takes the
# VM's network away, and only then lets Diskyard start on the restored settings:
# its jobs and alerts are real. The VM is destroyed at the end.
set -u
id=$1; version=$2; shift 2
name=diskyard-practice; dir=/root/diskyard-practice; cache=/root/diskyard-trial
login=$(cat)
[ -n "$login" ] || { echo "no login on standard input"; exit 1; }
cleanup() {
  if [ "${DISKYARD_TRIAL_KEEP:-0}" = 1 ]; then echo "vm $id kept, it holds your real settings; destroy it with: qm stop $id; qm destroy $id --purge 1 --destroy-unreferenced-disks 1"; return; fi
  if ! qm config "$id" | grep -Fxq "name: $name"; then echo "VM $id identity changed; refusing cleanup"; exit 1; fi
  qm stop "$id" >/dev/null 2>&1
  qm destroy "$id" --purge 1 --destroy-unreferenced-disks 1 >/dev/null || exit 1
  if pvesm list local-lvm --vmid "$id" | grep -q "vm-$id-"; then echo "VM $id disks remain"; exit 1; fi
  echo "vm $id destroyed"
}
volumes=$(pvesm list local-lvm --vmid "$id") || exit 1
if grep -q "vm-$id-" <<<"$volumes"; then echo "VM $id has existing disks; refusing"; exit 1; fi

mkdir -p $cache /var/lib/vz/snippets
[ -s $cache/debian.qcow2 ] || wget -q -O $cache/debian.qcow2 https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2 || exit 1
cat > /var/lib/vz/snippets/diskyard-trial.yaml <<'YAML'
#cloud-config
package_update: true
packages:
  - qemu-guest-agent
runcmd:
  - systemctl enable --now qemu-guest-agent
YAML
qm create $id --name $name --memory 2048 --cores 2 --cpu host --net0 virtio,bridge=vmbr0 --scsihw virtio-scsi-single --serial0 socket --vga serial0 --agent 1 --ostype l26 >/dev/null || exit 1
trap cleanup EXIT
qm importdisk $id $cache/debian.qcow2 local-lvm >/dev/null 2>&1 || { echo "import failed"; exit 1; }
qm set $id --scsi0 local-lvm:vm-$id-disk-0,discard=on --ide2 local-lvm:cloudinit --boot order=scsi0 --ipconfig0 ip=dhcp --ciuser root --sshkeys /root/.ssh/id_rsa.pub --cicustom vendor=local:snippets/diskyard-trial.yaml >/dev/null || exit 1
qm resize $id scsi0 +12G >/dev/null
qm start $id || exit 1
ip=""
for _ in $(seq 180); do
  ip=$(qm guest cmd $id network-get-interfaces 2>/dev/null | grep -o "\"ip-address\" *: *\"[0-9.]*\"" | grep -o "[0-9][0-9.]*" | grep -v "^127\." | head -1)
  [ -n "$ip" ] && break; sleep 2
done
[ -n "$ip" ] || { echo "no guest agent / address after 6 minutes"; exit 1; }
echo "vm $id up at $ip"
S="-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10"
for _ in $(seq 20); do ssh $S root@$ip true 2>/dev/null </dev/null && break; sleep 3; done
ssh $S root@$ip "cloud-init status --wait >/dev/null 2>&1" </dev/null
scp $S -q $dir/rebuild.sh root@$ip:/root/ || exit 1
ssh $S root@$ip "umask 077; cat > /run/login" <<<"$login" || exit 1
unset login
rc=0
ssh $S root@$ip "bash /root/rebuild.sh fetch $version $(printf '%q ' "$@")" </dev/null || exit 1

net=$(qm config $id | sed -n 's/^net0: //p')
qm set $id --net0 "$net,link_down=1" >/dev/null || exit 1
sleep 2
if ping -c1 -W2 "$ip" >/dev/null 2>&1; then echo "the VM still has its network; not starting Diskyard"; exit 1; fi
echo "vm $id has no network from here on"
guest() {
  local r; r=$(qm guest exec $id --timeout 900 -- bash /root/rebuild.sh "$@") || return 1
  jq -j '(."out-data" // ""), (."err-data" // "")' <<<"$r"
  return "$(jq '.exitcode // 1' <<<"$r")"
}
guest check "$@" || rc=1
mkdir -p $dir/out
for part in shares jobs files; do guest list $part > $dir/out/$part; done
exit $rc
