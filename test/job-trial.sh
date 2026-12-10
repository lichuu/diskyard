#!/bin/sh
# A trial of diskyard's backup jobs on a real machine: a restic job with an
# LVM thin snapshot, folders fetched over SSH, a must-not-be-empty guard,
# retention, a test restore and a heartbeat, started by the sandboxed service
# and run by its own unit; then files got back from the backup into a share,
# in diskyard-backup-restore@, and a restore stopped part way; then cloud
# mirrors with rclone in diskyard-mirror@, one stopped part way.
#
# Run as root on a FRESH throwaway VM, with the diskyard binary and the unit
# files next to this script; never on a machine you keep.
#
#   DISKYARD_TRIAL_SCRIPT=job-trial.sh DISKYARD_TRIAL_PVE=root@host \
#   ./test/proxmox-trial.sh debian ubuntu arch
set -u
here=$(cd "$(dirname "$0")" && pwd)
fails=0
ok() { echo "PASS  $1"; }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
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
case "$ID" in
debian | ubuntu)
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq >/dev/null
	apt-get install -y -qq --no-install-recommends curl python3 ca-certificates restic rclone rsync lvm2 thin-provisioning-tools openssh-client samba >/dev/null
	;;
arch)
	pacman -Sy --noconfirm --needed curl python restic rclone rsync lvm2 thin-provisioning-tools openssh samba >/dev/null
	;;
*) echo "unknown system $ID"; exit 2 ;;
esac
echo "=== $(restic version)"

# --- what the job backs up
# 1. a thin volume with a mounted filesystem, as a container's disk would be
truncate -s 3G /srv/pv.img
LOOP=$(losetup --find --show /srv/pv.img)
check "lvm: a volume group with a thin pool and a thin volume" sh -c "pvcreate -q $LOOP && vgcreate -q tvg $LOOP && lvcreate -q -L 2G -T tvg/pool && lvcreate -q -V 1G -T tvg/pool -n vm-102-disk-0 && mkfs.ext4 -q /dev/tvg/vm-102-disk-0"
mkdir -p /srv/ct102 && mount /dev/tvg/vm-102-disk-0 /srv/ct102
echo "inside the container" >/srv/ct102/app.conf
# 2. a "NAS" reached over SSH: this machine, by key
mkdir -p /root/.ssh /srv/nas/gamesaves /srv/nas/backups/ab_20260101 /srv/nas/backups/ab_20260201
echo save >/srv/nas/gamesaves/slot1.sav
echo old >/srv/nas/backups/ab_20260101/appdata.tar
echo new >/srv/nas/backups/ab_20260201/appdata.tar
[ -f /root/.ssh/id_ed25519 ] || ssh-keygen -q -t ed25519 -N '' -f /root/.ssh/id_ed25519
cat /root/.ssh/id_ed25519.pub >>/root/.ssh/authorized_keys
ssh-keyscan -t ed25519 localhost 2>/dev/null >>/root/.ssh/known_hosts
check "ssh to the pretend NAS works by key" ssh -o BatchMode=yes root@localhost true
# 3. plain folders; photos must never be empty
mkdir -p /srv/photos /srv/etc-copy
head -c 5000 /dev/urandom >/srv/photos/one.jpg
head -c 9000 /dev/urandom >/srv/photos/two.jpg
echo conf >/srv/etc-copy/fstab
echo junk >/srv/etc-copy/scratch.tmp

# --- a stand-in for Gatus's external-endpoint API: it records what it is sent
cat >/tmp/gatus.py <<'PY'
import http.server
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        open("/tmp/gatus.out", "a").write(self.path + " auth=" + self.headers.get("Authorization", "") + "\n")
        self.send_response(200); self.end_headers(); self.wfile.write(b"{}")
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", 9912), H).serve_forever()
PY
python3 /tmp/gatus.py & gatuspid=$!
: >/tmp/gatus.out

