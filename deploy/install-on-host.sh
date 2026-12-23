#!/usr/bin/env bash
# install-on-host.sh: installs a staged Hermes release on THIS host. deploy.sh copies it next to the files it installs and runs it over
# SSH; it can also be run by hand (the break-glass path: it needs nothing from Gitea or CI).
#
# The directory it sits in is the stage and must hold:  hermes (the binary)  hermes.service  [manifest.yaml [manifest.yaml.sig]]  [hermes-job]
# Environment:  VERSION  SHA256 (of the binary)  TAILNET (this host's tailnet address, for the health check)  [PORT=8421]
#   [HEARTBEAT_PORT]  the host's heartbeat_port: when set, `/` and `/problems` on it must answer too, or the install rolls back
#   [MANIFEST_ONLY=1] install only the manifest (and its signature), with the Hermes already running here: the stage needs only manifest.yaml
#                     [.sig], VERSION and SHA256 are not used, the running release checks the manifest, and nothing but the manifest pair changes.
#                     The daemon is restarted to take it up (docs/deploy.md, "A manifest-only deploy"), unless it already runs that manifest.
#
# Steps: verify the binary and the manifest (and, when this host pins owner keys in ~/.config/hermes/owner.keys, that the owner signed the manifest and
# that it is not signed before the one in use: docs/security.md), install both, swap the `current` symlink atomically, restart the service and wait for
# /healthz to report the new version (and the heartbeat pages to answer). If anything after the swap fails it puts the previous release (and manifest) back and exits 1.
# Layout (no root needed):
#   ~/.local/share/hermes/releases/<version>/hermes   ~/.local/share/hermes/current -> releases/<version>   .../previous -> the one before
#   ~/.config/hermes/manifest.yaml and .sig (previous kept as manifest.yaml.bak, manifest.yaml.sig.bak)    ~/.config/systemd/user/hermes.service
#   ~/.local/bin/hermes -> ~/.local/share/hermes/current/hermes (so `hermes` is on PATH; through current, it follows every swap and roll-back)
set -euo pipefail

# With CDPATH set (Atlas exports one) a bare `cd` prints the directory too, and STAGE would be two lines.
unset CDPATH
STAGE=$(cd -- "$(dirname -- "$0")" && pwd)
MANIFEST_ONLY=${MANIFEST_ONLY:-0}
TAILNET=${TAILNET:-}
PORT=${PORT:-8421}
HEARTBEAT_PORT=${HEARTBEAT_PORT:-}
ROOT=${HERMES_ROOT:-$HOME/.local/share/hermes}
CONFIG=${HERMES_CONFIG:-$HOME/.config/hermes}
UNITDIR=${SYSTEMD_DIR:-$HOME/.config/systemd/user}
BINDIR=${HERMES_BINDIR:-$HOME/.local/bin}
SYSTEMCTL=${SYSTEMCTL:-systemctl}
CURL=${CURL:-curl}
LOGINCTL=${LOGINCTL:-loginctl}
WAIT=${HEALTH_WAIT:-40}
KEEP=${KEEP_RELEASES:-3}

say() { printf '%s\n' "$*"; }
die() { printf 'install: %s\n' "$*" >&2; exit 1; }
sctl() { "$SYSTEMCTL" --user "$@"; }

# ---- verify before touching anything ------------------------------------------------------------------------------------------
if [ "$MANIFEST_ONLY" = 1 ]; then
  # The release that runs here checks the manifest: one it would refuse (a field it does not know) needs Hermes deployed with it.
  BIN=$ROOT/current/hermes
  [ -x "$BIN" ] || die "no Hermes is installed here ($ROOT/current), so there is nothing to give a manifest to: deploy Hermes (make deploy); nothing was changed"
  [ -f "$STAGE/manifest.yaml" ] || die "no manifest in $STAGE"
  [ -f "$CONFIG/manifest.yaml" ] || die "no manifest is installed here ($CONFIG/manifest.yaml) to go back to: deploy Hermes with it (make deploy); nothing was changed"
  VERSION=$("$BIN" version | cut -d' ' -f2)
  if ! err=$("$BIN" manifest check "$STAGE/manifest.yaml" 2>&1 >/dev/null); then
    printf '%s\n' "$err" | sed 's/^/install:   /' >&2
    die "hermes $VERSION, which runs here, refuses the manifest (a newer Hermes may be needed: deploy Hermes with it, make deploy); nothing was changed"
  fi
