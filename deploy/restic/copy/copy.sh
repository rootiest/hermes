#!/usr/bin/env bash
# copy.sh: the second copy of every host's restic repository, in a second Backblaze B2 account (hermes #224, docs/backup.md "The second copy").
# Runs on the workstation from a systemd user timer (restic-copy.timer, Persistent=true: a run missed while the laptop was off or asleep starts
# when it is back).
#
#   copy.sh [host...]                    the weekly run, per host (all by default): restic copy from rootiest-backups into
#                                        rootiest-backups-copy/<host> (initialized on the first run with the source's chunker parameters),
#                                        then forget and prune with the hosts' retention, then the restore check (verify.sh) against the copy
#   copy.sh verify [--dry-run] [host...] only the restore check
#   copy.sh restic <host> <args...>      restic against a host's copy, for example `copy.sh restic atlas snapshots`
#
# The result of a run (not of verify or restic) is recorded on RECORD_HOST as the Hermes job restic-copy, so the status page shows a run that
# fails, or none within its schedule's grace.
#
# Keys and passwords, all mode 0600 (made by hand, hermes docs/backup.md):
#   ~/.config/rootiest/b2-copy.env        COPY_B2_BUCKET, COPY_B2_S3_ENDPOINT, COPY_B2_KEY_ID/_KEY (write, no deleteFiles),
#                                         SOURCE_B2_KEY_ID/_KEY (read-only on rootiest-backups), <HOST>_SOURCE_PASSWORD, <HOST>_COPY_PASSWORD
#   ~/.config/rootiest/b2-copy-prune.env  PRUNE_B2_KEY_ID/_KEY (deleteFiles on the copy bucket), loaded only for forget and prune
set -euo pipefail
unset CDPATH # with it, cd prints the folder and $(cd … && pwd) gives two lines
here=$(cd "$(dirname "$0")" && pwd)
env_file=${COPY_ENV:-$HOME/.config/rootiest/b2-copy.env}
prune_file=${PRUNE_ENV:-$HOME/.config/rootiest/b2-copy-prune.env}
state=${COPY_STATE:-$HOME/.local/state/restic-copy}
hosts_all=(hestia atlas heracles prometheus daedalus)
source_bucket=${SOURCE_B2_BUCKET:-rootiest-backups}
source_endpoint=${SOURCE_B2_S3_ENDPOINT:-https://s3.us-east-005.backblazeb2.com}
record_host=${RECORD_HOST:-heracles}
ssh_key=${COPY_SSH_KEY:-$HOME/.ssh/id_restic_copy} # authorize.sh: its own key, which the hosts let run remote.sh and nothing else
ssh_pq_key=${COPY_SSH_PQ_KEY:-${ssh_key}_pq}       # its post-quantum second key: the hosts ask two keys per login (same restriction)
image=${COPY_IMAGE:-restic-copy}
t_copy=${RESTIC_TIMEOUT_COPY:-86400} t_forget=${RESTIC_TIMEOUT_PRUNE:-7200}

set -a
# shellcheck disable=SC1090
. "$env_file"
set +a
mkdir -p "$state" "$state/cache"
log() { echo "$(date -Iseconds) $*"; }

# r <host> <key: copy|prune> <docker args...> -- <restic args...>: restic in the image against the host's copy, within $tl seconds when set
# (timeout runs in the container: killing the docker client would leave it running). The source, when a command
# names it (--from-repo rclone:src:...), is read through rclone with the read-only key: restic's s3: backend takes one AWS_* key pair.
r() {
  local h=$1 key=$2 H pw spw kid ksec
  shift 2
  H=${h^^}
  pw=${H}_COPY_PASSWORD spw=${H}_SOURCE_PASSWORD
  if [ "$key" = prune ]; then
    # shellcheck disable=SC1090
    kid=$(. "$prune_file" && echo "$PRUNE_B2_KEY_ID") ksec=$(. "$prune_file" && echo "$PRUNE_B2_KEY")
  else
    kid=$COPY_B2_KEY_ID ksec=$COPY_B2_KEY
  fi
  local dargs=()
  while [ $# -gt 0 ] && [ "$1" != -- ]; do dargs+=("$1"); shift; done
  [ "${1:-}" = -- ] && shift
  [ -n "${tl:-}" ] && { dargs+=(--entrypoint timeout); set -- -k 30 "$tl" restic "$@"; }
  AWS_ACCESS_KEY_ID=$kid AWS_SECRET_ACCESS_KEY=$ksec RESTIC_PASSWORD=${!pw} RESTIC_FROM_PASSWORD=${!spw} \
    RESTIC_REPOSITORY="s3:$COPY_B2_S3_ENDPOINT/$COPY_B2_BUCKET/$h" \
    RCLONE_CONFIG_SRC_TYPE=s3 RCLONE_CONFIG_SRC_PROVIDER=Other RCLONE_CONFIG_SRC_ENDPOINT=$source_endpoint \
    RCLONE_CONFIG_SRC_ACCESS_KEY_ID=$SOURCE_B2_KEY_ID RCLONE_CONFIG_SRC_SECRET_ACCESS_KEY=$SOURCE_B2_KEY \
    docker run --rm --network host --cpu-shares 128 \
    -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e RESTIC_PASSWORD -e RESTIC_FROM_PASSWORD -e RESTIC_REPOSITORY \
    -e RCLONE_CONFIG_SRC_TYPE -e RCLONE_CONFIG_SRC_PROVIDER -e RCLONE_CONFIG_SRC_ENDPOINT \
    -e RCLONE_CONFIG_SRC_ACCESS_KEY_ID -e RCLONE_CONFIG_SRC_SECRET_ACCESS_KEY \
    -v "$state/cache:/root/.cache/restic" "${dargs[@]}" "$image" "$@"
}
src() { echo "rclone:src:$source_bucket/$1"; }

# rs <host> <services|noted|record N>: ssh to the host with the job's own key only (remote.sh answers there). Your ssh config is not read, so a
# security key in it is never offered (nobody is there to touch it); the address and host key alias are taken from it, as yourself.
rs() {
  local h=$1 hn ka port
  shift
  read -r hn ka port < <(env -u ROOTIEST_AGENT ssh -G "$h" 2> /dev/null |
    awk '$1 == "hostname" {n = $2} $1 == "hostkeyalias" {a = $2} $1 == "port" {p = $2} END {print n, (a ? a : n), p}')
  ssh -F /dev/null -o HostName="$hn" -o HostKeyAlias="$ka" -o Port="${port:-22}" -o User=rootiest -o IdentityFile="$ssh_key" -o IdentityFile="$ssh_pq_key" \
    -o IdentitiesOnly=yes -o IdentityAgent=none -o BatchMode=yes -o ConnectTimeout=20 -o StrictHostKeyChecking=yes "$h" "$@"
}

# verify <host> [--dry-run]: verify.sh, the hosts' weekly restore check, against the copy. Its services list is the host's own, from the
# host's last run (stage/job/services, written there by hermes backup job --files); the last one fetched is used when the host does not answer.
verify() {
  local h=$1 st=$state/$1
  shift
  mkdir -p "$st/job"
  if rs "$h" services > "$st/job/services.new" &&
    [ -s "$st/job/services.new" ]; then
    mv "$st/job/services.new" "$st/job/services"
  else
    rm -f "$st/job/services.new"
    [ -s "$st/job/services" ] || { log "$h: verify: no services list from $h, and none fetched before"; return 1; }
    log "$h: verify: $h did not answer; the services list of $(date -r "$st/job/services" -Iseconds) is used"
  fi
  r "$h" copy -e "SOURCE=$h" -e "VERIFY_MAX_MB=${VERIFY_MAX_MB:-2048}" -v "$st:/stage" --name "restic-copy-verify-$h" --entrypoint /verify.sh -- "$@"
}

# one <host>: the weekly run for one host
one() {
  local h=$1 rc=0 crc=0 copied
  # restic exits 10 only when there is no repository: any other failure (the network, B2, a wrong password) must not start an init over one
  r "$h" copy -- cat config > /dev/null 2>&1 || crc=$?
  case $crc in
    0) ;;
    10)
      log "$h: no copy repository yet: init with the source's chunker parameters"
      r "$h" copy -- init --from-repo "$(src "$h")" --copy-chunker-params || return 1 ;;
    *) log "$h: cannot open the copy repository (restic exit $crc)"; return 1 ;;
  esac
  log "$h: copy"
  # --no-lock: the source is read with a key that cannot write restic's lock (the copy is still locked). A pack the host prunes meanwhile
  # fails this run, and the next copies it from the snapshots that are left.
  tl=$t_copy r "$h" copy --name "restic-copy-$h" -- --no-lock copy --from-repo "$(src "$h")" || { log "$h: copy failed"; return 1; }
  copied=$(date +%s)
  log "$h: forget and prune"
  if tl=$t_forget r "$h" prune --name "restic-copy-prune-$h" -- forget --host "$h" --group-by host \
    --keep-last 6 --keep-daily 7 --keep-weekly 4 --keep-monthly 5 --prune --max-unused 0 > "$state/forget.out" 2>&1; then
    grep -E '^(remove|keep|total)|snapshots|this removes' "$state/forget.out" || true
  else
    tail -n 20 "$state/forget.out"
    log "$h: forget/prune failed"
    rc=1
  fi
  rm -f "$state/forget.out"
  log "$h: restore check"
  if verify "$h"; then
    noted "$h" "$copied"
  else
    log "$h: restore check failed"
    rc=1
  fi
  return $rc
}

