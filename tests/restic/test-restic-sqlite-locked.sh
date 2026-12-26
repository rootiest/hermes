#!/usr/bin/env bash
# Tests deploy/restic/backup.sh on locked SQLite databases (such as exclusive WAL mode): the fallback copies the database and its -wal or
# -journal into the private work folder, checks stability (size, mtime, checksum), opens only the copy with sqlite3, runs integrity_check,
# and writes the copy to the same stage/sqlite path; a continuously changing or checkpointing database never produces a torn copy.
set -u
cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)" || exit 1
pass=0; fail=0
ok() { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $1" >&2; }

if ! command -v sqlite3 > /dev/null || ! command -v python3 > /dev/null; then
  echo "restic-sqlite-locked: sqlite3 or python3 missing, skipped"
  exit 0
fi

T=$(mktemp -d)
cleanup() { chmod -R u+rwX "$T" 2>/dev/null || true; rm -rf "$T"; }
trap cleanup EXIT

d=$T/data
mkdir -p "$T/bin" "$T/job" "$T/stage" "$d"
printf '%s\n' "$d" > "$T/job/paths"
echo /nonexistent/excluded > "$T/job/excludes"
printf 'svc %s\n' "$d" > "$T/job/services"

cat > "$T/bin/restic" <<'S'
#!/bin/sh
case "$1" in
  backup) for a; do [ -n "${prev:-}" ] && cp "$a" "$STAGE/excludes.seen"; prev=; [ "$a" = --exclude-file ] && prev=1; done
    echo '{"message_type":"summary","snapshot_id":"abcdef0123456789","total_files_processed":1,"total_bytes_processed":10,"data_added":5}' ;;
  forget) echo "keep 3 snapshots:" ;;
  ls) echo '{"struct_type":"node","type":"file","size":7}' ;;
esac
S
chmod +x "$T/bin/restic"

export PATH="$T/bin:$PATH" STAGE="$T/stage" JOB="$T/job" SOURCE=testhost NAME=Test
run() { timeout 60 sh deploy/restic/backup.sh > "$T/out" 2> "$T/err"; echo $?; }
stop_pid() {
  local p=$1 f=$2
  : > "$f"
  wait "$p" 2>/dev/null || true
}

# 1. Exclusive WAL database with committed rows only in -wal (no -shm), using default busy timeout
rm -rf "$d"; mkdir -p "$d"
ready=$T/ready stop=$T/stop; rm -f "$ready" "$stop"
python3 - "$d/ma.db" "$ready" "$stop" <<'PY' &
import os, sqlite3, sys, time
db, ready, stop = sys.argv[1:]
conn = sqlite3.connect(db)
conn.execute("PRAGMA locking_mode=EXCLUSIVE")
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("CREATE TABLE items(id INTEGER PRIMARY KEY, val TEXT)")
conn.execute("INSERT INTO items VALUES (1, 'checkpointed')")
conn.commit()
conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
conn.execute("INSERT INTO items VALUES (2, 'wal-only')")
conn.commit()
open(ready, "w").close()
while not os.path.exists(stop):
    time.sleep(0.05)
conn.close()
PY
hp=$!
for _ in $(seq 1 100); do [ -f "$ready" ] && break; sleep 0.05; done
[ -f "$ready" ] && [ ! -e "$d/ma.db-shm" ] && [ -s "$d/ma.db-wal" ] && ok || bad "exclusive WAL setup failed"