# --- diskyard and the job
install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
install -m 0644 "$here/diskyard.service" "$here/diskyard-backup@.service" "$here/diskyard-backup-verify@.service" "$here/diskyard-backup-ssh@.service" "$here/diskyard-backup-restore@.service" "$here/diskyard-mirror@.service" /etc/systemd/system/
check "passwd writes the config" sh -c 'echo trial-admin-pass | diskyard passwd'
sed -i 's/"secure_cookies": true/"secure_cookies": false/' /etc/diskyard/config.json
# "export" lines, as a file written for a shell script has them
printf 'export RESTIC_PASSWORD=trial-restic-pass\nGATUS_URL=http://127.0.0.1:9912\nexport GATUS_TOKEN=trial-gatus-token\n' >/etc/diskyard/nightly.env
chmod 600 /etc/diskyard/nightly.env
mkdir -p /srv/restic-job
check "restic: make the repository" env RESTIC_PASSWORD=trial-restic-pass restic -q -r /srv/restic-job init
setjob() { # setjob KEY=JSON ... : write the job, with these fields changed
	python3 - "$@" <<'PY'
import json, sys
job = {
    "schedule": {"at": "03:00"}, "host": "trialhost", "tags": ["nightly"],
    "sources": [
        {"path": "/srv/etc-copy"},
        {"path": "/srv/photos", "require_content": True},
        {"lvm_snapshot": "tvg/vm-102-disk-0", "mount": "/mnt/restic-snap/ct102"},
        {"pull": "root@localhost:/srv/nas/gamesaves/", "into": "/var/lib/restic-staging/nas/gamesaves"},
        {"pull": "root@localhost:/srv/nas/backups/ab_*", "pick": "latest", "into": "/var/lib/restic-staging/nas/appdata"},
    ],
    "excludes": ["*.tmp"],
    "retention": {"keep_last": 2, "prune_on": "daily", "max_unused": "10%"},
    "verify": {"schedule": {"at": "12:00", "day_of_month": 1}, "read_data_subset": "50%", "restore_sample": True, "sample_under": ["/srv/photos"]},
    "heartbeat": {"kind": "gatus", "url_env": "GATUS_URL", "token_env": "GATUS_TOKEN", "endpoint": "backups_nightly", "verify_endpoint": "backups_nightly-verify"},
}
for a in sys.argv[1:]:
    k, v = a.split("=", 1)
    job[k] = json.loads(v)
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["backups"] = [{"name": "nightly", "kind": "restic", "repository": "/srv/restic-job", "env_file": "/etc/diskyard/nightly.env", "max_age_hours": 36, "host": "trialhost", "job": job}]
json.dump(c, open(p, "w"), indent=2)
PY
}
setjob
systemctl daemon-reload
check "diskyard starts under the sandboxed unit" systemctl enable --now diskyard
sleep 2
A=http://127.0.0.1:8480/api
KA=$(diskyard key add trial-admin --role admin 2>/dev/null)
KV=$(diskyard key add trial-viewer --role viewer 2>/dev/null)
bk() { curl -s -H "Authorization: Bearer $KA" "$A/$1"; }
post() { curl -s -o /tmp/post.out -w '%{http_code}' -X POST -H "Authorization: Bearer ${2:-$KA}" "$A/$1"; }
# j EXPR: python expression over the job view "j" (and the whole entry "b")
j() {
	bk backups >/tmp/backups.json
	python3 - "$1" <<'PY'
import json, sys
d = json.load(open("/tmp/backups.json"))
b = [x for x in d["backups"] if x["name"] == "nightly"][0]
j = b["job"]
r = j.get("lastRun") or {}
v = j.get("lastVerify") or {}
print("run:", r.get("state"), r.get("trigger"), r.get("step"), "|", r.get("error"), "| verify:", v.get("state"), v.get("sampledFile"), v.get("error"), "| job error:", j.get("error"), j.get("startError"))
sys.exit(0 if eval(sys.argv[1]) else 1)
PY
}
wait_idle() { for i in $(seq ${1:-90}); do bk backups | grep -q '"running":true' || return 0; sleep 2; done; return 1; }
# snaps: how many snapshots the repository holds (a script, so "sh -c" finds it)
printf '%s\n' '#!/bin/sh' "RESTIC_PASSWORD=trial-restic-pass restic -r /srv/restic-job snapshots --json | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))'" >/usr/local/bin/snaps
chmod +x /usr/local/bin/snaps
R="env RESTIC_PASSWORD=trial-restic-pass restic -r /srv/restic-job"

echo "--- plan"
check "plan prints the steps" sh -c 'diskyard backup plan nightly | tee /tmp/plan.out | grep -q lvcreate && grep -q "restic" /tmp/plan.out && grep -q rsync /tmp/plan.out'
sed 's/^/      /' /tmp/plan.out | head -40
refuse "plan shows no secret" grep -E "trial-restic-pass|trial-gatus-token" /tmp/plan.out
check "plan changed nothing" sh -c '[ "$(snaps)" = 0 ] && ! lvs tvg/diskyard-nightly-vm-102-disk-0 >/dev/null 2>&1'
check "backup list names the job" sh -c 'diskyard backup list | grep -q nightly'

echo "--- the SSH test: the sandboxed service starts diskyard-backup-ssh@nightly, which uses root's key"
# post is a function of this script, so it runs here and "sh -c" checks
# the status it printed and the answer it left in /tmp/post.out.
cat >/tmp/sshtest.py <<'PY'
import json, sys
d = json.load(open("/tmp/post.out"))
print(d)
r = d["results"]
if sys.argv[1] == "ok":
    sys.exit(0 if len(r) == 2 and all(x["ok"] for x in r) else 1)
sys.exit(0 if not r[0]["ok"] and "host key" in r[0]["error"] and not r[1]["ok"] and "does not exist" in r[1]["error"] else 1)
PY
code=$(post backups/nightly/test-ssh "$KV")
check "a viewer key may not test SSH" sh -c "cat /tmp/post.out; [ '$code' = 403 ]"
code=$(post backups/nightly/test-ssh)
check "API: both pull sources answer" sh -c "[ '$code' = 200 ] && python3 /tmp/sshtest.py ok || { echo 'status $code'; cat /tmp/post.out; false; }"
# Result reads "success" for a unit that never ran too, so the journal
# must show it ran.
check "it ran in its own unit" sh -c 'systemctl show -p Result --value diskyard-backup-ssh@nightly.service | grep -qx success && journalctl -q --no-pager -u diskyard-backup-ssh@nightly.service | tee /dev/stderr | grep -q "Finished\|Deactivated successfully"'
check "its result is private to root" sh -c 'test "$(stat -c "%U %a" /var/lib/diskyard/backup/nightly/ssh-test.json)" = "root 600"'
check "CLI: test-ssh" sh -c 'diskyard backup test-ssh nightly | tee /dev/stderr | grep -c "^ok" | grep -qx 2'
check "the test is in the audit log" sh -c 'diskyard log -n 20 --json | grep -q backup.test-ssh'
# A host whose key is not known, and a folder that is not there.
setjob 'sources=[{"path": "/srv/etc-copy"}, {"pull": "root@127.0.0.2:/srv/nas/gamesaves/", "into": "/var/lib/restic-staging/x"}, {"pull": "root@localhost:/srv/nas/nothing-here/", "into": "/var/lib/restic-staging/y"}]'
systemctl restart diskyard; sleep 2
code=$(post backups/nightly/test-ssh)
check "API: an unknown host key and a missing folder are each named" sh -c "[ '$code' = 200 ] && python3 /tmp/sshtest.py failed || { echo 'status $code'; cat /tmp/post.out; false; }"
refuse "the test added no host key" grep -q 127.0.0.2 /root/.ssh/known_hosts
check "CLI: test-ssh exits non-zero when a source fails" sh -c '! diskyard backup test-ssh nightly'
setjob
systemctl restart diskyard; sleep 2

