# The controller, the flip and failover proven in a simulator (M4)

Status: **plan, decisions made by the owner on 2026-10-18** (at the end). Part of [design.md](../design.md), sections 3, 6, 7.3 to 7.6, 10 and 12.

**Goal.** Hermes takes over failover and failback from the bash watchers in `rootiest-hub/deploy/failover/`, with the same policy, and proves it in a
simulator before it is trusted with a live service. **Exit** (design.md section 12): all simulator scenarios pass, a live drill per service class, and
the group A and B watchers retired. Then the Gitea move to Prometheus (`rootiest-ai-private` #55) runs as the pilot of a planned move, so the group C
bash scripts are never written.

M4 is the first milestone that **starts and stops services and moves traffic**. Until its last step it only watches and says what it would do, and the
bash watchers stay in charge.

## What exists today (surveyed 2026-10-18, read-only)

| | Group A | Group B |
|---|---|---|
| Home, backup | Atlas, Heracles | Heracles, Atlas |
| Services | Pocket ID, Tinyauth, Vaultwarden, Gitea, Opengist, Memos, Kutt, Portainer (and the stateless edge) | the support desk (status page and ntfy already run on both and follow DNS) |
| Watcher | `watch-fwd.sh` on Heracles, cron every minute | `watch-rev.sh` on Atlas, cron every minute |
| Promote | pin Cloudflare pool `racknerd`, `standby/PROMOTED`, stop the CI runner, `compose up` each service from the last pulled copy | pin pool `racknerd-2`, `PROMOTED-REV`, `compose up hub-support` |
| Failback | stop here, hand Portainer's files to rootiest, a forced-command SSH key makes Atlas back up its copies and pull this data cold, start; check `git`, `auth`, `vault` answer; unpin; clear the marker; resume the pull and the runner | stop the desk here, a forced-command key makes Heracles pull the desk and ntfy `user.db`, start; check `/healthz`; unpin; clear the marker |
| Boot guard | `boot-guard.sh a` (`@reboot` on Atlas): if Heracles is promoted, stop the stale copies | `boot-guard.sh b` on Heracles |

**The policy** (`core.sh`, shared by both, tested by `rootiest-hub/tests/test-failover-rev.sh`, 18 scenarios):

- **Down** means all three checks agree: HTTPS to the home's public address gets no response at all (a 5xx is alive), `tailscale ping` fails, and
  Cloudflare reports the home's pool unhealthy. A pool someone **disabled** means a human is in charge: the watcher does nothing. A Cloudflare check
  that fails 10 runs in a row says the watcher is blind (once an hour).
- Down for **3 min**: ask (ntfy Allow/Reject buttons, and MQTT to Home Assistant when configured; newest answer on any channel wins). Unanswered:
  re-sent every **5 min** with the same id. **Allow** acts now; **Reject** holds and asks again with fresh buttons every **60 min**; **no answer in
  30 min** acts. An undeliverable request does not start the clock. Recovery before promotion cancels the request and says so.
- Promoted, home healthy for **5 min**: ask about failback the same way. The home going down again cancels it. A failback that fails keeps serving
  and waits for the next reminder.
- Home Assistant is told how each request ended (`held`, `promoted`, `failback-done`, `cancelled`) so it clears the notification.

**What Hermes already has**: the manifest's `home`, `fallbacks`, `budget`, `edge.hostnames`, `edge.flip`, `promoted_marker` and `standby_containers`;
replicas in shadow (M3, the old pulls still feed the standby containers); signed action tokens with buttons switched off (M3.5d); host keys and signed
requests; Tailscale identity on the API; the kill switch and `mode: off | dry-run | on`.

## Two things the design has to bend to

1. **The unit that moves is a group, not a service.** Today a home outage moves every service of the group together, and the failback scripts move
   them back together. M4 keeps that: a **placement group** is a home and its ordered backups, and a service's placement record names its group's
   owner. Moving one service alone (the Gitea pilot) is a group of one.
2. **Heracles is the witness and the home of group B.** The witness cannot judge itself, and today group B is judged from Atlas. So **the decider for a
   group is the witness, unless the witness is the group's home; then it is the group's first backup.** That is exactly today's arrangement (Heracles
   decides A, Atlas decides B), and it keeps invariant 4 (never act blind): no host ever decides about its own outage.

## Rules until cutover

1. **One decider per group, ever.** Hermes acts for a group only once that group's bash watcher is switched off, and the watcher is switched off only
   by the cutover step that switches Hermes on (one command, which refuses while the other is active). Until then Hermes is `dry-run` for every group.
2. **Same markers.** Hermes reads and writes the bash markers (`standby/PROMOTED`, `failover/PROMOTED-REV`) so the boot guards, the pulls and the
   heartbeats keep working through the hand-over in both directions, and a rollback to the bash watcher needs no clean-up.
