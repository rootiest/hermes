# Manifest reference

The manifest is the declared intent for the estate: which hosts exist, what role each has, and which services run where, with their
fallbacks, data and health checks. It lives in the private `rootiest-infra` repository, is validated in CI with
`hermes manifest check`, and is pushed to every host with the binary (`/etc/hermes/manifest.yaml`). A worked example with generic names
is [examples/manifest.example.yaml](examples/manifest.example.yaml); the unit test suite keeps it valid.

```sh
hermes manifest check manifest.yaml     # prints "ok: N hosts, M services" (and notes) or every problem, exit 1
hermes icons check manifest.yaml ~/projects/rootiest-icons   # every declared icon exists in icons/color/ (see below)
```

Unknown fields and multiple YAML documents are rejected, so a typo or stray `---` cannot silently do nothing.

## Top level

| Field | Meaning |
|---|---|
| `version` | Schema version. Must be `1` |
| `hosts` | Map of host name to host (below). Names are lowercase letters, digits and `-`, starting with a letter |
| `devices` | Optional map of the owner's own machines (`nickname`, `tailnet` in `100.64.0.0/10` or `fd7a:115c:a1e0::/48`, unique across hosts and devices) that may read the Hermes API. Not hosts: they run no services |
| `access` | Optional. `tag` (the ACL tag every host carries), `owner` (the login whose devices may read the API) and `device_tags` (optional: ACL tags whose nodes may read it as devices too): switches the API from the address allowlist to Tailscale identity checks, see [api.md](api.md) |
| `services` | Map of service id to service (below), same naming rule |
| `failover_groups` | Optional map of group name to failover group (below): the units that fail over and back together |
| `netprobe` | Optional: the connectivity probe, which hosts run it and where it publishes ([below](#netprobe), [netprobe.md](netprobe.md)) |
| `provider_notices` | Optional: the hosting providers' maintenance feeds and which hosts watch them ([below](#provider_notices), [provider-notices.md](provider-notices.md)) |
| `release` | Optional: deploys approved with a passkey, the page they are approved on and who may send one ([below](#release), [passkey-deploys.md](passkey-deploys.md)) |
| `deploy_order` | Optional list of host names: the order `make deploy` takes the hosts in, the first being the canary ([deploy.md](deploy.md)). Each must be a host, listed once. Hosts it leaves out are deployed after the listed ones, by name, with a warning, and `manifest check` notes each. Needs a Hermes that knows the field on every host before the manifest uses it |
| `tooling_images` | Images that must never be removed even though no container or compose file names them: the restic, standby and failback helpers. Each entry is a repository (`restic-backup`, which protects every tag) or `repository:tag`, either with `path.Match` wildcards (`restic-*`). Not nothing but wildcards. Used by the maintenance tasks as a second guard (below) |

## Host

| Field | Meaning |
|---|---|
| `nickname` | Display name |
| `tailnet` | Tailnet IP address (`100.64.0.0/10` or `fd7a:115c:a1e0::/48`), unique across hosts and devices. Hermes and its API bind here |
| `public` | Public IP address, if any (unique across hosts; hosts of a `dns` target require a public IPv4 address) |
| `ssh` | SSH config aliases |
| `provider` | Optional: who hosts the server, for the [providers' maintenance notices](#provider_notices): `name` (one of `provider_notices.providers`), `location` (one of that provider's `locations`) and `node` (the provider's own name for the machine the server runs on, when known) |
| `role` | `worker` (runs services, can be home or fallback), `witness` (controller and watchers; exactly one per manifest) or `standalone` (observed only, never failed over) |
| `platform` | Where Hermes runs on the host. Unset means a systemd user service beside Docker. `haos` means a Home Assistant OS add-on: a `standalone` host that serves the heartbeat pages, sends notifications and runs the netprobe, with no API and nothing that needs Docker ([haos.md](haos.md)) |
| `edge` | `true` if the host serves public traffic through Caddy (not allowed on a standalone host) |
| `ram_mb` | Memory, for the capacity check |
| `heartbeat_port` | Serve the heartbeat pages the status page reads on the tailnet address at this port (8098 beside the old heartbeat, 8099 after cutover; absent = not served). Not 8421. See [heartbeat.md](heartbeat.md) |
| `promoted_marker` | A file (relative to the home directory, or absolute) whose existence means this host is serving its standby copies; until the controller exists |
| `maintenance_pages` | The folder of this host's Caddy maintenance switch (relative to the home directory, or absolute): a file named after a site's `import errors <name>` puts up its maintenance page. An update of a service here (`hermes update`, or `hermes update services --home --apply` for a group's, [rollout/failover.md](rollout/failover.md), "Updating the home" and "Updating every service") puts up the page named after the service while it is stopped and recreated. Absent: no page |
| `backups` | Backup reports this host passes on at `/backup/<id>.json` for the status page: a list of `{id, report, service}`. `id` is the hub catalog's id for the report (unique across hosts), `report` the JSON file restic's job writes (relative to the home directory, or absolute), `service` an optional manifest service it is the backup of. A backup of a service in a failover group **moves with the group** ([rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md), M5d): while the group is served away from this host, the serving host backs the data up and publishes the report, and this host's job writes none (`hermes backup job` tells each job which). `paths` are the directories that hold the data on the serving host (relative to the home directory; default: the service's compose directory there); `stays`: `true` keeps the backup here whatever the group does (the hub's status history), and needs `service`. On a host with `backup_job`, `paths` is required (where the data is here; under one of the job's paths, written the same way) and `dumps` names the backup's database dumps, files in the job's `stage/dumps` (`wakapi-db.sql`); a moving backup's `paths` are used on every host of its group, so its service must keep the same directory on all of them |
| `backup_job` | What this host's restic job (`deploy/restic`, [backup.md](backup.md)) backs up ([rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md), M5e): `paths`, the directories it backs up and mounts into its container at their own paths (relative to the home directory, or absolute; a plain path, or `{path, ro: true}` to mount it read-only), and `excludes`, restic exclude patterns as restic reads them. `hermes backup job --files <dir>` writes them, with each backup's `paths` and `dumps`, as the job's `paths`, `mounts`, `excludes` and `services` files at the start of every run |
| `backup_reports` | The folder where this host's restic job writes its reports (relative to the home directory). A backup of a failover group also publishes, from there, the group's moving backups listed by other hosts, so the status page finds the report of a run made while it served the group |
| `checks` | Component checks for things with no hostname of their own, served at `/checks`: a map of id to `{kind, target}`. Kinds: `z2m` (a Zigbee2MQTT container: running, not unhealthy, web frontend answering; `target` is the container name), `otbr` (a Thread border router: its REST API's `/node` says leader, router or child; `target` is its base URL), `matter` (a Matter server: container running and not unhealthy, port answering; `target` is `container:port`; on a `haos` host the container is not tested and the nodes are counted through the server's API, [haos.md](haos.md)), `mqtt` (an MQTT broker: it answers a CONNECT with a CONNACK, so a broker that refuses a client without credentials is up and one that only accepts the TCP connection is not; `target` is `host:port`; the broker logs one refused connection per check), `bluetooth` (Home Assistant's Bluetooth integration: set up, with an adapter that scans; the detail is `0 of 52 devices connected`, counts only; `target` is Home Assistant's base URL, asked with the administrator's token in `~/.config/hermes/ha-token` that [`ha-repairs`](#ha-repairs) also uses by default, or `supervisor` on a `haos` host; when Home Assistant cannot be asked the check is `unknown`, not down), `devices` (the devices labelled in Home Assistant, [devices.md](devices.md); `target` as for `bluetooth`). They run every minute |
| `units` | systemd units that must be active; one that is not shows up in `/problems` |
| `maintenance` | Scheduled upkeep tasks (below). A task that is not listed does not run on this host |
| `jobs` | Cron jobs that stay bash and that Hermes watches (below) |
| `support_dirs` | The entries of `~/docker` that are not Compose projects (`restic`, `failover`, `ntfy.env`): plain names. Rule `C3` of the compose standard ([compose.md](compose.md)) reports any other entry |
| `secret_readers` | Accounts besides a file's owner that may read env files through an ACL (`[agents]`). Rule `K2` of the compose standard ([compose.md](compose.md)) accepts an env file whose ACL gives only them and the owner any right, and `hermes compose perms` hands their files in `~/docker` back to the owner |
| `compose_exceptions` | Excuses this host from a rule of the compose standard, for every project on it or for a host-wide rule (`H1`): a list of `{rule, service, reason}`, `reason` required and `service` optional ([compose.md](compose.md)) |

## Service

Each entry under `services` is one Compose project, or a group of them:

| Field | Meaning |
|---|---|
| `name` | Optional display name |
| `group` | Optional name joining projects that form one stack |
| `compose` | Required: Compose directory under the host's home directory |
| `compose_on` | Optional per-host map overriding `compose` where a host keeps the directory elsewhere |
| `home` | Preferred host for single-owner services (either `home` or `live` is set) |
| `fallbacks` | Ordered list of fallback hosts for single-owner services |
| `failover` | Failover group name, or `none` to leave the service where it is (see [Failover groups](#failover-groups)) |
| `live` | Hosts where the service runs on all of them at once, instead of `home` and `fallbacks` |
| `budget` | Optional resource minimums a fallback host must have free before taking the service: `ram_mb` and `disk_gb` |
| `criticality` | `low`, `medium` or `high` |
| `logo` | Icon name from `rootiest-icons` without `.svg`, or `none` if the service has no logo |
| `icons` | Map of icon role to icon name from `rootiest-icons` |
| `icon_targets` | List of icon deployment targets (see [Icon targets](#icon-targets)) |
| `icons_untracked` | Reason a service with a `logo` lists no `icon_targets`; silences `icon-untracked` |
| `health` | Service probe: `http` (an `http` or `https` URL) or `tcp` (`host:port`), not both; `{host}` is replaced with the probed host's tailnet address |
| `data` | List of data entries to keep a standby copy of (see [Data](#data)) |
| `replica` | Replication settings for `data` (see [replica](#replica)) |
| `public_ports` | Host ports the service may publish on every interface (such as `80` and `443` for Caddy) |
| `edge` | Public edge routing: `hostnames` (required list of lowercase DNS names) and optional `flip` (`caddy` and `shim`, per-node file paths that switch where an edge host sends the service's traffic) |
| `version_lock` | Pins the image (`image`) a standby must run to match the owner |
| `update` | Tag update range and archive settings (see [Updates](#updates)) |
| `changelog` | HTTP(S) release notes URL template with `{version}` replaced by the version tag |
| `standby_containers` | Map of host to container names that are standby copies even though the service runs `live` |
| `paused_when_promoted` | `true` if the service is expected stopped while this host's promoted marker exists |
| `watch` | Set to `ignore` to never report the service as a problem |
| `standby_copy` | Set to `none` when a failover group service's `data` is deliberately not copied to backups |
| `compose_differs` | Keys of the home's compose file that a backup's compose file may differ in |
| `runner_db` | Gitea SQLite database path (relative to the home directory), opened read-only to find CI runners it has not heard from |
| `notes` | Free text |
| `compose_exceptions` | List of `{rule, service, reason}` excusing the project (or one `service` in it) from compose standard rules |

### Data

Each entry in `data` describes one thing to keep a standby copy of:

| Field | Meaning |
|---|---|
| `path` | Path under the host's home directory, or inside `volume` (empty means the whole volume, `files` only) |
| `volume` | Docker named volume holding the data instead of a path under the home directory |
| `container` | Running container that has `volume` mounted (required for a replicated volume) |
| `mount` | Path inside a running container where a root-only host `path` is bind-mounted (`files` only, not with `volume`) |
| `pause` | `true` to pause the running container while copying (`files` only) |
| `kind` | Required: `sqlite`, `boltdb`, `postgres`, `couchdb`, `files`, or `none` |
| `exclude` | Paths or patterns to omit (`files` only) |
| `interval` | How often a standby copy is refreshed (Go duration of at least `1m`; default per kind) |
| `volatile` | Table names whose differences are explained, not a mismatch (`sqlite` only) |
| `install_ignore` | Table names and `table.column` entries that change with mere use (`sqlite` only) |
| `ignore_mode` | `true` to ignore permission bits when comparing with the old pull's copy (`files` only) |
| `standby` | Path on a `to` host (relative to its home) where the old pull keeps its copy (default: `path`) |

## Jobs

A cron job that is not Hermes's own can still be seen: the status page says when it fails or stops running ([tasks.md](tasks.md#cron-jobs)). Each is a key under the host's `jobs`:

| Field | |
|---|---|
| `max_age` | Required, unless the job has `schedule` and `grace`: how long the job may go without succeeding (`1m` to `8760h`), several times the interval it runs at. No success within it is *stale* |
| `schedule` | Instead of `max_age`, for a job that does not run at a fixed time (a laptop's timer that catches up when it is back): when it is due, in the tasks' form (`daily 04:13`, `sun 03:00`, `every 6h`; UTC unless a zone follows the time, as for tasks). It is due at the first scheduled time after its last success, then *pending* (a `/notices` line, no alert) for `grace`, then *stale*. Needs `grace` |
| `grace` | With `schedule`: how long the job may stay due before it is stale (`1m` to `720h`) |
| `artifact` | Optional file (relative to the home directory, or an absolute clean path) the job writes when it succeeds. With it Hermes needs no wrapper: the job counts as having succeeded when the file was modified within `max_age`. Only "it stopped" can be seen this way, not "it failed" |
| `alert` | Optional, default `true`. `false` is for a job whose script already pushes its own failures: a failed run is then shown in `hermes job list` and `/v1/tasks` but is not a `/problems` line (no second push) while the job has succeeded within `max_age`. A job that stops running is always reported, and so is one that has gone `max_age` without a success |
| `notes` | Free text |
| `check` | How the decider tells that the home is down (the bash watchers' three checks): `url`, fetched over HTTPS at the home's `public` address (any HTTP answer, a 5xx too, is alive), `tailscale ping` to its tailnet address, and, as the third, the witnesses' view of the home when a `dns` target follows the group ([flip.md](flip.md), step 4; every group since 2026-10-26). `pool`, the id of a Cloudflare load balancer pool (with the top-level `cloudflare` block), is still accepted and then the third check in their place; no group has one since the load balancers were deleted (flip.md, step 5). A group without `check` is not judged |

The top-level `cloudflare` block, needed only by a group with a `pool`, is the load balancer's `account` id and, optionally, `token`: the file,
relative to the home directory, where each decider keeps its token for the pool (default `.config/hermes/cloudflare-token`; never in the
manifest). The rootiest manifest has none since 2026-10-26.

```yaml
hosts:
  heracles:
    jobs:
      caddy-sync: {max_age: 15m}                                              # wrapped in the crontab: hermes-job caddy-sync -- ...
      restic:     {max_age: 7h, artifact: docker/restic/stage/reports/status.json}
      restic-copy: {schedule: "sun 03:00", grace: 48h}                         # recorded from the workstation's timer (docs/backup.md)
```

## `provider_notices`

The hosting providers' maintenance feeds and emails ([provider-notices.md](provider-notices.md)). The patterns are Go regular expressions, and case matters unless they start with `(?i)`.

| Field | |
|---|---|
| `hosts` | Required: the hosts that read the feeds, each with the `provider-notices` task in its `maintenance`. The first one whose own reading works tells the owner; put the next one at another provider |
| `time_zone` | The IANA zone the messages give times in. Default UTC |
| `providers` | Required: a map of id to provider, below |
| `mailbox` | Optional: the mailbox the providers' emails go to, read over JMAP: `url` (the mail server's `https` address), `user`, `secret` (the name of its password in every watcher's [notify secrets file](notify.md)) and `server` (the name the mail server signs its `Authentication-Results` with). All four are required |

| Provider field | |
|---|---|
| `name` | Required: the provider's name as the messages write it |
| `feed` | Required: the `https` address of its status page's Atom feed |
| `mail_from` | The domains its emails come from, which must also have signed them. Without it, its emails are not read. Needs `mailbox` |
| `match` | Required: which titles, and which subjects of emails, are about maintenance |
| `ignore` | Of those, the titles that are not about a server (its website, its client area) |
| `node` | The names it gives its machines in a notice (`ASH124KVM`) |
| `locations` | A map of our name for a data centre to what the notices call it, by name and by the machines there. List **every** data centre of the provider, not only ours: a notice that names none of the list is told for every server at the provider |

```yaml
provider_notices:
  hosts: [beta, gamma]
  time_zone: America/New_York
  mailbox: {url: https://mail.example.org, user: hermes@example.org, secret: provider-mailbox, server: mx.example.org}
  providers:
    acme:
      name: Acme Hosting
      feed: https://status.acme.example/atom
      mail_from: [acme.example]
      match: '(?i)maintenance|migration'
      ignore: '(?i)website|client area'
      node: '\b[A-Z]{3}\d{3}KVM\b'
      locations: {ashburn: 'Ashburn|\bASH\d', chicago: 'Chicago|\bCHI\d'}
hosts:
  alpha: {provider: {name: acme, location: ashburn, node: ASH124KVM}}   # and its other fields
```

## Maintenance

Tasks run inside the daemon on a schedule (design: [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md), operation: [tasks.md](tasks.md)). Each is a key under the host's `maintenance`: `selftest` (does nothing: proves the scheduler, the state database and how a task shows up), `prune`, `ci-volumes`, `disk-guard`, `icon-digest`, `update`, `provider-notices` and `ha-repairs`.
Every task takes:

| Field | |
|---|---|
| `mode` | `off` (never runs), `dry-run` (the default: builds and records its plan, changes nothing) or `on` |
| `schedule` | Required: `every 90m` (1 minute to 30 days, counted from the last run), `daily 04:13`, or a weekday and a time, `sun 04:13` (`mon` to `sun`). A time is UTC, or in the IANA zone written after it (`mon 10:00 America/New_York`), which follows that zone's daylight saving changes. A calendar slot missed while Hermes was down is skipped, not caught up |
| `timeout` | A Go duration from `1s` to `24h`. Default `10m` (`update`: `2h`) |
| `max_objects`, `max_gb` | The most one run may remove (defaults 200 objects and 20 GB); a larger plan is refused unless a person runs it by hand with `--large` |

```yaml
hosts:
  atlas:
    maintenance:
      selftest: {mode: on, schedule: "every 1h"}
```

An unknown task name is rejected, like any unknown field.

### `prune`

Removes only these kinds of object, and nothing else (rollout/tasks-and-icons.md, rule 1). There is no "everything unused" setting.

| Field | |
|---|---|
| `ci_image_tags` | Repository patterns, such as `git.rootiest.dev/rootiest/*-ci`: every tag of a matching repository **except `:latest`** is removed when no container uses it. Each pattern must name a registry and an owner literally (`*`, `*-ci` and `*/rootiest/x` are rejected), must match a repository (no tag, digest or colon). Empty (the default) removes none |
| `dangling_images` | `true` (the default) removes untagged images nothing uses |
| `build_cache_older_than` | Removes unused build cache not used for this long (`1h` to `8760h`, default `168h`) |
| `superseded_older_than` | Off unless set (`1h` to `8760h`). Removes tagged images no container uses, of a repository that a container on this host runs a **newer** image of, built longer ago than this. A repository no container runs (a helper image) is never touched, nor a tag on the never-remove list, nor an image whose tags span repositories ([tasks.md](tasks.md#prune)) |
| `superseded_keep` | With `superseded_older_than`: how many of those images stay per repository, the newest, as rollback points (`0` to `10`, default `1`) |
| `orphaned_older_than` | Off unless set (`1h` to `8760h`). Removes tagged images no container uses that were pulled from a registry (they carry its digest), of a repository that no container on this host runs and no `ci_image_tags` pattern matches, built longer ago than this. An image built on the host and never pushed is never touched, nor a tag on the never-remove list. A pulled image a script runs by name belongs in `tooling_images` ([tasks.md](tasks.md#prune)) |

### `ci-volumes`

What failed CI jobs leave behind (the runner removes a job's volume only after a successful job).

| Field | |
|---|---|
| `volumes_older_than` | Volumes named `GITEA-ACTIONS-TASK-*` that no container references, older than this (default `6h`: a CI job older than that is not running) |
| `containers_older_than` | Off unless set. Stopped containers named `GITEA-ACTIONS-*` older than this. Only those: a blanket container prune would remove a standby container, which is stopped by design |
| `anonymous_volumes_older_than` | Off unless set. Volumes with a 64-hex name that no container references, older than this |
| `networks_older_than` | Off unless set. Networks named `GITEA-ACTIONS-*` that nothing is on, older than this. A failed job leaves its network, and each holds a `/16` of Docker's address pool (Heracles had used all of `172.17`-`172.31` on 2026-10-22). Only those names; see [tasks.md](tasks.md#ci-volumes) |

The last three differ per host on purpose (Heracles's `maintain.sh` does the first two, Atlas's `ci-prune.sh` none, and only Heracles's runner leaks networks), so they are data, not defaults.

### `disk-guard`

Watches free space and, under a low mark, stops the CI runners, so CI can never crowd out the standby data (replaces the guard half of `maintain.sh`). What it does is in [tasks.md](tasks.md#disk-guard).

| Field | |
|---|---|
| `low` | Required. Under this much free space the guard trips. A size with a unit: `6GiB` (1024-based) or `6GB` (1000-based); at least 100 MiB |
| `resume` | Free space needed before `auto_resume` starts what the guard stopped. Must be more than `low`; default `low` + 2 GiB. The gap is what stops it flapping |
| `stop` | Services (manifest ids, which must run or stand by on this host) whose containers are stopped. Empty: the guard only reports |
| `path` | A clean absolute path whose filesystem is measured. Default: the Docker Engine's data directory, asked from Docker (the filesystem that fills when images and volumes pile up, which is not always `/`) |
| `auto_resume` | Off by default: a runner the guard stopped stays stopped until a person starts it, and the status page says so |
| `prune_first` | Default `true`: when the `prune` task is `on`, its plan runs before anything is stopped, since freeing space may make stopping unnecessary |

```yaml
      disk-guard: {mode: on, schedule: "every 1m", low: 6GiB, stop: [runner-heracles]}
```

### `digest`

The weekly fleet digest ([digest.md](digest.md)): the witness only, with the settings every task takes. It needs the routes `digest` and `digest-push` in `notifications.routes`.

```yaml
      digest: {mode: dry-run, schedule: "mon 10:00 America/New_York"}
```

### `icon-digest`

A weekly ntfy message that lists the icons that are stale, unreadable or gone upstream, for the whole fleet ([icons.md](icons.md#the-weekly-digest)). **The witness only**, and the host needs a `notify` block. It takes only the settings every task takes (`mode`, `schedule`, ...); it sends nothing in `dry-run` and when there is nothing to report.

```yaml
    heracles:
      notify: {ntfy_env: docker/ntfy.env}
      maintenance:
        icon-digest: {mode: dry-run, schedule: "mon 08:00"}
```

### `update`

Applies the in-range updates of the services this host updates, one at a time, and sends one digest per run ([tasks.md](tasks.md#update)). It takes only the settings every task takes; its `timeout` defaults to `2h`. In `dry-run` it changes nothing and still sends the digest of what it would do. A night slot keeps the updates away from use (the services are down while they are recreated); the run stops at the first service that does not end well.

```yaml
    atlas:
      maintenance:
        update: {mode: dry-run, schedule: "daily 03:30"}
```

### `ha-repairs`

Re-ignores the Home Assistant Repairs notices that Supervisor raises again after every restart on a host it does not support ([tasks.md](tasks.md#ha-repairs)). Besides the settings every task takes (`schedule` is required):

| Field | |
|---|---|
| `url` | Home Assistant's base URL, `http` or `https`, without a path, query or credentials. Default `http://127.0.0.1:8123` |
| `token_file` | A file holding a long-lived access token of an administrator, alone on one line, mode `0600`. Relative to the home directory, or a clean absolute path; no `..`. Default `.config/hermes/ha-token`. It is read on every run, so a new token needs no restart. The token never goes in the manifest |
| `ignore` | Required, not empty. The issues to ignore, as `domain/issue_id`, each matching `hassio/unsupported_system_<name>` (lowercase letters, digits and `_`). No wildcards, no other domain, no duplicates |

```yaml
    ma:
      maintenance:
        ha-repairs:
          mode: dry-run
          schedule: "every 5m"
          ignore: [hassio/unsupported_system_os, hassio/unsupported_system_software, hassio/unsupported_system_job_conditions]
```

### `keys`

The public halves of the host's Hermes identity keys, `["ed25519:<base64>"]` (at most two, while one is rotated; a key may belong to one host only). `hermes keys init` on the host makes the key and prints the line. A host with keys must sign what it asks other hosts to do ([security.md](security.md)).

### `require_signed_reads`

`true` makes this host refuse a read of a replica (`/v1/replica/<service>...`) or of a lent copy (`/v1/lend/...`) that is not signed by the host that asks. Absent or `false`, such a read is served and logged. Every host that copies from this one, and the home of every group it is a backup of (with a `receive` block), needs `keys`. Not on a `haos` host. Turn it on only after every host runs a Hermes that signs its reads and knows the field: [security.md](security.md#signed-reads) has the order.

### `notify`

Where a host finds its notification credentials. **No credential enters the manifest.**

- `secrets`: the mode-`0600` YAML file with the secrets this host's notifiers name (relative to the home directory, or an absolute clean path); default `~/.config/hermes/notify-secrets.yaml`. Format: `notifiers: {ntfy-token: tk_...}`.
- `ntfy_env`: the M2 stopgap for the witness's icon digest, a file in the format the bash scripts source (`NTFY_URL`, `NTFY_TOPIC` and `NTFY_TOKEN`). When the manifest declares no `notifiers` it is read as the first ntfy notifier, with a route to it for every severity. Allowed on the witness only, and replaced by `notifiers` when the callers are moved ([notify.md](notify.md)).

### `status_page`

Where the status page runs, for `hermes status` and its Mattermost command ([status-messages.md](status-messages.md)). Optional.

```yaml
status_page:
  hosts: [heracles, atlas]         # every host running a copy: each keeps its own database, so each is told
  port: 8081                       # the page's tailnet listener on each host (default 8081)
  secret: status-messages          # the NAME of the secret holding the page's STATUS_MESSAGE_TOKEN
  command_secret: status-command   # the NAME of the secret holding the slash command's token; leave out to keep the command off
```

`command_secret` needs a mattermost notifier with `server` and `users`, which say who may use the command. A notifier of `kind: app` posts to these pages with `secret`
([below](#notifiers-and-notifications)).

### `release`

A deploy approved with a passkey ([passkey-deploys.md](passkey-deploys.md)). Optional: without it no host takes a release over the API. Fields: `site` (the approval page's HTTPS hostname, no port), `hosts` (hosts serving the page), `port` (default `8422`), `from` (devices allowed to send a release), `channels` (map of channel name to route), `notify` (default channels when a deploy names none), and `couriers` (optional hosts passing releases on to `haos` hosts).

```yaml
release:
  site: hermes.example.org   # the approval page's host name: https, no port. The passkeys are bound to it
  hosts: [atlas, heracles]   # the hosts that serve the page
  port: 8422                 # the page's port on each host's tailnet address (default 8422)
  from: [workstation]        # the devices that may send a release, by their tailnet address
  channels: {email: deploy-email, app: deploy-app, ntfy: deploy-ntfy, mattermost: deploy-mattermost}   # a channel's name: its route
  notify: [email, app]       # the channels of a deploy that names none (NOTIFY=)
  couriers: [atlas, heracles]   # the hosts that pass a release on to the Home Assistant OS hosts
```

`couriers` is optional. The first one passes an approved release on once every other host runs it, and each next one steps in 20 minutes later when it
did not ([haos.md](haos.md#passed-on-by-a-courier)). None may be a `haos` host itself, and each is listed once.

`channels` are the ways the owner is asked to approve a deploy and told how it ended
([passkey-deploys.md](passkey-deploys.md#where-the-owner-is-asked-and-told)). Each has a route of [`notifications.routes`](#notifiers-and-notifications) of
its own, which may be one that no severity uses. A name is lower-case letters, digits and dashes, and not `all`, which `NOTIFY=` takes for every channel.
`notify` is required with `channels`: at least one of them, each once. Leave out both and the request goes by the route of severity `warn` and the result
by that of `notice`.

### `netprobe`

The connectivity probe ([netprobe.md](netprobe.md)): which hosts measure their public IP, their latency to a few anchors and, optionally, their speed, and
where they publish it. Optional. Fields: `hosts` (required), `every` (`30s` to `1h`, default `1m`), `anchors` (default `1.1.1.1:443`, `8.8.8.8:443`, `gateway`), `ip_sources` (default `1.1.1.1` and `1.0.0.1` `/cdn-cgi/trace`), `mqtt` (`notifier` and `topic`, default `rootiest/hosts/{host}`), and `speed` (`every` at least `1h`, default `6h`; `download_mb` default `25`, max `500`; `upload_mb` default `10`, max `200`; `url` default `https://speed.cloudflare.com`).

```yaml
netprobe:
  hosts: [heracles, atlas]                    # the hosts that run it; each a host of this manifest, listed once
  every: 1m                                   # a Go duration between 30s and 1h (default 1m)
  anchors: ["1.1.1.1:443", "8.8.8.8:443", gateway]   # host:port = a timed TCP connect, an IP alone = ICMP, gateway = ICMP to the default gateway (these are the default)
  ip_sources: ["https://1.1.1.1/cdn-cgi/trace"]      # https URLs answering with an ip= line, tried in turn (default 1.1.1.1's, then 1.0.0.1's)
  mqtt: {notifier: ha-mqtt, topic: "rootiest/hosts/{host}"}   # publish to an mqtt notifier's brokers with its user and secret; topic is the prefix (this is the default)
  speed: {every: 6h, download_mb: 25, upload_mb: 10, url: "https://speed.cloudflare.com"}   # a speed test: every 1h to 168h, at most 500 MB down and 200 MB up (these are the defaults)
```

Anchors are listed once each. The topic prefix must be a plain topic: no `+`, `#`, spaces, leading `$`, or slashes at either end, and not the notifier's
own topic. Without `mqtt` the probe only serves `/net.json`; without `speed` it runs no speed test.

### `notifiers` and `notifications`

Top-level. `notifiers` is how to reach the owner: a map from an id to `{kind, topic, endpoints, secret}`. `endpoints` are tried in order (the first that accepts a message wins); `secret` is the **name** of a secret in the host's secrets file, never a value (an unauthenticated notifier names none). `kind` is one of:

| `kind` | `endpoints` | `topic` | `secret` is | Also |
|---|---|---|---|---|
| `ntfy` | `https://ntfy.example.org` | the ntfy topic | the bearer token | |
| `mqtt` | `mqtt://host:1883` | the publish topic (no wildcards) | the broker password | `user` (needs the secret, and the secret needs it; `{host}` in it is the sending host's name, so `hermes-{host}` is a broker user of its own on every host and one can be revoked alone), `payload` (`text`, the default, or `json`) |
| `mattermost` | the server's `https://` URL | none | the incoming-webhook id, or with `channel` the bot's access token (required) | `channel`: post as a bot account through the REST API to this channel, a channel id or `team/channel-name` (the names in its URL; the bot must be a member), instead of to the incoming webhook; `server` and `users` for buttons ([notify.md](notify.md)) |
| `email` | `smtps://host:465` (TLS from the first byte) or `smtp://host:587` (STARTTLS, which is then required: a server that does not offer it is refused) | none | the SMTP password | `user` (the SMTP login; needs the secret, and the secret needs it), `from` (`"Name <address>"`, required: the sender the server lets `user` send as) and `to` (the recipients, at least one) |
| `app` | none: it posts to every page of [`status_page`](#status_page), which it needs | none | none: it uses `status_page.secret` | `to` (required): who sees it, as groups the status page's catalog names, or `public` or `signed-in` alone. It reaches the phones with the Rootiest Status app ([notify.md](notify.md#the-status-app)). At most one in a route |

`notifications` is the policy over them ([notify.md](notify.md)): `routes` (a severity or a route name, mapped to `{notifiers: [...], deliver: first|all}`; `deliver` defaults to `first` below `critical` and `all` for `critical`; each entry of `notifiers` is a notifier or a **fallback group**, a list of notifiers tried in order until one takes the message, so `[[mail, mail-resend], mattermost]` with `deliver: all` sends by email through the first mail server that takes it, and to Mattermost), `dedupe` (`{window: 1h}`, default `1h`), `rate` (`{per_key: 1/10m, global: 30/h}`), `relay` (`false` turns off asking other hosts to send a message this host could not; default `true`), `outbox` (`{alert_after: 1h, expire_after: 24h}`; a message no notifier took is kept and retried, `/problems` says so after `alert_after`, and it is dropped, and counted in `/problems` for a day, after `expire_after`), and `actions` (`{ops: [...], ttl: 1h}`; the operations a notification may carry a button for and how long it stays valid). The severities are `info`, `notice`, `warn` and `critical`.

```yaml
notifiers:
  ntfy:   {kind: ntfy, topic: rootiest-alerts, endpoints: ["https://ntfy.rootiest.dev", "http://100.64.0.5:8080"], secret: ntfy-token}
  mail:   {kind: email, endpoints: ["smtps://mx.example.org:465"], user: noreply@example.org, secret: mail-password,
           from: "Rootiest Hermes <noreply@example.org>", to: [owner@example.org]}
  status-app: {kind: app, to: [admins]}   # the pages of status_page, with its secret
notifications:
  routes:
    warn:     {notifiers: [ntfy]}
    critical: {notifiers: [ntfy, mail], deliver: all}
    deploy-app: {notifiers: [status-app]}   # chosen by name
  dedupe: {window: 1h}
```

### `replica`

Hermes keeps its own copy of a service's `data` on each fallback, beside the bash pull, and compares the two ([rollout/replication.md](rollout/replication.md)). It takes the settings every task takes (`mode`, `schedule`, `timeout`, `max_gb`, which is also the most a run of a tree copy transfers, default 2; here `schedule: every 30m` is the **least time between comparisons**, so a big database is not fetched every cycle of the old pull; it is counted from the last run or, if that is sooner, from one generation to the next, so that one late run does not make the following ones late) and:

| Field | |
|---|---|
| `from` | The host that holds the live data. Default: the service's `home`. Required for a service that runs on several hosts at once (the hub's support desk, ntfy). For such a live pair it is also the order of its update: the `to` hosts first, `from` last, and `from` is the pair's lead ([rollout/failover.md](rollout/failover.md), "Updating a live pair") |
| `to` | The hosts that keep a copy. Default: the service's `fallbacks`. Required without them; never the `from` host, and each must carry the service |
| `stamp` | A file on the `from` host (relative to its home) that the old snapshot job writes when it has finished. When it changes Hermes snapshots at once, so its copy is seconds from the old one. Without it, Hermes snapshots at the schedule's interval |
| `installed_stamp` | The same stamp as the old pull left it on a `to` host, once it had installed that snapshot. Hermes compares only when the two are equal. Needs `stamp` |
| `install` | `true` makes Hermes install its verified copies into the standby paths on the `to` hosts |

Only `sqlite`, `boltdb` and `files` data can be replicated in M3 (Postgres and CouchDB are not), and at least one such entry is needed.

## DNS

`dns:` points the public names at the hosts through plain Cloudflare records, in place of the load balancers (docs/flip.md). Every public name is a
CNAME to a target; only the targets' A records change.

| Field | |
|---|---|
| `targets` | Each `{name, group}` (it points at that failover group's owner, moved by the group's promotion and failback) or `{name, hosts, decider, check, mode}` (a live target: the first healthy of these edge hosts, moved by the decider, a host that is not one of them). `check` is the https URL fetched at each host's public address (up: an answer under 400); `mode` is `on`, `dry-run` (the default: it says what it would do) or `off`. Every group host and live host needs a `public` address |
| `default` | The target of a name in no group (a live service's, a route Caddy serves itself) |
| `names` | The public names that are not a service's `edge.hostnames`: apexes, the wildcard, routes |
| `overrides` | `{name: target}`, when a name must not follow its rule (the hub's status page is live while its support desk follows group B) |
| `token` | The Cloudflare token's file on the hosts that move a target, relative to the home directory (default `.config/hermes/cloudflare-dns-token`) |
| `ttl` | The targets' TTL in seconds, 30 to 86400 (default 60) |

## Failover groups

A failover group is a home host and its ordered backups whose services move together; the owner allows or rejects the move of the whole group
([rollout/failover.md](rollout/failover.md)). Until the M4 cutover the bash watchers decide, and Hermes only describes the placement.

| Field | Meaning |
|---|---|
| `home` | The host the group's services normally run on. Not standalone |
| `backups` | The hosts that take over, in order; at least one, never the home, not standalone. The first needs a `promoted_marker` (how the group is known to be promoted), and can be the first backup of no other group, since its one marker could not say which is promoted. A second backup needs the group's own `marker` ([rollout/second-backup.md](rollout/second-backup.md)) |
| `decider` | The host that judges the group first, when it is not the one the rule gives (the witness, unless the witness is the group's home: then the first backup). A live decider must be one of the group's backups, where the plans run, so a group none of whose backups is the witness names one here ([rollout/gitea-move.md](rollout/gitea-move.md)), and it can name no other host. `hermes manifest check` refuses a group with a `check` (a drill group aside) whose decider, by the rule, is no backup of it, and notes one whose witness is a later backup: it decides, and promotes its own copy, before the first backup. Naming either one here says which is meant. The group's other backups decide after it, in order ([rollout/second-backup.md](rollout/second-backup.md)) |
| `marker` | The group's own promoted marker, a file relative to the home directory (or absolute), the same path on every backup: it exists on the backup that holds the group. Without it the group uses its first backup's `promoted_marker`. Required with a second backup; no other group may use the same file on any of the group's backups, and it is no host's `promoted_marker` |
| `promote` | `stop`: services a backup stops while it serves the group (Heracles's CI runner), started again by the failback once the old DNS answers for the group's target have expired (its TTL and 30 s, hermes #189). Each must run on one of the group's backups, and each backup stops only its own ([rollout/second-backup.md](rollout/second-backup.md)) |
| `failback` | Backups' part of a failback: `readable` (services whose standby copies a root process writes `0600`, handed to Hermes's user before lending) and `verify` (list of `{url, status}` checked at the home's public address before the point of no return; `status` `0` accepts any answer below `500`) |
| `receive` | Home's part of a failback: `pause_jobs` (the home's cron jobs paused while data is replaced), `start_first` (list of `{service, healthy}` started and waited on for healthy before the rest), `containers` (per-service map of compose services to stop and start with the data; default: whole compose directory), and `no_archive` (services whose trees are not archived before replacement, only their databases) |
| `drill` | `true` marks a group that exists only to be drilled: promoted and failed back only in drill mode on simulated checks |
| `fence` | What the group's home does when its backup holds the group and its own copies run (docs/rollout/failover.md, "Fencing and the boot guard"): `dry-run` (the default: says what it would stop, stops nothing), `on` (stops them, tells the owner at critical) or `off`. `hermes failover fence <group>` shows what it sees. A drill group has none |
| `self_fence` | What the group's home does when it sees neither the internet nor its decider, or, in a group with a second backup, only deciders that are cut off too (docs/rollout/failover.md, "The self-fence"): `dry-run` (the default: says what it would stop and start), `on` (stops its copies one minute before the earliest possible promotion, tells the owner at critical, and starts them again once it can tell the group has not moved) or `off`. `hermes failover self-fence <group>` on the home shows what it sees. A drill group has none |
| `notes` | Free text |

A service joins a group with `failover: <group>`:

- A **home** service must have the group's home as its `home` and the group's backups, in the same order, as its `fallbacks` (they are where its copy is kept).
- A **live** service (the hub) must run on every host of the group and have `standby_containers` on each backup: those are what a promotion starts.
- `failover: none` leaves a service where it is, silently.
- `compose_differs` lists the keys of a home service's compose that a backup's may differ in from the home's, because the backup needs them
  (`gitea.networks.hooks_net`, `gitea.environment.GITEA__security__ALLOWED_HOST_LIST`: `<compose service>.<field>`, with the environment and
  networks one key per variable or network). `hermes failover check-standby` compares a backup's compose with the home's by hashed keys
  (`GET /v1/compose/<service>` on the home, never a value) and warns of any other difference ([rollout/second-backup.md](rollout/second-backup.md), "Compose drift").
- **Data needs a copy on every backup.** For a service of a group that has `data`, `hermes manifest check` prints a note when Hermes installs no copy on one of the
  backups (no [`replica`](#replica), `mode: off`, no `install: true`, or a `to` without that backup), and when the replica's `from` is not the group's home.
  A promotion would start the service on whatever is on the backup, and a failback brings that back to the home. `hermes failover check-standby` on that backup fails
  its `data` check for the same reason, which also refuses a takeover. `standby_copy: none` on the service says it is meant, for data that may be lost; it
  silences both, changes nothing in a promotion or a failback, and does not go with `install: true`. It needs a Hermes that knows the field on every host first.
- **Unset**, a service is adopted by the group with the most members whose home is its home (a tie goes to the group name that sorts first), if its
  `fallbacks` include that group's first backup. If they do not, it has no copy there and is **uncovered**: it is not promoted. Either way
  `hermes manifest check` prints a note, so that it gets a group or `none`. Live services and services on a standalone host are never adopted.

The **decider** of a group is the witness, unless the witness is the group's home (it cannot judge its own outage); then it is the group's first backup. Its **deciders** are the decider, then the group's other backups in order: one after the first judges a promotion only while every one
before it cannot act ([rollout/second-backup.md](rollout/second-backup.md); built in steps, not yet live).

`hermes placement` (and `GET /v1/placement`, [api.md](api.md)) shows who serves each group now, its decider and members.

## Updates

A service's `update` is the range `hermes update` may move its images in (design: [rollout/failover.md](rollout/failover.md), "Newer versions"). The versions come from the
registry's tag list, never from the image's version label.

| Value | |
|---|---|
| unset | The compose file's tag is kept: its image is refreshed within the tag, as before. A moving tag (`latest`, `v3`) is taken only when the version it points at now has the same major as the one that runs. Newer versions are reported |
| `patch` | Newer releases with the same major and minor (`12.1.0` to `12.1.2`). The compose file's tag is moved to the newest |
| `minor` | Newer releases with the same major (`12.1.0` to `12.3.0`). A two-number version (`postgres:16.16`) moves to `16.17` |
| `none` | Updated by hand (LibreChat, PDS, Home Assistant): nothing is applied, not even a new image for the same tag. Newer versions are reported |

Pre-releases are never taken, and majors never. Not with `version_lock` (the lock names the version), except `none`.

A map gives a compose service a range of its own, and `default` the range of the others (none when it is left out). Use it where one compose service's versions mean something else than the app's: Postgres's minor releases are fixes only, so its sidecar can take `minor` while the app keeps to `patch`. The names are the compose file's services.

```yaml
  mattermost:
    update: {default: patch, postgres: minor}
```

`archive`, in the map, is what the update archives of the service's own data before it stops it, and so all a rollback restores, instead of its
`data` entries (hermes #349). Without it the update archives every `data` path that is not in a Docker volume and not inside a `files` tree, so a
database inside a tree goes with the whole tree, and the tree's `exclude` does not apply: Gitea's update archived its whole 6 GB data folder and
kept Gitea down for six minutes. Use it for a service whose data is large and mostly left alone by a new version (Gitea's repositories, which the
replica and the backup hold anyway): name the database and the configuration.

```yaml
  gitea:
    update: {default: minor, archive: [docker/gitea/data/gitea/gitea.db, docker/gitea/data/gitea/conf]}
```

Each path is relative to the home directory and inside one of the service's `data` entries, and every `sqlite` or `boltdb` entry must be in
one of them (a rollback onto a schema the new version migrated would not start); `hermes manifest check` says so otherwise. A SQLite
database's `-wal` and `-shm` go with it. A database in the service's compose project (a Postgres sidecar) is still archived with the list. The
rollback moves aside and restores only these paths; everything else stays as the new version left it. The plan (`hermes update --dry-run`,
`hermes update services --home`) lists what each update archives, marked `(update.archive)` when the list is this one.

The `files` entry's `exclude` is not applied to the archive by itself: the rollback moves the whole archived folder aside and unpacks the
archive in its place, so what the archive left out (Gitea's `ssh` host keys, its queues) would be gone after a rollback, not kept. Name what to
keep in `archive` instead.

**Data an update keeps no copy of.** A rollback restores what the update archived and nothing else. The plan, the update task's digest and the weekly
digest name each service whose image has read-write data the archive does not hold: a bind mount (but for the host's own folders, as `/` or the
Docker socket) or a Docker volume. This is a warning and holds no update. A mount of which `data` or `archive` names a part is not reported, since
the manifest then says what in it is the data. Answer it with a `data` entry, which has the update archive the folder; with `read_only` in the
compose file when the service only reads it; or, when no copy is meant (a cache, a media library), with `no_archive`:

```yaml
  searxng:
    update: {default: patch, no_archive: [docker/searxng/cache]}
```

Each entry is a folder relative to the home directory (what is in it is covered too), an absolute path outside it, or a Docker volume's name (for
an anonymous volume, where it is mounted). It needs a Hermes that knows the field on every host first.

In a failover group the home moves its compose file's tag only when every backup's compose file names the same image and can move with it; each backup moves its own as it follows the update (otherwise the plan says `NOFOLLOW`).

`changelog` is where the service's release notes are, an http(s) URL in which `{version}` is replaced with a version's tag. The plan links each
newer version to its notes from the first source that has them: `changelog`, else the releases of the repository the image's
`org.opencontainers.image.source` label names when it is on GitHub, Gitea or Codeberg, else the registry's page of the tag (Docker Hub, ghcr.io).
Give it where those are wrong or missing (PDS publishes no GitHub releases).

```yaml
services:
  mattermost:
    update: patch
    changelog: "https://example.com/mattermost/releases/{version}"
```

`upstream` is the repository an image's project is developed in (`github.com/owner/name`, or one on gitea.com or codeberg.org). The plan reads its
releases and its published security advisories (GitHub only). An image from a registry whose `org.opencontainers.image.source` label names the
repository needs none; an image built here always does, since its label may be its base image's. Its version is read from the tag, else from the
image's version label, and only the numbers are compared (`v3.2.8-longurl` is 3.2.8). A plain value is used for every compose service of the service,
so give a service with a database beside it a map, whose `default` is the repository of the compose services it does not name (none when left out):

```yaml
services:
  kutt:
    upstream: {server: github.com/thedevs-network/kutt}
```

A repository renamed, a version that cannot be read or a list of advisories that could not be read to its end is reported ("not checked for security
fixes"). An image with neither an `upstream` nor a
label that names one is not checked, and the plan does not say so. It needs a Hermes that knows the field on every host first.

`accepted_advisories` are the security advisories of the service you live with, by ID, each with the reason. It is for one that covers the version
that runs and has no fix (the project calls it intended, or took its fix back), which would otherwise be in every weekly digest:

```yaml
services:
  gitea:
    accepted_advisories:
      GHSA-66m4-5jjr-2rg5: works as intended; webhooks are reviewed when an admin of a repository leaves
```

An accepted advisory raises no warning; `hermes update --dry-run` lists it with its reason. As soon as its author names a version that fixes it, it is
warned of again, and accepting one that already has a fix changes nothing. It needs a Hermes that knows the field on every host first.

## Icons

`logo` and `icons` name files in `icons/color/` of the rootiest-icons repository. `hermes icons check [--manifest FILE] [--json] <checkout>`
exits 1 and lists every declared icon that is not there, and lists icons that no service declares (informational: an icon can be used
by hand elsewhere). How staleness of deployed icons is tracked and how they are deployed: [icons.md](icons.md).

### Icon targets

A service lists the places it shows an icon. Each target names the upstream file it should be a copy of and how to look at the deployed one (design: [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md), M2e):

| Field | |
|---|---|
| `source` | Required: a clean path under `icons/` of rootiest-icons: an image (`svg`, `png`, `webp`, `ico`, `jpg`; `color/raster/rootiest-notes/apple-touch-icon.png`, `color/rootiest-gists.svg`), or a service theme's file under `themes/` (`css`, `json`, `js`, `woff2`, `woff`; `themes/memos.css`, `themes/stalwart.js`, a script served beside its stylesheet). `hermes icons check` fails if the file is not in the checkout |
| `host` | The host that carries the deployment. Default: the service's `home` (else its first `live` host). It must be a host that carries the service |
| `verify` | Exactly one way to read the deployed bytes: `file` (path on the host, relative to the home directory or absolute), `container` with `path` (`/ABS/PATH` inside a running container), or `url` (`https://...` served by the service; no credentials) |
| `record` | `true` instead of `verify`, for what cannot be read back: Hermes keeps a deployment record that a person makes with `hermes icons mark` |
| `note` | Free text |

A target has `verify` or `record: true`, not both and not neither. The same source may appear more than once (it is often deployed in several places); an exact repeat is an error.

Theme targets (a `source` under `themes/`) are judged, reported and deployed exactly like icons, but they do not track the service's logo: a service whose only targets are theme files is still `icon-untracked` without an `icons_untracked` reason, and that reason may stand beside theme targets (it contradicts icon targets only).

```yaml
services:
  notes:
    logo: rootiest-notes
    icon_targets:
      - {source: color/raster/rootiest-notes/rootiest-notes-256px.webp, host: atlas, verify: {file: docker/caddy/static/pwa/notes-logo.webp}}
      - {source: color/raster/rootiest-notes/apple-touch-icon.png,      host: atlas, verify: {url: "https://notes.rootiest.com/apple-touch-icon.png"}}
      - {source: color/rootiest-files.svg,                              host: atlas, record: true}
```
