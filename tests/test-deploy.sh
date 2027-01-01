#!/usr/bin/env bash
# Tests deploy/install-on-host.sh in a sandbox: stub systemctl, curl and loginctl, a real hermes binary built with different versions.
set -eu
export HERMES_COMMIT_SIGNERS=/nonexistent # the commits of the made-up repositories are not signed (test-verify-commits.sh)
unset CDPATH   # a login environment that sets it (Atlas does) makes a bare cd print the directory
cd -- "$(dirname -- "$0")/.." || exit 1
REPO=$PWD
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
export HERMES_LOCAL_BIN=$T/workstation/hermes # deploy.sh installs the release here: never the real ~/.local/bin/hermes
export HERMES_LOCAL_MANIFEST=$T/workstation/config/manifest.yaml # and the manifest here: never the real ~/.config/hermes/manifest.yaml
export HERMES_RELEASE_KEY=$T/no-release.key   # and signs with this workstation's release key only where a test makes one
fail=0
ok() { printf 'ok   %s\n' "$1"; }
bad() { printf 'FAIL %s\n' "$1" >&2; fail=1; }
check() { # description, command...
  local d=$1; shift
  if "$@"; then ok "$d"; else bad "$d"; fi
}

# Real binaries of three versions (the installer runs `hermes version` and `hermes manifest check` on them).
for v in t1 t2 t3 t4 t5 t6; do
  go build -o "$T/hermes-$v" -ldflags "-X main.version=$v" ./cmd/hermes
done

cat > "$T/good.yaml" <<'EOF'
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness}
EOF
cat > "$T/bad.yaml" <<'EOF'
version: 1
hosts: {}
EOF

