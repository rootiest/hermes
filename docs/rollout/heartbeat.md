# Heartbeat parity (M1)

Status: **done (2026-10-16)** on every host except Talos, which cannot run Hermes and keeps the old heartbeat. Hermes serves the pages on 8098 and the status page reads 8098; see "What happened" below. Part of [design.md](../design.md), section 12.

**Goal:** Hermes takes over what the bash heartbeat (`rootiest-hub/deploy/heartbeat`) does, host by host, so the hub and the status page change
**nothing** while the busybox container and the per-minute `report.sh` cron job retire. **Exit:** on every host Hermes has served the same pages as the old
heartbeat, side by side, for a week with every difference explained; the old heartbeat is stopped and its cron line removed; the status page is unchanged.

## What the hub reads today

Each host's heartbeat answers on its tailnet address, port 8099, unauthenticated. The hub (`internal/status`) only ever does `GET` on:

| Page | Content | Judged by the hub as |
|---|---|---|
| `/` | `ok`, or `unhealthy` when the host cannot reach the internet | host up or degraded |
| `/problems` | one line per thing that should run and does not: `container <name> exited (code N)`, `... unhealthy`, `... no network`, `unit <name> <state>`, `runner <name> offline in Gitea since <time> UTC`, `docker daemon not answering`, `the update of <service> was cut off at step <n> of <m> (...)`, `the update of <service> failed and needs a person (...)`; or `report heartbeat stale (...)` | one status row per problem |
| `/vitals` | `beat <epoch>` then `mem_avail_pct`, `swap_used_pct`, `psi_some`, `psi_full`, `temp`, `load <1m> <cores>`, `disk_used_pct` | frozen-host detection and the "memory 37% free" line |
| `/checks` | `id up\|down [<n>ms] detail` per component (Hestia's Zigbee, Thread and Matter) | component rows and response charts |
| `/backup/<id>.json` | a backup report, passed through by Caddy's `import backup` | the backup line under a service |

Talos (Home Assistant OS) has a heartbeat of its own that cannot run Hermes, so the hub keeps understanding these pages whatever happens here.

## Approach: serve the same pages, then switch the hub later

1. **Hermes serves the legacy pages** on a second, unauthenticated tailnet listener, byte-compatible with the old ones. The hub needs no change.
2. **Shadow:** each host runs the old heartbeat on 8099 and Hermes's pages on 8098. `hermes probe diff` fetches both and reports every difference (ignoring the
   clocks). A week of clean diffs per host is the gate. (The comparer, `probe diff` and `heartbeat_compare` were removed after the cutover; issue #25.)
3. **Cutover per host:** stop the busybox container and remove the cron line. As planned, Hermes's listener was to move from 8098 to 8099; in practice it stayed on
   8098 and the hub catalog's `heartbeat` (and Caddy's `import backup <addr>:8098` lines) moved instead.
4. **Later, optional:** the hub reads `/v1/snapshot` (JSON) instead of parsing text. Not required to finish M1.

## Where today's per-host settings go

The settings are env variables in each host's heartbeat `.env`. In Hermes they become manifest fields, so they are reviewed and validated:

| Today | Manifest |
|---|---|
| `HEARTBEAT_ADDR` | derived: the host's `tailnet` address, port from `heartbeat_port` (host, 8098 in shadow, 8099 after cutover, absent = off) |
| `HEARTBEAT_STANDBY="hub-support"` and the group A list on Heracles | derived from placement: every container of a service this host is a **standby** for is expected stopped; for a single container among live ones, `standby_containers: {atlas: [hub-support]}` on the service |
| `HEARTBEAT_PROMOTED=<file>` | host `promoted_marker: <path>` (until the controller exists in M4, whose placement records replace the file) |
| `HEARTBEAT_PAUSED_WHEN_PROMOTED="act-runner"` | service `paused_when_promoted: true` |
| `HEARTBEAT_IGNORE`, label `rootiest.heartbeat=ignore\|watch` | service `watch: ignore`; the container label keeps working |
| `HEARTBEAT_UNITS="act_runner"` | host `units: [act_runner]` |
| `HEARTBEAT_GITEA_DB` | service `runner_db: <path>` on Gitea (it moves with Gitea) |
| `HEARTBEAT_BACKUPS="git=<report.json> ..."` | host `backups: [{id: git, report: <path>, service: gitea}]`, the `id` being the hub catalog's id for the report (per host, because that is how the reports are produced and several ids can belong to one service) |
| `HEARTBEAT_CHECKS="ma-zigbee=z2m:<container> ..."` | host `checks: {ma-zigbee: {kind: z2m, target: <container>}}` |

