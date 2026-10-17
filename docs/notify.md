# M3.5: one notification function

Status: **plan, direction agreed with the owner on 2026-10-16** (decisions at the end; the open questions are not yet settled). Part of [design.md](design.md), section 12, between M3 and M4. Nothing in this document is built yet. The name "M3.5" is provisional.

**Goal:** every alert and every question Hermes raises goes out through **one function in the binary**, with the ways to reach the owner (ntfy, MQTT, Mattermost) declared once in the manifest, each with failover addresses. Any host can fire a notification, and any host can ask another to. Nothing else sends notifications directly, so a change to how alerts work is one code change, rolled out with the binary, and one page of documentation.

**Why before M4:** the controller needs it (witness-silence questions, failover announcements, the approval buttons, "a flip is happening" notices), and the M4 simulator can assert on a fake notifier instead of real ntfy. It is also small and testable on its own, so it can be proven on the existing alerts (the M2 icon digest, the bash scripts) before the controller depends on it.

## What exists today

- Most Atlas and Heracles scripts post their own ntfy alert with `curl`. The token sits in an env file on the host (`docker/standby/ntfy.env`); only Heracles has a publish-only token.
- M2 plans a per-host `notify: {ntfy_env: <path>}` block, used by the witness only for the weekly icon digest ([m2.md](m2.md), section "Icons"). **That block is a stopgap**: M2 ships it as planned, and this milestone replaces it (see Migration).
- The approvals design ([design.md](design.md), section 6) reuses the existing ntfy Allow/Reject buttons and the MQTT / Home Assistant channel through an adapter.
- The API is read-only ([api.md](api.md); [m2.md](m2.md) rule 9 keeps it so until M4). The Tailscale identity check that must precede any `POST` has been on since 2026-10-16.

## Design

### Layers

1. **`notify.Send(message)`**, a Go package every part of the binary calls: tasks, the heartbeat, the future controller, the icon digest.
2. **`hermes notify`**, a CLI over the same function, so bash scripts and humans use the same path: `hermes notify --severity warn --title "..." --body "..." --key caddy-sync`. It sends from the host it runs on; it does not need the daemon.
3. **`POST /v1/notify`**, so a host can ask another host to send. It exists for hosts that cannot run Hermes (Talos, HAOS), for scripts that would rather call a peer, and as the last resort when this host's own channels are all down (see Delivery).

### The message

| Field | Meaning |
|---|---|
| `severity` | `info`, `warn` or `critical`. Picks the route |
| `title`, `body` | The text |
| `key` | Optional dedupe key: the same key inside its window is suppressed, and counted |
| `route` | Optional: name a route instead of using the severity's |
| `actions` | Optional buttons (label and a URL to `POST`). The send path only carries them; acting on a press is M4 (design.md section 6) |
| `tags` | Optional: an icon or emoji hint, mapped by each notifier kind |

The **source host is never taken from the message**: for the API it is the caller's node name from the Tailscale identity check, for the CLI and the library it is this host. A caller cannot claim to be another host.

### Manifest

Sketch only; names and defaults are settled when the manifest PR is written.

```yaml
notifiers:                       # how to reach each channel; addresses only, never a secret
  ntfy:
    kind: ntfy
    topic: rootiest-alerts
    endpoints: [https://ntfy.example.org, http://100.64.0.5:8080]   # tried in order
    secret: ntfy-token           # the NAME of a secret, resolved on each host
  mqtt:
    kind: mqtt
    topic: rootiest/alerts
    endpoints: [mqtt://100.64.0.5:1883, mqtt://100.64.0.8:1883]
    secret: mqtt-login
  mattermost:
    kind: mattermost
    endpoints: [https://chat.example.org]
    secret: mattermost-hook      # the incoming-webhook id is the secret

notify:
  routes:                        # severity -> notifiers, in order
    info:     {notifiers: [ntfy],                      deliver: first}
    warn:     {notifiers: [ntfy, mattermost],          deliver: first}
    critical: {notifiers: [ntfy, mqtt, mattermost],    deliver: all}
  dedupe: {window: 1h}
  rate:   {per_key: 1/10m, global: 30/h}
```

- **`deliver: first`** tries the notifiers in order and stops at the first that accepts the message (channel failover). **`deliver: all`** sends to every one and counts a success if at least one accepted (for the messages that must not be missed).
- **Endpoint failover** is inside one notifier: its `endpoints` are tried in order, each with a short timeout, and the next is tried when one refuses or times out. This matters because ntfy and MQTT themselves run on hosts Hermes manages: the channel that reports a failure must not be assumed to survive it.
- Notifier kinds are adapters behind one small interface (`Send(ctx, endpoint, secret, message) error`). Adding a kind is one adapter plus its tests; nothing else changes.

### Secrets: a key on every host

Every host holds the credentials for every notifier, so any host can send for itself in a real emergency (the witness down, the tailnet partitioned, the host that runs ntfy gone) without depending on a peer being reachable.

