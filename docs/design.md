# Hermes design

Status: **describes Hermes as built** (reviewed 2026-12-21). It started as the plan of 2026-10-16, which the rollout ([rollout/](rollout/README.md))
then built a piece at a time; where the build departed from the plan, this document follows the build and says why. The topic documents
([README.md](README.md)) hold the detail; this one holds the shape and the reasons.

Hermes is one Go program that runs on every Rootiest server. It knows what runs on its host and tells the others, keeps standby copies of data,
decides and carries out failover a group of services at a time, points the public DNS names at whichever host serves them, sends every alert
and question to the owner, and runs the upkeep that used to be scattered across cron lines and bash scripts: pruning, disk guards, image
updates, the backups' file lists and reports, the weekly digest. It replaced `rootiest-hub/deploy/{heartbeat,standby,failover}`, the per-host
prune scripts, and the facts the infra skills used to keep by hand.

## 1. Why

The tooling before Hermes (about 1,400 lines of bash in `rootiest-hub/deploy/` plus untracked per-host scripts) was built for two hosts and two
failover groups. It worked and had been drilled, but:

- The service lists were hardcoded in about eight scripts, and the forward and reverse paths were copies of each other.
- Adding a third host (Prometheus, then any other) meant a third and fourth copy of the same scripts and another web of forced-command SSH keys.
- None of it could be tested without a live drill.
- The facts about the estate (what runs where, ports, images, sizes) lived in hand-edited Markdown that drifted from production.

The estate is small (six hosts, about 45 containers), and one clean mechanism was cheaper than copying scripts as it grew.

## 2. Goals and non-goals

Goals
- One static binary, the same on every host, configured by one manifest kept in git and signed by the owner. Updating means deploying a new
  binary and manifest.
- A live **catalog** of what runs on each host and in what state, served by a small API, compared with the manifest to report drift.
- **Failover groups**: a home host and an ordered list of backups per group, keeping the bash policy (three checks, Allow/Reject, 30 minutes of
  silence allows, automatic failback, no data lost on failback), decided by the group's deciders and carried out by plans that can be undone.
- Public DNS that follows the groups, without a paid load balancer.
- Heartbeat pages for the existing status page, and one notification function for every alert and question.
- Upkeep (prune, CI volumes, disk guard, image updates within declared ranges) and the restic jobs' file lists, dumps and reports.
- Everything that decides testable in a **simulator** (virtual hosts, virtual clock, partitions), so most drills are tests first.
- Deployable with one local command that works with Gitea down, a canary first, and a rollback on each host by itself.

Non-goals
- No general scheduler or orchestrator. Placement is a declared ordered list plus a room check, nothing dynamic beyond that.
- No replacement of restic, Caddy, Docker Compose, Tailscale, Cloudflare DNS, ntfy or Home Assistant. Hermes drives or reads them.
- No consensus system. Authority comes from the order of a group's deciders, the backups' promoted markers and the owner's answer, and it fails
  static (section 6).
- The standalone hosts (Hestia with Home Assistant and Immich, Iolaus, Talos) are observed and monitored, never failed over.

## 3. Principles and invariants

Hermes is the thing that must keep working during an outage, so these are rules the code enforces and the simulator checks after every step.

1. **Fail static.** If Hermes crashes, hangs or loses contact, services keep running and nothing is stopped automatically. A missing heartbeat
   raises an alert; it never triggers a failover. The one exception is the **self-fence**: a home that sees neither the internet nor its decider
   (or only deciders cut off with it, while another may act) for longer than the time before its group could first be promoted stops its own copies of that group, because the rest of the fleet may be
   about to move them, and starts them again only when it can tell the group has not moved ([rollout/failover.md](rollout/failover.md)).
2. **Never two writers.** A host serves a group's standby copies only while it holds the group's promoted marker, and the home's **fence** stops
   the home's copies once another owner's marker has been heard and the promotion has stood for a minute. The fence and the self-fence only ever
   stop; neither can start anything.