# Stubs. systemctl logs its arguments; curl answers /healthz from the file $T/health (a version, or "down"); loginctl answers $T/linger.
mkdir -p "$T/bin"
cat > "$T/bin/systemctl" <<EOF
#!/bin/sh
echo "\$*" >> "$T/systemctl.log"
[ -f "$T/restart-fails" ] && [ "\$2" = restart ] && exit 1
exit 0
EOF
cat > "$T/bin/curl" <<EOF
#!/bin/sh
# The heartbeat pages (port 8098) answer unless $T/pages says down; anything else is /healthz.
case "\$*" in *:8098/*) [ "\$(cat "$T/pages" 2>/dev/null)" = down ] && exit 22; exit 0 ;; esac
v=\$(cat "$T/health")
[ "\$v" = down ] && exit 7
# $T/health-manifest: the manifest the daemon reports in use (auto: the installed one, as a restarted daemon would); absent: none (an older Hermes)
m=\$(cat "$T/health-manifest" 2>/dev/null)
[ "\$m" = auto ] && m=\$(sha256sum "$T/config/manifest.yaml" | cut -c1-12)
if [ -n "\$m" ]; then printf '{\n  "ok": true,\n  "version": "%s",\n  "manifest": "%s"\n}\n' "\$v" "\$m"; exit 0; fi
printf '{\n  "ok": true,\n  "version": "%s"\n}\n' "\$v"
EOF
cat > "$T/bin/loginctl" <<EOF
#!/bin/sh
cat "$T/linger"
EOF
chmod +x "$T/bin/"*

# older_hermes FILE REAL [VERSION]: a Hermes from before signed releases: it knows no `release` command and cannot read a release's signature
older_hermes() {
  cat > "$1" <<EOF
#!/bin/sh
case "\$1" in release) exit 2 ;; version) [ -z "${3:-}" ] || { echo "hermes ${3:-}"; exit 0; } ;; esac
for a; do for f in "\$a" "\$a.sig"; do
  if [ -f "\$f" ] && grep -qx hermes-release-v1 "\$f"; then echo "\$f: not a Hermes manifest signature" >&2; exit 1; fi
done; done
exec "$2" "\$@"
EOF
  chmod +x "$1"
}

# install VERSION [manifest] [sha-override]: stage a release and run the installer; echoes its output, returns its status.
install_release() {
  local v=$1 mf=${2:-$T/good.yaml} sha=${3:-}
  local stage=${STAGE_DIR:-$T/stage-$v-$RANDOM}
  mkdir -p "$stage"
  cp "$T/hermes-$v" "$stage/hermes"
  cp "$REPO/deploy/hermes.service" "$REPO/deploy/hermes-job" "$REPO/deploy/install-on-host.sh" "$stage/"
  [ -n "$mf" ] && cp "$mf" "$stage/manifest.yaml"
  HERMES_ROOT="$T/root" HERMES_CONFIG="$T/config" SYSTEMD_DIR="$T/units" SYSTEMCTL="$T/bin/systemctl" CURL="$T/bin/curl" LOGINCTL="$T/bin/loginctl" \
    HERMES_BINDIR="$T/localbin" \
    VERSION=$v SHA256=${sha:-$(sha256sum "$T/hermes-$v" | cut -d' ' -f1)} TAILNET=100.64.0.1 HEALTH_WAIT=2 HEARTBEAT_PORT=${HB:-} \
    bash "$stage/install-on-host.sh" 2>&1
}
cur() { readlink "$T/root/current"; }

echo yes > "$T/linger"

# 1. first install
echo t1 > "$T/health"
out=$(install_release t1) && r=0 || r=$?
check "first install succeeds" test "$r" = 0
check "current points at the new release" test "$(cur)" = releases/t1
check "the binary is installed and runs" test "$("$T/root/current/hermes" version)" = "hermes t1"
check "the manifest is installed" cmp -s "$T/good.yaml" "$T/config/manifest.yaml"
check "the unit is installed" cmp -s "$REPO/deploy/hermes.service" "$T/units/hermes.service"
check "the service is enabled and restarted" grep -q -e '--user enable hermes' -e '--user restart hermes' "$T/systemctl.log"
check "no linger warning when lingering is on" test -z "$(printf '%s' "$out" | grep ACTION || true)"
check "hermes is linked onto PATH through current" test "$(readlink "$T/localbin/hermes")" = "$T/root/current/hermes"
check "and the link runs the release" test "$("$T/localbin/hermes" version)" = "hermes t1"

# 2. upgrade keeps the previous release
echo t2 > "$T/health"
install_release t2 >/dev/null && r=0 || r=$?
check "upgrade succeeds" test "$r" = 0
check "current moved to t2" test "$(cur)" = releases/t2
check "previous points at t1" test "$(readlink "$T/root/previous")" = releases/t1
check "the PATH link follows the upgrade" test "$("$T/localbin/hermes" version)" = "hermes t2"

# 3. an unhealthy release is rolled back
echo t2 > "$T/health"   # the service keeps reporting the old version, so t3 never looks healthy
out=$(install_release t3) && r=0 || r=$?
check "an unhealthy upgrade fails" test "$r" = 1
check "and rolls back to the previous release" test "$(cur)" = releases/t2
check "and says so" grep -q 'rolling back' <<<"$out"
check "the PATH link follows the roll-back" test "$("$T/localbin/hermes" version)" = "hermes t2"

# 4. a manifest change that then fails is rolled back too
printf 'version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness}\n  b: {tailnet: 100.64.0.2, role: worker}\n' > "$T/two.yaml"
out=$(install_release t4 "$T/two.yaml") && r=0 || r=$?
check "a failing upgrade with a new manifest fails" test "$r" = 1
check "and puts the old manifest back" cmp -s "$T/good.yaml" "$T/config/manifest.yaml"

# 5. a bad checksum or an invalid manifest changes nothing
before=$(cur)
install_release t5 "$T/good.yaml" 0000 >/dev/null 2>&1 && r=0 || r=$?
check "a wrong checksum is refused" test "$r" = 1
install_release t5 "$T/bad.yaml" >/dev/null 2>&1 && r=0 || r=$?
check "an invalid manifest is refused" test "$r" = 1
check "neither touched the current release" test "$(cur)" = "$before"
check "nor created a release directory" test ! -d "$T/root/releases/t5"

# 6. a service that will not restart is rolled back
echo t5 > "$T/health"; touch "$T/restart-fails"
install_release t5 >/dev/null 2>&1 && r=0 || r=$?
check "a restart failure fails the install" test "$r" = 1
check "and keeps the previous release" test "$(cur)" = releases/t2
rm -f "$T/restart-fails"

# 7. releases are pruned but current and previous stay
for v in t4 t5 t6; do echo $v > "$T/health"; install_release $v >/dev/null; done
check "current is the newest" test "$(cur)" = releases/t6
check "previous is kept" test -d "$T/root/releases/$(readlink "$T/root/previous" | sed 's|releases/||')"
check "old releases are pruned" test "$(find "$T/root/releases" -mindepth 1 -maxdepth 1 -type d | wc -l)" -le 4

# 8. a login environment that sets CDPATH (Atlas does) must not confuse the installer's idea of its own directory
echo yes > "$T/linger"; echo t6 > "$T/health"
out=$(CDPATH="$T:/tmp:/" install_release t6) && r=0 || r=$?
check "the installer works with CDPATH set" test "$r" = 0

# 8b. staging is tidied: this deploy's stage under $ROOT/staging goes, and so do earlier ones older than an hour; a fresh one (another deploy) stays
mkdir -p "$T/root/staging/old1" "$T/root/staging/old2" "$T/root/staging/fresh"
touch "$T/root/staging/old1/install-on-host.sh" "$T/root/staging/fresh/hermes"
touch -d '2 hours ago' "$T/root/staging/old1" "$T/root/staging/old2"
echo t1 > "$T/health"
out=$(STAGE_DIR="$T/root/staging/t1" install_release t1) && r=0 || r=$?
check "a release staged under staging/ installs" test "$r" = 0
check "its stage is removed" test ! -e "$T/root/staging/t1"
check "earlier stages over an hour old are removed" bash -c "[ ! -e '$T/root/staging/old1' ] && [ ! -e '$T/root/staging/old2' ]"
check "a fresh stage is kept" test -e "$T/root/staging/fresh/hermes"
rm -rf "$T/root/staging"

# 9. the linger warning
echo no > "$T/linger"; echo t6 > "$T/health"
out=$(install_release t6)
check "a missing linger is reported with the command to run" grep -q 'sudo loginctl enable-linger' <<<"$out"

# 10. the heartbeat pages are checked when the host serves them
echo t5 > "$T/health"; echo yes > "$T/linger"; echo down > "$T/pages"
before=$(cur)
out=$(HB=8098 install_release t5) && r=0 || r=$?
check "pages that do not answer fail the install" test "$r" = 1
check "and roll back" test "$(cur)" = "$before"
check "and say which pages" grep -q 'heartbeat pages on :8098 did not answer' <<<"$out"
echo up > "$T/pages"; echo t5 > "$T/health"
out=$(HB=8098 install_release t5) && r=0 || r=$?
check "pages that answer pass" test "$r" = 0
check "and are reported" grep -q 'heartbeat pages answer on :8098' <<<"$out"
echo down > "$T/pages"; echo t6 > "$T/health"
install_release t6 >/dev/null && r=0 || r=$?
check "with no heartbeat port the pages are not checked" test "$r" = 0

# 10b. a real file where the PATH link would go is someone else's: left alone, and said so
rm -f "$T/localbin/hermes"; printf '#!/bin/sh\necho mine\n' > "$T/localbin/hermes"; chmod +x "$T/localbin/hermes"
echo t6 > "$T/health"
out=$(install_release t6) && r=0 || r=$?
check "a real file on the PATH does not fail the install" test "$r" = 0
check "and is left as it was" test "$("$T/localbin/hermes")" = mine
check "and the install says so" grep -q 'is not a link, so it was left alone' <<<"$out"
rm -f "$T/localbin/hermes"
install_release t6 >/dev/null && r=0 || r=$?
check "once it is gone the next install links it again" test "$(readlink "$T/localbin/hermes")" = "$T/root/current/hermes"

# 11. hermes-job: installed beside the releases, and the crontab wrapper never stops a job from running
check "hermes-job is installed next to the releases" test -x "$T/root/hermes-job"
check "and is the one from the repository" cmp -s "$REPO/deploy/hermes-job" "$T/root/hermes-job"
last_stage=$(find "$T" -maxdepth 1 -name 'stage-*' -printf '%T@ %p\n' | sort -rn | head -1 | cut -d' ' -f2-)
check "and is not left in the stage of a successful install" test ! -e "$last_stage/hermes-job"
J="$T/root/hermes-job"
mkdir -p "$T/jhome/.local/share/hermes"
out=$(HERMES_BIN="$T/nothing/here" "$J" some-job -- sh -c 'echo said; exit 3' 2>&1) && r=0 || r=$?
check "with no Hermes the command still runs and keeps its exit code" test "$r" = 3
check "and its output" grep -q said <<<"$out"
printf '#!/bin/sh\nexit 2\n' > "$T/oldhermes"; chmod +x "$T/oldhermes"   # a Hermes from before `job` existed
HERMES_BIN="$T/oldhermes" "$J" some-job -- sh -c 'exit 4' >/dev/null 2>&1 && r=0 || r=$?
check "an old Hermes without the job command is treated as no Hermes" test "$r" = 4
out=$(HOME="$T/jhome" HERMES_BIN="$T/hermes-t6" "$J" real-job -- sh -c 'echo through; exit 5' 2>&1) && r=0 || r=$?
check "with Hermes the exit code and output pass through" test "$r" = 5
check "and the output" grep -q through <<<"$out"
check "and the run is recorded" bash -c "HOME=$T/jhome $T/hermes-t6 job list | grep -q real-job"
"$J" >/dev/null 2>&1 && r=0 || r=$?
check "no arguments is a usage error" test "$r" = 2
"$J" name nodashes >/dev/null 2>&1 && r=0 || r=$?
check "a missing -- is a usage error" test "$r" = 2

# 12. signed manifests: a host that pins owner keys installs only a manifest the owner signed, never an older one, and keeps the pair together
if command -v ssh-keygen >/dev/null 2>&1; then
  ssh-keygen -q -t ed25519 -N '' -C owner -f "$T/owner"
  ssh-keygen -q -t ed25519 -N '' -C stranger -f "$T/stranger"
  H="$T/hermes-t6"
  sign() { # manifest key [out]
    "$H" manifest sign --key "$2" --out "${3:-$1.sig}" "$1" >/dev/null
  }
  # install_signed VERSION MANIFEST [SIG]: as install_release, with the signature staged too
  install_signed() {
    local v=$1 mf=$2 sig=${3:-$2.sig}
    local stage="$T/stage-$v-$RANDOM"
    mkdir -p "$stage"
    cp "$T/hermes-$v" "$stage/hermes"
    cp "$REPO/deploy/hermes.service" "$REPO/deploy/hermes-job" "$REPO/deploy/install-on-host.sh" "$stage/"
    cp "$mf" "$stage/manifest.yaml"
    [ -f "$sig" ] && cp "$sig" "$stage/manifest.yaml.sig"
    HERMES_ROOT="$T/root" HERMES_CONFIG="$T/config" SYSTEMD_DIR="$T/units" SYSTEMCTL="$T/bin/systemctl" CURL="$T/bin/curl" LOGINCTL="$T/bin/loginctl" \
      HERMES_BINDIR="$T/localbin" VERSION=$v SHA256=$(sha256sum "$T/hermes-$v" | cut -d' ' -f1) TAILNET=100.64.0.1 HEALTH_WAIT=2 \
      bash "$stage/install-on-host.sh" 2>&1
  }
  echo t6 > "$T/health"; echo yes > "$T/linger"; rm -f "$T/pages"
  out=$(install_release t6 "$T/good.yaml") && r=0 || r=$?
  check "with no owner keys an unsigned manifest is installed, and the installer says it was not checked" grep -q 'signature is not checked' <<<"$out"
  check "and says which manifest is in place" grep -q "install: manifest $(sha256sum "$T/good.yaml" | cut -c1-12) is in place" <<<"$out"
  out=$(install_release t6 "$T/good.yaml") && r=0 || r=$?
  check "installing the same manifest again says it is unchanged" grep -q "install: manifest $(sha256sum "$T/good.yaml" | cut -c1-12) is in place (unchanged)" <<<"$out"

  cp "$T/owner.pub" "$T/config/owner.keys"
  printf 'version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness}\n  c: {tailnet: 100.64.0.3, role: worker}\n' > "$T/three.yaml"
  out=$(install_release t6 "$T/three.yaml") && r=0 || r=$?
  check "with owner keys an unsigned manifest is refused" test "$r" = 1
  check "and says so" grep -q 'is not signed' <<<"$out"
  check "and changes nothing" cmp -s "$T/good.yaml" "$T/config/manifest.yaml"

  sign "$T/three.yaml" "$T/stranger" "$T/three.stranger.sig"
  out=$(install_signed t6 "$T/three.yaml" "$T/three.stranger.sig") && r=0 || r=$?
  check "a manifest signed by another key is refused" test "$r" = 1
  check "and changes nothing" cmp -s "$T/good.yaml" "$T/config/manifest.yaml"

  cp "$T/good.yaml" "$T/old.yaml"; sign "$T/old.yaml" "$T/owner"   # signed now, installed later: an older signature
  sleep 1
  sign "$T/three.yaml" "$T/owner"
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?
  check "a manifest the owner signed is installed" test "$r" = 0
  check "and says who signed it" grep -q 'install: manifest ok: signed by SHA256:.*(owner)' <<<"$out"
  check "and which manifest replaced which" grep -q "install: manifest $(sha256sum "$T/three.yaml" | cut -c1-12) is in place (was $(sha256sum "$T/good.yaml" | cut -c1-12))" <<<"$out"
  check "with its signature" cmp -s "$T/three.yaml.sig" "$T/config/manifest.yaml.sig"
  check "and the daemon's own check passes on what was installed" env HOME="$T/fakehome" "$H" manifest verify --owner-keys "$T/config/owner.keys" "$T/config/manifest.yaml" >/dev/null

  out=$(install_signed t6 "$T/old.yaml") && r=0 || r=$?
  check "a manifest signed before the one in use is refused" test "$r" = 1
  check "and says why" grep -q 'before the manifest in use' <<<"$out"
  check "and changes nothing" cmp -s "$T/three.yaml" "$T/config/manifest.yaml"

  printf '# edited\n' >> "$T/three.yaml"
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?
  check "a manifest changed after it was signed is refused" test "$r" = 1

  # a newer signed manifest whose release then fails: the manifest and its signature both go back
  sleep 1
  sign "$T/two.yaml" "$T/owner"
  echo t5 > "$T/health"
  out=$(install_signed t6 "$T/two.yaml") && r=0 || r=$?
  check "a signed manifest with a failing release is rolled back" test "$r" = 1
  check "the old manifest is back" bash -c "head -c -9 '$T/three.yaml' | cmp -s - '$T/config/manifest.yaml'"
  check "with its own signature" bash -c "\"$H\" manifest verify --owner-keys '$T/config/owner.keys' '$T/config/manifest.yaml' >/dev/null"
  rm -f "$T/config/owner.keys"

  echo t6 > "$T/health"
  # a host that pins the workstation's release key: the signature must cover the binary, and the release in use checks it, not the staged one
  "$H" release keygen --release-key "$T/release.key" --comment ws >/dev/null
  cat "$T/owner.pub" "$T/release.key.pub" > "$T/config/owner.keys"
  sign "$T/three.yaml" "$T/owner"
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?
  check "release key: a manifest signed without it is refused" test "$r $(grep -c 'not signed by a release key' <<<"$out")" = "1 1"
  sign_release() { # BINARY-VERSION: signs three.yaml with the release binary of that version
    "$H" release sign --key "$T/owner" --release-key "$T/release.key" --version t6 --binary "$(go env GOOS)/$(go env GOARCH)=$T/hermes-$1" "$T/three.yaml" >/dev/null
  }
  sign_release t5
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?
  check "release key: another binary than the signed one is refused" test "$r $(grep -c 'not the one the release was signed for' <<<"$out") $(cur)" = "1 1 releases/t6"
  { cat "$T/owner.pub"; tr ' ' '\t' < "$T/release.key.pub"; } > "$T/config/owner.keys"
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?
  check "release key: also when its line was written by hand, with a tab" test "$r $(grep -c 'not the one the release was signed for' <<<"$out")" = "1 1"
  cat "$T/owner.pub" "$T/release.key.pub" > "$T/config/owner.keys"
  sign_release t6
  mv "$T/root/current/hermes" "$T/current.real"
  printf '#!/bin/sh\necho "$*" >> "%s/verifier.log"\nexec "%s/current.real" "$@"\n' "$T" "$T" > "$T/root/current/hermes"; chmod +x "$T/root/current/hermes"
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?
  check "release key: a release signed whole is installed" test "$r" = 0
  check "release key: checked by the release that was in use" grep -q -- '^manifest verify .*--binary' "$T/verifier.log"
  check "release key: pin-on-host.sh would accept the keys with it" "$H" manifest verify --owner-keys "$T/config/owner.keys" "$T/config/manifest.yaml"
  mv "$T/root/current/hermes" "$T/current.real"
  printf '#!/bin/sh\nexit 1\n' > "$T/root/current/hermes"; chmod +x "$T/root/current/hermes"
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?
  check "release key: a staged release never checks itself in place of a broken one" test "$r $(grep -c 'too old to check a release' <<<"$out")" = "1 1"
  mv -f "$T/current.real" "$T/root/current/hermes"
  # back to a Hermes from before signed releases: the one that runs here checks its signature, as the older one cannot read the signature in use
  older_hermes "$T/hermes-t0" "$T/hermes-t6" t0
  cp "$T/owner.pub" "$T/config/owner.keys"
  sleep 1
  sign "$T/three.yaml" "$T/owner"
  echo t0 > "$T/health"
  out=$(install_signed t0 "$T/three.yaml") && r=0 || r=$?
  check "release key: with it unpinned, an older Hermes can be installed again" test "$r $(cur)" = "0 releases/t0"
  sign_release t6
  echo t6 > "$T/health"
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?
  check "release key: and over the older one, the staged release checks its own" test "$r $(cur)" = "0 releases/t6"
  rm -f "$T/config/owner.keys"
  sign "$T/three.yaml" "$T/owner"
  out=$(install_signed t6 "$T/three.yaml") && r=0 || r=$?

  # 13. pin-on-host.sh: pins only keys the installed manifest verifies with, restarts, and puts the old keys back if Hermes does not come up
  printf '#!/bin/sh\ncat "%s/journal" 2>/dev/null\n' "$T" > "$T/bin/journalctl"; chmod +x "$T/bin/journalctl"
  pin() { # KEYS-FILE [DRY]: stage the keys and run pin-on-host.sh
    local stage="$T/pin-$RANDOM"
    mkdir -p "$stage"
    cp "$1" "$stage/owner.keys"
    cp "$REPO/deploy/pin-on-host.sh" "$stage/"
    HERMES_ROOT="$T/root" HERMES_CONFIG="$T/config" SYSTEMCTL="$T/bin/systemctl" CURL="$T/bin/curl" JOURNALCTL="$T/bin/journalctl" \
      TAILNET=100.64.0.1 HEALTH_WAIT=2 DRY=${2:-0} bash "$stage/pin-on-host.sh" 2>&1
  }
  echo t6 > "$T/health"; : > "$T/systemctl.log"
  echo 'the manifest is signed by SHA256:x (owner) at 2026-10-18T16:00:00Z' > "$T/journal"
  out=$(pin "$T/stranger.pub") && r=0 || r=$?
  check "pin: keys the installed manifest was not signed with are refused" test "$r" = 1
  check "pin: and say why" grep -q 'would not start' <<<"$out"
  check "pin: and nothing is pinned or restarted" bash -c "[ ! -e '$T/config/owner.keys' ] && ! grep -q restart '$T/systemctl.log'"

  out=$(pin "$T/owner.pub" 1) && r=0 || r=$?
  check "pin: a dry run passes with the right key" test "$r" = 0
  check "pin: and pins nothing" bash -c "[ ! -e '$T/config/owner.keys' ] && ! grep -q restart '$T/systemctl.log'"

  cat "$T/owner.pub" "$T/stranger.pub" > "$T/both.keys"
  out=$(pin "$T/both.keys") && r=0 || r=$?
  check "pin: the right keys are pinned" test "$r" = 0
  check "pin: exactly as given, mode 0644" bash -c "cmp -s '$T/both.keys' '$T/config/owner.keys' && [ \$(stat -c %a '$T/config/owner.keys') = 644 ]"
  check "pin: Hermes is restarted" grep -q -- '--user restart hermes' "$T/systemctl.log"
  check "pin: and the daemon's log line is shown" grep -q 'pin: hermes: the manifest is signed by' <<<"$out"

  : > "$T/systemctl.log"
  out=$(pin "$T/both.keys") && r=0 || r=$?
  check "pin: the same keys again change nothing" bash -c "[ $r = 0 ] && ! grep -q restart '$T/systemctl.log'"

  echo down > "$T/health"
  out=$(pin "$T/owner.pub") && r=0 || r=$?
  check "pin: when Hermes does not come up it fails" test "$r" = 1
  check "pin: and the previous keys are back" cmp -s "$T/both.keys" "$T/config/owner.keys"
  rm -f "$T/config/owner.keys"
  out=$(pin "$T/owner.pub") && r=0 || r=$?
  check "pin: and a host that pinned none pins none again" bash -c "[ $r = 1 ] && [ ! -e '$T/config/owner.keys' ]"
  check "pin: no stage is left behind, whether it pinned, refused or failed" bash -c "! ls -d '$T'/pin-* 2>/dev/null"
  echo t6 > "$T/health"
fi

# 14. a manifest-only install: the manifest pair only, checked by the release that runs here, the daemon restarted to take it up
install_manifest() { # MANIFEST [SIG]: stage only the manifest and run the installer in manifest-only mode
  local stage="$T/mstage-$RANDOM"
  mkdir -p "$stage"
  cp "$REPO/deploy/install-on-host.sh" "$stage/"
  cp "$1" "$stage/manifest.yaml"
  [ -z "${2:-}" ] || cp "$2" "$stage/manifest.yaml.sig"
  HERMES_ROOT=${MROOT:-$T/root} HERMES_CONFIG="$T/config" SYSTEMD_DIR="$T/units" SYSTEMCTL="$T/bin/systemctl" CURL="$T/bin/curl" LOGINCTL="$T/bin/loginctl" \
    HERMES_BINDIR="$T/localbin" MANIFEST_ONLY=1 TAILNET=100.64.0.1 HEALTH_WAIT=2 bash "$stage/install-on-host.sh" 2>&1
}
sum12() { sha256sum "$1" | cut -c1-12; }
echo t6 > "$T/health"; echo yes > "$T/linger"; rm -f "$T/pages"; echo auto > "$T/health-manifest"
install_release t6 "$T/good.yaml" >/dev/null
releases_before=$(find "$T/root/releases" -mindepth 1 -maxdepth 1 | sort)
unit_before=$(stat -c %Y "$T/units/hermes.service")
: > "$T/systemctl.log"
out=$(install_manifest "$T/two.yaml") && r=0 || r=$?
check "manifest only: a new manifest is installed" test "$r" = 0
check "manifest only: it is the one in place" cmp -s "$T/two.yaml" "$T/config/manifest.yaml"
check "manifest only: the old one is kept as .bak" cmp -s "$T/good.yaml" "$T/config/manifest.yaml.bak"
check "manifest only: the release is the same, no release was added" \
  test "$(cur)|$(find "$T/root/releases" -mindepth 1 -maxdepth 1 | sort)" = "releases/t6|$releases_before"
check "manifest only: the unit is not touched" test "$(stat -c %Y "$T/units/hermes.service")" = "$unit_before"
check "manifest only: Hermes is restarted to take it up" grep -q -- '--user restart hermes' "$T/systemctl.log"
check "manifest only: and the manifest it reports in use is shown" grep -q "install: hermes t6 reports manifest $(sum12 "$T/two.yaml") in use" <<<"$out"
check "manifest only: and which one it replaced" grep -q "install: manifest $(sum12 "$T/two.yaml") is in place (was $(sum12 "$T/good.yaml"))" <<<"$out"

: > "$T/systemctl.log"
out=$(install_manifest "$T/two.yaml") && r=0 || r=$?
check "manifest only: the manifest already in use changes nothing and restarts nothing" \
  test "$r $(grep -c restart "$T/systemctl.log")" = "0 0"
check "manifest only: and says so" grep -q 'nothing to do, not restarted' <<<"$out"

echo 000000000000 > "$T/health-manifest"   # the daemon comes back on another manifest than the one installed
: > "$T/systemctl.log"
out=$(install_manifest "$T/good.yaml") && r=0 || r=$?
check "manifest only: a daemon that does not report the new manifest fails the install" test "$r" = 1
check "manifest only: and the manifest goes back" cmp -s "$T/two.yaml" "$T/config/manifest.yaml"
check "manifest only: and the release stays" test "$(cur)" = releases/t6
check "manifest only: and it says so" grep -q "back on manifest $(sum12 "$T/two.yaml")" <<<"$out"
echo auto > "$T/health-manifest"

printf 'version: 1\nnewer_hermes_field: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness}\n' > "$T/newer.yaml"
: > "$T/systemctl.log"
out=$(install_manifest "$T/newer.yaml") && r=0 || r=$?
check "manifest only: a manifest the running release refuses is refused" test "$r" = 1
check "manifest only: and says a newer Hermes may be needed" grep -q 'which runs here, refuses the manifest' <<<"$out"
check "manifest only: with nothing changed or restarted" \
  test "$(cmp -s "$T/two.yaml" "$T/config/manifest.yaml" && echo same) $(grep -c restart "$T/systemctl.log")" = "same 0"

rm -f "$T/health-manifest"   # a Hermes from before /healthz reported its manifest
out=$(install_manifest "$T/good.yaml") && r=0 || r=$?
check "manifest only: an older Hermes that reports no manifest passes on its version" test "$r" = 0
check "manifest only: and the install says the manifest is not confirmed" grep -q 'does not report its manifest' <<<"$out"

out=$(MROOT="$T/emptyroot" install_manifest "$T/two.yaml") && r=0 || r=$?
check "manifest only: a host with no Hermes installed is refused" test "$r" = 1
check "manifest only: and says to deploy Hermes" grep -q 'no Hermes is installed here' <<<"$out"

echo auto > "$T/health-manifest"
out=$(install_release t6 "$T/two.yaml") && r=0 || r=$?
check "a full install also shows the manifest Hermes reports in use" grep -q "reports manifest $(sum12 "$T/two.yaml") in use" <<<"$out"
echo 000000000000 > "$T/health-manifest"
echo t5 > "$T/health"
out=$(install_release t5 "$T/good.yaml") && r=0 || r=$?
check "a full install whose daemon reports another manifest rolls back" test "$r $(cur)" = "1 releases/t6"
rm -f "$T/health-manifest"

# ---- deploy.sh: three hosts in sandbox home directories, reached through fake ssh and scp -------------------------------------------------
# A host's directory holds: masks (every remote command exits 0, whatever it did), down (how many more connections fail), refuse (how many more installs fail: a restart that fails), slow (the
# health check takes 2 s). The installs run detached, as on the hosts.
D=$T/deploy
mkdir -p "$D/bin"
cat > "$D/fleet.yaml" <<'EOF'
version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness, ssh: [a1]}
  h2: {tailnet: 100.64.0.2, role: worker, ssh: [a2]}
  h3: {tailnet: 100.64.0.3, role: worker, ssh: [a3]}
EOF
cat > "$D/bin/ssh" <<EOF
#!/usr/bin/env bash
while [ "\${1:-}" = -o ]; do echo "\$2" >> "$D/ssh-opts.log"; shift 2; done
echo "agent=\${ROOTIEST_AGENT:-}" >> "$D/ssh-env.log"
h=$D/hosts/\$1; shift
mkdir -p "\$h"
if [ "\$1" = mkdir ] && [ -f "\$h/down" ]; then n=\$(cat "\$h/down"); if [ "\$n" -gt 0 ]; then echo \$((n - 1)) > "\$h/down"; exit 255; fi; fi
cd "\$h" && HOME=\$h SYSTEMCTL=$D/bin/systemctl CURL=$D/bin/curl LOGINCTL=$D/bin/loginctl HEALTH_WAIT=4 "\$@"
rc=\$?
[ -f "\$h/masks" ] && exit 0 # a login shell that loses the remote command's exit status (Atlas's fish-config bash function did)
exit \$rc
EOF
cat > "$D/bin/scp" <<EOF
#!/usr/bin/env bash
args=(); while [ \$# -gt 0 ]; do case \$1 in -q) shift ;; -o) shift 2 ;; *) args+=("\$1"); shift ;; esac; done
dst=\${args[-1]}; unset 'args[-1]'
h=$D/hosts/\${dst%%:*}; p=\${dst#*:}
case \$p in */) cp "\${args[@]}" "\$h/\$p" ;; *) cp "\${args[0]}" "\$h/\$p" ;; esac
EOF
cat > "$D/bin/systemctl" <<EOF
#!/bin/sh
echo "\$*" >> "\$HOME/systemctl.log"
if [ "\$2" = restart ] && [ -f "\$HOME/refuse" ]; then n=\$(cat "\$HOME/refuse"); if [ "\$n" -gt 0 ]; then echo \$((n - 1)) > "\$HOME/refuse"; exit 1; fi; fi
exit 0
EOF
cat > "$D/bin/curl" <<EOF
#!/bin/sh
case "\$*" in *:8098/*) exit 0 ;; esac
[ -f "\$HOME/slow" ] && sleep 2
printf '{"ok": true, "version": "%s", "manifest": "%s"}\n' "\$("\$HOME/.local/share/hermes/current/hermes" version | cut -d' ' -f2)" \
  "\$(sha256sum "\$HOME/.config/hermes/manifest.yaml" | cut -c1-12)"
EOF
printf '#!/bin/sh\necho yes\n' > "$D/bin/loginctl"
chmod +x "$D/bin/"*
# deploy.sh builds Hermes with make build (-trimpath, so not the cache the builds above filled) inside each test deploy's timeout. Build it once
# here, untimed: from a cold cache (the CI image's weekly --no-cache rebuild) that compile alone took the first deploy past its 120 s, and the
# deploys after it then find it cached.
make build >/dev/null
deploy() {
  DEPLOY_SSH=$D/bin/ssh DEPLOY_SCP=$D/bin/scp DEPLOY_WAIT=0 DEPLOY_POLL=0.1 DEPLOY_POLL_MAX=${PMAX:-30} HERMES_SIGN_KEY=${SK:-} \
    HERMES_YK_KEY=${YK-} HERMES_SIGN_KEY_DIR=${SKD:-$D/nokeys} \
    ${YKDEFAULT:+env -u HERMES_YK_KEY} \
    timeout 120 bash deploy/deploy.sh -w -m "$D/fleet.yaml" "$@" 2>&1 # a deploy that never ends fails the test instead of hanging it
}
hv() { "$D/hosts/$1/.local/share/hermes/current/hermes" version 2>/dev/null | cut -d' ' -f2; }
restarts() { grep -c -- '--user restart hermes' "$D/hosts/$1/systemctl.log" 2>/dev/null || echo 0; }
rounds_of() { grep -o "== $1 (round [0-9]*)" <<<"$2" | tr '\n' ' '; }
all_have() { for a in "$@"; do [ "$(hv "$a")" = "$V" ] || return 1; done; }

out=$(deploy) && r=0 || r=$?
V=$(bin/hermes version | cut -d' ' -f2)
check "deploy: every host is installed in one round" test "$r $(all_have a1 a2 a3 && echo yes) $(grep -c 'round 2' <<<"$out")" = "0 yes 0"
check "deploy: and the install ran detached, its log shown" grep -q '   install: ' <<<"$out"
check "deploy: every connection logs in as rootiest, whatever the ssh config says" \
  test "$(grep -c '^User=' "$D/ssh-opts.log") $(grep -vc '^User=rootiest$' <(grep '^User=' "$D/ssh-opts.log"))" != "0 0" -a \
  "$(grep '^User=' "$D/ssh-opts.log" | sort -u)" = "User=rootiest"
rm -f "$D/ssh-opts.log"
check "deploy: and installs the release as this workstation's hermes" \
  test "$("$HERMES_LOCAL_BIN" version 2>/dev/null)" = "hermes $V"
check "deploy: and says what it replaced" grep -q "^deploy: this workstation's hermes ($HERMES_LOCAL_BIN): none -> $V\$" <<<"$out"
check "deploy: and the manifest as this workstation's, readable by its owner only" \
  test "$(sum12 "$HERMES_LOCAL_MANIFEST") $(stat -c %a "$HERMES_LOCAL_MANIFEST")" = "$(sum12 "$D/fleet.yaml") 600"
check "deploy: and says so" grep -q "^deploy: this workstation's manifest ($HERMES_LOCAL_MANIFEST): none -> $(sum12 "$D/fleet.yaml")\$" <<<"$out"
echo signed > "$HERMES_LOCAL_MANIFEST"; : > "$HERMES_LOCAL_MANIFEST.sig" # a host's own, for the next deploy

# A just-run binary can stay busy for writing a moment after it exits (seen on Linux 7 over overlayfs: "Text file busy"), so each stub below
# replaces the file instead of writing into it, as deploy.sh does.
rm -f -- "$HERMES_LOCAL_BIN"
printf '#!/bin/sh\necho "hermes before"\n' > "$HERMES_LOCAL_BIN"; chmod +x "$HERMES_LOCAL_BIN"
out=$(deploy) && r=0 || r=$?
check "deploy: a workstation hermes of another version is replaced" \
  test "$r $("$HERMES_LOCAL_BIN" version) $(grep -c "): before -> $V\$" <<<"$out")" = "0 hermes $V 1"
check "deploy: a manifest with a signature, a host's own, is left as it is" test "$(cat "$HERMES_LOCAL_MANIFEST")" = signed
rm -f "$HERMES_LOCAL_MANIFEST" "$HERMES_LOCAL_MANIFEST.sig"

mkdir -p "$T/workstation-link"
rm -f -- "$HERMES_LOCAL_BIN"
printf '#!/bin/sh\necho "hermes linked"\n' > "$T/workstation-link/hermes"; chmod +x "$T/workstation-link/hermes"
ln -s "$T/workstation-link/hermes" "$HERMES_LOCAL_BIN"
out=$(deploy) && r=0 || r=$?
check "deploy: a workstation hermes that is a link is left as it is" \
  test "$r $(readlink "$HERMES_LOCAL_BIN") $("$HERMES_LOCAL_BIN" version)" = "0 $T/workstation-link/hermes hermes linked"
rm -f "$HERMES_LOCAL_BIN"

rm -f "$HERMES_LOCAL_MANIFEST"
out=$(HERMES_LOCAL_BIN='' HERMES_LOCAL_MANIFEST='' deploy) && r=0 || r=$?
check "deploy: an empty HERMES_LOCAL_MANIFEST writes none here" test ! -e "$HERMES_LOCAL_MANIFEST"
check "deploy: an empty HERMES_LOCAL_BIN installs nothing here" \
  test "$r $([ -e "$HERMES_LOCAL_BIN" ] && echo there || echo absent) $(grep -c "workstation's hermes" <<<"$out")" = "0 absent 0"
rm -f "$D/ssh-opts.log"

# -o: the owner's keys from an agent session, over connections of the deploy's own that end with it
rm -f "$D/ssh-env.log"
out=$(ROOTIEST_AGENT=1 deploy -o) && r=0 || r=$?
check "deploy -o: ssh runs without the agent session's flag" test "$r $(sort -u "$D/ssh-env.log")" = "0 agent="
check "deploy -o: every connection shares the deploy's own control socket" \
  test "$(grep -c '^ControlPath=' "$D/ssh-opts.log") $(grep '^ControlPath=' "$D/ssh-opts.log" | sed 's|/[^/]*$||' | sort -u | wc -l)" = \
  "$(grep -c '^User=' "$D/ssh-opts.log") 1"
cmdir=$(grep -m1 '^ControlPath=' "$D/ssh-opts.log" | sed 's|^ControlPath=||; s|/[^/]*$||')
check "deploy -o: and its directory is gone after the deploy" test ! -e "$cmdir"
rm -f "$D/ssh-env.log" "$D/ssh-opts.log"
out=$(ROOTIEST_AGENT=1 deploy) && r=0 || r=$?
check "deploy from an agent session: logs in with the owner's keys without -o" \
  test "$r $(sort -u "$D/ssh-env.log") $(grep -c '^ControlPath=' "$D/ssh-opts.log")" = "0 agent= $(grep -c '^User=' "$D/ssh-opts.log")"
check "deploy from an agent session: and says when each host may ask for a touch" \
  test "$(grep -c 'logging in to h[123] with the owner' <<<"$out")" = 3
rm -f "$D/ssh-env.log" "$D/ssh-opts.log"
out=$(ROOTIEST_AGENT=1 HERMES_DEPLOY_USER=someone deploy) && r=0 || r=$?
check "deploy from an agent session: HERMES_DEPLOY_USER keeps the session's keys" \
  test "$r $(sort -u "$D/ssh-env.log") $(grep -c '^Control' "$D/ssh-opts.log")" = "0 agent=1 0"
rm -f "$D/ssh-env.log" "$D/ssh-opts.log"
out=$(unset ROOTIEST_AGENT; deploy) && r=0 || r=$?
check "deploy elsewhere without -o: leaves the ssh config alone" \
  test "$r $(grep -c '^Control' "$D/ssh-opts.log") $(grep -c 'logging in to' <<<"$out")" = "0 0 0"
rm -f "$D/ssh-env.log" "$D/ssh-opts.log"

# owner-ssh.sh, which -o in deploy.sh, pin-owner-keys.sh and restic/install.sh share
out=$(XDG_RUNTIME_DIR=$T ROOTIEST_AGENT=1 bash -c '
  . deploy/owner-ssh.sh
  owner_ssh_end; echo "end before begin: $?"
  owner_ssh_begin
  echo "agent=${ROOTIEST_AGENT:-} dir=$([ -d "$OWNER_SSH_DIR" ] && stat -c %a "$OWNER_SSH_DIR") opts=${OWNER_SSH_OPTS[*]}"
  d=$OWNER_SSH_DIR; owner_ssh_end; owner_ssh_end
  echo "after end: $([ -e "$d" ] && echo left || echo gone)"')
check "owner-ssh: ending before it began does nothing" grep -qx 'end before begin: 0' <<<"$out"
check "owner-ssh: begin drops the agent flag and makes a private directory for its connections" \
  grep -q "^agent= dir=700 opts=-o ControlMaster=auto -o ControlPath=$T/hermes-owner-ssh\..*/%C -o ControlPersist=10m$" <<<"$out"
