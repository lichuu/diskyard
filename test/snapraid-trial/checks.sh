#!/usr/bin/env bash
# checks.sh PHASE: runs as root inside the disposable SnapRAID trial VM
# (orchestrated by test/snapraid-trial/vm.sh).
#
# Phases:
#   install             verify .deb SHA256, install package + snapraid/mergerfs, enable services
#   setup-and-sync      create_pool (3 data + 2 parity + mergerfs), write 3,150 distinct files,
#                       record external SHA256 manifests, run sync_array
#   post-reboot-verify  verify boot_id changed, mounts persisted, all checksums & API healthy
#   single-disk-replace verify sync refused while d2 missing, replace_disk targetMember:"d2",
#                       verify every checksum & file count, sync_array
#   dual-disk-replace   verify sync refused while d1+d2 missing, verify invalid plans refused,
#                       replace_disk targetMembers:["d1","d2"] paired in order, verify pairing,
#                       checksums & file counts, sync_array, scrub_pool
#   final-reboot-verify verify boot_id changed, persistence of replaced disks & mergerfs,
#                       all checksums, snapraid status/diff, and clean service journals
set -u
export LC_ALL=C

PHASE=${1:-}
T=/root/t
DEB=$T/diskyard_2.0.0_amd64.deb
OWNER_FILE=$T/owner.tag
KEY_FILE=$T/api.key
MANIFEST_DIR=/var/lib/diskyard-snapraid-trial
POOL_NAME=media
POOL_MP=/srv/$POOL_NAME
CORPUS_REL=corpus
EXPECTED_TOTAL_FILES=3150
B=http://127.0.0.1:8480
pass=0
fail=0

section() { echo "=== $*"; }
note() { echo "      $*"; }
ok() { pass=$((pass + 1)); echo "ok    $1"; }
bad() {
  fail=$((fail + 1))
  echo "FAIL  $1"
  if [ -n "${2:-}" ]; then
    echo "$2" | tail -20 | sed 's/^/      /'
  fi
}

die() {
  bad "$1" "${2:-}"
  section "$PHASE aborted: $pass passed, $fail failed"
  exit 1
}

check() {
  local n=$1 out
  shift
  if out=$("$@" 2>&1); then
    ok "$n"
  else
    bad "$n" "$out"
  fi
}

refuse() {
  local n=$1 out
  shift
  if out=$("$@" 2>&1); then
    bad "$n (expected refusal, but succeeded)" "$out"
  else
    ok "$n"
  fi
}

wait_for() {
  local n=$1 i
  shift
  for i in $(seq "$n"); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 1
  done
  "$@"
}

# Strict guest ownership guard: must pass before ANY phase or destructive action.
require_guest_ownership() {
  local expected=${EXPECTED_OWNER_TAG:-}
  local actual="" host="" virt=""

  if [[ ! "$expected" =~ ^diskyard-snapraid-trial-owner-9101-[0-9]+-[0-9]+$ ]]; then
    die "guest ownership guard: invalid or missing EXPECTED_OWNER_TAG ('$expected')"
  fi
  if [ ! -f "$OWNER_FILE" ] || [ -L "$OWNER_FILE" ]; then
    die "guest ownership guard: missing regular sentinel file $OWNER_FILE"
  fi
  actual=$(cat "$OWNER_FILE" 2>/dev/null | tr -d '\r\n')
  if [ "$actual" != "$expected" ]; then
    die "guest ownership guard: sentinel mismatch ('$actual' != '$expected')"
  fi
  host=$(hostname -s 2>/dev/null || true)
  if [ "$host" != "diskyard-snapraid-trial-debian" ]; then
    die "guest ownership guard: unexpected hostname '$host' (expected diskyard-snapraid-trial-debian)"
  fi
  virt=$(systemd-detect-virt 2>/dev/null || true)
  case "$virt" in
  kvm|qemu) ;;
  *)
    die "guest ownership guard: refusing to run outside kvm/qemu guest (detected: '${virt:-none}')"
    ;;
  esac
  ok "guest ownership guard verified ($expected on $host/$virt)"
}

load_key() {
  if [ ! -s "$KEY_FILE" ]; then
    die "missing API key file $KEY_FILE"
  fi
  KEY=$(cat "$KEY_FILE")
  export KEY B
}

