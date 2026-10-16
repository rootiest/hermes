#!/usr/bin/env bash
# Formatting, vet and the Go tests (with the race detector). CI runs the same command.
set -eu
unset CDPATH   # a login environment that sets it (Atlas does) makes a bare cd print the directory
cd -- "$(dirname -- "$0")/.." || exit 1
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
  echo "gofmt needed:" >&2
  echo "$unformatted" >&2
  exit 1
fi
go vet ./...
go test -race ./...
go build -o /dev/null ./cmd/hermes
bash -n tests/run-tests.sh
bash -n deploy/deploy.sh
bash -n deploy/install-on-host.sh
if command -v shellcheck >/dev/null 2>&1; then shellcheck deploy/*.sh tests/*.sh; fi
bash tests/test-deploy.sh
echo PASS
