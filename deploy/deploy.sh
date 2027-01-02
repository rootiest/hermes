#!/usr/bin/env bash
# deploy.sh: build Hermes, check the manifest, and install both on hosts, one at a time, canary first.
#
#   deploy/deploy.sh [-M] [-m MANIFEST] [-w] [-a] [-N LIST] [-k KEY] [-c HOST] [-o] [-n] [host ...]
#
#   -M            manifest only: ship the manifest (signed, checked and rolled back as always) to the Hermes each host already runs; nothing is built
#                 or installed but the manifest, and each daemon restarts to take it up (one that already runs it does not). Before it signs,
#                 every host it can reach checks the manifest with the release it runs: one that refuses it (it needs a newer Hermes) stops the
#                 deploy with nothing changed. The local hermes that reads and signs the manifest is $HERMES_BIN, else bin/hermes here (built
#                 when missing; never shipped).
#   -m MANIFEST   ship this manifest file as it is (default: $HERMES_MANIFEST, else manifest/manifest.yaml of rootiest-infra's origin/main)
#   -w            build Hermes from this working tree (default: from origin/main, whatever is checked out here)
#   -a            ask for approval with a passkey, from a phone (docs/passkey-deploys.md): no hardware token here and no SSH.
#                 `make deploy` gives this, unless it is told TOKEN=1 (or SIGN_KEY= or AS_OWNER=1).
#                 The release goes to the hosts over Hermes's API, signed with this workstation's release key, and they install it once the owner
#                 has approved it on the page. It is tried once: a host that does not answer needs another deploy.
#   -N LIST       with -a: ask, and say how it ended, on these channels of the manifest's release.channels (make deploy NOTIFY="email app"),
#                 instead of its release.notify. Commas or spaces separate the names; all is every channel.
#   -k KEY        the SSH key (a FIDO2 key: one touch) that signs the manifest for this deploy (default: $HERMES_SIGN_KEY, else found: below).
#                 A host that pins owner keys installs only a manifest one of them signed.
#   -c HOST       the canary for this deploy, in place of the first host: it goes first and the rest keep their order (make deploy TOKEN=1 CANARY=...)
#   -o            log in with the owner's keys (the hardware token and the post-quantum key) over one connection per host that this deploy
#                 opens and closes: one touch per host, and no connection outlives the deploy (make deploy AS_OWNER=1). An agent session
#                 (ROOTIEST_AGENT set) does this without -o, unless $HERMES_DEPLOY_USER is set: the hosts refuse its own keys for rootiest.
#   -n            dry run: build and check, print the plan, change nothing
#   host ...      manifest host names; default is every host, in the manifest's deploy_order (hosts it leaves out come after, by name, each
#                 with a warning). The first one named (else the first in deploy order) is the canary.
#
# By default a deploy ships what is merged: it fetches both repositories and builds Hermes from origin/main in a temporary worktree, and takes the
# manifest from rootiest-infra's origin/main ($HERMES_INFRA, default ../rootiest-infra). The checkouts are never switched or changed, so a branch
# or uncommitted work in either one is not shipped; deploy.sh says so when they differ from what it ships. This script is part of it: when origin/main
# has another deploy.sh than the checkout it was started from, that one takes over, with the same arguments (-w keeps this one).
#
# This is the local, break-glass path: it needs the workstation, SSH and the two repositories, nothing else (not CI). Without Gitea the fetch
# fails and deploy.sh warns and ships the last fetched origin/main; -m and -w ship exactly the file or working tree you point at.
# Each host's install-on-host.sh verifies the checksum, installs, restarts, waits for /healthz and rolls back on failure. It runs detached from
# the SSH session (run-install.sh), so a dropped connection cannot stop it halfway; deploy.sh follows it until it has finished.
#
# The canary goes alone first, and no other host is touched until it has taken the release. A canary that cannot be reached, whose install
# cannot be started, or that refuses the release stops the deploy; one whose install is slow is followed for up to three rounds of polling.
# The message names another canary to run with (the manifest's witness, unless that is the canary), for when the canary is down.
#
# After the canary, until every host has the release, deploy.sh keeps going: a host it cannot reach, or whose install fails, is tried again in the next round, in
# order, after a wait that grows from DEPLOY_WAIT (60 s) by half each round up to DEPLOY_WAIT_MAX (900 s). It stops only when every host is
# done, when it is interrupted (it says which hosts were left), or when a host refuses the release (rolled back, or its manifest refused)
# before any host has taken it: that is a bad build or manifest, and trying again would only restart Hermes everywhere each round. Signing
# happens once, before any host: a signing that fails stops the deploy with nothing changed.
#
# Once every host has the release, deploy.sh installs it on this workstation too, as $HERMES_LOCAL_BIN (default ~/.local/bin/hermes; empty
# turns this off), so the local hermes is never older than the fleet. A manifest-only deploy leaves it alone. Both put the manifest the hosts now run in
# $HERMES_LOCAL_MANIFEST (default ~/.config/hermes/manifest.yaml; empty turns this off), where the local hermes looks for one.
#
# Without -k or $HERMES_SIGN_KEY, deploy.sh finds the key. It reads the owner keys the canary pins (~/.config/hermes/owner.keys), then signs with
#   1. the inserted YubiKey's SSH key, as $HERMES_YK_KEY prints it (default: the pinned yk-key in third_party/yk-key,
#      `yk-key current --ssh-key --silent`; empty turns this off), if that key is pinned; an inserted key that is not pinned stops the deploy,
#      naming the pinned ones;
#   2. else each pinned key with a private key file in $HERMES_SIGN_KEY_DIR (default ~/.ssh), in name order, until one signs. A FIDO2 key that is
#      not plugged in fails at once, without asking for a touch, so only the one that is plugged in asks.
# When this workstation has a release key ($HERMES_RELEASE_KEY, default ~/.config/hermes/release.key; docs/passkey-deploys.md) it signs too, and both
# signatures cover the whole release, the binaries as well as the manifest. A host that pins the release key takes nothing without it.
# A canary that pins no keys takes an unsigned manifest, as before. When the canary cannot be read, every key file there is tried.
#
# Every host is reached as $HERMES_DEPLOY_USER (default rootiest), whatever ~/.ssh/config would pick: Hermes belongs to that account, and an
# agent session's SSH config logs in as `agents`, where a deploy would install a second Hermes beside the real one.
#
# A Home Assistant OS host (platform: haos, docs/haos.md) is reached as $HERMES_HAOS_USER (default root) in its SSH add-on, and gets a build for
# $HERMES_HAOS_ARCH (default arm64) with the add-on's files (deploy/haos); install-haos.sh there has the Supervisor build and run the add-on.
set -euo pipefail
unset CDPATH   # a login environment that sets it (Atlas does) makes a bare cd print the directory
HERE=$(cd -- "$(dirname -- "$0")" && pwd) # where this script is: the checkout, or the tree of origin/main when that one took over
cd -- "${HERMES_DEPLOY_REPO:-$HERE/..}" || exit 1
ARGS=("$@")