else
  VERSION=${VERSION:?VERSION is required}
  SHA256=${SHA256:?SHA256 is required}
  BIN=$STAGE/hermes
  [ -f "$STAGE/hermes" ] || die "no binary in $STAGE"
  [ -f "$STAGE/hermes.service" ] || die "no hermes.service in $STAGE"
  got=$(sha256sum "$STAGE/hermes" | cut -d' ' -f1)
  [ "$got" = "$SHA256" ] || die "checksum mismatch (got $got, expected $SHA256); nothing was changed"
  chmod 755 "$STAGE/hermes"
  [ "$("$STAGE/hermes" version)" = "hermes $VERSION" ] || die "the binary reports a different version than $VERSION; nothing was changed"
fi
if [ -f "$STAGE/manifest.yaml" ]; then
  "$BIN" manifest check "$STAGE/manifest.yaml" >/dev/null || die "the manifest is not valid; nothing was changed"
  # The owner keys are pinned on the host once, by hand, and never come with a deploy: a deploy that could replace them could sign for itself.
  if [ -f "$CONFIG/owner.keys" ]; then
    [ -f "$STAGE/manifest.yaml.sig" ] || die "this host runs only a manifest its owner signed, and this one is not signed (deploy with SIGN_KEY=...); nothing was changed"
    # The release that runs here checks the signature, and that it covers the binary, not the staged one that is being checked. Only a first install, or a
    # Hermes from before signed releases (it cannot read one, and does not start with a release key pinned), leaves that to the staged one.
    VERIFIER=$BIN
    covers=()
    if [ "$MANIFEST_ONLY" != 1 ]; then
      if "$ROOT/current/hermes" release help >/dev/null 2>&1; then
        VERIFIER=$ROOT/current/hermes
      elif [ -e "$ROOT/current/hermes" ] && grep -q release-mldsa87 "$CONFIG/owner.keys"; then
        die "a release key is pinned here, and the Hermes that runs here ($ROOT/current/hermes) does not work or is too old to check a release; nothing was changed"
      fi
      if "$VERIFIER" release help >/dev/null 2>&1; then covers=(--binary "$STAGE/hermes"); fi
    fi
    signed=$("$VERIFIER" manifest verify --owner-keys "$CONFIG/owner.keys" --current "$CONFIG/manifest.yaml.sig" "${covers[@]+"${covers[@]}"}" "$STAGE/manifest.yaml") ||
      die "the manifest's signature is refused; nothing was changed"
    say "install: manifest $signed"
  else
    say "install: no owner keys are pinned here ($CONFIG/owner.keys), so the manifest's signature is not checked"
  fi
fi

# ---- install ------------------------------------------------------------------------------------------------------------------
mkdir -p "$ROOT/releases" "$CONFIG" "$UNITDIR"
prev=""
[ -L "$ROOT/current" ] && prev=$(readlink "$ROOT/current")
had_manifest=0
manifest_changed=0
# The manifest in use before this install, to say at the end what it became (the same 12 characters of its SHA-256 that deploy.sh prints when it signs it).
staged_manifest=0
[ -f "$STAGE/manifest.yaml" ] && staged_manifest=1
prev_sum=""
[ -f "$CONFIG/manifest.yaml" ] && prev_sum=$(sha256sum "$CONFIG/manifest.yaml" | cut -c1-12)

if [ "$MANIFEST_ONLY" != 1 ]; then
  mkdir -p "$ROOT/releases/$VERSION"
  cp -f "$STAGE/hermes" "$ROOT/releases/$VERSION/hermes.new"
  mv -f "$ROOT/releases/$VERSION/hermes.new" "$ROOT/releases/$VERSION/hermes"
fi

# same_file A B: both exist and are equal, or neither exists
same_file() { if [ -e "$1" ] || [ -e "$2" ]; then cmp -s "$1" "$2" 2>/dev/null; fi; }
# The manifest and its signature are one: changed, backed up, installed and rolled back together.
if [ -f "$STAGE/manifest.yaml" ]; then
  if [ -f "$CONFIG/manifest.yaml" ]; then
    had_manifest=1
    if ! same_file "$STAGE/manifest.yaml" "$CONFIG/manifest.yaml" || ! same_file "$STAGE/manifest.yaml.sig" "$CONFIG/manifest.yaml.sig"; then
      manifest_changed=1
      cp -f "$CONFIG/manifest.yaml" "$CONFIG/manifest.yaml.bak"
      if [ -f "$CONFIG/manifest.yaml.sig" ]; then cp -f "$CONFIG/manifest.yaml.sig" "$CONFIG/manifest.yaml.sig.bak"; else rm -f "$CONFIG/manifest.yaml.sig.bak"; fi
    fi
  else
    manifest_changed=1
  fi
  if [ "$manifest_changed" = 1 ]; then
    cp -f "$STAGE/manifest.yaml" "$CONFIG/manifest.yaml.new"
    mv -f "$CONFIG/manifest.yaml.new" "$CONFIG/manifest.yaml"
    # an unsigned manifest leaves no signature of another one behind
    if [ -f "$STAGE/manifest.yaml.sig" ]; then
      cp -f "$STAGE/manifest.yaml.sig" "$CONFIG/manifest.yaml.sig.new"
      mv -f "$CONFIG/manifest.yaml.sig.new" "$CONFIG/manifest.yaml.sig"
    else
      rm -f "$CONFIG/manifest.yaml.sig"
    fi
  fi