rc=$(run)
stop_pid "$hp" "$stop"
[ "$rc" = 0 ] && ok || bad "exclusive WAL backup failed: $(cat "$T/err")"
[ -f "$T/stage/sqlite$d/ma.db" ] && ok || bad "no copy made for exclusive WAL database: $(cat "$T/out")"
[ -f "$T/stage/sqlite$d/ma.db" ] && [ "$(sqlite3 "$T/stage/sqlite$d/ma.db" 'PRAGMA integrity_check' 2>/dev/null)" = ok ] && ok || bad "exclusive WAL copy failed integrity_check"
[ "$(sqlite3 "$T/stage/sqlite$d/ma.db" 'SELECT id, val FROM items ORDER BY id' 2>/dev/null)" = "$(printf '1|checkpointed\n2|wal-only')" ] && ok || bad "exclusive WAL copy missing rows from -wal"
[ ! -e "$d/ma.db-shm" ] && ok || bad "left -shm beside exclusive WAL source"
[ "$(find "$T/stage/sqlite" -type f | wc -l)" = 1 ] && ok || bad "extra files in stage/sqlite: $(find "$T/stage/sqlite" -type f)"
grep -qxF "$d/ma.db" "$T/stage/excludes.seen" && grep -qxF "$d/ma.db-wal" "$T/stage/excludes.seen" && ok || bad "exclusive WAL source not excluded"
grep -q "^sqlite: 1 copied, 0 as is" "$T/out" && ok || bad "exclusive WAL count: $(cat "$T/out")"
grep -q "ma\.db.*file copy\|raw" "$T/out" && ok || bad "log did not say the fallback copy way was used: $(cat "$T/out")"

# Speed up the remaining locked-DB tests
export RESTIC_SQLITE_BUSY_MS=200

# 2. Read-only source directory (simulates :ro mount), exclusive WAL with rows only in -wal
rm -rf "$d"; mkdir -p "$d"
rm -f "$ready" "$stop"
python3 - "$d/ro.db" "$ready" "$stop" <<'PY' &
import os, sqlite3, sys, time
db, ready, stop = sys.argv[1:]
conn = sqlite3.connect(db)
conn.execute("PRAGMA locking_mode=EXCLUSIVE")
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("CREATE TABLE t(x)")
conn.execute("INSERT INTO t VALUES ('in-wal')")
conn.commit()
open(ready, "w").close()
while not os.path.exists(stop):
    time.sleep(0.05)
conn.close()
PY
hp=$!
for _ in $(seq 1 100); do [ -f "$ready" ] && break; sleep 0.05; done
chmod 0444 "$d/ro.db" "$d/ro.db-wal" && chmod 0555 "$d"
rc=$(run)
chmod 0755 "$d" && chmod 0644 "$d/ro.db" "$d/ro.db-wal"
stop_pid "$hp" "$stop"
[ "$rc" = 0 ] && ok || bad "read-only exclusive WAL backup failed: $(cat "$T/err")"
[ -f "$T/stage/sqlite$d/ro.db" ] && [ "$(sqlite3 "$T/stage/sqlite$d/ro.db" 'SELECT x FROM t' 2>/dev/null)" = in-wal ] && ok || bad "read-only exclusive WAL copy missing data"

# 3. Exclusive WAL with empty -wal (after truncate checkpoint) and missing -wal
rm -rf "$d"; mkdir -p "$d"
rm -f "$ready" "$stop"
python3 - "$d/emptywal.db" "$d/nowal.db" "$ready" "$stop" <<'PY' &
import os, sqlite3, sys, time
db1, db2, ready, stop = sys.argv[1:]
c1 = sqlite3.connect(db1)
c1.execute("PRAGMA locking_mode=EXCLUSIVE")
c1.execute("PRAGMA journal_mode=WAL")
c1.execute("CREATE TABLE t(x)")
c1.execute("INSERT INTO t VALUES ('ckpt')")
c1.commit()
c1.execute("PRAGMA wal_checkpoint(TRUNCATE)")

c2 = sqlite3.connect(db2)
c2.execute("PRAGMA locking_mode=EXCLUSIVE")
c2.execute("CREATE TABLE t(x)")
c2.execute("INSERT INTO t VALUES ('del')")
c2.commit()

open(ready, "w").close()
while not os.path.exists(stop):
    time.sleep(0.05)
