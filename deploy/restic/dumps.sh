#!/usr/bin/env bash
# dumps.sh: run on the host by run.sh before each backup. Dumps every running Postgres and Mongo container into
# stage/dumps/<container>.sql or .archive (plain, so restic deduplicates them between runs) and lists their data
# directories in stage/dumps/excludes, which backup.sh leaves out of the snapshot. Containers are found by image, so
# a new database needs no change here. Exits 1 when any dump failed (the others are still written). Each dump may take
# RESTIC_TIMEOUT_DUMP seconds (default 1800), then counts as failed: a hung dump no longer holds the job (hermes docs/rollout/backups-and-icon-deploys.md, M5c). The limit
# ends the `docker exec` client; a dump hung inside its container may stay there until the container restarts.
set -uo pipefail
umask 077
cd "$(dirname "$0")" || exit 1
out=stage/dumps
mkdir -p "$out"
rm -f "$out"/*.sql "$out"/*.archive "$out"/*.tmp
: > "$out/excludes"
failed=0
while read -r name image; do
  case "${image%%@*}" in
    *postgres*|*pgvector*) cmd='pg_dumpall -U "${POSTGRES_USER:-postgres}"' ext=sql ;;
    mongo|mongo:*|*/mongo|*/mongo:*) cmd='mongodump --archive --quiet' ext=archive ;;
    *) continue ;;
  esac
  if timeout -k 30 "${RESTIC_TIMEOUT_DUMP:-1800}" nice -n 19 docker exec "$name" sh -c "$cmd" > "$out/$name.$ext.tmp"; then
    mv -f "$out/$name.$ext.tmp" "$out/$name.$ext"
    echo "dump $name: $(du -h "$out/$name.$ext" | cut -f1)"
  else
    echo "WARN: dump of $name failed or timed out after ${RESTIC_TIMEOUT_DUMP:-1800}s" >&2
    rm -f "$out/$name.$ext.tmp"
    failed=1
  fi
  docker inspect "$name" --format \
    '{{range .Mounts}}{{if or (eq .Destination "/var/lib/postgresql/data") (eq .Destination "/data/db")}}{{.Source}}{{"\n"}}{{end}}{{end}}' |
    grep . >> "$out/excludes"
done < <(docker ps --format '{{.Names}} {{.Image}}')
exit "$failed"
