# hermes compose

Checks this host's Compose projects against the compose standard (rootiest-infra `docs/compose-standard.md`, which defines the rules and their ids).

```
hermes compose check [--manifest F] [--host H] [--json] [--daemon-json F] [<project dir>...]
```

With no folders it checks every entry of `~/docker`, plus the rules about the host as a whole: `C1` (a service of this host keeps its project
outside `~/docker`), `C3` (an entry that is neither a project, one of the host's `support_dirs`, nor `.retired/`) and `H1` (`/etc/docker/daemon.json`).
Given folders, it checks only those.

Output is one line per finding, errors first: `<rule> <level> <project>[/<compose service>] <detail>`. Exit 0 when there is no error (warnings
are allowed), 1 when there is one, 2 when it could not check (no manifest, an unknown host).

It reads file names, modes and Compose files only. It never opens an `.env` file, and a finding names keys, never what they hold.

```
hermes compose trim [--keep N] [--dry-run] [<project dir>...]
```

Keeps the newest 10 copies (`--keep`) of each file in every project's `.bak/` (all of `~/docker`, or the folders given) and removes the older
ones, printing each. Only regular files named `<file>.<YYYYMMDDHHMMSS>` count, as the standard names them (C5); anything else in `.bak/` (an
older name such as `catalog.json.bak-heartbeat`, a folder, a symlink) is left for a person, since its age cannot be read from its name. Folders
whose name starts with a dot (`.retired/`) are not projects and are not trimmed. `--dry-run` removes nothing. The daemon does the same on its own
(below); run it by hand to see what it would do. Exit 0 done, 1 a folder could not be read or a copy removed, 2 bad usage.

```
hermes compose perms [--dry-run] [--json] [--manifest F] [--host H] [<path>...]
```

Hands files, folders and symlinks under `~/docker` back to the owner after another account created or replaced them. An edit that writes a
temporary file and renames it over the old one (`sed -i`, most editors, `scp`) leaves a new file owned by the editing account (the `agents`
user), with that account's umask and the folder's default ACL: an env file then breaks `K2`, and the file is no longer the owner's. The owner
cannot `chown` a file it does not own, so Hermes, running as the owner (for `agents`, through its `sudo` wrapper), chowns them as root in its
helper container (`alpine`, `chown -h`, `~/docker` mounted alone), then sets each one's mode and ACL as their new owner. Everything is changed
in place: the content, times and inodes stay, so a container that bind-mounts a file or folder keeps it.

- **Whose entries.** Those owned by one of the host's `secret_readers` (the `agents` user): files, folders (with what is in them, even when
  the owner could not read them before) and symlinks, `.git` included. The owner's own env files that break `K2` are tightened in place.
  Entries of any other account (root, a container's user) are left alone.
- **Rights.** Every account keeps the rights it had: the old owner gets them as a named ACL entry, other named entries stay, and the owning
  group, which is now the owner's, gets only what others already had. Setuid is dropped; a folder keeps setgid and sticky. Nothing gets a
  right it did not have.
- **Env files** that `K2` judges (in a project's folder or its `.bak/`, not `.env.example`) are also made private: the owner, and the
  `secret_readers` that had a right, only. A `.env` written by `agents` comes out `0660` (owner and `agents` read-write, nothing else).
- **Limits.** Symlinks are never followed: entries are listed through Go's `os.Root`, so nothing outside `~/docker` is reached, and the
  chown does not follow a final symlink. An entry replaced between the listing and the chown is reported for the next run. It needs Docker
  and the helper image; without them nothing is changed and it exits 1.
- **Paths** are relative to `~/docker`, or absolute under it; `/home/agents/docker/...` (the `agents` user's link) stands for the same files.
  None means all of `~/docker`. `~/docker` is the owner's home from the account database, never `$HOME`. Flags may come before or after the
  paths (`hermes compose perms pds --dry-run` is a dry run).
- It reads no file's content.

It prints each entry (`reowned`, `tightened` or `skipped`, its kind, the mode before and after; with `--dry-run`, `would be ...`), then checks
the projects it touched and prints any `K2` finding left. Exit 0 when everything is the owner's and `K2` passes, 1 when an entry was skipped,
the chown failed or `K2` still fails, 2 when it could not run. A dry run cannot look into a folder the owner cannot read yet.

Run it right after editing in `~/docker`: the daemon tells only an error two checks in a row find (below), so a fix within about ten minutes
sends no notice.

## Rules checked

| Rule | Level | What it looks at |
|---|---|---|
| `C1` | error | The folder is not in `~/docker`, or a manifest service on this host has its `compose` elsewhere |
| `C2` | error | The folder name is not lowercase kebab-case |
| `C3` | error | Entries of `~/docker` that are neither projects nor `support_dirs` |
| `C4` | error | No manifest service on this host has `compose: docker/<folder>` |
| `C5` | error | Copies kept beside the files: `*.bak*`, `*.old`, `*.orig`, `*.pre-*`, `*.backup*`, `*.prev`, `*.save`, `*~` (they belong in `.bak/`; a copy of an env file must also be `0600`). A dotfile such as `.pre-commit-config.yaml` is not a copy |
| `F1` | error | No `compose.yaml`, or another Compose file name (`docker-compose.yml`, `compose.yml`, ...) |
| `F2` | error | The first key of `compose.yaml` is not `name: <folder>` |
| `F3` | warn | `compose.yaml` does not start with a comment |
| `F4` | error | A `version:` key |
| `F5` | error | A git checkout of upstream with tracked files changed or deleted in place |
| `S1` | error, warn | An image with no tag or a floating one (`latest`, `stable`, `lts`, ...): error. A major- or minor-only tag (`postgres:16`): warn. Images with `build:`, a digest, a `${VAR}` or from `git.rootiest.dev` are not checked |
| `S2` | error | `restart` other than `unless-stopped` (`"no"` is allowed, for one-shot services) |
| `S3` | warn | `container_name` unset, or not `<project>` or `<project>-<service>` |
| `S4` | warn | No `healthcheck` (one-shot services excepted) |
| `S5` | warn | A `logging:` block |
| `S6` | warn | No `mem_limit` (or `deploy.resources.limits.memory`) on a host with `ram_mb` of 2048 or less |
| `K1` | error | An `environment` key that looks secret (`TOKEN`, `SECRET`, `PASSWORD`, `KEY`, `SALT`, ...; not `..._URL`, `..._PATH`, `..._FILE`, ...) with a literal value |
| `K2` | error | An env file other than `.env` and `.env.example`, or an env file (also in `.bak/`) readable by others than its owner and the host's `secret_readers` (through an ACL: the owning group and named groups get nothing) |
| `D2` | error | A volume source under `/home/`, `~` or `$HOME` |
| `D3` | warn | A named volume a service mounts, once the project's files are merged as Compose merges them (by container path; `!override` and `!reset` replace the list). A top-level declaration no service mounts (upstream's, its path pointed at a folder by `compose.override.yaml`) is not one |
| `N2` | error | A published port bound to every interface, unless the port is in one of the project's services' `public_ports` |
| `H1` | warn | `daemon.json` missing, a log driver other than `json-file` or `local`, no `max-size`/`max-file`, or `live-restore` off |

Compose services are read merged from the files Compose loads: the `include:`d files, `compose.yaml`, then `compose.override.yaml` (a key in a
later file replaces the whole key). Files git tracks from upstream are exempt from the file rules (`F5` covers them).

Not checked: `D1` (whether data is a relative bind mount: `D2` and `D3` catch the common breaks), `N1` (needs to know which services are web
apps) and `H2` (`hermes drift` reports it as `unmanaged-container`).

## Exceptions

A rule that a project cannot meet is excused in the manifest, beside the service, with a reason (`hermes manifest check` rejects an unknown rule
or an empty reason). `service` narrows it to one Compose service:

```yaml
services:
  dockge:
    compose: docker/dockge
    compose_exceptions:
      - {rule: D2, reason: "Dockge needs the stacks folder at the same path inside and outside its container"}
      - {rule: S2, service: agent, reason: "..."}
```

A host's `compose_exceptions` excuse a rule for every project on it, and the host-wide `H1`. An `H1` finding names the part of `daemon.json`
it is about in place of a Compose service (`log-driver`, `log-opts`, `live-restore`, `file`), so `{rule: H1, service: log-driver, reason: ...}`
excuses the log driver alone and still reports live-restore. Its `support_dirs` list what `C3` allows besides
projects, and its `secret_readers` the accounts `K2` lets read env files through an ACL ([manifest.md](manifest.md), Host).

With an ACL, a file's group mode bits are the ACL's mask, not the owning group's rights, so a `.env` shared with `agents` shows as `0660`.
`K2` then reads the ACL itself: the file passes when others get nothing, the owning group and every named group get nothing, and each named
user with any right is the file's owner or one of `secret_readers`. A file with no ACL is judged by its mode bits, as before.

## In the daemon

`hermes run` runs the same check a minute after it starts and then every 10 minutes, each time first trimming `.bak/` as `hermes compose trim`
does (it logs each copy it removes), and adds the findings to this host's drift
(`hermes drift`, `GET /v1/drift`, `fleet.sh drift`) as `compose:<rule>`, with the project as the service and the Compose service as the container.
An error of the standard is drift at `warn` (it is reported, it does not page); a warning is `info` (shown with `--all`).

Errors that were not there before, and that two checks in a row find (10 minutes apart), send one `notice` (`<host>: N new compose standard
error(s)`), at most one a day per host; new errors found within the day wait for the next notice. An error gone by the second check (an edit
fixed with `hermes compose perms`) is never told; it is still drift while it lasts. What has been told is kept in `~/.local/share/hermes/compose-check.json`, so a restart does not send it
again. The first run on a host notifies nothing: the errors already there are known (the standard's phase 3 list). An error that is fixed and
comes back is new again. Delete the file to take the current errors as known again.
