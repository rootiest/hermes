#!/usr/bin/env bash
# setup.sh: makes this workstation's B2 key and repository password, once, and writes them to ~/.config/rootiest/workstation-backup.env.
# The key reaches only <hostname>/ in the backup bucket and cannot delete a file version (hermes docs/backup.md, "The workstation").
# Needs the b2 CLI signed in with a key that can make keys: uvx --from b2 b2 account authorize
set -euo pipefail
bucket=${B2_BUCKET:-rootiest-backups}
endpoint=${B2_S3_ENDPOINT:-https://s3.us-east-005.backblazeb2.com}
name=$(uname -n)
f=$HOME/.config/rootiest/workstation-backup.env
[ ! -e "$f" ] || { echo "$f is there already; nothing done"; exit 1; }
out=$(uvx --from b2 b2 key create --bucket "$bucket" --name-prefix "$name/" "$name-backup" listBuckets,listFiles,readFiles,writeFiles)
read -r id key < <(tail -n 1 <<< "$out")
[ -n "$id" ] && [ -n "$key" ] || { echo "the b2 CLI did not answer with a key"; exit 1; }
pw=$(openssl rand -hex 32)
mkdir -p "$(dirname "$f")"
(
  umask 077
  printf 'RESTIC_REPOSITORY=s3:%s/%s/%s\nRESTIC_PASSWORD=%s\nAWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\n' \
    "$endpoint" "$bucket" "$name" "$pw" "$id" "$key" > "$f"
)
echo "Wrote $f."
if command -v wl-copy > /dev/null && [ -n "${WAYLAND_DISPLAY:-}" ]; then
  printf '%s' "$pw" | wl-copy --sensitive 2> /dev/null || printf '%s' "$pw" | wl-copy
  echo "The backup password is on the clipboard: save it in Vaultwarden now. Without it the backups cannot be read."
else
  echo "Save its RESTIC_PASSWORD in Vaultwarden now. Without it the backups cannot be read."
fi
