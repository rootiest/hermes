# Copyright (C) 2026 Rootiest
# SPDX-License-Identifier: GPL-3.0-or-later
#
# CI image for Hermes: the Go toolchain from go.mod, shellcheck, node (actions/checkout runs on it), and warm module and build caches, so a CI
# run skips the module downloads and the slow compile of the pure-Go SQLite driver (modernc.org/sqlite and libc), which `go test -race` would
# otherwise rebuild with race instrumentation on every run, taking minutes on the small runners. Build from the repository root:
#   docker build -f ci/Dockerfile -t hermes-ci .

# actions/checkout runs on node inside the job container, so the image needs one on PATH.
FROM node:24-bookworm-slim AS node

FROM golang:1.27.1-bookworm

LABEL org.opencontainers.image.source="https://git.rootiest.dev/rootiest/hermes"
LABEL org.opencontainers.image.description="CI image for Hermes: Go 1.27.1 with warm module and build caches (race and plain), shellcheck, node 24"
LABEL org.opencontainers.image.licenses="GPL-3.0-or-later"

# The golang image pins GOTOOLCHAIN=local; auto lets a go.mod bump still build (fetching the newer toolchain) before this image is rebuilt.
ENV GOTOOLCHAIN=auto \
    LANG=C.UTF-8

# tests/run-tests.sh runs shellcheck when it is installed; jq is handy in workflows.
RUN apt-get update -qq \
 && apt-get install --no-install-recommends -y shellcheck jq \
 && rm -rf /var/lib/apt/lists/*

COPY --from=node /usr/local/bin/node /usr/local/bin/node

# Warm both caches by running the real test runner (go vet, go test -race, the build, and the deploy test that builds several binaries), then drop
# the sources: CI checks out its own copy, and the dependency entries in GOCACHE are keyed by content, so they hit for any later commit.
WORKDIR /warm
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN ./tests/run-tests.sh \
 && cd / && rm -rf /warm

WORKDIR /
# Jobs run as root inside the container, so the caches under /root are the ones go uses.
CMD ["bash"]
