# Hermes design

Status: **draft for review** (2026-10-16). Nothing in this document is built yet. It is the plan the first milestones are
written against; decisions marked **open** are settled in review before code depends on them.

Hermes is one Go program that runs on every Rootiest server. It knows what runs on its host, tells the others, keeps standby
copies of data, decides and carries out failover, and runs the maintenance jobs that are today scattered across cron lines and bash
scripts. It replaces `rootiest-hub/deploy/{heartbeat,standby,failover}`, the per-host prune scripts, and the hand-written facts in
`rootiest-ai-private`.

## 1. Why

Today's tooling (about 1,400 lines of bash in `rootiest-hub/deploy/` plus untracked per-host scripts) was built for two hosts and two
failover groups. It works and has been drilled, but:

- The service lists are hardcoded in about eight scripts, and the forward and reverse paths are copies of each other.
- A group fails over as a whole; there is no per-service placement, no ordered fallback and no capacity check.
- Adding Prometheus (and later any host) means a third and fourth copy of the same scripts and another web of forced-command SSH keys.
- None of it can be tested without a live drill.
- The facts about the estate (what runs where, ports, images, sizes) live in hand-edited Markdown that drifts from production.

The estate is small (5 Docker hosts, about 45 containers) and it is better to build one clean mechanism now than to keep copying
scripts as it grows.

## 2. Goals and non-goals

Goals
- One static binary, the same on every host, configured by a manifest kept in git. Updating means pushing a new binary.
- A live **catalog** of what runs on each host and in what state, served by a small API, used as the source of truth for the estate.
- Per-service placement: a home host, an ordered list of fallbacks, a memory budget, and a replication method per kind of data.
- Failover that keeps today's policy (three checks, Allow/Reject, 30 minutes, automatic failback, no data lost on failback), decided by
  a **witness** host and carried out per service.
- Heartbeat and status for the existing status page, absorbed from `report.sh`.
- Maintenance jobs (prune, stale CI volumes, disk guard), later backup scheduling around restic.
- Everything testable in a **simulator** (virtual hosts, virtual clock, partitions) so most drills become tests.
- Deployable with one local command and by CI, with a canary and rollback.

Non-goals
- No general scheduler or orchestrator. Placement is a declared ordered list plus a capacity check, nothing dynamic beyond that.
- No replacement of restic, Caddy, Docker Compose, Tailscale, ntfy or Home Assistant. Hermes drives them.
- No consensus system. Authority comes from the witness plus fencing epochs (section 6), and fails static.
- Hestia's home stack (Home Assistant, Immich) is observed and monitored, never failed over.

## 3. Principles and invariants

Hermes is the thing that must keep working during an outage, so these are rules the code enforces and the tests prove.

1. **Fail static.** If Hermes crashes, hangs or loses contact, services keep running and nothing is stopped automatically. A missing
   heartbeat raises an alert; it never triggers a failover. The one exception is the **self-fence** (rollout/failover.md, M4d): a home that sees neither the
   internet nor its decider for longer than the time before its group could first be promoted stops its own copies of that group, because the
   rest of the fleet may be about to move them; it starts them again only when it can tell the group has not moved.
2. **Never two writers.** A service is started on a host only when the placement record names that host with the current epoch, and a host
   that learns of a higher epoch naming another owner stops its copy.
3. **Never stop the last good copy.** An action that would leave a service with no running owner and no verified copy is refused.
4. **Never act blind.** If a host cannot reach the internet or the other workers, it takes no failover decision (its own outage must not
   cause a failover).
5. **A human decides by default.** Promotion and failback ask for Allow/Reject; silence for 30 minutes means Allow, as today.
6. **Observation is not authority.** The catalog describes what is; the manifest and placement records say what should be. A stale or
   missing catalog entry never drives a failover decision (live probes do).
7. **No secrets in the catalog, the API or logs.** Only names of environment variables, never values.
8. **Small and boring.** Standard library first, few dependencies, one binary, SQLite for local state.
9. **One witness.** The witness role has its own epoch. A host that sees a higher witness epoch than its own demotes itself, so a witness that comes
   back after being replaced can never act on stale placement records.

## 4. Architecture

