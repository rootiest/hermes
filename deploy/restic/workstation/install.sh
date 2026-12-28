#!/usr/bin/env bash
# install.sh: installs the workstation backup from this checkout (scripts, image, systemd user timer). Run again after a change.
set -euo pipefail
unset CDPATH # with it, cd prints the folder and $(cd … && pwd) gives two lines
here=$(cd "$(dirname "$0")" && pwd)
dest=$HOME/.local/share/workstation-backup
f=$HOME/.config/rootiest/workstation-backup.env
[ -f "$f" ] || { echo "missing $f: run setup.sh first"; exit 1; }
[ "$(stat -c %a "$f")" = 600 ] || { echo "$f must be mode 0600"; exit 1; }
mkdir -p "$dest" "$HOME/.local/state/workstation-backup" "$HOME/.config/systemd/user"
install -m 0755 "$here/run.sh" "$dest/run.sh"
install -m 0644 "$here/excludes" "$dest/excludes"
docker build -q -t workstation-backup "$here/.."
install -m 0644 "$here/workstation-backup.service" "$here/workstation-backup.timer" "$HOME/.config/systemd/user/"
systemctl --user daemon-reload
systemctl --user enable --now workstation-backup.timer
systemctl --user list-timers workstation-backup.timer --no-pager