c1.close()
c2.close()
PY
hp=$!
for _ in $(seq 1 100); do [ -f "$ready" ] && break; sleep 0.05; done
[ -f "$d/emptywal.db-wal" ] && [ ! -s "$d/emptywal.db-wal" ] && [ ! -e "$d/nowal.db-wal" ] && ok || bad "empty/missing -wal setup failed"
rc=$(run)
stop_pid "$hp" "$stop"
[ "$rc" = 0 ] && ok || bad "empty/missing -wal run failed"
[ -f "$T/stage/sqlite$d/emptywal.db" ] && [ "$(sqlite3 "$T/stage/sqlite$d/emptywal.db" 'SELECT x FROM t' 2>/dev/null)" = ckpt ] && ok || bad "empty -wal copy failed"
[ -f "$T/stage/sqlite$d/nowal.db" ] && [ "$(sqlite3 "$T/stage/sqlite$d/nowal.db" 'SELECT x FROM t' 2>/dev/null)" = del ] && ok || bad "missing -wal copy failed"

# 4. Rollback journal: an uncommitted spilled transaction in DELETE mode is rolled back on the copy (original untouched)
rm -rf "$d"; mkdir -p "$d"
rm -f "$ready" "$stop"
python3 - "$d/rb.db" "$ready" "$stop" <<'PY' &
import os, sqlite3, sys, time
db, ready, stop = sys.argv[1:]
conn = sqlite3.connect(db, isolation_level=None)
conn.execute("PRAGMA page_size=1024")
conn.execute("PRAGMA cache_size=2")
conn.execute("PRAGMA locking_mode=EXCLUSIVE")
conn.execute("CREATE TABLE t(id INTEGER PRIMARY KEY, pad TEXT)")
for i in range(1, 21):
    conn.execute("INSERT INTO t VALUES (?, ?)", (i, "a" * 500))
conn.execute("BEGIN IMMEDIATE")
for i in range(21, 61):
    conn.execute("INSERT INTO t VALUES (?, ?)", (i, "b" * 500))
open(ready, "w").close()
while not os.path.exists(stop):
    time.sleep(0.05)
conn.execute("ROLLBACK")
conn.close()
PY
hp=$!
for _ in $(seq 1 100); do [ -f "$ready" ] && break; sleep 0.05; done
[ -s "$d/rb.db-journal" ] && ok || bad "rollback journal setup did not create hot -journal"
rc=$(run)
stop_pid "$hp" "$stop"
[ "$rc" = 0 ] && ok || bad "rollback journal run failed"
[ -f "$T/stage/sqlite$d/rb.db" ] && [ "$(sqlite3 "$T/stage/sqlite$d/rb.db" 'PRAGMA integrity_check' 2>/dev/null)" = ok ] && ok || bad "rollback journal copy failed integrity_check"
[ -f "$T/stage/sqlite$d/rb.db" ] && [ "$(sqlite3 "$T/stage/sqlite$d/rb.db" 'SELECT count(*) FROM t' 2>/dev/null)" = 20 ] && ok || bad "rollback journal copy did not roll back uncommitted rows"

# 5. A writer that commits all the time: never a wrong copy (either consistent or today's warning)
rm -rf "$d"; mkdir -p "$d"
rm -f "$ready" "$stop"
python3 - "$d/busy.db" "$ready" "$stop" <<'PY' &
import os, sqlite3, sys, time
db, ready, stop = sys.argv[1:]
conn = sqlite3.connect(db)
conn.execute("PRAGMA locking_mode=EXCLUSIVE")
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("CREATE TABLE seq(n INTEGER PRIMARY KEY, tag TEXT)")
conn.execute("INSERT INTO seq VALUES (1, 'ok')")
conn.commit()
open(ready, "w").close()
n = 2
while not os.path.exists(stop):
    conn.execute("INSERT INTO seq VALUES (?, 'ok')", (n,))
    conn.commit()
    n += 1
