#!/usr/bin/env bash
# pin-owner-keys.sh: pin the owner keys on hosts, one at a time, canary first. From then on a host runs and installs only a manifest they signed.
#
#   deploy/pin-owner-keys.sh [-m MANIFEST] -k KEY.pub [-k KEY.pub ...] [-o] [-n] [host ...]
#
#   -m MANIFEST   the manifest whose host list is used (default: $HERMES_MANIFEST, else ../rootiest-infra/manifest/manifest.yaml)
#   -k KEY.pub    a public key to pin, one line in a file: an owner's SSH key (sk-ssh-ed25519@openssh.com or ssh-ed25519), a passkey (passkey-mldsa87)
#                 or the workstation's release key (release-mldsa87); docs/passkey-deploys.md. 1 to 4 SSH keys and passkeys together, a token and a
#                 backup, and up to 2 release keys
#   -o            log in with the owner's keys over connections of its own closed at the end (make pin AS_OWNER=1); an agent session does so anyway
#   -n            dry run: check on every host that its installed manifest verifies with the keys, change nothing
#   host ...      manifest host names; default is every host. The first one named (else the first by name) is the canary.
#
# Deploy a signed manifest first (make deploy SIGN_KEY=...): a host whose installed manifest does not verify with the keys is refused and left as it is.
# Each host's pin-on-host.sh restarts Hermes, waits for /healthz and puts the previous owner keys back if it does not come up. The keys file is the whole
# set: it replaces what a host pins, so to drop a key pin the others.
set -euo pipefail
unset CDPATH
cd -- "$(dirname -- "$0")/.." || exit 1

MANIFEST=${HERMES_MANIFEST:-../rootiest-infra/manifest/manifest.yaml}
DRY=0
AS_OWNER=0
pubs=()
while getopts "m:k:on" opt; do
  case $opt in
    m) MANIFEST=$OPTARG ;;
    k) pubs+=("$OPTARG") ;;
    o) AS_OWNER=1 ;;
    n) DRY=1 ;;
    *) sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
  esac
done
shift $((OPTIND - 1))

[ -f "$MANIFEST" ] || { echo "pin: no manifest at $MANIFEST (use -m)" >&2; exit 1; }
if [ ${#pubs[@]} -lt 1 ] || [ ${#pubs[@]} -gt 6 ]; then echo "pin: give 1 to 4 owner keys with -k (a token and a backup), and up to 2 release keys" >&2; exit 2; fi

# shellcheck source=deploy/owner-ssh.sh
. deploy/owner-ssh.sh
work=$(mktemp -d)
trap 'owner_ssh_end; rm -rf "$work"' EXIT
keys=$work/owner.keys
for p in "${pubs[@]}"; do
  [ -f "$p" ] || { echo "pin: no key at $p" >&2; exit 1; }
  case "$p" in *.pub) ;; *) echo "pin: $p is not a .pub file: pin the public half only" >&2; exit 1 ;; esac
  line=$(grep -v -e '^#' -e '^[[:space:]]*$' "$p")
  [ "$(printf '%s\n' "$line" | wc -l)" = 1 ] || { echo "pin: $p must hold one key" >&2; exit 1; }
  case "$line" in sk-ssh-ed25519@openssh.com\ * | ssh-ed25519\ * | passkey-mldsa87\ * | release-mldsa87\ *) ;; *) echo "pin: $p is not an ed25519 key (plain or FIDO2), a passkey or a release key" >&2; exit 1 ;; esac
  printf '%s\n' "$line" >> "$keys"
done
chmod 644 "$keys"
[ "$(sort -u "$keys" | wc -l)" = "${#pubs[@]}" ] || { echo "pin: a key is given twice" >&2; exit 1; }

make build >/dev/null
BIN=bin/hermes
"$BIN" manifest check "$MANIFEST" >/dev/null
table=$("$BIN" manifest hosts "$MANIFEST")
want=("$@")
if [ ${#want[@]} -eq 0 ]; then mapfile -t want < <(printf '%s\n' "$table" | cut -f1); fi
for h in "${want[@]}"; do
  grep -qx -- "$h" < <(cut -f1 <<<"$table") || { echo "pin: $h is not a host in the manifest" >&2; exit 1; }
done

echo "pin: owner keys:"
listed=$("$BIN" release keys "$keys") || exit 1 # says what a host would refuse about the set
printf '%s\n' "$listed" | sed 's/^/pin:   /'
# -o: the owner's keys from an agent session, over connections of this run's own (deploy/owner-ssh.sh)
if owner_ssh_wanted "$AS_OWNER"; then AS_OWNER=1; owner_ssh_begin; fi
echo "pin: to: ${want[*]} (canary: ${want[0]})$([ "$DRY" = 1 ] && echo ', dry run')"

# As the account Hermes runs as, whatever ~/.ssh/config picks (an agent session logs in as `agents`): deploy.sh, $HERMES_DEPLOY_USER.
# A Home Assistant OS host (docs/haos.md) is reached as $HERMES_HAOS_USER (default root) in its SSH add-on, and its /healthz is on its heartbeat port.
for h in "${want[@]}"; do
  IFS=$'\t' read -r _ alias tailnet _ hbport _ platform < <(printf '%s\n' "$table" | awk -F'\t' -v h="$h" '$1 == h')
  user=${HERMES_DEPLOY_USER:-rootiest}
  [ "${platform:-}" != haos ] || user=${HERMES_HAOS_USER:-root}
  SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10 -o "User=$user" ${OWNER_SSH_OPTS[@]+"${OWNER_SSH_OPTS[@]}"})
  stage=".local/share/hermes/staging/pin"
  echo "== $h ($alias)"
  [ "$AS_OWNER" != 1 ] || echo "   logging in to $h with the owner's keys (touch the key if it asks)"
  # The remote login shell is fish on these hosts: keep the remote commands to plain words (mkdir, env, bash).
  ssh "${SSH_OPTS[@]}" "$alias" mkdir -p "$stage"
  scp -q "${SSH_OPTS[@]}" "$keys" deploy/pin-on-host.sh "${alias}:$stage/"
  # shellcheck disable=SC2029  # the remote command is meant to be built here, on the client
  if out=$(ssh "${SSH_OPTS[@]}" "$alias" env "TAILNET=$tailnet" "HEARTBEAT_PORT=${hbport#-}" "DRY=$DRY" bash "$stage/pin-on-host.sh" 2>&1); then
    printf '%s\n' "$out" | sed 's/^/   /'
  else
    printf '%s\n' "$out" | sed 's/^/   /' >&2
    echo "pin: $h failed (its output above says whether anything was changed); stopping before the remaining hosts" >&2
    exit 1
  fi
done
echo "pin: done"
