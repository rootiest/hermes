#!/usr/bin/env bash
# Tests deploy/restic/backup.sh with unusual file names: whatever a database is called, it is copied and checked under a fixed name and kept at
# its own path, its name stays data (in SQL and in the exclude file), side files that are links are left alone, and a copy that hangs is cut off.
set -u
cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)" || exit 1
pass=0; fail=0
ok() { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $1" >&2; }
if ! command -v sqlite3 > /dev/null; then
  echo "restic-names: sqlite3 missing, skipped"
  exit 0
fi

T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
d=$T/data
mkdir -p "$T/bin" "$T/job" "$T/stage" "$d"
printf '%s\n' "$d" > "$T/job/paths"; echo /nonexistent/excluded > "$T/job/excludes"; printf 'svc %s\n' "$d" > "$T/job/services"
cat > "$T/bin/restic" <<'S'
#!/bin/sh
# stub: keeps each backup's exclude file
case "$1" in
  backup) for a; do [ -n "${prev:-}" ] && cp "$a" "$STAGE/excludes.seen"; prev=; [ "$a" = --exclude-file ] && prev=1; done
    echo '{"message_type":"summary","snapshot_id":"abcdef0123456789","total_files_processed":1,"total_bytes_processed":10,"data_added":5}' ;;
  forget) echo "keep 3 snapshots:" ;;
  ls) echo '{"struct_type":"node","type":"file","size":7}' ;;
esac
S
# stub: records what would be given back (the tests do not run as root)
printf '#!/bin/sh\necho "$*" >> "$STAGE/chown.calls"\n' > "$T/bin/chown"
chmod +x "$T/bin/restic" "$T/bin/chown"
export PATH="$T/bin:$PATH" STAGE="$T/stage" JOB="$T/job" SOURCE=testhost NAME=Test
run() { rm -f "$T/stage/chown.calls"; timeout 60 sh deploy/restic/backup.sh > "$T/out" 2> "$T/err"; echo $?; }
mk() { rm -f "$T/new.db"; sqlite3 "$T/new.db" "CREATE TABLE t(x); INSERT INTO t VALUES ('$1')"; mkdir -p "$(dirname "$2")"; mv "$T/new.db" "$2"; }
val() { cp "$1" "$T/read.db" 2>/dev/null && sqlite3 "$T/read.db" 'SELECT x FROM t' 2>/dev/null; rm -f "$T/read.db"; }

# every name is copied to its own path with its own content
nl=$'\n'
names=("plain.db" "it's.db" "two''quotes.db" "a'; CREATE TABLE extra(x); --.db" 'say "hi" $HOME `id`.sqlite' "-readonly.db" " lead and trail .db" 'back\slash\n.sqlite3'
  '*.db' '[a-z]?.db' "caf"$'\xc3\xa9'".db" "sub dir/-x's/in.db" "file:x?mode=ro.db")
for i in "${!names[@]}"; do mk "$i" "$d/${names[$i]}"; done
[ "$(run)" = 0 ] && ok || bad "a run with unusual names fails: $(cat "$T/err")"
for i in "${!names[@]}"; do
  [ "$(val "$T/stage/sqlite$d/${names[$i]}")" = "$i" ] && ok || bad "no good copy of ${names[$i]}"
  [ "$(sqlite3 "$T/stage/sqlite$d/${names[$i]}" 'SELECT count(*) FROM sqlite_master' 2>/dev/null)" = 1 ] && ok || bad "the copy of ${names[$i]} holds something else"