```
                    rootiest-infra (private, git)             hermes (this repo, git)
                    manifest.yaml: hosts, services      ──┐    Go source, tests, simulator
                                                          ▼
   ┌──────────── Heracles (witness, edge fallback) ───────────────────────────────────────────┐
   │  hermes (role witness): controller, placement records, approvals, fleet cache, watchers  │
   └──────────────┬───────────────────────────────┬───────────────────────────────────────────┘
        tailnet   │                               │
   ┌──────────────▼──────────┐          ┌─────────▼───────────────┐         ┌──────────────────┐
   │ Atlas (worker, edge)    │          │ Prometheus (worker)     │         │ Hestia (standalone)
   │ hermes: catalog, probes │          │ hermes: catalog, probes │         │ hermes: catalog only
   │ replicate, flip, tasks  │          │ replicate, flip, tasks  │         └──────────────────┘
   └─────────────────────────┘          └─────────────────────────┘
```

One binary, `hermes`, with subcommands. The `run` subcommand is the daemon; it reads `/etc/hermes/manifest.yaml`, finds its own host entry
by tailnet name, and starts the modules its role allows.

| Module | Runs on | Job |
|---|---|---|
| `catalog` | every host | Watches Docker (events plus periodic scan) and the host, merges with the manifest, serves it (section 5) |
| `probe` | every host | Heartbeat: health, disk, memory, backups, runner status; writes what the hub reads today |
| `replicate` | workers and witness | Snapshots data on the owner, pulls to fallback hosts (section 7) |
| `controller` | witness only | Watches owners, asks for approval, writes placement records, drives promote and failback |
| `flip` | edge hosts | Switches the per-node Caddy upstream and SSH shim target for a service |
| `tasks` | every host | Maintenance: image and build-cache prune, stale CI volume sweep, disk guard, later restic scheduling |
| `api` | every host | Read endpoints and authenticated actions on the tailnet |

Roles (from the manifest): `worker` (runs services, can be home or fallback), `witness` (controller and watchers; also runs light
services and is an edge fallback), `standalone` (observed and monitored, never moved). The witness does not need to be a separate machine
type; it is the role Heracles has because it must be independent of the hosts it judges.

## 5. Catalog and API

The catalog is the answer to "what is running, where, and is it healthy", built from the host itself and refreshed in real time. It
replaces the hand-written tables in `rootiest-ai-private` as the source of facts.

### 5.1 What it contains

Per host: name and nicknames, tailnet and public addresses, role, OS and kernel, Docker and Hermes versions, CPU count, memory total,
used and available, swap, disk total and free, load, uptime, Tailscale state, `ip_nonlocal_bind`, last restic report summary, time of the
last full scan.

Per service (a service is a Compose project or a manifest-declared group of containers):
- id, display name, group, compose directory, host, **owner** (current placement) and whether this host is its owner, a standby, or neither
- containers: name, image, image digest, state, health, restart policy, started-at, memory and CPU now, published ports with bind address
- data: declared paths with size, replication method, age of the last snapshot and of the standby copy, last backup report
- edge: hostnames served, upstream, whether the flip is pointing here
- manifest data when present: purpose, criticality, memory budget, fallbacks

Per container the exposure facts that matter for review: whether any port is bound to `0.0.0.0`, whether the Docker socket is mounted,
privileged mode, and which networks it joins. Never environment values, labels with credentials, file contents or secrets paths' contents.

### 5.2 Drift

Because the manifest says what should be and the catalog says what is, Hermes can report the difference, which replaces the manual
`infra-verify` skill:

- running container not in the manifest, or the reverse
- image differs from the manifest pin, or a service runs on a host that is not its owner or standby
- a port bound to a public interface that the manifest does not declare public
- a standby copy older than its limit, a backup report older than 26 hours, a restart policy that can start a stale copy after reboot
- a Compose project with no matching manifest entry

### 5.3 API

HTTP/JSON on the tailnet address only, port `8421` (placeholder, fixed in review). Versioned under `/v1`.

