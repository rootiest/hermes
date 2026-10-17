#!/usr/bin/env bash
# install-on-host.sh: installs a staged Hermes release on THIS host. deploy.sh copies it next to the files it installs and runs it over
# SSH; it can also be run by hand (the break-glass path: it needs nothing from Gitea or CI).
#
# The directory it sits in is the stage and must hold:  hermes (the binary)  hermes.service  [manifest.yaml]  [hermes-job]
# Environment:  VERSION  SHA256 (of the binary)  TAILNET (this host's tailnet address, for the health check)  [PORT=8421]
#   [HEARTBEAT_PORT]  the host's heartbeat_port: when set, `/` and `/problems` on it must answer too, or the install rolls back
#
# Steps: verify the binary and the manifest, install both, swap the `current` symlink atomically, restart the service and wait for
# /healthz to report the new version (and the heartbeat pages to answer). If anything after the swap fails it puts the previous release (and manifest) back and exits 1.
# Layout (no root needed):
#   ~/.local/share/hermes/releases/<version>/hermes   ~/.local/share/hermes/current -> releases/<version>   .../previous -> the one before
#   ~/.config/hermes/manifest.yaml (previous kept as manifest.yaml.bak)    ~/.config/systemd/user/hermes.service
set -euo pipefail

# With CDPATH set (Atlas exports one) a bare `cd` prints the directory too, and STAGE would be two lines.
unset CDPATH
STAGE=$(cd -- "$(dirname -- "$0")" && pwd)
VERSION=${VERSION:?VERSION is required}
SHA256=${SHA256:?SHA256 is required}
TAILNET=${TAILNET:-}
PORT=${PORT:-8421}
HEARTBEAT_PORT=${HEARTBEAT_PORT:-}
ROOT=${HERMES_ROOT:-$HOME/.local/share/hermes}
CONFIG=${HERMES_CONFIG:-$HOME/.config/hermes}
UNITDIR=${SYSTEMD_DIR:-$HOME/.config/systemd/user}
SYSTEMCTL=${SYSTEMCTL:-systemctl}
CURL=${CURL:-curl}
LOGINCTL=${LOGINCTL:-loginctl}
WAIT=${HEALTH_WAIT:-40}
KEEP=${KEEP_RELEASES:-3}

say() { printf '%s\n' "$*"; }
die() { printf 'install: %s\n' "$*" >&2; exit 1; }
sctl() { "$SYSTEMCTL" --user "$@"; }

# ---- verify before touching anything ------------------------------------------------------------------------------------------
[ -f "$STAGE/hermes" ] || die "no binary in $STAGE"
[ -f "$STAGE/hermes.service" ] || die "no hermes.service in $STAGE"
got=$(sha256sum "$STAGE/hermes" | cut -d' ' -f1)
[ "$got" = "$SHA256" ] || die "checksum mismatch (got $got, expected $SHA256); nothing was changed"
chmod 755 "$STAGE/hermes"
[ "$("$STAGE/hermes" version)" = "hermes $VERSION" ] || die "the binary reports a different version than $VERSION; nothing was changed"
if [ -f "$STAGE/manifest.yaml" ]; then
  "$STAGE/hermes" manifest check "$STAGE/manifest.yaml" >/dev/null || die "the manifest is not valid; nothing was changed"
fi

# ---- install ------------------------------------------------------------------------------------------------------------------
mkdir -p "$ROOT/releases" "$CONFIG" "$UNITDIR"
prev=""
[ -L "$ROOT/current" ] && prev=$(readlink "$ROOT/current")
had_manifest=0
manifest_changed=0

mkdir -p "$ROOT/releases/$VERSION"
cp -f "$STAGE/hermes" "$ROOT/releases/$VERSION/hermes.new"
mv -f "$ROOT/releases/$VERSION/hermes.new" "$ROOT/releases/$VERSION/hermes"

