#!/bin/sh
# remote.sh: the forced command of the copy job's ssh key on each host (authorize.sh installs it as ~/.local/share/restic-copy/remote.sh and
# adds the key to ~/.ssh/authorized_keys with restrict,command="..."). The key has no passphrase and no security key, so the job runs
# unattended: this is all it can do. The command copy.sh asked for is in SSH_ORIGINAL_COMMAND:
#   services        print the services list of the host's last backup run (verify.sh needs it for the restore check)
#   noted           write ~/.local/share/hermes/restic-copy.json from stdin: the time of the last copy, which Hermes adds to the backup reports
#   record <0-255>  record a copy run as the Hermes job restic-copy; only where the key's command is "remote.sh record" (the record host)
set -eu
cmd=${SSH_ORIGINAL_COMMAND:-}
case $cmd in
  services)
    exec cat "$HOME/docker/restic/stage/job/services" ;;
  noted)
    d=$HOME/.local/share/hermes
    head -c 256 > "$d/restic-copy.json.tmp"
    if [ "$(wc -l < "$d/restic-copy.json.tmp")" -le 1 ] &&
      grep -Eqx '\{"last_copy":"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z","last_copy_epoch":[0-9]{9,11}\}' "$d/restic-copy.json.tmp"; then
      chmod 644 "$d/restic-copy.json.tmp"
      exec mv -f "$d/restic-copy.json.tmp" "$d/restic-copy.json"
    fi
    rm -f "$d/restic-copy.json.tmp"
    echo "remote.sh: noted: not a copy time" >&2
    exit 1 ;;
  "record "*)
    rc=${cmd#record }
    if [ "${1:-}" = record ] && printf '%s' "$rc" | grep -Eqx '[0-9]{1,3}' && [ "$rc" -le 255 ]; then
      # hermes-job exits with the run's status: that one back means it was recorded
      st=0
      "$HOME/.local/share/hermes/hermes-job" restic-copy -- sh -c "exit $rc" || st=$?
      [ "$st" -eq "$rc" ] && exit 0
      echo "remote.sh: record: hermes-job exited $st" >&2
      exit 1
    fi ;;
esac
echo "remote.sh: not allowed: $cmd" >&2
exit 1