3. **Never stop the last good copy.** Every stop is preceded by a check that another copy is running or verified, and every step that fails puts
   the services back where they were serving.
4. **Never act blind.** A host that cannot reach the internet takes no failover decision, and no host ever decides about its own outage.
5. **A human decides by default.** Promotion and failback ask Allow/Reject; 30 minutes of silence means Allow. A later backup whose copy is not
   fresh is promoted only by an explicit Allow, never on silence.
6. **Observation is not authority.** The catalog describes what is; the manifest and the markers say what should be. A stale or missing catalog
   entry never drives a failover decision (live probes do).
7. **Every action is a plan first**, recorded in `state.db`, resumable after a crash, shown by `hermes failover plan`, and stopped by the kill
   switch (`~/.config/hermes/tasks.off`). Anything that changes a host has a mode, `off`, `dry-run` (the default) or `on`.
8. **A hold means a person is in charge.** While a group is held, nothing is asked or done for it, on every one of its deciders.
9. **No secrets in the catalog, the API, the manifest or logs.** Only names of secrets, never values. Every host has credentials of its own,
   writes between hosts are signed with host keys, and a host runs only a manifest the owner signed ([security.md](security.md)).
10. **Small and boring.** Standard library first, three dependencies (a YAML library, `x/sys`, a pure-Go SQLite driver), one binary, SQLite for
    local state.

## 4. Architecture

```
          rootiest-infra (private, git): manifest.yaml, signed at deploy by the owner's key
          hermes (this repo, git): Go source, tests, simulator, deploy scripts
                         │  make deploy: binary + manifest + signature, canary first
       ┌─────────────────┼─────────────────────────┬──────────────────────────┐
       ▼                 ▼                         ▼                          ▼
  Atlas (worker,     Heracles (witness,       Prometheus (worker)       Hestia, Iolaus (standalone)
  edge): home of A,  edge): home of B,        home of C (Gitea),        catalog, heartbeat, tasks;
  backup of B and C  backup of A and C,       moves the live DNS        Talos (standalone, Home
                     default decider          targets                   Assistant OS add-on, no API)
       └──────────────── tailnet: the Hermes API on each host, port 8421 ─────────┘
```

One binary, `hermes`, with subcommands. `hermes run` is the daemon, a systemd user service. It reads `~/.config/hermes/manifest.yaml` and its
signature, finds its own host entry by its tailnet address, and starts what the manifest configures for that host: the API, the catalog, the
heartbeat pages, the tasks, replicas, the fence and deciders of its groups, the connectivity probe. A host on the `haos` platform (Talos) runs a
reduced set with no API and no Docker ([haos.md](haos.md)).

**Hosts** have one of three roles: `worker` (runs services; can be a home or a backup), `witness` (exactly one host: the default decider, which
must be independent of the hosts it judges; it also sends the weekly digests and may run light services) and `standalone` (observed and
monitored, never failed over).

**Failover groups** are what moves. Each has a **home** and an ordered list of **backups**. Its **deciders** are, in order, its decider (the
group's `decider:` if set; else the witness, unless the witness is the group's home; else the first backup) followed by its other backups. So
Heracles decides groups A and C, and Atlas decides group B, which Heracles is home to. The other hosts act as **witnesses** in the checks: they
are asked whether they still reach a home, a second opinion that keeps a split tailnet from looking like an outage.

