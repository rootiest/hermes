#!/usr/bin/env bash
# Tests deploy/haos/install-haos.sh in a sandbox: a stub `ha` that keeps the add-on's installed version and state in files, a stub curl that answers
# /healthz as the add-on would once it runs, and real hermes binaries of different versions.
set -eu
unset CDPATH
cd -- "$(dirname -- "$0")/.." || exit 1
REPO=$PWD
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
fail=0
ok() { printf 'ok   %s\n' "$1"; }
bad() { printf 'FAIL %s\n' "$1" >&2; fail=1; }
check() { # description, command...
  local d=$1; shift
  if "$@"; then ok "$d"; else bad "$d"; fi
}

notes=$(printf '## h2\n\n- something new\n' | base64 -w0)
go build -o "$T/hermes-h1" -ldflags "-X main.version=h1" ./cmd/hermes
go build -o "$T/hermes-h2" -ldflags "-X main.version=h2 -X main.changelog=$notes" ./cmd/hermes
unset SUPERVISOR_TOKEN
cat > "$T/m1.yaml" <<'EOF'
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness}
  talos: {tailnet: 100.64.0.9, role: standalone, platform: haos, heartbeat_port: 8098}
EOF
sed 's/role: witness}/role: witness, ram_mb: 1}/' "$T/m1.yaml" >"$T/m2.yaml"

# The stub Supervisor. $T/sup/version: the installed version (absent: not installed); $T/sup/state: started or stopped. install and update take the
# version from /addons/hermes/config.yaml, as a build would; $T/sup/build-fails makes them fail. Every call is logged.
mkdir -p "$T/bin" "$T/sup" "$T/addons" "$T/home"
cat > "$T/bin/ha" <<EOF
#!/bin/sh
echo "\$*" >> "$T/ha.log"
S=$T/sup
want() { sed -n 's/^version: "\(.*\)"\$/\1/p' "$T/addons/hermes/config.yaml"; }
case "\$1 \$2" in
  "store reload") exit 0 ;;
  "apps info")
    if [ -f \$S/version ]; then printf '{"result":"ok","data":{"version":"%s","state":"%s"}}\n' "\$(cat \$S/version)" "\$(cat \$S/state)"
    else printf '{"result":"ok","data":{"version":null,"state":"unknown"}}\n'; fi ;;
  "apps install"|"apps update")
    [ -f \$S/build-fails ] && exit 1
    want > \$S/version; [ "\$2" = install ] && echo stopped > \$S/state; [ "\$2" = update ] && echo started > \$S/state; exit 0 ;;
  "apps start"|"apps restart") echo started > \$S/state ;;
  "apps stop") echo stopped > \$S/state ;;
  "apps logs") echo "a log line" ;;
esac
exit 0
EOF
# curl: /healthz answers as the add-on runs: its installed version, with the manifest in its home, while started; $T/unhealthy makes it say no
cat > "$T/bin/curl" <<EOF
#!/bin/sh
case "\$*" in
  *homeassistant/update_entity*) { echo "\$*"; cat; } >> "$T/core.log"; [ ! -f "$T/core-fails" ]; exit ;;
esac
[ -f "$T/unhealthy" ] && exit 7
[ "\$(cat "$T/sup/state" 2>/dev/null)" = started ] || exit 7
m=\$(sha256sum "$T/home/.config/hermes/manifest.yaml" | cut -c1-12)
printf '{\n  "ok": true,\n  "version": "%s",\n  "manifest": "%s"\n}\n' "\$(cat "$T/sup/version")" "\$m"
EOF
chmod +x "$T/bin/"*

# run VERSION MANIFEST [MANIFEST_ONLY] [sha]: stage and run the installer; echoes its output, returns its status
run() {
  local v=$1 mf=$2 only=${3:-0} sha=${4:-} stage=$T/stage-$RANDOM
  mkdir -p "$stage"
  cp "$REPO/deploy/haos/install-haos.sh" "$stage/"
  cp "$mf" "$stage/manifest.yaml"
  if [ "$only" != 1 ]; then
    cp "$T/hermes-$v" "$stage/hermes"
    cp "$REPO/deploy/haos/config.yaml" "$REPO/deploy/haos/Dockerfile" "$stage/"
  fi
  PATH="$T/bin:$PATH" HA="$T/bin/ha" CURL="$T/bin/curl" HAOS_ADDON_DIR="$T/addons/hermes" HAOS_HOME="$T/home" HAOS_BIN_DIR="$T/usrbin" HEALTH_WAIT=3 \
    MANIFEST_ONLY=$only VERSION=$v SHA256=${sha:-$(sha256sum "$T/hermes-$v" | cut -d' ' -f1)} HEARTBEAT_PORT=8098 \
    bash "$stage/install-haos.sh" 2>&1
}
sup() { cat "$T/sup/$1" 2>/dev/null; }
sum() { sha256sum "$1" | cut -c1-12; }

