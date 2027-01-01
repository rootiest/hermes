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
# Our code is checked for races. The SQLite driver (modernc.org) is not: with it checked too, it takes three quarters of the time.
go test -race -gcflags='modernc.org/...=-race=false' ./...
go build -o /dev/null ./cmd/hermes
bash -n tests/run-tests.sh
bash -n deploy/deploy.sh
bash -n deploy/verify-commits.sh
bash -n deploy/install-on-host.sh
bash -n deploy/haos/install-haos.sh
if command -v shellcheck >/dev/null 2>&1; then shellcheck deploy/*.sh deploy/haos/*.sh tests/*.sh scripts/vendor-yk-key.sh; fi
scripts/vendor-yk-key.sh --check
bash tests/test-deploy.sh
bash tests/test-verify-commits.sh
bash tests/test-install-haos.sh
# the restic job (deploy/restic, hermes docs/rollout/backups-and-icon-deploys.md; moved here from rootiest-hub for M5e): checked at warning level, its tests use `a && ok || bad`
if command -v shellcheck >/dev/null 2>&1; then shellcheck -S warning deploy/restic/*.sh deploy/restic/workstation/*.sh tests/restic/*.sh; fi
for t in tests/restic/test-*.sh; do bash "$t"; done
echo PASS