| Mechanism | Packages | Topic document |
|---|---|---|
| Catalog and drift | `catalog`, `composecheck`, `dockeract` | [catalog.md](catalog.md), [compose.md](compose.md) |
| API and identity | `api`, `hostkey`, `trust` | [api.md](api.md), [security.md](security.md) |
| Heartbeat and probes | `probe`, `netprobe`, `statuspage`, `pageapi` | [heartbeat.md](heartbeat.md), [netprobe.md](netprobe.md), [status-messages.md](status-messages.md) |
| Replication | `replicate`, `standby` | [rollout/replication.md](rollout/replication.md) |
| Failover | `placement`, `failover`, `failback`, `executor`, `fence`, `selffence`, `approval`, `state` | [rollout/failover.md](rollout/failover.md), [rollout/second-backup.md](rollout/second-backup.md) |
| The DNS flip | `edgedns`, `edgelive` | [flip.md](flip.md) |
| Notifications | `notify`, `ntfy`, `mqttc`, `hass` | [notify.md](notify.md) |
| Tasks and jobs | `tasks`, `schedule`, `jobs`, `maintenance`, `update`, `digest`, `backupjob` | [tasks.md](tasks.md), [maintenance.md](maintenance.md), [digest.md](digest.md), [backup.md](backup.md) |
| Icons | `icons` | [icons.md](icons.md) |
| Generated docs | `docs` | [rollout/generated-docs.md](rollout/generated-docs.md) |
| The simulator | `sim` | section 11 |

## 5. Catalog, drift and the API

### 5.1 The catalog

The catalog answers "what is running, where, and is it healthy", from the host itself: Docker's events plus a periodic scan, merged with the
manifest. Per host it records the kernel, CPUs, memory, swap, disk, load, uptime, the Docker and Hermes versions and which manifest the host
runs. Per service (one Compose project, or several joined by a manifest `group`) it records the containers (image and digest, state, health,
restart policy, ports with their bind address, networks), the exposure facts a review needs (a port on `0.0.0.0`, the Docker socket mounted,
privileged mode), its role on this host (owner, live, standby or unexpected) and its declared icons. It never records environment values,
labels with credentials or file contents ([catalog.md](catalog.md)).

### 5.2 Drift

The manifest says what should be and the catalog what is, so Hermes reports the difference: a declared service not running or unhealthy, an
undeclared one, a service on a host that is neither its home nor a backup, a standby running while the home serves, an image that differs from
its lock, a public bind the manifest does not declare, a restart policy that could start a stale copy after a reboot, and the compose standard's
rules ([compose.md](compose.md)). The codes are listed in [catalog.md](catalog.md).

### 5.3 The API

HTTP/JSON on the tailnet address only, port `8421`, versioned under `/v1`. Any host answers `GET /v1/fleet`: itself live and every peer asked
with a short timeout, a peer that does not answer shown with its last-known data marked stale, so no single host has to be up for the answer.
Reads cover the host, services, drift, placement, tasks, icons, history, replicas and the checks' second opinions. Writes are few and narrow:
host-to-host calls (a group's receive, quiesce and hold, a replica's copy, an update's pairing, a notification relayed), always signed, and the
owner's button presses. Reads of replicas are signed too, and a host can require it. Drills, moves, pruning and DNS changes are commands run on a host, not API actions. The endpoints are in [api.md](api.md).

### 5.4 Who may call

The listener binds only the host's tailnet address. Each request is identified through the local `tailscaled` (`whois` on the peer address):
a **host** is a node carrying the manifest's tag whose address is a manifest host's, a **device** is an untagged node owned by the owner, and
everything else, including `tailscaled` being unavailable, is refused. Hermes does its own access control on top of the tailnet rather than
relying on the tailnet's ACLs. On top of that:

- a write from another host carries a signature by that host's **identity key**, checked against the public keys in the manifest (two may be
  listed during a rotation);
- a button press carries a signed, expiring, single-use **action token** naming the operation and the host that runs it, so any Hermes can
  receive a press and forward it;
- the manifest itself is signed by the owner (an SSH signature from a FIDO2 key), and a host refuses an unsigned manifest or one older than the
  one it runs.

Details: [security.md](security.md), [notify.md](notify.md).

### 5.5 Icons