api() {
  local m=$1 p=$2
  shift 2
  if [ $# -gt 0 ]; then
    curl -sS --fail-with-body -X "$m" \
      -H "Authorization: Bearer $KEY" \
      -H 'Content-Type: application/json' \
      -d "$1" "$B$p"
  else
    curl -sS --fail-with-body -X "$m" \
      -H "Authorization: Bearer $KEY" \
      "$B$p"
  fi
}

op() {
  local id=$1
  shift
  [ $# -gt 0 ] || set -- .
  api GET "/api/v1/storage/operations/$id" | jq -e "$@"
}

# exec_plan PLAN_JSON: verifies wrong confirmPhrase is refused, executes with the
# returned confirmPhrase, waits until completion, prints diagnostics, fails closed
# unless status == "ok".
exec_plan() {
  local p=$1
  local pid phrase wrong_out r id st="" i summary_out

  pid=$(jq -er '.planId' <<<"$p") || { echo "plan missing planId: $p"; return 1; }
  phrase=$(jq -er '.confirmPhrase' <<<"$p") || { echo "plan missing confirmPhrase: $p"; return 1; }

  # Fail-closed check: wrong confirmation phrase must be refused without consuming the plan.
  if wrong_out=$(api POST /api/v1/storage/execute "$(jq -nc --arg id "$pid" '{planId: $id, confirmPhrase: "wrong-confirm-phrase"}')" 2>&1); then
    echo "expected wrong confirmPhrase to be refused, but execute succeeded: $wrong_out"
    return 1
  fi

  r=$(api POST /api/v1/storage/execute "$(jq -nc --arg id "$pid" --arg ph "$phrase" '{planId: $id, confirmPhrase: $ph}')") || {
    echo "execute failed: $r"
    return 1
  }
  id=$(jq -er '.operation.id' <<<"$r") || { echo "execute response missing operation.id: $r"; return 1; }

  for i in $(seq 900); do
    st=$(op "$id" -r '.status') || { echo "failed polling operation $id"; return 1; }
    [ "$st" = "running" ] || break
    sleep 1
  done
  summary_out=$(op "$id" -r '"\(.log // "")\n\(.status): \(.result // "")"' 2>&1 || true)
  echo "$summary_out"
  if [ "$st" != "ok" ]; then
    echo "operation $id did not finish ok (status=$st)"
    return 1
  fi
  return 0
}

plan_and_run() {
  local req=$1 p
  p=$(api POST /api/v1/storage/plan "$req") || { echo "plan failed: $p"; return 1; }
  exec_plan "$p"
}

detect_osdisk() {
  local src
  src=$(findmnt -no SOURCE /) || die "could not determine root mount source"
  OSDISK=/dev/$(lsblk -rsno NAME,TYPE "$src" | awk '$2 == "disk" { print $1; exit }')
  if [ -z "${OSDISK#/dev/}" ] || [ ! -b "$OSDISK" ]; then
    die "could not resolve OS disk from $src (got '$OSDISK')"
  fi
  export OSDISK
}

dev_by_serial() {
  lsblk -dno PATH,SERIAL | awk -v s="$1" '$2 == s { print $1 }'
}

# require_trial_dev SERIAL: resolves a DYSR* disk and refuses OS disk / ambiguous matches.
require_trial_dev() {
  local serial=$1 matches count path dtype
  if [[ ! "$serial" =~ ^DYSR[A-Z0-9]+$ ]]; then
    echo "refusing non-trial disk serial '$serial'" >&2
    return 1
  fi
  matches=$(dev_by_serial "$serial")
  count=$(printf '%s\n' "$matches" | awk 'NF{c++} END{print c+0}')
  if [ "$count" -ne 1 ]; then
    echo "expected 1 block device for serial $serial, found $count ($matches)" >&2
    return 1
  fi
  path=$(printf '%s\n' "$matches" | awk 'NF{print; exit}')
  if [ "$path" = "$OSDISK" ]; then
    echo "refusing to touch OS disk $OSDISK (matched $serial)" >&2
    return 1
  fi
  dtype=$(lsblk -dno TYPE "$path" 2>/dev/null || true)
  if [ "$dtype" != "disk" ]; then
    echo "$path ($serial) is not a whole disk (type=$dtype)" >&2
    return 1
  fi
  printf '%s\n' "$path"
}

disk_api() {
  api GET /api/v1/storage | jq -e --arg p "$1" ".disks[] | select(.path == \$p) | $2"
}

mount_backed_by() {
  local mp=$1 expected_dev=$2 src resolved
  mountpoint -q "$mp" || { echo "$mp is not mounted"; return 1; }
  src=$(findmnt -no SOURCE "$mp") || { echo "findmnt failed for $mp"; return 1; }
  resolved=$(readlink -f "$src") || { echo "readlink failed for $src"; return 1; }
  if [ "$resolved" != "$expected_dev" ]; then
    echo "$mp is backed by $resolved (source $src), expected $expected_dev"
    return 1
  fi
  return 0
}

verify_manifest_target() {
  local key=$1 dir=$2
  local mf="$MANIFEST_DIR/manifest-$key.sha256"
  local cf="$MANIFEST_DIR/count-$key.txt"
  local expected_count actual_count bad_lines

  [ -s "$mf" ] || { echo "missing manifest $mf"; return 1; }
  [ -s "$cf" ] || { echo "missing count file $cf"; return 1; }
  expected_count=$(cat "$cf")
  actual_count=$(find "$dir" -type f | wc -l)
  if [ "$actual_count" != "$expected_count" ]; then
    echo "$dir file count mismatch: actual=$actual_count expected=$expected_count"
    return 1
  fi
  if ! sha256sum -c --quiet "$mf" >/dev/null 2>&1; then
    bad_lines=$(sha256sum -c "$mf" 2>&1 | grep -v ': OK$' | awk 'NR<=15{print}')
    echo "SHA256 verification failed for $key ($dir):"
    echo "$bad_lines"
    return 1
  fi
  return 0
}

verify_all_manifests() {
  local label=$1
  check "$label: external manifest integrity intact" sha256sum -c --quiet "$MANIFEST_DIR/manifests.sha256"
  check "$label: d1 branch count and every SHA256 match" verify_manifest_target d1 "/mnt/disk1/$CORPUS_REL"
  check "$label: d2 branch count and every SHA256 match" verify_manifest_target d2 "/mnt/disk2/$CORPUS_REL"
  check "$label: d3 branch count and every SHA256 match" verify_manifest_target d3 "/mnt/disk3/$CORPUS_REL"
  check "$label: mergerfs pool count ($EXPECTED_TOTAL_FILES) and every SHA256 match" verify_manifest_target pool "$POOL_MP/$CORPUS_REL"
}

verify_content_files() {
  local label=$1 c
  for c in /var/snapraid/snapraid.content /mnt/disk1/snapraid.content /mnt/disk2/snapraid.content /mnt/disk3/snapraid.content; do
    check "$label: content file $c exists and is non-empty" test -s "$c"
  done
}

verify_parity_files() {
  local label=$1
  check "$label: parity file /mnt/parity1/snapraid.parity is non-empty" test -s /mnt/parity1/snapraid.parity
  check "$label: 2-parity file /mnt/parity2/snapraid.2-parity is non-empty" test -s /mnt/parity2/snapraid.2-parity
}

verify_sync_refused_while_missing() {
  local label=$1
  shift
  local missing_mps=("$@")
  local p1_before p2_before resp mp

  p1_before=$(stat -c '%s:%Y' /mnt/parity1/snapraid.parity)
  p2_before=$(stat -c '%s:%Y' /mnt/parity2/snapraid.2-parity)

  if resp=$(api POST /api/v1/storage/plan '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}' 2>&1); then
    bad "$label: sync_array plan must be refused while disks are missing" "$resp"
  else
    ok "$label: sync_array plan is refused while disks are missing"
    if grep -qiE 'refused|not mounted|empty|missing' <<<"$resp"; then
      ok "$label: sync refusal includes diagnostic reason"
      note "sync refusal: $(echo "$resp" | tr '\n' ' ' | cut -c1-180)"
    else
      bad "$label: sync refusal missing diagnostic explanation" "$resp"
    fi
  fi

  check "$label: parity1 file untouched after refused sync" test "$(stat -c '%s:%Y' /mnt/parity1/snapraid.parity)" = "$p1_before"
  check "$label: parity2 file untouched after refused sync" test "$(stat -c '%s:%Y' /mnt/parity2/snapraid.2-parity)" = "$p2_before"
  for mp in "${missing_mps[@]}"; do
    check "$label: unmounted $mp remains empty" bash -c 'test -z "$(ls -A "$0")"' "$mp"
  done
}

check_mergerfs_after_replace() {
  local label=$1
  if mountpoint -q "$POOL_MP"; then
    ok "$label: mergerfs pool $POOL_MP is mounted after replacement"
  else
    bad "$label: mergerfs pool $POOL_MP is NOT mounted after replacement (attempting fallback mount for checksum diagnostics)"
    systemctl start "$(systemd-escape --path --suffix=mount "$POOL_MP")" >/dev/null 2>&1 || mount "$POOL_MP" >/dev/null 2>&1 || true
  fi
}

export -f api op exec_plan plan_and_run wait_for dev_by_serial disk_api mount_backed_by

if [ -z "$PHASE" ]; then
  echo "usage: $0 <install|setup-and-sync|post-reboot-verify|single-disk-replace|dual-disk-replace|final-reboot-verify|adopt-btrfs|verify-adoption|cache>" >&2
  exit 2
fi

require_guest_ownership
detect_osdisk

case "$PHASE" in
install)
  section "phase: install (package checksum + apt install)"
  export DEBIAN_FRONTEND=noninteractive
  check "release .deb is present in guest" test -f "$DEB"
  actual_sha256=$(sha256sum "$DEB" | awk '{print $1}')
  note "guest .deb sha256: $actual_sha256"
  check "release .deb SHA256 matches local artifact" test -n "${EXPECTED_DEB_SHA256:-}" -a "$actual_sha256" = "${EXPECTED_DEB_SHA256:-}"
  check ".deb Package metadata is diskyard" test "$(dpkg-deb -f "$DEB" Package)" = "diskyard"
  check ".deb Version metadata is 2.0.0" test "$(dpkg-deb -f "$DEB" Version)" = "2.0.0"
  check ".deb Architecture metadata is amd64" test "$(dpkg-deb -f "$DEB" Architecture)" = "amd64"

  apt-get update -qq >/dev/null 2>&1 || die "apt-get update failed"
  apt-get install -y -qq "$DEB" >/tmp/apt-diskyard.log 2>&1 || die "apt install diskyard .deb failed" "$(tail -20 /tmp/apt-diskyard.log)"
  ok "apt installed $DEB"

  check "diskyard package status is install ok installed" test "$(dpkg-query -W -f='${Status}' diskyard)" = "install ok installed"
  check "diskyard package version is 2.0.0" test "$(dpkg-query -W -f='${Version}' diskyard)" = "2.0.0"
  check "diskyard --version reports 2.0.0" test "$(/usr/local/bin/diskyard --version)" = "diskyard version 2.0.0"
  check "dpkg -V diskyard passes cleanly" dpkg -V diskyard

  apt-get install -y -qq snapraid mergerfs jq curl python3 e2fsprogs btrfs-progs fdisk >/tmp/apt-tools.log 2>&1 || die "failed installing snapraid/mergerfs/tools" "$(tail -20 /tmp/apt-tools.log)"
  ok "installed snapraid, mergerfs, jq, curl, python3, e2fsprogs"
  check "snapraid binary is installed" command -v snapraid
  check "mergerfs binary is installed" command -v mergerfs
  note "versions: $(snapraid --version | awk 'NR==1{print}') | $(mergerfs -V 2>&1 | awk 'NR==1{print}')"

  check "enable and start diskyardd and diskyard-web" systemctl enable --now diskyardd diskyard-web
  check "diskyardd is active" wait_for 20 systemctl is-active diskyardd
  check "diskyard-web is active" wait_for 20 systemctl is-active diskyard-web
  check "web console answers" wait_for 20 curl -sf "$B/api/v1/session"

  KEY=$(runuser -u _diskyard -- diskyard key add snapraid-trial --scopes admin | jq -er .token) || die "failed creating admin API key"
  printf '%s\n' "$KEY" > "$KEY_FILE"
  chmod 0600 "$KEY_FILE"
  export KEY B
  check "admin API key authenticates" api GET /api/v1/status

  check "OS disk is not offered as available" bash -c 'api GET /api/v1/storage | jq -e --arg p "$OSDISK" ".disks[] | select(.path == \$p) | .available == false"'
  check "all 5 initial DYSR disks are offered as available whole disks with by-id paths" bash -c 'api GET /api/v1/storage | jq -e "[.disks[] | select((.serial // \"\") | test(\"^DYSR(D[123]|P[12])$\")) | select(.available and (.inUseBy // \"\") == \"\" and (.byId | startswith(\"/dev/disk/by-id/\")))] | length == 5"'
  ;;

setup-and-sync)
  section "phase: setup-and-sync (create_pool 3+2 + mergerfs, 3,150 files, manifests, sync)"
  load_key
  check "diskyardd and diskyard-web are active" systemctl is-active diskyardd diskyard-web
  check "web console answers" wait_for 20 curl -sf "$B/api/v1/session"

  D1=$(require_trial_dev DYSRD1) || die "failed resolving DYSRD1"
  D2=$(require_trial_dev DYSRD2) || die "failed resolving DYSRD2"
  D3=$(require_trial_dev DYSRD3) || die "failed resolving DYSRD3"
  P1=$(require_trial_dev DYSRP1) || die "failed resolving DYSRP1"
  P2=$(require_trial_dev DYSRP2) || die "failed resolving DYSRP2"
  note "initial disks: d1=$D1 d2=$D2 d3=$D3 p1=$P1 p2=$P2 (os=$OSDISK)"

  create_req=$(jq -nc \
    --arg pool "$POOL_NAME" \
    --arg mp "$POOL_MP" \
    --arg d1 "$D1" --arg d2 "$D2" --arg d3 "$D3" \
    --arg p1 "$P1" --arg p2 "$P2" \
    '{action:"create_pool", kind:"snapraid", pool:$pool, mountpoint:$mp, filesystem:"ext4", devices:[$d1,$d2,$d3], parityDevices:[$p1,$p2]}')

  create_plan=$(api POST /api/v1/storage/plan "$create_req") || die "create_pool plan failed" "$create_plan"
  ok "planned create_pool SnapRAID 3 data + 2 parity with mergerfs"
  check "create_pool plan is destructive with steps" bash -c 'jq -e ".destructive == true and .action == \"create_pool\" and .kind == \"snapraid\" and (.steps | length) > 0" <<<"$0"' "$create_plan"

  if out=$(exec_plan "$create_plan" 2>&1); then
    ok "executed create_pool SnapRAID 3+2 with mergerfs"
  else
    die "create_pool execution failed" "$out"
  fi

  check "d1 mounted on $D1 at /mnt/disk1" mount_backed_by /mnt/disk1 "$D1"
  check "d2 mounted on $D2 at /mnt/disk2" mount_backed_by /mnt/disk2 "$D2"
  check "d3 mounted on $D3 at /mnt/disk3" mount_backed_by /mnt/disk3 "$D3"
  check "parity1 mounted on $P1 at /mnt/parity1" mount_backed_by /mnt/parity1 "$P1"
  check "parity2 mounted on $P2 at /mnt/parity2" mount_backed_by /mnt/parity2 "$P2"
  check "mergerfs pool mounted at $POOL_MP" mountpoint -q "$POOL_MP"

  check "/etc/snapraid.conf configures 3 data and 2 parity disks" bash -c '
    grep -q "^parity /mnt/parity1/snapraid\.parity$" /etc/snapraid.conf &&
    grep -q "^2-parity /mnt/parity2/snapraid\.2-parity$" /etc/snapraid.conf &&
    grep -q "^data d1 /mnt/disk1/$" /etc/snapraid.conf &&
    grep -q "^data d2 /mnt/disk2/$" /etc/snapraid.conf &&
    grep -q "^data d3 /mnt/disk3/$" /etc/snapraid.conf
  '
  check "/etc/fstab has persistent mergerfs entry requiring all 3 data mounts" bash -c '
    grep -E "[[:space:]]/srv/media[[:space:]]+fuse\.mergerfs[[:space:]]" /etc/fstab |
    grep -q "x-systemd\.requires-mounts-for=/mnt/disk1" &&
    grep -E "[[:space:]]/srv/media[[:space:]]+fuse\.mergerfs[[:space:]]" /etc/fstab |
    grep -q "x-systemd\.requires-mounts-for=/mnt/disk2" &&
    grep -E "[[:space:]]/srv/media[[:space:]]+fuse\.mergerfs[[:space:]]" /etc/fstab |
    grep -q "x-systemd\.requires-mounts-for=/mnt/disk3"
  '
  check "Storage API reports SnapRAID 3-data / 2-parity online" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\" and .layout == \"3-data / 2-parity\" and (.members | length) == 5 and all(.members[]; .state == \"online\"))"'
  check "Storage API reports mergerfs media pool online with 3 branches" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"mergerfs\" and .name == \"media\" and .mountpoint == \"/srv/media\" and .state == \"online\" and (.members | length) == 3 and .sizeBytes > 0)"'

  section "generating $EXPECTED_TOTAL_FILES nontrivial distinct files across all branches and pool"
  python3 - "$POOL_MP" "$CORPUS_REL" <<'PY' || die "corpus generation failed"
