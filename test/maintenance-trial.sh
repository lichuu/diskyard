#!/bin/sh
# A trial of diskyard's routine operations on a real machine: an md raid1
# check (with a corrupted member), SnapRAID sync and scrub with the delete
# guard (Debian and Ubuntu), and a ZFS scrub (Ubuntu), started and stopped
# through the API by the sandboxed service and run by
# diskyard-maintenance@.service, and one started by the schedule.
#
# Run as root on a FRESH throwaway VM, with the diskyard binary and the unit
# files next to this script; never on a machine you keep. It makes loop
# devices, an md array, ext4 filesystems and a ZFS pool, and writes garbage
# into one md member and one ZFS vdev on purpose.
#
#   DISKYARD_TRIAL_SCRIPT=maintenance-trial.sh DISKYARD_TRIAL_MEMORY=2048 \
#   DISKYARD_TRIAL_PVE=root@host ./test/proxmox-trial.sh debian ubuntu arch
set -u
here=$(cd "$(dirname "$0")" && pwd)
fails=0
ok() { echo "PASS  $1"; }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
skip() { echo "SKIP  $1"; }
check() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then ok "$name"; else bad "$name"; sed 's/^/      /' /tmp/trial.out | tail -12; fi
}
refuse() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then bad "$name (it succeeded)"; sed 's/^/      /' /tmp/trial.out | tail -6; else ok "$name"; fi
}

. /etc/os-release
echo "=== $PRETTY_NAME, kernel $(uname -r)"
SNAPRAID=yes ZFS=no
case "$ID" in
debian | ubuntu)
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq >/dev/null
	apt-get install -y -qq --no-install-recommends curl python3 ca-certificates mdadm e2fsprogs snapraid >/dev/null 2>&1 ||
		apt-get install -y -qq --no-install-recommends curl python3 ca-certificates mdadm e2fsprogs >/dev/null
	if [ "$ID" = ubuntu ]; then
		ZFS=yes
		apt-get install -y -qq --no-install-recommends zfsutils-linux >/dev/null 2>&1
		modprobe zfs 2>/dev/null || { apt-get install -y -qq "linux-modules-extra-$(uname -r)" >/dev/null 2>&1; modprobe zfs; }
	fi
	;;
arch)
	pacman -Sy --noconfirm --needed curl python mdadm e2fsprogs >/dev/null
	SNAPRAID=no
	;;
*) echo "unknown system $ID"; exit 2 ;;
esac
if [ "$SNAPRAID" = yes ]; then
	check "snapraid is installed" sh -c 'command -v snapraid && snapraid --version'
	command -v snapraid >/dev/null || SNAPRAID=no
else
	skip "SnapRAID: Arch has it only in the AUR, and this trial builds nothing from source"
fi
[ "$ZFS" = yes ] || skip "ZFS: only Ubuntu ships the module with its kernel; DKMS builds are not tried here"

# --- the pools
# md0: raid1 over two loop devices. --assume-clean is honest here: both
# files are all zeros, so the halves already agree.
truncate -s 256M /srv/md-a.img /srv/md-b.img
MDA=$(losetup --find --show /srv/md-a.img)
MDB=$(losetup --find --show /srv/md-b.img)
check "md: a raid1 array md0 on two loop devices" sh -c "mdadm --create /dev/md0 --level=1 --raid-devices=2 --metadata=1.2 --assume-clean --run $MDA $MDB && grep -q '^md0 : active raid1' /proc/mdstat"
dd if=/dev/urandom of=/dev/md0 bs=1M count=120 oflag=direct status=none

if [ "$SNAPRAID" = yes ]; then
	# SnapRAID on three ext4 filesystems: two data disks and a parity disk.
	for d in disk1 disk2 parity; do
		truncate -s 400M /srv/$d.img
		mkfs.ext4 -q -F /srv/$d.img
		mkdir -p /srv/$d
		mount -o loop /srv/$d.img /srv/$d
	done
	SR1DEV=$(findmnt -n -o SOURCE /srv/disk1)
	mkdir -p /var/snapraid
	cat >/etc/snapraid.conf <<'EOF'
parity /srv/parity/snapraid.parity
content /var/snapraid/snapraid.content
content /srv/disk2/snapraid.content
data d1 /srv/disk1/
data d2 /srv/disk2/
exclude /lost+found/
EOF
	mkdir -p /srv/disk1/photos /srv/disk2/docs
	for i in $(seq 80); do head -c 20000 /dev/urandom >/srv/disk1/photos/p$i.jpg; done
	for i in $(seq 40); do head -c 50000 /dev/urandom >/srv/disk2/docs/d$i.pdf; done
