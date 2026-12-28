#!/usr/bin/env bash
# run.sh [restic args...]: in the host's job directory (job.env, .env), from cron. Without arguments it runs one backup: dumps.sh, then
# backup.sh in the restic-backup image; it waits for a run still going (below).
# `run.sh verify [--dry-run]` checks the backups can be read back (verify.sh).
# With other arguments it runs restic itself against the repository, for example `./run.sh snapshots` or
# `./run.sh restore latest --target /stage/restore --include /home/rootiest/docker/vaultwarden`.
# What a run backs up (paths, mounts, excludes, services) is the manifest's, written into stage/job by `hermes backup job --files` at the
# start of each run (hermes docs/rollout/backups-and-icon-deploys.md, M5e).
# The container is capped (MEMORY in job.env) and runs at low CPU priority, so a backup cannot push the host into swap.
set -euo pipefail
cd "$(dirname "$0")"
. ./job.env
mkdir -p stage
args=(--rm --network host --env-file .env -e "SOURCE=$SOURCE" -e "NAME=$NAME" -e "SQLITE_DUMP=${SQLITE_DUMP:-}" -e GOGC=50 --memory "$MEMORY" --cpus 2 --cpu-shares 128
  -v "$PWD:/job:ro" -v "$PWD/stage:/stage" -v "$PWD/cache:/root/.cache/restic")
mounts=()
# add_mounts: each path of stage/job/mounts at its own path (":ro" read-only), so snapshots show the host's real paths
add_mounts() {
  local m p
  [ -f stage/job/mounts ] || return 0
  while read -r m; do
    p=${m%:ro}
    mounts+=("$p")
    if [ "$p" = "$m" ]; then args+=(-v "$p:$p"); else args+=(-v "$p:$p:ro"); fi
  done < <(grep -v '^[[:space:]]*\(#\|$\)' stage/job/mounts)
}
# The manifest's lists for this run, and what it adds and leaves unreported because of where the failover groups are served (hermes
# docs/rollout/backups-and-icon-deploys.md, M5d): `add <id> <dir>...` for a group this host serves away from its home (mounted here, backed up and reported), `skip <id>`
# for a group of this host served elsewhere (its stopped copy is still backed up, but a fresh report of it would hide where the writes are).
# With Hermes missing or failing, the run uses the lists of the last answer, and adds and skips nothing; with no answer ever, it fails.
# Either way the log says why: the binary's path when it is missing, else what Hermes wrote to stderr, else its exit status (hermes #222).
h=${HERMES_BIN:-$HOME/.local/share/hermes/current/hermes}
ask() {
  local rc why
  rm -rf stage/job.new stage/move.paths stage/move.services stage/move.skip stage/move.err
  if [ ! -x "$h" ]; then
    why="no executable hermes at $h"
  elif "$h" backup job --files stage/job.new > stage/move.out 2> stage/move.err; then
    rm -rf stage/job stage/move.err
    mv stage/job.new stage/job
    return 0
  else
    rc=$?
    why=$(head -c 200 stage/move.err 2>/dev/null) || true
    [ -n "$why" ] || why="exit $rc, nothing on stderr"
  fi
  rm -rf stage/job.new stage/move.err
  : > stage/move.out
  if [ ! -f stage/job/mounts ]; then
    echo "$(date -Iseconds) hermes backup job did not answer ($why), and there are no job files from an earlier run"
    exit 1
  fi
  echo "move: hermes backup job did not answer ($why); the run uses the job files of $(date -r stage/job/mounts -Iseconds)"
}
# `run.sh verify [--dry-run]` (weekly from cron, hermes docs/rollout/backups-and-icon-deploys.md, M5b): verify.sh reads part of the repository back and restores a piece of
# each service. It waits up to an hour for a backup still going, so restic's locks never meet.
if [ "${1:-}" = verify ]; then
  shift
  exec 9> run.lock
  flock -w "${VERIFY_WAIT:-3600}" 9 || { echo "$(date -Iseconds) verify: a backup is still running after ${VERIFY_WAIT:-3600}s"; exit 1; }
  ask
  rm -f stage/move.out
  add_mounts
  exec docker run "${args[@]}" -e "VERIFY_MAX_MB=${VERIFY_MAX_MB:-1024}" --name job-restic-verify --entrypoint /verify.sh restic-backup "$@"
fi
if [ $# -gt 0 ]; then
  add_mounts # the last run's, as they are: a restic command by hand does not take the lock, so it does not rewrite them
  exec docker run "${args[@]}" --name "job-restic-cli-$$-$RANDOM" --entrypoint restic restic-backup "$@"
fi
# A run that meets a running one (a backup, or `run.sh verify`) waits up to an hour, then fails: run under hermes-job, a run that only
# skipped would count as a success, and a stuck job would look healthy every six hours (hermes docs/rollout/backups-and-icon-deploys.md, M5c; the stall of 2026-10-14)
exec 9> run.lock
flock -w "${BACKUP_WAIT:-3600}" 9 || { echo "$(date -Iseconds) previous run still running after ${BACKUP_WAIT:-3600}s"; exit 1; }
ask
add_mounts
covered() { local m; for m in "${mounts[@]}"; do case "$1/" in "$m"/*) return 0 ;; esac; done; return 1; }
while read -r kind id dirs; do
  case "$kind" in
    add)
      echo "$id $dirs" >> stage/move.services
      for d in $dirs; do
        echo "$d" >> stage/move.paths
        covered "$d" || args+=(-v "$d:$d")
      done
      echo "move: $id is backed up here ($dirs): its group is served by this host" ;;
    skip)
      echo "$id" >> stage/move.skip
      echo "move: no report for $id: its group is served elsewhere" ;;
  esac
done < stage/move.out
rm -f stage/move.out
# The host's settings outside ~/docker, which a rebuilt host needs (rootiest-infra docs/recovery.md): mounted read-only under /host, so they go
# straight into the encrypted repository and no copy of a key is left lying on the host. --mount, not -v: docker would make a missing folder.
# Not in the list, on purpose: ~/.secrets. HOST_SETTINGS in job.env replaces the list.
for p in ${HOST_SETTINGS-/etc /usr/local /var/spool/cron/crontabs /home/git "$HOME/.ssh" "$HOME/.config/hermes" "$HOME/.config/systemd/user" "$HOME/.local/bin"}; do
  if [ -d "$p" ]; then args+=(--mount "type=bind,src=$p,dst=/host$p,readonly"); fi
done
rm -rf stage/host
mkdir -p stage/host
{ apt-mark showmanual > stage/host/packages.txt; } 2>/dev/null || rm -f stage/host/packages.txt
echo "== $(date -Iseconds) dumps"
ok=1
./dumps.sh || ok=0
docker run "${args[@]}" --name job-restic-backup -e "DUMPS_OK=$ok" restic-backup
