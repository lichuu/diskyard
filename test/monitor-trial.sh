#!/bin/sh
# A trial of diskyard's monitoring against the real tools: a real Prometheus
# scrapes /metrics with a monitor key, and a real Gatus both asks
# /api/health and receives diskyard's own heartbeat and a backup job's.
#
# Run as root on a FRESH throwaway Debian VM, with the diskyard binary and
# the unit files next to this script; never on a machine you keep.
#
#   DISKYARD_TRIAL_SCRIPT=monitor-trial.sh DISKYARD_TRIAL_MEMORY=2048 \
#   DISKYARD_TRIAL_PVE=root@host ./test/proxmox-trial.sh debian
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
[ "$ID" = debian ] || { echo "this trial needs Debian"; exit 2; }
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null
apt-get install -y -qq --no-install-recommends curl python3 ca-certificates restic samba prometheus podman >/dev/null 2>&1
echo "=== $(prometheus --version 2>&1 | head -1)"

install -m 0755 "$here/diskyard" /usr/local/bin/diskyard
install -m 0644 "$here/diskyard.service" "$here/diskyard-backup@.service" "$here/diskyard-backup-verify@.service" /etc/systemd/system/
check "passwd writes the config" sh -c 'echo trial-admin-pass | diskyard passwd'
sed -i 's/"secure_cookies": true/"secure_cookies": false/' /etc/diskyard/config.json
check "setup" diskyard setup

# --- a real Gatus: two endpoints that wait to be told
mkdir -p /etc/gatus /srv/photos /srv/restic-job
cat >/etc/gatus/config.yaml <<'YAML'
web:
  port: 8090
# Gatus refuses to start without one endpoint of its own to ask.
endpoints:
  - name: prometheus
    group: core
    url: http://127.0.0.1:9090/-/ready
    interval: 1m
    conditions:
      - "[STATUS] == 200"
external-endpoints:
  - name: diskyard
    group: core
    token: trial-gatus-token
  - name: nightly
    group: backups
    token: trial-gatus-token
YAML
check "gatus: start the real server" podman run -d --name gatus --network host -v /etc/gatus:/config:ro ghcr.io/twin/gatus:stable
for i in $(seq 30); do curl -fs -o /dev/null http://127.0.0.1:8090/health && break; sleep 2; done
echo "=== gatus $(podman image inspect ghcr.io/twin/gatus:stable --format '{{index .Labels "org.opencontainers.image.version"}}' 2>/dev/null)"
check "gatus answers" sh -c 'curl -fs http://127.0.0.1:8090/health || { podman logs --tail 15 gatus; exit 1; }'

# --- diskyard: its own heartbeat and a backup job, both reporting to Gatus
printf 'http://127.0.0.1:8090\n' >/etc/diskyard/heartbeat.url
printf 'trial-gatus-token\n' >/etc/diskyard/heartbeat.token
printf 'RESTIC_PASSWORD=trial-restic-pass\nGATUS_URL=http://127.0.0.1:8090\nGATUS_TOKEN=trial-gatus-token\n' >/etc/diskyard/nightly.env
chmod 600 /etc/diskyard/heartbeat.url /etc/diskyard/heartbeat.token /etc/diskyard/nightly.env
echo photo >/srv/photos/one.jpg
check "restic: make the repository" env RESTIC_PASSWORD=trial-restic-pass restic -q -r /srv/restic-job init
python3 - <<'PY'
import json
p = "/etc/diskyard/config.json"
c = json.load(open(p))
c["heartbeat"] = {"kind": "gatus", "url_file": "/etc/diskyard/heartbeat.url", "token_file": "/etc/diskyard/heartbeat.token", "endpoint": "core_diskyard", "interval_minutes": 1}
c["backups"] = [{"name": "nightly", "kind": "restic", "repository": "/srv/restic-job", "env_file": "/etc/diskyard/nightly.env", "job": {
    "schedule": {"at": "03:00"}, "sources": [{"path": "/srv/photos", "require_content": True}],
    "heartbeat": {"kind": "gatus", "url_env": "GATUS_URL", "token_env": "GATUS_TOKEN", "endpoint": "backups_nightly"}}}]
json.dump(c, open(p, "w"), indent=2)
PY
systemctl daemon-reload
check "diskyard starts under the sandboxed unit" systemctl enable --now diskyard
sleep 2
KM=$(diskyard key add trial-monitor --role monitor 2>/dev/null)
KA=$(diskyard key add trial-admin --role admin 2>/dev/null)
B=http://127.0.0.1:8480
code() { curl -s -o /tmp/body.out -w '%{http_code}' ${2:+-H "Authorization: Bearer $2"} "$B$1"; }