fi

if [ "$ZFS" = yes ]; then
	truncate -s 512M /srv/z1.img /srv/z2.img
	check "zfs: a mirrored pool ttank on two files" zpool create -f ttank mirror /srv/z1.img /srv/z2.img
	dd if=/dev/urandom of=/ttank/data.bin bs=1M count=150 status=none
	sync
fi

# --- diskyard
install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
install -m 0644 "$here/diskyard.service" "$here/diskyard-maintenance@.service" /etc/systemd/system/
check "passwd writes the config" sh -c 'echo trial-admin-pass | diskyard passwd'
sed -i 's/"secure_cookies": true/"secure_cookies": false/' /etc/diskyard/config.json
setmaint() { # setmaint JSON: the config's maintenance list
	python3 - "$1" <<'PY'
import json, sys
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["maintenance"] = json.loads(sys.argv[1])
json.dump(c, open(p, "w"), indent=2)
PY
}
# Every block of SnapRAID scrubbed at once, so a scrub has work to do.
SRM='{"pool":"snapraid","operation":"sync","schedule":{"at":"01:30"}},{"pool":"snapraid","operation":"scrub","schedule":{"at":"04:00","days":["sun"]},"scrub_percent":100,"scrub_older_than_days":0}'
[ "$SNAPRAID" = yes ] && BASE="$SRM," || BASE=""
setmaint "[$BASE{\"pool\":\"md0\",\"operation\":\"check\",\"schedule\":{\"at\":\"05:00\",\"day_of_month\":15}}]"
systemctl daemon-reload
check "diskyard starts under the sandboxed unit" systemctl enable --now diskyard
sleep 2
A=http://127.0.0.1:8480/api
KA=$(diskyard key add trial-admin --role admin 2>/dev/null)
KV=$(diskyard key add trial-viewer --role viewer 2>/dev/null)
code() { # code METHOD PATH [BODY] [KEY]: the HTTP status; the body in /tmp/resp.json
	curl -s -o /tmp/resp.json -w '%{http_code}' -X "$1" -H "Authorization: Bearer ${4:-$KA}" -H 'Content-Type: application/json' ${3:+--data "$3"} "$A/$2"
}
start() { # start POOL OP [BODY]: 202 or say why not
	c=$(code POST "storage/pools/$1/$2" "${3:-}")
	[ "$c" = 202 ] || { echo "$c $(cat /tmp/resp.json)"; return 1; }
}
# pv POOL OP EXPR: python over the pool "p", its operation "o", o's last
# run "r" and the running operation "run"
pv() {
	curl -s -H "Authorization: Bearer $KA" "$A/storage" >/tmp/storage.json
	python3 - "$1" "$2" "$3" <<'PY'
import json, sys
d = json.load(open("/tmp/storage.json"))
ps = [x for x in d.get("pools") or [] if x["name"] == sys.argv[1]]
if not ps:
    print("no pool", sys.argv[1], "in", [x["name"] for x in d.get("pools") or []], d.get("sources"))
    sys.exit(1)
p = ps[0]
o = ([x for x in p.get("operations") or [] if x["name"] == sys.argv[2]] or [{}])[0]
r = o.get("lastRun") or {}
run = p.get("running") or {}
print("running:", run.get("operation"), run.get("step"), run.get("percent"), "| last:", r.get("outcome"), r.get("trigger"), r.get("by"), r.get("numbers"), r.get("result"),
      "| canStart:", o.get("canStart"), o.get("reason"), "| errors:", o.get("startError"), p.get("maintenanceError"))
sys.exit(0 if eval(sys.argv[3]) else 1)
PY
}
# wait_unit INSTANCE: until the unit has started and then ended
wait_unit() {
	sleep 2
	for i in $(seq ${2:-150}); do
		s=$(systemctl show -p ActiveState --value "diskyard-maintenance@$1.service")
		[ "$s" = activating ] || [ "$s" = deactivating ] || { sleep 1; return 0; }
		sleep 2
	done
	return 1
}
want() { # want STATUS METHOD PATH [BODY] [KEY] [TEXT]: that status, and TEXT in the body
	c=$(code "$2" "$3" "${4:-}" "${5:-}")
	[ "$c" = "$1" ] || { echo "got $c: $(cat /tmp/resp.json)"; return 1; }
	[ -z "${6:-}" ] || grep -q "$6" /tmp/resp.json || { cat /tmp/resp.json; return 1; }
}
hist() { # hist POOL EXPR: python over the pool's history "runs", newest first
	code GET "storage/pools/$1/history" >/dev/null
	python3 -c "import json,sys; runs=json.load(open('/tmp/resp.json'))['runs']; print([(x['operation'], x['trigger'], x['outcome']) for x in runs[:4]]); sys.exit(0 if eval(sys.argv[1]) else 1)" "$2"
}
# health_wait KEY yes|no: until KEY is (or is not) among /api/health's
# problems; the health answer is reused for 15 s, so allow 40
health_wait() {
	for i in $(seq 20); do
		if health "$1" >/dev/null 2>&1; then [ "$2" = yes ] && break; else [ "$2" = no ] && break; fi
		sleep 2
	done
	if health "$1"; then [ "$2" = yes ]; else [ "$2" = no ]; fi
}
health() { # health KEY: is KEY among /api/health's problems
	curl -s -H "Authorization: Bearer $KA" "$A/health" | python3 -c "import json,sys; k=[p['key'] for p in json.load(sys.stdin)['problems']]; print(k); sys.exit(0 if sys.argv[1] in k else 1)" "$1"
}

