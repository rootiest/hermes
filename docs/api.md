# API and the daemon

`hermes run` is the daemon. It scans Docker and the host every 15 seconds and again, after a two-second quiet period, whenever Docker
reports a container event, and serves the result over HTTP/JSON. Reads come from memory, never from a fresh scan. A scan that fails keeps
the previous view. Design: [design.md](design.md), section 5.

```sh
hermes run [--manifest FILE] [--host NAME] [--docker SOCKET] [--listen ADDR] [--interval 15s]
```

- It listens on **this host's tailnet address** from the manifest, port **8421** (a placeholder, see design.md section 13). If the address
  does not exist yet (at boot, before Tailscale is up) it retries every five seconds while scanning continues.
- `--host` is found from the tailnet address by default. `--listen` overrides the address (tests, local checks).
- `SIGTERM` or `SIGINT` shuts down cleanly.

## Who may call

The listener binds only the tailnet address, so a connection can only arrive over the tailnet. Who the caller is depends on the manifest:

- **With an `access` block** (the intended setup, `tag` and `owner`): the daemon asks tailscaled who is behind the connection (`whois` on the local API
  socket, `--tailscale-socket`, open to any local user) and **fails closed**, so anything doubtful is refused with `403`:
  - a node carrying the access tag **and** an address that is a manifest host's tailnet address is that **host**;
  - an untagged node owned by the owner's login is a **device** (the manifest's `devices` list is not used in this mode), and so is a node carrying
    one of `device_tags` and not the access tag (a machine of the owner's that is tagged belongs to the tag, not to the owner: Talos under `tag:server`);
  - another tag, another owner, a tagged node that is not a manifest host, a node the tailnet does not know, or tailscaled being unavailable are all refused.
- **Without it**: the manifest's hosts and `devices` are admitted by their tailnet addresses (the earlier mode, kept as the way back).

Only `/healthz` is open. The startup log says which mode is in use. Tag and ownership are the tailnet's facts, so a stolen address on another node does
not help, and an untagged or differently owned machine cannot read anything. There are no write endpoints yet; any that come will require the tag mode.

## Endpoints

| Endpoint | Meaning |
|---|---|
| `GET /healthz` | `200` with version and scan age once a scan has succeeded, `503` before |
| `GET /v1/host` | This host's facts |
| `GET /v1/services` | Compose and declared services on this host. `?all=1` adds lone containers (CI job containers are only ever in the full snapshot) |
| `GET /v1/services/{id}` | One service, `404` if it is not on this host |
| `GET /v1/drift` | Findings from [catalog.md](catalog.md). `?all=1` adds the info-level ones |
| `GET /v1/snapshot` | This host's whole view (snapshot plus drift): what peers fetch |
| `GET /v1/tasks` | This host's maintenance tasks ([tasks.md](tasks.md)): whether the kill switch is on, and for each task its configured and effective mode, schedule, next run, whether it is running and its last run (status, summary, objects, bytes). A host with no tasks answers an empty list. `jobs` lists the cron jobs Hermes watches ([tasks.md](tasks.md#cron-jobs)): name, `state` (`ok`, `failed`, `stale` or `waiting`), `max_age`, the last run and its exit code, the last success, and the `/problems` line if there is one |
| `GET /v1/icons` | This host's icon tracking ([icons.md](icons.md)): `targets` (service, source file, how it is looked at, `state` `current`, `stale`, `unreadable`, `unrecorded`, `missing-upstream` or `pending`, the deployed and upstream hashes), `untracked` services, the drift `findings` (also in the catalog's drift), `fetch_errors` for upstream files whose last fetch failed (the cache is kept), and when upstream was last fetched and the targets last judged. A host that tracks no icons answers an empty report |
| `GET /v1/placement` | Who serves each failover group ([m4.md](m4.md), M4a), as this host last heard it: `marker` (this host's own promoted marker, `path` and `present`, when it has one: that of the first group it is first backup of), `markers` (the marker of **each** group it is a backup of, first or later, `group`, `path`, `present` and `since`, when the promotion began as the marker says: a host can back up two groups, [m4f.md](m4f.md), and a group have two backups, [m4g.md](m4g.md)), and per group its `home`, `backups`, `decider`, `owner` (`""` before anything is heard), `promoted`, `epoch` (one more at every change of owner), `since`, `reason`, `heard` (when the owner last said it holds the group, or, at home, when the first backup last said it does not) and `stale` (that was more than 5 minutes ago, or never), `words` (each backup's last word: `host`, `present`, `since`, `heard`; the owner is the backup with the marker, of two the newer promotion), and its `services` (`adopted` marks one the adoption rule put there); `uncovered` lists the services left out for want of a copy. Read-only. A host whose manifest has no groups answers an empty list |
| `GET /v1/reach?target=<host>` | The second opinion ([m4.md](m4.md), M4d): whether this host reaches `target`, another host of the manifest, with `tailscale ping` now: `{host, target, reachable, at}`. **Only a host** may ask (a device gets 403), only about another host of the manifest (anything else 400); a result is reused for 20 s, so it cannot be used to send pings in a loop |
| `GET /v1/edge?target=<live target>&host=<host>` | A witness's view of an edge ([flip.md](flip.md), step 2): whether this host gets an answer under 400 from `host`'s public address for the live target's `check`: `{host, target, edge, serves, status, at}`. The URL and the address are this host's manifest's, never the caller's. **Only a host** may ask, only about a live target and one of its hosts (anything else 400); a result is reused for 20 s |
| `GET /v1/edge?group=<group>` | A witness's view of a failover group's home ([flip.md](flip.md), step 4): whether anything answers this host (a 5xx too, as the decider's http check) for the group's `check.url` at the home's public address: `{host, group, edge, serves, status, at}`. The URL and the address are this host's manifest's. **Only a host** may ask, only about a group with a check (anything else 400); a result is reused for 20 s |
| `GET /v1/lend/<service>`, `.../<gen>/<name>`, `.../tree/<name>`, `.../tree/<name>/file?path=` | A failback's lending window ([m4.md](m4.md), M4d E3): the same answers as `/v1/replica`, from the backup's standby copies, while the failback plan has a window open, and **only for the group's home** (anyone else, and anything outside a window, gets the same 403). Served by the hosts that are a backup of some group |
| `POST /v1/failover/receive` | A failback's receive ([m4.md](m4.md), M4d E3c): a backup asks the group's home to take its data back. Body `{"group": "a", "ref": "<the backup's plan id>"}`. **Always signed** by the calling host's key (`Hermes-Signature`): unlike `/v1/notify`, a host without keys is not let through, and a host that cannot check signatures refuses. Only a backup of a group this host is the home of, and that has a `receive` block; anyone else gets 403. Answers 202 with `{"plan", "status", "done", "steps", "error"}`; the plan runs in the background. Asking again with the same ref is the same plan: it is resumed when a restart interrupted it, and once it has ended its end is reported |
| `GET /v1/failover/receive/<group>/<ref>` | How that receive stands, for the backup that asked: `starting`, `running`, `done`, `undone` (it failed before the home served and put the home's data back: the backup starts its copies again), `failed` (after the home served, or an undo failed: a person looks), `refused` (it could not start: the kill switch, another plan of the group), or `unknown` |
| `POST /v1/failover/quiesce` | A drill of a real group ([m4.md](m4.md), M4e): a backup asks the group's home to stop its services (`"action": "stop"`, the first steps of a receive and nothing else: no data is touched) or to start them again (`"start"`). Body `{"group": "b", "ref": "<a plain name>", "action": "stop"}`. **Always signed** and allowed for the same callers as a receive. Answers 202 with the plan's status; the plan (`<group>-quiesce-<ref>` or `<group>-unquiesce-<ref>`) runs in the background, and asking again with the same ref and action is the same plan |
| `GET /v1/failover/quiesce/<group>/<ref>?action=stop\|start` | How that plan stands, as a receive's status |
| `POST /v1/update/sync` | An update of the home ([m4.md](m4.md), "Updating the home"): the group's home, having updated a service, asks the group's first backup to pull the images the home runs now, as `hermes update services --sync-standby` does. Body `{"group": "a"}`. **Always signed**, and allowed only for the group's home on its first backup. Answers 200 once the pulls are done, with the sync's plan (each image `match`, `synced`, `failed`, ...); 409 with the reason when the sync must not run now (the kill switch, the group not idle) |
| `POST /v1/act` | A notification button pressed ([notify.md](notify.md), actions; [m4.md](m4.md), M4d E4d). Body `{"token": ...}` (the ntfy button) or the form field `token` (the confirmation page, which gets a page back). **Only the owner's devices** may press (a host gets 403). The token is checked (signed with a key the manifest lists for its issuer, not expired, for this host, never used: it is used now) and its operation runs; an operation this host does not run is refused before the token is used. 200 `{"done": ...}`; 400 invalid or expired, 409 already used, 421 for another host, 422 refused by the operation. The only operation is `failover.answer` (Allow or Reject for a failover request, recorded on the decider) |
| `GET /v1/act/confirm?token=...` | The page a signed link opens (for a channel without buttons): it names the operation and asks, with one button that posts the token to `/v1/act`. Opening it does nothing and does not use the token, since links are prefetched. The owner's devices only |
| `GET /v1/replica` | What this host snapshots for the fallbacks of its services ([m3.md](m3.md)): per service the newest generation, the stamp it was taken for and when. A host with none answers an empty list |
| `GET /v1/replica/<service>` | The newest generation's index: the databases in it with their sizes and SHA-256, and any that could not be snapshotted. **Only a host the manifest lists in the service's `replica.to`**; everyone else (devices included) gets the same `403`. `503` before the first snapshot |
| `POST /v1/replica/<service>/now` | A generation taken now, whatever the schedule: a planned move's last copy from the stopped home ([m4f.md](m4f.md), P2). **Signed**, and only by a host in the service's `replica.to`; `200` with the new generation's index, `409` with it when a subject could not be snapshotted |
| `GET /v1/replica/<service>/<gen>/<name>` | One snapshot, as a file (`Range` supported), with its hash in `X-Hermes-SHA256`. Same access rule; `404` for a generation that has been dropped |
| `GET /v1/replica/<service>/tree/<name>` | A directory tree of the service as it is now: every entry with type, size, mode, mtime and sha256, the manifest's excludes applied. Same access rule |
| `GET /v1/replica/<service>/tree/<name>/file?path=<rel>` | One file of that tree (`Range` supported, hash in `X-Hermes-SHA256`). Only a file in the manifest last served; `404` otherwise |
| `POST /v1/notify` | **The one write endpoint before M4** ([notify.md](notify.md)). Sends a notification: `{severity, title, body, key, route, tags, no_dedupe}`, answered with a receipt (`status` `delivered`, `suppressed`, `queued`, `rate-limited` or `failed`, the route and each attempt). Only a host the manifest names may post (a device, the owner's included, and an unknown caller get the same 403); `source` is pinned to the caller (`<host>` or `<host>/<component>`); a host may post 60 a minute. A message with `relay: true` and the `id` its first host gave it is what another host sends when it could not: it is sent from here only, never queued, logged or passed on, and answered `502` when no notifier here took it. A host with no notifiers answers 403 |
| `POST /v1/status/notify` | A notification asked for by `hermes status post --notify yes` on one of the owner's devices ([status-messages.md](status-messages.md)). Body `{severity, title, body}`; anything else a notification can carry is ignored, and an unknown field is 400. Only a device of the manifest, with the status page's token as `Authorization: Bearer` (anything else 403, as is a host with no notifiers or no `status_page`). `source` is pinned to `<device>/status`; a device may post 60 a minute. Answers 200 with a receipt, as `/v1/notify` does; a send still going after 8 s is queued on this host |
| `POST /v1/status/mattermost` | The Mattermost command that writes on the status page ([status-messages.md](status-messages.md)). Mattermost's form post, with `token`, `user_id` and `text`. Only the host a mattermost notifier names as its `server`, with the slash command's token (anything else 403), for a user that notifier lists (anyone else is told so, ephemerally). Answers `{response_type: "ephemeral", text}`. A host whose manifest has no `status_page.command_secret` answers 403 |
| `GET /v1/fleet` | Every host in the manifest. This host's view is live; each peer is queried (3 s) and shown with its age. A peer that does not answer shows its **last-known view** with `stale: true` and the error, or no view if it has never answered since this daemon started. `age_seconds` is the age of the view's scan, or **-1** when there is no view |
| `GET /v1/events` | Server-sent events: `event: scan` with `{taken_at, services, drift}` after every scan, a keep-alive every 25 s |

Responses are JSON with `Cache-Control: no-store`. Errors are `{"error": "..."}` with the right status code.

## Not yet

Persisting the fleet cache across restarts, the action endpoints (promote, failback, hold, drill, flip, prune), and metrics.
