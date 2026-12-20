#!/usr/bin/env bash
# pin-on-host.sh: pin the owner keys on this host (~/.config/hermes/owner.keys), from then on it runs and installs only a manifest they signed.
#
# Run by deploy/pin-owner-keys.sh. The directory it sits in is the stage and must hold owner.keys (the new keys, one authorized_keys line each).
# Steps: check that the manifest installed here verifies with the new keys (so the daemon will start), install them, restart Hermes and wait for /healthz.
# If it does not come back, the previous owner keys (or none) are put back and Hermes restarted again. DRY=1 checks only.
#
#   env: TAILNET (for /healthz; empty skips the check), PORT (8421), HEALTH_WAIT (40 s), DRY
#   paths (overridable for tests): HERMES_ROOT ~/.local/share/hermes, HERMES_CONFIG ~/.config/hermes, SYSTEMCTL, CURL, JOURNALCTL
#
# On a Home Assistant OS host (docs/haos.md; HERMES_HAOS=1, or found: /addon_configs and the ha CLI) it runs in the SSH add-on: the files are in the
# Hermes add-on's home (HAOS_HOME, /addon_configs/local_hermes), the add-on is restarted with `ha apps restart` (HA), and /healthz is read on
# 127.0.0.1 at HEARTBEAT_PORT.
set -euo pipefail

unset CDPATH
STAGE=$(cd -- "$(dirname -- "$0")" && pwd)
TAILNET=${TAILNET:-}
PORT=${PORT:-8421}
HAOS=0
if [ "${HERMES_HAOS:-}" = 1 ] || { [ -z "${HERMES_HAOS:-}" ] && [ -d /addon_configs ] && command -v ha >/dev/null 2>&1; }; then HAOS=1; fi
HOMEDIR=$HOME
if [ "$HAOS" = 1 ]; then
  HOMEDIR=${HAOS_HOME:-/addon_configs/local_hermes}
  TAILNET=127.0.0.1
  PORT=${HEARTBEAT_PORT:?HEARTBEAT_PORT is required on a Home Assistant OS host: its /healthz is served there}
fi
HA=${HA:-ha}
ROOT=${HERMES_ROOT:-$HOMEDIR/.local/share/hermes}
CONFIG=${HERMES_CONFIG:-$HOMEDIR/.config/hermes}
SYSTEMCTL=${SYSTEMCTL:-systemctl}
CURL=${CURL:-curl}
JOURNALCTL=${JOURNALCTL:-journalctl}
WAIT=${HEALTH_WAIT:-40}
DRY=${DRY:-0}

say() { printf '%s\n' "$*"; }
die() { printf 'pin: %s\n' "$*" >&2; exit 1; }
sctl() {
  if [ "$HAOS" = 1 ]; then "$HA" apps "$1" local_hermes >/dev/null; else "$SYSTEMCTL" --user "$@"; fi
}

HERMES=$ROOT/current/hermes
KEYS=$STAGE/owner.keys
PIN=$CONFIG/owner.keys
trap 'rm -f "$KEYS" "$STAGE/pin-on-host.sh"; rmdir -- "$STAGE" 2>/dev/null || true' EXIT   # the stage goes, whatever happens

# ---- check before touching anything --------------------------------------------------------------------------------------------
[ -x "$HERMES" ] || die "no Hermes installed at $HERMES"
[ -f "$KEYS" ] || die "no owner.keys in $STAGE"
[ -f "$CONFIG/manifest.yaml" ] || die "no manifest installed at $CONFIG/manifest.yaml"
chmod 644 "$KEYS"
# what the daemon will check when it starts: the installed manifest and its signature, with the new keys
signed=$("$HERMES" manifest verify --owner-keys "$KEYS" "$CONFIG/manifest.yaml" 2>&1) ||
  die "the installed manifest does not verify with these keys, so Hermes would not start: $signed (deploy it signed first: make deploy SIGN_KEY=...); nothing was changed"
say "pin: the installed manifest is $signed"
if cmp -s "$KEYS" "$PIN"; then
  say "pin: these owner keys are already pinned; nothing was changed"
  exit 0
fi
if [ "$DRY" = 1 ]; then
  say "pin: dry run, nothing changed"
  exit 0
fi
VERSION=$("$HERMES" version | cut -d' ' -f2)

# ---- pin, restart, check -------------------------------------------------------------------------------------------------------
had=0
if [ -f "$PIN" ]; then cp -f "$PIN" "$PIN.bak"; had=1; fi
cp -f "$KEYS" "$PIN.new" && chmod 644 "$PIN.new" && mv -f "$PIN.new" "$PIN"

restore() {
  if [ "$had" = 1 ]; then cp -f "$PIN.bak" "$PIN"; else rm -f "$PIN"; fi
  sctl restart hermes || true
  if [ "$had" = 1 ]; then say "pin: the previous owner keys are back"; else say "pin: no owner keys are pinned again"; fi
}

healthy() {
  [ -n "$TAILNET" ] || return 0
  body=$("$CURL" -fsS --max-time 3 "http://$TAILNET:$PORT/healthz" 2>/dev/null) || return 1
  case "$body" in *'"ok": true'*"\"version\": \"$VERSION\""* | *"\"version\": \"$VERSION\""*'"ok": true'*) return 0 ;; esac
  return 1
}

since=$(date '+%Y-%m-%d %H:%M:%S')
if ! sctl restart hermes; then
  say "pin: the service did not restart"
  restore
  exit 1
fi
ok=0
for _ in $(seq 1 "$WAIT"); do
  if healthy; then ok=1; break; fi
  sleep 1
done
if [ "$ok" != 1 ]; then
  say "pin: Hermes did not report healthy within ${WAIT}s"
  restore
  exit 1
fi
[ -n "$TAILNET" ] || say "pin: no TAILNET given, so the health check was skipped"
say "pin: owner keys pinned at $PIN"
# the daemon's own word for it; a journal that cannot be read is not a failure, /healthz already answered
if [ "$HAOS" = 1 ]; then
  line=$("$HA" apps logs local_hermes 2>/dev/null | grep 'the manifest is signed by' | tail -n 1 || true)
else
  line=$(grep -m1 'the manifest is signed by' < <("$JOURNALCTL" --user -u hermes --since "$since" -o cat 2>/dev/null) || true)
fi
if [ -n "$line" ]; then say "pin: hermes: $line"; else say "pin: warning: the daemon's log does not show 'the manifest is signed by' yet"; fi
