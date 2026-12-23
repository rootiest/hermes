#!/usr/bin/env bash
# run-install.sh: runs install-on-host.sh (install-haos.sh on a Home Assistant OS host) on THIS host detached from the SSH session that started
# it, so a dropped connection cannot stop an install halfway (after the `current` swap and before its health check or roll-back). deploy.sh
# copies it into the stage with install.env.
#
#   run-install.sh start    start the install in the background unless it has run or is running; prints the status
#   run-install.sh again    start it again after it finished with a failure (a later round of the deploy)
#   run-install.sh status   done <exit status> | running | none (never started, or it died without finishing: start it again)
#   run-install.sh log      the install's output
#   run-install.sh run      the install itself, in the foreground: what start runs, and Hermes for a release approved with a passkey
#   run-install.sh check    whether the Hermes running here accepts the staged manifest.yaml, changing nothing (a manifest-only deploy asks every
#                           host before it signs): check ok <version>, then "reads releases" when it knows a release's signatures
#                           (docs/passkey-deploys.md) | check refused <version>, then why | check none (no Hermes installed)
#
# The install itself runs under a lock (one install on the host at a time) and records its output (install.log) and exit status (install.rc).
set -euo pipefail
unset CDPATH
STAGE=$(cd -- "$(dirname -- "$0")" && pwd)
# A Home Assistant OS host (docs/haos.md): this runs in its SSH add-on, and Hermes's files are in the Hermes add-on's config folder.
INSTALLER=install-on-host.sh
DEFAULT_ROOT=$HOME/.local/share/hermes
if [ "${HERMES_HAOS:-}" = 1 ] || { [ -z "${HERMES_HAOS:-}" ] && [ -d /addon_configs ] && command -v ha >/dev/null 2>&1; }; then # HERMES_HAOS=0/1 overrides
  INSTALLER=install-haos.sh
  DEFAULT_ROOT=${HAOS_HOME:-/addon_configs/local_hermes}/.local/share/hermes
fi
ROOT=${HERMES_ROOT:-$DEFAULT_ROOT}
LOCK=$ROOT/install.lock

status() {
  if [ -f "$STAGE/install.rc" ]; then
    echo "done $(cat "$STAGE/install.rc")"
  elif [ -f "$STAGE/install.pid" ] && kill -0 "$(cat "$STAGE/install.pid")" 2>/dev/null; then
    echo running
  else
    echo none
  fi
}

case ${1:-} in
  start)
    mkdir -p "$ROOT"
    if [ "$(status)" = none ]; then
      rm -f "$STAGE/install.log"
      # its own session, so the end of this SSH session sends it nothing; nohup and setsid exec, so $! is the install's pid
      nohup setsid bash "$STAGE/run-install.sh" run </dev/null >/dev/null 2>&1 &
      echo $! >"$STAGE/install.pid"
    fi
    status
    ;;
  again)
    case $(status) in
      running) ;;
      *) rm -f "$STAGE/install.rc" "$STAGE/install.pid" ;;
    esac
    exec bash "$STAGE/run-install.sh" start
    ;;
  run)
    echo $$ >"$STAGE/install.pid" # the same pid `start` wrote; an approved release (docs/passkey-deploys.md) is run directly, in a unit of its own
    set -a
    # shellcheck disable=SC1091  # written by deploy.sh
    . "$STAGE/install.env"
    set +a
    rc=0
    exec 9>"$LOCK"
    flock 9
    bash "$STAGE/$INSTALLER" >"$STAGE/install.log" 2>&1 || rc=$?
    echo "$rc" >"$STAGE/install.rc.tmp"
    mv -f "$STAGE/install.rc.tmp" "$STAGE/install.rc"
    ;;
  check)
    bin=$ROOT/current/hermes
    if [ ! -x "$bin" ]; then
      echo "check none"
      exit 0
    fi
    v=$("$bin" version 2>/dev/null | cut -d' ' -f2)
    if out=$("$bin" manifest check "$STAGE/manifest.yaml" 2>&1); then
      echo "check ok $v"
      if "$bin" release help >/dev/null 2>&1; then echo "reads releases"; fi
    else
      echo "check refused $v"
      printf '%s\n' "$out"
    fi
    ;;
  status) status ;;
  log) cat "$STAGE/install.log" 2>/dev/null || true ;;
  *)
    echo "usage: run-install.sh start|again|status|log|run|check" >&2
    exit 2
    ;;
esac
