#!/usr/bin/env bash
# Tests deploy/restic/s3env.sh (hermes #249): a native-B2 .env becomes an S3 one with the same bucket, path, keys and
# password; an .env already on S3 passes through unchanged; an .env it cannot convert fails and is not half-written.
set -u
cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)" || exit 1
pass=0; fail=0
ok() { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $1" >&2; }
expect() { [ "$2" = "$3" ] && ok || bad "$1: want '$3', got '$2'"; }

T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
ep=https://s3.us-east-005.backblazeb2.com
printf 'RESTIC_REPOSITORY=b2:rootiest-backups:hestia\nB2_ACCOUNT_ID=0051234\nB2_ACCOUNT_KEY=K005a=b/c\nRESTIC_PASSWORD=abc123\nRESTIC_TIMEOUT_LS=900\n' > "$T/b2.env"

# a native-B2 .env is converted; a trailing slash on the endpoint is dropped
bash deploy/restic/s3env.sh "$ep/" < "$T/b2.env" > "$T/s3.env"; expect "convert exits 0" "$?" 0
expect "repository" "$(grep '^RESTIC_REPOSITORY=' "$T/s3.env")" "RESTIC_REPOSITORY=s3:$ep/rootiest-backups/hestia"
expect "key id" "$(grep '^AWS_ACCESS_KEY_ID=' "$T/s3.env")" "AWS_ACCESS_KEY_ID=0051234"
expect "key (an = and / in it kept)" "$(grep '^AWS_SECRET_ACCESS_KEY=' "$T/s3.env")" "AWS_SECRET_ACCESS_KEY=K005a=b/c"
expect "password kept" "$(grep '^RESTIC_PASSWORD=' "$T/s3.env")" "RESTIC_PASSWORD=abc123"
expect "other lines kept" "$(grep '^RESTIC_TIMEOUT_LS=' "$T/s3.env")" "RESTIC_TIMEOUT_LS=900"
expect "no B2 names left" "$(grep -c '^B2_' "$T/s3.env")" 0
expect "same line count" "$(wc -l < "$T/s3.env")" "$(wc -l < "$T/b2.env")"

# an .env already on S3 passes through unchanged
bash deploy/restic/s3env.sh "$ep" < "$T/s3.env" > "$T/again.env"; expect "rerun exits 0" "$?" 0
cmp -s "$T/s3.env" "$T/again.env" && ok || bad "an S3 .env changed on a second pass"

# a repository with a nested path keeps all of it
printf 'RESTIC_REPOSITORY=b2:bkt:a/b\nB2_ACCOUNT_ID=i\nB2_ACCOUNT_KEY=k\n' | bash deploy/restic/s3env.sh "$ep" > "$T/nested.env"
expect "nested path" "$(grep '^RESTIC_REPOSITORY=' "$T/nested.env")" "RESTIC_REPOSITORY=s3:$ep/bkt/a/b"

# an .env without keys, or with a repository it cannot read, fails
printf 'RESTIC_REPOSITORY=b2:bkt:hestia\nRESTIC_PASSWORD=x\n' | bash deploy/restic/s3env.sh "$ep" > /dev/null 2>&1; expect "no keys fails" "$?" 1
printf 'RESTIC_REPOSITORY=b2:nobucketpath\nB2_ACCOUNT_ID=i\nB2_ACCOUNT_KEY=k\n' | bash deploy/restic/s3env.sh "$ep" > /dev/null 2>&1; expect "bad repository fails" "$?" 1
bash deploy/restic/s3env.sh > /dev/null 2>&1 < /dev/null; [ "$?" -ne 0 ] && ok || bad "no endpoint should fail"

echo "restic-s3env: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