# noted <host> <epoch>: tell the host's Hermes when its repository was last copied, with a restore from the copy checked: it adds the time to
# the host's backup reports, and the status page shows it ("copy 3d"). When it cannot be written the page keeps the older time, which is still true.
noted() {
  local h=$1 t=$2
  printf '{"last_copy":"%s","last_copy_epoch":%s}\n' "$(date -u -d "@$t" +%Y-%m-%dT%H:%M:%SZ)" "$t" | rs "$h" noted ||
    log "$h: could not note the copy time on $h"
}

case "${1:-}" in
  ssh) # copy.sh ssh <host> <services|noted|record N>: what the job does on a host, by hand (authorize.sh checks the key with it)
    shift
    rs "$@"
    exit ;;
  restic)
    h=${2:?usage: copy.sh restic <host> <args...>}
    shift 2
    exec 9> "$state/run.lock"
    flock -w 60 9 || { echo "a copy run is going"; exit 1; }
    r "$h" copy -- "$@"
    exit ;;
  verify)
    shift
    dry=()
    [ "${1:-}" = --dry-run ] && { dry=(--dry-run); shift; }
    exec 9> "$state/run.lock"
    flock -w 3600 9 || { log "verify: a copy run is still going after an hour"; exit 1; }
    rc=0
    for h in "${@:-${hosts_all[@]}}"; do verify "$h" "${dry[@]}" || rc=1; done
    exit $rc ;;
esac

ctx=$here/..
[ -f "$here/verify.sh" ] && ctx=$here # installed: verify.sh beside it (install.sh)
docker image inspect "$image" > /dev/null 2>&1 || docker build -q -t "$image" -f "$here/Dockerfile" "$ctx" > /dev/null
exec 9> "$state/run.lock"
flock -w 3600 9 || { log "previous run still going after an hour"; exit 1; }
log "== copy run: ${*:-${hosts_all[*]}}"
rc=0
for h in "${@:-${hosts_all[@]}}"; do
  one "$h" || rc=1
done
log "== copy run: $([ $rc = 0 ] && echo ok || echo FAILED)"
# Recorded on the Hermes host (the workstation runs no Hermes); a failure to record shows as the job going stale, not as this run failing
[ $# -gt 0 ] || rs "$record_host" record "$rc" || log "could not record the run on $record_host"
exit $rc
