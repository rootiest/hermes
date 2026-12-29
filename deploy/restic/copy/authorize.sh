#!/usr/bin/env bash
# authorize.sh [host...]: gives the copy job its own ssh key on the hosts, for the three things it does there (remote.sh). Run it on the
# workstation, as yourself (it logs in with your usual key: one touch per host). Run it again after remote.sh changes, or to move the key to
# a new workstation address.
#
# The keys, ~/.ssh/id_restic_copy (ed25519) and ~/.ssh/id_restic_copy_pq (ML-DSA-44+Ed25519 hybrid), are made here when missing, without
# a passphrase: the timer runs with nobody there to touch a key. The hosts ask two keys of every login as rootiest (one post-quantum), so
# the job presents both. Each host gets remote.sh as ~/.local/share/restic-copy/remote.sh and one authorized_keys line per key, replacing
# any earlier line for it: restrict (no shell, pty or forwarding), from= the workstation's tailnet address, command= remote.sh (with
# "record" on the record host only).
set -euo pipefail
unset CDPATH # with it, cd prints the folder and $(cd … && pwd) gives two lines
here=$(cd "$(dirname "$0")" && pwd)
key=${COPY_SSH_KEY:-$HOME/.ssh/id_restic_copy}
pq_key=${COPY_SSH_PQ_KEY:-${key}_pq}
record_host=${RECORD_HOST:-heracles}
from=${COPY_SSH_FROM:-$(tailscale ip -4 | head -n 1)}
[ -n "$from" ] || { echo "no tailnet address for from= (set COPY_SSH_FROM)"; exit 1; }
[ -f "$key" ] || ssh-keygen -q -t ed25519 -N '' -C "restic-copy@$(hostname)" -f "$key"
[ -f "$pq_key" ] || ssh-keygen -q -t mldsa44-ed25519 -N '' -C "restic-copy-pq@$(hostname)" -f "$pq_key"
read -r ktype kblob _ < "$key.pub"
read -r pqtype pqblob _ < "$pq_key.pub"
remote_b64=$(base64 -w 0 "$here/remote.sh")
hosts=("$@")
[ ${#hosts[@]} -gt 0 ] || hosts=(hestia atlas heracles prometheus daedalus)
rc=0
for h in "${hosts[@]}"; do
  extra=""
  [ "$h" = "$record_host" ] && extra=" record"
  echo "== $h (touch the key if it asks)"
  # the remote login shell is fish: the script goes to bash on stdin
  if ! env -u ROOTIEST_AGENT ssh -o ConnectTimeout=20 "$h" 'env bash -s' << EOF; then
set -euo pipefail
mkdir -p ~/.local/share/restic-copy ~/.local/share/hermes ~/.ssh
echo '$remote_b64' | base64 -d > ~/.local/share/restic-copy/remote.sh.new
chmod 755 ~/.local/share/restic-copy/remote.sh.new
mv -f ~/.local/share/restic-copy/remote.sh.new ~/.local/share/restic-copy/remote.sh
opts="restrict,from=\"$from\",command=\"\$HOME/.local/share/restic-copy/remote.sh$extra\""
line="\$opts $ktype $kblob restic-copy"
pqline="\$opts $pqtype $pqblob restic-copy-pq"
touch ~/.ssh/authorized_keys
{ grep -vF -e " $kblob" -e " $pqblob" ~/.ssh/authorized_keys || true; printf '%s\n' "\$line" "\$pqline"; } > ~/.ssh/authorized_keys.new
chmod 600 ~/.ssh/authorized_keys.new
mv -f ~/.ssh/authorized_keys.new ~/.ssh/authorized_keys
echo "authorized: \$line" | cut -c 1-120
EOF
    echo "$h: failed"
    rc=1
    continue
  fi
  # the key itself, as copy.sh uses it
  if "$here/copy.sh" ssh "$h" services > /dev/null; then echo "$h: the key works"; else echo "$h: the key does not work"; rc=1; fi
done
exit $rc