echo "--- who may read what"
check "health needs a key" sh -c '[ "$(curl -s -o /dev/null -w "%{http_code}" '$B'/api/health)" = 401 ]'
check "metrics need a key" sh -c '[ "$(curl -s -o /dev/null -w "%{http_code}" '$B'/metrics)" = 401 ]'
check "a monitor key reads health" sh -c '[ "$(curl -s -o /tmp/health.json -w "%{http_code}" -H "Authorization: Bearer '"$KM"'" '$B'/api/health)" = 200 ] && cat /tmp/health.json'
check "a monitor key reads metrics" sh -c '[ "$(curl -s -o /tmp/metrics.txt -w "%{http_code}" -H "Authorization: Bearer '"$KM"'" '$B'/metrics)" = 200 ] && grep -q "^diskyard_up 1" /tmp/metrics.txt'
for path in /api/state /api/backups /api/keys /api/alerts /api/audit; do
	check "a monitor key may not read $path" sh -c '[ "$(curl -s -o /dev/null -w "%{http_code}" -H "Authorization: Bearer '"$KM"'" '$B$path')" = 403 ]'
done
check "a monitor key may not use MCP" sh -c '[ "$(curl -s -o /dev/null -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KM"'" -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}" '$B'/mcp)" = 403 ]'
check "a monitor key may not start a backup" sh -c '[ "$(curl -s -o /dev/null -w "%{http_code}" -X POST -H "Authorization: Bearer '"$KM"'" '$B'/api/backups/nightly/run)" = 403 ]'

echo "--- Prometheus's own checker reads the metrics"
check "promtool finds nothing wrong with the format" sh -c 'promtool check metrics </tmp/metrics.txt; rc=$?; cat /tmp/metrics.txt | head -5; [ $rc -eq 0 ]'
grep -c '^diskyard_' /tmp/metrics.txt | sed 's/^/      series: /'

echo "--- a real Prometheus scrapes it"
cat >/etc/prometheus/prometheus.yml <<YAML
global:
  scrape_interval: 5s
scrape_configs:
  - job_name: diskyard
    authorization:
      credentials: $KM
    static_configs:
      - targets: ["127.0.0.1:8480"]
