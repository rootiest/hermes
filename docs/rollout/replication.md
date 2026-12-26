# Replication in shadow (M3)

Status: **plan, decisions made by the owner on 2026-10-17** (at the end). Part of [design.md](../design.md), sections 7.2 and 12.

**Goal.** Hermes becomes a second, independent copier of the standby data, running **beside** the bash pulls and comparing its result with theirs. It changes nothing that the bash scripts rely on: the old pulls stay authoritative, their directories are never touched, and no container is stopped or started for the comparison. **Exit** (design.md section 12): a byte-level or logical match for a week, per kind. The old pulls are retired in M4, when the controller uses Hermes's copies; M3 only proves they are as good.

M3 is the first milestone that moves **data** between hosts, and the data is the thing failover exists to protect, so the plan is mostly about what it may touch.

## What exists today (surveyed 2026-10-17, read-only)

| Group | Copy | How | Every | Size |
|---|---|---|---|---|
| A (Atlas, owner, to Heracles) | SQLite of pocket-id, vaultwarden, tinyauth, gitea, opengist, memos | `snapshot.sh` on Atlas: SQLite online backup, read-only open, 60 s busy timeout, written as `.tmp` and renamed; then `pull.sh` on Heracles rsyncs the snapshot directory and installs each into the standby's data directory | 5 min | 82 MB of snapshots (Gitea's is 72 MB) |
| A | Kutt (a rollback-journal SQLite and `custom/`, in **root-owned named volumes**) | `snapshot.sh` runs a helper container as root (`standby-sqlite` image) | 5 min | 0.1 MB |
| A | Portainer (a **BoltDB** and keys in a root-owned named volume) | the container is **paused** for the second the copy takes | 5 min | small |
| A | files: compose and `.env` files, `pocket-id/data`, `vaultwarden/vw-data`, `gitea/data` (repos, LFS, attachments), `opengist/data`, `memos/data` | `pull.sh`: `rsync -a --delete` read-only over SSH with a key pinned to `rrsync -ro ~/docker` on Atlas, with excludes (queues, indexers, sessions, logs, `*.tar.gz`) | 5 min | **Gitea's 6.1 GB (4 GB of git repositories, 10 354 files)**; everything else is a few MB |
| B (Heracles, owner, to Atlas) | the support desk database and ntfy's `user.db` | `snapshot-rev.sh` (`docker exec hub-support /app/support -snapshot`, and a helper container for ntfy's root-owned database) then `pull-rev.sh` on Atlas | 5 min | small |
| not replicated | Postgres of Joplin and Wakapi, the PDS, Mattermost (Prometheus), LiveSync's CouchDB | nothing (restic backs them up) | | |

Both pulls refuse to run once the standby has been **promoted** (`PROMOTED` marker), so a returning owner cannot overwrite writes made on the fallback, and both alert when the copy is over 20 minutes old.

## Rules for the shadow

1. **Read only on the owner, Hermes's own directory on the fallback.** Hermes writes only under `~/.local/share/hermes/replicas/<service>/` on the fallback and a scratch directory of its own on the owner. It never writes into a path the standby containers, the old pulls or `rrsync` use.
2. **No new reason to stop a container.** Nothing is paused, stopped or started for a snapshot. What cannot be copied consistently without a pause (Portainer's BoltDB) is **compared against the old copy only** until the controller exists and owns that pause (M4). The one new Docker action, the read-only helper container below, never touches a running container.
3. **No new SSH key or `authorized_keys` change.** Transfer uses the Hermes API on the tailnet (below), whose identity check has been on since 2026-10-16.
4. **Promoted means silent.** Like the bash pulls, the shadow does nothing while the host's `promoted_marker` exists.
5. **A mismatch is information, not an alarm.** It shows as drift and in a shadow log, never as a `/problems` line, until M4 depends on it. A copy that is *stale* on both sides stays the bash pull's alert.
6. **Bounded.** One run copies at most a configured volume (default 2 GB; the first copy of a large tree is started by hand), takes a timeout, and a failure leaves the previous replica in place (written under a temporary name and renamed, as today).
7. **Kill switch and dry-run mode** are the same as the maintenance tasks' (`tasks.off`, `mode: off | dry-run | on`): a dry-run only compares and reports what it would copy.

## How the copy is made

**Transport: the Hermes API.** The owner's Hermes serves read-only `GET /v1/replica/<service>/...` (a snapshot's manifest, then each file or database by name) to hosts the manifest names as that service's fallbacks, checked with the existing Tailscale identity (since host keys exist the reads are signed too, and a host can require it: [security.md](../security.md#signed-reads)). The fallback's Hermes pulls on its schedule. This replaces the SSH key and `rrsync` pin, so the authorisation lives in the manifest (`fallbacks`) and not in `authorized_keys`. The API stays read-only and no write endpoint is added (the `POST /v1/notify` of M3.5 is separate).