import hashlib
import os
import sys

pool_mp = sys.argv[1]
corpus_rel = sys.argv[2]

def write_file(path: str, size: int, seed_tag: str) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    header = f"diskyard-snapraid-trial:{seed_tag}:size={size}\n".encode("ascii")
    payload_len = max(0, size - len(header))
    body = hashlib.shake_128(f"body:{seed_tag}".encode("utf-8")).digest(payload_len)
    with open(path, "wb") as f:
        f.write(header)
        f.write(body)

# 950 distinct files written directly onto each of the 3 branches (2,850 files).
for b_idx in (1, 2, 3):
    base = f"/mnt/disk{b_idx}/{corpus_rel}/direct-d{b_idx}"
    for i in range(940):
        sub = f"nested dir/sub {i % 10:02d}" if i % 19 == 0 else f"dir_{i % 20:02d}"
        ext = "txt" if i % 5 == 0 else "bin"
        size = 2048 + ((i * 997 + b_idx * 313) % 22528)
        rel = f"{sub}/file_d{b_idx}_{i:04d}.{ext}"
        write_file(os.path.join(base, rel), size, f"d{b_idx}:{i}")
    # 10 multi-block (>256 KiB SnapRAID block size) files per branch.
    for j in range(10):
        size = 327680 + j * 32768 + b_idx * 4096
        rel = f"multiblock/blob_d{b_idx}_{j:02d}.bin"
        write_file(os.path.join(base, rel), size, f"d{b_idx}:big:{j}")