YAML
systemctl restart prometheus
q() { curl -s --data-urlencode "query=$1" http://127.0.0.1:9090/api/v1/query; }
for i in $(seq 30); do q 'up{job="diskyard"}' | grep -q '"1"\]' && break; sleep 2; done
check "Prometheus reports the target up" sh -c 'curl -s --data-urlencode "query=up{job=\"diskyard\"}" http://127.0.0.1:9090/api/v1/query | tee /tmp/q.out | grep -q "\"1\"\]"'
check "Prometheus has diskyard's health" sh -c 'curl -s --data-urlencode "query=diskyard_health_status" http://127.0.0.1:9090/api/v1/query | tee /tmp/q.out | grep -q "\"result\":\[{"'
check "Prometheus reports no scrape error" sh -c 'curl -s http://127.0.0.1:9090/api/v1/targets | python3 -c "import json,sys; t=[x for x in json.load(sys.stdin)[\"data\"][\"activeTargets\"] if x[\"labels\"][\"job\"]==\"diskyard\"][0]; print(t[\"health\"], t[\"lastError\"]); sys.exit(0 if t[\"health\"]==\"up\" and not t[\"lastError\"] else 1)"'

echo "--- the backup job tells Gatus, and shows up in the metrics"
# g.py KEY True|False [WORD]: the newest result Gatus holds for an endpoint
cat >/tmp/g.py <<'PY'
import json, sys, urllib.request
key, want = sys.argv[1], sys.argv[2] == "True"
found = json.load(urllib.request.urlopen("http://127.0.0.1:8090/api/v1/endpoints/statuses"))
e = [x for x in found if x["key"] == key]
r = (e[0].get("results") or []) if e else []
print(r[-1] if r else "no result yet")
said = " ".join(r[-1].get("errors") or []) if r else ""
sys.exit(0 if r and r[-1]["success"] is want and all(w in said for w in sys.argv[3:]) else 1)
PY
check "run the job" diskyard backup run nightly
check "Gatus recorded the job as working" python3 /tmp/g.py backups_nightly True
sleep 8
check "Prometheus sees the job's last run as a success" sh -c 'curl -s --data-urlencode "query=diskyard_job_last_run_success{name=\"nightly\",kind=\"backup\"}" http://127.0.0.1:9090/api/v1/query | tee /tmp/q.out | grep -q "\"1\"\]"'
check "the backup reads as up to date in the metrics" sh -c 'for i in 1 2 3 4 5 6 7 8 9 10; do curl -s -H "Authorization: Bearer '"$KM"'" '$B'/metrics | grep -q "^diskyard_backup_state{name=\"nightly\",state=\"ok\"} 1" && exit 0; sleep 3; done; curl -s -H "Authorization: Bearer '"$KM"'" '$B'/metrics | grep diskyard_backup; exit 1'
rm /srv/photos/one.jpg
refuse "a run with the folder empty fails" diskyard backup run nightly
check "Gatus recorded the failure and why" python3 /tmp/g.py backups_nightly False empty
check "health is now degraded, and strict answers 503" sh -c '[ "$(curl -s -o /tmp/health.json -w "%{http_code}" -H "Authorization: Bearer '"$KM"'" "'$B'/api/health?strict=1")" = 503 ] && cat /tmp/health.json && grep -q "\"status\":\"degraded\"" /tmp/health.json'
echo photo >/srv/photos/one.jpg
check "a good run clears it" diskyard backup run nightly
check "strict answers 200 again" sh -c 'for i in 1 2 3 4 5 6 7 8 9 10; do [ "$(curl -s -o /tmp/health.json -w "%{http_code}" -H "Authorization: Bearer '"$KM"'" "'$B'/api/health?strict=1")" = 200 ] && exit 0; sleep 3; done; cat /tmp/health.json; exit 1'

echo "--- diskyard's own heartbeat reaches Gatus"
for i in $(seq 50); do python3 /tmp/g.py core_diskyard True >/dev/null 2>&1 && break; sleep 3; done
check "Gatus recorded diskyard reporting in" python3 /tmp/g.py core_diskyard True
check "a wrong token is refused by Gatus and shows as a note in health" sh -c 'printf "wrong-token\n" >/etc/diskyard/heartbeat.token; systemctl restart diskyard; for i in $(seq 40); do curl -s -H "Authorization: Bearer '"$KM"'" '$B'/api/health | grep -q "heartbeat could not be sent" && exit 0; sleep 3; done; curl -s -H "Authorization: Bearer '"$KM"'" '$B'/api/health; exit 1'

echo "--- the performance history, read under the sandboxed unit"
# The restart above saved the history: the file is the server's own, 0600.
check "history: the file was saved on stop, private to root" sh -c 'f=/var/lib/diskyard/history.json.gz; ls -l $f && [ "$(stat -c %a:%U $f)" = 600:root ]'
sleep 25
check "history: an admin key reads disks, network, processor and memory" sh -c 'curl -s -H "Authorization: Bearer '"$KA"'" '$B'/api/history?range=hour >/tmp/hist.json && python3 -c "
import json; v=json.load(open(\"/tmp/hist.json\")); s={(x[\"group\"],x[\"subject\"],x[\"metric\"]):x for x in v[\"series\"]}
print(sorted(set(x[\"subject\"] for x in v[\"series\"] if x[\"subject\"])), v[\"notes\"])
need=[(\"disk\",\"\",\"read\"),(\"net\",\"\",\"in\"),(\"system\",\"\",\"cpu\"),(\"system\",\"\",\"memory\")]
assert all(k in s and s[k][\"now\"] is not None for k in need), [k for k in need if k not in s or s[k][\"now\"] is None]
assert not any(x[\"subject\"].startswith((\"lo\",\"veth\",\"tap\",\"fwpr\",\"fwln\",\"loop\",\"dm-\",\"zd\")) for x in v[\"series\"])
"'
check "history: a monitor key may not read it" sh -c '[ "$(curl -s -o /dev/null -w "%{http_code}" -H "Authorization: Bearer '"$KM"'" '$B'/api/history)" = 403 ]'
check "history: the command line reads the saved file" sh -c 'diskyard history && diskyard history --range day --json | python3 -c "import json,sys; json.load(sys.stdin)"'

refuse "no secret in any journal" sh -c 'journalctl --no-pager -u diskyard -u "diskyard-backup@nightly" | grep -E "trial-restic-pass|trial-gatus-token|wrong-token|'"$KM"'"'
check "service still running" systemctl is-active diskyard
echo "--- diskyard journal"
journalctl -u diskyard --no-pager | cut -d' ' -f6- | cut -c1-170 | tail -15
echo "=== $PRETTY_NAME: $fails failed"
[ "$fails" -eq 0 ]
