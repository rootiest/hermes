# Icon tracking

Hermes checks that the icons a service shows are the current ones in [rootiest-icons](https://git.rootiest.dev/rootiest/rootiest-icons) (design: [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md), M2e). The same checks cover the service themes published beside them (`icons/themes/`: the generated stylesheets, an app's theme JSON, their fonts): a target whose `source` is under `themes/` is a theme target, and everything below applies to it as to an icon. The checks only **report**; a deploy is a person's command, `hermes icons deploy` ([below](#deploying), [rollout/backups-and-icon-deploys.md](rollout/backups-and-icon-deploys.md), M5f). A stale icon is not an outage, so it is **drift** (see [catalog.md](catalog.md)), never a `/problems` line or a status-page row.

## What it compares

A service lists its `icon_targets` in the [manifest](manifest.md#icon-targets): each names the upstream file (`source`) it should be a copy of, and either how to read the deployed one (`verify`: a file on the host, a file in a container, or a URL the service serves) or `record: true` for what cannot be read back.

- **Verified targets** are compared byte for byte: the SHA-256 of the deployed file against the SHA-256 of the upstream file. They need no record and cannot be forgotten.
- **Record targets** are compared with the deployment record a person made (`hermes icons mark`, next step): the hash of the upstream file as it was when it was deployed.

Each host judges only the targets of its own services (a target's `host`, default the service's home). Hermes reads the deployed file itself; there is no SSH.

## Upstream

Hourly, each host fetches for its sources the file's hash from `https://pages.rootiest.fyi/icons/<source>` and the newest commit that changed `icons/<source>` from Gitea's API, and keeps them in `state.db` (`icon_upstream`). The published files are public; the repository is private (since 2026-11-05), so the API requests carry the host's own read-only token (below, [Gitea token](#gitea-token)). **A failed fetch keeps the cache and never marks anything stale or missing**; only a clear 404 from the icons URL marks a file missing, and a fetch that works again clears it. Targets are judged every ten minutes from the cache, so a redeployed icon clears its finding soon.

## Findings

| Code | Severity | When |
|---|---|---|
| `icon-stale` | warn | the deployed bytes (or the recorded deployment) differ from upstream. The message says which commit changed it and when |
| `icon-unreadable` | warn | a `verify` target cannot be read (file or URL gone, container not running, not a regular file, over 8 MB) |
| `icon-missing-upstream` | error | the source file is not in rootiest-icons any more |
| `icon-unrecorded` | info | a `record: true` target has no record |
| `icon-untracked` | info | a service with a logo lists no icon targets (theme targets do not count) and gives no `icons_untracked` reason |

A target is `pending` (no finding) until its upstream file has been fetched once.

## The weekly digest

The witness (Heracles) sends one ntfy message a week for the whole fleet: every host's `icon-stale`, `icon-unreadable` and `icon-missing-upstream` findings, worst first, grouped by host. It reads them from the fleet view (each host's catalog drift carries its icon findings), so no host needs a new endpoint. Nothing is sent when every icon is current, and a host that could not be asked is named at the end since its findings may be missing. It is the `icon-digest` task ([tasks.md](tasks.md#icon-digest)), so it starts in `dry-run`: the plan it would send is recorded and can be read before the first real message. The ntfy credentials come from the witness's `notify.ntfy_env` ([manifest.md](manifest.md#notify)); `hermes tasks plan icon-digest` shows the message's findings without sending.

## Commands

```
hermes icons check [--manifest FILE] [--json] <rootiest-icons checkout>   every declared icon and every target source exists in a checkout
hermes icons refresh [--host H] [--manifest FILE]                         fetch upstream for this host's files now
hermes icons status  [--json] [--host H] [--manifest FILE]                judge this host's targets now from the cache; exit 1 on a warning or error
```

## Records

A `record: true` target is one Hermes cannot read back (a logo uploaded in a service's UI with no URL that serves it). A person states the deployment once, and Hermes then tells when upstream has moved on:

```
hermes icons mark files --target color/rootiest-files.svg --commit 4f1c2d8 [--checkout ~/projects/rootiest-icons] [--note "set in the UI"]
hermes icons mark --baseline --as-of 2026-10-16T23:59:59Z [--force]
```

`mark` stores `{service, source, sha256, source_commit, deployed_at, note}` on the host that carries the deployment, where the hash is of the **upstream file as it was at that commit** (read from the checkout when one is given, else from Gitea): so "did the source change since" is the same question as for a verified target. Without `--commit` it uses the file's newest commit upstream (right after deploying the latest). `--target` can be left out when the service has one record target; a service with only verified targets is refused (it needs no record). Marking again replaces the record.

`--baseline` records **every** record target of this host as current as of a moment: the file as of the last commit that touched it at or before then, **not today's head**, so an icon edited after that moment reads stale. Targets that have a record are kept unless `--force`; a file that did not exist yet is reported as an error and left alone.

`GET /v1/icons` serves the same report ([api.md](api.md)); the findings are also in the catalog's drift.

## Gitea token

rootiest-icons is private, so Gitea's API answers 404 to a request without a token. Each host that tracks icons (Atlas, Heracles, Hestia, Prometheus)
keeps its own token in `~/.config/hermes/gitea-token`, mode 0600: a token of the Gitea user `hermes`, a restricted account that can read only the
repositories it is added to (rootiest-icons, read access), with the `read:repository` scope, named after the host (`atlas`, `heracles`, ...) so one
host's token is revoked alone ([security.md](security.md)). For Hermes to read another repository, add `hermes` to it as a reader: the same tokens
cover it. It is read on each request, so a new token needs no restart, and it is sent to Gitea's API only, never to
`pages.rootiest.fyi`. On a workstation, `HERMES_GITEA_TOKEN` takes its place. A file that group or others can read is refused.

Without a token the hashes and `hermes icons deploy` still work (they read the published files); the newest commit of a changed file stays unknown (a
finding loses its explanation, not its verdict), and `hermes icons mark` needs `--checkout` (it reads old versions of a file from Gitea otherwise). Each
refresh then logs one line, `the newest commit of N file(s) is unknown`, with the reason (for a missing token, that Gitea answered 404 to a request
without one), and `mark`'s errors say the same. `hermes icons refresh` prints that line too, so it is the check after installing a token.

## Deploying

```
hermes icons deploy SERVICE [--target SOURCE] [--apply] [--force] [--backup-dir DIR] [--manifest FILE] [--host H]
```

Without `--apply` it prints the plan (each target: `current`, `would replace` with the old and new SHA-256, or `refused` and why) and changes
nothing. With it, each stale target (each one, with `--force`) is:

1. fetched from `https://pages.rootiest.fyi/icons/<source>`;
2. backed up: the deployed bytes, read as `verify` reads them, into the run's folder;
3. written by its adapter;
4. read back: bytes that differ from the published file fail the run, which names the folder with the old ones.

| `verify` | Adapter | Runs |
|---|---|---|
| `file` | written in place through a temporary file (the old file's mode is kept; its folder must exist) | on the target's host |
| `container` | the path is mapped to the container's bind mount and written there (Kutt's `custom/`); no bind mount: refused | on the target's host |
| `url` on Pocket ID's API, on a `pocket-id` hostname: v2's `/api/oidc/clients/<id>/logo` and `/api/application-images/<kind>`, or v3's `/api/clients/<id>/logo` and `/api/application-assets/<kind>` | uploaded as `rid.sh` does: POST for a client's logo, PUT for an application image; v2 takes it at the URL it is read at, v3 under `/api/admin/` (`/api/admin/clients/<id>/logo`, `/api/admin/application-assets/<kind>`). The manifest names the read URL of the version that runs (rootiest-infra #350) | wherever `ROOTIEST_ID_API_KEY` is set: the workstation, with `--manifest` |
| any other `url` (the hub's images) | none: a release of its own (rootiest-hub `docs/deploy.md`) | verified only |

A file or container target of a service in a failover group is written only on the host that serves the group now (`hermes placement`): a
file written where the group is not served would be replaced by the failback. A `record: true` target is refused (deploy it by hand, then
`hermes icons mark`).

**The record.** Each applied run makes a folder, `<time>-<service>`, under `--backup-dir` (on a host `~/.local/share/hermes/icon-backups`,
which the restic job backs up; on the workstation `~/projects/rootiest-icons/backup`): the old files at their paths (`file/...`,
`container/<name>/...`, `url/<host>/...`) and `deploy.json` (per target the source, where, adapter, old and new SHA-256, the upstream commit
and the result). To roll back, copy a file back from there (or upload it again with `rid.sh`). Files a service needs in a shape of
its own (Vaultwarden's 290×60 logos, Kutt's `favicon-196x196.png` and `logo.png`) are published by rootiest-icons under `services/<service>/`
and are targets like any other.

## What is stored

`state.db` holds `icon_upstream` (a rebuildable cache) and `icon_records` (not rebuildable: they are why the database is in the restic backups, see [backup.md](backup.md)).