# 300 distinct files written through the mergerfs pool mount (total = 3,150 files).
pool_base = os.path.join(pool_mp, corpus_rel, "via-pool")
for i in range(294):
    sub = f"pool set/dir {i % 5:02d}" if i % 11 == 0 else f"batch_{i % 10:02d}"
    size = 4096 + ((i * 1237) % 28672)
    rel = f"{sub}/pool_file_{i:04d}.dat"
    write_file(os.path.join(pool_base, rel), size, f"pool:{i}")
for j in range(6):
    size = 393216 + j * 16384
    rel = f"multiblock/pool_blob_{j:02d}.bin"
    write_file(os.path.join(pool_base, rel), size, f"pool:big:{j}")
PY
  sync
  ok "generated $EXPECTED_TOTAL_FILES nontrivial files across branches and mergerfs pool"

  c_d1=$(find "/mnt/disk1/$CORPUS_REL" -type f | wc -l)
  c_d2=$(find "/mnt/disk2/$CORPUS_REL" -type f | wc -l)
  c_d3=$(find "/mnt/disk3/$CORPUS_REL" -type f | wc -l)
  c_pool=$(find "$POOL_MP/$CORPUS_REL" -type f | wc -l)
  p_d1=$(find "/mnt/disk1/$CORPUS_REL/via-pool" -type f 2>/dev/null | wc -l || echo 0)
  p_d2=$(find "/mnt/disk2/$CORPUS_REL/via-pool" -type f 2>/dev/null | wc -l || echo 0)
  p_d3=$(find "/mnt/disk3/$CORPUS_REL/via-pool" -type f 2>/dev/null | wc -l || echo 0)
  note "file counts: total=$c_pool (d1=$c_d1 [via-pool=$p_d1], d2=$c_d2 [via-pool=$p_d2], d3=$c_d3 [via-pool=$p_d3])"

  check "pool has exact $EXPECTED_TOTAL_FILES files (>= 3000)" test "$c_pool" -eq "$EXPECTED_TOTAL_FILES"
  check "branch file counts sum exactly to pool count" test "$((c_d1 + c_d2 + c_d3))" -eq "$EXPECTED_TOTAL_FILES"
  check "every branch holds at least 950 files" test "$c_d1" -ge 950 -a "$c_d2" -ge 950 -a "$c_d3" -ge 950
  check "all 300 via-pool files landed on underlying branches" test "$((p_d1 + p_d2 + p_d3))" -eq 300
  check "no zero-byte files exist in corpus" bash -c 'test "$(find "$0" -type f -empty | wc -l)" -eq 0' "$POOL_MP/$CORPUS_REL"

  # Record external SHA256 manifests outside the pool and branch disks.
  rm -rf "$MANIFEST_DIR"
  mkdir -p "$MANIFEST_DIR"
  chmod 0700 "$MANIFEST_DIR"
  check "manifest directory is on OS root filesystem, outside pool" bash -c 'test "$(stat -c %d "$0")" = "$(stat -c %d /)" && test "$(stat -c %d "$0")" != "$(stat -c %d "$1")"' "$MANIFEST_DIR" "$POOL_MP"

  find "/mnt/disk1/$CORPUS_REL" -type f -print0 | sort -z | xargs -0 sha256sum > "$MANIFEST_DIR/manifest-d1.sha256"
  find "/mnt/disk2/$CORPUS_REL" -type f -print0 | sort -z | xargs -0 sha256sum > "$MANIFEST_DIR/manifest-d2.sha256"
  find "/mnt/disk3/$CORPUS_REL" -type f -print0 | sort -z | xargs -0 sha256sum > "$MANIFEST_DIR/manifest-d3.sha256"
  find "$POOL_MP/$CORPUS_REL" -type f -print0 | sort -z | xargs -0 sha256sum > "$MANIFEST_DIR/manifest-pool.sha256"
  printf '%s\n' "$c_d1" > "$MANIFEST_DIR/count-d1.txt"
  printf '%s\n' "$c_d2" > "$MANIFEST_DIR/count-d2.txt"
  printf '%s\n' "$c_d3" > "$MANIFEST_DIR/count-d3.txt"
  printf '%s\n' "$c_pool" > "$MANIFEST_DIR/count-pool.txt"
  sha256sum "$MANIFEST_DIR"/manifest-*.sha256 "$MANIFEST_DIR"/count-*.txt > "$MANIFEST_DIR/manifests.sha256"

  distinct_hashes=$(awk '{print $1}' "$MANIFEST_DIR/manifest-pool.sha256" | sort -u | wc -l)
  check "all $EXPECTED_TOTAL_FILES corpus files have distinct SHA256 digests" test "$distinct_hashes" -eq "$EXPECTED_TOTAL_FILES"
  verify_all_manifests "initial"

  section "initial SnapRAID sync"
  if out=$(plan_and_run '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}' 2>&1); then
    ok "initial sync_array completed"
  else
    die "initial sync_array failed" "$out"
  fi
  verify_parity_files "initial sync"
  verify_content_files "initial sync"
  check "snapraid diff reports zero pending changes after initial sync" snapraid diff
  check "snapraid status reports no errors after initial sync" bash -c 'out=$(snapraid status) && grep -q "No error detected\." <<<"$out"'
  note "parity sizes: $(du -h /mnt/parity1/snapraid.parity /mnt/parity2/snapraid.2-parity | tr '\n' ' ')"
  sync
  ;;