echo "--- a run started from the API"
check "a viewer key may not start a run" sh -c '[ "$(curl -s -o /dev/null -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KV"'" '$A'/backups/nightly/run)" = 403 ]'
check "run now is accepted" sh -c '[ "$(curl -s -o /tmp/post.out -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KA"'" '$A'/backups/nightly/run)" = 202 ] || { cat /tmp/post.out; false; }'
sleep 1
wait_idle
check "the run worked" j 'r.get("state") == "ok" and r.get("trigger") == "manual" and r.get("summary", {}).get("filesNew", 0) > 0'
journalctl -u 'diskyard-backup@nightly' --no-pager | cut -d' ' -f6- | cut -c1-200 | tail -30 | sed 's/^/      /'
check "one snapshot, from the job's host and tag" sh -c "$R snapshots --json | python3 -c 'import json,sys; s=json.load(sys.stdin); print(s); sys.exit(0 if len(s)==1 and s[0][\"hostname\"]==\"trialhost\" and s[0][\"tags\"]==[\"nightly\"] else 1)'"
$R ls latest >/tmp/ls.out 2>/dev/null
check "it holds the file from inside the snapshotted volume" grep -qx /mnt/restic-snap/ct102/app.conf /tmp/ls.out
check "it holds the folder fetched over SSH" grep -qx /var/lib/restic-staging/nas/gamesaves/slot1.sav /tmp/ls.out
check "it holds the newest of the dated folders, not the older one" sh -c 'grep -q /var/lib/restic-staging/nas/appdata/appdata.tar /tmp/ls.out && [ "$(cat /var/lib/restic-staging/nas/appdata/appdata.tar)" = new ]'
check "it holds the plain folders" sh -c 'grep -qx /srv/photos/one.jpg /tmp/ls.out && grep -qx /srv/etc-copy/fstab /tmp/ls.out'
refuse "an excluded file is not in it" grep -q scratch.tmp /tmp/ls.out
refuse "the snapshot volume is gone afterwards" lvs tvg/diskyard-nightly-vm-102-disk-0
refuse "nothing is left mounted" mountpoint -q /mnt/restic-snap/ct102
check "the live volume is still mounted and writable" sh -c 'echo more >>/srv/ct102/app.conf'
check "Gatus was told it worked, with the token" sh -c 'cat /tmp/gatus.out; grep -q "/api/v1/endpoints/backups_nightly/external?.*success=true" /tmp/gatus.out && grep -q "auth=Bearer trial-gatus-token" /tmp/gatus.out'
for i in $(seq 20); do j 'b["state"] == "ok"' >/dev/null 2>&1 && break; sleep 2; done
check "the status check sees the new snapshot without being asked" sh -c 'curl -s -H "Authorization: Bearer '"$KA"'" '$A'/backups | python3 -c "import json,sys; b=json.load(sys.stdin)[\"backups\"][0]; print(b[\"state\"], b[\"summary\"], b[\"error\"]); sys.exit(0 if b[\"state\"]==\"ok\" else 1)"'
check "the log can be read, by a viewer too" sh -c 'curl -s -H "Authorization: Bearer '"$KV"'" "'$A'/backups/nightly/log?which=run" | tee /tmp/log.out | grep -q lvcreate'
refuse "no secret in the log, the history or the status" sh -c 'curl -s -H "Authorization: Bearer '"$KA"'" '$A'/backups/nightly/history >>/tmp/log.out; cat /tmp/backups.json >>/tmp/log.out; grep -E "trial-restic-pass|trial-gatus-token" /tmp/log.out'

echo "--- an empty folder that must not be empty"
mv /srv/photos /srv/photos.away && mkdir /srv/photos
: >/tmp/gatus.out
post backups/nightly/run >/dev/null; sleep 1; wait_idle
check "the run fails at the guard and says why" j 'r.get("state") == "failed" and "empty" in r.get("error", "")'
check "nothing was backed up" sh -c '[ "$(snaps)" = 1 ]'
refuse "its snapshot volume was removed all the same" lvs tvg/diskyard-nightly-vm-102-disk-0
check "Gatus was told it failed, with the reason" sh -c 'cat /tmp/gatus.out; grep -q "success=false" /tmp/gatus.out && grep -q "error=.*empty" /tmp/gatus.out'
check "the failure is a problem on the backups page" sh -c 'python3 -c "import json,sys; p=json.load(open(\"/tmp/backups.json\")).get(\"problems\") or []; print(p); sys.exit(0 if any(\"nightly\" in x[\"message\"] for x in p) else 1)"'
rmdir /srv/photos && mv /srv/photos.away /srv/photos