| Endpoint | Meaning |
|---|---|
| `GET /v1/host` | This host's facts |
| `GET /v1/services`, `/v1/services/{id}` | Services on this host with containers, data and edge state |
| `GET /v1/fleet` | The whole estate: this host live, every peer queried with a short timeout, each entry stamped with its age. A peer that does not answer is shown with its last-known data and `stale: true` |
| `GET /v1/placement` | The placement records (owner, epoch, fallbacks) the witness last published |
| `GET /v1/drift` | The drift report |
| `GET /v1/events` | Server-sent events: container state changes, placement changes, alerts |
| `GET /healthz` | Liveness for monitors |
| `POST /v1/actions/{name}` | Authenticated actions: `promote`, `failback`, `hold`, `drill`, `flip`, `prune`, `restart-service`. Added by milestone, read-only first |

Any host can answer `/v1/fleet`, so the answer does not depend on one host being up; the witness keeps the freshest cache.

### 5.4 Authentication

The listener binds only the host's tailnet address (never `0.0.0.0`). Each request is identified through the local `tailscaled` socket
(`whois` on the peer address), giving the node name and its ACL tags. Policy per endpoint is "reads: any tagged Rootiest node or the
owner's own devices; actions: witness tag or the owner's devices, and per-action scopes". No tokens or certificates to rotate. This
Decided 2026-10-16: **start with a node-name allowlist** from the manifest so M0 was not blocked, then **move to Tailscale tags**. Done the same day: every host
carries `tag:hermes` (`tag:rootiest-server` until 2026-11-21), and the manifest's `access` block (tag and owner) switches the API to checking Tailscale's own answer: a host is a tagged node
whose address is a manifest host's, a device is an untagged node owned by the owner, and everything else, including tailscaled being unavailable, is refused
(fails closed). The tailnet policy itself stays allow-all, so this check is the access control. It must be on before any `POST` action (M4) ships, and removing
the block is the way back to the allowlist.

### 5.5 What it replaces and what stays

- **Replaces** (hand-maintained facts in `rootiest-ai-private`): the container, port, image, RAM and data-size tables in `hosts.md` and
  `services.md`, and the `infra-verify` checks. Those documents keep the narrative (why, procedures, history); the facts are fetched or
  generated (`hermes fleet --markdown`, or the skills query the API).
- **Feeds**: the status page (instead of `catalog.json` plus heartbeat lines), the Portainer/Dockge views (no change), and the infra skills.
- **Does not replace** the manifest: the catalog says what is, not what was intended or why.

### 5.6 Icons

`rootiest-icons` is the source of truth for every logo and icon. The manifest says which icon each service uses, so the estate can answer
"which services show this icon" and notice when a deployed copy has gone stale.

**Declared.** Each service has `logo:` (an icon's file name without `.svg`, for example `rootiest-status`, or `none` if the service has no
logo) and may list more icons by role under `icons:` (the status page: `logo: rootiest-status`, `icons: {ok: icon-ok, warn: icon-warn,
bad: icon-bad}` for its favicons). `hermes manifest check` notes a service that has not said either way, and `hermes icons check <checkout>`
fails if a declared icon is not in `icons/color/` of a rootiest-icons checkout, so removing an icon from that repository is checked against
who uses it. The catalog carries the declared `logo` and `icons`.

**Tracking staleness** (milestone M2, after the catalog is on every host). A deployment is a copy, a rendering or an upload of an icon
into a service: a file in Caddy's static directory, a Pocket ID tile, a file in a volume, an image baked into a container. Whatever the
mechanism, what gets recorded is the same:

- When an icon is deployed, a **deployment record** is written next to the service: `{service, deployed_at, source_commit, icons: {role: {name, sha256}}}`.
  The hash is of the **source SVG as it was in rootiest-icons**, not of the output, so a transformed deployment (an SVG wrapped for
  Vaultwarden, a PNG rendered for Kutt, an icon embedded in the hub image) is still comparable. Initially the record is written by
  `hermes icons mark <service> --commit <sha>` after a manual deployment.
