#!/usr/bin/env bash
# retire-boot-guards.sh: Phase 2 of retiring the bash failover on THIS host (hermes #143, docs/rollout/bash-failover-retirement.md): the @reboot boot guard, which
# Hermes's continuous fence replaces, and the SSH keys only it and the retired failback used. Like Phase 1 it moves files into an archive (nothing
# is deleted) and can put everything back.
#
#   retire-boot-guards.sh                 dry run: what would go, and whether it is safe to
#   retire-boot-guards.sh --apply         do it, into ~/.local/share/hermes/retired-bash-failover/<UTC time>-boot-guards/
#   retire-boot-guards.sh --restore DIR   put it all back (files, the crontab line, the authorized_keys lines; refuses to overwrite a file)
#   retire-boot-guards.sh --self-test
#
# What goes:
#   - the crontab line `@reboot ... boot-guard.sh a|b`
#   - docker/failover/boot-guard.sh and lib-rev.sh (only boot-guard.sh sources it), their .bak-* copies, and the bash era's crontab.bak-* there and
#     in docker/standby
#   - from authorized_keys, the read-only rrsync key the peer's boot guard asked through: standby-sync@racknerd-2 (on Atlas) or
#     standby-sync-rev@racknerd (on Heracles)
#   - the private keys in ~/.ssh that only the boot guard (standby-sync, standby-sync-rev) and the retired failback (failover-trigger) used
# What stays: the marker directories (Hermes sets the promoted markers), LAST_SNAPSHOT (the manifest's installed_stamp), caddy-sync and
# livesync-backup, and docker/failover/dns-backup (a resolv.conf from a DNS change, not the failover's).
#
# It refuses unless Hermes's fence is on for the group this host is the home of and the group is at home (`hermes failover fence <group>`), and no
# promoted marker exists.
# shellcheck disable=SC2001,SC2012,SC2016  # sed over a list for indenting reads clearer; the test counts files with ls; its crontab lines hold a literal $HOME
set -euo pipefail

FILES="docker/failover/boot-guard.sh docker/failover/lib-rev.sh"
GLOBS="docker/failover/boot-guard.sh.bak-* docker/failover/lib-rev.sh.bak-* docker/failover/crontab.bak-* docker/standby/crontab.bak-*"
SSHKEYS=".ssh/standby-sync .ssh/standby-sync.pub .ssh/standby-sync-rev .ssh/standby-sync-rev.pub .ssh/failover-trigger .ssh/failover-trigger.pub"
KEY_RE='standby-sync(-rev)?@racknerd(-2)?$'   # the authorized_keys comments that go
CRON_RE='boot-guard\.sh'

die() { echo "retire-boot-guards: $*" >&2; exit 1; }

candidates() {
  local f
  for f in $FILES $SSHKEYS; do [ -e "$H/$f" ] && echo "$f"; done
  # shellcheck disable=SC2086  # the globs are meant to expand
  for f in $(cd "$H" && ls -d $GLOBS 2>/dev/null); do echo "$f"; done
  return 0
}

cron_lines() { crontab -l 2>/dev/null | grep -E "$CRON_RE" | grep -Ev '^[[:space:]]*#' || true; }
key_lines() { [ -f "$H/.ssh/authorized_keys" ] && grep -E "$KEY_RE" "$H/.ssh/authorized_keys" || true; }

# the group this host's boot guard guards: the argument of its cron line
guard_group() { cron_lines | grep -oE 'boot-guard\.sh [a-z0-9]+' | head -1 | awk '{print $2}'; }

problems() {
  local g out
  for f in "$H/docker/failover/PROMOTED-REV" "$H/docker/standby/PROMOTED"; do
    [ -e "$f" ] && echo "a promoted marker exists ($f): a promotion is in progress, or one left it behind"
  done
  g=$(guard_group)
  [ -n "$g" ] || return 0   # no guard line any more: only files are left, nothing guards anything
  if ! out=$("$HERMES" failover fence "$g" 2>&1); then
    echo "hermes failover fence $g did not answer: $(head -1 <<<"$out")"; return 0
  fi
  grep -q "fence on" <<<"$(head -1 <<<"$out")" || echo "Hermes's fence for group $g is not on: $(head -1 <<<"$out")"
  grep -q "the group is at home" <<<"$out" || echo "group $g is not at home: $(grep decision <<<"$out")"
  return 0
}

