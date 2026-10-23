# M4f: the Gitea pilot

Status: **plan**, 2026-10-23. Decided by the owner that day: Prometheus serves Gitea **itself** (its own Caddy and git SSH, reached through a DNS
target of its own), **Heracles** is the backup for now (Atlas later), and the move waits only for group A's drill (hermes #175), not for the old plan's benchmark or
Mattermost's two weeks.

The paused plan (rootiest-ai-private `AGENTS/plans/2026-10-16-gitea-move.md`, #55) kept `git.rootiest.dev` on the Atlas and Heracles edges and had
them proxy to Prometheus over the tailnet, rewriting an upstream snippet and an SSH shim target on both edges at every move. The DNS flip
(docs/flip.md) makes that unnecessary: a group's public names follow a DNS target that Hermes points, so Gitea needs only a host that serves it
and a target that follows the group. What the old plan settled still holds where it is not about the bash scripts or the edge indirection: SQLite
(G6), no `hooks_net` and `ALLOWED_HOST_LIST=external` (G7), a write freeze behind the maintenance page for the move (G9), split brain as the risk to
design against (push mirrors), and its unverified list (§12), each checked below.

## The shape

| | Before | After |
|---|---|---|
| Gitea's home | Atlas, in group A | Prometheus, in **group C** of its own (`home: prometheus, backups: [heracles]`) |
| `git.rootiest.dev` | CNAME `racknerd` (group A's target) | CNAME **`edge3.rootiest.dev`**, group C's target: Prometheus's address, Heracles's while promoted |
| HTTPS | Atlas's Caddy (Heracles's when A is promoted) | **Prometheus's Caddy**, `git.rootiest.dev` only; Heracles's as today when C is promoted |
| git over SSH (port 22) | Atlas's sshd, `Match User git`, the shim to the container's `127.0.0.1:222` | the same shim on **Prometheus** (Heracles's as today when promoted) |
| Standby copy | Heracles (replica every 30 min) | Heracles, from Prometheus |
| Decider | Heracles (group A's) | Heracles (the witness decides, the home is not its own decider): the same host runs the plans |

Group C's checks then work as A's and B's: the http check and the witnesses' view (docs/flip.md, step 4) fetch `https://git.rootiest.dev/` at
Prometheus's public address, the failback's verify too, and a promotion points `edge3` at Heracles. Group C has **no pool** from the start (the
manifest allows it with a DNS target): it is the first group on the flip alone. And with Gitea on Prometheus, which is on another provider, an
outage of both RackNerd hosts no longer takes Gitea down: half of M4g.

## Phases

### P0. Prometheus serves HTTPS and git SSH (the owner, as root, once)

Prometheus has no public 443 (it times out) and Hermes has no sudo there. Each step is a command list the owner runs, which Hermes then checks.

1. Open 443/tcp (the host firewall and Contabo's, if any). Port 22 is already open (host sshd).
2. Caddy as a container, as on the edges: the same image (DNS-challenge certificates, `global.caddy`), a Caddyfile with the `errors` snippet and
   one site, `git.rootiest.dev`, proxying to `gitea:3000` on a `caddy_net` network; `docker/caddy/errors/maintenance/` for the write freeze.
   Its Cloudflare token for ACME: a new one, DNS edit on rootiest.dev only, from Prometheus's address.
3. The git SSH shim: a `git` user, `/etc/ssh/sshd_config.d/30-gitea.conf` (`Match User git`, `AuthorizedKeysCommand`), the shim
   `/usr/local/bin/gitea` (Atlas's, unchanged: it forwards to `127.0.0.1:222`), `id_gitea_shim` and `known_hosts_gitea` (the container's host key,
   which moves with the data: one fingerprint on every host, old plan §12).
4. Hermes checks: `hermes failover check-standby` grows a check that the host serves its group's check URL and the shim answers (`ssh -T
   git@<host>` with a test key gives Gitea's greeting).

### P1. A copy on Prometheus (Hermes)

1. `docker/gitea` on Prometheus: the compose file Atlas runs, pinned to the same image (`version_lock`), ports `127.0.0.1:3675` and
   `127.0.0.1:222`, `restart: "no"` until it is the home (a copy that starts by itself is a second writer).
2. The replica sends to both: `replica.to: [heracles, prometheus]` (from Atlas, every 30 min, installed). The container's SSH host keys are
   root-owned and excluded from the replica: copied once by hand in P0 (they never change).
3. A dry run (the old G4 stage A): Prometheus's copy started with `network_mode: none` and the mirrors and cron off, checked, stopped.

### P2. The move (Hermes: the new code)

`hermes move <service> --to <host>`, run on the target (Prometheus), the owner's command and a plan of the executor's (record, resume, undo,
point of no return), so "the same code as a failover with a different trigger":

1. Checks first, nothing changed: the target has room (`failback.RoomCheck`, budgets) and disk, its copy is fresh (the last replica
   run), the image matches, the group's DNS target exists and points at the home.
2. The write freeze: the maintenance page on the home's Caddy (`update services --home` does the same), the runners paused.
3. Stop the service on the home (the quiesce API the drills use), then a last replica run home → target (incremental: minutes).
4. Start it on the target, wait for it to be healthy. **The point of no return.** Before it, any failure starts the home's copy again, lifts the
   freeze and leaves DNS alone.
5. Point the group's target at the target, read it back; lift the freeze.
6. Placement: the target is the service's owner now (state, `/v1/placement`), so fences and the replica treat the old home as a standby.

Then the manifest follows (a PR): group C's `home: prometheus, backups: [heracles]`, the service's `home`, `fallbacks`, `replica.to: [heracles]`,
Atlas's copy removed after a week (the old G6). Until that deploy, the placement says where it runs.

The move is general (one service, or a group, to a host that holds a copy), but only Gitea uses it in M4.

### P3. Group C in the manifest (before the move)

- `failover_groups.c: {home: atlas, backups: [prometheus], check: {url: "https://git.rootiest.dev/"}, ...}` for the move itself, then
  `home: prometheus, backups: [heracles]` after it. Its own `marker` (Heracles is already group A's first backup and markers are not shared),
  `fence: on`, `self_fence` as A's.
- `dns.targets: {name: edge3.rootiest.dev, group: c}`; `git.rootiest.dev` follows it (`hermes dns apply`, at the same address until the move).
- Group A loses Gitea: its `check.url` and a `failback.verify` entry are `git.rootiest.dev` today (they become `auth.rootiest.dev`), `receive.no_archive:
  [gitea]` goes, Atlas's `git` backup report and the `runner_db` move to Prometheus.
- Prometheus: `edge: true` for git only (it is no live target's host), `maintenance_pages`, a `promoted_marker` for group C later.

### P4. Drill, then the M4g half

A drill of group C (start, home, end): Gitea to Heracles and back, `edge3` following. Then M4g can add Atlas as a second backup.

## What the code needs

- `hermes move` (P2): a plan builder in `internal/failback` beside `PromotePlan`, reusing its steps: room, quiesce, replicate now, start, wait
  healthy, point target, the maintenance flag. The placement record after it.
- The check-standby checks of P0 (HTTPS at the host's address, the shim).
- The replica to more than one host already works (`to:` is a list); the first sync of 7 GB to Prometheus is the one long run.
- Group checks already assume the home serves HTTPS at its public address: true for Prometheus after P0, so nothing changes there.

## Risks

- **Split brain** (Gitea's push mirrors): the copy on Prometheus is `restart: "no"` until the move; the move stops the home before it starts the
  target; the fence and self-fence cover group C as A.
- **Heracles's room**: not a new risk. Group A without Gitea plus group C's Gitea is the same set that fails over to Heracles today, and it fits.
  Heracles is the backup for now to keep the pilot simple; group C's backup is meant to become **Atlas** later (the owner, 2026-10-23).
- **Disk**: Heracles 9.5 GB free with the copy it already holds; Prometheus 74 GB.
- **The first replica to Prometheus** (7 GB over the tailnet): its own run, watched.
- **Certificates on Prometheus**: DNS challenge with its own token, checked before the move.
- **The old plan's unknowns** (§12): one host key everywhere (checked in P0), both shim keys, the status page's `catalog.json` (git's card), push
  mirrors and the container registry over the new path (checked after the move).
