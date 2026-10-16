# hermes

Per-host agent for the Rootiest servers: service catalog, heartbeat, replication and failover, deploy. One Go binary on every host.

## Status

Design phase. Nothing is built yet: see [docs/design.md](docs/design.md).

## Setup

Clone the repository and enter it:

```sh
git clone <repository-url> hermes
cd hermes
git config core.hooksPath .githooks
```

Describe any further setup (dependencies, environment variables by name, services) here.

## Build and test

- Build: `make build` produces a static `bin/hermes` (needs Go 1.27, see `go.mod`; version stamped from `git describe`).
- Test: `make test` or `./tests/run-tests.sh` (gofmt, `go vet`, `go test -race`, a build). CI runs the same command.

## Conventions

This project follows the Rootiest project conventions: branch before editing, never
push `main`, Conventional Commits, labeled PRs, docs as the single source of truth.
See [CONTRIBUTING.md](CONTRIBUTING.md).

## Documentation

Project documentation lives in [docs/](docs/README.md).

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request.

## License

Released under the GPL-3.0-or-later license. See [LICENSE](LICENSE).