3. **Same data paths.** A promotion starts the standby containers on the data they use today (the old pulls' copies). Using Hermes's replicas instead is
   the replication cutover, after the shadow week, and separate.
4. **Never stop the last good copy** (invariant 3): every stop is preceded by a check that another copy is running or verified, and every step that
   fails puts the services back where they were serving, as the scripts do.
5. **Every action is a plan first**, recorded in `state.db`, shown by `hermes failover plan <group>`, killable with `tasks.off`.

## The pieces

- **Placement** (`internal/placement`, `state.db` schema 9): `{group, owner, epoch, since, reason}`, and each marker host's last answer. At first it is
  **derived** (the manifest's home, overridden by a promoted marker), so it describes today without deciding anything. Served at `GET /v1/placement`
  and fetched by every host, so each has the last copy (fail static).
- **The policy** (`internal/failover`): `core.sh` as a pure state machine, `Step(state, observation, now) -> (state, []Action)`, on a fake clock. No
  IO. Its tests are the 18 bash scenarios translated one to one (the golden tests), plus the cases the bash cannot express.
- **The checks**: the three probes (public HTTPS with a forced resolve, `tailscale ping`, and the third) and the blind counter. The third was the
  Cloudflare pool's state, read with a token on each decider; since the flip ([flip.md](../flip.md), step 5, 2026-10-26) it is the witnesses' view
  of the home's check URL, and the plans point the group's DNS target with the decider's DNS token where they pinned and unpinned the pool. A
  pool is still accepted in the manifest (`check.pool` with the `cloudflare` block), and no group has one.
- **Approvals**: the request goes out through `hermes notify` with signed buttons (Allow, Reject) instead of the `failover-reply` topic, and to MQTT as
  today. A press is checked with the action token (signature, expiry, target, single use) and forwarded to the decider. The `failover-reply` topic is
  read too during the hand-over, so an old button still counts.
- **The executor** (`internal/failover/exec`): promote and failback as ordered steps that mirror the scripts (pin, marker, stop the runner, compose up;
  stop, move the data home, check, unpin, clear), each with its undo. The data move on failback replaces the forced-command SSH keys with the Hermes
  API and the helper container of M3 (Portainer's root-owned files included), backed up first as today.
- **Fencing and the boot guard** (`internal/fence`, built): each real group's home runs a fence that looks every 30 seconds. It is what `boot-guard.sh`
  did once at boot (retired 2026-10-23, docs/rollout/bash-failover-retirement.md Phase 2), done continuously, and it only ever **stops**: it has no way to start anything. The policy is one pure function, `fence.Decide`,
  which the daemon and the simulator both call, so what the simulator proves is what runs. It stops the home's copies of the group's services only when
  all of these hold:
  - the placement names another owner, and that owner's marker was heard **within 2 minutes** (with two backups, the one that holds it: [second-backup.md](second-backup.md)) (fail static: a home that cannot hear the backup changes
    nothing, as before);
  - the promotion has been the placement for **a minute** (a marker set a moment ago may not be a promotion under way);
  - the kill switch is off; and
  - this host's own **receive of this promotion** has not begun. A receive plan made since the placement changed, running, done or failed, holds the
    group: from then on the home's copies are the failback's to start and stop, and the backup's marker is still there until the failback clears it.
    An undone receive holds nothing: it left the home stopped and the backup serving.

  The copies are the running containers of the group's services' compose projects on this host (compose labels), narrowed to the compose services
  the group's `receive.containers` names (the hub stops only `hub-support`). They are stopped with `docker compose stop`, never removed. A stop is
  recorded as a `fence` failover event and told to the owner at **critical**; one that fails is tried again at the next look.

  **The host that holds the group is asked right before a stop** (`fence.Spare`; `GET /v1/placement`, `markers[].present` and `.copies`). What was
  heard may be two minutes old, long enough for a move to be undone and the home's copies to run again, and nothing starts what the fence stops.
  Nothing is stopped when that host cannot be asked, says that it has no marker (or a superseded one), or says that none of its copies runs: there
  is then no second writer, and these copies may be the only good ones. A host that has the marker and says nothing of its copies (its Docker does
  not answer, or its Hermes is older) is taken to run them, since leaving stale copies up beside it would be two writers. What was left running is
  a `fence` event, once per reason, and is asked about again every 30 seconds: a home that reaches the new owner only after a while is stopped then.

  `failover_groups.<g>.fence` is `dry-run` (the default: it says once per change what it would stop, and stops nothing), `on`, or `off`.
  `hermes failover fence <group>` shows, read-only and whatever the mode, what the fence sees (the marker, how fresh, the receive, the copies running
  here) and what it would do. Self-fencing (a home that sees neither the internet nor its decider) is separate and not yet in the daemon.
- **The flip** (design.md 7.5): for groups A and B the flip was the Cloudflare pool pin; since 2026-10-23 it is a DNS target Hermes points
  ([flip.md](../flip.md)), and since 2026-10-26 there are no pools (step 5: groups A and B drilled without them, the load balancers deleted). The Gitea pilot needs no Caddy upstream snippet or SSH shim on the edges: Prometheus serves it
  behind a target of its own ([gitea-move.md](gitea-move.md)).
- **The simulator** (`internal/sim`): virtual hosts, each with a fake Docker, file system, clock and network (partitions, crashes, a hung service, a
  dead Cloudflare), running the real policy and executor against fakes of the probes and the notifier. The invariants of design.md section 3 are
  checked after every step of every scenario.

## Milestones

Each is useful on its own, and the bash watchers stay in charge until M4e. M4g extends M4 after the pilot. Sizes: S about a PR, M a few PRs, L a series.

### M4a: placement, observed (M)
Manifest `failover_groups` and `failover` (with the adoption rule of decision 1, and its notes in `hermes manifest check`), `state.db` schema 9, placement derived from the manifest
and the markers, `GET /v1/placement`, `hermes placement`, fetched by every host. Read-only. Proven by showing today's placement on all five hosts,
and Group A as promoted during a drill.

*Built (2026-10-19).* Part 1 (#90) is the manifest. Part 2 is the placement: every 30 s each host asks the first backup of each group (from its own
file when that is itself) whether it has its promoted marker, through `GET /v1/placement`, records the answer, and records a group's owner when it
changes, with the epoch one higher. A host that does not answer is remembered as it last said, and its groups are marked stale after 5 minutes;
before anything is heard a group has no owner. Because a host has one marker, the manifest now refuses a host that is the first backup of two groups.
The witness epoch is left for the adopt flow, which is what changes it.

### M4b: the policy and the simulator (L)
`internal/failover` (the state machine) with the 18 golden tests, then `internal/sim` with the scenarios of design.md section 10: owner crash, hung
service, partition then heal, witness loss, reject and silence, capacity refusal cascade, failback with writes on the backup, simultaneous failures, a
decider that dies mid-promotion. No live effect; runs in CI.

*Part 1 built (2026-10-19): the policy.* `internal/failover` is `core.sh` and the two watchers' own rules (the disabled pool, the blind counter) as
`Step(config, state, checks, now, effects) -> state`. Asking, promoting and failing back go through an `Effects` interface rather than being returned as
a list of actions, because the policy needs their result before it goes on (an undelivered request does not start the clock; a failed promotion leaves
the request standing). The 18 scenarios of `test-failover-rev.sh` are translated one to one (`golden_test.go`), with tests for what they do not cover;
mutation-checked. Kept from `core.sh` as it is: a tie between answers goes to Reject. **Departures:**
- After a failback that fails, `core.sh` still sees the Allow that started it as the newest answer, so it tries again every minute, against its
  own comment. Hermes ignores that answer and waits for the reminder.
- Decided after the shadow week (#94, 2026-10-23), the two behaviours that were kept until then:
  - *A Cloudflare check that cannot be made no longer ends an outage under way:* while HTTPS and Tailscale still fail it is no new information,
    and the outage and its request stand (core.sh cancelled the request and started the clock over, so a token problem during a real outage
    delayed the failover). An unreadable check still never starts an outage, and either other check answering still ends it.
  - *A failed promotion backs off:* it is tried again after 1, 2, 4 and 8 minutes, then every 15, instead of every run. The "failover blocked"
    notice is sent once, then again only when the error changes or an hour has passed (`BlockedEvery`). The request stands meanwhile, and a
    success clears the count.

*Part 2 built (2026-10-19): the simulator.* `internal/sim` runs one group on virtual hosts (crash, hang, internet and tailnet links, capacity),
a fake Cloudflare (health, pin, disabled, unreachable), a scripted owner and the traffic that writes to whichever copy it reaches, with the real
policy deciding once a simulated minute. Promote and failback are a model of the scripts (ordered steps that can be repeated, a crash between any
two) until M4d. After every minute it checks: never two writers, never lose the last good copy (no copy takes writes on stale data, and the newest
write is always on some copy), a human decides, never act blind. The scenarios of design.md section 10 pass: owner crash with silence and with Allow,
Reject, a hung home, the home losing only the internet, partition then heal (fenced the minute it can see the backup), the decider lost before the
home, a blind decider, no room, both down then the backup back, the decider dying mid-promotion and mid-failback; and two runs are identical.
What it found:

- **Fixed:** `failover.Step` changed the requests inside the state it was given, so a run that died half-way had already changed the "saved" state.
- **For M4d: the decider's own record, not the marker, says whether it promoted.** The bash promote sets `PROMOTED` before it starts the services;
  a watcher that dies between the two comes back, sees the marker, takes the group as promoted, and the services stay down. Hermes keeps the plan
  in `state.db` (rule 5) and finishes it.
- **A gap in today's design:** the home cut from the internet and from its backup but still reached by the owner's device over the tailnet. All
  three checks say down, the backup is promoted, and the device keeps writing to the home: two writers
  (`TestASplitTailnetWithoutTheNewFencesGivesTwoWriters`). Closed by the second opinion and the self-fence of M4d, modelled in the simulator
  (`TestASplitTailnetIsCaughtBy...`, the whole-network blip, the pinned pool that keeps a returning home stopped).

### M4c: the shadow decider (M)
The real checks run on each group's decider next to the bash watcher, and the policy runs on them in `dry-run`: it logs what it would ask and do
(`shadow: group A would ask (down 3 min)`) and records it, and `hermes failover report` compares that with the watcher's `rev.log`. Nothing is sent. A
week with no disagreement is the gate for M4e. Needs the Cloudflare read token on Heracles and Atlas.

*Part 1 built (2026-10-19).* Each group's `check` and the account (`cloudflare`) are in the manifest; the decider (Heracles for A, Atlas for B)
runs the three probes once a minute (`internal/failover/probe.go`: HTTPS with the home's public address forced, as `curl --resolve`;
`tailscale ping -c 2 --timeout 5s`; the pool read with the host's own token, read afresh each time) and the policy on them with effects that
only record (`internal/failover/shadow.go`). The shadow keeps its own state in `state.db` across restarts, as if it had acted: every request
counts as delivered, it hears no answers (the owner answers the bash watcher's requests), every action succeeds. It records each change of the
checks and of the bash watcher's marker, and everything it would ask, notify or do (`failover_events`, kept 30 days); the journal says the same
with `shadow:`. `hermes failover check <group>` makes the checks once (as `watch-*.sh --check`), `hermes failover status` and `events` show the
shadow. The shadows began on 2026-10-19 at 04:30 UTC, after the deploy, and both deciders' checks matched `watch-*.sh --check`.

*Part 2 built (2026-10-19): the report.* `hermes failover report` (on each decider) reads the shadow's decisions and the watcher's `rev.log`,
which say them in the same words (the port kept core.sh's log lines), and pairs each decision (down, ask, promote, recovered, home back, home
down again, fail back) with the other's within 2 minutes (the cron minute against Hermes's). A promotion or failback the owner allowed is matched
within the approval time after it, and the shadow's action after a Reject is expected: the shadow hears no answers. Resends and notices are not
compared. It exits 1 on any decision found on one side only, so the gate of M4e is `hermes failover report` exiting 0 on Heracles and on Atlas
for 72 hours (a week until 2026-10-21), together with a drill of the group in both directions: a quiet period alone matches no decisions (it only shows
that the shadow raised no false alarm), the drill is what puts decisions on both sides. A drill group (`drill: true`) has no bash watcher, so the
report lists it and does not compare it (`--manifest`; without a manifest it cannot tell and says so).

*Part 3 built (2026-10-19): the second opinion, in the shadow.* When the decider's own `tailscale ping` of the home fails, it asks every other
host at once (`GET /v1/reach?target=<home>`, 10 s); one that reaches the home makes the check up, and the checks event says who
(`(second opinion: hestia reaches it)`). A host that does not answer gives no opinion. `hermes failover check --second-opinion <group>` asks
them now, as if the decider's own ping had failed. This is the one place the shadow can disagree with the bash watcher on purpose: in a split
that a witness can see, the watcher's decisions show as "bash only" in the report, with the second opinion in the shadow's checks.

### M4d: actions, rehearsed (M to L)
The executor, fencing and the signed approval buttons (`ActionsEnabled` comes on for failover requests only). Tried end to end in the simulator, then
on the real hosts with a **drill mode** (like `drill.env`: simulated checks, self-expiring after 60 minutes) that sends `DRILL` requests and runs a
promotion against a service class that is safe to stop, still with the bash watcher in charge of the group.

**Drill groups (E4e-1, 2026-10-19).** A failover group with `drill: true` exists only to be drilled: throwaway services, decided like any
group, promoted and failed back by the real plans, but only in drill mode (E4e-2), on simulated checks. It needs a `marker` of its own (a file
on the first backup other than any host's `promoted_marker`), so a drill never touches the marker the bash scripts and the boot guard read; with
its own marker it may share a first backup with a real group. It may have no check, or a check without a pool: its plans then pin and unpin
nothing. The shadow never judges a drill group and the placement leaves it out (hosts report only their `promoted_marker`).

**Drill mode (E4e-2, 2026-10-19).** `hermes failover drill start <group>` on a drill group's decider writes `drill-<group>.json` in Hermes's
data directory: the checks see the home as down, for an hour (`--for`, at most 2h; it then expires and is removed). `drill home` makes them
see it healthy again, `drill end` turns drill mode off. The decider's drill runner (in `hermes run`, for drill groups it decides and is the
first backup of) runs the policy on those made-up checks every 30 seconds with real effects, as the live decider will: `DRILL:` requests with
the signed Allow and Reject buttons (ids `drill-…`), the real promote and failback plans through the executor (its lending window, its key to
ask the home to receive), the statuses for Home Assistant, and every step in the failover events (`hermes failover events -g <group>`). The
request and the failback come after a minute, not three, as with `drill.env`. Outside drill mode it does nothing.

**The live runner (M4e, built 2026-10-22).** `failover.Live` is the drill runner with the shadow's real checks (and second opinion) instead of drill
mode's made-up ones, and real requests and notices: nothing is marked as a drill, and the notices the bash watchers sent at high priority (took
over, failover blocked, a failback that failed) are critical, so a maintenance window does not hold them. It runs once a minute on the group's
decider when that host is also its first backup (where the plans run: A on Heracles, B on Atlas) and judges the group **only while the takeover
file** (`takeover-<group>.json` in Hermes's data directory, written by `hermes failover takeover`, not built yet) **is there**; without it it makes
no check at all, and the shadow keeps recording. With it the shadow stops (nothing is recorded twice). Its policy state is its own
(`<group>@live`) and starts from nothing at each takeover: a state older than the takeover file is from an earlier one and is dropped. The
approval, the plans and the statuses are the drill's (`groupActions`). Deployed with no takeover file, a deploy changes nothing.

**Takeover (M4e, built 2026-10-22; the bash side retired 2026-10-23).** `hermes failover takeover <group>`, on the group's decider (which is also
its first backup), with `--check` to ask whether it can be done now without doing it, writes the takeover file: from then on the live decider
judges the group and the shadow only records. It refuses, changing nothing, unless the group is not already taken over, the kill switch is not
set, the live decider has run in the last 3 minutes (`live-<group>.ready`, so a host with no host key, notifications or lending window, which could
not decide, is never given a group), the home is healthy by all three checks, both plans build, the standby is ready (no failed check and no image
skew, `hermes failover check-standby`), and the promoted marker is absent. It is recorded in `failover_events` (kind `takeover`).

Both real groups were taken over from their bash watchers on 2026-10-22 (group B at 03:30 UTC, group A at 03:59 UTC). Then the takeover also
commented out the watcher's cron line under the watcher's own lock (`failover_groups.<g>.watcher: {script, lock}` in the manifest), and
`hermes failover handback` was its reverse. Once the bash failover was retired (docs/rollout/bash-failover-retirement.md), `handback` had nothing to hand back to
and was removed with the `watcher` key; a takeover now only switches Hermes on, as it would for a new group.

**Undoing a takeover** (2026-12). `hermes failover takeover --undo <group>`, on the host that took it over, has Hermes stop deciding the group **there**;
`--check` beside it only says whether that can be done now. It hands the group to nobody, which is why it is not called a handback: a later decider
that has taken the group over decides it from then on ([second-backup.md](second-backup.md), D1), and with none nobody does. To keep every decider from
acting, hold the group (`hermes failover hold <group> <why>`). It waits up to 30 seconds for a run of the live decider to end, and refuses, changing
nothing, unless:

- the group is taken over here, and the kill switch is not set;
- the group is idle: not promoted, the marker absent, the home not down, no request open, no plan running, and the last one not failed;
- drill mode is off, and the home is not still to be started again after a drill or an undone promotion (the live decider does that, within minutes).

It removes the takeover file and records a `takeover` event. A planned move needs it when the group is taken over on the host it moves to. On a host the
manifest no longer has decide the group, the file is only a leftover, which would take effect the day the host becomes a backup again: there it refuses
only for the kill switch or a plan that runs. `/problems` of the group's first decider names a group it has not taken over.

- `hermes failover status` lists each group this host decides with its **decider**: `bash (shadow: would be)` while its watcher decides (the
  shadow's state, as if it had acted), `hermes since <time>` once taken over (the live decider's real state: promoted or at home, the open
  request, the last run; `no run yet` until its first). `--json` has `decider` and `since`.

**A drill of a real group (M4e, built 2026-10-22).** `hermes failover drill start|home|end <group>` also works on a group that has been taken over,
and then runs on the **live decider**, not the drill runner: the made-up checks, the timings of a drill (a minute) and `DRILL:` requests and
notices (warnings, never critical) replace the real ones, but the state, the plans and the markers are the group's real ones, so a drill that ends
half-way (the drill expires, or `drill end` with the group promoted) leaves a promoted group that the live decider, on its real checks, asks to fail
back at the normal timings. Nothing is orphaned. `start` refuses unless the group is idle (not promoted, no request open, no plan running or
failed, no marker), and then **has the home stop its services**: a signed `POST /v1/failover/quiesce` (`docs/api.md`) runs a plan on the home that
stops the group's services, as a receive's first steps do and nothing else, so the home and the promoted backup never write at once (the old
`drill-b.sh` stopped the desk by hand). The drill is written only after the home says done; a plan that fails starts what it had stopped again. The
record `quiesced-<group>.json` is what has the live decider ask the home to start its services again (an `unquiesce` plan, by the same request name)
when a drill ends with the group not promoted and no promotion asked for; a promoted group is brought home by its failback, whose receive starts them.

**The standby readiness check (2026-10-22).** A promotion is only as good as the backup's ability to start the group's services, and nothing asked
before the promotion began (group A's first drill: a missing Docker network, Kutt built from source with no build context or image on Heracles, Gitea's
image pulled while the group was down, four services on other images than the home's). `hermes failover check-standby [--json] <group>`, on the
group's first backup (where the plans run), asks it on a quiet day. It is strictly read-only: it reads, and starts, pulls and creates nothing.

| Check | Fails when | Warns when |
|---|---|---|
| `compose` | the directory is not there, or `docker compose config` cannot read it (a missing `env_file`, a bad variable, an unreadable include) | |
| `network` | a network the services declare `external: true` (as `docker compose config --format json` resolves it) does not exist; the project's own networks are created by `compose up` and are not asked for | |
| `image` / `build` | a built service has neither its image nor a Dockerfile in its build context here | an image is not here and would be **pulled** while the group is down, or a built image is not here but could be **built** (slow, and another build) |
| `skew` | | an image is another one than on the home (its `/v1/services`): a newer version may migrate the data forward so the home cannot read it back (#139); an image each host builds itself always differs, so ship one image to both; or the home runs the image under another tag than the compose file here names (a move of the tag this host missed) |
| `home` | | the home could not be asked which images it runs (its Hermes restarting in a deploy, or down): skew is not judged. Said, not guessed, and not skew: it refuses a takeover but tells no one |
| `data` | each part (database or file tree) of the standby copy Hermes installs was last refreshed longer ago than the `replica-standby-stale` allowance (`max(20 min, 3 intervals + 5 min)`), or never; or the service has `data` and Hermes installs no copy of it here, unless it says `standby_copy: none` ([manifest.md](../manifest.md#failover-groups)) | |
| `disk` | free space under Docker's data directory is below the disk guard's `low` (5 GiB without one) | |
| `prune` | a `ci_image_tags` pattern of the host's `prune` task matches a standby image, or the crontab has a `docker image prune -a` (a standby container is stopped by design, so its image looks unused) Run from a shell, a crontab that cannot be read is a warning; the daemon runs with `NoNewPrivileges`, which refuses the setgid `crontab` command, so there it judges only the prune task and says the crontab was not read (the first step of a promotion once warned "may not be able to start every service" for this reason, 2026-10-23). |

A live service (the hub) is judged on the containers a promotion starts (`standby_containers`), not the whole compose project. Compose is asked
(`docker compose config`) rather than the manifest, because only compose knows the files, includes, variables and external networks the services
really use. The first live run (Heracles for group A, Atlas for group B) found everything ready for A, and a real warning for B: `hub-support` on Atlas
runs another `rootiest-hub:latest` build than Heracles does.

*Where it is used, and what it does with a failure:*
- **`hermes failover takeover <group> --check` and the takeover itself refuse** on any failure (`the standby is not ready: gitea: network: ...`)
  and on image **skew** (#139: `hermes update services --sync-standby <group>` fixes it): at takeover there is no outage, so it is fixed first.
  Other warnings do not refuse.
- **The promotion's first step is told and never stops it** (`check the standby is ready (told, and the promotion goes on)`): it logs what it
  found and sends a notice (critical for a failure, a warning for a caveat) naming the services. Refusing would be wrong here: with the home down a
  promotion with a known gap (one service that cannot start) beats none, and the degraded promotion above carries on without it.
- **A standing report-only run** every 30 minutes on a group's first backup raises drift findings (`standby-not-ready`, warn, for a failure;
  `standby-caveat`, info, for a warning) that clear when fixed, so it is found on a quiet day. When it finds **skew** that it did not find the
  run before (it appears, or changes), it also sends a warning notice ("heracles runs other images than atlas for group a") naming the
  services and the command that fixes it; once per change, not every half hour. New skew is told only when a **second look** 5 minutes later finds
  the same: a deploy that ships one image to both hosts replaces the containers one host after the other, and a check in between used to tell a
  difference that was gone seconds later (2026-12-30, `hub-support`). The drift finding shows from the first look. What it told is kept in `~/.local/share/hermes/standby-skew.json`,
  so a restart does not tell the same skew again. A run whose home could not be asked (`home`: a deploy restarting the home's Hermes) judges no
  skew, tells nothing and leaves what was told as it was; before 2026-12-02 it was told as skew ("atlas runs other images than heracles"), a
  false alarm at every deploy that restarted a home while its backup was checking.

Not built: a signed host-to-host request to run it elsewhere. The plans run on the group's first backup, which is also where the check runs and
where takeover runs, so nothing needs to ask another host.

**Keeping the standby on the home's images (#139, 2026-10-23).** The compose files use floating tags (`gitea/gitea:28`, `vaultwarden/server:latest`),
so each host runs whatever it last pulled. In group A's first drill Heracles ran a newer Pocket ID than Atlas, migrated the database forward while it
served, and the failback stopped at "database version is newer than application version". The rule: **the home is the reference, the standby
follows it exactly**. Updating the home stays the owner's decision; then the standby is synced. `hermes update services <group>`, on the group's
first backup:

- *Without a flag* it prints, for each image a promotion would start here (the same walk as `check-standby`), the home's image ID, this host's, and
  what a sync would do: `MATCH`, `PULL` (the home's registry digest pulls exactly its image), `SHIP` (compose builds it, or the home's image has no
  digest: no registry has it, ship it with `docker save | docker load`, as rootiest-hub `deploy/ship.sh` and `ship-kutt-image.sh` do), `DIFFERS`
  (the home runs the image under another tag than the compose file here names) or `UNKNOWN`
  (the home runs no container of it). It names the moves of a tag this host missed (below). It changes nothing. `--json` prints the plan.
- *With `--sync-standby`* it first makes the moves of a compose tag this host missed ("A group's backups follow a move", below), then pulls each `PULL` image by its digest (`docker pull repository@sha256:...`), tags it as the compose file names it
  (`repository:tag` when the compose file pins `repository:tag@sha256:...`: Docker does not tag with a digest, and compose finds a pinned image by
  its digest alone), lists the images again and checks each is now the home's (another ID after the pull: `FAILED`, "another platform?"). It
  **never stops, starts or recreates a container**: the standby's copies are stopped, the old image stays with them, and the next promotion's
  `compose up` starts the new one. Each pulled image is a failover event (`update`, `hermes failover events -g <group>`). Exit 1 when one failed,
  or still `DIFFERS`: that tag was not moved by an update Hermes has on record, and a person must change it.
- *It refuses* (and pulls nothing) under the kill switch, in drill mode, and unless the group is idle (not promoted, no request open, no plan
  running or failed, no marker): a promoted standby's images are the group's live ones.

The home reports each container's digests in its catalog (`image_digests` in `/v1/services`), so the home must run a Hermes that has them. With
Docker's containerd image store (Atlas and Heracles) a built or loaded image has a `name@sha256` digest too, so a digest does not prove a registry
has the image: its pull fails (a pull by digest never fetches another image) and the message says to ship it. The rest of #139 is the update of the home and `version_lock` convergence (both below) and the takeover's refusal on skew (above).

**Updating the home (#139, 2026-10-23).** The other half of keeping the images in step: the owner updates the home, and Hermes does it one
service at a time, checks the new version is healthy, rolls it back if it is not, and has the standby follow each service at once. On the group's
home:

- `hermes update services --home <group>` asks the registry what each image's tag points at now (`docker buildx imagetools inspect`, which pulls
  nothing) and compares it with the image the service runs: `UPDATE`, `CURRENT`, `LOCKED` (below), `BUILT` (built here: kutt, and an image with a
  bare name the registry does not have, as the hub's `rootiest-hub:latest` that `ship.sh` loads; both are shipped by their own scripts), `STOPPED`
  (an update starts nothing), `NOHEALTH` (below), `NOBACKUP` (a database of its compose project that an update cannot archive, below) or
  `UNKNOWN`. It changes nothing. A compose file that pins a digest
  (`vaultwarden/server:1.37.4@sha256:...`) starts that image whatever the tag points at, so the registry is not asked: the pinned digest is
  compared with the image that runs, `CURRENT` "the compose file pins the image that runs", or `UPDATE` when the compose file names another one.
  A rollback of such an update restores the data, but compose starts the pinned image again: name the old one in the compose file to go back
  (#256). An update that moves the compose file to a newer tag itself (#277, "Newer versions", below) keeps the file and puts it back.
- *Data without a copy.* The plan lists the read-write data of each service that an update keeps no copy of, for a service that is current too, so
  that it is known before a rollback needs it. It warns and does not hold, unlike `NOBACKUP`: a database always has data a new version migrates, while a
  writable mount may as well be a cache, and holding each would stop those services' updates, fixes included, the night this came.
  `update.no_archive` says it is meant ([manifest.md](../manifest.md#updates)).
- *`version_lock`.* A lock on a tag (`gitea/gitea:28`) holds the service: it is updated within that tag only when named with `--service`. A lock on
  a digest (`repository@sha256:...`) is the target: the home converges on it (`UPDATE` when it runs another image, `CURRENT` "at its version_lock"),
  whatever the tag points at, and the registry is not asked; the standby then follows as for any update. A lock that names another image than
  the compose file is `LOCKED` and never acted on: one of them is wrong (another repository, another tag than the compose file's, or another
  digest than the compose file pins). The `image-lock` drift finding accepts a digest lock (`repository@sha256:...` or
  `repository:tag@sha256:...`) when the running image was pulled as that digest.
- *A daily report* (until #278). Each real group's home asked the registry once a day and a service it could update was an info finding,
  `update-available`. The scheduled update task replaced it ("The scheduled update", below): the finding now comes from the task's last run, on
  the hosts that have the task.
- `--apply [--service S,...]` updates each `UPDATE` service in turn, as an `update` plan in `state.db`: keep the old image as `<repo>:hermes-prev`
  (nothing prunes it), pull the new one by its digest, put up the service's Caddy maintenance page (`hosts.<h>.maintenance_pages`), stop the
  service, archive its data (`BackupData` of its data entries, a consistent copy since it is stopped; of a `no_archive` service only the
  databases, as a receive does; of a service whose manifest sets `update.archive` only those paths, hermes #349) to
  `~/.hermes-update/<group>/<plan>.tgz`, point the tag at the new image, recreate the service, take the page
  down, and wait until it is healthy: **the commit**.
- *Its compose project* (hermes #276, 2026-11-22). A service is one compose service of a project that may run others (a Postgres or Mongo
  sidecar, a cache). The archive must be a copy of data nothing writes, so when the update archives data it stops **every compose service of the
  project that runs**, not only the one it updates, and starts them all again; each of those with a Docker healthcheck must be healthy again
  before the commit, and a rollback starts them all on the restored data. A **database** in the project (an image named `postgres`, `pgvector`,
  `mongo`, `mariadb`, `mysql` or `couchdb`, Immich's `immich-app/postgres` included), the sidecar or the service itself, has its data folder
  archived with the service's data even when the manifest's `data` does not list it: the bind mount of its data folder
  (`/var/lib/postgresql/data`, `/data/db`, `/var/lib/mysql`, `/opt/couchdb/data`), else every bind mount it has under the home directory. A
  stopped database's files are a consistent copy, and restoring them puts back the schema a new version may have migrated, which a dump would
  not do by itself. A database whose data is in a Docker volume, outside the home directory or in no mount at all cannot be archived, so it could
  not be rolled back: the service is `NOBACKUP` and not updated. No failover group's service has a database sidecar today (each is one
  container on SQLite, BoltDB or files, or built here), so this changes no group's update; it matters for the services outside the groups. An
  update that archives nothing stops its own compose service, and with it **those that share its network** (`network_mode: service:<it>`, directly or
  through another): recreated alone, it would leave them in its old container's network, where nothing reaches them, as the update of `ha-tailnet`
  left its relay on Hestia on 2026-12-16. Their health checks are waited for before the commit too. Then it asks the first backup to follow (the signed `POST /v1/update/sync`, `docs/api.md`)
  before the next service, so the standby is behind the home for one service at most.
- *One plan per project* (hermes #284, 2026-11-23). The images of one service's compose project that have an update (Immich's server and machine
  learning) are updated by **one plan**: keep and pull each, stop the project once, archive its data once, move every image, start the project
  once, and wait for each image's health before the commit. Each image had its own plan before, and the project was stopped and archived once per
  image (two identical 139 MB archives of Immich's Postgres, two minutes apart). Reusing the first archive for the second image was the other
  way, and it is not safe: by then the first image's new version has run and may have migrated the data, so the second image's rollback would put
  that version on data from before it. A failure before the commit now rolls every image of the project back together, which is what a project
  released as one (Immich) needs. Each image still has its own event and its own follow by the backups. The archive is owned by the user Hermes
  runs as, mode 0600 (it was root's, and only sudo could remove it), and an event names it only when there was data to archive.
  `hermes update archives [--verify] [--json] [group|services ...]` lists what is kept there, by update and newest first (each update's `.tgz`
  and compose file, size, mode); `--verify` reads every `.tgz` through to its end (the gzip checksum and every tar entry) and exits 1 if one
  fails. It is read-only, and it is how the `agents` user, which cannot read the owner's home, checks that an update's way back exists.
- *The follow* (hermes #259, 2026-11-22). The backup learns the home's images from the home's catalog (`/v1/services`), which the home's scans
  refresh, not the update: asked right after the commit, it can still list the old container, and the new image was then `UNKNOWN` ("the home runs
  no container of it") and silently not pulled (Memos, 2026-11-13). So the request names the image the service runs now (`updated`: the compose
  file's reference, the image ID and its registry digests, read from Docker after the commit), and the backup takes that as the home's image for
  the reference whatever the catalog lists. A backup whose Hermes predates the field refuses it (400) and is asked again with the group alone,
  following the catalog as before. Each answer is then judged on the updated image: the backup must end with it `SYNCED` or `MATCH`. `UNKNOWN`,
  `SHIP`, `FAILED`, or no item for it at all, is a failure: the run stops with exit 1 and says to run `hermes update services --sync-standby
  <group>` on that backup. The summary counts every action (`heracles follows: 1 synced, 7 already matched`, plus `1 unknown`, `1 to ship`,
  `1 failed` or `1 not read` when there are any), so nothing a backup left undone is hidden. An `UNKNOWN` for another image (a service the home
  does not run) is counted but does not fail the run. The host's maintenance window is open meanwhile, so notices below critical are held:
  sized to the job (#276), it is opened, or extended, before each service for that service's budget (the pull's 15 minutes, 10 for the archive
  and a rollback's restore, every health wait, once more after a rollback, and 15 for the standby's pull), so a long run never outlives it and a run that dies leaves one that
  ends by itself within a service's budget. A window the owner opened is left as it is; the run's own is closed when the run ends.
- *The rollback* is the plan's undo, when any step before the commit fails (a pull, or a new version that is not healthy in 5 minutes): stop the
  new version, point the tag at the old image again, stop the whole project, **restore the archived data** (only the paths archived, so with `update.archive` only those; what is there
  is moved aside to `<path>.hermes-undone-<plan>`, kept for a person), start the old version and take the page down. Restoring the data is what makes a rollback possible after a migration (the
  Pocket ID failure of 2026-10-22). What the new version wrote during its health window is lost; it is in the moved-aside copy. The run goes
  on with the services after one that was rolled back and runs as before (its exit code is 1 all the same); it stops at a new
  failure that needs a person, and at a standby that did not follow.
- *A version that was rolled back is not tried again by itself.* When the new version did not start or did not get healthy, the registry digests
  the update took are kept in `state.db`, and the plan holds the service (`REJECTED`, with the day and the reason) until the registry offers
  another image, whether for the same tag or a newer one. The images of one project count together: one that is new makes it another update.
  Naming the service (`hermes update <service>`, `--service`) tries it again. An update that failed for another reason (a pull, a stop, the
  archive) is tried again by the next run.
- *A start or a stop that fails halfway.* A `docker compose up` that fails can leave part of the project running (the database, not the app), and
  a container that runs keeps its data folder when the restore moves it aside. So the project is stopped right before the restore, whatever
  failed, and nothing is restored when that stop fails: the update then ends failed and needs a person, the maintenance page still up. A `docker
  compose stop` that fails can leave part of the project down: the project is started again, the data untouched. Taking back a copy of a live pair
  does the same when its stop fails. An update that has begun runs to its end, forward or back: nothing cancels it between its steps.
- *A crash in the middle of a rollback* finishes the rollback when the plan is carried on, and never starts the rejected version again: the plan's
  record says that its undo has begun ("One rule for a plan that is cut short", below). The restore it may have interrupted runs again: what the
  new version wrote stays in `<path>.hermes-undone-<plan>`, and only the copy the first restore made is replaced.
- *Back as it was.* After a rollback the project is judged as the new version was: every health check, then each of its containers running, the
  updated ones on the image from before. Only then does the update say that the old version runs again (`rolled back`). When one of them does not,
  the service is reported as failed, with what is not as it was, and needs a person.
- *An update that failed and was not undone* holds its service, or its whole group: nothing of it is updated, the rest of the host is, and
  `/problems` has a line for it. Once a person has put it right, `hermes update resolve <service> | <group>`, on that host, shows the plan (the
  step, the error, its archive, a maintenance page that is still up) and changes nothing; with `--yes` it records the plan as undone, with an
  event, and the service is updated again. The version that failed stays held, as above. It refuses a plan that is carried on by itself (but for one
  whose undo was cut off, which may keep failing: `/problems` names the command, and it then ends the tries), and one that is not an update's: `hermes failover resolve` ends those, and refuses an update's in turn. `hermes failover plans` lists both kinds.
  An interrupted update whose steps are planned otherwise by then (another Hermes, another manifest) cannot be carried on: it ends as failed, and
  waits for a person in the same way.
- *Healthy* is the container's Docker healthcheck (Gitea, Pocket ID, Tinyauth, Vaultwarden, Opengist), else the service's `health.http`: a
  public URL, fetched at the home's public address through Caddy (as a failback's verify is), that must answer 200 (Memos `notes.rootiest.com/healthz`,
  Kutt `rootiest.link/api/v2/health`, Portainer the Caddy health route `/.well-known/rootiest-health`). A service with neither is `NOHEALTH` and
  not updated: "running for a minute" does not prove a version works. A `health.http` with `{host}` is not probed by an update (yet). Last, a
  `health.tcp`: the port must accept a connection, at this host's tailnet address for `{host}` (the Portainer agent, whose image has no shell or
  HTTP client for a healthcheck and whose API answers only the Portainer server). It is the weakest of the three, "it listens", and is for a
  service that offers nothing better.
- *It refuses* under the kill switch, while the group is promoted (the home's copies are stopped), while the home's self-fence has stopped them, while a plan of the group runs on the home (a
  receive), or after one failed. An update a crash interrupted is carried on first, as it was planned (`~/.local/share/hermes/update-<group>.json`
  holds it until its plan ends). When another host serves the group by then, the home withdraws the update instead, wherever it was cut off, in its
  rollback too: the compose file and tags name the images from before again, the data archived before the update is back (what was there is moved
  aside, as in a rollback), the maintenance page is down, nothing is started, and the plan is recorded as undone. Until then the home refuses a
  failback, and a request to start its services: a failback replaces the data, but after a promotion that is itself undone the home's
  services start on what is there. A withdrawal that fails is tried again, until it succeeds or a person releases the group (`hermes update
  resolve`). Every outcome is a failover event (`update`).
- *One update run at a time on a host.* An applying run (this command, `hermes update`, the scheduled task) holds a lock from its first check to
  its end (`~/.local/share/hermes/update.lock`); a second one is refused meanwhile ("another update runs on this host"). A dry run takes none, and
  neither does a promotion, a failback or a receive: they never wait for an update. What keeps the two out of one group is that a group has one
  running plan. An
  interrupted update is carried on only under the lock, so a plan that another process is running is never taken for one a crash left behind.
- *An interrupted update* (a crash, a reboot, a session that dropped) is carried on by the next run that applies, before it plans anything: every one
  on the host, also when one of them does not end well. The scheduled run counts it as an item of its plan, so it is carried on when nothing else
  has an update. Hermes also looks a minute after it starts, and every minute until nothing is left to wait for: Docker must answer, a helper
  container that a crash left at work must have ended, no update may run here, the kill switch must be off, and for a group each backup must have said since the start that it does not serve it, or the one that serves
  it that it does (the update is then withdrawn). Until then
  `/problems` has a line for it, and a dry run names it (`interrupted: ...`). The project may run again by then (Docker starts its containers with
  the host), maybe on data that is about to be archived: so a plan carried on stops it again first, and when it had been started, starts it and
  waits for every health check again before the commit.
- *Not needed:* telling the decider. It asks to promote only when all three checks fail, one of them `tailscale ping` to the home, and recreating
  a service never takes the host off the tailnet.

**Updating every service (#276, 2026-11-22).** The home's update needs a group, and most services are in none (Mattermost, ntfy, Immich, Joplin,
Wakapi, the runners). `hermes update [--dry-run] all | <service>`, on the host that runs them, is the same plan, archive, health check and
rollback for every service on the host, within the tag its compose file names unless the manifest gives it a range ("Newer versions", below;
the scheduled run is #278):

- *What it covers.* A service runs on a host when the host is its home or one of its `live` hosts. One outside the failover groups is this
  host's to update. One in a group is updated **through the group's home update** (`hermes update services --home --apply <group>`, above), so
  the standby still follows: `all` runs each group this host is the home of first, `hermes update <service>` of a group's service runs the home's
  update of that service alone (`--service`). A group's service on a host that is not its home (a standby copy, or the hub's live copy on Atlas),
  a standby copy of a service outside the groups, and a drill group's service are listed under "not updated here" with the reason; naming one is
  refused with it.
- *The plan* is the home's (`UPDATE`, `CURRENT`, `LOCKED`, `BUILT`, `STOPPED`, `NOHEALTH`, `NOBACKUP`, `UNKNOWN`), one line per compose service
  (`immich/immich-server`), every compose service its own item even when two run the same image, plus two actions of its own below (`BUSY`,
  `PAIRED`). The data archived is the service's `data` paths (not in a Docker volume), or its `update.archive` when the manifest sets one
  ([manifest.md](../manifest.md#updates)), and its databases' data folders, with its compose project stopped (above). The plan lists what each
  update archives, so the downtime can be judged before it is applied, and `--apply` says it again as each update starts. `--dry-run` changes nothing; `--json` (with `--dry-run`) prints `{"groups": [...], "local": {...}, "elsewhere": {...}}`. A
  service `version_lock` holds is updated within its tag only when it is named.
- *Apply* (without `--dry-run`) updates each `UPDATE` item in turn, the images of one project together (above), as an `update` plan
  `update-<service>-<time>` keyed `service:<id>` (one update of a service at a time;
  `hermes failover events -g service:<id>` has its events, and `hermes failover status` lists no group for it). The archive is
  `~/.hermes-update/services/<plan>.tgz`; an interrupted update is carried on first, as planned (`~/.local/share/hermes/update-service-<id>.json`
  holds it until its plan ends). The window is sized to each service, as above, without the standby's pull. The run goes
  on after a rollback and past a service that is held (its last plan failed and needs a person), and stops at a new failure and at the kill switch.
- *Runners* (a `gitea/runner` or `gitea/act_runner` image) are updated only when no CI job runs on the host: a running `GITEA-ACTIONS-*`
  container (each job's, as the runner names them) makes the runner `BUSY`, and the plan looks again right before it stops the runner, so a job
  that started since the plan stops the update before anything is stopped (it is undone, the runner untouched). Any job on the host holds every
  runner there, since a job's container does not say which runner started it. A job of a host-mode label runs inside the runner with no container
  of its own and would not be seen; no runner has one. A runner's healthcheck is its own metrics server's `/healthz` (`metrics.enabled` in its
  `config.yaml`, on `127.0.0.1:9101` inside the container, fetched with the image's `wget`); every runner has one since 2026-11-25, before that
  they were `NOHEALTH`.
- *Live pairs* are never updated one copy at a time: a service that also runs on another host at the same time (`live`) and shares data with it
  (the manifest gives it `data` or a `replica`, or its compose project runs a database: CouchDB's LiveSync on Atlas and Heracles, ntfy on
  Heracles and its replica on Atlas) is `PAIRED`, "one copy is not updated alone". Updating one copy would run two versions on one data set.
  Since #310 such a pair is updated **every copy together** ("Updating a live pair", below), or refused with the reason when its data flows
  both ways. A `live` service with nothing shared (Caddy, Portainer's agent, Dockge) is updated on each host on its own.
- *Not done:* log errors after the start counted against the new version (only the healthcheck judges it).

**Newer versions (#277, 2026-11-22).** An update followed the digest of the tag the compose file names: a pinned version
(`mattermost-team-edition:12.1.0`, `ntfy:v2.37.2`, `gitea/runner:6.0.0`) never moved, and a moving tag (`latest`, a bare name, `v3`) was taken as it
was, across a major or onto a nightly. Now the plan reads versions from the registry and takes newer ones only inside a range the manifest gives:

- *The versions come from the registry's tag list* (the Registry HTTP API v2, `internal/registry`: `GET /v2/<repo>/tags/list`, paged, and `HEAD
  /v2/<repo>/manifests/<tag>` for what a tag points at, with the anonymous token the registry's challenge names: Docker Hub, ghcr.io and the
  others ask nothing of a public image; Docker Hub counts neither as a pull). Nothing is pulled, and no tool is needed on the host. The image's
  `org.opencontainers.image.version` label is not trusted: `mongo:8.0.20` says `24.04` (its Ubuntu base), `mollysocket:1.7.1` says `nightly`. It
  is only the fallback for a moving tag whose running image no release tag names, and only when it reads as a version of the tag's family.
- *A version* is a tag of numbers joined by dots, optionally after a `v` and before a suffix that starts with `-` or `_` (`12.1.0`, `v2.37.2`,
  `16.16-alpine`, `0.8.7-pg15-bookworm`). Versions are compared only within one scheme: the same prefix, as many numbers and the same suffix, so
  `16.16-alpine` moves to `16.17-alpine`, never to `16.17` or `17-alpine`. A **pre-release** (a suffix part `rc1`, `beta`, `alpha.2`, `dev`,
  `nightly`, `snapshot`, `canary`, `edge`, `preview`, ...) is never a candidate. A tag is **moving** when it is not a version (`latest`, `stable`)
  or when more precise releases extend it (`v3` while `v3.4.1` exists, `postgres:16` while `16.16` exists); otherwise it **pins** a version.
- *The range* is the manifest's `update` ([manifest.md](../manifest.md#updates)): `patch` (the same major and minor), `minor` (the same major) or
  `none` (updated by hand: nothing is applied, not even a new image for the same tag; the plan says `MANUAL` and what it would have taken).
  Unset, nothing changes from #276: the compose file's tag is kept and newer versions are reported. The numbers are read as major.minor.patch in
  the order written: a two-number version (`postgres:16.16`) has no patch level, so `patch` allows nothing newer and `minor` allows `16.17`.
  A range can be given per compose service (`update: {default: patch, postgres: minor}`, with `default` for the rest): a project's numbers do not
  all mean the same, and Postgres's minor releases are fixes only, while most apps have shipped breaking changes in a minor. Each item of the plan
  is judged by its own compose service's range.
- *A pinned version* with a newer release inside its range has that release as its **candidate** (the newest one inside), shown as `12.1.0 ->
  12.1.2`. Taking it moves the compose file's tag (below); a failover group's backups move theirs too ("A group's backups follow a move",
  below). A service with standby copies outside its group does not move (nobody would move theirs): the candidate is reported with that reason.
- *Moving the tag* (`hermes update`). The planner finds the compose file that names the image (the project's
  files, as its container's `com.docker.compose.project.config_files` label lists them; a later one overrides an earlier) and the image as it is
  written there. One written with a variable (`${TAG}`) is not moved ("move it by hand"), and the image stays within its tag. The new image keeps
  the repository as written and moves the digest pin with the tag when the file pins one (`mattermost-team-edition:12.1.0@sha256:...` becomes
  `12.1.2@sha256:<what 12.1.2 points at now>`), so the compose standard's pin holds. A moving tag pinned to a digest (`valkey:9@sha256:...`) with a
  range has its pin moved on the same tag when the guard allows the version the tag points at now; unset, a pin is the owner's and stays.
- *The checks run for a move.* Before #277 a compose file that pins the image that runs was `CURRENT` before the checks of an update were made,
  so the first dry run showed ntfy (live on Atlas and Heracles) `CURRENT`, not `PAIRED`, and the runners `CURRENT`, not `NOHEALTH`. A pinned
  service that can move goes through them all (`NOHEALTH`, `NOBACKUP`, `PAIRED`, `BUSY`); one held by them keeps its candidate in the plan, and
  "newer versions not taken" says which check held it.
- *Apply and rollback.* The update's plan gets one more step after the data archive: keep the compose file as it is
  (`~/.hermes-update/services/<plan>-<file>`, beside the data archive) and move its image (the file replaced whole, with its mode; everything but
  the image is kept byte for byte, comments included). A file whose image is no longer the one planned is refused. The new tag is pointed at the
  pulled image, and `docker compose up` starts it. **The rollback puts the compose file back** before it starts the old version, so compose starts
  the old image again even where the file pins a digest: the limit of #258 is gone for the updates Hermes moves. The file from before stays in
  `~/.hermes-update`; the compose files are not in a repository, so the moved one is the host's copy from then on.
- *Old archives go.* Once a service's update commits, the files from before of its older updates (the data archive and the compose file's copy)
  are removed, keeping the newest two (`update.ArchivesKept`): a nightly update would otherwise fill the disk (Joplin's archive is 300 MB). An
  update whose plan failed and needs a person, or still runs, keeps its files whatever their age. A rollback removes nothing. A backup that
  followed a move keeps its newest two copies of each compose file the same way. Only files named as an update leaves them are touched. A service
  outside the groups had a plan per image before #284 (`update-<service>-<compose service>-<time>`); those files count with the service's own.
- *A group's backups follow a move.* Each backup keeps a compose file of its own, so a home that moved only its file would leave the backup to
  promote the old version on data the new one may have migrated. **Before anything moves**, the plan asks every backup whether it could follow (the
  signed `POST /v1/update/sync` with `check` and the `move`: the compose service and the image as the home's file writes it before and after). A
  backup can follow when its own compose file (the default file of the service's compose directory there) names the same image as the home's did
  before, the repository however it is spelled, the same tag and the same digest pin; it then moves to the new tag and pin, its repository kept as
  written. A file that names the new image already has nothing to move. Any other image, a group that is not idle there, or a backup whose Hermes
  predates moves (it answers 400) holds the update: `NOFOLLOW` with each backup's reason, and the candidate among the newer versions not taken. The
  check is made by the dry run too, and changes nothing. **After the home's update is healthy**, the follow request carries the move: the backup
  keeps its file as it was (`~/.hermes-update/<group>/follow-<service>-<compose service>-<time>-compose.yaml`), moves its image the same way (a
  failover event records it), then pulls the new image by its digest as before, never starting a container. The home judges each backup by the new
  reference: one that does not hold it did not follow, as for any update. **A backup that did not follow is asked again.** The home keeps, from
  before it asks, which backups have not followed which update (in `state.db`), and its next run that applies asks them again first, with the move
  and under the same rules, until they have (an item of the update task, `asks heracles again to follow: ...`, so it runs though nothing else has
  an update; one that still does not follow fails the run's item and holds up nothing else). The backup can fetch it too: `--sync-standby` asks the
  home which moves it missed (`GET /v1/update/moves/<group>`) and makes them as if the home had asked, so a compose file that names any other image
  is left to a person. A move the home's compose file no longer names (changed by hand since) is forgotten. A rollback of the home happens before any backup is asked, so it never has
  a backup's file to put back.
- *A moving tag that points at another image now* is judged by versions, not by the tag (the guard): the new image's version is the release of
  the tag's family with its digest (the family's newest tags are asked for theirs, up to 20), and the running image's the same way. The update is
  taken only when the new version is inside the range of the running one; unset, inside the same major. A `latest` that jumped a major (mongo
  9.0) is `OUTSIDE` ("latest points at 9.0.1 now, a major from 8.0.20"), reported and not applied; one that points at an image no release tag
  names (a nightly, a pre-release) or whose running version cannot be told is `UNKNOWN` and not applied. A compose file that pins a digest
  (`latest@sha256:...`) starts that image, so the registry is not asked, as before.
- *The report.* Each line of the plan has the version that runs (`VERSION`, from the tag list), the candidate, the range (`UPDATE`) and the action.
  Under the table, **newer versions not taken** lists the newest newer release of each level (patch, minor, major) beyond what the update takes,
  with why: outside the range, outside the tag a moving tag names, `update:` not set (the tag, or a digest pin, is kept), `update: none`, held by
  `version_lock`, or in range but not taken (with the check that held it: `PAIRED`, `NOHEALTH`, ...). `--json` has the same per item (`range`,
  `current`, `candidate`, `in_range`, `to`, `newer`, and `note` when the tag list could not be read).
- *A tag list that cannot be read* (a registry that wants credentials, or one too long: a list is read up to 50,000 tags, and immich's
  machine-learning image has more than 200,000, not in order) leaves the plan as before #277, with a note. A moving tag that moved is then taken
  only when the tag is a version precise enough for the range (`v3` for the same major or `minor`, `1.7` for `patch` too), since it keeps the
  image inside it; `latest` is `UNKNOWN` and not applied.
- *Release notes.* Each newer version not taken, and the candidate, links to its release notes (`notes` and `release_notes` in `--json`; the
  plan prints them beside the newer versions and under "release notes of the versions to take"). The source is per service: the manifest's
  `changelog` URL (`{version}` replaced with the tag; PDS has no GitHub releases), else the releases page of the repository the image's
  `org.opencontainers.image.source` label names on GitHub, Gitea or Codeberg (ntfy, Vaultwarden, Immich, the runners' `gitea.com/gitea/runner`),
  else the registry's page of the tag (`hub.docker.com/_/mongo/tags?name=9.0.1`, `ghcr.io/<owner>/<image>`). A link to a forge is its releases
  list, not one release: a repository's release tags are not always the image's (`v2.38.1` and `2.38.1`).
- *Security advisories.* For each image whose repository is known (the manifest's `upstream`, else its source label) the plan lists the
  repository's published GitHub advisories whose affected versions include the one that runs (`advisories` in `--json`), and marks a newer
  version when the notes of a release up to it speak of security fixes (`security`): a hint, since some projects publish no advisories.
  Authors write the versions by hand; one that says no release has the bug (`none released (only main ...)`) covers none, any other range
  that cannot be read is judged by its fixed version, and without one a high or critical advisory of the last 30 days is listed for a person
  to look at. One the manifest accepts (`accepted_advisories`) is not warned of while it has no fix. Images built on the host get their
  upstream's newer releases the same way. Nothing of this changes what an update does. GitHub is asked without credentials (60 requests an
  hour per address; one for each 100 advisories, up to 1000 of them), and answers are kept for six hours in the daemon; what could not be
  asked is listed as not checked.
- *Dated builds* (`2026.12.16-8394d4f5b`, SearXNG) are compared by their date; the commit after it is no variant.
- *`version_lock`* names the version, so a service with one takes no range: `update: patch` or `minor` beside a lock is refused by `hermes
  manifest check` (`update: none` is allowed). Its newer versions are reported as held by the lock.
- *A host whose Docker cannot ask the registry* (Iolaus: no `docker buildx`, so no `imagetools inspect --format`) asks the registry's HTTP API
  instead, for the same index digest Docker pulls by. A registry that has no such image reads a bare name as built there (`BUILT`); any other
  failure leaves the service `UNKNOWN` with both reasons, never `BUILT` (an image with a bare name, `eclipse-mosquitto`, was once misread so).

**The scheduled update (#278, 2026-11-23).** The host's `update` task (`maintenance.update`, [tasks.md](../tasks.md#update)) runs
`hermes update --dry-run all` as its plan and `hermes update all` as its apply, on its schedule (a night slot), with `mode: off | dry-run | on` and the kill
switch. It applies the in-range updates one service at a time, with every rule of the command (runners idle, live pairs together on their
lead, backups that must follow, the window, the rollback), goes on after a service that was rolled back, and stops at a new failure that needs a
person. After each scheduled run it sends **one digest**:
updated, rolled back, failed, and, said once each until they change, would update (a dry run), held by a check, and newer versions outside the
range with their release notes. Nothing new, no message. The `update-available` finding comes from the task's last run. The task runs in the
daemon, one at a time with the host's other tasks, and shares its state database.

**Updating a live pair (#310, 2026-11-27).** A pair's copies were `PAIRED` on each host every night and updated by hand, together (ntfy
2.37.2 to 2.38.2 on 2026-11-26: snapshot `user.db` and copy `compose.yaml` on both hosts, pull on both and compare the digests, update Atlas, then
Heracles, check both). `hermes update <service>` on any host that runs a copy, and the scheduled run on the pair's lead, now do that:

- *Which pairs.* A service outside the failover groups whose `live` hosts share data. Its copies have a **safe order** only when its data flows one
  way: the manifest's `replica` names the source (`replica.from`) and every other live host is a receiver (`replica.to`). The receivers are
  updated first, the source last: a receiver may get one more install from a source that still runs the old version, which its new version
  migrates forward, while a source updated first could feed a newer schema to a receiver that cannot read it. A pair whose data flows both ways
  (LiveSync: CouchDB replicates between its copies by itself, with nothing in the manifest) has no such order. Hermes could stop CouchDB's
  replication for the time of the update, but that is a change inside the database it does not otherwise touch, and a replication left stopped
  by a failed run would split the data silently; so it is **refused**, `PAIRED` with the reason ("update every copy by hand, together"). The
  **lead** is the replica's source (Heracles for ntfy), or the first live host of a pair that is refused: the one host whose scheduled run plans
  and reports the pair.
- *The plan* (`hermes update --dry-run ntfy`, on either host) asks every copy for its own plan of the service (the planner of the services outside
  the groups, without the pair check) and judges them together. The plan's table has one line per image across the copies, with the pair's
  order, and under it the pair: `pair ntfy: atlas, then heracles (lead heracles): UPDATE ...` and each copy's lines (host, role, image, version,
  action). Every copy must answer (one that cannot be asked makes the pair `UNKNOWN`), and an image that more than one copy runs must be `UPDATE` or
  `CURRENT` on each, ending on **one registry digest** (the one each would pull, or runs): a copy `NOHEALTH`, `NOBACKUP`, `BUSY` or `STOPPED` holds
  the pair with its reason, and copies that would end on two images are `PAIRED`. A copy that is behind the others (updated by hand, or left by a
  pair update that stopped between its copies) agrees with them when its update takes it to the image they run: it is updated alone, in the
  pair's order. An image only one copy runs (MollySocket beside ntfy on Atlas) is updated with its copy, or left as its own plan says. `--json`
  adds `pairs`, each with its copies' plans.
- *Apply*, from the host that runs it, after that host's own services:
  1. **Prepare every copy**, receivers first. **Each copy follows its own plan**: it plans the service again, by its own manifest, compose file and
     update range, and goes on only when the updates the request names are the ones it plans (the images, their digests, the new tag, the folder,
     compose file, old image and archived data); a tag that moved since the pair was planned stops it here, before anything stops, and the next run
     plans again. The plan is kept in the claim, and the update and the rollback below use that one alone. Each claims the service for the pair (`~/.local/share/hermes/update-pair-<service>.json`: another pair
     update is refused until it is released or its time is up), opens its **maintenance window for the pair's whole budget** (each copy's update
     and a rollback of it, plus 10 minutes: one window over every host, ended at the release; an owner's window is left as it is), and a receiver
     **holds the replica's installs** of the service (`~/.local/share/hermes/replicas/<service>/.update-hold`, which every install checks under
     its lock; an install running then is waited for), so the source feeds nothing into a copy in the middle of its update. Then the **data is
     archived**: a consistent snapshot of each SQLite database (as `hermes replicate snapshot` takes it, the service running), a tar of the
     rest (and of a database the snapshot cannot read, through the helper container), and a copy of each compose file, all as
     `~/.hermes-update/services/update-<service>-<time>-before-*` (listed and pruned with the copy's update). Last, each new image is kept from
     before (`<repo>:hermes-prev`) and **pulled**, and Docker's digests of it read back. Nothing is stopped; a copy that cannot be prepared
     releases every copy prepared before it.
  2. **Compare the digests**: each copy must hold the registry digest it planned, and every copy that pulled one repository the same one.
  3. **Update each copy** that changes, receivers first, the source last, each with the update of any service (stop its project, archive its
     data while stopped, move its compose tag, start, health): plan `update-<service>-<time>`, the same time on every host.
  4. **On a copy that does not commit**: when it rolled itself back (or refused before it started), every copy already updated is **taken back**,
     newest first: plan `rollback-<service>-<time>` stops it, restores the archive its update took, puts the compose file back (or the tag on
     the old image), starts the old version and waits until it is healthy. The stop is its point of no return (undoing a rollback would start
     the new version again), so a rollback that fails after it needs a person, and the service's failed plan holds it there (`hermes update resolve`).
     One that a restart cuts off is carried on by that host as an update is (`~/.local/share/hermes/rollback-service-<id>.json` holds it until
     its plan ends): the copy is stopped again before its data is restored. When the copy's end
     is **not known** (its host stopped answering, or its own rollback failed), the copies before it are left on the new version: a receiver
     ahead of its source is safe whatever the source ends on, a person must look at that copy first, and the claims, the hold and the windows
     stay until their time is up. They stay too when the copy rolled itself back but is not back as it was: the copies before it are taken back,
     and the pair's update is reported as failed.
  5. **Release** every copy: the claim, the hold and the window end, and the replica's next install (within its schedule) carries the source's
     data, now of the new version, to the receivers.
- *The channel* is the signed `POST /v1/update/pair` ([api.md](../api.md)), the request a group's home already makes to have its backups follow an
  update (`POST /v1/update/sync`), not SSH. The scheduled run happens in the daemon on the lead, unattended: Hermes holds a host key on every host
  and each verifies the others' signatures against the keys the owner signed into the manifest, while SSH between the servers is the owner's
  (deploy runs it from the workstation, with a key that needs a touch) and no host has a login on another. Each copy also runs its part as
  itself, on its own Docker, with its own state database, kill switch, maintenance window and pending file, so an update of a copy is the
  update any service gets there, events and crash recovery included, and a host that refuses (its kill switch, a plan of the service running or
  failed there) says so. A copy prepares, updates and rolls back under its host's update lock ("Updating the home"): while an update runs there
  already it waits, up to 10 minutes, and then refuses. A Hermes that is stopping ends the part it is doing first (up to 15 minutes) and begins no
  other, except to take a copy back. A host whose Hermes predates it answers 404: "deploy it first". The copy of the host that runs the update is asked in
  the same process.
- *Reported once.* The scheduled run plans and applies a pair only on its lead, as one item per image with its order (`ntfy: v2.37.2 -> v2.38.2
  (pair: atlas, then heracles)`) and one outcome. On the other copies' hosts the copy is `PAIR` ("its copies are updated together from heracles"),
  which the digest does not count as held: ntfy is no longer `PAIRED` every night. `hermes update <service>` named on any host of the pair runs
  it from there. A pair whose new version a copy could not run is `REJECTED` on the host that ran the update, as any service is. Each step is a
  failover event of `service:<id>` on the host it happened on, and the pair's end one on the host that ran it.
- *A run that dies* leaves each copy as any interrupted update does: its own plan is carried on by that host, as planned.
  The claims and the hold end by themselves at the budget's end, and the next plan of the pair sees where each copy is (a copy behind the others
  catches up, copies on two images are `PAIRED`). To end a claim and a hold early, once every copy runs one version, remove
  `~/.local/share/hermes/update-pair-<service>.json` and `~/.local/share/hermes/replicas/<service>/.update-hold` on each host, and the window
  with `hermes maintenance off`.

**A degraded promotion (2026-10-22).** In group A's first drill Kutt could not start on Heracles (no build context) and, being step 8 of 13, held
up Memos, Opengist, Portainer, Tinyauth and Vaultwarden for 14 minutes: the plan failed at that step and was carried on from it every minute. The
old `promote.sh` looped over the services, so a broken one cost only itself. Now, once the point of no return has passed (the first healthy
copy serves), **a service that fails to start does not stop the ones after it**:

- *The plan.* The steps after the point of no return are `Optional` (`failback.PromotePlan`; `hermes failover plan <group> promote` marks them).
  A failed optional step is recorded and the plan goes on; at the end the plan is **done**, and its record's error holds the list of what failed
  (`degraded: [{"step": "start docker/kutt", "err": "..."}]`, in the plan's own record: no schema of its own, so a restart resumes with it and a
  rollback to an older binary still opens the database). Before the point of no return nothing changes: a failure undoes the plan. A `NoReturn` error and a
  step that is not optional end a plan as before.
- *The group is promoted.* A done plan means the policy sees a promotion: `Promoted` is set (for the failback, the fence and the idle checks:
  takeover, handback and a drill all refuse while it is promoted), the request is answered `promoted`, and nothing retries the whole tail.
- *A person is told.* A high-priority notice (critical in the live decider, so a maintenance window does not hold it) names the services that did
  not start (`Heracles took over Gitea, but kutt did not start`); `hermes failover events` has `degraded: not started: kutt`, and `hermes failover
  status` says under its table `group a: promoted, but kutt is not started: <why>` until it is repaired.
- *Only the failures are retried.* While the group is promoted and no failback is open, the live decider runs again just the failed steps
  (`Runner.Repair`: the first try after a minute, then pauses doubling to 15 minutes), and says when a service is up (`kutt started`, normal
  priority). While any is still down a person is reminded every half hour. When none is left the plan is no longer degraded.
- *A failback is not held up.* It stops what it finds on the backup (the service that never started is not running), moves the data home and
  clears the marker; the repair stops when the group is at home.

The simulator has the scenarios: a service that cannot start costs only itself (the others serve, the promotion happens once, it is retried every
minute), one repaired later starts on the next retry and nothing is retried after, and a failback from a degraded promotion goes home with everything.
Not done: a manual `hermes failover retry <group>`, and a per-service start order in the manifest (the order is the group's, as before: the services
that go first are `receive.start_first`). The standby readiness check (#141) is what would have refused Kutt before the promotion.

**First drill (E4e-3, 2026-10-19), passed.** Group `d` (the `drill` service, an nginx page and a SQLite file, home Atlas, standby on
Heracles, served at `drill.rootiest.dev`; Heracles's standby copy seeded by hand, as `pull.sh` does for group A). `drill start d` 21:54
UTC; the DRILL request 21:55, allowed in Mattermost; the promote plan (room, `PROMOTED-DRILL`, start) 21:57. A row and a file written into
Heracles's copy; `drill home d` 22:01; the failback request allowed from Home Assistant (`hestia-ha`); the failback plan and Atlas's receive
(stop, back up, stage with hashes checked, install, start) 22:02:58 to 22:03:08, `drill.rootiest.dev` answering 200; the row and the file on
Atlas. The bash scripts' markers and the Cloudflare pools were never touched. Learned: Hermes's replication does not yet install into the
standby path (the old pull does), so a drill group's standby copy is seeded by hand until M3's cutover.

**The executor** (`internal/executor`), built in layers:

| | What | Acts on |
|---|---|---|
| E1 | The plan engine: ordered steps, each recorded in `state.db` (`failover_plans`, schema 11) as it completes; a plan a crash interrupted is resumed from its record (the caller builds the same plan again and runs it with the recorded id, so every step must be safe to run twice); a step that fails undoes the steps before it, newest first (the scripts' "start the services here again"), except after a step marked as the point of no return (once the home serves, a later failure is reported, not undone); one plan per group at a time; nothing starts or resumes while `tasks.off` is set | nothing (built 2026-10-19) |
| E2 | The steps (`steps.go`), each a line of the scripts, safe to run twice and undoable where they change something: pin and unpin a pool (Cloudflare PATCH `enabled`; unpin three times five seconds apart; the decider's token needs Edit then), set and clear the promoted marker, `docker compose up -d` / `stop` in a service's directory (the CI runner is one), wait for a container to be healthy, wait for a URL fetched at the home's public address to answer (below 500, or 200) | the local host, in drills (built 2026-10-19) |
| E3 | Failback's remote half, below | both hosts, in drills |
| E4 | Group A's and B's plans from the manifest (`hermes failover plan <group> promote\|failback` prints them), the policy's Promote and Failback calling them, the simulator on the real executor | in drills (E4a the plans, E4b the shadow on them, E4c the simulator on them, E4d-1 the approval buttons, built 2026-10-19) |

**The failback in Hermes (E3).** The backup's plan: stop its copies, make root-owned standby files readable (Portainer's), open a lending
window that lets the home read its standby copies, ask the home to receive (a signed request) and wait, check the home answers at its public
address (the point of no return), close the window, unpin, clear the marker, start the CI runner again; before the point of no return a failure
starts the backup's copies again. The home's receive is its own plan, recorded and resumable: stop its copies, pause the jobs that read the data
(Atlas's `standby-snapshot`), back up its data, fetch the backup's copy into a staging folder with every hash checked (the M3 snapshots and tree
manifests, the other way round), install it (swap it into place, with the owner the manifest gives), start the services (Pocket ID first, healthy),
resume the jobs; a failure before the install puts back what was there and leaves the services stopped, and the backup's plan starts its own
again. Root-owned data is archived and installed by a throwaway helper container (`alpine:3`, in `tooling_images`), as the bash scripts do. Kutt
and Portainer on Atlas moved from named volumes to bind-mounted folders on 2026-10-19 (the owner's decision), so every service is plain files
on both hosts. Three pieces (E3b in two): E3a the helper container, job pauses (`hermes job run` skips a paused job and exits 0; a pause is a file holding
its end, so one that is never lifted ends by itself) and the backup of the home's data (built 2026-10-19); E3b the lending window and the
fetcher (E3b-1, the lending side, built 2026-10-19: `replicate.Lender`, an M3 owner over the backup's standby paths, for one host, for a window,
at `/v1/lend`; a database that cannot be snapshotted or a tree that cannot be read refuses the whole window; BoltDB is copied as it is, the
services being stopped; data is named by its place in the manifest's list, `d<i>`, which both hosts read from the same signed manifest) and
E3b-2, the home's side (built 2026-10-19: `replicate.Stager` fetches into `~/.hermes-failback/<group>/stage`, on the data's filesystem; a
tree starts as hard links to the home's own files, a copy where protected_hardlinks refuses the link (another user's file it may read: Vaultwarden's
root-owned attachments, Memos' uid 10001), nothing where it cannot read (Portainer's root-only files are fetched); only what differs from the
backup's manifest is fetched, each under a temporary name renamed into place, so a linked file is replaced and never written; `ignore_mode` keeps
the home's file and mode where only the bits differ; the staged tree is walked again and must be the backup's manifest exactly, so a home that
writes meanwhile is caught; databases are checked by hash, SQLite also by quick_check; staging again starts over). E3c the install (E3c-1, built 2026-10-19) and the receive plan with its signed endpoint (E3c-2). The install is Hermes itself
(`hermes failover install-root`, the static binary mounted read-only) as root in the helper container, with the home directory as one mount, so that
every move is a rename; the plan writes the spec (`~/.hermes-failback/<group>/install.json`, from the manifest) and runs it. Per entry, each service's
trees before its databases: a marker is written first (`<aside>.installing`); the home's copy is set aside (`old/<service>/d<i>`; a database with its
`-wal`, `-shm` and `-journal`, before it, so a new database never meets the old one's journal) and the staged one renamed into place; a tree gets the
home's excluded paths moved back into it from the set-aside tree (Gitea's queues, indexers and ssh host keys), except the paths of the service's
databases inside it, which stay aside; every entry of an installed tree gets the owner of the same path in the set-aside tree, or of its nearest
directory there (or of the tree's parent when the home had none), and a database the owner and mode of the home's own copy. Running it again after a
crash finishes it. A restore (the step's undo, before the services start) acts only where a marker is: the installed copy goes to
`rejected/<service>/d<i>`, the home's comes back with its excluded paths and journals, and the marker goes, so a second restore changes nothing.
An earlier failback's set-aside copies are in the way of the next install until the receive plan's first step clears them (`--clear`, also as root).
The set-aside tree is the home's data until the services start; after, a file left unchanged is a hard link shared with the live tree, so the lasting
backup is E3a's archive. `go test -tags docker ./internal/failback/` runs the install, restore and clear in a real helper container over root-owned and
uid 10001 files. E3c-2 (built 2026-10-19): the home's receive plan (`failback.ReceivePlan`, the Go form of failback-recv-*.sh), named
`<group>-receive-<the backup's plan id>` so that the same request is always the same plan (asked again it is resumed, or its end reported):
clear an earlier failback's leftovers (the group's whole `old/` and `rejected/` folders, so also what was set aside for a service that has
since left the group); stop the group's services here (undone by nothing: until the data is in, the backup's copies are the ones
to run); pause the jobs that read the data; archive the data (`~/.hermes-failback/<group>/before-<plan>.tgz`; a `no_archive` service's databases
only: Gitea's 6.5 GB tree is kept as its set-aside copy, git writing new files rather than changing old ones, which is what the bash script
does too); stage; install; start the services that go first and wait until they are healthy (the point of no return; without one, the first
start); start the rest; resume the jobs. A failure before the point of no return puts the home's data back and leaves its services stopped.
The group's manifest block says what the data entries do not (`receive: {pause_jobs, start_first: [{service, healthy}], containers, no_archive}`);
a group without one cannot receive. The backup asks with `POST /v1/failover/receive`, always signed, and follows `GET
/v1/failover/receive/<group>/<ref>` (docs/api.md); E4 builds the backup's plan around it. Not yet moved: ntfy's user.db, which failback-recv-rev.sh
brings back with group B's desk, is not in group B in the manifest (E4).

*Old archives go* (hermes #377, 2026-12-24). Nothing used to delete `before-<plan>.tgz`: three of Gitea's, from group C's drills, held 18 GB of
Prometheus's disk for two months. Once a receive has ended with every step done, the home removes the group's older archives and keeps the newest
(`failback.ArchivesKept`, 1: an older one is the data from before an earlier failback, which nothing goes back to). The archive of a receive that
failed, still runs, or left a service not started is kept whatever its age, and a receive that did not succeed removes nothing. Only files named as
a receive of the group leaves them are touched. `old/`, the set-aside copy, stays until the next receive clears it: one copy at most, and the only
way back to the tree of a `no_archive` service.

`hermes failover archives [--verify] [--json] [group ...]` lists what is kept, newest first, as `hermes update archives` does for updates. It is
read-only, and it is how the `agents` user, which cannot read the owner's home, sees them.

**The first backup's plans (E4a, built 2026-10-19).** `failback.PromotePlan` and `failback.FailbackPlan`, from the manifest; `hermes failover plan
<group> promote|failback|receive [--host H]` prints any of them as the host would run it, the point of no return marked, and runs nothing.

- *Promote* (promote.sh, promote-rev.sh): pin the home's pool (first: a recovering home cannot take traffic back before its data is brought up to
  date), set the promoted marker and let an install into the copies end (60 s at most), stop what `promote.stop` names (Heracles's CI runner), start the copies (`receive.start_first` first, each
  waited for until healthy; a live service's standby containers only). The first healthy copy is the point of no return; before it, a failure
  undoes everything, the pin last.
- *Failback* (failback-fwd.sh, failback-rev.sh): stop the copies (undone by starting them: they are the ones serving until the home is), hand
  `failback.readable` services' standby copies to Hermes's user (Portainer's root-only files), open the lending window, ask the home to receive
  (the signed request, named after this plan) and wait (the home's receive done is the point of no return: E4c), check every `failback.verify`
  URL at the home's public address (below 500, or the status given), close the window, unpin, clear the marker, start the CI runner again.
- *The wait for the home* is where two writers could happen, so it decides carefully: done passes; undone or refused undoes this plan (the copies
  start here again); a receive that failed after the home began to serve ends this plan without undoing it (`executor.NoReturn`); a home that
  stops answering after it has answered once may be serving, so the same; a home that never answered is taken not to have the request, and this
  plan is undone. A home whose Hermes restarted during its receive says `interrupted` (its record says running and nothing runs it): the backup
  sends the same request again, and the receive goes on from the step it was on,
  once no helper container of that step is at work any more. The stop and start of a drill and a move are carried on the same way.
- The manifest says what the scripts hard-coded: `failover_groups.<g>.promote: {stop}` and `failback: {readable, verify: [{url, status}]}`.

**The shadow runs on the plans (E4b, built 2026-10-19).** When the shadow decider's policy promotes or fails back it builds the real plan from the
manifest it runs and records it in the event (`would promote now: the promote plan, 12 steps: pin the atlas pool; …; the point of no return is
step 5`); a plan that cannot be built fails the shadow's promotion as it would fail a real one, so `hermes failover report` shows a decision the
bash watcher made and Hermes could not have carried out. The shadow also builds both plans when it starts and logs them, so a manifest they cannot
be built from shows at the deploy. The plans run on the group's first backup, which is the decider of both groups; a decider that is not would
have to ask the backup to run them, which is not built.

**One rule for a plan that is cut short** (2026-12-25), for updates, the rollbacks of a pair's copies, promotions, failbacks, moves, receives and the
stop and start of a drill alike (`internal/executor`):

- *Hermes stopping undoes nothing.* A plan in progress has its time to end (an update 15 minutes, a promotion or a failback 10, at the same time:
  `endPlans`, `liveGrace`; a receive none). What does not end by then is left as a crash leaves it: its record says `running` and how many steps are done.
- *An undo that has begun is finished.* It does not stop when Hermes does. Before each step it undoes, the running plan's record is written: its error is
  `undoing: {"step": ..., "err": ...}` (the step that failed, and why), and its count is of the steps still wholly done, which the one being
  undone is not. So a plan a crash cut short in its undo is undone from that step on when it is carried on, and does not go forward again.
- *One exception:* a step that still stands and must be kept (`Step.Keep`: a promotion's copy that ran here and may hold writes no other copy has; a
  failback the home may have begun to receive). Then nothing more is undone: that step is done again, and the plan goes forward from it.
- *Who carries it on:* the decider a promotion or a failback, the same request of the backup a receive, Hermes after its start or the next `hermes
  update` an update or a pair's rollback, `hermes failover move` a move. A plan whose steps are planned otherwise by then is a person's.

A record an older Hermes left has no such mark: a plan it was undoing when it died says only how far it had come, and goes forward from there, as it did.

**The simulator on the real plans (E4c, built 2026-10-19).** The simulator's promotion and failback are no longer models: they are the real plans
(E4a) run by the real executor on a state database of the decider's, and the home's receive is the real receive plan (E3c) run by the home's own.
The world stands in for Cloudflare, Docker Compose, a container's health, the home's public address, the helper container and the home's API. Every
scenario of design.md section 10 passes on them, and a failure or a crash is injected before every step of the promotion, the failback and the
home's receive: the invariants hold every minute and the group ends where it should, nothing lost. What it found, now fixed:

- *Plan ids:* the executor names plans `a-failback-20261019T013500-4c90b5`, and the receive endpoint took only lower case: every real failback
  would have been refused.
- *The failback's point of no return* was the home answering at its public address, as failback-*.sh have it (they start the backup's copies again
  when that check fails). But by then the home's receive is done and its copies serve: starting the backup's again can make two writers, and a
  crash in that window left none (the home fenced, the backup stopped). It is now the home's receive done; the checks after it
  undo nothing.
- *Only forward past the point of no return* (`executor.Runner.Continue`, which the decider uses for every decision): a plan a crash left running
  is resumed; a plan that failed past its point of no return is carried on from the step that failed, never started again (a failback started
  afresh after the home had served moved stale data over it: writes lost). A plan that failed short of it because an undo failed, or that a crash cut
  short in its undo, has its undo finished first, from the step it stopped at, and then a new plan starts (2026-12-25; it used to stop every new plan of its kind). Two things are never
  undone by a later run: a copy that runs on the backup, or has run there since the promotion began (`Step.Keep`: it may hold writes no other copy
  has), whose promotion is carried on instead; and a failback the home may have begun to receive. What is left to a person (`ErrNeedsPerson`) is a
  promotion another backup's superseded and a plan whose steps a deploy changed: `hermes failover plans` lists the plans, and `hermes failover
  resolve <plan>` ends one by what the host holds (marker, copies, DNS target; refused while they disagree; `--undo` undoes a promotion whose copy
  may go). A plan is history once a done plan of the other direction is newer. A named plan asked again (the home's receive) carries on the same way.
- *Redo on resume:* the lending window lives in the backup's memory, so a plan resumed after a restart opens it again (`Step.Redo`). A promotion sets
  its marker again the same way, so that no copy starts without it.
- *Hermes stopping is not a failure* (2026-12-25): a plan whose context is cancelled undoes nothing and stays `running` for the next start, and the
  decider says nothing about it. An undo that has begun is finished first ("One rule for a plan that is cut short", above). The replica installs nothing over a copy of
  the group that runs on its backup, marker or not.
- *The fence* (docs/rollout/failover.md's continuous boot guard, `internal/fence`) leaves a home alone once its receive of the current promotion's
  data has begun (`ReceiveHolds`): the backup's marker is still there until the failback clears it, and fencing then would stop the copies that
  serve.

*A plan the decider did not see the end of* (2026-12-25). The policy's state is saved once a run has ended, so a Hermes that dies in a plan comes
back to a state that does not know of it. The plan's own record does, and every run reads it before it judges the home (`failback.Unsettled`,
`failover.Obs.Left`, `internal/failover/left.go`):

- *Short of the first copy's start* (or an undo that failed or was cut short): while the home is down the decision carries it on, as before. Once any check sees the
  home, it is undone instead (`Runner.Abandon`): the target points home, the marker goes. The home's fence may have stopped the home's copies while
  the marker stood, and a fence starts nothing, so the decider asks the home to start them two and a half minutes later, when that fence cannot act
  on the marker any more (the request a drill ends with; asked again every minute, and told after the third failure). So it does after a promotion
  that failed and undid itself, since the home may have come back meanwhile. An undo that fails is told and
  tried again with the promotion's backoff.
- *A copy runs on the backup, or ran since the promotion began, or the point of no return is past:* the promotion is finished, whatever the home does,
  since that copy may hold writes no other has. The group is then promoted, the home's fence stops the home's copies, and a failback is offered.
- *Done:* the group is promoted.
- *Unclear* (another host was given the group since, by where its target points; a superseded promotion; steps a deploy changed): nothing is done, and
  the owner is told every hour until `hermes failover resolve` or a person settles it.

A decider after the first settles its own promotion too, although the first decides again: whoever has the group's marker is not held, and one that
stopped before its marker is undone once the home is seen ([second-backup.md](second-backup.md), 5a).

The same for a failback, of a group that is promoted (2026-12-25):

- *The home has the data* (its receive is done, or the request may have reached it): the failback only goes forward. A failure there leaves the
  backup's copies stopped, so it does not wait for the next reminder: the notice says that the group may not be reachable, and the plan is carried on
  from the step that failed after 1, 2, 4, 8, then every 15 minutes, with nobody asked again. Pointing the group's target is itself tried three
  times, five seconds apart, as the pool was.
- *The home goes away in that state:* the owner is told, every hour, that nothing serves and that the newest data is on the home. Nothing is started
  on the backup: its copies are from before the move. The failback is finished as soon as the home answers.
- *Short of that,* when the undo failed, or Hermes died in it and the home is gone again: the backup's copies are started again, tried with the same
  backoff. With the home there and the owner's decision standing, the failback is carried on; one that was being undone is undone to its end, and a new
  one starts.
- *Done:* the group is at home; a second failback would put the backup's older data over it. For the same reason none is asked for while the group's
  target points at another host than this backup (another one has served it since): the owner is told. Once the target points home and neither the marker
  nor a running copy is left on the backup, the group counts as moved home.

A hold, drill mode and the kill switch apply as to any decision. The simulator crashes the decider before every step, and as the plan ends, with the
home back first, with a client writing to the home over the tailnet, and with a second backup that took the group meanwhile; and it fails every step of
a failback under an owner who never answers.

*Room* (design.md 7.3; the rule is the owner's choice of 2026-10-19). A promotion's first step, before anything is pinned, checks that the
group's memory budgets and those of what keeps running on the backup (its own services and the live ones, less what `promote.stop` stops) fit
in the backup's memory (`ram_mb` in the manifest) less a margin of 15 %, at least 300 MB, for the host and Hermes. A service without a budget
counts as nothing and is named in the step's message. Budgets, not measured use: available memory was not chosen, since group A's budgets add
up to 1,510 MB and Heracles has about 1,180 MB available with its CI runner running. Today group A needs 1,510 MB of Heracles's 1,667 and group
B 2,010 MB of Atlas's 2,900 (most of what already runs there has no budget). The check only reads, so the shadow runs it at its decision (a
promotion without room fails, as a real one would) and adds the room to the event; `hermes failover plan <group> promote` prints it. A host
the manifest gives no `ram_mb` has no room step. In the simulator the hook is its capacity model.

**The approval buttons (E4d-1, built 2026-10-19).** `approval.Channel` is a `failover.Channel`: a request goes out through the notification engine
at critical severity (ntfy and Home Assistant, as the bash watchers' requests) with two buttons, Allow and Reject, each a signed action token for
the operation `failover.answer` on the decider, with the group, the request and the verb. A press reaches the decider's `POST /v1/act` (the
owner's devices only), which checks the token (signature, expiry, target, single use; an operation the host does not run is refused before the
token is used) and records the answer in `state.db` (`failover_answers`, schema 12), where `Channel.Answers` gives it to the policy: the newest
answer counts, as before. `hermes failover ask --drill <group>`, on the decider, sends a request marked as a drill (id `drill-…`) and waits for the
press: the whole path tried, no decision reading it. The shadow still asks nobody (the bash watcher does), so nothing changes until a group is
switched to Hermes.

**Home Assistant presses the signed buttons (E4d-2, 2026-10-19).** Decided with the owner: Home Assistant does not answer on an MQTT reply
topic (unsigned, no expiry or single use, trusted only through the broker's ACL); it POSTs the token from the message to the decider's
`/v1/act` with a `rest_command`, so a press there is checked like the phone's and recorded "by" Home Assistant's tailnet device. The `ha-mqtt`
notifier sends JSON (`payload: json`) with a `type`: `request` (the buttons, each with its `url` and `token`), `alert`, or `event`. A request's
outcome is the event `failover.status` (`approval.Channel.Status`, the policy's `Effects.Status`; data `group, request, state, tag`, where
`tag` is the request's `id`, the tag of its notification), sent on the named route `failover-status`, which lists only the notifiers that show
buttons, so Home Assistant replaces the notification whichever channel the press came from. A drill sends `allowed` or `rejected` once
answered. The Home Assistant side is `deploy/homeassistant/hermes-failover.yaml`. That Home Assistant runs on Hestia (Supervised, host networking), so its calls would
come from Hestia, a host, which never presses: it presses through `hestia-ha`, its own tailnet node (`tag:server` only, a device to Hermes),
a Tailscale sidecar with an nginx relay on Hestia's `127.0.0.1:8431` that forwards only `POST /<host>/v1/act` to the manifest's hosts, with a
relay key (`deploy/homeassistant/ha-tailnet/`). Drilled 2026-10-19: `answer: allow by hestia-ha`; a second press of the same request from ntfy
was refused as already used (409). Reading the bash `failover-reply` topic during the
hand-over was dropped: a group switches between requests. The Mattermost buttons (2026-10-19): a `mattermost` notifier with `server` (the host Mattermost runs on) and `users`
(who may press) shows Allow and Reject as interactive buttons; the Mattermost server calls the decider's `POST /v1/act/mattermost`, which takes
presses from that host for those users only, and the answer replaces the post without its buttons (docs/notify.md, Mattermost).

Only a group's decider holds a Cloudflare token (Heracles for group A, Atlas for group B; both Edit since 2026-10-19): the other hosts get one
when the placement makes one of them a decider.

**Closing the split-tailnet gap** (decided by the owner on 2026-10-19; modelled and proven in the simulator first). The gap: the home cut from the
internet and from its decider, but still reached over the tailnet by something that writes (a device using it as an exit node, or its own CI
runners while their DNS answer is cached). All three checks say down, the backup is promoted, and the home keeps taking writes. Two measures:

1. **The second opinion.** Before it counts the home's `tailscale ping` as failed, the decider asks the other hosts (Hestia, Iolaus, Prometheus)
   to ping it, through `GET /v1/reach` (only a host may ask; the answer comes over the tailnet from the asked host's own address, so the request
   needs no signature). If any host it can reach still reaches the home, the home is not down. A host the decider cannot
   reach gives no opinion. This catches most splits before anything is asked.
2. **The self-fence.** A home that sees neither the internet (several independent targets) nor its decider (tailnet and the decider's public
   address) for `SelfFenceAfter` stops its own copies of the group. `SelfFenceAfter` is derived from the request delay, one minute less (2 min by
   default), so it cannot be set so that it comes after the earliest possible promotion; checks run every 15 to 30 s, well inside that margin. It
   starts them again only when it can tell the group has not moved: from its decider (the same epoch, no marker), or, when the decider cannot be
   reached, from Cloudflare (the pool is not pinned; pinning is the first step of a promotion). So a home needs the Cloudflare read token too, which
   Atlas and Heracles have as deciders. It never starts anything a placement does not name. (Since the flip, the group's DNS target instead: it
   points at the home unless a promotion began, read with the home's DNS token. See below.)

The price, accepted: a total network outage of the home for more than 2 minutes stops its services even if the owner then rejects the failover
(only its local and tailnet clients were being served meanwhile), and they come back on their own a few seconds after the network does. Writes the
home took after its backup's last pull and before it stopped (at most `SelfFenceAfter` of them, often none) are not on the backup: they stay on the
home's disk, and the failback keeps that copy aside before it moves the backup's data home, as the scripts do. Invariant 1 is narrowed to allow the
self-fence (design.md section 3).

**The self-fence, built (2026-10-23).** `internal/selffence` is the policy, one pure function (`Decide`) that the daemon and the simulator both
call, so the simulator's scenarios (a split tailnet caught at minute 7, a blip of the whole network, the home losing the internet while its
decider is down) run the real code. On each real group's home the daemon looks every 15 seconds:

- *The internet:* any of 1.1.1.1, 8.8.8.8 or 9.9.9.9 accepts a TCP connection on 443 within 3 seconds.
- *Its decider:* the decider's `GET /v1/placement` over the tailnet (which also says the group's owner, since when, and whether the decider's
  marker is set), or else a TCP connection to the decider's public address on 443.
- *Cloudflare*, only while fenced: the group's DNS target, read with the home's DNS token (docs/flip.md, step 4; the group's pool, before step 5).
  Pointed anywhere but the home means a promotion began.

In a group with a second backup, a decider that answers is not enough by itself. The later deciders act once the ones before them cannot
([second-backup.md](second-backup.md), D1), so a home and a first backup at one provider, both without the internet and still seeing each other,
would leave the home running while the second backup is promoted. The home therefore also asks each decider whether it sees the internet itself
(`GET /v1/placement?internet=1`, answered as `internet`) and asks the later deciders too. It counts itself cut off when it has no internet and,
going through the deciders in order, comes to one that does not answer before it comes to one that sees the internet and decides the group. A
decider that answers sees the home and does not promote; one that also has the internet is seen by those after it, which then leave the group to
it, unless it says that it does not decide the group (`decides`, [second-backup.md](second-backup.md), D1): the next one then decides, so the home
goes on to that one. A decider that does not say whether it has the internet (an older build) counts as having none, and one that does not say
whether it decides counts as deciding, as the later deciders take it. In a group with one backup nothing more is asked and nothing changes.

Cut off for `SelfFenceAfter` (2 minutes with the default 3-minute request delay), it stops the group's copies that are running, as the
fence finds them (`receive.containers` narrows a live service to its standby containers), records exactly which, and sends a critical notice. The
notice waits in the outbox until the home is reachable again. It starts those copies again, and only those, when it can tell the group did not
move:

- **From the decider:** the home is still the owner, with no change since before the isolation began, and the marker is not set. The clocks of two
  hosts are never compared: the home remembers the owner and epoch its decider named while it was not cut off (epochs are counted per host, in its
  state database, so a restart keeps them), and a change of these is a move. Without such a word (a fresh start, another decider), it compares how
  long the owner has been the owner, by the decider's clock, with how long ago its own isolation began, and within a minute takes it as moved.
- **Otherwise from Cloudflare:** the group's target still points at the home.
- **With a second backup:** the decider may not have heard yet of a later one's promotion. Its word that the group is at home counts only once
  every later decider says that its own marker is not set or, when one is silent, the target still points at the home. A later decider that has the
  marker is enough to let go.

While the target can be read and points elsewhere, the decider's word that the group is at home is not enough: a promotion points the target
before it sets its marker, so one may be on its way. A target that cannot be read (its token expired, only DNS blocked) leaves it to the deciders.

A home cut off between its receive and the end of a failback already has the newest data: it starts its copies again although the backup's marker
still stands, unless a newer promotion took the group.

When the decider says the group moved, it lets go and starts nothing: the fence keeps the copies stopped and the failback's receive starts them.
The owner is told that they stay stopped, at critical when the group is at home by then (it moved and came back, or may have), since no failback
comes. So is, after ten minutes, a home that is reachable again and still cannot tell whether the group moved.

While it is cut off it keeps looking: a copy that comes up meanwhile (an update in progress that ends, a reboot) is stopped too and remembered with
the others. To run one by hand, set the kill switch, which stops and starts nothing (the isolation is still counted). A copy that was already
stopped by hand is neither stopped nor started, and with none running the owner is not told.

Its state is kept in `~/.local/share/hermes/selffence-<group>.json`, written before anything is stopped, so a restarted daemon, or a stop that
failed half-way, still starts every copy it stopped; so does a group turned to `dry-run` or `off` meanwhile. A start that fails is tried again at
every look and told once, at critical. After more than a minute without a look (the host was down, Hermes did not run), a home that finds itself
cut off counts from the last look that saw something: it may have been promoted away meanwhile. Every action is a failover event (kind `self-fence`). `failover_groups.<g>.self_fence` is `off`,
`dry-run` (the default: it says "would stop", "would start") or `on`; `hermes failover self-fence <group>` on the home shows what it sees and
would decide.

What writes to Atlas other than through the public names today (surveyed 2026-10-19, read-only): its two CI runners (they use
`https://git.rootiest.dev`, but on Atlas itself, so they can keep writing while a cached answer lasts), any device that uses Atlas as an exit node
(none of the servers or the workstation does; the phone was not checked), and LiveSync's CouchDB replication (two writers by design, not in a
group). Heracles's Caddy reaches Atlas over the tailnet only for a read-only backup report; Hestia's Caddy, which once used Tinyauth on Atlas's
tailnet address, is not running.

### M4e: cutover, a group at a time (M, then S per group)
Group B first (one service, the desk), then group A. Per group: `hermes failover takeover <group>` switches the bash watcher's cron line off and
Hermes on (and `handback` did the reverse, until the bash side was retired), a full drill of the group in both directions, a short watch. Then the bash watchers, boot guards and
forced-command keys are retired.

*Done (2026-10-23).* Group B was taken over on 2026-10-22 at 03:30 UTC and group A at 03:59 UTC, each drilled both ways (group A twice, once
with a real reboot of Atlas mid-promotion for the fence), and watched for 24 hours. The bash failover was then retired in three phases
(docs/rollout/bash-failover-retirement.md, hermes #143): the watchers, pulls, their keys, broker user, Cloudflare tokens and Home Assistant automations (Phase 1);
the boot guards and their sync keys (Phase 2); the scripts in rootiest-hub, `handback`, the manifest's `watcher` keys and `installed_stamp`
guards (Phase 3).

**Plan (drafted and decided with the owner, 2026-10-22).** Nothing of the takeover is built before this: the shadow has decided nothing real (the
report shows "0 decisions matched": a quiet period only shows no false alarm), drill mode refuses a group that is not a drill group, and the bash
`drill-a.sh`/`drill-b.sh` call the snapshot and pull jobs the replication cutover retired (2026-10-22).

*What is built first* (each its own PR, deployed with takeover off, so nothing changes behaviour):

1. **The live runner.** The drill runner's policy with real effects, fed by the shadow's real probes (and its second opinion) instead of drill mode's
   made-up ones; one code path, so a live decider and a drill differ only in where the checks come from. Per group, off until takeover.
2. **`hermes failover takeover <group>` and `handback <group>`**, on the group's decider, with the state in `state.db` (decided: a command and local
   state, not a manifest flag, since the hand-over must happen between requests and a manifest deploy cannot say when). Takeover refuses unless the
   group is idle (no open request, not promoted, no drill, no plan open or needing a person), the kill switch is off, the plans build, the Cloudflare
   token verifies and the home's receive answers; it then comments out the watcher's cron line (the crontab is backed up first), waits for a
   running watcher to end, and turns Hermes on; the watcher never runs beside it. Handback is the reverse, Hermes off first, and refuses while a plan
   is open. Both are recorded in `state.db` and said as an `info` notification. The kill switch stops the live runner acting, as it stops every task.
3. **Drill mode for a real group**, with simulated checks and the real plans. Decided: **Hermes stops the home**, so a drill has no two writers (the
   old `drill-b.sh` stopped the desk by hand): drill start asks the home, through a signed request, to stop the group's copies and the services
   that follow DNS (Caddy, ntfy and the status page on Heracles for group B), and `drill end` (or the drill expiring) starts them again.
4. **Tests**: the hand-over refusals with a fake crontab and fake probes, the live runner in the simulator, the real-group drill's stop and start.

*Per group:* take the watcher's job declaration (`watch-rev`, `watch-fwd`) out of the manifest and deploy it (an undeclared job raises no stale alert;
learned on 2026-10-22, when the retired pull jobs did); read-only pre-flight (`hermes failover report` exits 0, `plan <group> promote|failback`
build, the Cloudflare token can edit the pool: a read-only capability check, since **Hermes has never pinned a real pool**, group `d` having none);
`takeover`; the checks of the live runner against `watch-*.sh --check`; the drill in both directions with the owner pressing Allow (the
maintenance window holds the notifications below critical meanwhile), checking that the pool pins and unpins, the marker sets and clears, data
written during the drill is on the home afterwards, and ntfy's `user.db` comes back (group B); then the watch.

*The watch is shorter than first planned.* It was 72 hours of `hermes failover report` exiting 0 with a drill; the report has no bash decisions to
compare once the watcher is off, so the gate after takeover is the drill and then **24 hours** with the live runner's checks agreeing with
`watch-*.sh --check` run by hand and no alert, shortened by the owner on 2026-10-22 as the replication window was (docs/rollout/replication.md, "The window").

*Not a blocker for group B:* the self-fence and continuous boot guard were not built in Hermes then (the simulator models them). The bash
`boot-guard.sh` kept running until the fence was built, drilled on both groups and set `on`; the boot guards were retired on 2026-10-23
(docs/rollout/bash-failover-retirement.md, Phase 2). The self-fence was built on 2026-10-23 (above, "Closing the split-tailnet gap"). The split-tailnet gap stays
as closed as the second opinion makes it, which is better than the bash watchers.

### M4f: the Gitea pilot (M)
A planned move of Gitea to Prometheus as a group of one, the capacity check (design.md 7.3), then the move itself through the same code as a failover
with a different trigger. Plan: [gitea-move.md](gitea-move.md) (2026-10-23). Since the DNS flip ([flip.md](../flip.md)) Prometheus serves Gitea itself behind a
group target of its own, so the Caddy upstream snippet and SSH shim on the edges that this milestone first named are not needed.

### M4g: a third tier, for an outage of the provider (M to L)
Done for group C (Atlas its second backup, drilled 2026-10-26): [second-backup.md](second-backup.md).
For a service that must survive both RackNerd hosts going down at once (Atlas and Heracles share a provider): a group with a second backup on another
provider, `backups: [heracles, prometheus]`. The manifest already takes the list; failover goes to the first backup that is healthy, holds a fresh
copy and has room. It comes after M4e (Hermes keeps the placement itself, so the second backup needs no bash marker) and the Gitea pilot (Prometheus
gets its Caddy routing and copies there). What it needs:

- **Who decides when the decider is down too.** The deciders of a group become an ordered list: the decider of decision 2, then the group's other
  backups in order. The next one decides only when every host before it in the list is down by all three checks, and its own Cloudflare check
  succeeds (so it is not simply cut off from the internet itself). It still asks; the timings are the same. A decider that comes back sees the higher
  epoch and stands down (invariant 4, never act blind; invariant 9, one decider).
- **A copy on the second backup.** `replica.to` includes it, and the capacity check counts it (Gitea's 6 GB a second time on Prometheus).
- **Public traffic.** The only public entry points today are the Caddy edges on Atlas and Heracles (the Cloudflare plan is at its origin limit), so
  with both down Prometheus would be reachable on the tailnet only. Researched in this step: a Cloudflare Tunnel from Prometheus that the service's
  DNS record is switched to during such an outage, or another origin if the plan allows it.
- **Failback.** Straight home once the home is healthy, asked as today. If only the first backup comes back, the group stays where it is (a move costs
  more than it gains), and the owner can move it with the planned-move command of M4f.
- **Simulator scenarios.** The provider down (home and first backup at once), the decider lost with them, the first backup returning before the home,
  a partition that hides the provider from Prometheus but not from the internet.

Services marked `failover: none` stay out (their clients queue and catch up when the home returns).

## Not in M4

Replicas as the promotion's data (the replication cutover, after the shadow week), Postgres dumps (design decision 2, when a service gets a fallback),
per-service moves other than the pilot, witness adoption by button and its epoch (design.md section 6).

## Decisions (the owner, 2026-10-18)

1. **Groups are explicit, and a forgotten service is adopted.** The manifest declares them (`failover_groups: {a: {home: atlas, backups: [heracles]}}`,
   `failover: a` per service), so a group is the unit a person allows or rejects. A service that names no group is **adopted** by the group with the most
   services whose home is that service's home (a tie goes to the group name that sorts first), so forgetting to group one does not leave it out of
   a failover, and the owner is told so that it gets fixed:
   - Adopted only if it can be: its standby containers and data are declared on the group's first backup. A service with no copy there (Wakapi and
     Joplin on Atlas today) is **not** promoted, because starting an empty copy is worse than leaving it down; the notice says it is uncovered.
   - Never adopted: services on a standalone host, `live` services (they run everywhere), and services marked `failover: none` (deliberately left
     where they are; no notice). (The manifest's fields are `failover_groups` and a service's `failover`, because `group` already joins Compose
     projects into one stack; see [manifest.md](../manifest.md).)
   - Said at deploy time (`hermes manifest check` notes each adopted or uncovered service) and once by the decider when it loads a manifest with one
     (a `warn` notification naming the services and the group, not repeated until the manifest changes). `hermes placement` marks them `adopted`.
2. **The decider** is the witness, unless the witness is the group's home; then it is the group's first backup (today's arrangement: Heracles decides
   group A, Atlas group B).
3. **Cloudflare tokens are new and per decider** (Heracles, Atlas), scoped to reading and editing the two load balancer pools; the watchers'
   `CF_TOKEN` is retired with them.
4. **Approvals move to signed Hermes buttons**, MQTT kept; the old `failover-reply` topic is read only during the hand-over.
5. **Group B is cut over before group A.**
6. **Takeover is a command and local state**, not a manifest flag (2026-10-22): it has to happen between requests, with the watcher's cron line, and
   `hermes failover handback` reversed it the same way (until 2026-10-23: removed with the bash side, docs/rollout/bash-failover-retirement.md Phase 3).
7. **A drill of a real group is stopped and started by Hermes**, through a signed request to the home (2026-10-22).
8. **The fence is not a blocker for takeover;** it landed before the bash boot guards are retired (2026-10-22), as a dry run first.
9. **The watch after takeover is 24 hours** with the drill, not 72 (2026-10-22), as the replication window was shortened.
