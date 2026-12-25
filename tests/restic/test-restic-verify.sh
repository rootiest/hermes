#!/usr/bin/env bash
# Tests deploy/restic/verify.sh (hermes docs/rollout/backups-and-icon-deploys.md, M5b) with a stub restic whose snapshot is a fixture directory: the piece it picks for each
# service (the largest SQLite copy, else the first dump, else the largest file), the check of each kind, a broken piece failing the run, and
# a dry run restoring nothing.
set -u
cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)" || exit 1
pass=0; fail=0
ok() { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $1" >&2; }
if ! command -v sqlite3 > /dev/null; then
  echo "restic-verify: sqlite3 missing, skipped"
  exit 0
fi

T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/job" "$T/stage"
F=$T/snap # what the snapshot holds, at its paths under $F
d=$T/data
mkdir -p "$F$d/vault" "$F$T/stage/sqlite$d/vault" "$F$d/photos/lib" "$F$d/git" "$F$T/stage/dumps"
sqlite3 "$F$T/stage/sqlite$d/vault/db.sqlite3" 'CREATE TABLE t(x); INSERT INTO t VALUES (1)'
echo small > "$F$T/stage/sqlite$d/vault/small.db"
printf 'x%.0s' $(seq 1 100) > "$F$d/vault/rsa_key.pem"
printf '%s\n' '-- PostgreSQL database cluster dump' 'SELECT 1;' '--' '-- PostgreSQL database cluster dump complete' '--' > "$F$T/stage/dumps/pg.sql"
printf '\x6d\xe2\x99\x81rest' > "$F$T/stage/dumps/chat.archive"
head -c 3000 /dev/zero > "$F$d/photos/lib/big.jpg"; head -c 10 /dev/zero > "$F$d/photos/lib/small.jpg"
head -c 5000 /dev/zero > "$F$d/git/repo.pack"
cat > "$T/job/services" <<EOF
# id paths
vault $d/vault
photos $d/photos $T/stage/dumps/pg.sql
chat $d/chat $T/stage/dumps/chat.archive
git $d/git
gone $d/gone
EOF

cat > "$T/bin/restic" <<'S'
#!/bin/sh
# stub: one snapshot, the files under $SNAP; restore copies one --include (a pattern: \\ escapes) into --target
case "$1" in
  check) echo "check $*" >> "$STAGE/calls"; [ -z "${CHECK_FAILS:-}" ] && echo "no errors were found" || { echo "error: pack damaged"; exit 1; } ;;
  snapshots) echo '[{"id":"aaaa1111bbbb2222","time":"2026-10-01T00:00:00Z"},{"id":"cccc3333dddd4444","time":"2026-10-27T00:00:00Z"}]' ;;
  ls) for a; do last=$a; done; [ "$last" = cccc3333dddd4444 ] || exit 1
    echo '{"struct_type":"snapshot","id":"cccc3333dddd4444"}'
    (cd "$SNAP" && find . -type f) | while read -r p; do
      echo "{\"struct_type\":\"node\",\"type\":\"file\",\"path\":\"${p#.}\",\"size\":$(stat -c %s "$SNAP/$p")}"; done ;;
  restore) echo "restore $*" >> "$STAGE/calls"; shift 2
    while [ $# -gt 0 ]; do case "$1" in --target) t=$2; shift ;; --include) i=$(printf '%s' "$2" | sed 's/\\\(.\)/\1/g'); shift ;; esac; shift; done
    mkdir -p "$t$(dirname "$i")" && cp "$SNAP$i" "$t$i" ;;
esac
S
chmod +x "$T/bin/restic"
export PATH="$T/bin:$PATH" STAGE="$T/stage" JOB="$T/job" SNAP="$F" SOURCE=testhost
run() { rm -f "$T/stage/calls"; sh deploy/restic/verify.sh "$@" > "$T/out" 2> "$T/err"; echo $?; }
res() { jq -r --arg id "$1" '.items[] | select(.id == $id) | "\(.kind) \(.result) \(.path)"' "$T/stage/verify.json"; }

[ "$(run)" = 1 ] && ok || bad "a run with a service missing from the snapshot did not fail: $(cat "$T/out" "$T/err")"
[ "$(res vault)" = "sqlite ok $T/stage/sqlite$d/vault/db.sqlite3" ] && ok || bad "vault: $(res vault)"
[ "$(res photos)" = "dump ok $T/stage/dumps/pg.sql" ] && ok || bad "photos: $(res photos)"
[ "$(res chat)" = "dump ok $T/stage/dumps/chat.archive" ] && ok || bad "chat: $(res chat)"
[ "$(res git)" = "file ok $d/git/repo.pack" ] && ok || bad "git: $(res git)"
[ "$(res gone)" = "none failed $d/gone" ] && ok || bad "gone: $(res gone)"
week=$(date -u +%V | sed 's/^0//'); [ "$week" -gt 52 ] && week=52
grep -q -- "--read-data-subset=$week/52" "$T/stage/calls" && ok || bad "the check is not of this week's subset: $(cat "$T/stage/calls")"
grep -q -- "restore cccc3333dddd4444 .*--verify" "$T/stage/calls" && ok || bad "not restored from the latest snapshot with --verify"
[ "$(jq -r '.snapshot, .check' "$T/stage/verify.json" | tr '\n' ' ')" = "cccc3333dddd4444 ok " ] && ok || bad "verify.json: $(cat "$T/stage/verify.json")"
[ -e "$T/stage/verify" ] && bad "the restored files were left behind" || ok

sed -i '/^gone/d' "$T/job/services"
[ "$(run)" = 0 ] && ok || bad "a run with every piece good fails: $(cat "$T/out")"
grep -q '^verify: ok' "$T/out" && ok || bad "no 'verify: ok'"

# a damaged database, a cut-off dump, a failed check: each fails the run
echo 'not a database at all, but big enough to be chosen over small.db' > "$F$T/stage/sqlite$d/vault/db.sqlite3"
[ "$(run)" = 1 ] && ok || bad "a damaged database passed"
res vault | grep -q '^sqlite failed' && ok || bad "vault after damage: $(res vault)"
sed -i '/dump complete/d' "$F$T/stage/dumps/pg.sql"
run > /dev/null; res photos | grep -q '^dump failed' && ok || bad "a cut-off dump passed: $(res photos)"
sqlite3 "$F$T/stage/sqlite$d/vault/db.sqlite3.new" 'CREATE TABLE t(x)' && mv "$F$T/stage/sqlite$d/vault/db.sqlite3.new" "$F$T/stage/sqlite$d/vault/db.sqlite3"
echo '-- PostgreSQL database cluster dump complete' >> "$F$T/stage/dumps/pg.sql"
[ "$(CHECK_FAILS=1 run)" = 1 ] && ok || bad "a failed check passed"
[ "$(jq -r .check "$T/stage/verify.json")" = failed ] && ok || bad "verify.json does not say the check failed"

# a dry run: says what it would restore, checks and restores nothing
[ "$(run --dry-run)" = 0 ] && ok || bad "a dry run fails: $(cat "$T/out")"
grep -qE '^(check|restore)' "$T/stage/calls" 2>/dev/null && bad "a dry run read data: $(cat "$T/stage/calls")" || ok
[ "$(res git)" = "file planned $d/git/repo.pack" ] && ok || bad "dry run git: $(res git)"

# a database dumped as SQL (SQLITE_DUMP, hermes #223): the .sql is the largest piece, loaded into a scratch database and checked
mkdir -p "$F$d/status" "$F$T/stage/sqlite$d/status"
sqlite3 "$T/status.db" 'CREATE TABLE history(ts INTEGER, key TEXT, PRIMARY KEY (ts, key)) WITHOUT ROWID; INSERT INTO history VALUES (1, char(97)), (2, char(98))'
sqlite3 "$T/status.db" .dump > "$F$T/stage/sqlite$d/status/status.db.sql"
echo "status $d/status" >> "$T/job/services"
[ "$(run)" = 0 ] && ok || bad "a run with a good SQL dump fails: $(cat "$T/out")"
[ "$(res status)" = "sqlite ok $T/stage/sqlite$d/status/status.db.sql" ] && ok || bad "status: $(res status)"
[ -e "$T/stage/verify.db" ] && bad "the scratch database was left behind" || ok
# ...also one with a virtual table, which its dump writes into the schema table (the same again where sqlite3 has no FTS5)
sqlite3 "$T/search.db" 'CREATE VIRTUAL TABLE f USING fts5(a); INSERT INTO f VALUES (char(97)); CREATE TABLE t(x)' 2> /dev/null && sqlite3 "$T/search.db" .dump > "$F$T/stage/sqlite$d/status/status.db.sql"
[ "$(run)" = 0 ] && ok || bad "a run with a dumped virtual table fails: $(cat "$T/out")"
sqlite3 "$T/status.db" .dump > "$F$T/stage/sqlite$d/status/status.db.sql"
head -n 3 "$F$T/stage/sqlite$d/status/status.db.sql" > "$T/cut.sql"; echo 'INSERT INTO history VALUES(3,' >> "$T/cut.sql"
mv "$T/cut.sql" "$F$T/stage/sqlite$d/status/status.db.sql"
[ "$(run)" = 1 ] && ok || bad "a broken SQL dump passed"
res status | grep -q '^sqlite failed' && ok || bad "status after damage: $(res status)"
sed -i '/^status/d' "$T/job/services"

# a name with pattern characters: --include gets it escaped, so that file is restored
mkdir -p "$F$T/stage/sqlite$d/odd"
cp "$F$T/stage/sqlite$d/vault/db.sqlite3" "$F$T/stage/sqlite$d/odd/[a]*?.db"
echo "odd $d/odd" >> "$T/job/services"
[ "$(run)" = 0 ] && ok || bad "a run with an unusual name fails: $(cat "$T/out")"
grep -qF -- "/odd/\\[a]\\*\\?.db --verify" "$T/stage/calls" && ok || bad "the name is not escaped: $(cat "$T/stage/calls")"
sed -i '/^odd/d' "$T/job/services"

# VERIFY_MAX_MB: a database over it is passed over for the next
[ "$(VERIFY_MAX_MB=0 run)" = 1 ] && ok || bad "with nothing small enough the run passed"
# ...and a service whose files are all over it says so, naming the largest, instead of "nothing under its paths"
grep -q "^vault none $T/stage/sqlite$d/vault/db.sqlite3: failed (larger than VERIFY_MAX_MB (0)" "$T/out" && ok || bad "an oversized piece is not named: $(cat "$T/out")"
grep -q "^git none .*nothing under its paths" "$T/out" && bad "an oversized file reads as missing: $(cat "$T/out")" || ok

echo "restic-verify: $pass passed, $fail failed"
[ "$fail" = 0 ]