echo "--- what the console offers"
check "md0 is listed and offers a check" pv md0 check 'o.get("canStart") is True and o.get("schedule") is not None'
check "pool list says the same" sh -c 'diskyard pool list | grep md0'
check "a viewer key may read the history" want 200 GET storage/pools/md0/history "" "$KV"
check "a viewer key may not start a check" want 403 POST storage/pools/md0/check "" "$KV"
check "a ZFS-only operation on md0 is refused as invalid" want 422 POST storage/pools/md0/scrub "" "" "md0 offers check, not scrub"
check "an unknown pool is not found" want 404 POST storage/pools/nosuchpool/scrub
check "sync anyway on an md check is refused" want 422 POST storage/pools/md0/check '{"force":true}'

echo "--- md: a check started and stopped through the API"
echo 2000 >/sys/block/md0/md/sync_speed_max
check "start is accepted" start md0 check
for i in $(seq 30); do pv md0 check 'run.get("operation") == "check" and (run.get("percent") or 0) > 0' >/dev/null 2>&1 && break; sleep 1; done
check "the page shows it running, with a percent" pv md0 check 'run.get("operation") == "check" and run.get("percent") is not None'
check "the kernel is checking" grep -qx check /sys/block/md0/md/sync_action
check "a second start is refused as running" want 409 POST storage/pools/md0/check
check "stop is accepted" want 202 POST storage/pools/md0/stop
wait_unit mdadm-check-md0
check "the run is recorded as stopped, at a percent" pv md0 check 'r.get("outcome") == "stopped" and "stopped at" in r.get("result", "") and "stopped at 0%" not in r.get("result", "") and r.get("by") == "key:trial-admin"'
check "the kernel is idle again" grep -qx idle /sys/block/md0/md/sync_action

echo "--- md: a check to the end"
echo system >/sys/block/md0/md/sync_speed_max
check "start is accepted" start md0 check
wait_unit mdadm-check-md0
check "it finished with no mismatches" pv md0 check 'r.get("outcome") == "ok" and r.get("numbers", {}).get("mismatchCount") == 0'
check "the history has both runs" hist md0 '[x["outcome"] for x in runs[:2]] == ["ok", "stopped"]'
check "the log shows the sysfs write" want 200 GET "storage/pools/md0/log?operation=check" "" "" sync_action
journalctl -u 'diskyard-maintenance@mdadm-check-md0' --no-pager | cut -d' ' -f6- | cut -c1-200 | tail -8 | sed 's/^/      /'

echo "--- md: a corrupted member"
dd if=/dev/urandom of="$MDB" bs=1M seek=40 count=2 oflag=direct conv=notrunc status=none
check "start is accepted" start md0 check
wait_unit mdadm-check-md0
check "the check counts the mismatched sectors" pv md0 check 'r.get("outcome") == "errors" and r.get("numbers", {}).get("mismatchCount", 0) > 0 and "never repairs" in r.get("result", "")'
check "the mismatch count is what the kernel says" sh -c 'cat /sys/block/md0/md/mismatch_cnt; [ "$(cat /sys/block/md0/md/mismatch_cnt)" -gt 0 ]'
check "and it is an alert" health_wait maintenance:md0:check:errors yes
check "diskyard did not repair it" grep -qx idle /sys/block/md0/md/sync_action

