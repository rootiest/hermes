#!/usr/bin/env bash
# notify-secrets.sh [--check] [--force]
#
# Makes this host's notification secrets file (docs/notify.md) from the credential files the bash scripts already use, so no secret is typed, pasted or
# sent anywhere: the ntfy token comes from docker/ntfy.env (NTFY_TOKEN) and the MQTT broker password from docker/failover/mqtt.opts (the -P option).
# Only the NAMES of what it found and wrote are printed, never a value.
#
#   --check   say what could be read and what exists, write nothing
#   --force   replace an existing secrets file (it is never replaced otherwise)
#
# Environment: NOTIFY_SECRETS (default ~/.config/hermes/notify-secrets.yaml), NTFY_ENV (default ~/docker/ntfy.env), MQTT_OPTS (default
# ~/docker/failover/mqtt.opts). The file is written mode 0600 by a rename, so a reader never sees half of it.
set -eu
umask 077

out=${NOTIFY_SECRETS:-$HOME/.config/hermes/notify-secrets.yaml}
ntfy_env=${NTFY_ENV:-$HOME/docker/ntfy.env}
mqtt_opts=${MQTT_OPTS:-$HOME/docker/failover/mqtt.opts}
check=0 force=0
for a in "$@"; do
  case $a in
    --check) check=1 ;;
    --force) force=1 ;;
    -h | --help) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "notify-secrets: unknown option $a" >&2; exit 2 ;;
  esac
done

# the value after KEY= in an env file: one pair of quotes and a trailing carriage return are dropped
env_value() { sed -n "s/^[[:space:]]*\(export[[:space:]]\{1,\}\)\{0,1\}$2=//p" "$1" | head -n1 | tr -d '\r' | sed "s/^\(['\"]\)\(.*\)\1\$/\2/"; }
# the argument of -P in an mosquitto options file (one option and its argument per line, or on one line)
mqtt_password() { tr '\n' ' ' <"$1" | sed -n 's/.*[[:space:]]-P[[:space:]]\{1,\}\([^[:space:]]\{1,\}\).*/\1/p; s/^-P[[:space:]]\{1,\}\([^[:space:]]\{1,\}\).*/\1/p' | head -n1; }
# a YAML single-quoted scalar
quote() { printf "'%s'" "$(printf %s "$1" | sed "s/'/''/g")"; }

ntfy_token=
if [ -r "$ntfy_env" ]; then ntfy_token=$(env_value "$ntfy_env" NTFY_TOKEN); fi
mqtt_pass=
if [ -r "$mqtt_opts" ]; then mqtt_pass=$(mqtt_password "$mqtt_opts"); fi

say() { printf '%s %s\n' "$1" "$2"; }
if [ -n "$ntfy_token" ]; then say "found" "ntfy-token (in $ntfy_env)"; else say "missing" "ntfy-token ($ntfy_env has no NTFY_TOKEN)"; fi
if [ -n "$mqtt_pass" ]; then say "found" "mqtt-password (in $mqtt_opts)"; else say "missing" "mqtt-password ($mqtt_opts has no -P)"; fi
if [ -e "$out" ]; then say "exists" "$out"; else say "absent" "$out"; fi
[ "$check" = 1 ] && exit 0

if [ -z "$ntfy_token" ] && [ -z "$mqtt_pass" ]; then
  echo "notify-secrets: nothing to write: this host has neither credential file" >&2
  exit 1
fi
if [ -e "$out" ] && [ "$force" != 1 ]; then
  echo "notify-secrets: $out exists; --force replaces it" >&2
  exit 1
fi
mkdir -p "$(dirname "$out")"
tmp=$(mktemp "$out.XXXXXX")
trap 'rm -f "$tmp"' EXIT
{
  echo "# made by hermes deploy/notify-secrets.sh from the credential files of the bash scripts; mode 0600, never in git"
  echo "notifiers:"
  [ -n "$ntfy_token" ] && echo "  ntfy-token: $(quote "$ntfy_token")"
  [ -n "$mqtt_pass" ] && echo "  mqtt-password: $(quote "$mqtt_pass")"
} >"$tmp"
chmod 600 "$tmp"
mv -f "$tmp" "$out"
trap - EXIT
say "wrote" "$out (mode $(stat -c %a "$out"))"
