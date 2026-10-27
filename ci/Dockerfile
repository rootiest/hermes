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
LABEL org.opencontainers.image.description="CI image for Hermes: Go 1.27.1 with warm module and build caches (race and plain), shellcheck 0.11.0, node 24"
LABEL org.opencontainers.image.licenses="GPL-3.0-or-later"

# The golang image pins GOTOOLCHAIN=local; auto lets a go.mod bump still build (fetching the newer toolchain) before this image is rebuilt.
ENV GOTOOLCHAIN=auto \
    LANG=C.UTF-8

# jq is handy in workflows; xz-utils unpacks shellcheck; jq and sqlite3 are what the restic job's tests (tests/restic) need, as its image has them.
RUN apt-get update -qq \
 && apt-get install --no-install-recommends -y jq sqlite3 xz-utils \
 && rm -rf /var/lib/apt/lists/*

# tests/run-tests.sh runs shellcheck when it is installed. It is pinned to the release the owner runs, not Debian's (bookworm has 0.9.0, which
# flagged a line 0.11 does not and failed every CI run until 2026-10-23): CI and a workstation must give the same answer, and a bump is an edit
# here. The sums are the release's (checked against GitHub's asset digests).
ARG SHELLCHECK_VERSION=0.11.0
ARG TARGETARCH
RUN set -eu; \
    case "${TARGETARCH:-amd64}" in \
      amd64) arch=x86_64;  sum=8c3be12b05d5c177a04c29e3c78ce89ac86f1595681cab149b65b97c4e227198 ;; \
      arm64) arch=aarch64; sum=12b331c1d2db6b9eb13cfca64306b1b157a86eb69db83023e261eaa7e7c14588 ;; \
      *) echo "no shellcheck for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    f="shellcheck-v${SHELLCHECK_VERSION}.linux.${arch}.tar.xz"; \
    curl -fsSLo "/tmp/$f" "https://github.com/koalaman/shellcheck/releases/download/v${SHELLCHECK_VERSION}/$f"; \
    echo "$sum  /tmp/$f" | sha256sum -c -; \
    tar -xJf "/tmp/$f" -C /tmp; \
    install -m 0755 "/tmp/shellcheck-v${SHELLCHECK_VERSION}/shellcheck" /usr/local/bin/shellcheck; \
    rm -rf /tmp/shellcheck*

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
