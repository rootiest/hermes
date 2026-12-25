#!/bin/sh
# verify.sh [--dry-run]: runs inside the restic-backup image (`run.sh verify`, weekly from cron). Checks that this host's backups can be read
# back (hermes docs/rollout/backups-and-icon-deploys.md, M5b):
#   1. restic check --read-data-subset=<n>/52, n the ISO week (52 for week 53): each week reads a different part, a year every pack once;
#   2. one piece per service in /stage/job/services, from the host's latest snapshot, restored with --verify (restic re-reads what it wrote and
#      compares it with the snapshot) into /stage/verify and checked by kind, the first that exists of:
#        its largest SQLite copy under /stage/sqlite<path> (PRAGMA quick_check is ok; a .sql dump of one, SQLITE_DUMP in job.env, is loaded
#        into a scratch database first),
#        its first dump (a .sql ends "PostgreSQL database cluster dump complete", an .archive starts with mongodump's magic bytes),
#        its largest file under its paths (--verify alone),
#      each up to VERIFY_MAX_MB (default 1024). A service with nothing in the snapshot fails, and so does one whose files are all larger.
# The result is in the log, /stage/verify.json and the exit code (0: everything passed). --dry-run says what it would read and restore, and
# reads no file data. Nothing is written to the repository but restic's own lock files.
set -eu
umask 077
t_check=${RESTIC_TIMEOUT_CHECK:-7200} t_restore=${RESTIC_TIMEOUT_RESTORE:-3600} t_ls=${RESTIC_TIMEOUT_LS:-600}
stage=${STAGE:-/stage}
job=${JOB:-$stage/job} # services: the manifest's, written by run.sh (M5e); the test points it elsewhere
max=$((${VERIFY_MAX_MB:-1024} * 1048576))
dry=0
[ "${1:-}" = --dry-run ] && dry=1
week=$(date -u +%V | sed 's/^0//')
[ "$week" -gt 52 ] && week=52
out=$stage/verify
rm -rf "$out" "$stage/verify.items"
: > "$stage/verify.items"
failed=0
# item <id> <kind> <path> <result> <detail>: one line of the log and of verify.json
item() {
  echo "$1 $2 $3: $4${5:+ ($5)}"
  jq -nc --arg id "$1" --arg kind "$2" --arg path "$3" --arg result "$4" --arg detail "${5:-}" \
    '{id: $id, kind: $kind, path: $path, result: $result, detail: $detail}' >> "$stage/verify.items"
  [ "$4" = ok ] || [ "$4" = planned ] || failed=1
}

echo "== $(date -Iseconds) verify ($SOURCE), week $week$([ $dry = 1 ] && echo ', dry run')"
if [ $dry = 1 ]; then
  echo "check: would read subset $week/52"
  check=planned
elif timeout -k 30 "$t_check" nice -n 19 restic check --read-data-subset="$week/52" > "$stage/check.out" 2>&1; then
  grep -E 'no errors|subset' "$stage/check.out" || true
  check=ok
else
  tail -n 20 "$stage/check.out"
  echo "check: restic check of subset $week/52 failed or timed out after ${t_check}s"
  check=failed failed=1
fi
rm -f "$stage/check.out"

snap=$(restic snapshots --host "$SOURCE" --json | jq -r 'sort_by(.time) | last | .id // empty')
if [ -z "$snap" ]; then
  echo "no snapshot of $SOURCE in the repository"
  failed=1
elif ! timeout -k 30 "$t_ls" restic ls --json --recursive "$snap" > "$stage/verify.ls"; then
  echo "restic ls of $snap failed or timed out after ${t_ls}s"
  snap="" failed=1
