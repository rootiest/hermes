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
