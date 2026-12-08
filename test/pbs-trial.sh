#!/bin/sh
# A trial of diskyard's Proxmox Backup Server status check against a real
# server: installs Proxmox Backup Server and diskyard on one FRESH throwaway
# Debian VM, makes a datastore, a token and a backup, and has the sandboxed
# diskyard service read them.
#
# Run as root on a throwaway Debian 13 VM, with the diskyard binary and
# diskyard.service next to this script; never on a machine you keep.
#
#   DISKYARD_TRIAL_SCRIPT=pbs-trial.sh DISKYARD_TRIAL_MEMORY=2048 \
#   DISKYARD_TRIAL_PVE=root@host ./test/proxmox-trial.sh debian
set -u
here=$(cd "$(dirname "$0")" && pwd)
fails=0
ok() { echo "PASS  $1"; }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
check() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then ok "$name"; else bad "$name"; sed 's/^/      /' /tmp/trial.out | tail -8; fi
}
refuse() {
	name=$1; shift
	if "$@" >/tmp/trial.out 2>&1; then bad "$name (it succeeded)"; else ok "$name"; fi
}

. /etc/os-release
echo "=== $PRETTY_NAME, kernel $(uname -r)"
[ "$ID" = debian ] || { echo "this trial needs Debian"; exit 2; }
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null
apt-get install -y -qq --no-install-recommends curl python3 ca-certificates >/dev/null
curl -fsS -o /usr/share/keyrings/proxmox-archive-keyring.gpg "https://enterprise.proxmox.com/debian/proxmox-archive-keyring-$VERSION_CODENAME.gpg"
echo "deb [signed-by=/usr/share/keyrings/proxmox-archive-keyring.gpg] http://download.proxmox.com/debian/pbs $VERSION_CODENAME pbs-no-subscription" >/etc/apt/sources.list.d/pbs.list
apt-get update -qq >/dev/null
check "install Proxmox Backup Server" apt-get install -y -qq --no-install-recommends proxmox-backup-server proxmox-backup-client
echo "=== $(proxmox-backup-manager versions 2>/dev/null | head -1)"
check "the server is running" systemctl is-active proxmox-backup-proxy

echo 'root:trial-pbs-root-pass' | chpasswd
mkdir -p /srv/pbs-store /srv/payload && echo data >/srv/payload/file.txt
check "make a datastore" proxmox-backup-manager datastore create store /srv/pbs-store
proxmox-backup-manager user generate-token root@pam diskyard >/tmp/token.out 2>&1
# The secret is the one UUID-shaped value in what it prints, whatever the layout.
TOKEN=$(grep -oE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}' /tmp/token.out | head -1)
[ -n "$TOKEN" ] || sed 's/^/      /' /tmp/token.out
check "the token was made" test -n "$TOKEN"
check "make an API token that may only look" proxmox-backup-manager acl update /datastore/store DatastoreAudit --auth-id 'root@pam!diskyard'
FP=$(proxmox-backup-manager cert info | sed -n 's/^Fingerprint (sha256): //p')
check "the server has a certificate fingerprint" test -n "$FP"
check "make a backup" env PBS_REPOSITORY=root@pam@127.0.0.1:store PBS_PASSWORD=trial-pbs-root-pass PBS_FINGERPRINT="$FP" proxmox-backup-client backup payload.pxar:/srv/payload --backup-id nas

install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
install -m 0644 "$here/diskyard.service" /etc/systemd/system/diskyard.service
check "passwd writes the config" sh -c 'echo trial-admin-pass | diskyard passwd'
sed -i 's/"secure_cookies": true/"secure_cookies": false/' /etc/diskyard/config.json
printf 'PBS_PASSWORD=%s\nPBS_FINGERPRINT=%s\n' "$TOKEN" "$FP" >/etc/diskyard/pbs.env
printf 'PBS_PASSWORD=%s\n' "$TOKEN" >/etc/diskyard/pbs-nofp.env
printf 'PBS_PASSWORD=not-the-token\nPBS_FINGERPRINT=%s\n' "$FP" >/etc/diskyard/pbs-wrong.env
chmod 600 /etc/diskyard/pbs*.env
python3 - <<'PY'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
repo = "root@pam!diskyard@127.0.0.1:store"
c["backups"] = [
    {"name": "good", "kind": "pbs", "repository": repo, "env_file": "/etc/diskyard/pbs.env", "backup_id": "host/nas"},
    {"name": "all", "kind": "pbs", "repository": repo, "env_file": "/etc/diskyard/pbs.env"},
    {"name": "other", "kind": "pbs", "repository": repo, "env_file": "/etc/diskyard/pbs.env", "backup_id": "host/elsewhere"},
    {"name": "nofp", "kind": "pbs", "repository": repo, "env_file": "/etc/diskyard/pbs-nofp.env"},
    {"name": "wrong", "kind": "pbs", "repository": repo, "env_file": "/etc/diskyard/pbs-wrong.env"},
]
json.dump(c, open(p, "w"), indent=2)
PY
systemctl daemon-reload
check "diskyard starts under the sandboxed unit" systemctl enable --now diskyard
sleep 2
A=http://127.0.0.1:8480/api
KA=$(diskyard key add trial-admin --role admin 2>/dev/null)
bk() { curl -s -H "Authorization: Bearer $KA" "$A/$1"; }
curl -s -o /dev/null -X POST -H "Authorization: Bearer $KA" $A/backups/check
for i in $(seq 40); do bk backups | grep -q '"checking":true' || break; sleep 2; done
bk backups >/tmp/backups.json
cat >/tmp/b.py <<'PY'
import json, sys
name, want = sys.argv[1], sys.argv[2]
b = [x for x in json.load(open("/tmp/backups.json"))["backups"] if x["name"] == name][0]
print(b["state"], "|", b["summary"], "|", b["error"], "|", b["lastSnapshot"])
ok = b["state"] == want and all(t in b["error"] + b["summary"] for t in sys.argv[3:])
sys.exit(0 if ok else 1)
PY
check "backup group with a fresh snapshot: ok" python3 /tmp/b.py good ok
check "whole datastore: ok" python3 /tmp/b.py all ok
check "a backup group that does not exist: never backed up" python3 /tmp/b.py other never
check "no fingerprint: refused with advice, not a prompt" python3 /tmp/b.py nofp failed PBS_FINGERPRINT
check "wrong token: failed" python3 /tmp/b.py wrong failed
check "the snapshot names the host and the time" python3 -c 'import json,sys; b=[x for x in json.load(open("/tmp/backups.json"))["backups"] if x["name"]=="good"][0]; s=b["lastSnapshot"]; print(s); sys.exit(0 if s and s["time"] and b["snapshotCount"]==1 else 1)'
check "CLI: backups" sh -c 'diskyard backups | tee /dev/stderr | grep -q good'
refuse "no token in the API answer, the journal or the audit log" sh -c "grep -q '$TOKEN' /tmp/backups.json || journalctl -u diskyard --no-pager | grep -q '$TOKEN' || grep -q '$TOKEN' /var/lib/diskyard/audit.log"
refuse "no sandbox denials in the journal" sh -c 'journalctl -u diskyard --no-pager | grep -Ei "permission denied|operation not permitted|read-only file system|internal:"'
echo "--- diskyard journal"
journalctl -u diskyard --no-pager | cut -d' ' -f6- | cut -c1-200 | tail -12
echo "=== $PRETTY_NAME: $fails failed"
[ "$fails" -eq 0 ]
