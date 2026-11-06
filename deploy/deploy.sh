#!/usr/bin/env bash
# deploy.sh: build Hermes, check the manifest, and install both on hosts, one at a time, canary first.
#
#   deploy/deploy.sh [-m MANIFEST] [-w] [-k KEY] [-n] [host ...]
#
#   -m MANIFEST   ship this manifest file as it is (default: $HERMES_MANIFEST, else manifest/manifest.yaml of rootiest-infra's origin/main)
#   -w            build Hermes from this working tree (default: from origin/main, whatever is checked out here)
#   -k KEY        the SSH key (a FIDO2 key: one touch) that signs the manifest for this deploy (default: $HERMES_SIGN_KEY). A host that pins owner
#                 keys installs only a manifest one of them signed; without a key the manifest goes unsigned.
#   -n            dry run: build and check, print the plan, change nothing
#   host ...      manifest host names; default is every host, in that order. The first one named (else the first by name) is the canary.
#
# By default a deploy ships what is merged: it fetches both repositories and builds Hermes from origin/main in a temporary worktree, and takes the
# manifest from rootiest-infra's origin/main ($HERMES_INFRA, default ../rootiest-infra). The checkouts are never switched or changed, so a branch
# or uncommitted work in either one is not shipped; deploy.sh says so when they differ from what it ships.
#
# This is the local, break-glass path: it needs the workstation, SSH and the two repositories, nothing else (not CI). Without Gitea the fetch
# fails and deploy.sh warns and ships the last fetched origin/main; -m and -w ship exactly the file or working tree you point at.
# Each host's install-on-host.sh verifies the checksum, installs, restarts, waits for /healthz and rolls back on failure. It runs detached from
# the SSH session (run-install.sh), so a dropped connection cannot stop it halfway; deploy.sh follows it until it has finished.
#
# Until every host has the release, deploy.sh keeps going: a host it cannot reach, or whose install fails, is tried again in the next round, in
# order, after a wait that grows from DEPLOY_WAIT (60 s) by half each round up to DEPLOY_WAIT_MAX (900 s). It stops only when every host is
# done, when it is interrupted (it says which hosts were left), or when a host refuses the release (rolled back, or its manifest refused)
# before any host has taken it: that is a bad build or manifest, and trying again would only restart Hermes everywhere each round. Signing
# happens once, before any host: a signing that fails stops the deploy with nothing changed.
set -euo pipefail
unset CDPATH   # a login environment that sets it (Atlas does) makes a bare cd print the directory
cd -- "$(dirname -- "$0")/.." || exit 1

MANIFEST=${HERMES_MANIFEST:-}
INFRA=${HERMES_INFRA:-../rootiest-infra}
SIGN_KEY=${HERMES_SIGN_KEY:-}
DRY=0
LOCAL=0
while getopts "m:wk:nh" opt; do
  case $opt in
    m) MANIFEST=$OPTARG ;;
    w) LOCAL=1 ;;
    k) SIGN_KEY=$OPTARG ;;
    n) DRY=1 ;;
    h) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 0 ;;
    *) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
  esac
done
shift $((OPTIND - 1))