run() {
  local apply=0 restore=""
  case "${1:-}" in
    "") ;;
    --apply) apply=1 ;;
    --restore) restore=${2:?usage: --restore DIR} ;;
    *) die "usage: retire-boot-guards.sh [--apply | --restore DIR | --self-test]" ;;
  esac
  H=${H:-$HOME}
  HERMES=${HERMES:-$H/.local/share/hermes/current/hermes}

  if [ -n "$restore" ]; then
    [ -f "$restore/MOVED.txt" ] || die "$restore has no MOVED.txt: not an archive of this script"
    local rel n=0 l
    while IFS= read -r rel; do
      [ -n "$rel" ] || continue
      [ -e "$restore/$rel" ] || { echo "already back or missing: $rel"; continue; }
      [ -e "$H/$rel" ] && die "$H/$rel exists: not overwriting (nothing further was restored)"
      mkdir -p "$(dirname "$H/$rel")"; mv "$restore/$rel" "$H/$rel"; n=$((n + 1))
    done < "$restore/MOVED.txt"
    if [ -s "$restore/KEYS.removed" ]; then
      while IFS= read -r l; do grep -qxF "$l" "$H/.ssh/authorized_keys" || echo "$l" >> "$H/.ssh/authorized_keys"; done < "$restore/KEYS.removed"
    fi
    if [ -s "$restore/CRON.removed" ]; then
      local ct; ct=$(crontab -l 2>/dev/null || true)
      while IFS= read -r l; do grep -qxF "$l" <<<"$ct" || ct=$(printf '%s\n%s' "$l" "$ct"); done < "$restore/CRON.removed"
      printf '%s\n' "$ct" | crontab -
    fi
    echo "restored $n file(s), the authorized_keys line(s) and the crontab line(s) from $restore"
    return 0
  fi

  local list cron keys p
  list=$(candidates); cron=$(cron_lines); keys=$(key_lines); p=$(problems)
  if [ -z "$list$cron$keys" ]; then echo "nothing to retire on $(hostname): the boot guard is already gone"; return 0; fi
  echo "would retire on $(hostname):"
  [ -z "$cron" ] || sed 's/^/  crontab: /' <<<"$cron"
  [ -z "$keys" ] || sed -E 's/^.* (ssh-[a-z0-9]+) [A-Za-z0-9+\/=]+ (.*)$/  authorized_keys: \1 <key> \2/' <<<"$keys"
  [ -z "$list" ] || sed 's/^/  file: /' <<<"$list"
  echo "stays: the marker directories, LAST_SNAPSHOT, caddy-sync, livesync-backup, docker/failover/dns-backup"
  if [ -n "$p" ]; then
    echo "NOT SAFE:" >&2; sed 's/^/  /' <<<"$p" >&2
    [ "$apply" = 0 ] || die "refusing to change anything"
    return 1
  fi
  if [ "$apply" = 0 ]; then echo "dry run: --apply does it, into an archive"; return 0; fi

  local arch rel
  arch=${ARCHIVE:-$H/.local/share/hermes/retired-bash-failover}/$(date -u +%Y%m%dT%H%M%SZ)-boot-guards
  mkdir -p "$arch"; chmod 700 "$arch"
  : > "$arch/MOVED.txt"
  if [ -n "$cron" ]; then
    crontab -l > "$arch/crontab.before"
    printf '%s\n' "$cron" > "$arch/CRON.removed"
    # read whole before installing: the new crontab is made from the saved one, never from a pipe into crontab itself
    grep -vxF -f "$arch/CRON.removed" "$arch/crontab.before" | crontab -
  fi
  if [ -n "$keys" ]; then
    cp -p "$H/.ssh/authorized_keys" "$arch/authorized_keys.before"
    printf '%s\n' "$keys" > "$arch/KEYS.removed"
    grep -vxF -f "$arch/KEYS.removed" "$arch/authorized_keys.before" > "$H/.ssh/authorized_keys.new" || true
    chmod 600 "$H/.ssh/authorized_keys.new"; mv "$H/.ssh/authorized_keys.new" "$H/.ssh/authorized_keys"
  fi
  while IFS= read -r rel; do
    [ -n "$rel" ] || continue
    mkdir -p "$arch/$(dirname "$rel")"; mv "$H/$rel" "$arch/$rel"; echo "$rel" >> "$arch/MOVED.txt"
  done <<<"$list"
  echo "retired: $(wc -l < "$arch/MOVED.txt") file(s), $( [ -n "$cron" ] && wc -l < "$arch/CRON.removed" || echo 0) crontab line(s), $( [ -n "$keys" ] && wc -l < "$arch/KEYS.removed" || echo 0) authorized_keys line(s), into $arch (mode 700)"
  echo "put them back with: retire-boot-guards.sh --restore $arch   (ssh <host> 'env bash -s -- --restore DIR' < scripts/retire-boot-guards.sh)"
}

