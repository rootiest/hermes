#!/usr/bin/env bash
# install-haos.sh: installs a staged Hermes release on a Home Assistant OS host, as the Hermes add-on (docs/haos.md). run-install.sh runs it in place of
# install-on-host.sh when install.env says PLATFORM=haos. It runs inside the SSH add-on, as root, where /addons, /addon_configs and the `ha` CLI are.
#
# The stage must hold:  hermes (the binary, for this host's architecture)  config.yaml  Dockerfile  [manifest.yaml [manifest.yaml.sig]]
# Environment:  VERSION  SHA256  HEARTBEAT_PORT (the pages and /healthz the check reads)  [MANIFEST_ONLY=1] (only the manifest pair, as install-on-host.sh)
#
# Steps: verify the binary and the manifest (the owner's signature too, when the add-on's home pins owner keys), put the manifest pair in the add-on's
# home, put the binary, Dockerfile and config.yaml (with the version and port filled in) in /addons/hermes, then have the Supervisor install, update or
# restart the add-on and wait for /healthz on the heartbeat port to report the version and manifest. If that fails it puts back what was there and exits 1.
# Layout:
#   /addons/hermes/{hermes,Dockerfile,config.yaml}   the local add-on the Supervisor builds (the one before kept in <home>/.local/share/hermes/addon.prev)
#   /addon_configs/local_hermes                       the add-on's home (its /config): .config/hermes/{manifest.yaml,.sig,owner.keys,...}, .local/share/hermes
#   <home>/bin/hermes, linked from /usr/local/bin     the hermes command for the SSH add-on's shell
#   <home>/.local/share/hermes/current/hermes         a copy of the release, for a manifest-only deploy's check
set -euo pipefail
unset CDPATH
STAGE=$(cd -- "$(dirname -- "$0")" && pwd)
MANIFEST_ONLY=${MANIFEST_ONLY:-0}
HEARTBEAT_PORT=${HEARTBEAT_PORT:?HEARTBEAT_PORT is required: a haos host serves its /healthz there}
SLUG=${HAOS_SLUG:-local_hermes}
ADDON=${HAOS_ADDON_DIR:-/addons/hermes}
HOMEDIR=${HAOS_HOME:-/addon_configs/$SLUG}
BIN_DIR=${HAOS_BIN_DIR:-/usr/local/bin}
CONFIG=$HOMEDIR/.config/hermes
ROOT=$HOMEDIR/.local/share/hermes
# the add-on folder being built and the one before it: outside /addons, where the Supervisor would take any folder for an add-on
NEW_ADDON=$ROOT/addon.new
PREV_ADDON=$ROOT/addon.prev
KEEP=${KEEP_RELEASES:-3}
HA=${HA:-ha}
CURL=${CURL:-curl}
HA_ENTITY=${HA_ENTITY:-update.hermes_update} # the add-on's update in Home Assistant
WAIT=${HEALTH_WAIT:-300} # a first build on a Raspberry Pi pulls its base image

say() { printf '%s\n' "$*"; }
die() { printf 'install: %s\n' "$*" >&2; exit 1; }
# installed_version: the add-on's installed version, empty when it is not installed
installed_version() { "$HA" apps info "$SLUG" --raw-json 2>/dev/null | jq -r '.data.version // empty' 2>/dev/null || true; }
# refresh_ha: have Home Assistant look at the add-on's version again. It looks every 15 minutes by itself, and until then offers an update that is done.
# Only a convenience: whatever becomes of it, the install stands. (The token goes in on stdin, so that it is on no command line.)
refresh_ha() {
  [ -n "${SUPERVISOR_TOKEN:-}" ] || return 0
  printf 'header = "Authorization: Bearer %s"\n' "$SUPERVISOR_TOKEN" |
    "$CURL" -fsS --max-time 30 -K - -H 'Content-Type: application/json' -d "{\"entity_id\": \"$HA_ENTITY\"}" \
      http://supervisor/core/api/services/homeassistant/update_entity >/dev/null 2>&1 ||
    say "install: Home Assistant was not told, and may offer the update for up to 15 minutes more"
}
addon_state() { "$HA" apps info "$SLUG" --raw-json 2>/dev/null | jq -r '.data.state // empty' 2>/dev/null || true; }

# link_command: make hermes a command in the SSH add-on, with the add-on's home as HOME. The script is in that home, which stays; the link is in the SSH
# add-on's own container, which does not, so that add-on's init_commands makes it again (docs/haos.md).
link_command() {
  local cli=$HOMEDIR/bin/hermes link=$BIN_DIR/hermes
  mkdir -p "$HOMEDIR/bin" "$BIN_DIR" || return 1
  # shellcheck disable=SC2016 # expanded when the command runs
  printf '#!/bin/sh\n# written by install-haos.sh (hermes docs/haos.md)\nHOME="%s" exec "%s/hermes" "$@"\n' "$HOMEDIR" "$ADDON" >"$cli.new" || return 1
  chmod 755 "$cli.new" && mv -f "$cli.new" "$cli" || return 1
  if [ -e "$link" ] && [ ! -L "$link" ]; then
    say "install: $link is not a link of this installer's and is left alone; the command is $cli"
    return 0
  fi
  ln -sfn "$cli" "$link"
}

