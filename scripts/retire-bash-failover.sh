#!/usr/bin/env bash
# retire-bash-failover.sh: archive the bash failover watchers and the old pull/snapshot scripts on THIS host, once Hermes decides every group
# and the watch is over (hermes #143, docs/rollout/bash-failover-retirement.md). Phase 1 only: it MOVES files into an archive directory (a rename on the same
# filesystem, nothing is deleted) and can put every one of them back.
#
#   retire-bash-failover.sh                 dry run: what would be moved, and whether it is safe to
#   retire-bash-failover.sh --apply         move it into ~/.local/share/hermes/retired-bash-failover/<UTC time>/
#   retire-bash-failover.sh --restore DIR   move everything in that archive back (refuses to overwrite)
#   retire-bash-failover.sh --self-test
#
# It never touches what Phase 2 needs: boot-guard.sh and lib-rev.sh (the @reboot boot guards, which wait for Hermes's continuous fence), the
# directories that hold the promoted markers (docker/standby/PROMOTED, docker/failover/PROMOTED-REV), LAST_SNAPSHOT (the manifest's installed_stamp
# guard), authorized_keys and the crontab. Those are edited by hand: see the runbook.
# shellcheck disable=SC2001,SC2012,SC2016  # sed over a list for indenting reads clearer; the test crontab lines hold a literal $HOME
set -euo pipefail

# What is retired, relative to ~/docker. A name also takes its .bak-* copies.
FAILOVER="watch-rev.sh watch-fwd.sh pull-rev.sh promote-rev.sh failback-rev.sh failback-fwd.sh failback-recv-fwd.sh core.sh Dockerfile.rsync rev.env mqtt.opts rev.log .stale .watch.lock .watch-fwd.lock snap"
STANDBY="pull.sh watch.sh promote.sh alert.sh cf.env pull.log .alert-pull .alert-snapshot-rev .alert-token-test .watch.lock snap"
DIRS=".standby .standby-rev"
# Scripts whose crontab line must be gone, and locks that must be free.
CRON_RE='(watch-rev|watch-fwd|pull-rev|snapshot-rev|failback-recv)\.sh|/(pull|snapshot|watch)\.sh'
KEEP="boot-guard.sh lib-rev.sh"   # said in the summary, never moved

die() { echo "retire-bash-failover: $*" >&2; exit 1; }

# candidates: every existing path to move, relative to $D, one per line.
candidates() {
  local base n f
  for n in $FAILOVER; do for f in "$D/failover/$n" "$D/failover/$n".bak-*; do [ -e "$f" ] || [ -L "$f" ] && echo "${f#"$D"/}"; done; done
  for n in $STANDBY; do for f in "$D/standby/$n" "$D/standby/$n".bak-*; do [ -e "$f" ] || [ -L "$f" ] && echo "${f#"$D"/}"; done; done
  for base in $DIRS; do [ -d "$D/$base" ] && echo "$base"; done
  return 0
}

# problems: why it is not safe now, one per line (empty: safe).
problems() {
  local ct l lock
  ct=$(crontab -l 2>/dev/null || true)
  while IFS= read -r l; do
    case "$l" in ''|\#*) continue ;; esac
    if grep -Eq "$CRON_RE" <<<"$l"; then echo "an active crontab line still runs a retired script: $l"; fi
  done <<<"$ct"
  for l in "$D/failover/PROMOTED-REV" "$D/standby/PROMOTED"; do
    [ -e "$l" ] && echo "a promoted marker exists ($l): a promotion is in progress, or one left it behind"
  done
  for lock in "$D/failover/.watch.lock" "$D/failover/.watch-fwd.lock" "$D/standby/.watch.lock"; do
    [ -e "$lock" ] || continue
    if ! flock -n "$lock" true 2>/dev/null; then echo "a watcher holds $lock: it is running"; fi
  done
  return 0
}

run() {
  local apply=0 restore=""
  case "${1:-}" in
    "") ;;
    --apply) apply=1 ;;
    --restore) restore=${2:?usage: --restore DIR} ;;
    *) die "usage: retire-bash-failover.sh [--apply | --restore DIR | --self-test]" ;;
  esac
  D=${D:-$HOME/docker}
  [ -d "$D" ] || die "$D is not a directory"

  if [ -n "$restore" ]; then
    [ -f "$restore/MOVED.txt" ] || die "$restore has no MOVED.txt: not an archive of this script"
    local rel n=0
    while IFS= read -r rel; do
      [ -n "$rel" ] || continue
      [ -e "$restore/$rel" ] || [ -L "$restore/$rel" ] || { echo "already back or missing: $rel"; continue; }
      if [ -e "$D/$rel" ] || [ -L "$D/$rel" ]; then die "$D/$rel exists: not overwriting (nothing further was restored)"; fi
      mkdir -p "$(dirname "$D/$rel")"
      mv "$restore/$rel" "$D/$rel"
      n=$((n + 1))
    done < "$restore/MOVED.txt"
    echo "restored $n item(s) from $restore"
    return 0
  fi

  local list p
  list=$(candidates)
  p=$(problems)
  if [ -z "$list" ]; then echo "nothing to retire on $(hostname): the bash failover files are already gone"; return 0; fi
  echo "would retire on $(hostname):"; sed 's/^/  /' <<<"$list"
  echo "stays (Phase 2, after Hermes's fence exists): $KEEP, the marker directories, LAST_SNAPSHOT, authorized_keys, the crontab"
  if [ -n "$p" ]; then
    echo "NOT SAFE:" >&2; sed 's/^/  /' <<<"$p" >&2
    [ "$apply" = 0 ] || die "refusing to move anything"
    return 1
  fi
  if [ "$apply" = 0 ]; then echo "dry run: --apply moves it into an archive"; return 0; fi

  local arch rel
  arch=${ARCHIVE:-$HOME/.local/share/hermes/retired-bash-failover}/$(date -u +%Y%m%dT%H%M%SZ)
  mkdir -p "$arch"; chmod 700 "$arch"
  : > "$arch/MOVED.txt"
  while IFS= read -r rel; do
    mkdir -p "$arch/$(dirname "$rel")"
    mv "$D/$rel" "$arch/$rel"
    echo "$rel" >> "$arch/MOVED.txt"
  done <<<"$list"
  echo "moved $(wc -l < "$arch/MOVED.txt") item(s) to $arch (mode 700: it holds the old tokens)"
  echo "put them back with: $0 --restore $arch"
}

