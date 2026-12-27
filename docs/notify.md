# Notifications: one notification function (M3.5)

Status: **plan, direction agreed with the owner on 2026-10-16** (decisions at the end). Part of the rollout ([rollout/README.md](rollout/README.md)), between M3 and M4. **Built in slices** (see "Slices" at the end): M3.5a (the engine, ntfy, the CLI and the manifest), M3.5b (MQTT and Mattermost) M3.5c (outbox, relay, the endpoint) and M3.5d (action tokens, still switched off) are built, and so are the email kind, fallback groups in routes, Mattermost bot posts and the status app (2026-12, see "Email", "Mattermost as a bot" and "The status app"); the rest of this document is still the plan. The Mattermost button path was tried by hand on 2026-10-16 (see "Mattermost buttons: what was tried"). The name "M3.5" is provisional.

**Goal:** every alert and every question Hermes raises goes out through **one function in the binary**, with the ways to reach the owner (ntfy, MQTT, Mattermost, email, the status app) declared once in the manifest, each with failover addresses. Any host can fire a notification, and any host can ask another to. Nothing else sends notifications directly, so a change to how alerts work is one code change, rolled out with the binary, and one page of documentation.

**Why before M4:** the controller needs it (witness-silence questions, failover announcements, the approval buttons, "a flip is happening" notices), and the M4 simulator can assert on a fake notifier instead of real ntfy. It is also small and testable on its own, so it can be proven on the existing alerts (the M2 icon digest, the bash scripts) before the controller depends on it.

## What exists today

- Most Atlas and Heracles scripts post their own ntfy alert with `curl`. The token sits in an env file on the host (`docker/standby/ntfy.env`); only Heracles has a publish-only token.
- M2 plans a per-host `notify: {ntfy_env: <path>}` block, used by the witness only for the weekly icon digest ([rollout/tasks-and-icons.md](rollout/tasks-and-icons.md), section "Icons"). **That block is a stopgap**: M2 ships it as planned, and this milestone replaces it (see Migration).
- The approvals design ([design.md](design.md), section 6) reuses the existing ntfy Allow/Reject buttons and the MQTT / Home Assistant channel through an adapter.
- The API is read-only ([api.md](api.md); [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md) rule 9 keeps it so until M4). The Tailscale identity check that must precede any `POST` has been on since 2026-10-16.

## Design

### Layers

1. **`notify.Send(message)`**, a Go package every part of the binary calls: tasks, the heartbeat, the future controller, the icon digest.
2. **`hermes notify`**, a CLI over the same function, so bash scripts and humans use the same path: `hermes notify --severity warn --title "..." --key caddy-sync "the body"`. It sends from the host it runs on; it does not need the daemon.
3. **`POST /v1/notify`**, so a host can ask another host to send. It exists for hosts that cannot run Hermes (Talos, HAOS), for scripts that would rather call a peer, and as the last resort when this host's own channels are all down (see Delivery).

### The message

| Field | Meaning |
|---|---|
| `severity` | A step of the ladder: `info`, `notice`, `warn` or `critical` (see Severities). Picks the route and the ntfy priority |
| `title`, `body` | The text |
| `key` | Optional dedupe key: the same key inside its window is suppressed, and counted |
| `route` | Optional: name a route instead of using the severity's |
| `actions` | Optional buttons, each `{label, op, target, args}`: an operation, the host that runs it and its arguments. The send path signs each one into a token and renders it per notifier kind (see "Actions and approvals"); what an operation does when pressed is M4 (design.md section 6) |
| `tags` | Optional: an icon or emoji hint, mapped by each notifier kind |
| `event`, `data` | Optional: what the message reports for a machine to act on, a dotted lower-case name (`failover.status`) and up to 16 short string fields. A notifier with a JSON payload carries both (MQTT `type: event`); the others send the title and body. An event carries no actions. A queued event is sent as one (schema 13) |
| `link`, `link_label` | Optional: a page the message is about, an `https` URL of at most 500 bytes without a user or password, and what to call it (at most 60 characters, "Open the page" when left out). ntfy and the status app open it when the notification is tapped; an email shows it as a button. The other kinds show only the text, so **the body names the link too, on a line of its own**, which email and the app leave out. A message with a link is a question: it is not held by a maintenance window |
| `until` | Optional: when the message stops being worth anything, at most 90 days off. The status page withdraws it then, and a message still in the outbox is dropped as expired instead of being sent. A message whose `until` has passed is refused |

The **source host is never taken from the message**: for the API it is the caller's node name from the Tailscale identity check, for the CLI and the library it is this host. A caller cannot claim to be another host.

### Severities

A notification is sent at one step of a ladder. The ladder is one small table in the code (`manifest.Severities`: name, rank, ntfy priority), so a step added there is accepted by the CLI, the API and the manifest at once. A name that is not on it is refused with the list.

| Severity | ntfy priority | Meaning | Example |
|---|---|---|---|
| `info` | 2 (low: no sound) | Logged and published quietly. Nothing to do, nothing to read soon | a nightly job finished, a probe from `hermes notify check` |
| `notice` | 3 (default) | Worth reading, nothing to do soon | planned maintenance next week, a deploy finished, the weekly icon digest, a failover test result |
| `warn` | 4 (high) | Something is wrong or degrading: look today | a snapshot job failed, a replica mismatch that lasts |
| `critical` | 5 (urgent) | Act now | the witness is silent, disk almost full, a failover is happening |

