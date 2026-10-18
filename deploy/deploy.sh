#!/usr/bin/env bash
# deploy.sh: build Hermes, check the manifest, and install both on hosts, one at a time, canary first.
#
#   deploy/deploy.sh [-m MANIFEST] [-k KEY] [-n] [host ...]
#
#   -m MANIFEST   the manifest to ship (default: $HERMES_MANIFEST, else ../rootiest-infra/manifest/manifest.yaml)
#   -k KEY        the SSH key (a FIDO2 key: one touch) that signs the manifest for this deploy (default: $HERMES_SIGN_KEY). A host that pins owner
#                 keys installs only a manifest one of them signed; without a key the manifest goes unsigned.
#   -n            dry run: build and check, print the plan, change nothing
#   host ...      manifest host names; default is every host. The first one named (else the first by name) is the canary:
#                 if it does not come up healthy, nothing else is touched.
#
# This is the local, break-glass path: it needs the workstation, SSH and the manifest file, nothing else (not Gitea, not CI).
# Each host's install-on-host.sh verifies the checksum, installs, restarts, waits for /healthz and rolls back on failure.
set -euo pipefail
unset CDPATH   # a login environment that sets it (Atlas does) makes a bare cd print the directory
cd -- "$(dirname -- "$0")/.." || exit 1

MANIFEST=${HERMES_MANIFEST:-../rootiest-infra/manifest/manifest.yaml}
SIGN_KEY=${HERMES_SIGN_KEY:-}
DRY=0
while getopts "m:k:n" opt; do
  case $opt in
    m) MANIFEST=$OPTARG ;;
    k) SIGN_KEY=$OPTARG ;;
    n) DRY=1 ;;
    *) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
  esac
done
shift $((OPTIND - 1))

[ -f "$MANIFEST" ] || { echo "deploy: no manifest at $MANIFEST (use -m)" >&2; exit 1; }

make build >/dev/null
BIN=bin/hermes
VERSION=$("$BIN" version | cut -d' ' -f2)
case "$VERSION" in *-dirty) echo "deploy: warning: the working tree has uncommitted changes ($VERSION)" >&2 ;; esac
SHA256=$(sha256sum "$BIN" | cut -d' ' -f1)
"$BIN" manifest check "$MANIFEST" | grep -v '^note:' || true
"$BIN" manifest check "$MANIFEST" >/dev/null

# host table: name <TAB> ssh alias <TAB> tailnet address <TAB> role <TAB> heartbeat port (- for none)
table=$("$BIN" manifest hosts "$MANIFEST")
want=("$@")
if [ ${#want[@]} -eq 0 ]; then mapfile -t want < <(printf '%s\n' "$table" | cut -f1); fi
for h in "${want[@]}"; do
  printf '%s\n' "$table" | cut -f1 | grep -qx "$h" || { echo "deploy: $h is not a host in the manifest" >&2; exit 1; }
done

echo "deploy: hermes $VERSION (sha256 ${SHA256:0:12}...) to: ${want[*]} (canary: ${want[0]})"
[ "$DRY" = 1 ] && { echo "deploy: dry run, nothing changed"; exit 0; }

# One signature for the whole deploy (one touch of a FIDO2 key), made fresh, so it is never older than what the hosts run.
SIG=""
if [ -n "$SIGN_KEY" ]; then
  sigdir=$(mktemp -d)
  trap 'rm -rf "$sigdir"' EXIT
  SIG="$sigdir/manifest.yaml.sig"
  echo "deploy: signing the manifest with $SIGN_KEY (touch the key if it asks)"
  "$BIN" manifest sign --key "$SIGN_KEY" --out "$SIG" "$MANIFEST" | sed 's/^/deploy: /'
else
  echo "deploy: warning: the manifest is not signed (no -k or \$HERMES_SIGN_KEY): hosts that pin owner keys will refuse it" >&2
fi

SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10)
linger_notes=()
for h in "${want[@]}"; do
  IFS=$'\t' read -r _ alias tailnet _ hbport < <(printf '%s\n' "$table" | awk -F'\t' -v h="$h" '$1 == h')
  stage=".local/share/hermes/staging/$VERSION"
  echo "== $h ($alias)"
  # The remote login shell is fish on these hosts: keep the remote commands to plain words (mkdir, env, bash).
  ssh "${SSH_OPTS[@]}" "$alias" mkdir -p "$stage"
  scp -q "${SSH_OPTS[@]}" "$BIN" "${alias}:$stage/hermes"
  scp -q "${SSH_OPTS[@]}" "$MANIFEST" "${alias}:$stage/manifest.yaml"
  if [ -n "$SIG" ]; then scp -q "${SSH_OPTS[@]}" "$SIG" "${alias}:$stage/manifest.yaml.sig"; fi
  scp -q "${SSH_OPTS[@]}" deploy/hermes.service deploy/hermes-job deploy/install-on-host.sh "${alias}:$stage/"
  # shellcheck disable=SC2029  # the remote command is meant to be built here, on the client
  if out=$(ssh "${SSH_OPTS[@]}" "$alias" env "VERSION=$VERSION" "SHA256=$SHA256" "TAILNET=$tailnet" "HEARTBEAT_PORT=${hbport#-}" bash "$stage/install-on-host.sh" 2>&1); then
    printf '%s\n' "$out" | sed 's/^/   /'
    if printf '%s\n' "$out" | grep -q '^ACTION NEEDED'; then linger_notes+=("$h"); fi
  else
    printf '%s\n' "$out" | sed 's/^/   /' >&2
    echo "deploy: $h failed (rolled back where it had a previous release); stopping before the remaining hosts" >&2
    exit 1
  fi
done

echo "deploy: done"
if [ ${#linger_notes[@]} -gt 0 ]; then
  echo "deploy: lingering is off on: ${linger_notes[*]}. Run once on each: sudo loginctl enable-linger rootiest"
fi
