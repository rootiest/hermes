# shellcheck shell=bash
# owner-ssh.sh: sourced by deploy.sh, pin-owner-keys.sh and restic/install.sh for the owner's login (docs/deploy.md): their -o option, which
# an agent session gets without asking.
#
# An agent session (ROOTIEST_AGENT set) offers only the agent's keys, which the hosts do not take for the account Hermes runs as, and shares
# no connections. With -o the script runs ssh and scp without ROOTIEST_AGENT, so ~/.ssh/config picks the owner's keys (the hardware token and
# the post-quantum key). The connections are the script's own, one per host in a private directory, closed when it ends: the token asks once
# per host, and nothing is left open for anything else to use.

OWNER_SSH_DIR=""
# shellcheck disable=SC2034  # OWNER_SSH_OPTS is used by the scripts that source this file
OWNER_SSH_OPTS=()

# owner_ssh_wanted FLAG: whether this run logs in with the owner's keys: with -o (FLAG 1), and in an agent session, whose own keys the hosts
# refuse for the account Hermes runs as. Not by itself when $HERMES_DEPLOY_USER names an account: that one may take the session's keys.
owner_ssh_wanted() { [ "$1" = 1 ] || { [ -n "${ROOTIEST_AGENT:-}" ] && [ -z "${HERMES_DEPLOY_USER:-}" ]; }; }

# owner_ssh_begin: drop the agent session's flag and set OWNER_SSH_OPTS, the ssh/scp options for this run's own connections. A connection nothing
# has used for ten minutes closes by itself, so a run that is killed before owner_ssh_end leaves none open for long.
owner_ssh_begin() {
  unset ROOTIEST_AGENT
  OWNER_SSH_DIR=$(mktemp -d "${XDG_RUNTIME_DIR:-/tmp}/hermes-owner-ssh.XXXXXX")
  # shellcheck disable=SC2034
  OWNER_SSH_OPTS=(-o ControlMaster=auto -o "ControlPath=$OWNER_SSH_DIR/%C" -o ControlPersist=10m)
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
