#!/usr/bin/env bash
# Tests deploy/restic/run.sh with stub docker and hermes. Its question to Hermes (hermes docs/rollout/backups-and-icon-deploys.md, M5d): an added directory is mounted (unless
# a mount already covers it) and written to stage/move.*; a skipped report is written to move.skip; a Hermes that fails or is missing leaves the
# run on the last answer's lists, with no move files, and with no answer ever it fails; the log says why (#222). The lists come from
# `hermes backup job --files` (M5e).
# `run.sh verify` (M5b). A run that meets a running one, and a dump that hangs (M5c).
set -u
cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)" || exit 1
pass=0; fail=0
ok() { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $1" >&2; }

T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/job"
cp deploy/restic/run.sh deploy/restic/dumps.sh "$T/job/"
cat > "$T/job/job.env" <<'S'
SOURCE=testhost
NAME=Test
MEMORY=64m
S
cat > "$T/bin/docker" <<'S'
#!/bin/sh
# stub: `docker ps` lists a Postgres container only with DUMP set; its `exec` dumps, or hangs with DUMP=hang; `docker run` records its arguments
case "$1" in
  run) echo "$*" > "$DOCKER_ARGS" ;;
  ps) [ -n "${DUMP:-}" ] && echo "db postgres:16" ;;
  exec) [ "${DUMP:-}" = hang ] && exec sleep 60; echo "-- PostgreSQL database cluster dump complete" ;;
esac
exit 0
S
cat > "$T/bin/hermes" <<'S'
#!/bin/sh
# stub: `backup job --files <dir>` writes the manifest's lists (M5e), then says what the placement adds and skips (M5d)
[ "${HERMES_FAIL:-}" = quiet ] && exit 3
[ -n "${HERMES_FAIL:-}" ] && { echo "no state database" >&2; exit 1; }
if [ "$3" = --files ]; then
  mkdir -p "$4"
  printf '# written by the stub\n/srv/docker\n/srv/caddy:ro\n/srv/hermes\n' > "$4/mounts"
  printf '/srv/docker\n/srv/caddy\n/srv/hermes\n' > "$4/paths"
  printf '*.log\n' > "$4/excludes"
  printf 'vault /srv/docker/vaultwarden\n' > "$4/services"
fi
echo "add vault /srv/docker/vaultwarden"
echo "add git /opt/gitea /opt/gitea-extra"
echo "skip support"
S
chmod +x "$T/bin/docker" "$T/bin/hermes"
export PATH="$T/bin:$PATH" DOCKER_ARGS="$T/args" HERMES_BIN="$T/bin/hermes"
run() { (cd "$T/job" && ./run.sh) > "$T/out" 2>&1; echo $?; }

# no answer from Hermes and no job files from an earlier run: nothing to back up, the run fails before any container
[ "$(HERMES_FAIL=1 run)" = 1 ] && ok || bad "a first run with no answer did not fail: $(cat "$T/out")"
grep -q "there are no job files from an earlier run" "$T/out" && ok || bad "the first run without an answer is not logged: $(cat "$T/out")"
[ -e "$T/args" ] && bad "a run with no job files started its container" || ok
[ -e "$T/job/stage/move.err" ] && bad "a failed first run left its error for a later run to report" || ok

[ "$(run)" = 0 ] && ok || bad "run fails: $(cat "$T/out")"
grep -q -- "-v /srv/docker:/srv/docker -v /srv/caddy:/srv/caddy:ro -v /srv/hermes:/srv/hermes" "$T/args" && ok || bad "the manifest's mounts are not mounted: $(cat "$T/args")"
grep -qx "vault /srv/docker/vaultwarden" "$T/job/stage/job/services" && [ ! -e "$T/job/stage/job.new" ] && ok || bad "the answer's files are not in stage/job"
grep -q -- "-v /opt/gitea:/opt/gitea" "$T/args" && grep -q -- "-v /opt/gitea-extra:/opt/gitea-extra" "$T/args" && ok || bad "the added directories are not mounted: $(cat "$T/args")"
grep -q -- "-v /srv/docker/vaultwarden:" "$T/args" && bad "a directory under an existing mount was mounted again" || ok
[ "$(cat "$T/job/stage/move.paths")" = "$(printf '/srv/docker/vaultwarden\n/opt/gitea\n/opt/gitea-extra')" ] && ok || bad "move.paths: $(cat "$T/job/stage/move.paths")"
grep -qx "git /opt/gitea /opt/gitea-extra" "$T/job/stage/move.services" && ok || bad "move.services: $(cat "$T/job/stage/move.services")"
[ "$(cat "$T/job/stage/move.skip")" = support ] && ok || bad "move.skip: $(cat "$T/job/stage/move.skip")"
grep -q "move: no report for support" "$T/out" && ok || bad "the skip is not logged"