`alert` and `urgent` are deliberately not steps: next to `critical` they blur ("is an alert paged?"), and ntfy already calls its top priority `urgent`. How important a message is (maintenance next week) is different from how bad it is; a route named for it (`maintenance`, chosen with `--route`) carries that, so it can go to a different channel without a new step.

A severity with no route of its own uses the nearest **higher** route (a message is never quieter than the manifest meant), then the nearest lower. `critical` is delivered to every notifier of its route unless the route says `deliver: first`.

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
    receiver: prometheus         # the host whose Hermes Mattermost calls when a button is pressed
    users: [<mattermost user id>]   # optional: only these users' presses are accepted

notifications:                   # (not `notify`: a host's own `notify` block says where it finds its credentials)
  actions: {secret: action-key, ttl: 1h}   # M3.5d: signing key (a secret NAME) and how long a button stays valid
  routes:                        # severity or route name -> notifiers, in order
    info:     {notifiers: [ntfy],                      deliver: first}
    notice:   {notifiers: [ntfy, mattermost],          deliver: first}
    maintenance: {notifiers: [mattermost, ntfy]}       # chosen with --route
    warn:     {notifiers: [ntfy, mattermost],          deliver: first}
    critical: {notifiers: [ntfy, mqtt, mattermost],    deliver: all}
  dedupe: {window: 1h}
  rate:   {per_key: 1/10m, global: 30/h}