echo "--- leftovers of a crashed run"
lvcreate -qq -s -n diskyard-nightly-vm-102-disk-0 tvg/vm-102-disk-0 && lvchange -qq -ay -K tvg/diskyard-nightly-vm-102-disk-0 && mkdir -p /mnt/restic-snap/ct102 && mount -o ro,noload /dev/tvg/diskyard-nightly-vm-102-disk-0 /mnt/restic-snap/ct102
check "a stale snapshot is mounted, as a crash would leave it" mountpoint -q /mnt/restic-snap/ct102
check "run by hand from the command line" diskyard backup run nightly
check "the run worked over the leftovers" j 'r.get("state") == "ok"'
check "the problem cleared" sh -c 'python3 -c "import json,sys; p=json.load(open(\"/tmp/backups.json\")).get(\"problems\") or []; print(p); sys.exit(1 if any(\"failed\" in x[\"message\"] for x in p) else 0)"'
refuse "the snapshot volume is gone" lvs tvg/diskyard-nightly-vm-102-disk-0

echo "--- retention"
echo three >>/srv/etc-copy/fstab
check "a third run" diskyard backup run nightly
check "only the last two snapshots are kept" sh -c '[ "$(snaps)" = 2 ]'
check "the run says it freed space" j 'r.get("pruned") is True'

echo "--- test restore"
: >/tmp/gatus.out
check "test now is accepted" sh -c '[ "$(curl -s -o /tmp/post.out -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KA"'" '$A'/backups/nightly/verify)" = 202 ] || { cat /tmp/post.out; false; }'
sleep 1; wait_idle
check "the test worked and restored a file from photos" j 'v.get("state") == "ok" and v.get("sampledFile", "").startswith("/srv/photos/")'
check "Gatus was told on the test's own endpoint" sh -c 'cat /tmp/gatus.out; grep -q "/api/v1/endpoints/backups_nightly-verify/external?.*success=true" /tmp/gatus.out'
refuse "the restored copy was removed" sh -c 'ls /var/lib/diskyard/backup/nightly/restore/* 2>/dev/null | grep -q .'
echo damaged >/tmp/pack; P=$(find /srv/restic-job/data -type f | head -1); cp "$P" /tmp/pack.keep; head -c 2000 /dev/urandom >"$P"
setjob 'verify={"schedule":{"at":"12:00","day_of_month":1},"restore_sample":true}'
systemctl restart diskyard; sleep 2
refuse "a damaged repository fails the test" diskyard backup verify nightly
check "and the page says so" j 'v.get("state") == "failed"'
cp /tmp/pack.keep "$P"
setjob; systemctl restart diskyard; sleep 2
check "the test passes again once the repository is whole" diskyard backup verify nightly

