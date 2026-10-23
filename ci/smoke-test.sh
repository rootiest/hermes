#!/usr/bin/env bash
# Copyright (C) 2026 Rootiest
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Smoke test for the CI image. Run inside it:
#   docker run --rm -i <image> bash -s < ci/smoke-test.sh
# Exits non-zero if a required tool is missing or a cache is cold.
failed=0
check() {
    local desc=$1
    shift
    # </dev/null: this script is itself fed on stdin (bash -s), so no child may read from it.
    if "$@" >/dev/null 2>&1 </dev/null; then
        printf 'ok    %s\n' "$desc"
    else
        printf 'FAIL  %s\n' "$desc" >&2
        failed=1
    fi
}

check "go is 1.27.1"                bash -c 'go version | grep -q "go1\.27\.1 "'
check "gofmt"                       bash -c 'echo "package x" | gofmt'
check "node is 24.x"                bash -c 'node --version | grep -q "^v24\."'
check "git"                         git --version
check "shellcheck is 0.11.0"        bash -c 'shellcheck --version | grep -q "^version: 0\.11\.0$"'
check "jq"                          jq --version
check "module cache is warm"        test -d "$(go env GOMODCACHE)/modernc.org"
check "build cache is warm"         bash -c 'test "$(du -sm "$(go env GOCACHE)" | cut -f1)" -gt 200'

go version </dev/null
node --version </dev/null
test "$failed" -eq 0
