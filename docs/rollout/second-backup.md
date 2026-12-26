# A group's second backup, beginning with group C (M4g)

Status: **done for group C, 2026-10-26**: built (hermes #191 to #197, and the drill's last copy after it), deployed at 4ba09e7, Atlas
group C's second backup (rootiest-infra #79, #80), taken over by Atlas at 02:00 UTC and drilled both ways (below). Decided by the owner on
2026-10-26 (the decisions at the end). Part of [failover.md](failover.md) (M4g), after [gitea-move.md](gitea-move.md) and [flip.md](../flip.md). Every claim
about today's code is checked against it, with the file and line.

**Goal.** Group C (Gitea) is `home: prometheus, backups: [heracles, atlas]`: when Prometheus is down and Heracles cannot take it (down, or no
room, or no fresh copy), Atlas does, asked as today, and fails back straight home. Every change is inert while a group lists one backup, so
groups A and B, and C until its manifest changes, behave exactly as now.

## What changed since failover.md's M4g

failover.md wrote M4g for a third tier on another provider (`backups: [heracles, prometheus]` behind a RackNerd home). The Gitea pilot turned it around:
the home is now Prometheus (Contabo), so an outage of RackNerd no longer takes Gitea down (gitea-move.md, "The shape"), and the second backup is
**Atlas**, a RackNerd host beside Heracles. So for group C the second backup covers *Prometheus down while Heracles cannot serve*, not a provider
outage. Two parts of failover.md's list fall away for C:

- **Public traffic.** Atlas has a public address and its own Caddy, whose `git.rootiest.dev` block is `gitea:3000` (gitea-move.md, move day step 8,
  "DNS is the only router"). A promotion to Atlas points `edge3.rootiest.dev` at Atlas's address, as one to Heracles does. No tunnel.
- **A copy on the second backup.** It exists: Gitea's `fallbacks: [heracles, atlas]` and `replica: {..., schedule: "every 10m", to: [heracles,
  atlas]}` (rootiest-infra `manifest/manifest.yaml:353`, `:366`), image `gitea:28` on Atlas.

What remains is the code: Hermes knows only the first backup.

## The gap: everywhere `Backups[0]`

Adding `atlas` to `backups` today does nothing useful, and in places would be refused or wrong:

| Where | What it does with the first backup only |
|---|---|
| `internal/manifest/failover.go:46-56` | `GroupMarker` is "the file on the first backup"; there is no marker on any other. |
| `internal/manifest/failover.go:131-145` | `Decider` is one host; `:381` refuses a `decider:` that is not the first backup. |
| `internal/manifest/failover.go:327` | `promote.stop` must run on the first backup (Atlas's runners could not be named). |
| `internal/manifest/failover.go:180` | adoption: a copy on the first backup. Fine as is (C names its group). |
| `internal/placement/placement.go:91-101` | `Derive` reads only the first backup's word: owner is the home or `Backups[0]`. |
| `internal/placement/placement.go:180`, `:225`, `:239`, `:254` | a host lists, and is asked for, only the markers of groups it is first backup of; `Refresh` asks only `Backups[0]`. |
| `internal/state/placement.go:29-38` | one marker word per group (`g/<group>`), no host in it. |
| `cmd/hermes/placement.go:72-82` | `httpPeer` reads a peer's `markers` by group: already per host (the answer names its host), so it needs no change. |
| `cmd/hermes/replica.go:244` | the replica stays away from a copy in use only when this host is the group's first backup: **Atlas promoted would have its copy overwritten by the next install** (it is not in the list today). |
| `internal/probe/problems.go:52` | a group is "promoted here" only on the first backup (Atlas's `/problems` would call its stopped home copy, or its running promoted copy, wrong). |
| `internal/probe/planned.go:123` | the planned-stop scope is home and first backup. |
| `cmd/hermes/fence.go:117`, `internal/fence/fence.go:136-140` | the fence reads the group's one marker word; its notices name `Backups[0]` (`fence.go:163`, `:217`). |
| `cmd/hermes/selffence.go:291` | the self-fence reads the decider's `Marker` (the legacy single one, which on Atlas is group B's `PROMOTED-REV`): **wrong group** once Atlas decides C. Should read `Markers` by group. |
| `cmd/hermes/failover.go:155` | `policyConfig` names `Backups[0]` in every message. |
| `cmd/hermes/failover.go:180` | the shadow reads the marker only on the first backup. |
| `cmd/hermes/failover.go:773`, `internal/failback/plans.go:306` | the plans build only on the first backup. |
| `internal/failback/plans.go:395`, `:586` | `promote.stop` stopped and started on whichever host runs the plan, by compose dir: on Atlas it would act on `runner-heracles`'s directory. |
| `cmd/hermes/live.go:25`, `cmd/hermes/drill.go:38` | the live runner and drills run only on a decider that is the first backup. |
| `cmd/hermes/takeover.go:84` | takeover only on the first backup. |
| `internal/standby/standby.go:182`, `cmd/hermes/standby.go:329` | `check-standby` and the standing check only on the first backup. |
| `cmd/hermes/update.go:77`, `:146`, `:168`, `cmd/hermes/update_home.go:186` | the standby follows the home's image updates only on the first backup. |
| `cmd/hermes/move.go:58` | a move only to the first backup. |

Already general, and needing nothing: the home's receive accepts any backup as caller (`cmd/hermes/receive.go:83`), as does its quiesce
(`:160`); every backup gets a lending window (`cmd/hermes/failover.go:619`); a group's DNS target needs a public address on every host of the
group (`internal/manifest/dns.go:198`); a service's fallbacks must start with all the group's backups (`internal/manifest/failover.go:426`), which
Gitea's do.

Room (from `failback.RoomOn` on today's manifest, 2026-10-26): Heracles needs 900 of 1667 MB, **Atlas 2052 of 2900 MB** (group C's 900 and
Atlas's own 1152; its two runners and seven others have no budget and count as nothing). It fits.

## The design

### 1. Deciders, in order

`Deciders(group)` is the decider of decision 2 (`Decider`, unchanged) followed by the group's other backups, in order, without repeats. For C:
`[heracles, atlas]`. A `decider:` in the manifest may then name any backup, not only the first (`failover.go:381`), and it stays first in the list.

Each decider in the list runs the live runner for the group (taken over on each separately, `hermes failover takeover c` on Atlas), and the
policy is **unchanged** (the golden tests stand). What differs is what the runner gives the policy:

- **A decider ahead of it can act** (D1: one that cannot act has a silent Hermes API, fails `tailscale ping`, and no witness reaches it, for 3 minutes): the policy sees the group as held (`Obs.Held`, the hold file's path through `policy.go:210`: nothing
  is asked, counted or done). The n-th decider judges a promotion only while every decider ahead of it **cannot act**: decision D1.
  *Since 2026-12:* a decider ahead that is up and does not decide does not count as able to act either: "D1 as it is now", under the decisions.
- **Another backup holds the group** (the placement's owner is neither the home nor this host): held too. So a Heracles that comes back while
  Atlas serves does not ask to promote itself over Atlas.
- **The owner decides its own failback.** A runner whose state is promoted (it holds the group) is never held by a decider ahead: Atlas,
  serving, watches the home and asks about the failback even after Heracles is back.
- **It sees the internet itself**: the n-th decider must read the group's DNS target with its own DNS token (the Cloudflare check of failover.md's
  wording; with no pool, the record is what it would point). Otherwise held: a decider cut off from the world never acts (invariant 4).

A held decider that had a request open cancels it and says so (today's hold clears it silently, `policy.go:210-217`): the owner's buttons
then say "Heracles answers again: it decides group C".

### 2. A copy fresh enough to promote

The n-th backup promotes only from a copy the replica installed recently, and only from one taken while the group was at home: if Heracles held
the group when it went down, its writes are newer than anything Atlas has, and a promotion of Atlas would serve old data as new. Decision D2: within 30 minutes, else asked with its age and never on silence.

### 3. A marker per backup, and the placement from all of them

- The group's marker (`marker:`, `docker/failover/PROMOTED-C`) is the same path **on every backup**; a group with a second backup must have
  one (a host's own `promoted_marker` speaks for one group only, `failover.go:233-239`). Atlas's `PROMOTED-REV` (group B) is untouched.
- Every host asks **every** backup of each group about it (`placement.go:254`), and each host lists in its `/v1/placement` `markers` every group
  it is a backup of (`placement.go:239`). The wire format is unchanged: a word is already per answering host (`cmd/hermes/placement.go:69-76`).
- *Since 2026-12:* every backup's word is kept at `g/<group>@<host>`, the first one's at `g/<group>` **as well** (one statement writes both), for a
  build from before that; of the two the newer counts, so an update or a rollback forgets no promotion (`state.BackupWord`). When the manifest
  changes a group's backups, the words of the hosts that are none any more are dropped, and so is `g/<group>` when it is another host's than the
  first backup's (`state.ForgetWords`, before anyone is asked). As first built:
- Kept in the same table with no schema change (a rolled-back build refuses a newer schema): the first backup's word stays at `g/<group>` (so
  a rolled-back build reads the same row), each other backup's at `g/<group>@<host>`, which an old build parses as an unknown group and ignores
  (`state/placement.go:118`, `placement.go:93`).
- `Derive`: the owner is the backup whose marker is present; none present (among those heard) is the home; a backup never heard is left out
  (fail static, as today). Two present at once is the race of D3.
- The marker file holds the promotion's time (RFC 3339; today it is empty, `executor/steps.go:177-201`), so two can be ordered. An empty one
  (from today's build) sorts oldest.
- `Heard`/`Stale` are those of the owner's word (the home's: the first backup's, as today).

### 4. Everything that asks "am I the first backup?" asks "am I a backup?"

The replica's keep-away (`replica.go:244`), `/problems` (`problems.go:52`), the planned scope (`planned.go:123`), `check-standby` and the
standing check, the standby following the home's updates, the plans (`plans.go:306`), the shadow's marker. The plans' `promote.stop` acts only
on the services whose home is the host running the plan (`plans.go:395`, `:586`), and the manifest takes a `promote.stop` service on any backup.

### 5. The fence

On the home, unchanged in policy: it stops its copies when the placement names another owner whose marker was heard within two minutes. What
changes is which word: the **owner's** (`fence.go:136-140` reads the group's one word). Its notices name the owner, not `Backups[0]`.

A backup that is not the owner while another backup holds the group (D3) runs the same fence on its own copies: stop only, never start.

### 6. Failback straight home

Atlas's failback is the one plan (`FailbackPlan`, `plans.go:519`) on another host: stop Atlas's copy, lend, the home receives (it already accepts
any backup as caller), verify at the home's address, point `edge3` home, clear Atlas's marker. If Heracles comes back first, the group stays on
Atlas (failover.md: a move costs more than it gains) and Heracles is held (above). A move from one backup to another is not built: the owner waits
for the home.

With it, hermes #189: the failback starts `promote.stop` services (Heracles's runner) only once the group's public name no longer answers with
the backup's address, or after the target's TTL (60 s), so a runner does not open its connection to its own Caddy's 502 and stay stuck.

### 7. Drills

A drill on the n-th decider (`hermes failover drill start c` on Atlas) makes the checks see the home down **and the deciders ahead unable to
act**; the real Heracles is held through it by "another backup holds the group" once Atlas's marker is set, and before that by its own checks
(the home's Caddy answers 502 while its Gitea is stopped: alive, `policy.go` doc). A drill copies only what the replica last installed, so
before Allow: the standby is brought current (`hermes replicate sync gitea` on Atlas after a fresh run on Prometheus) and the digests compared.

## Simulator scenarios

`internal/sim` models one backup and one decider (`sim.go:62`, `:155-182`; its manifest `plans.go:66-72`). It grows to N backups, each with its
copy, marker and executor, and an ordered list of deciders, each running its own `failover.Step` state, with the gate of section 1 computed from
the world. The invariants (one writer, never lose the last good copy, never act blind, one decider) are checked as today. Scenarios:

1. **The provider-of-the-backup case**: home and first backup down at once; Atlas promotes after it, asked; failback straight home.
2. **The decider lost with the home** (Heracles crashes, then Prometheus): the same, through D1.
3. **The first backup returns before the home**: the group stays on Atlas; Heracles held, asks nothing; failback home from Atlas.
4. **A partition** that hides Heracles from Atlas but not from the witnesses: Atlas does nothing.
5. **Heracles promoted, then down**: Atlas does not promote a copy older than Heracles's writes (D2).
6. **The race of D3**: Heracles sets its marker and dies before anyone hears; Atlas promotes; Heracles returns with its copy running: one writer
   (the newer marker wins, Heracles's copy is fenced), told critical.
7. **No room on Heracles**: it refuses (the room check); Atlas is not used for it unless Heracles cannot act (D1 decides what "cannot" covers).
8. Every single-backup scenario unchanged, with a second backup present and idle.

## Decisions (the owner, 2026-10-26: each the recommended option)

- **D1. When may Atlas judge?** (a) Heracles **cannot act**: its Hermes API is silent over the tailnet, `tailscale ping` fails, and no witness
  reaches it (`/v1/reach`, the second opinion), for the same 3 minutes as a home; **chosen**, since a Heracles whose host is up but whose Hermes
  is not cannot decide either. (b) failover.md's wording: Heracles down by **all three checks** as a home is judged (HTTPS at its address, ping,
  witnesses' view); a Heracles whose Hermes has crashed then blocks Atlas forever. Either way, Heracles refusing for lack of room does **not**
  hand over to Atlas (it is up and has decided).
  **D1 as it is now** (2026-12; `failover.Judge`). As first built, any sign of the machine counted, so a first decider that was up and did not
  decide (not taken over, or its Hermes down) kept every later one from the group, and nothing said so. Now each host says which groups it
  **really decides** (`decides` in `GET /v1/placement`: taken over there, and its live decider ended a run in the last 3 minutes, or is carrying out a
  plan), and a later decider reads it:

  | The decider ahead | The later one |
  |---|---|
  | its Hermes answers and lists the group, or does not say (an older build, or it cannot tell) | held |
  | its Hermes answers and does not list the group | decides, as if it were first |
  | its Hermes is silent, its machine answers this host's ping, for less than 10 minutes | held |
  | the same for 10 minutes, no other host has heard its Hermes in that time (at least one says so), and the group's DNS target still points at the home | asks, says why, and acts **only on Allow**: silence proves nothing |
  | the same, but another host has heard it, none can say, only a witness reaches the machine, or the target moved or cannot be read (so also for a group without one) | held |
  | nothing answers: its Hermes, ping, every witness | decides, as before |

  Two deciders do not act at once: a decider of a group with several that ended no run for more than 3 minutes drops what it had counted and asked
  (`failover.Resume`), so one that comes back never promotes at once on a request that ran out while it was away. It watches the home for 3 minutes
  first, and hears within 30 seconds who holds the group; the later decider is held again as soon as the first one ends a run. The first decider's own
  `/problems` says when it has not taken its group over, or does not run ([heartbeat.md](../heartbeat.md)).
- **D2. A fresh copy.** Atlas promotes only from a copy installed within (a) **30 min** (three runs) and taken while the group was at home; older,
  it still asks but says the copy's age and never acts on silence (the 30-minute no-answer rule does not apply); **chosen**. (b) the same, but
  refused outright when older. (c) no freshness rule (as Heracles today). *As built* (PR 5a): the copy's lag is measured **when the home went
  down** (the policy's down-since less the last install), not against the clock: a copy installed a minute before the home died is current
  however long the outage lasts, and would otherwise turn ask-only after 30 minutes of any outage. The "taken while the group was at home" part
  is the gate's: a decider never promotes while another backup holds the group (scenario 5).
- **D3. Two markers at once** (a race: Heracles promotes and dies before anyone hears it). (a) the newer marker wins, the other backup's copies
  are fenced (stopped, its marker kept), told critical, the data is reconciled by a person; **chosen**. (b) the placement reports a conflict,
  every fence fails static, a person decides. *Amended by the owner, 2026-10-26:* a marker kept as it was would make that backup the owner again
  once the newer one fails back and clears its own, and the home's fence would then stop the home. So the fence **marks the older marker
  superseded** ("superseded by atlas at <time>"): placement never takes a superseded marker for an owner, the file stays (the replica still
  keeps away from the writes only that backup has), and that backup's decider is held until a person reconciles and removes the marker.
- **D4. Atlas's CI runners while it serves Gitea.** (To watch in the drill: they are not restarted by the failback, so if they stick on Atlas's 502
  after DNS moves home, as Heracles's did in #189, they need the same restart.) (a) keep running: Atlas has room with them, and CI keeps working; **chosen**. (b) stopped
  like Heracles's (`promote.stop` takes services on any backup either way).

## PRs

Each small, inert while a group lists one backup, with tests; the simulator ones where the change is in the policy's path.

1. **The manifest** (`internal/manifest`, #191): `Deciders`; a second backup needs the group's own `marker:`; the marker uniqueness check
   (`failover.go:366-372`) on every backup. Inert: nothing reads `Deciders` yet. Not here: a `decider:` or `promote.stop` on a non-first
   backup, since the plans would act on the wrong host's compose directory until PR 4 (`plans.go:395`, `:586`).
2. **The simulator, N backups and ordered deciders**, with today's single-decider code: scenario 8, and 1 to 4 recorded as what happens today
   (the group stays down), so the later PRs turn them green.
3. **Markers and placement per backup** (built): the marker word per backup (`g/<group>@<host>` beside the first backup's `g/<group>`), the
   marker's time (written by the promotion, kept in the `present` column), `Derive` from every backup's word (the newer promotion wins), every
   host asked about and answering for every group it backs up, the words in `hermes placement --json`; the replica's keep-away, `/problems`,
   the planned scope, the fence's word (the owner's) and notices, the self-fence's marker by group. Inert with one backup: every existing test
   passes unchanged. The backup-side fence of D3 and scenario 6 move to PR 5: only a promotion to the second backup can make two markers.
4. **The plans on any backup** (built), and #189: `failback.Backup` on any backup; `promote.stop` acts only on the services whose home is the
   host running the plan, and the manifest takes one on any backup; `policyConfig` names the host running the plans; `check-standby`, the
   standing check and the update follow (the home's update asks **every** backup to follow) on any backup. #189: the failback waits the target's
   TTL and 30 s (90 s) after pointing it home, before it starts what the promotion stopped (groups A and C: Heracles's runner). Tested at the
   plans' level (a second backup's plans, the wait's place and length); the simulator runs them on a second backup in PR 5, whose world needs
   the owner per backup anyway.
5. **Ordered deciders**, in three:
   - **5a (built): the gate and the simulator.** `failover.Tier`, one pure function for the daemon and the simulator: a decider is held while a
     decider before it can act (D1), while another backup holds the group (so a Heracles that returns while Atlas serves asks nothing), or when
     a later decider cannot reach the internet; a decider whose policy holds the group decides its own failback, and so does one that is the owner by
     its marker alone (its promotion was cut short: every other decider leaves the group to it). One held only because a decider before it can act still
     undoes a promotion of its own that stopped short, once the home is seen (`Obs.Behind`). `Obs.AskOnly` (D2): the request
     says why and silence is never a yes. The simulator runs every decider in order, each with its own policy state, executor and lending
     window, the owner from every backup's marker (the newest). Scenarios 1, 2, 3 (both orders), 4, 5, 7, D2's lagging copy (silent and
     allowed); scenario 8 for the one-backup scenarios that do not change (the two that do, the decider lost first and both down then the
     first back, are now atlas's). Mutation-checked: each rule of the gate, and D2, fails a scenario when turned off.
   - **5b (built): the daemon.** The live runner on every decider that is a backup (`liveGroups`), with `Live.Tier` (the owner from this
     host's placement; for a later decider, each one before it probed at once: its API, `tailscale ping`, and every other host but the home as
     a witness through `/v1/reach`, any yes being "can act"; and this host's own read of the group's DNS target) and `Live.AskOnly` (the lag
     from each subject's last install before the home went down, `state.ReplicaRuns`). A held decider with a request open cancels it and says
     so ("Atlas stands down"); each change of the hold is a `tier` event. Takeover, drills (`hermes failover drill` on Atlas, which takes the
     deciders before it as unable to act), approvals (a press for Atlas's request is recorded on Atlas; it was refused before) and
     `hermes failover hold` on any decider; a `decider:` may name any backup. **A hold was per decider:** `hold c` on Heracles did not stop
     Atlas acting while Heracles could not; part 7 (below) holds every decider.
   - **5c (built): D3.** A backup of a group with two runs a fence of its own (`fence.Backup`, the policy `fence.DecideBackup`, shared with the
     simulator): when its own promotion is there and another backup's newer one is the placement's owner, freshly heard and settled, it stops
     its copies, marks its marker superseded (`superseded by atlas at <time>` added to the file), marks a promotion plan a crash left running
     `failed`, and tells the owner at critical; dry-run first, as the home's (`fence:`). A superseded marker is answered as not present, so it
     makes no owner; the file stays, so the replica keeps away from the writes only that backup has, and its decider is held (and forgets a
     state that said it held the group) until a person reconciles and removes the marker (and ends the failed plan, where there is one, with
     `hermes failover resolve <plan>`, which the notice names). `hermes failover fence <group>` on such a backup
     shows what it sees. Scenario 6: the race, heracles promoting and dying before atlas can hear it, atlas promoting later and serving,
     heracles superseded when it returns, and atlas failing back with the home's fence never stopping the home after it. Mutation-checked:
     with a superseded marker still taken for an owner, the home's fence stops the home after the failback and nothing serves. *A rolled-back
     build on the superseded backup itself* would answer its marker as present again (it does not know the line): resolve a supersede before
     rolling that host back.
6. **Docs**: failover.md's M4g, manifest.md, this file's status.
7. **A hold on every decider** (below): `hold` and `release` tell the other deciders, and each decider holds as it last heard the others.

## Rollout (each live step asked first; every manifest deploy signed by the owner, `make deploy SIGN_KEY=...`)

1. Hermes with PRs 1 to 5 deployed with the manifest unchanged: nothing changes (`hermes placement` on each host as before).
2. Before each manifest deploy: `../rootiest-infra` on `main` and equal to `origin/main`.
3. **The manifest, fence first in dry-run** (the re-home's lesson, gitea-move.md "After the move"): `c.backups: [heracles, atlas]`, `c.fence: dry-run`,
   `promote.stop` unchanged (D4: Atlas's runners keep running). New words (`g/c@atlas`) have no stale row, but the fence's word changes code, so a canary that loads it first must not
   be able to stop Prometheus's Gitea: dry-run until every host shows group C at home from both words.
4. `hermes placement` on all hosts: C at home, words from Heracles and Atlas. Then the fence `on` (a second deploy).
5. On Atlas: `hermes failover check-standby c`, `hermes failover takeover --check c`, then `takeover c`.
6. **The drill on Atlas** (start, home, end): before Allow, a fresh replica run and `hermes replicate sync` on Atlas, digests compared with
   Prometheus's; Heracles held throughout (its events say so); data written on Atlas is on Prometheus after.

### As it ran (2026-10-26, UTC)

- 01:50 Hermes 4ba09e7 everywhere (manifest unchanged); 01:54 rootiest-infra #79 (`backups: [heracles, atlas]`, fence dry-run): every host
  showed C at home from both words, the epochs unchanged; 01:57 #80, the fence on. 02:00 `check-standby c` (0 failed), `takeover --check c`,
  `takeover c` on Atlas: its first run recorded `held: heracles can act: it decides`.
- 02:01:53 `drill start c` on Atlas: Prometheus stopped its Gitea. **Allow came at 02:04, before the copy was brought current**, and Atlas
  promoted at 02:04:55 from the generation installed at 01:57 (taken 01:55:44): Prometheus's last six minutes, all of them the agent's own
  (pushes to hermes and rootiest-infra, rootiest-infra #80 opened and merged), were not on Atlas. Heracles recorded `held: atlas holds the
  group` at 02:05, as designed. A failback then would have installed the older copy on Prometheus and set its own aside.
- Put right by hand, with the owner (02:15 to 02:20): `hold c` on Atlas; Atlas's Gitea stopped; Prometheus's generation taken after its stop
  (02:08:40) installed as Atlas's `gitea.db`, and the 23 files of the tree that differed (`hermes replicate manifest` on both: 14 only on
  Prometheus, 9 changed, nothing only on Atlas, all in `hermes.git` and `rootiest-infra.git` and one CI log) copied over, Atlas's own versions
  kept in `~/gitea-drill-align-20261026/` there; trees identical and the 117 tables' digests and schema equal; Atlas's Gitea started (PR #80
  merged, `main` at 629e0a9 through git.rootiest.dev); `release c`.
- 02:20 `drill home c`; Allow at 02:22; the failback 02:22 to 02:29: Prometheus serves again (edge3 at 207.244.244.1, `main` 629e0a9),
  Atlas's marker cleared, Heracles `decides the group again` at 02:30. Atlas's two runners logged 502s until 02:29:20 and then nothing, and
  Prometheus's `/problems` named no runner Gitea had not heard from: unlike Heracles's in #189, they came back by themselves (D4 holds).
  `drill end c` at 02:33.
- **What it changed in Hermes:** `drill start` now takes the stopped home's last copy (as `move` does) before it records the stop and turns
  drill mode on, so no request is asked before the copy is current; if a copy fails there is no drill and the home is started again. Two
  messages corrected (the drill named `Backups[0]` as where Allow promotes; `release` printed the per-decider reminder of `hold`).
- **Drilled on Heracles, 2026-10-26 (UTC), with ec94f0c everywhere** (#198, #199, #200 and rootiest-infra #81 deployed at 12:15 and 12:19):
  12:46:43 `drill start c` on Heracles: Prometheus stopped its Gitea and Heracles installed its last copy (generation `20261026T124645Z`, taken
  after the stop: #198's first live run) before any request; the request came at 12:48. Before Allow: `replicate digest` of `gitea.db` on
  both identical, and `replicate manifest` of the tree (the replica's excludes) 16,036 entries the same, nothing on one side only. Allow at
  12:50:18; promoted 12:50:52 to 12:50:56 (runner stopped, edge3 at Heracles, marker, Gitea started); every host's placement on Heracles by
  12:51:20; Atlas `held: heracles holds the group` at 12:52. 13:02:43 `drill home c`; Allow 13:04:03; the failback 13:04:56 to 13:12:09:
  Prometheus received (5 min) and answered at its address, edge3 home and the marker cleared at 13:10:38, **the 90 s wait** (step 8, until
  13:12:08), then Heracles's runner started and declared at once (13:12:10), listed online, no 502 in its log: **#189 closed**. A change made
  on Heracles during the drill (hook 3's test delivery, 12:59:32) is on Prometheus after. `drill end c` at 13:13.
- **Webhooks from a backup work** (the open question of "Compose drift"): Gitea on Heracles sent hook 3's test through `hooks_net` to its own
  Caddy and Mattermost answered it, so Gitea 28 honours `ALLOWED_HOST_LIST`. Mattermost refused it (400) because that incoming webhook no
  longer exists there (`resource "IncomingWebhook" not found`): every delivery of hook 3 has failed since at least 2026-10-23, from
  Prometheus too. Not Hermes's: a new incoming webhook for `#hermes`, its URL in the hook, fixes it.
