#!/usr/bin/env bash
# Formatting, vet and the Go tests (with the race detector). CI runs the same command.
set -eu
cd "$(dirname "$0")/.."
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
echo PASS