- The witness fetches the **current** hash and last-changing commit of each declared icon from rootiest-icons (the published copy at
  `https://pages.rootiest.fyi/icons/` for the hash, Gitea's API for the commit and date), hourly.
- The catalog compares them: `icon-stale` (warn: "rootiest-vault changed in `4f1c2d8` on 2026-10-14, deployed from `9a8b7c6`"),
  `icon-unrecorded` (info: declared but no record yet), `icon-missing-upstream` (error: the icon no longer exists in rootiest-icons).
  A digest of stale icons goes to the owner through ntfy; nothing is changed automatically.
- Deployments that are byte-identical copies at a known path (Opengist's `logo.svg`, the Caddy static files) can later be verified by
  hashing the deployed file itself, with no record at all.

*Refined 2026-10-16 (see [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md), M2e):* each host fetches upstream for the icons its own services declare (the witness only sends the digest). A service lists its icon **targets**, each naming the upstream file in
rootiest-icons it should equal (an SVG or one of the pre-rendered rasters) and how to read the deployed one: a file on the host, a file in a container, or the URL the service serves (which also covers logos set from a UI). The deployed bytes are hashed and compared with
the upstream file's, so no record is needed and nothing can be forgotten. Deployment records (the source hash at deploy time) remain only for what cannot be read back, such as an API-only logo or a custom render that is not a copy of an upstream file.

**Deploying** is separate from tracking, and is deliberately an explicit action rather than something that happens on every icons commit:
a brand change touches about 20 places on 5 hosts, several of them hard to see if wrong. Three stages, each useful on its own:

1. **Record and alert** (the tracking above). Small, and enough to stop icons going stale unnoticed. This is the default.
2. **`hermes icons deploy <service>`** with an **adapter** per deployment kind, each reproducing a procedure that
   `rootiest-icons/docs/deployments.md` documents today, backing up what it replaces and writing the record: copy a file or a rendered
   raster into a path on a host (Caddy's `static/` directories, Opengist's `custom/`, Dockge, Portainer, the Kutt volume), set a Pocket ID
   client logo or the app image (the API calls `rid.sh` already makes), wrap an SVG for Vaultwarden. The hub's own icons are embedded in its
   image, so they stay a hub release, but Hermes can verify them. Each adapter is a few dozen lines and testable against a fake filesystem.
3. **CI**: a workflow in `rootiest-infra` triggered by icons changes runs `hermes icons check` and the staleness check and opens an issue
   or pings ntfy. Whether it may also run the deploy is left as an owner decision per service; the recommendation is that it does not.

**Pocket ID tiles** (decided 2026-10-16). Seventeen OIDC clients each show a service's icon. A service names its client (`oidc_client:`) and the
adapter derives the tile from the service's own `logo`, so an icon is stated once. The owner is considering pointing some or all tiles at the
**emblem** alone (the small mark without the Rootiest logo; most emblems are not exported into the icons repository yet, though their sources
exist). If that happens it is a second field, `emblem:`, next to `logo:`, with the same rules throughout: the same checks, records and staleness
tracking, and an adapter option saying which of the two a target uses. The singular name is deliberate, to match `logo`.

## 6. State, authority and fencing

- **Manifest** (git, reviewed): hosts, roles, services, fallbacks, budgets, data, health checks, policy values.
- **Placement record** per service: `{service, owner, epoch, since, reason}`. Written only by the controller on the witness, stored in its
  SQLite database, and **published to every host** (`/v1/placement` and pushed to peers), so each host can act fail-static from its last copy.
- **Epoch**: increments on every placement change. A host that sees a higher epoch naming another owner stops its local copy (this is the
  minute-by-minute guard that today's `boot-guard.sh` approximates). A host never starts a service on its own initiative.
- **Witness failure** (decided 2026-10-16: manual adoption): no automated decisions are made and services keep running (fail static). The
  workers watch the witness and, when it has been silent for a configured time (default 10 minutes), ask the owner what to do through the
  approval channels (ntfy action buttons and the Home Assistant notification). The buttons are **Adopt on Atlas**, **Adopt on Prometheus** (one per
  eligible worker) and **Keep as is**. Silence never adopts: the question is repeated hourly. Only the first eligible worker in the manifest
  order sends the request, to avoid duplicates. Adoption runs `hermes witness adopt` on the chosen host: it takes the highest-epoch placement
  copy it holds, increments the witness epoch, and starts the controller. The old witness, when it returns, sees the higher witness epoch and
  demotes itself (invariant 9).
- **Partitions**: if the owner is partitioned but running while the witness promotes a fallback, writes on the old owner can diverge. The
  three-check rule, the approval step and the 30-minute window exist to make that rare; fencing makes it self-correct when the partition
  heals (the old owner stops, and its extra writes are kept aside for review, never silently dropped).
- **Approvals**: the existing ntfy Allow/Reject channel and MQTT/Home Assistant channel are reused unchanged through an adapter. Mattermost buttons (through an incoming webhook) and signed links are added by the notification function: each button carries a signed, expiring, single-use token naming the operation and the host that runs it, so any Hermes can receive a press and forward it. See [notify.md](notify.md).

## 7. Placement, replication and failover

### 7.1 Service declaration (manifest excerpt)

```yaml
hosts:
  atlas:      {tailnet: 100.113.47.58,  role: worker,     edge: true}
  heracles:   {tailnet: 100.123.110.111, role: witness,    edge: true}
  prometheus: {tailnet: 100.125.84.42,  role: worker}
  hestia:     {tailnet: 100.117.130.93, role: standalone}

services:
  gitea:
    compose: docker/gitea
    home: prometheus
    fallbacks: [atlas, heracles]          # first host that is healthy and passes the capacity check
    budget: {ram_mb: 900, disk_gb: 12}
    criticality: high
    health: {http: "http://{host}:3675/api/healthz"}
    data:
      - {path: docker/gitea/data/gitea/gitea.db, kind: sqlite}
      - {path: docker/gitea/data, kind: files, exclude: [gitea/queues, gitea/indexers, gitea/sessions, gitea/log]}
    edge:
      hostnames: [git.rootiest.dev]
      flip: {caddy: gitea, shim: gitea}
    version_lock: {image: "gitea/gitea:28.1.0"}
```

### 7.2 Replication kinds

| Kind | Used by | Method |
|---|---|---|
| `sqlite` | Pocket ID, Vaultwarden, Gitea, Opengist, Memos, Kutt, Tinyauth, ntfy, hub | Online backup with a busy timeout into a `.tmp` file, renamed on success (what `snapshot.sh` does) |
| `boltdb` | Portainer | Pause the container for the second the copy takes |
| `postgres` | Mattermost, Joplin, Wakapi | **Decided: dump-based.** A consistent `pg_dump` on the owner at a per-service interval (default 5 minutes), pushed to the fallbacks and restored on promotion; the loss window is that interval. Streaming replication can be added per service later if one needs it |
| `couchdb` | LiveSync | CouchDB's own replication, observed rather than managed |
| `files` | repos, uploads | `rsync` read-only pull over the tailnet with excludes |
| `none` | stateless services | Nothing to copy |

Copies are standby copies, not backups; restic remains the backup. Replication runs only while the service is healthy on its owner and
does nothing on a promoted fallback until failback.

### 7.3 Capacity check ("refuse and pass on")

At promotion time the controller picks the first fallback in the service's list that is healthy, reachable, holds a fresh copy and has
`MemAvailable` above the service's budget plus a reserve (and disk above the budget). A host that fails any of these is skipped with a
recorded reason; if all fail, the controller alerts and holds. The budgets are declared, not learned.

### 7.4 Failure detection

Per service, three independent checks must agree for three minutes (as today): the owner host does not answer (a public TCP check and
a tailnet ping), and the service's own health check fails. A hung service with a healthy host counts (decided for Gitea, 2026-10-16),
which requires fencing first: promotion asks the old owner to stop the service (best effort) before starting the new copy.

### 7.5 Flip (edge switching)

DNS cannot point at Prometheus (Cloudflare's plan is at its origin limit), so public traffic keeps entering through Atlas or Heracles
and Caddy chooses the backend. Each edge host has a per-service **upstream snippet** (a small file imported by the Caddyfile, under the
already-mounted per-node `errors/` directory) and, for services with SSH, a **shim target file**. `flip` rewrites them, validates the
Caddy config, reloads, and rolls back on failure. Ordinary placement changes use the same code as failover, so a planned move and an
emergency promotion are the same operation with different triggers.

### 7.6 Policy parity

The policy is carried over unchanged and covered by tests: request after 3 minutes of agreement, Allow now, Reject holds and re-asks
hourly, 30 minutes of silence allows, requests re-sent every 5 minutes, failback offered after 5 minutes of health, failback moves the
newest data home before traffic moves, any failure restarts the backup's copy so data always has a running owner.

## 8. Heartbeat and status

The `probe` module reproduces what `heartbeat/report.sh` reports (container health, disk, memory, restic report age, runner status from
Gitea's database, standby age) and writes it in the existing format until the hub reads the catalog API directly. Cut over host by host
with the old script running in parallel and the two outputs compared, then retire the script.

## 9. Maintenance tasks

Scheduled inside the daemon (no cron): image and builder prune with an allow-list of tooling images that must never be removed (the standby,
failback and restic helper images), stale CI volume sweep (`GITEA-ACTIONS-TASK-*` volumes left by failed jobs, older than six hours and
unreferenced), disk guard that stops a runner when free space is low, runner health. Backup scheduling around restic (dumps, report JSON, the
B2 key per host) comes last and wraps the existing `restic/` job code rather than rewriting it.

## 10. Testing

- **Unit tests** for the state machine, manifest parsing, capacity check, drift detection and policy timing, on a fake clock.
- **Simulator** (`internal/sim`): virtual hosts with fake Docker, files, network and Tailscale, deterministic partitions and crashes.
  Scenarios: owner crash, hung service, partition then heal (fencing), witness loss, reject and silence timeouts, capacity refusal cascade,
  failback with writes on the backup, simultaneous failures, an agent that dies mid-promotion. The invariants in section 3 are asserted after
  every step of every scenario.
- **Golden tests** that replay the behaviors the bash scripts have today (their decision tables) against the Go implementation.
- **Live drills** remain, but become confirmation of a design the simulator already covers.
- CI runs `go vet`, tests with the race detector and the simulator on every PR.

## 11. Repositories, build and deploy

| Repo | Visibility | Holds |
|---|---|---|
| `hermes` (this) | public-able | Go source, simulator, docs, install scripts. No topology, no addresses beyond examples |
| `rootiest-infra` | private | `manifest.yaml`, host notes, the approvals configuration, the TODO file. Reviewed by PR; every change validated by `hermes manifest check` in CI |
| `rootiest-hub` | existing | Status page client. Reads the catalog API; its own deploy gets the same pipeline |

Layout of this repo (target):

```
cmd/hermes/        main and subcommands (stdlib flag, no CLI framework)
internal/catalog/  Docker + host observation, drift
internal/api/      HTTP server, tailnet identity
internal/manifest/ schema, loading, validation
internal/state/    SQLite (pure Go driver), placement records
internal/replicate/ internal/failover/ internal/flip/ internal/probe/ internal/tasks/
internal/sim/      simulator
docs/              design (this file), operations, API reference
deploy/            systemd user unit, install and update scripts
```

Dependencies stay few: a pure-Go SQLite driver, a YAML library, and the standard library for HTTP and the Docker Engine API over its Unix
socket (a handful of calls). A single static `linux/amd64` binary; versioned and stamped with the commit.

**Deploy.** Hermes runs as a systemd **user** service for `rootiest`, with `loginctl enable-linger` run once per host by the owner (a user service
cannot start at boot without it); after that nothing needs sudo. Files live under the user's directories: releases in `~/.local/share/hermes/`
(a `current` symlink, swapped atomically, and `previous`) and the manifest in `~/.config/hermes/manifest.yaml`. `make deploy` builds, checks the
manifest, and installs host by host, canary first: each host verifies the checksum, restarts, waits for `/healthz` to report the new version and
**rolls back by itself** on failure. The local command must work with Gitea down; CI deploy on merge to `main` (build and test, canary, then the rest,
through a deploy key restricted to the installer) is a convenience that calls the same scripts and is never needed for failover. There is no unattended
self-update. **The manifest is pushed with the binary** (decided 2026-10-16): deploy ships both, validated, so a host never needs Gitea or the network to
know its own configuration. Details: [deploy.md](deploy.md).

## 12. Migration plan (strangler, shadow first)

Each stage ends in a state where the old scripts still work and can be switched back.

| Milestone | Delivers | Exit criteria |
|---|---|---|
| **M0** (done 2026-10-16) | Repo scaffold, manifest schema and `manifest check`, `hermes catalog` and the read-only API on every host (user service), `just deploy`, CI. No actions | Catalog matches `docker ps` on all five hosts; drift report understood; deploy and rollback exercised |
| **M1** (done 2026-10-16, see [rollout/heartbeat.md](rollout/heartbeat.md)) | Heartbeat parity, status page reads the heartbeat pages | Outputs match the bash heartbeat on each host; old script retired host by host. Talos keeps the old heartbeat (HAOS cannot run Hermes) |
| **M2** (done 2026-10-17, see [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md)) | Maintenance tasks (prune with allow-list, stale CI volume sweep, disk guard); icon deployment records and the stale-icon check (section 5.6, stage 1) | Replace `ci-prune.sh`, `maintain.sh`, Iolaus's cron; no tooling image ever removed; every declared icon has a record or an explained gap |
| **M3** (done: Hermes's copies replaced the bash pulls at the replication cutover, 2026-10-22, see [rollout/replication.md](rollout/replication.md)) | Replication in shadow: Hermes copies beside the old pull and compares | Byte-level or logical match for a week, per kind |
| **M3.5** (built in slices M3.5a to d, see [notify.md](notify.md); its action buttons went live with M4) | One notification function in the binary: notifiers (ntfy, MQTT, Mattermost) and severity routes in the manifest with endpoint and channel failover, `hermes notify`, `POST /v1/notify`, a key on every host | Every existing alert goes through it; a drill with the first ntfy endpoint blocked still delivers; the M4 simulator can assert on a fake notifier |
| **M4** (done 2026-10-26: groups A and B taken over 2026-10-22 and the bash failover retired 2026-10-23, the DNS flip, Gitea's group C; see [rollout/failover.md](rollout/failover.md), [flip.md](flip.md), [rollout/second-backup.md](rollout/second-backup.md)) | Controller, flip, simulator-proven failover; live first on a low-risk service, then Gitea (the pilot), then the rest | All simulator scenarios pass; a live drill per service class; group A and B watchers retired |
| **M5** (done 2026-10-27, see [rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md)) | Backup scheduling and report generation around restic; icon deploy adapters (section 5.6, stage 2) | Reports identical to today's; restore tests unchanged |
| **M6** (done 2026-10-28, see [rollout/generated-docs.md](rollout/generated-docs.md)) | Docs generated from the catalog; infra skills use the API. Iolaus stays for now (the owner, 2026-10-27; its retirement is decided later) | `rootiest-ai-private` facts reduced to narrative |

The Gitea move (issue #55 in `rootiest-ai-private`) became the pilot of M4, so the group C bash scripts were never written: Gitea moved to
Prometheus on 2026-10-24 as group C ([rollout/gitea-move.md](rollout/gitea-move.md)).

## 13. Decisions and open questions

Decided on 2026-10-16:

| # | Question | Decision |
|---|---|---|
| 1 | Witness resilience | Manual adoption, offered through ntfy and Home Assistant buttons (adopt on a chosen worker, or keep as is); silence never adopts; witness epoch protects against a returning old witness (sections 3 and 6) |
| 2 | Postgres standbys | Dump-based, per-service interval (section 7.2) |
| 3 | API identity | Node-name allowlist first, then Tailscale ACL tags, required before any `POST` action (section 5.4) |
| 4 | Where the manifest comes from at runtime | Pushed with the binary (section 11) |
| 5 | Hestia | Everything is listed; Home Assistant Supervisor containers are marked unmanaged and hidden from the default fleet view |
| 6 | Catalog "service" unit | One Compose project; an optional manifest `group` joins projects that form one stack |
| 7 | Runner placement | Done: two runners on Prometheus (user and org scope), which the CI deploy job can use |
| 8 | Metrics endpoint | Not in M0; add only when something will scrape it |

Still open (reviewed 2026-10-28, after M6):

1. **The API port and the access names.** In use since M0 and relied on by its clients (`fleet.sh`, `hermes docs`, the Home Assistant relay, the hosts themselves):
   port `8421`, tag `tag:hermes` for hosts and `device_tags: [tag:server]` in the manifest's `access` block. Settled in practice;
   [api.md](api.md) still calls the port a placeholder, so changing it is a decision of its own.
2. **Witness adoption by button**, with the witness-silence time and the approval wording per host in the manifest. Not built
   ([rollout/failover.md](rollout/failover.md), "Not in M4").
3. **The status page and the catalog.** Since M1 the status page reads each host's heartbeat pages, not `/v1/fleet`, so no cache on the witness
   was needed. Reading Hermes's catalog instead of rootiest-hub's `config/catalog.json` is later work ([rollout/generated-docs.md](rollout/generated-docs.md), "Not in M6").