post-reboot-verify)
  section "phase: post-reboot-verify (prove mounted after genuine reboot)"
  load_key
  boot_id_now=$(cat /proc/sys/kernel/random/boot_id)
  note "boot_id before=${BOOT_ID_BEFORE:-<unset>} after=$boot_id_now"
  check "genuine reboot confirmed (boot_id changed)" test -n "${BOOT_ID_BEFORE:-}" -a -n "$boot_id_now" -a "$boot_id_now" != "${BOOT_ID_BEFORE:-}"
  check "diskyardd is active after reboot" wait_for 30 systemctl is-active diskyardd
  check "diskyard-web is active after reboot" wait_for 30 systemctl is-active diskyard-web
  check "web console answers after reboot" wait_for 30 curl -sf "$B/api/v1/session"

  D1=$(require_trial_dev DYSRD1) || die "DYSRD1 missing after reboot"
  D2=$(require_trial_dev DYSRD2) || die "DYSRD2 missing after reboot"
  D3=$(require_trial_dev DYSRD3) || die "DYSRD3 missing after reboot"
  P1=$(require_trial_dev DYSRP1) || die "DYSRP1 missing after reboot"
  P2=$(require_trial_dev DYSRP2) || die "DYSRP2 missing after reboot"

  check "d1 mounted on $D1 after reboot" mount_backed_by /mnt/disk1 "$D1"
  check "d2 mounted on $D2 after reboot" mount_backed_by /mnt/disk2 "$D2"
  check "d3 mounted on $D3 after reboot" mount_backed_by /mnt/disk3 "$D3"
  check "parity1 mounted on $P1 after reboot" mount_backed_by /mnt/parity1 "$P1"
  check "parity2 mounted on $P2 after reboot" mount_backed_by /mnt/parity2 "$P2"
  check "mergerfs pool $POOL_MP auto-mounted after reboot" mountpoint -q "$POOL_MP"

  check "Storage API reports SnapRAID online and syncable after reboot" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\" and .canSync == true and (.members | length) == 5 and all(.members[]; .state == \"online\"))"'
  check "Storage API reports mergerfs pool online after reboot" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"mergerfs\" and .mountpoint == \"/srv/media\" and .state == \"online\" and (.members | length) == 3 and .sizeBytes > 0)"'
  verify_all_manifests "post-reboot-1"
  check "snapraid diff is clean after reboot" snapraid diff
  sync
  ;;

