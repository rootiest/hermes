# The flip: public DNS without Cloudflare's load balancers

Status: **done, 2026-10-26** (hermes #175): steps 1 to 3 on 2026-10-23; step 4 built that day and used by every group since rootiest-infra #82
and #83; step 5, the load balancers, pools and monitor deleted, the manifest's `cloudflare` block and the pool tokens removed. Decided by the owner on 2026-10-23 (hermes #169):
replace Cloudflare Load Balancing with plain DNS records that Hermes points itself. DNS stays on Cloudflare's free tier, so its uptime is unchanged.
This removes the \$5 base and the per-query charge on load-balanced names (\$7.50 for 2026-10-09 to 2026-10-20), and the limit on origins, which
opens moving Gitea to Prometheus in a group of its own and a third tier (docs/rollout/failover.md, M4f and M4g). The cost, accepted: Cloudflare's automatic
steering of the edge sites when an edge dies, which Hermes takes over itself (below).

## The model

Every public name is a **CNAME to a target**, and only the targets' A records ever change. A flip is one record: no list of names to walk, and a
service changes how it moves by repointing its CNAME once.

| Target | Points at | Moved by | Behind it |
|---|---|---|---|
| `edge1.rootiest.dev` (`racknerd.rootiest.dev` until 2026-11-13) | group A's owner | group A's decider (Heracles), in its promotion and failback | Gitea, Pocket ID, Tinyauth, Vaultwarden, Opengist, Memos, Kutt (`rootiest.link`), Portainer |
| `edge2.rootiest.dev` | group B's owner | group B's decider (Atlas) | the support desk |
| `live.rootiest.dev` | the first healthy of Atlas, Heracles | Prometheus, with no one asked | everything else: pages, the Home Assistant routes, LiveSync, Mattermost, Immich, files, Joplin, WakaTime, the PDS, the wildcard |
| `live2.rootiest.dev` | the first healthy of Heracles, Atlas | Prometheus, with no one asked | ntfy and the status page (their primary is Heracles, as `edge2` had it; their two instances share no messages or history). MollySocket, at ntfy's other name, runs only on Atlas and follows `live` |

A live target holds names whose service runs on both edges, or that each edge only routes elsewhere, so moving it moves no data. The support
desk is **not** live: its database is written on Heracles and replicated to Atlas, so it moves only with group B's promotion and failback.

Manifest (`dns:`, docs/manifest.md): `targets` (each a `group`, or `hosts` and a `decider` outside them), `default` (the target of a name in no
group), `names` (the public names that are not a service's hostnames: apexes, the wildcard, routes Caddy serves itself) and `overrides`. A
service's `edge.hostnames` go to its group's target, or to the default. The targets' TTL is 60 s (ordinary records have no query charge); the
names keep Cloudflare's automatic TTL, since they never change. Clients that hold a stale address after a move are answered anyway by the Caddy
peer fallback (#157, #158).

**Tokens** (made 2026-10-23, expire 2027-10-23): one per mover, Heracles, Atlas and Prometheus, at `~/.config/hermes/cloudflare-dns-token`.
Each may edit DNS records and read zones and load balancers, in the five rootiest zones only, and only from its own public address. Daedalus's
(2026-12-29, the same expiry) may edit DNS records and read the zone in `rootiest.dev` only: group C's target is there. The Global API Key is
never on a host.

## Steps

1. **Built:** the manifest's `dns` section and `hermes dns plan` (the zones against the manifest: ok, create, repoint, under a load balancer).
   Read-only. On a workstation it takes `HERMES_CF_DNS_TOKEN`. The first run, 2026-10-23: 50 names, 10 ok, 5 to create, 30 to repoint, 5 under
   a load balancer. `edge2.rootiest.dev` had no A record under its load balancer; it and the live targets' A records were made the same day
   (12 ok, 3 to create: `ai`, `drill` and `livesync`, which the wildcard answers for now).
2. **Built: the live decider** (`internal/edgelive`, pure, and `cmd/hermes/edgelive.go`). Every 30 s the target's decider fetches its `check` at
   each host's public address; when it gets no answer under 400 it asks the witnesses (every other host that is not one of the target's) with
   `GET /v1/edge`, and one that gets an answer makes the host up. It moves the target off the host it points at once that host has been down for
   2 minutes, to the first other host that is up now, and back to a more preferred host once that one has been up for 10. It never moves to a
   host that is not up in this look, so a decider cut off from the internet (every host down) leaves the target where it is. `mode: dry-run`
   (the default) says what it would do, once per change, in its log and `hermes failover events -g dns:<target>`; `on` points the record and
   notifies (warn). `hermes dns live` shows what it sees and would decide now, read-only, from any host. The checks: `live` fetches
   `https://pages.rootiest.fyi/` (files Caddy serves itself), `live2` ntfy's `/v1/health`.
3. **Built: `hermes dns apply`**, owner-run on a host with a DNS token (Prometheus), a dry run without `--yes`. Targets first, then names: it
   creates what has no record and repoints a name whose one record is of the same type (a CNAME's content); anything else (another type, several
   records) it leaves to a person, and a name a load balancer answers for waits for step 5. For each step it says the address the name is
   answered with now and after (following the CNAMEs, the wildcard and the record under a load balancer), and **refuses a step that moves a name
   to another address** unless `--allow-moves`; `--only` takes some names. Before each change it writes a journal
   (`~/.local/share/hermes/dns-apply/apply-<time>.json`); `hermes dns apply --restore <journal> --yes` undoes what was done, last first. The
   first dry run, 2026-10-23: 33 changes (3 creates, 30 repoints), 5 skipped under load balancers, and one move it refused: `molly.rootiest.dev`,
   overridden to `live2` (Heracles first) though MollySocket runs only on Atlas; the override was dropped, so it follows `live`. **Applied
   2026-10-23** in two passes (the 3 new names, then the 30 repoints; journals on Prometheus): 45 ok, 5 under load balancers, every name
   answered from the same address and with the same HTTPS status as before. The live decider went `on` the same day.

   **Drilled 2026-10-23** with `drill-live.rootiest.dev`, a live target nothing points at, whose check is a file in each edge's pages tree
   (`~/docker/caddy/pages/hermes-drill/ok`; Heracles's `caddy-sync` excludes `hermes-drill/`, so each edge keeps its own). The file taken
   aside on Atlas at 18:32:04 UTC: Prometheus, Hestia and Iolaus all saw 404, Heracles served; the target pointed at Heracles at 18:34:28
   (2 min 3 s down) and back at Atlas at 18:45:15 (10 min 17 s up), with a notice each time. A first try, before the exclude, had the sync copy
   the missing file to Heracles too: with no host up the decider rightly left the target where it was. To drill again: move the file aside on
   Atlas, wait for the move, put it back.
4. **The groups' flip**, in two parts.
   - **4a, built (beside the pools):** every run the decider asks the witnesses (every host but the home and itself: Prometheus, Hestia,
     Iolaus) with `GET /v1/edge?group=<g>` whether anything answers them for the group's check URL at the home's public address, as its own
     http check (a 5xx too). It is recorded beside the pool in the checks events (`edge=up|down|unknown`, each witness's answer when not up),
     to be compared with the pool before it takes the pool's place. **`hermes failover hold <group> <why>`** (on any of the group's deciders, which tells the others: rollout/second-backup.md, "A hold on every decider") is a person in
     charge, as a pool someone disabled: nothing is promoted, failed back or asked, promoted or not, until `hermes failover release <group>`;
     the file is `~/.local/share/hermes/failover-hold-<group>.json`. The plans **point the group's target** too: while a load balancer answers
     for it the pin routes and the record only follows (the promotion's last step, the failback's after the unpin, optional: a DNS failure is
     reported, never undoes a promotion), so it is right when the load balancer goes.
   - **4b, built, used once a group's `check.pool` is left out** (allowed when a dns target follows the group): the witnesses' view is the
     third check, read as the pool's health was (one witness with an answer up, every answering one without down, none answering unknown: the
     "blind" counter, then the notice); the target is pointed where the pin was (before the marker, undone by pointing it home) and home again
     where the unpin was (required); the self-fence reads the target (at the home: no promotion began; elsewhere: one did); takeover needs the
     witnesses' view healthy and the decider's DNS token. Then a drill of each group, which moves its services for real.
5. **Done, 2026-10-26: the five load balancers deleted** (hermes #175). Per group, the load balancers on its names first (their records already
   pointed at the home, so visitors saw no change), then the pool left out of its check, then a drill: group A (`racknerd.rootiest.dev`,
   `rootiest.link`; rootiest-infra #82) and group B (`edge2.rootiest.dev`; #83) each moved to its backup and home again with the target
   pointed, not a pool pinned. Then `rootiest.org` and `pds.rootiest.org`, the pools `racknerd` and `racknerd-2`, and their monitor. The three
   apex names a load balancer had held, `rootiest.link`, `rootiest.org` and `pds.rootiest.org`, were A records, which `hermes dns apply` does not
   change into CNAMEs (it changes a record of the same type only): made CNAMEs by hand, the same address. Then the manifest's `cloudflare` block
   (#84) and the read-only pool tokens (`hermes-heracles-lb`, `hermes-atlas-lb`, and `~/.config/hermes/cloudflare-token` on both). The drills'
   made-up checks now read as a group without a pool (`edge=` in place of `pool=`), and the simulator models the target and the witnesses where
   it modelled the pool. Hermes still accepts a pool (`check.pool` with the `cloudflare` block); no group has one.
