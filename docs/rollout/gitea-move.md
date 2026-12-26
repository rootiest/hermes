# The Gitea pilot (M4f)

Status: **moved 2026-10-24** (P0 to P3 done, the move ran in 33 seconds), **re-homed and taken over 2026-10-25** (home Prometheus, backup
Heracles, Hermes decides it; Atlas keeps a current standby copy for M4g); the drill of group C (P4) is next. Decided by the owner that day: Prometheus serves Gitea **itself** (its own Caddy and git SSH, reached through a DNS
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

### P2. The move (built)

`hermes failover move [--plan] <group>`, run on the group's first backup (Prometheus), the owner's command and a plan of the executor's (record,
resume, undo, point of no return): a promotion's steps with a different trigger and two differences. `--plan` lists the steps and runs none.

1. The room check (budgets), and the group's DNS target must point at the home (the group is at home).
2. **The home stops the group's services** (the quiesce request a drill sends, signed; named by the plan, so a resumed plan asks the same request
   and the undo starts what it stopped).
3. **The promoted marker is set here**, before any data is touched: from then on this host's own replica keeps away (it does not install while
   promoted), placement says the group is here, and the home's fence keeps its copies stopped.
4. **The last copy**: the stopped home is asked for a generation now (`POST /v1/replica/<svc>/now`, signed, only for a host the replica goes
   to), and that generation and the trees are installed here at once (`Fallback.InstallNow`: only a generation taken after the request, never while
   the copy runs here, no byte bound: what is left is what changed since the last scheduled install).
5. Start the copies, the first one healthy is **the point of no return**. Before it, any failure undoes the steps done in reverse: the copies here
   stopped, the marker cleared, the home's services started again.
6. Point the group's target here.

It refuses a group the live decider has taken over here (a decider would be asked to fail back the moment the home stops answering;
`hermes failover takeover --undo <group>` ends that, [failover.md](failover.md)), a group
with a pool (a move points a DNS target), and a service with no replica. No maintenance page: the home's Caddy answers 502 for the few minutes
Gitea is stopped. One by hand on the home, before the move, if wanted: `echo "Moving to Prometheus" > ~/docker/caddy/errors/maintenance/gitea`.

Safety, from a review of the build (2026-10-24):
- A failed step's own undo is never run, so the steps that could leave something behind clean up themselves: a stop that does not end in five
  minutes waits for the home's plan to end and starts the home again; a start that fails part way stops what it started before the home is
  started again (never two writers).
- One install at a time per service on a host (a lock the daemon, a sync by hand and a move share): a scheduled install that began before the
  marker ends before the last copy, and the daemon, under the lock, sees the marker and stays away.
- A marker already here with no move to resume (a group promoted here already) refuses the move.
- A crash part way leaves the plan running: `hermes failover move <group>` again resumes it (the same steps, the same request to the home), and
  nothing restarts the home on its own until then.
- Any host the replica goes to may ask for a generation now (signed): more generations, each dropping the oldest of the three kept. Accepted: they
  are the service's own fallbacks.

Then the manifest follows (P3, a PR and a deploy): the group's home becomes this host. Until then the marker says where it runs.

### P3. Group C in the manifest

Before the move:
- `failover_groups.c: {home: atlas, backups: [prometheus], marker: <Prometheus's marker for c>, check: {url: "https://git.rootiest.dev/"},
  receive: {}}`, no pool, not taken over (the shadow decider on Heracles, the witness, only records). Gitea's `failover: c`.