self_test() {
  local t fail=0 out r
  t=$(mktemp -d); trap 'rm -rf "$t"' RETURN
  mkdir -p "$t/bin" "$t/home/docker/failover/snap" "$t/home/docker/standby/snap" "$t/home/docker/.standby/snap" "$t/home/docker/.standby-rev"
  cat > "$t/bin/crontab" <<'FAKE'
#!/usr/bin/env bash
[ "${1:-}" = -l ] && cat "$FAKE_CRON"
FAKE
  chmod +x "$t/bin/crontab"
  export PATH=$t/bin:$PATH HOME=$t/home D=$t/home/docker ARCHIVE=$t/arch FAKE_CRON=$t/cron
  cd "$t/home/docker"
  touch failover/watch-rev.sh failover/watch-rev.sh.bak-1 failover/pull-rev.sh failover/core.sh failover/rev.env failover/mqtt.opts failover/rev.log \
        failover/boot-guard.sh failover/lib-rev.sh failover/LAST_SNAPSHOT failover/snap/x standby/pull.sh standby/cf.env standby/LAST_SNAPSHOT \
        .standby/snapshot.sh .standby-rev/failback-recv.sh
  printf '%s\n' '#takeover b 2026: * * * * * x/watch-rev.sh' '@reboot sleep 25 && $HOME/docker/failover/boot-guard.sh a' > "$FAKE_CRON"
  check() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1 (got '$3', want '$2')"; fail=1; fi; }
  out=$(run 2>&1) && r=0 || r=$?;                            check "a dry run succeeds" 0 "$r"
  check "and moves nothing" 1 "$([ -e failover/watch-rev.sh ] && echo 1 || echo 0)"
  check "and names the bak copy" 1 "$(grep -c 'watch-rev.sh.bak-1' <<<"$out")"
  printf '%s\n' '* * * * * $HOME/docker/failover/watch-rev.sh' > "$FAKE_CRON"
  out=$(run --apply 2>&1) && r=0 || r=$?;                    check "an active cron line refuses --apply" 1 "$r"
  check "and nothing moved" 1 "$([ -e failover/watch-rev.sh ] && echo 1 || echo 0)"
  printf '%s\n' '#takeover b 2026: * * * * * x/watch-rev.sh' > "$FAKE_CRON"
  touch failover/PROMOTED-REV
  out=$(run --apply 2>&1) && r=0 || r=$?;                    check "a promoted marker refuses it" 1 "$r"
  rm failover/PROMOTED-REV
  out=$(run --apply 2>&1) && r=0 || r=$?;                    check "--apply succeeds when it is safe" 0 "$r"
  check "the watcher is gone" 0 "$([ -e failover/watch-rev.sh ] && echo 1 || echo 0)"
  check "and its bak copy, the secrets and the snapshot dirs" 0 "$(ls failover/watch-rev.sh.bak-1 failover/rev.env failover/mqtt.opts standby/cf.env .standby .standby-rev failover/snap 2>/dev/null | wc -l)"
  check "the boot guard, lib-rev.sh and LAST_SNAPSHOT stay" 4 "$(ls failover/boot-guard.sh failover/lib-rev.sh failover/LAST_SNAPSHOT standby/LAST_SNAPSHOT | wc -l)"
  local arch; arch=$(ls -d "$ARCHIVE"/*/)
  check "the archive is private" "drwx------" "$(stat -c '%A' "$arch")"
  out=$(run 2>&1) && r=0 || r=$?;                            check "run again: nothing left" 1 "$(grep -c 'nothing to retire' <<<"$out")"
  out=$(run --restore "$arch" 2>&1) && r=0 || r=$?;          check "--restore succeeds" 0 "$r"
  check "and puts it all back" 1 "$([ -e failover/watch-rev.sh ] && [ -e failover/rev.env ] && [ -e .standby/snapshot.sh ] && [ -e failover/snap/x ] && echo 1 || echo 0)"
  run --apply >/dev/null 2>&1; arch2=$(ls -dt "$ARCHIVE"/*/ | head -1)
  touch failover/watch-rev.sh
  out=$(run --restore "$arch2" 2>&1) && r=0 || r=$?;         check "--restore never overwrites" 1 "$r"
  if [ "$fail" = 0 ]; then echo "self-test passed"; else echo "self-test FAILED" >&2; return 1; fi
}

case "${1:-}" in
  --self-test) self_test ;;
  *) run "$@" ;;
esac
