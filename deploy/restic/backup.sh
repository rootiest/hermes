#!/bin/sh
# backup.sh: runs inside the restic-backup image (run.sh starts it). One incremental backup of this host to its restic
# repository on Backblaze B2 through its S3 API (RESTIC_REPOSITORY, RESTIC_PASSWORD, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY), then the retention
# policy, then a report per service for the status page.
#   /job      the job directory, read-only (job.env)
#   /stage    <job>/stage: dumps/ (database dumps written by dumps.sh on the host), sqlite/ (copies made here),
#             reports/<id>.json
#   /stage/job  paths, excludes, services: what to back up, from the manifest (hermes docs/rollout/backups-and-icon-deploys.md, M5e)
#   every path in /stage/job/paths is mounted at its own path, so snapshots show the host's real paths
# Live SQLite databases cannot be copied file by file while their app writes, so every SQLite file found under the
# paths is copied with VACUUM INTO (one read transaction, so a busy writer cannot restart it) to
# /stage/sqlite/<its path>, checked, and the live file left out. If VACUUM INTO fails because the database is locked
# (an app holding it in exclusive locking mode, like Music Assistant), backup.sh retries copying the database and its
# -wal or -journal into the work directory, checks that none changed while copied (size, mtime, SHA-256), opens only
# the copy with sqlite3, runs PRAGMA integrity_check, and writes the result to the same place. A database that never
# settles, fails the check, hits RESTIC_TIMEOUT_SQLITE (default 1800 s), or fails for another reason stays in as it is
# (logged). A file's name is only ever an argument, never part of an SQL statement: each copy is made as copy.db in a
# directory of its own and then moved to its path. Postgres and Mongo data directories are left out the same way;
# dumps.sh dumped them first.
# A database named in SQLITE_DUMP (job.env, space-separated) is written as SQL text instead, to /stage/sqlite/<its path>.sql (hermes #223): a
# VACUUM INTO copy lays the tables out one after another, so when a table near the front (the status page's 48-hour samples) changes size, every
# interior b-tree page behind it (which holds page numbers) changes too. Those sit about one per 100 pages, so nearly every chunk restic cuts
# changes and the whole database is uploaded again each run. The dump lists rows in key order, so a table that only grows at its end changes
# only at its end, and restic stores a few MB instead of the whole file. Restore: sqlite3 <db> < <db>.sql.
# Retention: the last 6 snapshots, then one a day for 7 days, a week for 4 weeks and a month for 5 months. The first run
# after 00:00 UTC also prunes unreferenced data, with --max-unused 0 so every pack holding any is repacked: data no snapshot
# needs leaves the repository that night instead of lingering in half-used packs (the privacy notice's backup limit relies on it).
set -eu
umask 077 # database copies; the reports below are made readable for the heartbeat
# Time limits (seconds) for every restic step that talks to B2. A step stuck on a stalled connection once held the Atlas
# job for 20 hours (2026-10-14): every later run was skipped as "previous backup still running", so no snapshot and
# no report for a day. A step over its limit is killed (30 s grace), so the next run starts fresh. Override in .env.
# Those stalls came from restic's native b2: backend; the repositories use B2's S3 API since hermes #249, and the limits stay as
# the guard. The backup's 3 hours is kept: a large first upload of new photos over Hestia's home connection can take that long.
t_backup=${RESTIC_TIMEOUT_BACKUP:-10800} t_forget=${RESTIC_TIMEOUT_FORGET:-900} t_prune=${RESTIC_TIMEOUT_PRUNE:-7200} t_ls=${RESTIC_TIMEOUT_LS:-600}
t_sqlite=${RESTIC_TIMEOUT_SQLITE:-1800} # each copy, dump and check of a database: Gitea's 1.7 GB on a busy disk needs minutes
t_sqlite_busy=${RESTIC_SQLITE_BUSY_MS:-15000}
stage=${STAGE:-/stage}
host_root=${HOST_ROOT:-/host}
job=${JOB:-$stage/job} # paths, excludes, services: the manifest's, written by run.sh from `hermes backup job --files` (M5e); the tests point it elsewhere
echo "== $(date -Iseconds) backup ($SOURCE)"
# move.* (written by run.sh from `hermes backup job`, hermes docs/rollout/backups-and-icon-deploys.md, M5d): the directories of a failover group this host serves away from
# its home, their reports, and the reports of this host's groups served elsewhere, which this run does not write
paths=$({ grep -v '^[[:space:]]*\(#\|$\)' "$job/paths"; cat "$stage/move.paths" 2>/dev/null || true; })
excl=$stage/excludes.run
{ grep -v '^[[:space:]]*\(#\|$\)' "$job/excludes"; cat "$stage/dumps/excludes" 2>/dev/null || true; } > "$excl"
# an exclude that covers a moved-in directory, or names something inside it, is dropped for this run (Atlas leaves ~/docker/gitea out while
# Prometheus serves Gitea; Heracles leaves only the standby data out of each service's folder)
if [ -s "$stage/move.paths" ]; then
  awk 'NR == FNR { moved[$0] = 1; next } { for (p in moved) if (p == $0 || index(p, $0 "/") == 1 || index($0, p "/") == 1) next; print }' "$stage/move.paths" "$excl" > "$excl.tmp"
  mv -f "$excl.tmp" "$excl"
