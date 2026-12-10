# shellcheck shell=bash
# owner-ssh.sh: sourced by deploy.sh, pin-owner-keys.sh and restic/install.sh for their -o option (docs/deploy.md).
#
# An agent session (ROOTIEST_AGENT set) offers only the agent's keys, which the hosts do not take for the account Hermes runs as, and shares
# no connections. With -o the script runs ssh and scp without ROOTIEST_AGENT, so ~/.ssh/config picks the owner's keys (the hardware token and
# the post-quantum key). The connections are the script's own, one per host in a private directory, closed when it ends: the token asks once
# per host, and nothing is left open for anything else to use.

OWNER_SSH_DIR=""
# shellcheck disable=SC2034  # OWNER_SSH_OPTS is used by the scripts that source this file
OWNER_SSH_OPTS=()

# owner_ssh_begin: drop the agent session's flag and set OWNER_SSH_OPTS, the ssh/scp options for this run's own connections.
owner_ssh_begin() {
  unset ROOTIEST_AGENT
  OWNER_SSH_DIR=$(mktemp -d "${XDG_RUNTIME_DIR:-/tmp}/hermes-owner-ssh.XXXXXX")
  # shellcheck disable=SC2034
  OWNER_SSH_OPTS=(-o ControlMaster=auto -o "ControlPath=$OWNER_SSH_DIR/%C" -o ControlPersist=yes)
}

# owner_ssh_end [SSH]: close every connection owner_ssh_begin's directory holds (with SSH, default ssh) and remove it. Safe to call when
# owner_ssh_begin never ran, and more than once: call it from the script's EXIT trap.
owner_ssh_end() {
  local s
  [ -n "$OWNER_SSH_DIR" ] || return 0
  for s in "$OWNER_SSH_DIR"/*; do
    [ -S "$s" ] && "${1:-ssh}" -o "ControlPath=$s" -O exit owner-ssh >/dev/null 2>&1 || true
  done
  rm -rf "$OWNER_SSH_DIR"
  OWNER_SSH_DIR=""
}
