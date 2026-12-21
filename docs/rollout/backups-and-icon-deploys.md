# Backups and icon deploys (M5)

Status: **plan, decided by the owner on 2026-10-26** (decisions at the end). Part of [design.md](../design.md), section 12. **Progress
(2026-10-27):** every milestone done (below, "As it ran"; M5c is a wrapped cron job, not a task); the group B and group A drills passed
(M5d). M5 is done.

**Goal.** Hermes takes charge of the restic backups that cron runs today: it schedules them, sees them, checks that they can be restored, and
makes them follow the services when a group fails over. It wraps the existing job code instead of rewriting it (design.md, section 9). The second
half of M5 is `hermes icons deploy`: the icon changes that `rootiest-icons/docs/deployments.md` lists as steps done by hand become commands
(design.md, section 5.6, stage 2).

**Exit** (design.md, section 12, reworded where the survey below shows it was wrong):
- every backup report on the status page is the same as today's, field for field;
- every service's data is in a backup taken in the last `max_age` **on the host that serves it**, also while its group is failed over;
- a restore of each host's repository is tested on a schedule and its result is on the status page. The design says "restore tests unchanged",
  but there are none to keep unchanged: see finding 4;
- the icon targets that can be deployed by a command are, each with a backup of what it replaced and a deployment record.

## What exists today (surveyed 2026-10-26, read-only)

The job code is in rootiest-hub, `deploy/restic/` ([its docs/backup.md](../../../rootiest-hub/docs/backup.md)), installed per host from the
workstation by `install.sh <host>`. On each host, cron runs `run.sh`:
1. `dumps.sh` on the host dumps every running Postgres and Mongo container (found by image).
2. `backup.sh`, in the `restic-backup` image (restic 0.19.1, sqlite3, jq), copies every SQLite file with `VACUUM INTO` and runs
   `restic backup`, then `forget`, with `--prune` on the first run after 00:00 UTC.
3. It then writes one report per service, `stage/reports/<id>.json`, sized with `restic ls`.

Each step that talks to B2 has a time limit, a run already going makes the next one skip, and the container is memory-capped.
On every host, the scripts are the same as the repository's: the same hashes for `backup.sh`, `dumps.sh`, `run.sh` and the `Dockerfile`.

| Host | Repository | Cron | Snapshot (last run) | Reports | Watched by Hermes as a job |
|---|---|---|---|---|---|
| Atlas | `b2:rootiest-backups:atlas` | `37 */6` | 7,246 files, 0.99 GB, 187 MB added | 11, plus a stale `git` (see finding 3) | **no** |
| Heracles | `…:heracles` | `47 */6` | 8,482 files, **7.1 GB**, 166 MB added | `status`, `support` | **no** |
| Prometheus | `…:prometheus` | `27 */6` | 16,578 files, **15.3 GB**, 366 MB added | `mattermost`, `git` | yes, by `mattermost.json` (8 h) |
| Hestia | `…:hestia` | `17 */4` | 42,817 files, 40.1 GB, 1.19 GB added | `home`, `photos`, `chat`, `disk`, `files` | yes, by `home.json` (6 h) |

Every last run (2026-10-26) succeeded. Hestia logs two Music Assistant databases "backed up as it is" on every run (Music Assistant holds them in
exclusive mode; documented and accepted). Retention is the last 6 snapshots, then 7 daily, 4 weekly and 6 monthly.