# the host's settings: mounted read-only under /host by default; a list of its own in job.env replaces it, and a folder that is not there is left out
grep -q -- "--mount type=bind,src=/etc,dst=/host/etc,readonly" "$T/args" && grep -q -- "src=/usr/local,dst=/host/usr/local,readonly" "$T/args" && ok || bad "the host's settings are not mounted: $(cat "$T/args")"
grep -q "secrets" "$T/args" && bad "the secrets folder is mounted" || ok
mkdir -p "$T/settings"
HOST_SETTINGS="$T/settings $T/nowhere" run > /dev/null
grep -q -- "--mount type=bind,src=$T/settings,dst=/host$T/settings,readonly" "$T/args" && ok || bad "HOST_SETTINGS is not used: $(cat "$T/args")"
grep -q "nowhere\|src=/etc," "$T/args" && bad "a missing folder, or the default list beside HOST_SETTINGS, is mounted: $(cat "$T/args")" || ok
[ -e "$T/nowhere" ] && bad "a missing folder was made" || ok
[ -d "$T/job/stage/host" ] && ok || bad "stage/host is missing"
HOST_SETTINGS="" run > /dev/null
grep -q "dst=/host" "$T/args" && bad "an empty HOST_SETTINGS still mounts something" || ok

HERMES_FAIL=1 run > /dev/null
[ -e "$T/job/stage/move.paths" ] || [ -e "$T/job/stage/move.skip" ] && bad "a failed Hermes left move files" || ok
grep -q "hermes backup job did not answer (no state database); the run uses the job files of " "$T/out" && ok || bad "the failure is not logged: $(cat "$T/out")"
grep -q -- "-v /srv/caddy:/srv/caddy:ro" "$T/args" && ok || bad "the last answer's mounts were not used: $(cat "$T/args")"
grep -q -- "--name job-restic-backup" "$T/args" && ok || bad "the backup did not run after a failed Hermes"

HERMES_BIN=/nonexistent run > /dev/null
grep -q "the run uses the job files of" "$T/out" && grep -q -- "--name job-restic-backup" "$T/args" && ok || bad "a missing Hermes stopped the run"
grep -q "did not answer (no executable hermes at /nonexistent)" "$T/out" && ok || bad "a missing Hermes is not named in the log: $(cat "$T/out")"
HERMES_FAIL=quiet run > /dev/null
grep -q "did not answer (exit 3, nothing on stderr)" "$T/out" && ok || bad "a Hermes that fails without a word is not logged with its status: $(cat "$T/out")"

# `run.sh verify`: verify.sh in the image, its arguments passed on, the lists asked for, no move files; it waits for a backup holding run.lock, then gives up
rm -f "$T/args" "$T/job/stage/move.paths"
(cd "$T/job" && ./run.sh verify --dry-run) > "$T/out" 2>&1 && ok || bad "run.sh verify fails: $(cat "$T/out")"
grep -q -- "-e VERIFY_MAX_MB=1024 --name job-restic-verify --entrypoint /verify.sh restic-backup --dry-run" "$T/args" && ok || bad "verify args: $(cat "$T/args")"
grep -q -- "-v /srv/caddy:/srv/caddy:ro" "$T/args" && ok || bad "verify does not mount the manifest's paths: $(cat "$T/args")"
[ -e "$T/job/stage/move.paths" ] && bad "verify wrote move files" || ok
rm -f "$T/args"
flock "$T/job/run.lock" sleep 3 & sleep 0.5
(cd "$T/job" && VERIFY_WAIT=1 ./run.sh verify) > "$T/out" 2>&1 && bad "verify ran while a backup held the lock" || ok
[ -e "$T/args" ] && bad "verify started its container while a backup held the lock" || ok
grep -q "a backup is still running" "$T/out" && ok || bad "the wait is not logged: $(cat "$T/out")"
wait

# a backup that meets a running one waits, then fails (wrapped in hermes-job, a skip would count as a success; hermes docs/rollout/backups-and-icon-deploys.md, M5c)
rm -f "$T/args"
flock "$T/job/run.lock" sleep 3 & sleep 0.5
(cd "$T/job" && BACKUP_WAIT=1 ./run.sh) > "$T/out" 2>&1 && bad "a backup that met a running one exited 0" || ok
[ -e "$T/args" ] && bad "a backup started its container while another held the lock" || ok
grep -q "previous run still running after 1s" "$T/out" && ok || bad "the wait is not logged: $(cat "$T/out")"
wait
(cd "$T/job" && BACKUP_WAIT=5 ./run.sh) > "$T/out" 2>&1 && grep -q -- "--name job-restic-backup" "$T/args" && ok || bad "a backup after the lock was freed did not run: $(cat "$T/out")"

# a dump is written; a dump that hangs is cut off by RESTIC_TIMEOUT_DUMP and fails the dumps (DUMPS_OK=0), and the backup still runs
(cd "$T/job" && DUMP=1 ./run.sh) > "$T/out" 2>&1
grep -q "dump complete" "$T/job/stage/dumps/db.sql" && grep -q -- "-e DUMPS_OK=1" "$T/args" && ok || bad "a dump was not written: $(cat "$T/out")"
start=$(date +%s)
(cd "$T/job" && DUMP=hang RESTIC_TIMEOUT_DUMP=1 ./run.sh) > "$T/out" 2>&1
[ $(( $(date +%s) - start )) -lt 20 ] && ok || bad "a hung dump was not cut off in time"
grep -q "dump of db failed or timed out after 1s" "$T/out" && ok || bad "the hung dump is not logged: $(cat "$T/out")"
grep -q -- "-e DUMPS_OK=0" "$T/args" && ok || bad "the backup after a hung dump did not get DUMPS_OK=0: $(cat "$T/args")"
[ -e "$T/job/stage/dumps/db.sql" ] || [ -e "$T/job/stage/dumps/db.sql.tmp" ] && bad "a cut-off dump was left in stage/dumps" || ok

echo "restic-run: $pass passed, $fail failed"
[ "$fail" = 0 ]