- Known, not changed: Heracles and Atlas run Gitea's compose from before the move (`hooks_net`, `ALLOWED_HOST_LIST` for webhooks through
  Caddy's fixed address); Prometheus's has neither. Heracles was drilled with it; a backup that serves sends webhooks the old way. *Since kept
  on purpose:* "Compose drift", below.

## A hold on every decider (part 7)

A hold means a person is in charge of the group, so it must hold **every** decider. Before part 7 it held only the host it was written on. The
hold file is `holdPath` (`cmd/hermes/hold.go:36`), read every run by the `Held` probe (`cmd/hermes/failover.go:145`), which `Observe` reads
first (`internal/failover/probe.go:53`), and a held policy asks, counts and does nothing (`internal/failover/policy.go:215`). A hold on Heracles
did not reach Atlas, and `Tier` frees Atlas exactly when Heracles cannot act (`internal/failover/tier.go:40-64`; `cmd/hermes/tier.go:138-165`):
the moment the person most needs the hold, when Heracles is lost with the home, was the moment Atlas could act.

**Decided by the owner, 2026-10-26:** push and pull; release from any decider; exit 1 naming any decider that did not take it.

- **Push.** `hermes failover hold <group> <why>` on any decider writes its own hold file as before, now with `by` (the decider it was written on;
  a file without one, from before, is its host's own), then sends it to each other decider as a signed `POST /v1/failover/hold`
  (`cmd/hermes/hold.go:118`, signed with `hostSigner`, `keys.go:80`, as the last copy's `POST /v1/replica/<svc>/now` is, `move.go:110-131`).
  The receiver checks the signature (`signedHostBody`, `internal/api/receive.go:69`), and takes the request only when both it and the caller
  are deciders of the group (`holdKeeper.SetHold`, `cmd/hermes/hold.go:110`); it writes the same file. `release` removes its own file and sends
  the release the same way, whatever host the hold was written on.
- **Pull: each decider holds as it last heard the others.** For a group with more than one decider, the live runner's `Held` is `syncedHold`
  (`cmd/hermes/live.go:75`, `hold.go:193`): it asks each other decider `GET /v1/failover/hold/<group>` (`internal/api/server.go:103`) and applies
  `failover.SyncHold` (`internal/failover/hold.go:29`), a pure function shared with the simulator, as `Tier` is. A decider takes another's
  hold it does not have. It drops a hold it took from another only when **the decider it was written on** answers that it holds nothing
  (`hold.go:42`). A decider that does not answer changes nothing: its hold, as last heard, stands. Its own hold only a person removes. The file
  stays the one record (it survives a restart), and `readHold` is unchanged.
- **Fail safe at hold time.** The hold is written here before any request is sent, so it stands here whatever happens next, and on every decider
  that took it. The command prints each decider that did not take it, and why, and exits 1; such a decider holds as soon as its runner hears
  one that holds (its next run: a minute, `LiveEvery`, `internal/failover/live.go:373`). A decider that missed the hold *and* hears no decider
  that holds it is the one case not covered: hold it there by hand.
- **Fail safe at release time.** A decider that did not take the release keeps its hold, and the others take it back from it: the group stays
  held until the release reaches it (the command says so, and exits 1). A release that reaches the decider the hold was written on, but not
  another, still converges: the other drops its copy when it next hears that decider.
- **Inert for one-decider groups** (A, B): `otherDeciders` is empty, so nothing is sent, the runner's `Held` is the plain file read as before,
  and the new endpoints are called by no one. A hold no longer prints the "do the same on each of the others" reminder.

**What a hold does to D2.** A hold clears the policy's down-since (`policy.go:259`), and D2 measures a later decider's copy against it
(`askOnlyFor`, `cmd/hermes/tier.go:138`). So after a release during an outage, Atlas's copy reads as behind since the home went down, and it asks and
promotes only when allowed (the simulator shows it: 111 min). That is the safe direction (the person who held it is there to answer), and is
left as it is.

**Simulator** (`internal/sim/sim.go:207`, `:231`, `:558`): each decider has its hold file, `Hold` and `Release` reach the deciders the host reaches
over the tailnet, and each decider's run applies `SyncHold` from those it reaches. Scenarios (`internal/sim/later_test.go`):

1. A hold on Heracles, which Atlas takes at once; Heracles is lost, then the home: Atlas asks nothing and promotes nothing for 110 minutes.
   Released on Atlas (Heracles does not take it, and the command says so), Atlas asks and, allowed, promotes.
2. Atlas cut off from Heracles when the hold is written: it does not take it then, takes it as soon as it hears Heracles again, and then, with
   Heracles and the home lost, does nothing. A release on Heracles that Atlas misses is taken when Atlas hears Heracles again.

Mutation-checked: without the pull, scenario 2 promotes; with a silent decider taken as released, both do; with the hold not given to the
policy, both do.

## Compose drift (follow-up to part 7)

Heracles and Atlas still ran group C's Gitea with the compose from before the move ("As it ran", above), Prometheus without `hooks_net` and
`GITEA__security__ALLOWED_HOST_LIST`. Lining them up was the plan; what was found first (2026-10-26, read-only):

- `chat.rootiest.dev` (Mattermost, the webhooks' target) is a name of `live`, which points at **Atlas** (`107.172.6.123`). From a container on
  `caddy_net` alone, Heracles reaches it (200) but **Atlas times out**: a container cannot reach its own host's public address there. Each backup's
  Caddy carries the alias `chat.rootiest.dev` on `hooks_net` (Heracles `172.16.250.2`, Atlas `172.31.250.2`), so a Gitea on that network reaches
  its own Caddy directly. Prometheus needs neither, since `live` never points at it. Heracles needs them whenever `live` moves to it.
- Not known: whether Gitea 28 still honours `ALLOWED_HOST_LIST` beside `EGRESS_MODE=lax` (Prometheus's compose says Gitea 28 replaced it). Only
  a webhook sent from a backup's Gitea would tell.

**Decided by the owner, 2026-10-26:** the backups keep both, named in the manifest as differences they need; check-standby reports any other.

- **The home answers hashes.** `GET /v1/compose/<service>` (`internal/api/compose.go`), on the service's home only, answers each key of its
  compose as `docker compose config` resolves it, hashed (`standby.Hashes`, `internal/standby/compose.go`): `<compose service>.<field>`, with
  the environment and networks one key per variable and per network, each a SHA-256 of the value in a canonical form. A value, which may be a
  secret, never leaves the home.
- **The backup compares.** `check-standby` and the standing check (`Checker.checkDrift`, `internal/standby/standby.go`) compare the compose
  services a promotion would start with the home's: a key only on one side, or with another hash, is a `drift` **warning** (a standby that
  drifts can still start), unless the service's `compose_differs` lists it; a home that cannot be asked is a warning too; a home with nothing to
  give (an older build, 404) gives no word.
- **The manifest** (rootiest-infra, after Hermes is deployed everywhere, since the manifest parser refuses a field it does not know): gitea's
  `compose_differs: [gitea.networks.hooks_net, gitea.environment.GITEA__security__ALLOWED_HOST_LIST]`.
- **The backups' files**: only the comments change (the reason for `hooks_net` is Atlas's, above). Their `restart: unless-stopped` matches the
  home's already.

