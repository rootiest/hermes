# Heartbeat pages and `hermes probe`

Hermes serves what the old bash heartbeat served, in the same formats, so the status page needed no change. The bash heartbeat (`rootiest-hub/deploy/heartbeat`: `report.sh`,
`install.sh`, `compose.yaml`) was retired on 2026-10-16 and removed from that repository (it is in git history; only Talos's variant remains). The plan, the parity rules and the
cutover are in `m1.md`; this page is what exists.

## The pages

When a host sets `heartbeat_port` in the [manifest](manifest.md), the daemon serves these on its tailnet address, unauthenticated and tailnet-only like the
heartbeat they replace (it logs `heartbeat pages on <addr>`):

| Page | Content |
|---|---|
| `/` | `ok`, or `unhealthy` when neither google.com nor cloudflare.com can be resolved and reached on port 443 (checked every 30 s). The bash heartbeat sent an ICMP ping, which an unprivileged service cannot; this is the one deliberate difference |
| `/problems` | one line per container or unit that should be running and is not, sorted; empty when all is well |
| `/vitals` | `beat <epoch>` (the scan loop's clock), then `mem_avail_pct`, `swap_used_pct`, `psi_some`, `psi_full`, `temp`, `load <1m> <cores>`, `disk_used_pct`, each left out when its source is missing |
| `/checks` | the host's `checks` (Zigbee2MQTT, Thread border router, Matter server), one line each: `<id> up <n>ms <detail>` (the response time, rounded up to at least 1, which the status page charts) or `<id> down <why>`; empty when there are none or the results are over five minutes old |
| `/backup/<id>.json` | the backup reports in the host's `backups`, passed on as they are |

A backup report is accepted when it is JSON with a numeric `last_backup_epoch`. A file that is missing or being rewritten is replaced by the last good copy, so a stopped backup job goes stale on the status page instead of vanishing; an id that was never readable answers 404.

### What `/problems` reports

A container is considered only if its restart policy is `always` or `unless-stopped`, or its label `rootiest.heartbeat` is `watch`; never if the label is
`ignore` or the service has `watch: ignore`. Standby copies (a service this host is a standby for, or a container in the service's `standby_containers` for this
host) are skipped unless the host's `promoted_marker` file exists, and containers of a `paused_when_promoted` service are skipped while it does. Then:

| Line | When |
|---|---|
| `container <name> exited (code N)` | exited |
| `container <name> <state>` | any other state that is not running (restarting, dead, ...) |
| `container <name> unhealthy` | running and its health check says unhealthy |
| `container <name> no network` | running with no network attached, unless it shares another container's network |
| `unit <name> <state>` | a unit in the host's `units` that is not active |
| `docker daemon not answering` | the last scan failed (the units from the last good scan are still listed) |
| `runner <name> offline in Gitea since <time> UTC` | on the host that runs Gitea (a service with `runner_db` and a running `gitea` container): a CI runner that is not deleted, disabled or ephemeral and has not been seen for five minutes; the database is opened read-only and read at most once a minute |
| `report heartbeat stale (...)` | no successful scan for five minutes (and then nothing else is said) |

## Commands

```sh
hermes probe show                          # what this host's pages would say right now (needs Docker access, like `hermes catalog`)
hermes probe diff [-v] [-backups git,vault] OLD_ADDR NEW_ADDR   # fetch / /problems /vitals /checks (and the named backup reports) from two heartbeats and list the differences
```

`probe diff` ignores the clock line and lets vitals differ by a small tolerance (they are measured at different moments); problems are compared as sets, so
any problem one side reports and the other does not is listed; `/checks` lines are compared without their response times. Backup reports must have the same service, source and destination, and the new side may be newer than the old one (the old heartbeat copies a report at most every 15 minutes) but never older. It exits 1 when anything differs, so a shadow run can be scripted.

## The shadow run

With `heartbeat_port: 8098` and `heartbeat_compare: 8099` on a host, the daemon compares its pages with the old heartbeat's every minute and logs to the journal only
what matters (`journalctl --user -u hermes | grep shadow`):

- `shadow: differs from the old heartbeat for N samples: ...` when the same kind of difference has lasted three samples in a row (the old heartbeat refreshes its report
  once a minute and copies it every 30 seconds, so a single differing sample is normally that lag), again whenever the difference changes;
- `shadow: matches the old heartbeat again` when it clears;
- every hour, `shadow: last hour: N samples, M with a difference`: the evidence a cutover is judged on. Clean hours for a week is the gate.

## Checked

Run on the workstation with the original `report.sh` and `hermes probe show` at the same moment: identical vitals (memory, swap, pressure, temperature, load,
disk) and identical (empty) problems. Unit tests cover the problem rules (19 cases), the vitals from fixture files, `df`'s round-up of the disk percentage, the
online check, the pages (stale, Docker down, promoted) and the diff.