check "owner-ssh: end removes the directory, and can run twice" grep -qx 'after end: gone' <<<"$out"
out=$(HERMES_DEPLOY_USER=someone deploy h1) || true
check "deploy: HERMES_DEPLOY_USER picks another account" test "$(grep '^User=' "$D/ssh-opts.log" | sort -u)" = "User=someone"

rm -rf "$D/hosts"; mkdir -p "$D/hosts/a2" "$D/hosts/a3"
echo 1 > "$D/hosts/a2/down"; echo 2 > "$D/hosts/a3/down"
out=$(deploy) && r=0 || r=$?
check "deploy: hosts after the canary that cannot be reached are tried again until they are" test "$r $(all_have a1 a2 a3 && echo yes)" = "0 yes"
check "deploy: only the failed ones: the canary once, h2 twice, h3 three times" \
  test "$(grep -c '== h1 (canary)' <<<"$out")|$(rounds_of h2 "$out")|$(rounds_of h3 "$out")" = \
  "1|== h2 (round 1) == h2 (round 2) |== h3 (round 1) == h3 (round 2) == h3 (round 3) "
check "deploy: in order: round 2 tries h2 before h3" test "$(grep -o '== h[23] (round 2)' <<<"$out" | tr '\n' ' ')" = "== h2 (round 2) == h3 (round 2) "
check "deploy: and says who is left between rounds" grep -q 'not deployed yet: h2 h3;' <<<"$out"

