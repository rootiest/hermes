#!/usr/bin/env bash
# install.sh: installs the copy job (copy.sh, its image, the systemd user timer) on the workstation, from this checkout. Run again after a change.
# The keys and passwords are made by hand first (hermes docs/backup.md, "The second copy"); this only checks they are there.
set -euo pipefail
unset CDPATH # with it, cd prints the folder and $(cd … && pwd) gives two lines
here=$(cd "$(dirname "$0")" && pwd)
dest=$HOME/.local/share/restic-copy
for f in "${COPY_ENV:-$HOME/.config/rootiest/b2-copy.env}" "${PRUNE_ENV:-$HOME/.config/rootiest/b2-copy-prune.env}"; do
  [ -f "$f" ] || { echo "missing $f (hermes docs/backup.md, \"The second copy\")"; exit 1; }
  [ "$(stat -c %a "$f")" = 600 ] || { echo "$f must be mode 0600"; exit 1; }
done
k=${COPY_SSH_KEY:-$HOME/.ssh/id_restic_copy}
[ -f "$k" ] && [ -f "${COPY_SSH_PQ_KEY:-${k}_pq}" ] || { echo "no ssh keys for the job: run authorize.sh first"; exit 1; }
mkdir -p "$dest" "$HOME/.local/state/restic-copy" "$HOME/.config/systemd/user"
install -m 0755 "$here/copy.sh" "$dest/copy.sh"
install -m 0644 "$here/Dockerfile" "$here/../verify.sh" "$dest/"
docker build -q -t restic-copy -f "$here/Dockerfile" "$here/.."
install -m 0644 "$here/restic-copy.service" "$here/restic-copy.timer" "$HOME/.config/systemd/user/"
systemctl --user daemon-reload
systemctl --user enable --now restic-copy.timer
systemctl --user list-timers restic-copy.timer --no-pager