echo "--- getting files back: diskyard-backup-restore@nightly restores into a share"
check "a share over the backed-up photos" diskyard share add photos --path /srv/photos --public
# bpost PATH BODY: POST JSON as the admin; the status, the body in /tmp/post.out
bpost() { curl -s -o /tmp/post.out -w '%{http_code}' -X POST -H "Authorization: Bearer $KA" -H 'Content-Type: application/json' --data "$2" "$A/$1"; }
# brec EXPR: python over the backup's latest restore "r"
brec() {
	bk backups/nightly/restore >/tmp/brec.json
	python3 - "$1" <<'PY'
import json, sys
r = json.load(open("/tmp/brec.json"))["restore"] or {}
print("restore:", r.get("outcome"), r.get("unit"), "|", r.get("result"))
sys.exit(0 if eval(sys.argv[1]) else 1)
PY
}
wait_restore() { for i in $(seq 90); do brec 'r.get("outcome") != "running"' >/dev/null 2>&1 && return 0; sleep 2; done; return 1; }
SN=$(bk backups/nightly/snapshots | python3 -c 'import json,sys; print(json.load(sys.stdin)["snapshots"][0]["id"])')
check "API: the snapshots are listed" sh -c "echo '$SN' | grep -Eqx '[0-9a-f]{64}'"
bk "backups/nightly/snapshots/$SN/files?path=/srv/photos" >/tmp/bfiles.json
check "API: one folder of a snapshot, and the share it is in now" python3 -c 'import json; d=json.load(open("/tmp/bfiles.json")); n=[e["name"] for e in d["entries"]]; print(n, d.get("original")); exit(0 if "one.jpg" in n and "two.jpg" in n and (d.get("original") or {}).get("path") == "/srv/photos" else 1)'
check "CLI: backup ls lists the same folder" sh -c 'diskyard backup ls nightly latest /srv/photos | grep -q one.jpg'
check "a viewer key may not list a backup's files" sh -c "[ \"\$(curl -s -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer $KV' '$A/backups/nightly/snapshots')\" = 403 ]"
cp /srv/photos/one.jpg /tmp/one.keep; sha=$(sha256sum </srv/photos/two.jpg)
rm /srv/photos/one.jpg
code=$(bpost backups/nightly/restore "{\"snapshot\":\"$SN\",\"path\":\"/srv/photos/one.jpg\"}")
check "API: restoring a deleted file is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
wait_restore
check "it ran in diskyard-backup-restore@nightly and worked" brec 'r.get("outcome") == "ok" and r.get("unit") == "diskyard-backup-restore@nightly.service" and r.get("name") == "one.jpg"'
check "the file is back as it was" cmp /tmp/one.keep /srv/photos/one.jpg
check "the unit really ran" sh -c 'journalctl -q --no-pager -u diskyard-backup-restore@nightly.service | grep -q "Finished\|Deactivated successfully"'
code=$(bpost backups/nightly/restore "{\"snapshot\":\"$SN\",\"path\":\"/srv/photos/two.jpg\"}")
check "API: restoring a file that is there now is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
wait_restore
check "it was put beside the one there now" sh -c 'ls /srv/photos | grep -q "^two (from backup [0-9-]* [0-9-]*)\.jpg$"'
check "the one there now is unchanged" sh -c "[ \"\$(sha256sum </srv/photos/two.jpg)\" = '$sha' ]"
code=$(bpost backups/nightly/restore "{\"snapshot\":\"$SN\",\"path\":\"/srv/etc-copy\",\"to\":\"/srv/photos\"}")
check "API: a folder in no share, into a chosen folder of one, is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
wait_restore
check "the folder was restored" brec 'r.get("outcome") == "ok" and r.get("kind") == "folder"'
check "with what it held" grep -q conf /srv/photos/etc-copy/fstab
code=$(bpost backups/nightly/restore "{\"snapshot\":\"$SN\",\"path\":\"/srv/photos/one.jpg\",\"to\":\"/etc\"}")
check "a folder outside the shares is refused" sh -c "cat /tmp/post.out; [ '$code' = 422 ]"
refuse "no private folder is left in the share" sh -c 'ls -a /srv/photos | grep -q "^.diskyard-restore"'
check "the restores are in the audit log" sh -c 'diskyard log -n 40 --json >/tmp/audit.out; grep -q "\"backup.restore\"" /tmp/audit.out && ! grep -q trial-restic-pass /tmp/audit.out'
rm -rf /srv/photos/etc-copy /srv/photos/two\ \(from\ backup*

echo "--- a restore stopped part way leaves nothing"
head -c 400000000 /dev/urandom >/srv/photos/big-restore.bin
check "a run that backs up a big file" diskyard backup run nightly
rm /srv/photos/big-restore.bin
SN=$(bk backups/nightly/snapshots | python3 -c 'import json,sys; print(json.load(sys.stdin)["snapshots"][0]["id"])')
# Slow restic down so there is time to stop it.
mkdir -p /run/systemd/system/diskyard-backup-restore@nightly.service.d
printf '[Service]\nCPUQuota=2%%\n' >/run/systemd/system/diskyard-backup-restore@nightly.service.d/slow.conf
systemctl daemon-reload
code=$(bpost backups/nightly/restore "{\"snapshot\":\"$SN\",\"path\":\"/srv/photos/big-restore.bin\"}")
check "API: restoring the big file is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
for i in $(seq 60); do ls -a /srv/photos | grep -q '^.diskyard-restore' && break; sleep 1; done
check "it is restoring into a private folder" sh -c 'ls -a /srv/photos | grep -q "^.diskyard-restore" && systemctl is-active diskyard-backup-restore@nightly.service'
code=$(bpost backups/nightly/restore "{\"snapshot\":\"$SN\",\"path\":\"/srv/photos/one.jpg\"}")
check "a second restore from the same backup is refused" sh -c "cat /tmp/post.out; [ '$code' = 409 ] && grep -q 'already running' /tmp/post.out"
code=$(bpost backups/nightly/restore/stop '{}')
check "API: stop is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
wait_restore
check "the record says who stopped it and that nothing was put in place" brec 'r.get("outcome") == "failed" and "key:trial-admin stopped the restore" in r.get("result", "") and "Nothing was restored" in r.get("result", "")'
refuse "the private folder is gone" sh -c 'ls -a /srv/photos | grep -q "^.diskyard-restore"'
refuse "nothing of the big file is in the share" sh -c 'ls /srv/photos | grep -q big-restore'
rm -r /run/systemd/system/diskyard-backup-restore@nightly.service.d; systemctl daemon-reload
check "the stop is in the audit log" sh -c 'diskyard log -n 40 --json | grep -q backup.restore.stop'
check "CLI: backup restore works without the unit" sh -c 'rm /srv/photos/one.jpg && diskyard backup restore nightly latest /srv/photos/one.jpg && cmp /tmp/one.keep /srv/photos/one.jpg'
cp /etc/diskyard/nightly.env /root/env.keep
sed -i 's/trial-restic-pass/trial-wrong-pass/' /etc/diskyard/nightly.env
diskyard backup ls nightly >/tmp/wrong.out 2>&1; wrong=$?
bk backups/nightly/snapshots >>/tmp/wrong.out
cp /root/env.keep /etc/diskyard/nightly.env
check "a wrong password fails in words, on the command line and the API" sh -c "cat /tmp/wrong.out; [ $wrong -ne 0 ] && [ \"\$(grep -c 'wrong password' /tmp/wrong.out)\" -ge 2 ]"
refuse "with no secret in it" grep -E "trial-wrong-pass|trial-restic-pass" /tmp/wrong.out
check "remove the photos share" diskyard share rm photos

echo "--- a long run: a second start, a restart of diskyard, and a stop"
head -c 150000000 /dev/urandom >/srv/photos/big.bin
setjob 'limit_upload_kib=1500'
systemctl restart diskyard; sleep 2
: >/tmp/gatus.out
post backups/nightly/run >/dev/null
for i in $(seq 30); do mountpoint -q /mnt/restic-snap/ct102 && j 'j.get("step") == "backup"' >/dev/null 2>&1 && break; sleep 1; done
check "the page shows it running, at the backup step" j 'j.get("running") is True and j.get("step") == "backup"'
check "a second start is refused as already running" sh -c '[ "$(curl -s -o /tmp/post.out -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KA"'" '$A'/backups/nightly/run)" = 409 ] || { cat /tmp/post.out; false; }'
refuse "a second run by hand is refused too" diskyard backup run nightly
systemctl restart diskyard; sleep 3
check "the run outlives a restart of diskyard" sh -c 'systemctl is-active "diskyard-backup@nightly" | grep -qx activating'
check "and diskyard still shows it running" j 'j.get("running") is True'
systemctl stop 'diskyard-backup@nightly'
sleep 2
check "a stopped run is recorded as failed" j 'r.get("state") == "failed" and not j.get("running")'
refuse "the stop still removed the snapshot volume" lvs tvg/diskyard-nightly-vm-102-disk-0
refuse "and unmounted it" mountpoint -q /mnt/restic-snap/ct102
check "Gatus was told the stopped run failed" sh -c 'cat /tmp/gatus.out; grep -q "success=false" /tmp/gatus.out'
refuse "the refused second run did not report a failure of its own" sh -c '[ "$(grep -c success=false /tmp/gatus.out)" -gt 1 ]'
rm /srv/photos/big.bin

