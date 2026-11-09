#!/usr/bin/env bash
# s3env.sh <endpoint>: a host's .env on stdin, the same .env on stdout with the repository moved from restic's native B2
# backend to B2's S3-compatible API (hermes #249). The native backend's B2 library stalls with no error until the step's
# time limit kills it; restic's own documentation recommends the S3 API for B2. Same bucket, same objects, same layout:
# only the way restic reaches them changes.
#   RESTIC_REPOSITORY=b2:<bucket>:<path>  ->  RESTIC_REPOSITORY=s3:<endpoint>/<bucket>/<path>
#   B2_ACCOUNT_ID=<id>                     ->  AWS_ACCESS_KEY_ID=<id>
#   B2_ACCOUNT_KEY=<key>                   ->  AWS_SECRET_ACCESS_KEY=<key>
# Every other line passes through unchanged, and an .env already on S3 comes out as it went in. Values are never printed
# anywhere but stdout. Exits 1 if the result has no S3 repository and both AWS keys (an .env it cannot convert).
set -euo pipefail
ep=${1:?usage: s3env.sh <endpoint, e.g. https://s3.us-east-005.backblazeb2.com> < .env > .env.new}
ep=${ep%/}
awk -v ep="$ep" '
  function val(s) { return substr(s, index(s, "=") + 1) }
  /^RESTIC_REPOSITORY=b2:/ {
    r = substr(val($0), 4); i = index(r, ":")
    if (i == 0) { print "s3env: cannot read the bucket from RESTIC_REPOSITORY" > "/dev/stderr"; bad = 1; next }
    print "RESTIC_REPOSITORY=s3:" ep "/" substr(r, 1, i - 1) "/" substr(r, i + 1); repo = 1; next
  }
  /^RESTIC_REPOSITORY=s3:/ { print; repo = 1; next }
  /^B2_ACCOUNT_ID=/ { print "AWS_ACCESS_KEY_ID=" val($0); id = 1; next }
  /^B2_ACCOUNT_KEY=/ { print "AWS_SECRET_ACCESS_KEY=" val($0); key = 1; next }
  /^AWS_ACCESS_KEY_ID=/ { print; id = 1; next }
  /^AWS_SECRET_ACCESS_KEY=/ { print; key = 1; next }
  { print }
  END {
    if (bad || !repo || !id || !key) { print "s3env: no S3 repository and keys in the result" > "/dev/stderr"; exit 1 }
  }
'