MANIFEST=${HERMES_MANIFEST:-}
INFRA=${HERMES_INFRA:-../rootiest-infra}
SIGN_KEY=${HERMES_SIGN_KEY:-}
SIGN_KEY_DIR=${HERMES_SIGN_KEY_DIR:-$HOME/.ssh}
DRY=0
LOCAL=0
MANIFEST_ONLY=0
CANARY=""
AS_OWNER=0
APPROVE=0
notify=() # -N, passed on only when given: a hermes from before it does not know the flag
while getopts "Mm:waN:k:c:onh" opt; do
  case $opt in
    M) MANIFEST_ONLY=1 ;;
    m) MANIFEST=$OPTARG ;;
    w) LOCAL=1 ;;
    a) APPROVE=1 ;;
    N) notify=(--notify "$OPTARG") ;;
    k) SIGN_KEY=$OPTARG ;;
    c) CANARY=$OPTARG ;;
    o) AS_OWNER=1 ;;
    n) DRY=1 ;;
    h) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 0 ;;
    *) sed -n '2,27p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
  esac
done
shift $((OPTIND - 1))
if [ ${#notify[@]} -gt 0 ] && [ "$APPROVE" != 1 ]; then
  echo "deploy: NOTIFY= (-N) names where the owner is asked to approve, so it goes with a deploy approved with a passkey (-a): leave out TOKEN=1, SIGN_KEY= and AS_OWNER=1" >&2
  exit 2
fi

REPO=$PWD
if [ -n "${HERMES_DEPLOY_SRC:-}" ] && [ -f "${HERMES_DEPLOY_SRC%/src}/handed-over" ]; then # by the checkout's deploy.sh, below: its files are this one's now
  src=$HERMES_DEPLOY_SRC
  tmp=${src%/src}
else
  src=""
  tmp=$(mktemp -d)
fi
unset HERMES_DEPLOY_REPO HERMES_DEPLOY_SRC
# shellcheck source=deploy/verify-commits.sh
. "$HERE/verify-commits.sh"
# shellcheck source=deploy/owner-ssh.sh
. "$HERE/owner-ssh.sh"   # -o: the owner's keys over this deploy's own connections
if [ "$APPROVE" = 1 ]; then
  AS_OWNER=0 # no SSH at all
elif owner_ssh_wanted "$AS_OWNER"; then
  AS_OWNER=1
fi
cleanup() {
  owner_ssh_end "${SSH:-ssh}" # unset when it ends before any host is reached, or with -a
  [ -z "$src" ] || git -C "$REPO" worktree remove --force "$src" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT

# fetch DIR: bring DIR's origin/main up to date; without Gitea, say so and go on with the last one fetched.
fetch() {
  git -C "$1" fetch -q origin main 2>/dev/null ||
    echo "deploy: warning: could not fetch $1 (is Gitea down?); shipping its last fetched origin/main" >&2
}

# The tree to ship: origin/main in a temporary worktree, unless -w. Its own deploy.sh does the rest: the checkout's may be older (not pulled since the
# merge) or another branch's, and would build or install what is shipped in another way than it was made for.
if [ "$LOCAL" = 0 ] && [ -z "$src" ]; then
  fetch "$REPO"
  verify_commits "$REPO" || exit 1 # before origin/main's deploy.sh takes over
  src=$tmp/src
  git worktree add -q --detach "$src" "$verified" # the commit that was checked: the name origin/main can move meanwhile
  if ! cmp -s "$HERE/deploy.sh" "$src/deploy/deploy.sh" || ! cmp -s "$HERE/owner-ssh.sh" "$src/deploy/owner-ssh.sh" ||
    ! cmp -s "$HERE/verify-commits.sh" "$src/deploy/verify-commits.sh"; then
    if grep -q HERMES_DEPLOY_SRC "$src/deploy/deploy.sh"; then
      echo "deploy: this checkout's deploy.sh is not origin/main's; origin/main's takes over"
      : >"$tmp/handed-over"
      HERMES_DEPLOY_REPO=$REPO HERMES_DEPLOY_SRC=$src exec bash "$src/deploy/deploy.sh" "${ARGS[@]+"${ARGS[@]}"}"
    fi
    echo "deploy: warning: this checkout's deploy.sh is not origin/main's, which is too old to take over; going on with this one" >&2
  fi
fi

# The manifest: rootiest-infra's origin/main, unless -m names a file.
if [ -z "$MANIFEST" ]; then
  [ -d "$INFRA/.git" ] || { echo "deploy: no rootiest-infra checkout at $INFRA (set \$HERMES_INFRA, or use -m)" >&2; exit 1; }
  fetch "$INFRA"
  verify_commits "$INFRA" wkd || exit 1
  git -C "$INFRA" show "$verified:manifest/manifest.yaml" >"$tmp/manifest.yaml"
  from_manifest="manifest: rootiest-infra origin/main ($(git -C "$INFRA" log -1 --format='%h %s' "$verified"))"
  echo "deploy: ${from_manifest/:/ from}"
  cmp -s "$tmp/manifest.yaml" "$INFRA/manifest/manifest.yaml" ||
    echo "deploy: note: $INFRA/manifest/manifest.yaml differs from origin/main ($(git -C "$INFRA" branch --show-current || true)); it is not shipped"
  MANIFEST=$tmp/manifest.yaml
else
  [ -f "$MANIFEST" ] || { echo "deploy: no manifest at $MANIFEST" >&2; exit 1; }
  MANIFEST=$(realpath -- "$MANIFEST")
  from_manifest="manifest: the file $MANIFEST as it is, NOT rootiest-infra's main"
  echo "deploy: warning: shipping $MANIFEST as it is, not rootiest-infra's main" >&2
fi

# Hermes: built from the tree to ship, or from this one with -w. Everything after this runs in the tree being shipped (deploy/ files too).
if [ "$LOCAL" = 0 ]; then
  if [ "$MANIFEST_ONLY" = 1 ]; then
    echo "deploy: deploy scripts from origin/main ($(git -C "$src" log -1 --format='%h %s')); no Hermes is built or shipped"
  else
    echo "deploy: hermes from origin/main ($(git -C "$src" log -1 --format='%h %s'))"
  fi
  from_hermes="hermes: origin/main ($(git -C "$src" log -1 --format='%h %s'))"
  if [ "$(git rev-parse HEAD)" != "$(git -C "$src" rev-parse HEAD)" ] || [ -n "$(git status --porcelain --untracked-files=no)" ]; then
    echo "deploy: note: this checkout ($(git branch --show-current || true)) differs from origin/main; it is not shipped (-w ships it)"
  fi
  cd -- "$src"
else
  from_hermes="hermes: the working tree ($(git branch --show-current || true)), NOT origin/main"
  if [ "$MANIFEST_ONLY" = 1 ]; then
    echo "deploy: warning: the deploy scripts come from the working tree ($(git branch --show-current || true)), not origin/main" >&2
  else
    echo "deploy: warning: building Hermes from the working tree ($(git branch --show-current || true)), not origin/main" >&2
  fi
fi

SUM=$(sha256sum "$MANIFEST" | cut -c1-12)
if [ "$MANIFEST_ONLY" = 1 ]; then
  # Nothing is built to ship: a local hermes only reads and signs the manifest. Each host checks it again with the release it runs.
  BIN=${HERMES_BIN:-$REPO/bin/hermes}
  if [ ! -x "$BIN" ]; then
    echo "deploy: no local hermes at $BIN to read and sign the manifest with; building one (it is not shipped)"
    make build >/dev/null
    BIN=$PWD/bin/hermes
  fi
  VERSION=manifest-$SUM
  SHA256=""
  "$BIN" manifest check "$MANIFEST" | grep -v '^note:' || true
  "$BIN" manifest check "$MANIFEST" >/dev/null ||
    { echo "deploy: $BIN ($("$BIN" version)) refuses the manifest; if it is older than the manifest, update it (make build) or set \$HERMES_BIN" >&2; exit 1; }
else
  make build >/dev/null
  BIN=bin/hermes
  VERSION=$("$BIN" version | cut -d' ' -f2)
  case "$VERSION" in *-dirty) echo "deploy: warning: the working tree has uncommitted changes ($VERSION)" >&2 ;; esac
  SHA256=$(sha256sum "$BIN" | cut -d' ' -f1)
  "$BIN" manifest check "$MANIFEST" | grep -v '^note:' || true
  "$BIN" manifest check "$MANIFEST" >/dev/null
fi

# host table, in deploy order: name <TAB> ssh alias <TAB> tailnet address <TAB> role <TAB> heartbeat port (- for none) <TAB> place in
# deploy_order (- when not listed) <TAB> platform (- or haos; absent from a hermes older than it). unlisted: the manifest has a deploy_order and leaves this host out (a manifest without one, or a hermes
# older than deploy_order, which prints no such column, warns about no host).
table=$("$BIN" manifest hosts "$MANIFEST")
unlisted() { printf '%s\n' "$table" | awk -F'\t' -v h="$1" '$6 ~ /^[0-9]+$/ { order = 1 } $1 == h && $6 == "-" { out = 1 } END { exit !(order && out) }'; }
want=("$@")
if [ ${#want[@]} -eq 0 ]; then mapfile -t want < <(printf '%s\n' "$table" | cut -f1); fi
for h in "${want[@]}"; do
  grep -qx -- "$h" < <(cut -f1 <<<"$table") || { echo "deploy: $h is not a host in the manifest" >&2; exit 1; }
done
if [ -n "$CANARY" ]; then
  # The named canary goes first; the rest keep their order. It must be one of the hosts this deploy takes.
  rest=()
  for h in "${want[@]}"; do [ "$h" = "$CANARY" ] || rest+=("$h"); done
  [ ${#rest[@]} -lt ${#want[@]} ] || { echo "deploy: the canary $CANARY is not one of the hosts this deploy takes (${want[*]})" >&2; exit 1; }
  want=("$CANARY" "${rest[@]+"${rest[@]}"}")
fi

if [ "$MANIFEST_ONLY" = 1 ]; then
  echo "deploy: manifest $SUM only to: ${want[*]} (canary: ${want[0]}); each host keeps the Hermes it runs"
else
  echo "deploy: hermes $VERSION (sha256 ${SHA256:0:12}...) to: ${want[*]} (canary: ${want[0]})"
fi
for h in "${want[@]}"; do
  if unlisted "$h"; then echo "deploy: warning: $h is not listed in the manifest's deploy_order" >&2; fi
done

# The manifest the local hermes reads when it is given none (hermes status, hermes devices windows --fleet) becomes the one just shipped: a copy made by hand
# goes stale and then misses hosts. One with a signature beside it is a host's own, which only its installer replaces, and a link is left as it is. A
# failure only warns.
install_local_manifest() {
  local dst was
  dst=${HERMES_LOCAL_MANIFEST-$HOME/.config/hermes/manifest.yaml}
  [ -n "$dst" ] || return 0
  if [ -L "$dst" ] || [ -e "$dst.sig" ]; then
    echo "deploy: note: $dst is a link or a host's signed manifest; left as it is"
    return 0
  fi
  if cmp -s -- "$MANIFEST" "$dst"; then return 0; fi
  was=none
  [ ! -f "$dst" ] || was=$(sha256sum "$dst" | cut -c1-12)
  if mkdir -p -- "$(dirname -- "$dst")" && install -m 600 "$MANIFEST" "$dst.new" && mv -f -- "$dst.new" "$dst"; then
    echo "deploy: this workstation's manifest ($dst): $was -> $SUM"
  else
    rm -f -- "$dst.new"
    echo "deploy: warning: could not write $dst; this workstation's manifest is still $was" >&2
  fi
}

# This workstation's own hermes (manifest check, docs, the Pocket ID icon deploys) becomes the release just shipped, so it never lags the
# fleet and refuses a manifest the hosts take. $HERMES_LOCAL_BIN names it (default ~/.local/bin/hermes; empty: leave it alone). A link there
# (a host's, to its current release) is left as it is. A failure here only warns: every host already has the release.
install_local() {
  install_local_manifest
  [ "$MANIFEST_ONLY" != 1 ] || return 0
  local LOCAL_BIN was
  LOCAL_BIN=${HERMES_LOCAL_BIN-$HOME/.local/bin/hermes}
  if [ -z "$LOCAL_BIN" ]; then
    :
  elif [ -L "$LOCAL_BIN" ]; then
    echo "deploy: note: $LOCAL_BIN is a link (to $(readlink "$LOCAL_BIN")); left as it is"
  else
    was=$("$LOCAL_BIN" version 2>/dev/null | cut -d' ' -f2) || was=""
    if mkdir -p -- "$(dirname -- "$LOCAL_BIN")" && install -m 755 "$BIN" "$LOCAL_BIN.new" && mv -f -- "$LOCAL_BIN.new" "$LOCAL_BIN"; then
      echo "deploy: this workstation's hermes ($LOCAL_BIN): ${was:-none} -> $VERSION"
    else
      rm -f -- "$LOCAL_BIN.new"
      echo "deploy: warning: could not install $VERSION as $LOCAL_BIN; it still runs ${was:-nothing}" >&2
    fi
  fi
}

PLATFORM=$(go env GOOS)/$(go env GOARCH)
HAOS_ARCH=${HERMES_HAOS_ARCH:-arm64}
# platform HOST: the host's platform from the table (- for the usual systemd service)
platform() { printf '%s\n' "$table" | awk -F'\t' -v h="$1" '$1 == h { print ($7 == "" ? "-" : $7) }'; }

# A Home Assistant OS host runs a build for its own architecture (a Raspberry Pi: arm64), built here beside the usual one.
haos_hosts=()
for h in "${want[@]}"; do [ "$(platform "$h")" != haos ] || haos_hosts+=("$h"); done
BIN_HAOS="" SHA256_HAOS=""
if [ ${#haos_hosts[@]} -gt 0 ] && [ "$MANIFEST_ONLY" != 1 ]; then
  if [ "linux/$HAOS_ARCH" = "$PLATFORM" ]; then # a release has one binary for each platform
    BIN_HAOS=$BIN
  else
    BIN_HAOS=bin/hermes-linux-$HAOS_ARCH
    CGO_ENABLED=0 GOOS=linux GOARCH=$HAOS_ARCH go build -trimpath \
      -ldflags "-s -w -X main.version=$VERSION -X main.changelog=$(deploy/changelog.sh | base64 -w0)" -o "$BIN_HAOS" ./cmd/hermes
  fi
  SHA256_HAOS=$(sha256sum "$BIN_HAOS" | cut -d' ' -f1)
  echo "deploy: hermes $VERSION for $HAOS_ARCH (sha256 ${SHA256_HAOS:0:12}...) for the Home Assistant OS add-on on: ${haos_hosts[*]}"
fi

# -a: everything from here is the release's own signatures and Hermes's API (docs/passkey-deploys.md).
if [ "$APPROVE" = 1 ]; then
  args=(--manifest "$MANIFEST" --source "$from_manifest")
  if [ "$MANIFEST_ONLY" != 1 ]; then
    args+=(--version "$VERSION" --binary "$PLATFORM=$BIN" --repo "$PWD" --source "$from_hermes")
    # the couriers pass it on to a Home Assistant OS host (docs/haos.md)
    [ -z "$BIN_HAOS" ] || args+=(--haos-platform "linux/$HAOS_ARCH")
    [ -z "$BIN_HAOS" ] || [ "$BIN_HAOS" = "$BIN" ] || args+=(--binary "linux/$HAOS_ARCH=$BIN_HAOS")
  fi
  if [ "$DRY" = 1 ]; then args+=(--dry-run); fi
  args+=("${notify[@]+"${notify[@]}"}")
  # In the background, so that a signal to this script reaches it: it then takes the release back from the hosts and the page before it ends.
  "$BIN" release deploy "${args[@]}" "${want[@]}" &
  pid=$!
  trap 'signaled=1; kill -TERM "$pid" 2>/dev/null || true' INT TERM HUP
  while :; do
    signaled=0 rc=0
    wait "$pid" || rc=$?
    [ "$signaled" = 1 ] || break # a signal ends the wait, not the deploy
  done
  trap - INT TERM HUP
  [ "$rc" = 0 ] || exit "$rc"
  [ "$DRY" = 1 ] || install_local
  exit 0
fi

SSH=${DEPLOY_SSH:-ssh}
SCP=${DEPLOY_SCP:-scp}
DEPLOY_USER=${HERMES_DEPLOY_USER:-rootiest}
HAOS_USER=${HERMES_HAOS_USER:-root}
# host_opts HOST: sets SSH_OPTS for reaching HOST (as the deploy user, or as root in a Home Assistant OS host's SSH add-on)
host_opts() {
  local user=$DEPLOY_USER
  [ "$(platform "$1")" != haos ] || user=$HAOS_USER
  SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10 -o "User=$user" ${OWNER_SSH_OPTS[@]+"${OWNER_SSH_OPTS[@]}"})
}
# -o: the owner's keys from an agent session, over connections of this deploy's own (deploy/owner-ssh.sh)
[ "$AS_OWNER" != 1 ] || owner_ssh_begin
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10 -o "User=$DEPLOY_USER" ${OWNER_SSH_OPTS[@]+"${OWNER_SSH_OPTS[@]}"})

# fingerprint FILE: the SHA256 fingerprint of a public key file, empty if it is not one.
fingerprint() { ssh-keygen -lf "$1" 2>/dev/null | awk '{print $2}' | head -1; }

# pinned_keys: the owner keys the canary pins, one fingerprint per line; prints "unknown" when the canary cannot be read.
pinned_keys() {
  local alias keys
  alias=$(printf '%s\n' "$table" | awk -F'\t' -v h="${want[0]}" '$1 == h { print $2 }')
  local keyfile=.config/hermes/owner.keys
  [ "$(platform "${want[0]}")" != haos ] || keyfile=/addon_configs/local_hermes/.config/hermes/owner.keys
  host_opts "${want[0]}"
  if ! keys=$("$SSH" "${SSH_OPTS[@]}" "$alias" cat "$keyfile" 2>/dev/null </dev/null) && ! "$SSH" "${SSH_OPTS[@]}" "$alias" true </dev/null 2>/dev/null; then
    echo unknown; return
  fi
  [ -n "$keys" ] || return 0
  printf '%s\n' "$keys" >"$tmp/owner.keys"
  grep -e '^ssh-' -e '^sk-' "$tmp/owner.keys" >"$tmp/owner.ssh.keys" || true # the release key and passkeys are not ssh-keygen's to read
  ssh-keygen -lf "$tmp/owner.ssh.keys" 2>/dev/null | awk '{print $2}'
}

# inserted_key: the SSH key file of the inserted YubiKey, from $HERMES_YK_KEY or the pinned yk-key (third_party/yk-key); empty when there is
# none or no way to tell (no card, a card yk-key does not list, no yk-key database, no jq or gpg).
inserted_key() {
  if [ -n "${HERMES_YK_KEY+set}" ]; then
    [ -n "$HERMES_YK_KEY" ] || return 0
    bash -c "$HERMES_YK_KEY" 2>/dev/null | head -1 || true
  elif [ -f third_party/yk-key/yk-key ]; then
    sh third_party/yk-key/yk-key current --ssh-key --silent 2>/dev/null </dev/null | head -1 || true
  fi
}

if [ -z "$SIGN_KEY" ]; then
  pins=$(pinned_keys)
  if [ -z "$pins" ]; then
    echo "deploy: warning: the manifest is not signed: ${want[0]} pins no owner keys (no -k or \$HERMES_SIGN_KEY given)" >&2
  else
    [ "$pins" = unknown ] && echo "deploy: warning: could not read the owner keys ${want[0]} pins; trying every key in $SIGN_KEY_DIR" >&2
    pinned() { [ "$pins" = unknown ] || grep -qxF -- "$1" <<<"$pins"; }
    candidates=()
    yk=$(inserted_key)
    if [ -n "$yk" ]; then
      yk=${yk/#\~/$HOME}
      if [ -f "$yk" ] && pinned "$(fingerprint "$yk.pub")"; then
        candidates=("$yk")
        echo "deploy: the inserted YubiKey's SSH key is $yk, and ${want[0]} pins it"
      else
        echo "deploy: the inserted YubiKey's SSH key, $yk, is not one ${want[0]} pins: plug in one that is, or name it with -k" >&2
        names=()
        for pub in "$SIGN_KEY_DIR"/*.pub; do [ -f "$pub" ] && pinned "$(fingerprint "$pub")" && names+=("${pub%.pub}"); done
        echo "deploy: pinned keys with a key file here: ${names[*]:-none}; pinned fingerprints: $(tr '\n' ' ' <<<"$pins")" >&2
        exit 1
      fi
    else
      for pub in "$SIGN_KEY_DIR"/*.pub; do
        [ -f "$pub" ] && [ -f "${pub%.pub}" ] && pinned "$(fingerprint "$pub")" && candidates+=("${pub%.pub}")
      done
    fi
    [ ${#candidates[@]} -gt 0 ] || { echo "deploy: no key file in $SIGN_KEY_DIR matches the owner keys ${want[0]} pins; name one with -k" >&2; exit 1; }
    SIGN_KEY=auto
  fi
fi

# The release key signs beside the owner's key, so the signature covers the binaries too. Without one the owner's key signs the manifest alone, as before.
RELEASE_KEY=${HERMES_RELEASE_KEY:-$HOME/.config/hermes/release.key}
[ -f "$RELEASE_KEY" ] || RELEASE_KEY=""
[ -z "$SIGN_KEY" ] || [ "$SIGN_KEY" = auto ] || pinned_keys >/dev/null || true # with -k they were not read yet
pins_release=0
if [ -f "$tmp/owner.keys" ] && grep -q '^release-mldsa87' <<<"$("$BIN" release keys "$tmp/owner.keys" 2>/dev/null)"; then pins_release=1; fi
if [ -z "$RELEASE_KEY" ] && [ "$pins_release" = 1 ]; then
  echo "deploy: ${want[0]} pins a release key, and this workstation has none (\$HERMES_RELEASE_KEY, default ~/.config/hermes/release.key): the hosts" \
    "would refuse the release (docs/passkey-deploys.md, \"When the release key is lost\")" >&2
  exit 1
fi

RUN=$(date -u +%Y%m%dT%H%M%S)-$$

# stage_dir: where this deploy stages its files on a host (under ~)
stage_dir() { printf '.local/share/hermes/staging/%s-%s' "$VERSION" "$RUN"; }

# A manifest-only deploy asks every host before it signs (no touch for a manifest a host would refuse) whether the Hermes it runs accepts the
# manifest: one that refuses it, or runs no Hermes, stops the deploy with nothing changed. A host it cannot reach is checked when it installs.
if [ "$MANIFEST_ONLY" = 1 ]; then
  echo "deploy: asking each host whether the Hermes it runs accepts the manifest"
  refused=()
  older=() # hosts whose Hermes knows only a manifest's own signature
  for h in "${want[@]}"; do
    alias=$(printf '%s\n' "$table" | awk -F'\t' -v h="$h" '$1 == h { print $2 }')
    host_opts "$h"
    stage=$(stage_dir)
    [ "$AS_OWNER" != 1 ] || echo "   logging in to $h with the owner's keys (touch the key if it asks)"
    ans=""
    if "$SSH" "${SSH_OPTS[@]}" "$alias" mkdir -p "$stage" </dev/null 2>/dev/null &&
      "$SCP" -q "${SSH_OPTS[@]}" "$MANIFEST" "${alias}:$stage/manifest.yaml" &&
      "$SCP" -q "${SSH_OPTS[@]}" deploy/run-install.sh "${alias}:$stage/"; then
      ans=$("$SSH" "${SSH_OPTS[@]}" "$alias" env bash "$stage/run-install.sh" check </dev/null 2>/dev/null) || true
    fi
    [ "$DRY" = 1 ] && { "$SSH" "${SSH_OPTS[@]}" "$alias" rm -rf "$stage" </dev/null >/dev/null 2>&1 || true; }
    case $ans in
      "check ok "*)
        first=${ans%%$'\n'*}
        echo "   $h: hermes ${first#check ok } accepts it"
        case $ans in *"reads releases"*) ;; *) older+=("$h") ;; esac
        ;;
      "check refused "*)
        first=${ans%%$'\n'*}
        echo "   $h: hermes ${first#check refused } refuses it:" >&2
        printf '%s\n' "$ans" | tail -n +2 | sed 's/^/     /' >&2
        refused+=("$h")
        ;;
      "check none"*)
        echo "   $h: no Hermes is installed there, so it has nothing to take the manifest up: deploy Hermes there (make deploy TOKEN=1 HOSTS=$h)" >&2
        refused+=("$h")
        ;;
      *) echo "   $h: could not be asked (unreachable?); it checks the manifest when it installs it" >&2 ;;
    esac
  done
  if [ ${#refused[@]} -gt 0 ]; then
    echo "deploy: ${refused[*]} would not take this manifest with the Hermes they run; nothing was signed or changed." \
      "Deploy Hermes with it instead (make deploy TOKEN=1, without MANIFEST_ONLY)" >&2
    exit 1
  fi
  if [ ${#older[@]} -gt 0 ] && [ -n "$RELEASE_KEY" ]; then
    if [ "$pins_release" = 1 ]; then
      echo "deploy: ${want[0]} pins a release key, and the Hermes on ${older[*]} cannot read its signature; nothing was signed or changed." \
        "Deploy Hermes there first (make deploy TOKEN=1, without MANIFEST_ONLY)" >&2
      exit 1
    fi
    echo "deploy: signing the manifest alone, without the release key: the Hermes on ${older[*]} cannot read a release's signature"
    RELEASE_KEY=""
  fi
fi

if [ "$DRY" = 1 ]; then
  case "$SIGN_KEY" in
    "") ;;
    auto) echo "deploy: would sign with the first of: ${candidates[*]}" ;;
    *) echo "deploy: would sign with $SIGN_KEY" ;;
  esac
  echo "deploy: dry run, nothing changed"; exit 0
fi

# One signature for the whole deploy (one touch of a FIDO2 key), made fresh, so it is never older than what the hosts run.
SIG=""
if [ -n "$SIGN_KEY" ]; then
  mkdir "$tmp/sig"
  SIG="$tmp/sig/manifest.yaml.sig"
  if [ "$SIGN_KEY" != auto ]; then candidates=("$SIGN_KEY"); fi
  signed=""
  what=manifest
  sign=("$BIN" manifest sign)
  if [ -n "$RELEASE_KEY" ]; then
    what=release
    sign=("$BIN" release sign --release-key "$RELEASE_KEY")
    if [ "$MANIFEST_ONLY" != 1 ]; then
      sign+=(--version "$VERSION" --binary "$PLATFORM=$BIN")
      [ -z "$BIN_HAOS" ] || [ "$BIN_HAOS" = "$BIN" ] || sign+=(--binary "linux/$HAOS_ARCH=$BIN_HAOS")
    fi
  fi
  for key in "${candidates[@]}"; do
    echo "deploy: signing the $what with $key (touch the key if it asks)"
    if "${sign[@]}" --key "$key" --out "$SIG" "$MANIFEST" 2>"$tmp/sign.err" | sed 's/^/deploy: /' && [ -s "$SIG" ]; then
      signed=$key; break
    fi
    sed 's/^/deploy:   /' "$tmp/sign.err" >&2
    [ ${#candidates[@]} -gt 1 ] && echo "deploy: $key did not sign (not plugged in?); trying the next" >&2
  done
  [ -n "$signed" ] || { echo "deploy: no key signed the $what; nothing was deployed" >&2; exit 1; }
fi

WAIT=${DEPLOY_WAIT:-60}
WAIT_MAX=${DEPLOY_WAIT_MAX:-900}
POLL=${DEPLOY_POLL:-3}
POLL_MAX=${DEPLOY_POLL_MAX:-300} # how long one round follows an install before it counts as not finished (it goes on; the next round looks again)
linger_notes=()
in_use=() # host=manifest each host reports in use after its install

# attempt HOST: stage the release on the host (once per deploy), start its install there unless it has run, follow it. Returns 0 when installed,
# 1 when the host refused it, 2 when it could not be reached or its install could not be started, 3 when its install is running but did not
# finish in time (2 and 3: tried again next round).
attempt() {
  local h=$1 alias tailnet hbport stage st out plat
  IFS=$'\t' read -r _ alias tailnet _ hbport _ < <(printf '%s\n' "$table" | awk -F'\t' -v h="$h" '$1 == h')
  plat=$(platform "$h")
  host_opts "$h"
  stage=$(stage_dir)
  [ "$AS_OWNER" != 1 ] || echo "   logging in to $h with the owner's keys (touch the key if it asks)"
  # The remote login shell is fish on these hosts: keep the remote commands to plain words (mkdir, env bash). `env bash`, not `bash`: fish may
  # shadow bash with a function (fish-config's, which on some hosts loses bash's exit status), and env runs the real one. Nothing here trusts a
  # remote exit status anyway: only what run-install.sh prints (done <status>, running) counts, anything else is "not started".
  st=$("$SSH" "${SSH_OPTS[@]}" "$alias" env bash "$stage/run-install.sh" status 2>/dev/null) || true
  case $st in
    "done 0" | running) ;;
    "done "*) st=$("$SSH" "${SSH_OPTS[@]}" "$alias" env bash "$stage/run-install.sh" again 2>/dev/null) || true ;; # refused last round: again
    *) st=none ;;
  esac
  if [ "$st" = none ]; then
    "$SSH" "${SSH_OPTS[@]}" "$alias" mkdir -p "$stage" || return 2
    if [ "$plat" = haos ]; then
      # the Hermes add-on (docs/haos.md): run-install.sh runs install-haos.sh there
      local hbin=() hfiles=()
      if [ "$MANIFEST_ONLY" = 1 ]; then
        printf 'MANIFEST_ONLY=1\nHEARTBEAT_PORT=%s\n' "${hbport#-}" >"$envfile"
      else
        printf 'VERSION=%s\nSHA256=%s\nHEARTBEAT_PORT=%s\n' "$VERSION" "$SHA256_HAOS" "${hbport#-}" >"$envfile"
        hbin=("$BIN_HAOS")
        hfiles=(deploy/haos/config.yaml deploy/haos/Dockerfile)
      fi
      { [ ${#hbin[@]} -eq 0 ] || "$SCP" -q "${SSH_OPTS[@]}" "${hbin[0]}" "${alias}:$stage/hermes"; } &&
        "$SCP" -q "${SSH_OPTS[@]}" "$MANIFEST" "${alias}:$stage/manifest.yaml" &&
        { [ -z "$SIG" ] || "$SCP" -q "${SSH_OPTS[@]}" "$SIG" "${alias}:$stage/manifest.yaml.sig"; } &&
        "$SCP" -q "${SSH_OPTS[@]}" "${hfiles[@]+"${hfiles[@]}"}" deploy/haos/install-haos.sh deploy/run-install.sh "$envfile" "${alias}:$stage/" || return 2
    elif [ "$MANIFEST_ONLY" = 1 ]; then
      printf 'MANIFEST_ONLY=1\nTAILNET=%s\nHEARTBEAT_PORT=%s\n' "$tailnet" "${hbport#-}" >"$envfile"
      "$SCP" -q "${SSH_OPTS[@]}" "$MANIFEST" "${alias}:$stage/manifest.yaml" &&
        { [ -z "$SIG" ] || "$SCP" -q "${SSH_OPTS[@]}" "$SIG" "${alias}:$stage/manifest.yaml.sig"; } &&
        "$SCP" -q "${SSH_OPTS[@]}" deploy/install-on-host.sh deploy/run-install.sh "$envfile" "${alias}:$stage/" || return 2
    else
      printf 'VERSION=%s\nSHA256=%s\nTAILNET=%s\nHEARTBEAT_PORT=%s\n' "$VERSION" "$SHA256" "$tailnet" "${hbport#-}" >"$envfile"
      local files=("$BIN" "$MANIFEST" deploy/hermes.service deploy/hermes-job deploy/install-on-host.sh deploy/run-install.sh "$envfile")
      "$SCP" -q "${SSH_OPTS[@]}" "$BIN" "${alias}:$stage/hermes" &&
        "$SCP" -q "${SSH_OPTS[@]}" "$MANIFEST" "${alias}:$stage/manifest.yaml" &&
        { [ -z "$SIG" ] || "$SCP" -q "${SSH_OPTS[@]}" "$SIG" "${alias}:$stage/manifest.yaml.sig"; } &&
        "$SCP" -q "${SSH_OPTS[@]}" "${files[@]:2}" "${alias}:$stage/" || return 2
    fi
    st=$("$SSH" "${SSH_OPTS[@]}" "$alias" env bash "$stage/run-install.sh" start 2>/dev/null) || true
  fi
  case $st in
    running | "done "*) ;;
    *) echo "   $h: the install could not be started (${st:-no answer})"; return 2 ;;
  esac
  local waited=0
  while [ "$st" = running ] && [ "$waited" -lt "$POLL_MAX" ]; do
    sleep "$POLL"
    waited=$((waited + POLL))
    st=$("$SSH" "${SSH_OPTS[@]}" "$alias" env bash "$stage/run-install.sh" status 2>/dev/null) || true
    case $st in "done "*) ;; *) st=running ;; esac # unreachable, or no answer: the install goes on without us; keep looking until POLL_MAX
  done
  case $st in
    "done "*) ;;
    *) echo "   $h: the install has not finished (${st}); it is looked at again next round"; return 3 ;;
  esac
  out=$("$SSH" "${SSH_OPTS[@]}" "$alias" env bash "$stage/run-install.sh" log 2>/dev/null) || true
  [ -n "$out" ] || out="(its log could not be read)"
  if [ "$st" = "done 0" ]; then
    printf '%s\n' "$out" | sed 's/^/   /'
    if grep -q '^ACTION NEEDED' <<<"$out"; then linger_notes+=("$h"); fi
    local m
    m=$(printf '%s\n' "$out" | sed -n 's/^install: hermes .* reports manifest \([0-9a-f]*\) in use$/\1/p' | tail -1)
    in_use+=("$h ${m:-?}")
    return 0
  fi
  printf '%s\n' "$out" | sed 's/^/   /' >&2
  return 1
}

envfile=$tmp/install.env
pending=("${want[@]}")
trap 'echo; echo "deploy: interrupted; not deployed: ${pending[*]} (run the same command again)" >&2; exit 130' INT TERM

# The canary, alone: nothing else is touched until it has the release. Its install is followed while it runs (three rounds of polling), never
# started twice.
canary=${want[0]}
witness=""   # the other canary to suggest: the manifest's witness, when this deploy takes it and it is not the canary
for h in "${want[@]:1}"; do
  [ "$(printf '%s\n' "$table" | awk -F'\t' -v h="$h" '$1 == h { print $4 }')" = witness ] && { witness=$h; break; }
done
other="make deploy TOKEN=1 CANARY=${witness:-<host>}"
for _ in 1 2 3; do
  echo "== $canary (canary)"
  if unlisted "$canary"; then echo "   warning: $canary is not listed in the manifest's deploy_order"; fi
  rc=0
  attempt "$canary" || rc=$?
  [ "$rc" = 3 ] || break
done
case $rc in
  0) pending=("${want[@]:1}") ;;
  1)
    echo "deploy: the canary $canary refused the release (rolled back where it had a previous one): a bad build or manifest?" \
      "No other host was touched" >&2
    exit 1
    ;;
  2)
    echo "deploy: the canary $canary could not be reached, or its install could not be started; no host was touched." \
      "Run again once it is back, or take another canary for this deploy: $other" >&2
    exit 1
    ;;
  *)
    echo "deploy: the canary $canary has not finished its install (it may still be running there); no other host was touched." \
      "Run the same command again to follow it, or take another canary for this deploy: $other" >&2
    exit 1
    ;;
esac

wait=$WAIT
round=1
while [ ${#pending[@]} -gt 0 ]; do
  left=()
  for h in "${pending[@]}"; do
    echo "== $h (round $round)"
    if unlisted "$h"; then echo "   warning: $h is not listed in the manifest's deploy_order"; fi
    rc=0
    attempt "$h" || rc=$?
    case $rc in
      0) ;;
      1)
        echo "deploy: $h refused the release (rolled back); it is tried again next round" >&2
        left+=("$h")
        ;;
      *)
        echo "deploy: $h could not be reached or did not finish; it is tried again next round" >&2
        left+=("$h")
        ;;
    esac
  done
  pending=("${left[@]+"${left[@]}"}")
  [ ${#pending[@]} -eq 0 ] && break
  echo "deploy: not deployed yet: ${pending[*]}; trying again in ${wait}s (Ctrl-C stops; run the same command again later)"
  sleep "$wait"
  wait=$((wait * 3 / 2))
  [ "$wait" -gt "$WAIT_MAX" ] && wait=$WAIT_MAX
  round=$((round + 1))
done

echo "deploy: done"
# What each host reports it runs: the manifest this deploy shipped, or ? where its Hermes does not report one (older than /healthz's manifest).
summary=() other=()
for e in "${in_use[@]+"${in_use[@]}"}"; do
  summary+=("${e% *}=${e#* }")
  [ "${e#* }" = "$SUM" ] || other+=("${e% *}")
done
echo "deploy: manifest $SUM shipped; in use: ${summary[*]}"
[ ${#other[@]} -eq 0 ] || echo "deploy: not confirmed by its Hermes (it reports no manifest, or another): ${other[*]}"
if [ ${#linger_notes[@]} -gt 0 ]; then
  echo "deploy: lingering is off on: ${linger_notes[*]}. Run once on each: sudo loginctl enable-linger rootiest"
fi

install_local