rm -rf "$D/hosts"; mkdir -p "$D/hosts/a1"
echo 1 > "$D/hosts/a1/down"
out=$(deploy) && r=0 || r=$?
check "deploy: a canary that cannot be reached stops the deploy" test "$r $(grep -c 'the canary h1 could not be reached' <<<"$out")" = "1 1"
check "deploy: and no other host is touched" test ! -e "$D/hosts/a2" -a ! -e "$D/hosts/a3"
check "deploy: the canary being the witness, it suggests no host by name" grep -q 'make deploy TOKEN=1 CANARY=<host>' <<<"$out"

rm -rf "$D/hosts"; mkdir -p "$D/hosts/a2"
echo 1 > "$D/hosts/a2/down"
out=$(deploy -c h2) && r=0 || r=$?
check "deploy: -c takes another canary; one that cannot be reached stops the deploy" test "$r $(grep -c 'the canary h2 could not be reached' <<<"$out")" = "1 1"
check "deploy: and the message suggests the witness as the canary instead" grep -q 'make deploy TOKEN=1 CANARY=h1' <<<"$out"
check "deploy: having touched no other host" test ! -e "$D/hosts/a1" -a ! -e "$D/hosts/a3"

rm -rf "$D/hosts"
out=$(deploy -c h2) && r=0 || r=$?
check "deploy: -c puts the canary first and keeps the others' order" \
  test "$r $(grep -o '== h[123] ([a-z0-9 ]*)' <<<"$out" | tr '\n' ' ')" = "0 == h2 (canary) == h1 (round 1) == h3 (round 1) "