```

- **`deliver: first`** tries the notifiers in order and stops at the first that accepts the message (channel failover). **`deliver: all`** sends to every one and counts a success if at least one accepted (for the messages that must not be missed).
- **A fallback group** is an entry of `notifiers` that is itself a list: `notifiers: [[mail, mail-resend], mattermost], deliver: all` sends by email through `mail`, or `mail-resend` when `mail` takes nothing, and to Mattermost. A group is one step of the route whatever `deliver` says: its notifiers are always tried in order until one takes the message. It exists for two notifiers that are one channel with different credentials (two mail servers), which endpoint failover cannot express, since a notifier has one secret. (Added 2026-12.)
- **Endpoint failover** is inside one notifier: its `endpoints` are tried in order, each with a short timeout (10 s, and never more than **half of the time the send has left**, so a server that takes the connection and then says nothing leaves a turn for what comes after it), and the next is tried when one refuses or times out. This matters because ntfy and MQTT themselves run on hosts Hermes manages: the channel that reports a failure must not be assumed to survive it.
- Notifier kinds are adapters behind one small interface (`Send(ctx, endpoint, secret, message) error`). Adding a kind is one adapter plus its tests; nothing else changes.

### Secrets: a key on every host

Every host holds the credentials for every notifier, so any host can send for itself in a real emergency (the witness down, the tailnet partitioned, the host that runs ntfy gone) without depending on a peer being reachable.

- The manifest holds the secret's **name**. Each host has a mode-`0600` secrets file (`hosts.<h>.notify.secrets`, default `~/.config/hermes/notify-secrets.yaml`), strict YAML: `notifiers: {ntfy-token: tk_...}`. A file others can read, an unknown key or a secret shorter than 6 characters is refused, and an error or log line never carries a secret (every one is redacted). It is never in git and never pushed by deploy; `hermes notify check` reports which notifiers are usable from this host and why not.
- Credentials are **publish-only**: an ntfy token that can only publish to the alert topic (what Heracles has today), an MQTT login whose ACL allows only publishing to the alert topic, a Mattermost incoming webhook. A leaked secret on one host can post alerts and nothing else.

### Delivery

1. Resolve the route for the severity, then try its notifiers and endpoints as above.
2. If nothing was accepted, **relay**: ask the other manifest hosts, in name order, one after another, through `POST /v1/notify` (at most 5 s each), and stop at the first that has the message. The request is marked `relay` and carries the **id the first host gave the message**. The host that takes a relay sends **from there only**: it never relays again, **never keeps the message and never logs a failure**. This covers a host whose own uplink is down while a peer's is not.
3. If that fails too, the host that was asked to send the message **owns it**: it goes into the **outbox** in the state DB and is retried with backoff (5 s, doubling, at most 5 min; the daemon drains it every 5 s, a batch at a time, oldest first), including through relay. It is dropped when it has waited `expire_after` (24 h), so an alert is never delivered days late. A line is written to the journal when queued messages are delivered, `/problems` says "notify: N notification(s) undelivered for over 1 h ..." after `alert_after`, and "N notification(s) expired undelivered in the last 24 h" for a day after any is dropped, so the status page says "notifications are failing" through the channel that does not depend on them.
4. Every message and every attempt (notifier, endpoint, result, time) is recorded in the state DB. "Why did I not get that alert" is a query, and `hermes notify log` prints it.

**One owner per message.** The first design let the host that received a relay queue the message it could not send either; each host then relayed it back at every retry and each relay made a new queued copy, so with every channel down on two hosts one message became 256 copies on each after eight rounds, all delivered when a channel came back. Now only the host that was asked owns a message; a relay that fails is an answer, not a row. The **id** also makes a relay that arrives twice harmless (the sender gave up on a slow host that went on to send it: the retry is answered "already sent"), and a flapping alert does not fill the outbox: a queued message counts as on its way for **dedupe**, so its duplicates are suppressed until it is delivered or expires.

Dedupe and rate limits live in the same function, so a flapping condition cannot storm the owner, and the hourly repeat that the witness-silence question needs is a key with a window, not a loop in the controller.

**Dedupe** suppresses a message only when one with the **same key and the same severity** was delivered inside the window (default one hour, what `alert.sh` does per kind). A different severity under the same key always goes through, so a recovery (lower) and an escalation (higher) are never swallowed by the failure they follow; `--no-dedupe` sends regardless. A message that failed to deliver never suppresses its retry. Critical messages are never rate limited, but they are deduped like the rest.

### When the disk is read-only

A kernel that no longer trusts a file system makes it read-only, and then `state.db` cannot take a message either: nothing can be logged or queued, and a
send that waits for the log may fail. So the daemon looks every minute whether the root file system and the one that holds its state still take
writes, and tells a change to read-only as one `critical` message through an engine of its own **without a state database**, with the secrets it read at
start when they cannot be read any more. What no notifier takes goes to the other hosts as usual (relay), and is tried again every minute until
somebody has it. The line on `/problems` ([heartbeat.md](heartbeat.md)) needs no disk either, so the status page, on another host, says it too.

### When a disk has new errors

btrfs and ext4 count the errors they meet, on the disk itself. The daemon reads those counts from `/sys/fs` every ten minutes, and when one has grown it sends
one `warn` message with what grew, the same way (tried again until somebody has it), and shows `disk errors on ...` on `/problems` for a day. The counts
of the first start are taken as known; they are kept in `disk-errors.json` beside `state.db`. On btrfs only a read or a scrub finds damage, so no message
does not mean there is none.

### The endpoint

`POST /v1/notify` takes the message above and answers with a receipt (the status and each attempt). It is the **only** write endpoint before M4. It can be called by a **host** only (the existing identity check, fails closed; the owner's devices are refused for now, they have no need), is limited to 60 posts a minute per host, and cannot change any state on the host beyond the notification log, which is why it is allowed ahead of the M4 actions. Binding the API to the tailnet address and the whois check are unchanged. [api.md](api.md) and [rollout/tasks-and-icons.md](rollout/tasks-and-icons.md) rule 9 are amended when this is built to say "read-only except `/v1/notify`".

## Actions and approvals

Some messages are questions: "Atlas is down: promote group A on Heracles?". A message carries them as `actions`, and this milestone owns **how an action is carried and who may press it**. What an operation does when pressed (`witness adopt`, flip, failback) is M4.

### Rendering

Each action is `{label, op, target, args}`: an operation name, the host that runs it and its arguments. Each notifier kind renders it in the way its channel supports:

| Kind | Rendered as | Who calls Hermes |
|---|---|---|
| `ntfy` | An `http` action button | The phone, which is an owner device on the tailnet, so the identity check applies |
| `mattermost` | An interactive message button (an attachment `action` with an `integration` URL and a secret `context`) | The **Mattermost server**, not the user's browser |
| `mqtt` | The actionable payload of the existing Home Assistant approval channel | Home Assistant |
| `email` | A line per action with the link to its confirmation page | The user's own device |
| `app` | Not at all: the page is read by more people than the owner, and a link there would carry the token | |
| any kind without buttons | A signed link to a confirmation page | The user's own device, which passes the identity check |

A link never acts on `GET`: chat apps and browsers prefetch links, so it opens a page with a confirm button that does the `POST`.

### The action token

Every rendering carries the same signed token: `{op, target, args, issued_by, expires, nonce}`, signed with the **host key** of the host that issues it ([security.md](security.md)), and checked where it is pressed against that host's keys in the manifest. No secret is shared between hosts for it.

- It **expires** (`notify.actions.ttl`, default an hour, so a forgotten question cannot be answered next week) and is **single use**: the host that runs the operation records the nonce in its state DB and refuses a second press.
- The Hermes that receives a press verifies the signature, the expiry and the user, then **forwards the action to its `target`**, which re-verifies and runs it. "Adopt on Atlas" runs on Atlas whichever Hermes received the press, so there is no routing problem to solve: the token names the executor.
- A tampered, expired, replayed or wrongly addressed token is refused and logged with the reason.

### Mattermost: who may press, and which Hermes receives it

- **The private channel is the gate.** Notifications that carry actions go to a private Mattermost channel (a `responders` channel). Only its members can see the post and therefore press its buttons; membership is managed in Mattermost. Mattermost system administrators can add themselves to a private channel, which is accepted.
- **The user allowlist** (`users` on the notifier, Mattermost user id: name) is the second check. The callback carries the pressing user's `user_id`, so the check is a comparison against the manifest, with no Mattermost API call and no token; the name is what is recorded as who answered. A press from anyone else is refused with an ephemeral "not allowed". A notifier without `users` (and `server`) shows no buttons, only links to the confirmation page. Mattermost groups are not used: the callback carries no group, so Hermes would need an API token and a lookup on every press, and the channel already is the group.
- **Which Hermes receives it** (changed when built, 2026-10-19): the button calls its **target** directly, at `POST /v1/act/mattermost` on the host that runs the operation (the decider, for an approval), not a receiver that forwards. The call leaves the Mattermost container through its host's tailnet address, so the target's identity check sees the Mattermost host, and the route lets through only that host, the one the notifier names as its `server`: no other host and no device can press there. Forwarding through the Hermes beside Mattermost would have needed a third route for a host to press on a person's behalf, for no gain: Mattermost down means nobody can press anyway. One case does not work: a target on the Mattermost host itself, since the container reaches its own host over the Docker bridge, not the tailnet (Prometheus decides no group today).
- **A separate route with its own authentication.** `POST /v1/act/mattermost` takes a press from the Mattermost host for a listed user, with a token checked like any other (signature, expiry, target, single use). `/v1/act` keeps refusing every host, and every other write route keeps its own check.
- **The reply** updates the post (Mattermost's `update` response): the post is replaced by the same message without its buttons and with what was done, who answered and when ("**Allow recorded for group a's promote request r3** by rootiest at 21:05 UTC"), so the channel shows who answered and a second press cannot happen there. The button's `context` carries the post (title, text, colour, footer) besides the token, since Mattermost's callback does not. A refusal (expired, already used, not allowed) is an ephemeral message to who pressed and leaves the post as it was.

### Mattermost buttons: what was tried

Tried by hand on 2026-10-16 against the Mattermost on Prometheus (Team Edition 11.7.12, in Docker, `~/docker/mattermost`), with an incoming webhook in a private test channel:

- **An incoming webhook can carry buttons.** One `curl` posting an attachment with an `actions` entry showed a working "Adopt on Atlas" button. No bot token is needed.
- **The press is made by the Mattermost server**, a `POST` with the `context` and the pressing user's `user_id` (confirmed in its log, which names the target URL and the user).
- **Two things block it by default**, both on the Mattermost host, both now documented as setup:
  1. `AllowedUntrustedInternalConnections` is empty, and a tailnet address (`100.64.0.0/10`) is "in a reserved range": Mattermost refuses the call with `address forbidden` before sending anything, and the user sees nothing happen.
  2. The host firewall allowed SSH from the container network but dropped Hermes's port. A container on `mattermost_default` timed out on `:8421` until a rule allowed that network to reach it.
- **After both were fixed** the press reached Hermes (it answered `405`, having no route for a `POST` there yet) and Mattermost reported "Action integration error, status=405". So the path Mattermost, firewall, Hermes works end to end.
- **`/healthz` is not identity-gated**, so a container on the bridge can read it; the identity check applies to the other routes, which is why the button route needs its own authentication.

### Setup for a Mattermost notifier (once, on the Mattermost host)

1. A private channel for notifications with actions, and an incoming webhook for it (System Console or Integrations). The webhook id is the notifier's secret, on every host that sends.
2. Set `AllowedUntrustedInternalConnections` to the tailnet addresses of the hosts a button can target (the deciders), space separated (System Console, applies at once; editing `config.json` needs a restart).
3. Set `SiteURL` (integration features rely on it).
4. In the manifest, `server:` the host Mattermost runs on and `users:` the Mattermost user ids that may press, each with the name to record.
5. `hermes notify check` on a sending host should report the notifier reachable; `hermes failover ask --drill <group>` on a decider shows the buttons, and a press should replace the post with the answer.

(The firewall rule from the first try is only needed for a target on the Mattermost host itself, which does not work anyway, see above.)

## Migration

1. Build the package, the three adapters, `hermes notify`, `hermes notify check` and the endpoint, with the old paths untouched.
2. Move callers one at a time, the old line kept as a comment as in M2: the bash scripts' `curl` calls become `hermes notify` (the scripts that never alert today, such as `caddy/sync.sh`, get an alert for the first time, through the same call); then the M2 icon digest.
3. **The M2 `notify: {ntfy_env}` block** stays as M2a ships it. When this lands it is read as "the first ntfy notifier, with this env file as its secret", then dropped in favour of `notifiers`. Decided with the owner: no change to M2a now.
4. M4 builds on it: the witness-silence question, flip notices and approval buttons are messages with `actions`; M4 adds the action routes (`/v1/act`, `/v1/act/mattermost`) and what each operation does.

## Tests

- Unit tests on a fake clock and `httptest` servers: route resolution, `first` and `all`, endpoint failover (first refuses, second accepts), channel failover, all channels down, relay and the relay-never-relays guard, the outbox and its backoff, dedupe windows, rate limits, secrets missing on a host.
- Golden tests: the ntfy request (headers, topic, priority, actions) equals what the bash `curl` calls send today, so the swap changes nothing the phone shows.
- Action tokens: a valid token verifies; a tampered one, an expired one (fake clock), a replayed nonce, a wrong target and a wrong signing key are each refused with the right reason; rendering one action for each notifier kind (ntfy header, Mattermost attachment, MQTT payload, signed link) is golden-tested, and the Mattermost one is checked against the shape tried by hand (`integration.url` and `context`).
- The Mattermost user check: a press from a listed user is accepted, from anyone else refused, and with no list the channel is the only gate.
- An in-memory **sink notifier** for other packages' tests (the M4 simulator uses it): records messages, never touches the network.
- The identity rules of the endpoint: a tagged host and an owner device are accepted; an unknown node, a missing tailscaled and a spoofed `source` in the body are refused or ignored.
- Live: `hermes notify check` on every host, then one `info` message per notifier and endpoint from each host, read on the phone; one drill with the first ntfy endpoint blocked.

## Risks

- **A notifier that shares fate with what it reports.** Mitigated by endpoint and channel failover, credentials on every host, relay and the outbox, but not eliminated: if every channel is down the owner only learns it from the status page.
- **Secrets on five hosts instead of one.** Mitigated by publish-only credentials and by keeping them out of git and out of the deploy push. The decision is the owner's: more resilience for more places to rotate.
- **An alert storm** from a bug in a caller. Dedupe, per-key and global rate limits, and a `critical` route that must be deliberately wide.
- **A write endpoint before M4.** Bounded to sending, authenticated, rate-limited and logged; it has no effect on placement or on any service.
- **A route that does not use the identity check** (`/v1/act/mattermost`, M4). It is the one place a request is trusted without `whois`, so it rests on the token alone: a leaked host key would let someone mint a valid button as that host. Mitigated by short expiry, single use, the user allowlist, the list of operations, the key being that one host's (removing it from the manifest voids every button it issued, and no other host's), and the route doing only what a token names.
- **Mattermost is a human-facing service on a managed host.** Its admins can read and join private channels, and a Mattermost outage takes the buttons with it. ntfy and the signed links stay as the other ways to answer.

## Decisions (owner, 2026-10-16)

| # | Question | Decision |
|---|---|---|
| 1 | Remote firing | Yes: `POST /v1/notify` is allowed ahead of M4 as the one write endpoint, behind the existing identity check |
| 2 | Credentials | Every host holds the credentials for every notifier (resilience in an emergency over fewer secrets); relay is the fallback, not the main path |
| 3 | Routing | Severity routes with channel fallback, each route an ordered list of notifiers |
| 4 | The M2 `notify` block | M2a is left alone; migrated into `notifiers` later |
| 5 | Mattermost buttons | Yes, through an incoming webhook (tried, no bot token needed); the link-and-reply idea becomes buttons plus signed links for kinds without them |
| 6 | Who may press (Mattermost) | The private channel is the gate; an optional user-id allowlist is a nice-to-have in the manifest; Mattermost groups are not used |
| 7 | Which Hermes receives a press | The Hermes on the Mattermost host (Prometheus); it verifies and forwards to the token's target |
| 8 | Authentication of a button press | A signed, expiring, single-use token plus the allowlist on a separate route, not the Tailscale identity check |
| 9 | Severities (2026-10-18) | `info`, `notice`, `warn`, `critical`, mapped to ntfy priorities 2 to 5; `info` is quiet, `notice` is the new step for things to read with nothing to do. No `alert`/`urgent` (blurs with `critical`); importance is a route, not a step |
| 10 | Dedupe identity (2026-10-18) | key + severity, so recoveries and escalations go through; `--no-dedupe` to force |
| 11 | Email (2026-12-04) | A notifier kind of its own, over SMTP submission: our own mail server first (`noreply@rootiest.org`, an app password per host) and Resend as the fallback, as two notifiers in one fallback group |
| 12 | Where email and chat go (2026-12-04) | Alerts to the Mattermost channel `service-alerts`, digests to `hermes-digest`, both through one bot account; email also on the `critical` route. Successful updates are no longer announced one by one: a weekly digest (Monday 10:00 Eastern) by email and Mattermost, with a short ntfy push only when the week was not clean |

## Open questions

- The rate numbers above (placeholders; there are no limits unless the manifest sets them).
- Outbox retention and how long a message may sit undelivered before the `/problems` line.
- Whether Mattermost checks channel access at press time (believed; the user allowlist holds either way).
- The default `ttl`. (The key is the host key, generated and rotated as [security.md](security.md) says.)
- Quiet hours or a mute switch, and whether they belong here or stay out of scope.

## Not in this milestone

Deciding **what** deserves a notification (each caller keeps its own rule), what each approval operation does and the action routes (M4), free-text replies or two-way chat commands (only buttons and links answer a question). Email was here; it was added in 2026-12 (see "Email").

## Slices

Built one pull request at a time, each useful alone; the old bash alert paths are untouched until the last.

| Slice | What | State |
|---|---|---|
| **M3.5a** | The severity ladder, `notifiers` and `notifications` in the manifest, the engine (routes, `first`/`all`, endpoint failover, dedupe, rate limits, a send timeout, redaction), the ntfy adapter (through `internal/ntfy`), the in-memory `Sink`, the M2 `ntfy_env` as the first notifier, `hermes notify`, `hermes notify check [--send]`, `hermes notify log`, the notification log in `state.db` (schema 6) | built |
| **M3.5b** | MQTT (a small MQTT 3.1.1 client, QoS 1) and Mattermost (incoming webhook) notifiers | built |
| **M3.5c** | The outbox with expiry, relay with an origin id (the sending host owns a message; a receiver never queues a relayed one), `POST /v1/notify`, the `/problems` line, the daemon's drain loop | built |
| **M3.5d** | Action tokens (signed, expiring, single use) and their rendering for each notifier, **switched off** until M4 adds the routes a press goes to | built |
| follow-up | [Maintenance windows](maintenance.md): a host in a window holds what it would send below `critical`; `critical`, messages with buttons and relayed messages go through | built (2026-10-21), slice Ma |
| email | The `email` kind (SMTP submission, TLS required) and fallback groups in routes (see "Email") | built (2026-12) |
| bot | Mattermost notifiers that post as a bot account to a channel (see "Mattermost as a bot") | built (2026-12) |
| app | A `link` and an `until` with a message, and the `app` kind (see "The status app") | built (2026-12) |
| after the shadow week | Moving the callers: the bash `curl` alerts become `hermes notify`, then the icon digest; the `ntfy_env` stopgap is dropped | planned |

### M3.5a: how it behaves

- **A send is bounded.** One send gives up after `--timeout` (30 s) however many notifiers and endpoints it has, and is still written to the log when it runs out of time. One try at one endpoint gets at most 10 s and at most half of what is left, so the first that hangs does not use it all up.
- **Exit status** of `hermes notify`: 0 when the message was delivered, suppressed as a duplicate, rate limited or held by a [maintenance window](maintenance.md); 1 when no notifier took it (a script that must never fail adds `|| true`, as `alert.sh` does with its `curl`). The body comes from the arguments or, when none are given, from a pipe.
- **`check` does not claim what it did not test.** Without `--send` an endpoint is `configured` (the secret is here and the URL looks right), not `ok`; `--send` publishes a quiet `info` message to each endpoint and says `ok` or `fail`. A check is not a notification: it is not logged or deduped.
- **The log** (`hermes notify log`, `state.db`): every message with its route, status (`delivered`, `failed`, `suppressed`, `rate-limited`, `held` while a [maintenance window](maintenance.md) is open on the host), the error when there was one and each attempt. Messages are kept 14 days.
- **A title that is not ASCII** is sent RFC 2047 encoded (ntfy decodes it) instead of being refused; tags that cannot travel in a header are dropped.

### M3.5b: the other two kinds

- **MQTT** publishes at QoS 1 and waits for the broker's PUBACK, over plain TCP (`mqtt://host:port`, as the brokers here run on the tailnet and as `mosquitto_pub` in the bash alerts does). The broker user is `user` in the manifest and the password is the notifier's `secret`; a CONNACK refusal says why (bad user or password, not authorised). The default **payload is the plain text the bash alerts publish today** to `rootiest/failover/alert` (the title, a colon, the body), so the Home Assistant side sees what it already sees; `payload: json` publishes `{type, id, severity, source, title, message, tags}` for a subscriber that wants the fields, where `type` is `request` (it has `actions`), `event` (it has `event` and `data`) or `alert`.
- **Mattermost** posts one attachment to the incoming webhook `<endpoint>/hooks/<secret>` (the secret is the webhook id): a stripe in the severity's colour (grey, blue, amber, red), the title, the text and a footer with the source and the severity. The webhook id is in the URL a transport error carries, and the engine redacts it like any secret.
- **`hermes notify check --send` publishes a real message** to each endpoint (an `info` one), including the real MQTT topic, so a subscriber will see "hermes notify check from <host>".
- Buttons are not here: they come with the action tokens (M3.5d), so a Mattermost notifier needs no `receiver` or `users` yet.