self_test() {
  local t fail=0 out r
  t=$(mktemp -d)
  mkdir -p "$t/bin" "$t/h/docker/failover/dns-backup" "$t/h/docker/standby" "$t/h/.ssh"
  cat > "$t/bin/crontab" <<'FAKE'
#!/usr/bin/env bash
if [ "${1:-}" = -l ]; then cat "$FAKE_CRON"; elif [ "${1:-}" = - ]; then cat > "$FAKE_CRON.new" && mv "$FAKE_CRON.new" "$FAKE_CRON"; fi
FAKE
  cat > "$t/bin/hermes" <<'FAKE'
#!/usr/bin/env bash
echo "group $3: home atlas, backup heracles, fence ${FAKE_FENCE:-on}"; echo "decision: ${FAKE_DECISION:-nothing to stop (the group is at home)}"
FAKE
  chmod +x "$t/bin/crontab" "$t/bin/hermes"
  export PATH=$t/bin:$PATH H=$t/h HERMES=$t/bin/hermes ARCHIVE=$t/arch FAKE_CRON=$t/cron
  cd "$t/h"
  touch docker/failover/boot-guard.sh docker/failover/lib-rev.sh docker/failover/lib-rev.sh.bak-1 docker/failover/crontab.bak-1 docker/standby/crontab.bak-2 \
        docker/failover/LAST_SNAPSHOT docker/failover/dns-backup/resolv.conf .ssh/standby-sync-rev .ssh/standby-sync-rev.pub .ssh/failover-trigger .ssh/caddy-sync
  printf '%s\n' '@reboot sleep 25 && $HOME/docker/failover/boot-guard.sh a >/dev/null 2>&1' '*/5 * * * * $HOME/bin/caddy-sync' > "$FAKE_CRON"
  printf '%s\n' 'from="1",command="rrsync -ro /x",restrict ssh-ed25519 AAAA caddy-sync@racknerd-2' 'from="1",command="rrsync -ro /x",restrict ssh-ed25519 BBBB standby-sync@racknerd-2' \
    'ssh-ed25519 CCCC livesync-backup@hestia' > .ssh/authorized_keys
  chmod 600 .ssh/authorized_keys
  check() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1 (got '$3', want '$2')"; fail=1; fi; }
  out=$(run 2>&1) && r=0 || r=$?;                         check "a dry run succeeds" 0 "$r"
  check "and names the line, the key and the files" "1 1 1" "$(grep -c 'crontab: @reboot' <<<"$out") $(grep -c 'authorized_keys: ssh-ed25519 <key> standby-sync@racknerd-2' <<<"$out") $(grep -c 'file: .ssh/standby-sync-rev$' <<<"$out")"
  check "a dry run never prints a key" 0 "$(grep -c 'BBBB' <<<"$out")"
  check "and changes nothing" 1 "$([ -e docker/failover/boot-guard.sh ] && grep -q boot-guard "$FAKE_CRON" && echo 1 || echo 0)"
  out=$(FAKE_FENCE=dry-run run --apply 2>&1) && r=0 || r=$?; check "a fence that is not on refuses --apply" 1 "$r"
  out=$(FAKE_DECISION="stop gitea" run --apply 2>&1) && r=0 || r=$?; check "a group not at home refuses it" 1 "$r"
  touch docker/standby/PROMOTED
  out=$(run --apply 2>&1) && r=0 || r=$?;                 check "a promoted marker refuses it" 1 "$r"
  rm docker/standby/PROMOTED
  check "nothing changed while refused" 1 "$([ -e docker/failover/boot-guard.sh ] && grep -q boot-guard "$FAKE_CRON" && grep -q standby-sync .ssh/authorized_keys && echo 1 || echo 0)"
  out=$(run --apply 2>&1) && r=0 || r=$?;                 check "--apply succeeds when it is safe" 0 "$r"
  check "the guard line is gone, the other cron line stays" "0 1" "$(grep -c boot-guard "$FAKE_CRON") $(grep -c caddy-sync "$FAKE_CRON")"
  check "the standby-sync key is gone, caddy-sync and livesync stay" "0 2" "$(grep -c standby-sync .ssh/authorized_keys) $(grep -cE 'caddy-sync|livesync' .ssh/authorized_keys)"
  check "authorized_keys stays mode 600" "600" "$(stat -c %a .ssh/authorized_keys)"
  check "the scripts, baks and private keys are gone" 0 "$(ls docker/failover/boot-guard.sh docker/failover/lib-rev.sh docker/failover/lib-rev.sh.bak-1 docker/failover/crontab.bak-1 docker/standby/crontab.bak-2 .ssh/standby-sync-rev .ssh/failover-trigger 2>/dev/null | wc -l)"
  check "LAST_SNAPSHOT, dns-backup and caddy-sync's key stay" 3 "$(ls -d docker/failover/LAST_SNAPSHOT docker/failover/dns-backup .ssh/caddy-sync | wc -l)"
  local arch; arch=$(ls -d "$ARCHIVE"/*/)
  check "the archive is private" "drwx------" "$(stat -c '%A' "$arch")"
  out=$(run 2>&1) && r=0 || r=$?;                         check "run again: nothing left" 1 "$(grep -c 'already gone' <<<"$out")"
  out=$(run --restore "$arch" 2>&1) && r=0 || r=$?;       check "--restore succeeds" 0 "$r"
  check "and puts back the files, the line and the key" "1 1 1" "$([ -e docker/failover/boot-guard.sh ] && [ -e .ssh/standby-sync-rev ] && echo 1 || echo 0) $(grep -c boot-guard "$FAKE_CRON") $(grep -c standby-sync .ssh/authorized_keys)"
  run --restore "$arch" >/dev/null 2>&1
  check "restoring twice adds nothing twice" "1 1" "$(grep -c boot-guard "$FAKE_CRON") $(grep -c standby-sync .ssh/authorized_keys)"
  rm -rf "$t"
  if [ "$fail" = 0 ]; then echo "self-test passed"; else echo "self-test FAILED" >&2; return 1; fi
}

case "${1:-}" in
  --self-test) self_test ;;
  *) run "$@" ;;
esac