echo "--- the schedule"
AT=$(date -d '+2 minutes' +%H:%M 2>/dev/null || date -v+2M +%H:%M)
setjob "schedule={\"at\":\"$AT\"}"
systemctl restart diskyard
echo "      scheduled for $AT, now $(date +%H:%M:%S)"
for i in $(seq 100); do j 'r.get("trigger") == "schedule" and r.get("state") == "ok"' >/dev/null 2>&1 && break; sleep 3; done
check "diskyard started the job on its schedule and it worked" j 'r.get("trigger") == "schedule" and r.get("state") == "ok"'
check "the next run is tomorrow" j 'j.get("nextRun") is not None'
sleep 70
check "it ran once, not again a minute later" sh -c 'curl -s -H "Authorization: Bearer '"$KA"'" '$A'/backups/nightly/history | python3 -c "import json,sys; r=[x for x in json.load(sys.stdin)[\"runs\"] if x[\"trigger\"]==\"schedule\"]; print(len(r)); sys.exit(0 if len(r)==1 else 1)"'

echo "--- a job set on the page: no config change, no restart"
mkdir -p /srv/restic-page
# A password with a quote, a dollar and a backtick, as people type them.
PAGEPW="trial-page-pass 'q' \$HOME \`x\`"
check "restic: make the page job's repository" env RESTIC_PASSWORD="$PAGEPW" restic -q -r /srv/restic-page init
# pj METHOD PATH [BODY] [KEY]: the HTTP status; the body in /tmp/pj.out
pj() { curl -s -o /tmp/pj.out -w '%{http_code}' -X "$1" -H "Authorization: Bearer ${4:-$KA}" -H 'Content-Type: application/json' ${3:+--data "$3"} "$A/$2"; }
python3 - "$PAGEPW" "$(date -d '+2 minutes' +%H:%M)" >/tmp/pagejob.json <<'PY'
import json, sys
print(json.dumps({"name": "pagejob", "kind": "restic", "repository": "/srv/restic-page", "secrets": {"password": sys.argv[1]},
    "job": {"schedule": {"at": sys.argv[2]}, "sources": [{"path": "/srv/photos", "requireContent": True}], "retention": {"keepLast": 2}}}))
