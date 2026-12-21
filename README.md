# hermes

Per-host agent for the Rootiest servers: service catalog, heartbeat, replication and failover, deploy. One Go binary on every host.

## Status

In production on every Rootiest server since October 2026, where it replaced about 1,400 lines of bash. On each host it:

- keeps a live catalog of what runs there and reports drift from the manifest;
- copies each failover group's data to its backups, decides failover and failback by the same policy the bash scripts had (three checks,
  Allow/Reject, 30 minutes of silence allows), and points public DNS at whichever host serves the group;
- fences a home that has been replaced, so a service never has two writers;
- serves the heartbeat pages the status page reads, and sends every alert and question through one notification function;
- runs the upkeep: pruning, disk guards, nightly image updates within declared ranges, the backups' file lists and reports, a weekly digest.

Every decision is tested in a simulator before it runs live. How it works and why: [docs/design.md](docs/design.md).

## Setup

Clone the repository and enter it:

```sh
git clone <repository-url> hermes
cd hermes
git config core.hooksPath .githooks
```

## Build and test

- Build: `make build` produces a static `bin/hermes` (needs Go 1.27, see `go.mod`; version stamped from `git describe`).
- Test: `make test` or `./tests/run-tests.sh` (gofmt, `go vet`, `go test -race` with the simulator, a build, shellcheck and the shell tests). CI runs the same command.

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