if [ -f "$STAGE/manifest.yaml" ]; then
  if [ -f "$CONFIG/manifest.yaml" ]; then
    had_manifest=1
    if ! cmp -s "$STAGE/manifest.yaml" "$CONFIG/manifest.yaml"; then
      manifest_changed=1
      cp -f "$CONFIG/manifest.yaml" "$CONFIG/manifest.yaml.bak"
    fi
  else
    manifest_changed=1
  fi
  if [ "$manifest_changed" = 1 ]; then
    cp -f "$STAGE/manifest.yaml" "$CONFIG/manifest.yaml.new"
    mv -f "$CONFIG/manifest.yaml.new" "$CONFIG/manifest.yaml"
  fi
fi

# hermes-job (the crontab wrapper that runs a job plainly when Hermes is missing) lives beside the releases, not in one, so it survives them all.
if [ -f "$STAGE/hermes-job" ]; then
  cp -f "$STAGE/hermes-job" "$ROOT/hermes-job.new" && chmod 755 "$ROOT/hermes-job.new" && mv -f "$ROOT/hermes-job.new" "$ROOT/hermes-job"
fi

unit_changed=0
if ! cmp -s "$STAGE/hermes.service" "$UNITDIR/hermes.service" 2>/dev/null; then
  unit_changed=1
  cp -f "$STAGE/hermes.service" "$UNITDIR/hermes.service"
fi
[ "$unit_changed" = 1 ] && sctl daemon-reload

rollback() {
  say "install: rolling back"
  if [ -n "$prev" ]; then
    ln -sfn "$prev" "$ROOT/current.new" && mv -T "$ROOT/current.new" "$ROOT/current"
    if [ "$manifest_changed" = 1 ] && [ "$had_manifest" = 1 ] && [ -f "$CONFIG/manifest.yaml.bak" ]; then
      cp -f "$CONFIG/manifest.yaml.bak" "$CONFIG/manifest.yaml"
    fi
    sctl restart hermes || true
    say "install: back on $prev"
  else
    sctl stop hermes || true
    say "install: first install failed; the service is stopped and nothing else was running before"
  fi
}

# ---- swap, restart, check ------------------------------------------------------------------------------------------------------
ln -sfn "releases/$VERSION" "$ROOT/current.new"
mv -T "$ROOT/current.new" "$ROOT/current"
if [ -n "$prev" ] && [ "$prev" != "releases/$VERSION" ]; then ln -sfn "$prev" "$ROOT/previous"; fi

healthy() {
  [ -n "$TAILNET" ] || return 0
  body=$("$CURL" -fsS --max-time 3 "http://$TAILNET:$PORT/healthz" 2>/dev/null) || return 1
  case "$body" in *'"ok": true'*"\"version\": \"$VERSION\""* | *"\"version\": \"$VERSION\""*'"ok": true'*) return 0 ;; esac
  return 1
}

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

# ---- tidy ---------------------------------------------------------------------------------------------------------------------
# Keep the newest releases; never remove the current or the previous one.
cur=$(readlink "$ROOT/current" | sed 's|^releases/||')
pre=""
[ -L "$ROOT/previous" ] && pre=$(readlink "$ROOT/previous" | sed 's|^releases/||')
n=0
while read -r _ r; do
  n=$((n + 1))
  [ "$n" -le "$KEEP" ] && continue
  [ "$r" = "$cur" ] || [ "$r" = "$pre" ] || rm -rf "${ROOT:?}/releases/$r"
done < <(find "$ROOT/releases" -mindepth 1 -maxdepth 1 -type d -printf '%T@ %f\n' | sort -rn)
rm -f "$STAGE/hermes" "$STAGE/hermes.service" "$STAGE/manifest.yaml" "$STAGE/hermes-job"

say "install: $VERSION is running${prev:+ (was ${prev#releases/})}"
if [ "$("$LOGINCTL" show-user "$(id -un)" -p Linger --value 2>/dev/null || echo no)" != yes ]; then
  say "ACTION NEEDED on $(hostname): lingering is off, so Hermes stops when the last login ends and does not start at boot."
  say "ACTION NEEDED: sudo loginctl enable-linger $(id -un)"
fi