### Email

- **SMTP submission, never in the clear.** `smtps://host:465` speaks TLS from the first byte; `smtp://host:587` must offer STARTTLS, and a server that does not is refused before the login or the message is sent. The certificate is checked against the system's roots for the endpoint's host name. The login is `AUTH PLAIN` as `user` with the notifier's secret.
- **One message, every recipient.** One SMTP transaction per endpoint with every `to` address; a recipient the server refuses fails the attempt, and the next endpoint (or notifier in the group) is tried.
- **The message** is text in UTF-8 with the same as HTML beside it (`**heading**` lines become headings, `- ` lines the rows of a table, with `warn`, `critical`, `ROLLED BACK` and `FAILED` in colour; everything from the message is escaped): the title is the subject (`[warn]` or `[CRITICAL]` in front for the messages that need a person; without a title, the first line of the body), the body the text, then a signature line naming the source and the severity. It carries `Auto-Submitted: auto-generated` (so vacation responders stay quiet), `X-Hermes-Severity` and `X-Hermes-Source` (for mail filters), and `Importance: high` when critical. Text from a caller is folded to one line before it goes in a header, so it cannot add one.
- **A link** (`link`) is a button in the HTML part, called by its `link_label`, and `<label>: <link>` in the text part. A line of the body that is only that link is left out of both, so it is not said twice. The message is a question, so its subject has no `[warn]`; `[CRITICAL]` stays.
- **Actions** are links to their confirmation pages, as for any kind without buttons.
- **`hermes notify check --send` sends a real email** to every recipient of every email endpoint.
- **Shared fate.** The mail server runs on a host Hermes manages, so email is never the only notifier of a route that reports host failures, and its fallback (Resend) is outside the fleet.

