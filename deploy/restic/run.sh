#!/usr/bin/env bash
# run.sh [restic args...]: in the host's job directory (job.env, paths, excludes, services, .env), from cron. Without
# arguments it runs one backup: dumps.sh, then backup.sh in the restic-backup image; it waits for a run still going (below).
# `run.sh verify [--dry-run]` checks the backups can be read back (verify.sh).
# With other arguments it runs restic itself against the repository, for example `./run.sh snapshots` or
# `./run.sh restore latest --target /stage/restore --include /home/rootiest/docker/vaultwarden`.
# The container is capped (MEMORY in job.env) and runs at low CPU priority, so a backup cannot push the host into swap.
set -euo pipefail
cd "$(dirname "$0")"
. ./job.env
args=(--rm --network host --env-file .env -e "SOURCE=$SOURCE" -e "NAME=$NAME" -e GOGC=50 --memory "$MEMORY" --cpus 2 --cpu-shares 128
  -v "$PWD:/job:ro" -v "$PWD/stage:/stage" -v "$PWD/cache:/root/.cache/restic")
for m in "${MOUNTS[@]}"; do
  p=${m%:ro}
  if [ "$p" = "$m" ]; then args+=(-v "$p:$p"); else args+=(-v "$p:$p:ro"); fi
done
# `run.sh verify [--dry-run]` (weekly from cron, hermes docs/m5.md, M5b): verify.sh reads part of the repository back and restores a piece of
# each service. It waits up to an hour for a backup still going, so restic's locks never meet.
if [ "${1:-}" = verify ]; then
  shift
  exec 9> run.lock
  flock -w "${VERIFY_WAIT:-3600}" 9 || { echo "$(date -Iseconds) verify: a backup is still running after ${VERIFY_WAIT:-3600}s"; exit 1; }
  mkdir -p stage
  exec docker run "${args[@]}" -e "VERIFY_MAX_MB=${VERIFY_MAX_MB:-1024}" --name job-restic-verify --entrypoint /verify.sh restic-backup "$@"
fi
if [ $# -gt 0 ]; then
  exec docker run "${args[@]}" --name "job-restic-cli-$$-$RANDOM" --entrypoint restic restic-backup "$@"
fi
# A run that meets a running one (a backup, or `run.sh verify`) waits up to an hour, then fails: run under hermes-job, a run that only
# skipped would count as a success, and a stuck job would look healthy every six hours (hermes docs/m5.md, M5c; the stall of 2026-10-14)
exec 9> run.lock
flock -w "${BACKUP_WAIT:-3600}" 9 || { echo "$(date -Iseconds) previous run still running after ${BACKUP_WAIT:-3600}s"; exit 1; }
# What this run adds and leaves unreported because of where the failover groups are served (hermes docs/m5.md, M5d): `add <id> <dir>...`
# for a group this host serves away from its home (mounted here, backed up and reported), `skip <id>` for a group of this host served
# elsewhere (its stopped copy is still backed up, but a fresh report of it would hide where the writes are). backup.sh reads stage/move.*.
# Hermes missing or failing changes nothing: the run is as written.
covered() { local m; for m in "${MOUNTS[@]}"; do m=${m%:ro}; case "$1/" in "$m"/*) return 0 ;; esac; done; return 1; }
mkdir -p stage
rm -f stage/move.paths stage/move.services stage/move.skip
h=${HERMES_BIN:-$HOME/.local/share/hermes/current/hermes}
if [ -x "$h" ] && "$h" backup job > stage/move.out 2> stage/move.err; then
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
else
  echo "move: hermes backup job did not answer ($(head -c 200 stage/move.err 2>/dev/null)); the run is as written"
fi
rm -f stage/move.out stage/move.err
echo "== $(date -Iseconds) dumps"
ok=1
./dumps.sh || ok=0
docker run "${args[@]}" --name job-restic-backup -e "DUMPS_OK=$ok" restic-backup
