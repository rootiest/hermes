#!/usr/bin/env bash
# Tests deploy/restic/backup.sh against a stub restic: a forget that hangs is cut off by its time limit and the reports
# still renew; an ls that hangs leaves that report as it was (and is never summed half-read); a backup that hangs
# fails the run. 2026-10-14: a hung forget held the Atlas job for 20 hours.
set -u
cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)" || exit 1
pass=0; fail=0
ok() { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $1" >&2; }
expect() { [ "$2" = "$3" ] && ok || bad "$1: want '$3', got '$2'"; }

T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/job" "$T/stage" "$T/data"
printf '%s\n' "$T/data" > "$T/job/paths"; echo /nonexistent/excluded > "$T/job/excludes"; printf 'svc %s\n' "$T/data" > "$T/job/services"
cat > "$T/bin/restic" <<'S'
#!/bin/sh
# stub: HANG names the subcommand that never returns
[ "${HANG:-}" = "$1" ] && exec sleep 60
trap 'exit ${BACKUP_RC:-0}' EXIT
[ "$1" = backup ] || BACKUP_RC=0
case "$1" in
  backup) echo '{"message_type":"summary","snapshot_id":"abcdef0123456789","total_files_processed":1,"total_bytes_processed":10,"data_added":5}' ;;
  forget) echo "keep 3 snapshots:"; echo "3 snapshots" ;;
  ls) echo '{"struct_type":"node","type":"file","size":42}'; echo '{"struct_type":"node","type":"file","size":8}' ;;
esac
S
chmod +x "$T/bin/restic"
export PATH="$T/bin:$PATH" STAGE="$T/stage" JOB="$T/job" SOURCE=testhost NAME=Test
export RESTIC_TIMEOUT_BACKUP=2 RESTIC_TIMEOUT_FORGET=2 RESTIC_TIMEOUT_PRUNE=2 RESTIC_TIMEOUT_LS=2
run() { HANG=${1:-} sh deploy/restic/backup.sh > "$T/out" 2> "$T/err"; echo $?; }
report() { jq -r '.bytes' "$T/stage/reports/svc.json" 2>/dev/null; }

expect "normal run succeeds" "$(run)" 0
expect "normal run reports the size" "$(report)" 50
touch -d '2020-01-01' "$T/stage/reports/svc.json"

start=$(date +%s)
expect "a hung forget does not fail the run" "$(run forget)" 0
[ $(( $(date +%s) - start )) -lt 20 ] && ok || bad "hung forget was not cut off in time"
grep -q "restic forget failed or timed out" "$T/err" && ok || bad "no warning for the hung forget"
[ "$(stat -c %Y "$T/stage/reports/svc.json")" -gt 1600000000 ] && ok || bad "reports did not renew after a hung forget"
expect "report is still right" "$(report)" 50

touch -d '2020-01-01' "$T/stage/reports/svc.json"
expect "a hung ls does not fail the run" "$(run ls)" 0
grep -q "restic ls for svc failed or timed out" "$T/err" && ok || bad "no warning for the hung ls"
[ "$(stat -c %Y "$T/stage/reports/svc.json")" -lt 1600000000 ] && ok || bad "a hung ls rewrote the report"

[ "$(run backup)" != 0 ] && ok || bad "a hung backup did not fail the run"

# restic's exit 3: a snapshot that misses unreadable files. A failure on a server, fine on a workstation in use (PARTIAL_OK=1, workstation/run.sh)
export BACKUP_RC=3
expect "a partial snapshot fails a server's run" "$(run)" 3
expect "a partial snapshot is fine with PARTIAL_OK" "$(PARTIAL_OK=1 run)" 0
grep -q "some files could not be read" "$T/out" && ok || bad "no warning for the partial snapshot"
export BACKUP_RC=1
expect "any other failure still fails with PARTIAL_OK" "$(PARTIAL_OK=1 run)" 1
unset BACKUP_RC

[ ! -e "$T/stage/forget.out" ] && [ ! -e "$T/stage/ls.json" ] && ok || bad "temp files left behind"

echo "restic-timeouts: $pass passed, $fail failed"
[ "$fail" = 0 ]
