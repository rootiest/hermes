#!/usr/bin/env bash
# retire-mqtt-failover-user.sh [--apply | --self-test]: remove the retired bash watchers' MQTT user `failover` from Hestia's Mosquitto, its ACL block, and the
# retired `failover-reply` topic's ACL lines (docs/rollout/bash-failover-retirement.md, Phase 1, step 3; docs/rollout/failover.md decision 4).
#
# Run as root on Hestia (the password and ACL files are root-only there):
#   sudo bash -s    < scripts/retire-mqtt-failover-user.sh      # dry run: what would go (the user's NAME, never a hash), nothing is changed
#   sudo bash -s -- --apply < scripts/retire-mqtt-failover-user.sh
# --apply backs each file up (`<file>.bak-<UTC time>`), removes the user with mosquitto_passwd -D, drops the ACL block `user failover` (up to the next
# `user`/`pattern` line) and any `topic` line naming failover-reply, shows the diff and sends Mosquitto SIGHUP, which re-reads the password and ACL files
# without a restart (a restart makes Zigbee blink). The `hermes-*` users, `hestia-bridge` and Home Assistant's own user are not touched.
# Undo: put the .bak files back and `systemctl kill -s HUP mosquitto`.
set -euo pipefail

USER_GONE=failover
TOPIC_GONE=failover-reply

# acl_filter: stdin -> stdout without the retired block and lines
acl_filter() {
  awk -v u="$USER_GONE" -v t="$TOPIC_GONE" '
    /^[[:space:]]*(user|pattern)[[:space:]]/ { skip = ($1 == "user" && $2 == u) }
    skip { next }
    $1 == "topic" && index($0, t) { next }
    { print }'
}

self_test() {
  local in out fail=0
  in=$(printf '%s\n' '# acl' 'user hermes-atlas' 'topic write rootiest/failover/alert' '' 'user failover' 'topic readwrite failover/#' 'topic read failover-reply' '' 'user ha' 'topic read rootiest/#' 'topic write failover-reply' 'topic write other/x' 'pattern read $SYS/#')
  out=$(acl_filter <<<"$in")
  chk() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1 (got '$3', want '$2')"; fail=1; fi; }
  chk "the retired user's block is gone" 0 "$(grep -c -E 'user failover|failover/#' <<<"$out")"
  chk "the reply topic's lines are gone everywhere" 0 "$(grep -c failover-reply <<<"$out")"
  chk "other users and their other topics stay" 3 "$(grep -c -E 'hermes-atlas|rootiest/#|other/x' <<<"$out")"
  chk "a pattern line after the block stays" 1 "$(grep -c 'pattern read' <<<"$out")"
  chk "the alert topic stays" 1 "$(grep -c 'rootiest/failover/alert' <<<"$out")"
  [ "$fail" = 0 ] && echo "self-test passed" || { echo "self-test FAILED" >&2; return 1; }
}

conf_value() { grep -rhE "^[[:space:]]*$1[[:space:]]+" /etc/mosquitto/mosquitto.conf /etc/mosquitto/conf.d/ 2>/dev/null | awk '{print $2}' | tail -1; }

main() {
  local apply=0
  case "${1:-}" in --apply) apply=1 ;; --self-test) self_test; return ;; "") ;; *) echo "usage: [--apply | --self-test]" >&2; return 2 ;; esac
  [ "$(id -u)" = 0 ] || { echo "run it as root (sudo bash -s ...)" >&2; return 1; }
  local pw acl
  pw=$(conf_value password_file); acl=$(conf_value acl_file)
  echo "password_file: ${pw:-(none)}   acl_file: ${acl:-(none)}"
  [ -n "$pw" ] && [ -f "$pw" ] || { echo "no password file found" >&2; return 1; }
  local has_user=0
  grep -q "^$USER_GONE:" "$pw" && has_user=1
  echo "user '$USER_GONE' in the password file: $([ $has_user = 1 ] && echo yes || echo no)"
  local others
  others=$(cut -d: -f1 "$pw" | grep -vx "$USER_GONE" | tr '\n' ' ')
  echo "other users that stay: $others"
  if [ -n "$acl" ] && [ -f "$acl" ]; then
    echo "--- ACL lines that would go (from $acl):"
    diff <(cat "$acl") <(acl_filter < "$acl") | grep '^<' | sed 's/^< /  /' || true
  else
    echo "no ACL file"
  fi
  [ "$apply" = 1 ] || { echo "dry run: --apply makes the change"; return 0; }
  local ts; ts=$(date -u +%Y%m%d%H%M%S)
  cp -p "$pw" "$pw.bak-$ts"
  [ $has_user = 0 ] || mosquitto_passwd -D "$pw" "$USER_GONE"
  chown --reference="$pw.bak-$ts" "$pw"; chmod --reference="$pw.bak-$ts" "$pw"
  if [ -n "$acl" ] && [ -f "$acl" ]; then
    cp -p "$acl" "$acl.bak-$ts"
    acl_filter < "$acl.bak-$ts" > "$acl.new"
    chown --reference="$acl.bak-$ts" "$acl.new"; chmod --reference="$acl.bak-$ts" "$acl.new"
    mv "$acl.new" "$acl"
  fi
  echo "backups: $pw.bak-$ts${acl:+, $acl.bak-$ts}"
  echo "users now: $(cut -d: -f1 "$pw" | tr '\n' ' ')"
  systemctl kill -s HUP mosquitto && echo "sent SIGHUP: Mosquitto re-reads the password and ACL files"
}

main "$@"
