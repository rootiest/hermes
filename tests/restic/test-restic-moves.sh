#!/usr/bin/env bash
# Tests deploy/restic/backup.sh with the move files run.sh writes from `hermes backup job` (hermes docs/m5.md, M5d): a directory of a failover
# group served here is backed up and reported even where an exclude names it; a report of a group served elsewhere is not written; with no
# move files the run is as before.
set -u
cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)" || exit 1
pass=0; fail=0
ok() { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $1" >&2; }

T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/job" "$T/stage" "$T/data" "$T/moved"
printf '%s\n' "$T/data" > "$T/job/paths"; printf '%s\n' "$T/moved" > "$T/job/excludes"; printf 'svc %s\n' "$T/data" > "$T/job/services"
cat > "$T/bin/restic" <<'S'
#!/bin/sh
# stub: records each backup's arguments and its exclude file
case "$1" in
  backup) echo "$*" > "$STAGE/args"; for a; do [ -n "${prev:-}" ] && cp "$a" "$STAGE/excludes.seen"; prev=; [ "$a" = --exclude-file ] && prev=1; done
    echo '{"message_type":"summary","snapshot_id":"abcdef0123456789","total_files_processed":1,"total_bytes_processed":10,"data_added":5}' ;;
  forget) echo "keep 3 snapshots:" ;;
  ls) echo '{"struct_type":"node","type":"file","size":7}' ;;
esac
S
chmod +x "$T/bin/restic"
export PATH="$T/bin:$PATH" STAGE="$T/stage" JOB="$T/job" SOURCE=testhost NAME=Test
run() { sh deploy/restic/backup.sh > "$T/out" 2> "$T/err"; echo $?; }

[ "$(run)" = 0 ] && ok || bad "a run without move files fails: $(cat "$T/err")"
grep -q -- " $T/moved " "$T/stage/args" && bad "an excluded directory was backed up without a move" || ok
grep -qx "$T/moved" "$T/stage/excludes.seen" && ok || bad "the exclude was dropped without a move"
[ -f "$T/stage/reports/svc.json" ] && ok || bad "no report for svc"

# group a served here: moved/ is added and reported as links; this host's svc is served elsewhere: no report
rm -rf "$T/stage/reports"
printf '%s\n' "$T/moved" > "$T/stage/move.paths"
printf 'links %s\n' "$T/moved" > "$T/stage/move.services"
echo svc > "$T/stage/move.skip"
[ "$(run)" = 0 ] && ok || bad "a run with move files fails: $(cat "$T/err")"
grep -q -- "$T/moved" "$T/stage/args" && ok || bad "the moved-in directory was not backed up: $(cat "$T/stage/args")"
grep -qx "$T/moved" "$T/stage/excludes.seen" && bad "the exclude covering the moved-in directory was kept" || ok
[ "$(jq -r '.bytes' "$T/stage/reports/links.json" 2>/dev/null)" = 7 ] && ok || bad "no report for the moved-in links"
[ -f "$T/stage/reports/svc.json" ] && bad "svc was reported while its group is served elsewhere" || ok
grep -q "report svc: not written" "$T/out" && ok || bad "the skipped report is not said"

# a moved-in directory under a listed path (the support desk under Atlas's ~/docker): its database is copied once and the copy kept.
# Needs sqlite3, as backup.sh does (the CI image has it from its next build).
if ! command -v sqlite3 > /dev/null; then
  echo "restic-moves: sqlite3 missing, the nested database checks are skipped"
else
rm -rf "$T/stage/reports" "$T/stage/move.skip"
mkdir -p "$T/data/desk"; sqlite3 "$T/data/desk/support.db" 'CREATE TABLE t(x); INSERT INTO t VALUES (1)'
printf '%s\n' "$T/data/desk" > "$T/stage/move.paths"
printf 'support %s\n' "$T/data/desk" > "$T/stage/move.services"
[ "$(run)" = 0 ] && ok || bad "a run with a nested moved-in directory fails: $(cat "$T/err")"
grep -q "sqlite: 1 copied, 0 as is" "$T/out" && ok || bad "the nested database was not copied once: $(grep -E 'sqlite|WARN' "$T/out")"
[ -f "$T/stage/sqlite$T/data/desk/support.db" ] && ok || bad "the copy of the nested database is gone"
fi

echo "restic-moves: $pass passed, $fail failed"
[ "$fail" = 0 ]
