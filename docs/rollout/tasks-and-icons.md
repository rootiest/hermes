# Maintenance tasks, job observation and icon records (M2)

Status: **plan, approved by the owner on 2026-10-16** (decisions at the end). Part of [design.md](../design.md), section 12. **Progress (2026-10-17):** M2a (foundations), M2b (prune and CI volumes, live on four hosts; Hestia stays in dry-run, see below), M2c (disk guard, live on Heracles), M2d (watched cron jobs: 11 wrapped with `hermes-job`, ten on Atlas and Heracles and Hestia's LiveSync pull, and the restic jobs on Hestia and Prometheus by their report files) and M2e (icon tracking: 90 targets, records, drift, the weekly digest in dry-run) are built and deployed, and the bash scripts they replace are retired. Still to do: the rest of M2f (switch the icon digest to `on`, flip Hestia's tasks once its btrfs root is understood, the docs sweep), verifying Pocket ID's tiles by URL instead of by record (needs the client ids), and an optional disk guard on Atlas and Prometheus.

**Goal:** Hermes takes over the cleanup and upkeep that five different bash scripts do today, makes the cron jobs that stay bash **visible** (a job that stops running or
fails shows up on the status page), and starts tracking which icon version each service shows. **Exit** (design.md section 12): `ci-prune.sh`, `maintain.sh` and Iolaus's
cron line are replaced; no tooling image is ever removed; every declared icon has a deployment record or an explained gap.

M2 is the first milestone in which Hermes **changes** a host (removes images and volumes, stops a runner). M0 and M1 only read. That is why most of this plan is about how
it is allowed to act, and why every task starts in dry-run.

## What exists today (surveyed 2026-10-16, read-only)

| Host | Maintenance today | Gap |
|---|---|---|
| Atlas | `ci-prune.sh` weekly (Sun 04:13): removes per-commit `*-ci` image tags except `:latest`, dangling images, build cache older than 7 days, stale `GITEA-ACTIONS-TASK-*` volumes older than 6 h | none, but the policy lives only in the script |
| Heracles | `ci-prune.sh` weekly (a different copy) and `maintain.sh` daily (04:41): container, dangling-image, build-cache (72 h) and anonymous-volume prune, the same volume sweep, and **stops the runner when free disk is under 6 GB** (never restarts it) | two scripts with overlapping, slightly different rules |
| Prometheus | none (restic only) | it runs the CI jobs now (two runners) and nothing cleans its images, cache or volumes. Disk is fine today (81 GB free) |
| Hestia | none | 4 stale `GITEA-ACTIONS-TASK-*` volumes, 10 dangling images, 5 GB of reclaimable build cache |
| Iolaus | weekly `docker image prune -af --filter until=168h` | `-a` removes **every** unused image, the thing the other scripts exist to avoid. Harmless only because Iolaus has no helper images |

Tooling images that must never be removed even though no container uses them: `restic-backup`, `restic-ha`, `failback-rsync`, `standby-sqlite` (the standby and failback
helpers, the restic jobs), and the pre-pulled images of standby services (they are unused until a promotion).

Cron jobs that stay bash through M2, and what each leaves behind that Hermes can read (host: job, schedule, artifact):

- **Atlas:** `standby/snapshot.sh` (5 min, `snapshot.log`), `failover/pull-rev.sh` (5 min), `failover/watch-rev.sh` (1 min, `rev.log`), `livesync-check.sh` (1 min, `monitor/check.log`),
  `mullvad-sign.sh` (hourly :23), `restic/run.sh` (every 6 h, `backup.log` and the reports in `stage/reports/`).
- **Heracles:** `caddy/sync.sh` (5 min, `sync.log`), `standby/pull.sh` (5 min, `pull.log`), `snapshot-rev.sh` (5 min), `failover/watch-fwd.sh` (1 min), `livesync-check.sh`, `restic/run.sh` (6 h).
- **Hestia:** `backup/livesync/pull.sh` (daily 03:23, `pull.log`), `restic/run.sh` (every 4 h).
- **Prometheus:** `restic/run.sh` (every 6 h).

