#!/usr/bin/env bash
# run.sh: the nightly backup of this workstation's home directory to its own restic repository in the B2 bucket of the hosts' backups
# (hermes docs/backup.md, "The workstation"). Runs as you, from a systemd user timer (workstation-backup.timer).
#
#   run.sh                  one backup: backup.sh, the hosts' own script (SQLite copies, retention), then a check once a week
#   run.sh <restic args...> restic against the repository, for example `run.sh snapshots` or
#                           `run.sh restore latest --target /stage/restore --include /home/me/projects/x` (lands in the state directory below)
#
#   ~/.config/rootiest/workstation-backup.env      RESTIC_REPOSITORY, RESTIC_PASSWORD, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY (setup.sh; 0600)
#   ~/.config/rootiest/workstation-backup.exclude  what this machine leaves out besides `excludes` here; a line may start with ~/
#   ~/.local/state/workstation-backup              the stage: SQLite copies, restic's cache, the log
set -euo pipefail
unset CDPATH # with it, cd prints the folder and $(cd … && pwd) gives two lines
here=$(cd "$(dirname "$0")" && pwd)
env_file=${WSB_ENV:-$HOME/.config/rootiest/workstation-backup.env}
own_excludes=${WSB_EXCLUDES:-$HOME/.config/rootiest/workstation-backup.exclude}
state=${WSB_STATE:-$HOME/.local/state/workstation-backup}
image=${WSB_IMAGE:-workstation-backup}
name=$(uname -n)
[ -f "$env_file" ] || { echo "missing $env_file: run setup.sh first"; exit 1; }
mkdir -p "$state/job" "$state/dumps" "$state/cache"

# The home directory is mounted read-only and the container runs as you: a backup cannot change a file, or read one you cannot.
# shellcheck disable=SC2054 # the commas are docker's
args=(--rm --network host --user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges --env-file "$env_file"
  -e "SOURCE=$name" -e PARTIAL_OK=1 -e GOGC=50 -e RESTIC_CACHE_DIR=/stage/cache -e HOME=/tmp
  -e "RESTIC_TIMEOUT_BACKUP=${RESTIC_TIMEOUT_BACKUP:-64800}" -e "RESTIC_TIMEOUT_PRUNE=${RESTIC_TIMEOUT_PRUNE:-7200}"
  --memory "${WSB_MEMORY:-3g}" --cpus 2 --cpu-shares 128 --tmpfs /tmp -v "$HOME:$HOME:ro" -v "$state:/stage")
# a throwaway repository in the tests
[ -z "${WSB_TEST_REPO:-}" ] || args+=(-v "$WSB_TEST_REPO:/repo")
restic() { docker run "${args[@]}" --entrypoint restic "$image" "$@"; }

if [ $# -gt 0 ]; then
  restic "$@"
  exit
fi

exec 9> "$state/run.lock"
flock -n 9 || { echo "$(date -Iseconds) the previous backup is still running"; exit 1; }
# the log names every database that was not open (hundreds a night): keep its last part. It is appended to, so it can be cut in place.
log=$state/backup.log
if [ "$(stat -c %s "$log" 2> /dev/null || echo 0)" -gt 5000000 ]; then
  tail -c 1000000 "$log" > "$log.tmp" && cat "$log.tmp" > "$log"
  rm -f "$log.tmp"
fi
failed() { notify-send -u critical "Backup failed" "This computer's backup did not finish. See $log" 2> /dev/null || true; }
trap 'rc=$?; [ $rc = 0 ] || failed; exit $rc' EXIT

printf '%s\n' "$HOME" > "$state/job/paths"
: > "$state/job/services" # no reports: the status page lists services, not this machine
{
  cat "$here/excludes"
  [ ! -f "$own_excludes" ] || cat "$own_excludes"
  printf '%s\n' "$state"
} | sed "s|^~/|$HOME/|" > "$state/job/excludes"

# restic exits 10 only when there is no repository: any other failure (the network, a wrong password) must not start an init over one
rc=0
restic cat config > /dev/null 2>&1 || rc=$?
case $rc in
  0) ;;
  10) echo "$(date -Iseconds) no repository yet: init" && restic init ;;
  *) echo "$(date -Iseconds) cannot open the repository (restic exit $rc)"; exit 1 ;;
esac
docker run "${args[@]}" --name workstation-backup "$image"

# Once a week: the repository's structure, and one pack in a hundred read back. It fails too when files were hidden with a stolen key.
if [ -z "$(find "$state/checked" -mtime -7 2> /dev/null)" ]; then
  echo "== $(date -Iseconds) check"
  restic check --read-data-subset=1%
  touch "$state/checked"
fi
date -Iseconds > "$state/last-success"
