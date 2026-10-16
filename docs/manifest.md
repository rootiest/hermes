# Manifest reference

The manifest is the declared intent for the estate: which hosts exist, what role each has, and which services run where, with their
fallbacks, data and health checks. It lives in the private `rootiest-infra` repository, is validated in CI with
`hermes manifest check`, and is pushed to every host with the binary (`/etc/hermes/manifest.yaml`). A worked example with generic names
is [examples/manifest.example.yaml](examples/manifest.example.yaml); the unit test suite keeps it valid.

```sh
hermes manifest check manifest.yaml     # prints "ok: N hosts, M services" (and notes) or every problem, exit 1
hermes icons check manifest.yaml ~/projects/rootiest-icons   # every declared icon exists in icons/color/ (see below)
```

Unknown fields are rejected, so a typo cannot silently do nothing.

## Top level

| Field | Meaning |
|---|---|
| `version` | Schema version. Must be `1` |
| `hosts` | Map of host name to host (below). Names are lowercase letters, digits and `-`, starting with a letter |
| `devices` | Optional map of the owner's own machines (`nickname`, `tailnet`) that may read the Hermes API. Not hosts: they run no services |
| `access` | Optional. `tag` (the ACL tag every host carries) and `owner` (the login whose devices may read the API): switches the API from the address allowlist to Tailscale identity checks, see [api.md](api.md) |
| `services` | Map of service id to service (below), same naming rule |

## Host

| Field | Meaning |
|---|---|
| `nickname` | Display name |
| `tailnet` | Tailnet IP address. Hermes and its API bind here |
| `public` | Public IP address, if any |
| `ssh` | SSH config aliases |
| `role` | `worker` (runs services, can be home or fallback), `witness` (controller and watchers; exactly one per manifest) or `standalone` (observed only, never failed over) |
| `edge` | `true` if the host serves public traffic through Caddy (not allowed on a standalone host) |
| `ram_mb` | Memory, for the capacity check |
| `heartbeat_port` | Serve the heartbeat pages the status page reads on the tailnet address at this port (8098 beside the old heartbeat, 8099 after cutover; absent = not served). Not 8421. See [heartbeat.md](heartbeat.md) |
| `heartbeat_compare` | The old heartbeat's port (8099). The daemon compares its own heartbeat pages with it every minute and logs a difference that lasts three samples, its all-clear, and an hourly summary (`journalctl --user -u hermes \| grep shadow`): the evidence for the cutover. Needs `heartbeat_port` |
| `promoted_marker` | A file (relative to the home directory, or absolute) whose existence means this host is serving its standby copies; until the controller exists |
| `backups` | Backup reports this host passes on at `/backup/<id>.json` for the status page: a list of `{id, report, service}`. `id` is the hub catalog's id for the report (unique across hosts), `report` the JSON file restic's job writes (relative to the home directory, or absolute), `service` an optional manifest service it is the backup of |
| `checks` | Component checks for things with no hostname of their own, served at `/checks`: a map of id to `{kind, target}`. Kinds: `z2m` (a Zigbee2MQTT container: running, not unhealthy, web frontend answering; target is the container name), `otbr` (a Thread border router: its REST API's `/node` says leader, router or child; target is its base URL), `matter` (a Matter server: container running and not unhealthy, port answering; target is `container:port`). They run every minute |
| `units` | systemd units that must be active; one that is not shows up in `/problems` |
| `maintenance` | Scheduled upkeep tasks (below). A task that is not listed does not run on this host |

## Maintenance

Tasks run inside the daemon on a schedule (design: [m2.md](m2.md)). Each is a key under the host's `maintenance`; the only task so far is `selftest`, which does nothing and exists to prove the scheduler, the state database and how a task shows up.
Every task takes:

| Field | |
|---|---|
| `mode` | `off` (never runs), `dry-run` (the default: builds and records its plan, changes nothing) or `on` |
| `schedule` | Required, UTC: `every 90m` (1 minute to 30 days, counted from the last run), `daily 04:13`, or a weekday and a time, `sun 04:13` (`mon` to `sun`). A calendar slot missed while Hermes was down is skipped, not caught up |
| `timeout` | A Go duration from `1s` to `24h`. Default `10m` |
| `max_objects`, `max_gb` | The most one run may remove (defaults 200 objects and 20 GB); a larger plan is refused unless a person runs it by hand with `--large` |

```yaml
hosts:
  atlas:
    maintenance:
      selftest: {mode: on, schedule: "every 1h"}
```

An unknown task name is rejected, like any unknown field.

## Service

A service is one Compose project, or several joined by `group`.

| Field | Meaning |
|---|---|
| `name`, `group`, `notes` | Display name, stack grouping, free text |
| `compose` | Compose directory: relative to the host's home (no `..`), or a clean absolute path for a stack kept elsewhere (for example one Portainer manages). Several services may name the same relative directory when they live on different hosts: a running project is matched to the one that belongs on this host |
| `compose_on` | Per-host override of `compose`, for a host that keeps the project elsewhere (a map of host name to path) |
| `home` | The preferred host for a single-owner service |
| `fallbacks` | Ordered hosts that may take over. Not the home, no duplicates, none standalone |
| `live` | Hosts that run the service at the same time (instead of `home`; no fallbacks) |
| `budget` | `ram_mb` and `disk_gb` a fallback must have free |
| `logo` | The service's icon in [rootiest-icons](https://git.rootiest.dev/rootiest/rootiest-icons), by file name without `.svg` (`rootiest-status`), or `none` if it has no logo. `hermes manifest check` notes a service that sets neither |
| `icons` | Further icons by role, same names (`ok: icon-ok`, `warn: icon-warn`). See design.md section 5.6 |
| `criticality` | `low`, `medium` or `high` |
| `public_ports` | Host ports the service may publish on every interface (for example 80 and 443 for Caddy). Anything else bound publicly is reported as drift |
| `standby_containers` | Map of host name to containers there that are standby copies although the service runs live (the hub's support desk on Atlas) |
| `paused_when_promoted` | `true` if the service is expected stopped while this host's promoted marker exists (a CI runner) |
| `runner_db` | Gitea's SQLite database (relative to the home directory): where a running container named `gitea` exists, it is opened read-only to find CI runners Gitea has not heard from for five minutes (they appear in `/problems`) |
| `watch` | `ignore`: never reported in `/problems` |
| `health` | `http` (a URL) or `tcp` (`host:port`); `{host}` becomes the tailnet address of the host probed |
| `data` | List of things to keep a standby copy of (below) |
| `edge` | `hostnames` (unique across services) and optional `flip` names for the per-node Caddy and SSH-shim files |
| `version_lock` | `image` a standby must run so it matches the owner |

Exactly one of `home` and `live` is required. A service whose home is a standalone host cannot have fallbacks.

## Data

| Field | Meaning |
|---|---|
| `kind` | `sqlite`, `boltdb`, `postgres`, `couchdb`, `files` or `none` (how a standby copy is kept: docs/design.md, section 7.2) |
| `path` | Path under the host's home (required except for `none`, which must have none) |
| `exclude` | Paths to skip (`files` only) |
| `interval` | How often the standby copy is refreshed, at least `1m`; the default depends on the kind |

## Icons

`logo` and `icons` name files in `icons/color/` of the rootiest-icons repository. `hermes icons check [--manifest FILE] [--json] <checkout>`
exits 1 and lists every declared icon that is not there, and lists icons that no service declares (informational: an icon can be used
by hand elsewhere). How staleness of deployed icons is tracked and how they are deployed: [design.md](design.md), section 5.6.