single-disk-replace)
  section "phase: single-disk-replace (d2 physically detached -> sync refused -> replace_disk targetMember:d2)"
  load_key
  boot_id_now=$(cat /proc/sys/kernel/random/boot_id)
  note "boot_id before=${BOOT_ID_BEFORE:-<unset>} after=$boot_id_now"
  check "boot after offline disk pull 1 confirmed" test -n "${BOOT_ID_BEFORE:-}" -a "$boot_id_now" != "${BOOT_ID_BEFORE:-}"
  check "diskyardd is active" wait_for 30 systemctl is-active diskyardd
  check "diskyard-web is active" wait_for 30 systemctl is-active diskyard-web
  check "web console answers" wait_for 30 curl -sf "$B/api/v1/session"

  check "detached disk DYSRD2 is physically absent" test -z "$(dev_by_serial DYSRD2)"
  REP1=$(require_trial_dev DYSRREP1) || die "replacement blank disk DYSRREP1 not found"
  D1=$(require_trial_dev DYSRD1) || die "surviving DYSRD1 not found"
  D3=$(require_trial_dev DYSRD3) || die "surviving DYSRD3 not found"
  P1=$(require_trial_dev DYSRP1) || die "surviving DYSRP1 not found"
  P2=$(require_trial_dev DYSRP2) || die "surviving DYSRP2 not found"
  note "single-disk loss state: missing=d2(DYSRD2), replacement=$REP1(DYSRREP1), survivors d1=$D1 d3=$D3 p1=$P1 p2=$P2"

  refuse "/mnt/disk2 is not mounted while d2 is missing" mountpoint -q /mnt/disk2
  check "/mnt/disk2 is empty while d2 is missing" bash -c 'test -z "$(ls -A /mnt/disk2)"'
  refuse "mergerfs pool $POOL_MP did not mount over missing d2" mountpoint -q "$POOL_MP"
  check "surviving d1, d3, parity1, parity2 are mounted" bash -c 'mountpoint -q /mnt/disk1 && mountpoint -q /mnt/disk3 && mountpoint -q /mnt/parity1 && mountpoint -q /mnt/parity2'
  check "blank replacement $REP1 is available in Storage API" wait_for 15 disk_api "$REP1" '.available == true and (.inUseBy // "") == ""'
  check "Storage API marks SnapRAID degraded with d2 faulted and canSync=false" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e "(.pools[] | select(.kind == \"snapraid\") | .state != \"online\" and .canSync == false and any(.members[]; .name == \"d2\" and .state == \"faulted\")) and (.problems | any(test(\"d2|/mnt/disk2\")))"'

  verify_sync_refused_while_missing "single-missing(d2)" /mnt/disk2

  replace1_req=$(jq -nc --arg dev "$REP1" \
    '{action:"replace_disk", kind:"snapraid", pool:"snapraid", targetMember:"d2", devices:[$dev], filesystem:"ext4"}')
  replace1_plan=$(api POST /api/v1/storage/plan "$replace1_req") || die "single replace_disk plan failed" "$replace1_plan"
  ok "planned single replace_disk (targetMember: d2 -> $REP1)"
  check "single replace_disk plan includes snapraid fix -d d2 and check -d d2" bash -c '
    jq -e ".destructive == true and
      (.steps | any(.program == \"snapraid\" and (.args | index(\"fix\") != null and index(\"d2\") != null))) and
      (.steps | any(.program == \"snapraid\" and (.args | index(\"check\") != null and index(\"d2\") != null)))" <<<"$0"
  ' "$replace1_plan"

  if out=$(exec_plan "$replace1_plan" 2>&1); then
    ok "executed single replace_disk (targetMember: d2)"
  else
    die "single replace_disk execution failed" "$out"
  fi

  check "d2 is mounted on replacement disk $REP1" mount_backed_by /mnt/disk2 "$REP1"
  check "surviving d1, d3, parity1, parity2 remain on expected disks" bash -c '
    mount_backed_by /mnt/disk1 "$0" &&
    mount_backed_by /mnt/disk3 "$1" &&
    mount_backed_by /mnt/parity1 "$2" &&
    mount_backed_by /mnt/parity2 "$3"
  ' "$D1" "$D3" "$P1" "$P2"
  verify_content_files "post-single-replace"
  check_mergerfs_after_replace "post-single-replace"
  verify_all_manifests "post-single-replace"

  check "Storage API reports SnapRAID online and syncable after single replace" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\" and .canSync == true and all(.members[]; .state == \"online\"))"'
  if out=$(plan_and_run '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}' 2>&1); then
    ok "sync_array succeeded after single-disk replacement"
  else
    die "sync_array failed after single-disk replacement" "$out"
  fi
  verify_parity_files "post-single-replace-sync"
  check "snapraid diff is clean after single-disk replace + sync" snapraid diff
  check "snapraid status reports no errors after single-disk replace + sync" bash -c 'out=$(snapraid status) && grep -q "No error detected\." <<<"$out"'
  sync
  ;;

dual-disk-replace)
  section "phase: dual-disk-replace (d1+d2 physically detached -> sync refused -> replace_disk targetMembers:[d1,d2])"
  load_key
  boot_id_now=$(cat /proc/sys/kernel/random/boot_id)
  note "boot_id before=${BOOT_ID_BEFORE:-<unset>} after=$boot_id_now"
  check "boot after offline disk pull 2 confirmed" test -n "${BOOT_ID_BEFORE:-}" -a "$boot_id_now" != "${BOOT_ID_BEFORE:-}"
  check "diskyardd is active" wait_for 30 systemctl is-active diskyardd
  check "diskyard-web is active" wait_for 30 systemctl is-active diskyard-web
  check "web console answers" wait_for 30 curl -sf "$B/api/v1/session"

  check "detached disk DYSRD1 is physically absent" test -z "$(dev_by_serial DYSRD1)"
  check "detached disk DYSRREP1 is physically absent" test -z "$(dev_by_serial DYSRREP1)"
  REP2A=$(require_trial_dev DYSRREP2A) || die "replacement blank disk DYSRREP2A not found"
  REP2B=$(require_trial_dev DYSRREP2B) || die "replacement blank disk DYSRREP2B not found"
  D3=$(require_trial_dev DYSRD3) || die "surviving DYSRD3 not found"
  P1=$(require_trial_dev DYSRP1) || die "surviving DYSRP1 not found"
  P2=$(require_trial_dev DYSRP2) || die "surviving DYSRP2 not found"
  check "two replacement disks are distinct devices" test "$REP2A" != "$REP2B"
  note "dual-disk loss state: missing=d1,d2; replacements d1->$REP2A(DYSRREP2A), d2->$REP2B(DYSRREP2B); survivors d3=$D3 p1=$P1 p2=$P2"

  refuse "/mnt/disk1 is not mounted while d1 is missing" mountpoint -q /mnt/disk1
  refuse "/mnt/disk2 is not mounted while d2 is missing" mountpoint -q /mnt/disk2
  refuse "mergerfs pool $POOL_MP did not mount over missing d1+d2" mountpoint -q "$POOL_MP"
  check "surviving d3, parity1, parity2 are mounted" bash -c 'mountpoint -q /mnt/disk3 && mountpoint -q /mnt/parity1 && mountpoint -q /mnt/parity2'
  check "both blank replacements ($REP2A, $REP2B) are available in Storage API" wait_for 15 bash -c 'disk_api "$0" ".available == true and (.inUseBy // \"\") == \"\"" && disk_api "$1" ".available == true and (.inUseBy // \"\") == \"\""' "$REP2A" "$REP2B"
  check "Storage API marks SnapRAID degraded with BOTH d1 and d2 faulted and canSync=false" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e "(.pools[] | select(.kind == \"snapraid\") | .state != \"online\" and .canSync == false and any(.members[]; .name == \"d1\" and .state == \"faulted\") and any(.members[]; .name == \"d2\" and .state == \"faulted\") and any(.members[]; .name == \"d3\" and .state == \"online\")) and (.problems | any(test(\"d1|/mnt/disk1\"))) and (.problems | any(test(\"d2|/mnt/disk2\")))"'

  verify_sync_refused_while_missing "dual-missing(d1+d2)" /mnt/disk1 /mnt/disk2

  # Fail-closed validation checks on malformed multi-disk replace_disk requests.
  refuse "replace_disk refuses both targetMember and targetMembers together" api POST /api/v1/storage/plan "$(jq -nc --arg a "$REP2A" --arg b "$REP2B" '{action:"replace_disk",kind:"snapraid",pool:"snapraid",targetMember:"d1",targetMembers:["d1","d2"],devices:[$a,$b]}')"
  refuse "replace_disk refuses targetMembers/devices count mismatch" api POST /api/v1/storage/plan "$(jq -nc --arg a "$REP2A" '{action:"replace_disk",kind:"snapraid",pool:"snapraid",targetMembers:["d1","d2"],devices:[$a]}')"
  refuse "replace_disk refuses duplicate targetMembers" api POST /api/v1/storage/plan "$(jq -nc --arg a "$REP2A" --arg b "$REP2B" '{action:"replace_disk",kind:"snapraid",pool:"snapraid",targetMembers:["d1","d1"],devices:[$a,$b]}')"
  refuse "replace_disk refuses duplicate devices" api POST /api/v1/storage/plan "$(jq -nc --arg a "$REP2A" '{action:"replace_disk",kind:"snapraid",pool:"snapraid",targetMembers:["d1","d2"],devices:[$a,$a]}')"

  replace2_req=$(jq -nc --arg a "$REP2A" --arg b "$REP2B" \
    '{action:"replace_disk", kind:"snapraid", pool:"snapraid", targetMembers:["d1","d2"], devices:[$a,$b], filesystem:"ext4"}')
  replace2_plan=$(api POST /api/v1/storage/plan "$replace2_req") || die "dual replace_disk plan failed" "$replace2_plan"
  ok "planned simultaneous dual replace_disk (targetMembers:[d1,d2] -> [$REP2A,$REP2B])"
  check "dual replace_disk plan runs one combined snapraid fix for both d1 and d2" bash -c '
    jq -e ".destructive == true and
      (.steps | any(.program == \"snapraid\" and (.args | index(\"fix\") != null and index(\"d1\") != null and index(\"d2\") != null))) and
      (.steps | any(.program == \"snapraid\" and (.args | index(\"check\") != null and index(\"d1\") != null))) and
      (.steps | any(.program == \"snapraid\" and (.args | index(\"check\") != null and index(\"d2\") != null)))" <<<"$0"
  ' "$replace2_plan"

  if out=$(exec_plan "$replace2_plan" 2>&1); then
    ok "executed simultaneous dual replace_disk (targetMembers:[d1,d2])"
  else
    die "dual replace_disk execution failed" "$out"
  fi

  # Prove ordered pairing: targetMembers[0]=d1 -> devices[0]=REP2A, targetMembers[1]=d2 -> devices[1]=REP2B.
  check "ordered pairing: d1 (/mnt/disk1) is mounted on devices[0]=$REP2A (DYSRREP2A)" mount_backed_by /mnt/disk1 "$REP2A"
  check "ordered pairing: d2 (/mnt/disk2) is mounted on devices[1]=$REP2B (DYSRREP2B)" mount_backed_by /mnt/disk2 "$REP2B"
  check "surviving d3, parity1, parity2 remain on original disks" bash -c '
    mount_backed_by /mnt/disk3 "$0" &&
    mount_backed_by /mnt/parity1 "$1" &&
    mount_backed_by /mnt/parity2 "$2"
  ' "$D3" "$P1" "$P2"
  verify_content_files "post-dual-replace"
  check_mergerfs_after_replace "post-dual-replace"
  verify_all_manifests "post-dual-replace"

  check "Storage API reports SnapRAID online and syncable after dual replace" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\" and .canSync == true and all(.members[]; .state == \"online\"))"'
  if out=$(plan_and_run '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}' 2>&1); then
    ok "sync_array succeeded after dual-disk replacement"
    check "explicit sync ran after recovery even with a clean diff" grep -Fq '$ snapraid sync' <<<"$out"
  else
    die "sync_array failed after dual-disk replacement" "$out"
  fi
  verify_parity_files "post-dual-replace-sync"
  check "snapraid diff is clean after dual-disk replace + sync" snapraid diff

  section "SnapRAID scrub via packaged API"
  if out=$(plan_and_run '{"action":"scrub_pool","kind":"snapraid","pool":"snapraid"}' 2>&1); then
    ok "scrub_pool succeeded"
  else
    die "scrub_pool failed" "$out"
  fi
  check "Storage API shows SnapRAID online with scrub status" wait_for 30 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\") | (.lastScrub // \"\") | test(\"scrubbed|not scrubbed\")"'
  check "snapraid status reports no errors after scrub" bash -c 'out=$(snapraid status) && grep -q "No error detected\." <<<"$out"'
  sync
  ;;

final-reboot-verify)
  section "phase: final-reboot-verify (persistence after dual replacement + scrub + reboot)"
  load_key
  boot_id_now=$(cat /proc/sys/kernel/random/boot_id)
  note "boot_id before=${BOOT_ID_BEFORE:-<unset>} after=$boot_id_now"
  check "genuine final reboot confirmed (boot_id changed)" test -n "${BOOT_ID_BEFORE:-}" -a -n "$boot_id_now" -a "$boot_id_now" != "${BOOT_ID_BEFORE:-}"
  check "diskyardd is active after final reboot" wait_for 30 systemctl is-active diskyardd
  check "diskyard-web is active after final reboot" wait_for 30 systemctl is-active diskyard-web
  check "web console answers after final reboot" wait_for 30 curl -sf "$B/api/v1/session"

  REP2A=$(require_trial_dev DYSRREP2A) || die "DYSRREP2A missing after final reboot"
  REP2B=$(require_trial_dev DYSRREP2B) || die "DYSRREP2B missing after final reboot"
  D3=$(require_trial_dev DYSRD3) || die "DYSRD3 missing after final reboot"
  P1=$(require_trial_dev DYSRP1) || die "DYSRP1 missing after final reboot"
  P2=$(require_trial_dev DYSRP2) || die "DYSRP2 missing after final reboot"

  check "d1 persisted on $REP2A (DYSRREP2A) after final reboot" mount_backed_by /mnt/disk1 "$REP2A"
  check "d2 persisted on $REP2B (DYSRREP2B) after final reboot" mount_backed_by /mnt/disk2 "$REP2B"
  check "d3 persisted on $D3 (DYSRD3) after final reboot" mount_backed_by /mnt/disk3 "$D3"
  check "parity1 persisted on $P1 (DYSRP1) after final reboot" mount_backed_by /mnt/parity1 "$P1"
  check "parity2 persisted on $P2 (DYSRP2) after final reboot" mount_backed_by /mnt/parity2 "$P2"
  check "mergerfs pool $POOL_MP auto-mounted after final reboot" mountpoint -q "$POOL_MP"

  verify_parity_files "final-reboot"
  verify_content_files "final-reboot"
  verify_all_manifests "final-reboot"

  check "Storage API reports SnapRAID online (3-data / 2-parity, all 5 members online, canSync=true)" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"snapraid\" and .state == \"online\" and .layout == \"3-data / 2-parity\" and .canSync == true and (.members | length) == 5 and all(.members[]; .state == \"online\"))"'
  check "Storage API reports mergerfs pool online with 3 online branches and positive size" wait_for 15 bash -c 'api GET /api/v1/storage | jq -e ".pools[] | select(.kind == \"mergerfs\" and .name == \"media\" and .mountpoint == \"/srv/media\" and .state == \"online\" and (.members | length) == 3 and all(.members[]; .state == \"online\") and .sizeBytes > 0)"'
  check "Storage API reports no SnapRAID or mergerfs problems after final reboot" bash -c 'api GET /api/v1/storage | jq -e "(.problems | any(test(\"SnapRAID|mergerfs|/mnt/disk|/mnt/parity|/srv/media\"; \"i\"))) | not"'
  check "snapraid diff is clean after final reboot" snapraid diff
  check "snapraid status reports no errors after final reboot" bash -c 'out=$(snapraid status) && grep -q "No error detected\." <<<"$out"'

  section "recreate mergerfs over the recovered filesystems without formatting"
  check "remove only the mergerfs view" plan_and_run '{"action":"destroy_pool","kind":"mergerfs","pool":"media"}'
  refuse "parity is not eligible as a branch" api POST /api/v1/storage/plan '{"action":"create_pool","kind":"mergerfs","pool":"media","mountpoint":"/srv/media","branches":["/mnt/parity1"]}'
  check "pool the first two mounted disks" plan_and_run '{"action":"create_pool","kind":"mergerfs","pool":"media","mountpoint":"/srv/media","branches":["/mnt/disk1","/mnt/disk2"]}'
  check "add the third mounted disk" plan_and_run '{"action":"add_disk","kind":"mergerfs","pool":"media","branches":["/mnt/disk3"]}'
  verify_all_manifests "rebuilt-mergerfs"
  check "reload the persisted mergerfs configuration" bash -c 'systemctl daemon-reload && systemctl restart srv-media.mount'
  verify_all_manifests "remounted-mergerfs"
  check "re-pooling left parity current" snapraid diff

  section "service journal check"
  journalctl -u diskyardd -u diskyard-web --no-pager -o cat 2>/dev/null | tail -30 | sed 's/^/      /'
  refuse "no sandbox denials in diskyardd/diskyard-web journals" bash -c 'journalctl -u diskyardd -u diskyard-web --no-pager -o cat | grep -iE "permission denied|operation not permitted|read-only file system"'
  check "both services remain active" systemctl is-active diskyardd diskyard-web
  ;;

cache)
  section "phase: cache placement and open writers"
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq cifs-utils nfs-kernel-server nfs-common || die "cache fixture dependencies failed"
  bash "$T/cache.sh" || die "cache experiment failed"
  ok "reproduced stale writes and verified closed-writer controls"
  ;;

adopt-btrfs)
  section "phase: adopt existing Btrfs data with an empty second disk"
  load_key
  set -eo pipefail
  work=$MANIFEST_DIR
  mkdir -p "$work" /var/snapraid
  # Match the 64-sector partition offset on the source HDDs. Only use
  # the four blank, serial-checked virtual disks of this fresh guest.
  for n in 1 2; do
    dev=$(require_trial_dev "DYSRD$n")
    printf 'label: gpt\nfirst-lba: 64\nstart=64\n' | sfdisk -q "$dev"
    udevadm settle
    test "$(lsblk -ndo START "${dev}1")" -eq 64
    mkfs.btrfs -q "${dev}1"
    mkdir "/mnt/adopt$n" "/mnt/parity$n"
    echo "UUID=$(blkid -s UUID -o value "${dev}1") /mnt/adopt$n btrfs defaults 0 0" >>/etc/fstab
    parity=$(require_trial_dev "DYSRP$n")
    mkfs.ext4 -q "$parity"
    echo "UUID=$(blkid -s UUID -o value "$parity") /mnt/parity$n ext4 defaults 0 2" >>/etc/fstab
  done
  systemctl daemon-reload
  mount /mnt/adopt1
  dd if=/dev/urandom of=/mnt/adopt1/photo bs=1M count=4 status=none
  chown 99:100 /mnt/adopt1/photo
  chmod 0640 /mnt/adopt1/photo
  ln /mnt/adopt1/photo /mnt/adopt1/linked
  (cd /mnt/adopt1 && sha256sum photo linked > "$work/files")
  umount /mnt/adopt1
  mount -o ro,rescue=nologreplay /mnt/adopt1
  check "read-only preflight verifies existing files" bash -c 'cd /mnt/adopt1 && sha256sum -c "$1"' _ "$work/files"
  refuse "read-only original rejects writes" touch /mnt/adopt1/probe
  umount /mnt/adopt1
  for mp in /mnt/adopt{1,2} /mnt/parity{1,2}; do
    mount "$mp"
    mountpoint -q "$mp"
  done
  (cd /mnt/adopt1 && sha256sum -c "$work/files")
  check "second Btrfs filesystem is genuinely empty" test -z "$(ls -A /mnt/adopt2)"
  cat >/etc/snapraid.conf <<'CONF'
parity /mnt/parity1/adopt.parity
2-parity /mnt/parity2/adopt.2-parity
content /var/snapraid/adopt.content
content /mnt/adopt1/adopt.content
content /mnt/adopt2/adopt.content
data d1 /mnt/adopt1/
data d2 /mnt/adopt2/
CONF
  sync_req='{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'
  check "pool existing Btrfs disks without formatting" plan_and_run '{"action":"create_pool","kind":"mergerfs","pool":"adopt","mountpoint":"/srv/adopt","branches":["/mnt/adopt1","/mnt/adopt2"]}'
  check "first sync accepts empty mounted Btrfs" plan_and_run "$sync_req"
  check "initial sync wrote the empty branch content copy" test -s /mnt/adopt2/adopt.content
  check "subsequent guarded sync succeeds" plan_and_run "$sync_req"
  test -s /mnt/parity1/adopt.parity && test -s /mnt/parity2/adopt.2-parity || die "missing parity"
  check "verify both parity files against adopted data" snapraid check
  check "pooled hashes match the original files" bash -c 'cd /srv/adopt && sha256sum -c "$1"' _ "$work/files"
  check "owner, group, mode and hard links preserved" test "$(stat -c '%u:%g:%a:%h' /mnt/adopt1/photo)" = 99:100:640:2
  mv /mnt/adopt2/adopt.content "$work/saved.content"
  if out=$(api POST /api/v1/storage/plan "$sync_req" 2>&1); then
    die "unexpectedly empty initialized branch allowed sync"
  fi
  check "unexpectedly empty initialized disk blocks sync" grep -qi 'empty' <<<"$out"
  mv "$work/saved.content" /mnt/adopt2/adopt.content
  check "restoring the content copy leaves parity clean" snapraid diff
  ;;

verify-adoption)
  load_key
  check "pooled Btrfs disks remounted on reboot" mountpoint -q /srv/adopt
  check "original files survived reboot" bash -c 'cd /srv/adopt && sha256sum -c "$1"' _ "$MANIFEST_DIR/files"
  check "post-reboot sync accepts both disks" plan_and_run '{"action":"sync_array","kind":"snapraid","pool":"snapraid"}'
  check "post-reboot parity verification" snapraid check
  ;;

*)
  echo "unknown phase: $PHASE" >&2
  exit 2
  ;;
esac

section "phase $PHASE: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