- The manifest holds the secret's **name**. Each host has a mode-`0600` secrets file (path in the host's block, default `~/.config/hermes/notify.secrets`, one `name=value` per line). It is never in git and never pushed by deploy; `hermes notify check` reports which notifiers are usable from this host and why not.
- Credentials are **publish-only**: an ntfy token that can only publish to the alert topic (what Heracles has today), an MQTT login whose ACL allows only publishing to the alert topic, a Mattermost incoming webhook. A leaked secret on one host can post alerts and nothing else.

### Delivery

1. Resolve the route for the severity, then try its notifiers and endpoints as above.
2. If nothing was accepted, **relay**: ask the other manifest hosts, in manifest order, through `POST /v1/notify` (marked as a relay, so the receiver sends locally and never relays again: one hop, no loops). This covers a host whose own uplink is down while a peer's is not.
3. If that fails too, the message goes into an **outbox** in the state DB and is retried with backoff; a line is always written to the journal. A message undelivered for longer than its route's limit shows up as a `/problems` line, so the status page says "notifications are failing" through the channel that does not depend on them.
4. Every message and every attempt (route, notifier, endpoint, result, time) is recorded in the state DB. "Why did I not get that alert" is a query, and `hermes notify log` prints it.

Dedupe and rate limits live in the same function, so a flapping condition cannot storm the owner, and the hourly repeat that the witness-silence question needs is a key with a window, not a loop in the controller.

### The endpoint

`POST /v1/notify` takes the message above and answers with the per-notifier results. It is the **only** write endpoint before M4. It can be called by a tagged host or the owner's devices (the existing identity check, fails closed), is rate-limited per caller, and cannot change any state on the host beyond the notification log, which is why it is allowed ahead of the M4 actions. Binding the API to the tailnet address and the whois check are unchanged. [api.md](api.md) and [m2.md](m2.md) rule 9 are amended when this is built to say "read-only except `/v1/notify`".

## Migration

1. Build the package, the three adapters, `hermes notify`, `hermes notify check` and the endpoint, with the old paths untouched.
2. Move callers one at a time, the old line kept as a comment as in M2: the bash scripts' `curl` calls become `hermes notify` (the scripts that never alert today, such as `caddy/sync.sh`, get an alert for the first time, through the same call); then the M2 icon digest.
3. **The M2 `notify: {ntfy_env}` block** stays as M2a ships it. When this lands it is read as "the first ntfy notifier, with this env file as its secret", then dropped in favour of `notifiers`. Decided with the owner: no change to M2a now.
4. M4 builds on it: the witness-silence question, flip notices and approval buttons are messages with `actions`.

## Tests

- Unit tests on a fake clock and `httptest` servers: route resolution, `first` and `all`, endpoint failover (first refuses, second accepts), channel failover, all channels down, relay and the relay-never-relays guard, the outbox and its backoff, dedupe windows, rate limits, secrets missing on a host.
- Golden tests: the ntfy request (headers, topic, priority, actions) equals what the bash `curl` calls send today, so the swap changes nothing the phone shows.
- An in-memory **sink notifier** for other packages' tests (the M4 simulator uses it): records messages, never touches the network.
- The identity rules of the endpoint: a tagged host and an owner device are accepted; an unknown node, a missing tailscaled and a spoofed `source` in the body are refused or ignored.
- Live: `hermes notify check` on every host, then one `info` message per notifier and endpoint from each host, read on the phone; one drill with the first ntfy endpoint blocked.

## Risks

- **A notifier that shares fate with what it reports.** Mitigated by endpoint and channel failover, a key on every host, relay and the outbox, but not eliminated: if every channel is down the owner only learns it from the status page.
- **Secrets on five hosts instead of one.** Mitigated by publish-only credentials and by keeping them out of git and out of the deploy push. The decision is the owner's: more resilience for more places to rotate.
- **An alert storm** from a bug in a caller. Dedupe, per-key and global rate limits, and a `critical` route that must be deliberately wide.
- **A write endpoint before M4.** Bounded to sending, authenticated, rate-limited and logged; it has no effect on placement or on any service.

## Decisions (owner, 2026-10-16)

| # | Question | Decision |
|---|---|---|
| 1 | Remote firing | Yes: `POST /v1/notify` is allowed ahead of M4 as the one write endpoint, behind the existing identity check |
| 2 | Credentials | Every host holds the credentials for every notifier (resilience in an emergency over fewer secrets); relay is the fallback, not the main path |
| 3 | Routing | Severity routes with channel fallback, each route an ordered list of notifiers |
| 4 | The M2 `notify` block | M2a is left alone; migrated into `notifiers` later |

## Open questions

- Severity names and whether `info` should ever page (a quiet, log-only route).
- Default `deliver` mode per severity, and the dedupe and rate numbers above (placeholders).
- Outbox retention and how long a message may sit undelivered before the `/problems` line.
- Mattermost: incoming webhook (planned) or a bot token, which would allow buttons later.
- The MQTT payload: match the existing Home Assistant approval channel exactly, or define a new one.
- Quiet hours or a mute switch, and whether they belong here or stay out of scope.

## Not in this milestone

Deciding **what** deserves a notification (each caller keeps its own rule), the approval handling behind the buttons (M4), two-way chat commands, and email.