## Parity rules (what the Go code must reproduce)

Taken from `report.sh`, and covered by tests built on captured real output:
- A container is reported only if its restart policy is `always` or `unless-stopped`, or its label `rootiest.heartbeat` is `watch`; never if the label is `ignore`
  or the name is ignored.
- Not running: `exited (code N)` or the state; running and `unhealthy`; running with no network attached (and not sharing another container's network).
- Standby copies are skipped unless the host's promoted marker exists, and then reported like any other; containers paused when promoted are skipped while it exists.
- Vitals: integer memory and swap percentages, memory pressure `avg60`, CPU package temperature only from real sensors (`coretemp`, `k10temp`, `zenpower`), the
  1-minute load with the core count, and the root filesystem's `df` percentage (rounded up).
- A `beat` clock that stops when Hermes's scan loop stops (so a frozen host is seen), and `report heartbeat stale` after five minutes without a scan.
- `/` is `unhealthy` when neither google.com nor cloudflare.com can be reached. The old check used ICMP ping, which an unprivileged service cannot send; the
  replacement resolves the name and opens a TCP connection on port 443, so it also covers broken DNS. This is the one deliberate difference.

## Steps

| Step | Delivers |
|---|---|
| **M1a** | Manifest fields for standby, promoted, units and watch; the catalog records exit codes, network mode and the `rootiest.heartbeat` label and the state of the host's units; the probe package producing `/problems`, `/vitals` and `/` (tests from captured output); the compatibility listener; `hermes probe diff` |
| **M1b** | `/backup/<id>.json` (the restic report files, passed through), the Gitea runner check (read-only SQLite), and Hestia's component checks (`z2m`, `otbr`, `matter`) |
| **M1c** | Shadow on every host, then the per-host cutover and removal of the old heartbeat and cron line. Done 2026-10-16 (the owner skipped the week of shadow after the diffs were clean on all five hosts) |
| **M1d** | (optional) the hub reads `/v1/snapshot` |

## Risks

- **A problem the bash caught and Hermes misses.** The shadow diff exists for this; so do the fixtures captured from real hosts.
- **Hermes down means no heartbeat.** The old container survives a Hermes crash; the new path does not, so the hub's existing "heartbeat not answering" handling is the
  alarm, and the service restarts itself in five seconds. Cutover is therefore per host and last on the hosts that matter most (Atlas).
- **Gitea's database opened read-only while Gitea writes.** Same as today (`mode=ro` with a 10 s busy timeout); one more dependency, a pure-Go SQLite driver.

## What happened

- All five hosts' pages diffed clean against the old heartbeat (all 20 backup reports, Hestia's three component checks, the Gitea runner check), then the old heartbeat
  was stopped and its cron line removed: Heracles, Hestia, Iolaus and Prometheus first, Atlas last. Atlas needed a ufw rule for 8098 first (its ufw only let Docker's
  `172.19.0.0/16` reach the host's port 8099), then its 12 Caddy report routes, then the hub catalog.
- The deploy health check covers `/healthz`, not the 8098 pages: after a deploy, check `curl http://<tailnet ip>:8098/problems`.
- If Hermes dies, the hub shows "heartbeat not answering" until systemd restarts it (5 s); nothing else watches it.
