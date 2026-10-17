# Icon tracking

Hermes checks that the icons a service shows are the current ones in [rootiest-icons](https://git.rootiest.dev/rootiest/rootiest-icons) (design: [m2.md](m2.md), M2e). It only **checks and reports**; nothing is deployed. A stale icon is not an outage, so it is **drift** (see [catalog.md](catalog.md)), never a `/problems` line or a status-page row.

## What it compares

A service lists its `icon_targets` in the [manifest](manifest.md#icon-targets): each names the upstream file (`source`) it should be a copy of, and either how to read the deployed one (`verify`: a file on the host, a file in a container, or a URL the service serves) or `record: true` for what cannot be read back.

- **Verified targets** are compared byte for byte: the SHA-256 of the deployed file against the SHA-256 of the upstream file. They need no record and cannot be forgotten.
- **Record targets** are compared with the deployment record a person made (`hermes icons mark`, next step): the hash of the upstream file as it was when it was deployed.

Each host judges only the targets of its own services (a target's `host`, default the service's home). Hermes reads the deployed file itself; there is no SSH.

## Upstream

Hourly, each host fetches for its sources the file's hash from `https://pages.rootiest.fyi/icons/<source>` and the newest commit that changed `icons/<source>` from Gitea's public API, and keeps them in `state.db` (`icon_upstream`). **A failed fetch keeps the cache and never marks anything stale or missing**; only a clear 404 from the icons URL marks a file missing, and a fetch that works again clears it. Targets are judged every ten minutes from the cache, so a redeployed icon clears its finding soon.

## Findings

| Code | Severity | When |
|---|---|---|
| `icon-stale` | warn | the deployed bytes (or the recorded deployment) differ from upstream. The message says which commit changed it and when |
| `icon-unreadable` | warn | a `verify` target cannot be read (file or URL gone, container not running, not a regular file, over 8 MB) |
| `icon-missing-upstream` | error | the source file is not in rootiest-icons any more |
| `icon-unrecorded` | info | a `record: true` target has no record |
| `icon-untracked` | info | a service with a logo lists no `icon_targets` and gives no `icons_untracked` reason |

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

## What is stored

`state.db` holds `icon_upstream` (a rebuildable cache) and `icon_records` (not rebuildable: they are why the database is in the restic backups, see rootiest-hub `docs/backup.md`).