### Mattermost as a bot

- **`channel` on a mattermost notifier** makes it post as a **bot account** (`POST /api/v4/posts`, the bot's access token as a bearer header) to that channel instead of to an incoming webhook. The post carries the bot's own name and picture, and one bot serves several channels: a notifier per channel, all naming the same secret.
- **`channel`** is a channel id or `team/channel-name`, as in the channel's URL (`chat.example.org/rootiest/channels/service-alerts` is `rootiest/service-alerts`). A name is looked up once per process with the bot's token, which only works when the bot is a **member** of the channel (for a private channel, someone in it adds the bot); the error says so.
- **Buttons are unchanged**: the attachment, its actions and the `/v1/act/mattermost` press are the same as through a webhook, and `server` and `users` still decide who may press.
- **Setup:** System Console, Integrations, Bot Accounts: create the bot (its name and picture are what the channels show), then an access token per host (each named for its host, so one can be revoked alone), and add the bot to each channel. The webhook path stays for a notifier without `channel`.

### The status app

- **`kind: app`** reaches the phones with the Rootiest Status app, through the status page (rootiest-hub, [status-messages.md](status-messages.md)): the message is posted on the page, the page wakes the app, and the app fetches it and shows a notification.
- **Where it posts** comes from [`status_page`](manifest.md#status_page): **every page listed there**, all at once, with that section's secret. So the notifier has no `endpoints` and no `secret` of its own, only `to`: groups the page's catalog names, or `public` or `signed-in` alone. Staff see every message.
- **One page is enough.** Each page keeps its own messages, so each gets the message and one attempt is recorded per page; the message is delivered when at least one took it, and the error then names the pages that did not. `hermes status sync` copies it to them later. A host that sends for another one (relay) gives the pages 2.5 s, half of what that host waits, so a page that is down does not make it look as if none had the message.
- **What it says**: `title` is the message's title (at most 120 characters), `text` its body on one line without the line that is only the link (at most 500, cut with an ellipsis; the title when there is no body), `link` its link and `by` its source. A page takes only a link to an address of its own domain and refuses the message otherwise. Buttons (`actions`) are not shown.
- **It does not stay.** The page withdraws it at the message's `until`, or 6 hours after it was sent when it has none, and the phone's notification goes with it. `Engine.Withdraw` takes a message back sooner, by the route and the id it was sent under, on every page.
- **The id** on the page is the message's own (`deploy-ask-...`), so a relay or a retry that arrives twice is one message there. An id the page would refuse (it takes 8 to 64 letters, digits, `-` and `_`) is replaced by one made from it.
- **A route takes one app notifier.** A page takes a message once, so a second one with another `to` would never be seen; list every audience in one.
- **It suits a route of its own**, chosen by name. In a severity's route it would post a second message for every `hermes status post --notify yes`, which is on the page already.
- **A host without the status page's token** cannot send there, and says so in `hermes notify check`; another host is asked to (relay), as for any kind. `hermes notify check --send` posts a message that leaves the page after 5 minutes.
- **Delivered means the page has it**, not that the phone showed it: a phone that is off, or signed out of the page, shows nothing. A message that must be heard goes out on another kind as well.
- **Older versions.** The pages must be a version that takes `title` and `link` first: an older one refuses the message with `unknown field "title"`. A Hermes from before this refuses a manifest with `kind: app`, and a relayed message with `link` or `until`, so deploy Hermes everywhere before the manifest names it.

### M3.5c: what to know

- **The `relay` flag in the body can only make a receiver do less** (send locally, never queue, never pass on), so a caller gains nothing by setting it; dedupe and rate limits apply to a relayed message like any other. A relay must carry a well-formed `id`; a host's own message is given an id by the host that takes it.
- **Where the engine runs.** On every host with declared notifiers, and on the witness through its M2 `ntfy_env` (which then also takes relays and drains its outbox). A host with neither has no engine: it answers 403, and a `hermes notify` there still sends and queues in its own `state.db`, but nothing drains the queue until its daemon has notifiers.
- **Exit status** of `hermes notify` is 0 for a queued message: it was accepted and will be retried.
- **A queued message keeps its `link`, `link_label` and `until`** in the column that holds its event, not in columns of their own: a newer schema would be refused by an older Hermes, and a host that was rolled back would lose its notifications.
- **Cost of an outage.** A send that cannot reach any channel spends up to 5 s on each other host before it is queued, within the 30 s send limit (`--timeout`). Switch relay off with `notifications: {relay: false}` where that matters.

### M3.5d: actions, switched off until M4

*Switched on in M4d E4d (2026-10-19):* the daemon serves `POST /v1/act` and `GET /v1/act/confirm` ([api.md](api.md)) and turns `ActionsEnabled`
on; a notification still carries only the operations `notifications.actions.ops` lists, and the first is `failover.answer` (docs/rollout/failover.md, the
approval buttons). The Mattermost route (`POST /v1/act/mattermost`) is not built yet.

Everything a button needs short of what it does when pressed: the token, how each notifier shows it, how a press is verified. A message with `actions` is **refused** (`Engine.ActionsEnabled` is false) until M4 serves `POST /v1/act`, `POST /v1/act/mattermost` and `GET /v1/act/confirm`, because a button that leads nowhere is worse than none. There is no `--action` flag on the CLI for the same reason.

- **Only listed operations.** `notifications.actions.ops` names the operations a notification may carry a button for, and `ttl` how long a button stays valid (default 1 h, at most 168 h). Every host can issue buttons and post to `/v1/notify`, so without this list a compromised host could put a button for anything in front of the owner. A message carries at most 3 actions (what ntfy shows), with a label of at most 40 characters and at most 8 short arguments; a `target` must be a host of the manifest and defaults to the host that sent the message. `expires_in` is in **seconds** (a Go duration would be nanoseconds on the wire) and at most the ttl.
- **The key** is the host's own key (`hermes keys init`, [security.md](security.md)). A host carries actions only when it has one and the manifest lists it (`hosts.<h>.keys`), since that is what the host that is pressed checks. The `action_key` of the first build is gone, and a secrets file that still has one is refused.
- **The token** is `<payload>.<signature>`, both base64url: the payload is `{op, target, args, issued_by, expires, nonce}` as JSON, the signature ed25519 over `hermes-action-v1\n` and the payload (so a signed request can never pass for a token, or the reverse), at most 4096 bytes. It is checked in this order: completeness, the **signature** with one of the manifest's keys for `issued_by` (an issuer with none signs nothing; nothing else in the payload is used before this holds), **expiry**, **target**, and last the **nonce**, which it uses. A token that is expired or for another host therefore never burns its nonce. Used nonces are kept in `state.db` (schema 8) until the token would have expired anyway. Removing a host's key from the manifest voids every button it issued; during a rotation both keys verify.
- **Rendering.** ntfy: an `Actions` header with one `http` button per action that POSTs `{"token": ...}` to the target's `/v1/act` and clears the notification (the phone is an owner device on the tailnet, so the API's identity check applies). Mattermost: an interactive button per action in the attachment, whose `context` carries the token (the Mattermost server makes the call; its route has its own authentication, M4). MQTT: with `payload: json` an `actions` array (`label, op, target, args, url, token, confirm`) and `type: request` (decided 2026-10-19: a new payload, not the bash one; Home Assistant POSTs the token to `url` from a `rest_command`, so a press there is checked like any other, see docs/rollout/failover.md E4d-2); with the default text payload a line per action with the **link to the confirmation page**, which is also what any kind without buttons gets. The page (`api.ConfirmPage`) names the operation and host and has one button that POSTs the token: opening a link does nothing, because chat apps, mail scanners and browsers prefetch links.
- **A relay carries the actions unsigned.** The host that sends the message signs them with its own key and is the `issued_by`: only the signer can be the issuer, and it is the host that checked the actions against the manifest. The target still defaults to the host the message came from. A message that waited in the outbox is signed again when it is sent, so it is pressable for the whole ttl.

## Setting up a host

1. **Declare the notifiers** in the manifest (`notifiers`, `notifications`: [manifest.md](manifest.md)). Deploying that alone changes nothing for callers: nothing sends until a caller is moved or someone runs `hermes notify`.
2. **Make the host's secrets file** from the credentials the bash scripts already use, without typing or copying a secret anywhere: `bash deploy/notify-secrets.sh --check` says what it can read (names only), then `bash deploy/notify-secrets.sh` writes `~/.config/hermes/notify-secrets.yaml` (mode 0600, by a rename, never over an existing file unless `--force`). It reads `NTFY_TOKEN` from `docker/ntfy.env` and the broker password from the `-P` of `docker/failover/mqtt.opts`; today only Heracles and Atlas have those files. A host without them cannot send for itself and its messages are **relayed** through a host that can; giving it the credentials too (decision 2) is a separate step.
3. **Check:** `hermes notify check` (does nothing on the network; it reads the files on disk, so it also checks a credential the daemon has not reloaded yet: `systemctl --user reload hermes` then makes the daemon use it), then `hermes notify check --send` publishes a quiet `info` message to every endpoint, the real MQTT topic included.
4. **Try a message:** `hermes notify --severity notice --title "test" "hello"`, then `hermes notify log`.

## Credentials per host

Every host has credentials of its own for every service, so a leaked or retired host is revoked alone ([manifest.md](manifest.md) names secrets, never values, so the manifest is the same for every host).

- **ntfy**: one token per host on the write-only publisher user (labelled `hermes-<host>`; `ntfy token list` shows which was used last, `ntfy token remove` revokes one).
- **MQTT**: one broker user per host, `hermes-<host>` (the manifest says `user: hermes-{host}`), allowed to **write the alert topic and nothing else**: it cannot subscribe and cannot publish to the failover request, reply or status topics, which is what the shared `failover` user can. `deploy/mqtt/mqtt-users.py` makes the passwords and PBKDF2 hashes (the passwords stay in a mode-0600 file to be put on the hosts and deleted; only hashes and the ACL go to the broker host), and `deploy/mqtt/mqtt-apply.sh` run with `sudo` on the broker host adds them: it takes only lines of exactly that shape, refuses a user that exists, backs both files up, reloads the broker and puts the files back if it does not come up cleanly. `deploy/mqtt/selftest.sh` proves all of it against a throwaway Mosquitto in Docker (the real hash format, what the users may and may not do, every refusal and every rollback).
- **Email**: one app password per host on the sending account (Stalwart: `x:AppPassword/set` on the `noreply` account, described `hermes on <host>` and limited by `allowedIps` to the host's public address), and one sending-only Resend API key per host, scoped to the sending domain. Each is revoked alone.
- **Mattermost as a bot**: one access token per host on the one bot account (System Console, Bot Accounts, the bot's tokens, each described as its host); revoking one leaves the others.
- **Mattermost** (when it is set up): one incoming webhook per host (`mmctl --local webhook create-incoming` inside the container; `webhook delete` revokes one).
- **The status app** uses the status page's one token (`status_page.secret`), the same on every host that has it. It lets a host write on the page for anyone, so only the hosts that need it have it; the others have one of those send for them.
- **Hermes itself**: each host has an identity key, and a relay to another host is signed with it ([security.md](security.md)).