PY
check "a viewer key may not add a backup" sh -c "[ \"\$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'Authorization: Bearer $KV' -H 'Content-Type: application/json' --data @/tmp/pagejob.json $A/settings/backups)\" = 403 ]"
code=$(pj POST settings/backups/test "$(cat /tmp/pagejob.json)")
check "Test reads the new repository with the typed password" sh -c "cat /tmp/pj.out; [ '$code' = 200 ] && grep -q '\"ok\":true' /tmp/pj.out"
code=$(pj POST settings/backups "$(cat /tmp/pagejob.json)")
check "API: add the page job" sh -c "cat /tmp/pj.out; [ '$code' = 201 ]"
refuse "the config file was not touched" grep -q pagejob /etc/diskyard/config.json
check "settings.json and the env file under secrets/ are root's and 0600" sh -c 'stat -c "%U %a" /var/lib/diskyard/settings.json | grep -qx "root 600" && f=$(ls /var/lib/diskyard/secrets/backups-*) && stat -c "%U %a" $f | grep -qx "root 600"'
check "the env file holds the password variable (the run below proves its value)" sh -c 'f=$(ls /var/lib/diskyard/secrets/backups-*); grep -q RESTIC_PASSWORD $f'
code=$(pj PUT settings/backups/pagejob "$(python3 -c 'import json; d=json.load(open("/tmp/pagejob.json")); d.pop("secrets"); d["job"]["tags"]=["page"]; print(json.dumps(d))')")
check "API: an edit without the password keeps it" sh -c "cat /tmp/pj.out; [ '$code' = 200 ]"
code=$(pj POST settings/backups/pagejob/test "$(python3 -c 'import json; d=json.load(open("/tmp/pagejob.json")); d.pop("secrets"); print(json.dumps(d))')")
check "and Test still reads with the kept password" sh -c "cat /tmp/pj.out; [ '$code' = 200 ] && grep -q '\"ok\":true' /tmp/pj.out"
check "plan finds the page job (the CLI reads settings.json)" sh -c 'diskyard backup plan pagejob | grep -q "restic"'
check "the backups list says it is the page's" sh -c 'bk backups | python3 -c "import json,sys; b=[x for x in json.load(sys.stdin)[\"backups\"] if x[\"name\"]==\"pagejob\"][0]; sys.exit(0 if b[\"source\"]==\"page\" else 1)"'
echo "      scheduled for $(python3 -c 'import json; print(json.load(open("/tmp/pagejob.json"))["job"]["schedule"]["at"])'), now $(date +%H:%M:%S)"
pr() { bk backups | python3 -c "import json,sys; b=[x for x in json.load(sys.stdin)[\"backups\"] if x[\"name\"]==\"pagejob\"][0]; r=(b.get(\"job\") or {}).get(\"lastRun\") or {}; print(r.get(\"trigger\"), r.get(\"state\"), r.get(\"error\")); sys.exit(0 if r.get(\"trigger\")==\"schedule\" and r.get(\"state\")==\"ok\" else 1)"; }
for i in $(seq 100); do pr >/dev/null 2>&1 && break; sleep 3; done
check "diskyard-backup@pagejob ran on its schedule, with the password from secrets/" pr
check "the snapshot has the page's tag" sh -c "env RESTIC_PASSWORD=\"\$0\" restic -r /srv/restic-page snapshots --json | python3 -c 'import json,sys; s=json.load(sys.stdin); print(s); sys.exit(0 if len(s)==1 and s[0][\"tags\"]==[\"page\"] else 1)'" "$PAGEPW"
check "a page repository given as rclone: is refused" sh -c "[ \"\$(curl -s -o /tmp/pj.out -w '%{http_code}' -X POST -H 'Authorization: Bearer $KA' -H 'Content-Type: application/json' --data '{\"name\":\"rc\",\"kind\":\"restic\",\"repository\":\"rclone:x:y\",\"secrets\":{\"password\":\"p\"}}' $A/settings/backups)\" = 422 ] && grep -q 'config file' /tmp/pj.out"
code=$(pj DELETE settings/backups/pagejob)
check "API: delete the page job" sh -c "cat /tmp/pj.out; [ '$code' = 204 ]"
check "its history was moved aside, and its env file removed" sh -c 'ls -d /var/lib/diskyard/backup-removed/pagejob-* && ! test -e /var/lib/diskyard/backup/pagejob && ! ls /var/lib/diskyard/secrets/backups-* 2>/dev/null | grep -q .'
check "the delete and the add are in the audit log, with no password" sh -c 'diskyard log -n 40 --json >/tmp/audit.out; grep -q backup.settings.add /tmp/audit.out && grep -q backup.settings.remove /tmp/audit.out && ! grep -q trial-page-pass /tmp/audit.out'

