#!/usr/bin/env bash
# selftest.sh: proves mqtt-users.py and mqtt-apply.sh against a throwaway Mosquitto 2 in Docker (skips when there is no Docker or image). Nothing real is touched.
set -eu
unset CDPATH # with it, cd prints the folder and $(cd … && pwd) gives two lines
here=$(cd "$(dirname "$0")" && pwd)
img=${MOSQUITTO_IMAGE:-eclipse-mosquitto:2.0}
docker image inspect "$img" >/dev/null 2>&1 || { echo "selftest: skipped (no $img image)"; exit 0; }
T=$(mktemp -d); port=$((20000 + RANDOM % 20000)); name=mqtt-selftest-$$
trap 'docker rm -f $name >/dev/null 2>&1 || true; rm -rf "$T"' EXIT
pass=0 fail=0
ok() { pass=$((pass + 1)); echo "  ok   $1"; }
bad() { fail=$((fail + 1)); echo "  FAIL $1"; }
check() { if eval "$2"; then ok "$1"; else bad "$1"; fi; }
mq() { docker run --rm --network host "$img" "$@"; }

# the broker as it is today: two users, one with the failover tree
docker run --rm -u $(id -u):$(id -g) -v "$T:/m" "$img" sh -c 'mosquitto_passwd -b -c /m/passwd failover failpw1234 && mosquitto_passwd -b /m/passwd rootiest adminpw1234' >/dev/null
printf 'user failover\ntopic readwrite rootiest/failover/#\nuser rootiest\ntopic readwrite #\n' >"$T/acl"
printf 'allow_anonymous false\npassword_file /m/passwd\nacl_file /m/acl\nlistener %s\n' "$port" >"$T/mosquitto.conf"
chmod 755 "$T"; chmod 644 "$T/passwd" "$T/acl" "$T/mosquitto.conf"
docker run -d --name $name --network host -v "$T:/m" "$img" mosquitto -c /m/mosquitto.conf >/dev/null
sleep 1.5

echo "make and apply the users"
python3 "$here/mqtt-users.py" --out "$T/out" --private "$T/private.json" atlas heracles hestia >/dev/null
check "the private file is mode 0600" '[ "$(stat -c %a "$T/private.json")" = 600 ]'
check "no password is in the files that go to the broker" '! grep -q "$(python3 -c "import json;print(list(json.load(open(\"$T/private.json\")).values())[0])")" "$T/out/passwd.add" "$T/out/acl.add"'
u=hermes-atlas; pw=$(python3 -c "import json;print(json.load(open('$T/private.json'))['$u'])")
check "before: the new user is refused" '! mq mosquitto_pub -p $port -u $u -P "$pw" -t rootiest/failover/alert -m x -q 1 >/dev/null 2>&1'
cp -r "$here/mqtt-apply.sh" "$T/out/"
bash "$T/out/mqtt-apply.sh" --passwd "$T/passwd" --acl "$T/acl" --no-reload >"$T/apply.log" 2>&1 && ok "apply succeeds" || { bad "apply succeeds"; cat "$T/apply.log"; }
check "the old users are untouched" 'grep -q "^failover:" "$T/passwd" && grep -q "^rootiest:" "$T/passwd" && grep -q "^user failover" "$T/acl"'
check "backups were made" 'ls "$T"/passwd.bak-hermes-* "$T"/acl.bak-hermes-* >/dev/null'
docker kill -s HUP $name >/dev/null; sleep 1.5

echo "what the new users may do (a privileged listener sees what reaches the broker)"
mq mosquitto_sub -p $port -u rootiest -P adminpw1234 -t '#' -v -W 6 >"$T/seen" 2>&1 &
sub=$!; sleep 1.5
mq mosquitto_pub -p $port -u $u -P "$pw" -t rootiest/failover/alert -m "from-atlas" -q 1 >/dev/null 2>&1 && ok "hermes-atlas publishes the alert topic" || bad "hermes-atlas publishes the alert topic"
mq mosquitto_pub -p $port -u $u -P "$pw" -t rootiest/failover/request -m "forged-request" -q 1 >/dev/null 2>&1 || true
mq mosquitto_pub -p $port -u $u -P "$pw" -t rootiest/failover/reply/abc -m "forged-allow" -q 1 >/dev/null 2>&1 || true
mq mosquitto_pub -p $port -u $u -P "wrong-password" -t rootiest/failover/alert -m "wrong-pw" -q 1 >/dev/null 2>&1 && bad "a wrong password is refused" || ok "a wrong password is refused"
mq mosquitto_pub -p $port -u failover -P failpw1234 -t rootiest/failover/request -m "real-request" -q 1 >/dev/null 2>&1 && ok "failover still works" || bad "failover still works"
# a Hermes user must not be able to listen either
if mq mosquitto_sub -p $port -u $u -P "$pw" -t 'rootiest/failover/#' -C 1 -W 3 >"$T/hsub" 2>&1; then bad "hermes-atlas cannot subscribe"; else ok "hermes-atlas cannot subscribe (nothing received)"; fi
wait $sub || true
check "the alert reached the broker" 'grep -q "from-atlas" "$T/seen"'
check "a forged request did not" '! grep -q "forged-request" "$T/seen"'
check "a forged reply did not" '! grep -q "forged-allow" "$T/seen"'
check "the real failover user's request did" 'grep -q "real-request" "$T/seen"'