**SQLite** (six databases, plus Kutt's and the hub's): a consistent snapshot with `VACUUM INTO` through the SQLite driver Hermes already links (one read transaction on a read-only connection, as the online backup does), written to a temporary name, checked with `PRAGMA quick_check`, then renamed. The fallback fetches the file whole (the largest is 72 MB), verifies the hash and keeps it.

**Files** (Gitea's repositories and the rest): an incremental copy by **manifest diff**: the owner lists `path, size, mode, mtime, sha256`; the fallback fetches only what changed (git objects are immutable, so almost nothing does) and deletes what is gone, within the excludes of the manifest's `data`. This is the one part that reimplements something `rsync` does; the rule it must meet is that a second run with no changes transfers nothing.

**Not in M3:** Postgres (Joplin, Wakapi have no fallback today; decision 2 of design.md, dump-based, is built when a service gets one), the PDS (files, no fallback), CouchDB (observed, not managed).

## The helper-container action (decision 4b)

Kutt's database and `custom/` and ntfy's `user.db` live in volumes or directories owned by root, and a non-root reader of a SQLite file there gets "database is locked", which is why the bash scripts run a helper container as root. Hermes gets the same ability, **as a new class of Docker write with its own rules**, the way M2 got removal:

1. **A closed set of things it can run.** A helper is one of a few built-in *specs* (read a SQLite database into a snapshot; copy a directory tree), each with a fixed command line. There is no "run this command": the manifest chooses a spec and the data it reads, never the command.
2. **Images from a short list** in the manifest (`helper_images`, as `tooling_images` is for removal): the existing `standby-sqlite` image for SQLite, a pinned `alpine` for copies. An image that is not on the list is never started, and a missing one is **never pulled** by Hermes.
3. **Read-only and sealed.** The source is mounted read-only, one output directory (Hermes's scratch directory) read-write, **no network** (`--network none`), no privileges, no other mounts, a memory cap, a hard timeout, removed afterwards. The helper runs as root only where the data is root's (the spec says so).
4. **Only the volumes the manifest names** as a service's data on this host (`kind: volume` or a `volume:` on a SQLite entry), so a typo or a bug cannot point a helper at another service's volume.
5. **Never forced, never on a running container's behalf.** It does not stop, pause or restart anything; the source may be in use, which the SQLite backup and the directory copy both tolerate (as the bash scripts do today).
6. **Planned, bounded, audited, killable** like the maintenance tasks: a plan first, `mode: off | dry-run | on` per service, the kill switch file, the object and byte bounds, and every run recorded in `state.db`.
7. **Cleanup that cannot leak.** Containers carry a Hermes label and a name with the run id; a startup sweep removes any helper a crashed run left behind (only those, only by label).

## How a match is judged

- **SQLite, logical.** Two snapshots taken minutes apart differ whenever the application wrote in between, so a byte hash is the wrong test. Hermes takes its snapshot **right after** the old one's `STAMP` changes and compares: the schema exactly, the row count of every table, and a content hash per table. *Match* = all equal; *explained* = only tables the application is known to write (sessions, caches, logs) differ; *mismatch* = anything else. The expected-writer list per service is part of the manifest so that it is reviewed.
- **Files, byte level.** The fallback's replica against the **old pull's standby directory** (same excludes): same file set, size and sha256. A file that changed on the owner between the two copies is listed as `moving`, not as a mismatch, when its mtime is newer than the older copy.
- **Freshness.** The replica's age, so a shadow that silently stopped is visible (a `replicate` job in `/v1/tasks`, and the usual `task replicate failed` line if it fails to run).
- Every comparison is a row in `state.db` (`replica_runs`, `replica_diffs`): the evidence the exit criterion is judged on, and **72 hours of clean runs per subject** is read from it (`hermes replicate report`; it was a week until 2026-10-21, see "The window" below).

## Milestones

Each is useful on its own, and the old pulls are untouched throughout. Sizes: S about a PR, M a few PRs, L a series.

### M3a: foundations (M)
- **Manifest `volume` data kind and `boltdb` kind** (issue #24: Kutt's and Portainer's data are Docker named volumes today and cannot be declared), a per-service `replica` block (`mode`, `schedule`, `max_gb`, the expected-writer list), and the hub's and ntfy's databases declared as data of those services.
- `internal/replicate`: the snapshot and manifest-diff code and its fakes, `state.db` schema 5 (`replica_runs`, `replica_diffs`), `hermes replicate snapshot | compare | report`, all **local only** (no transfer yet). Proven against the real `.standby/snap` files on a host by hand.

*Built so far (2026-10-17):* the manifest schema (`volume`, `volatile`, `replica`), and `internal/replicate`: `SnapshotSQLite` (`VACUUM INTO` on a read-only connection, `quick_check`, rename; a failure leaves the old snapshot and no temporary file), `Digest` (the schema and, per table, a row count and an order-independent content hash that keeps SQLite's types apart) and `Compare` (match, explained, mismatch), with `hermes replicate snapshot | digest | compare`.

*First trial on real data (Atlas, read only, nothing installed):* each live database was snapshotted by Hermes and compared with the old pull's snapshot of the same database, taken up to five minutes earlier. Snapshots take 0.1 s, **Gitea's 70 MB one 2 s**, and digesting it peaks at **26 MB of memory**. **tinyauth, opengist and memos matched the old pull exactly.** Pocket ID, Vaultwarden and Gitea differed in tables that are written all the time (`oauth2_sessions`, `devices`, `action_run`, ...), which is the gap the five-minute offset leaves. Two Hermes snapshots **20 seconds apart** differed only in `francis_metadata` (Pocket ID) and `action_runner` (Gitea's runner heartbeats); Vaultwarden and Memos did not change at all. So the comparison has to take Hermes's snapshot **right after the old one's `STAMP` changes** (as planned), and the `volatile` lists will be short: start with those two tables, add what a week of runs shows, and review each addition.

*Files, built and tried (2026-10-17):* `Walk` lists a tree into a manifest (path, type, size, permission bits, mtime, sha256; symlinks recorded and never followed, sockets and devices skipped and reported) with the exclude semantics of the manifest (`gitea/queues` is anchored and takes what is under it; a pattern with `*`, `?` or `[` matches a file name, or a whole path when it has a slash) and an in-memory `(size, mtime)` hash cache; `PlanCopy` turns two manifests into the fetches, directories and deletions (deepest first) that make one the other, and a randomized test shows that applying a plan always leaves a replica identical to its source and the next plan empty; `CompareTrees` is the byte-level verdict, with **moving** for a differing file modified after the older copy was made. `state.db` schema 5 holds `replica_runs` and `replica_diffs`; `Assess` and `hermes replicate report` read the exit criterion from them (a clean stretch covering the window, few errors, the schedule kept). Tried read-only on Atlas: **walking Gitea's 10,354 files takes 0.46 s (15 MB)**, **hashing 5,163 files / 2.1 GB takes 26 s at idle IO priority (14 MB)**, the small trees 0.1 to 0.3 s. Commands: `hermes replicate manifest | trees | report` beside `snapshot | digest | compare`.

### M3b: SQLite over the API, compared (M)

*Built (2026-10-17).* The owner snapshots, the fallback fetches and compares; nothing the old pull uses is touched.

- **Owner** (`replicate.Owner`, a background watcher like the icon monitor, no task rows): for each service whose `replica` block names this host as `from`, it watches the file in `replica.stamp` (the one the old snapshot job writes when it has finished: `docker/.standby/snap/STAMP` on Atlas) and, **the moment it changes**, snapshots each SQLite database of the service into a new *generation* under `~/.local/share/hermes/replica-out/<service>/<gen>/` (written as `.tmp-<gen>` and renamed when complete, with an `index.json`; three generations kept; debris of a crashed run removed at start). So Hermes's snapshot is taken seconds after the old one, not minutes. Without a stamp it snapshots at the schedule's interval.
- **API** (read-only, `GET` only): `/v1/replica` (what this host snapshots and when, for any caller the API knows), `/v1/replica/<service>` (the newest generation's index) and `/v1/replica/<service>/<gen>/<name>` (one database, with `Range` for resuming and its hash in `X-Hermes-SHA256`). **Only a host the manifest lists in that service's `to` may fetch**; a device (the owner's included), any other host, an unknown service or a host without a replica source all get the same `403`, which reveals nothing. `gen` and `name` are looked up in what the owner holds and never used as paths.
- **Fallback** (`replicate.Fallback`): every 30 s it asks each owner for the index. It compares only when the **old pull has installed the same snapshot**: the file in `replica.installed_stamp` (`docker/standby/LAST_SNAPSHOT` on Heracles, which `pull.sh` writes after installing) must equal the index's stamp, so copies of different moments are never compared. It then fetches each database, checks its size and SHA-256 against the index **and** the owner's header, takes a logical digest of it and of the old pull's copy (`data.standby`, default the owner's path), and records the verdict in `replica_runs` with the differing tables. `mode: on` keeps Hermes's copy in `~/.local/share/hermes/replicas/<service>/`; `dry-run` (the default) keeps nothing; the kill switch turns `on` into `dry-run`. An owner that cannot be reached, a transfer that does not hash right, or an old copy that is missing is an `error` verdict (a gap in the evidence, recorded at most once per schedule interval), never a mismatch.
- **Spacing:** the replica block's `schedule` (`every 30m`) is the **least time between comparisons** of a service (a tenth of slack), so Gitea's 72 MB database is fetched every half hour and not every cycle of the old pull (about 20 GB a day otherwise); a skipped generation is simply not compared.
- **Where to look:** `hermes replicate report` on the fallback; `GET /v1/replica` on the owner; the journal (`replica <service>: ...`).

Only SQLite outside Docker volumes is done here; files are M3c and the volumes M3d.

### M3c: files (M)
The manifest diff and incremental fetch, compared byte for byte with the old standby directory; Gitea's 4 GB is the stress case (first copy by hand, `--large`).

*Built (2026-10-17), M3c: files.*

- **Owner:** a service's `files` data is served as a **tree**: `GET /v1/replica/<service>/tree/<name>` is a hashed manifest (the manifest's `exclude` patterns applied, a size+mtime hash cache, reused for 15 s) and `.../file?path=<rel>` streams one file, only to the service's fallbacks. Only a file in the manifest last served can be fetched; the path must resolve to exactly the tree's real root plus the relative path (a symlink anywhere in it is refused); a FIFO or directory where a file was listed is never opened.
- **Fallback:** when the old pull has installed the new stamp (so its rsync has finished), it asks the owner for the manifest, walks the old pull's copy (`data.standby`, the same excludes) and decides:
  - **`dry-run`** (default): compares the **owner's tree with the old pull's copy** and copies nothing, so the first days show whether the old pull is right.
  - **`on`:** copies into `~/.local/share/hermes/replicas/<service>/tree-<name>/` by manifest diff (only what changed; what is gone is removed; a file becomes a directory and back), then compares **Hermes's replica with the old pull's copy**.
  - Every file is checked against its manifest hash; one that changed while it was being copied is counted ("changed while copying"), not an error, and is fetched next round. Copies keep modes and modification times (the times matter: they are how "moving" is told from a real difference) and symlinks are copied as links.
- **Limits:** an index may be 1 MiB and a tree manifest 64 MiB (Gitea's 10,354 files are about 2 MB); an answer past the limit is an error, not a truncated read.
- **Trust:** a manifest from the owner is checked entry by entry before anything is written (clean relative paths only, no duplicates, known types, hashes present) and nothing is ever written through a symlink inside the replica, so a hostile or buggy owner cannot escape the replica directory (tested with traversal, absolute paths and a planted link followed by a file below it).
- **Judging:** a file that differs but was modified within 5 minutes of the old copy (`moving`) is explained, not a mismatch; so is a path that only the old copy has when the nearest directory above it that the owner still has changed after the old copy (`gone`: deleting an entry updates its directory's mtime, which is how a deleted branch is told from a stale file the old pull failed to delete); anything else is a mismatch. The verdict, the first 50 differences and what was copied are recorded per tree in `replica_runs` (subject `<name>/`).
- **Bound:** a run copies at most `replica.max_gb` (default 2 GiB). The first copy of Gitea's 4 GB is made by hand: `hermes replicate sync gitea data --apply --large` on Heracles (`sync` without `--apply` only compares). The kill switch stops any copy.
- **A known benign difference** can be declared: `ignore_mode: true` on a files entry leaves permission bits out of the comparison with the old pull's copy (Kutt's `custom/`: the bash snapshot copies with `cp -r` under a umask, so `images/` is `755` there and `775` on the owner). Content, type and link targets still count.
- **Needs from the manifest:** the `exclude` patterns must mirror `pull.sh` (a trailing `*` for the database files, whose `-wal` and `-shm` the old pull leaves out, and `*.tar.gz` for Gitea).

### M3d: root-only volumes, through the container (revised 2026-10-17)

The plan was a helper-container action. The facts changed it: ntfy's `user.db` uses a rollback journal and is readable (the daemon's user snapshots it fine) and the hub's `support.db` is the daemon user's own file, so **neither needs a helper**; only **Kutt's two Docker volumes** (a 106 KB database and `custom/`, root-only) do. The owner chose, on 2026-10-17, to read them through **Docker's read-only archive endpoint** (the one the icon checks use) instead of building the helper: no new class of Docker write, and the helper-container rules above stay on the shelf for M4 if something needs them.

- **Manifest:** a replicated volume entry names the running `container` that has the volume mounted and the `standby` path where the old pull keeps its copy on the fallback (a volume has no path under the home directory to default to). Portainer's BoltDB stays declared and is not replicated (decision 5).
- **Docker:** `MountDest` (where a container has a volume) and `Archive` (a tar of a path in it), both read-only. Tried on Atlas against the real Engine and Kutt.
- **A database in a volume** is read as a file through the archive endpoint, **again and again until two reads a moment apart agree** (a write in progress makes them differ), then snapshotted (`VACUUM INTO`, checked) like any other, so it is compacted and comparable with the old pull's `.backup`.
- **A directory in a volume** is extracted into a scratch copy under `~/.local/share/hermes/replica-out/<service>/volumes/<name>` (replaced as a whole, so a manifest is never made from a half-made copy) and that copy is described and served as a tree.
- **The tar is untrusted:** every entry must be a clean relative path under one top-level directory, nothing is written through a symlink the archive made, hard links are refused, devices skipped, names may not repeat, and size and entry counts are bounded; modes and times are kept.

### M3e: the evidence (S)
The weekly report, the shadow log lines, drift for a mismatch that lasts, and the docs. Then the week.

*Built (2026-10-17), M3e.* A `replicate.Shadow` runs on every host that compares (the fallbacks), reads `replica_runs` every 10 minutes and does four things.

- **Log lines, once per change and once per clean day** (`journalctl --user -u hermes | grep shadow:`): `shadow: replica gitea (gitea.db) matches the standby (day 3 of 7)`, `... is ready: it has matched the standby for 7 d`, `... does not match the standby (since 14:02 UTC)`, `... could not be compared (since ...)`, `... has not been compared for 2 h`. The same line is not repeated while nothing changes; a restart says each subject's state once.
- **Drift findings** (warn, in the catalog's drift and so on `GET /v1/drift` and the fleet view; **not** `/problems` lines, since the old pull still serves the fallback and a mismatch is evidence, not an outage): `replica-mismatch` when the latest comparison is a mismatch **and the run of mismatches has lasted** `max(1 h, 2 intervals)`, `replica-gap` for the same with comparisons that could not be made, and `replica-stale` when nothing was compared for `max(30 min, 3 intervals + 10 min)`, whatever the last verdict was. A single odd comparison is never a finding; the message says since when and what the newest comparison said (the differing tables or files).
- **Old runs go:** once a day it deletes the `replica_runs` older than 14 days, so `hermes replicate report --days` looks back no further.
- **`hermes replicate report`** with the manifest (`--manifest`, `--host`, found by default as for `sync`) lists exactly what this host compares, including subjects with no comparison yet (`not compared yet`), checks the schedule was kept (`only 1,200 comparisons of the 2,016 the schedule gives`) and says when each waiting subject becomes ready (`clean for 3 d of 7 d, ready Sat 24 Oct 21:40`). Without a manifest it lists whatever is recorded, as before.

The week itself is read from `hermes replicate report` on Heracles and on Atlas (group B). A mismatch resets that subject's clock; the plan for the end of it (which services go `on`, and what M4 needs) is decided from that report, not before.

## The cutover (M4, started 2026-10-19)

Once a group's evidence is a clean window (72 hours), Hermes stops comparing and fills its standby copies itself, and the old snapshot job and pull are retired.
Decided with the owner (2026-10-19): **per group**, so a group's standby comes from one copier; in the manifest it is `replica.install: true` on each
service, and every service the same old pull fills (the same `installed_stamp`) must switch together (validated). With `install`, `stamp` goes (the
owner snapshots on its schedule) and `installed_stamp`, if kept, only guards: while the old pull has written it in the last 15 minutes, Hermes
refuses to install (an `error` run saying so), so the two never write one standby copy.

**C1 (SQLite).** Each generation is fetched and checked as for a comparison (size and SHA-256 against the index and the header), then installed
into the standby path unless it is already there (`installed`, "unchanged"): written beside it, synced and renamed over it, with its owner and
mode, and its `-wal` and `-shm` removed, as the old pulls did. Nothing is installed while the host is promoted (its `promoted_marker`, and on the first backup of a drill group that group's own `marker`: a drill promotion serves the copy all the same), while
the standby container runs (the hub's `hub-support` on Atlas, or any copy of a failover group's service on its backup: the generation is tried again once it stops), while the kill switch is set, or
while a live pair's update holds the service here (`replicas/<service>/.update-hold`, checked under the install lock and ended by itself at its
time: [failover.md](failover.md), "Updating a live pair"; a move's install is refused then too). An install
that is under way when the host is promoted has 45 seconds to end, so that the copy about to serve is whole; then it stops where it is and changes
nothing more (an `error` run saying so). The promotion waits for it after it has set the marker and before it starts a copy: up to 60 seconds for all
the group's services together, and then it goes on. A
service that runs on the host live (ntfy on Atlas) is stopped around the replace and always started again, and only when its copy changed. What an
application writes on mere use (a token's last use, message counters) does not count as a change for such a service when the manifest names it in
`install_ignore`, as tables or `table.column`; a new or revoked token still does. The next real change brings those values along. A
standby file that is not Hermes's user's (ntfy's `user.db`, root's) is read and replaced through the helper container. Each run is a
`replica_runs` row with the verdict `installed`; `hermes replicate report` counts them. `install` takes SQLite data, file trees (and a BoltDB file inside one), and nothing in a Docker volume yet (validated).

**C2 (file trees).** A tree is installed into its standby path in place, with the same guards: the standby is walked with the tree's excludes
(so what is excluded, the service's database among it, is never deleted), anything in it that is not Hermes's user's is handed back through the
helper container first (`chown -R`, as the old pull re-owned what a standby container had chowned), the plan is applied file by file (each
fetched beside its place, checked against the owner's hash and renamed in), and the standby is walked again and checked against the owner's
manifest. A file that cannot be written makes the run an `error`; a file that changed or went on the owner during the copy leaves the standby
differing for now (an `error` saying so) and the next generation takes it. After three files in a row that the owner gave no answer for, the rest is left. Over the byte bound (2 GiB unless `max_gb`) nothing is installed:
the first big copy is made by hand with `hermes replicate sync --apply --large`.

**A source that lost its data** (a mount that did not come up, a restore into the wrong place) does not empty its standby copies. Nothing is installed
from a tree with no files while the standby has some, or from one that lacks more than half of the standby's files (and at least 10 of them); nor from
a database under a quarter of the standby copy's size (both are compact snapshots, so the size follows what is in them). The run is an `error` that
says how much is missing, and the standby goes out of date and says so (C4). When the source is right, install it by hand:
`hermes replicate sync <service> <tree or database> --apply --large`. A planned move takes the same care with the home's last copy: it is refused, and
the move undone, until such a sync has been run.

**The shadow copies go.** A service that installs keeps nothing in `~/.local/share/hermes/replicas/<service>/` but its install lock and the
temporary file of a fetch, so at every install run (under the lock) Hermes removes what the comparison kept there: each subject's database copy and
every `tree-*` directory, also one whose tree has left the manifest. Nothing else in the directory is touched, and a service that still compares keeps
its copies. Until this existed the copies stayed after the cutover and were never read again: Gitea's tree held 6.5 GB on Heracles and 6.9 GB on
Prometheus a month later, and pushed Heracles under the `disk-guard` mark (removed by hand 2026-11-22).

**C3 (Portainer, decided with the owner 2026-10-19: Hermes owns the pause).** Portainer's data is a folder under `~/docker/portainer/data` that is
root-only, with a BoltDB in it that cannot be copied consistently while Portainer writes. A data entry says how Hermes reads it:
`{path: docker/portainer/data, kind: files, container: portainer, mount: /data, pause: true}` (`mount` is where the container has the folder
bind-mounted; the whole folder is one tree, the BoltDB file in it, and an entry of kind `boltdb` for the same file stays as the declaration, which
`install` accepts when a tree holds it). The owner reads the folder through the container's archive endpoint, which runs as the Docker daemon and
so reads root-only files, **holding the container paused only while the archive is copied to a scratch file** (at most 60 s and 1 GiB), never
while it is extracted. The scratch file is made before the pause, and the container is thawed on every way out, panics included. A container
that is not running is not paused (there is nothing to freeze), one that is already paused is somebody else's and is not touched (unless Hermes's own pause record from an earlier run matches its container ID, in which case Hermes resumes it at startup or on the next copy), and the
kill switch stops the pausing. While the old snapshot job runs, the owner's `stamp` makes Hermes start right after the job has finished (the job
writes its stamp last, after thawing), so the two never hold the container paused at once.

**C4 (the old pulls' alerts).** The bash pulls told the owner when a standby went out of date (`pull.sh` when its rsync failed, both when the copy was
more than 20 minutes old). With them retired Hermes says it: for every subject it installs, the shadow looks for a run that installed it (or found it
already current) within `max(20 min, 3 intervals + 5 min)`; without one the subject has a drift finding `replica-standby-stale` (warn) and a
**`/problems` line** `standby <service>/<subject> out of date: not refreshed for N min (the last refresh was at ...); the latest attempt: <verdict: summary>`,
which the status page turns into one alert when it goes out of date and one when it is current again (it keys a line by its first two words). The
finding names the host by its nickname. Nothing is raised while the host is promoted (the standby copies serve and are not refreshed on purpose) or the
kill switch is set, as the old pull exited quietly when promoted. These findings are about the standby going stale; a mismatch with the old pull's
copy stays drift only.

## Tests

- Fakes for the owner API and the filesystem; a fake clock; fault injection (a snapshot that fails halfway, a file that changes during the walk, a promoted marker appearing mid-run).
- Property tests: the manifest diff is idempotent (a second run transfers nothing), a replica never contains a path the excludes name, an interrupted copy leaves the previous replica intact.
- Golden tests against the bash pulls' behaviour on a captured tree (the excludes of `pull.sh` verbatim).
- Mutation checks on the comparison rules (the point of the milestone is that it can say "mismatch").
- A real two-host trial in dry-run before any `on`.

## Risks

- **The data is the point.** A bug that deleted a replica would be harmless (the bash pull still has its own), but one that wrote into the old pull's directory would not: hence rule 1, tested with a read-only guard on those paths.
- **Load.** Gitea's tree is walked and hashed every cycle: cache hashes by (size, mtime) and rehash only what changed; a full hash pass runs weekly, off-peak.
- **Atlas is small** (3.4 GB RAM): the walk and the snapshot stream and never hold a database in memory; `max_gb` and the run lock apply.
- **A second copier doubles the transfer** for the length of the shadow week (about 82 MB of databases every 5 minutes, files mostly nothing): acceptable on the tailnet, and the intervals are per kind.

## Decisions (owner, 2026-10-17)

| # | Question | Decision |
|---|---|---|
| 1 | Transport | **The Hermes API** (`GET /v1/replica/...`, authorised from the manifest's `fallbacks` with the Tailscale identity check); no new SSH key, and the incremental file copy is written in Go |
| 2 | Postgres | Out of M3; built when a service is given a fallback |
| 3 | SQLite match | **Logical** (schema, row counts, per-table hashes, with a reviewed expected-writer list per service) |
| 4 | Root-owned volumes | **(b) a helper-container action**, under the rules above, in M3d. (It is a new class of Docker write; the rules are the plan's part of the agreement, and the first helper run is a dry-run) |
| 5 | Portainer's BoltDB | Compare-only against the old copy until M4 owns the pause |
| 6 | Where replicas live | `~/.local/share/hermes/replicas/<service>/` on the fallback |
| 7 | Order | M3, then **M3.5** (the notification function), as planned |

## The window (decided 2026-10-21)

The exit criterion was "a week without a mismatch". On 2026-10-21 the owner shortened it, on the argument that the old scripts are the bar and Hermes had by then run longer than they had when Hermes was built, and that every switch can be reversed (below). What the report judges now, per subject:

- **A clean stretch of 72 hours** (`replicate.DefaultWindow`; `hermes replicate report --days N` asks for another), counted from the last **lasting** mismatch. A mismatch is *transient* when the subject's next comparison (errors do not count) matched, was explained or installed: a live table or a git ref that changed between the two copies, which are up to one old-pull interval apart, and which the next pair of copies agrees on. A copy that is wrong stays wrong, so it is lasting. A lasting mismatch restarts the clock; a transient one does not. The report counts them ("3 mismatch (2 went away at the next run)").
- **Not flapping:** in the last 24 hours (`replicate.FlapLookback`: what the comparison does now, not noise a manifest fix has since ended), three or more transient mismatches that are also more than 2 % of the comparisons mean the comparison is not holding still (a table that changes with use is missing from the manifest's `volatile`, or a tree has scratch files), and the subject is not ready until that is fixed. Tables that change on use (sessions, tokens' last-used times, CI task logs) are classified `volatile` in the manifest, not waited out.
- **The schedule was kept** (at least 80 % of the comparisons the interval gives in the window) and **at most 10 % errors**, as before.
- The failover shadow (M4c) has its own gate: `hermes failover report` exiting 0, which also needs decisions to have been compared at all, so it is paired with a drill of the group (docs/rollout/failover.md). Drill groups have no bash watcher and are listed, not compared.

**Reversing a cutover.** The kill switch stops Hermes installing at once. Setting `install` back to false in the manifest (a signed deploy) and putting the old pull's cron line back returns the standby copies to the old scripts, which are kept on the hosts (their cron lines are commented out, not deleted, and their backups stay); the old pull overwrites the standby copy from the live data within one interval, so nothing Hermes wrote needs undoing. (The failover watchers are a separate matter: `hermes failover takeover` and `handback` are planned for M4e and not built, so until they are the bash watchers keep deciding and Hermes only shadows them.)