echo "--- cloud mirrors: diskyard-mirror@ under systemd, root's rclone config, a stop part way"
# The far side is a local remote in root's rclone config, which the
# sandboxed web service cannot read (ProtectHome): only the unit lists it.
# Its paths are relative to /, where the unit runs.
mkdir -p /root/.config/rclone /srv/mirror-far /srv/mirror-big
printf '[offsite]\ntype = local\n' >/root/.config/rclone/rclone.conf
for i in $(seq 1 40); do head -c 2000000 /dev/urandom >/srv/mirror-big/part-$i.bin; done
python3 - <<'PY'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["mirrors"] = [
    {"name": "photos-offsite", "source": "/srv/photos", "destination": "offsite:srv/mirror-far/photos", "mode": "mirror", "schedule": {"at": "04:00"}},
    {"name": "big", "source": "/srv/mirror-big", "destination": "offsite:srv/mirror-far/big", "schedule": {"at": "04:30"}, "limit_upload_kib": 256},
]
json.dump(c, open(p, "w"), indent=2)
PY
systemctl restart diskyard; sleep 2
# mv MIRROR EXPR: python over the mirror's view "m"
mv_() {
	bk mirrors >/tmp/mirrors.json
	python3 - "$1" "$2" <<'PY'
import json, sys
d = json.load(open("/tmp/mirrors.json"))
m = [x for x in d["mirrors"] or [] if x["name"] == sys.argv[1]][0]
r = m.get("lastRun") or {}
print("mirror:", m.get("running"), r.get("outcome"), r.get("unit"), "|", r.get("result"), "| rclone:", d["rclone"])
sys.exit(0 if eval(sys.argv[2]) else 1)
PY
}
wait_mirror() { for i in $(seq 120); do mv_ "$1" 'not m["running"]' >/dev/null 2>&1 && return 0; sleep 2; done; return 1; }
check "rclone is installed and new enough" sh -c 'rclone version | head -1'
code=$(post mirrors/remotes)
check "API: look again at rclone's remotes is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
for i in $(seq 30); do bk mirrors | grep -q '"offsite"' && break; sleep 1; done
bk mirrors >/tmp/mirrors.json
check "diskyard-mirror@_remotes read root's rclone config" python3 -c 'import json; r=json.load(open("/tmp/mirrors.json"))["rclone"]; print(r); exit(0 if "offsite" in r["remotes"] and r["version"] else 1)'
code=$(post mirrors/photos-offsite/check)
check "API: check what would change is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
wait_mirror photos-offsite
refuse "the check copied nothing" test -e /srv/mirror-far/photos
code=$(post mirrors/photos-offsite/run)
check "API: run now is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
wait_mirror photos-offsite
check "it ran in diskyard-mirror@photos-offsite and worked" mv_ photos-offsite 'r.get("outcome") == "ok" and r.get("unit") == "diskyard-mirror@photos-offsite.service"'
check "the photos are at the far side" cmp /srv/photos/two.jpg /srv/mirror-far/photos/two.jpg
check "the unit really ran" sh -c 'journalctl -q --no-pager -u diskyard-mirror@photos-offsite.service | grep -q "Finished\|Deactivated successfully"'
echo extra >/srv/mirror-far/photos/only-there.txt
code=$(post mirrors/photos-offsite/run); wait_mirror photos-offsite
refuse "mirror mode deleted the file gone from the folder" test -e /srv/mirror-far/photos/only-there.txt
code=$(post mirrors/big/run)
check "API: run the big mirror" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
for i in $(seq 30); do mv_ big 'm["running"]' >/dev/null 2>&1 && break; sleep 1; done
check "it is running in its unit" sh -c 'systemctl is-active diskyard-mirror@big.service'
code=$(post mirrors/big/run)
check "a second run of the same mirror is refused" sh -c "cat /tmp/post.out; [ '$code' = 409 ]"
code=$(post mirrors/big/stop)
check "API: stop is accepted" sh -c "cat /tmp/post.out; [ '$code' = 202 ]"
wait_mirror big
check "the record says it was stopped" mv_ big 'r.get("outcome") == "stopped"'
refuse "the unit is still running" systemctl is-active diskyard-mirror@big.service
check "rclone is gone too" sh -c '! pgrep -x rclone'
check "the stop is in the audit log" sh -c 'diskyard log -n 40 --json | grep -q mirror.stop'
code=$(pj POST settings/mirrors/remotes '{"name":"b2page","kind":"b2","keys":{"keyId":"trial-b2-id","applicationKey":"trial-b2-secret"}}')
check "API: a B2 remote set on the page" sh -c "cat /tmp/pj.out; [ '$code' = 201 ]"
check "its keys are in a 0600 root file under secrets/, and in no answer" sh -c 'f=$(ls /var/lib/diskyard/secrets/mirrors-*) && stat -c "%U %a" $f | grep -qx "root 600" && grep -q trial-b2-secret $f && ! curl -s -H "Authorization: Bearer '"$KA"'" '$A'/settings/mirrors | grep -q trial-b2'
code=$(pj DELETE settings/mirrors/remotes/b2page)
check "API: remove it" sh -c "cat /tmp/pj.out; [ '$code' = 204 ]"
mv /etc/systemd/system/diskyard-mirror@.service /root/unit.away; systemctl daemon-reload
check "run now says the mirror unit is not installed" sh -c 'c=$(curl -s -o /tmp/post.out -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KA"'" '$A'/mirrors/photos-offsite/run); cat /tmp/post.out; [ "$c" != 202 ] && grep -q "diskyard-mirror@" /tmp/post.out'
mv /root/unit.away /etc/systemd/system/diskyard-mirror@.service; systemctl daemon-reload
check "CLI: mirror run works without the unit" diskyard mirror run photos-offsite
refuse "no key in any mirror journal" sh -c 'journalctl --no-pager -u diskyard -u "diskyard-mirror@*" | grep -E "trial-b2"'

echo "--- a job diskyard cannot start says so"
systemctl stop diskyard
mv /etc/systemd/system/diskyard-backup@.service /root/unit.away; systemctl daemon-reload
systemctl start diskyard; sleep 2
check "run now says the unit is not installed" sh -c 'c=$(curl -s -o /tmp/post.out -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KA"'" '$A'/backups/nightly/run); cat /tmp/post.out; [ "$c" != 202 ] && grep -q "diskyard-backup@" /tmp/post.out && ! grep -qi "internal" /tmp/post.out'
mv /root/unit.away /etc/systemd/system/diskyard-backup@.service; systemctl daemon-reload
diskyard share add photos --path /srv/photos --public >/dev/null
mv /etc/systemd/system/diskyard-backup-restore@.service /root/unit.away; systemctl daemon-reload
check "Get files back says the unit is not installed, and what to run instead" sh -c 'c=$(curl -s -o /tmp/post.out -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KA"'" -H "Content-Type: application/json" --data "{\"snapshot\":\"latest\",\"path\":\"/srv/photos/one.jpg\"}" '$A'/backups/nightly/restore); cat /tmp/post.out; [ "$c" = 503 ] && grep -q "diskyard-backup-restore@" /tmp/post.out && grep -q "diskyard backup restore nightly" /tmp/post.out'
mv /root/unit.away /etc/systemd/system/diskyard-backup-restore@.service; systemctl daemon-reload
diskyard share rm photos >/dev/null

kill $gatuspid 2>/dev/null
refuse "no secret in any journal" sh -c 'journalctl --no-pager -u diskyard -u "diskyard-backup@nightly" -u "diskyard-backup-verify@nightly" -u "diskyard-backup@pagejob" -u "diskyard-backup-restore@nightly" -u "diskyard-mirror@*" | grep -E "trial-restic-pass|trial-gatus-token|trial-page-pass|trial-wrong-pass|trial-b2"'
check "service still running" systemctl is-active diskyard
refuse "no sandbox denials or errors in the diskyard journal" sh -c 'journalctl -u diskyard --no-pager | grep -Ei "permission denied|operation not permitted|read-only file system|internal:"'
echo "--- diskyard journal"
journalctl -u diskyard --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -20
echo "=== $PRETTY_NAME: $fails failed"
[ "$fails" -eq 0 ]