`rootiest-icons` is the source of truth for every logo. Each service declares its `logo` (or `none`) and its icon **targets**: the upstream file
it should equal and how to read the deployed copy (a file on the host, a file in a container, or a URL the service serves). Each host hashes its
own targets against upstream, so staleness is found without records; a deployment record is kept only for what cannot be read back.
`hermes icons deploy` reproduces the documented manual procedures with an adapter per kind, backing up what it replaces. A digest of stale icons
goes to the owner weekly; nothing is changed automatically ([icons.md](icons.md)).

## 6. Authority and fencing

- **The manifest** (git, reviewed, signed): hosts, roles, groups, services, budgets, data, policy values.
- **Promoted markers** are the authority. A backup that promotes a group writes the group's marker on itself; a failback clears it. There is no
  central record to lose: every host **derives** each group's placement (`{group, owner, epoch, since, reason}`) every 30 seconds, by asking
  each backup over `GET /v1/placement` whether it holds the marker. The home is the owner unless a backup holds it. The epoch is counted and shown,
  not used as a token.
- **One decider at a time.** The n-th decider judges a promotion only while every decider ahead of it cannot act (its API silent, `tailscale ping`
  failing, and no witness reaching it, for 3 minutes), and only if it can see the internet itself. A decider that comes back while another backup
  serves the group is held, and the backup that serves decides its own failback ([rollout/second-backup.md](rollout/second-backup.md)).
- **The fence** runs on each home every 30 seconds and stops the home's copies of a group only when another owner's marker was heard within
  2 minutes, the promotion has stood for a minute, and this host's own receive of the promotion has not begun. It uses `docker compose stop`,
  never removes, and tells the owner at critical. **The self-fence** (section 3, invariant 1) covers the home that can hear no one.
- **Partitions.** If the home is cut off but running while a backup is promoted, writes on the home could diverge. The three checks, the
  witnesses' second opinion, the approval and the 30-minute window make that rare; the fence and the self-fence stop the home's copies; and the
  failback's receive sets the home's old data aside rather than dropping it.
- **Approvals** are Hermes's own signed buttons, sent through the notification function: ntfy action buttons, Mattermost buttons, Home Assistant
  notifications, and signed links to a confirmation page for kinds without buttons. The answer is recorded on the decider that asked.
- **Holds.** `hermes failover hold <group>` puts a person in charge: the hold is pushed to every decider of the group, and nothing is asked or
  done until it is released.
- **Witness loss.** If the witness is down, the groups it decides fall to their next decider where there is one. A group whose only decider is
  the witness waits: nothing moves (fail static), and the owner can act by hand. Adopting the witness role on another host was planned and is
  not built (section 14).

## 7. Failover

### 7.1 Declaring it (manifest excerpt)

With example names and addresses; the schema is [manifest.md](manifest.md), and a fuller example is
[examples/manifest.example.yaml](examples/manifest.example.yaml).

```yaml
hosts:
  alpha: {tailnet: 100.64.0.1, public: 203.0.113.10, role: worker, edge: true, ram_mb: 4096}
  beta:  {tailnet: 100.64.0.2, public: 203.0.113.20, role: witness, edge: true, ram_mb: 2048}
  gamma: {tailnet: 100.64.0.3, public: 203.0.113.30, role: worker, ram_mb: 12288}

failover_groups:
  core:
    home: gamma
    backups: [beta, alpha]                 # in order; the witness (beta) decides, then alpha
    marker: docker/failover/PROMOTED-CORE
    check: {url: "https://git.example.com/"}

dns:
  targets:
    - {name: core.example.com, group: core}   # its A record follows the group's owner
  default: core.example.com

services:
  git:
    logo: none
    compose: docker/git
    home: gamma
    fallbacks: [beta, alpha]
    failover: core                         # moves with the group
    budget: {ram_mb: 900}
    data:
      - {path: docker/git/data/gitea/gitea.db, kind: sqlite}
      - {path: docker/git/data, kind: files, exclude: [gitea/queues, gitea/indexers, gitea/sessions, gitea/log]}
    edge: {hostnames: [git.example.com]}   # a CNAME to the group's DNS target
    update: minor                          # nightly updates within this range
```