out=$(deploy -n -c h9) && r=0 || r=$?
check "deploy: -c refuses a host the deploy does not take" test "$r $(grep -c 'the canary h9 is not one of the hosts' <<<"$out")" = "1 1"

rm -rf "$D/hosts"; mkdir -p "$D/hosts/a1"
echo 1 > "$D/hosts/a1/refuse"
out=$(deploy) && r=0 || r=$?
check "deploy: a refusal by the canary stops the deploy" test "$r $(grep -c 'the canary h1 refused the release' <<<"$out")" = "1 1"
check "deploy: and the other hosts are not touched" test ! -e "$D/hosts/a2/.local" -a ! -e "$D/hosts/a3/.local"

rm -rf "$D/hosts"; mkdir -p "$D/hosts/a2"
echo 1 > "$D/hosts/a2/refuse"
out=$(deploy) && r=0 || r=$?
check "deploy: once a host has it, a refusal is tried again" test "$r $(all_have a1 a2 a3 && echo yes)|$(rounds_of h2 "$out")" = "0 yes|== h2 (round 1) == h2 (round 2) "

rm -rf "$D/hosts"; mkdir -p "$D/hosts/a1"
touch "$D/hosts/a1/slow"
out=$(PMAX=2 deploy h1) && r=0 || r=$?
check "deploy: an install that outlasts a round is followed, not started again" \
  test "$r $(all_have a1 && echo yes) $(restarts a1) $(grep -q 'has not finished' <<<"$out" && echo followed)" = "0 yes 1 followed"

rm -rf "$D/hosts"; mkdir -p "$D/hosts/a1" "$D/hosts/a2"
touch "$D/hosts/a1/masks" "$D/hosts/a2/masks"; echo 1 > "$D/hosts/a2/refuse"
out=$(deploy) && r=0 || r=$?
check "deploy: a host whose shell loses exit statuses is deployed all the same" test "$r $(all_have a1 a2 a3 && echo yes)" = "0 yes"
check "deploy: and its failed install is seen as one, and tried again" test "$(rounds_of h2 "$out")" = "== h2 (round 1) == h2 (round 2) "

rm -rf "$D/hosts"; cp "$D/fleet.yaml" "$D/fleet.yaml.plain"
printf 'deploy_order: [h3, h1]\n' >> "$D/fleet.yaml"
out=$(deploy) && r=0 || r=$?
check "deploy: hosts go in deploy_order, the unlisted after them, and the first listed is the canary" \
  test "$r $(grep -o '== h[123] ([a-z0-9 ]*)' <<<"$out" | tr '\n' ' ')$(grep -c 'canary: h3)' <<<"$out")" = "0 == h3 (canary) == h1 (round 1) == h2 (round 1) 1"
check "deploy: an unlisted host is warned about, in the plan and before its install" \
  test "$(grep -c 'warning: h2 is not listed in the manifest.s deploy_order' <<<"$out") $(grep -A1 '== h2 (round 1)' <<<"$out" | grep -c '   warning: h2 is not listed')" = "2 1"
check "deploy: and only that one" test "$(grep -c 'warning: h[13] ' <<<"$out")" = 0
mv "$D/fleet.yaml.plain" "$D/fleet.yaml"
rm -rf "$D/hosts"
out=$(deploy -n) && r=0 || r=$?
check "deploy: a manifest without deploy_order warns about no host" test "$r $(grep -c 'warning: h[123] ' <<<"$out")" = "0 0"

# ---- deploy.sh to a Home Assistant OS host (docs/haos.md): the add-on's files, as root, through install-haos.sh ------------------------------
# A host whose alias starts with "ha" is one: the fake ssh tells run-install.sh so, with a stub `ha` keeping the add-on's version and state under
# the host's directory and a curl that answers /healthz as the add-on would. HERMES_HAOS_ARCH=amd64, so the add-on's build runs here.
cat > "$D/bin/ha" <<EOF
#!/bin/sh
S=\$HOME/sup; mkdir -p "\$S"
case "\$1 \$2" in
  "apps info") if [ -f "\$S/version" ]; then printf '{"data":{"version":"%s","state":"%s"}}\n' "\$(cat "\$S/version")" "\$(cat "\$S/state")"; else echo '{"data":{}}'; fi ;;
  "apps install"|"apps update") sed -n 's/^version: "\(.*\)"\$/\1/p' "\$HOME/addons/hermes/config.yaml" > "\$S/version"; echo stopped > "\$S/state" ;;
  "apps start"|"apps restart") echo started > "\$S/state" ;;
esac
exit 0
EOF
cat > "$D/bin/curl-haos" <<EOF
#!/bin/sh
[ "\$(cat "\$HOME/sup/state" 2>/dev/null)" = started ] || exit 7
printf '{\n  "ok": true,\n  "version": "%s",\n  "manifest": "%s"\n}\n' "\$(cat "\$HOME/sup/version")" "\$(sha256sum "\$HOME/home/.config/hermes/manifest.yaml" | cut -c1-12)"
EOF
cp "$D/bin/ssh" "$D/bin/ssh.plain"
cat > "$D/bin/ssh" <<EOF
#!/usr/bin/env bash
args=("\$@"); opts=(); while [ "\${1:-}" = -o ]; do opts+=("\$2"); shift 2; done
case \$1 in
  ha*) printf '%s\\n' "\${opts[@]}" >> "$D/ssh-opts.log"; h=$D/hosts/\$1; shift; mkdir -p "\$h"; cd "\$h" || exit 255
    exec env HOME="\$h" HERMES_HAOS=1 HA=$D/bin/ha CURL=$D/bin/curl-haos HAOS_ADDON_DIR="\$h/addons/hermes" HAOS_HOME="\$h/home" HAOS_BIN_DIR="\$h/usrbin" HEALTH_WAIT=6 "\$@" ;;
esac
exec "$D/bin/ssh.plain" "\${args[@]}"
EOF
chmod +x "$D/bin/ha" "$D/bin/curl-haos" "$D/bin/ssh"
cat > "$D/fleet-haos.yaml" <<'EOF'
version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness, ssh: [a1]}
  t1: {tailnet: 100.64.0.9, role: standalone, platform: haos, heartbeat_port: 8098, ssh: [ha1]}