else
  echo "snapshot ${snap%"${snap#????????}"}"
fi

# largest <prefix>...: the largest file (size, a tab, path) under any prefix, up to $max, or up to $lim when it is set
largest() {
  for pre; do
    jq -r --arg pre "$pre/" --argjson max "${lim:-$max}" \
      'select(.struct_type == "node" and .type == "file" and (.path | startswith($pre)) and .size > 0 and .size <= $max)
       | "\(.size)\t\(.path)"' "$stage/verify.ls"
  done | sort -n | tail -n 1 | cut -f 2-
}
listed() { jq -r --arg p "$1" 'select(.struct_type == "node" and .path == $p) | .path' "$stage/verify.ls" | grep -q .; } # not jq -e: jq 1.6 judges by the last input

grep -v '^[[:space:]]*\(#\|$\)' "$job/services" | while read -r id spaths; do
  [ -n "$snap" ] || break
  dirs="" sqlite="" dump=""
  for p in $spaths; do
    case "$p" in
      "$stage"/*) [ -z "$dump" ] && listed "$p" && dump=$p ;;
      *) dirs="$dirs $p" sqlite="$sqlite $stage/sqlite$p" ;;
    esac
  done
  # shellcheck disable=SC2086 # the paths are one per line in services, none with spaces
  if f=$(largest $sqlite) && [ -n "$f" ]; then kind=sqlite
  elif [ -n "$dump" ]; then f=$dump kind=dump
  elif f=$(largest $dirs) && [ -n "$f" ]; then kind="file"
  elif big=$(lim=9223372036854775807 largest $sqlite $dirs) && [ -n "$big" ]; then
    item "$id" none "$big" failed "larger than VERIFY_MAX_MB (${VERIFY_MAX_MB:-1024}), raise it in job.env"
    continue
  else
    item "$id" none "$spaths" failed "nothing under its paths in the snapshot"
    continue
  fi
  if [ $dry = 1 ]; then
    item "$id" "$kind" "$f" planned
    continue
  fi
  rm -rf "$out"
  # --include takes a pattern: escaped, the path matches only itself
  only=$(printf '%s\n' "$f" | sed 's/[\\*?[]/\\&/g')
  if ! timeout -k 30 "$t_restore" restic restore "$snap" --target "$out" --include "$only" --verify > "$stage/restore.out" 2>&1; then
    item "$id" "$kind" "$f" failed "restore: $(tail -n 1 "$stage/restore.out")"
    continue
  fi
  r=$out$f
  case "$kind:$f" in
    sqlite:*.sql)
      rm -f "$out.db"
      # -safe: a dump only fills its database (defensive off: that includes virtual tables, which a dump writes into the schema table);
      # -bail: the first error ends the load with a non-zero status (a load cut short by the time limit has one too)
      if ! timeout -k 30 "$t_restore" sqlite3 -safe -bail -cmd '.dbconfig defensive off' "$out.db" < "$r" 2> "$stage/load.out" > /dev/null; then
        item "$id" "$kind" "$f" failed "loading the dump: $(head -n 1 "$stage/load.out")"
      else
        q=$(timeout -k 30 "$t_restore" sqlite3 -safe "$out.db" 'PRAGMA quick_check' 2>&1 | head -n 1)
        if [ "$q" = ok ]; then item "$id" "$kind" "$f" ok; else item "$id" "$kind" "$f" failed "quick_check: $q"; fi
      fi
      rm -f "$out.db" ;;
    sqlite:*)
      q=$(timeout -k 30 "$t_restore" sqlite3 -safe "$r" 'PRAGMA quick_check' 2>&1 | head -n 1)
      if [ "$q" = ok ]; then item "$id" "$kind" "$f" ok; else item "$id" "$kind" "$f" failed "quick_check: $q"; fi ;;
    dump:*.sql)
      if tail -n 5 "$r" | grep -q 'PostgreSQL database cluster dump complete'; then item "$id" "$kind" "$f" ok
      else item "$id" "$kind" "$f" failed "no 'dump complete' line at its end"; fi ;;
    dump:*.archive)
      if [ "$(head -c 4 "$r" | od -An -tx1 | tr -d ' \n')" = 6de29981 ]; then item "$id" "$kind" "$f" ok
      else item "$id" "$kind" "$f" failed "not a mongodump archive"; fi ;;
    *) item "$id" "$kind" "$f" ok ;;
  esac
done
rm -rf "$out" "$out.db" "$stage/load.out" "$stage/restore.out" "$stage/verify.ls"

grep -q '"result":"failed"' "$stage/verify.items" && failed=1
jq -s --arg host "$SOURCE" --arg t "$(date -Iseconds)" --argjson week "$week" --arg check "$check" --arg snap "$snap" --argjson dry "$dry" \
  '{host: $host, time: $t, dry_run: ($dry == 1), week: $week, subset: "\($week)/52", check: $check, snapshot: $snap, items: .}' \
  "$stage/verify.items" > "$stage/verify.json"
rm -f "$stage/verify.items"
if [ $failed = 0 ]; then echo "verify: ok"; else echo "verify: FAILED (see above)"; exit 1; fi