- `dns.targets: {name: edge3.rootiest.dev, group: c}`; `git.rootiest.dev` follows it (`hermes dns apply`, at Atlas's address until the move).
- Group A loses Gitea: its `check.url` and the `failback.verify` entry for `git.rootiest.dev` become `auth.rootiest.dev`, `receive.no_archive:
  [gitea]` goes. Between this deploy and the move, Gitea has no automatic failover (group C is not taken over): keep it short.

After the move (done 2026-10-25, rootiest-infra #73, #74, #75, #76):
- `c: {home: prometheus, backups: [heracles]}` with Heracles's marker for c (`docker/failover/PROMOTED-C`; group A's there is
  `docker/standby/PROMOTED`), `promote: {stop: [runner-heracles]}` as group A, `fence: on`; Gitea's `home: prometheus`; the `git` backup report and
  the `runner_db` on Prometheus; Prometheus's marker file for c removed (it is the home now). Mattermost and Prometheus's runners `failover: none`.
- The re-home's deploy had the fence in **dry-run**, and needed it: every host's last word about group C's marker was Prometheus's "present" (from the
  move), and a host that took the new manifest before Heracles did (Atlas, the canary) read the group as Heracles's for 30 s, until Heracles could
  answer for the new marker. A fence that was on could have stopped Prometheus's Gitea in that window. On in the next deploy (#75).
  *Since 2026-12 a re-home needs no dry-run fence:* a word is kept with the host that said it, and the fence asks the other host before it stops
  anything ([failover.md](failover.md), "Fencing and the boot guard"). That Hermes must run on every host **before** the manifest that re-homes the
  group is deployed: a word an older build kept does not say whose it is.
- Group C taken over by Heracles (`hermes failover takeover c`, 22:37 UTC, after `check-standby c` and `takeover --check c` passed).
- **Atlas's copy kept, not removed** (the owner, 2026-10-25): Atlas is to be group C's second backup (M4g), and the copy is 7 GB. Gitea's
  `fallbacks: [heracles, atlas]` and `replica.to: [heracles, atlas]` keep it current (the first run copied the day since the move, under 1 MB of
  files); as a fallback its stopped container is a standby copy, so Atlas's `/problems` no longer lists it. Atlas's restic leaves it out (rootiest-hub #107).
- The status page judges Gitea at Prometheus's own address (rootiest-hub #106, a server's `serves`), so the edges' 502 for Gitea (below) is standby.

### Move day (the checklist)

Before: group A's drill (hermes #175) is done, and the manifest of P3 is ready (rootiest-infra #72).

1. Merge rootiest-infra #72 and deploy. `hermes failover status` on Heracles shows group C (shadow); group A's check is `auth.rootiest.dev`.
2. On Prometheus: `hermes dns apply` (a dry run: `edge3` created at Atlas, `git.rootiest.dev` repointed, no move), then with `--yes`.
3. Optional, on Atlas: `echo "Gitea is moving to a new server: back in a few minutes" > ~/docker/caddy/errors/maintenance/gitea`.
4. On Prometheus: `hermes failover move --plan c` (the seven steps), then `hermes failover move c`.
5. Check: `https://git.rootiest.dev/` and a clone over SSH from the workstation (the certificate of Prometheus's host key, no warning); a push;
   the CI runners pick up jobs; Gitea's push mirrors to GitHub run; `edge3` answers with Prometheus's address.
6. On Prometheus: `restart: unless-stopped` in `~/docker/gitea/docker-compose.yaml` (it was `"no"` so that the copy never started by itself), then
   `docker compose up -d` (no change but the policy).
7. On Atlas: remove the maintenance page if it was put up (its Caddy no longer gets Gitea's traffic once DNS caches expire).
8. **Automatic failover for Gitea (done 2026-10-25, see "After the move" above).** Two Hermes changes were needed first, and are built (hermes `feat/group-markers-and-decider`):
   a per-group `decider:` in the manifest (a group whose first backup is not the witness names it), and a promoted marker per group, not per host
   (Hermes kept one word per host, and Heracles is first backup of group A and would be of C). They are kept in the existing marker table, under
   `g/<group>`, with no schema change: a Hermes rolled back after a failed deploy refuses a schema it does not know. What is still missing is the
   edge: Atlas's and Heracles's Caddy now send `git.rootiest.dev` to Prometheus (that is how gitea-mcp and any stale DNS answer reach it), so a
   promotion of group C to a backup would point `edge3` at a Caddy that proxies back to Prometheus. Decided by the owner (2026-10-25, "Option 1"):
   DNS is the only router. The edges' `git.rootiest.dev` block went back to `gitea:3000`, their own copy (a 502 while it is stopped), and the
   `git.rootiest.dev` alias came off Atlas's Caddy network, so gitea-mcp resolves the real name. A promotion points `edge3` at Heracles, whose Caddy
   serves its copy; nothing is edited at promotion. (On 2026-10-25 a fix for the status page put the proxy back for about
   20 minutes, taking the edges' 502 for a regression; reverted. The status page was what needed the fix: rootiest-hub #106.)
9. ~~A week later: Atlas's copy of Gitea removed (the old G6).~~ Kept as a standby for M4g instead (above).

### What the move found (2026-10-24)

- Hermes crashed on Prometheus with group C's manifest: a host's marker was looked up through its own `promoted_marker` only (hermes #183).
- After the move, a container on Atlas's Caddy network (gitea-mcp) still reached `git.rootiest.dev` through Atlas's Caddy alias, so Atlas's
  site now proxies to Prometheus's Caddy over the tailnet. It must send `header_up Host {host}`: without it Prometheus's Caddy gets the
  upstream's address as the host and answers an empty 200, which a check of status codes alone passes. Check bodies, not codes. Heracles takes
  the same config in its sync.
- The restic job on Prometheus already covers `~/docker`, so Gitea was backed up from the next run; its status-page report and excludes are
  rootiest-hub's job files (#105). The replica's source had to move to Prometheus (rootiest-infra #73), or nothing kept a standby of the live data.
- The runners and the CI jobs needed nothing: they use the public name, which follows `edge3`.

### P4. Drill, then the M4g half

A drill of group C (start, home, end): Gitea to Heracles and back, `edge3` following (done 2026-10-25, hermes #188). Then M4g added Atlas as a
second backup, drilled to Atlas and back on 2026-10-26 ([second-backup.md](second-backup.md), "As it ran").

## What the code needed (built)

- `hermes failover move` and `failback.MovePlan`, from the promotion's steps (room, marker, start copies, point target) and the drills'
  quiesce request.
- `Owner.TakeNow` and `POST /v1/replica/{service}/now`; `Fallback.InstallNow`.
- On the way (P1): a group member's extra fallbacks (hermes #177), a sync by hand that installs (#178, #179).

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