REPO=$PWD
tmp=$(mktemp -d)
src=""
cleanup() {
  [ -z "$src" ] || git -C "$REPO" worktree remove --force "$src" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT

# fetch DIR: bring DIR's origin/main up to date; without Gitea, say so and go on with the last one fetched.
fetch() {
  git -C "$1" fetch -q origin main 2>/dev/null ||
    echo "deploy: warning: could not fetch $1 (is Gitea down?); shipping its last fetched origin/main" >&2
}

# The manifest: rootiest-infra's origin/main, unless -m names a file.
if [ -z "$MANIFEST" ]; then
  [ -d "$INFRA/.git" ] || { echo "deploy: no rootiest-infra checkout at $INFRA (set \$HERMES_INFRA, or use -m)" >&2; exit 1; }
  fetch "$INFRA"
  git -C "$INFRA" show origin/main:manifest/manifest.yaml >"$tmp/manifest.yaml"
  echo "deploy: manifest from rootiest-infra origin/main ($(git -C "$INFRA" log -1 --format='%h %s' origin/main))"
  cmp -s "$tmp/manifest.yaml" "$INFRA/manifest/manifest.yaml" ||
    echo "deploy: note: $INFRA/manifest/manifest.yaml differs from origin/main ($(git -C "$INFRA" branch --show-current || true)); it is not shipped"
  MANIFEST=$tmp/manifest.yaml
else
  [ -f "$MANIFEST" ] || { echo "deploy: no manifest at $MANIFEST" >&2; exit 1; }
  MANIFEST=$(realpath -- "$MANIFEST")
  echo "deploy: warning: shipping $MANIFEST as it is, not rootiest-infra's main" >&2
fi

# Hermes: built from origin/main in a temporary worktree, unless -w. Everything after this runs in the tree being shipped (deploy/ files too).
if [ "$LOCAL" = 0 ]; then
  fetch "$REPO"
  src=$tmp/src
  git worktree add -q --detach "$src" origin/main
  echo "deploy: hermes from origin/main ($(git -C "$src" log -1 --format='%h %s'))"
  if [ "$(git rev-parse HEAD)" != "$(git rev-parse origin/main)" ] || [ -n "$(git status --porcelain --untracked-files=no)" ]; then
    echo "deploy: note: this checkout ($(git branch --show-current || true)) differs from origin/main; it is not shipped (-w ships it)"
  fi
  cd -- "$src"
else
  echo "deploy: warning: building Hermes from the working tree ($(git branch --show-current || true)), not origin/main" >&2
fi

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
  mkdir "$tmp/sig"
  SIG="$tmp/sig/manifest.yaml.sig"
  echo "deploy: signing the manifest with $SIGN_KEY (touch the key if it asks)"
  "$BIN" manifest sign --key "$SIGN_KEY" --out "$SIG" "$MANIFEST" | sed 's/^/deploy: /'
else
  echo "deploy: warning: the manifest is not signed (no -k or \$HERMES_SIGN_KEY): hosts that pin owner keys will refuse it" >&2
fi

SSH=${DEPLOY_SSH:-ssh}
SCP=${DEPLOY_SCP:-scp}
WAIT=${DEPLOY_WAIT:-60}
WAIT_MAX=${DEPLOY_WAIT_MAX:-900}
POLL=${DEPLOY_POLL:-3}
POLL_MAX=${DEPLOY_POLL_MAX:-300} # how long one round follows an install before it counts as not finished (it goes on; the next round looks again)
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10)
RUN=$(date -u +%Y%m%dT%H%M%S)-$$
linger_notes=()
accepted=0

# attempt HOST: stage the release on the host (once per deploy), start its install there unless it has run, follow it. Returns 0 when installed,
# 1 when the host refused it, 2 when it could not be reached or did not finish in time (tried again next round).
attempt() {
  local h=$1 alias tailnet hbport stage st out
  IFS=$'\t' read -r _ alias tailnet _ hbport < <(printf '%s\n' "$table" | awk -F'\t' -v h="$h" '$1 == h')
  stage=".local/share/hermes/staging/$VERSION-$RUN"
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
    printf 'VERSION=%s\nSHA256=%s\nTAILNET=%s\nHEARTBEAT_PORT=%s\n' "$VERSION" "$SHA256" "$tailnet" "${hbport#-}" >"$envfile"
    local files=("$BIN" "$MANIFEST" deploy/hermes.service deploy/hermes-job deploy/install-on-host.sh deploy/run-install.sh "$envfile")
    "$SCP" -q "${SSH_OPTS[@]}" "$BIN" "${alias}:$stage/hermes" &&
      "$SCP" -q "${SSH_OPTS[@]}" "$MANIFEST" "${alias}:$stage/manifest.yaml" &&
      { [ -z "$SIG" ] || "$SCP" -q "${SSH_OPTS[@]}" "$SIG" "${alias}:$stage/manifest.yaml.sig"; } &&
      "$SCP" -q "${SSH_OPTS[@]}" "${files[@]:2}" "${alias}:$stage/" || return 2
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
    *) echo "   $h: the install has not finished (${st}); it is looked at again next round"; return 2 ;;
  esac
  out=$("$SSH" "${SSH_OPTS[@]}" "$alias" env bash "$stage/run-install.sh" log 2>/dev/null) || true
  [ -n "$out" ] || out="(its log could not be read)"
  if [ "$st" = "done 0" ]; then
    printf '%s\n' "$out" | sed 's/^/   /'
    if printf '%s\n' "$out" | grep -q '^ACTION NEEDED'; then linger_notes+=("$h"); fi
    return 0
  fi
  printf '%s\n' "$out" | sed 's/^/   /' >&2
  return 1
}

envfile=$tmp/install.env
pending=("${want[@]}")
trap 'echo; echo "deploy: interrupted; not deployed: ${pending[*]} (run the same command again)" >&2; exit 130' INT TERM
wait=$WAIT
round=1
while :; do
  left=()
  for h in "${pending[@]}"; do
    echo "== $h (round $round)"
    rc=0
    attempt "$h" || rc=$?
    case $rc in
      0) accepted=$((accepted + 1)) ;;
      1)
        if [ "$accepted" = 0 ]; then
          echo "deploy: $h refused the release (rolled back where it had a previous one) and no host has taken it yet:" \
            "a bad build or manifest? stopping before the remaining hosts" >&2
          exit 1
        fi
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
if [ ${#linger_notes[@]} -gt 0 ]; then
  echo "deploy: lingering is off on: ${linger_notes[*]}. Run once on each: sudo loginctl enable-linger rootiest"
fi