fi

# hermes-job (the crontab wrapper that runs a job plainly when Hermes is missing) lives beside the releases, not in one, so it survives them all.
if [ "$MANIFEST_ONLY" != 1 ] && [ -f "$STAGE/hermes-job" ]; then
  cp -f "$STAGE/hermes-job" "$ROOT/hermes-job.new" && chmod 755 "$ROOT/hermes-job.new" && mv -f "$ROOT/hermes-job.new" "$ROOT/hermes-job"
fi

unit_changed=0
if [ "$MANIFEST_ONLY" != 1 ] && ! cmp -s "$STAGE/hermes.service" "$UNITDIR/hermes.service" 2>/dev/null; then
  unit_changed=1
  cp -f "$STAGE/hermes.service" "$UNITDIR/hermes.service"
fi
[ "$unit_changed" = 1 ] && sctl daemon-reload

rollback() {
  say "install: rolling back"
  if [ -n "$prev" ]; then
    [ "$MANIFEST_ONLY" = 1 ] || { ln -sfn "$prev" "$ROOT/current.new" && mv -T "$ROOT/current.new" "$ROOT/current"; }
    if [ "$manifest_changed" = 1 ] && [ "$had_manifest" = 1 ] && [ -f "$CONFIG/manifest.yaml.bak" ]; then
      cp -f "$CONFIG/manifest.yaml.bak" "$CONFIG/manifest.yaml"
      if [ -f "$CONFIG/manifest.yaml.sig.bak" ]; then cp -f "$CONFIG/manifest.yaml.sig.bak" "$CONFIG/manifest.yaml.sig"; else rm -f "$CONFIG/manifest.yaml.sig"; fi
    fi
    sctl restart hermes || true
    if [ "$MANIFEST_ONLY" = 1 ]; then say "install: back on manifest ${prev_sum:-none}"; else say "install: back on $prev"; fi
  else
    sctl stop hermes || true
    say "install: first install failed; the service is stopped and nothing else was running before"
  fi
}

# ---- swap, restart, check ------------------------------------------------------------------------------------------------------
if [ "$MANIFEST_ONLY" != 1 ]; then
  ln -sfn "releases/$VERSION" "$ROOT/current.new"
  mv -T "$ROOT/current.new" "$ROOT/current"
  if [ -n "$prev" ] && [ "$prev" != "releases/$VERSION" ]; then ln -sfn "$prev" "$ROOT/previous"; fi
fi

# The manifest the daemon must report on /healthz once it runs (a Hermes from before it reported one passes on its version alone).
want_manifest=""
[ "$staged_manifest" = 1 ] && want_manifest=$(sha256sum "$CONFIG/manifest.yaml" | cut -c1-12)
in_use=""
healthy() {
  [ -n "$TAILNET" ] || return 0
  body=$("$CURL" -fsS --max-time 3 "http://$TAILNET:$PORT/healthz" 2>/dev/null) || return 1
  case "$body" in *'"ok": true'*"\"version\": \"$VERSION\""* | *"\"version\": \"$VERSION\""*'"ok": true'*) ;; *) return 1 ;; esac
  in_use=$(printf '%s\n' "$body" | sed -n 's/.*"manifest": *"\([0-9a-f]*\)".*/\1/p' | head -1)
  [ -z "$want_manifest" ] || [ -z "$in_use" ] || [ "$in_use" = "$want_manifest" ]
}

# A manifest-only install of the manifest the daemon already runs has nothing to do: no restart.
if [ "$MANIFEST_ONLY" = 1 ] && [ "$manifest_changed" = 0 ] && [ -n "$TAILNET" ] && healthy && [ "$in_use" = "$want_manifest" ]; then
  rm -f "$STAGE/manifest.yaml" "$STAGE/manifest.yaml.sig" "$STAGE/install-on-host.sh"
  say "install: manifest $want_manifest is in place (unchanged) and hermes $VERSION runs it; nothing to do, not restarted"
  say "install: hermes $VERSION reports manifest $in_use in use"
  exit 0
fi

sctl enable hermes >/dev/null 2>&1 || true
if ! sctl restart hermes; then
  say "install: the service did not restart"
  rollback
  exit 1
fi
ok=0
for _ in $(seq 1 "$WAIT"); do
  if healthy; then ok=1; break; fi
  sleep 1
