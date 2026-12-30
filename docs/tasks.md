# Maintenance tasks

What Hermes does on a schedule on one host, how to look at it and how to stop it. The plan and the rules behind it are in [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md); the settings are the host's
`maintenance` block in the [manifest](manifest.md#maintenance). This page grows with each piece of M2a and M2b.

## State

Each host keeps its own history in one SQLite file, `~/.local/share/hermes/state.db` (mode 0600, in Hermes's data directory, which also holds the releases and is created by the deploy). It is history, not configuration: the manifest stays the

**The state watchdog.** Once a minute the daemon looks at its own open files (`/proc/self/fd`) for `state.db`, `-wal`, `-shm` or `-journal` that are open but deleted. A daemon in that state keeps working, but what it writes (plans, events, notifications, the decider's saved state) goes to a file nobody else can read and that is gone when it exits, with no error anywhere; it happened on Heracles on 2026-10-23, in the middle of a failback, from a cause that was not found. On finding one the daemon logs it, sends a critical notice, and ends with an error: its deferred closes write the database back, and the unit's `Restart=always` starts it again on the file that is on disk. A plan that was open resumes, as after any restart. `hermes failover status` and the other commands read the file, so they would have shown the frozen state; do not use the `sqlite3` tool on a running host's `state.db`.
source of intent, and the file can be deleted without losing a decision (the next run recreates it). It holds:

- `task_runs`: one row per run of a task: task, the mode it actually ran in, whether it applied anything, start and finish, status (`ok`, `failed`, `timeout`, `panic`, `interrupted`), a summary, the
  error if any, how many objects its plan held and how many bytes, and whether a person started it by hand.
- `task_items`: the objects of each run's plan (kind, id, the reason it was chosen, bytes) and what happened to each: `planned` (a dry-run), `done`, `failed` or `skipped` (dropped when re-checked just before applying).
  This is the audit trail of every removal.

Runs older than 90 days are deleted; the replica runs (every few minutes for each standby copy) after 14 days, once a day, and the file is compacted when most of it is free space. The daemon and `hermes tasks` open the same file at the same time (WAL mode, a five second busy timeout). A database written by a newer Hermes is refused
rather than touched, so rolling back to an older release never damages it. The schema changes only by appended, numbered migrations.

Today the file holds only task history, which is rebuilt by running the tasks, so it is **not** in the restic jobs. It joins them before M2e stores the icon deployment records, the one part that cannot be rebuilt (the restic job copies any live `*.db` under its paths with `VACUUM INTO`, so a WAL database is safe to include; issue #35).

## How a task runs

A task only **plans** (builds the list of objects it would change, changing nothing) and, when allowed, **applies** that plan, re-checking each object just before acting on it. The runner
(`internal/tasks`) decides whether it may, and enforces the rules of [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md):

- **Mode**, per task and host (manifest): `off` never runs; `dry-run` (the default) plans and records; `on` plans, then applies.
- **Kill switch:** while the file `~/.config/hermes/tasks.off` exists, every task that is `on` behaves as `dry-run`, immediately (the file is checked at each run; no restart, no deploy), and `--apply` by hand is refused. Remove the file to go back.
  `touch ~/.config/hermes/tasks.off` is the emergency stop.
- **Not a maintenance window.** The kill switch stops tasks from *acting*; a [maintenance window](maintenance.md) (`hermes maintenance on 30m`) holds *notifications* and stops nothing. Planned work
  on a host usually wants the second, and the emergency stop the first.
- **Bounds:** a plan with more than `max_objects` objects (default 200) or more than `max_gb` (default 20 GB) is **refused**, not trimmed: the run fails, the plan is still recorded so it can be read, and nothing is applied.
  A person can allow it by hand with `--large`; the scheduler never can.
- **Timeout** (default 10 minutes): a run that exceeds it is recorded as `timeout`. A task that ignores its context cannot be killed and keeps its slot until it returns; it is not started again meanwhile.
- **Stopping** (a restart, a deploy; hermes #366): a run Hermes's own stop cuts short is recorded as `interrupted`, with the stage it was in: `interrupted: hermes was stopped while the run was planning; nothing was changed`, or while applying, with how many objects it did not reach. It is not a failure: it is not on `/problems` and the weekly digest does not list it, and the next scheduled run takes what it did not reach. A task that must not be cut off between its steps (the update task) is not abandoned: Hermes asks it to stop before its next step and waits for the step in progress, up to the task's grace (15 minutes for the update task), before it exits. A step still going after the grace is recorded as `failed` (`... did not end within 15m0s: what it did is not known ...`) and stays on `/problems` until a run succeeds.
- **Isolation:** a task that panics is recorded as `panic` (the stack goes to the journal) and nothing else is affected: the other tasks, the catalog and the heartbeat pages keep going.
- **One run at a time:** the scheduler runs tasks one after another, and a lock file in the state directory keeps a hand-started run and the scheduler from overlapping. The loser is told it is busy (a scheduled task tries again a minute later).
- **Record:** every run (including refused, failed, timed-out and dry runs) and every object of its plan with what happened to it goes into the [state database](#state).

## The scheduler

Tasks are due on their `schedule`, in UTC unless the schedule names a zone after its time (`mon 10:00 America/New_York`: 10:00 there, winter and summer; the zones are built into the binary). On the night the clocks go forward a time in the skipped hour runs an hour later (02:30 becomes 03:30); on the night they go back a time in the repeated hour runs once. An `every` task counts from its last recorded run, so a deploy does not reset the clock; one that has never run, or is overdue after a long downtime, first runs a minute after Hermes
starts. A `daily` or weekday slot that passed while Hermes was down is **skipped**, not caught up (a `task-stale` check for that arrives with M2d). Runs older than 90 days are deleted once a day.

## `selftest`

The only task so far. It plans nothing and applies nothing. It runs on a schedule on every host so that, before any task that changes something is allowed to, there is proof that the scheduler fires, the state database records, and the kill switch works.

## Looking at tasks and running one by hand

```
hermes tasks list                       # mode, what each runs as now (the kill switch shows), schedule, last run
hermes tasks plan <task>                # what it would do now; changes nothing, records nothing, works even for a task that is off
hermes tasks run <task> [--apply] [--large]
hermes tasks history [task] [-n 20]     # recent runs, newest first; "(by hand)" marks the ones a person started
hermes tasks show <run>                 # one run with every object of its plan and what happened to each
```

`hermes task` is the same command.

`run` without `--apply` is a **recorded dry-run**, even for a task that is `on`. `--apply` applies the plan (it is how the first real run of a task is made, by hand, after reading its plan) and is refused while the kill switch file
exists, or when the task is `off`. Flags can go on either side of the task name. `--large` allows a plan beyond the bounds. All of them take `--manifest`, `--host` and `--state` (defaults: the deployed manifest, the host found from the tailnet
address, `~/.local/share/hermes/state.db`). The same data is served at `GET /v1/tasks` ([api.md](api.md)); the daemon logs each task's mode and schedule at start and every run's summary to the journal (`journalctl --user -u hermes`).

A host whose manifest has no `maintenance` block has no tasks and no state database. If the state database cannot be opened the daemon logs that tasks are off and carries on: the heartbeat pages and the catalog never depend on it.

## Docker access

The tasks that remove things talk to the Docker Engine through `internal/dockeract`, a small client kept apart from the read-only one the catalog uses, so a read path cannot mutate. It lists images, containers
(with the named volumes each mounts), volumes and the build cache, and removes an image reference, a container, a volume, or unused build cache. Rules it enforces by construction:

- **No `force`.** Every removal is sent with `force=0` (containers also `v=0`, so their volumes are never taken along). If something is in use Docker answers 409, which the client returns as `ErrInUse`; a task records that object as `skipped`, not as a failure. That refusal is the last line of defense behind the task's own checks.
- **Names are validated** (letters, digits and `._/:@+-`) before a request is built, so a crafted name cannot change the request path.
- The real Engine is checked, not only canned replies: `HERMES_DOCKER_SMOKE=1 go test -run RealEngine ./internal/dockeract` lists a live Engine (read only) and checks the shapes.

## `prune`

Replaces `ci-prune.sh`, the image and cache part of `maintain.sh` and Iolaus's `docker image prune -af`. Its settings are in the [manifest](manifest.md#prune). A plan can contain **only** these five kinds of object:

1. **Per-commit CI tags**: tags of a repository that matches `ci_image_tags`, other than `:latest`. If every tag of an image is planned and no container uses it the image goes and its size is freed; if the image has another tag it stays and this is an *untag only* (size 0, said in the reason); if a container uses it, one tag is kept, because Docker refuses to remove the last tag of an image in use.
2. **Untagged images nothing uses** (`dangling_images`): no tags and no container, running or stopped. "Untagged" is Docker's own meaning (what `docker images -f dangling=true` lists and `docker image prune` removes): an image that has lost its tag but still carries a digest (`fish-ci@sha256:...`) is dangling, and the plan's reason says so. One that a compose file or `version_lock` pins by that digest is kept (the note counts them).
3. **Unused build cache** not used for `build_cache_older_than` (a record that was never used counts as old), **and removable**: BuildKit never removes a record while a record that builds on it stays, so an old record that a newer one builds on is not planned (the note counts them; it is planned once the newer ones age out). It is removed with one `builder prune` call for the whole set; a record that was used again meanwhile is reported as `skipped`.
4. **Superseded tags** (`superseded_older_than`, off unless set): old releases of what this host runs. A tagged image is planned only when no container uses it, all its tags belong to one repository, a container on this host (running or stopped: a standby counts) runs an image of that repository **built later**, it was built longer ago than `superseded_older_than`, and none of its tags is on the never-remove list. The `superseded_keep` newest such images of each repository stay as rollback points (default 1). Every tag of a planned image is planned, so the image goes. The repository of an image that has lost its tag comes from how its container was started (`binwiederhier/ntfy:v2.37.2@sha256:...`). A repository **no container runs** is never named, however old its images, so helper images (`restic-backup`, `eclipse-mosquitto`, a retired runner's) are safe under this rule without a `tooling_images` entry; an image newer than the one that runs (pulled ahead of an upgrade) stays too. Build time is Docker's `Created`, the image's build date, not when it was pulled; an image whose build time is unknown is kept. On Heracles on 2026-11-22 this rule would have named about 3 GB of old releases and rollback tags that the other three left alone, and that kept the disk near the `disk-guard` mark.
5. **Orphaned images** (`orphaned_older_than`, off unless set): pulled images of what this host no longer runs. A tagged image is planned only when no container uses it, it carries a **registry digest** (it was pulled, or pushed, so `docker pull` brings it back), no container on this host (running or stopped: a standby counts) runs an image of the repository of **any** of its tags, no tag is of a repository that matches `ci_image_tags` (those are the first kind's, and a CI job pulls `:latest` by name), it was built longer ago than `orphaned_older_than`, and none of its tags is on the never-remove list. Every tag of a planned image is planned, so the image goes; an image with one protected tag is left alone whole. An image **built on this host and never pushed** (`restic-backup`, any helper a script starts with `docker run`) has no digest and is never named, because getting it back needs a rebuild. A pulled image that a script runs by name (`eclipse-mosquitto:2.0` for `livesync-check.sh`, a CI job's `runner-images`) must be in `tooling_images`, or the next run of that script pulls it again, which fails when the registry is unreachable: read `hermes tasks plan prune` on the host before turning the kind on. On Atlas on 2026-11-23 the leftovers of this kind and the superseded kind (with neither on) took the disk past 90% (hermes #296).

There is no "everything unused" setting, so `prune -a` cannot be reproduced by accident: images that are built on the host and have no running container (the restic helper, and before them the standby and failback helpers) are safe because no rule above can name them. The fourth names only repositories a container runs, and the fifth only pulled images. **A person running `docker image prune -a` by hand is not protected**: on 2026-10-17 that removed `standby-sqlite`, `restic-backup`, `eclipse-mosquitto` and `alpine` from Heracles, and `snapshot-rev` failed (exit 125) until the first was rebuilt. Rebuild or pull them as the host's `hosts.md` lists; prefer `hermes tasks plan prune` and `builder prune` to a blanket prune. The plan's note says what it frees, in all and per kind (`frees 3.1 GB: superseded 1.2 GB, orphaned 1.9 GB`), so `hermes tasks plan prune` answers what would free space on a host.

### The never-remove list

A second guard behind that. It is **derived**, not typed: `tooling_images` (a repository protects every tag, `repository:tag` one), every image named by a compose file of a service that is on this host (home, fallback or live: the pre-pulled standby images), every `version_lock` image,
the `:hermes-prev` tag of every repository (the image `hermes update` keeps for a rollback), and every image a container uses. Compose and `version_lock` entries protect **that tag only** (no tag means `:latest`; a reference by digest protects the untagged image with that digest), so a compose file that runs `x-ci:1.2` does not make every other tag of `x-ci` untouchable. An image that a compose file names with a variable (`${TAG}`) cannot be resolved; the plan's note says how many.

If a plan would contain anything the list protects (a `ci_image_tags` pattern that also matches a tooling image, say) the **whole run stops with an error naming the image and nothing is removed**. It does not skip it: a bad setting that put a helper image in a plan is something to know about. `hermes tasks plan prune` shows it.

### Applying

Each removal re-checks first: an image that gained a container, a tag that is already gone and a cache record used again are `skipped`; Docker's own refusal (409) is `skipped`; anything else is `failed` and fails the run. Every object and its outcome are in the state database (`hermes tasks show`).

## `ci-volumes`

Replaces the stale CI volume sweep in `ci-prune.sh` and `maintain.sh`, and `maintain.sh`'s container and anonymous volume prune (the settings are in the [manifest](manifest.md#ci-volumes)). A failed CI job leaves its `GITEA-ACTIONS-TASK-*` volume behind, because the runner removes it only after a successful one. A plan can contain only:

- **Volumes named `GITEA-ACTIONS-TASK-*`** that no container (running or stopped) references and that are older than `volumes_older_than` (default 6 hours: a CI job older than that is not running). A volume whose creation time is unknown is left alone.
- **Stopped containers named `GITEA-ACTIONS-*`**, older than `containers_older_than`, if that is set. Only exited, created or dead ones, never a running one, and never one with another name: `maintain.sh`'s `docker container prune` removed every stopped container, including a standby copy, which is stopped by design. This narrows it on purpose.
- **Anonymous volumes** (a 64-character hex name) that no container references and that are older than `anonymous_volumes_older_than`, if that is set. Named volumes (`act-toolcache`, application data) are never touched.
- **Networks named `GITEA-ACTIONS-*`** that nothing is on and that are older than `networks_older_than`, if that is set. A failed or cancelled job leaves its `...-test-network` behind, and each one holds a whole `/16` of Docker's address pool: on 2026-10-22 Heracles had ten of them, 11 days old, holding every `172.20`-`172.29` block, and with its other networks had used all fifteen `172.x` blocks (a new network then falls back to the `192.168` pool, and when that is gone every new network fails: a CI job, or a promotion's compose project). "Nothing is on it" means no container has an endpoint on it now **and** no container in any state is configured on it, except a stopped job container that this same plan removes (so the container and its network go in one run, the container first). Never `bridge`, `host`, `none`, a compose project's network or any name without the prefix; a network whose creation time is unknown is left alone.

The last three rules are off unless set: Heracles's script did the first two, Atlas's neither, and only Heracles's runner leaks networks, so the difference is data in the manifest. Docker does not report the size of a volume or a stopped container cheaply, so these plans show 0 bytes; the bound on a run is the number of objects (200 by default).
Applying re-checks first: a volume a container references now, a container that is running again, or a network a container is on now (looked at again after the containers before it were removed) is `skipped`. As with every removal, there is no force, and Docker's refusal is the last guard.

## `disk-guard`

Replaces the guard half of `maintain.sh` (which stopped the runner under 6 GB and never started it again). Settings are in the [manifest](manifest.md#disk-guard); the sensible schedule is `every 1m`.

**What it measures.** Free space on the filesystem Docker keeps its data on, asked from the Engine (`DockerRootDir`), not `/`: they are different filesystems on some hosts, and the data directory is the one that fills. `path` overrides it.

**What it does.**
- **Under `low`:** its plan stops the containers of the services in `stop`, found by their Compose working directory (as the catalog maps containers to services). If the `prune` task is `on` (and the kill switch is off) it first runs the prune plan, within prune's own bounds, since freeing space may make stopping unnecessary; if that brings free space back over `low`, nothing is stopped and the run says so. Otherwise the containers are stopped (30 s to exit) and **remembered in the state database**, so a restart neither forgets nor starts what a person stopped.
- **Back over `low`:** nothing happens. A runner it stopped **stays stopped** (manual resume, the default) until a person starts it. Between `low` and `resume` nothing happens either, with or without `auto_resume`: the gap is the hysteresis that stops it flapping.
- **`auto_resume: true`:** once free space reaches `resume` it starts what it stopped, except a service that is `paused_when_promoted` while the host's promoted marker exists (it is meant to be stopped then).
- **If a person starts the stopped containers** (or removes them) the guard notices on its next run and forgets; it never stops or starts them again by itself unless the disk falls again.

**What the status page sees.** One line in `/problems`, computed on every request and shown even when the scan is stale or Docker is not answering (a full disk matters most then): `task disk-guard low: 5.0 GB free on /var/lib/docker (under 6.0 GB); stopped since 03:12 UTC: act-runner-runner-1; start them when you are ready`. The hub turns it into a row and an ntfy push like any other line. The *low* part appears whenever the disk is low, **also in dry-run and under the kill switch**, since it is a fact about the disk; the *stopped* part appears for as long as the guard's record exists. A guard that cannot read free space says so (`task disk-guard cannot read free space: ...`) and its run fails.

**Modes.** `dry-run` plans and reports the low-disk line but stops nothing; `on` acts; the kill switch turns `on` into `dry-run` at once.

**Where the line comes from.** `probe.Server.Extra` takes lines from every task that implements `Problemer`; M2d uses the same hook for failed and stale tasks.

## `digest`

The weekly fleet digest, on the witness only ([digest.md](digest.md)). Its plan asks every host for its week and is the digest, a line per item; a dry run sends nothing. Unlike other
calendar tasks, a slot missed while Hermes was down is caught up at the next start. While it is `on` somewhere, the `update` task sends only rollbacks and failures at once.

## `icon-digest`

The weekly push for icons that need attention ([icons.md](icons.md#the-weekly-digest)); the witness only. Its plan is the findings that would go in the message (one item each: the host, service and finding code, and the finding's text), its "apply" is one ntfy message, and a **dry-run records the plan and sends nothing**, so the first weeks can be read with `hermes tasks history icon-digest` and `hermes tasks show`. With nothing to report it sends nothing and the run says `every icon is current`. A message that cannot be sent (the env file is missing, ntfy refuses) fails the run, leaves the items `planned`, and shows as `task icon-digest failed ...` in `/problems` until a run succeeds. A host that could not be asked is named in the message, since its findings may be missing; that alone is never worth a push.

## `update`

The scheduled update ([rollout/failover.md](rollout/failover.md), "The scheduled update", hermes #278). Its **plan** is `hermes update --dry-run all` on the host: one item per service it would update (its own services, and the services of the groups it is the home of), with the version it takes (`26.11.0 -> 26.11.2 (group a)`). An update that was interrupted is an item too (`carries on the interrupted update: ...`), so the run applies and carries it on even when nothing else has an update; Hermes itself does so when it starts ([rollout/failover.md](rollout/failover.md), "Updating the home"). A candidate a check holds (`PAIRED`, `NOHEALTH`, `BUSY`, `NOFOLLOW`, `REJECTED`, ...) is not an item; the run's note counts it. A live pair ([rollout/failover.md](rollout/failover.md), "Updating a live pair") is planned and applied only on its lead, the replica's source, as one item per image with its order (`ntfy: v2.37.2 -> v2.38.2 (pair: atlas, then heracles)`), every copy together; on the other copies' hosts the copy is `PAIR`, which is neither an item nor held, so the pair is reported once. Its **apply** is `hermes update all`: one service at a time, with the same checks, archive, maintenance window, health judgement, automatic rollback and standby follow as by hand. Like the command, the run goes on after a service that was rolled back, passes over one whose last update failed (until `hermes update resolve` releases it), and stops at a new failure that needs a person: the services after it are `skipped`, "not reached". A version that was rolled back is held (`REJECTED`) until the registry offers another image or a person names the service. A rolled-back or failed service fails the run, so it shows in `/problems` until a run succeeds; one that needs a person has a line of its own there until it is released. A service's update is not stopped by the task's timeout (default **2h** for this task): one stopped between its steps could not be undone. A run that outlives the timeout is recorded as a timeout and carries on. Nor is it stopped by Hermes stopping: a restart or a deploy during the run lets the service in progress finish (or roll back), up to 15 minutes, inside the unit's `TimeoutStopSec=20min`, and the services after it are `skipped` with `not reached: hermes was stopped before <service>; the next run takes it`. Such a run is recorded as `interrupted`. A service still going after the 15 minutes has its update carried on after the start, from its pending record, as after a crash.

After every **scheduled** run, dry or not, it sends **one digest** through the host's notification engine (`<host>/update`): what it updated (`notice`), what was rolled back or failed (`warn`), and, said **once each** until they change, what a dry run would update, what a check holds, the services with data an update keeps no copy of ([manifest.md](manifest.md#updates), `no_archive`), and the newer versions outside the range with their release notes (`info`). A **security advisory that covers a version that runs** is said as a `warn` in the first run that sees it, once per service and advisory, also with the weekly digest on, which repeats it until it is dealt with. One that the run's own update fixes is not said. Services whose advisories could not be read are listed (`info`). A run with nothing new to say sends nothing. What was said is kept in `state.db`, and a digest that could not be sent is logged and said again next time. A run by hand (`hermes tasks run update [--apply]`) sends no digest. The kill switch makes an `on` run a dry run: its digest then says what it would update.

The task's last run is also the `update-available` info finding, one per service it would update or did not (it replaces the homes' daily report-only check). Use `dry-run` first: the digest says what `on` would do.

## `provider-notices`

Reads the hosting providers' maintenance feeds and emails and tells the owner once of each notice that can touch one of the servers, and again when it changes or ends. It has a page of its own: [provider-notices.md](provider-notices.md).

## `ha-repairs`

Keeps Home Assistant's Repairs list free of the notices Supervisor raises again after every restart on a host it does not support: MA is a Supervised install on Debian 13, and Supervisor brings back `hassio/unsupported_system_os` and `hassio/unsupported_system_software` each time it starts, even after they were ignored. Settings are in the [manifest](manifest.md#ha-repairs).

**What it does.** Each run signs in to Home Assistant's WebSocket API (`/api/websocket`) with the long-lived token in `token_file`, asks for the Repairs list (`repairs/list_issues`), and ignores (`repairs/ignore_issue`, `ignore: true`) every issue that is **active, not ignored yet, and named in `ignore`**. Its plan is those issues, one item each (`hassio/unsupported_system_os`). Nothing else in Repairs is touched: an issue that is not listed, already ignored or no longer active is left as it is, and the list in the manifest accepts only `hassio/unsupported_system_*` names, without wildcards. Applying lists the issues again first; one that was ignored or went away in between is `skipped`.

**The trigger is the schedule.** There is no event from Supervisor to wait for, so the task looks every few minutes (`every 5m` is the sensible schedule): a notice raised by a restart is ignored again within one interval.

**When it fails.** Home Assistant not answering (down, restarting, or still starting, so the Repairs commands are not loaded yet) is a note on the run, not a failure: the next run catches up. A token Home Assistant refuses, a token file that is missing, open to others (not `0600`) or not one line, and an ignore Home Assistant refuses fail the run, which shows as `task ha-repairs failed ...` in `/problems` until a run succeeds.

**Setting it up.** In Home Assistant, as an administrator, create a long-lived access token (the user's profile, Security). Put it alone on one line in `~/.config/hermes/ha-token` on the host (or the `token_file` you set) and `chmod 600` it. Start in `dry-run`: `hermes tasks history ha-repairs` and `hermes tasks show` then say which issues it would ignore. When that is right, set `mode: on`.

## Cron jobs

The jobs that stay bash (the standby copies, the restic runs, Caddy's sync, ...) can be seen without changing their scripts. The status page then says when one fails or stops running, which no script can do for itself (a cron line lost in an edit, cron not started after a reboot). A job is declared under the host's `jobs` in the [manifest](manifest.md#jobs) with a `max_age` (or a `schedule` and `grace`, below), and is seen in one of two ways:

- **Wrapped (preferred).** The crontab line gets `~/.local/share/hermes/hermes-job <name> --` in front of the command:
  `*/5 * * * * $HOME/.local/share/hermes/hermes-job caddy-sync -- $HOME/docker/caddy/sync.sh >/dev/null 2>&1`.
  `hermes-job` is a small shell script that deploy installs **next to the releases** (so it survives every release). It runs `hermes job run`, which runs the command **unchanged** (input, output and exit code pass through; a signal sent to the wrapper goes to the command; a command that is not found exits 127 as in a shell) and records when it started and finished and how it exited in `state.db`. **If Hermes is missing or too old to know `job`, the script runs the command plainly**, and if the recording itself fails (no database, a read-only disk) the command has already run and exits with its own code, with a warning on stderr: the wrapper can never make a job fail that would have succeeded.
- **By artifact.** A job that leaves a trustworthy trace (the restic report files) names it and needs no wrapper: it has succeeded if the file was modified within `max_age`.

`hermes job list` shows what has been seen (last run, exit code, last success, count).

**Pauses.** A wrapped job can be paused while something else has its data (a failback moving it, [rollout/failover.md](rollout/failover.md) M4d): `hermes job run` then does
not run the command, says so on stderr and exits 0. A pause is a file in `~/.local/share/hermes/paused-jobs/<name>` holding the time it ends, so a
pause nobody lifts ends by itself; one that cannot be read pauses nothing.

**What the status page sees.** For each watched job, at most one line in `/problems`, computed on every request and shown in every state (also with a stale scan or Docker down), which the hub turns into a row and an ntfy push like any other:

| Line | When |
|---|---|
| `task caddy-sync failed (exit 3, 2026-10-17 04:35 UTC): last ok 3 d ago` | its last run exited non-zero (until a run exits 0) |
| `task caddy-sync stale: last ok 3 d ago, expected within 15m` | no success within `max_age` |
| `task caddy-sync stale: not seen to run since Hermes began watching it 3 h ago (expected within 15m)` | listed, never seen to run, and Hermes has been watching for longer than `max_age`. For `max_age` after listing it is `waiting` (in `/v1/tasks`, no line), so a job that is listed before its crontab line is changed does not alarm |
| `task restic stale: /home/rootiest/docker/restic/stage/reports/git.json last written 30 h ago, expected within 7h` | an artifact job whose file is too old, or `... is not there` |

**Scheduled jobs.** A job that cannot run at a fixed time (the workstation's weekly copy of the backups, [backup.md](backup.md#the-second-copy): a laptop that is
off or asleep runs it when it is back) has a `schedule` and a `grace` instead of a `max_age`. It is due at the first scheduled time after its last success (or after
Hermes began watching it), so a run that comes late does not move the next due time. Until then it is `ok` (`waiting` if it never ran); from the due time it is
`pending` for `grace`, with a line in the heartbeat's `/notices` and none in `/problems`: the status page shows it as a neutral row and sends nothing. After the grace it
is stale like any other job:

| Line | When |
|---|---|
| `task restic-copy pending: due 2026-11-29 03:00 UTC, stale after 2026-12-01 03:00 UTC` (in `/notices`) | due, within its grace |
| `task restic-copy stale: last ok 8 d ago, due 2026-11-29 03:00 UTC, not done within its 48h grace` | the grace is over |

A failed run is a problem at once, as for any job.

A job declared with `alert: false` (its script already pushes its own failures) has no `failed` line while it has succeeded within `max_age`: the failed run is in the job's state and in `hermes job list`, and the status page hears about it from the script's own push. The lines for a job that stopped running, or has not succeeded for `max_age`, stay.

`GET /v1/tasks` also lists the jobs (`jobs`: name, state `ok`, `failed`, `stale`, `waiting` or `pending`, `max_age` or `schedule`, `grace` and `due`, last run and exit, last success). Failed **tasks** of Hermes's own (a prune that was refused, a timeout, a failed removal) are reported the same way: `task prune failed (2026-10-17 04:41 UTC): refusing to plan: ...` until a run of that task succeeds. A task that is `off` is not reported.