# ---- verify before touching anything ------------------------------------------------------------------------------------------
if [ "$MANIFEST_ONLY" = 1 ]; then
  BIN=$ROOT/current/hermes
  [ -x "$BIN" ] || die "Hermes is not installed here ($ROOT/current), so there is nothing to give a manifest to: deploy Hermes (make deploy); nothing was changed"
  [ -f "$STAGE/manifest.yaml" ] || die "no manifest in $STAGE"
  VERSION=$("$BIN" version | cut -d' ' -f2)
  if ! err=$("$BIN" manifest check "$STAGE/manifest.yaml" 2>&1 >/dev/null); then
    printf '%s\n' "$err" | sed 's/^/install:   /' >&2
    die "hermes $VERSION, which runs here, refuses the manifest (a newer Hermes may be needed: deploy Hermes with it, make deploy); nothing was changed"
  fi
else
  VERSION=${VERSION:?VERSION is required}
  SHA256=${SHA256:?SHA256 is required}
  BIN=$STAGE/hermes
  for f in hermes config.yaml Dockerfile; do [ -f "$STAGE/$f" ] || die "no $f in $STAGE"; done
  got=$(sha256sum "$STAGE/hermes" | cut -d' ' -f1)
  [ "$got" = "$SHA256" ] || die "checksum mismatch (got $got, expected $SHA256); nothing was changed"
  chmod 755 "$STAGE/hermes"
  [ "$("$STAGE/hermes" version)" = "hermes $VERSION" ] || die "the binary reports a different version than $VERSION (built for another architecture?); nothing was changed"
fi
if [ -f "$STAGE/manifest.yaml" ]; then
  "$BIN" manifest check "$STAGE/manifest.yaml" >/dev/null || die "the manifest is not valid; nothing was changed"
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
command -v jq >/dev/null || die "jq is needed to read the Supervisor's answers; nothing was changed"
"$HA" apps info "$SLUG" --raw-json >/dev/null 2>&1 || "$HA" store reload >/dev/null 2>&1 || die "the Supervisor does not answer (ha store reload); nothing was changed"

# ---- install ------------------------------------------------------------------------------------------------------------------
mkdir -p "$CONFIG" "$ROOT" "$(dirname -- "$ADDON")"
had_version=$(installed_version)
prev_sum=""
[ -f "$CONFIG/manifest.yaml" ] && prev_sum=$(sha256sum "$CONFIG/manifest.yaml" | cut -c1-12)

same_file() { if [ -e "$1" ] || [ -e "$2" ]; then cmp -s "$1" "$2" 2>/dev/null; fi; }
had_manifest=0
manifest_changed=0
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
    cp -f "$STAGE/manifest.yaml" "$CONFIG/manifest.yaml.new" && mv -f "$CONFIG/manifest.yaml.new" "$CONFIG/manifest.yaml"
    if [ -f "$STAGE/manifest.yaml.sig" ]; then
      cp -f "$STAGE/manifest.yaml.sig" "$CONFIG/manifest.yaml.sig.new" && mv -f "$CONFIG/manifest.yaml.sig.new" "$CONFIG/manifest.yaml.sig"
    else
      rm -f "$CONFIG/manifest.yaml.sig"
    fi
  fi
fi
want_manifest=""
[ -f "$CONFIG/manifest.yaml" ] && want_manifest=$(sha256sum "$CONFIG/manifest.yaml" | cut -c1-12)

addon_changed=0
if [ "$MANIFEST_ONLY" != 1 ]; then
  new=$NEW_ADDON
  rm -rf "$new" && mkdir -p "$new"
  cp -f "$STAGE/hermes" "$STAGE/Dockerfile" "$new/"
  sed -e "s/@VERSION@/$VERSION/" -e "s/@PORT@/$HEARTBEAT_PORT/" "$STAGE/config.yaml" >"$new/config.yaml"
  # what Home Assistant shows with the update; from the binary, so it is signed with it
  "$STAGE/hermes" release changelog >"$new/CHANGELOG.md" 2>/dev/null || true
  [ -s "$new/CHANGELOG.md" ] || rm -f "$new/CHANGELOG.md"
  if ! { [ -d "$ADDON" ] && diff -rq "$new" "$ADDON" >/dev/null 2>&1; }; then
    addon_changed=1
    rm -rf "$PREV_ADDON"
    [ -d "$ADDON" ] && mv "$ADDON" "$PREV_ADDON"
    mv "$new" "$ADDON"
  else
    rm -rf "$new"
  fi
  mkdir -p "$ROOT/releases/$VERSION"
  cp -f "$STAGE/hermes" "$ROOT/releases/$VERSION/hermes.new" && mv -f "$ROOT/releases/$VERSION/hermes.new" "$ROOT/releases/$VERSION/hermes"
  prev_rel=""
  [ -L "$ROOT/current" ] && prev_rel=$(readlink "$ROOT/current")
  ln -sfn "releases/$VERSION" "$ROOT/current.new" && mv -T "$ROOT/current.new" "$ROOT/current"