# 1. a bad checksum changes nothing
out=$(run h1 "$T/m1.yaml" 0 deadbeef) && r=0 || r=$?
check "a bad checksum is refused" test "$r" != 0
check "  and nothing is installed" test ! -e "$T/addons/hermes" -a ! -e "$T/sup/version"

# 2. first install
out=$(run h1 "$T/m1.yaml") && r=0 || r=$?
check "first install succeeds" test "$r" = 0
check "  the add-on folder holds the release" test "$("$T/addons/hermes/hermes" version)" = "hermes h1"
check "  config.yaml carries the version and port" grep -q '^version: "h1"$' "$T/addons/hermes/config.yaml"
check "  and the watchdog's port" grep -q 'tcp://\[HOST\]:8098' "$T/addons/hermes/config.yaml"
check "  the Supervisor installed and started it" test "$(sup version) $(sup state)" = "h1 started"
check "  the manifest is in the add-on's home" cmp -s "$T/m1.yaml" "$T/home/.config/hermes/manifest.yaml"
check "  a copy of the release is kept for checks" test "$("$T/home/.local/share/hermes/current/hermes" version)" = "hermes h1"
check "  it reports the manifest in use" grep -q "^install: hermes h1 reports manifest $(sum "$T/m1.yaml") in use$" <<<"$out"
# shellcheck disable=SC2016 # expanded when it runs
printf '#!/bin/sh\necho "$HOME $*"\n' >"$T/echo-home"; chmod +x "$T/echo-home"
mv "$T/addons/hermes/hermes" "$T/real"; cp "$T/echo-home" "$T/addons/hermes/hermes"
check "  hermes is a command that runs it in the add-on's home" test "$("$T/usrbin/hermes" devices 'a b')" = "$T/home devices a b"
mv "$T/real" "$T/addons/hermes/hermes"
rm "$T/usrbin/hermes"; echo mine >"$T/usrbin/hermes" # somebody else's command

# 3. update to a new version and manifest
: > "$T/ha.log"
check "  a binary without a changelog leaves none" test ! -e "$T/addons/hermes/CHANGELOG.md"
check "  and without the Supervisor's token Home Assistant is not asked" test ! -e "$T/core.log"
out=$(SUPERVISOR_TOKEN=s3cret run h2 "$T/m2.yaml") && r=0 || r=$?
check "an update succeeds" test "$r" = 0
check "  a hermes command that is not the installer's is left alone" test "$(cat "$T/usrbin/hermes")" = mine
rm "$T/usrbin/hermes"
check "  Home Assistant is asked to look at the version again" grep -q 'update.hermes_update' "$T/core.log"
check "  with the token on stdin, not on the command line" test "$(grep -c '^header = "Authorization: Bearer s3cret"$' "$T/core.log") $(grep -c s3cret "$T/core.log")" = "1 1"
check "  the changelog from the binary is in the add-on's folder" test "$(head -1 "$T/addons/hermes/CHANGELOG.md")" = "## h2"
check "  through ha apps update" grep -q '^apps update local_hermes' "$T/ha.log"
check "  the add-on runs h2 on the new manifest" test "$(sup version)" = h2
check "  the manifest is replaced, the old one kept" test "$(sum "$T/home/.config/hermes/manifest.yaml") $(sum "$T/home/.config/hermes/manifest.yaml.bak")" = "$(sum "$T/m2.yaml") $(sum "$T/m1.yaml")"

# 4. the same release and manifest again: only a restart
: > "$T/ha.log"
rm -f "$T/core.log"
out=$(SUPERVISOR_TOKEN=s3cret run h2 "$T/m2.yaml") && r=0 || r=$?
check "the same release again restarts it" test "$r" = 0
check "  and puts back a link that is gone" test "$(readlink "$T/usrbin/hermes")" = "$T/home/bin/hermes"
check "  and Home Assistant has nothing to look at" test ! -e "$T/core.log"
check "  without an update" bash -c "! grep -q 'apps update' '$T/ha.log' && grep -q '^apps restart' '$T/ha.log'"

# 5. a manifest-only install of the manifest in use does nothing
: > "$T/ha.log"
out=$(run h2 "$T/m2.yaml" 1) && r=0 || r=$?
check "a manifest-only install of the same manifest succeeds" test "$r" = 0
check "  and touches nothing" bash -c "! grep -qE 'apps (update|restart|install)' '$T/ha.log'"
check "  and says so" grep -q 'nothing to do, not restarted' <<<"$out"