Most of the Atlas and Heracles scripts post their own ntfy alert when they notice a failure. **These never alert today:** Heracles's `caddy/sync.sh` (a stalled sync leaves the standby Caddy
with an old config, which only shows up at the next failover), Hestia's LiveSync `pull.sh`, and the restic jobs on Hestia and Prometheus apart from the report-age alert.
And **no script can report that it did not run at all** (a cron line lost in an edit, cron not started after a reboot). That is the gap M2d closes for every job, alerting or not.

## Rules for anything that changes a host

These are M2's invariants, tested like the manifest rules. They sit next to the design's section 3.

1. **A closed set of things a task may remove.** A task lists the *kinds* of object it may delete; nothing else is ever in its plan. There is no "everything unused" mode, so `prune -a` cannot be reproduced by accident.
2. **A second guard.** Every image in a plan is checked against the **never-remove list** (derived, see below). If one is on it the run **aborts with an error** instead of skipping it: a bug that puts a tooling image in a plan is something to know about.
3. **Plan, then apply.** Every task first builds a *plan* (exact objects and the reason for each). `hermes tasks plan <task>` prints it and changes nothing. Applying re-checks each object immediately before removing it (a volume that gained a container, an image that gained a tag).
4. **Dry-run by default.** A task's mode is `off`, `dry-run` (the default) or `on`, per host in the manifest. A dry-run records and logs its plan and the status page sees it; nothing is removed.
5. **Never forced.** No `force` flag on a remove. Docker refuses to remove what is in use and that refusal is the last line of defense.
6. **Bounded.** One run removes at most a configured number of objects and bytes (defaults: 200 objects, 20 GB); more needs `hermes tasks run --apply --large` by hand. A bug can only do bounded damage.
7. **Audited.** Every removal is written to the state database and the journal with the task, the object and the reason.
8. **One kill switch.** A file (`~/.config/hermes/tasks.off`) makes every task a dry-run immediately, without a restart or a deploy.
9. **No new network write surface.** Tasks run on a schedule inside the daemon, or from the local CLI. The API stays read-only; the action endpoints in the design (promote, failback, flip, prune) wait for M4 and its identity checks.
10. **Isolated.** A task that panics or runs past its timeout fails that task only; the heartbeat pages and the catalog keep answering.

**The never-remove list** is *derived*, not typed: every image a container uses (running or stopped), every image a service on this host names (compose files of the manifest's
services, `version_lock` images, standby containers), and an explicit `tooling_images` list in the manifest for helpers that no compose file names (`restic-backup`, `restic-ha`,
`failback-rsync`, `standby-sqlite`). A property test generates random image sets and asserts nothing on the list is ever in a plan.

## Milestones

Each sub-milestone is useful on its own and ends with the old script still in place. Sizes: S about a PR, M a few PRs, L a series.

### M2a: foundations, no behavior change (M)

- **State store** (`internal/state`): one SQLite file per host, `~/.local/share/hermes/state.db` (WAL, pure-Go driver already in use), versioned migrations, 90 days of history. Tables: `task_runs`, `jobs`, `icon_deployments`.
- **Docker actor**: the few write calls (`ListImages`, `RemoveImage`, `ListVolumes`, `RemoveVolume`, `PruneBuildCache`, disk usage, `StopContainer`, `StartContainer`) in their own interface, separate from the read-only client the catalog uses, so a read path cannot mutate. A fake for tests.
- **Task framework** (`internal/tasks`): `Plan` and `Apply`, the scheduler (a task is `every <duration>` or `<weekday> HH:MM`, UTC, one task at a time, no overlap, per-task timeout), the three modes, the kill switch, the bounds.
- **CLI and read API:** `hermes tasks list | plan <task> | run <task> [--apply] | history`; `GET /v1/tasks` (last run of each task). Nothing writes over the network.
- **Manifest:** a per-host `maintenance` block (below) and a top-level `tooling_images` list, validated by `hermes manifest check`.

