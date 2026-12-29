# Backups (restic to Backblaze B2)

The job's code is `deploy/restic/` here, moved from rootiest-hub on 2026-10-27 ([rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md), M5e); the status page rows that read its reports
are rootiest-hub's.

Each host with data runs one restic job that backs up everything worth keeping, incrementally, to its own encrypted
repository in the B2 bucket `rootiest-backups`, reached through B2's S3-compatible API (endpoint `https://s3.us-east-005.backblazeb2.com`):

| Host | Repository | When | What |
|---|---|---|---|
| Hestia | `s3:https://s3.us-east-005.backblazeb2.com/rootiest-backups/hestia` | every 4 hours (:17) | MA Home Assistant (config, add-on data, database), Immich (originals and database), LibreChat, Obsidian web and the rest of `~/docker` |
| Atlas | `s3:https://s3.us-east-005.backblazeb2.com/rootiest-backups/atlas` | every 6 hours (:37) | Vaultwarden, PocketID, Tinyauth, Opengist, Wakapi, Memos, Joplin, Kutt, ntfy, MollySocket, the Bluesky PDS, LiveSync and the rest of `~/docker`, plus the support desk copy pulled from Heracles and Atlas's own status page history |
| Heracles | `s3:https://s3.us-east-005.backblazeb2.com/rootiest-backups/heracles` | every 6 hours (:47) | the hub (the status page history and the support desk), and the compose files and settings of everything else in `~/docker`; the standbys' data is backed up at its home |
| Prometheus | `s3:https://s3.us-east-005.backblazeb2.com/rootiest-backups/prometheus` | every 6 hours (:27) | Gitea (moved from Atlas on 2026-10-24), Mattermost (its files, settings and plugins, and a dump of its Postgres database) and the rest of `~/docker` |
| Daedalus | `s3:https://s3.us-east-005.backblazeb2.com/rootiest-backups/daedalus` | every 6 hours (:57) | its settings, Hermes's database and all of `~/docker`; the alert broker, the search and Gitea move there (rootiest-infra #394) |

Each server running the status page keeps its own history (`status.db`), so each is backed up from its own host.
The page's "Backup of Status page" and "Backup of Support desk" rows follow Heracles's job; Atlas's copy of the history
is in the Atlas job and has no row of its own.
Only changed data is uploaded, compressed and encrypted on the host before it leaves. Retention, per host: the last 6
snapshots, then one a day for 7 days, one a week for 4 weeks and one a month for 5 months; the first run after 00:00 UTC
prunes what no snapshot needs any more, with `--max-unused 0` so that no unused data stays behind in partly used packs.
restic's deletes only hide files in B2, and the bucket's lifecycle rule deletes hidden files 30 days later, so data
leaves B2 at most about 6 months after it was deleted on the host (5 months of snapshots, a day to the next prune, 30
days hidden). The privacy notice at rootiest.com/privacy/services promises that limit.

Home Assistant also keeps its own daily backup (all add-ons but Puppet, with history) on Hestia and Google Drive, for a
one-click restore during onboarding.

## Status page