EOF
deploy_haos() {
  HERMES_HAOS_ARCH=amd64 DEPLOY_SSH=$D/bin/ssh DEPLOY_SCP=$D/bin/scp DEPLOY_WAIT=0 DEPLOY_POLL=0.1 HERMES_SIGN_KEY='' HERMES_YK_KEY='' \
    HERMES_SIGN_KEY_DIR=$D/nokeys timeout 120 bash deploy/deploy.sh -w -m "$D/fleet-haos.yaml" "$@" 2>&1
}
rm -rf "$D/hosts" "$D/ssh-opts.log"
mkdir -p "$D/nokeys"
out=$(deploy_haos) && r=0 || r=$?
hsum=$(sha256sum "$D/fleet-haos.yaml" | cut -c1-12)
check "deploy haos: the deploy succeeds" test "$r" = 0
check "deploy haos: it builds for the add-on's architecture" grep -q "^deploy: hermes $V for amd64 .* on: t1$" <<<"$out"
check "deploy haos: the add-on folder holds the release" test "$("$D/hosts/ha1/addons/hermes/hermes" version 2>/dev/null)" = "hermes $V"
check "deploy haos: with the version in config.yaml" grep -q "^version: \"$V\"\$" "$D/hosts/ha1/addons/hermes/config.yaml"
check "deploy haos: the manifest is in the add-on's home" cmp -s "$D/fleet-haos.yaml" "$D/hosts/ha1/home/.config/hermes/manifest.yaml"
check "deploy haos: and no systemd service was installed there" test ! -e "$D/hosts/ha1/.config/systemd"
check "deploy haos: the other host got the usual install" test "$(hv a1)" = "$V"
check "deploy haos: the add-on host is reached as root, the others as rootiest" \
  test "$(grep '^User=' "$D/ssh-opts.log" | sort -u | tr '\n' ' ')" = "User=root User=rootiest "
check "deploy haos: both report the manifest in use" grep -q "in use: h1=$hsum t1=$hsum" <<<"$out"
out=$(deploy_haos -M t1) && r=0 || r=$?
check "deploy haos: a manifest-only deploy asks the add-on's Hermes, which accepts it" test "$r $(grep -c "t1: hermes $V accepts it" <<<"$out")" = "0 1"
mv "$D/bin/ssh.plain" "$D/bin/ssh"
rm -rf "$D/hosts"

# ---- deploy.sh finds the signing key: the inserted YubiKey (HERMES_YK_KEY), else the first pinned key file that signs ---------------------
K=$D/keys; mkdir -p "$K" "$D/nokeys"
ssh-keygen -q -t ed25519 -N '' -C owner -f "$K/owner"
ssh-keygen -q -t ed25519 -N '' -C other -f "$K/other"
cp "$K/owner.pub" "$K/a-unplugged.pub"; echo 'not a key' > "$K/a-unplugged"   # pinned, but it cannot sign: a FIDO2 key that is not plugged in
pin_canary() { rm -rf "$D/hosts"; mkdir -p "$D/hosts/a1/.config/hermes"; cp "$K/owner.pub" "$D/hosts/a1/.config/hermes/owner.keys"; }

pin_canary
out=$(YK="echo $K/owner" deploy) && r=0 || r=$?
check "sign key: the inserted YubiKey's key, pinned by the canary, signs and every host installs" test "$r $(all_have a1 a2 a3 && echo yes)" = "0 yes"
check "sign key: and says it used the inserted key" grep -q "inserted YubiKey's SSH key is $K/owner" <<<"$out"
check "sign key: the canary checked the signature" grep -q 'manifest ok: signed by' <<<"$out"

pin_canary
out=$(YK="echo $K/other" deploy) && r=0 || r=$?
check "sign key: an inserted key the canary does not pin stops the deploy" test "$r" = 1
check "sign key: and says so" grep -q 'is not one h1 pins' <<<"$out"
check "sign key: before any host is touched" test ! -e "$D/hosts/a1/.local" -a ! -e "$D/hosts/a2"

pin_canary
out=$(YK='' SKD=$K deploy) && r=0 || r=$?
check "sign key: without a YubiKey answer, pinned key files are tried in order until one signs" test "$r $(all_have a1 a2 a3 && echo yes)" = "0 yes"
check "sign key: the one that could not sign is reported and skipped" grep -q "$K/a-unplugged did not sign" <<<"$out"
check "sign key: the key that is not pinned is never tried" test "$(grep -c "signing the manifest with $K/other" <<<"$out")" = 0

pin_canary
out=$(YK='' SKD=$D/nokeys deploy) && r=0 || r=$?
check "sign key: no pinned key file stops the deploy, nothing changed" test "$r $(grep -c 'matches the owner keys h1 pins' <<<"$out")" = "1 1"

pin_canary
out=$(YK="echo $K/owner" deploy -n) && r=0 || r=$?
check "sign key: a dry run names the key and signs nothing" test "$r $(grep -c "would sign with the first of: $K/owner" <<<"$out") $(grep -c 'signing the manifest' <<<"$out")" = "0 1 0"

# With a release key on the workstation, it signs beside the owner's key, over the binary too; a canary that pins one stops a workstation without it.
"$T/hermes-t6" release keygen --release-key "$D/release.key" --comment ws >/dev/null
pin_release() { pin_canary; cat "$D/release.key.pub" >> "$D/hosts/a1/.config/hermes/owner.keys"; }
pin_release
out=$(HERMES_RELEASE_KEY=$D/release.key YK="echo $K/owner" deploy) && r=0 || r=$?
check "release key: the whole release is signed with both, and every host installs" \
  test "$r $(all_have a1 a2 a3 && echo yes) $(grep -c "signing the release with $K/owner" <<<"$out")" = "0 yes 1"
check "release key: the installed signature names the binary" grep -q "^binary $(go env GOOS)/$(go env GOARCH) sha512 " "$D/hosts/a1/.config/hermes/manifest.yaml.sig"
{ cat "$D/fleet.yaml"; echo '# signed whole'; } > "$D/fleet-r.yaml"
out=$(HERMES_RELEASE_KEY=$D/release.key YK="echo $K/owner" deploy -M -m "$D/fleet-r.yaml") && r=0 || r=$?
check "release key: a manifest-only deploy is signed with both too" \
  test "$r $(grep -c "signing the release with" <<<"$out") $(sha256sum < "$D/hosts/a1/.config/hermes/manifest.yaml")" = "0 1 $(sha256sum < "$D/fleet-r.yaml")"
pin_release
out=$(YK="echo $K/owner" deploy) && r=0 || r=$?
check "release key: a workstation without the key the canary pins stops, nothing changed" \
  test "$r $(grep -c 'this workstation has none' <<<"$out") $(find "$D/hosts" -name hermes -type f | wc -l)" = "1 1 0"

pin_release
out=$(SK=$K/owner deploy) && r=0 || r=$?
check "release key: also when the signing key is named" \
  test "$r $(grep -c 'this workstation has none' <<<"$out") $(grep -c 'signing the' <<<"$out")" = "1 1 0"

# a manifest-only deploy to a host whose Hermes is older than signed releases
pin_canary
out=$(YK="echo $K/owner" deploy) && r=0 || r=$?
a2=$(readlink -f "$D/hosts/a2/.local/share/hermes/current/hermes")
mv "$a2" "$a2.real"
older_hermes "$a2" "$a2.real"
cp "$D/hosts/a1/.config/hermes/owner.keys" "$D/ssh.keys"
cat "$D/release.key.pub" >> "$D/hosts/a1/.config/hermes/owner.keys"
out=$(HERMES_RELEASE_KEY=$D/release.key YK="echo $K/owner" deploy -M -m "$D/fleet-r.yaml") && r=0 || r=$?
check "release key: a host whose Hermes cannot read what the canary asks for stops it before the touch" \
  test "$r $(grep -c 'the Hermes on h2 cannot read its signature' <<<"$out") $(grep -c 'signing the' <<<"$out")" = "1 1 0"
cp "$D/ssh.keys" "$D/hosts/a1/.config/hermes/owner.keys"
out=$(HERMES_RELEASE_KEY=$D/release.key YK="echo $K/owner" deploy -M -m "$D/fleet-r.yaml") && r=0 || r=$?
check "release key: with none pinned such a host gets the manifest signed as before" \
  test "$r $(grep -c "signing the manifest with $K/owner" <<<"$out") $(sha256sum < "$D/hosts/a2/.config/hermes/manifest.yaml")" = "0 1 $(sha256sum < "$D/fleet-r.yaml")"

# -a hands the release to `hermes release deploy`: no SSH and no hardware token (internal/release's tests run a whole one).
{ cat "$D/fleet.yaml"; printf 'devices:\n  desk: {tailnet: 100.64.0.9}\nservices: {}\nrelease: {site: hermes.example.org, hosts: [h1], from: [desk]}\n'; } > "$D/fleet-a.yaml"
rm -rf "$D/hosts"; rm -f "$D/ssh-opts.log"
out=$(HERMES_RELEASE_KEY=$D/release.key deploy -a -n -m "$D/fleet-a.yaml" -c h2) && r=0 || r=$?
check "approve: a dry run says what it would send and where it would ask" \
  test "$r $(grep -c 'to 3 host(s) and ask for approval on https://hermes.example.org; dry run' <<<"$out")" = "0 1"
check "approve: and reaches no host over SSH" test ! -e "$D/hosts" -a ! -e "$D/ssh-opts.log"
out=$(deploy -a -n -m "$D/fleet-a.yaml") && r=0 || r=$?
check "approve: without a release key it stops and says how to make one" test "$r $(grep -c 'hermes release keygen' <<<"$out")" = "1 1"