# 6. a manifest-only install of another manifest restarts it on that one
out=$(run h2 "$T/m1.yaml" 1) && r=0 || r=$?
check "a manifest-only install of another manifest succeeds" test "$r" = 0
check "  it runs that manifest" grep -q "reports manifest $(sum "$T/m1.yaml") in use" <<<"$out"

# 7. an update that never turns healthy is rolled back to the version and manifest before it
touch "$T/unhealthy" "$T/core-fails"
out=$(SUPERVISOR_TOKEN=s3cret run h1 "$T/m2.yaml") && r=0 || r=$?
rm -f "$T/unhealthy" "$T/core-fails"
check "an unhealthy update fails" test "$r" != 0
check "  Home Assistant is asked after a rollback too, and need not answer" grep -q 'Home Assistant was not told' <<<"$out"
check "  it says it rolls back" grep -q 'install: rolling back' <<<"$out"
check "  the add-on folder is back on h2" test "$("$T/addons/hermes/hermes" version)" = "hermes h2"
check "  the Supervisor is back on h2" test "$(sup version)" = h2
check "  the manifest is back" cmp -s "$T/m1.yaml" "$T/home/.config/hermes/manifest.yaml"
check "  the release copy is back" test "$("$T/home/.local/share/hermes/current/hermes" version)" = "hermes h2"

# 8. a build the Supervisor refuses is rolled back too
touch "$T/sup/build-fails"
out=$(run h1 "$T/m1.yaml") && r=0 || r=$?
rm -f "$T/sup/build-fails"
check "a refused build fails" test "$r" != 0
check "  and the add-on folder is back on h2" test "$("$T/addons/hermes/hermes" version)" = "hermes h2"

# 9. a host that pins owner keys takes no unsigned manifest
ssh-keygen -q -t ed25519 -N '' -f "$T/owner" >/dev/null
cp "$T/owner.pub" "$T/home/.config/hermes/owner.keys"
out=$(run h2 "$T/m2.yaml") && r=0 || r=$?
check "an unsigned manifest is refused where owner keys are pinned" test "$r" != 0
check "  saying so" grep -q 'not signed' <<<"$out"

# 10. a signed manifest installs where those keys are pinned
"$T/hermes-h2" manifest sign --key "$T/owner" --out "$T/m2.yaml.sig" "$T/m2.yaml" >/dev/null 2>&1
signed_run() {
  local stage=$T/stage-$RANDOM
  mkdir -p "$stage"
  cp "$REPO/deploy/haos/install-haos.sh" "$T/hermes-h2" "$REPO/deploy/haos/config.yaml" "$REPO/deploy/haos/Dockerfile" "$stage/"
  mv "$stage/hermes-h2" "$stage/hermes"
  cp "$T/m2.yaml" "$stage/manifest.yaml"; cp "$T/m2.yaml.sig" "$stage/manifest.yaml.sig"
  PATH="$T/bin:$PATH" HA="$T/bin/ha" CURL="$T/bin/curl" HAOS_ADDON_DIR="$T/addons/hermes" HAOS_HOME="$T/home" HAOS_BIN_DIR="$T/usrbin" HEALTH_WAIT=3 \
    VERSION=h2 SHA256="$(sha256sum "$T/hermes-h2" | cut -d' ' -f1)" HEARTBEAT_PORT=8098 bash "$stage/install-haos.sh" 2>&1
}
out=$(signed_run) && r=0 || r=$?
check "a signed manifest installs where the owner keys are pinned" test "$r" = 0
check "  with its signature" cmp -s "$T/m2.yaml.sig" "$T/home/.config/hermes/manifest.yaml.sig"

# 11. pin-on-host.sh pins keys in the add-on's home and restarts the add-on through the Supervisor
rm -f "$T/home/.config/hermes/owner.keys"
pstage=$T/pin-stage; mkdir -p "$pstage"
cp "$REPO/deploy/pin-on-host.sh" "$pstage/"; cp "$T/owner.pub" "$pstage/owner.keys"
: > "$T/ha.log"
out=$(HERMES_HAOS=1 HA="$T/bin/ha" CURL="$T/bin/curl" HAOS_HOME="$T/home" HEARTBEAT_PORT=8098 HEALTH_WAIT=3 bash "$pstage/pin-on-host.sh" 2>&1) && r=0 || r=$?
check "pin-on-host.sh pins on a Home Assistant OS host" test "$r" = 0
check "  in the add-on's home" cmp -s "$T/owner.pub" "$T/home/.config/hermes/owner.keys"
check "  restarting the add-on" grep -q '^apps restart local_hermes' "$T/ha.log"

if [ "$fail" != 0 ]; then echo "install-haos: FAILED" >&2; exit 1; fi
echo "install-haos: all passed"