### 7.2 Replication

Hermes copies each group's data from the home to its backups over its own API, on a schedule per service, and installs it into the standby's
data directory. Copies are standby copies, not backups; restic remains the backup ([backup.md](backup.md)).

| Kind | Method |
|---|---|
| `sqlite` | A consistent snapshot taken on the home through the API, never a copy of a live file. It travels whole, gzip-compressed, and is checked against the hash of the plain file before it is installed |
| `files` | An incremental copy: the backup asks for the tree's manifest and fetches what changed, with excludes |
| `boltdb` | Inside a files tree, with the container paused for the second the copy takes (Portainer) |
| `none` | Stateless; nothing to copy |
| `postgres`, `couchdb` | Declared for backups and the catalog, not replicated: no service with such data has a backup ([rollout/failover.md](rollout/failover.md), "Not in M4") |

Root-owned volumes are read through Docker's archive endpoint, so nothing needs root on the host. Services that run on two hosts at once
(`live:`) keep their own data or replicate one way. Replication runs only while the home serves, and does nothing on a promoted backup.

### 7.3 Detection

Per group, three checks must agree for three minutes ([rollout/failover.md](rollout/failover.md), "The policy"):

1. HTTPS to the home's public address, resolved there by force, gets **no response at all** (a 5xx means the home is alive);
2. `tailscale ping` to the home fails, unless a witness still reaches it;
3. the witnesses, asked for the group's check URL at the home's address, get no response either.

A hung service on a healthy home is not an outage: the home answers, and the owner is told instead. A decider that cannot see the internet
counts its own blindness instead of the home's outage, and says so after ten failures.

### 7.4 Promotion and failback