done
grep -q "^sqlite: ${#names[@]} copied, 0 as is" "$T/out" && ok || bad "count: $(grep -E 'sqlite|WARN' "$T/out")"
[ "$(find "$T/stage/sqlite" -type f | wc -l)" = ${#names[@]} ] && ok || bad "other files among the copies: $(find "$T/stage/sqlite" -type f)"
[ ! -e "$T/stage/sqlite.work" ] && ok || bad "the work directory was left behind"
# in the exclude file a name stands for itself: restic reads patterns there, and expands variables
has() { grep -qxF -- "$1" "$T/stage/excludes.seen" && ok || bad "not left out as itself: $1"; }
has "$d/plain.db"; has "$d/plain.db-wal"; has "$d/it's.db"
has "$d/\\*.db"; has "$d/\\[a-z]\\?.db"; has "$d/back\\\\slash\\\\n.sqlite3"; has "$d/say \"hi\" \$\$HOME \`id\`.sqlite"

# a line break in a name cannot be written to the exclude file: that file stays as it is, and the others are still copied
rm -rf "$d"; mk 1 "$d/plain.db"; mk 2 "$d/one${nl}two.db"; mk 3 "$d/dir${nl}x/in.db"
[ "$(run)" = 0 ] && ok || bad "a run with a line break in a name fails: $(cat "$T/err")"
grep -q "^sqlite: 1 copied, 2 as is" "$T/out" && ok || bad "line breaks: $(grep -E 'sqlite|WARN' "$T/out")"
[ "$(grep -c '^WARN: .*line break.*backed up as it is' "$T/out")" = 2 ] && ok || bad "line breaks not said: $(cat "$T/out")"
grep -q two "$T/stage/excludes.seen" && bad "part of a name was left out" || ok

# a path too long for a copy under the stage directory does not end the run
rm -rf "$d"; mk 1 "$d/plain.db"
( cd "$d" > /dev/null || exit; p=$(printf 'p%.0s' {1..200}); while [ $((${#PWD} + 210)) -lt 4085 ]; do mkdir "$p" && cd "$p" > /dev/null || exit; done; cp "$d/plain.db" deep.db )
[ "$(run)" = 0 ] && ok || bad "a run with a very long path fails: $(cat "$T/err")"
grep -q "^sqlite: 1 copied, 1 as is" "$T/out" && ok || bad "long path: $(grep -E '^sqlite' "$T/out")"

# side files: a link is never followed, and nothing is given back through one
for side in wal shm journal; do
  rm -rf "$d"; mk 1 "$d/plain.db"; mk 2 "$d/linked.db"; echo untouched > "$T/other"; ln -s "$T/other" "$d/linked.db-$side"
  [ "$(run)" = 0 ] && ok || bad "a run with a linked -$side fails: $(cat "$T/err")"
  grep -q "^WARN: $d/linked.db could not be copied consistently; backed up as it is" "$T/out" && ok || bad "linked -$side: $(cat "$T/out")"
  grep -q "^sqlite: 1 copied, 1 as is" "$T/out" && ok || bad "linked -$side: $(grep ^sqlite "$T/out")"
  [ "$(cat "$T/other")" = untouched ] && [ -L "$d/linked.db-$side" ] && ok || bad "the file behind a linked -$side changed"
done
# stat stub: every side file belongs to someone else, so the script wants to give it back
real=$(command -v stat)
cat > "$T/bin/stat" <<S
#!/bin/sh
case "\$*" in *%u:%g*-wal|*%u:%g*-shm) echo 4321:4321 ;; *) exec "$real" "\$@" ;; esac
S
chmod +x "$T/bin/stat"
rm -rf "$d"; mk 1 "$d/plain.db"; : > "$d/plain.db-shm"; mk 2 "$d/linked.db"; ln -s "$T/other" "$d/linked.db-shm"
ln "$T/other" "$T/other.2"; mk 3 "$d/two.db"; ln "$T/other" "$d/two.db-shm"
run > /dev/null
[ "$(cat "$T/stage/chown.calls" 2>/dev/null)" = "-h $("$real" -c %u:%g "$d/plain.db") $d/plain.db-shm" ] && ok || bad "given back: $(cat "$T/stage/chown.calls" 2>/dev/null)"
rm -f "$T/bin/stat"

# a copy that hangs is cut off and the file backed up as it is; so is a dump
rm -rf "$d"; mk 1 "$d/plain.db"
sql=$(command -v sqlite3)
printf '#!/bin/sh\ncase "$*" in *VACUUM*|*.dump*) exec sleep 60 ;; esac\nexec "%s" "$@"\n' "$sql" > "$T/bin/sqlite3"; chmod +x "$T/bin/sqlite3"
start=$(date +%s)
[ "$(SQLITE_DUMP="$d/plain.db" RESTIC_TIMEOUT_SQLITE=1 run)" = 0 ] && ok || bad "a hung copy fails the run: $(cat "$T/err")"
[ $(($(date +%s) - start)) -lt 20 ] && ok || bad "a hung copy was not cut off in time"
grep -q "could not be dumped" "$T/out" && grep -q "^sqlite: 0 copied, 1 as is" "$T/out" && ok || bad "hung copy: $(cat "$T/out")"
grep -q plain.db "$T/stage/excludes.seen" && bad "a database that was not copied was left out" || ok

echo "restic-names: $pass passed, $fail failed"
[ "$fail" = 0 ]
