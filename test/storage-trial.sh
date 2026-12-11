#!/bin/sh
# A trial of the Btrfs and LVM storage reads and the disk guidance, on a real
# machine: a Btrfs raid1 and a small LVM volume group (a raid1 volume and a
# thin pool) on RAM-backed SCSI disks, read by the CLI as root and by the
# sandboxed service, which reads LVM through diskyard-smart.service (with
# two more groups, on an md array and on a device-mapper device, and a PV on
# a loop device the helper must refuse by name); then a disk is pulled from
# each, the problem must show,
# and the commands "diskyard storage replace" prints for Btrfs are run, by
# this script as a person would, and must bring the filesystem back.
#
# The disks are scsi_debug devices, not loop devices: the storage report
# lists only real disks (lsblk type "disk"), so a loop device could never be
# offered as the new disk. scsi_debug needs about 1.6 GB of RAM for its
# five disks; give the VM 3 GB.
#
# Run as root on a FRESH throwaway VM, with the diskyard binary and the unit
# files next to this script; never on a machine you keep. It loads a kernel
# module, makes disks, filesystems and volume groups and deletes a disk.
#
#   DISKYARD_TRIAL_SCRIPT=storage-trial.sh DISKYARD_TRIAL_MEMORY=3072 \
#   DISKYARD_TRIAL_PVE=root@host ./test/proxmox-trial.sh debian ubuntu arch
set -u
here=$(cd "$(dirname "$0")" && pwd)
fails=0 passes=0
ok() { echo "PASS  $1"; passes=$((passes + 1)); }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
skip() { echo "SKIP  $1"; }
check() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then ok "$name"; else bad "$name"; sed 's/^/      /' /tmp/trial.out | tail -12; fi
}
note() { sed 's/^/      /'; }

. /etc/os-release
echo "=== $PRETTY_NAME, kernel $(uname -r)"
case "$ID" in
debian | ubuntu)
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq >/dev/null
	apt-get install -y -qq --no-install-recommends curl python3 btrfs-progs lvm2 thin-provisioning-tools gdisk smartmontools mdadm >/dev/null
	;;
arch)
	pacman -Sy --noconfirm --needed curl python btrfs-progs lvm2 thin-provisioning-tools gptfdisk smartmontools mdadm >/dev/null
	;;
*) echo "unknown system $ID"; exit 2 ;;
esac
echo "=== $(btrfs --version | head -1), $(lvm version | head -1 | sed 's/^ *//')"

# --- disks: five 300 MB SCSI disks, each with its own store (per_host_store),
# so writing one does not write the others.
if ! modprobe scsi_debug add_host=5 num_tgts=1 max_luns=1 dev_size_mb=300 per_host_store=1 2>/tmp/trial.out; then
	{ [ "$ID" = ubuntu ] && apt-get install -y -qq "linux-modules-extra-$(uname -r)" >/dev/null 2>&1 &&
		modprobe scsi_debug add_host=5 num_tgts=1 max_luns=1 dev_size_mb=300 per_host_store=1; } ||
		{ skip "scsi_debug is not available in this kernel: $(cat /tmp/trial.out)"; echo "=== $PRETTY_NAME: $passes passed, $fails failed"; exit 0; }
