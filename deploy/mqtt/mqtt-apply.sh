#!/usr/bin/env bash
# mqtt-apply.sh [--passwd FILE] [--acl FILE] [--no-reload]   (run as root on the broker host, from the directory that holds passwd.add and acl.add)
#
# Adds the Hermes broker users that mqtt-users.py made to Mosquitto's password and ACL files, and reloads the broker. It takes ONLY lines of the exact
# shape mqtt-users.py writes (a user with a PBKDF2 hash; "user hermes-X" followed by "topic write <the alert topic>"), whatever the data files hold, so a
# tampered file cannot grant anything else. It refuses if a user already exists, backs both files up first, and puts them back if the broker does not come
# up cleanly after the reload. Existing users are not touched.
set -eu
unset CDPATH # with it, cd prints the folder and $(cd … && pwd) gives two lines
PASSWD=/etc/mosquitto/passwd ACL=/etc/mosquitto/acl.failover RELOAD=1
while [ $# -gt 0 ]; do
  case $1 in
    --passwd) PASSWD=$2; shift 2 ;;
    --acl) ACL=$2; shift 2 ;;
    --no-reload) RELOAD=0; shift ;;
    *) echo "mqtt-apply: unknown option $1" >&2; exit 2 ;;
  esac
done
here=$(cd "$(dirname "$0")" && pwd)
[ -w "$PASSWD" ] && [ -w "$ACL" ] || { echo "mqtt-apply: cannot write $PASSWD and $ACL: run it with sudo" >&2; exit 1; }
[ -r "$here/passwd.add" ] && [ -r "$here/acl.add" ] || { echo "mqtt-apply: passwd.add and acl.add must be next to this script" >&2; exit 1; }

# 1. only what mqtt-users.py writes
pw_re='^hermes-[a-z][a-z0-9-]*:\$7\$101\$[A-Za-z0-9+/]{16}\$[A-Za-z0-9+/]{86}==$'
users=$(grep -v '^[[:space:]]*$' "$here/passwd.add" | while IFS= read -r l; do
  printf '%s\n' "$l" | grep -Eq "$pw_re" || { echo "mqtt-apply: a line in passwd.add is not a Hermes user with a hash" >&2; exit 1; }
  printf '%s\n' "${l%%:*}"
done) || exit 1
[ -n "$users" ] || { echo "mqtt-apply: passwd.add has no users" >&2; exit 1; }
topic=$(sed -n 's/^topic write //p' "$here/acl.add" | sort -u)
[ "$(printf '%s\n' "$topic" | wc -l)" = 1 ] && printf '%s' "$topic" | grep -Eq '^[A-Za-z0-9_/-]+$' || { echo "mqtt-apply: acl.add must grant one plain topic" >&2; exit 1; }
acl_users=$(sed -n 's/^user //p' "$here/acl.add")
[ "$acl_users" = "$users" ] || { echo "mqtt-apply: acl.add and passwd.add name different users" >&2; exit 1; }
if grep -v -E '^[[:space:]]*$|^user hermes-[a-z][a-z0-9-]*$|^topic write [A-Za-z0-9_/-]+$' "$here/acl.add" | grep -q .; then
  echo "mqtt-apply: acl.add holds something other than write-only Hermes users" >&2; exit 1
fi

# 2. none exists yet
for u in $users; do
  if cut -d: -f1 "$PASSWD" | grep -qx "$u"; then echo "mqtt-apply: $u is already a broker user; nothing was changed" >&2; exit 1; fi
  if grep -qx "user $u" "$ACL"; then echo "mqtt-apply: $u is already in the ACL; nothing was changed" >&2; exit 1; fi
done

# 3. back up, append, reload, check, and undo on failure
ts=$(date +%Y%m%d%H%M%S)
cp -p "$PASSWD" "$PASSWD.bak-hermes-$ts"
cp -p "$ACL" "$ACL.bak-hermes-$ts"
undo() {
  cp -p "$PASSWD.bak-hermes-$ts" "$PASSWD"; cp -p "$ACL.bak-hermes-$ts" "$ACL"
  [ "$RELOAD" = 1 ] && systemctl reload mosquitto || true
  echo "mqtt-apply: put the old files back" >&2
}
[ -z "$(tail -c1 "$PASSWD")" ] || echo >>"$PASSWD"
[ -z "$(tail -c1 "$ACL")" ] || echo >>"$ACL"
grep -v '^[[:space:]]*$' "$here/passwd.add" >>"$PASSWD"
grep -v '^[[:space:]]*$' "$here/acl.add" | sed 's/^user /\nuser /' >>"$ACL"
if [ "$RELOAD" = 1 ]; then
  since=$(date '+%Y-%m-%d %H:%M:%S')
  if ! systemctl reload mosquitto; then undo; exit 1; fi
  sleep 2
  if ! systemctl is-active --quiet mosquitto; then undo; exit 1; fi
  if journalctl -u mosquitto --since "$since" --no-pager 2>/dev/null | grep -qiE 'error|invalid|unable|denied.*acl'; then
    echo "mqtt-apply: the broker logged a problem after the reload:" >&2
    journalctl -u mosquitto --since "$since" --no-pager | tail -5 >&2
    undo; exit 1
  fi
fi
echo "mqtt-apply: added $(printf '%s\n' "$users" | wc -l) users ($(printf '%s' "$users" | tr '\n' ' ')), each may only write $topic"
echo "mqtt-apply: backups: $PASSWD.bak-hermes-$ts and $ACL.bak-hermes-$ts"