conn.close()
PY
hp=$!
for _ in $(seq 1 100); do [ -f "$ready" ] && break; sleep 0.05; done
rc=$(run)
stop_pid "$hp" "$stop"
[ "$rc" = 0 ] && ok || bad "continuous writer run failed: $(cat "$T/err")"
if [ -f "$T/stage/sqlite$d/busy.db" ]; then
  [ "$(sqlite3 "$T/stage/sqlite$d/busy.db" 'PRAGMA integrity_check' 2>/dev/null)" = ok ] && ok || bad "continuous writer produced corrupt copy"
  counts=$(sqlite3 "$T/stage/sqlite$d/busy.db" 'SELECT count(*), coalesce(max(n),0) FROM seq' 2>/dev/null)
  [ "${counts%|*}" = "${counts#*|}" ] && [ "${counts#*|}" -ge 1 ] && ok || bad "continuous writer copy has inconsistent rows: $counts"
  grep -q "^sqlite: 1 copied, 0 as is" "$T/out" && ok || bad "continuous writer count mismatch: $(cat "$T/out")"
else
  grep -q "^WARN: $d/busy.db could not be copied consistently; backed up as it is" "$T/out" && ok || bad "continuous writer missing warning: $(cat "$T/out")"
  grep -q "^sqlite: 0 copied, 1 as is" "$T/out" && ok || bad "continuous writer count mismatch: $(cat "$T/out")"
  grep -qxF "$d/busy.db" "$T/stage/excludes.seen" && bad "un-copied database was excluded" || ok
fi

# 6. A writer that checkpoints between copying .db and -wal (leaving -wal the same size via RESTART checkpoint)
rm -rf "$d"; mkdir -p "$d"
rm -f "$ready" "$stop" "$T/do_ckpt" "$T/ckpt_done"
python3 - "$d/ckpt.db" "$ready" "$T/do_ckpt" "$T/ckpt_done" "$stop" <<'PY' &
import os, sqlite3, sys, time
db, ready, do_ckpt, ckpt_done, stop = sys.argv[1:]
conn = sqlite3.connect(db)
conn.execute("PRAGMA locking_mode=EXCLUSIVE")
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)")
conn.execute("INSERT INTO t VALUES (1, 'first')")
conn.commit()
conn.execute("INSERT INTO t VALUES (2, 'second')")
conn.commit()
open(ready, "w").close()
n = 3
while not os.path.exists(stop):
    if os.path.exists(do_ckpt):
        os.remove(do_ckpt)
        conn.execute("PRAGMA wal_checkpoint(RESTART)")
        conn.execute("INSERT INTO t VALUES (?, 'after-ckpt')", (n,))
        conn.commit()
        n += 1
        open(ckpt_done, "w").close()
    time.sleep(0.01)
conn.close()
PY
hp=$!
for _ in $(seq 1 100); do [ -f "$ready" ] && break; sleep 0.05; done

# Hook cp so that on every copy of ckpt.db (first case) or only the first copy (second case), a RESTART checkpoint runs mid-copy
real_cp=$(command -v cp)
cat > "$T/bin/cp" <<S
#!/bin/sh
"$real_cp" "\$@"
case "\$*" in
  *"$d/ckpt.db "*)
    if [ -n "\${CKPT_ALWAYS:-}" ] || [ ! -f "$T/ckpt_once" ]; then
      : > "$T/ckpt_once"
      : > "$T/do_ckpt"
      while [ ! -f "$T/ckpt_done" ]; do sleep 0.01; done
      rm -f "$T/ckpt_done"
    fi ;;
esac
S
chmod +x "$T/bin/cp"

# 6a. Checkpoint on attempt 1, quiet on attempt 2: recovers cleanly on retry with all 3 rows
rm -f "$T/ckpt_once"
rc=$(run)
[ "$rc" = 0 ] && ok || bad "checkpoint-once run failed"
[ -f "$T/stage/sqlite$d/ckpt.db" ] && [ "$(sqlite3 "$T/stage/sqlite$d/ckpt.db" 'SELECT id, v FROM t ORDER BY id' 2>/dev/null)" = "$(printf '1|first\n2|second\n3|after-ckpt')" ] && ok || bad "checkpoint-once copy wrong: $(sqlite3 "$T/stage/sqlite$d/ckpt.db" 'SELECT * FROM t' 2>/dev/null)"

