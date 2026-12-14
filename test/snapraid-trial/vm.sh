#!/usr/bin/env bash
# vm.sh ID NAME IMAGE: runs on the Proxmox VE host (staged by test/snapraid-trial/trial).
#
# Creates one disposable 2 GB Debian VM (ID 9101) with 5 virtual local-lvm disks
# (3 data + 2 parity, no host passthrough), installs dist/diskyard_2.0.0_amd64.deb
# (verified by SHA256), drives Diskyard SnapRAID + mergerfs creation, 3,150-file
# corpus + external SHA256 manifests, genuine reboots, offline physical single-disk
# and simultaneous two-disk detach/replace via qm + Diskyard API, sync refusal when
# missing, scrub, and post-reboot persistence. Always verifies strict ownership and
# destroys VM 9101 + all volumes on exit, even on failure.
set -uo pipefail

if [ $# -ne 3 ]; then
  echo "usage: $0 ID NAME IMAGE" >&2
  exit 2
fi

id=$1
name=$2
img=$3
dir=/root/diskyard-trial/snapraid-trial
deb=$dir/diskyard_2.0.0_amd64.deb
checks=$dir/checks.sh
snippet=/var/lib/vz/snippets/diskyard-trial.yaml
memory=${DISKYARD_TRIAL_MEMORY:-2048}
expected_sha256=${EXPECTED_DEB_SHA256:-}
run_id="$$-$(date +%s)"
owner_tag="diskyard-snapraid-trial-owner-${id}-${run_id}"
rc=1
ip=""
S="-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10 -o BatchMode=yes"

if [ "$id" != "9101" ]; then
  echo "refusing trial: expected VM ID 9101, got $id"
  exit 1
fi
if [ "$name" != "diskyard-snapraid-trial-debian" ]; then
  echo "refusing trial: unexpected VM name $name"
  exit 1
fi
if ! [[ "$memory" =~ ^[0-9]+$ ]] || [ "$memory" -lt 1024 ]; then
  echo "refusing trial: invalid memory $memory"
  exit 1
fi

mkdir -p "$dir"
echo 1 > "$dir/last-exit-$id"
echo preflight-failed > "$dir/last-cleanup-$id"
if [ -z "$expected_sha256" ]; then
  echo "missing EXPECTED_DEB_SHA256; refusing trial"
  exit 1
fi
if [ ! -f "$deb" ]; then
  echo "missing staged package $deb; refusing trial"
  exit 1
fi
if [ ! -f "$checks" ]; then
  echo "missing staged checks script $checks; refusing trial"
  exit 1
fi
if [ ! -s "$img" ]; then
  echo "missing cached cloud image $img; refusing trial"
  exit 1
fi
if [ ! -s "$snippet" ]; then
  echo "missing cloud-init snippet $snippet; refusing trial"
  exit 1
fi
actual_sha256=$(sha256sum "$deb" | awk '{print $1}')
if [ "$actual_sha256" != "$expected_sha256" ]; then
  echo "staged package SHA256 mismatch ($actual_sha256 != $expected_sha256); refusing trial"
  exit 1
fi
echo "vm $id staged package SHA256 verified: $actual_sha256"

# Ensure target VM ID and volumes are completely free before touching anything.
if qm status "$id" >/dev/null 2>&1 || qm config "$id" >/dev/null 2>&1; then
  echo "VM $id already exists; refusing trial"
  exit 1
fi
volumes=$(pvesm list local-lvm --vmid "$id") || { echo "pvesm list failed for VM $id; refusing trial"; exit 1; }
if grep -q "vm-$id-" <<<"$volumes"; then
  echo "VM $id has existing disks; refusing trial"
  exit 1
fi

assert_vm_owner() {
  local cfg
  cfg=$(qm config "$id" 2>/dev/null) || { echo "OWNERSHIP CHECK FAILED: VM $id config unreadable"; return 1; }
  if ! grep -Fxq "name: $name" <<<"$cfg"; then
    echo "OWNERSHIP CHECK FAILED: VM $id name mismatch (expected $name)"
    return 1
  fi
  if ! grep -Fxq "description: $owner_tag" <<<"$cfg"; then
    echo "OWNERSHIP CHECK FAILED: VM $id ownership mismatch (expected $owner_tag)"
    return 1
  fi
  if grep -qE '^(hostpci|usb)[0-9]+:|^args:' <<<"$cfg"; then
    echo "OWNERSHIP CHECK FAILED: unexpected passthrough or raw args on VM $id"
    return 1
  fi
  return 0
}

cleanup() {
  trap - EXIT INT TERM HUP
  local remaining i
  if ! assert_vm_owner; then
    echo "CLEANUP FAILED: refusing cleanup due to ownership mismatch on VM $id"
    echo cleanup-failed > "$dir/last-cleanup-$id"
    echo 1 > "$dir/last-exit-$id"
    exit 1
  fi
  qm stop "$id" --skiplock 1 >/dev/null 2>&1 || qm stop "$id" >/dev/null 2>&1 || true
  for i in $(seq 15); do
    if qm status "$id" 2>/dev/null | grep -q 'status: stopped'; then
      break
    fi
    sleep 2
  done
  if ! qm destroy "$id" --purge 1 --destroy-unreferenced-disks 1; then
    echo "CLEANUP FAILED: qm destroy $id failed"
    echo cleanup-failed > "$dir/last-cleanup-$id"
    echo 1 > "$dir/last-exit-$id"
    exit 1
  fi
  if qm status "$id" >/dev/null 2>&1 || qm config "$id" >/dev/null 2>&1; then
    echo "CLEANUP FAILED: VM $id still exists after destroy"
    echo cleanup-failed > "$dir/last-cleanup-$id"
    echo 1 > "$dir/last-exit-$id"
    exit 1
  fi
  remaining=$(pvesm list local-lvm --vmid "$id") || {
    echo "CLEANUP FAILED: pvesm list failed after destroy"
    echo cleanup-failed > "$dir/last-cleanup-$id"
    echo 1 > "$dir/last-exit-$id"
    exit 1
  }
  if grep -q "vm-$id-" <<<"$remaining"; then
    echo "CLEANUP FAILED: VM $id disks remain:"
    grep "vm-$id-" <<<"$remaining" | sed 's/^/      /'
    echo cleanup-failed > "$dir/last-cleanup-$id"
    echo 1 > "$dir/last-exit-$id"
    exit 1
  fi
  echo "vm $id destroyed (zero remaining volumes)"
  echo ok > "$dir/last-cleanup-$id"
  echo "${rc:-1}" > "$dir/last-exit-$id"
}

get_guest_ip() {
  qm guest cmd "$id" network-get-interfaces 2>/dev/null \
    | grep -o '"ip-address" *: *"[0-9.]*"' \
    | grep -o '[0-9][0-9.]*' \
    | grep -v '^127\.' \
    | awk 'NR==1{print; exit}'
}

wait_vm_ready() {
  local old_boot_id=${1:-}
  local i cand_ip cand_boot
  ip=""
  for i in $(seq 90); do
    cand_ip=$(get_guest_ip || true)
    if [ -n "$cand_ip" ]; then
      cand_boot=$(ssh $S "root@$cand_ip" "cat /proc/sys/kernel/random/boot_id" 2>/dev/null | tr -d '\r\n' || true)
      if [ -n "$cand_boot" ]; then
        if [ -z "$old_boot_id" ] || [ "$cand_boot" != "$old_boot_id" ]; then
          ip=$cand_ip
          CURRENT_BOOT_ID=$cand_boot
          echo "vm $id up at $ip boot_id=$CURRENT_BOOT_ID"
          return 0
        fi
      fi
    fi
    sleep 4
  done
  if [ -n "$old_boot_id" ]; then
    echo "FAIL  guest did not return with a changed boot_id (old=$old_boot_id)"
  else
    echo "no guest agent / ssh address after 6 minutes"
  fi
  return 1
}

shutdown_vm() {
  local i st
  assert_vm_owner || return 1
  echo "vm $id shutting down cleanly"
  if [ -n "$ip" ]; then
    ssh $S "root@$ip" "sync" >/dev/null 2>&1 || true
  fi
  qm shutdown "$id" --timeout 120 >/dev/null || {
    echo "FAIL  qm shutdown $id failed"
    return 1
  }
  for i in $(seq 30); do
    st=$(qm status "$id" 2>/dev/null || true)
    if grep -q 'status: stopped' <<<"$st"; then
      echo "vm $id stopped cleanly"
      return 0
    fi
    sleep 2
  done
  echo "FAIL  vm $id did not reach stopped state after shutdown (status: ${st:-unknown})"
  return 1
}

detach_scsi_disk() {
  local slot=$1
  local cfg vol unused_key vols
  assert_vm_owner || return 1
  qm status "$id" 2>/dev/null | grep -q 'status: stopped' || {
    echo "FAIL  refusing offline detach of $slot while VM $id is not stopped"
    return 1
  }
  cfg=$(qm config "$id") || return 1
  vol=$(awk -v s="${slot}:" '$1 == s { sub(/,.*/, "", $2); print $2; exit }' <<<"$cfg")
  if [ -z "$vol" ]; then
    echo "FAIL  $slot is not attached on VM $id"
    return 1
  fi
  echo "vm $id detaching $slot ($vol) offline"
  qm set "$id" --delete "$slot" >/dev/null || {
    echo "FAIL  qm set $id --delete $slot failed"
    return 1
  }
  cfg=$(qm config "$id") || return 1
  if grep -q "^${slot}:" <<<"$cfg"; then
    echo "FAIL  $slot still present in VM $id config after detach"
    return 1
  fi
  unused_key=$(awk -v v="$vol" '$1 ~ /^unused[0-9]+:$/ { x=$2; sub(/,.*/, "", x); if (x == v) { sub(/:$/, "", $1); print $1; exit } }' <<<"$cfg")
  if [ -n "$unused_key" ]; then
    qm set "$id" --delete "$unused_key" >/dev/null || {
      echo "FAIL  failed to free detached volume $unused_key ($vol)"
      return 1
    }
  fi
  vols=$(pvesm list local-lvm --vmid "$id") || {
    echo "FAIL  pvesm list failed after detaching $slot"
    return 1
  }
  if awk -v v="$vol" '$1 == v { found=1 } END { exit !found }' <<<"$vols"; then
    echo "FAIL  detached volume $vol still exists in local-lvm"
    return 1
  fi
  echo "vm $id detached $slot and freed $vol"
  return 0
}

attach_blank_disk() {
  local slot=$1
  local serial=$2
  local cfg
  assert_vm_owner || return 1
  qm status "$id" 2>/dev/null | grep -q 'status: stopped' || {
    echo "FAIL  refusing offline attach of $slot while VM $id is not stopped"
    return 1
  }
  cfg=$(qm config "$id") || return 1
  if grep -q "^${slot}:" <<<"$cfg"; then
    echo "FAIL  slot $slot already occupied on VM $id"
    return 1
  fi
  echo "vm $id attaching blank 1G disk at $slot (serial=$serial)"
  qm set "$id" "--$slot" "local-lvm:1,serial=$serial,discard=on" >/dev/null || {
    echo "FAIL  qm set $id --$slot failed"
    return 1
  }
  cfg=$(qm config "$id") || return 1
  if ! grep -q "^${slot}:.*serial=${serial}" <<<"$cfg"; then
    echo "FAIL  $slot with serial=$serial not present in VM $id config"
    return 1
  fi
  return 0
}

reboot_and_wait() {
  local before
  assert_vm_owner || return 1
  before=$(ssh $S "root@$ip" "cat /proc/sys/kernel/random/boot_id" 2>/dev/null | tr -d '\r\n' || true)
  if [ -z "$before" ]; then
    echo "FAIL  could not read pre-reboot boot_id"
    return 1
  fi
  BOOT_ID_BEFORE=$before
  echo "vm $id pre-reboot boot_id=$BOOT_ID_BEFORE"
  echo "vm $id rebooting guest"
  ssh $S "root@$ip" "sync; nohup sh -c 'sleep 1; systemctl reboot' >/dev/null 2>&1 </dev/null &" || true
  sleep 5
  wait_vm_ready "$BOOT_ID_BEFORE"
}

dump_diagnostics() {
  local failed_phase=$1
  echo "=== DIAGNOSTICS (failure in phase: $failed_phase)"
  echo "DIAG qm status $id:"
  qm status "$id" 2>&1 | sed 's/^/      /' || true
  echo "DIAG qm config $id:"
  qm config "$id" 2>&1 | sed 's/^/      /' || true
  if [ -n "$ip" ]; then
    ssh $S "root@$ip" 'bash -c '\''
      echo "DIAG lsblk:"
      lsblk -o PATH,SIZE,TYPE,FSTYPE,UUID,SERIAL,MOUNTPOINT 2>&1 | sed "s/^/      /"
      echo "DIAG findmnt:"
      findmnt -rno TARGET,SOURCE,FSTYPE,OPTIONS /mnt/disk1 /mnt/disk2 /mnt/disk3 /mnt/parity1 /mnt/parity2 /srv/media 2>&1 | sed "s/^/      /"
      echo "DIAG /etc/fstab:"
      cat /etc/fstab 2>&1 | sed "s/^/      /"
      echo "DIAG /etc/snapraid.conf:"
      cat /etc/snapraid.conf 2>&1 | sed "s/^/      /"
      if [ -f /root/t/api.key ]; then
        K=$(cat /root/t/api.key)
        echo "DIAG /api/v1/storage:"
        curl -sS -H "Authorization: Bearer $K" http://127.0.0.1:8480/api/v1/storage 2>&1 | jq -c "{pools,problems}" 2>&1 | sed "s/^/      /"
        echo "DIAG recent /api/v1/storage/operations:"
        curl -sS -H "Authorization: Bearer $K" http://127.0.0.1:8480/api/v1/storage/operations 2>&1 | jq -c ".operations[:5]" 2>&1 | sed "s/^/      /"
      fi
      echo "DIAG journalctl (last 40 lines):"
      journalctl -u diskyardd -u diskyard-web --no-pager -o cat 2>&1 | tail -40 | sed "s/^/      /"
    '\''' 2>&1 || true
  fi
}

run_guest_phase() {
  local phase=$1
  shift
  local extra_env="$*"
  local phase_rc
  echo "=== host -> guest phase: $phase"
  ssh $S "root@$ip" "EXPECTED_OWNER_TAG='$owner_tag' EXPECTED_DEB_SHA256='$expected_sha256' $extra_env bash /root/t/checks.sh '$phase'"
  phase_rc=$?
  if [ "$phase_rc" -ne 0 ]; then
    echo "FAIL  guest phase '$phase' exited with $phase_rc"
    dump_diagnostics "$phase"
    rc=$phase_rc
    echo "trial exit $rc (failed in phase $phase)"
    exit "$rc"
  fi
}

# Create disposable VM 9101 (no host passthrough; strictly virtual local-lvm disks).
qm create "$id" \
  --name "$name" \
  --description "$owner_tag" \
  --memory "$memory" \
  --cores 2 --cpu host \
  --net0 virtio,bridge=vmbr0 \
  --scsihw virtio-scsi-single \
  --serial0 socket --vga serial0 \
  --agent 1 --ostype l26 >/dev/null || exit 1
echo cleanup-failed > "$dir/last-cleanup-$id"
trap 'rc=1; exit 1' INT TERM HUP
trap cleanup EXIT

qm importdisk "$id" "$img" local-lvm >/dev/null 2>&1 || { echo "import failed"; exit 1; }
qm set "$id" \
  --scsi0 "local-lvm:vm-$id-disk-0,discard=on" \
  --ide2 local-lvm:cloudinit \
  --boot order=scsi0 \
  --ipconfig0 ip=dhcp \
  --ciuser root \
  --sshkeys /root/.ssh/id_rsa.pub \
  --cicustom vendor=local:snippets/diskyard-trial.yaml >/dev/null || exit 1
qm resize "$id" scsi0 +4G >/dev/null || exit 1

# Initial 3 data disks (scsi1..scsi3) + 2 parity disks (scsi4..scsi5).
qm set "$id" --scsi1 "local-lvm:1,serial=DYSRD1,discard=on" >/dev/null || exit 1
qm set "$id" --scsi2 "local-lvm:1,serial=DYSRD2,discard=on" >/dev/null || exit 1
qm set "$id" --scsi3 "local-lvm:1,serial=DYSRD3,discard=on" >/dev/null || exit 1
qm set "$id" --scsi4 "local-lvm:1,serial=DYSRP1,discard=on" >/dev/null || exit 1
qm set "$id" --scsi5 "local-lvm:1,serial=DYSRP2,discard=on" >/dev/null || exit 1

assert_vm_owner || exit 1
qm start "$id" || exit 1
wait_vm_ready || exit 1

ssh $S "root@$ip" "cloud-init status --wait >/dev/null 2>&1; mkdir -p /root/t; chmod 0700 /root/t" || exit 1
ssh $S "root@$ip" "printf '%s\n' '$owner_tag' > /root/t/owner.tag && chmod 0600 /root/t/owner.tag" || exit 1
scp $S -q "$deb" "$checks" "root@$ip:/root/t/" || exit 1

# Phase 1: verify package checksum, install .deb + snapraid/mergerfs, enable services.
run_guest_phase install

if [ "${TRIAL_MODE:-}" = cache ]; then
  scp $S -q "$dir/cache.sh" "$dir/cache_writer.py" "root@$ip:/root/t/" || exit 1
  run_guest_phase cache
  rc=0
  echo "trial exit 0"
  exit 0
fi

if [ "${TRIAL_MODE:-}" = adopt-btrfs ]; then
  run_guest_phase adopt-btrfs
  reboot_and_wait || { rc=1; dump_diagnostics reboot-adoption; exit 1; }
  run_guest_phase verify-adoption
  rc=0
  echo "trial exit 0"
  exit 0
fi

# Phase 2: create_pool (3 data + 2 parity + mergerfs), write >=3000 distinct files,
# write external SHA256 manifests, and run initial sync_array.
run_guest_phase setup-and-sync

# Genuine Reboot 1: prove array + mergerfs auto-mount cleanly after reboot.
reboot_and_wait || { rc=1; dump_diagnostics reboot-1; exit 1; }
run_guest_phase post-reboot-verify "BOOT_ID_BEFORE='$BOOT_ID_BEFORE'"

# Disk Pull 1: physically detach one data disk (d2 = scsi2, DYSRD2) offline and
# attach one blank replacement disk (scsi6, DYSRREP1).
BOOT_ID_BEFORE=$CURRENT_BOOT_ID
shutdown_vm || { rc=1; exit 1; }
detach_scsi_disk scsi2 || { rc=1; exit 1; }
attach_blank_disk scsi6 DYSRREP1 || { rc=1; exit 1; }
assert_vm_owner || { rc=1; exit 1; }
qm start "$id" || { rc=1; exit 1; }
wait_vm_ready "$BOOT_ID_BEFORE" || { rc=1; dump_diagnostics boot-after-pull-1; exit 1; }

# Phase 4: verify sync refused while d2 missing, execute single replace_disk (d2),
# verify every checksum & file count, and sync.
run_guest_phase single-disk-replace "BOOT_ID_BEFORE='$BOOT_ID_BEFORE'"

# Disk Pull 2: physically detach TWO data disks simultaneously (d1 = scsi1, DYSRD1
# and d2 = scsi6, DYSRREP1) offline and attach TWO blank disks (scsi7=DYSRREP2A,
# scsi8=DYSRREP2B).
BOOT_ID_BEFORE=$CURRENT_BOOT_ID
shutdown_vm || { rc=1; exit 1; }
detach_scsi_disk scsi1 || { rc=1; exit 1; }
detach_scsi_disk scsi6 || { rc=1; exit 1; }
attach_blank_disk scsi7 DYSRREP2A || { rc=1; exit 1; }
attach_blank_disk scsi8 DYSRREP2B || { rc=1; exit 1; }
assert_vm_owner || { rc=1; exit 1; }
qm start "$id" || { rc=1; exit 1; }
wait_vm_ready "$BOOT_ID_BEFORE" || { rc=1; dump_diagnostics boot-after-pull-2; exit 1; }

# Phase 5: verify sync refused while d1+d2 missing, verify invalid multi-disk plans
# refused, execute replace_disk targetMembers:["d1","d2"] paired with [REP2A,REP2B],
# verify exact pairing + every checksum & file count, sync, and scrub.
run_guest_phase dual-disk-replace "BOOT_ID_BEFORE='$BOOT_ID_BEFORE'"

# Genuine Reboot 2: prove persistence after scrub + dual replacement.
reboot_and_wait || { rc=1; dump_diagnostics reboot-2; exit 1; }
run_guest_phase final-reboot-verify "BOOT_ID_BEFORE='$BOOT_ID_BEFORE'"

rc=0
echo "trial exit 0"
exit 0