if [ "$SNAPRAID" = yes ]; then
	echo "--- SnapRAID: sync, then scrub"
	check "the first sync is accepted" start snapraid sync
	wait_unit snapraid-sync-snapraid
	check "it synced every file" pv snapraid sync 'r.get("outcome") == "ok" and r.get("numbers", {}).get("added", 0) >= 120'
	check "the parity file exists" test -s /srv/parity/snapraid.parity
	check "both content files exist" sh -c 'test -s /var/snapraid/snapraid.content && test -s /srv/disk2/snapraid.content'
	check "the pool reads healthy, from diskyard's own run" pv snapraid sync 'p.get("state") == "healthy" and "never runs snapraid status" in p.get("summary", "")'
	check "a scrub is accepted" start snapraid scrub
	wait_unit snapraid-scrub-snapraid
	check "the scrub checked the array and found nothing wrong" pv snapraid scrub 'r.get("outcome") == "ok" and "no errors" in r.get("result", "")'
	check "the scrub ran with the configured percent and age" want 200 GET "storage/pools/snapraid/log?operation=scrub" "" "" "scrub -p 100 -o 0"
	check "a second sync with nothing new is accepted" start snapraid sync
	wait_unit snapraid-sync-snapraid
	check "and says so" pv snapraid sync '"nothing changed" in r.get("result", "")'

	echo "--- SnapRAID: the delete guard"
	rm /srv/disk1/photos/p1*.jpg /srv/disk1/photos/p2*.jpg /srv/disk1/photos/p3*.jpg /srv/disk1/photos/p4*.jpg /srv/disk1/photos/p5*.jpg /srv/disk1/photos/p6*.jpg
	echo "      $(ls /srv/disk1/photos | wc -l) of 80 photos left"
	check "a sync is accepted" start snapraid sync
	wait_unit snapraid-sync-snapraid
	check "the sync is refused for the removed files" pv snapraid sync 'r.get("outcome") == "refused" and "more than the 50 allowed" in r.get("result", "") and r.get("numbers", {}).get("removed", 0) > 50'
	check "the refusal is an alert" health_wait maintenance:snapraid:sync:failed yes
	check "a viewer key may not sync anyway" want 403 POST storage/pools/snapraid/sync '{"force":true}' "$KV"
	check "sync anyway is accepted" start snapraid sync '{"force":true}'
	wait_unit snapraid-sync-snapraid
	check "sync anyway synced, and says who" pv snapraid sync 'r.get("outcome") == "ok" and r.get("force") is True and r.get("by") == "key:trial-admin"'
	# The md0 check alert stays: the last check of md0 found the mismatches
	# made on purpose above, and nothing repaired them.
	check "the refusal's alert cleared once a sync worked" health_wait maintenance:snapraid:sync:failed no
	check "the audit log names sync anyway" grep -rq '"action":"pool.sync.force"' /var/lib/diskyard/

	echo "--- SnapRAID: a data disk that is not mounted"
	umount /srv/disk1
	check "a sync is accepted" start snapraid sync
	wait_unit snapraid-sync-snapraid
	check "the sync is refused before snapraid runs" pv snapraid sync 'r.get("outcome") == "refused" and "isn\x27t mounted" in r.get("result", "")'
	mount -o loop /srv/disk1.img /srv/disk1
	SR1DEV=$(findmnt -n -o SOURCE /srv/disk1)

	echo "--- SnapRAID: a restart of diskyard during a sync"
	head -c 120000000 /dev/urandom >/srv/disk1/big.bin
	mkdir -p /run/systemd/system/diskyard-maintenance@snapraid-sync-snapraid.service.d
	printf '[Service]\nIOReadBandwidthMax=%s 2M\n' "$SR1DEV" >/run/systemd/system/diskyard-maintenance@snapraid-sync-snapraid.service.d/slow.conf
	systemctl daemon-reload
	# The new file is still in the page cache, where the throttle cannot
	# reach; drop it so snapraid reads the disk.
	sync; echo 3 >/proc/sys/vm/drop_caches
	check "a sync is accepted" start snapraid sync
	for i in $(seq 60); do pv snapraid sync 'run.get("step") == "syncing"' >/dev/null 2>&1 && break; sleep 1; done
	check "the page shows it syncing" pv snapraid sync 'run.get("step") == "syncing"'
	# Hold snapraid still across the restart, so what is proved does not
	# depend on how slow the throttled disk is.
	pkill -STOP -x snapraid
	systemctl restart diskyard; sleep 3
	check "the sync outlives a restart of diskyard" sh -c 'systemctl show -p ActiveState --value diskyard-maintenance@snapraid-sync-snapraid.service | grep -qx activating && pgrep -x snapraid'
	check "and diskyard still shows it running" pv snapraid sync 'run.get("operation") == "sync" and run.get("step") == "syncing"'
	pkill -CONT -x snapraid
	wait_unit snapraid-sync-snapraid 200
	check "it finished and was recorded" pv snapraid sync 'r.get("outcome") == "ok" and r.get("trigger") == "manual"'
	rm -r /run/systemd/system/diskyard-maintenance@snapraid-sync-snapraid.service.d
	systemctl daemon-reload
