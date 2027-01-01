# Heartbeat pages and `hermes probe`

Hermes serves what the old bash heartbeat served, in the same formats, so the status page needed no change. The bash heartbeat (`rootiest-hub/deploy/heartbeat`: `report.sh`,
`install.sh`, `compose.yaml`) was retired on 2026-10-16 and removed from that repository (it is in git history). Talos, which ran a variant of it, now runs Hermes as a Home Assistant OS add-on ([haos.md](haos.md)). The plan, the parity rules and the
cutover are in `rollout/heartbeat.md`; this page is what exists.

## The pages

When a host sets `heartbeat_port` in the [manifest](manifest.md), the daemon serves these on its tailnet address, unauthenticated and tailnet-only like the
heartbeat they replace (it logs `heartbeat pages on <addr>`). A Home Assistant OS host (`platform: haos`) serves them on every address instead and
answers tailnet and loopback callers only ([haos.md](haos.md)):

| Page | Content |
|---|---|
| `/` | `ok`, or `unhealthy` when neither google.com nor cloudflare.com can be resolved and reached on port 443 (checked every 30 s). The bash heartbeat sent an ICMP ping, which an unprivileged service cannot; this is the one deliberate difference |
| `/problems` | one line per container or unit that should be running and is not, sorted; empty when all is well |
| `/notices` | what the status page shows without alerting, one line each, sorted: a scheduled cron job that is due, within its grace (`task restic-copy pending: due 2026-11-29 03:00 UTC, stale after 2026-12-01 03:00 UTC`, [tasks.md](tasks.md#cron-jobs)), and what a `devices` check has to say about single devices ([devices.md](devices.md)). Empty when there is nothing |
| `/vitals` | `beat <epoch>` (the scan loop's clock), then `mem_avail_pct`, `swap_used_pct`, `psi_some`, `psi_full`, `temp` (the CPU's sensor: `coretemp`, `k10temp`, `zenpower`, or a Raspberry Pi's `cpu_thermal`), `load <1m> <cores>`, `disk_used_pct`, `root_ro` (1 when the root filesystem is marked read-only, else 0), each left out when its source is missing |
| `/health` | one line per running container of a manifest service, sorted: `<service> <container> <health> <hostnames>`, health being `healthy`, `unhealthy`, `starting` or `none` (no healthcheck), hostnames the service's edge hostnames joined by commas, or `-`. The status page matches the hostnames to its services, to show each one's health check. Empty when the last scan is over five minutes old |
| `/checks` | the host's `checks` (Zigbee2MQTT, Thread border router, Matter server, Home Assistant's Bluetooth, its [labelled devices](devices.md)), one line each: `<id> up <n>ms <detail>` (the response time, rounded up to at least 1, which the status page charts), `<id> down <why>`, or `<id> unknown <why>` when what would know could not be asked (`bluetooth` and `devices`, while Home Assistant is away; the status page then keeps the last state); empty when there are none, before the first run finishes, or when the results are over five minutes old |
| `/maintenance` | what is planned on this host, for the status page to hold its alerts for: [below](#what-maintenance-reports). Empty when nothing is |
| `/devices/windows.json` | the open [device windows](devices.md#device-windows), with their notes, for `hermes devices windows --fleet`: `{host, manifest, watching, windows}`, `manifest` being the SHA-256 of the one in use and `watching` whether a `devices` check runs here. `?all=1`: the closed ones too |
| `/net.json` | the connectivity probe's last measurement (public IP, anchor latency, boot time, last speed test) on a host the manifest's `netprobe` lists: [netprobe.md](netprobe.md). Empty before the first measurement; 404 on a host that does not run the probe |
| `/backup/<id>.json` | the backup reports in the host's `backups`, passed on as they are (with the second copy's time added, below); on a backup of a failover group with `backup_reports`, also the group's moving backups from that folder ([rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md), M5d) |

A backup report is accepted when it is JSON with a numeric `last_backup_epoch`. A file that is missing or being rewritten is replaced by the last good copy, so a stopped backup job goes stale on the status page instead of vanishing; an id that was never readable answers 404. When `~/.local/share/hermes/restic-copy.json` is there (written by the second copy's run, [backup.md](backup.md#the-second-copy)), its `last_copy` and `last_copy_epoch` are added to every report served, from its last good version while it is being rewritten.

### What `/problems` reports

A container is considered only if its restart policy is `always` or `unless-stopped`, or its label `rootiest.heartbeat` is `watch`; never if the label is
`ignore` or the service has `watch: ignore`. Standby copies (a service this host is a standby for, or a container in the service's `standby_containers` for this
host) are skipped unless the service's own group is promoted here, and containers of a `paused_when_promoted` service are skipped while it is. A service in a failover group is
judged by its group's marker (the group's `marker`, else the first backup's `promoted_marker`, on the group's first backup), so promoting group A does not report the stopped
standby copies of group B or of a drill group on the same host (2026-10-23: `Container drill on Heracles is down`); a service in no group follows the host's `promoted_marker`. The other side of a promotion is excused too (2026-10-25: Atlas listed `container gitea exited` after Gitea moved to Prometheus): when the recorded placement of a group names another host as its owner and this host is the group's home, the home's own containers of that group are expected stopped (a promotion, the fence and a planned move stop them), or for a group that moves only some containers (`receive.containers`, group B's `hub-support`), those alone; a service in no group is never excused. Then:

| Line | When |
|---|---|
| `container <name> exited (code N)` | exited |
| `container <name> <state>` | any other state that is not running (restarting, dead, ...) |
| `container <name> unhealthy` | running and its health check says unhealthy |
| `container <name> no network` | running with no network attached, unless it shares another container's network |
| `unit <name> <state>` | a unit in the host's `units` that is not active |
| `docker daemon not answering` | the last scan failed (the units from the last good scan are still listed) |
| `runner <name> offline in Gitea since <time> UTC` | on the host that runs Gitea (a service with `runner_db` and a running `gitea` container): a CI runner that is not deleted, disabled or ephemeral and has not been seen for five minutes; the database is opened read-only and read at most once a minute |
| `filesystem <path> read-only since <time>: ...` | the root filesystem, or else the one Hermes keeps its state on, has turned read-only (checked every minute; on the second one Hermes also makes an empty file, since ext4 on newer kernels refuses writes after an error without being marked read-only). Hermes also sends one `critical` message ([notify.md](notify.md#when-the-disk-is-read-only)) |
| `disk errors on <file system>: N new, M in all` | for a day after a btrfs or ext4 error counter under `/sys/fs` has grown (read every ten minutes, [notify.md](notify.md)) |
| `notifications daemon off: ...`, `notifications reload failed: ...`, `dns <target> ...`, `failover <group> ...` | a background loop or prerequisite in the daemon failed (configuration errors at once, network errors after 10 minutes; cleared when it works again) |
| `failover <g> is not taken over: ...` | on the group's first decider: `hermes failover takeover <g>` was not run here (or was undone), so the next decider decides it, or nobody |
| `failover <g> has no decider running here, ...` | on the first decider, taken over: no run of the live decider ended in the last 3 minutes (said from 6 minutes after Hermes starts) |
| `failover <g> has a takeover file that cannot be read: ...` | on the first decider: whether the group is taken over here cannot be told, so nothing decides it here |
| `report heartbeat stale (...)` | no successful scan for five minutes (and then nothing else is said) |

A host in a [maintenance window](maintenance.md) reports its problems here exactly as before: this page says what is wrong, not whether anyone minds.

### After an unclean stop

A host that loses power, crashes or is reset can be back before anyone calls it down. Hermes tells the owner itself, one `warn` message about a minute after its
first start on the new boot: the last known time alive (at most a minute before the stop) and when the host started again.

While it runs, Hermes writes this boot's id (`/proc/sys/kernel/random/boot_id`) and the time to `~/.local/share/hermes/alive.json` every minute, and removes the
file as soon as it is asked to stop. A shutdown asks it too, so:

| At its start Hermes finds | It means | Message |
|---|---|---|
| no file | a clean reboot, a Hermes that was stopped or restarted, a first install | none |
| the file, from this boot | Hermes was killed, the host kept running | none |
| the file, from another boot | the host stopped without shutting down | one, unless the last known time alive is in the host's [maintenance window](maintenance.md) (the log says so). A window Hermes opened itself to update services does not count |

- **A provider's maintenance notice** that is current for this host, or ended in the last 6 hours, is named in the message with its link ([provider-notices.md](provider-notices.md)).
- **A message not sent yet** (Hermes or the host stops again within the first minute) is sent after the next start, with the same last known time alive.
- **A clock that is behind** the last known time alive (a Raspberry Pi learns the time from the network) is waited for, up to 10 minutes more. After that the message
  leaves out when the host started.
- **A disk that takes no writes** cannot remember that the message was sent, so it waits until the disk does. If such a host is rebooted cleanly, the file stays
  behind and the reboot counts as unclean.
- **Not noticed:** a stop while Hermes was not running, or was already stopping.
- Hermes's folder restored from a backup can hold an old file, which gives one such message.

### What `/maintenance` reports

One line each, times in epoch seconds, sorted by kind. Everything it reads ends by itself, a source it cannot read is left out, and the page is empty when nothing is planned
(a host with no heartbeat port serves no page; the status page reads a 404 as "nothing planned"). The status page (rootiest-hub, "Planned windows") quiets what these lines
cover until the time given, and never past two hours from first seeing one.

| Line | When |
|---|---|
| `window <until> <reason...>` | this host's [maintenance window](maintenance.md) is open |
| `drill <group> <until> <phase>` | drill mode is on for the group and **this host decides it** (the drill file's `until`; `phase` is its `home`: `down` while the home is judged down, `up` once `drill home` has been run) |
| `move <group> <promote\|failback> <until>` | the group is in drill mode **and** one of its plans is running on this host. Plans have no deadline of their own, so it is listed for 30 minutes from the plan's start |
| `scope <group> <host> <container>` | for each group named by a `drill` line: the containers of the group's services (this host's scan), once for the group's home and once for its first backup, whose compose directories are the same |

A `move` is only ever listed during a drill: a promotion the live decider makes for a real failure, or a plan a person runs outside a drill, is not planned and is never
listed, so the status page cannot mute a failover that is really happening. The quiesce record has no end time and adds no line; the drill file's `until` bounds it.
A host that is not a group's decider lists nothing for it (the drill file is only on the decider: Heracles for group A, Atlas for group B).

## Commands

```sh
hermes probe show                          # what this host's pages would say right now (needs Docker access, like `hermes catalog`)
hermes probe net [--json] [--speed]        # one connectivity measurement now, publishing nothing (netprobe.md)
```

The comparer that checked these pages against the old bash heartbeat during the M1 cutover (`hermes probe diff`, the manifest's `heartbeat_compare` and the daemon's per-minute "shadow run") was removed once the cutover was done (2026-10-16, issue #25); the old heartbeat survives only on Talos, which cannot run Hermes.

## Checked

Run on the workstation with the original `report.sh` and `hermes probe show` at the same moment: identical vitals (memory, swap, pressure, temperature, load,
disk) and identical (empty) problems. Unit tests cover the problem rules (19 cases), the vitals from fixture files, `df`'s round-up of the disk percentage, the
online check, the pages (stale, Docker down, promoted) and the diff.
