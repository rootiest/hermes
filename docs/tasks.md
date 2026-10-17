# Maintenance tasks

What Hermes does on a schedule on one host, how to look at it and how to stop it. The plan and the rules behind it are in [m2.md](m2.md); the settings are the host's
`maintenance` block in the [manifest](manifest.md#maintenance). This page grows with each piece of M2a and M2b.

## State

Each host keeps its own history in one SQLite file, `~/.local/share/hermes/state.db` (mode 0600, its directory 0700). It is history, not configuration: the manifest stays the
source of intent, and the file can be deleted without losing a decision (the next run recreates it). It holds:

- `task_runs`: one row per run of a task: task, the mode it actually ran in, whether it applied anything, start and finish, status (`ok`, `failed`, `timeout`, `panic`), a summary, the
  error if any, how many objects its plan held and how many bytes, and whether a person started it by hand.
- `task_items`: the objects of each run's plan (kind, id, the reason it was chosen, bytes) and what happened to each: `planned` (a dry-run), `done`, `failed` or `skipped` (dropped when re-checked just before applying).
  This is the audit trail of every removal.

Runs older than 90 days are deleted. The daemon and `hermes tasks` open the same file at the same time (WAL mode, a five second busy timeout). A database written by a newer Hermes is refused
rather than touched, so rolling back to an older release never damages it. The schema changes only by appended, numbered migrations.

To keep it across a disk loss, `state.db` is in each host's restic job (the icon deployment records that arrive with M2e are the one part that cannot be rebuilt).