Each backed-up service has a "Backup of …" row: `backup.sh` writes `stage/reports/<id>.json` after every successful
run (each of the host's `backups` in the manifest says which paths and dumps belong to it, and the size is that part of the
snapshot). The heartbeat passes them on (the host's `backups` in the Hermes manifest), and the Caddy site publishes its own as
`/.well-known/rootiest-backup.json` (`import backup <heartbeat> <id>`). A row warns when no backup has finished for
26 hours. If a database dump fails, the backup is still saved but the reports are not renewed, so the rows go stale.

A restic step that talks to B2 has a time limit, so one stuck on a stalled connection cannot hold the job: on 2026-10-14 a hung
`restic forget` kept Atlas's job running for 20 hours and every later run was skipped ("previous backup still running"), which
left no snapshots and stale reports (the status rows warned after 26 hours). Now `backup` gets 3 hours, `forget` 15 minutes (2 hours
when it also prunes) and each `ls` 10 minutes, killed after a 30 s grace. A forget that times out only skips retention that run; a
`ls` that times out leaves that service's report as it was; a backup that times out fails the run. Override with
`RESTIC_TIMEOUT_BACKUP`, `_FORGET`, `_PRUNE` and `_LS` (seconds) in the host's `.env`. Each database dump gets 30 minutes
(`RESTIC_TIMEOUT_DUMP` in `dumps.sh`'s environment); one over it counts as a failed dump. Each SQLite copy has one too
(`RESTIC_TIMEOUT_SQLITE` in `.env`, below).

Those stalls came from restic's native `b2:` backend: restic's documentation recommends B2's S3 API instead ("Due to issues with error handling in
the current B2 library that restic uses"), and between 2026-10-15 and 2026-11-08 the native backend stalled seven runs across Hestia,
Heracles and Prometheus until a time limit killed them (hermes #249). Since then every repository is reached as
`s3:https://s3.us-east-005.backblazeb2.com/rootiest-backups/<host>`, with the host's B2 key as `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY`: the same objects in the same layout, so nothing was re-created or uploaded again. `install.sh` writes that form for a
new host and moves an existing `.env` still on `b2:` (`s3env.sh`; the old file goes to `.bak/.env.<time>`, and it is put back if the
repository cannot be read the new way). The time limits stay as the guard.

The crontab line runs `run.sh` through Hermes's `hermes-job restic` ([rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md), M5c), so the status page shows a run that
fails (`task restic failed (exit N, ...)`) at once, and one that stops running after the job's `max_age` in the manifest. A run that finds
another still going (a backup, or the weekly check) waits up to an hour (`BACKUP_WAIT`), then fails: a stuck job shows as failed, where it
used to be skipped quietly. Hermes holds the job while a failback replaces the home's data (`receive.pause_jobs`); a held run exits 0 and
is not recorded. By hand: `~/.local/share/hermes/hermes-job restic -- ~/docker/restic/run.sh`.

## When a failover group is served by its backup

A service in a failover group is backed up where it runs ([rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md), M5d). At its start each run asks Hermes
(`hermes backup job`, from the host's placement) what to add and what to leave unreported:

- `add <id> <dir>...`: a group this host serves away from its home. The directories (the service's compose directory here, or the
  backup's `paths` in the Hermes manifest) are mounted, backed up into **this host's** repository, and reported as `<id>`, with
  `source` this host. An exclude that covers them is dropped for the run (Atlas leaves out `~/docker/gitea` otherwise).
- `skip <id>`: a group of this host served elsewhere. Its stopped copy is still backed up, but its report is not written: a fresh
  report of a stale copy would hide where the writes are. The status page reads the serving host's report.

While every group is at home Hermes says nothing, and when Hermes is missing or cannot read its placement the run is as written
(`move: ... the run is as written` in the log). The hub's status history (`status`) never moves.

To restore a period spent away, use the serving host's repository: the reports' `source` and each snapshot's host
(`./run.sh snapshots`) say which. Group A's data while Heracles served it is in the `heracles` repository, under the same paths as on Atlas.

## Restore checks

Once a week each host checks that its backups can be read back ([rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md), M5b): `run.sh verify`, from cron at `VERIFY_CRON`
(`job.env`), wrapped as `hermes-job restic-verify` so the status page shows a failed check, or none for 8 days. It waits for a running
backup (`run.lock`, up to an hour), then, in the `restic-backup` image (`verify.sh`):

- `restic check --read-data-subset=<n>/52`, n the ISO week, so a year reads every pack once;
- for each service in `stage/job/services`, one piece of the latest snapshot, restored with `restic restore --verify` into `stage/verify/` (removed
  after): its largest SQLite copy (`PRAGMA quick_check` must say `ok`; a `.sql` dump of one is first loaded into a scratch database, which
  must load without an error), else its first dump (a `.sql` must end with "PostgreSQL database
  cluster dump complete", an `.archive` start with mongodump's magic bytes), else its largest file. Each is at most `VERIFY_MAX_MB` (1024 by default; 2048 on Hestia, 4096 on Heracles, whose status page history
  dump passed 1024 MiB in late November 2026 and grows about 24 MB a day).
  A service with nothing in the snapshot fails, and so does one whose files are all over `VERIFY_MAX_MB`: its line names the largest.

Each item and the result go to `verify.log`, `stage/verify.json` and the exit code. `./run.sh verify --dry-run` shows the subset and the
piece it would restore per service without reading file data. Time limits in `.env`: `RESTIC_TIMEOUT_CHECK` (7200 s),
`RESTIC_TIMEOUT_RESTORE` (3600 s per piece).

## Hermes's state database

Every host's job also backs up `~/.local/share/hermes` (in its `backup_job.paths`, writable like the other SQLite mounts), minus `releases/`
and `staging/`, the binaries a deploy puts back. Its standby copies (`replicas/`) and the snapshots it lends (`replica-out/`) are left out too: they are copies of data their home
backs up (on Heracles and Prometheus they were most of the snapshot, Gitea's 6.5 to 6.9 GB). What it keeps is `state.db`, copied by `backup.sh` like any SQLite file (`VACUUM INTO`, then
`PRAGMA quick_check`); the snapshot holds it at `/stage/sqlite/home/rootiest/.local/share/hermes/state.db`. The task history in it is rebuilt
by the tasks, but the icon deployment records (Hermes M2e) cannot be, which is why it is backed up. Restore it by hand with the `restore` example below,
into a directory, and copy it over `state.db` with Hermes stopped.

## How it works

`deploy/restic`, installed per host from the workstation with `deploy/restic/install.sh <host>` (from an agent session it
logs in with the owner's keys: [deploy.md](deploy.md)):

- `hosts/<host>/job.env`: SSH name, directory, schedules, memory cap.
- **What is backed up is the manifest's** ([manifest.md](manifest.md), `backup_job` and each backup's `paths` and `dumps`; [rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md),
  M5e): the directories (also the container's mounts, `ro: true` for read-only), the excludes, and per report its paths and dumps. At the
  start of every run (and of `run.sh verify`) `hermes backup job --files` writes them into `stage/job/` (`paths`, `mounts`, `excludes`,
  `services`), with a header saying so. If Hermes does not answer, the run uses the files of the last answer and says so in its log, with
  the reason: the binary's path when it is missing, else what Hermes wrote to stderr, else its exit status (hermes #222). With no answer
  ever (a new host whose Hermes is not deployed yet) the run fails. A change of what is backed up is a manifest change and a deploy;
  nothing on the host is edited.
- On the host, `~/docker/restic`: `job.env`, the scripts, `.env`
  (`RESTIC_REPOSITORY`, `RESTIC_PASSWORD`, the host's B2 key as `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`; mode 0600), `backup.log`, and a crontab entry wrapped in
  `hermes-job restic`.
- `run.sh` first runs `dumps.sh` on the host: every running Postgres and Mongo container (found by image) is dumped
  into `stage/dumps/<container>.sql` or `.archive`, and its data directory left out of the snapshot.
- Then `backup.sh` runs in the `restic-backup` image (restic 0.19, sqlite3, jq) with the paths mounted at their real
  locations: every SQLite database found is copied with `VACUUM INTO` into `stage/sqlite/<its path>`, checked with
  `PRAGMA quick_check`, and the live file left out. If `VACUUM INTO` fails because the database is locked within 15 seconds (Music Assistant
  holds its own in exclusive mode), `backup.sh` falls back to copying the database and any `-wal` or `-journal` into `stage/sqlite.work`,
  checking that none changed while copied (size, mtime and SHA-256) across a few retries, recovering and checking only the private copy with
  `PRAGMA integrity_check`, and writing the result to `stage/sqlite/<its path>` (logged). A database that never settles, fails the check,
  takes longer than `RESTIC_TIMEOUT_SQLITE` seconds (1800 by default, for each step), has a `-wal`, `-shm` or `-journal` that is a link,
  or has a path holding a line break is backed up as it is, with a warning in the log.
  Any other file name works: a copy is made under a fixed name in `stage/sqlite.work` and then moved to its path, and the exclude file gets
  the name with restic's pattern characters escaped.
- **A database named in `SQLITE_DUMP`** (job.env; the status page's `status.db` on Atlas and Heracles) is written as SQL text instead, into
  `stage/sqlite/<its path>.sql` (hermes #223). A `VACUUM INTO` copy lays the tables out one after another; when a table near the front (the
  page's 48-hour samples) changes size, every interior b-tree page behind it changes too, since those hold page numbers, and they sit about one
  per 100 pages, so nearly every chunk restic cuts differs and the whole database is uploaded again. Measured on Heracles, 2026-10-28, with a
  throwaway repository and two copies 7 minutes apart: the copy added 23 MB (the whole database, compressed) and the dump about 1 MB. The dump
  takes about 15 s for 180 MB and is about 330 MB of text, so its service's report is larger than the database. A dump that fails is copied
  with `VACUUM INTO` as before (logged).
- The container is memory-capped and runs at low CPU priority, so a backup cannot push its host into swap. A run that
  meets one still going waits up to an hour for it, then fails.
- Regenerable data is left out: Immich thumbnails and transcodes, LibreChat's source checkout and search index,
  caches, logs, Home Assistant's crash dumps and its own backup files.

The B2 keys are one per host, each limited to the bucket and its own folder (`hestia/`, `atlas/`, `heracles/`, `prometheus/`, `daedalus/`), so one host cannot
touch the other's backups. They live on the workstation in `~/.config/rootiest/b2-backup.env` (mode 0600:
`B2_BUCKET` and `<HOST>_B2_KEY_ID`, `<HOST>_B2_KEY` for `HESTIA`, `ATLAS`, `HERACLES`, `PROMETHEUS` and `DAEDALUS`, and optionally `B2_S3_ENDPOINT`
when the bucket is not on `s3.us-east-005`); the installer copies each host's
own key into its `.env`. Since the switch to B2's S3 API (2026-11-09), restic's deletes hide files instead of removing
them, and the bucket's lifecycle rule deletes hidden files 30 days later. A host key may only carry file capabilities
(`listFiles`, `readFiles`, `writeFiles`, `deleteFiles`) and read-only bucket ones such as `listBuckets`: lifecycle and
other bucket settings apply to the whole bucket, so a key with any `write*Bucket*` capability could reach every host's
backups. Keys made in the web UI with "Read and Write" carry those, so make them with the B2 CLI (`b2 key create`).
The bucket has Object Lock on (since 2026-11-11) with a default retention of 30 days in governance mode: every file
version is locked for 30 days after upload, and no host key has `bypassGovernance`, so a stolen host key can hide its
own files but cannot destroy any version younger than 30 days. The lock never keeps data past the 6-month limit above:
a file is hidden only after it was uploaded, and the lifecycle rule waits 30 days from hiding. Versions older than 30
days are not locked, so a stolen host key can still delete those (its own, not the other hosts'). The second copy
(below) is the answer to that.

Daedalus's key (2026-12-28) has no `deleteFiles`, as the workstation's: a delete through the S3 API only hides a file, which `writeFiles` allows, so
pruning works and a stolen key destroys nothing at once. Make new host keys this way.

To add a host: create a B2 key limited to `<host>/` (`listBuckets,listFiles,readFiles,writeFiles`), add `<HOST>_B2_KEY_ID` and `<HOST>_B2_KEY` to the key file, copy
`hosts/atlas` to `hosts/<host>` and adjust its `job.env`, give the host a `backup_job` and its `backups` their `paths` in the manifest and
deploy it, then run the installer. Then add the host to `hosts_all` in `copy/copy.sh` and its two passwords to the copy's key file (below).

## The host's settings

Each run also takes what a rebuilt host needs from outside `~/docker`. `run.sh` mounts these folders read-only under `/host`, and they are in the
snapshot at that path. A folder that a host does not have is left out.

| Folder | Holds |
|---|---|
| `/etc` | ssh host keys and rules, firewall, fail2ban, network, sysctl, Docker's settings, systemd units, accounts and their password hashes |
| `/usr/local` (without `go`) | scripts and helpers installed by hand |
| `/var/spool/cron/crontabs` | every user's cron jobs |
| `/home/git` | Git over SSH |
| `~/.ssh` | the keys that may log in, and the jobs' own keys |
| `~/.config/hermes` | Hermes's identity key, tokens and the owner's approval keys |
| `~/.config/systemd/user`, `~/.local/bin` | user services and scripts |

`/stage/host/packages.txt` lists the packages installed by hand (`apt-mark showmanual`).

These are keys and tokens, so nothing is copied to another place on the host first: restic reads them where they are and encrypts them before they
leave. `~/.secrets` is left out on purpose (a master key there must not be stored beside the data it opens). To change the list for one host, set
`HOST_SETTINGS` in its `job.env`; an empty value turns it off.

To look at them, or to get them back:

```sh
./run.sh ls latest /host/etc
./run.sh restore latest --target /stage/restore --include /host/etc/ssh   # lands in stage/restore/host/etc/ssh
```

Put single files back by hand. Never lay an old `/etc` over a new system.

## The second copy

Every host's repository is copied once a week into a **second B2 account**, in US West (`us-west-004`), bucket `rootiest-backups-copy`,
one repository per host (`s3:https://s3.us-west-004.backblazeb2.com/rootiest-backups-copy/<host>`), each with its own password (hermes #224).
A separate account, not a second bucket: B2 sets the region per account, and one account problem (suspension, billing, a hijacked login or
master key) cannot reach both copies. No host key can reach it.

The bucket is set up as `rootiest-backups` is (Object Lock, 30 days governance by default, SSE-B2), except that its lifecycle rule deletes
hidden files after **22 days**, not 30. The copy forgets a few days later than the host does (its weekly run, up to 48 hours late), and 22 days
keeps the copy inside the 6-month limit above: 5 months, at most 9 days to the next copy run, 22 days hidden.

**How it runs:** `deploy/restic/copy/copy.sh` on the workstation, from a systemd user timer (`restic-copy.timer`, Sundays 03:00 UTC,
`Persistent=true`: a run missed while the laptop was off or asleep starts when it is back). For each host it:

1. initializes the copy on its first run, with `--copy-chunker-params` from the source, so the copy deduplicates as the source does;
2. `restic copy` from the host's repository: only snapshots the copy does not have, so only their new packs are uploaded;
3. `forget` with the hosts' retention (6 last, 7 daily, 4 weekly, 5 monthly), then `prune --max-unused 0`;
4. runs `verify.sh`, the hosts' weekly restore check ([Restore checks](#restore-checks)), against the copy, with the host's own services list
   (fetched from its `stage/job/services`; the last one fetched is used when the host does not answer).

It runs in the `restic-copy` image (`copy/Dockerfile`: restic 0.19 with sqlite3, jq and rclone). The source is read through restic's
`rclone:` backend because restic's `s3:` backend takes one `AWS_*` key pair, and the copy is in the other account. The source is read with
`--no-lock`: its key cannot write restic's lock files. A pack the host prunes during a copy fails that run, and the next one copies from
the snapshots that are left. The copy itself is locked as usual. Logs: `~/.local/state/restic-copy/copy.log`.

The result is recorded on Heracles as the Hermes job `restic-copy` (the workstation runs no Hermes): `copy.sh` runs
`hermes-job restic-copy -- sh -c 'exit <status>'` there over ssh, with its own key (below). A failed run shows at once. In the manifest the job has a schedule and a grace,
not a `max_age` ([tasks.md](tasks.md#cron-jobs)): from Sunday 03:00 UTC it is **pending** (a neutral row, no alert) until it runs, and stale
48 hours later.

After a host's copy and its restore check pass, `copy.sh` writes the time over ssh (its own key, below) to that host's `~/.local/share/hermes/restic-copy.json`
(`last_copy`, `last_copy_epoch`). The host's Hermes adds both fields to every backup report it serves, and the status page shows them under
each service: "Backup 4h · copy 3d · 50.4 MiB", amber when the backup is over 26 hours old or the copy over 9 days. A host whose copy fails keeps its
older time. The first check of a run opens the copy's config: restic's exit 10 (no repository) starts an init, and any other failure fails that host.

**Keys**, made with `b2 key create` (never the web UI), on the workstation in two files, mode 0600:

| Key | Account, bucket | Capabilities | File |
|---|---|---|---|
| copy | second, `rootiest-backups-copy` | `listBuckets`, `listFiles`, `readFiles`, `writeFiles` | `~/.config/rootiest/b2-copy.env` (`COPY_B2_KEY_ID`, `COPY_B2_KEY`) |
| read | first, `rootiest-backups` | `listBuckets`, `listFiles`, `readFiles` | `~/.config/rootiest/b2-copy.env` (`SOURCE_B2_KEY_ID`, `SOURCE_B2_KEY`) |
| prune | second, `rootiest-backups-copy` | the copy key's and `deleteFiles` | `~/.config/rootiest/b2-copy-prune.env` (`PRUNE_B2_KEY_ID`, `PRUNE_B2_KEY`), read only for step 3 |

`b2-copy.env` also holds `COPY_B2_BUCKET`, `COPY_B2_S3_ENDPOINT`, and per host `<HOST>_SOURCE_PASSWORD` (the host's own) and
`<HOST>_COPY_PASSWORD` (the copy's). Copy the `_COPY_PASSWORD`s into Vaultwarden too. The CLI's login to the second account is kept apart
from the first: `B2_ACCOUNT_INFO=~/.config/b2/account_info_copy uvx --from b2 b2 ...` (plain `b2` on the workstation is Boost.Build).

**What a stolen key can do:** without `deleteFiles`, the copy key cannot destroy a file version. It can *hide* files (B2 counts a hide as a
write, and restic needs it to remove its lock files), and the lifecycle rule would delete hidden files 22 days later. The weekly `restic check`
in step 4 fails as soon as packs are hidden, which leaves at least two runs to notice and unhide them with the master key.

**Its ssh key.** The job reaches the hosts over ssh three times: for a host's services list before its restore check, to note the copy time,
and to record the run on Heracles. The timer runs with nobody there to touch a security key, so the job has its own keys,
`~/.ssh/id_restic_copy` (ed25519) and `~/.ssh/id_restic_copy_pq` (ML-DSA-44+Ed25519 hybrid), both without a passphrase. The hosts ask two
different keys of every login as `rootiest`, one of them post-quantum, so the job presents both. `copy.sh` uses only these two, without
reading the ssh config (it takes the address and host key alias from it). On each host each key is held to
`deploy/restic/copy/remote.sh` by its `authorized_keys` line:
`restrict,from="<the workstation's tailnet address>",command="~/.local/share/restic-copy/remote.sh"`. That script answers `services`
(prints `~/docker/restic/stage/job/services`), `noted` (writes `restic-copy.json` from stdin, if it is a copy time and nothing else) and,
only where the command ends in ` record` (Heracles), `record <0-255>`. A stolen key can read the services lists and set a wrong copy
time or job result: it reaches no shell, file or port. `deploy/restic/copy/authorize.sh` makes the keys and installs them and the script on the hosts,
logging in as you (one touch each); run it again when `remote.sh` changes or the workstation's tailnet address does. To take the keys
away, delete the `restic-copy` and `restic-copy-pq` lines from each host's `~/.ssh/authorized_keys`.

**Install or update** on the workstation, after both key files exist and `authorize.sh` has run: `deploy/restic/copy/install.sh` (copies
the scripts to `~/.local/share/restic-copy`, builds the image, enables the timer). By hand:

```sh
~/.local/share/restic-copy/copy.sh                  # a full run, recorded on Heracles
~/.local/share/restic-copy/copy.sh atlas            # one host, not recorded
~/.local/share/restic-copy/copy.sh verify --dry-run
~/.local/share/restic-copy/copy.sh restic atlas snapshots
~/.local/share/restic-copy/copy.sh ssh atlas services   # what the job's key does on a host
```

To restore from the copy without the workstation: restic, the copy key (or the prune key) and the host's `_COPY_PASSWORD`:

```sh
export AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=… RESTIC_PASSWORD=…
restic -r s3:https://s3.us-west-004.backblazeb2.com/rootiest-backups-copy/atlas snapshots
```

## The workstation

The workstation backs up its home directory every night to a repository of its own in the same bucket, `rootiest-backups/<hostname>`
(`deploy/restic/workstation`). It uses the hosts' `backup.sh`, so SQLite copies and retention are the same; there is no Hermes on it, so what is
backed up is in two exclude lists instead of the manifest:

- `deploy/restic/workstation/excludes`: caches, package stores and build output, for any workstation.
- `~/.config/rootiest/workstation-backup.exclude`: this machine's own. Everything else under the home directory is in.

`run.sh` runs in a container as the user, with the home directory mounted read-only and no capabilities, from the systemd user timer
`workstation-backup.timer` (02:30 UTC, `Persistent=true`). Two things differ from a host:

- Files come and go while it runs. restic then saves the snapshot and exits 3; `PARTIAL_OK=1` makes that a warning in the log.
- A SQLite database in WAL mode that no program has open cannot be opened from a read-only mount. The log says it is `backed up as it is`; nothing is
  writing to it then, so the plain file is whole.

Once a week the run ends with `restic check --read-data-subset=1%`. A failed run shows a desktop notification; the log is
`~/.local/state/workstation-backup/backup.log`, and `last-success` beside it has the time of the last good run.

**The key** has `listBuckets`, `listFiles`, `readFiles` and `writeFiles` on its own folder, and no `deleteFiles`. Pruning still works: through the S3 API a
delete only hides a file, which counts as a write, and the lifecycle rule removes hidden files 30 days later. So a stolen key cannot destroy a backup at
once, but it can hide one: the weekly check fails then, and the files can be unhidden with the master key within those 30 days.

**Install:** `deploy/restic/workstation/setup.sh` once (makes the key and the password; needs the b2 CLI signed in), then `install.sh`, which is also how to
update. By hand, with `~/.local/share/workstation-backup/run.sh`:

```sh
run.sh                    # a backup now
run.sh snapshots
run.sh restore latest --target /stage/restore --include /home/me/projects/x   # lands in ~/.local/state/workstation-backup/restore
```

On a new machine: restic, any key that can read the folder, and the password from Vaultwarden.

## The passwords

Each repository password exists only in that host's `.env`. **Without it the backups cannot be read.** Copy each into
Vaultwarden:

```sh
ssh hestia 'grep RESTIC_PASSWORD ~/docker/restic/.env'
ssh atlas 'grep RESTIC_PASSWORD ~/docker/restic/.env'
ssh heracles 'grep RESTIC_PASSWORD ~/docker/restic/.env'
```

## Restore

On the host, `run.sh` with arguments runs restic in the same container, with the same mounts and `stage` at `/stage`:

```sh
cd ~/docker/restic
./run.sh snapshots                                     # list
./run.sh ls latest /home/rootiest/docker/vaultwarden   # browse
./run.sh restore latest --target /stage/restore --include /home/rootiest/docker/vaultwarden
```

The files land in `stage/restore/<original path>`. Databases are restored from their copies, not from the live paths:

- SQLite: `/stage/sqlite/<original path>`, for example `/stage/sqlite/home/rootiest/docker/vaultwarden/vw-data/db.sqlite3`.
  Stop the app, put the file back, delete any `-wal`/`-shm` beside it, start the app.
- SQLite dumped as SQL (`SQLITE_DUMP`): `/stage/sqlite/<original path>.sql`. Load it into a new file, `sqlite3 status.db < status.db.sql`, then
  put that back as above.
- Postgres: `/stage/dumps/<container>.sql` (`pg_dumpall`). Start the database container on an empty data directory,
  then `docker exec -i <container> psql -U <user> -d postgres < <container>.sql`.
- Mongo (LibreChat): `/stage/dumps/librechat-mongodb.archive`, restored with
  `docker exec -i librechat-mongodb mongorestore --archive --drop < librechat-mongodb.archive`.
- Home Assistant: stop it (`ha core stop`), restore `/var/lib/homeassistant/homeassistant` and `apps`, put the
  database copy back as `home-assistant_v2.db`, then start it.

If the host itself is gone, any machine with restic, the host's B2 key and its password can read the repository:

```sh
export AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=… RESTIC_PASSWORD=…   # the host's B2 key id and key
restic -r s3:https://s3.us-east-005.backblazeb2.com/rootiest-backups/atlas snapshots
```

The Hestia repository also holds the Home Assistant snapshots from before B2 (copied from Heracles, paths under `/ha`).