done
if [ "$ok" != 1 ]; then
  say "install: $VERSION did not report healthy within ${WAIT}s"
  rollback
  exit 1
fi
[ -n "$TAILNET" ] || say "install: no TAILNET given, so the health check was skipped"

# /healthz does not cover the heartbeat pages the status page reads (a different listener), so check them too.
pages_ok() {
  local p
  for p in "" problems; do
    "$CURL" -fsS --max-time 3 -o /dev/null "http://$TAILNET:$HEARTBEAT_PORT/$p" 2>/dev/null || return 1
  done
}
if [ -n "$TAILNET" ] && [ -n "$HEARTBEAT_PORT" ]; then
  ok=0
  for _ in $(seq 1 "$WAIT"); do
    if pages_ok; then ok=1; break; fi
    sleep 1
  done
  if [ "$ok" != 1 ]; then
    say "install: $VERSION is healthy but the heartbeat pages on :$HEARTBEAT_PORT did not answer within ${WAIT}s"
    rollback
    exit 1
  fi
  say "install: the heartbeat pages answer on :$HEARTBEAT_PORT"
fi

# ---- the command on PATH -------------------------------------------------------------------------------------------------------
# A link through current, made once: it needs no change on an upgrade or a roll-back. A real file there is someone else's and is left alone.
if [ "$MANIFEST_ONLY" = 1 ]; then
  :
elif [ -L "$BINDIR/hermes" ] || [ ! -e "$BINDIR/hermes" ]; then
  if [ "$(readlink "$BINDIR/hermes" 2>/dev/null)" != "$ROOT/current/hermes" ]; then
    mkdir -p "$BINDIR" && ln -sfn "$ROOT/current/hermes" "$BINDIR/hermes.new" && mv -T "$BINDIR/hermes.new" "$BINDIR/hermes"
    say "install: linked $BINDIR/hermes to the current release"
  fi
else
  say "install: $BINDIR/hermes is not a link, so it was left alone (hermes is $ROOT/current/hermes)"
fi

# ---- tidy ---------------------------------------------------------------------------------------------------------------------
# Keep the newest releases; never remove the current or the previous one.
cur=$(readlink "$ROOT/current" | sed 's|^releases/||')
pre=""
[ -L "$ROOT/previous" ] && pre=$(readlink "$ROOT/previous" | sed 's|^releases/||')
n=0
[ "$MANIFEST_ONLY" = 1 ] || while read -r _ r; do
  n=$((n + 1))
  [ "$n" -le "$KEEP" ] && continue
  [ "$r" = "$cur" ] || [ "$r" = "$pre" ] || rm -rf "${ROOT:?}/releases/$r"
done < <(find "$ROOT/releases" -mindepth 1 -maxdepth 1 -type d -printf '%T@ %f\n' | sort -rn)
rm -f "$STAGE/hermes" "$STAGE/hermes.service" "$STAGE/manifest.yaml" "$STAGE/manifest.yaml.sig" "$STAGE/hermes-job" "$STAGE/install-on-host.sh"
# deploy.sh stages in $ROOT/staging/<version>: that goes too, and so does what earlier deploys left there (a failed one keeps its stage for a look, for an hour)
if [ "$(dirname -- "$STAGE")" = "$ROOT/staging" ]; then
  rmdir -- "$STAGE" 2>/dev/null || true
  find "$ROOT/staging" -mindepth 1 -maxdepth 1 -mmin +60 -exec rm -rf -- {} + 2>/dev/null || true
fi

if [ "$MANIFEST_ONLY" = 1 ]; then
  say "install: $VERSION is running (unchanged: a manifest-only install), restarted with the new manifest"
else
  say "install: $VERSION is running${prev:+ (was ${prev#releases/})}"
fi
if [ "$staged_manifest" = 1 ]; then
  now_sum=$(sha256sum "$CONFIG/manifest.yaml" | cut -c1-12)
  if [ "$now_sum" = "$prev_sum" ]; then
    say "install: manifest $now_sum is in place (unchanged)"
  else
    say "install: manifest $now_sum is in place (was ${prev_sum:-none})"
  fi
  if [ -n "$in_use" ]; then
    say "install: hermes $VERSION reports manifest $in_use in use"
  elif [ -n "$TAILNET" ]; then
    say "install: hermes $VERSION does not report its manifest on /healthz (a release from before it did), so the one in use is not confirmed"
  fi
fi
if [ "$("$LOGINCTL" show-user "$(id -un)" -p Linger --value 2>/dev/null || echo no)" != yes ]; then
  say "ACTION NEEDED on $(hostname): lingering is off, so Hermes stops when the last login ends and does not start at boot."
  say "ACTION NEEDED: sudo loginctl enable-linger $(id -un)"
fi