# -N names the channels the owner is asked on. It reaches `hermes release deploy` only when given: one from before channels does not know the flag.
{ sed '/^release: /d' "$D/fleet-a.yaml"
  printf 'notifiers:\n  push: {kind: ntfy, topic: t, endpoints: ["https://ntfy.example.org"], secret: ntfy-token}\n'
  printf 'notifications:\n  routes: {deploy-email: {notifiers: [push]}, deploy-ntfy: {notifiers: [push]}}\n'
  printf 'release: {site: hermes.example.org, hosts: [h1], from: [desk], channels: {email: deploy-email, ntfy: deploy-ntfy}, notify: [email]}\n'
} > "$D/fleet-n.yaml"
asks_by() { sed -n 's/^deploy: would ask by: //p' <<<"$out"; }
out=$(HERMES_RELEASE_KEY=$D/release.key deploy -a -n -m "$D/fleet-n.yaml") && r=0 || r=$?
check "approve: a dry run says which channels it would ask on" test "$r $(asks_by)" = "0 email"
out=$(HERMES_RELEASE_KEY=$D/release.key deploy -a -N "ntfy email" -n -m "$D/fleet-n.yaml") && r=0 || r=$?
check "approve: -N takes others for this deploy" test "$r $(asks_by)" = "0 ntfy, email"
out=$(HERMES_RELEASE_KEY=$D/release.key deploy -a -N pigeon -n -m "$D/fleet-n.yaml") && r=0 || r=$?
check "approve: one the manifest does not have is refused, with the ones it has" test "$r $(grep -c 'channels are: email, ntfy (or all)' <<<"$out")" = "1 1"
out=$(deploy -N email -n) && r=0 || r=$?
check "approve: -N without -a is a usage error" test "$r $(grep -c 'goes with a deploy approved with a passkey' <<<"$out")" = "2 1"
cat > "$D/hermes-args" <<EOF
#!/bin/sh
[ "\$1 \$2" != "release deploy" ] || { for a in "\$@"; do printf '[%s]' "\$a"; done > "$D/args.log"; exit 0; }
exec "$REPO/bin/hermes" "\$@"
EOF
chmod +x "$D/hermes-args"
HERMES_BIN=$D/hermes-args deploy -a -M -n -m "$D/fleet-n.yaml" >/dev/null || true
check "approve: without -N nothing is passed on about channels" test "$(grep -c '\[release\]\[deploy\]' "$D/args.log") $(grep -c 'notify' "$D/args.log")" = "1 0"
HERMES_BIN=$D/hermes-args deploy -a -M -n -N "email app" -m "$D/fleet-n.yaml" >/dev/null || true
check "approve: and with it the names go on as given" grep -qF '[--notify][email app]' "$D/args.log"
# A Home Assistant OS host gets the release from the couriers: its binary goes along, and the plan says who passes it on.
{ sed -e '/^release: /d' -e 's/^devices:/  h4: {tailnet: 100.64.0.4, role: standalone, platform: haos, heartbeat_port: 8098, ssh: [ha4]}\ndevices:/' "$D/fleet-a.yaml"
  printf 'release: {site: hermes.example.org, hosts: [h1], from: [desk], couriers: [h2, h1]}\n'; } > "$D/fleet-c.yaml"
out=$(HERMES_RELEASE_KEY=$D/release.key deploy -a -n -m "$D/fleet-c.yaml") && r=0 || r=$?
check "approve: a Home Assistant OS host gets it from the couriers" \
  test "$r $(grep -c 'h4 would get it from h2 or h1 once every other host runs it' <<<"$out") $(grep -c 'to 3 host(s)' <<<"$out")" = "0 1 1"
out=$(HERMES_RELEASE_KEY=$D/release.key deploy -a -n -m "$D/fleet-c.yaml" h3 h4) && r=0 || r=$?
check "approve: and is skipped when no courier is among the hosts" test "$r $(grep -c 'h4: a Home Assistant OS host needs a deploy with the hardware token' <<<"$out")" = "0 1"
check "approve: make deploy passes NOTIFY= on, and only when it is given" \
  test "$(make -n deploy NOTIFY="email app" | grep -c -- '-a -N "email app"') $(make -n deploy NOTIFY= | grep -c -- '-N')" = "1 0"
asks() { make -n deploy "$@" 2>/dev/null | grep -c -- 'deploy.sh .*-a' || true; }
check "make deploy: a passkey is the default, and APPROVE=1 says the same" test "$(asks) $(asks APPROVE=1) $(asks MANIFEST_ONLY=1 HOSTS=h1)" = "1 1 1"
check "make deploy: TOKEN=1, SIGN_KEY= and AS_OWNER=1 take the hardware token" \
  test "$(asks TOKEN=1) $(asks SIGN_KEY=/k) $(asks AS_OWNER=1) $(make -n deploy SIGN_KEY=/k | grep -c -- '-k /k')" = "0 0 0 1"
check "make deploy: a TOKEN in the environment is not taken for it" test "$(TOKEN=secret asks)" = 1
check "make deploy: both at once is refused" test "$(make -n deploy APPROVE=1 TOKEN=1 2>&1 | grep -c 'choose one')" = 1

# The deploy.sh of origin/main takes over from the checkout's when they differ. (A manifest-only dry run: it needs no build.)
W=$D/own; mkdir -p "$W/tmp" "$W/first/deploy"
og() { git -c user.name=t -c user.email=t@example.org -c commit.gpgsign=false -c core.hooksPath=/dev/null -c init.defaultBranch=main "$@" >/dev/null 2>&1; }
cp deploy/deploy.sh deploy/owner-ssh.sh deploy/verify-commits.sh "$W/first/deploy/"
og init --bare "$W/origin"; og init "$W/first"; og -C "$W/first" add -A; og -C "$W/first" commit -m one; og -C "$W/first" push "$W/origin" HEAD:main
og clone -b main "$W/origin" "$W/checkout"
own() { TMPDIR=$W/tmp HERMES_BIN=$REPO/bin/hermes HERMES_RELEASE_KEY=$D/release.key bash "$W/checkout/deploy/deploy.sh" -M -a -n -m "$D/fleet-a.yaml" -c h2 "$@" 2>&1; }
left() { echo "$(find "$W/tmp" -mindepth 1 | wc -l) $(git -C "$W/checkout" worktree list | wc -l)"; }
out=$(own) && r=0 || r=$?
check "own script: the same one goes on by itself" test "$r $(grep -c 'takes over' <<<"$out") $(grep -c 'dry run, nothing changed' <<<"$out") $(left)" = "0 0 1 0 1"
# What ships is the commit that was checked, of both repositories, whatever the name origin/main says by then. Each has a commit `later`, without files.
og init "$W/infra"; mkdir "$W/infra/manifest"; cp "$D/fleet-a.yaml" "$W/infra/manifest/manifest.yaml"
og -C "$W/infra" add -A; og -C "$W/infra" commit -m checked
for r in checkout infra; do
  og -C "$W/$r" update-ref refs/remotes/origin/main HEAD
  git -C "$W/$r" -c user.name=t -c user.email=t@example.org commit-tree --no-gpg-sign -p HEAD -m later "$(git -C "$W/$r" hash-object -t tree -w /dev/null)" >"$W/later-$r"
done
mkdir -p "$W/bin"; cat > "$W/bin/git" <<EOF
#!/bin/sh
# origin/main moves to \`later\` just before deploy.sh reads the repository: the checkout's with the worktree, rootiest-infra's with the manifest.
case " \$* " in
  *" worktree add "*) "$(command -v git)" -C "$W/checkout" update-ref refs/remotes/origin/main "$(cat "$W/later-checkout")" ;;
  *" show "*) "$(command -v git)" -C "$W/infra" update-ref refs/remotes/origin/main "$(cat "$W/later-infra")" ;;
esac
exec "$(command -v git)" "\$@"
EOF
chmod +x "$W/bin/git"
own_infra() { # as own, with the manifest from a repository
  env -u HERMES_MANIFEST TMPDIR="$W/tmp" HERMES_BIN="$REPO/bin/hermes" HERMES_RELEASE_KEY="$D/release.key" HERMES_INFRA="$W/infra" \
    bash "$W/checkout/deploy/deploy.sh" -M -a -n -c h2 2>&1
}
shipped() { # the exit status, the two commits it named and the manifest's sum
  echo "$r $(grep -c 'from origin/main ([0-9a-f]* one)' <<<"$out") $(grep -c 'from rootiest-infra origin/main ([0-9a-f]* checked)' <<<"$out")" \
    "$(grep -c "manifest $(sha256sum "$D/fleet-a.yaml" | cut -c1-12) only to: " <<<"$out")"
}
at() { git -C "$W/$1" rev-parse refs/remotes/origin/main; }
out=$(PATH=$W/bin:$PATH own_infra) && r=0 || r=$?
check "own script: the checked commits are the ones that ship" test "$(shipped)" = "0 1 1 1"
check "own script: and origin/main did move meanwhile" test "$(at checkout) $(at infra)" = "$(cat "$W/later-checkout") $(cat "$W/later-infra")"
for r in checkout infra; do og -C "$W/$r" update-ref refs/remotes/origin/main HEAD; og -C "$W/$r" tag origin/main "$(cat "$W/later-$r")"; done
out=$(own_infra) && r=0 || r=$?
check "own script: the checked commits are the ones that ship, with a tag of the same name" test "$(shipped)" = "0 1 1 1"
og -C "$W/checkout" tag -d origin/main
# shellcheck disable=SC2016 # the script's text, not ours
sed -i 's/^REPO=$PWD$/&; echo "NEWER in $REPO"/' "$W/first/deploy/deploy.sh"
og -C "$W/first" commit -am two; og -C "$W/first" push "$W/origin" HEAD:main
out=$(own h2 h3) && r=0 || r=$?
check "own script: a checkout that was not pulled hands over to origin/main's" test "$r $(grep -c "^NEWER in $W/checkout\$" <<<"$out")" = "0 1"
check "own script: with the same arguments" grep -q 'only to: h2 h3 (canary: h2)' <<<"$out"
check "own script: to its end, and nothing is left behind" test "$(grep -c 'dry run, nothing changed' <<<"$out") $(left)" = "1 0 1"
out=$(own -w) && r=0 || r=$?
check "own script: -w keeps the checkout's" test "$r $(grep -c -e NEWER -e 'takes over' <<<"$out")" = "0 0"
sed -i 's/HERMES_DEPLOY_SRC/HERMES_OTHER/g' "$W/first/deploy/deploy.sh"
og -C "$W/first" commit -am three; og -C "$W/first" push "$W/origin" HEAD:main
out=$(own) && r=0 || r=$?
check "own script: one from before this is not handed to, and that is said" test "$r $(grep -c 'too old to take over' <<<"$out") $(left)" = "0 1 0 1"
mkdir -p "$W/precious/src"; touch "$W/precious/file"
out=$(HERMES_DEPLOY_SRC=$W/precious/src own -w) && r=0 || r=$?
check "own script: a folder nobody handed over is not taken for one, nor removed" test -f "$W/precious/file" -a -d "$W/precious/src"

