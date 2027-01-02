#!/bin/bash
# rebuild.sh: follows docs/backup-diskyard.md on an empty machine.
#   fetch VERSION FOLDER...   in the VM: installs Diskyard, restores the files (needs /run/login)
#   check FOLDER...           in the VM, without network: starts Diskyard on them and checks it
#   list shares|jobs|files    in the VM: what it found, for the comparison
#   live FOLDER...            on the live server: the same lists. Only reads.
set -u
export LC_ALL=C
R=/root/restored; O=/root/out; DB=/var/lib/diskyard/diskyard.db
fail=0
ok() { echo "ok    $1"; }
bad() { fail=1; echo "FAIL  $1"; [ -n "${2:-}" ] && echo "$2" | tail -12 | cut -c1-300 | sed 's/^/      /'; }
check() { local n=$1 out; shift; if out=$("$@" 2>&1); then ok "$n"; else bad "$n" "$out"; fi; }
dy() { (cd / && runuser -u _diskyard -- diskyard "$@"); }
sums() { local root=$1 f; shift; for f in "$@"; do (cd "$root/" && find "./${f#/}" -type f -exec sha256sum {} +); done | sort; }
names() { dy share list --json | jq -r '(.shares? // .)[] | [.name,.path] | @tsv' | sort; }
jobs() { dy job list --json | jq -r '(.jobs? // .)[] | [.name,.kind,.schedule] | @tsv' | sort; }
api() {
  local m=$1 p=$2; shift 2
  if [ $# -gt 0 ]; then curl -sS --max-time 180 --fail-with-body -X "$m" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d "$1" "$B$p"
  else curl -sS --max-time 180 --fail-with-body -X "$m" -H "Authorization: Bearer $KEY" "$B$p"; fi
}

fetch() {
  local version=$1 url id deb; shift
  echo "=== an empty machine with Diskyard $version"
  export DEBIAN_FRONTEND=noninteractive
  { apt-get update && apt-get install -y samba smbclient nfs-kernel-server restic jq curl sqlite3; } >/root/apt.log 2>&1 || { bad "install packages" "$(tail -5 /root/apt.log)"; exit 1; }
  url=https://github.com/lichuu/diskyard/releases/download/v$version; deb=diskyard_${version}_amd64.deb
  cd /root && curl -fsSLO "$url/$deb" && curl -fsSLO "$url/SHA256SUMS" && check "the package is the published one" sha256sum -c --ignore-missing SHA256SUMS
  check "install it" apt-get install -y "./$deb"
  systemctl start diskyardd
  check "add Diskyard's file to Samba's" dy setup
  systemctl disable --now diskyard-web diskyardd >/dev/null 2>&1

  echo "=== the backup"
  set -a; . /run/login; set +a; rm -f /run/login
  printf '%s' "$RESTIC_PASSWORD" | sha256sum > /root/password.sum; echo "$RESTIC_REPOSITORY" > /root/repository
  restic --no-lock snapshots --json > /root/snapshots.json || { bad "open the repository"; exit 1; }
  ok "the login opens the repository: $(jq length /root/snapshots.json) backups"
  id=$(jq -r 'map(select(any(.paths[]; endswith("/settings-backup")))) | sort_by(.time) | last | .id // empty' /root/snapshots.json)
  [ -n "$id" ] || { bad "a backup with Diskyard's settings"; exit 1; }
  ok "the newest with Diskyard's settings is from $(jq -r --arg id "$id" '.[]|select(.id==$id)|.time[:16]' /root/snapshots.json)"
  local want=(--include /var/lib/diskyard/settings-backup --include /etc/diskyard) f
  for f in "$@"; do want+=(--include "$f"); done
  check "restore the settings and the folder" restic --no-lock restore "$id" --target $R "${want[@]}"
  rm -rf /root/.cache/restic
  for f in "$@"; do check "$f is there: $(find "$R$f" -type f 2>/dev/null | wc -l) files" test -n "$(find "$R$f" -type f -print -quit 2>/dev/null)"; done
  return $fail
}

verify() {
  local S=$R/var/lib/diskyard/settings-backup listen users u f job pw=practice-password-1 body
  echo "=== the settings, as the documentation says"
  grep -qx 1 /sys/class/net/e*/carrier 2>/dev/null && { bad "the network is off"; exit 1; }
  systemctl stop diskyard-web diskyardd
  rm -f $DB $DB-wal $DB-shm
  cp $S/diskyard.db $S/master.key /var/lib/diskyard/ && chown -R _diskyard:_diskyard /var/lib/diskyard
  if [ -d $R/etc/diskyard ]; then cp -a $R/etc/diskyard/. /etc/diskyard/; chown -R root:root /etc/diskyard; chmod 644 /etc/diskyard/agent.json
  else echo "SKIP  /etc/diskyard is not in the backup: the packaged settings are used"; fi
  check "the database is whole" test "$(sqlite3 $DB 'pragma integrity_check')" = ok
  # The second lock on the door: without a network they could not do much either.
  sqlite3 $DB 'update jobs set enabled=0; update alert_routes set enabled=0' || { bad "switch the jobs and alerts off"; exit 1; }
  chown -R _diskyard:_diskyard /var/lib/diskyard
  listen=$(sed -n 's/^DISKYARD_LISTEN=//p' /etc/diskyard/diskyard.env | tail -1); listen=${listen:-127.0.0.1:8480}
  B=http://$listen
  case $listen in 127.*) ;; 0.0.0.0:*|:*) B=http://127.0.0.1:${listen##*:} ;; *) ip addr add "${listen%:*}/32" dev lo ;; esac
  # On a real machine the disks with these folders are mounted by now.
  sqlite3 $DB 'select path from shares' | while read -r f; do mkdir -p "$f"; done
  systemctl start diskyardd diskyard-web
  for f in $(seq 60); do curl -s -o /dev/null "$B/" && break; sleep .5; done
  # It does not start when the key is not the database's.
  check "Diskyard starts on them, so the key fits the database" curl -sSf -o /dev/null "$B/"
  mkdir -p $O; names > $O/shares; jobs > $O/jobs
  check "$(wc -l < $O/shares) shares and $(wc -l < $O/jobs) jobs are there" test -s $O/shares -a -s $O/jobs

  echo "=== a way in"
  KEY=$(dy key add practice --scopes admin --json | jq -r .token)
  check "an API key made on the command line works" api GET /api/v1/status
  echo "$pw" | dy passwd >/dev/null 2>&1
  login() { curl -sS --fail-with-body -o /dev/null -H 'Content-Type: application/json' -d "{\"name\":\"admin\",\"password\":\"$pw\"}" "$B/api/v1/auth/login"; }
  if api GET /api/v1/config | jq -e '.oidc.enabled and .oidc.disablePassword' >/dev/null; then
    echo "      password sign-in is off in this backup: only single sign-on lets people in"
    body=$(api GET /api/v1/config | jq '{config: (.oidc.disablePassword=false)}')
    check "the key turns password sign-in back on" api PUT /api/v1/config "$body"
  fi
  check "the password set with \`diskyard passwd\` signs in" login

  echo "=== the stored passwords"
  # Stands in for the backup programs and notes the password it is given.
  for f in rustic restic; do
    printf '#!/bin/sh\n[ "$1" = --version ] && { echo "%s 0.18.0"; exit; }\nprintf %%s "${RUSTIC_PASSWORD:-$RESTIC_PASSWORD}" | sha256sum > /run/practice-password\nexit 1\n' $f > /usr/bin/$f; chmod 755 /usr/bin/$f
  done
  api GET /api/v1/jobs | jq -r '.jobs[]|select(.kind=="backup.restic")|[.id,.name,.spec.repo]|@tsv' > /root/repos
  while IFS=$'\t' read -r job f u; do
    rm -f /run/practice-password
    body=$(api GET "/api/v1/jobs/$job/backups" 2>&1)
    if [ ! -s /run/practice-password ]; then bad "\"$f\" has its password" "$body"
    elif [ "$u" != "$(cat /root/repository)" ]; then echo "SKIP  \"$f\" writes to another repository than this login's"
    else check "\"$f\" has the password that opened the repository" cmp /run/practice-password /root/password.sum; fi
  done < /root/repos

  echo "=== the shares"
  users=$(api GET /api/v1/shares | jq -r '[.shares[].smb.users // {} | keys[]] | unique | .[]')
  for u in $users; do check "add a share user again" dy user add "$u" --password "$pw"; done
  check "write the shares" dy share apply
  check "Samba has every SMB share" diff <(testparm -s 2>/dev/null | sed -n 's/^\[\(.*\)\]$/\1/p' | grep -vxE 'global|homes|printers|print\$' | sort) <(api GET /api/v1/shares | jq -r '.shares[]|select(.smb.enabled)|.name' | sort)
  check "the NFS server has the NFS shares" test "$(exportfs -s | awk '{print $1}' | sort -u | wc -l)" = "$(api GET /api/v1/shares | jq '[.shares[]|select(.nfs.enabled)]|length')"

  echo "=== the files"
  for f in "$@"; do mkdir -p "$f"; cp -a "$R$f/." "$f/"; done
  sums / "$@" > $O/files
  check "$(wc -l < $O/files) files are back in place" test -s $O/files
  echo "=== $([ $fail = 0 ] && echo "all passed" || echo "something failed")"
  return $fail
}

case ${1:-} in
fetch) shift; fetch "$@" ;;
check) shift; verify "$@" ;;
list) cat "$O/$2" ;;
live) shift; names | sed 's/^/shares\t/'; jobs | sed 's/^/jobs\t/'; sums / "$@" | sed 's/^/files\t/' ;;
*) sed -n 2,7p "$0"; exit 2 ;;
esac