fi

# supervise: bring the add-on to what /addons/hermes holds: install it, update it to a new version, or restart it on the same one
supervise() {
  local have
  "$HA" store reload >/dev/null
  have=$(installed_version)
  if [ -z "$have" ]; then
    say "install: installing the add-on $SLUG (the Supervisor builds it)"
    "$HA" apps install "$SLUG" >/dev/null || return 1
  elif [ "$have" != "$(sed -n 's/^version: "\(.*\)"$/\1/p' "$ADDON/config.yaml")" ]; then
    say "install: updating the add-on $SLUG from $have (the Supervisor rebuilds it)"
    "$HA" apps update "$SLUG" >/dev/null || return 1
  elif [ "$(addon_state)" = started ]; then
    "$HA" apps restart "$SLUG" >/dev/null || return 1
  fi
  [ "$(addon_state)" = started ] || "$HA" apps start "$SLUG" >/dev/null || return 1
}

in_use=""
healthy() {
  local body
  body=$("$CURL" -fsS --max-time 3 "http://127.0.0.1:$HEARTBEAT_PORT/healthz" 2>/dev/null) || return 1
  case "$body" in *'"ok": true'*) ;; *) return 1 ;; esac
  case "$body" in *"\"version\": \"$VERSION\""*) ;; *) return 1 ;; esac
  in_use=$(printf '%s\n' "$body" | sed -n 's/.*"manifest": *"\([0-9a-f]*\)".*/\1/p' | head -1)
  [ -z "$want_manifest" ] || [ "$in_use" = "$want_manifest" ]
}

rollback() {
  say "install: rolling back"
  if [ "$manifest_changed" = 1 ] && [ "$had_manifest" = 1 ] && [ -f "$CONFIG/manifest.yaml.bak" ]; then
    cp -f "$CONFIG/manifest.yaml.bak" "$CONFIG/manifest.yaml"
    if [ -f "$CONFIG/manifest.yaml.sig.bak" ]; then cp -f "$CONFIG/manifest.yaml.sig.bak" "$CONFIG/manifest.yaml.sig"; else rm -f "$CONFIG/manifest.yaml.sig"; fi
  fi
  if [ "$addon_changed" = 1 ] && [ -d "$PREV_ADDON" ]; then
    rm -rf "$ADDON" && mv "$PREV_ADDON" "$ADDON"
    [ -z "${prev_rel:-}" ] || { ln -sfn "$prev_rel" "$ROOT/current.new" && mv -T "$ROOT/current.new" "$ROOT/current"; }
  fi
  if [ -z "$had_version" ]; then
    "$HA" apps stop "$SLUG" >/dev/null 2>&1 || true
    say "install: first install failed; the add-on is stopped"
    return
  fi
  supervise || say "install: the Supervisor did not take the previous add-on back either: look at ha apps logs $SLUG"
  [ "$addon_changed" = 0 ] || refresh_ha
  say "install: back on hermes $had_version, manifest ${prev_sum:-none}"
}

if [ "$MANIFEST_ONLY" = 1 ] && [ "$manifest_changed" = 0 ] && healthy; then
  say "install: manifest $want_manifest is in place (unchanged) and hermes $VERSION runs it; nothing to do, not restarted"
  say "install: hermes $VERSION reports manifest $in_use in use"
  exit 0
fi
if ! supervise; then
  say "install: the Supervisor refused the add-on (ha apps logs $SLUG, and the Supervisor's log, say why)"
  rollback
  exit 1
fi
for ((i = 0; i < WAIT; i += 3)); do
  healthy && break
  sleep 3
done
if ! healthy; then
  say "install: hermes $VERSION did not report healthy on 127.0.0.1:$HEARTBEAT_PORT/healthz with manifest ${want_manifest:-?} within ${WAIT}s"
  "$HA" apps logs "$SLUG" 2>/dev/null | tail -n 15 | sed 's/^/install:   /' || true
  rollback
  exit 1
fi
[ "$addon_changed" = 0 ] || refresh_ha
rm -rf "$PREV_ADDON"
# keep the newest releases, and always the one in use
cur=$(basename -- "$(readlink "$ROOT/current" 2>/dev/null || true)")
n=0
# ls, not find -printf: the SSH add-on's find is busybox's. Release names are versions, plain words.
# shellcheck disable=SC2012
while read -r r; do
  n=$((n + 1))
  [ "$n" -le "$KEEP" ] || [ "$r" = "$cur" ] || rm -rf "${ROOT:?}/releases/$r"
done < <(ls -1t "$ROOT/releases")
rm -f "$STAGE/hermes" "$STAGE/manifest.yaml" "$STAGE/manifest.yaml.sig"
link_command || say "install: the hermes command could not be put in $BIN_DIR; Hermes runs all the same"
say "install: hermes $VERSION runs as the add-on $SLUG (was ${had_version:-not installed})"
say "install: hermes $VERSION reports manifest $in_use in use"