**What Hermes does today.** It only passes the reports on. The host's `backups` in the manifest map each report file to a catalog service, and
the heartbeat serves them as `/backup/<id>.json`. The status page rows warn after 26 hours without a backup. On Prometheus and Hestia the job
is also declared under `jobs`, judged by the age of one report file (an "artifact" job, [tasks.md](../tasks.md#cron-jobs)). Neither the
schedule nor the run is Hermes's.

## Findings

1. **A failed-over group's live data is backed up nowhere.**
   - Heracles's job backs up only `~/docker/hub` and Hermes's own directory. While Heracles serves group A, the live Vaultwarden, Pocket ID,
     Memos and the rest are on Heracles, and no job covers them.
   - Atlas's job keeps backing up Atlas's stopped, stale copies, and their reports keep the status page rows green.
   - Group C is the same: Heracles's job has no Gitea path, and Atlas's excludes `~/docker/gitea` since Gitea moved to Prometheus.
   - Group B is the exception by accident: Atlas's job backs up all of `~/docker`, so the support desk served from Atlas is in Atlas's
     snapshots, but with no report, and its row follows Heracles's stopped copy.
   - A failover lasts minutes in a drill, and as long as the outage in real life.
2. **Hermes's standby copies are in the snapshots.** Prometheus backs up `~/.local/share/hermes/replicas` (6.9 GB, Gitea's) next to Gitea's own
   data, and Heracles the same directory (6.5 GB, also Gitea's), so most of Heracles's 7.1 GB is a copy of data whose home backs it up already.
   `replica-out` (269 MB on Atlas, 245 MB on Prometheus) is in the snapshots too. restic deduplicates, so little of it is uploaded again, but
   every run reads and hashes it, and a restore would bring it back. Only `releases` and `staging` are excluded today.
3. **Small drift.** Atlas still has `stage/reports/git.json` from 2026-10-25, before Gitea moved to Prometheus; the manifest no longer lists it,
   so nothing shows it. rootiest-hub's `docs/backup.md` still says Atlas's job holds Gitea.
4. **Nothing tests a restore.** No job runs `restic check`, and no restore is ever tried. A repository that cannot be read, a wrong password or
   a broken SQLite copy would be found on the day it is needed. `backup.sh` checks each SQLite copy with `PRAGMA quick_check` before the
   backup, which is the only check there is.
5. **The repository passwords exist only in each host's `.env`.** `docs/backup.md` asks for a copy in Vaultwarden. Whether that was done is
   not recorded. If it was, Atlas's own password is in Vaultwarden, whose data is in Atlas's repository; the Heracles standby and the
   clients' offline copies break that loop, but nothing says so.
6. **The job is installed by hand.** `install.sh` copies the scripts over SSH, and a changed `paths` or `services` file needs that re-run. The
   services and paths are written twice: in the job's `services` file and in the manifest's `backups`.
7. Leftovers: `~/docks/restic-ha` on Hestia, from before B2, and `restic-ha` in the manifest's `tooling_images`.

## Rules

- **The backup is never in danger from M5.** Each step can be undone by putting the cron line back. Hermes never deletes a snapshot except
  through the job's own `forget`, with today's policy, and never touches the repository passwords or the B2 keys.
- **One runner per host at a time.** Cron and Hermes never both run a host's job; run.sh's lock stays as the second line of defence.
- **Reports keep their format.** The status page and the Caddy `import backup` blocks read them unchanged.

## Milestones

Sizes as in M2: S about a PR, M a few PRs, L a series.

### M5a: fixes that need no new code (S)

- Exclude `~/.local/share/hermes/replicas` and `replica-out` on every host (`hosts/<host>/excludes` in rootiest-hub), and re-run `install.sh`.
  The next snapshot on Heracles should be about 0.6 GB, and Prometheus's about 8 GB.
- Declare the job on Atlas and Heracles under `jobs`, like Prometheus and Hestia: an artifact job on `vault.json` and `status.json`, 8 h.
- Remove Atlas's stale `git.json`. Fix `docs/backup.md`'s table.
- The owner confirms the four repository passwords are in Vaultwarden (finding 5), and the doc says how to reach Atlas's without Atlas.
- Remove `~/docks/restic-ha` and its image on Hestia, and `restic-ha` from `tooling_images`.
- **Restore once, by hand, on each host** (finding 4), before anything else depends on the backups: `./run.sh restore latest` of one service's
  SQLite copy into `stage/restore`, opened with `PRAGMA quick_check`, and one Postgres dump on Prometheus read back with `pg_restore --list`
  or `head`. Recorded in this doc. M5b makes it a schedule.

**As it ran (2026-10-26).**
- **Restore by hand:** each host's latest snapshot, with `./run.sh restore latest --include` into `stage/restore-m5a`, then removed.
  | Host | Restored | Check |
  |---|---|---|
  | Atlas | Vaultwarden's `db.sqlite3`, 2.0 MB | `PRAGMA quick_check`: ok |
  | Heracles | `support.db`, 48 KB | ok |
  | Prometheus | `gitea.db`, 85 MB | ok |
  | Prometheus | `mattermost-postgres.sql`, 1.0 MB | first line "PostgreSQL database cluster dump", last "dump complete" |
  | Hestia | `sftpgo.db`, 444 KB | ok |

  So each host's password, repository and data work together.
- **Excludes** (rootiest-hub #111, `install.sh` re-run on all four, each `.env` kept, the same cron lines). The first run after it:
  | Host | Before | After |
  |---|---|---|
  | Atlas | 0.99 GB | 0.54 GB (SQLite copies 51 → 18; the retired failover archive, deleted the same day for #161, also held copies) |
  | Heracles | 7.1 GB, 8,482 files | 0.17 GB, 61 files |
  | Prometheus | 15.3 GB | 7.9 GB |
  | Hestia | 40.1 GB | 40.1 GB (it has no Hermes replicas) |

  Every report renewed.
- **Watched:** Atlas and Heracles declare their job (rootiest-infra #87, deployed with Hermes 5669837). `/v1/tasks` reads `restic` ok on
  Atlas, Heracles and Prometheus.
- Atlas's stale `git.json` removed; `docs/backup.md` puts Gitea on Prometheus.
- `~/docks/restic-ha` and the `restic-ha` image removed from Hestia, and `restic-ha` from `tooling_images` (rootiest-infra #88).
- The owner confirmed the four repository passwords are in Vaultwarden. Atlas's is reachable without Atlas: Heracles holds Vaultwarden's
  standby copy, and the clients keep their own offline copy.

### M5b: restore checks (M)

A weekly check per host that the backups can be read back: part of the repository's data, and one restored piece of each service.

**Traced 2026-10-27.** Three things change the plan above:
1. **Not a Hermes task.** Hermes runs its tasks one at a time (tasks.md, "How a task runs"), and Heracles's `disk-guard` runs every minute;
   a read from B2 that takes minutes would hold it up. The restored files are also root's, in the job's container, and Hermes runs as the
   owner. The job's own container already has restic, `sqlite3` and the repository's key.
2. **A watched cron job instead.** A wrapped job (tasks.md, "Cron jobs") gives the warning the status page row was for: a failed check is a
   `task restic-verify failed` line at once, and no success within 8 days a `stale` line; the hub turns either into a row and an ntfy push.
   No new row while it is fine, as for every other job.
3. **What to restore per service.** The `services` files name each service's paths, and the dumps it owns (`/stage/dumps/<name>.sql` or
   `.archive`). Hestia's Music Assistant databases are never in `/stage/sqlite` (their copy is not consistent), so choosing from the copies
   skips them by itself.

**The design** (rootiest-hub `deploy/restic`; decision 4: the job code stays there until M5e):
- **`run.sh verify [--dry-run]`**, from cron once a week (`VERIFY_CRON` in `job.env`, away from the backup's minute), wrapped:
  `hermes-job restic-verify -- ~/<DIR>/run.sh verify >> ~/<DIR>/verify.log 2>&1`. It takes `run.lock` as the backup does, waiting up to
  an hour for a running backup, so restic's locks never meet. `verify.sh` runs in the `restic-backup` image.
- **Data:** `restic check --read-data-subset=<n>/52`, n the ISO week (52 for week 53), so a year reads every pack once.
- **One piece per service**, from the latest snapshot, restored with `restic restore --verify` (restic re-reads what it wrote and compares
  it with the snapshot) into `stage/verify/`, removed after, then checked by kind. The first that exists of:
  1. its largest SQLite copy under `/stage/sqlite<path>` (up to `VERIFY_MAX_MB`, default 1024): `PRAGMA quick_check` is `ok`;
  2. its first dump: a `.sql` ends with `PostgreSQL database cluster dump complete`, an `.archive` starts with mongodump's magic bytes;
  3. its largest file under its paths up to `VERIFY_MAX_MB`: `--verify` alone.

  A service with nothing under its paths in the snapshot fails.
- **Result:** one line per item and a summary in `verify.log`, `stage/verify.json` (the week, the subset, each item and its result), and
  the exit code: 0 when everything passed, 1 otherwise. `--dry-run` lists the subset and the item it would restore per service, reading
  no file data.
- **Watched:** each host's `jobs` gains `restic-verify` (`max_age: 192h`, eight days: a Go duration has no `d`) in rootiest-infra;
  `install.sh` adds the wrapped cron line.
- **Never writes to the repository** apart from restic's own lock files.

**Order:** `verify.sh`, its tests (a stub restic, as `test-restic-moves.sh` does) and `run.sh verify`; `--dry-run` on all four by hand;
one real run by hand on each (Hestia's timed, over its home connection); then the manifest jobs and `install.sh` on all four. **Proof:** the
four runs pass, and one run with a deliberately broken item (a stub snapshot path that does not exist, on a scratch copy of the job) shows the
`failed` line on the status page.

**As it ran (2026-10-27).**
- **Built** in rootiest-hub #114: `verify.sh`, `run.sh verify [--dry-run]`, the `VERIFY_CRON` line in `install.sh`, and tests with a stub
  restic. Hestia's `VERIFY_MAX_MB` is 2048. At 1024 its `home` item was a 2.8 MB test database in an add-on's checkout, not Home
  Assistant's own 1.7 GB database. The CI image's jq 1.6 failed the dump lookup with `jq -e`, so the script tests jq's output with
  `grep -q .` instead.
- **Installed** on all four; the dry runs listed the items, then one real run each (week 44, subset 44/52, `no errors were found`):
  | Host | Items | Kinds | Time |
  |---|---|---|---|
  | Atlas | 11 | 9 SQLite, 2 Postgres dumps | 67 s |
  | Heracles | 2 | SQLite | 25 s |
  | Prometheus | 2 | a Postgres dump, Gitea's SQLite | 24 s |
  | Hestia | 5 | 3 SQLite (Home Assistant's 1.7 GB), a Postgres dump, a Mongo archive | 178 s |
- **Scheduled and watched:** `VERIFY_CRON` (rootiest-hub #115) on Sundays, host time: Atlas 03:07, Heracles 03:17, Prometheus 03:57,
  Hestia 02:47, each away from its backup. `restic-verify` jobs in the manifest (rootiest-infra #90), deployed signed with Hermes 656d22a.
  `hermes job list` shows the job on all four.
- **Proof of a failure:** on Heracles, a scratch copy of the job with one more service, `m5b-broken`, at a path that does not exist, ran
  through `hermes-job restic-verify` as a dry run. It exited 1. `/problems` then read `task restic-verify failed (exit 1, ...)`, and the
  staff status page showed it under Heracles. A real wrapped run of the job then passed (exit 0) and the row cleared. The scratch copy was
  removed.

### M5c: Hermes runs the job (M)

A task `backup` takes over cron's place: it runs the host's `run.sh` unchanged, on the job's schedule, now in the manifest. What that gives:
- the run in the task history, `hermes tasks run backup` by hand, and a failure as a `/problems` line with the exit code, not only as a
  stale report after 26 hours;
- a timeout of its own;
- a run held while a failback or a planned update moves the same data (Hermes knows when; cron cannot), and resumed after.

Cutover per host, as M2 did: Hermes in `dry-run` for a day, saying when it would have run, beside cron; then the cron line removed (backup
kept) and the task `on`. The reports must stay identical, which they do as long as `run.sh` writes them.

**Traced 2026-10-27.** The task above does not fit, and most of what it was for is already there:
1. **Tasks run one at a time** (tasks.md, "How a task runs"), the reason M5b is a cron job. A backup takes one to five minutes, but its
   steps are allowed hours (`restic backup` 3 h, the nightly prune 2 h), and Heracles's `disk-guard` runs every minute. A task is also a plan
   of objects with bounds and a 10-minute default timeout; a backup has no plan, so a "command" task would step around most of the runner.
2. **The wrapper already gives** a failed run as a `task restic failed (exit N, ...)` line at once, a run by hand
   (`hermes-job restic -- ./run.sh`), and a hold during a failback (`receive.pause_jobs`, M4d: a paused run is not started, exits 0 and is
   not recorded). `hermes job list` has the last run, not every run; the runs are in `backup.log`.
3. **Two gaps, found while tracing:**
   - A run that finds the previous one still holding `run.lock` exits 0 (`previous backup still running`). Wrapped, a stuck job would count
     as succeeding every six hours: the shape of the 20-hour stall of 2026-10-14.
   - `dumps.sh` has no time limit. The restic steps gained theirs after 10-14, but a hung `pg_dumpall` holds the lock for ever.
4. **Atlas's `restic` job is judged by `vault.json`**, which M5d leaves unwritten while Heracles serves group A (`skip`): a promotion of more
   than 8 hours would show a false `stale` line. A wrapped job is judged by its runs, not by one report.

**The design** (rootiest-hub `deploy/restic`, and the manifest):
- **The crontab line is wrapped:** `install.sh` writes `$CRON $HOME/.local/share/hermes/hermes-job restic -- ~/<DIR>/run.sh >> backup.log 2>&1`.
- **The manifest:** each host's `restic` job drops `artifact` and keeps its `max_age` (8 h; Hestia 6 h). A service whose report stops
  renewing still turns its own backup row stale after 26 hours, as today.
- **A run that meets a running one waits** up to `BACKUP_WAIT` (default an hour, as `run.sh verify` does), then exits 1 with
  `previous run still running after 3600s`. The next cron run is six hours away, so the wait costs nothing; a stuck job becomes a `failed` line.
- **Each dump has a time limit:** `dumps.sh` runs every `pg_dumpall` and `mongodump` under `timeout -k 30 ${RESTIC_TIMEOUT_DUMP:-1800}`;
  one over it counts as a failed dump, so the run saves its snapshot, writes no report and exits 1 (`DUMPS_OK=0`). The limit ends the
  `docker exec` client; a dump hung inside its container may stay there until the container restarts, but it no longer holds the job.
- **Held during a failback:** each group's `receive.pause_jobs` gains `restic` (A on Atlas, B on Heracles, C on Prometheus), so the home does
  not start a backup while its data is replaced. A run already going is not stopped; the next run after the failback backs up the received
  data, as M5d's drill showed.

**Not in M5c:** the schedule stays in `job.env`. M5e has Hermes write the job's files, and the crontab line can come from the manifest then.
A Hermes task for the job waits until the runner can run a long task beside the short ones.

**Order:** the job (wait, dump limits, the wrapped line, tests), installed on all four, so the runs are recorded before anything judges them;
then the manifest (no `artifact`, `pause_jobs`), deployed signed. **Proof:** `hermes job list` shows `restic` with exit 0 on all four after
their next cron runs; on Heracles, a run by hand through `hermes-job` while `run.lock` is held (`BACKUP_WAIT=60`) exits 1 and shows
`task restic failed` on the status page, and the next run clears it.

**As it ran (2026-10-27).**
- **The job** (rootiest-hub #116): the wrapped crontab line, the wait for a running run (`BACKUP_WAIT`), and `RESTIC_TIMEOUT_DUMP`, with
  tests (a hung dump is cut off, `DUMPS_OK=0`, nothing left in `stage/dumps`). `install.sh` on all four; then one wrapped run by hand on
  each, recorded with exit 0, before anything judged it.
- **The manifest** (rootiest-infra #91, deployed signed with Hermes d44bce8): no `artifact` on the four `restic` jobs, and
  `receive.pause_jobs: [restic]` on groups A, B and C. `/v1/tasks` then read `restic` `ok` on all four, and `/problems` was empty.
- **Proof of a failure:** on Heracles, with `run.lock` held, a wrapped run with `BACKUP_WAIT=30` logged
  `previous run still running after 30s` and exited 1. `/problems` read `task restic failed (exit 1, 2026-10-27 14:50 UTC): last ok 22 min
  ago`, and the staff status page showed it under Heracles within a minute. The next wrapped run waited for the lock, saved snapshot
  b0d5350e, exited 0, and the row cleared.
- **Seen on the way, for later:** Heracles adds about 170 MB to its repository on every run (162 to 180 MB, six runs on 2026-10-27): the
  copy of the hub's 169 MB `status.db` hardly deduplicates between runs. Retention bounds it; it is not M5c's doing.

### M5d: backups follow the services (M to L)

Fixes finding 1: when a group is promoted, the host serving it backs up the group's data, and the status page reads the report from there.
It does not need M5c: the job asks Hermes at its start, so it works while cron still runs it.

**Traced 2026-10-26.** Five things stand in the way today:
1. Each job's paths and mounts are fixed files (`paths`, `MOUNTS` in `job.env`). Heracles mounts only `~/docker/hub` and Hermes's directory.
2. Atlas's `excludes` leaves out `~/docker/gitea` (Gitea is Prometheus's), so even a path added for Gitea on Atlas would be dropped.
3. The status page reads a service's report through its own site: Caddy's `import backup <heartbeat> <id>` sends
   `/.well-known/rootiest-backup.json` to a heartbeat **written into the Caddyfile**, the home's (Atlas's 100.113.47.58 for group A). Heracles's
   Caddy runs Atlas's Caddyfile (`sync.sh`), so while Heracles serves Vaultwarden its Caddy still asks Atlas for `vault`.
4. Hermes serves `/backup/<id>.json` only for the reports in its own host's `backups`, read at start. Heracles's heartbeat answers 404 for
   `vault`.
5. One of a group service's reports does not move: the hub's `status` is each host's own history (group B moves only the support desk).

**The design.** Four parts, each harmless alone:

- **Hermes: `hermes backup job`.** Run by `run.sh` on each host before a backup. It prints, from the host's placement (the same derivation as
  `hermes placement`), what this run adds and what it leaves out:
  - `add <id> <dir>`: for each group this host serves away from its home, each of the group's backups (the home's `backups` entries whose
    service is in the group), with the directory it lives in here: the entry's new `paths` if it has them, or the service's compose directory
    on this host (`compose_on`, else `compose`), which holds its data and its standby copy (`standby-data/`);
  - `skip <id>`: for each group of which this host is the home and that is served elsewhere, its backups. The home goes on backing up its
    stopped copies (restic deduplicates them, and they are what the failback replaces), but writes no report for them: a fresh report of a
    stale copy is the green row finding 1 is about.

  A backup entry with `stays: true` never moves (the hub's `status`). It prints nothing at home with every group home, and when Hermes is
  missing or fails, `run.sh` goes on as today: a backup is never stopped by Hermes.
- **The job (rootiest-hub `deploy/restic`).** `run.sh` reads those lines (from `$HOME/.local/share/hermes/current/hermes`, as `hermes-job`
  finds it):
  - each `add` directory is mounted at its own path, and added to the paths with an id line in the services, both written to `stage/`
    (the job directory is read-only in the container);
  - an exclude that covers an `add` directory is dropped for that run (finding 2);
  - `backup.sh` writes no report for a `skip` id.

  The snapshots keep `--host <this host>`, so restic's own history says where each period is.
- **Hermes: the moving reports.** A host that is a backup of a group also publishes that group's moving backups from its own job's report
  directory: the host gains `backup_reports: docker/restic/stage/reports` (Atlas, Heracles; Prometheus, Hestia have no moving backups), and
  `/backup/<id>.json` is that directory's file when it exists, 404 otherwise, as today.
- **Caddy: the serving host's heartbeat.** The sites of a moving backup (`auth`, `gate`, `vault`, `gists`, `notes`, `links`, `git`,
  `support`) say `import backup {$HERMES_HEARTBEAT} <id>`, and each edge's Caddy `.env` sets `HERMES_HEARTBEAT` to its own heartbeat
  (Atlas 100.113.47.58:8098, Heracles 100.123.110.111:8098; checked: Heracles's Caddy container reaches its own). A visitor reaches the
  serving host's Caddy (the group's target points there), which asks its own heartbeat, which has the report of the run made there. The
  other sites (Hestia's, Prometheus's Mattermost, the services that never move) keep a fixed heartbeat. Prometheus's own Caddy keeps
  `git` on its own heartbeat.

**Failing back.** The home's next run backs its received data up and writes the reports again; Caddy is asked at the home again as soon as
the target points home. Until that run (at most 6 hours), the row shows the last report from before the promotion, from the home. The
serving host's last report stays on its disk and is no longer asked for.

**Restore.** A service's history is in the home's repository, and for the periods its group was promoted, in the serving host's. The
reports (`source`) and the snapshots (`--host`, the paths) say which; `docs/backup.md` gains the rule and the restore commands for a period
spent away.

**Order:** Hermes first (`hermes backup job`, `stays`, `backup_reports`, tests on the placements of the simulator's groups), deployed; then
the job, installed on all four (it changes nothing while every group is home); then Caddy, one site at a time. **Proof:** a drill of
group B, the smallest. While Atlas serves the desk, `support.rootiest.dev/.well-known/rootiest-backup.json` says `"source": "Atlas"` after
a run there, and Heracles's job writes no `support` report; after the failback, Heracles's report again. Then a drill of group A, the
real case, at a time the owner chooses.

**As it ran (2026-10-26 to 27).**
- **Hermes** (#207, deployed 21:36 with rootiest-infra #89, manifest bc10d54ebe60): `paths` on `support`, `stays` on `status`,
  `backup_reports` on Atlas and Heracles. `hermes backup job` printed nothing on all four hosts.
- **The job** (rootiest-hub #112, `install.sh` on all four): each first run had no `move:` line and renewed every report.
- **Caddy** (23:00): each edge's Caddy `.env` gained `HERMES_HEARTBEAT` (its own heartbeat) and was recreated, one node at a time; the
  eight `import backup` lines say `{$HERMES_HEARTBEAT:<home's heartbeat>}` (applied on Atlas with `caddy-edit.sh`, Heracles by `sync.sh`).
  With every group home, each edge answers the reports of what it serves (Atlas: group A's six; Heracles: `support`) and 404 for the rest;
  the status page asks only the edge a site resolves to. `git` is asked on Prometheus's own Caddy (`edge3`); the edges' `git` block is used
  only while group C is served by one of them.
- **Drill of group B** (2026-10-27 UTC; `support.db` e71cd047ef896403 on both hosts before each Allow, no writes during the drill):
  | Time | Step | What happened |
  |---|---|---|
  | 00:25 | `drill start b` on Atlas | Heracles stopped the desk; Atlas took its last copy |
  | 00:28 | promoted (epoch 8) | `backup job`: Atlas `add support ~/docker/hub/data/support`, Heracles `skip support` |
  | 00:29 | a run on each host | Heracles: `report support: not written: its group is served elsewhere`. Atlas: `report support: 0 bytes` (the bug below) |
  | 00:40 | Atlas's run with #113 | `sqlite: 18 copied, 0 as is`; `support.db`'s copy in snapshot 34f133be; `support.rootiest.dev`'s report: `"source": "Atlas"`, 49152 bytes |
  | 00:44 | `drill home b`, failback (epoch 9), `drill end b` | the desk back on Heracles; its run at 00:45 wrote `support` again (`"source": "Heracles"`) |

  Right after the failback Heracles's `backup job` still said `skip support` for a few seconds, until its recorded placement caught up; a run
  in that window leaves one report as it was until the next.
- **Bug found by the drill** (rootiest-hub #113): a moved-in directory under a listed path (the desk under Atlas's `~/docker`) made `find`
  list its database twice; the second `VACUUM INTO` failed on the existing copy and removed it, and the original was already excluded, so the
  snapshot held neither. `sqlite.list` is now unique, with a test of the nested case; the CI image gained `sqlite3`. Installed on all four.

- **Drill of group A** (2026-10-27 UTC; Heracles decides the group; the comparison is the six databases' digests and the five readable file
  trees, Atlas against Heracles):
  | Time | Step | What happened |
  |---|---|---|
  | 17:31 | `drill start a` on Heracles | Atlas stopped group A; Heracles installed each service's last copy from the stopped Atlas. 11 of 11 matched (Memos' database read from a temporary copy: Atlas's is owned by the container's uid, so Hermes cannot open it for reading once Memos has stopped) |
  | 17:34 | Allow, promoted (epoch 14) | `backup job`: Heracles `add` vault, auth, gate, gists, notes, links; Atlas `skip` the six |
  | 17:35 | a wrapped run on each | Heracles: snapshot 8db8afee, 484 files, the six reports; Atlas: `report ...: not written` for the six. Every site's `/.well-known/rootiest-backup.json` said `"source": "Heracles"` |
  | 17:37 | `drill home a`; Allow 17:39 | the failback 17:39 to 17:41 (epoch 15): Heracles stopped, Atlas pulled its data cold |
  | 17:42 | compare, `drill end a` | 9 of 11 the same; Vaultwarden's `devices` and Pocket ID's runtime tables and one new session differ, as Atlas was live again (`francis_host_actor_types` made volatile, rootiest-infra #93) |
  | 17:43 | a wrapped run on each | Atlas wrote the six again (`"source": "Atlas"`, the sizes of before); Heracles back to its 62 files; no `/problems`, the status page ok |

  The reports Heracles wrote are smaller for some services (Opengist 0.5 MB, Kutt 0.15 MB, against 2.7 and 7.1 MB on Atlas): Heracles holds
  only the data Hermes replicates, without the search index, logs and the like that Atlas's own directories keep. What a restore needs is in
  both.

### M5e: one place for what is backed up (M)

The job's `services` file and the manifest's `backups` say the same thing twice (finding 6). Hermes writes the job's `paths`, `excludes` and
`services` from the manifest on each deploy (the host's `backups`, its services' `data`, and M5d's placement), and `install.sh` keeps only the
first-time setup: the `.env`, the image and `restic init`. A drift check reports a job file that differs from what the manifest gives.

**Traced 2026-10-27.** The manifest cannot give the job's files today; most of what they say is only in them:
1. **Excludes are host knowledge.** 25 to 45 lines per host (Immich's thumbnails, LibreChat's checkout, Home Assistant's crash dumps,
   Hermes's `replicas`), none of them in the manifest, and each with a reason in a comment.
2. **Service paths are only partly derivable.** `data` entries exist for the replicated services only; `compose` is the wrong directory for
   CopyParty (its data is `/mnt/copyparty`, its compose a Portainer stack), and `home` (Home Assistant, `/var/lib/homeassistant`) has no
   service. Atlas's `ntfy` and `molly` are two reports of one service in two directories. Only `support` has `paths` (M5d).
3. **Dumps** are named by container in `services` (`/stage/dumps/wakapi-db.sql`); nothing in the manifest names them.
4. **Mounts** are a fourth list, `MOUNTS` in `job.env`, which must cover the paths (Atlas's Caddy volume read-only).
5. **For the moving backups the home's directory is the compose directory** on both hosts (`vault`, `auth`, `gate`, `gists`, `notes`,
   `links`, `git`; no `compose_on` among them), so giving them `paths` changes nothing M5d derives.

So "one place" means the lists move into the manifest, said once, and the job is given them by Hermes.

**The design:**
- **The manifest holds what is backed up.** A host's `backup_job: {paths: [...], excludes: [...]}` (a path may say `ro: true`; the mounts are
  the paths), the excludes moved with their comments. Each `backups` entry gains `paths` (required; relative to the home directory, or
  absolute) and `dumps` (file names under `stage/dumps`). `manifest check`: every backup path lies under a job path, ids are unique, a
  moving backup's paths are the same on the hosts that may serve it.
- **Given per run, not written per deploy.** `run.sh` already asks `hermes backup job` at its start (M5d). With `--files <dir>` it writes
  `paths`, `excludes`, `services` and `mounts` into `stage/job/`, the placement's `add` and `skip` already applied; `backup.sh` and `verify.sh`
  read those. The run keeps the last answer (`stage/job.last/`) and uses it when Hermes does not answer, with a log line; with no answer and
  no last one (a new host before its first run) it fails, which the wrapper shows (M5c). A deploy never touches the job, as the rules ask.
- **No drift check.** Nothing is written by hand any more, so there is nothing to drift; a run on the last answer says so in its log.
- **`job.env` keeps the how and when**: `SOURCE`, `NAME`, `SSH_HOST`, `DIR`, `CRON`, `VERIFY_CRON`, `MEMORY`, `VERIFY_MAX_MB`. `MOUNTS` goes.
- **The code moves to Hermes** (decision 4): `deploy/restic/` with its tests and `install.sh`, which keeps the first-time setup, the image
  and the crontab lines, and is still run by hand for a change of the job's code.

**Order:**
1. Move the code to Hermes unchanged and install it from there; each host's scripts keep their hashes.
2. Hermes: the manifest fields, their checks and `hermes backup job --files`, with tests. Deploy the manifest that holds the lists; today's
   `run.sh` ignores the new output.
3. The job reads `stage/job/`; the `paths`, `excludes`, `services` files and `MOUNTS` are deleted; install on all four.

**Proof:**
- after step 2, on each host, the files `--files` writes equal the job's files today, comments and blank lines aside;
- after step 3, each host's next run shows the same file count and report sizes as the run before it, apart from what changed in between;
- a run by hand with `HERMES_BIN` pointing nowhere uses the last answer and says so.

**As it ran (2026-10-27).**
- **Step 1, the move** (hermes #214, rootiest-hub #117): `deploy/restic`, its tests (`tests/restic`, in `run-tests.sh`, shellchecked at
  warning level) and `docs/backup.md` moved here; the CI image gained `sqlite3`. `install.sh` from here on all four: the hash of each host's
  scripts and job files was the same before and after.
- **Step 2, the lists in the manifest** (hermes #215, rootiest-infra #92, deployed signed with Hermes a7c1a8f; the first signing attempt
  failed at the key's touch and deployed nothing): `backup_job` on the four hosts, `paths` on every backup, `dumps` on five. Before the
  deploy, the files rendered from the manifest equalled each host's, comments and spacing aside (16 of 16); after it, `hermes backup job
  --files` on each host gave the same.
- **Step 3, the job reads them** (hermes #216): `install.sh` on all four set the hand-written lists aside (`<file>.bak-<time>`). A wrapped run
  on each then wrote `stage/job` from Hermes and backed up the same as the run before:
  | Host | Files before | Files after | Reports |
  |---|---|---|---|
  | Atlas | 7,108 | 7,108 | the same, but for Joplin's and Wakapi's growth |
  | Heracles | 61 | 61 | the same, but for the status history's growth |
  | Prometheus | 7,748 | 7,747 | the same, within a few KB |
  | Hestia | 42,875 | 42,875 | the same, but for Home Assistant's growth |
- **The fallback:** on Heracles, a run with `HERMES_BIN` pointing nowhere logged `the run uses the job files of 2026-10-27T16:27:02+00:00`
  and backed up 61 files. Its log line says `did not answer ()` when the binary is missing (nothing on stderr); worth naming the missing
  binary next time the job changes.
- **Changed from the design while building:** the files are written without the placement; `run.sh` still adds and skips from the same
  answer's `add` and `skip` lines, as M5d proved in its drill. A backup's paths may hold job paths as well as lie under them (Hestia's `home`
  is `/var/lib/homeassistant`, the job backs up five folders of it). A moving backup whose service keeps a different directory on one of its
  group's hosts (`compose_on`) is refused, since its paths are used on every host of the group.

### M5f: `hermes icons deploy` (L)

Today Hermes tracks 98 icon targets and says which are stale (M2e). Deploying stays manual. `hermes icons deploy <service>` does one service's
targets the way `deployments.md` describes, backs up each file it replaces, writes the record, and verifies:

| Kind | Targets | Adapter |
|---|---|---|
| a file on a host (`verify: file`) | 43, for Caddy (PWA, pages, nvim, qmk), Dockge, Opengist, Portainer, Vaultwarden | copy the source file (an SVG, or a raster from `raster/`) to the path; Vaultwarden's two logos wrap the SVG in a 290×60 box first |
| a file in a container (`verify: container`) | 3, Kutt's `custom/images` | `docker cp`, or the bind mount where there is one |
| a Pocket ID client logo or app image (`verify: url`) | 37: the app tiles and Pocket ID's own images | the API calls `rid.sh client-logo` and `app-image` make, with Pocket ID's admin key |
| embedded in an image (`verify: url`) | 15, the hub's | none: a hub release. Verify only |

Each adapter is tested against a fake file system or a fake API. Nothing runs on an icons commit; the owner runs the command. The CI step
(stage 3: check on each icons commit and open an issue) is a later decision, as design.md leaves it.

**Traced 2026-10-27.** Smaller than the table above:
1. **All 98 targets are on Atlas, all current, all read back** (`hermes icons status` there): 43 files, 3 in Kutt's container, 37 Pocket ID
   URLs, 15 of the hub's. None is a `record` target, so a deploy needs no record: the next judgement compares the deployed bytes with
   upstream, as it does today. What a deploy must keep is a backup of what it replaced.
2. **Kutt's `custom/` is a bind mount** (`~/docker/kutt/data/custom`, the owner's), so its three targets are files on the host, found through
   the container's mounts; no `docker cp`.
3. **A Pocket ID target's URL is the upload's URL:** a client's logo is read at `/api/oidc/clients/<id>/logo?light=` and set with a POST
   there; the app images are read and set (PUT) at `/api/application-images/<kind>`. The adapter needs no new field, only the admin key,
   which stays on the workstation (decision 5) as `ROOTIEST_ID_API_KEY`, the variable `rid.sh` reads.
4. **Renders are not targets.** Vaultwarden's two 290×60 logos and Kutt's `favicon-196x196.png` and `logo.png` are made from the icon, not
   copied, so they are neither tracked nor deployed; they stay by hand (`deployments.md`).
5. **Group A's files move.** Opengist's and Kutt's are in their services' data, which Heracles serves while group A is promoted; a file
   written on Atlas then would be replaced by the failback. The Caddy files are Atlas's always (Heracles mirrors them every 5 minutes).

**The design:**
- **`hermes icons deploy <service> [--target <source>] [--apply] [--force]`.** Without `--apply` it prints the plan: each target, its state,
  and what it would do. With it, each stale target (or, with `--force`, each one) is:
  1. fetched from `https://pages.rootiest.fyi/icons/<source>`, and its hash checked against upstream (the hourly cache, or a fresh fetch);
  2. backed up: the deployed bytes, read the way `verify` reads them, into a folder per run;
  3. replaced by its adapter;
  4. read back, and compared with upstream. A mismatch fails the run and names the backup.
- **Adapters, by `verify`:**
  - `file`: written through a temporary file renamed over the old one, keeping its mode. Run on the target's host.
  - `container`: the container path is mapped to its bind mount's host path, then as a file. No bind mount: refused (none today).
  - `url` on Pocket ID's API: the upload above, from wherever `ROOTIEST_ID_API_KEY` is set (the workstation). Without the key: refused.
  - any other `url` (the hub's): verify only; the plan says it is a hub release (rootiest-hub `docs/deploy.md`).
- **Where it runs.** File and container targets only on their host (Hermes there reads and writes as the owner, like the check); a target of
  a group served away from its host is refused until the failback. Pocket ID targets from the workstation, with `--manifest` pointing at a
  rootiest-infra checkout.
- **Backups and the record.** On a host: `~/.local/share/hermes/icon-backups/<time>-<service>/`, inside what the restic job backs up. On the
  workstation: `--backup-dir`, default `~/projects/rootiest-icons/backup/`, the folder `deployments.md` names. Each run's folder holds the
  old files at their paths and `deploy.json`: per target its source, where, the old and new SHA-256, and the upstream commit. That is the
  deployment record; no state is kept elsewhere.
- **Not in M5f:** the renders (point 4), a restore command (a backup is copied back by hand, or uploaded again with `rid.sh`), and the CI
  stage.

**Order:** the file and container adapters, tested on a temporary directory; the Pocket ID adapter, tested against a fake API; one PR.
`deployments.md` in rootiest-icons then points at the command. **Proof:** a dry run of every service shows nothing to do (all current); one
`--force` deploy per adapter of an unchanged icon (a Caddy file, a Kutt file, one client's light logo) makes a backup, writes the same bytes
and reads them back; a test deploys a changed icon into a temporary tree and a fake Pocket ID.

**As it ran (2026-10-27).**
- **Built** in #219: `hermes icons deploy` (`internal/icons/deploy.go`), `dockeract`'s `BindSource`, tests on a temporary tree, a fake Docker
  and a fake Pocket ID over TLS, and `docs/icons.md`'s "Deploying". Two points settled while building: a file whose folder is not there is
  refused (more likely a wrong path than a new folder), and the group check uses the service's membership, so a service adopted by its home's
  group (no `failover:` of its own) is held too.
- **Dry runs on Atlas**, before the deploy: Caddy's 23, Vaultwarden's 8, Dockge's 5, Portainer's 5 and Opengist's 2 files and Kutt's 3 through
  its bind mount all `current`; Pocket ID's 37 refused there (no key); the hub's 15 refused as a release.
- **Deployed** with Hermes 090ea14. **Proof:** one `--apply --force` of an unchanged icon per adapter, each backed up, written and read back:
  | Adapter | Target | Ran on | Record |
  |---|---|---|---|
  | file | `docker/caddy/pages/favicon.svg` (`color/rootiest-pages.svg`) | Atlas | `icon-backups/20261027T171809Z-caddy` |
  | bind | `kutt:/kutt/custom/images/favicon.ico` | Atlas | `icon-backups/20261027T171809Z-kutt` |
  | pocket-id | Rootiest Notes' light logo | the workstation, by the owner | `rootiest-icons/backup/20261027T171835Z-pocket-id` |

  Each `deploy.json` has the old and new SHA-256 (equal, as forced), the upstream commit and `ok`; the files kept their mode; afterwards
  `hermes icons status` on Atlas read 98 targets, 98 current, no findings.
- **rootiest-icons** `docs/deployments.md` points at the command (rootiest-icons #29).

## Not in M5

- A second copy of the repositories somewhere other than B2 (`restic copy` elsewhere), which `docs/backup.md` names as the answer to a stolen
  key. It is worth doing, and is a decision on its own.
- Restoring automatically. A restore stays a person's command, with the steps in `docs/backup.md`.
- Backups of Iolaus and Zephyrus: neither holds data worth backing up today.

## Decisions (the owner, 2026-10-26)

1. **Order: M5a, M5d, M5b, M5c, M5e; M5f last or alongside.** M5a gains a restore by hand on each host: nothing has proved the backups
   can be read, a risk to every host all the time, and an hour answers it. M5d next, since a real failover is the one case where data is
   lost; it asks Hermes for its paths, so it does not wait for M5c.
2. **A failed-over group's backups go into the serving host's own repository.** Each B2 key reaches only its own host's folder, and with no
   second copy that is the only thing keeping one compromised host from deleting every backup. The price, a service's history split
   between two repositories during a failover, is covered by the reports and the snapshots' `--host`.
3. **Restore check: `--read-data-subset=<n>/52` weekly, rotating with the week, and the per-service SQLite restore.** Cost is not the limit
   (B2 does not charge for downloads up to three times what is stored), time is: a full read of Hestia's 40 GB over its home connection
   takes hours. The database restore matters more than the check: it proves the password, the repository and the data together.
4. **The job code stays in rootiest-hub until M5e, then moves to Hermes** (`deploy/restic/`). The hub does not use it; moving it now
   changes nothing and costs a reinstall, and once Hermes writes the job's files it belongs next to that code, its tests and its deploy.
5. **Pocket ID's admin key stays on the workstation.** It controls the identity provider behind every login. The Pocket ID adapter runs from
   the workstation as `rid.sh` does; the file and container adapters run on the hosts and need no secret. Revisit only for icon deploys
   from CI.