Done when: a task that does nothing runs on a schedule on all five hosts, shows in `/v1/tasks`, and the kill switch demonstrably turns it into a dry-run.

### M2b: image and cache prune, stale CI volume sweep (M)

Replaces `ci-prune.sh`, `maintain.sh`'s prune section and Iolaus's cron line. **Two tasks:**

- `prune`: per-commit CI tags (`git.rootiest.dev/rootiest/*-ci`, all but `:latest`, not in use), dangling images, build cache older than a configurable age (default 168 h).
- `ci-volumes`: volumes named `GITEA-ACTIONS-TASK-*` that no container references and that are older than 6 hours (the rule today's scripts use; a CI job older than that is not running).

`maintain.sh` also runs `docker container prune --filter until=24h` and `docker volume prune` (anonymous volumes). M2 **narrows both on purpose**, per rule 1: a blanket container prune
would remove a stopped standby container, which is stopped by design, so `ci-volumes` also removes only stopped containers named `GITEA-ACTIONS-*` older than 24 h, and only anonymous volumes
(64-hex names, referenced by no container) older than a configurable age (default 24 h). Anything else stopped or unused stays until a person decides.

Policy comes from the manifest, so the five hosts' differences (Heracles's 72 h cache, Atlas's 168 h) become data. **Golden tests** replay the two scripts' decisions on fixture image and
volume lists: the Go plan must remove exactly what the script would. It also runs on **Prometheus and Hestia, which have no script today**, in dry-run first.

Rollout, per host: dry-run for at least one scheduled run; the owner (or I) reads `hermes tasks plan` against the host; then `on`, then the cron line is removed (backup kept) and the script is left in place for a release.

### M2c: disk guard (S to M)

Replaces the "stop the runner under 6 GB" half of `maintain.sh`. Every minute it checks free space on the Docker data filesystem. Under the low mark it **first** runs the `prune` plan (if
that task is `on`), and if space is still under the mark it stops the containers of the services listed in `stop`, and `/problems` says so (`task disk-guard low: 5.2 GB free, runner stopped`), which the status page
already turns into a row and an ntfy push. A runner is never started by Hermes unless `auto_resume` is set, and never if its service is `paused_when_promoted` while the host is promoted. Hysteresis (a separate resume mark) stops it flapping.

### M2d: seeing the jobs that stay bash (M)

The cron jobs above keep running as they are. Two ways to see them; a job uses one:

- **Wrapper (preferred).** The crontab line becomes `hermes job run <name> -- <the same command>`. The wrapper runs the command unchanged, passes its output and exit code through, and records start, finish, exit code and duration in `state.db`. One crontab edit per job and **no change to the script**. The binary is on the host before any line changes, and each new line is run by hand once before it replaces the old one.
- **Artifact.** For a job that already leaves a reliable trace (the restic report files, a log's modification time): the manifest names the file and how old it may get.

The manifest lists each host's jobs with a `max_age` (how long without a success is too long; simpler than a frequency plus a grace). Hermes then reports, in the catalog's drift and as `/problems` lines (so the status page and ntfy need no change):

| Code | Meaning |
|---|---|
| `task-failed` | the last run exited non-zero (`task <name> failed (exit 1, 04:13 UTC)`) |
| `task-stale` | no success within the expected interval plus a grace (`task <name> stale: last ok 3 d ago, expected every 1 h`) |
| `task-never-ran` | listed in the manifest, never seen (info for a day after listing, then `task-stale`) |

Start with the ones that never alert (Heracles `caddy/sync.sh`, Hestia LiveSync `pull.sh`, the restic jobs on Hestia and Prometheus), then `mullvad-sign.sh` and the rest. A job that already alerts on its own failures is still worth observing for the "did not run" case; if the double push is unwanted it is listed with `alert: false` and only shows on the page.

*Built (2026-10-17).* A watched job takes `alert: false` when its script already pushes its own failures: a failed run is then in the job's state (`hermes job list`, `/v1/tasks`) but not a `/problems` line, until the job has gone `max_age` without a success; a job that stops running is always reported. All of Atlas's and Heracles's periodic bash jobs are wrapped this way (`standby-snapshot`, `pull-rev`, `watch-rev`, `livesync-check`, `mullvad-sign`; `standby-pull`, `snapshot-rev`, `watch-fwd`, `livesync-check`, `caddy-sync`); `restic` on Atlas and Heracles is left to the backup report-age checks, and `boot-guard` is `@reboot` only.

### M2e: icon deployment tracking and staleness (M)

Design.md section 5.6, stage 1. Checks and alerts only; nothing is deployed.

**What rootiest-icons gives us.** Besides the SVGs it holds **pre-rendered raster sets** (`icons/color/raster/<icon>/`: `-192px.png`, `-512px.png`, `maskable-512.png`, `apple-touch-icon.png`, `.webp`, `.ico`, ...), produced by `scripts/generate-icons.sh`, and `docs/deployments.md` shows that
most deployments are plain copies of one of those files. So the check is **not limited to SVG**: any deployed file can be compared, byte for byte, with the upstream file it is a copy of. Hermes runs on the host, so it reads the file directly (no SSH); both upstream sources are public (checked 2026-10-16: `pages.rootiest.fyi/icons/...`, the raw files and
Gitea's commits API all answer without a token).

**Telling it which file a service uses.** A service lists its icon *targets*, each naming the upstream file it should equal and how to look at the deployed one:

```yaml
services:
  notes:
    logo: rootiest-notes
    icon_targets:
      - {source: color/raster/rootiest-notes/rootiest-notes-256px.webp,  verify: {file: docker/caddy/static/pwa/notes-logo.webp}}
      - {source: color/raster/rootiest-notes/apple-touch-icon.png,       verify: {url: "https://notes.rootiest.com/apple-touch-icon.png"}}
      - {source: color/rootiest-files.svg,                               record: true}     # only if it cannot be fetched
```

A target also takes an optional `host` (the host that carries the deployment; default the service's `home`, else its first `live` host), and a service that has a logo but no targets says why in `icons_untracked`. `source` is a path under `icons/` of rootiest-icons, any format; `hermes icons check <checkout>` (already there) also fails if a `source` does not exist. A target is checked one of four ways:

| Way | Reads | Good for |
|---|---|---|
| `verify: {file: PATH}` | a file on this host (relative to the home directory, or absolute) | Caddy's `static/` files, Opengist's `logo.svg` and `favicon.png`, files bind-mounted from the host |
| `verify: {container: NAME, path: PATH}` | a file inside a container, through Docker's read-only archive endpoint | files in a Docker volume or baked into an image (for example Kutt's volume) |
| `verify: {url: URL}` | what the service actually serves (a public URL, or the service's tailnet address) | anything served over HTTP, **including logos set from a service's UI** (a Rootiest Files logo uploaded in the UI is still served at a URL), and the hub's embedded status favicons |
| `record: true` | nothing: a **deployment record** instead | what cannot be read back: a logo set through an API with no public URL (Pocket ID tiles, until the M5 adapters read them), a raster that is *not* a copy of an upstream file |

A verified target needs no record and cannot be forgotten: the deployed hash is compared with the upstream hash, and a mismatch is `icon-stale` ("rootiest-vault changed in `4f1c2d8` on 2026-10-14; the file on atlas still has the old bytes").
That reading is only sound when the deployed file is meant to be a byte copy, so a custom render must not be declared `verify`. The two such renders in `deployments.md` (Links' 196 px favicon and its 72x96 `logo.png`) are better added to `generate-icons.sh`, which that document already says to do for any new size, and then they become verifiable like the rest.

**Records, for the targets that cannot be read back.** `hermes icons mark <service> --target <source> --commit <sha> [--checkout <dir>]` stores `{service, host, source, sha256, source_commit, deployed_at, note}` on the host that carries the deployment, where the hash is of the **upstream file as it was at that commit**
(for a rendered raster the upstream raster, so the same "did the source change since" question as for a verified target). A record-only target with no record is `icon-unrecorded`.

- **Upstream.** Hourly, each host fetches, for the sources its own services declare, the file's hash from `https://pages.rootiest.fyi/icons/<source>` and the last-changing commit and date from Gitea's commits API for `icons/<source>`. A failed fetch keeps the cache and never marks anything stale.
- **Drift codes:** `icon-stale` (warn), `icon-unreadable` (warn: a `verify` target could not be read, for example the file or URL is gone), `icon-unrecorded` (info), `icon-untracked` (info: a service declares a logo but lists no target), `icon-missing-upstream` (error). They are **not** `/problems` lines: a stale icon is not an outage and must not raise a status-page row.
- **Digest.** A weekly ntfy digest of `icon-stale`, `icon-unreadable` and `icon-missing-upstream` for the whole fleet, sent by **the witness only** (Heracles, which already has a publish-only ntfy token for its scripts). That needs a `notify` block on the witness host in the manifest pointing at the existing env file; the token never enters the manifest.

*A change from the design:* section 5.6 has the **witness** fetch upstream for everyone. Having each host check its own services is simpler (no fleet merge, no special host, drift stays per host) and cheap (about 25 small files an hour fleet-wide). Only the digest needs the witness.

**Baseline (decided).** The owner considers every declared icon current as of 2026-10-16. Verified targets need none (they are compared live). For `record: true` targets, `hermes icons mark --baseline --as-of 2026-10-16T23:59:59Z` records the upstream file as it was at that moment (the last commit touching it at or before that time, **not** today's head, so an icon edited after the 16th correctly reads stale).

Done when: every declared icon has at least one target (verified or recorded) or an explicit "untracked, because ..." note in `rootiest-infra`, and `hermes icons status` shows no `icon-unreadable`.

*Built (2026-10-17), and where it differs from the text above.* Targets also take an optional `host` (default the service's `home`, else its first `live` host), and a service with a logo and no targets says why in `icons_untracked`. Drift is carried by the catalog watcher (`ExtraDrift`) and `GET /v1/icons`; the digest is an `icon-digest` **task** (witness only, dry-run first, nothing sent when every icon is current) that reads every host's icon findings **from the fleet view**, so no host needs a new endpoint. Its credentials come from the witness's `notify: {ntfy_env: docker/ntfy.env}` (the env file the bash scripts source; the sketch below named a different path). Judging reads files, containers (through the Engine's read-only archive endpoint) and URLs every ten minutes from an hourly upstream cache; **an outage never marks anything stale**. See [icons.md](../icons.md).

*Result at the first deploy.* 90 targets (Caddy's PWA and pages files, Vaultwarden, Dockge, Portainer, Opengist, Kutt, the hub by URL, and 35 Pocket ID records baselined as of 2026-10-16T23:59:59Z) and 17 `icons_untracked` reasons. Of 56 files compared before declaring anything, 52 matched upstream and **4 SVGs were stale** (the pages favicon, Opengist's logo, the status and support logos: deployed on 2026-10-14, changed upstream on 2026-10-16). Redeploying them is manual.

### M2f: cutover and retirement (S per host)

Flip each task to `on` after its dry-run review, remove the cron lines with backups, update `hosts.md`, `services.md` and the known-issues notes in `rootiest-ai-private` (the "ci-prune" and "maintain" mentions), mark M2 done in design.md. The scripts stay in the repo history; the host copies are deleted a release later.

## Manifest additions (sketch)

```yaml
tooling_images: [restic-backup, restic-ha, failback-rsync, standby-sqlite]   # never removed, beyond what is derived

hosts:
  atlas:
    maintenance:
      prune:       {mode: dry-run, schedule: "sun 04:13", build_cache_older_than: 168h, ci_image_tags: ["git.rootiest.dev/rootiest/*-ci"]}
      ci-volumes:  {mode: dry-run, schedule: "every 1h", older_than: 6h}
      disk-guard:  {mode: dry-run, path: /var/lib/docker, low: 6GB, resume: 8GB, stop: [act-runner], auto_resume: false}
    jobs:
      mullvad-sign: {schedule: "hourly", max_age: 3h}
      restic:       {schedule: "every 6h", max_age: 7h, artifact: docker/restic/stage/reports/git.json}
    notify: {ntfy_env: docker/ntfy.env}              # the witness only: for the icon digest
```

Names and defaults are settled when M2a's manifest PR is written; the sketch is there to show the shape.

## Tests

- Unit tests on a fake clock, fake Docker and fake filesystem: scheduler, modes, bounds, kill switch, the never-list, hysteresis, the stale and failed rules, the SVG hashing.
- Golden tests for `prune` and `ci-volumes` against the two bash scripts' decisions.
- A property test for the never-list (random image sets, nothing on the list is ever planned).
- `test-deploy.sh` keeps covering the installer; the wrapper gets its own sandbox test (exit code and output pass through, a failing Hermes never breaks the job).
- Live: each task's first real run is a hand-run `hermes tasks plan`, diffed against the host.

## Risks

- **Hermes can already delete anything the owner's account can** (it is in the docker group). The rules above bound a bug, they do not make it impossible, which is why the first runs are dry and the bounds are low.
- **Image derivation is the sharp edge.** A helper image named only in a script's `docker run` is invisible to the manifest: hence the explicit `tooling_images` and the abort-on-hit guard. M2b starts with a survey of every image on every host against the derived list, and the dry-run plans are read by a person before anything is `on`.
- **Disk guard stopping a runner mid-job** is today's behavior (maintain.sh); the difference is that Hermes tries to prune first and says so on the status page.
- **Wrapper on a cron line** adds a process in front of production jobs. Mitigation: tested sandbox, one job at a time, the old line kept as a comment, and the wrapper never fails a job that would have succeeded.
- **State DB on every host** is new state to back up. It is small and rebuildable except the icon records, which are the one thing worth including in the restic job (before M2e, #35).

## Decisions (owner, 2026-10-16)

| # | Question | Decision |
|---|---|---|
| 1 | Dry-run length | One scheduled run per host (the weekly prune, a day of the hourly sweep), the plan read and signed off, then `on`. Prometheus and Hestia (no script to compare with) are reviewed by reading the plan |
| 2 | Disk guard resume | Manual by default: a stopped runner stays stopped and the status page says so; `auto_resume` is an option per host |
| 3 | Iolaus | Standard policy (no `-a`, no "unused images older than 7 days" option) |
| 4 | Which jobs first | `caddy/sync.sh`, Hestia LiveSync `pull.sh`, the Hestia and Prometheus restic jobs (by artifact), then `mullvad-sign.sh` and the rest |
| 5 | Icons | Each host checks its own services' icons (a change from design.md section 5.6); a weekly digest from the witness only |
| 6 | Icon baseline and how to check | Everything is current as of 2026-10-16 (recorded as of that moment, see M2e). The owner's idea is adopted as the main mechanism: compare the **deployed file** (SVG, PNG, WebP or ICO, read on the host, in a container, or over HTTP) with the upstream file it is a copy of; each service lists its icon targets and the upstream file each one uses. Deployment records remain only for what cannot be read back (API-only logos, custom renders) |
| 7 | State DB backup | Yes: `~/.local/share/hermes/state.db` joins the restic includes on each host (a job-file change in `rootiest-hub` `deploy/restic/hosts/<host>`). **Moved from M2a to just before M2e**: until then the file holds only rebuildable task history, and the change touches the production backup jobs on four hosts (paths, mounts, and an exclude for the release binaries in the same directory), so it is made when it protects something irreplaceable. Tracked in #35 |

## Not in M2

Replication (M3), the controller and failover actions (M4), backup scheduling and `hermes icons deploy` adapters (M5), docs generated from the catalog (M6). A Prometheus metrics endpoint stays out until something scrapes it (design.md section 13, decision 8).