# the changelog a Home Assistant OS host shows (deploy/changelog.sh)
G=$D/changes; mkdir -p "$G/deploy"; cp deploy/changelog.sh "$G/deploy/"
gg() { git -C "$G" -c user.name=t -c user.email=t@example.org -c commit.gpgsign=false -c core.hooksPath=/dev/null "$@" >/dev/null 2>&1; }
check "changelog: outside a git checkout there is none" test -z "$(GIT_CEILING_DIRECTORIES=$T "$G/deploy/changelog.sh")"
gg init -b main; gg commit --allow-empty -m "chore: start"
gg checkout -b feat/x; gg commit --allow-empty -m "wip"; gg checkout main
gg merge --no-ff feat/x -m "Merge pull request 'feat: it's | new' (#7) from feat/x into main"
out=$("$G/deploy/changelog.sh")
check "changelog: a merge is a section headed by its version alone, with the pull request's title" \
  test "$(head -3 <<<"$out")" = "$(printf "## %s\n\n- feat: it's | new (#7), %s" "$(git -C "$G" describe --always)" "$(git -C "$G" log -1 --date=short --format=%ad)")"
check "changelog: and the commits inside it are left out" test "$(grep -c '^## ' <<<"$out") $(grep -c wip <<<"$out")" = "2 0"
check "changelog: make build puts it in the binary" test "$(bin/hermes release changelog)" = "$(deploy/changelog.sh)"
cp Makefile "$G/"; gg tag v9; gg tag --no-sign -a -m v10 v10 # one of each kind
check "make build: the version is the commit" \
  grep -qF "main.version=$(git -C "$G" rev-parse --short HEAD) " < <(env -u VERSION -u MAKEFLAGS make -C "$G" -n build 2>/dev/null)

# Stopped, it takes the release back from the hosts: a signal to deploy.sh alone reaches `hermes release deploy`, and a closed terminal ends that as Ctrl-C does.
mkdir -p "$D/hang"
cat > "$D/hang/main.go" <<'EOF'
// A host that never answers an offered release, and writes down what it is asked.
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
)

func main() {
	f, _ := os.OpenFile(os.Args[1], os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	ln, err := net.Listen("tcp", "127.0.0.1:0") // any free port: another run of this test may be going on
	if err != nil {
		panic(err)
	}
	_ = os.WriteFile(os.Args[1]+".addr.new", []byte(ln.Addr().String()), 0o600)
	_ = os.Rename(os.Args[1]+".addr.new", os.Args[1]+".addr")
	panic(http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(f, r.Method)
		if r.Method == http.MethodPost {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}
	})))
}
EOF
go build -o "$D/hang/hang" "$D/hang/main.go"
"$D/hang/hang" "$D/hang/log" 2>/dev/null &
hang=$!
trap 'kill "$hang" 2>/dev/null || true; rm -rf "$T"' EXIT # a run that is cut off leaves no server behind
for _ in $(seq 100); do [ -s "$D/hang/log.addr" ] && break; sleep 0.1; done
proxy=http://$(cat "$D/hang/log.addr")
printf 'version: 1\nhosts:\n  h1: {tailnet: 100.64.0.77, role: witness, ssh: [a1]}\ndevices:\n  desk: {tailnet: 100.64.0.9}\nservices: {}\n%s\n' \
  'release: {site: hermes.example.org, hosts: [h1], from: [desk]}' > "$D/fleet-h.yaml"
# a tailnet address is not on this machine: the requests to it reach the server above as their proxy
asked() { for _ in $(seq 300); do grep -q "$1" "$D/hang/log" 2>/dev/null && return 0; sleep 0.1; done; return 1; }
HTTP_PROXY=$proxy HERMES_RELEASE_KEY=$D/release.key bash deploy/deploy.sh -w -a -m "$D/fleet-h.yaml" >"$D/hang/out" 2>&1 &
pid=$!
asked POST && kill -TERM "$pid"
wait "$pid" && r=0 || r=$?
check "approve: stopped by a signal, it takes the release back and fails" test "$r $(grep -c DELETE "$D/hang/log")" = "1 1"
: > "$D/hang/log"
HTTP_PROXY=$proxy bin/hermes release deploy --release-key "$D/release.key" --manifest "$D/fleet-h.yaml" h1 >"$D/hang/out" 2>&1 &
pid=$!
asked POST && kill -HUP "$pid"
wait "$pid" && r=0 || r=$?
check "approve: so does a closed terminal" test "$r $(grep -c DELETE "$D/hang/log")" = "1 1"
kill "$hang" 2>/dev/null || true
trap 'rm -rf "$T"' EXIT

# Without $HERMES_YK_KEY, the pinned yk-key asks gpg for the inserted card and looks it up in its database.
mkdir -p "$D/gpgbin"
printf '#!/bin/sh\ncase " $* " in *" --card-status "*) echo "serial:12345678:"; echo "fpr:%s::::" ;; *) exit 2 ;; esac\n' \
  AAAA1111BBBB2222CCCC3333DDDD4444EEEE5555 > "$D/gpgbin/gpg"
chmod +x "$D/gpgbin/gpg"
printf '[{"name": "test", "fingerprint": "AAAA1111BBBB2222CCCC3333DDDD4444EEEE5555", "serial": "12345678", "ssh-key": "%s"}]\n' "$K/owner" > "$D/cards.json"
pin_canary
if command -v jq >/dev/null; then
  out=$(YKDEFAULT=1 YK_KEY_DB=$D/cards.json PATH="$D/gpgbin:$PATH" deploy -n) && r=0 || r=$?
  check "sign key: by default the pinned yk-key names the inserted YubiKey's key" test "$r $(grep -c "inserted YubiKey's SSH key is $K/owner" <<<"$out")" = "0 1"
fi

rm -rf "$D/hosts"
out=$(YK="echo $K/other" deploy) && r=0 || r=$?
check "sign key: a canary that pins no keys still takes an unsigned manifest" test "$r $(all_have a1 a2 a3 && echo yes) $(grep -c 'pins no owner keys' <<<"$out")" = "0 yes 1"

# ---- deploy.sh -M: the manifest only, to the Hermes each host runs --------------------------------------------------------------------------
rm -rf "$D/hosts"
out=$(deploy) && r=0 || r=$?
check "manifest only: (a full deploy first)" test "$r $(all_have a1 a2 a3 && echo yes)" = "0 yes"
check "deploy: the end of a deploy says which manifest each host runs" \
  grep -q "in use: h1=$(sum12 "$D/fleet.yaml") h2=$(sum12 "$D/fleet.yaml") h3=$(sum12 "$D/fleet.yaml")" <<<"$out"
{ cat "$D/fleet.yaml"; echo '# one more line'; } > "$D/fleet2.yaml"
S2=$(sum12 "$D/fleet2.yaml")
mf() { sha256sum "$D/hosts/$1/.config/hermes/manifest.yaml" | cut -c1-12; }
rel() { find "$D/hosts/$1/.local/share/hermes/releases" -mindepth 1 -maxdepth 1 | wc -l; }

out=$(deploy -n -M -m "$D/fleet2.yaml") && r=0 || r=$?
check "manifest only: a dry run asks every host and changes nothing" \
  test "$r $(grep -c 'accepts it' <<<"$out") $(sum12 "$HERMES_LOCAL_MANIFEST") $(mf a1) $(find "$D/hosts" -path '*staging/manifest-*' | wc -l)" = "0 3 $(sum12 "$D/fleet.yaml") $(sum12 "$D/fleet.yaml") 0"

rm -f -- "$HERMES_LOCAL_BIN"; printf '#!/bin/sh\necho "hermes kept"\n' > "$HERMES_LOCAL_BIN"; chmod +x "$HERMES_LOCAL_BIN"
r1=$(restarts a1); rels=$(rel a1)
out=$(deploy -M -m "$D/fleet2.yaml") && r=0 || r=$?
check "manifest only: every host takes the new manifest" test "$r $(mf a1) $(mf a2) $(mf a3)" = "0 $S2 $S2 $S2"
check "manifest only: and keeps its release, none added" test "$(all_have a1 a2 a3 && echo yes) $(rel a1)" = "yes $rels"
# shellcheck disable=SC2329 # called through check
no_release() { ! grep -q '^deploy: hermes ' <<<"$out" && grep -q "^deploy: manifest $S2 only to: h1 h2 h3" <<<"$out"; }
check "manifest only: no release is built or shipped, and the deploy says so" no_release
check "manifest only: each daemon restarts once" test "$(restarts a1)" = "$((r1 + 1))"
check "manifest only: and the deploy confirms the manifest on each host" grep -q "in use: h1=$S2 h2=$S2 h3=$S2" <<<"$out"
check "manifest only: this workstation's manifest is replaced too" test "$(sum12 "$HERMES_LOCAL_MANIFEST")" = "$S2"
check "manifest only: this workstation's hermes is left alone" test "$("$HERMES_LOCAL_BIN" version)" = "hermes kept"

r1=$(restarts a1)
out=$(deploy -M -m "$D/fleet2.yaml") && r=0 || r=$?
check "manifest only: again, nothing restarts" test "$r $(restarts a1)" = "0 $r1"

{ cat "$D/fleet.yaml"; echo '# and another'; } > "$D/fleet3.yaml"
cat > "$D/oldhermes" <<'EOF2'
#!/bin/sh
case "$1" in version) echo "hermes old" ;; manifest) echo "hermes: field newer_thing not found" >&2; exit 1 ;; esac
EOF2
chmod +x "$D/oldhermes"
real=$(readlink -f "$D/hosts/a3/.local/share/hermes/current/hermes")
mv "$real" "$real.real"; cp "$D/oldhermes" "$real"
r1=$(restarts a1)
out=$(deploy -M -m "$D/fleet3.yaml") && r=0 || r=$?
check "manifest only: a host whose Hermes refuses the manifest stops the deploy before it signs or installs" \
  test "$r $(mf a1) $(restarts a1)" = "1 $S2 $r1"
check "manifest only: and names the host and why" grep -q 'h3: hermes old refuses it' <<<"$out"
check "manifest only: and says to deploy Hermes instead" grep -q 'Deploy Hermes with it instead' <<<"$out"
mv "$real.real" "$real"

rm -rf "$D/hosts/a2/.local/share/hermes"
out=$(deploy -M -m "$D/fleet3.yaml") && r=0 || r=$?
check "manifest only: a host with no Hermes stops the deploy too" test "$r $(mf a1)" = "1 $S2"
check "manifest only: and says to deploy Hermes there" grep -q 'h2: no Hermes is installed there' <<<"$out"

[ "$fail" = 0 ] && echo "deploy tests: all passed"
exit "$fail"
