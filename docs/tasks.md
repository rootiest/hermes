# Maintenance tasks

What Hermes does on a schedule on one host, how to look at it and how to stop it. The plan and the rules behind it are in [m2.md](m2.md); the settings are the host's
`maintenance` block in the [manifest](manifest.md#maintenance). This page grows with each piece of M2a and M2b.

## State

Each host keeps its own history in one SQLite file, `~/.local/share/hermes/state.db` (mode 0600, in Hermes's data directory, which also holds the releases and is created by the deploy). It is history, not configuration: the manifest stays the
source of intent, and the file can be deleted without losing a decision (the next run recreates it). It holds:

- `task_runs`: one row per run of a task: task, the mode it actually ran in, whether it applied anything, start and finish, status (`ok`, `failed`, `timeout`, `panic`), a summary, the
  error if any, how many objects its plan held and how many bytes, and whether a person started it by hand.
- `task_items`: the objects of each run's plan (kind, id, the reason it was chosen, bytes) and what happened to each: `planned` (a dry-run), `done`, `failed` or `skipped` (dropped when re-checked just before applying).
  This is the audit trail of every removal.

Runs older than 90 days are deleted. The daemon and `hermes tasks` open the same file at the same time (WAL mode, a five second busy timeout). A database written by a newer Hermes is refused
rather than touched, so rolling back to an older release never damages it. The schema changes only by appended, numbered migrations.

Today the file holds only task history, which is rebuilt by running the tasks, so it is **not** in the restic jobs. It joins them before M2e stores the icon deployment records, the one part that cannot be rebuilt (the restic job copies any live `*.db` under its paths with `VACUUM INTO`, so a WAL database is safe to include; issue #35).

## How a task runs

A task only **plans** (builds the list of objects it would change, changing nothing) and, when allowed, **applies** that plan, re-checking each object just before acting on it. The runner
(`internal/tasks`) decides whether it may, and enforces the rules of [m2.md](m2.md):

- **Mode**, per task and host (manifest): `off` never runs; `dry-run` (the default) plans and records; `on` plans, then applies.
- **Kill switch:** while the file `~/.config/hermes/tasks.off` exists, every task that is `on` behaves as `dry-run`, immediately (the file is checked at each run; no restart, no deploy), and `--apply` by hand is refused. Remove the file to go back.
  `touch ~/.config/hermes/tasks.off` is the emergency stop.
- **Bounds:** a plan with more than `max_objects` objects (default 200) or more than `max_gb` (default 20 GB) is **refused**, not trimmed: the run fails, the plan is still recorded so it can be read, and nothing is applied.
  A person can allow it by hand with `--large`; the scheduler never can.
- **Timeout** (default 10 minutes): a run that exceeds it is recorded as `timeout`. A task that ignores its context cannot be killed and keeps its slot until it returns; it is not started again meanwhile.
- **Isolation:** a task that panics is recorded as `panic` (the stack goes to the journal) and nothing else is affected: the other tasks, the catalog and the heartbeat pages keep going.
- **One run at a time:** the scheduler runs tasks one after another, and a lock file in the state directory keeps a hand-started run and the scheduler from overlapping. The loser is told it is busy (a scheduled task tries again a minute later).
- **Record:** every run (including refused, failed, timed-out and dry runs) and every object of its plan with what happened to it goes into the [state database](#state).

## The scheduler

Tasks are due on their `schedule` (UTC). An `every` task counts from its last recorded run, so a deploy does not reset the clock; one that has never run, or is overdue after a long downtime, first runs a minute after Hermes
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

Replaces `ci-prune.sh`, the image and cache part of `maintain.sh` and Iolaus's `docker image prune -af`. Its settings are in the [manifest](manifest.md#prune). A plan can contain **only** these three kinds of object:

1. **Per-commit CI tags**: tags of a repository that matches `ci_image_tags`, other than `:latest`. If every tag of an image is planned and no container uses it the image goes and its size is freed; if the image has another tag it stays and this is an *untag only* (size 0, said in the reason); if a container uses it, one tag is kept, because Docker refuses to remove the last tag of an image in use.
2. **Untagged images nothing uses** (`dangling_images`): no tags and no container, running or stopped. "Untagged" is Docker's own meaning (what `docker images -f dangling=true` lists and `docker image prune` removes): an image that has lost its tag but still carries a digest (`fish-ci@sha256:...`) is dangling, and the plan's reason says so. One that a compose file or `version_lock` pins by that digest is kept (the note counts them).
3. **Unused build cache** not used for `build_cache_older_than` (a record that was never used counts as old), **and removable**: BuildKit never removes a record while a record that builds on it stays, so an old record that a newer one builds on is not planned (the note counts them; it is planned once the newer ones age out). It is removed with one `builder prune` call for the whole set; a record that was used again meanwhile is reported as `skipped`.

There is no "everything unused" setting, so `prune -a` cannot be reproduced by accident: the restic, standby and failback helper images have no running container, and they are safe because no rule above can name them.

### The never-remove list

A second guard behind that. It is **derived**, not typed: `tooling_images` (a repository protects every tag, `repository:tag` one), every image named by a compose file of a service that is on this host (home, fallback or live: the pre-pulled standby images), every `version_lock` image,
and every image a container uses. Compose and `version_lock` entries protect **that tag only** (no tag means `:latest`; a reference by digest protects the untagged image with that digest), so a compose file that runs `x-ci:1.2` does not make every other tag of `x-ci` untouchable. An image that a compose file names with a variable (`${TAG}`) cannot be resolved; the plan's note says how many.

If a plan would contain anything the list protects (a `ci_image_tags` pattern that also matches a tooling image, say) the **whole run stops with an error naming the image and nothing is removed**. It does not skip it: a bad setting that put a helper image in a plan is something to know about. `hermes tasks plan prune` shows it.

### Applying

Each removal re-checks first: an image that gained a container, a tag that is already gone and a cache record used again are `skipped`; Docker's own refusal (409) is `skipped`; anything else is `failed` and fails the run. Every object and its outcome are in the state database (`hermes tasks show`).

## `ci-volumes`

Replaces the stale CI volume sweep in `ci-prune.sh` and `maintain.sh`, and `maintain.sh`'s container and anonymous volume prune (the settings are in the [manifest](manifest.md#ci-volumes)). A failed CI job leaves its `GITEA-ACTIONS-TASK-*` volume behind, because the runner removes it only after a successful one. A plan can contain only:

- **Volumes named `GITEA-ACTIONS-TASK-*`** that no container (running or stopped) references and that are older than `volumes_older_than` (default 6 hours: a CI job older than that is not running). A volume whose creation time is unknown is left alone.
- **Stopped containers named `GITEA-ACTIONS-*`**, older than `containers_older_than`, if that is set. Only exited, created or dead ones, never a running one, and never one with another name: `maintain.sh`'s `docker container prune` removed every stopped container, including a standby copy, which is stopped by design. This narrows it on purpose.
- **Anonymous volumes** (a 64-character hex name) that no container references and that are older than `anonymous_volumes_older_than`, if that is set. Named volumes (`act-toolcache`, application data) are never touched.

The last two rules are off unless set: Heracles's script did both, Atlas's neither, so the difference is data in the manifest. Docker does not report the size of a volume or a stopped container cheaply, so these plans show 0 bytes; the bound on a run is the number of objects (200 by default).
Applying re-checks first: a volume a container references now, or a container that is running again, is `skipped`. As with every removal, there is no force, and Docker's refusal is the last guard.