A promotion is a plan the decider asks the owner about and the backup runs: check the room, set the marker, point the group's DNS target, start
the standby copies. **Room** is the backup's declared `ram_mb` less a margin, against the budgets of what it would then run; a backup without room
refuses, and the turn does not pass to the next backup by itself. A failback is offered after the home has been healthy for 5 minutes and goes
straight home from any backup: stop the copies on the backup, move the newest data home (the home's old data set aside), check, point the target
back, clear the marker. Each step has an undo, and a failed step puts the services back where they were serving; past its point of no return (a copy
serves) a plan only goes forward, and is tried again until it ends. A restart of Hermes undoes nothing: the next run settles what a plan left from its
record, before it judges the home ([rollout/failover.md](rollout/failover.md), "A plan the decider did not see the end of"). A planned move (`hermes failover
move`) and an emergency promotion are the same operation with different triggers.

### 7.5 The DNS flip

Every public name is a CNAME to a **target**, and only the targets' A records change. A group's target is pointed by its decider inside the
promotion and failback plans; targets for names served on both edges (`live`) are pointed at the first healthy edge by a host outside them,
with no one asked. Each mover has its own Cloudflare token, limited to DNS edits and its own address. Clients that hold a stale address are
answered anyway by Caddy's fallback to the peer edge. This replaced Cloudflare's load balancers, which also lifted their limit on origins and let
Gitea move to Prometheus as a group of its own ([flip.md](flip.md), [rollout/gitea-move.md](rollout/gitea-move.md)).

### 7.6 Policy

The bash policy carried over unchanged, proven by golden tests that replay its decision tables: ask after 3 minutes of agreement, Allow acts at
once, Reject holds and asks again hourly, 30 minutes of silence allows, requests are re-sent every 5 minutes, failback is offered after 5 minutes
of health, failback moves the newest data home before traffic moves, and any failure restarts the backup's copy so data always has a running
owner. Added since: holds, a growing retry delay (1 to 15 minutes) for a promotion that is blocked, a service that cannot start costs only
itself, and the freshness rule for a later backup (a copy older than 30 minutes is asked about with its age and never promoted on silence).

## 8. Heartbeat and status

Hermes serves the pages the status page reads (`/`, `/problems`, `/notices`, `/vitals`, `/health`, `/checks`, `/maintenance`, `/net.json` and
the backup reports) on each host's heartbeat port, on the tailnet. They replaced the bash `report.sh` host by host after side-by-side
comparison ([heartbeat.md](heartbeat.md), [rollout/heartbeat.md](rollout/heartbeat.md)). The status page still reads these pages and its own
service catalog, which Hermes checks against the manifest; reading Hermes's catalog directly is open (section 14). A maintenance window
(`hermes maintenance on 30m`) tells the status page and holds a host's non-critical messages while it lasts ([maintenance.md](maintenance.md)).

## 9. Tasks and jobs

Scheduled inside the daemon, no cron: each task runs one at a time with bounds, a mode (`off`, `dry-run`, `on`), the kill switch, and a record in
`state.db` ([tasks.md](tasks.md)).

| Task | Does |
|---|---|
| `selftest` | Nothing: it proves on every host that the scheduler fires, the state database records, the status shows and the kill switch works |
| `prune` | Dangling and superseded images, CI image tags, build cache; never the tooling images the manifest lists |
| `ci-volumes` | Volumes, containers and networks left by failed CI jobs |
| `disk-guard` | Stops the CI runners when free disk is low, and resumes them |
| `update` | Nightly image updates within each service's declared range, standbys following their home, judged by health and rolled back on failure |
| `digest`, `icon-digest` | The weekly fleet digest and the stale-icon digest, from the witness ([digest.md](digest.md)) |
| `ha-repairs` | Hestia: dismisses Home Assistant repair notices known not to apply |

Cron jobs that stay in bash are **watched** through `hermes-job`, so one that stops running or fails shows on the status page. The restic
backups are such jobs: Hermes gives each run what to back up, the dumps to take and the excludes from the manifest (including the data of a
group served elsewhere), and serves its reports and the weekly restore check's result ([backup.md](backup.md)).

## 10. Notifications

Every alert and question goes through one function in the binary ([notify.md](notify.md)). The ways to reach the owner (ntfy, MQTT and Home
Assistant, Mattermost, email, the status app) are declared once in the manifest, each with failover endpoints, and routes send each severity to them. Any host
can send, and any host can ask another to relay; a message that cannot be sent waits in an outbox. Questions carry signed buttons (section 5.4).

## 11. Testing

- **Unit tests** for the policy, placement, fencing, manifest validation, room checks and every task, on a fake clock where time matters.
- **The simulator** (`internal/sim`): virtual hosts with fake Docker, files, network, Tailscale and DNS, deterministic partitions and crashes,
  running the real policy, fence, self-fence and plans. Its scenarios cover a home crash, a hung service, a split tailnet, decider loss, Reject
  and silence, no room, a failback with writes on the backup, a second backup's turn, holds, and a crash or failure at every step of every
  plan. The invariants of section 3 are asserted throughout.
- **Golden tests** replay the bash policy's 18 scenarios against the Go policy.
- **Shell tests** for the deploy and install scripts and the restic job, in a sandbox.
- **Live drills** remain, as confirmation of what the simulator already covers (`hermes failover drill`).
- CI runs on every pull request: `gofmt`, `go vet`, `go test -race` (simulator and golden tests included; the SQLite
  driver is not checked for races), a build, `bash -n` and `shellcheck`, and the shell tests.

## 12. Repositories, build and deploy

| Repo | Holds |
|---|---|
| `hermes` (this) | Go source, the simulator, docs, deploy and install scripts, the restic job. No secrets and no real addresses |
| `rootiest-infra` (private) | `manifest/manifest.yaml`, checked by `hermes manifest check` before every deploy |
| `rootiest-hub` | The status page, which reads the heartbeat pages |
| `rootiest-icons` | Every logo and icon, which the icon targets compare against |

Layout: `cmd/hermes/` (the subcommands, standard `flag`, no CLI framework), `internal/` (one package per mechanism, section 4), `docs/`,
`deploy/` (the deploy and install scripts, the systemd unit, the Home Assistant add-on, the restic job), `tests/`, `ci/` (the CI image),
`third_party/` (the pinned `yk-key` helper the deploy uses to find a signing key).

**Build.** A static `linux/amd64` binary stamped with the commit, and a `linux/arm64` one for Home Assistant OS.

**Deploy.** Hermes runs as a systemd **user** service with lingering enabled once per host, so nothing after the first install needs sudo.
Releases live in `~/.local/share/hermes/` (a `current` symlink swapped atomically, and `previous`), the manifest in `~/.config/hermes/`.
`make deploy` builds, checks the manifest, has the owner approve it (a passkey from any browser, or one touch of a FIDO2 key at the workstation) and installs host by host in the manifest's
`deploy_order`, canary first: each host verifies the checksum and the signature, restarts, waits for its health check to report the new version
and rolls back by itself on failure. It ships `origin/main` of both repositories unless told otherwise, works with Gitea down (with `TOKEN=1` it needs only the workstation and SSH), and is never needed
for failover. The manifest is pushed with the binary, so a host never needs Gitea or the network to know its own configuration. There is no
self-update and no deploy from CI ([deploy.md](deploy.md)).

## 13. History

The migration ran as a strangler, shadow first: each piece ran beside the script it replaced, was compared with it, and took over only once the
two agreed, so the old scripts kept working and could be switched back at every step. It ran in milestones M0 to M6 between 2026-10-16 and
2026-10-28; [rollout/README.md](rollout/README.md) maps each to its document. Alongside and after them came per-host credentials and signed
manifests, maintenance windows, the DNS flip and the end of the load balancers, and a second backup for a group with holds on every decider
(October); nightly image updates (November); email and Mattermost notifications, the weekly digest, the connectivity probe and Hermes on Home
Assistant OS (December).

## 14. Decisions and open questions

Settled:

| # | Question | Decision |
|---|---|---|
| 1 | The unit that moves | A failover group (a home and ordered backups); one service alone is a group of one |
| 2 | Who decides | The group's deciders in order: the witness unless it is the home, then the backups; never the home itself |
| 3 | Where authority lives | The backups' promoted markers, read by every host; no central placement store |
| 4 | Public traffic | DNS targets Hermes points itself, in place of load balancers |
| 5 | API identity | Tailscale identity (tag and owner) for callers, host keys for writes between hosts, action tokens for buttons |
| 6 | Where the manifest comes from at runtime | Pushed with the binary and signed by the owner; a host refuses an unsigned or older one |
| 7 | Catalog "service" unit | One Compose project; an optional manifest `group` joins projects that form one stack |
| 8 | Standalone hosts | Everything is listed; Home Assistant Supervisor containers are marked unmanaged and hidden from the default fleet view |
| 9 | The API port | `8421`, relied on by every client |
| 10 | Postgres standbys | Dump-based, per-service interval, when a service needs one; none does yet |

Open:

1. **Adopting the witness role.** Planned as buttons offered when the witness has been silent, with a witness epoch so a returning witness
   demotes itself. Not built: groups with a second backup no longer depend on the witness alone, and the others wait for the owner.
2. **A witness-silence alert.** The status page shows the witness down, but nothing tells the owner that the groups it decides now have no
   decider.
3. **The status page and the catalog.** The status page reads the heartbeat pages and its own service catalog, not `/v1/fleet`.
4. **A deploy from CI.** Every deploy needs the owner, by a touch of the hardware token at the workstation or a passkey on a phone
   ([passkey-deploys.md](passkey-deploys.md)), so an unattended deploy would need a signing arrangement of its own.
5. **Persisting the fleet view** across restarts, and a metrics endpoint, when something needs them.
