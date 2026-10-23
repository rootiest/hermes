# The flip: public DNS without Cloudflare's load balancers

Status: **step 1 built** (the manifest model and `hermes dns plan`, read-only), 2026-10-23. Decided by the owner on 2026-10-23 (hermes #169):
replace Cloudflare Load Balancing with plain DNS records that Hermes points itself. DNS stays on Cloudflare's free tier, so its uptime is unchanged.
This removes the \$5 base and the per-query charge on load-balanced names (\$7.50 for 2026-10-09 to 2026-10-20), and the limit on origins, which
opens moving Gitea to Prometheus in a group of its own and a third tier (docs/m4.md, M4f and M4g). The cost, accepted: Cloudflare's automatic
steering of the edge sites when an edge dies, which Hermes takes over itself (below).

## The model

Every public name is a **CNAME to a target**, and only the targets' A records ever change. A flip is one record: no list of names to walk, and a
service changes how it moves by repointing its CNAME once.

| Target | Points at | Moved by | Behind it |
|---|---|---|---|
| `racknerd.rootiest.dev` | group A's owner | group A's decider (Heracles), in its promotion and failback | Gitea, Pocket ID, Tinyauth, Vaultwarden, Opengist, Memos, Kutt (`rootiest.link`), Portainer |
| `edge2.rootiest.dev` | group B's owner | group B's decider (Atlas) | the support desk |
| `live.rootiest.dev` | the first healthy of Atlas, Heracles | Prometheus, with no one asked | everything else: pages, the Home Assistant routes, LiveSync, Mattermost, Immich, files, Joplin, WakaTime, the PDS, the wildcard |
| `live2.rootiest.dev` | the first healthy of Heracles, Atlas | Prometheus, with no one asked | ntfy, molly, the status page (their primary is Heracles, as `edge2` had it; their two instances share no messages or history) |

A live target holds names whose service runs on both edges, or that each edge only routes elsewhere, so moving it moves no data. The support
desk is **not** live: its database is written on Heracles and replicated to Atlas, so it moves only with group B's promotion and failback.

Manifest (`dns:`, docs/manifest.md): `targets` (each a `group`, or `hosts` and a `decider` outside them), `default` (the target of a name in no
group), `names` (the public names that are not a service's hostnames: apexes, the wildcard, routes Caddy serves itself) and `overrides`. A
service's `edge.hostnames` go to its group's target, or to the default. The targets' TTL is 60 s (ordinary records have no query charge); the
names keep Cloudflare's automatic TTL, since they never change. Clients that hold a stale address after a move are answered anyway by the Caddy
peer fallback (#157, #158).

**Tokens** (made 2026-10-23, expire 2027-10-23): one per mover, Heracles, Atlas and Prometheus, at `~/.config/hermes/cloudflare-dns-token`.
Each may edit DNS records and read zones and load balancers, in the five rootiest zones only, and only from its own public address. The Global
API Key is never on a host.

## Steps

1. **Built:** the manifest's `dns` section and `hermes dns plan` (the zones against the manifest: ok, create, repoint, under a load balancer).
   Read-only. On a workstation it takes `HERMES_CF_DNS_TOKEN`. The first run, 2026-10-23: 50 names, 10 ok, 5 to create, 30 to repoint, 5 under
   a load balancer. `edge2.rootiest.dev` has **no** A record under its load balancer: one must be made before that load balancer goes.
2. **The live decider** on Prometheus: it checks each edge's HTTPS from outside (with the witnesses), moves a live target off an edge that has
   failed for 2 minutes, and back to the preferred one after it has been healthy for 10. It runs in dry-run first.
3. **`hermes dns apply`** (owner-run, dry-run by default): create the live targets at their preferred host, repoint the names. Then drill the
   live decider.
4. **The groups' flip:** the promotion's "pin the home's pool" becomes "point the group's target at the backup", the failback's "unpin" becomes
   "point it home", each undoable. The pool-health check becomes a witness check (Prometheus, Hestia, Iolaus fetch the home's check URL at its
   public address). "A disabled pool means a person is in charge" becomes a hold file. Shadow first, then a drill of each group.
5. **Delete the five load balancers** (after `edge2`'s A record is made). The plain records under them take over.