# 6b. Checkpoint on every attempt (while keeping -wal the same size): never accepts a torn copy, emits today's warning
rc=$(CKPT_ALWAYS=1 run)
stop_pid "$hp" "$stop"
rm -f "$T/bin/cp"
[ "$rc" = 0 ] && ok || bad "checkpoint-always run failed"
[ ! -e "$T/stage/sqlite$d/ckpt.db" ] && ok || bad "checkpoint-always produced a torn copy!"
grep -q "^WARN: $d/ckpt.db could not be copied consistently; backed up as it is" "$T/out" && ok || bad "checkpoint-always missing warning: $(cat "$T/out")"

# 6c. Same-size, same-mtime modification (simulates mmap write without mtime update): detected by checksum
rm -rf "$d"; mkdir -p "$d"
rm -f "$ready" "$stop"
python3 - "$d/mmap.db" "$ready" "$stop" <<'PY' &
import os, sqlite3, sys, time
db, ready, stop = sys.argv[1:]
conn = sqlite3.connect(db)
conn.execute("PRAGMA locking_mode=EXCLUSIVE")
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("CREATE TABLE t(v TEXT)")
conn.execute("INSERT INTO t VALUES ('AAAAAAAAAAAAAAAA')")
conn.commit()
open(ready, "w").close()
while not os.path.exists(stop):
    time.sleep(0.05)
conn.close()
PY
hp=$!
for _ in $(seq 1 100); do [ -f "$ready" ] && break; sleep 0.05; done
cat > "$T/bin/cp" <<S
#!/bin/sh
"$real_cp" "\$@"
case "\$*" in
  *"$d/mmap.db-wal "*)
    touch -r "$d/mmap.db-wal" "$T/mtime.ref"
    python3 -c '
p = "'"$d"'/mmap.db-wal"
b = open(p, "rb").read()
if b"AAAAAAAAAAAAAAAA" in b:
    b = b.replace(b"AAAAAAAAAAAAAAAA", b"BBBBBBBBBBBBBBBB", 1)
else:
    b = b.replace(b"BBBBBBBBBBBBBBBB", b"AAAAAAAAAAAAAAAA", 1)
open(p, "wb").write(b)
'
    touch -r "$T/mtime.ref" "$d/mmap.db-wal" ;;
esac
S
chmod +x "$T/bin/cp"
rc=$(run)
stop_pid "$hp" "$stop"
rm -f "$T/bin/cp" "$T/mtime.ref"
[ "$rc" = 0 ] && ok || bad "mmap same-mtime run failed"
[ ! -e "$T/stage/sqlite$d/mmap.db" ] && ok || bad "same-size same-mtime modification slipped past checksum check!"
grep -q "^WARN: $d/mmap.db could not be copied consistently; backed up as it is" "$T/out" && ok || bad "mmap same-mtime missing warning: $(cat "$T/out")"

# 7. Corrupt (unlocked) database does not trigger raw copy; normal database uses normal VACUUM INTO without raw-copy log
rm -rf "$d"; mkdir -p "$d"
sqlite3 "$d/good.db" 'CREATE TABLE t(x); INSERT INTO t VALUES (1)'
printf 'SQLite format 3\0not-actually-a-valid-database-body' > "$d/bad.db"
rc=$(run)
[ "$rc" = 0 ] && ok || bad "corrupt+good run failed"
[ -f "$T/stage/sqlite$d/good.db" ] && [ ! -e "$T/stage/sqlite$d/bad.db" ] && ok || bad "corrupt/good copy presence wrong"
grep -q "good\.db.*file copy\|raw" "$T/out" && bad "normal database claimed to use raw copy: $(cat "$T/out")" || ok
grep -q "^WARN: $d/bad.db could not be copied consistently; backed up as it is" "$T/out" && ok || bad "corrupt database warning missing"
grep -q "^sqlite: 1 copied, 1 as is" "$T/out" && ok || bad "corrupt+good count wrong: $(cat "$T/out")"

echo "restic-sqlite-locked: $pass passed, $fail failed"
[ "$fail" = 0 ]