echo "what the apply script must refuse"
rm -rf "$T/bad" && mkdir "$T/bad" && cp "$here/mqtt-apply.sh" "$T/bad/"
cp "$T/passwd" "$T/p2"; cp "$T/acl" "$T/a2"
cp "$T/out/passwd.add" "$T/out/acl.add" "$T/bad/"
check "a second run (the users exist) is refused and changes nothing" '! bash "$T/bad/mqtt-apply.sh" --passwd "$T/passwd" --acl "$T/acl" --no-reload >/dev/null 2>&1 && cmp -s "$T/p2" "$T/passwd" && cmp -s "$T/a2" "$T/acl"'
python3 "$here/mqtt-users.py" --out "$T/bad" --private "$T/private2.json" other >/dev/null
printf 'user hermes-other\ntopic readwrite #\n' >"$T/bad/acl.add"
check "an ACL that grants readwrite on everything is refused" '! bash "$T/bad/mqtt-apply.sh" --passwd "$T/p2" --acl "$T/a2" --no-reload >/dev/null 2>&1'
printf '\nuser hermes-other\ntopic write rootiest/failover/alert\nuser rootiest\ntopic readwrite #\n' >"$T/bad/acl.add"
check "an ACL with an extra user is refused" '! bash "$T/bad/mqtt-apply.sh" --passwd "$T/p2" --acl "$T/a2" --no-reload >/dev/null 2>&1'
python3 "$here/mqtt-users.py" --out "$T/bad" --private "$T/private3.json" another >/dev/null
sed -i 's/^hermes-another:\$7\$101\$/hermes-another:$6$101$/' "$T/bad/passwd.add"
check "a passwd line that is not a PBKDF2 hash of the right shape is refused" '! bash "$T/bad/mqtt-apply.sh" --passwd "$T/p2" --acl "$T/a2" --no-reload >/dev/null 2>&1'
python3 "$here/mqtt-users.py" --out "$T/bad" --private "$T/private4.json" another >/dev/null
sed -i 's/^hermes-another:/admin:/' "$T/bad/passwd.add"
check "a passwd line for a user that is not a hermes- user is refused" '! bash "$T/bad/mqtt-apply.sh" --passwd "$T/p2" --acl "$T/a2" --no-reload >/dev/null 2>&1'
check "nothing was changed by the refusals" 'cmp -s "$T/p2" "$T/passwd" && cmp -s "$T/a2" "$T/acl" && ! grep -q another "$T/p2" "$T/a2"'
echo "when the broker does not come up cleanly the old files must come back"
mkdir -p "$T/shim"
fresh() { rm -rf "$T/u" && mkdir "$T/u" && cp "$here/mqtt-apply.sh" "$T/u/" && python3 "$here/mqtt-users.py" --out "$T/u" --private "$T/u.json.$RANDOM" newhost >/dev/null; rm -f "$T"/u.json.*; printf 'failover:old\nrootiest:old\n' >"$T/p3"; printf 'user failover\ntopic readwrite rootiest/failover/#\n' >"$T/a3"; cp "$T/p3" "$T/p3.orig"; cp "$T/a3" "$T/a3.orig"; }
shim() { printf '#!/bin/sh\n%s\n' "$2" >"$T/shim/$1"; chmod +x "$T/shim/$1"; }
rm -f "$T/shim"/*
fresh; shim systemctl 'case "$1" in reload) exit 1;; esac; exit 0'
check "a reload that fails puts the old files back" '! PATH="$T/shim:$PATH" bash "$T/u/mqtt-apply.sh" --passwd "$T/p3" --acl "$T/a3" >/dev/null 2>&1 && cmp -s "$T/p3" "$T/p3.orig" && cmp -s "$T/a3" "$T/a3.orig"'
fresh; shim systemctl 'case "$1" in is-active) exit 3;; esac; exit 0'
check "a broker that is not active afterwards puts the old files back" '! PATH="$T/shim:$PATH" bash "$T/u/mqtt-apply.sh" --passwd "$T/p3" --acl "$T/a3" >/dev/null 2>&1 && cmp -s "$T/p3" "$T/p3.orig" && cmp -s "$T/a3" "$T/a3.orig"'
fresh; shim systemctl 'exit 0'; shim journalctl 'echo "mosquitto: Error: Invalid ACL line"'
check "a problem in the broker's log after the reload puts the old files back" '! PATH="$T/shim:$PATH" bash "$T/u/mqtt-apply.sh" --passwd "$T/p3" --acl "$T/a3" >/dev/null 2>&1 && cmp -s "$T/p3" "$T/p3.orig" && cmp -s "$T/a3" "$T/a3.orig"'
fresh; shim systemctl 'exit 0'; shim journalctl 'echo "mosquitto: reloaded"'
check "a clean reload keeps the new users" 'PATH="$T/shim:$PATH" bash "$T/u/mqtt-apply.sh" --passwd "$T/p3" --acl "$T/a3" >/dev/null 2>&1 && grep -q "^hermes-newhost:" "$T/p3" && grep -q "^user hermes-newhost$" "$T/a3" && grep -q "^failover:old" "$T/p3"'
if [ "$(id -u)" != 0 ]; then
  chmod 444 "$T/p3"
  check "files it cannot write are refused with a clear message" 'out=$(bash "$T/u/mqtt-apply.sh" --passwd "$T/p3" --acl "$T/a3" 2>&1) && false; printf "%s" "$out" | grep -q "run it with sudo"'
fi
echo "selftest: $pass passed, $fail failed"
[ "$fail" = 0 ]