fi

if [ "$ZFS" = yes ]; then
	echo "--- ZFS: a scrub, and a scrub that repairs a damaged vdev"
	check "the sandboxed service sees the pool (/dev/zfs is let in)" pv ttank scrub 'o.get("canStart") is True'
	check "a scrub is accepted" start ttank scrub
	wait_unit zfs-scrub-ttank
	check "it finished with no errors" pv ttank scrub 'r.get("outcome") == "ok" and r.get("numbers", {}).get("errors") == 0'
	check "zpool agrees" sh -c 'zpool status ttank | grep -q "scrub repaired 0B"'
	# Garbage over most of one side of the mirror, clear of the labels at both ends.
	dd if=/dev/urandom of=/srv/z2.img bs=1M seek=10 count=380 conv=notrunc status=none
	check "a second scrub is accepted" start ttank scrub
	wait_unit zfs-scrub-ttank
	check "it found the damage, repaired it, and says so" pv ttank scrub 'r.get("outcome") == "errors" and r.get("numbers", {}).get("repairedBytes", 0) > 0 and "zpool clear" in r.get("result", "")'
	echo "      zpool status after the repairing scrub (expected: repaired, CKSUM counts, no data errors):"
	zpool status ttank | sed 's/^/      /' | head -20
	check "the data is whole (the mirror repaired it)" sh -c 'zpool status ttank | grep -q "errors: No known data errors" && cat /ttank/data.bin >/dev/null'
fi

echo "--- the schedule"
AT=$(date -d '+2 minutes' +%H:%M)
setmaint "[$BASE{\"pool\":\"md0\",\"operation\":\"check\",\"schedule\":{\"at\":\"$AT\"}}]"
systemctl restart diskyard
echo "      scheduled for $AT, now $(date +%H:%M:%S)"
for i in $(seq 100); do pv md0 check 'r.get("trigger") == "schedule" and r.get("outcome") in ("ok", "errors")' >/dev/null 2>&1 && break; sleep 3; done
check "diskyard started the check on its schedule" pv md0 check 'r.get("trigger") == "schedule" and r.get("outcome") in ("ok", "errors") and r.get("by") == ""'
check "the next run is tomorrow" pv md0 check 'o.get("nextRun") is not None'
sleep 70
check "it ran once, not again a minute later" hist md0 'len([x for x in runs if x["trigger"] == "schedule"]) == 1'

echo "--- md: a degraded array is not checked"
mdadm /dev/md0 --fail "$MDB" >/dev/null 2>&1
sleep 1
check "the page says why it cannot start" pv md0 check 'o.get("canStart") is False and "degraded" in o.get("reason", "")'
check "a start is refused as invalid" want 422 POST storage/pools/md0/check "" "" degraded
refuse "by hand, the run refuses too" diskyard pool check md0
check "and records the refusal" hist md0 'runs[0]["outcome"] == "refused" and runs[0]["trigger"] == "manual"'

echo "--- a unit diskyard cannot start says so"
systemctl stop diskyard
mv /etc/systemd/system/diskyard-maintenance@.service /root/unit.away; systemctl daemon-reload
mdadm /dev/md0 --remove "$MDB" >/dev/null 2>&1; mdadm /dev/md0 --add "$MDB" >/dev/null 2>&1
for i in $(seq 60); do grep -qx idle /sys/block/md0/md/sync_action && [ "$(cat /sys/block/md0/md/degraded)" = 0 ] && break; sleep 2; done
systemctl start diskyard; sleep 2
check "start says the unit is not installed" want 503 POST storage/pools/md0/check "" "" "diskyard-maintenance@.service is not installed"
mv /root/unit.away /etc/systemd/system/diskyard-maintenance@.service; systemctl daemon-reload

check "service still running" systemctl is-active diskyard
refuse "no internal error in any journal" sh -c 'journalctl --no-pager -u diskyard -u "diskyard-maintenance@*" | grep -i "internal"'
refuse "no sandbox denials in the diskyard journal" sh -c 'journalctl -u diskyard --no-pager | grep -Ei "permission denied|operation not permitted|read-only file system"'
echo "--- diskyard journal"
journalctl -u diskyard --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -20
echo "=== $PRETTY_NAME: $fails failed"
[ "$fails" -eq 0 ]