fi

# find(1) skips the excluded directories too (absolute patterns only; find's -path globs are close enough)
set --
while IFS= read -r p; do
  case "$p" in /*) set -- "$@" -path "$p" -prune -o ;; esac
done < "$excl"
work=$stage/sqlite.work # each copy is made here, as copy.db
rm -rf "$stage/sqlite" "$work"
# restic is given this folder below even when the host has no SQLite database (Prometheus: Postgres only); a missing path
# makes restic exit 3 and the run stops before any report
mkdir -p "$stage/sqlite" "$work"
# sql_t <timeout> <args>: sqlite3 with a time limit; sql uses t_sqlite. In safe mode, which refuses every command that
# reaches outside the database, except for VACUUM INTO: it counts as an ATTACH there, so copy_db runs it without.
sql_t() { t=$1; shift; timeout -k 30 "$t" sqlite3 "$@" 2>/dev/null; }
sql() { sql_t "$t_sqlite" "$@"; }
# file_sig <path> <timeout>: "<type>|<size>|<mtime>|<sha256>" for a plain, non-symlink file (full mtime precision from stat %y)
file_sig() {
  [ ! -L "$1" ] && [ -f "$1" ] || return 1
  st=$(stat -c '%F|%s|%y' "$1" 2>/dev/null) || return 1
  case "$st" in "regular file|"*|"regular empty file|"*) ;; *) return 1 ;; esac
  sum=$(timeout -k 30 "$2" sh -c 'sha256sum < "$1"' _ "$1" 2>/dev/null) || return 1
  sum=${sum%% *}
  [ "${#sum}" -eq 64 ] || return 1
  printf '%s|%s\n' "$st" "$sum"
}
# side_sig <path> <timeout>: file_sig when present, "missing" when absent, fails if a symlink or unreadable
side_sig() {
  if [ -e "$1" ] || [ -L "$1" ]; then file_sig "$1" "$2"; else echo missing; fi
}
# verify_slot <src> <copy> <before_sig> <timeout>: proves <src> did not change and <copy> matches its checksum
verify_slot() {
  if [ "$3" = missing ]; then
    [ ! -e "$1" ] && [ ! -L "$1" ]
    return
  fi
  csig=$(file_sig "$2" "$4") || return 1
  sig2=$(file_sig "$1" "$4") || return 1
  [ "$3" = "$sig2" ] && [ "${3##*|}" = "${csig##*|}" ]
}
# copy_locked_db <database> <copy>: used only after VACUUM INTO failed because the database is locked. Copies the
# database and any -wal/-journal into $work, proves none changed while copied, recovers and integrity-checks only the
# copy, and writes a clean copy.db to <copy>. Never opens the original or writes beside it.
copy_locked_db() {
  src=$1 dst=$2
  deadline=$(($(date +%s) + t_sqlite))
  tries=5 i=0
  while [ "$i" -lt "$tries" ]; do
    i=$((i + 1))
    rm -f "$work"/raw.db* "$work"/copy.db*
    rem=$((deadline - $(date +%s)))
    [ "$rem" -gt 0 ] || return 1
    if [ -L "$src" ] || [ -L "$src-wal" ] || [ -L "$src-shm" ] || [ -L "$src-journal" ]; then
      return 1
    fi
    sig_db="" sig_wal="" sig_jrn="" stable=1
    sig_db=$(file_sig "$src" "$rem") || stable=0
    [ "$stable" = 1 ] && { sig_wal=$(side_sig "$src-wal" "$rem") || stable=0; }
    [ "$stable" = 1 ] && { sig_jrn=$(side_sig "$src-journal" "$rem") || stable=0; }
    for suf in "" -wal -journal; do
      [ "$stable" = 1 ] || break
      case "$suf" in -wal) [ "$sig_wal" != missing ] || continue ;; -journal) [ "$sig_jrn" != missing ] || continue ;; esac
      rem=$((deadline - $(date +%s)))
      [ "$rem" -gt 0 ] || return 1
      timeout -k 30 "$rem" cp -P -- "$src$suf" "$work/raw.db$suf" 2>/dev/null || stable=0
    done
    if [ "$stable" = 1 ]; then
      rem=$((deadline - $(date +%s)))
      [ "$rem" -gt 0 ] || return 1
      verify_slot "$src" "$work/raw.db" "$sig_db" "$rem" || stable=0
      [ "$stable" = 1 ] && { verify_slot "$src-wal" "$work/raw.db-wal" "$sig_wal" "$rem" || stable=0; }
      [ "$stable" = 1 ] && { verify_slot "$src-journal" "$work/raw.db-journal" "$sig_jrn" "$rem" || stable=0; }
    fi
    if [ "$stable" = 1 ]; then
      rem=$((deadline - $(date +%s)))
      [ "$rem" -gt 0 ] || { rm -f "$work"/raw.db* "$work"/copy.db*; return 1; }
      if [ "$(head -c 15 "$work/raw.db" 2>/dev/null)" = "SQLite format 3" ] &&
         [ "$(sql_t "$rem" -safe "$work/raw.db" 'PRAGMA integrity_check')" = ok ]; then
        rem=$((deadline - $(date +%s)))
        if [ "$rem" -gt 0 ] &&
           (cd "$work" && sql_t "$rem" raw.db "VACUUM INTO 'copy.db'") &&
           [ -s "$work/copy.db" ] &&
           [ "$(sql_t "$rem" -safe "$work/copy.db" 'PRAGMA quick_check')" = ok ]; then
          rm -f "$work"/raw.db*
          mv -f "$work/copy.db" "$dst"
          printf 'sqlite: %s locked; copied from stable file copy\n' "$src"
          return 0
        fi
      fi
      rm -f "$work"/raw.db* "$work"/copy.db*
      return 1
    fi
    rm -f "$work"/raw.db* "$work"/copy.db*
    if [ "$i" -lt "$tries" ]; then
      rem=$((deadline - $(date +%s)))
      [ "$rem" -gt 0 ] || return 1
      sleep 0.2 2>/dev/null || sleep 1
    fi
  done
  return 1
}
# copy_db <database> <copy>: the subshell's directory is the private one, so the statement is always the same
copy_db() {
  rm -f "$work"/copy.db* "$work"/raw.db* "$work/sql.err"
  rc=0
  (cd "$work" && timeout -k 30 "$t_sqlite" sqlite3 "$1" ".timeout $t_sqlite_busy" "VACUUM INTO 'copy.db'" 2> "$work/sql.err") || rc=$?
  if [ "$rc" = 0 ] && [ "$(sql -safe "$work/copy.db" 'PRAGMA quick_check')" = ok ]; then
    rm -f "$work/sql.err"
    mv -f "$work/copy.db" "$2"
    return 0
  fi
  locked=0
  case "$rc" in
    5|6) locked=1 ;;
    124|137) ;;
    *) grep -qiE 'database (is|table is) locked' "$work/sql.err" 2>/dev/null && locked=1 ;;
  esac
  rm -f "$work"/copy.db* "$work/sql.err"
  [ "$locked" = 1 ] && copy_locked_db "$1" "$2"
}
# literal: paths on stdin as lines of restic's exclude file that match only themselves (it reads patterns, and expands $variables)
literal() { sed 's/[\\*?[]/\\&/g; s/\$/$$/g'; }
copied=0 kept=0
# each database once: a moved-in directory under a listed path (Atlas's ~/docker/hub/data/support under ~/docker) is found twice, and a
# second VACUUM INTO the copy fails and removed it, while the original was already excluded, so neither was backed up
# one path per line; a line break inside one becomes \001 (neither list can hold it), and such a file is not copied
lf=$(printf '\001')
# shellcheck disable=SC2086 # the paths are one per line, none with spaces (file names below may have them)
find $paths "$@" -type f \( -name '*.db' -o -name '*.sqlite' -o -name '*.sqlite3' \) -print0 | tr '\n\0' '\001\n' | sort -u > "$stage/sqlite.list"
while IFS= read -r f; do
  case "$f" in *"$lf"*)
    printf 'WARN: %s has a line break in its path; backed up as it is\n' "$(printf '%s' "$f" | tr '\001' '?')"
    kept=$((kept + 1))
    continue ;;
  esac
  [ "$(head -c 15 "$f")" = "SQLite format 3" ] || continue
  copy=$stage/sqlite$f
  # SQLite follows a side file that is a link, but never makes one: such a database is not opened. Nor is one whose path is too long to repeat
  # under the stage directory.
  usable=1 dump=0
  if [ -L "$f-wal" ] || [ -L "$f-shm" ] || [ -L "$f-journal" ] || ! mkdir -p "$(dirname "$copy")" 2>/dev/null; then usable=0; fi
  case " ${SQLITE_DUMP:-} " in *" $f "*) dump=$usable ;; esac
  # .dump reads in one transaction and its last line is COMMIT; only when it finished. One that fails falls back to VACUUM INTO.
  if [ $dump = 1 ]; then
    if sql -safe "$f" ".timeout $t_sqlite_busy" ".dump" > "$copy.sql.tmp" && [ "$(tail -n 1 "$copy.sql.tmp")" = "COMMIT;" ]; then
      mv -f "$copy.sql.tmp" "$copy.sql"
      printf 'sqlite: %s dumped as SQL (%s MB)\n' "$f" "$(du -m "$copy.sql" | cut -f1)"
    else
      rm -f "$copy.sql.tmp"
      printf 'WARN: %s could not be dumped; copied with VACUUM INTO instead\n' "$f"
      dump=0
    fi
  fi
  if [ $dump = 1 ] || { [ $usable = 1 ] && copy_db "$f" "$copy"; }; then
    printf '%s\n%s-wal\n%s-shm\n%s-journal\n' "$f" "$f" "$f" "$f" | literal >> "$excl"
    copied=$((copied + 1))
  else
    printf 'WARN: %s could not be copied consistently; backed up as it is\n' "$f"
    kept=$((kept + 1))
  fi
  [ $usable = 1 ] || continue
  # opening a WAL database can create its -shm/-wal as root; give them back to the database's owner (plain files with one name only)
  owner=$(stat -c %u:%g "$f") || continue
  for side in "$f-wal" "$f-shm"; do
    case "$(stat -c '%F %h' "$side" 2>/dev/null)" in "regular file 1" | "regular empty file 1") ;; *) continue ;; esac
    if [ "$(stat -c %u:%g "$side")" != "$owner" ]; then
      chown -h "$owner" "$side" 2>/dev/null || printf 'WARN: could not give %s back to %s\n' "$side" "$owner"
    fi
  done
done < "$stage/sqlite.list"
rm -rf "$work"
echo "sqlite: $copied copied, $kept as is"

# the host's settings, mounted by run.sh (hermes docs/backup.md, "The host's settings"); Go's own files are installed again, not restored
hostset=""
if [ -d "$host_root" ] && [ -d "$stage/host" ]; then
  hostset="$host_root $stage/host"
  echo "$host_root/usr/local/go" >> "$excl"
fi

rc=0
# shellcheck disable=SC2086
timeout -k 30 "$t_backup" nice -n 19 restic backup --host "$SOURCE" --exclude-file "$excl" --exclude-caches --json \
  $paths "$stage/sqlite" "$stage/dumps" $hostset > "$stage/backup.json" || rc=$?
# restic's exit 3 is a saved snapshot that misses files it could not read. On a server that is a failure. On a workstation in use (PARTIAL_OK=1,
# workstation/run.sh) files go away between the listing and the read every time.
if [ "$rc" = 3 ] && [ "${PARTIAL_OK:-0}" = 1 ]; then
  echo "WARN: some files could not be read (gone meanwhile, or not readable); the snapshot has the rest"
elif [ "$rc" != 0 ]; then
  exit "$rc"
fi
summary=$(jq -c 'select(.message_type == "summary")' "$stage/backup.json")
rm -f "$stage/backup.json"
snap=$(echo "$summary" | jq -r '.snapshot_id')
echo "$summary" | jq -r '"snapshot \(.snapshot_id[0:8]): \(.total_files_processed) files, \(.total_bytes_processed) bytes, \(.data_added) added"'

prune="" unused="" t_forget_run=$t_forget
if [ "$(date -u +%H)" -lt 4 ]; then prune=--prune unused=--max-unused=0 t_forget_run=$t_prune; fi
# A forget that fails or times out only skips retention this run: the snapshot is safe and the reports below still renew.
timeout -k 30 "$t_forget_run" nice -n 19 restic forget --host "$SOURCE" --group-by host \
  --keep-last 6 --keep-daily 7 --keep-weekly 4 --keep-monthly 5 $prune $unused > "$stage/forget.out" ||
  echo "WARN: restic forget failed or timed out after ${t_forget_run}s; retention skipped this run" >&2
grep -E '^(remove|keep|total)|snapshots' "$stage/forget.out" || true
rm -f "$stage/forget.out"

if [ "${DUMPS_OK:-1}" != 1 ]; then
  echo "a database dump failed (see above): backup saved, status page reports left as they were" >&2
  exit 1
fi

# One report per service: its size in this snapshot (files under its paths, plus the SQLite copies of them).
mkdir -p "$stage/reports"
chmod 755 "$stage/reports"
t=$(date +%s)
{ grep -v '^[[:space:]]*\(#\|$\)' "$job/services"; cat "$stage/move.services" 2>/dev/null || true; } | while read -r id spaths; do
  if grep -qxF "$id" "$stage/move.skip" 2>/dev/null; then
    echo "report $id: not written: its group is served elsewhere"
    continue
  fi
  dirs=""
  for p in $spaths; do
    dirs="$dirs $p"
    case "$p" in "$stage"/*) ;; *) dirs="$dirs $stage/sqlite$p" ;; esac
  done
  # shellcheck disable=SC2086
  # through a file, so a listing cut off by the time limit is never summed as if it were whole
  if ! timeout -k 30 "$t_ls" restic ls --json --recursive "$snap" $dirs > "$stage/ls.json"; then
    echo "WARN: restic ls for $id failed or timed out after ${t_ls}s; its report is left as it was" >&2
    continue
  fi
  bytes=$(jq -s '[.[] | select(.struct_type == "node" and .type == "file") | .size] | add // 0' "$stage/ls.json")
  jq -n --arg id "$id" --arg src "${NAME:-$SOURCE}" --argjson t "$t" --argjson bytes "$bytes" \
    '{service: $id, last_backup: ($t | todate), last_backup_epoch: $t, source: $src,
      destination: "Backblaze", docs: 0, bytes: $bytes}' > "$stage/reports/$id.json.tmp"
  chmod 644 "$stage/reports/$id.json.tmp"
  mv -f "$stage/reports/$id.json.tmp" "$stage/reports/$id.json"
  echo "report $id: $bytes bytes"
done
rm -f "$stage/ls.json"
