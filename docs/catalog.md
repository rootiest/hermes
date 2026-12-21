# Catalog and drift

The catalog is what actually runs on a host: its services (Compose projects), their containers and state, memory, published ports and the
machine's own facts. Merged with the [manifest](manifest.md) it also tells which services are declared and what role this host has for each.
The design is in [design.md](design.md), section 5.

```sh
hermes catalog [--manifest FILE] [--host NAME] [--docker SOCKET] [--json] [--all]
hermes drift   [--manifest FILE] [--host NAME] [--docker SOCKET] [--json] [--all]
```

- `--manifest` defaults to `/etc/hermes/manifest.yaml` when that file exists; without a manifest every service is undeclared and only the
  exposure checks run.
- `--host` names this host in the manifest. By default it is found by matching a manifest host's tailnet address against the local interfaces.
- The default view shows Compose services and declared services. `--all` adds lone containers (for example Home Assistant Supervisor's),
  and info-level drift findings. CI job containers (`GITEA-ACTIONS-*`, `job-*`) are never listed as services or findings.
- `--json` prints the full snapshot (or the findings). `hermes drift` exits 1 if any finding has severity `error`.

## What is recorded, and what never is

Recorded: container name, image reference and ID, state, health, restart policy, start time, memory use and limit, published ports with the
address they bind, networks, whether the container is privileged or has the host's Docker socket mounted, and host facts (memory, swap, disk,
load, uptime, kernel, Docker version, `ip_nonlocal_bind`).

Never recorded: environment values, labels other than the Compose project and directory, command lines, file contents. The Docker client
decodes only the fields it needs, and a test checks that an environment value does not appear in the output. (A container's Compose service and
config files labels are read to find a parked standby's pinned image, below, and are not recorded either.)

### A standby's parked container

A standby keeps its copy of a service stopped: its containers were created once and are not recreated while they are stopped, so a parked
container still names the image it was created with, perhaps releases ago. That is not what a promotion would run: its `compose up` recreates
the container from the compose file. So for a stopped container of a service this host is a `standby` for, `image` is the image the compose
file pins (read from the project's files, as the container's config files label lists them), and `container_image` is the parked container's
own image, present only when the two differ. `image_id` and `image_digests` stay those of the container's own image. A compose file that
cannot be read, or names the image through a variable, leaves `image` as the container's. A running container, and any container on an owner
or a live host, reports its own image. The `image-lock` finding looks at the container's own image, as before; `hermes update services
--sync-standby c` compares the pinned images with the home's.

## Roles

For a declared service, this host's role comes from the manifest: `owner` (it is the `home`), `live` (it is in `live`), `standby` (it is a
fallback) or `unexpected` (none of those). Placement changes made at run time (failover) arrive with the controller, later.

## Drift findings

Health and exposure findings (`unhealthy`, `public-bind`, `docker-socket`, `privileged`) look at running containers only; a stopped container's last health status and configured ports say nothing about the host now.

| Code | Severity | Meaning |
|---|---|---|
| `not-running` | error | This host is the owner (or a live host) of a service that is not running here |
| `unhealthy` | error | A running container reports `unhealthy` |
| `undeclared-service` | warn | A Compose project is running that the manifest does not list |
| `unexpected-host` | warn | A declared service runs on a host that is neither its home, a fallback nor a live host |
| `standby-running` | warn | A standby copy is running (expected stopped unless the service has been promoted here) |
| `restart-always` | warn | A service with fallbacks has restart policy `always`: a stopped standby copy starts again when Docker restarts (use `unless-stopped`) |
| `image-lock` | warn | The running image differs from the manifest's `version_lock` (for a parked standby, its container's own image) |
| `public-bind` | warn (info for lone containers) | A port is published on every interface and is not in the service's `public_ports` |
| `compose:<rule>` | warn (an error of the standard), info (a warning) | A Compose project breaks a rule of the compose standard: `hermes compose check`, run by the daemon every 10 minutes ([compose.md](compose.md)) |
| `catalog:<id>` | warn (an entry is off), info (a service no entry checks) | The status page's catalog (rootiest-hub `config/catalog.json`) does not match the manifest: see [The status page's catalog](#the-status-pages-catalog) |
| `nonlocal-bind-off` | warn | A container binds a tailnet address but `net.ipv4.ip_nonlocal_bind` is 0, so it can fail to start at boot before Tailscale is up |
| `unmanaged-container` | info | A running container that is not part of a Compose project |
| `docker-socket` | info | The host's Docker socket is mounted into the container (root-equivalent on that host) |
| `privileged` | info | The container runs privileged |
| `icon-stale` | warn | An icon a service shows differs from the current file in rootiest-icons ([icons.md](icons.md)); not a `/problems` line |
| `icon-unreadable` | warn | An icon target that Hermes should read cannot be read (the file or URL is gone, the container is not running) |
| `icon-missing-upstream` | error | A target's source file is no longer in rootiest-icons |
| `icon-unrecorded` | info | A `record: true` target with no deployment record |
| `icon-untracked` | info | A service with a logo that lists no icon targets (theme targets do not count) and gives no `icons_untracked` reason |
| `replica-mismatch` | warn | A fallback's copy of a service's database or tree has not matched the old pull's copy for an hour (or two schedule intervals) or more ([rollout/replication.md](rollout/replication.md#m3e-the-evidence)); not a `/problems` line |
| `replica-gap` | warn | The comparison could not be made for that long (the owner is unreachable, a transfer does not hash right, the old copy is missing) |
| `replica-stale` | warn | No comparison at all for three intervals and ten minutes (at least half an hour): the shadow has stopped |

Codes are stable; match on them, not on the message text.

## The status page's catalog

The status page lists what it checks in rootiest-hub's `config/catalog.json`, and each entry names the manifest service it checks in
`service` (rootiest-hub#138; entries marked `"hermes": false`, such as Home Assistant, are not Hermes services and are left out). The hub's
CI compares the two, but only on hub pull requests: a manifest change, such as a renamed service or a moved hostname, never runs it. So
`hermes run`, on the hosts the manifest's `status_page` lists, reads the deployed catalog (`catalog.json` in the compose directory of a
service the host runs: `~/docker/hub/catalog.json`) a minute after it starts and then every 10 minutes, and reports:

- `catalog:<id>` at **warn** when entry `<id>` names no manifest service, names one the manifest does not have, or checks a hostname that is
  not one of its service's `edge.hostnames` (an entry checked by TCP or a heartbeat has no edge hostname to compare);
- `catalog:<service>` at **info** when a manifest service with edge hostnames has no entry, since not every service needs to be on the page
  (the drill's, for one).

Warnings that were not there before send one `notice` (`<host>: N new status page catalog mismatch(es)`), at most one a day per host, as the
compose watch does ([compose.md](compose.md), "In the daemon"). What has been told is kept in `~/.local/share/hermes/catalog-check.json`; the
first run on a host takes the warnings already there as known. A catalog that cannot be read keeps the findings last made. Fix the entry in
the hub's catalog (then redeploy the hub's config) or the service in the manifest.

## Not yet

Data sizes and standby-copy ages, backup report ages, the live event stream, the fleet view across hosts and the HTTP API arrive with the
following milestone steps; this page grows with them.
