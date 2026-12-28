#!/usr/bin/env bash
# Tests deploy/restic/backup.sh with the move files run.sh writes from `hermes backup job` (hermes docs/rollout/backups-and-icon-deploys.md, M5d): a directory of a failover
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

# Heracles lists all of ~/docker and leaves only the standby data out of a service's folder: once the group is served here that data is in
rm -rf "$T/stage/reports" "$T/stage/move.skip"
mkdir -p "$T/data/vault/vw-data" "$T/data/vault-old/data"
printf '%s\n' "$T/moved" "$T/data/vault/vw-data" "$T/data/vault-old/data" '*.log' > "$T/job/excludes"
rm -f "$T/stage/move.paths" "$T/stage/move.services"
[ "$(run)" = 0 ] && grep -qx "$T/data/vault/vw-data" "$T/stage/excludes.seen" && ok || bad "the standby data is not left out"
printf '%s\n' "$T/data/vault" > "$T/stage/move.paths"
printf 'vault %s\n' "$T/data/vault" > "$T/stage/move.services"
[ "$(run)" = 0 ] && ok || bad "a run with an exclude inside the moved-in directory fails: $(cat "$T/err")"
grep -qx "$T/data/vault/vw-data" "$T/stage/excludes.seen" && bad "the moved-in service's data is still left out" || ok
grep -qx "$T/data/vault-old/data" "$T/stage/excludes.seen" && grep -qxF '*.log' "$T/stage/excludes.seen" && ok || bad "an exclude of something else was dropped"
printf '%s\n' "$T/moved" > "$T/job/excludes"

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

# SQLITE_DUMP (hermes #223): a database named there is written as SQL text in place of a copy, and left out like a copied one
rm -f "$T/stage/move.paths" "$T/stage/move.services"
sqlite3 "$T/data/status.db" 'CREATE TABLE history(ts INTEGER, key TEXT, PRIMARY KEY (ts, key)) WITHOUT ROWID; INSERT INTO history VALUES (1, char(97))'
out=$(SQLITE_DUMP="$T/elsewhere.db $T/data/status.db" sh deploy/restic/backup.sh 2> "$T/err"; echo "rc=$?")
case "$out" in *rc=0) ok ;; *) bad "a run with SQLITE_DUMP fails: $(cat "$T/err")" ;; esac
[ "$(tail -n 1 "$T/stage/sqlite$T/data/status.db.sql" 2>/dev/null)" = "COMMIT;" ] && ok || bad "no finished SQL dump of status.db"
[ "$(sqlite3 "$T/loaded.db" < "$T/stage/sqlite$T/data/status.db.sql" && sqlite3 "$T/loaded.db" 'SELECT key FROM history')" = a ] && ok || bad "the dump does not load back"
[ -e "$T/stage/sqlite$T/data/status.db" ] && bad "status.db was copied as well as dumped" || ok
grep -qx "$T/data/status.db" "$T/stage/excludes.seen" && ok || bad "the dumped database itself was not left out"
[ -f "$T/stage/sqlite$T/data/desk/support.db" ] && ok || bad "a database not in SQLITE_DUMP was not copied"
echo "$out" | grep -q "sqlite: 2 copied, 0 as is" && ok || bad "the dump is not counted: $(echo "$out" | grep sqlite)"
fi

echo "restic-moves: $pass passed, $fail failed"
[ "$fail" = 0 ]