fi
udevadm settle
set -- $(lsblk -dn -o NAME,MODEL | awk '$2 == "scsi_debug" {print $1}')
[ $# -eq 5 ] || { bad "five scsi_debug disks (found: $*)"; exit 1; }
B1=$1 B2=$2 L1=$3 L2=$4 NEW=$5
echo "=== btrfs on $B1 $B2, LVM on $L1 $L2, new disk $NEW"

# --- Btrfs raid1, labelled, mounted, scrubbed once.
check "btrfs: a raid1 filesystem on two disks" mkfs.btrfs -q -f -L trialbtr -d raid1 -m raid1 /dev/$B1 /dev/$B2
mkdir -p /srv/trialbtr
check "btrfs: mounted at /srv/trialbtr" mount /dev/$B1 /srv/trialbtr
dd if=/dev/urandom of=/srv/trialbtr/data bs=1M count=40 status=none
sync
check "btrfs: a scrub runs and records its status" btrfs scrub start -B /srv/trialbtr

# --- LVM: a volume group on two PVs, a raid1 volume and a thin pool kept
# on the first PV, filled past the 90 % data threshold.
check "lvm: pvcreate" pvcreate -q /dev/$L1 /dev/$L2
check "lvm: vgcreate trialvg" vgcreate -q trialvg /dev/$L1 /dev/$L2
check "lvm: a raid1 volume" lvcreate -q --type raid1 -m 1 -L 64M -n mirror trialvg
check "lvm: a thin pool on the first PV" lvcreate -q -L 40M --poolmetadataspare n -T trialvg/thin /dev/$L1
check "lvm: a thin volume" lvcreate -q -V 40M -T trialvg/thin -n vol
dd if=/dev/urandom of=/dev/trialvg/vol bs=1M count=38 oflag=direct status=none
mkfs.ext4 -q -F /dev/trialvg/mirror
mkdir -p /srv/trialmirror
check "lvm: the raid1 volume mounted" mount /dev/trialvg/mirror /srv/trialmirror
lvs -a -o lv_name,segtype,data_percent,metadata_percent,sync_percent,devices trialvg | note

# --- two more volume groups, for the device classes diskyard-smart.service
# lets in for LVM: one on an mdadm raid1 (block-md) and one on a plain
# device-mapper device (block-device-mapper, as LUKS would be). Both sit on
# loop devices, which LVM never opens: it opens only the md and dm devices.
truncate -s 64M /root/md-a.img /root/md-b.img /root/dm.img
MDA=$(losetup -f --show /root/md-a.img) MDB=$(losetup -f --show /root/md-b.img) DML=$(losetup -f --show /root/dm.img)
check "md: a raid1 array on two loop devices" mdadm --create /dev/md/trialmd --run --quiet --level=1 --raid-devices=2 --metadata=1.2 "$MDA" "$MDB"
check "dm: a linear device-mapper device" dmsetup create trialdm --table "0 $(blockdev --getsz "$DML") linear $DML 0"
udevadm settle
check "lvm: a volume group on the md array" sh -c 'pvcreate -q /dev/md/trialmd && vgcreate -q trialmdvg /dev/md/trialmd && lvcreate -q -L 16M -n onmd trialmdvg'
check "lvm: a volume group on the device-mapper device" sh -c 'pvcreate -q /dev/mapper/trialdm && vgcreate -q trialdmvg /dev/mapper/trialdm && lvcreate -q -L 16M -n ondm trialdmvg'
udevadm settle

# js FILE EXPR: python over the JSON in FILE as "d"; fails and prints it when EXPR is false
js() {
	python3 - "$1" "$2" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
pool = lambda kind, name: next((p for p in d.get("pools") or [] if p["kind"] == kind and p["name"] == name), None)
src = lambda name: next(s for s in d["sources"] if s["name"] == name)
keys = [a["key"] for a in d.get("alerts") or []]
ok = eval(sys.argv[2])
if not ok:
    print(json.dumps(d, indent=1)[:4000])
sys.exit(0 if ok else 1)
PY
}

# --- read as root, from the command line
diskyard_json() { diskyard storage --json >"$1" 2>/tmp/trial.err || { cat /tmp/trial.err; return 1; }; }
install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
check "passwd writes the config" sh -c 'echo trial-admin-pass | diskyard passwd'
sed -i 's/"secure_cookies": true/"secure_cookies": false/' /etc/diskyard/config.json
check "cli: storage --json" diskyard_json /tmp/cli.json
check "cli: btrfs healthy, raid1, two named devices, a scrub" js /tmp/cli.json \
	'(p := pool("btrfs", "trialbtr")) and p["state"] == "healthy" and p["profile"] == "raid1" and sorted(m["name"] for m in p["members"]) == sorted(["'$B1'", "'$B2'"]) and p["lastCheck"]["finishedAt"] and p["mountpoint"] == "/srv/trialbtr"'
check "cli: btrfs error counters read" js /tmp/cli.json \
	'all(m["readErrors"] == 0 and m["flushErrors"] == 0 and m["generationErrors"] == 0 for m in pool("btrfs", "trialbtr")["members"])'
check "cli: the disks know their pool and by-id name" js /tmp/cli.json \
	'all(any(r["name"] == "trialbtr" for r in x["pools"]) for x in d["disks"] if x["name"] in ("'$B1'", "'$B2'"))'
check "cli: lvm read, healthy volume group with both PVs" js /tmp/cli.json \
	'(p := pool("lvm", "trialvg")) and p["state"] == "healthy" and len(p["members"]) == 2 and not src("lvm").get("note") and not src("lvm")["error"]'
check "cli: lvm volumes: raid1 mounted, thin pool fullness" js /tmp/cli.json \
	'(v := {x["name"]: x for x in pool("lvm", "trialvg")["volumes"]}) and v["mirror"]["layout"] == "raid1" and v["mirror"]["mountpoint"] == "/srv/trialmirror" and v["thin"]["layout"] == "thin-pool" and v["thin"]["dataPercent"] >= 90'
check "cli: thin pool over 90 % raises its problem" js /tmp/cli.json '"pool:lvm:trialvg:thin:thin-data-full" in keys'
check "cli: the new disk is offered" sh -c "diskyard storage add trialbtr | grep -E '^/dev/$NEW .*yes'"

check "cli: the groups on md and device-mapper are read too" js /tmp/cli.json \
	'pool("lvm", "trialmdvg")["state"] == "healthy" and pool("lvm", "trialdmvg")["state"] == "healthy"'
vgs --noheadings -o vg_name,vg_seqno trialvg trialmdvg trialdmvg >/tmp/seq.before

# --- read by the sandboxed service; LVM through diskyard-smart.service
install -m 0644 "$here/diskyard.service" "$here/diskyard-smart.service" /etc/systemd/system/
systemctl daemon-reload
check "diskyard starts under the sandboxed unit" systemctl enable --now diskyard
sleep 2
A=http://127.0.0.1:8480/api
KA=$(diskyard key add trial-viewer --role viewer 2>/dev/null)
get() { curl -s -f -H "Authorization: Bearer $KA" "$A/$1" >"$2"; }
check "service: GET /api/storage" get 'storage?refresh=1' /tmp/svc.json
check "service: btrfs read inside the sandbox, devices named (btrfs device stats works there)" js /tmp/svc.json \
	'(p := pool("btrfs", "trialbtr")) and p["state"] == "healthy" and not any(m["name"].startswith("devid") for m in p["members"]) and src("btrfs")["error"] == ""'
# The service cannot see the PVs, so that read started the helper, which ran
# vgs, pvs and lvs in its own sandbox and wrote lvm.json before smart.json.
check "service: the helper ran and succeeded" sh -c 'systemctl show -p Result --value diskyard-smart.service | grep -qx success'
check "service: the LVM report is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/lvm.json)" = "root 600"'
check "service: lvm read through the helper, no note, no error" js /tmp/svc.json \
	'(p := pool("lvm", "trialvg")) and p["state"] == "healthy" and len(p["members"]) == 2 and not src("lvm").get("note") and not src("lvm")["error"]'
# Activity, the raid1 sync and the thin figures come from device-mapper
# ioctls on /dev/mapper/control: without it every volume would read inactive
# and the percentages would be missing.
check "service: volumes active, raid1 sync, thin pool figures (device-mapper queries work in the helper)" js /tmp/svc.json \
	'(v := {x["name"]: x for x in pool("lvm", "trialvg")["volumes"]}) and all(x["active"] for x in v.values()) and v["mirror"]["syncPercent"] is not None and v["thin"]["dataPercent"] >= 90 and v["thin"]["metadataPercent"] is not None and v["mirror"]["mountpoint"] == "/srv/trialmirror"'
check "service: the thin pool problem is raised through the helper" js /tmp/svc.json '"pool:lvm:trialvg:thin:thin-data-full" in keys'
check "service: groups on md (block-md) and device-mapper (block-device-mapper) read through the helper" js /tmp/svc.json \
	'pool("lvm", "trialmdvg")["state"] == "healthy" and pool("lvm", "trialdmvg")["state"] == "healthy" and all(x["active"] for x in pool("lvm", "trialmdvg")["volumes"] + pool("lvm", "trialdmvg")["volumes"])'
check "service: the same groups as the terminal's own read" sh -c 'python3 -c "
import json
a, b = (json.load(open(f)) for f in (\"/tmp/cli.json\", \"/tmp/svc.json\"))
g = lambda d: sorted((p[\"name\"], p[\"state\"], p[\"summary\"], json.dumps(p[\"members\"], sort_keys=True), json.dumps(p[\"volumes\"], sort_keys=True)) for p in d[\"pools\"] if p[\"kind\"] == \"lvm\")
assert g(a) == g(b), (g(a), g(b))"'
check "service: no permission errors in the helper's journal" sh -c '! journalctl -u diskyard-smart.service --no-pager | grep -Ei "permission denied|operation not permitted|read-only file system"'
journalctl -u diskyard-smart.service --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -6 | note
python3 -c 'import json; print(json.dumps(json.load(open("/var/lib/diskyard/lvm.json")))[:1200])' | note
check "the helper changed no LVM metadata (seqno unchanged)" sh -c 'vgs --noheadings -o vg_name,vg_seqno trialvg trialmdvg trialdmvg >/tmp/seq.after; diff /tmp/seq.before /tmp/seq.after'
check "service: guide route for a viewer" get "storage/guide?action=add&pool=trialbtr&disk=$NEW" /tmp/guide.json
check "service: the add guide says btrfs device add" js /tmp/guide.json \
	'd["guide"]["supported"] and any(s.get("command", "").startswith("btrfs device add /dev/") for s in d["guide"]["steps"])'

# --- pull a disk from each
umount /srv/trialbtr
echo 1 >/sys/block/$B2/device/delete
udevadm settle
check "btrfs: mounts degraded without $B2" mount -o degraded /dev/$B1 /srv/trialbtr
echo 1 >/sys/block/$L2/device/delete
udevadm settle
check "cli: storage --json after pulling" diskyard_json /tmp/pulled.json
check "btrfs: degraded, one missing device, the problem raised" js /tmp/pulled.json \
	'(p := pool("btrfs", "trialbtr")) and p["state"] == "degraded" and [m["state"] for m in p["members"]].count("missing") == 1 and "pool:btrfs:trialbtr:degraded" in keys'
check "btrfs: the missing device is offered for replacing" js /tmp/pulled.json \
	'any(m["state"] == "missing" and m["name"].startswith("devid ") for m in pool("btrfs", "trialbtr")["members"])'
check "lvm: partial, a missing PV, the problem raised" js /tmp/pulled.json \
	'(p := pool("lvm", "trialvg")) and p["state"] in ("degraded", "failed") and any(m["state"] == "missing" for m in p["members"]) and ("pool:lvm:trialvg:degraded" in keys or "pool:lvm:trialvg:failed" in keys)'
check "lvm: the raid1 volume is degraded, not failed" js /tmp/pulled.json \
	'{x["name"]: x for x in pool("lvm", "trialvg")["volumes"]}["mirror"]["state"] == "degraded"'
sleep 11 # a refresh within 10 s of the last read reuses it
check "service: storage after pulling" get 'storage?refresh=1' /tmp/svc-pulled.json
check "service: the partial group through the helper, a missing PV, the problem raised" js /tmp/svc-pulled.json \
	'(p := pool("lvm", "trialvg")) and any(m["state"] == "missing" for m in p["members"]) and ("pool:lvm:trialvg:degraded" in keys or "pool:lvm:trialvg:failed" in keys)'
python3 -c 'import json; d=json.load(open("/tmp/pulled.json")); [print(p["kind"], p["name"], p["state"], p["summary"]) for p in d["pools"]]; [print(" ", x) for x in d["problems"]]' | note

# --- the LVM guide says it is not worked out
LVMEMBER=$(python3 -c 'import json; d=json.load(open("/tmp/pulled.json")); print(next(m["name"] for p in d["pools"] if p["name"] == "trialvg" for m in p["members"] if m["state"] == "missing"))')
check "lvm: replace guide says it writes no LVM steps" sh -c "diskyard storage replace lvm:trialvg '$LVMEMBER' $NEW | grep -q 'does not write out LVM steps'"

# --- run the printed Btrfs replace, as a person would
MISSING=$(python3 -c 'import json; d=json.load(open("/tmp/pulled.json")); print(next(m["name"] for p in d["pools"] if p["name"] == "trialbtr" for m in p["members"] if m["state"] == "missing"))')
diskyard storage replace trialbtr "$MISSING" $NEW | note
check "guide: replace steps as JSON" sh -c "diskyard storage replace --json trialbtr '$MISSING' $NEW >/tmp/steps.json"
python3 -c 'import json; [print(s["command"]) for s in json.load(open("/tmp/steps.json"))["guide"]["steps"] if s.get("command") and not s.get("optional")]' >/tmp/commands
check "guide: the commands are the expected ones" sh -c "grep -q '^btrfs replace start [0-9]* /dev/disk/by-id/.* /srv/trialbtr\$' /tmp/commands && grep -qx 'btrfs replace status /srv/trialbtr' /tmp/commands && grep -qx 'btrfs balance start -dconvert=raid1,soft -mconvert=raid1,soft /srv/trialbtr' /tmp/commands"
while read -r cmd; do
	# Each line is one command for a root shell; that is how a person runs it.
	check "run: $cmd" sh -c "$cmd"
done </tmp/commands
check "cli: storage --json after the replace" diskyard_json /tmp/after.json
check "btrfs: healthy again, the new disk a member, nothing missing" js /tmp/after.json \
	'(p := pool("btrfs", "trialbtr")) and p["state"] == "healthy" and "'$NEW'" in [m["name"] for m in p["members"]] and "pool:btrfs:trialbtr:degraded" not in keys'
check "btrfs: no chunk left with a single copy" sh -c '! btrfs filesystem df /srv/trialbtr | grep -Eq "^(Data|Metadata|System), single"'
check "btrfs: the data reads back" sh -c 'cat /srv/trialbtr/data >/dev/null'

# --- a PV on a loop device: the helper's sandbox does not let loop devices
# in, so it names the device and reads no LVM, rather than letting vgs call
# the PV missing and raise a false problem.
truncate -s 64M /root/loop.img
LP=$(losetup -f --show /root/loop.img)
check "lvm: a volume group on a loop device" sh -c "pvcreate -q $LP && vgcreate -q trialloopvg $LP"
udevadm settle
sleep 11
check "service: storage with a PV on a loop device" get 'storage?refresh=1' /tmp/svc-loop.json
check "service: the helper names the loop device it can't open, and shows no group" js /tmp/svc-loop.json \
	'"diskyard-smart.service can\x27t open '"$LP"'" in src("lvm")["error"] and pool("lvm", "trialvg") is None and not any(k.startswith("pool:lvm:") for k in keys)'
vgremove -qf trialloopvg >/dev/null; pvremove -qf "$LP" >/dev/null; losetup -d "$LP"
udevadm settle

check "service still running" systemctl is-active diskyard
check "no internal error in the journal" sh -c '! journalctl --no-pager -u diskyard | grep -i "internal error"'
echo "--- diskyard journal"
journalctl -u diskyard --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -10 | note
echo "=== $PRETTY_NAME: $passes passed, $fails failed"
[ "$fails" -eq 0 ]
